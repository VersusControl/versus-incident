package collect

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (clock *fakeClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *fakeClock) Advance(step time.Duration) {
	clock.mu.Lock()
	clock.now = clock.now.Add(step)
	clock.mu.Unlock()
}

func unitAttempts(t *testing.T, store *snapshot.Store, service string) time.Time {
	t.Helper()
	statuses, err := store.Sync(context.Background(), snapshot.Query{Account: productionAccount, Service: service})
	if err != nil || len(statuses) == 0 {
		t.Fatalf("%s statuses = %+v, %v", service, statuses, err)
	}
	return statuses[0].Sync.AttemptedAt
}

func TestSchedulerRunsEachKindOnItsInterval(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	clock := &fakeClock{now: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)}
	storeClock := &fakeClock{now: clock.now}
	h.store = snapshot.New(h.provider, h.store.Scope(), snapshot.WithClock(storeClock.Now))
	h.collector.store = h.store
	enabled := true
	scheduler := NewScheduler(h.collector,
		func(context.Context) []Target { return []Target{target(productionAccount)} },
		func() Intervals {
			return Intervals{Inventory: 15 * time.Minute, Health: 2 * time.Minute, Changes: 5 * time.Minute}
		},
		func() bool { return enabled },
		WithSchedulerClock(clock.Now))

	scheduler.RunDue(context.Background())
	firstHealth, firstInventory := unitAttempts(t, h.store, "ecs"), unitAttempts(t, h.store, "lambda")
	if firstHealth.IsZero() || firstInventory.IsZero() {
		t.Fatal("first pass did not run every kind")
	}

	clock.Advance(3 * time.Minute)
	storeClock.Advance(3 * time.Minute)
	scheduler.RunDue(context.Background())
	if !unitAttempts(t, h.store, "ecs").After(firstHealth) {
		t.Fatal("health did not rerun after its interval")
	}
	if !unitAttempts(t, h.store, "lambda").Equal(firstInventory) {
		t.Fatal("inventory reran before its interval")
	}

	scheduler.Trigger(productionAccount)
	storeClock.Advance(time.Second)
	scheduler.RunDue(context.Background())
	if !unitAttempts(t, h.store, "lambda").After(firstInventory) {
		t.Fatal("trigger did not force a full sync")
	}

	enabled = false
	requests := h.fake.TotalRequests()
	clock.Advance(time.Hour)
	scheduler.RunDue(context.Background())
	if h.fake.TotalRequests() != requests {
		t.Fatal("disabled scheduler still called AWS")
	}
}

