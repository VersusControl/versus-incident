package collect

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// These tests cover what the replicas sharing a database do when a read
// does not commit, after a restart, after a failed scan of the change feed,
// and when a read loses its claims. They skip unless TEST_POSTGRES_DSN
// names an isolated database (harness.sh pgtest).

// awsCutOff fails every AWS request of one replica, apart from the hosts
// it spares, as a fault of that replica's own network or credentials does.
// refused counts the requests it failed.
type awsCutOff struct {
	next    aws.HTTPClient
	on      atomic.Bool
	spare   string
	refused atomic.Int64
}

func (cut *awsCutOff) Do(request *http.Request) (*http.Response, error) {
	if cut.on.Load() && (cut.spare == "" || !strings.Contains(request.URL.Host, cut.spare)) {
		cut.refused.Add(1)
		return nil, errors.New("dial tcp: i/o timeout")
	}
	return cut.next.Do(request)
}

func cutOff(replica *sharedReplica, spare string) *awsCutOff {
	cut := &awsCutOff{next: replica.scheduler.collector.httpClient, spare: spare}
	replica.scheduler.collector.httpClient = cut
	return cut
}

// networkUnit is the unit that reads security groups.
func networkUnit() model.Unit {
	return model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
}

// unitCommit is a committed read of a unit: when its run started on the
// database clock, and whether it read the unit whole.
type unitCommit struct {
	at    time.Time
	whole bool
}

// watchCommits records every committed read of unit by replica.
func watchCommits(replica *sharedReplica, database *fakeClock, unit model.Unit) func() []unitCommit {
	var mu sync.Mutex
	var commits []unitCommit
	run := replica.scheduler.syncUnits
	replica.scheduler.syncUnits = func(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
		at := database.Now()
		report, err := run(ctx, target, kinds, only)
		mu.Lock()
		defer mu.Unlock()
		for _, read := range report.Units {
			if read.Unit.Key() == unit.Key() && read.Outcome == OutcomeCommitted && !read.Busy && !read.Deferred {
				commits = append(commits, unitCommit{at: at, whole: read.Named == 0})
			}
		}
		return report, err
	}
	return func() []unitCommit {
		mu.Lock()
		defer mu.Unlock()
		return append([]unitCommit(nil), commits...)
	}
}

func ruleChange(fake *fakeaws.Server, at time.Time) {
	fake.AddEvent(fakeaws.Event{Account: productionAccount, Region: testRegion, Name: "AuthorizeSecurityGroupIngress", Source: "ec2.amazonaws.com",
		At: at, Principal: "arn:aws:iam::" + productionAccount + ":user/operator"})
}

// firstCommitAfter is how long after at the first committed read of the
// unit started, by any replica; -1 when none did.
func firstCommitAfter(at time.Time, commits ...[]unitCommit) time.Duration {
	first := time.Duration(-1)
	for _, list := range commits {
		for _, commit := range list {
			if commit.at.After(at) && (first < 0 || commit.at.Sub(at) < first) {
				first = commit.at.Sub(at)
			}
		}
	}
	return first
}

func stateOf(replica *sharedReplica, unit model.Unit) unitState {
	replica.scheduler.mu.Lock()
	defer replica.scheduler.mu.Unlock()
	if state := replica.scheduler.units[unit.Key()]; state != nil {
		return *state
	}
	return unitState{}
}

func sharedRecord(t *testing.T, replica *sharedReplica, unit model.Unit) snapshot.UnitRecord {
	t.Helper()
	records, err := replica.store.UnitRecords(context.Background(), unit.Account)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.Unit.Key() == unit.Key() {
			return record
		}
	}
	return snapshot.UnitRecord{Unit: unit}
}

