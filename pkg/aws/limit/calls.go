package limit

import (
	"context"
	"time"
)

// Call is one API call made through the limiter, with its retries. Calls
// of one account and Region share a pause and adapt to throttling
// together:
//
//   - A throttling reply pauses the account and Region. Replies to
//     requests that were already in flight when the pause began answer the
//     same burst: they join the pause rather than grow it again.
//   - Until a request sent after the pause is answered, the account and
//     Region recover: one call sends at a time, and a call retrying a
//     throttled request goes before a new one. The call that sends keeps
//     its turn until its request is answered or it gives up, so its retry
//     is the next request.
//   - A throttling reply counts against the call's retries only when its
//     request was the only one in flight: one that met other requests of
//     ours was throttled for our own concurrency, and recovery makes the
//     retry run alone. A lane's requests (see Lane) count among its
//     parent's too, since AWS counts every request of the account.
//
// Start a Call, then for each request Wait, send, and report the answer
// with Throttled or Answered (or Abandon when nothing was sent); End it
// when the call is done.
type Call struct {
	manager *Manager
	item    *entry
	// shared is the parent's entry of a lane call, nil otherwise.
	shared *entry
	// sent is when the request in flight was admitted, seq (sharedSeq) the
	// count of requests started at that moment, and alone whether none
	// other was in flight then.
	sent      time.Time
	seq       uint64
	sharedSeq uint64
	alone     bool
	admitted  bool
	retrying  bool
}

// Start begins a call for the account and Region.
func (manager *Manager) Start(accountID, region string) *Call {
	call := &Call{manager: manager, item: manager.entry(accountID, region)}
	if manager.parent != nil {
		call.shared = manager.parent.entry(accountID, region)
	}
	return call
}

// Paused is how long the account and Region's throttling pause still
// lasts; zero when there is none.
func (manager *Manager) Paused(accountID, region string) time.Duration {
	item := manager.entry(accountID, region)
	manager.mu.Lock()
	defer manager.mu.Unlock()
	return max(item.backoffUntil.Sub(manager.now()), 0)
}

// Wait admits the call's next request. It returns ErrBackoff at once
// while the throttling pause lasts (the caller waits Paused out and asks
// again); during recovery it blocks until it is the call's turn; then it
// takes a token from the account and Region's bucket. Both are checked
// again once the token is granted: a throttle that came in while the call
// waited for its token holds the call too.
func (call *Call) Wait(ctx context.Context) error {
	manager, item := call.manager, call.item
	for {
		manager.mu.Lock()
		if manager.now().Before(item.backoffUntil) {
			manager.mu.Unlock()
			return ErrBackoff
		}
		if changed, wait := call.turn(); wait {
			manager.mu.Unlock()
			if manager.blocked != nil {
				manager.blocked(call)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-changed:
			}
			continue
		}
		manager.mu.Unlock()
		if err := item.limiter.Wait(ctx); err != nil {
			return err
		}
		if manager.tokenGranted != nil {
			manager.tokenGranted()
		}
		manager.mu.Lock()
		if manager.now().Before(item.backoffUntil) {
			manager.mu.Unlock()
			return ErrBackoff
		}
		if _, wait := call.turn(); wait {
			manager.mu.Unlock()
			continue
		}
		break
	}
	defer manager.mu.Unlock()
	now := manager.now()
	item.grants = append(prune(item.grants, now.Add(-Window)), now)
	item.started++
	call.sent, call.seq, call.alone, call.admitted = now, item.started, item.inflight == 0, true
	item.inflight++
	if call.shared != nil {
		parent := call.manager.parent
		parent.mu.Lock()
		call.shared.started++
		call.sharedSeq = call.shared.started
		call.alone = call.alone && call.shared.inflight == 0
		call.shared.inflight++
		parent.mu.Unlock()
	}
	return nil
}

// turn reports whether the call must wait for its turn while the account
// and Region recover, and the channel that signals the next change. It
// takes the turn when it is free, no request is in flight, and no
// throttled call waits to retry, or the call is one. The caller holds mu.
func (call *Call) turn() (chan struct{}, bool) {
	item := call.item
	if !item.recovering {
		return nil, false
	}
	if item.holder == nil && item.inflight == 0 && (call.retrying || item.retriers == 0) {
		item.holder = call
	}
	if item.holder != call || item.inflight > 0 {
		return item.changes(), true
	}
	return nil, false
}

// Throttled reports that the admitted request was throttled. It returns
// how long to pause before the retry, and whether the reply counts
// against the call's retries: only one to a request that ran alone does.
func (call *Call) Throttled() (pause time.Duration, counts bool) {
	manager, item := call.manager, call.item
	manager.mu.Lock()
	defer manager.mu.Unlock()
	counts = call.finish()
	now := manager.now()
	if item.backoff == 0 || !call.sent.Before(item.steppedAt) {
		item.step(now)
	}
	item.recovering = true
	if !call.retrying {
		call.retrying = true
		item.retriers++
	}
	item.notify()
	return max(item.backoffUntil.Sub(now), 0), counts
}

// Answered reports that the admitted request got an answer that is not a
// throttle. One sent after the latest pause began ends the pause and the
// recovery.
func (call *Call) Answered() {
	manager, item := call.manager, call.item
	manager.mu.Lock()
	defer manager.mu.Unlock()
	call.finish()
	if !call.sent.Before(item.steppedAt) {
		item.backoff, item.backoffUntil = 0, time.Time{}
		item.recovering = false
		if item.holder == call {
			item.holder = nil
		}
	}
	call.stopRetrying()
	item.notify()
}

// Abandon reports that the admitted request was not sent.
func (call *Call) Abandon() {
	manager, item := call.manager, call.item
	manager.mu.Lock()
	defer manager.mu.Unlock()
	call.finish()
	item.notify()
}

// End ends the call: its turn, if it held one, passes on.
func (call *Call) End() {
	manager, item := call.manager, call.item
	manager.mu.Lock()
	defer manager.mu.Unlock()
	call.finish()
	call.stopRetrying()
	if item.holder == call {
		item.holder = nil
	}
	item.notify()
}

// finish closes the admitted request, if any, and reports whether it ran
// alone. The caller holds mu.
func (call *Call) finish() bool {
	if !call.admitted {
		return false
	}
	call.admitted = false
	call.item.inflight--
	alone := call.alone && call.item.started == call.seq
	if call.shared != nil {
		// A lane holds its own lock, then its parent's; a parent never
		// takes a lane's.
		parent := call.manager.parent
		parent.mu.Lock()
		call.shared.inflight--
		alone = alone && call.shared.started == call.sharedSeq
		call.shared.notify()
		parent.mu.Unlock()
	}
	return alone
}

// stopRetrying drops the call from the retriers. The caller holds mu.
func (call *Call) stopRetrying() {
	if call.retrying {
		call.retrying = false
		call.item.retriers--
	}
}

// changes is the channel closed on the entry's next change. The caller
// holds mu.
func (item *entry) changes() chan struct{} {
	if item.changed == nil {
		item.changed = make(chan struct{})
	}
	return item.changed
}

// notify wakes the calls waiting on the entry. The caller holds mu.
func (item *entry) notify() {
	if item.changed != nil {
		close(item.changed)
		item.changed = nil
	}
}
