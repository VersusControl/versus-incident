package collect

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// These tests cover how replicas sharing a database retry a unit after a
// failed read: the failure is kept in the unit's shared record, never by a
// replica, so an old failure of one replica never holds it off a unit
// later. They also cover how far back the change feed is scanned after a
// gap, and a restart whose first read of the shared records fails. They
// skip unless TEST_POSTGRES_DSN names an isolated database (harness.sh
// pgtest).

// failOnce makes every read of replica fail once on a forced pass, as a
// passing fault of its network does, and then lets its reads through.
func failOnce(replica *sharedReplica, cut *awsCutOff) {
	cut.on.Store(true)
	replica.scheduler.Trigger(productionAccount)
	replica.scheduler.RunDue(context.Background())
	cut.on.Store(false)
}

// passes runs the replicas' passes for duration, in the order given on
// every tick, calling each after every tick when set.
func passes(database *fakeClock, duration time.Duration, each func(), replicas ...*sharedReplica) {
	for end := database.Now().Add(duration); database.Now().Before(end); database.Advance(sharedTick) {
		for _, replica := range replicas {
			replica.scheduler.RunDue(context.Background())
		}
		if each != nil {
			each()
		}
	}
}

// commitsFrom are the commits at or after from, all or whole reads only.
func commitsFrom(commits []unitCommit, from time.Time, whole bool) []unitCommit {
	var out []unitCommit
	for _, commit := range commits {
		if !commit.at.Before(from) && (!whole || commit.whole) {
			out = append(out, commit)
		}
	}
	return out
}

// Replica A's reads fail for 20 minutes and A recovers; both replicas then
// read for 40 minutes, and B starts failing for 2 hours. A's old failures
// are behind it: A reads the health unit on its interval while B fails,
// with no gap over two intervals.
func TestSharedReplicaOldFailureDoesNotHoldARecoveredReplica(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	const sick = 2 * time.Hour
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart().Add(-10 * time.Hour)}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	cutA, cutB := cutOff(a, "cloudtrail"), cutOff(b, "cloudtrail")
	unit := healthUnit()
	byA, byB := watchCommits(a, database, unit), watchCommits(b, database, unit)
	runShared(database, time.Minute, nil, a, b)
	cutA.on.Store(true)
	runShared(database, 20*time.Minute, nil, a, b)
	cutA.on.Store(false)
	if cutA.refused.Load() == 0 {
		t.Fatal("A never failed a request: the test proves nothing")
	}
	runShared(database, 40*time.Minute, nil, a, b)
	cutB.on.Store(true)
	from := database.Now()
	runShared(database, sick, nil, a, b)
	to := database.Now()
	readsByA := len(commitsFrom(byA(), from, false))
	gap := longestGap(append(byA(), byB()...), from, to)
	t.Logf("B failing for %s after A's own outage: A read the health unit %d times, longest wait %s; B's refused requests %d", sick, readsByA, gap, cutB.refused.Load())
	if cutB.refused.Load() == 0 {
		t.Fatal("B never failed a request: the test proves nothing")
	}
	if limit := 2*sharedTestIntervals.Health + sharedTick; gap > limit {
		t.Errorf("the health unit waited %s between reads with A healthy and B failing; want at most two intervals of %s", gap, sharedTestIntervals.Health)
	}
	if want := int(sick/sharedTestIntervals.Health) * 9 / 10; readsByA < want {
		t.Errorf("A read the health unit %d times in %s with B failing; want at least %d", readsByA, sick, want)
	}
}

// failureRun is what one run of oldFailureThenSickReplica measured over
// the 6 hours B fails.
type failureRun struct {
	health, healthByA     int
	healthGap, networkGap time.Duration
	// delays is how long after each rule change it was first read, -1
	// when it never was.
	delays  []time.Duration
	refused int64
}

