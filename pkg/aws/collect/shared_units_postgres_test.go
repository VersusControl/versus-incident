package collect

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// These tests run replicas of the scheduler, each with its own Postgres
// provider (its own connection pool) and its own clock, on one database
// and one simulated database clock. They skip unless TEST_POSTGRES_DSN
// names an isolated database (harness.sh pgtest).

// sharedTestIntervals are short enough for an hour to hold several runs of
// every kind but policy.
var sharedTestIntervals = Intervals{Inventory: 30 * time.Minute, Health: 4 * time.Minute, Changes: 5 * time.Minute}

const sharedTick = 10 * time.Second

// sharedReplica is one scheduler on the shared database: reads records,
// per unit, when (on the database clock) each run that called AWS started.
type sharedReplica struct {
	scheduler *Scheduler
	store     *snapshot.Store
	mu        sync.Mutex
	reads     map[string][]time.Time
}

func newSharedReplica(t *testing.T, fake *fakeaws.Server, scope tenancy.OrgScope, database *fakeClock, skew time.Duration) *sharedReplica {
	t.Helper()
	provider := postgresReplicaProvider(t)
	ledger, ok := storage.AWSCallCountsOf(provider)
	if !ok {
		t.Fatal("the Postgres provider keeps no call ledger")
	}
	local := func() time.Time { return database.Now().Add(skew) }
	store := snapshot.New(provider, scope, snapshot.WithClock(local), snapshot.WithStoreClock(database.Now))
	collector := New(store, limit.NewManager(1000), WithHTTPClient(fake.HTTPClient()), WithSleep(noSleep), WithRetries(0), WithClock(local),
		WithCallLedger(func(ctx context.Context, counts []storage.AWSCallCount) error {
			return ledger.AddAWSCallCounts(ctx, scope, counts)
		}))
	rows := func(ctx context.Context, since time.Time) ([]storage.AWSCallCount, error) {
		return ledger.AWSCallCounts(ctx, scope, storage.AWSCallCountQuery{Since: since.Truncate(time.Hour)})
	}
	replica := &sharedReplica{store: store, reads: map[string][]time.Time{}}
	replica.scheduler = NewScheduler(collector, func(context.Context) []Target { return []Target{target(productionAccount)} },
		func() Intervals { return sharedTestIntervals }, nil, WithSchedulerClock(local),
		WithCallTarget(func() int { return 20000 }, func(ctx context.Context, since time.Time) (map[string]int64, error) {
			found, err := rows(ctx, since)
			if err != nil {
				return nil, err
			}
			totals := map[string]int64{}
			for _, row := range found {
				if row.Source != CatchUpSource {
					totals[row.AccountID] += row.Calls
				}
			}
			return totals, nil
		}),
		WithCallHistory(func(ctx context.Context, since time.Time) (map[string]CallHistory, error) {
			found, err := rows(ctx, since)
			if err != nil {
				return nil, err
			}
			return HistoryOf(found, since), nil
		}))
	replica.scheduler.syncUnits = func(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
		at := database.Now()
		report, err := collector.sync(ctx, target, kinds, only)
		replica.mu.Lock()
		defer replica.mu.Unlock()
		for _, unit := range report.Units {
			if unit.Calls > 0 && !unit.Busy && !unit.Deferred {
				replica.reads[unit.Unit.Key()] = append(replica.reads[unit.Unit.Key()], at)
			}
		}
		return report, err
	}
	return replica
}

func (replica *sharedReplica) readsOf(key string) []time.Time {
	replica.mu.Lock()
	defer replica.mu.Unlock()
	return append([]time.Time(nil), replica.reads[key]...)
}

func (replica *sharedReplica) counts() map[string]int {
	replica.mu.Lock()
	defer replica.mu.Unlock()
	out := map[string]int{}
	for key, reads := range replica.reads {
		out[key] = len(reads)
	}
	return out
}

