package collect

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// These tests cover which replica reads a unit first once its failure
// streak reaches two while one replica is healthy and the other is
// failing: the healthy one reads it at the retry time and every rule
// change within a poll, whichever replica's pass goes first. They skip
// unless TEST_POSTGRES_DSN names an isolated database (harness.sh pgtest).

// sickRun is one run of two or three replicas over the hours measured, in
// which B is cut off from AWS and A is healthy.
type sickRun struct {
	// sick: B is cut off for the hours measured, from every AWS API but
	// spare ("" for none).
	sick  bool
	spare string
	// aFails: as B is cut off its reads of every unit fail (a forced
	// pass), and then, apart later (the same instant when zero), A's reads
	// of every unit fail once, a passing fault.
	aFails bool
	apart  time.Duration
	// aFailsOnRule: A's one failure is its first read of the network unit
	// after the first rule change, a passing fault; firstRule is how long
	// into the hours measured that change comes (10 minutes when zero).
	aFailsOnRule bool
	firstRule    time.Duration
	// aStalls: after B is cut off only the other replicas' passes run for
	// this long, as when A is inside a long read or cannot reach the
	// store. A never fails.
	aStalls time.Duration
	// restartB: this long into the hours measured B's process is replaced
	// by a new one (a new holder name), cut off the same way.
	restartB time.Duration
	// third: a third replica C, "healthy" or "sick" (cut off as B is).
	third string
	// unstoredA: the store takes none of the releases of A's one failed
	// pass (aFails), and every write after them.
	unstoredA bool
	// order of the passes on every tick: "mixed", "A first", "B first"
	// (with three replicas: B, C, A), or drawn at random from seed on
	// every tick ("random").
	order string
	seed  int64
}

// sickResult is what a sickRun measured over the hours that count.
type sickResult struct {
	// health counts the health unit's committed reads by any replica,
	// healthByA those of the healthy replicas (A, and C when healthy).
	health, healthByA int
	healthGap         time.Duration
	// onsetGap is the wait for the first read of the health unit after
	// the cut, laterGap the longest wait after that read.
	onsetGap, laterGap time.Duration
	// delays is how long after each rule change it was first read, -1 when
	// it never was.
	delays             []time.Duration
	refusedA, refusedB int64
	streak             int
	restarts           int
}

const sickHours = 6 * time.Hour

