package storage

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"testing"
	"time"
)

// windowBatchQuery is one first change page of a window, as issue enrichment
// asks for it.
func windowBatchQuery(since, until time.Time, namespace string, proved time.Time) EvidenceQuery {
	return EvidenceQuery{Type: "change", Since: since, Until: until, Namespace: namespace, Limit: 20, GapsApart: true, ItemsOnly: true, EnforceAuthority: true,
		Authorities: map[string]EvidenceAuthority{"Deployment": {State: "allowed", ProvedAt: proved}}}
}

// placeholderNumbers returns the distinct $n the statement names, in order.
func placeholderNumbers(t *testing.T, statement string) []int {
	t.Helper()
	seen := map[int]bool{}
	for _, match := range regexp.MustCompile(`\$(\d+)`).FindAllStringSubmatch(statement, -1) {
		number, err := strconv.Atoi(match[1])
		if err != nil {
			t.Fatal(err)
		}
		seen[number] = true
	}
	numbers := []int{}
	for number := range seen {
		numbers = append(numbers, number)
	}
	sort.Ints(numbers)
	return numbers
}

// A batched window read names exactly the arguments it binds, numbered 1..n,
// when one of its windows lies in a month that holds no stored history: that
// window adds no branch and binds nothing. Postgres cannot type a bound
// argument no statement names, so one leftover argument fails the whole batch.
func TestWindowBatchStatementBindsOnlyTheArgumentsItNames(t *testing.T) {
	scope := EvidenceScope{OrgID: "default", ClusterID: "window-batch-sql", ClusterUID: "physical"}
	now := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)
	months := []time.Time{time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	raw := []EvidenceQuery{
		windowBatchQuery(now.Add(-32*time.Minute), now, "shop", now),
		// An issue that broke months before any stored history.
		windowBatchQuery(time.Date(2026, 8, 27, 9, 0, 0, 0, time.UTC), time.Date(2026, 8, 27, 9, 32, 0, 0, time.UTC), "vault", now),
		windowBatchQuery(now.Add(-62*time.Minute), now.Add(-30*time.Minute), "shop", now),
	}
	prepared := make([]EvidenceQuery, len(raw))
	cursors := make([]evidenceCursor, len(raw))
	for i, query := range raw {
		var err error
		if prepared[i], cursors[i], err = prepareEvidenceQuery(scope, query); err != nil {
			t.Fatal(err)
		}
		cursors[i].Generations, cursors[i].PruneRevisions, cursors[i].Highs = []uint64{1}, []uint64{0}, []uint64{40}
	}
	ranges := make([][2]time.Time, len(prepared))
	for i, query := range prepared {
		ranges[i] = [2]time.Time{query.Since, query.Until}
	}
	for _, tc := range []struct {
		name    string
		members []int
		gaps    bool
		empty   bool
	}{
		{name: "items, old window between two current ones", members: []int{0, 1, 2}},
		{name: "items, old window first", members: []int{1, 0, 2}},
		{name: "items, old window last", members: []int{0, 2, 1}},
		{name: "items, only the old window", members: []int{1}, empty: true},
		{name: "gaps", members: []int{0, 1, 2}, gaps: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			statement, args, err := windowCandidatesSQL([]string{"key"}, prepared, cursors, tc.members, journalShape{}, months, tc.gaps, ranges)
			if err != nil {
				t.Fatal(err)
			}
			if tc.empty {
				if statement != "" || len(args) != 0 {
					t.Fatalf("a batch with no month to read built a statement with %d arguments: %q", len(args), statement)
				}
				return
			}
			numbers := placeholderNumbers(t, statement)
			if len(numbers) != len(args) {
				t.Fatalf("statement names %d distinct placeholders %v but binds %d arguments", len(numbers), numbers, len(args))
			}
			for position, number := range numbers {
				if number != position+1 {
					t.Fatalf("placeholders are not numbered 1..%d: %v", len(args), numbers)
				}
			}
		})
	}
}

// On every backend a batched read of change windows answers each window as a
// single read does, when one window lies in a month with no stored history
// and the others hold changes. On Postgres the old month has no partition.
func TestWindowBatchWithAWindowInAMonthWithoutHistory(t *testing.T) {
	backends := gapsApartBackends(t)
	// Postgres reads the monthly partitions long-running deployments use, on
	// a database of its own, so only the current month has one.
	backends["postgres"] = func(t *testing.T) EvidenceStore {
		return worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	}
	for name, open := range backends {
		t.Run(name, func(t *testing.T) {
			store := open(t)
			now := time.Now().UTC().Truncate(time.Microsecond)
			scope := EvidenceScope{OrgID: "default", ClusterID: fmt.Sprintf("window-batch-old-month-%s-%d", name, time.Now().UnixNano()), ClusterUID: "physical"}
			batch := EvidenceBatch{ID: "window-batch", At: now, Epoch: "gaps"}
			for position := 0; position < 4; position++ {
				batch.Records = append(batch.Records, gapsApartChange(fmt.Sprintf("change-%d", position), "Deployment", now.Add(-time.Duration(10+position*5)*time.Minute), now))
			}
			if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
				t.Fatal(err)
			}
			// A month long before any stored history, so no partition holds it.
			old := time.Date(1993, 3, 10, 9, 0, 0, 0, time.UTC)
			queries := []EvidenceQuery{
				windowBatchQuery(now.Add(-17*time.Minute), now.Add(time.Minute), "shop", now),
				windowBatchQuery(old, old.Add(32*time.Minute), "shop", now),
				windowBatchQuery(now.Add(-40*time.Minute), now.Add(-17*time.Minute), "shop", now),
			}
			pages, failures := QueryEvidenceWindows(t.Context(), store, scope, queries)
			for i, query := range queries {
				if failures[i] != nil {
					t.Fatalf("window %d failed: %v", i, failures[i])
				}
				alone, err := store.QueryEvidence(t.Context(), scope, query)
				if err != nil {
					t.Fatalf("window %d read alone: %v", i, err)
				}
				if got, want := evidenceIDs(pages[i].Items), evidenceIDs(alone.Items); fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("window %d: batched items %v, read alone %v", i, got, want)
				}
			}
			if got := evidenceIDs(pages[0].Items); fmt.Sprint(got) != "[change-0 change-1]" {
				t.Fatalf("newest window: items %v, want change-0 and change-1", got)
			}
			if len(pages[1].Items) != 0 {
				t.Fatalf("old window: %d items, want none", len(pages[1].Items))
			}
			if got := evidenceIDs(pages[2].Items); fmt.Sprint(got) != "[change-2 change-3]" {
				t.Fatalf("older window: items %v, want change-2 and change-3", got)
			}
		})
	}
}

func evidenceIDs(records []EvidenceRecord) []string {
	ids := make([]string, len(records))
	for i, record := range records {
		ids[i] = record.ID
	}
	return ids
}