// Replica B reaches CloudTrail but no other AWS API and stays up; A is
// healthy. A security group rule changes every 30 minutes, stored by
// whichever replica polls. Every change is read as soon as when B is
// healthy too, and the network unit's whole reads are never further apart
// than its interval plus the longest shared retry wait.
func TestSharedReplicaFailingReadsDoNotDelayTheHealthyOne(t *testing.T) {
	const (
		interval = time.Hour
		run      = 3 * time.Hour
	)
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: interval, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	type outcome struct {
		delays    []time.Duration
		wholeGaps []time.Duration
		failures  int
	}
	measure := func(sick bool) outcome {
		fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
		database := &fakeClock{now: sharedStart().Add(-6 * time.Hour)}
		fake.SetClock(database.Now)
		scope := replicaOrg()
		a := newSharedReplica(t, fake, scope, database, 0)
		b := newSharedReplica(t, fake, scope, database, 0)
		cut := cutOff(b, "cloudtrail")
		unit := networkUnit()
		byA, byB := watchCommits(a, database, unit), watchCommits(b, database, unit)
		failures := 0
		failed := b.scheduler.syncUnits
		b.scheduler.syncUnits = func(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
			report, err := failed(ctx, target, kinds, only)
			for _, read := range report.Units {
				if read.Outcome == OutcomeKept {
					failures++
				}
			}
			return report, err
		}
		runShared(database, time.Minute, nil, a, b)
		cut.on.Store(sick)
		var events []time.Time
		next := database.Now().Add(10 * time.Minute)
		runShared(database, run, func() {
			if !database.Now().Before(next) {
				events = append(events, database.Now())
				ruleChange(fake, database.Now())
				next = next.Add(30 * time.Minute)
			}
		}, a, b)
		var out outcome
		out.failures = failures
		for _, at := range events[:len(events)-1] {
			out.delays = append(out.delays, firstCommitAfter(at, byA(), byB()))
		}
		var whole []time.Time
		for _, commit := range append(byA(), byB()...) {
			if commit.whole {
				whole = append(whole, commit.at)
			}
		}
		slices.SortFunc(whole, func(x, y time.Time) int { return x.Compare(y) })
		for index := 1; index < len(whole); index++ {
			out.wholeGaps = append(out.wholeGaps, whole[index].Sub(whole[index-1]))
		}
		return out
	}
	healthy, sick := measure(false), measure(true)
	t.Logf("rule changes read after: healthy %v, B failing %v (B's failed reads %d); whole reads apart: healthy %v, B failing %v",
		healthy.delays, sick.delays, sick.failures, healthy.wholeGaps, sick.wholeGaps)
	if sick.failures == 0 {
		t.Fatal("B never failed a read: the test proves nothing")
	}
	slowest := slices.Max(healthy.delays)
	for index, delay := range sick.delays {
		if delay < 0 || delay > slowest+sharedTick {
			t.Errorf("rule change %d was read %s after it with B failing; with B healthy every change is read within %s", index, delay, slowest)
		}
	}
	if len(sick.wholeGaps) < len(healthy.wholeGaps)-1 {
		t.Errorf("with B failing the network unit was read whole %d times in %s; with B healthy %d", len(sick.wholeGaps)+1, run, len(healthy.wholeGaps)+1)
	}
	for _, gap := range sick.wholeGaps {
		if gap > interval+sharedRetryCap+sharedTick {
			t.Errorf("with B failing two whole reads of the network unit are %s apart; the interval is %s and the longest shared retry wait %s", gap, interval, sharedRetryCap)
		}
	}
}

// healthUnit is a health unit of the test Region.
func healthUnit() model.Unit {
	return model.Unit{Account: productionAccount, Region: testRegion, Service: "ec2"}
}

// longestGap is the longest wait between consecutive commits in a window,
// its start and end included.
func longestGap(commits []unitCommit, from, to time.Time) time.Duration {
	var at []time.Time
	for _, commit := range commits {
		if commit.whole && !commit.at.Before(from) {
			at = append(at, commit.at)
		}
	}
	slices.SortFunc(at, func(x, y time.Time) int { return x.Compare(y) })
	longest, last := time.Duration(0), from
	for _, one := range append(at, to) {
		if gap := one.Sub(last); gap > longest {
			longest = gap
		}
		last = one
	}
	return longest
}

