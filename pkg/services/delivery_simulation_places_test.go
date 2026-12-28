package services

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// These are the rules for the places of alerts in the storage, for requests as
// a whole, and for an alert that ends the process.

const (
	// busyStoring is how many requests are under way when a process may refuse
	// one more for that.
	busyStoring = 64
	// savesWithin is how long an alert may keep a place that was not stored.
	savesWithin = storage.IncidentCallTimeout + time.Second

	// maxLeft is how many alerts may have a place, maxLeftOfSource how many of
	// one source, and alwaysLeft what a source may have when all are taken. They
	// are written out, so a wrong default is found.
	maxLeft, maxLeftOfSource, alwaysLeft = 100_000, 10_000, 100

	// maxWhileDown is how many more a process takes in while the storage is down,
	// when only the memory limits them: 96 and 16 MiB, and each needs 2 KiB.
	maxWhileDown = 112 << 20 / (2 << 10)
	// downAfter is how long the storage fails before a process counts it as down,
	// from the start of the first call that failed.
	downAfter = 15*time.Second - storage.IncidentCallTimeout
)

func (w *simWorld) triesToStore(recs []*storage.IncidentRecord) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, rec := range recs {
		if a := w.byID[rec.ID]; a != nil {
			a.storeTried = true
		}
	}
}

// openRequests is how many requests the process has not answered.
func (p *simProcess) openRequests() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests
}

// wasStopped reports whether the process ended the way SIGTERM ends it.
func (p *simProcess) wasStopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.handing != nil
}

// wasDown reports whether the storage may have been down for p at that time, so
// long that alerts took no places.
func (p *simProcess) wasDown(at time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hadTroubleLocked(at.Add(-checkedWithin), at) && p.hadTroubleLocked(at.Add(-downAfter-time.Second), at.Add(-downAfter))
}

// tookPlace reports whether the alert may have had a place at any time since
// then.
func (a *simAlert) tookPlace(since time.Time) bool {
	switch {
	case a.noRoom:
		return false
	case !a.freed.IsZero():
		return !a.freed.Before(since)
	case a.addedAt.IsZero() && a.lostBy == nil:
		return !a.asked.Add(savesWithin).Before(since)
	}
	return true
}

// hasPlace reports whether the alert has a place for sure.
func (a *simAlert) hasPlace() bool {
	return !a.addedAt.IsZero() && a.removed.IsZero() && a.lostBy == nil && a.freed.IsZero() && !a.done()
}

// isFullLocked reports whether the source of an alert may have had so many
// places during its request, or all sources together, that the request did not
// fit. A source that has nothing waiting always gets in.
func (w *simWorld) isFullLocked(a *simAlert) bool {
	own, all := w.plan.crowded[shareOf(a.source)], a.together
	for _, count := range w.plan.crowded {
		all += count
	}
	for _, other := range w.alerts {
		if other.request == a.request || !other.tookPlace(a.asked) {
			continue
		}
		all++
		if other.source == a.source {
			own++
		}
	}
	return own > 0 && (own+a.together > maxLeftOfSource || all > maxLeft && own+a.together > alwaysLeft)
}

