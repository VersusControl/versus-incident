package services

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// onCallReady reports whether on-call can be started. When it was requested,
// globally or for this alert, but never set up at boot, it is skipped.
func onCallReady(id string) bool {
	if core.IsOnCallWorkflowInitialized() {
		return true
	}
	deliveryWarnings.Fail(slog.LevelWarn, "on-call", "off", "incident: %s asked for on-call, which was not enabled when Versus started, so nobody is paged; set oncall.enable and restart", id)
	return false
}

func (d *alertDelivery) startPageTimer() {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.onCall && !d.page.done && !d.closed {
		d.pageTimer = safego.AfterFunc(d.pageIn-time.Since(d.pageFrom), "incident: paging on-call", d.startPage)
	}
}

// pageNow pages on-call when nobody gets time to acknowledge.
func (d *alertDelivery) pageNow() {
	d.mu.Lock()
	now := d.onCall && !d.waits
	d.mu.Unlock()
	if now {
		d.startPage()
	}
}

// startPage gives on-call its turn, once. It also runs when some channels
// failed: partial delivery is exactly the case where paging matters most.
func (d *alertDelivery) startPage() {
	if !d.takePageTurn() {
		return
	}
	d.queuePage()
}

// queuePage lets the page of an alert that is not stored pass those that ask the
// storage first. During an outage each of them waits for an answer in one of the
// few places, and the sender of this one waits for its page.
func (d *alertDelivery) queuePage() {
	task := &sendTask{source: d.share, targets: d.onCallTargets, since: d.accepted, load: d.shouldPage, run: d.sendPage, after: d.pageDone, gaveWay: d.pageGaveWay}
	if d.pagesUnasked() {
		task.load, task.apart, task.run = nil, true, d.sendUnasked
	}
	if !d.sender.lane(onCallLane).add(task) {
		safego.Go("incident: a page without room", d.pageGaveWay)
	}
}

// pagesUnasked reports whether the storage knows nothing about the alert, so
// nobody can have acknowledged or paged it there.
func (d *alertDelivery) pagesUnasked() bool {
	return d.saved == nil || !d.isStored() && !d.isLost()
}

// sendUnasked is sendPage for such an alert. One that was stored while it waited
// for its turn is asked for after all.
func (d *alertDelivery) sendUnasked() time.Duration {
	if !d.pagesUnasked() {
		d.queuePage()
		return 0
	}
	return d.sendPage()
}

func (d *alertDelivery) takePageTurn() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.paging || d.page.done || d.closed {
		return false
	}
	d.paging = true
	if d.pageTimer != nil {
		d.pageTimer.Stop()
	}
	return true
}

const (
	// askAgain is the pause before the storage is asked again whether to page.
	askAgain = time.Second
	// minAsks is how often it is asked at least before on-call is paged without
	// an answer, while it does answer others. In a full queue two asks can be
	// far apart, and both failing says little.
	minAsks = 10
)

// shouldPage asks right before paging whether this replica has the delivery and
// nobody acknowledged the incident. A storage that gives no answer is asked
// again. During an outage it is asked once and gets little time, and on-call is
// paged all the same, as when it never answers this one.
func (d *alertDelivery) shouldPage() bool {
	if d.isClosed() {
		return false
	}
	if d.pagesUnasked() {
		return true
	}
	limit, down := storeLimit.get(), d.sender.storage.isDown()
	if down {
		limit /= 5
	}
	page, err := d.mayPage(limit)
	if d.isClosed() {
		return false
	}
	if d.askedInVain(err) || down && err != nil {
		return true
	}
	if err == nil {
		return page
	}
	safego.AfterFunc(askAgain, "incident: paging on-call", func() {
		if !d.isClosed() {
			d.queuePage()
		}
	})
	return false
}