// Replica B reaches CloudTrail but no other AWS API for 6 hours and stays
// up; A is healthy. The inventory interval is 2 hours and the health one 4
// minutes. B asks first on the pass where the inventory falls due, then the
// replicas take turns. A health unit is read at least 90% as often as when
// both replicas are healthy, and neither it nor the network unit waits
// longer than two of its intervals between whole reads.
func TestSharedReplicaFailingReplicaDoesNotSlowTheHealthyOne(t *testing.T) {
	ctx := context.Background()
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	const run = 6 * time.Hour
	type outcome struct {
		health, healthByA, network int
		healthGap, networkGap      time.Duration
		failures                   int64
	}
	measure := func(sick bool) outcome {
		fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
		database := &fakeClock{now: sharedStart().Add(-10 * time.Hour)}
		fake.SetClock(database.Now)
		scope := replicaOrg()
		a := newSharedReplica(t, fake, scope, database, 0)
		b := newSharedReplica(t, fake, scope, database, 0)
		cut := cutOff(b, "cloudtrail")
		healthA, healthB := watchCommits(a, database, healthUnit()), watchCommits(b, database, healthUnit())
		networkA, networkB := watchCommits(a, database, networkUnit()), watchCommits(b, database, networkUnit())
		begin := database.Now()
		runShared(database, time.Minute, nil, a, b)
		cut.on.Store(sick)
		for due := begin.Add(sharedTestIntervals.Inventory); database.Now().Before(due); database.Advance(sharedTick) {
			a.scheduler.RunDue(ctx)
		}
		b.scheduler.RunDue(ctx)
		a.scheduler.RunDue(ctx)
		from := database.Now()
		runShared(database, run, nil, a, b)
		to := database.Now()
		var out outcome
		health := append(healthA(), healthB()...)
		for _, commit := range health {
			if !commit.at.Before(from) {
				out.health++
			}
		}
		for _, commit := range healthA() {
			if !commit.at.Before(from) {
				out.healthByA++
			}
		}
		network := append(networkA(), networkB()...)
		for _, commit := range network {
			if commit.whole && !commit.at.Before(from) {
				out.network++
			}
		}
		out.healthGap, out.networkGap = longestGap(health, from, to), longestGap(network, from, to)
		out.failures = cut.refused.Load()
		return out
	}
	healthy, sick := measure(false), measure(true)
	t.Logf("over %s: health unit read %d times with both healthy, %d with B failing (by A %d), longest wait %s and %s; network unit read whole %d and %d times, longest wait %s and %s; B's refused requests %d",
		run, healthy.health, sick.health, sick.healthByA, healthy.healthGap, sick.healthGap, healthy.network, sick.network, healthy.networkGap, sick.networkGap, sick.failures)
	if sick.failures == 0 {
		t.Fatal("B never failed a request: the test proves nothing")
	}
	if sick.healthByA*10 < healthy.health*9 {
		t.Errorf("with B failing A read the health unit %d times in %s; with both healthy it was read %d times; want at least 90%%", sick.healthByA, run, healthy.health)
	}
	if limit := 2*sharedTestIntervals.Health + sharedTick; sick.healthGap > limit {
		t.Errorf("with B failing the health unit waited %s between reads; want at most two intervals of %s", sick.healthGap, sharedTestIntervals.Health)
	}
	if limit := 2*sharedTestIntervals.Inventory + sharedTick; sick.networkGap > limit {
		t.Errorf("with B failing the network unit waited %s between whole reads; want at most two intervals of %s", sick.networkGap, sharedTestIntervals.Inventory)
	}
}

// The backoff for a failure streak can be longer than the unit's interval
// as planned now (an inventory unit's 15 minutes against 4): the shared
// retry time every replica keeps to is at most that interval, however long
// the streak.
func TestSharedReplicaRetryWaitIsAtMostTheInterval(t *testing.T) {
	ctx := context.Background()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	a := newSharedReplica(t, fake, replicaOrg(), database, 0)
	runShared(database, time.Minute, nil, a)
	unit := networkUnit()
	why := map[string]claimWhy{unit.Key(): {every: 4 * time.Minute, force: true}}
	for attempt := 1; attempt <= 4; attempt++ {
		a.scheduler.guardPass(ctx, productionAccount)
		claimed := a.scheduler.claimDue(ctx, productionAccount, map[string]bool{unit.Key(): true}, why, database.Now())
		if len(claimed) != 1 {
			t.Fatalf("attempt %d: claimed %d units; want the network unit", attempt, len(claimed))
		}
		a.scheduler.releaseClaims(productionAccount, claimed, why, sharedTestIntervals.Effective(), Report{Units: []UnitReport{{Unit: unit, Outcome: OutcomeKept}}})
		record := sharedRecord(t, a, unit)
		if record.Failure.Streak != attempt {
			t.Fatalf("after %d failed attempts the shared streak is %d", attempt, record.Failure.Streak)
		}
		if !record.Retry || record.RetryIn <= 0 || record.RetryIn > 4*time.Minute {
			t.Fatalf("shared retry after %d failed attempts with a 15m backoff: retry %v in %s; want within the 4m interval", attempt, record.Retry, record.RetryIn)
		}
		database.Advance(time.Minute)
	}
}