func TestSchedulerStartStopsWithContext(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	ran := make(chan struct{}, 1)
	scheduler := NewScheduler(h.collector,
		func(context.Context) []Target {
			select {
			case ran <- struct{}{}:
			default:
			}
			return nil
		},
		func() Intervals { return Intervals{} },
		nil, WithTick(time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	scheduler.Start(ctx)
	waitFor(t, ran, "the scheduler's first pass")
	cancel()
	waitFor(t, scheduler.Stopped(), "the scheduler to stop")
}

// Bucket and key policy reads are metered: they run on the first pass and
// then no more often than every six hours, whatever the inventory interval.
func TestPolicyUnitsRunAtMostEverySixHours(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	clock := &fakeClock{now: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)}
	storeClock := &fakeClock{now: clock.now}
	h.store = snapshot.New(h.provider, h.store.Scope(), snapshot.WithClock(storeClock.Now))
	h.collector.store = h.store
	scheduler := NewScheduler(h.collector,
		func(context.Context) []Target { return []Target{target(productionAccount)} },
		func() Intervals {
			return Intervals{Inventory: 15 * time.Minute, Health: 2 * time.Minute, Changes: 5 * time.Minute}
		},
		func() bool { return true },
		WithSchedulerClock(clock.Now))
	advance := func(step time.Duration) {
		clock.Advance(step)
		storeClock.Advance(step)
		scheduler.RunDue(context.Background())
	}
	scheduler.RunDue(context.Background())
	firstPolicy, firstKeys := unitAttempts(t, h.store, "s3-policy"), unitAttempts(t, h.store, "kms")
	firstInventory := unitAttempts(t, h.store, "lambda")
	if firstPolicy.IsZero() || firstKeys.IsZero() {
		t.Fatal("first pass did not read the policies")
	}
	for range 23 {
		advance(15 * time.Minute)
	}
	if !unitAttempts(t, h.store, "lambda").After(firstInventory) {
		t.Fatal("inventory did not rerun")
	}
	if !unitAttempts(t, h.store, "s3-policy").Equal(firstPolicy) || !unitAttempts(t, h.store, "kms").Equal(firstKeys) {
		t.Fatal("policy reads ran again before six hours")
	}
	advance(15 * time.Minute)
	if !unitAttempts(t, h.store, "s3-policy").After(firstPolicy) || !unitAttempts(t, h.store, "kms").After(firstKeys) {
		t.Fatal("policy reads did not run after six hours")
	}
	if got := (Intervals{Inventory: 12 * time.Hour}).of(KindPolicy); got != 12*time.Hour {
		t.Fatalf("policy interval with a slower inventory = %s", got)
	}
}

// The policy cadence lives in the store: a scheduler started again on the
// same store, or a second replica's scheduler beside the first, makes no
// policy read inside six hours of the last one.
func TestPolicyCadenceSurvivesRestartAndIsSharedByReplicas(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	clock := &fakeClock{now: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)}
	h.store = snapshot.New(h.provider, h.store.Scope(), snapshot.WithClock(clock.Now))
	h.collector.store = h.store
	newScheduler := func() *Scheduler {
		collector := New(h.store, h.limiter, WithHTTPClient(h.fake.HTTPClient()), WithSleep(noSleep), WithRetries(0))
		return NewScheduler(collector,
			func(context.Context) []Target { return []Target{target(productionAccount)} },
			func() Intervals {
				return Intervals{Inventory: 15 * time.Minute, Health: 2 * time.Minute, Changes: 5 * time.Minute}
			},
			func() bool { return true },
			WithSchedulerClock(clock.Now))
	}
	policyReads := func() int64 {
		return h.fake.OperationCount("kms:ListKeys") + h.fake.OperationCount("ecr:DescribeRepositories")
	}
	first := newScheduler()
	first.RunDue(context.Background())
	reads := policyReads()
	if reads == 0 {
		t.Fatal("the first pass made no policy read")
	}
	firstAttempt := unitAttempts(t, h.store, "kms")

	clock.Advance(time.Hour)
	restarted := newScheduler()
	restarted.RunDue(context.Background())
	replica := newScheduler()
	replica.Trigger(productionAccount)
	replica.RunDue(context.Background())
	if got := policyReads(); got != reads {
		t.Fatalf("policy reads after a restart and a second replica = %d, want %d", got, reads)
	}
	if !unitAttempts(t, h.store, "kms").Equal(firstAttempt) {
		t.Fatal("a policy unit was attempted again inside six hours")
	}

	clock.Advance(5*time.Hour + time.Minute)
	restarted.RunDue(context.Background())
	replica.RunDue(context.Background())
	if got := policyReads(); got == reads {
		t.Fatal("no policy read after six hours")
	}
	after := policyReads()
	replica.RunDue(context.Background())
	first.RunDue(context.Background())
	if got := policyReads(); got != after {
		t.Fatalf("a second replica read the policies again: %d, want %d", got, after)
	}
}

// The cadence is per unit: a Region added after the last policy read reads
// its own policy units at once and leaves every other unit alone.
func TestNewRegionReadsOnlyItsOwnPolicyUnits(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	clock := &fakeClock{now: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)}
	h.store = snapshot.New(h.provider, h.store.Scope(), snapshot.WithClock(clock.Now))
	h.collector.store = h.store
	regions := []string{testRegion}
	scheduler := NewScheduler(h.collector,
		func(context.Context) []Target { return []Target{target(productionAccount, regions...)} },
		func() Intervals {
			return Intervals{Inventory: 15 * time.Minute, Health: 2 * time.Minute, Changes: 5 * time.Minute}
		},
		func() bool { return true },
		WithSchedulerClock(clock.Now))
	attempts := func() map[string]time.Time {
		statuses, err := h.store.Sync(context.Background(), snapshot.Query{Account: productionAccount})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]time.Time{}
		for _, status := range statuses {
			if KindOf(status.Unit.Service) == KindPolicy {
				out[status.Unit.Region+"/"+status.Unit.Service] = status.Sync.AttemptedAt
			}
		}
		return out
	}
	scheduler.RunDue(context.Background())
	before := attempts()
	if len(before) != 3 {
		t.Fatalf("policy units after the first pass = %v", before)
	}
	clock.Advance(time.Hour)
	regions = []string{testRegion, "us-west-2"}
	scheduler.RunDue(context.Background())
	after := attempts()
	for key, at := range before {
		if !after[key].Equal(at) {
			t.Errorf("%s was read again inside six hours", key)
		}
	}
	for _, service := range []string{serviceKMS, serviceECR} {
		if at := after["us-west-2/"+service]; !at.Equal(clock.Now()) {
			t.Errorf("us-west-2 %s attempted at %v, want now", service, at)
		}
	}
}