// oldFailureThenSickReplica: A's reads of every unit fail once and A
// recovers at once (stale); an hour later B reaches CloudTrail but no
// other AWS API for 6 hours and stays up (sick). A security group rule
// changes every 30 minutes. order is how the replicas take turns: mixed,
// A first or B first on every tick.
func oldFailureThenSickReplica(t *testing.T, stale, sick bool, order string) failureRun {
	t.Helper()
	const run = 6 * time.Hour
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart().Add(-40 * time.Hour)}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	cutA, cutB := cutOff(a, "cloudtrail"), cutOff(b, "cloudtrail")
	networkA, networkB := watchCommits(a, database, networkUnit()), watchCommits(b, database, networkUnit())
	healthA, healthB := watchCommits(a, database, healthUnit()), watchCommits(b, database, healthUnit())
	runShared(database, time.Minute, nil, a, b)
	if stale {
		failOnce(a, cutA)
	}
	runShared(database, time.Hour, nil, a, b)
	cutB.on.Store(sick)
	from := database.Now()
	var events []time.Time
	next := from.Add(10 * time.Minute)
	each := func() {
		if !database.Now().Before(next) {
			events = append(events, database.Now())
			ruleChange(fake, database.Now())
			next = next.Add(30 * time.Minute)
		}
	}
	switch order {
	case "A first":
		passes(database, run, each, a, b)
	case "B first":
		passes(database, run, each, b, a)
	default:
		runShared(database, run, each, a, b)
	}
	to := database.Now()
	var out failureRun
	health := commitsFrom(append(healthA(), healthB()...), from, false)
	out.health, out.healthByA = len(health), len(commitsFrom(healthA(), from, false))
	out.healthGap = longestGap(health, from, to)
	out.networkGap = longestGap(append(networkA(), networkB()...), from, to)
	for _, at := range events {
		out.delays = append(out.delays, firstCommitAfter(at, networkA(), networkB()))
	}
	out.refused = cutB.refused.Load()
	return out
}

// A's reads failed once an hour before B starts failing for 6 hours, and A
// is healthy throughout. Every rule change is read as soon as when B stays
// healthy (within a poll), A reads the health unit at least 90% as often,
// and neither unit waits more than two intervals, whichever replica's pass
// goes first.
func TestSharedReplicaOldFailureThenSickReplica(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	// The same history with B healthy: A's one failure moves when the
	// change feed is polled, and so how soon after each change it is.
	healthy := oldFailureThenSickReplica(t, true, false, "mixed")
	if len(healthy.delays) == 0 || slices.Min(healthy.delays) < 0 {
		t.Fatalf("with both replicas healthy the rule changes were read after %v (-1: never): the test proves nothing", healthy.delays)
	}
	slowest := slices.Max(healthy.delays)
	for _, order := range []string{"mixed", "A first", "B first"} {
		t.Run(order, func(t *testing.T) {
			got := oldFailureThenSickReplica(t, true, true, order)
			t.Logf("over 6h with B failing: health unit read %d times (by A %d; both healthy %d), longest wait %s; network unit longest wait between whole reads %s; rule changes read after %v (both healthy %v)",
				got.health, got.healthByA, healthy.health, got.healthGap, got.networkGap, got.delays, healthy.delays)
			// With A's pass first on every tick A claims every due unit
			// before B asks, so B may never fail: that order checks that
			// A's own old failure does not hold it off.
			if order != "A first" && got.refused == 0 || len(got.delays) == 0 {
				t.Fatal("B never failed a request or no rule changed: the test proves nothing")
			}
			for index, delay := range got.delays {
				if delay < 0 || delay > slowest+sharedTick {
					t.Errorf("rule change %d was read %s after it with B failing (-1: never); with both healthy every change is read within %s", index, delay, slowest)
				}
			}
			if got.healthByA*10 < healthy.health*9 {
				t.Errorf("A read the health unit %d times with B failing; %d with both healthy; want at least 90%%", got.healthByA, healthy.health)
			}
			if limit := 2*sharedTestIntervals.Health + sharedTick; got.healthGap > limit {
				t.Errorf("the health unit waited %s between reads; want at most two intervals of %s", got.healthGap, sharedTestIntervals.Health)
			}
			if limit := 2*sharedTestIntervals.Inventory + sharedTick; got.networkGap > limit {
				t.Errorf("the network unit waited %s between whole reads; want at most two intervals of %s", got.networkGap, sharedTestIntervals.Inventory)
			}
		})
	}
}

