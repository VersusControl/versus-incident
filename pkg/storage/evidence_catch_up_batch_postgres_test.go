package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// steppedSaveClock makes every save take step: each reading is step after the
// one before, and a save reads the clock when it starts and when it commits.
type steppedSaveClock struct {
	mu   sync.Mutex
	at   time.Time
	step time.Duration
}

func (clock *steppedSaveClock) now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.at = clock.at.Add(clock.step)
	return clock.at
}

// passes moves the clock on by d between two saves.
func (clock *steppedSaveClock) passes(d time.Duration) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.at = clock.at.Add(d)
}

func (clock *steppedSaveClock) saveTakes(step time.Duration) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.step = step
}

// catchUpScope is a scope whose backlog waits to be caught up: live issues
// reported by c0, and backlog issues gone long before.
func catchUpScope(t *testing.T, p *postgresProvider, cluster string, backlog int, start time.Time) (EvidenceScope, string) {
	t.Helper()
	scope := EvidenceScope{OrgID: "default", ClusterID: cluster, ClusterUID: "physical"}
	key, err := evidenceScopeKey(scope)
	if err != nil {
		t.Fatal(err)
	}
	commitTo(t, p, scope, "c0", start, backlogKeys("live", 10), nil)
	seedOpenBacklog(t, p, key, "gone", backlog, start.Add(-2*time.Hour))
	return scope, key
}

// catchUpSave saves capture id of the scope's live issues at, covering it,
// and answers how many backlog issues it caught up.
func catchUpSave(t *testing.T, p *postgresProvider, scope EvidenceScope, key, id string, at time.Time) int {
	t.Helper()
	before := eventCount(t, p, key, EvidenceIssueCaughtUp)
	commitTo(t, p, scope, id, at, backlogKeys("live", 10), func(batch *EvidenceBatch) {
		batch.CoveredThrough, batch.CaptureInterval = at, time.Minute
	})
	return eventCount(t, p, key, EvidenceIssueCaughtUp) - before
}