// mayPage returns an error when the storage gives no answer.
func (d *alertDelivery) mayPage(limit time.Duration) (bool, error) {
	calls := &d.sender.storage
	if d.pendingStore() == nil {
		rec, err := stored(calls, limit, func(context.Context) (*storage.IncidentRecord, error) { return d.saved.GetIncident(d.id) })
		if err == nil && rec.AckedAt != nil {
			d.acknowledged()
			return false, nil
		}
		if !isStoreFailure(err) {
			err = nil
		}
		return true, err
	}
	check, err := d.takePage(limit)
	switch {
	case errors.Is(err, errPageLeft):
		return false, nil
	case err != nil:
		return false, err
	case check.Holder == storage.HeldByAnother,
		check.Holder == storage.HeldByNone && check.Status != "" && d.isFinished(check.Status, check.LastSeen):
		d.lost()
		return false, nil
	case check.Holder == storage.HeldByNone:
		// The storage lost it, so it is stored again first.
		err := d.recordResult()
		return err == nil && !d.isClosed(), err
	case check.Paged:
		d.learn(storage.DeliveryFact{Paged: true})
		d.recordSoon()
		return false, nil
	case check.Acked, check.Resolved && !d.autoResolve:
		d.acknowledged()
		return false, nil
	}
	return true, nil
}

// errPageLeft says that another process pages for the alert.
var errPageLeft = errors.New("the page is left to another process")

// takePage waits for a result that is being written: that was made before the
// page had its turn, and would free the delivery again. When that write left the
// alert to others, or no page starts here any more, taking it back would keep
// them from it for as long as a hold lasts.
func (d *alertDelivery) takePage(limit time.Duration) (storage.DeliveryCheck, error) {
	d.recording <- struct{}{}
	defer func() { <-d.recording }()
	if d.isClosed() || d.isKnown() && d.sender.startsNoMore() {
		return storage.DeliveryCheck{}, errPageLeft
	}
	pending := d.pendingStore()
	return stored(&d.sender.storage, limit, func(ctx context.Context) (storage.DeliveryCheck, error) {
		return pending.TakePage(ctx, d.sender.hold(), d.ref())
	})
}

// askedInVain counts the asks in a row without an answer, and reports whether
// they are enough.
func (d *alertDelivery) askedInVain(err error) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		d.asks = 0
		return false
	}
	if d.asks == 0 {
		d.askedAt = time.Now()
	}
	d.asks++
	return d.asks >= minAsks && time.Since(d.askedAt) >= blindAfter
}

func (d *alertDelivery) acknowledged() {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	d.acked = true
	d.page.finish(nil)
}

func (d *alertDelivery) beginPage() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.closed || d.page.done || d.isKnownLocked() && d.sender.startsNoMore() {
		return false
	}
	d.page.running = true
	d.page.tries++
	return true
}

func (d *alertDelivery) sendPage() time.Duration {
	if !d.beginPage() {
		return 0
	}
	err := safego.Call("incident: paging on-call", func() error {
		ctx := context.Background()
		return d.sender.page(ctx, d.id, config.GetConfigForAlert(ctx, d.paramsNow()).OnCall)
	})
	if errors.Is(err, safego.ErrPanic) {
		err = errNotAskable
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.taken && err == nil {
		d.sender.tellLater(d.toldTo(), storage.DeliveryFact{ID: d.key, Sent: []string{}, Paged: true})
	}
	if d.closed || d.page.done {
		return 0
	}
	return d.page.ended(err)
}

// pageDone runs when the page has left its lane, also to be asked for again.
func (d *alertDelivery) pageDone() {
	if d.isPaged() {
		d.recordSoon()
	}
}

func (d *alertDelivery) isPaged() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.page.done
}

// isPagedHere reports whether on-call has the page, or may have.
func (d *alertDelivery) isPagedHere() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.onCall && (d.page.running || d.page.done)
}

// pageGaveWay is for a page without a place in the queue. The storage keeps it
// for later when it can.
func (d *alertDelivery) pageGaveWay() {
	if !d.shelvePage() {
		_ = d.recordResult()
	}
}

func (d *alertDelivery) shelvePage() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.closed || d.page.done {
		return false
	}
	if d.stored && d.pending != nil {
		d.page.shelved = true
		return true
	}
	d.page.finish(errPagesFull)
	return false
}

// onCallLocked is the result of on-call; nil when there is none to write.
func (d *alertDelivery) onCallLocked() *storage.OnCallDelivery {
	switch {
	case !d.onCall || d.acked:
		return nil
	case d.page.done && d.page.err != nil:
		return &storage.OnCallDelivery{Error: d.page.err.Error()}
	case d.page.done, d.waits && d.channelsDoneLocked():
		return &storage.OnCallDelivery{Triggered: true}
	}
	return nil
}