// A policy unit that was never attempted runs on the next trigger, even
// when this process read the account's policies a moment ago: the account
// was purged and connected again, so its units start over. A unit inside
// its interval is still not read again by a trigger.
func TestTriggerRunsPolicyUnitsNeverAttempted(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	clock := &fakeClock{now: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)}
	h.store = snapshot.New(h.provider, h.store.Scope(), snapshot.WithClock(clock.Now))
	h.collector.store = h.store
	scheduler := NewScheduler(h.collector,
		func(context.Context) []Target { return []Target{target(productionAccount)} },
		func() Intervals {
			return Intervals{Inventory: 15 * time.Minute, Health: 2 * time.Minute, Changes: 5 * time.Minute}
		},
		func() bool { return true },
		WithSchedulerClock(clock.Now))
	scheduler.RunDue(context.Background())
	first := unitAttempts(t, h.store, "kms")
	if first.IsZero() {
		t.Fatal("the first pass made no policy read")
	}

	clock.Advance(time.Minute)
	scheduler.Trigger(productionAccount)
	scheduler.RunDue(context.Background())
	if !unitAttempts(t, h.store, "kms").Equal(first) {
		t.Fatal("a trigger read a policy unit again inside its interval")
	}

	if err := h.store.PurgeAccount(productionAccount); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	scheduler.Trigger(productionAccount)
	scheduler.RunDue(context.Background())
	for _, service := range []string{"kms", "ecr", "s3-policy"} {
		if at := unitAttempts(t, h.store, service); !at.Equal(clock.Now()) {
			t.Errorf("%s attempted at %v after the purge, want now", service, at)
		}
	}
}

// A restarted process reads when each unit last ran from the store and
// waits for its due time rather than running everything at once; a stored
// time ahead of the clock (the clock stepped back) counts as now, so the
// unit waits one interval, not the step as well.
func TestSchedulerRestartWaitsForEachUnitsDueTime(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	clock := &fakeClock{now: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)}
	h.store = snapshot.New(h.provider, h.store.Scope(), snapshot.WithClock(clock.Now))
	h.collector.store = h.store
	h.collector.now = clock.Now
	start := func(now func() time.Time) *Scheduler {
		return NewScheduler(h.collector,
			func(context.Context) []Target { return []Target{target(productionAccount)} },
			func() Intervals {
				return Intervals{Inventory: 15 * time.Minute, Health: 2 * time.Minute, Changes: 5 * time.Minute}
			}, nil, WithSchedulerClock(now))
	}
	start(clock.Now).RunDue(context.Background())
	firstHealth, firstInventory := unitAttempts(t, h.store, "ecs"), unitAttempts(t, h.store, "lambda")

	clock.Advance(5 * time.Minute)
	restarted := start(clock.Now)
	restarted.RunDue(context.Background())
	if !unitAttempts(t, h.store, "ecs").After(firstHealth) {
		t.Fatal("after a restart the health read, past its interval, did not run")
	}
	if !unitAttempts(t, h.store, "lambda").Equal(firstInventory) {
		t.Fatal("after a restart the inventory read ran before its interval")
	}
	clock.Advance(10 * time.Minute)
	restarted.RunDue(context.Background())
	inventory := unitAttempts(t, h.store, "lambda")
	if !inventory.After(firstInventory) {
		t.Fatal("after a restart the inventory read did not run at its due time")
	}

	// The clock steps back an hour and the process restarts.
	back := &fakeClock{now: clock.Now().Add(-time.Hour)}
	h.collector.now = back.Now
	h.store = snapshot.New(h.provider, h.store.Scope(), snapshot.WithClock(back.Now))
	h.collector.store = h.store
	stepped := start(back.Now)
	stepped.RunDue(context.Background())
	back.Advance(14 * time.Minute)
	stepped.RunDue(context.Background())
	if !unitAttempts(t, h.store, "lambda").Equal(inventory) {
		t.Fatal("after the clock stepped back the inventory read ran before an interval passed")
	}
	back.Advance(time.Minute)
	stepped.RunDue(context.Background())
	if unitAttempts(t, h.store, "lambda").Equal(inventory) {
		t.Fatal("after the clock stepped back the inventory read waited past one interval")
	}
}

