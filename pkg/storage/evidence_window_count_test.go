package storage

import (
	"fmt"
	"testing"
	"time"
)

// historyCountReads reports how many candidates the store's history counts
// have read so far.
func historyCountReads(t *testing.T, store EvidenceStore) func() uint64 {
	t.Helper()
	switch provider := store.(type) {
	case *postgresProvider:
		return provider.evidenceCountRows.Load
	case *memoryProvider:
		index, err := provider.evidenceIndex()
		if err != nil {
			t.Fatal(err)
		}
		return index.countReads.Load
	case *fileProvider:
		index, err := provider.evidenceIndex()
		if err != nil {
			t.Fatal(err)
		}
		return index.countReads.Load
	}
	t.Fatalf("no count reader for %T", store)
	return nil
}

// A first change page over a busy window shows only its own rows and a count
// capped at 1,001 candidates, the same on every backend. A read that asks for
// items only reads no count at all, and on Postgres a repeated read of the
// same window and commit reads no count candidate again.
func TestEvidenceChangeCountIsCappedAndSeparateFromThePage(t *testing.T) {
	// Not parallel: it writes to the shared test database, whose journal
	// sequence other tests compare exactly.
	const saved = 1200
	for name, open := range gapsApartBackends(t) {
		t.Run(name, func(t *testing.T) {
			store := open(t)
			reads := historyCountReads(t, store)
			now := time.Now().UTC().Truncate(time.Minute)
			start := now.Add(-50 * time.Minute)
			scope := EvidenceScope{OrgID: "default", ClusterID: fmt.Sprintf("window-count-%s-%d", name, time.Now().UnixNano()), ClusterUID: "physical"}
			batch := EvidenceBatch{ID: "window-count", At: now, Epoch: "gaps"}
			for position := 0; position < saved; position++ {
				batch.Records = append(batch.Records, gapsApartChange(fmt.Sprintf("change-%04d", position), "Deployment", start.Add(time.Duration(position)*2*time.Second), now))
			}
			if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
				t.Fatal(err)
			}
			query := EvidenceQuery{Type: "change", Since: now.Add(-60 * time.Minute), Until: now.Add(time.Minute), Limit: 50, GapsApart: true, EnforceAuthority: true, AllowedKinds: []string{"Deployment"}}
			before := reads()
			first, err := store.QueryEvidence(t.Context(), scope, query)
			if err != nil {
				t.Fatal(err)
			}
			counted := reads() - before
			if first.Total != 1001 || !first.CountCapped || len(first.Items) != 50 || first.Next == "" {
				t.Fatalf("first page: total=%d capped=%t items=%d next=%t; want a capped count of 1001 over 50 shown rows", first.Total, first.CountCapped, len(first.Items), first.Next != "")
			}
			if counted == 0 || counted > 1001 {
				t.Fatalf("the count read %d candidates; want between 1 and 1001", counted)
			}
			for position, item := range first.Items {
				if want := fmt.Sprintf("change-%04d", saved-1-position); item.ID != want {
					t.Fatalf("row %d is %s, want %s: the page is not the newest rows in order", position, item.ID, want)
				}
			}

			itemsOnly := query
			itemsOnly.ItemsOnly = true
			before = reads()
			rows, err := store.QueryEvidence(t.Context(), scope, itemsOnly)
			if err != nil {
				t.Fatal(err)
			}
			if reads() != before || rows.Total != 0 || len(rows.Items) != 50 || rows.Items[0].ID != first.Items[0].ID {
				t.Fatalf("an items-only read counted %d candidates (total=%d) and listed %d rows", reads()-before, rows.Total, len(rows.Items))
			}

			if name != "postgres" {
				return
			}
			before = reads()
			again, err := store.QueryEvidence(t.Context(), scope, query)
			if err != nil {
				t.Fatal(err)
			}
			if reads() != before || again.Total != first.Total || !again.CountCapped {
				t.Fatalf("a repeated read of the same window and commit counted %d candidates again (total=%d)", reads()-before, again.Total)
			}
		})
	}
}

