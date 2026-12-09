package limit

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const callAccount, callRegion = "111111111111", "us-east-1"

func admit(t *testing.T, call *Call) {
	t.Helper()
	if err := call.Wait(context.Background()); err != nil {
		t.Fatalf("wait: %v", err)
	}
}

func mustWait(manager *Manager, call *Call) bool {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	_, wait := call.turn()
	return wait
}

// Requests in flight together that are all throttled answer one burst:
// they share one pause step, and none of them uses up a retry.
func TestConcurrentThrottlesShareOnePause(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	manager := newManager(1000, clock.Now)
	calls := []*Call{manager.Start(callAccount, callRegion), manager.Start(callAccount, callRegion), manager.Start(callAccount, callRegion)}
	for _, call := range calls {
		admit(t, call)
	}
	clock.now = clock.now.Add(time.Millisecond)
	for index, call := range calls {
		pause, counts := call.Throttled()
		if pause != baseBackoff || counts {
			t.Fatalf("throttle %d: pause %v, counts %v; want the one %v step, not counted", index, pause, counts, baseBackoff)
		}
	}
}

// After a throttle the account and Region recover one call at a time: the
// throttled call retries before a new one, alone, so a throttle on that
// retry counts; a request sent after the pause that is answered ends the
// recovery.
func TestRecoveryRunsOneCallAtATimeRetriesFirst(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	manager := newManager(1000, clock.Now)
	first, fresh := manager.Start(callAccount, callRegion), manager.Start(callAccount, callRegion)
	admit(t, first)
	clock.now = clock.now.Add(time.Millisecond)
	pause, counts := first.Throttled()
	if !counts {
		t.Fatal("a throttle on the only request in flight did not count")
	}
	if err := fresh.Wait(context.Background()); !errors.Is(err, ErrBackoff) {
		t.Fatalf("wait during the pause: %v; want backoff", err)
	}
	clock.now = clock.now.Add(pause)
	if !mustWait(manager, fresh) {
		t.Fatal("a new call went before the throttled call's retry")
	}
	admit(t, first)
	if !mustWait(manager, fresh) {
		t.Fatal("a second call was let in while the retry was in flight")
	}
	clock.now = clock.now.Add(time.Millisecond)
	if pause, counts = first.Throttled(); !counts || pause != 2*baseBackoff {
		t.Fatalf("throttled retry: pause %v, counts %v; want counted, doubled pause", pause, counts)
	}
	clock.now = clock.now.Add(pause)
	if !mustWait(manager, fresh) {
		t.Fatal("the throttled call lost its turn")
	}
	admit(t, first)
	first.Answered()
	first.End()
	done := make(chan error, 1)
	go func() { done <- fresh.Wait(context.Background()) }()
	if err := <-done; err != nil {
		t.Fatalf("new call after recovery: %v", err)
	}
	fresh.Answered()
	fresh.End()
	if manager.Paused(callAccount, callRegion) != 0 {
		t.Fatal("an answered request after the pause left the pause on")
	}
}

// A call that gives up hands its turn on.
func TestEndingCallPassesItsTurn(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	manager := newManager(1000, clock.Now)
	first, next := manager.Start(callAccount, callRegion), manager.Start(callAccount, callRegion)
	admit(t, first)
	clock.now = clock.now.Add(time.Millisecond)
	pause, _ := first.Throttled()
	clock.now = clock.now.Add(pause)
	admit(t, first)
	first.Abandon()
	first.End()
	if mustWait(manager, next) {
		t.Fatal("the turn stayed with a call that ended")
	}
}

// A throttle that comes in while a call waits for its token holds that
// call too: it is not sent into the pause.
func TestThrottleDuringTokenWaitHoldsTheCall(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	manager := newManager(1000, clock.Now)
	inFlight, waiting := manager.Start(callAccount, callRegion), manager.Start(callAccount, callRegion)
	admit(t, inFlight)
	manager.tokenGranted = func() {
		manager.tokenGranted = nil
		clock.now = clock.now.Add(time.Millisecond)
		inFlight.Throttled()
	}
	if err := waiting.Wait(context.Background()); !errors.Is(err, ErrBackoff) {
		t.Fatalf("wait across a throttle: %v; want backoff", err)
	}
}