// Every replica is cut off from AWS but CloudTrail for 4 hours, the
// inventory interval 2 hours, so its backoff grows to an hour. Two or
// three replicas together send at most a quarter more failing requests
// than one alone:
// each failed attempt makes every replica wait, so the attempts do not
// double. Between them they try the network unit at most once per retry
// wait (15 minutes, the shortest it has), plus the first attempt.
func TestSharedReplicasAllFailingDoNotDoubleTheCalls(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 2 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	const run = 4 * time.Hour
	refused := func(replicas int) (int64, int) {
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
		runShared(database, run, nil, running...)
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
	t.Logf("failing requests over %s: one replica %d (network unit attempts %d), two replicas %d (%d)", run, alone, aloneNetwork, together, togetherNetwork)
	if alone == 0 {
		t.Fatal("no request failed: the test proves nothing")
	}
	if together*4 > alone*5 {
		t.Errorf("two failing replicas sent %d failing requests in %s, one alone %d: want at most a quarter more", together, run, alone)
	}
	if limit := int(run/FeedFallbackInterval) + 1; togetherNetwork > limit || aloneNetwork > limit {
		t.Errorf("the network unit was tried %d times by two failing replicas and %d by one in %s; want at most %d, one per 15-minute retry wait",
			togetherNetwork, aloneNetwork, run, limit)
	}
	three, threeNetwork := refused(3)
	t.Logf("three replicas: %d failing requests (network unit attempts %d)", three, threeNetwork)
	if three*4 > alone*5 {
		t.Errorf("three failing replicas sent %d failing requests in %s, one alone %d: want at most a quarter more", three, run, alone)
	}
	if limit := int(run/FeedFallbackInterval) + 1; threeNetwork > limit {
		t.Errorf("the network unit was tried %d times by three failing replicas in %s; want at most %d, one per 15-minute retry wait", threeNetwork, run, limit)
	}
}

// Replica A's poll stores a rule change and A marks the network unit. Then
// B's whole attempt of the unit starts and fails. B's attempt did not
// commit, so it covers nothing: A is granted its re-read and reads the
// change on the same pass.
func TestSharedReplicaFailedAttemptDoesNotRefuseAChangeReRead(t *testing.T) {
	ctx := context.Background()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	cut := cutOff(b, "")
	runShared(database, time.Minute, nil, a, b)
	unit := networkUnit()

	database.Advance(9 * time.Minute)
	storedAt := database.Now()
	change := model.Change{ID: "rule-opened", Time: storedAt.Add(-30 * time.Second), Account: productionAccount, Region: testRegion, Service: "ec2",
		EventSource: "ec2.amazonaws.com", EventName: "AuthorizeSecurityGroupIngress",
		Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":security-group/sg-opened"}}
	if err := a.store.AppendChanges(productionAccount, testRegion, []model.Change{change},
		[]changes.Interval{{From: storedAt.Add(-time.Hour), To: storedAt}}, ""); err != nil {
		t.Fatal(err)
	}
	a.scheduler.scanFeed(ctx, productionAccount, sharedTestIntervals.Effective(), changeMarks{from: storedAt})
	if !stateOf(a, unit).changed {
		t.Fatal("A did not mark the change its poll stored")
	}
	database.Advance(sharedTick)
	cut.on.Store(true)
	b.scheduler.Trigger(productionAccount)
	b.scheduler.RunDue(ctx)
	if stateOf(b, unit).shared.streak == 0 {
		t.Fatal("B's attempt of the network unit did not fail: the test proves nothing")
	}
	if record := sharedRecord(t, a, unit); !record.Retry {
		t.Fatalf("B's failed attempt left no retry time: %+v", record)
	}
	before := len(a.readsOf(unit.Key()))
	a.scheduler.RunDue(ctx)
	if len(a.readsOf(unit.Key())) == before {
		t.Fatal("A was refused its re-read of a change after B's failed attempt, which committed nothing")
	}
	if stateOf(a, unit).changed {
		t.Fatal("A still holds the change as unread after re-reading it")
	}
}