func runSick(t *testing.T, opts sickRun) sickResult {
	t.Helper()
	ctx := context.Background()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart().Add(-40 * time.Hour)}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	cutA, cutB := cutOff(a, "cloudtrail"), cutOff(b, opts.spare)
	sickCuts := []*awsCutOff{cutB}
	running := []*sharedReplica{a, b}
	network := []func() []unitCommit{watchCommits(a, database, networkUnit()), watchCommits(b, database, networkUnit())}
	healthy := []func() []unitCommit{watchCommits(a, database, healthUnit())}
	health := append([]func() []unitCommit{watchCommits(b, database, healthUnit())}, healthy...)
	if opts.third != "" {
		c := newSharedReplica(t, fake, scope, database, 0)
		cutC := cutOff(c, opts.spare)
		running = append(running, c)
		network = append(network, watchCommits(c, database, networkUnit()))
		commits := watchCommits(c, database, healthUnit())
		health = append(health, commits)
		if opts.third == "sick" {
			sickCuts = append(sickCuts, cutC)
		} else {
			healthy = append(healthy, commits)
		}
	}
	// onRule counts A's requests refused in its one failed read of the
	// rule change, which the hours measured otherwise hold to none.
	var armed bool
	var onRule int64
	if opts.aFailsOnRule {
		run := a.scheduler.syncUnits
		a.scheduler.syncUnits = func(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
			if armed && only[networkUnit().Key()] {
				armed = false
				before := cutA.refused.Load()
				cutA.on.Store(true)
				defer func() {
					cutA.on.Store(false)
					onRule += cutA.refused.Load() - before
				}()
			}
			return run(ctx, target, kinds, only)
		}
	}
	refusing := false
	if opts.unstoredA {
		a.scheduler.releaseUnits = func(ctx context.Context, account string, released []snapshot.UnitRelease) error {
			if refusing {
				return errors.New("connection refused")
			}
			return a.store.ReleaseUnits(ctx, account, a.scheduler.holder, released)
		}
	}
	runShared(database, time.Hour+time.Minute, nil, running...)
	for _, cut := range sickCuts {
		cut.on.Store(opts.sick)
	}
	if opts.aFails {
		b.scheduler.Trigger(productionAccount)
		b.scheduler.RunDue(ctx)
		database.Advance(opts.apart)
		refusing = opts.unstoredA
		failOnce(a, cutA)
		refusing = false
	}
	if opts.aStalls > 0 {
		passes(database, opts.aStalls, nil, running[1:]...)
	}
	from := database.Now()
	refusedA := cutA.refused.Load()
	var out sickResult
	var events []time.Time
	next := from.Add(10 * time.Minute)
	if opts.firstRule > 0 {
		next = from.Add(opts.firstRule)
	}
	var restartAt time.Time
	if opts.restartB > 0 {
		restartAt = from.Add(opts.restartB)
	}
	draw := rand.New(rand.NewSource(opts.seed))
	for tick := 0; database.Now().Before(from.Add(sickHours)); tick++ {
		order := append([]*sharedReplica(nil), running...)
		switch opts.order {
		case "A first":
		case "B first":
			order = append(order[1:], order[0])
		case "random":
			// Loops that each sleep a tick after their pass drift, so any
			// of them may ask first at a retry time.
			if len(running) == 2 {
				if draw.Intn(2) != 0 {
					order[0], order[1] = order[1], order[0]
				}
				break
			}
			for index, from := range draw.Perm(len(running)) {
				order[index] = running[from]
			}
		default:
			first := tick ^ tick>>3 ^ tick>>5
			for index := range running {
				order[index] = running[(first+index)%len(running)]
			}
		}
		for _, replica := range order {
			replica.scheduler.RunDue(ctx)
		}
		if !database.Now().Before(next) {
			armed = opts.aFailsOnRule && len(events) == 0
			events = append(events, database.Now())
			ruleChange(fake, database.Now())
			next = next.Add(30 * time.Minute)
		}
		out.streak = max(out.streak, sharedRecord(t, a, healthUnit()).Failure.Streak)
		if !restartAt.IsZero() && !database.Now().Before(restartAt) {
			// B's process is replaced: a new scheduler, so a new holder
			// name, on the same database, cut off as B was.
			replaced := newSharedReplica(t, fake, scope, database, 0)
			cut := cutOff(replaced, opts.spare)
			cut.on.Store(opts.sick)
			sickCuts = append(sickCuts, cut)
			network = append(network, watchCommits(replaced, database, networkUnit()))
			health = append(health, watchCommits(replaced, database, healthUnit()))
			running[1] = replaced
			out.restarts++
			restartAt = time.Time{}
		}
		database.Advance(sharedTick)
	}
	to := database.Now()
	var all, byHealthy []unitCommit
	for _, commits := range health {
		all = append(all, commits()...)
	}
	for _, commits := range healthy {
		byHealthy = append(byHealthy, commits()...)
	}
	out.health, out.healthByA = len(commitsFrom(all, from, false)), len(commitsFrom(byHealthy, from, false))
	out.healthGap = longestGap(commitsFrom(all, from, false), from, to)
	if reads := commitsFrom(all, from, false); len(reads) > 0 {
		first := slices.MinFunc(reads, func(x, y unitCommit) int { return x.at.Compare(y.at) }).at
		out.onsetGap, out.laterGap = first.Sub(from), longestGap(reads, first, to)
	} else {
		out.onsetGap, out.laterGap = to.Sub(from), to.Sub(from)
	}
	var reads [][]unitCommit
	for _, commits := range network {
		reads = append(reads, commits())
	}
	for _, at := range events {
		out.delays = append(out.delays, firstCommitAfter(at, reads...))
	}
	out.refusedA = cutA.refused.Load() - refusedA - onRule
	for _, cut := range sickCuts {
		out.refusedB += cut.refused.Load()
	}
	return out
}