// A process started from its records takes a unit whose last attempt
// failed as failing: it retries after the first backoff from that attempt,
// not a whole interval later.
func TestSchedulerRestartRetriesAUnitWhoseLastAttemptFailed(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	clock := &fakeClock{now: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)}
	h.store = snapshot.New(h.provider, h.store.Scope(), snapshot.WithClock(clock.Now))
	h.collector.store = h.store
	h.collector.now = clock.Now
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: "lambda"}
	if err := h.store.RecordFailure(unit, "Throttling"); err != nil {
		t.Fatal(err)
	}
	failed := clock.Now()
	clock.Advance(time.Minute)
	intervals := Intervals{Inventory: 6 * time.Hour, Health: 2 * time.Minute, Changes: 5 * time.Minute}
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return []Target{target(productionAccount)} },
		func() Intervals { return intervals }, nil, WithSchedulerClock(clock.Now))
	scheduler.seedFromStore(context.Background(), target(productionAccount), intervals)
	state := scheduler.units[unit.Key()]
	if state == nil || state.failures != 1 || state.retryAt.IsZero() || !state.retryAt.Before(failed.Add(intervals.Inventory)) {
		t.Fatalf("a unit whose last attempt failed starts as %+v; want it failing, retried before its interval from the failed attempt", state)
	}
}

// A restarted process whose call ledger cannot be read at first keeps its
// stored last reads and prices each unit by the model, never as free; it
// reads the ledger again on each later pass, once, until it can. Then each
// unit is priced from its runs, and a unit whose stored attempt a later
// re-read of named resources moved runs on its last whole read's cadence.
func TestSchedulerRestartPricesFromTheLedgerOnceItCanReadIt(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	start := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: start}
	h.store = snapshot.New(h.provider, h.store.Scope(), snapshot.WithClock(clock.Now))
	h.collector.store = h.store
	h.collector.now = clock.Now
	intervals := func() Intervals {
		return Intervals{Inventory: 2 * time.Hour, Health: 2 * time.Minute, Changes: 5 * time.Minute}
	}
	targets := func(context.Context) []Target { return []Target{target(productionAccount)} }
	NewScheduler(h.collector, targets, intervals, nil, WithSchedulerClock(clock.Now)).RunDue(context.Background())
	lambda := model.Unit{Account: productionAccount, Region: testRegion, Service: "lambda"}

	// A re-read of named resources at 13:30 commits the unit again.
	clock.Advance(90 * time.Minute)
	if err := h.store.RecordSuccess(lambda, nil); err != nil {
		t.Fatal(err)
	}
	clock.Advance(35 * time.Minute)
	var reads int
	failing := true
	rows := []storage.AWSCallCount{
		{AccountID: productionAccount, Region: testRegion, Source: "lambda", Hour: start, Calls: 30, Runs: 3},
		{AccountID: productionAccount, Region: testRegion, Source: RereadSource("lambda"), Hour: start.Add(time.Hour), Calls: 2},
	}
	restarted := NewScheduler(h.collector, targets, intervals, nil, WithSchedulerClock(clock.Now),
		WithCallHistory(func(_ context.Context, since time.Time) (map[string]CallHistory, error) {
			reads++
			if failing {
				return nil, errors.New("ledger unavailable")
			}
			return HistoryOf(rows, since), nil
		}))
	price := func() (float64, bool, time.Time) {
		restarted.mu.Lock()
		defer restarted.mu.Unlock()
		state := restarted.units[lambda.Key()]
		if state == nil {
			t.Fatal("the restarted process has no record of the inventory read")
		}
		return restarted.unitPrice(lambda, state), state.measured, state.last
	}
	restarted.RunDue(context.Background())
	restarted.RunDue(context.Background())
	if calls, priced, _ := price(); priced || calls <= 0 || calls == float64(DefaultCallBudgets()[SourceInventory]) {
		t.Fatalf("with the ledger unreadable the inventory read is priced at %.0f calls (measured: %v); want the model price, never zero or its budget", calls, priced)
	}
	if reads != 2 {
		t.Fatalf("two passes read the ledger %d times; want once a pass", reads)
	}
	failing = false
	restarted.RunDue(context.Background())
	calls, priced, last := price()
	if !priced || calls != 10 {
		t.Fatalf("once the ledger reads, the inventory read is priced at %.0f calls (from the ledger: %v); want 10", calls, priced)
	}
	if want := start.Add(time.Hour); !last.Equal(want) {
		t.Fatalf("the inventory read's last whole read is taken as %s; want the end of its last whole run's hour, %s", last.Format("15:04"), want.Format("15:04"))
	}
	restarted.RunDue(context.Background())
	if reads != 3 {
		t.Fatalf("the ledger was read %d times; want no read after one succeeded", reads)
	}
	// Due two hours after the whole read, not after the named re-read.
	attempted := unitAttempts(t, h.store, "lambda")
	clock.Advance(56 * time.Minute)
	restarted.RunDue(context.Background())
	if !unitAttempts(t, h.store, "lambda").After(attempted) {
		t.Fatal("the inventory read waited for two hours after the named re-read rather than after its last whole read")
	}
}

