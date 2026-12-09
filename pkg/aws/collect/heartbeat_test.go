package collect

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// sharedClaimsStub is a backend that offers shared unit claims and grants
// none, so a scheduler on it runs as one replica of several without a
// database. The tests here replace how it marks the replica running.
type sharedClaimsStub struct {
	feedProvider
}

func (sharedClaimsStub) ClaimAWSUnits(context.Context, tenancy.OrgScope, storage.AWSUnitClaim) ([]storage.AWSUnitClaimResult, error) {
	return nil, nil
}

func (sharedClaimsStub) RenewAWSUnitClaims(context.Context, tenancy.OrgScope, storage.AWSUnitClaimRenew) (int64, error) {
	return 0, nil
}

func (sharedClaimsStub) ReleaseAWSUnitClaims(context.Context, tenancy.OrgScope, storage.AWSUnitClaimRelease) error {
	return nil
}

func (sharedClaimsStub) MarkAWSUnitsChanged(context.Context, tenancy.OrgScope, storage.AWSUnitChangeMark) error {
	return nil
}

func (sharedClaimsStub) AWSUnitClaimStates(context.Context, tenancy.OrgScope, storage.AWSUnitClaimQuery) ([]storage.AWSUnitClaimState, error) {
	return nil, nil
}

func (sharedClaimsStub) SeeAWSClaimHolder(context.Context, tenancy.OrgScope, storage.AWSClaimHolderSeen) error {
	return nil
}

// stubReplica is a scheduler of one account on a backend that shares
// claims, ticking every tick.
func stubReplica(t *testing.T, tick time.Duration, enabled func() bool) *Scheduler {
	t.Helper()
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	store := snapshot.New(sharedClaimsStub{feedProvider: storage.NewMemory().(feedProvider)}, tenancy.DefaultOrgScope())
	if !store.SharesUnits() {
		t.Fatal("the stub backend does not share claims: the test proves nothing")
	}
	collector := New(store, limit.NewManager(1000), WithHTTPClient(fake.HTTPClient()), WithSleep(noSleep), WithRetries(0))
	return NewScheduler(collector, func(context.Context) []Target { return []Target{target(productionAccount)} },
		func() Intervals { return sharedTestIntervals }, enabled, WithTick(tick))
}