// runShared advances the database clock tick by tick for duration, running
// each replica's pass on every tick, the replicas taking turns to go first,
// so each reads some units and polls the change feed some of the time.
func runShared(database *fakeClock, duration time.Duration, each func(), replicas ...*sharedReplica) {
	end := database.Now().Add(duration)
	for tick := 0; database.Now().Before(end); tick++ {
		// Units fall due on even ticks only; mixing the bits of the tick
		// lets either replica go first on them.
		first := tick ^ tick>>3 ^ tick>>5
		for index := range replicas {
			replicas[(first+index)%len(replicas)].scheduler.RunDue(context.Background())
		}
		if each != nil {
			each()
		}
		database.Advance(sharedTick)
	}
}

// sharedStart is a database time on the minute, so every replica's first
// pass lands on the same tick.
func sharedStart() time.Time { return time.Now().UTC().Truncate(time.Minute).Add(-2 * time.Hour) }

// oneReplicaReads is how often one scheduler alone reads each unit over
// duration, on its own organization, and the shortest time between two
// reads of each.
func oneReplicaReads(t *testing.T, duration time.Duration) (map[string]int, int64, map[string]time.Duration) {
	t.Helper()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	alone := newSharedReplica(t, fake, replicaOrg(), database, 0)
	runShared(database, duration, nil, alone)
	return alone.counts(), alone.scheduler.Plans()[productionAccount].ProjectedCalls, shortestGaps(alone)
}

// shortestGaps is, per unit, the shortest time between two reads of it by
// any of the replicas, on the database clock.
func shortestGaps(replicas ...*sharedReplica) map[string]time.Duration {
	all := map[string][]time.Time{}
	for _, replica := range replicas {
		replica.mu.Lock()
		for key, reads := range replica.reads {
			all[key] = append(all[key], reads...)
		}
		replica.mu.Unlock()
	}
	out := map[string]time.Duration{}
	for key, reads := range all {
		sort.Slice(reads, func(i, j int) bool { return reads[i].Before(reads[j]) })
		for index := 1; index < len(reads); index++ {
			if gap := reads[index].Sub(reads[index-1]); out[key] == 0 || gap < out[key] {
				out[key] = gap
			}
		}
	}
	return out
}

func readsBy(a, b map[string]int) map[string]int {
	out := map[string]int{}
	for key, count := range a {
		out[key] += count
	}
	for key, count := range b {
		out[key] += count
	}
	return out
}

// unitReadDiffs lists the units two replicas together read more or less
// often than one replica alone, beyond a run at the window's end.
func unitReadDiffs(alone, together map[string]int) []string {
	keys := map[string]bool{}
	for key := range alone {
		keys[key] = true
	}
	for key := range together {
		keys[key] = true
	}
	var out []string
	for key := range keys {
		if diff := together[key] - alone[key]; diff > 1 || diff < -1 {
			out = append(out, fmt.Sprintf("%s: %d together, %d alone", key, together[key], alone[key]))
		}
	}
	sort.Strings(out)
	return out
}

func total(counts map[string]int) int {
	sum := 0
	for _, count := range counts {
		sum += count
	}
	return sum
}

