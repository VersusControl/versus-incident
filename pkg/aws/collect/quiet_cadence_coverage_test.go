package collect

import (
	"context"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// cadenceWorld runs the real scheduler on a fake clock over one Region that
// holds nothing, so it turns quiet once its units have read it, and
// records each change poll the way the collector does: the interval the
// scheduler gave the poll is the pair's stored poll interval, and a poll
// sweeps (claims coverage up to the overlap) only once its coverage is
// SweepDue old. The change feed answers from the same store.
type cadenceWorld struct {
	t         *testing.T
	clock     *fakeClock
	store     *snapshot.Store
	feed      *snapshot.ChangeFeed
	scheduler *Scheduler
	region    string
	covered   map[string]time.Time
	polledAt  map[string]time.Time
	// polls counts the change polls recorded, by Region.
	polls map[string]int
	// stopped Regions record no more change polls: the collector stopped
	// polling them.
	stopped map[string]bool
	// skipNext makes the Region's next change poll skip without storing
	// anything, as one finding the pair polled moments ago by a replica
	// that then stopped does.
	skipNext bool
}

const cadenceRegion = "eu-west-3"

func newCadenceWorld(t *testing.T) *cadenceWorld {
	t.Helper()
	clock := &fakeClock{now: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)}
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(clock.Now))
	world := &cadenceWorld{t: t, clock: clock, store: store, region: cadenceRegion,
		covered: map[string]time.Time{}, polledAt: map[string]time.Time{}, polls: map[string]int{}, stopped: map[string]bool{}}
	world.feed = snapshot.NewChangeFeed(store, snapshot.WithFeedClock(clock.Now),
		snapshot.WithScope(func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
			return []snapshot.ScopeAccount{{Account: productionAccount, Name: "production", Regions: []string{cadenceRegion}}}, true, nil
		}))
	collector := New(store, limit.NewManager(1000), WithClock(clock.Now))
	target := Target{AccountID: productionAccount, Regions: []string{cadenceRegion}}
	world.scheduler = NewScheduler(collector, func(context.Context) []Target { return []Target{target} }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(clock.Now))
	world.scheduler.syncUnits = world.sync
	return world
}

// sync commits every due unit, finding nothing, and records each change
// poll with the interval the scheduler ran it at, reporting the interval
// the pair's record holds after it as the collector does. A poll due only
// to store a longer interval waits, as the collector's does, when the
// record already holds it or the pair was polled on its interval since.
func (world *cadenceWorld) sync(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
	const overlap, interval = DefaultChangeOverlap, 5 * time.Minute
	now := world.clock.Now()
	var report Report
	for _, unit := range Plan(target.AccountID, target.Regions, kinds...) {
		if only != nil && !only[unit.Key()] {
			continue
		}
		if unit.Service != snapshot.ChangeService || world.stopped[unit.Region] {
			report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeCommitted, Calls: 1})
			continue
		}
		pair, err := world.store.ChangePair(ctx, unit.Account, unit.Region)
		if err != nil {
			return report, err
		}
		judged := max(pair.PollEvery, interval)
		switch since := now.Sub(pair.PolledAt); {
		case unit.Region == world.region && world.skipNext:
			world.skipNext = false
			report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeSkipped, PairEvery: pair.PollEvery})
			continue
		case target.switches[unit.Key()] && !pair.PolledAt.IsZero() && (judged >= target.cadences[unit.Key()] || since < judged-interval/2):
			report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeSkipped, Waiting: true, PolledAt: pair.PolledAt, PairEvery: pair.PollEvery})
			continue
		}
		report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeCommitted, Calls: 1, PairEvery: target.cadences[unit.Key()]})
		poll := snapshot.ChangePoll{PollEvery: target.cadences[unit.Key()], HistoryFrom: now.Add(-48 * time.Hour)}
		switch covered := world.covered[unit.Region]; {
		case covered.IsZero():
			poll.Covered = []changes.Interval{{From: now.Add(-26 * time.Hour), To: now.Add(-overlap)}}
			poll.Read = []changes.Interval{{From: now.Add(-26 * time.Hour), To: now}}
			world.covered[unit.Region] = now.Add(-overlap)
		case now.Sub(covered) >= changes.SweepDue(overlap, interval):
			poll.Covered = []changes.Interval{{From: covered.Add(-changeLateness), To: now.Add(-overlap)}}
			poll.Read = []changes.Interval{{From: covered.Add(-changeLateness), To: now}}
			world.covered[unit.Region] = now.Add(-overlap)
		default:
			poll.Read = []changes.Interval{{From: now.Add(-10 * time.Minute), To: now}}
		}
		if err := world.store.RecordChangePoll(unit.Account, unit.Region, poll); err != nil {
			return report, err
		}
		world.polledAt[unit.Region] = now
		world.polls[unit.Region]++
	}
	return report, nil
}