// checkHealthyFirst holds a run with B failing to the bar of a healthy A:
// A reads the health unit at least 90% as often as when both are healthy
// (healthy reads), the health unit never waits more than two intervals,
// and every rule change is read within a poll.
func checkHealthyFirst(t *testing.T, got sickResult, healthy int) {
	t.Helper()
	t.Logf("over %s with B failing: health unit read %d times (by the healthy replicas %d; both healthy %d), longest wait %s; rule changes read after %v; longest health streak %d; refused requests A %d, failing replicas %d; B replaced %d times",
		sickHours, got.health, got.healthByA, healthy, got.healthGap, got.delays, got.streak, got.refusedA, got.refusedB, got.restarts)
	if got.refusedB == 0 || len(got.delays) == 0 {
		t.Fatal("B never failed a request or no rule changed: the test proves nothing")
	}
	if got.refusedA != 0 {
		t.Fatalf("A failed %d requests in the hours measured: the test needs A healthy", got.refusedA)
	}
	if got.healthByA*10 < healthy*9 {
		t.Errorf("the healthy replicas read the health unit %d times with B failing; %d with both healthy; want at least 90%%", got.healthByA, healthy)
	}
	if limit := 2*sharedTestIntervals.Health + sharedTick; got.healthGap > limit {
		t.Errorf("the health unit waited %s between reads; want at most two intervals of %s", got.healthGap, sharedTestIntervals.Health)
	}
	poll := sharedTestIntervals.Changes + time.Minute + sharedTick
	for index, delay := range got.delays {
		if delay < 0 || delay > poll {
			t.Errorf("rule change %d was read %s after it (-1: never); want within a poll, %s", index, delay, poll)
		}
	}
}

// healthyReads is how often the health unit is read over the hours
// measured with both replicas healthy, at the current intervals.
func healthyReads(t *testing.T) int {
	t.Helper()
	healthy := runSick(t, sickRun{order: "mixed"})
	if healthy.health == 0 {
		t.Fatal("with both replicas healthy the health unit was never read: the test proves nothing")
	}
	return healthy.health
}

// B is cut off for 6 hours and stays up; A is healthy. Before the hours
// measured, either A's reads failed once just as B was cut off, or A's
// passes did not run for 5 minutes while B's did, so the units' failure
// streaks reach two with a healthy replica running. A reads the health
// unit at least 90% as often as when both are healthy, it never waits more
// than two intervals, and every rule change is read within a poll.
func TestSharedReplicaHealthyReplicaReadsFirstAfterTwoFailures(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	healthy := healthyReads(t)
	for _, variant := range []struct {
		name string
		run  sickRun
	}{
		{"A failed once, B reaches CloudTrail, mixed", sickRun{sick: true, spare: "cloudtrail", aFails: true, order: "mixed"}},
		{"A failed once, B reaches CloudTrail, B first", sickRun{sick: true, spare: "cloudtrail", aFails: true, order: "B first"}},
		{"A stalled 5m, B reaches CloudTrail, B first", sickRun{sick: true, spare: "cloudtrail", aStalls: 5 * time.Minute, order: "B first"}},
		{"A failed once, B reaches no AWS API, B first", sickRun{sick: true, aFails: true, order: "B first"}},
	} {
		t.Run(variant.name, func(t *testing.T) {
			checkHealthyFirst(t, runSick(t, variant.run), healthy)
		})
	}
}

// The same history as above (A's reads failed once as B was cut off from
// all but CloudTrail), with the replica whose pass goes first drawn at
// random on every tick, at the test intervals and the production ones. The
// healthy replica wins every retry, not a coin toss.
func TestSharedReplicaHealthyReplicaReadsFirstInAnyOrder(t *testing.T) {
	kept := sharedTestIntervals
	defer func() { sharedTestIntervals = kept }()
	for _, intervals := range []struct {
		every Intervals
		seeds []int64
	}{
		{Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}, []int64{1, 2, 3, 4, 5, 6}},
		{Intervals{Inventory: 6 * time.Hour, Health: 10 * time.Minute, Changes: 5 * time.Minute}, []int64{1, 2, 3, 4}},
	} {
		sharedTestIntervals = intervals.every
		healthy := healthyReads(t)
		for _, seed := range intervals.seeds {
			t.Run(fmt.Sprintf("health %s seed %d", intervals.every.Health, seed), func(t *testing.T) {
				checkHealthyFirst(t, runSick(t, sickRun{sick: true, spare: "cloudtrail", aFails: true, order: "random", seed: seed}), healthy)
			})
		}
	}
}