// Replica B's re-read of a change its own poll stored fails. The change is
// shared: healthy A reads the unit on its next pass, before B's backoff.
func TestSharedReplicaChangeAFailingReplicaCannotReadIsReadByAnother(t *testing.T) {
	ctx := context.Background()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	cut := cutOff(b, "")
	runShared(database, time.Minute, nil, a, b)
	unit := networkUnit()

	database.Advance(5 * time.Minute)
	storedAt := database.Now()
	change := model.Change{ID: "rule-opened-b", Time: storedAt.Add(-30 * time.Second), Account: productionAccount, Region: testRegion, Service: "ec2",
		EventSource: "ec2.amazonaws.com", EventName: "AuthorizeSecurityGroupIngress",
		Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":security-group/sg-opened"}}
	if err := b.store.AppendChanges(productionAccount, testRegion, []model.Change{change},
		[]changes.Interval{{From: storedAt.Add(-time.Hour), To: storedAt}}, ""); err != nil {
		t.Fatal(err)
	}
	b.scheduler.scanFeed(ctx, productionAccount, sharedTestIntervals.Effective(), changeMarks{from: storedAt})
	cut.on.Store(true)
	b.scheduler.RunDue(ctx)
	if state := stateOf(b, unit); !state.changed || state.shared.streak == 0 {
		t.Fatalf("B's re-read did not fail with the change marked: %+v", state)
	}
	database.Advance(sharedTick)
	before := len(a.readsOf(unit.Key()))
	a.scheduler.RunDue(ctx)
	if len(a.readsOf(unit.Key())) == before {
		t.Fatal("a change B could not re-read was left to B's retry; A did not read it")
	}
	if record := sharedRecord(t, a, unit); record.Changed || record.Retry {
		t.Fatalf("after A's committed whole read the unit still shows %+v", record)
	}
}

// Replica B's read of the network unit failed, and B's poll stores a rule
// change on the next pass. B, whose one failure is the latest, leaves the
// change to another replica for two passes: it shares the change, and
// healthy A reads it on its next pass.
func TestSharedReplicaWaitingToRetrySharesAChangeItPolled(t *testing.T) {
	ctx := context.Background()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	cut := cutOff(b, "")
	runShared(database, time.Minute, nil, a, b)
	unit := networkUnit()

	database.Advance(sharedTick)
	cut.on.Store(true)
	b.scheduler.Trigger(productionAccount)
	b.scheduler.RunDue(ctx)
	if state := stateOf(b, unit); state.shared.streak == 0 || !state.shared.retryAt.After(database.Now().Add(sharedTick)) {
		t.Fatalf("B's read of the network unit did not fail into a backoff: %+v", state)
	}
	database.Advance(sharedTick)
	storedAt := database.Now()
	change := model.Change{ID: "rule-opened-waiting", Time: storedAt.Add(-30 * time.Second), Account: productionAccount, Region: testRegion, Service: "ec2",
		EventSource: "ec2.amazonaws.com", EventName: "AuthorizeSecurityGroupIngress",
		Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":security-group/sg-opened"}}
	if err := b.store.AppendChanges(productionAccount, testRegion, []model.Change{change},
		[]changes.Interval{{From: storedAt.Add(-time.Hour), To: storedAt}}, ""); err != nil {
		t.Fatal(err)
	}
	b.scheduler.scanFeed(ctx, productionAccount, sharedTestIntervals.Effective(), changeMarks{from: storedAt})
	if !stateOf(b, unit).changed {
		t.Fatal("B did not mark the change its poll stored")
	}
	before := len(b.readsOf(unit.Key()))
	b.scheduler.RunDue(ctx)
	if len(b.readsOf(unit.Key())) != before {
		t.Fatal("B read the unit within two passes of its own failure: the test proves nothing")
	}
	database.Advance(sharedTick)
	readsA := len(a.readsOf(unit.Key()))
	a.scheduler.RunDue(ctx)
	if len(a.readsOf(unit.Key())) == readsA {
		t.Fatal("a change B polled while waiting to retry was held for B's backoff; A did not read it")
	}
}