// B's reads fail once and B recovers at once; A then reads the units for
// an hour and stops. A rule is opened with B alone: B reads it within a
// poll, its old failure notwithstanding.
func TestSharedReplicaSurvivorReadsAChangeAfterItsOldFailure(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 6 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart().Add(-40 * time.Hour)}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	cutB := cutOff(b, "cloudtrail")
	unit := networkUnit()
	byA, byB := watchCommits(a, database, unit), watchCommits(b, database, unit)
	runShared(database, time.Minute, nil, a, b)
	failOnce(b, cutB)
	if cutB.refused.Load() == 0 {
		t.Fatal("B never failed a request: the test proves nothing")
	}
	runShared(database, time.Hour, nil, a, b)
	if len(byA()) == 0 {
		t.Fatal("A never read the network unit after B's failure: the test proves nothing")
	}
	openedAt := database.Now()
	ruleChange(fake, openedAt)
	passes(database, sharedTestIntervals.Changes+2*sharedTick, nil, b)
	read := firstCommitAfter(openedAt.Add(-time.Nanosecond), byA(), byB())
	if read < 0 || read > sharedTestIntervals.Changes+sharedTick {
		t.Fatalf("with B alone the rule change was read %s after it opened (-1: not within %s); want within a poll of %s",
			read, sharedTestIntervals.Changes+2*sharedTick, sharedTestIntervals.Changes)
	}
}

// Both replicas are healthy; A's reads failed once an hour earlier. B's
// reads fail once and B recovers at once, and a rule is opened a minute
// later. It is read within a poll and two passes.
func TestSharedReplicaChangeAfterAPassingFailureIsReadWithinAPoll(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 6 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart().Add(-40 * time.Hour)}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	cutA, cutB := cutOff(a, "cloudtrail"), cutOff(b, "cloudtrail")
	unit := networkUnit()
	byA, byB := watchCommits(a, database, unit), watchCommits(b, database, unit)
	runShared(database, time.Minute, nil, a, b)
	failOnce(a, cutA)
	runShared(database, time.Hour, nil, a, b)
	failOnce(b, cutB)
	if cutA.refused.Load() == 0 || cutB.refused.Load() == 0 {
		t.Fatal("a replica never failed a request: the test proves nothing")
	}
	passes(database, time.Minute, nil, b, a)
	openedAt := database.Now()
	ruleChange(fake, openedAt)
	limit := sharedTestIntervals.Changes + 2*sharedTick
	passes(database, limit+sharedTick, nil, b, a)
	if read := firstCommitAfter(openedAt.Add(-time.Nanosecond), byA(), byB()); read < 0 || read > limit {
		t.Fatalf("the rule change was read %s after it opened (-1: not within %s); want within a poll of %s and two passes",
			read, limit+sharedTick, sharedTestIntervals.Changes)
	}
}

// The one replica stays up while its passes do not run for 1 h 55 min, a
// gap shorter than the scan reads back. A rule opened 20 minutes before the
// gap began is delivered by CloudTrail after the last poll before it. The
// first scan after the gap reads back far enough, and the network unit is
// read on the first pass.
func TestSharedReplicaReadsALateEventAfterAGapShorterThanTheScan(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 6 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	const gap = 115 * time.Minute
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart().Add(-60 * time.Hour)}
	fake.SetClock(database.Now)
	a := newSharedReplica(t, fake, replicaOrg(), database, 0)
	runShared(database, 30*time.Minute, nil, a)
	// Delivered late: the polls before the gap did not hold it.
	ruleChange(fake, database.Now().Add(-20*time.Minute))
	database.Advance(gap)
	commits := watchCommits(a, database, networkUnit())
	resumedAt := database.Now()
	runShared(database, sharedTestIntervals.Changes, nil, a)
	if read := firstCommitAfter(resumedAt.Add(-time.Nanosecond), commits()); read < 0 || read > sharedTick {
		t.Fatalf("the network unit was read %s after the passes resumed (-1: not within %s); the rule opened 20m before a %s gap; want on the first pass",
			read, sharedTestIntervals.Changes, gap)
	}
}