// A scope's catch-up batch starts at 500 in a new process, doubles after each
// save that commits within half its time limit up to the most, holds after a
// slower one, and is halved by a save that times out. The timed-out save runs
// its final again with the smaller batch instead of writing its journal in
// parts. Each scope keeps its own batch, and a second process starts again at
// 500.
func TestPostgresCatchUpBatchAdaptsPerScope(t *testing.T) {
	dsn := worstCaseDatabase(t)
	p := worstCaseProvider(t, dsn, PostgresOptions{})
	p.catchUpStart = 0
	limit := p.evidenceSaveLimit()
	clock := &steppedSaveClock{at: time.Now(), step: limit / 4}
	p.evidenceSaveClock = clock.now
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	scope, key := catchUpScope(t, p, "adaptive", 20000, start)
	at := start
	next := func(id string) int {
		t.Helper()
		at = at.Add(time.Minute)
		return catchUpSave(t, p, scope, key, id, at)
	}
	for i, want := range []int{startCatchUpBatch, 2 * startCatchUpBatch, MaxCatchUpResolutionsPerSave, MaxCatchUpResolutionsPerSave} {
		if got := next(fmt.Sprintf("fast-%d", i)); got != want {
			t.Fatalf("fast save %d caught up %d issues, want %d", i+1, got, want)
		}
	}
	// A save that takes more than half its limit keeps the batch.
	clock.saveTakes(3 * limit / 4)
	if got := next("slow"); got != MaxCatchUpResolutionsPerSave || p.catchUpBatchFor(key) != MaxCatchUpResolutionsPerSave {
		t.Fatalf("slow save caught up %d issues and left a batch of %d, want %d and %d", got, p.catchUpBatchFor(key), MaxCatchUpResolutionsPerSave, MaxCatchUpResolutionsPerSave)
	}

	// The first final times out after reading its catch-up candidates: the
	// save runs it again with half the batch, and writes no journal part.
	clock.saveTakes(limit / 4)
	var mu sync.Mutex
	finals, parts := 0, 0
	p.evidenceChunkFault = func(_ context.Context, _ *sql.Tx, part, _ int) error {
		mu.Lock()
		defer mu.Unlock()
		if part > 0 {
			parts++
			return nil
		}
		finals++
		if finals == 1 {
			return context.DeadlineExceeded
		}
		return nil
	}
	got := next("timed-out")
	p.evidenceChunkFault = nil
	if got != MaxCatchUpResolutionsPerSave/2 || finals != 2 || parts != 0 {
		t.Fatalf("a save whose first final timed out caught up %d issues in %d finals and %d journal parts, want %d in 2 finals and no part", got, finals, parts, MaxCatchUpResolutionsPerSave/2)
	}

	// Another scope of the same process starts at its own batch.
	other, otherKey := catchUpScope(t, p, "adaptive-other", 1000, start)
	if got := catchUpSave(t, p, other, otherKey, "first", start.Add(time.Minute)); got != startCatchUpBatch {
		t.Fatalf("another scope's first save caught up %d issues, want %d", got, startCatchUpBatch)
	}

	// A save that keeps timing out halves its batch down to the least, and
	// only then writes its journal in parts.
	timeouts := 0
	p.evidenceChunkFault = func(_ context.Context, _ *sql.Tx, part, _ int) error {
		mu.Lock()
		defer mu.Unlock()
		if part > 0 {
			return nil
		}
		timeouts++
		return context.DeadlineExceeded
	}
	wantFinals := 1
	for batch := p.catchUpBatchFor(key); batch > minCatchUpBatch; batch = max(minCatchUpBatch, batch/2) {
		wantFinals++
	}
	at = at.Add(time.Minute)
	cp, err := p.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	stuck := issueCapture(t, "stuck", cp.ID, cp.Generation, at, 1, backlogKeys("live", 10))
	stuck.CoveredThrough, stuck.CaptureInterval = at, time.Minute
	if err = p.CommitEvidence(t.Context(), scope, stuck); !evidenceSaveTimedOut(err) {
		t.Fatalf("a save whose finals all time out answered %v, want a timeout", err)
	}
	p.evidenceChunkFault = nil
	if batch := p.catchUpBatchFor(key); batch != minCatchUpBatch || timeouts != wantFinals {
		t.Fatalf("after finals that all timed out the batch is %d after %d finals, want %d after %d", batch, timeouts, minCatchUpBatch, wantFinals)
	}

	// A second process taking the scope over starts at 500 again.
	second := worstCaseProvider(t, dsn, PostgresOptions{})
	second.catchUpStart = 0
	second.evidenceSaveClock = clock.now
	at = at.Add(time.Minute)
	if got := catchUpSave(t, second, scope, key, "takeover", at); got != startCatchUpBatch {
		t.Fatalf("the new owner's first save caught up %d issues, want %d", got, startCatchUpBatch)
	}
}

// lockCheckpoint holds the scope's checkpoint row from a connection outside
// the provider until the returned release is called, so every save
// transaction of the scope waits on it.
func lockCheckpoint(t *testing.T, dsn, key string) (release func()) {
	t.Helper()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := admin.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(t.Context(), `SELECT 1 FROM kubernetes_evidence_scopes WHERE scope_key=$1 FOR UPDATE`, key); err != nil {
		t.Fatal(err)
	}
	released := false
	release = func() {
		if !released {
			released = true
			_ = tx.Rollback()
			_ = admin.Close()
		}
	}
	t.Cleanup(release)
	return release
}

// A capture already saved, such as the one a process offers again after it
// starts, is answered without a save transaction: it does not wait on the
// scope's checkpoint, which a save would lock.
func TestPostgresCaptureSavedBeforeOpensNoTransaction(t *testing.T) {
	dsn := worstCaseDatabase(t)
	p := worstCaseProvider(t, dsn, PostgresOptions{})
	p.evidenceSaveTimeout = 2 * time.Second
	scope := EvidenceScope{OrgID: "default", ClusterID: "saved-before", ClusterUID: "physical"}
	key, err := evidenceScopeKey(scope)
	if err != nil {
		t.Fatal(err)
	}
	batch := issueCapture(t, "c0", "", 0, time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond), 1, steadyIssues)
	if err = p.CommitEvidence(t.Context(), scope, batch); err != nil {
		t.Fatal(err)
	}
	lockCheckpoint(t, dsn, key)
	if err = p.CommitEvidence(t.Context(), scope, batch); err != nil {
		t.Fatalf("offering the saved capture again while its checkpoint is locked: %v", err)
	}
}