// Two replicas on one database read each unit as often as one replica
// alone: each due unit is read by one of them. Both show the same plan
// and projected day, the deployment's.
func TestSharedReplicasReadEachUnitOncePerInterval(t *testing.T) {
	const duration = time.Hour
	alone, aloneProjected, _ := oneReplicaReads(t, duration)

	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	var disagreements []string
	samples := 0
	start := database.Now()
	runShared(database, duration, func() {
		at := database.Now().Sub(start)
		if at < 10*time.Minute || at%(5*time.Minute) != 0 {
			return
		}
		samples++
		pa, pb := a.scheduler.Plans()[productionAccount], b.scheduler.Plans()[productionAccount]
		low := min(pa.ProjectedCalls, pb.ProjectedCalls)
		if pa.Plan != pb.Plan || low <= 0 || float64(max(pa.ProjectedCalls, pb.ProjectedCalls)-low) > 0.02*float64(low) {
			disagreements = append(disagreements, fmt.Sprintf("at %s: A %d %+v (%s), B %d %+v (%s)", at, pa.ProjectedCalls, pa.Plan, pa.Reason,
				pb.ProjectedCalls, pb.Plan, pb.Reason))
		}
	}, a, b)
	together := readsBy(a.counts(), b.counts())
	t.Logf("reads over %s: alone %d; together %d (A %d, B %d); projected alone %d, A %d, B %d", duration, total(alone), total(together),
		total(a.counts()), total(b.counts()), aloneProjected, a.scheduler.Plans()[productionAccount].ProjectedCalls, b.scheduler.Plans()[productionAccount].ProjectedCalls)
	if total(alone) == 0 || samples == 0 {
		t.Fatal("nothing was read or sampled: the test proves nothing")
	}
	if diffs := unitReadDiffs(alone, together); len(diffs) > 0 {
		t.Errorf("two replicas read units a different number of times than one alone:\n%s", strings.Join(diffs, "\n"))
	}
	if len(disagreements) > 0 {
		t.Errorf("the replicas' plans or projected days disagree by more than 2%%:\n%s", strings.Join(disagreements, "\n"))
	}
	final := a.scheduler.Plans()[productionAccount].ProjectedCalls
	if aloneProjected <= 0 || math.Abs(float64(final-aloneProjected)) > 0.05*float64(aloneProjected) {
		t.Errorf("the replicas project %d calls a day; one replica alone projects %d", final, aloneProjected)
	}
}

// Replica A stops while it holds a unit's claim. Replica B leaves the unit
// alone while A's lease runs, then reads it within a pass of the lease's
// end.
func TestSharedReplicaTakesOverAClaimAfterItsLease(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	runShared(database, time.Minute, nil, a, b)

	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: "ecs"}
	// The unit is due again; A claims it and stops before reading.
	database.Advance(sharedTestIntervals.Health)
	claimedAt := database.Now()
	results, err := a.store.ClaimUnits(context.Background(), productionAccount, a.scheduler.holder, claimLease, 0, 0, nil,
		[]snapshot.UnitClaim{{Unit: unit, Every: sharedTestIntervals.Health}})
	if err != nil || len(results) != 1 || !results[0].Granted {
		t.Fatalf("A's claim: %+v, %v", results, err)
	}
	before := len(b.readsOf(unit.Key()))
	runShared(database, claimLease+sharedTick, nil, b)
	reads := b.readsOf(unit.Key())[before:]
	if len(reads) == 0 {
		t.Fatalf("B never read %s after A's lease ended", unit.Key())
	}
	if reads[0].Before(claimedAt.Add(claimLease)) {
		t.Fatalf("B read %s %s after A claimed it; A's lease runs %s", unit.Key(), reads[0].Sub(claimedAt), claimLease)
	}
	if late := reads[0].Sub(claimedAt.Add(claimLease)); late > sharedTick {
		t.Fatalf("B read %s %s after A's lease ended; want within one pass", unit.Key(), late)
	}
}

// Replicas whose clocks disagree by minutes, A ahead and B behind the
// database, still read each unit as often as one replica alone, and never
// sooner after the last read than one replica alone does: whether a unit
// is due is judged on the database clock. For half an hour in the middle A
// stops, so B reads every unit after A's last read of it, and A then reads
// after B's.
func TestSharedReplicasWithSkewedClocksReadEachUnitOnce(t *testing.T) {
	const phase = 30 * time.Minute
	alone, _, aloneGaps := oneReplicaReads(t, 3*phase)
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 4*time.Minute)
	b := newSharedReplica(t, fake, scope, database, -3*time.Minute)
	runShared(database, phase, nil, a, b)
	runShared(database, phase, nil, b)
	runShared(database, phase, nil, a, b)
	together := readsBy(a.counts(), b.counts())
	t.Logf("reads over %s: alone %d; together %d (A %d, B %d)", 3*phase, total(alone), total(together), total(a.counts()), total(b.counts()))
	if total(a.counts()) == 0 || total(b.counts()) == 0 {
		t.Fatal("one replica read nothing: the test proves nothing")
	}
	if diffs := unitReadDiffs(alone, together); len(diffs) > 0 {
		t.Errorf("replicas with skewed clocks read units a different number of times than one alone:\n%s", strings.Join(diffs, "\n"))
	}
	var early []string
	for key, gap := range shortestGaps(a, b) {
		if want, ok := aloneGaps[key]; ok && gap < want-sharedTick {
			early = append(early, fmt.Sprintf("%s: read again %s after the last read; one replica alone waits at least %s", key, gap, want))
		}
	}
	sort.Strings(early)
	if len(early) > 0 {
		t.Errorf("replicas with skewed clocks read units early:\n%s", strings.Join(early, "\n"))
	}
}