// orderedRun is a pass order: fixed ("A first", "B first", "mixed") or
// drawn at random from seed on every tick.
type orderedRun struct {
	order string
	seed  int64
}

func (run orderedRun) String() string {
	if run.order == "random" {
		return fmt.Sprintf("random seed %d", run.seed)
	}
	return run.order
}

// B is cut off from all but CloudTrail; B's reads of every unit fail, and
// A's fail once a tick later. A minute into the hours measured B's process
// is replaced by a new one, still cut off: a new replica with no failures
// yet. Its first failures leave the healthy replica's reads within the bar.
func TestSharedReplicaReplacedFailingReplicaDoesNotDelayTheHealthyOne(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	healthy := healthyReads(t)
	for _, run := range []orderedRun{{order: "B first"}, {order: "mixed"}, {order: "random", seed: 1}, {order: "random", seed: 2}} {
		t.Run(run.String(), func(t *testing.T) {
			got := runSick(t, sickRun{sick: true, spare: "cloudtrail", aFails: true, apart: sharedTick, restartB: time.Minute, order: run.order, seed: run.seed})
			if got.restarts != 1 {
				t.Fatalf("B was replaced %d times; want once", got.restarts)
			}
			checkHealthyFirst(t, got, healthy)
		})
	}
}

// A's one failure is its read of a rule change, while B is cut off (from
// all but CloudTrail, or from every API): the healthy replica reads the
// change within a poll, whichever replica's pass goes first.
func TestSharedReplicaHealthyReplicaRereadsItsFailedChangeWithinAPoll(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	healthy := healthyReads(t)
	for _, variant := range []struct {
		spare string
		run   orderedRun
	}{
		{"cloudtrail", orderedRun{order: "B first"}},
		{"cloudtrail", orderedRun{order: "A first"}},
		{"cloudtrail", orderedRun{order: "mixed"}},
		{"cloudtrail", orderedRun{order: "random", seed: 1}},
		{"", orderedRun{order: "B first"}},
		{"", orderedRun{order: "A first"}},
	} {
		t.Run(fmt.Sprintf("B spares %q, %s", variant.spare, variant.run), func(t *testing.T) {
			checkHealthyFirst(t, runSick(t, sickRun{sick: true, spare: variant.spare, aFailsOnRule: true, order: variant.run.order, seed: variant.run.seed}), healthy)
		})
	}
}

// Three replicas, two of them cut off from all but CloudTrail: the healthy
// one reads the health unit at least 90% as often as when every replica is
// healthy, and reads every rule change within a poll, in random and fixed
// pass orders, with or without one passing failure of its own. Only its
// first read after the cut may wait up to three intervals, while the two
// failing replicas are not sick yet; after it no wait exceeds two.
func TestSharedReplicasTwoOfThreeFailingDoNotDelayTheHealthyOne(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	healthy := healthyReads(t)
	for _, variant := range []struct {
		aFails bool
		run    orderedRun
	}{
		{false, orderedRun{order: "random", seed: 1}},
		{false, orderedRun{order: "random", seed: 2}},
		{false, orderedRun{order: "B first"}},
		{false, orderedRun{order: "mixed"}},
		{true, orderedRun{order: "random", seed: 1}},
		{true, orderedRun{order: "B first"}},
	} {
		t.Run(fmt.Sprintf("A failed once %v, %s", variant.aFails, variant.run), func(t *testing.T) {
			got := runSick(t, sickRun{sick: true, spare: "cloudtrail", third: "sick", aFails: variant.aFails, apart: sharedTick, order: variant.run.order, seed: variant.run.seed})
			checkHealthyAfterOnset(t, got, healthy)
		})
	}
}

// A's one failed pass is not stored (the store refuses its releases) and
// it keeps off those units, but only until its next write to the store
// succeeds: a rule change a minute later is read within a poll while B is
// cut off.
func TestSharedReplicaUnstoredFailureHoldEndsAtTheNextStoredWrite(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	healthy := healthyReads(t)
	for _, run := range []orderedRun{{order: "mixed"}, {order: "B first"}} {
		t.Run(run.String(), func(t *testing.T) {
			got := runSick(t, sickRun{sick: true, spare: "cloudtrail", aFails: true, apart: sharedTick, unstoredA: true, firstRule: time.Minute,
				order: run.order, seed: run.seed})
			checkHealthyFirst(t, got, healthy)
		})
	}
}