// checkRequest looks at the answers of one request together.
func (w *simWorld) checkRequest(p *simProcess, alerts []*simAlert, outcomes []IntakeOutcome) {
	if p.isDead() {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	refused := 0
	for _, outcome := range outcomes {
		if errors.Is(outcome.Err, ErrNoRoom) {
			refused++
		}
	}
	if refused > 0 && refused < len(outcomes) {
		w.failLocked("split", "of the %d alerts in the request of %s, %d were refused for want of room and the others not", len(outcomes), alerts[0].title, refused)
	}
	for i, a := range alerts {
		noRoom, tried := errors.Is(outcomes[i].Err, ErrNoRoom), len(a.arrivals(lark))+len(a.arrivals(teams))+len(a.arrivals(onCallPage))
		landed := (!a.addedAt.IsZero() || !a.removed.IsZero()) && !w.plan.stressed() && !p.hadTrouble(a.asked.Add(-checkedWithin), time.Now())
		if noRoom && (tried > 0 || landed) {
			w.failLocked("stored", "%s was refused for want of room after it was stored or sent", a.title)
		}
		if !noRoom && !a.storeTried && !p.isStopping() && !p.hadTrouble(a.asked.Add(-time.Minute), time.Now()) {
			w.failLocked("not asked", "%s got the answer %v and %d messages, and the storage was never asked to keep it", a.title, outcomes[i].Err, tried)
		}
	}
	down := p.wasDown(alerts[0].asked)
	for _, a := range alerts {
		a.whileDown = down
	}
	if outcomes[0].Err == nil && outcomes[0].Stored {
		w.checkPlacesLocked(alerts[0])
	}
}

// checkPlacesLocked looks whether the source of an accepted alert has more
// places than it may have.
func (w *simWorld) checkPlacesLocked(a *simAlert) {
	own, down, before := 0, 0, w.plan.crowded[shareOf(a.source)]
	for _, other := range w.alerts {
		if other.source != a.source || !other.hasPlace() {
			continue
		}
		if other.whileDown {
			down++
			continue
		}
		own++
		if other.asked.Before(a.asked) {
			before++
		}
	}
	all := 0
	for _, count := range w.plan.crowded {
		all += count
	}
	limit := maxLeftOfSource - w.plan.crowded[shareOf(a.source)]
	if all >= maxLeft {
		limit = min(limit, alwaysLeft)
	}
	if down > maxWhileDown {
		w.failLocked("room", "%d alerts of the source of %s came in while the storage was down, and the memory is for %d", down, a.title, maxWhileDown)
	}
	if own > limit && before > 0 && !a.whileDown {
		w.failLocked("room", "%s was accepted, and %d alerts of its source have a place, where %d may", a.title, own, limit)
	}
}

// simDeadly is an alert whose sending ends the process each time.
type simDeadly struct {
	title, channel string
	// ends is how often it did.
	ends int
	// full is what was sent before it had to be short.
	full string
}

const (
	// aloneFrom is after how many ends the alert is sent alone and in short, and
	// failsFrom after how many it is not sent any more.
	aloneFrom = 2
	failsFrom = 5
)

// whatIsSent is everything a channel gets of an alert.
func whatIsSent(incident *m.Incident, short bool) string {
	var keys []string
	for key, value := range *incident.Content {
		keys = append(keys, fmt.Sprintf("%q: %v", key, value))
	}
	slices.Sort(keys)
	return fmt.Sprint(strings.Join(keys, ", "), incident.Resolved, short)
}

// endsProcess ends the process when it sends the deadly alert.
func (w *simWorld) endsProcess(p *simProcess, channel string, incident *m.Incident, short bool) bool {
	w.mu.Lock()
	d, a := w.deadly, w.byID[incident.ID]
	if d == nil || a == nil || a.title != d.title || channel != d.channel || p.isDead() {
		w.mu.Unlock()
		return false
	}
	w.checkDeadlyLocked(p, a, whatIsSent(incident, short))
	a.tries[channel] = append(a.tries[channel], &simTry{by: p, began: time.Now()})
	d.ends++
	a.deadly = true
	ends := d.ends
	if ends == 2*failsFrom {
		w.deadly = nil // the other rules can still be checked
	}
	w.mu.Unlock()
	w.notef("sending %s ends %s", a.title, p.name)
	repaired := w.breaks()
	w.bury(p)
	w.sending.Go(func() {
		defer repaired()
		p.sender.drain(0)
		p.freeReaders()
		w.reopen()
		passTime(w.between("down for", time.Second, 20*time.Second))
		w.start(fmt.Sprint("after", ends))
	})
	return true
}

func (w *simWorld) checkDeadlyLocked(p *simProcess, a *simAlert, sent string) {
	d := w.deadly
	if d.ends < aloneFrom {
		d.full = sent
		return
	}
	w.sentAlone = true
	if d.ends >= failsFrom {
		w.failLocked("deadly", "%s ended the process %d times and is sent again", a.title, d.ends)
	}
	if sent == d.full {
		w.failLocked("deadly", "%s ended the process %d times and is still sent in full", a.title, d.ends)
	}
	for _, other := range w.alerts {
		for _, target := range simTargets[:2] {
			if tries := other.tries[target]; len(tries) > 0 && tries[len(tries)-1].by == p && tries[len(tries)-1].ended.IsZero() {
				w.failLocked("deadly", "%s ended the process %d times and is sent next to %s", a.title, d.ends, other.title)
				return
			}
		}
	}
}

// endedProcess is how often a process ended while it sent the alert.
func (a *simAlert) endedProcess() (count int) {
	for _, target := range simTargets[:2] {
		for _, try := range a.tries[target] {
			if try.ended.IsZero() {
				count++
			}
		}
	}
	return count
}

// checkGivenUpLocked looks at an alert whose incident says that a target
// failed: a service refused it, or the process ended too often while it was
// being sent there.
func (w *simWorld) checkGivenUpLocked(a *simAlert, target string) {
	if a.unreadable || len(a.lostWith) > 0 || w.nobodyRan >= 50*time.Minute {
		return
	}
	for _, try := range a.tries[target] {
		if try.failed || try.ended.IsZero() && try.by.wasStopped() {
			return // the incident says that it may have arrived
		}
	}
	if ended := a.endedProcess(); ended < failsFrom {
		w.failLocked("gave up", "%s has failed on %s, and no service refused it; the process ended %d times while it was sent", a.title, target, ended)
	}
}
