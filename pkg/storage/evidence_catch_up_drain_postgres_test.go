package storage

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"
)

// costedSaveClock times each save by what it catches up: a save of batch b
// takes limit*b/perLimit, so a batch of perLimit takes the whole limit. The
// clock is read when a save starts and when it commits; the second reading
// moves it on by the save's cost.
type costedSaveClock struct {
	mu       sync.Mutex
	at       time.Time
	started  bool
	batch    func() int
	limit    time.Duration
	perLimit int
}

// begin starts a save: its next reading is its start.
func (clock *costedSaveClock) begin() {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.started = false
}

func (clock *costedSaveClock) now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	if clock.started {
		clock.at = clock.at.Add(clock.limit * time.Duration(clock.batch()) / time.Duration(clock.perLimit))
	}
	clock.started = !clock.started
	return clock.at
}

// A 50,000-issue backlog drains on a disk where a catch-up batch of 2,000
// would take longer than a save may: 1,500 fill the whole limit, and a final
// whose batch is over that times out after reading its candidates. The batch
// settles at the largest size that keeps a save inside half its limit and
// stays there; one cold save that times out halves it, and it stays at half
// until the backlog drains, however fast the smaller saves are. No save ever
// tries 2,000. Every save catches up the
// oldest waiting issues, the coverage is recorded only by the save that
// leaves none, and a fast scope in the same process grows its own batch to
// the most meanwhile.
func TestPostgresCatchUpBatchSettlesWhileALargeBacklogDrains(t *testing.T) {
	const backlog, perLimit, coldSave = 50000, 1500, 12
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	p.catchUpStart = 0
	limit := p.evidenceSaveLimit()
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	slow, slowKey := catchUpScope(t, p, "settling-slow", backlog, start)
	fast, fastKey := catchUpScope(t, p, "settling-fast", 3*MaxCatchUpResolutionsPerSave, start)
	var mu sync.Mutex
	saving := slowKey
	cold := false
	timeouts, overLimit := 0, 0
	clock := &costedSaveClock{at: time.Now(), limit: limit, perLimit: perLimit, batch: func() int {
		mu.Lock()
		key := saving
		mu.Unlock()
		if key == fastKey {
			return 1 // a warm, small scope: every save is fast
		}
		return p.catchUpBatchFor(key)
	}}
	p.evidenceSaveClock = clock.now
	p.evidenceChunkFault = func(_ context.Context, _ *sql.Tx, part, _ int) error {
		mu.Lock()
		defer mu.Unlock()
		if part != 0 || saving != slowKey {
			return nil
		}
		batch := p.catchUpBatchFor(slowKey)
		if batch > perLimit {
			overLimit++
			timeouts++
			return context.DeadlineExceeded
		}
		if cold {
			cold = false
			timeouts++
			return context.DeadlineExceeded
		}
		return nil
	}
	t.Cleanup(func() { p.evidenceChunkFault, p.evidenceSaveClock = nil, nil })

	at := start
	batches := []int{}
	fastBatches := []int{}
	fastWaiting := true
	for save := 1; ; save++ {
		if save > 200 {
			t.Fatalf("the backlog did not drain in 200 saves; batches %v", batches)
		}
		at = at.Add(time.Minute)
		if save == coldSave {
			mu.Lock()
			cold = true
			mu.Unlock()
		}
		stale := at.Add(-4 * time.Minute)
		waiting := staleOpenCount(t, p, slowKey, stale)
		next := staleOpenIssues(t, p, slowKey, stale, MaxCatchUpResolutionsPerSave)
		mu.Lock()
		saving = slowKey
		mu.Unlock()
		clock.begin()
		caught := catchUpSave(t, p, slow, slowKey, fmt.Sprintf("s%d", save), at)
		batches = append(batches, caught)
		if caught == 0 || caught > len(next) {
			t.Fatalf("save %d caught up %d issues with %d waiting", save, caught, waiting)
		}
		if closed := closedAmong(t, p, slowKey, next[:caught]); closed != caught {
			t.Fatalf("save %d caught up %d issues but only %d of the %d oldest: it did not go oldest first", save, caught, closed, caught)
		}
		left := staleOpenCount(t, p, slowKey, stale)
		cp, err := p.EvidenceCheckpoint(t.Context(), slow)
		if err != nil {
			t.Fatal(err)
		}
		if recorded := !cp.CoveredThrough.IsZero(); recorded != (left == 0) {
			t.Fatalf("save %d left %d waiting and records coverage %t", save, left, recorded)
		}
		// The fast scope saves between the slow one's saves.
		if fastWaiting {
			mu.Lock()
			saving = fastKey
			mu.Unlock()
			clock.begin()
			caught := catchUpSave(t, p, fast, fastKey, fmt.Sprintf("f%d", save), at)
			fastBatches = append(fastBatches, caught)
			fastWaiting = openCount(t, p, fastKey, "gone") > 0
		}
		if left == 0 {
			break
		}
	}
	t.Logf("slow scope batches: %v", batches)
	t.Logf("fast scope batches: %v", fastBatches)
	if overLimit != 0 {
		t.Fatalf("%d saves tried a batch over what the limit allows; batches %v", overLimit, batches)
	}
	if timeouts != 1 {
		t.Fatalf("%d timed-out finals, want only the one cold save", timeouts)
	}
	// Settled: after it first reached its size, the batch holds until the
	// cold save, then holds at half that size until the backlog drains.
	settled := batches[2]
	for i := 3; i < len(batches)-1; i++ {
		want := settled
		if i+1 >= coldSave {
			want = settled / 2
		}
		if batches[i] != want {
			t.Fatalf("save %d caught up %d, want %d: %v", i+1, batches[i], want, batches)
		}
	}
	if last := batches[len(batches)-1]; last > settled/2 {
		t.Fatalf("the draining save caught up %d, over half the settled batch %d: %v", last, settled/2, batches)
	}
	if len(fastBatches) < 3 || fastBatches[2] != MaxCatchUpResolutionsPerSave {
		t.Fatalf("the fast scope's batches %v, want them to grow to %d beside the slow scope", fastBatches, MaxCatchUpResolutionsPerSave)
	}
}