// A saved capture offered again is answered as a save would answer it: a
// producer whose lease or authority the save path refuses gets that refusal,
// and a capture prepared before the scope's history was deleted conflicts.
func TestPostgresCaptureSavedBeforeAnswersAsTheSaveWould(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	scope := EvidenceScope{OrgID: "default", ClusterID: "saved-before-refused", ClusterUID: "physical"}
	batch := issueCapture(t, "c0", "", 0, time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond), 1, steadyIssues)
	if err := p.CommitEvidence(t.Context(), scope, batch); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("history save refused")
	again := batch
	again.KeepLease = func(context.Context) ([]byte, error) { return nil, refused }
	if err := p.CommitEvidence(t.Context(), scope, again); !errors.Is(err, refused) {
		t.Fatalf("a refused producer offering a saved capture again got %v, want its refusal", err)
	}
	if err := p.DeleteEvidence(t.Context(), scope); err != nil {
		t.Fatal(err)
	}
	if err := p.CommitEvidence(t.Context(), scope, batch); !errors.Is(err, ErrEvidenceConflict) {
		t.Fatalf("a capture prepared before the history was deleted got %v, want a conflict", err)
	}
}

// A final that runs out of time before its catch-up read, here waiting for the
// scope's checkpoint, was not slowed by catching up: the catch-up batch stays
// and the final does not run again.
func TestPostgresTimeoutBeforeTheCatchUpReadKeepsTheBatch(t *testing.T) {
	dsn := worstCaseDatabase(t)
	p := worstCaseProvider(t, dsn, PostgresOptions{})
	p.catchUpStart = 0
	p.evidenceSaveTimeout = 2 * time.Second
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	scope, key := catchUpScope(t, p, "timeout-before-read", 3000, start)
	before := p.catchUpBatchFor(key)
	release := lockCheckpoint(t, dsn, key)
	cp, err := p.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	at := start.Add(time.Minute)
	batch := issueCapture(t, "c1", cp.ID, cp.Generation, at, 1, backlogKeys("live", 10))
	batch.CoveredThrough, batch.CaptureInterval = at, time.Minute
	transactions := 0
	batch.KeepLease = func(context.Context) ([]byte, error) {
		transactions++
		return nil, nil
	}
	if err = p.CommitEvidence(t.Context(), scope, batch); !evidenceSaveTimedOut(err) {
		t.Fatalf("a save waiting on a locked checkpoint answered %v, want a timeout", err)
	}
	release()
	// One final, and no retry.
	if transactions != 1 || p.catchUpBatchFor(key) != before {
		t.Fatalf("%d save transactions and a batch of %d after a timeout before the catch-up read, want 1 and the batch %d unchanged", transactions, p.catchUpBatchFor(key), before)
	}
}