// One replica on Postgres. A security group rule is opened while it is
// down. The first poll after the restart stores the change, and the
// network unit is re-read on that pass, not at its next cadence read.
func TestSharedReplicaReadsAChangeMadeWhileDownOnTheFirstPoll(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	first := newSharedReplica(t, fake, scope, database, 0)
	runShared(database, 6*time.Minute, nil, first)
	database.Advance(3 * time.Minute)
	changedAt := database.Now()
	ruleChange(fake, changedAt)
	database.Advance(3 * time.Minute)
	restarted := newSharedReplica(t, fake, scope, database, 0)
	unit := networkUnit()
	commits := watchCommits(restarted, database, unit)
	restartedAt := database.Now()
	runShared(database, sharedTestIntervals.Changes, nil, restarted)
	read := firstCommitAfter(restartedAt.Add(-time.Nanosecond), commits())
	if read < 0 {
		t.Fatalf("the network unit was not read in the first %s after the restart; the rule changed %s before it", sharedTestIntervals.Changes, restartedAt.Sub(changedAt))
	}
	if read > sharedTick {
		t.Fatalf("the network unit was read %s after the restart; want on the first pass, which polls the feed", read)
	}
}

// A rule is opened while no scan reads the feed for longer than a scan
// reads back: the one replica is down for 3 hours, or stays up with its
// passes not running, and the rule opens 2 h 30 min before it runs again.
// The inventory interval is 6 hours, so only the change can make the
// network unit due. The first scan after the gap reaches back to the
// oldest whole read and the unit is read on the first pass.
func TestSharedReplicaReadsAChangeOlderThanTheScanAfterALongGap(t *testing.T) {
	kept := sharedTestIntervals
	sharedTestIntervals = Intervals{Inventory: 6 * time.Hour, Health: 4 * time.Minute, Changes: 5 * time.Minute}
	defer func() { sharedTestIntervals = kept }()
	const (
		gap    = 3 * time.Hour
		before = 150 * time.Minute
	)
	for _, restart := range []bool{true, false} {
		name := "process kept up"
		if restart {
			name = "restart"
		}
		t.Run(name, func(t *testing.T) {
			fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
			database := &fakeClock{now: sharedStart().Add(-12 * time.Hour)}
			fake.SetClock(database.Now)
			scope := replicaOrg()
			running := newSharedReplica(t, fake, scope, database, 0)
			runShared(database, 6*time.Minute, nil, running)
			database.Advance(gap - before)
			changedAt := database.Now()
			ruleChange(fake, changedAt)
			database.Advance(before)
			if restart {
				running = newSharedReplica(t, fake, scope, database, 0)
			}
			unit := networkUnit()
			commits := watchCommits(running, database, unit)
			resumedAt := database.Now()
			runShared(database, sharedTestIntervals.Changes, nil, running)
			read := firstCommitAfter(resumedAt.Add(-time.Nanosecond), commits())
			if read < 0 || read > sharedTick {
				t.Fatalf("the network unit was read %s after the passes resumed (-1 = not in %s); the rule opened %s before, after %s without a scan; want on the first pass",
					read, sharedTestIntervals.Changes, before, gap)
			}
		})
	}
}

// An account is removed (purged) and connected again. Its claims are
// refused until it holds data, so the replica stores its units as pending
// first: it reads the account again, and every claim row it writes
// belongs to an account the purge of removed accounts sees.
func TestSharedReplicaReadsAnAccountConnectedAgainAfterItsPurge(t *testing.T) {
	ctx := context.Background()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	runShared(database, time.Minute, nil, a)
	a.scheduler.forget(productionAccount)
	if err := a.store.PurgeAccount(productionAccount); err != nil {
		t.Fatal(err)
	}
	if records, err := a.store.UnitRecords(ctx, productionAccount); err != nil || len(records) != 0 {
		t.Fatalf("after the purge the account keeps %d claim rows (%v)", len(records), err)
	}
	unit := networkUnit()
	commits := watchCommits(a, database, unit)
	connectedAt := database.Now()
	runShared(database, time.Minute, nil, a)
	if read := firstCommitAfter(connectedAt.Add(-time.Nanosecond), commits()); read < 0 {
		t.Fatal("the account connected again after its purge was not read: its claims stay refused")
	}
	accounts, err := a.store.Accounts()
	if err != nil {
		t.Fatal(err)
	}
	if records, err := a.store.UnitRecords(ctx, productionAccount); err != nil || len(records) == 0 || !slices.Contains(accounts, productionAccount) {
		t.Fatalf("claim rows %d (%v); accounts the purge sees %v: want claim rows only for an account it sees", len(records), err, accounts)
	}
}