// A replica marks for re-reading only the changes its own poll stored: a
// change replica A's poll stored is re-read by A, and replica B, which
// reads the same feed after polling later, leaves it to A.
func TestSharedReplicaMarksOnlyChangesItsPollStored(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	runShared(database, time.Minute, nil, a, b)

	database.Advance(time.Minute)
	storedAt := database.Now()
	change := model.Change{ID: "replica-a-polled", Time: storedAt.Add(-30 * time.Second), Account: productionAccount, Region: testRegion, Service: "ec2",
		EventSource: "ec2.amazonaws.com", EventName: "AuthorizeSecurityGroupIngress",
		Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":security-group/sg-replica"}}
	if err := a.store.AppendChanges(productionAccount, testRegion, []model.Change{change},
		[]changes.Interval{{From: storedAt.Add(-time.Hour), To: storedAt}}, ""); err != nil {
		t.Fatal(err)
	}
	vpc := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	marked := func(replica *sharedReplica) bool {
		replica.scheduler.mu.Lock()
		defer replica.scheduler.mu.Unlock()
		state := replica.scheduler.units[vpc.Key()]
		return state != nil && state.changed
	}
	database.Advance(time.Minute)
	b.scheduler.scanFeed(context.Background(), productionAccount, sharedTestIntervals.Effective(), changeMarks{from: database.Now()})
	if marked(b) {
		t.Fatal("replica B marked a change replica A's poll stored")
	}
	a.scheduler.scanFeed(context.Background(), productionAccount, sharedTestIntervals.Effective(), changeMarks{from: storedAt})
	if !marked(a) {
		t.Fatal("replica A did not mark the change its own poll stored")
	}
}

// Both replicas noticed the same change to a unit. One re-reads it; the
// other finds that read started after it noticed the change, and does not.
func TestSharedReplicasClaimAChangeDrivenReReadOnce(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	database := &fakeClock{now: sharedStart()}
	fake.SetClock(database.Now)
	scope := replicaOrg()
	a := newSharedReplica(t, fake, scope, database, 0)
	b := newSharedReplica(t, fake, scope, database, 0)
	runShared(database, time.Minute, nil, a, b)

	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: "lambda"}
	before := len(a.readsOf(unit.Key())) + len(b.readsOf(unit.Key()))
	database.Advance(sharedTick)
	for _, replica := range []*sharedReplica{a, b} {
		replica.scheduler.mu.Lock()
		state := replica.scheduler.units[unit.Key()]
		if state == nil {
			replica.scheduler.mu.Unlock()
			t.Fatalf("no state for %s", unit.Key())
		}
		state.changed, state.markedAt = true, database.Now()
		state.stale.add(nil, false)
		replica.scheduler.mu.Unlock()
	}
	a.scheduler.RunDue(context.Background())
	b.scheduler.RunDue(context.Background())
	if got := len(a.readsOf(unit.Key())) + len(b.readsOf(unit.Key())) - before; got != 1 {
		t.Fatalf("a change both replicas noticed was re-read %d times, want once", got)
	}
	b.scheduler.mu.Lock()
	changed := b.scheduler.units[unit.Key()].changed
	b.scheduler.mu.Unlock()
	if changed {
		t.Fatal("the replica that did not re-read still holds the change as unread")
	}
}