// A replica restarts after a rule was opened while it was down, and its
// first read of the shared unit records fails. The scan after a start does
// not count as done without them: it runs again on the next pass, and the
// network unit is read within a poll, not at its next cadence read.
func TestSharedReplicaRetriesTheRestartScanWhenTheSharedRecordsFail(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 6 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart().Add(-12 * time.Hour)}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	first := newSharedReplica(t, fake, scope, database, 0)
	runShared(database, 6*time.Minute, nil, first)
	database.Advance(3 * time.Minute)
	openedAt := database.Now()
	ruleChange(fake, openedAt)
	database.Advance(3 * time.Minute)
	restarted := newSharedReplica(t, fake, scope, database, 0)
	failed := 0
	restarted.scheduler.unitRecords = func(ctx context.Context, account string) ([]snapshot.UnitRecord, error) {
		if failed == 0 {
			failed++
			return nil, errors.New("connection reset by peer")
		}
		return restarted.store.UnitRecords(ctx, account)
	}
	commits := watchCommits(restarted, database, networkUnit())
	restartedAt := database.Now()
	runShared(database, sharedTestIntervals.Changes, nil, restarted)
	if failed == 0 {
		t.Fatal("the first read of the shared records did not fail: the test proves nothing")
	}
	if read := firstCommitAfter(restartedAt.Add(-time.Nanosecond), commits()); read < 0 {
		t.Fatalf("the network unit was not read in the first %s after the restart; the rule opened %s before it",
			sharedTestIntervals.Changes, restartedAt.Sub(openedAt))
	}
}

// Every replica is cut off from AWS but CloudTrail for 4 hours while a
// security group rule changes every 30 minutes, so the network unit always
// has a change to read. Two or three replicas together send no more failing
// requests than a quarter more than one alone: the change a failed attempt
// was to read waits for the retry with it, on every replica. Between them
// they try the network unit at most once per retry wait (15 minutes, the
// shortest it has) and once per rule change, plus the first attempt.
func TestSharedReplicasAllFailingWithAChangePendingDoNotDoubleTheCalls(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	const run = 4 * time.Hour
	changes := 0
	refused := func(replicas int) (int64, int) {
		changes = 0
		fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
		database := &fakeClock{now: sharedStart().Add(-6 * time.Hour)}
		fake.SetClock(database.Now)
		scope := replicaOrg()
		var running []*sharedReplica
		var cuts []*awsCutOff
		for range replicas {
			replica := newSharedReplica(t, fake, scope, database, 0)
			running = append(running, replica)
			cuts = append(cuts, cutOff(replica, "cloudtrail"))
		}
		runShared(database, time.Minute, nil, running...)
		for _, cut := range cuts {
			cut.on.Store(true)
		}
		from := database.Now()
		next := from.Add(10 * time.Minute)
		runShared(database, run, func() {
			if !database.Now().Before(next) {
				ruleChange(fake, database.Now())
				changes++
				next = next.Add(30 * time.Minute)
			}
		}, running...)
		total := int64(0)
		for _, cut := range cuts {
			total += cut.refused.Load()
		}
		attempts := 0
		for _, replica := range running {
			for _, at := range replica.readsOf(networkUnit().Key()) {
				if !at.Before(from) {
					attempts++
				}
			}
		}
		return total, attempts
	}
	alone, aloneNetwork := refused(1)
	together, togetherNetwork := refused(2)
	t.Logf("failing requests over %s with a rule change every 30m: one replica %d (network unit attempts %d), two replicas %d (%d)", run, alone, aloneNetwork, together, togetherNetwork)
	if alone == 0 {
		t.Fatal("no request failed: the test proves nothing")
	}
	if together*4 > alone*5 {
		t.Errorf("two failing replicas sent %d failing requests in %s, one alone %d: want at most a quarter more", together, run, alone)
	}
	if limit := int(run/FeedFallbackInterval) + 1 + changes; togetherNetwork > limit || aloneNetwork > limit {
		t.Errorf("the network unit was tried %d times by two failing replicas and %d by one in %s with %d rule changes; want at most %d, one per 15-minute retry wait and one per change",
			togetherNetwork, aloneNetwork, run, changes, limit)
	}
	three, threeNetwork := refused(3)
	t.Logf("three replicas: %d failing requests (network unit attempts %d)", three, threeNetwork)
	if three*4 > alone*5 {
		t.Errorf("three failing replicas sent %d failing requests in %s, one alone %d: want at most a quarter more", three, run, alone)
	}
	if limit := int(run/FeedFallbackInterval) + 1 + changes; threeNetwork > limit {
		t.Errorf("the network unit was tried %d times by three failing replicas in %s with %d rule changes; want at most %d, one per 15-minute retry wait and one per change",
			threeNetwork, run, changes, limit)
	}
}

