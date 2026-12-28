package services

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
)

const (
	// settling is the loop that writes the results that are still to be stored.
	settling = "incident: storing results"
	// telling is the loop that tells the storage what was sent, many alerts in
	// one call. It has no part in the answers to senders, so it keeps none waiting.
	telling = "incident: telling what was sent"
	// maxWriting is how many results are written at the same time.
	maxWriting = 16
	// storedAtOnce is how many alerts the storage does not have go into one call.
	storedAtOnce = 8
	// maxPairs bounds how many calls are chosen in one look.
	maxPairs = 1024
	// oldestOf is every how many calls one goes to the result that has waited
	// longest, whatever others are more important.
	oldestOf = 4
	// leavingOrder is the order of alerts without a result, which are only handed
	// over.
	leavingOrder = 3
)

// retryResultAfter is how long a result that could not be stored waits for its
// next try.
var retryResultAfter = newTimeLimit(5 * time.Second)

// writeTurns says how many results may be written now. A slow storage gets
// fewer at a time: in a long queue for its connections none would be done
// before its time is over, and the next ones neither.
type writeTurns struct {
	mu            sync.Mutex
	writing, less int
	settling      bool
	// picked counts the turns of the results that were put off.
	picked int
}

// enter takes a place for a new result. While older ones are being written, it
// has to wait for its turn among them.
func (t *writeTurns) enter() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.settling || t.writing >= maxWriting-t.less {
		return false
	}
	t.writing++
	return true
}

// leave gives the place back.
func (t *writeTurns) leave(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writing--
	t.learnLocked(err)
}

// learn adapts the number to how a call went.
func (t *writeTurns) learn(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.learnLocked(err)
}

func (t *writeTurns) learnLocked(err error) {
	if isSlow(err) {
		t.less = maxWriting - max(1, (maxWriting-t.less)/2)
	} else {
		t.less = max(0, t.less-1)
	}
}

// settle notes whether older results are being written.
func (t *writeTurns) settle(on bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.settling = on
}

// isForOldest reports whether the next turn goes to the result that has waited
// longest.
func (t *writeTurns) isForOldest() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.picked++
	return t.picked%oldestOf == 0
}

func (t *writeTurns) atOnce() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return maxWriting - t.less
}

func isSlow(err error) bool {
	return errors.Is(err, errStoreSlow) || errors.Is(err, errStoreBusy) || errors.Is(err, context.DeadlineExceeded)
}

// recordSoon writes the result now, or in its turn when many are being written.
func (d *alertDelivery) recordSoon() {
	if !d.sender.turns.enter() {
		d.putOff()
		signal(d.sender.putOff)
		return
	}
	err := errStoreSlow
	defer func() { d.sender.turns.leave(err) }()
	err = d.recordResult()
}

func (d *alertDelivery) putOff() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.newResult = true
	d.sender.resultCame.Store(true)
	if d.unsettledAt.IsZero() {
		d.unsettledAt = time.Now()
	}
}

// settle writes the results that are not stored so far, and hands over the alerts
// that this process has no place for. After a few it looks
// again which are the most important, because a pass can take minutes, and new
// ones keep coming. One that fails has its next turn after retryResultAfter, in
// this pass or a later one: each new result starts one, and must not start all
// the others with it. It stops when the storage is too slow for one at a time.
// A long look ends early once the storage takes something again, and after
// retryResultAfter, so a new result does not wait for all that was chosen before.
func (s *alertSender) settle() {
	s.turns.settle(true)
	defer s.turns.settle(false)
	if s.hasUntold() {
		signal(s.toTell)
	}
	atOnce, pairs := s.turns.atOnce(), 0
	for ; ; atOnce = s.turns.atOnce() {
		s.giveUpSent()
		pairs = max(pairs, atOnce)
		s.resultCame.Store(false)
		calls, onlyLeaving := s.nextWrites(time.Now().Add(-retryResultAfter.get()), pairs)
		if len(calls) == 0 {
			return
		}
		var silent, taken atomic.Bool
		looked, long := time.Now(), pairs > atOnce && !onlyLeaving
		inParallel(settling, atOnce, calls, func(call func() error) bool {
			err := call()
			s.turns.learn(err)
			if isSlow(err) {
				silent.Store(true)
			}
			if err == nil {
				taken.Store(true)
			}
			enough := (long || onlyLeaving) && time.Since(looked) >= retryResultAfter.get() || long && taken.Load() ||
				onlyLeaving && (s.resultCame.Load() || s.startsUntil.Load() != nil)
			return !silent.Load() && !enough
		})
		if silent.Load() && atOnce == 1 {
			return
		}
		pairs = pairsAfter(pairs, taken.Load() || silent.Load())
	}
}

// pairsAfter is how many calls the next look of a pass finds, at least. While the
// storage refuses all of them at once it does not matter which come first, and to
// look at thousands of alerts again after every few would keep the server busy.
func pairsAfter(pairs int, answered bool) int {
	if answered {
		return 0
	}
	return min(2*pairs, maxPairs)
}

// hasUntold reports whether the storage has to be told what was sent without a
// wait for the results: for alerts of others, and when there are more results
// than are written at once.
func (s *alertSender) hasUntold() bool {
	if len(s.untoldNow()) > 0 {
		return true
	}
	count := 0
	for _, d := range s.activeList() {
		if fact := d.untold(); len(fact.Sent) > 0 || fact.Paged {
			count++
		}
	}
	return count > maxWriting
}

// unsettled is an alert with a result to store.
type unsettled struct {
	*alertDelivery
	order   int
	triedAt time.Time
	missing bool // the storage does not have the alert at all
}