// wakeUntil keeps the Region on the normal cadence until the given time,
// as a write there does.
func (world *cadenceWorld) wakeUntil(until time.Time) {
	world.scheduler.mu.Lock()
	world.scheduler.woken[productionAccount+"/"+world.region] = until
	world.scheduler.mu.Unlock()
}

// reasons are the Region's gap reasons in the answer now.
func (world *cadenceWorld) reasons() map[string]bool {
	world.t.Helper()
	answer, err := world.feed.Answer(context.Background(), snapshot.FeedRequest{Window: 24 * time.Hour})
	if err != nil {
		world.t.Fatal(err)
	}
	out := map[string]bool{}
	for _, gap := range answer.Gaps {
		if gap.Region == world.region && gap.Reason != string(snapshot.GapArriving) {
			out[gap.Reason] = true
		}
	}
	return out
}

// runFor runs the scheduler every 15 seconds for the span and fails at the
// first sample whose answer has the Region not checked or collector down.
func (world *cadenceWorld) runFor(span time.Duration, what string) {
	world.t.Helper()
	start := world.clock.Now()
	for world.clock.Now().Before(start.Add(span)) {
		world.scheduler.RunDue(context.Background())
		if reasons := world.reasons(); len(reasons) > 0 {
			world.t.Fatalf("%s: %s in, coverage %s old, last poll %s ago: gaps %v", what, world.clock.Now().Sub(start),
				world.clock.Now().Sub(world.covered[world.region]), world.clock.Now().Sub(world.polledAt[world.region]), reasons)
		}
		world.clock.Advance(15 * time.Second)
	}
}

// pollEvery is the pair's stored poll interval.
func (world *cadenceWorld) pollEvery() time.Duration {
	world.t.Helper()
	pair, err := world.store.ChangePair(context.Background(), productionAccount, world.region)
	if err != nil {
		world.t.Fatal(err)
	}
	return pair.PollEvery
}

// stopPolling stops the Region's change polls and checks the pair turns
// not checked once its coverage is CaughtUpWithin old for the interval it
// last recorded, and collector down once its last poll is PolledWithin
// old: never sooner, and never later than one 15-second sample.
func (world *cadenceWorld) stopPolling(every time.Duration) {
	world.t.Helper()
	const overlap, interval = DefaultChangeOverlap, 5 * time.Minute
	world.stopped[world.region] = true
	notChecked := world.covered[world.region].Add(changes.CaughtUpWithin(overlap, interval, every))
	down := world.polledAt[world.region].Add(changes.PolledWithin(overlap, interval, every))
	var sawNotChecked, sawDown time.Time
	for limit := down.Add(time.Minute); world.clock.Now().Before(limit); world.clock.Advance(15 * time.Second) {
		world.scheduler.RunDue(context.Background())
		reasons := world.reasons()
		now := world.clock.Now()
		if (reasons[string(snapshot.GapChangesNotChecked)] || reasons[string(snapshot.GapCollectorDown)]) && sawNotChecked.IsZero() {
			sawNotChecked = now
		}
		if reasons[string(snapshot.GapCollectorDown)] && sawDown.IsZero() {
			sawDown = now
		}
	}
	if sawNotChecked.IsZero() || sawNotChecked.Before(notChecked) || sawNotChecked.Sub(notChecked) > 15*time.Second {
		world.t.Errorf("polls every %s stopped: not checked at %s; want at its caught-up bound %s", every, sawNotChecked, notChecked)
	}
	if sawDown.IsZero() || !sawDown.After(down) || sawDown.Sub(down) > 15*time.Second {
		world.t.Errorf("polls every %s stopped: collector down at %s; want just past its polling bound %s", every, sawDown, down)
	}
}