// B's whole attempt of the network unit fails. A then re-reads a change on
// it, and its read of the named resources commits. Only a committed whole
// read clears a unit's failures: B's failure and its retry time stay, in
// the store and in A's own record of the unit, so B still waits for its
// retry time.
func TestSharedReplicaNamedReReadKeepsTheFailure(t *testing.T) {
	ctx := context.Background()
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	runShared(database, time.Minute, nil, a, b)
	unit := networkUnit()
	intervals := sharedTestIntervals.Effective()
	b.scheduler.guardPass(ctx, productionAccount)
	forced := map[string]claimWhy{unit.Key(): {every: sharedTestIntervals.Inventory, force: true}}
	claimed := b.scheduler.claimDue(ctx, productionAccount, map[string]bool{unit.Key(): true}, forced, database.Now())
	if len(claimed) != 1 {
		t.Fatalf("B claimed %d units; want the network unit", len(claimed))
	}
	b.scheduler.releaseClaims(productionAccount, claimed, forced, intervals, Report{Units: []UnitReport{{Unit: unit, Outcome: OutcomeKept}}})
	failed := sharedRecord(t, a, unit)
	if failed.Failure.Streak != 1 || failed.Failure.By != b.scheduler.holder || !failed.Retry {
		t.Fatalf("after B's failed attempt: %+v; want B's one failure and a retry", failed)
	}
	database.Advance(sharedTick)
	a.scheduler.guardPass(ctx, productionAccount)
	change := map[string]claimWhy{unit.Key(): {every: sharedTestIntervals.Inventory, changed: sharedTick}}
	claimed = a.scheduler.claimDue(ctx, productionAccount, map[string]bool{unit.Key(): true}, change, database.Now())
	if len(claimed) != 1 {
		t.Fatalf("A's change re-read after B's one failure: claimed %d units; want the network unit", len(claimed))
	}
	named := Report{Units: []UnitReport{{Unit: unit, Outcome: OutcomeCommitted, Named: 1}}}
	a.scheduler.releaseClaims(productionAccount, claimed, change, intervals, named)
	if state := stateOf(a, unit); !state.shared.pending() || state.shared.streak != 1 {
		t.Fatalf("A's record of the unit after its committed named re-read: %+v; want B's failure and its retry kept", state.shared)
	}
	a.scheduler.note(named, intervals, database.Now())
	if state := stateOf(a, unit); !state.shared.pending() || state.shared.streak != 1 {
		t.Fatalf("A's record of the unit after noting its committed named re-read: %+v; want B's failure and its retry kept", state.shared)
	}
	if got := sharedRecord(t, a, unit); got.Failure.Streak != 1 || got.Failure.By != b.scheduler.holder || !got.Retry || got.RetryIn > failed.RetryIn {
		t.Fatalf("the shared record after A's committed named re-read: %+v; want B's one failure and its retry kept", got)
	}
	database.Advance(sharedTick)
	b.scheduler.guardPass(ctx, productionAccount)
	every := map[string]claimWhy{unit.Key(): {every: sharedTestIntervals.Inventory}}
	if claimed := b.scheduler.claimDue(ctx, productionAccount, map[string]bool{unit.Key(): true}, every, database.Now()); len(claimed) != 0 {
		t.Fatal("B claimed the unit before its retry time, after A's committed named re-read; want refused")
	}
}