// A poll stores a rule change and the scan of the feed after it fails
// once. The next scan marks the change all the same, and the network unit
// is re-read within a poll.
func TestSharedReplicaFailedScanKeepsThePollsChanges(t *testing.T) {
	ctx := context.Background()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	runShared(database, 6*time.Minute, nil, a)
	changedAt := database.Now()
	ruleChange(fake, changedAt)
	failed := 0
	a.scheduler.changes = func(context.Context, string, time.Time, time.Time) ([]model.Change, error) {
		failed++
		return nil, errors.New("connection reset by peer")
	}
	stored := func() bool {
		result, err := a.store.Changes(ctx, snapshot.Query{Account: productionAccount}, changedAt.Add(-time.Hour), changedAt.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		for _, change := range result.Changes {
			if change.EventName == "AuthorizeSecurityGroupIngress" {
				return true
			}
		}
		return false
	}
	for limit := database.Now().Add(2 * sharedTestIntervals.Changes); database.Now().Before(limit) && !stored(); {
		a.scheduler.RunDue(ctx)
		database.Advance(sharedTick)
	}
	if !stored() || failed == 0 {
		t.Fatalf("the poll stored the change: %v; scans failed: %d", stored(), failed)
	}
	a.scheduler.changes = nil
	commits := watchCommits(a, database, networkUnit())
	recovered := database.Now()
	runShared(database, sharedTestIntervals.Changes+sharedTick, nil, a)
	if read := firstCommitAfter(recovered.Add(-time.Nanosecond), commits()); read < 0 {
		t.Fatalf("the change a failed scan missed was not re-read within a poll (%s) of the feed reading again", sharedTestIntervals.Changes)
	}
}

// claimedRead makes the network unit due on replica a and runs during
// a's read of it, with the read's context; the read itself then runs.
func claimedRead(t *testing.T, a *sharedReplica, during func(ctx context.Context)) {
	t.Helper()
	unit := networkUnit()
	run := a.scheduler.syncUnits
	a.scheduler.syncUnits = func(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
		if only[unit.Key()] {
			during(ctx)
		}
		return run(ctx, target, kinds, only)
	}
	t.Cleanup(func() { a.scheduler.syncUnits = run })
}

// warnings collects the warnings a scheduler logs.
type warnings struct {
	mu    sync.Mutex
	lines []string
}

func (w *warnings) capture(replica *sharedReplica) {
	replica.scheduler.warnf = func(format string, args ...any) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.lines = append(w.lines, fmt.Sprintf(format, args...))
	}
}

func (w *warnings) all() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.lines...)
}

// A read that runs past its lease keeps its claims: renewals extend them,
// so another replica asking after the first lease would have ended finds
// them held.
func TestSharedReplicaRenewalKeepsTheClaim(t *testing.T) {
	ctx := context.Background()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	runShared(database, time.Minute, nil, a, b)
	unit := networkUnit()
	a.scheduler.renewEvery = time.Millisecond
	var renewals atomic.Int64
	a.scheduler.renewClaims = func(ctx context.Context, account string, units []model.Unit) (int, error) {
		renewed, err := a.store.RenewUnitClaims(ctx, account, a.scheduler.holder, claimLease, units)
		if err == nil && renewed > 0 {
			renewals.Add(1)
		}
		return renewed, err
	}
	var held snapshot.UnitClaimResult
	claimedRead(t, a, func(context.Context) {
		claimedAt := database.Now()
		database.Advance(claimLease * 3 / 4)
		// Two renewals after the clock moved: one started after it.
		after := renewals.Load()
		eventually(t, "a renewal of A's claims", func() bool { return renewals.Load() >= after+2 })
		database.Advance(claimLease / 2)
		if !database.Now().After(claimedAt.Add(claimLease)) {
			t.Error("the clock did not pass the first lease")
		}
		results, err := b.store.ClaimUnits(ctx, productionAccount, b.scheduler.holder, claimLease, 0, 0, nil, []snapshot.UnitClaim{{Unit: unit, Force: true}})
		if err != nil || len(results) != 1 {
			t.Errorf("B's claim: %+v, %v", results, err)
			return
		}
		held = results[0]
	})
	a.scheduler.Trigger(productionAccount)
	a.scheduler.RunDue(ctx)
	if held.Unit.Key() != unit.Key() {
		t.Fatal("A's read of the network unit never ran")
	}
	if held.Granted || !held.Held {
		t.Fatalf("B asked for the network unit after A's first lease would have ended, while A still read it: %+v; want held by A", held)
	}
}