// After a save of the scope times out while catching up, the batch stays at
// most half the size that timed out until the scope's backlog drains, however
// fast the smaller saves commit; the save that drains it lifts that ceiling,
// and the batch grows to the most again.
func TestPostgresCatchUpBatchStaysUnderTheTimedOutSizeUntilTheBacklogDrains(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	p.catchUpStart = 0
	limit := p.evidenceSaveLimit()
	// Every save commits inside a quarter of its limit: fast enough that,
	// without the ceiling, each one would double the batch.
	clock := &steppedSaveClock{at: time.Now(), step: limit / 5}
	p.evidenceSaveClock = clock.now
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	const backlog = 6000
	scope, key := catchUpScope(t, p, "ceiling", backlog, start)
	at := start
	finals := 0
	save := func(id string, timeOutFirst bool) int {
		t.Helper()
		finals = 0
		if timeOutFirst {
			p.evidenceChunkFault = func(_ context.Context, _ *sql.Tx, part, _ int) error {
				if part > 0 {
					return nil
				}
				finals++
				if finals == 1 {
					return context.DeadlineExceeded
				}
				return nil
			}
			defer func() { p.evidenceChunkFault = nil }()
		}
		at = at.Add(time.Minute)
		return catchUpSave(t, p, scope, key, id, at)
	}
	caught := 0
	for i, want := range []int{startCatchUpBatch, 2 * startCatchUpBatch} {
		got := save(fmt.Sprintf("grow-%d", i), false)
		if got != want {
			t.Fatalf("fast save %d caught up %d, want %d", i+1, got, want)
		}
		caught += got
	}
	if batch := p.catchUpBatchFor(key); batch != MaxCatchUpResolutionsPerSave {
		t.Fatalf("the batch is %d before the timeout, want %d", batch, MaxCatchUpResolutionsPerSave)
	}
	// The save at the most times out once and commits again at half.
	half := MaxCatchUpResolutionsPerSave / 2
	got := save("timed-out", true)
	if got != half || finals != 2 {
		t.Fatalf("the save that timed out caught up %d in %d finals, want %d in 2", got, finals, half)
	}
	caught += got
	// Fast saves while the backlog waits never grow past half.
	for i := 0; caught+half < backlog; i++ {
		got := save(fmt.Sprintf("held-%d", i), false)
		if got != half || p.catchUpBatchFor(key) != half {
			t.Fatalf("fast save %d after the timeout caught up %d and left a batch of %d, want %d and %d", i+1, got, p.catchUpBatchFor(key), half, half)
		}
		caught += got
	}
	// The save that drains the backlog lifts the ceiling.
	if got := save("drain", false); got != backlog-caught {
		t.Fatalf("the draining save caught up %d, want the %d left", got, backlog-caught)
	}
	if waiting := openCount(t, p, key, "gone"); waiting != 0 {
		t.Fatalf("%d backlog issues still wait after the draining save", waiting)
	}
	if batch := p.catchUpBatchFor(key); batch != MaxCatchUpResolutionsPerSave {
		t.Fatalf("after the drain the batch is %d, want it back at %d", batch, MaxCatchUpResolutionsPerSave)
	}
	if failed := timedOutSize(p, key); failed != 0 {
		t.Fatalf("after the drain the scope still remembers a batch of %d that timed out", failed)
	}
}

// timedOutSize is the smallest batch that timed out the scope remembers.
func timedOutSize(p *postgresProvider, key string) int {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return p.catchUpBatches[key].failedAt
}

// timeOutCatchUpAtTheMost grows a new scope's batch to the most with fast
// saves, then times out one save at the most, which commits again at half:
// the batch and its ceiling are then half the most. The timed-out save takes
// more than half the limit, so it is neither fast nor quick. It answers the
// issues caught up so far.
func timeOutCatchUpAtTheMost(t *testing.T, p *postgresProvider, clock *steppedSaveClock, scope EvidenceScope, key string, at *time.Time) int {
	t.Helper()
	limit := p.evidenceSaveLimit()
	caught := 0
	for i, want := range []int{startCatchUpBatch, 2 * startCatchUpBatch} {
		*at = at.Add(time.Minute)
		if got := catchUpSave(t, p, scope, key, fmt.Sprintf("grow-%d", i), *at); got != want {
			t.Fatalf("fast save %d caught up %d, want %d", i+1, got, want)
		}
		caught += want
	}
	finals := 0
	p.evidenceChunkFault = func(_ context.Context, _ *sql.Tx, part, _ int) error {
		if part > 0 {
			return nil
		}
		finals++
		if finals == 1 {
			return context.DeadlineExceeded
		}
		return nil
	}
	clock.saveTakes(3 * limit / 4)
	*at = at.Add(time.Minute)
	got := catchUpSave(t, p, scope, key, "timed-out", *at)
	p.evidenceChunkFault = nil
	clock.saveTakes(limit / 5)
	half := MaxCatchUpResolutionsPerSave / 2
	if got != half || finals != 2 || p.catchUpBatchFor(key) != half {
		t.Fatalf("the save that timed out caught up %d in %d finals and left a batch of %d, want %d in 2 and %d", got, finals, p.catchUpBatchFor(key), half, half)
	}
	return caught + got
}

