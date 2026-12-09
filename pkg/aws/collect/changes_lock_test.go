package collect

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// sessionLocks is a shared backend whose poller locks behave like
// Postgres session locks: a key held by one poll is refused to every
// other, also in the same process. refused is called on each refusal.
type sessionLocks struct {
	feedProvider
	mu      sync.Mutex
	held    map[int64]bool
	refused func()
}

func (locks *sessionLocks) TryLockSession(_ context.Context, key int64) (func(), bool, error) {
	locks.mu.Lock()
	defer locks.mu.Unlock()
	if locks.held[key] {
		if locks.refused != nil {
			locks.refused()
		}
		return nil, false, nil
	}
	locks.held[key] = true
	return func() {
		locks.mu.Lock()
		defer locks.mu.Unlock()
		delete(locks.held, key)
	}, true, nil
}

func (locks *sessionLocks) SessionLockHeld(_ context.Context, key int64) (bool, error) {
	locks.mu.Lock()
	defer locks.mu.Unlock()
	return locks.held[key], nil
}

// The global CloudTrail stream and the us-east-1 pair share one poller
// lock and one CloudTrail. With us-east-1 read, the batch reads its pages
// once, in the us-east-1 poll, which records both pairs: the global
// stream's unit reads nothing and is neither busy nor failed, and both
// pairs are attempted in that batch.
func TestGlobalStreamReadsUSEast1ForBothRegionPairs(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	locks := &sessionLocks{feedProvider: storage.NewMemory().(feedProvider), held: map[int64]bool{}, refused: func() {}}
	store := snapshot.New(locks, tenancy.DefaultOrgScope())
	collector := New(store, h.limiter, WithHTTPClient(h.fake.HTTPClient()), WithSleep(noSleep), WithRetries(0), WithUnitWorkers(4))
	report, err := collector.Sync(context.Background(), target(productionAccount, "us-east-1"), KindChanges)
	if err != nil {
		t.Fatal(err)
	}
	for _, unit := range report.Units {
		switch unit.Unit.Region {
		case "us-east-1":
			if unit.Outcome != OutcomeCommitted {
				t.Errorf("us-east-1 poll = %s; want read", unit.Outcome)
			}
		case model.GlobalRegion:
			if unit.Outcome != OutcomeSkipped || unit.Busy || unit.Calls != 0 {
				t.Errorf("global stream unit = %+v; want read by the us-east-1 poll, no call of its own", unit)
			}
		}
	}
	for _, region := range []string{model.GlobalRegion, "us-east-1"} {
		statuses, err := store.Sync(context.Background(), snapshot.Query{Account: productionAccount, Region: region, Service: snapshot.ChangeService})
		if err != nil || len(statuses) != 1 || statuses[0].Sync.AttemptedAt.IsZero() || statuses[0].Sync.ErrorCode != "" {
			t.Fatalf("%s change state = %+v, %v; want read in this batch", region, statuses, err)
		}
	}
}

// A poll skipped because another replica holds its lock read nothing, so
// the scheduler keeps the unit due: the next pass tries it again, well
// before its interval, and once the lock is free it is read. A skip that
// lasts longer than the unit's interval is logged once.
func TestBusyChangePollStaysDue(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	var elsewhere atomic.Bool
	elsewhere.Store(true)
	var attempts atomic.Int64
	locks := &replicaHeld{feedProvider: storage.NewMemory().(feedProvider), elsewhere: &elsewhere, attempts: &attempts}
	store := snapshot.New(locks, tenancy.DefaultOrgScope(), snapshot.WithClock(clock.Now))
	var lines []string
	var linesMu sync.Mutex
	collector := New(store, h.limiter, WithHTTPClient(h.fake.HTTPClient()), WithSleep(noSleep), WithRetries(0), WithClock(clock.Now),
		WithLogger(func(format string, args ...any) {
			linesMu.Lock()
			defer linesMu.Unlock()
			lines = append(lines, format)
		}))
	tgt := target(productionAccount, "us-east-1")
	scheduler := NewScheduler(collector, func(context.Context) []Target { return []Target{tgt} },
		func() Intervals { return Intervals{} }, nil, WithSchedulerClock(clock.Now))
	interval := CadenceOf(snapshot.ChangeService, Intervals{})
	busyLines := func() int {
		linesMu.Lock()
		defer linesMu.Unlock()
		count := 0
		for _, line := range lines {
			if strings.Contains(line, "another replica holds its poll lock") {
				count++
			}
		}
		return count
	}
	scheduler.RunDue(context.Background())
	first := attempts.Load()
	if first == 0 {
		t.Fatal("the first pass did not try the change polls")
	}
	clock.Advance(schedulerTick)
	scheduler.RunDue(context.Background())
	if attempts.Load() <= first {
		t.Fatal("a poll skipped for a lock held elsewhere was counted as done: the next pass did not try it again")
	}
	if got := busyLines(); got != 0 {
		t.Fatalf("a short busy spell was logged %d times", got)
	}
	for passed := time.Duration(0); passed <= 2*interval; passed += schedulerTick {
		clock.Advance(schedulerTick)
		scheduler.RunDue(context.Background())
	}
	if got := busyLines(); got != 1 {
		t.Fatalf("busy lines = %d; want one for the us-east-1 poll, which reads the global stream too, for the whole streak", got)
	}
	elsewhere.Store(false)
	clock.Advance(schedulerTick)
	scheduler.RunDue(context.Background())
	statuses, err := store.Sync(context.Background(), snapshot.Query{Account: productionAccount, Region: model.GlobalRegion, Service: snapshot.ChangeService})
	if err != nil || len(statuses) != 1 || statuses[0].Sync.AttemptedAt.IsZero() {
		t.Fatalf("global stream after the lock freed = %+v, %v; want read", statuses, err)
	}
}

// replicaHeld is a shared backend where another replica holds every
// poller lock while elsewhere is set.
type replicaHeld struct {
	feedProvider
	elsewhere *atomic.Bool
	attempts  *atomic.Int64
}

func (locks *replicaHeld) TryLockSession(context.Context, int64) (func(), bool, error) {
	locks.attempts.Add(1)
	if locks.elsewhere.Load() {
		return nil, false, nil
	}
	return func() {}, true, nil
}