// Another replica takes over a claim of a running read, after its lease
// ran out. The read stops before it stores anything, records no read, no
// failure and no retry, and logs one warning that says why and what to
// check; the same again within the throttle window logs nothing new.
func TestSharedReplicaLostClaimStopsTheRead(t *testing.T) {
	ctx := context.Background()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	runShared(database, time.Minute, nil, a, b)
	unit := networkUnit()
	var logged warnings
	logged.capture(a)
	a.scheduler.renewEvery = time.Millisecond
	claimedRead(t, a, func(ctx context.Context) {
		// A's lease on the unit ends unrenewed and B takes it over.
		if err := a.store.ReleaseUnits(context.Background(), productionAccount, a.scheduler.holder, []snapshot.UnitRelease{{Unit: unit}}); err != nil {
			t.Error(err)
		}
		results, err := b.store.ClaimUnits(context.Background(), productionAccount, b.scheduler.holder, claimLease, 0, 0, nil, []snapshot.UnitClaim{{Unit: unit, Force: true}})
		if err != nil || len(results) != 1 || !results[0].Granted {
			t.Errorf("B's claim: %+v, %v", results, err)
		}
		waitFor(t, ctx.Done(), "A's read to stop once its claim was taken over")
	})
	for round := range 2 {
		before := sharedRecord(t, a, unit)
		a.scheduler.Trigger(productionAccount)
		a.scheduler.RunDue(ctx)
		after := sharedRecord(t, a, unit)
		if !after.Read || after.ReadAge != before.ReadAge || after.Retry || after.Changed {
			t.Fatalf("round %d: a read stopped for a lost claim recorded %+v; before it %+v", round, after, before)
		}
		if state := stateOf(a, unit); state.shared.streak != 0 || state.failures != 0 {
			t.Fatalf("round %d: a read stopped for a lost claim counts as a failure: %+v", round, state.shared)
		}
		if err := b.store.ReleaseUnits(ctx, productionAccount, b.scheduler.holder, []snapshot.UnitRelease{{Unit: unit}}); err != nil {
			t.Fatal(err)
		}
	}
	lines := logged.all()
	if len(lines) != 1 {
		t.Fatalf("warnings = %q; want one", lines)
	}
	if line := lines[0]; !strings.Contains(line, "account="+productionAccount) || !strings.Contains(line, "taken over by another replica") ||
		!strings.Contains(line, "check that this replica reaches the database") {
		t.Fatalf("warning %q does not name the account, the cause and what to check", line)
	}
}

// A read whose renewals fail until its lease would have run out stops
// before it stores anything and logs that the claims could not be renewed.
func TestSharedReplicaUnrenewedClaimStopsTheRead(t *testing.T) {
	ctx := context.Background()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	runShared(database, time.Minute, nil, a)
	unit := networkUnit()
	var logged warnings
	logged.capture(a)
	a.scheduler.renewEvery = time.Millisecond
	var attempts atomic.Int64
	a.scheduler.renewClaims = func(context.Context, string, []model.Unit) (int, error) {
		attempts.Add(1)
		return 0, errors.New("connection refused")
	}
	claimedRead(t, a, func(ctx context.Context) {
		tried := attempts.Load()
		eventually(t, "a failed renewal", func() bool { return attempts.Load() > tried })
		if ctx.Err() != nil {
			t.Error("the read stopped at the first failed renewal, inside its lease")
		}
		database.Advance(claimLease)
		waitFor(t, ctx.Done(), "A's read to stop once its lease ran out unrenewed")
	})
	before := sharedRecord(t, a, unit)
	a.scheduler.Trigger(productionAccount)
	a.scheduler.RunDue(ctx)
	after := sharedRecord(t, a, unit)
	if !after.Read || after.ReadAge-before.ReadAge != claimLease || after.Retry {
		t.Fatalf("a read stopped for unrenewed claims recorded %+v; before it %+v", after, before)
	}
	lines := logged.all()
	if len(lines) != 1 || !strings.Contains(lines[0], "could not be renewed") || !strings.Contains(lines[0], "connection refused") {
		t.Fatalf("warnings = %q; want one naming the failed renewal and its cause", lines)
	}
}