// nextWrites are the calls that store the most important results, of those that
// were not tried since then. Alerts that are missing in the storage come first
// and take turns with results of the others, so neither waits for all of the
// other. Every oldestOf-th turn goes to the one that waits longest.
//
// Without a result there are only alerts to hand over. Then it returns many at
// once, or looking at all of them for every few would take longer than writing
// them; onlyLeaving tells the caller to stop when a result comes.
func (s *alertSender) nextWrites(since time.Time, pairs int) (calls []func() error, onlyLeaving bool) {
	var there, missing []unsettled
	onlyLeaving = true
	for _, d := range s.activeList() {
		u, ok := d.toSettle(since)
		if !ok {
			continue
		}
		onlyLeaving = onlyLeaving && u.order == leavingOrder
		if u.missing {
			missing = append(missing, u)
		} else {
			there = append(there, u)
		}
	}
	for _, some := range [][]unsettled{there, missing} {
		slices.SortStableFunc(some, func(a, b unsettled) int {
			return cmp.Or(cmp.Compare(a.order, b.order), a.triedAt.Compare(b.triedAt))
		})
	}
	if onlyLeaving {
		pairs = max(pairs, maxPairs)
	}
	for range pairs {
		if len(missing) == 0 && len(there) == 0 {
			break
		}
		if !onlyLeaving && s.turns.isForOldest() {
			oldestFirst(missing)
			oldestFirst(there)
		}
		if some := missing[:min(len(missing), storedAtOnce)]; len(some) > 0 {
			missing = missing[len(some):]
			calls = append(calls, func() error { return s.storeAgain(some) })
		}
		if len(there) > 0 {
			calls, there = append(calls, there[0].recordResult), there[1:]
		}
	}
	return calls, onlyLeaving
}

// oldestFirst puts the one that waits longest before the others.
func oldestFirst(some []unsettled) {
	oldest := 0
	for i, u := range some {
		if u.triedAt.Before(some[oldest].triedAt) {
			oldest = i
		}
	}
	if oldest > 0 {
		u := some[oldest]
		copy(some[1:], some[:oldest])
		some[0] = u
	}
}

// toSettle reports whether there is a result to store that was not tried since
// then. What is still to be sent would be lost with this process, and a page
// that others don't know of would be repeated, so these come first, before all a
// page taken over from another process, which may have paged as well. An alert is
// sent by nobody while it is unsure whether it was left to others. Alerts that are
// only handed over come last. Among equals it goes by the time since the last try.
func (d *alertDelivery) toSettle(since time.Time) (unsettled, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.toLeaveLocked() {
		return unsettled{alertDelivery: d, order: leavingOrder, triedAt: d.leaves}, true
	}
	if d.closed || d.unsettledAt.IsZero() || !d.newResult && !d.triedAt.Before(since) {
		return unsettled{}, false
	}
	u := unsettled{alertDelivery: d, order: 2, triedAt: d.triedAt, missing: !d.stored}
	switch paged := d.onCall && d.page.done; {
	case !u.missing && paged && d.resumed:
		u.order = 0
	case u.missing && !d.onlyRecordLocked(), !u.missing && paged, !d.unsureSince.IsZero():
		u.order = 1
	}
	if u.triedAt.Before(d.unsettledAt) {
		u.triedAt = d.unsettledAt
	}
	return u, true
}

// toLeaveLocked reports whether the alert has no result to store and is only to be
// handed over. When Versus stops, that is done for all alerts at the end, and
// must not delay the results that the stop waits for.
func (d *alertDelivery) toLeaveLocked() bool {
	return !d.leaves.IsZero() && d.unsettledAt.IsZero() && d.sender.startsUntil.Load() == nil && d.mayLeaveLocked()
}

// storeAgain stores alerts that are missing in the storage in one call. When it
// refuses that, each is tried alone.
func (s *alertSender) storeAgain(some []unsettled) (err error) {
	var alone []*alertDelivery
	defer func() {
		for _, d := range alone {
			if e := d.recordResult(); isSlow(e) {
				err = e
				return
			}
		}
	}()
	var records []*storage.IncidentRecord
	var left []*storage.PendingDelivery
	var together []*alertDelivery
	var writes []outcomeToWrite
	pending, resumable := some[0].saved.(storage.PendingDeliveryStore)
	for _, u := range some {
		d := u.alertDelivery
		if !resumable || d.saved != some[0].saved || d.isUnstorable() {
			alone = append(alone, d)
			continue
		}
		select {
		case d.recording <- struct{}{}:
			defer func() { <-d.recording }()
		default:
			alone = append(alone, d) // once the write in progress is done
			continue
		}
		w, ok := d.toWrite()
		if !ok {
			continue
		}
		if w.record == nil || d.isStored() {
			alone = append(alone, d)
			continue
		}
		d.triesToSave()
		together, writes, records = append(together, d), append(writes, w), append(records, w.record)
		if w.left != nil {
			left = append(left, w.left)
		}
	}
	if len(together) == 0 {
		return nil
	}
	hold := s.hold()
	hold.Again = true
	err = s.storage.doIn(workCalls, storeLimit.get(), func(ctx context.Context) error { return pending.AddIncidents(ctx, records, left, hold) })
	if err != nil && !isStoreFailure(err) || storage.RefusesRecord(err) || errors.Is(err, storage.ErrIncidentExists) || errors.Is(err, storage.ErrUnsupported) {
		alone = append(alone, together...)
		return nil
	}
	for i, d := range together {
		if err == nil {
			d.isStoredWith(pending)
		}
		d.recorded(writes[i], err)
	}
	return err
}