// The running loop's heartbeat marks the replica running on every tick
// while a pass is still running, so the others see a replica with slow
// reads as running; it marks nothing as the start of a pass. Once the loop
// is stopped it has stopped too.
func TestHeartbeatMarksTheReplicaWhileAPassRuns(t *testing.T) {
	scheduler := stubReplica(t, time.Millisecond, nil)
	passing := make(chan struct{}, 1)
	release := make(chan struct{})
	var beats, passes atomic.Int64
	scheduler.seeHolderAt = func(ctx context.Context, account string, pass bool) error {
		if account != productionAccount {
			t.Errorf("marked account %q running; want %s", account, productionAccount)
		}
		if !pass {
			beats.Add(1)
			return nil
		}
		if passes.Add(1) == 1 {
			passing <- struct{}{}
			<-release
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scheduler.Start(ctx)
	waitFor(t, passing, "the first pass to start")
	from := beats.Load()
	eventually(t, "three heartbeats while the first pass runs", func() bool { return beats.Load() >= from+3 })
	if got := passes.Load(); got != 1 {
		t.Fatalf("passes started while the first one runs: %d; want 1", got)
	}
	cancel()
	close(release)
	waitFor(t, scheduler.Stopped(), "the loop to stop")
}

// The heartbeat loop marks the accounts of the latest pass on every tick,
// none while collection is off, and returns once its context ends.
func TestHeartbeatLoopMarksEachTickAndEndsWithItsContext(t *testing.T) {
	var enabled atomic.Bool
	enabled.Store(true)
	scheduler := stubReplica(t, time.Hour, enabled.Load)
	var beats atomic.Int64
	scheduler.seeHolderAt = func(ctx context.Context, account string, pass bool) error {
		if pass {
			t.Error("the heartbeat marked the start of a pass")
		}
		beats.Add(1)
		return nil
	}
	scheduler.beatAccounts([]Target{target(productionAccount), target("444455556666")})
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		scheduler.beatLoop(ctx, ticks)
	}()
	ticks <- time.Time{}
	ticks <- time.Time{}
	eventually(t, "two ticks' heartbeats of two accounts", func() bool { return beats.Load() == 4 })
	// The loop takes a tick only once the last one's heartbeat is done:
	// once the second tick with collection off is taken, the first was
	// handled, and both mark nothing.
	enabled.Store(false)
	ticks <- time.Time{}
	ticks <- time.Time{}
	cancel()
	waitFor(t, done, "the heartbeat loop to end with its context")
	if got := beats.Load(); got != 4 {
		t.Fatalf("heartbeats after ticks with collection off: %d; want 4", got)
	}
}

// heldBeatStore is a backend that shares claims and grants none, whose
// pass marks wait for the pass to be cancelled and whose first heartbeat
// write stays in flight until the test releases it.
type heldBeatStore struct {
	sharedClaimsStub
	stopped  func() <-chan struct{}
	inFlight chan struct{}
	release  chan struct{}
	released sync.Once
	beats    atomic.Int64
	late     atomic.Int64
}

func (store *heldBeatStore) SeeAWSClaimHolder(ctx context.Context, _ tenancy.OrgScope, seen storage.AWSClaimHolderSeen) error {
	if seen.Pass {
		<-ctx.Done()
		return ctx.Err()
	}
	select {
	case <-store.stopped():
		store.late.Add(1)
	default:
	}
	if store.beats.Add(1) == 1 {
		close(store.inFlight)
		<-store.release
	}
	return nil
}

// releaseBeat lets the held heartbeat write return; later calls do nothing.
func (store *heldBeatStore) releaseBeat() { store.released.Do(func() { close(store.release) }) }

// noNetwork refuses every request, so a pass cut short by its cancelled
// context reads nothing.
type noNetwork struct{}

func (noNetwork) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no network in this test")
}

// Stopped closes only once the heartbeat is done: a heartbeat write still
// in flight when the loop stops holds Stopped back, and once Stopped has
// closed, ticks mark nothing more, so a replica that reports itself stopped
// does not keep marking itself running.
func TestHeartbeatWritesNothingOnceTheLoopIsStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const tick = time.Second
		backend := &heldBeatStore{
			sharedClaimsStub: sharedClaimsStub{feedProvider: storage.NewMemory().(feedProvider)},
			inFlight:         make(chan struct{}),
			release:          make(chan struct{}),
		}
		store := snapshot.New(backend, tenancy.DefaultOrgScope())
		if !store.SharesUnits() {
			t.Fatal("the backend does not share claims: the test proves nothing")
		}
		collector := New(store, limit.NewManager(1000), WithHTTPClient(&http.Client{Transport: noNetwork{}}), WithSleep(noSleep), WithRetries(0))
		scheduler := NewScheduler(collector, func(context.Context) []Target { return []Target{target(productionAccount)} },
			func() Intervals { return sharedTestIntervals }, nil, WithTick(tick))
		backend.stopped = scheduler.Stopped
		ctx, cancel := context.WithCancel(context.Background())
		// On a failure, end the loop so the bubble does not deadlock.
		defer func() {
			cancel()
			backend.releaseBeat()
			<-scheduler.Stopped()
		}()
		scheduler.Start(ctx)
		waitFor(t, backend.inFlight, "a heartbeat write while the first pass runs")

		cancel()
		synctest.Wait()
		select {
		case <-scheduler.Stopped():
			t.Fatal("Stopped closed while a heartbeat write was still in flight")
		default:
		}
		backend.releaseBeat()
		waitFor(t, scheduler.Stopped(), "the loop to stop once the heartbeat write returns")

		// Ten more ticks of the bubble's clock after Stopped.
		<-time.After(10 * time.Minute)
		synctest.Wait()
		if got := backend.beats.Load(); got != 1 {
			t.Fatalf("heartbeat writes: %d; want 1, the one released before Stopped", got)
		}
		if got := backend.late.Load(); got != 0 {
			t.Fatalf("heartbeat writes started after Stopped: %d; want 0", got)
		}
	})
}