// A unit with no measured run, as a replica on a shared store or a
// restarted process has, is priced by the model: the mean of the same
// service's measured runs in other Regions, else of its kind's, and with
// nothing measured, as unaffordable. Never zero, so no fallback prices its
// runs as free.
func TestUnmeasuredUnitsArePricedByTheModel(t *testing.T) {
	scheduler := NewScheduler(nil, func(context.Context) []Target { return nil }, func() Intervals { return Intervals{} }, nil)
	lambda := func(region string) model.Unit {
		return model.Unit{Account: productionAccount, Region: region, Service: "lambda"}
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	if price := scheduler.unitPrice(lambda("eu-west-1"), nil); !math.IsInf(price, 1) {
		t.Fatalf("with nothing measured a unit is priced at %.0f calls; want unaffordable", price)
	}
	scheduler.units[model.Unit{Account: productionAccount, Region: "us-east-1", Service: "vpc"}.Key()] = &unitState{calls: 6, measured: true}
	if price := scheduler.unitPrice(lambda("eu-west-1"), &unitState{}); price != 6 {
		t.Fatalf("an unmeasured unit with only its kind measured is priced at %.0f calls; want 6", price)
	}
	scheduler.units[lambda("us-east-1").Key()] = &unitState{calls: 20, measured: true}
	scheduler.units[lambda("us-west-2").Key()] = &unitState{calls: 40, measured: true}
	if price := scheduler.unitPrice(lambda("eu-west-1"), &unitState{}); price != 30 {
		t.Fatalf("an unmeasured unit is priced at %.0f calls; want 30, its service's mean elsewhere", price)
	}
	if price := scheduler.unitPrice(lambda("us-east-1"), scheduler.units[lambda("us-east-1").Key()]); price != 20 {
		t.Fatalf("a measured unit is priced at %.0f calls; want its 20", price)
	}
}

// A restarted process reads a health unit's fast spell from its ledger
// record: a spell that ran its whole MaxHot earlier in the day is not
// opened again by the next unhealthy read, a spell under way resumes from
// its start, and a unit whose record shows no spell starts one as before.
func TestSchedulerRestartResumesAHealthSpellFromTheLedger(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 20, 0, 0, time.UTC)
	intervals := Intervals{Health: 10 * time.Minute, HealthHot: 2 * time.Minute}.Effective()
	hours := func(from, to int, runs int64) map[time.Time]int64 {
		out := map[time.Time]int64{}
		for back := from; back > to; back-- {
			out[now.Truncate(time.Hour).Add(-time.Duration(back)*time.Hour)] = runs
		}
		return out
	}
	merge := func(maps ...map[time.Time]int64) map[time.Time]int64 {
		out := map[time.Time]int64{}
		for _, m := range maps {
			for hour, runs := range m {
				out[hour] = runs
			}
		}
		return out
	}
	for _, test := range []struct {
		name string
		runs map[time.Time]int64
		hot  bool
	}{
		{"a spell that hit its cap 14 hours ago", merge(hours(20, 14, 30), hours(14, 0, 3)), false},
		{"a spell under way for two hours", merge(hours(8, 2, 3), hours(2, 0, 30)), true},
		{"no spell in the day", hours(20, 0, 3), true},
	} {
		state := &unitState{}
		resumeSpell(state, test.runs, intervals, now)
		state.heat(now, now.Add(intervals.HotFor))
		if got := state.hot(now); got != test.hot {
			t.Errorf("%s: the next unhealthy read puts the unit on the fast cadence: %v; want %v", test.name, got, test.hot)
		}
	}
}