// Several change windows read together answer exactly as each read alone:
// the same rows in the same order, the same next page and the same gaps,
// including rows the reader may not see, on every backend.
func TestEvidenceWindowsReadTogetherAnswerAsEachAlone(t *testing.T) {
	// Not parallel: it writes to the shared test database, whose journal
	// sequence other tests compare exactly.
	for name, open := range gapsApartBackends(t) {
		t.Run(name, func(t *testing.T) {
			store := open(t)
			now := time.Now().UTC().Truncate(time.Minute)
			start := now.Add(-50 * time.Minute)
			scope := EvidenceScope{OrgID: "default", ClusterID: fmt.Sprintf("window-batch-%s-%d", name, time.Now().UnixNano()), ClusterUID: "physical"}
			batch := EvidenceBatch{ID: "window-batch", At: now, Epoch: "gaps"}
			for _, namespace := range []string{"shop", "store", "ops"} {
				for position := 0; position < 12; position++ {
					at := start.Add(time.Duration(position) * 3 * time.Minute)
					change := gapsApartChange(fmt.Sprintf("%s-change-%02d", namespace, position), "Deployment", at, now)
					change.Namespace = namespace
					batch.Records = append(batch.Records, change)
					if position%4 == 0 {
						denied := gapsApartChange(fmt.Sprintf("%s-denied-%02d", namespace, position), "Secret", at.Add(30*time.Second), now)
						denied.Namespace = namespace
						gap := gapsApartGap(fmt.Sprintf("%s-gap-%02d", namespace, position), at.Add(10*time.Second), now)
						gap.Namespace = namespace
						batch.Records = append(batch.Records, denied, gap)
					}
				}
			}
			if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
				t.Fatal(err)
			}
			queries := []EvidenceQuery{}
			for _, window := range []struct {
				namespace string
				from, to  time.Duration
				limit     int
			}{{"shop", -60 * time.Minute, 0, 500}, {"store", -40 * time.Minute, -10 * time.Minute, 500}, {"ops", -60 * time.Minute, 0, 4}, {"", -45 * time.Minute, -30 * time.Minute, 500}} {
				queries = append(queries, EvidenceQuery{Type: "change", Namespace: window.namespace, Since: now.Add(window.from), Until: now.Add(window.to), Limit: window.limit, GapsApart: true, ItemsOnly: true, EnforceAuthority: true, AllowedKinds: []string{"Deployment"}})
			}
			together, failures := QueryEvidenceWindows(t.Context(), store, scope, queries)
			for i, query := range queries {
				if failures[i] != nil {
					t.Fatalf("window %d: %v", i, failures[i])
				}
				alone, err := store.QueryEvidence(t.Context(), scope, query)
				if err != nil {
					t.Fatal(err)
				}
				describe := func(page EvidencePage) string {
					ids := []string{}
					for _, item := range page.Items {
						ids = append(ids, item.ID+"/"+item.Type+"/"+string(item.Payload))
					}
					gaps := []string{}
					for _, gap := range page.Gaps {
						gaps = append(gaps, gap.ID+"/"+gap.Type+"/"+gap.GapFrom.Format(time.RFC3339)+"/"+gap.GapTo.Format(time.RFC3339))
					}
					return fmt.Sprint(ids, " next=", page.Next != "", " gaps=", gaps)
				}
				if got, want := describe(together[i]), describe(alone); got != want {
					t.Fatalf("window %d (%s) read together:\n%s\nread alone:\n%s", i, query.Namespace, got, want)
				}
				if len(alone.Items) == 0 {
					t.Fatalf("fixture: window %d holds no rows", i)
				}
			}
		})
	}
}