// A woken Region going quiet again moves its change poll from every 5
// minutes to every 20. Whatever its last 5-minute poll was (a sweep, or
// one whose coverage is already 25 minutes old), its coverage is never
// read as not checked while the polls keep coming: the interval the pair is
// judged on changes with the cadence, and only one extra poll pays for it. Once the polls stop, the pair still
// turns not checked and collector down within its 20-minute bounds.
func TestGoingQuietNeverReadsTheRegionNotChecked(t *testing.T) {
	// Three wake ends, one per phase of the 5-minute sweep cycle, so the
	// last fast poll is a sweep, one poll after one, and two after one.
	for _, awake := range []time.Duration{60 * time.Minute, 65 * time.Minute, 70 * time.Minute} {
		t.Run(awake.String(), func(t *testing.T) {
			world := newCadenceWorld(t)
			world.wakeUntil(world.clock.Now().Add(awake))
			world.runFor(awake, "woken")
			if every := world.pollEvery(); every != 5*time.Minute {
				t.Fatalf("woken Region's pair polled every %s; want 5 minutes", every)
			}
			before := world.polls[world.region]
			world.runFor(2*time.Hour, "gone quiet")
			// One poll on the old cadence stores the new interval; the
			// rest come every 20 minutes.
			if polls := world.polls[world.region] - before; polls > 7 {
				t.Errorf("quiet Region polled %d times in two hours; want one switch poll and one every 20 minutes", polls)
			}
			if every := world.pollEvery(); every != QuietChangesInterval {
				t.Fatalf("quiet Region's pair polled every %s; want %s", every, QuietChangesInterval)
			}
			world.stopPolling(QuietChangesInterval)
		})
	}
}

// A quiet Region woken by a write moves its change poll from every 20
// minutes to every 5: it is never read as not checked across the switch,
// and once on the 5-minute cadence it is judged on it, so polls that stop
// turn it not checked within the 5-minute bound, not the quiet one.
func TestWakingQuietRegionKeepsATightBound(t *testing.T) {
	world := newCadenceWorld(t)
	world.runFor(3*time.Hour, "quiet")
	if every := world.pollEvery(); every != QuietChangesInterval {
		t.Fatalf("quiet Region's pair polled every %s; want %s", every, QuietChangesInterval)
	}
	// Woken between two quiet polls.
	world.clock.Advance(7 * time.Minute)
	world.wakeUntil(world.clock.Now().Add(QuietWakeFor))
	world.runFor(40*time.Minute, "woken")
	if every := world.pollEvery(); every != 5*time.Minute {
		t.Fatalf("woken Region's pair polled every %s; want 5 minutes", every)
	}
	world.stopPolling(5 * time.Minute)
}

// A change poll that skips without storing anything is not the switch to
// the quiet interval: the pair's record still holds the short one, so the
// switch poll still comes on the short cadence and stores the long one,
// and the Region is never read as not checked across it.
func TestSkippedPollIsNotTheQuietSwitch(t *testing.T) {
	world := newCadenceWorld(t)
	world.wakeUntil(world.clock.Now().Add(time.Hour))
	world.runFor(time.Hour, "woken")
	if every := world.pollEvery(); every != 5*time.Minute {
		t.Fatalf("woken Region's pair polled every %s; want 5 minutes", every)
	}
	world.skipNext = true
	world.runFor(2*time.Hour, "gone quiet after a skipped poll")
	if world.skipNext {
		t.Fatal("no change poll was skipped")
	}
	if every := world.pollEvery(); every != QuietChangesInterval {
		t.Fatalf("quiet Region's pair polled every %s; want %s", every, QuietChangesInterval)
	}
}

// quietPoll is one committed change poll and the poll interval it stored
// for its pair.
type quietPoll struct {
	at     time.Time
	stored time.Duration
}