// A replica's reads fail; the store records the first failed attempt of
// every unit and then refuses the replica's own records (its releases and
// the mark of its passes). The shared record keeps that first failure,
// whose retry time passes, yet the replica keeps off each unit for the
// backoff of one failure, capped at the unit's interval and 15 minutes,
// rather than trying it again on every pass. The first of its records the
// store takes again ends the hold: the unit is tried on that pass.
func TestSharedReplicaKeepsOffAUnitWhoseFailureWasNotStored(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	const run = time.Hour
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart().Add(-4 * time.Hour)}
	fake.SetClock(database.Now)
	a := newSharedReplica(t, fake, replicaOrg(), database, 0)
	runShared(database, time.Minute, nil, a)
	cut := cutOff(a, "cloudtrail")
	refusing, refusedReleases := false, 0
	a.scheduler.releaseUnits = func(ctx context.Context, account string, released []snapshot.UnitRelease) error {
		if !refusing {
			return a.store.ReleaseUnits(ctx, account, a.scheduler.holder, released)
		}
		refusedReleases++
		return errors.New("connection refused")
	}
	a.scheduler.seeHolderAt = func(ctx context.Context, account string, pass bool) error {
		if !refusing {
			return a.store.SeeHolder(ctx, account, a.scheduler.holder, pass)
		}
		return errors.New("connection refused")
	}
	failOnce(a, cut)
	cut.on.Store(true)
	if got := sharedRecord(t, a, healthUnit()); got.Failure.Streak != 1 || !got.Retry {
		t.Fatalf("the health unit's first failed attempt was not stored: %+v", got)
	}
	refusing = true
	from := database.Now()
	runShared(database, run, nil, a)
	count := func(unit model.Unit) int {
		attempts := 0
		for _, at := range a.readsOf(unit.Key()) {
			if !at.Before(from) {
				attempts++
			}
		}
		return attempts
	}
	network, health := count(networkUnit()), count(healthUnit())
	t.Logf("over %s with every read failing and every release refused: network unit attempts %d, health unit %d; releases refused %d", run, network, health, refusedReleases)
	if refusedReleases == 0 || cut.refused.Load() == 0 {
		t.Fatal("no release was refused or no request failed: the test proves nothing")
	}
	if limit := int(run/FeedFallbackInterval) + 1; network > limit {
		t.Errorf("the network unit was tried %d times in %s; want at most %d, one per 15 minutes", network, run, limit)
	}
	if limit := int(run/sharedTestIntervals.Health) + 1; health > limit {
		t.Errorf("the health unit was tried %d times in %s; want at most %d, one per interval of %s", health, run, limit, sharedTestIntervals.Health)
	}
	// The store takes the replica's records again: its next pass ends the
	// hold, and it tries the network unit on that pass. Passes run on until
	// the unit is held, at most one hold of 15 minutes.
	for end := database.Now().Add(sharedRetryCap + sharedTick); !database.Now().Before(stateOf(a, networkUnit()).unstoredUntil); {
		if !database.Now().Before(end) {
			t.Fatal("the network unit was never held after a failure the store did not take: the test proves nothing")
		}
		database.Advance(sharedTick)
		a.scheduler.RunDue(context.Background())
	}
	database.Advance(sharedTick)
	refusing = false
	before := count(networkUnit())
	a.scheduler.RunDue(context.Background())
	if got := count(networkUnit()); got != before+1 {
		t.Errorf("the network unit was tried %d times on the first pass the store took again; want once", got-before)
	}
}

// B is cut off and sick after two failed passes while A runs. B's recovery
// probe is never the change feed, whose read says nothing of B's reach;
// and when the probe of another unit fails, B releases it as a probe: the
// unit's shared failure record, and B's own copy of it, stay as they were.
func TestSharedReplicaSickReplicaProbesAUnitAndLeavesItsRecord(t *testing.T) {
	ctx := context.Background()
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	runShared(database, time.Minute, nil, a, b)
	cut := cutOff(b, "")
	cut.on.Store(true)
	// Two forced passes of B fail: B is sick.
	for range 2 {
		a.scheduler.seeHolder(ctx, productionAccount, true)
		b.scheduler.Trigger(productionAccount)
		b.scheduler.RunDue(ctx)
		database.Advance(sharedTick)
	}
	database.Advance(5 * time.Minute)
	a.scheduler.seeHolder(ctx, productionAccount, true)
	b.scheduler.seeHolder(ctx, productionAccount, true)
	b.scheduler.guardPass(ctx, productionAccount)
	feed := model.Unit{Account: productionAccount, Region: testRegion, Service: snapshot.ChangeService}
	forced := func(unit model.Unit) map[string]claimWhy {
		return map[string]claimWhy{unit.Key(): {every: sharedTestIntervals.Changes, force: true}}
	}
	if claimed := b.scheduler.claimDue(ctx, productionAccount, map[string]bool{feed.Key(): true}, forced(feed), database.Now()); len(claimed) != 0 {
		t.Fatal("sick B was granted the change feed as its recovery probe; want refused")
	}
	unit := networkUnit()
	before := sharedRecord(t, a, unit)
	why := forced(unit)
	claimed := b.scheduler.claimDue(ctx, productionAccount, map[string]bool{unit.Key(): true}, why, database.Now())
	if len(claimed) != 1 || !why[unit.Key()].probe {
		t.Fatalf("sick B's claim ProbeEvery after its last failure: claimed %d, probe %v; want the network unit, as its probe", len(claimed), why[unit.Key()].probe)
	}
	local := stateOf(b, unit).shared
	b.scheduler.releaseClaims(productionAccount, claimed, why, sharedTestIntervals.Effective(), Report{Units: []UnitReport{{Unit: unit, Outcome: OutcomeKept}}})
	after := sharedRecord(t, a, unit)
	if after.Failure.Streak != before.Failure.Streak || after.Failure.By != before.Failure.By || after.Retry != before.Retry {
		t.Fatalf("the network unit's record after B's failed probe: %+v; want it as before, %+v", after.Failure, before.Failure)
	}
	if got := stateOf(b, unit).shared; got.streak != local.streak || got.mine != local.mine || !got.retryAt.Equal(local.retryAt) {
		t.Fatalf("B's own copy of the record after its failed probe: %+v; want it as before, %+v", got, local)
	}
}