// A lane's requests count among its parent's: a parent request throttled
// while a lane request was in flight met our own concurrency and does not
// use up a retry.
func TestLaneRequestsCountAmongTheParents(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	manager := newManager(1000, clock.Now)
	lane := manager.Lane(CloudTrailLane, CloudTrailMaxRPS)
	trail, other := lane.Start(callAccount, callRegion), manager.Start(callAccount, callRegion)
	admit(t, trail)
	admit(t, other)
	clock.now = clock.now.Add(time.Millisecond)
	if _, counts := other.Throttled(); counts {
		t.Fatal("a throttle that met a lane request in flight counted")
	}
	trail.Answered()
	trail.End()
}

// A request that ended with no reply from AWS (a timeout, a cancel, a
// network failure) leaves the pause and the recovery as they were.
func TestAbandonedRequestKeepsThePause(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	manager := newManager(1000, clock.Now)
	first, next := manager.Start(callAccount, callRegion), manager.Start(callAccount, callRegion)
	admit(t, first)
	clock.now = clock.now.Add(time.Millisecond)
	pause, _ := first.Throttled()
	clock.now = clock.now.Add(pause)
	admit(t, first)
	first.Abandon()
	if !mustWait(manager, next) {
		t.Fatal("a request with no reply ended the recovery")
	}
	first.End()
}

// Many calls waiting at once during recovery all get their turn, one at a
// time, with no wakeup lost: a call cancelled while it waits, or while it
// holds the turn, passes the turn on.
func TestRecoveryTurnsPassAmongManyWaiters(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	manager := newManager(1000, clock.Now)
	retrier := manager.Start(callAccount, callRegion)
	admit(t, retrier)
	clock.now = clock.now.Add(time.Millisecond)
	pause, _ := retrier.Throttled()
	clock.now = clock.now.Add(pause)

	var active, overlaps atomic.Int32
	var group sync.WaitGroup
	const waiters = 8
	// Every waiter, the cancelled one too, is blocked on its turn before
	// the retrier gives its turn up.
	var seen sync.Map
	allBlocked := make(chan struct{})
	var blockedCount atomic.Int32
	manager.blocked = func(call *Call) {
		if _, again := seen.LoadOrStore(call, true); !again && blockedCount.Add(1) == waiters+1 {
			close(allBlocked)
		}
	}
	for range waiters {
		group.Add(1)
		go func() {
			defer group.Done()
			call := manager.Start(callAccount, callRegion)
			defer call.End()
			if err := call.Wait(context.Background()); err != nil {
				t.Errorf("waiter: %v", err)
				return
			}
			if active.Add(1) != 1 {
				overlaps.Add(1)
			}
			active.Add(-1)
			// The request ends with no reply, so the recovery goes on and
			// the next waiter needs the turn this one passes on.
			call.Abandon()
		}()
	}
	cancelled, cancel := context.WithCancel(context.Background())
	group.Add(1)
	go func() {
		defer group.Done()
		call := manager.Start(callAccount, callRegion)
		defer call.End()
		if call.Wait(cancelled) == nil {
			call.Abandon()
		}
	}()
	select {
	case <-allBlocked:
	case <-time.After(30 * time.Second): // hang guard
		t.Fatal("the waiters never blocked on their turn")
	}
	// The retrier goes first and gives up inside its turn.
	gone, stop := context.WithCancel(context.Background())
	stop()
	if err := retrier.Wait(gone); err == nil {
		t.Fatal("a cancelled retry was admitted")
	}
	retrier.End()
	cancel()

	done := make(chan struct{})
	go func() { group.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second): // hang guard: a lost wakeup leaves a waiter blocked
		t.Fatal("waiters still blocked; a turn was not passed on")
	}
	if overlaps.Load() != 0 {
		t.Fatalf("%d requests ran together during recovery; want one at a time", overlaps.Load())
	}
}