// A save whose catch-up read runs and finds nothing waiting has drained the
// scope's backlog as surely as one that caught up the last issues: it lifts
// the ceiling a timeout set, so the next backlog grows the batch to the most
// again.
func TestPostgresCatchUpReadThatFindsNothingLiftsTheCeiling(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	p.catchUpStart = 0
	clock := &steppedSaveClock{at: time.Now(), step: p.evidenceSaveLimit() / 5}
	p.evidenceSaveClock = clock.now
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	scope, key := catchUpScope(t, p, "empty-read", 6000, start)
	at := start
	timeOutCatchUpAtTheMost(t, p, clock, scope, key, &at)
	half := MaxCatchUpResolutionsPerSave / 2
	// The rest of the backlog goes without this process catching it up.
	if _, err := p.db.ExecContext(t.Context(), `DELETE FROM kubernetes_evidence_issues WHERE scope_key=$1 AND closed_at IS NULL AND issue_key LIKE 'gone-%'`, key); err != nil {
		t.Fatal(err)
	}
	at = at.Add(time.Minute)
	if got := catchUpSave(t, p, scope, key, "empty", at); got != 0 {
		t.Fatalf("the save after the backlog went caught up %d, want 0", got)
	}
	// Its time says nothing about catching up, so the batch stays.
	if batch := p.catchUpBatchFor(key); batch != half {
		t.Fatalf("the empty catch-up read left a batch of %d, want %d", batch, half)
	}
	if failed := timedOutSize(p, key); failed != 0 {
		t.Fatalf("after the empty catch-up read the scope still remembers a batch of %d that timed out", failed)
	}
	// A new backlog: the first fast save catches up the batch, and with the
	// ceiling gone it doubles the batch to the most.
	seedOpenBacklog(t, p, key, "later", 6000, start.Add(-2*time.Hour))
	for i, want := range []int{half, MaxCatchUpResolutionsPerSave} {
		at = at.Add(time.Minute)
		if got := catchUpSave(t, p, scope, key, fmt.Sprintf("later-%d", i), at); got != want {
			t.Fatalf("save %d of the new backlog caught up %d, want %d", i+1, got, want)
		}
	}
}

// A scope whose backlog never drains does not lift its ceiling back to the
// size that timed out, however many saves in a row commit inside a quarter
// of the limit. An hour after its last timeout it forgets that size: the
// next quick save lifts the ceiling one step, and the batch grows to it.
// Before that, a save slower than a quarter of the limit starts the count of
// quick saves again.
func TestPostgresCatchUpCeilingLiftsAfterQuickSavesWhenTheBacklogNeverDrains(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	p.catchUpStart = 0
	limit := p.evidenceSaveLimit()
	clock := &steppedSaveClock{at: time.Now(), step: limit / 5}
	p.evidenceSaveClock = clock.now
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	const backlog = 40000
	scope, key := catchUpScope(t, p, "never-drains", backlog, start)
	at := start
	caught := timeOutCatchUpAtTheMost(t, p, clock, scope, key, &at)
	half := MaxCatchUpResolutionsPerSave / 2
	save := func(id string, want, batchAfter int) {
		t.Helper()
		at = at.Add(time.Minute)
		got := catchUpSave(t, p, scope, key, id, at)
		if got != want || p.catchUpBatchFor(key) != batchAfter {
			t.Fatalf("save %s caught up %d and left a batch of %d, want %d and %d", id, got, p.catchUpBatchFor(key), want, batchAfter)
		}
		caught += got
	}
	for i := range 3 * ceilingLiftSaves {
		save(fmt.Sprintf("quick-%d", i), half, half)
	}
	// An hour with no timeout, then a save fast but not inside a quarter:
	// the count starts again.
	clock.passes(timedOutSizeMemory)
	clock.saveTakes(limit / 3)
	save("fast", half, half)
	clock.saveTakes(limit / 5)
	for i := range ceilingLiftSaves - 1 {
		save(fmt.Sprintf("again-%d", i), half, half)
	}
	// The eighth quick save in a row lifts the ceiling one step, and the
	// batch grows to it.
	save("lift", half, MaxCatchUpResolutionsPerSave)
	save("lifted", MaxCatchUpResolutionsPerSave, MaxCatchUpResolutionsPerSave)
	if waiting := openCount(t, p, key, "gone"); waiting != backlog-caught || waiting == 0 {
		t.Fatalf("%d backlog issues wait, want the %d not caught up and more than none", waiting, backlog-caught)
	}
}