// A is healthy but slow: each of its passes takes 40 s, or 2 min, longer
// than the 30 s a replica stays running after it was last marked. Its
// heartbeat marks it on every tick beside its passes, so it stays running
// for B, which is cut off and sick after two failed passes: over the next
// hour B makes no failed attempt but its recovery probes, one per 5
// minutes at most, and A keeps reading.
func TestSharedReplicaSlowHealthyPassKeepsTheSickReplicaOff(t *testing.T) {
	for _, cycle := range []time.Duration{40 * time.Second, 2 * time.Minute} {
		t.Run(cycle.String(), func(t *testing.T) {
			ctx := context.Background()
			fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
			database := &fakeClock{now: sharedStart().Add(-40 * time.Hour)}
			fake.SetClock(database.Now)
			scope := replicaOrg()
			a := newSharedReplica(t, fake, scope, database, 0)
			b := newSharedReplica(t, fake, scope, database, 0)
			cut := cutOff(b, "")
			healthA := watchCommits(a, database, healthUnit())
			var failedAttempts, probes atomic.Int64
			b.scheduler.releaseUnits = func(ctx context.Context, account string, released []snapshot.UnitRelease) error {
				for _, unit := range released {
					switch {
					case unit.Probe:
						probes.Add(1)
					case unit.RetryAfter > 0:
						failedAttempts.Add(1)
					}
				}
				return b.store.ReleaseUnits(ctx, account, b.scheduler.holder, released)
			}
			runShared(database, time.Hour+time.Minute, nil, a, b)
			// B is cut off, and two forced passes of it fail: B is sick.
			cut.on.Store(true)
			for range 2 {
				a.scheduler.RunDue(ctx)
				b.scheduler.Trigger(productionAccount)
				b.scheduler.RunDue(ctx)
				database.Advance(sharedTick)
			}
			if failedAttempts.Load() == 0 {
				t.Fatal("B's forced passes made no failed attempt: B is not sick, and the test proves nothing")
			}
			failedAttempts.Store(0)
			probes.Store(0)
			from, refused := database.Now(), cut.refused.Load()
			every := int(cycle / sharedTick)
			// Each tick both heartbeats run, then B's pass, then A's when
			// its last one has ended: B passes while A's pass runs, the
			// whole of it, its last tick included.
			for tick := 1; database.Now().Before(from.Add(time.Hour)); tick++ {
				a.scheduler.heartbeat(ctx)
				b.scheduler.heartbeat(ctx)
				b.scheduler.RunDue(ctx)
				if tick%every == 0 {
					a.scheduler.RunDue(ctx)
				}
				database.Advance(sharedTick)
			}
			commits := len(commitsFrom(healthA(), from, true))
			t.Logf("A's pass every %s: B's failed attempts outside its probes %d, probes %d, B's refused requests %d; A's whole health reads %d",
				cycle, failedAttempts.Load(), probes.Load(), cut.refused.Load()-refused, commits)
			if cut.refused.Load() == refused {
				t.Fatal("B sent no request in the hour: the test proves nothing")
			}
			if got := failedAttempts.Load(); got != 0 {
				t.Errorf("B made %d failed attempts outside its recovery probes beside A, whose pass takes %s; want 0", got, cycle)
			}
			if limit := int64(time.Hour/(5*time.Minute)) + 1; probes.Load() > limit {
				t.Errorf("B made %d recovery probes in an hour; want at most %d, one per 5 minutes", probes.Load(), limit)
			}
			if commits == 0 {
				t.Error("A read the health unit whole no time in the hour")
			}
		})
	}
}