// newQuietReplica starts a process of the deployment on h's store: its
// own scheduler and collector with the real change poll, every other unit
// committed finding nothing so the Region turns quiet. Each committed
// change poll of region is appended to polls.
func newQuietReplica(t *testing.T, h harness, clock *fakeClock, region string, polls *[]quietPoll) *Scheduler {
	t.Helper()
	collector := New(h.store, h.limiter, WithClock(clock.Now), WithHTTPClient(h.fake.HTTPClient()), WithSleep(noSleep), WithRetries(0),
		WithOptions(func() Options { return Options{ChangesInterval: 5 * time.Minute} }))
	tgt := target(productionAccount, region)
	scheduler := NewScheduler(collector, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(clock.Now))
	scheduler.syncUnits = func(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
		var report Report
		changeUnits := map[string]bool{}
		for _, unit := range Plan(target.AccountID, target.Regions, kinds...) {
			if only != nil && !only[unit.Key()] {
				continue
			}
			if unit.Service == snapshot.ChangeService {
				changeUnits[unit.Key()] = true
				continue
			}
			report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeCommitted, Calls: 1})
		}
		if len(changeUnits) == 0 {
			return report, nil
		}
		polled, err := collector.sync(ctx, target, []Kind{KindChanges}, changeUnits)
		if err != nil {
			return report, err
		}
		for _, unit := range polled.Units {
			if unit.Unit.Region == region && unit.Outcome == OutcomeCommitted {
				pair, err := h.store.ChangePair(ctx, productionAccount, region)
				if err != nil {
					return report, err
				}
				*polls = append(*polls, quietPoll{at: clock.Now(), stored: pair.PollEvery})
			}
		}
		report.Units = append(report.Units, polled.Units...)
		return report, nil
	}
	return scheduler
}

// Two replicas share one store while a Region goes quiet. The switch to
// the quiet interval is decided from the pair's stored poll interval under
// its lock, not from what each process remembers: one poll makes the
// switch, on the short cadence the pair is still judged on, and no poll
// follows sooner than the stored interval allows. A replica that only
// found the pair polled (a poll that stored nothing) has not made the
// switch: when the replica that polled stops, the other one still makes
// it on time.
func TestReplicasMakeOneQuietSwitchPoll(t *testing.T) {
	const region, base = "eu-west-1", 5 * time.Minute
	for _, tc := range []struct {
		name string
		// awake is how long each replica sees the Region woken; stopAt
		// is when the first replica stops (zero: never).
		awake  [2]time.Duration
		stopAt time.Duration
	}{
		{name: "both quiet together", awake: [2]time.Duration{time.Hour, time.Hour}},
		{name: "the polling replica stops", awake: [2]time.Duration{time.Hour, time.Hour}, stopAt: time.Hour},
		{name: "the other replica went quiet first", awake: [2]time.Duration{70 * time.Minute, time.Hour}, stopAt: 67 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &fakeClock{now: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)}
			h := harnessAt(t, fakeaws.ScenarioChangesQuiet, clock)
			var polls []quietPoll
			replicas := []*Scheduler{newQuietReplica(t, h, clock, region, &polls), newQuietReplica(t, h, clock, region, &polls)}
			start := clock.Now()
			for index, replica := range replicas {
				replica.mu.Lock()
				replica.woken[productionAccount+"/"+region] = start.Add(tc.awake[index])
				replica.mu.Unlock()
			}
			for clock.Now().Before(start.Add(3 * time.Hour)) {
				if tc.stopAt == 0 || clock.Now().Before(start.Add(tc.stopAt)) {
					replicas[0].RunDue(context.Background())
				}
				replicas[1].RunDue(context.Background())
				clock.Advance(15 * time.Second)
			}
			if len(polls) == 0 || polls[len(polls)-1].stored != QuietChangesInterval {
				t.Fatalf("polls %v; want the last to store %s", polls, QuietChangesInterval)
			}
			switches := 0
			for index := 1; index < len(polls); index++ {
				before, poll := polls[index-1], polls[index]
				gap := poll.at.Sub(before.at)
				if gap > before.stored+15*time.Second {
					t.Errorf("poll at %s came %s after the one before, which stored %s: the pair read as not checked in between",
						poll.at.Sub(start), gap, before.stored)
				}
				if gap < before.stored-base/2 {
					t.Errorf("poll at %s came %s after the one before, which stored %s: an extra poll", poll.at.Sub(start), gap, before.stored)
				}
				if before.stored < QuietChangesInterval && poll.stored == QuietChangesInterval {
					switches++
				}
			}
			if switches != 1 {
				t.Errorf("%d polls switched the pair to %s; want exactly one", switches, QuietChangesInterval)
			}
		})
	}
}