// After timeouts at the most and then at half the most in one drain, the
// scope remembers the smaller size: quick saves hold the batch at a quarter
// of the most and never lift it to half, though half is below the first size
// that timed out.
func TestPostgresCatchUpCeilingStaysBelowTheSmallestSizeThatTimedOut(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	p.catchUpStart = 0
	limit := p.evidenceSaveLimit()
	clock := &steppedSaveClock{at: time.Now(), step: limit / 5}
	p.evidenceSaveClock = clock.now
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	const backlog = 30000
	scope, key := catchUpScope(t, p, "smallest-timeout", backlog, start)
	at := start
	timeOutCatchUpAtTheMost(t, p, clock, scope, key, &at)
	half, quarter := MaxCatchUpResolutionsPerSave/2, MaxCatchUpResolutionsPerSave/4
	// A save at half times out once and commits again at a quarter.
	finals := 0
	p.evidenceChunkFault = func(_ context.Context, _ *sql.Tx, part, _ int) error {
		if part > 0 {
			return nil
		}
		finals++
		if finals == 1 {
			return context.DeadlineExceeded
		}
		return nil
	}
	clock.saveTakes(3 * limit / 4)
	at = at.Add(time.Minute)
	got := catchUpSave(t, p, scope, key, "timed-out-again", at)
	p.evidenceChunkFault = nil
	clock.saveTakes(limit / 5)
	if got != quarter || finals != 2 || p.catchUpBatchFor(key) != quarter {
		t.Fatalf("the second save that timed out caught up %d in %d finals and left a batch of %d, want %d in 2 and %d", got, finals, p.catchUpBatchFor(key), quarter, quarter)
	}
	for i := range 3 * ceilingLiftSaves {
		at = at.Add(time.Minute)
		got := catchUpSave(t, p, scope, key, fmt.Sprintf("quick-%d", i), at)
		if got != quarter || p.catchUpBatchFor(key) != quarter {
			t.Fatalf("quick save %d caught up %d and left a batch of %d, want %d and %d, never %d", i+1, got, p.catchUpBatchFor(key), quarter, quarter, half)
		}
	}
}

// A capture's final and its retries together stop at twice one save's time
// limit: here every final runs until its time is up, so after the first final
// and one retry no time is left for another, though the batch could still
// shrink.
func TestPostgresCatchUpRetriesStopAtTwiceTheSaveLimit(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	p.evidenceSaveTimeout = 2 * time.Second
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	scope, key := catchUpScope(t, p, "retry-budget", 3000, start)
	var mu sync.Mutex
	finals := 0
	p.evidenceChunkFault = func(ctx context.Context, _ *sql.Tx, part, _ int) error {
		if part > 0 {
			return nil
		}
		mu.Lock()
		finals++
		mu.Unlock()
		<-ctx.Done()
		return ctx.Err()
	}
	cp, err := p.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	at := start.Add(time.Minute)
	batch := issueCapture(t, "c1", cp.ID, cp.Generation, at, 1, backlogKeys("live", 10))
	batch.CoveredThrough, batch.CaptureInterval = at, time.Minute
	if err = p.CommitEvidence(t.Context(), scope, batch); !evidenceSaveTimedOut(err) {
		t.Fatalf("a save whose finals all run out of time answered %v, want a timeout", err)
	}
	p.evidenceChunkFault = nil
	mu.Lock()
	defer mu.Unlock()
	if finals != 2 || p.catchUpBatchFor(key) <= minCatchUpBatch {
		t.Fatalf("%d finals, batch %d; want 2 finals in twice the save limit, with the batch still above %d", finals, p.catchUpBatchFor(key), minCatchUpBatch)
	}
}