// B reaches no AWS API for an hour while A is healthy. Once sick, B makes
// at most one attempt per recovery-probe interval, and every one of them
// is a single unit; once it reaches AWS again its next probe commits
// within five minutes and it claims as any healthy replica.
func TestSharedReplicaHealedReplicaResumesClaims(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart().Add(-40 * time.Hour)}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	cutB := cutOff(b, "")
	// attempts are B's passes that ran units other than the change feed,
	// with how many units each ran, and commits when B committed one.
	var mu sync.Mutex
	var attempts []time.Time
	var units []int
	var commits []time.Time
	run := b.scheduler.syncUnits
	b.scheduler.syncUnits = func(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
		at := database.Now()
		report, err := run(ctx, target, kinds, only)
		mu.Lock()
		defer mu.Unlock()
		ran := 0
		for _, unit := range report.Units {
			if unit.Unit.Service == snapshot.ChangeService || unit.Busy || unit.Deferred {
				continue
			}
			ran++
			if unit.Outcome == OutcomeCommitted {
				commits = append(commits, at)
			}
		}
		if ran > 0 {
			attempts, units = append(attempts, at), append(units, ran)
		}
		return report, err
	}
	runShared(database, time.Hour+time.Minute, nil, a, b)
	cutB.on.Store(true)
	cutAt := database.Now()
	runShared(database, time.Hour, nil, a, b)
	healedAt := database.Now()
	cutB.on.Store(false)
	runShared(database, 20*time.Minute, nil, a, b)

	mu.Lock()
	defer mu.Unlock()
	// B's first two failing passes make it sick; from then on it probes.
	var sickAttempts []time.Time
	failing := 0
	for index, at := range attempts {
		if at.Before(cutAt) || !at.Before(healedAt) {
			continue
		}
		failing++
		if failing > 2 {
			sickAttempts = append(sickAttempts, at)
			if units[index] != 1 {
				t.Errorf("sick B's attempt at %s ran %d units; want one, its probe", at.Sub(cutAt), units[index])
			}
		}
	}
	for index := 1; index < len(sickAttempts); index++ {
		if gap := sickAttempts[index].Sub(sickAttempts[index-1]); gap < 5*time.Minute {
			t.Errorf("sick B attempted again %s after its last probe; want at least 5m", gap)
		}
	}
	if len(sickAttempts) == 0 || len(sickAttempts) > 12 {
		t.Errorf("sick B attempted %d times in the hour; want between one and one per 5m", len(sickAttempts))
	}
	var after []time.Time
	for _, at := range commits {
		if !at.Before(healedAt) {
			after = append(after, at)
		}
	}
	if len(after) == 0 || after[0].Sub(healedAt) > 5*time.Minute {
		t.Fatalf("B's commits after it reached AWS again: %v; want the first within 5m of %s", after, healedAt)
	}
	if len(after) < 3 {
		t.Errorf("B committed %d reads in the 20m after it reached AWS again; want it claiming as a healthy replica", len(after))
	}
	t.Logf("sick B attempted %d times in the hour; it first committed %s after it reached AWS again, and %d times in 20m", len(sickAttempts), after[0].Sub(healedAt), len(after))
}

// checkHealthyAfterOnset holds a run to the bar of a healthy replica but
// for the onset: the first read after the cut may wait up to three
// intervals, every later wait at most two.
func checkHealthyAfterOnset(t *testing.T, got sickResult, healthy int) {
	t.Helper()
	t.Logf("onset: the first health read came %s after the cut; the longest wait after it %s", got.onsetGap, got.laterGap)
	onset := got
	onset.healthGap = got.laterGap
	checkHealthyFirst(t, onset, healthy)
	if limit := 3*sharedTestIntervals.Health + sharedTick; got.onsetGap > limit {
		t.Errorf("the first health read after the cut came %s after it; want at most three intervals of %s", got.onsetGap, sharedTestIntervals.Health)
	}
}