// A final that times out on a large catch-up runs again with a smaller batch
// and writes no journal part; a capture whose own journal is too large for
// one part still writes it in parts no larger than the part size, and the
// journal holds each record once, as an uninterrupted save stores it, even
// when its final times out once.
func TestPostgresSlowCatchUpWritesNoPartsAndALargeJournalStillSplits(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	p.catchUpStart = MaxCatchUpResolutionsPerSave
	p.evidenceSaveChunk = 50
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	scope, key := catchUpScope(t, p, "slow-catch-up", 53000, start)
	var mu sync.Mutex
	finals, parts, largest := 0, 0, 0
	timeOutFirstFinal := true
	p.evidenceChunkFault = func(ctx context.Context, tx *sql.Tx, _, size int) error {
		final, err := readsIssues(ctx, tx)
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		if final {
			finals++
			if timeOutFirstFinal {
				timeOutFirstFinal = false
				return context.DeadlineExceeded
			}
			return nil
		}
		parts++
		largest = max(largest, size)
		return nil
	}
	t.Cleanup(func() { p.evidenceChunkFault = nil })
	at := start.Add(time.Minute)
	caught := catchUpSave(t, p, scope, key, "slow", at)
	if caught == 0 || caught >= MaxCatchUpResolutionsPerSave || parts != 0 || finals != 2 {
		t.Fatalf("a save whose final timed out on a large catch-up caught up %d in %d finals with %d journal parts, want fewer than %d in 2 finals and no part", caught, finals, parts, MaxCatchUpResolutionsPerSave)
	}

	// A large journal of its own, with a final that times out once: split
	// into bounded parts, and stored exactly once.
	journal := func(cluster string) (EvidenceScope, string) {
		scope := EvidenceScope{OrgID: "default", ClusterID: cluster, ClusterUID: "physical"}
		key, err := evidenceScopeKey(scope)
		if err != nil {
			t.Fatal(err)
		}
		return scope, key
	}
	records := make([]EvidenceRecord, 0, 400)
	for i := range 400 {
		records = append(records, worstChange(fmt.Sprintf("change-%03d", i), "v1", at.Add(-time.Minute), at, 200))
	}
	split, splitKey := journal("large-journal")
	clean, cleanKey := journal("large-journal-clean")
	mu.Lock()
	finals, parts, largest, timeOutFirstFinal = 0, 0, 0, true
	mu.Unlock()
	err := worstCommit(t.Context(), p, split, "j0", at, records)
	if err != nil && !evidenceSaveTimedOut(err) {
		t.Fatal(err)
	}
	if evidenceSaveTimedOut(err) {
		// The caller offers the capture again.
		if err = worstCommit(t.Context(), p, split, "j0", at, records); err != nil {
			t.Fatal(err)
		}
	}
	if parts == 0 || largest > p.evidenceSaveChunk {
		t.Fatalf("a journal of %d records was written in %d parts, the largest of %d records; want parts of at most %d", len(records), parts, largest, p.evidenceSaveChunk)
	}
	p.evidenceChunkFault = nil
	if err = worstCommit(t.Context(), p, clean, "j0", at, records); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{splitKey, cleanKey} {
		var rows, distinct int
		if err = p.db.QueryRowContext(t.Context(), `SELECT count(*),count(DISTINCT event_id) FROM kubernetes_evidence_events WHERE scope_key=$1 AND event_type='change'`, key).Scan(&rows, &distinct); err != nil {
			t.Fatal(err)
		}
		if rows != len(records) || distinct != len(records) {
			t.Fatalf("the journal holds %d change rows, %d distinct, want each of the %d records once", rows, distinct, len(records))
		}
	}
	if got, want := storedScope(t, p, split), storedScope(t, p, clean); got != want {
		t.Fatalf("a large journal saved through a timed-out final stored other rows than an uninterrupted save\ninterrupted: %.600s\nclean:       %.600s", got, want)
	}
}

// readsIssues reports whether the save transaction has read the issues
// table: a final has, by the time it writes; a journal part never does.
func readsIssues(ctx context.Context, tx *sql.Tx) (bool, error) {
	var held bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=pg_backend_pid() AND locktype='relation' AND relation='kubernetes_evidence_issues'::regclass)`).Scan(&held)
	return held, err
}
