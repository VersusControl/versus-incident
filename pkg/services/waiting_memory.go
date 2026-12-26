package services

import (
	"log/slog"
	"sync"
)

const (
	// waitingMemory bounds what stays in memory of all alerts that are not
	// finished, without their content, which keptMemory bounds. An alert the
	// storage has leaves memory after a minute, so this is what may come in that
	// time: about 45,000 alerts.
	waitingMemory = 96 << 20
	// alwaysMemory is what a source gets also when others use all of it, and
	// extraMemory is what all sources together get that way.
	alwaysMemory = 256 << 10
	extraMemory  = 16 << 20

	// MaxAlertMemory is the most that all alerts in work use at once: what waits,
	// the texts, and what each lane reads back from the storage. See
	// httpserver.MemoryLimits for what it has to fit into.
	MaxAlertMemory = waitingMemory + extraMemory + keptMemory + memoryLanes*laneMemory
	// memoryLanes are the lanes that read alerts back: one for each channel, and
	// the one for alerts that are sent alone.
	memoryLanes = 7

	// deliveryBytes is what an alert takes without its texts, and paramsBytes
	// what each set of parameters does.
	deliveryBytes = 2 << 10
	paramsBytes   = 400
)

// waitingBytes counts the memory of the alerts of each source.
type waitingBytes struct {
	mu   sync.Mutex
	held int64
	of   map[string]int64
}

func newWaitingBytes() *waitingBytes { return &waitingBytes{of: map[string]int64{}} }

// takeAll counts the alerts of one request, or none of them when there is no
// memory for all.
func (w *waitingBytes) takeAll(source string, deliveries []*alertDelivery) bool {
	need := int64(0)
	for _, d := range deliveries {
		need += d.weight()
	}
	if !w.take(source, need) {
		deliveryWarnings.Fail(slog.LevelWarn, "waiting memory", "full", "incident: the alerts that wait to be sent use all the memory they may have (%d MB), so the next ones are refused and their senders have to send them again; check that your channels answer, and what sends so many alerts", waitingMemory>>20)
		return false
	}
	for _, d := range deliveries {
		d.isWeighed()
	}
	return true
}

func (w *waitingBytes) take(source string, need int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.held+need > waitingMemory && (w.held+need > waitingMemory+extraMemory || w.of[source]+need > alwaysMemory) {
		return false
	}
	w.changeLocked(source, need)
	return true
}

func (w *waitingBytes) change(source string, by int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.changeLocked(source, by)
}

func (w *waitingBytes) changeLocked(source string, by int64) {
	w.held += by
	if w.of[source] += by; w.of[source] <= 0 {
		delete(w.of, source)
	}
}

// weight is the memory the alert takes without its content.
func (d *alertDelivery) weight() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.weightLocked()
}

func (d *alertDelivery) weightLocked() int64 {
	total := deliveryBytes + d.factBytes + int64(len(d.notice))
	add := func(params map[string]string) {
		if len(params) == 0 {
			return
		}
		total += paramsBytes
		for name, value := range params {
			total += int64(len(name) + len(value))
		}
	}
	if d.params != nil && !d.onlyRouting {
		add(*d.params)
	}
	add(d.routing)
	if d.record != nil {
		total += int64(min(len(d.record.Title), maxSmallTitle) + min(len(d.record.Service), maxSmallTitle))
	}
	return total
}

// isWeighed notes that the alert is counted with its weight of now.
func (d *alertDelivery) isWeighed() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.weighed = d.weightLocked()
}

// weighAgainLocked counts an alert whose weight has changed, or that is not
// counted yet because it did not come with a request; an alert that has ended
// weighs nothing.
func (d *alertDelivery) weighAgainLocked() {
	now := int64(0)
	if !d.closed {
		now = d.weightLocked()
	}
	if now != d.weighed {
		d.sender.waiting.change(d.share, now-d.weighed)
		d.weighed = now
	}
}