// A counted first page also counts its window in equal intervals, from the
// same capped count, on every backend alike: every interval exactly, empty
// ones as true zeros, when the window holds fewer rows than the cap; and when
// it holds more, only the newest intervals the count covered in full, with
// the older ones named as not counted rather than given as zero.
func TestEvidenceChangeBucketsComeFromTheCappedCount(t *testing.T) {
	// Not parallel: it writes to the shared test database, whose journal
	// sequence other tests compare exactly.
	now := time.Now().UTC().Truncate(time.Minute)
	since, until := now.Add(-60*time.Minute), now
	width := 5 * time.Minute
	truth := func(times []time.Time) []int {
		counts := make([]int, 12)
		for _, at := range times {
			counts[min(int(at.Sub(since)/width), 11)]++
		}
		return counts
	}
	for _, fixture := range []struct {
		name  string
		times []time.Time
	}{
		{"sparse", func() []time.Time {
			// Changes in intervals 1, 2, 7 and 11 only: the rest are real
			// zeros.
			times := []time.Time{}
			for _, minute := range []int{6, 7, 12, 37, 38, 39, 57, 59} {
				times = append(times, since.Add(time.Duration(minute)*time.Minute+30*time.Second))
			}
			return times
		}()},
		{"over the cap", func() []time.Time {
			times := []time.Time{}
			for position := 0; position < 1200; position++ {
				times = append(times, now.Add(-50*time.Minute).Add(time.Duration(position)*2*time.Second))
			}
			return times
		}()},
	} {
		for name, open := range gapsApartBackends(t) {
			t.Run(fixture.name+"/"+name, func(t *testing.T) {
				store := open(t)
				scope := EvidenceScope{OrgID: "default", ClusterID: fmt.Sprintf("buckets-%s-%d", name, time.Now().UnixNano()), ClusterUID: "physical"}
				batch := EvidenceBatch{ID: "buckets", At: now, Epoch: "gaps"}
				for position, at := range fixture.times {
					batch.Records = append(batch.Records, gapsApartChange(fmt.Sprintf("change-%04d", position), "Deployment", at, now))
				}
				if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
					t.Fatal(err)
				}
				page, err := store.QueryEvidence(t.Context(), scope, EvidenceQuery{Type: "change", Since: since, Until: until, Limit: 20, GapsApart: true, EnforceAuthority: true, AllowedKinds: []string{"Deployment"}, Buckets: 12})
				if err != nil {
					t.Fatal(err)
				}
				want, counted := truth(fixture.times), 12
				if len(fixture.times) > 1000 {
					// The count reaches its cap at the 1,001st newest change;
					// only intervals that start after it are complete.
					oldest := fixture.times[len(fixture.times)-1001]
					counted = 0
					for i := 11; i >= 0 && since.Add(time.Duration(i)*width).After(oldest); i-- {
						counted++
					}
				}
				if len(page.Buckets) != 12 || page.BucketsCounted != counted {
					t.Fatalf("buckets %v, %d counted in full; want 12 with %d counted", page.Buckets, page.BucketsCounted, counted)
				}
				for i := 12 - counted; i < 12; i++ {
					if page.Buckets[i] != want[i] {
						t.Fatalf("interval %d counted %d, want %d (all: %v, truth %v)", i, page.Buckets[i], want[i], page.Buckets, want)
					}
				}
				if fixture.name == "sparse" && (page.Buckets[0] != 0 || page.Buckets[3] != 0 || page.CountCapped) {
					t.Fatalf("an empty interval is not a counted zero: %v", page.Buckets)
				}
			})
		}
	}
}

// Intervals of a fixed width end at the window's end; a row in the part of
// the window before the first interval is in the total but in no interval.
func TestEvidenceChangeBucketsOfFixedWidthEndAtTheWindowEnd(t *testing.T) {
	// Not parallel: it writes to the shared test database, whose journal
	// sequence other tests compare exactly.
	now := time.Now().UTC().Truncate(time.Minute)
	since, until := now.Add(-61*time.Minute), now
	for name, open := range gapsApartBackends(t) {
		t.Run(name, func(t *testing.T) {
			store := open(t)
			scope := EvidenceScope{OrgID: "default", ClusterID: fmt.Sprintf("buckets-width-%s-%d", name, time.Now().UnixNano()), ClusterUID: "physical"}
			batch := EvidenceBatch{ID: "buckets-width", At: now, Epoch: "gaps"}
			for position, at := range []time.Time{since.Add(30 * time.Second), until.Add(-59 * time.Minute), until.Add(-time.Minute)} {
				batch.Records = append(batch.Records, gapsApartChange(fmt.Sprintf("change-%d", position), "Deployment", at, now))
			}
			if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
				t.Fatal(err)
			}
			page, err := store.QueryEvidence(t.Context(), scope, EvidenceQuery{Type: "change", Since: since, Until: until, Limit: 5, GapsApart: true, EnforceAuthority: true, AllowedKinds: []string{"Deployment"}, Buckets: 12, BucketWidth: 5 * time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			if page.Total != 3 || fmt.Sprint(page.Buckets) != fmt.Sprint([]int{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}) || page.BucketsCounted != 12 {
				t.Fatalf("total %d, buckets %v (%d counted); want 3 in total and one each in the first and last interval", page.Total, page.Buckets, page.BucketsCounted)
			}
		})
	}
}
