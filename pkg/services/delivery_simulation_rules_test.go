package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
)

// These are the rules every run is held to. They use only what the storage
// committed, what the services received and what the sender was told, and never
// what the code under test thinks of its alerts.
//
//   - An alert answered with success is sent to every channel and paged, or its
//     incident shows a failure that really happened.
//   - One the sender was told to send again is not sent or paged after that
//     answer, except for what was under way.
//   - A message or page repeats only when a crash, a stop, a cut-off or a
//     database that lost writes kept its result from being stored, and once for
//     each of these at most.
//   - Nobody is paged after an acknowledgement the storage had.
//   - Every delivery ends, and alerts are not refused without a reason.
//   - An alert takes a place in the storage while it is stored and has to be
//     sent. The places of a source and of all are limited, and nothing else is a
//     reason to refuse one for want of room. A request is refused as a whole,
//     and then nothing of it is stored, sent or paged.
//   - The storage is asked to keep every alert that is not refused for that.
//   - An incident is not resolved by itself against the setting.
//   - An alert whose sending ends the process is sent alone and in short after
//     the second time, and fails after the fifth. No other alert does.
//
// What no code could do better is accepted and counted; see accept.

const (
	// askedWithin is how old the question may be that a page relies on.
	askedWithin = 20 * time.Second
	silent      = 9 * time.Second
	// pagedAfterChannels is how soon on-call is asked at least for an alert that
	// is not stored, once the channels have it.
	pagedAfterChannels = 5 * time.Second
	// asksToWait is the pause that a service asks for when it gets too much.
	asksToWait = 2 * time.Second
	// pagesUnstoredWithin is how soon on-call is paged for an alert that could
	// not be stored: nobody can wait for an acknowledgement then.
	pagesUnstoredWithin = 45 * time.Second

	lark, teams, onCallPage = "lark", "msteams", "page"

	// cutOffAfter is how long a process may be cut off from the storage before
	// others can have its alerts: the hold less one renewal and one more try.
	cutOffAfter = 60*time.Second - 15*time.Second - 10*time.Second
	// blindAfterSilence is the same for pages, which don't wait for a storage
	// that gives no answer.
	blindAfterSilence = 13 * time.Second
	// catchesUpWithin is how long a process gets to store what it has done after
	// it was cut off.
	catchesUpWithin = time.Minute
	// withdrawsWithin is how long it gets to remove what it refused, while the
	// storage answers: before the hold is over in any case.
	withdrawsWithin = 30 * time.Second
	// checkedWithin is how old the answer to the last check before a page may
	// be: one call.
	checkedWithin = 6 * time.Second
)

var simTargets = []string{lark, teams, onCallPage}

// simTry is one time a service was asked to take an alert.
type simTry struct {
	by           *simProcess
	began, ended time.Time
	arrived      bool // the service has it, whatever it answered
	failed       bool // it answered with an error
	limited      bool // it asked for a pause
	blind        bool // the storage had not said whether to page
	unsure       bool // nor who has the alert, for as long as a hold lasts
}

type simClaim struct {
	by *simProcess
	at time.Time
}

type simUnasked struct {
	*simEvent
	by *simProcess
}

// simAlert is what is known of one alert.
type simAlert struct {
	title, id string
	source    string
	asked     time.Time
	takenBy   *simProcess // which got the request
	answered  bool        // with success
	stored    bool        // as the answer said
	// refused is when the sender was told to send it again.
	refused time.Time
	// broken is set when the process was gone before it answered.
	broken bool
	// resolved is one that pages nobody.
	resolved bool
	// request names the request it came with, and together is how many did.
	request    string
	together   int
	deadly     bool      // sending it ended the process
	noRoom     bool      // refused for want of room
	storeTried bool      // the storage was asked to keep it
	freed      time.Time // when it gave its place back
	openAt     time.Time // when the storage got what is left; zero when nothing is
	unreadable bool
	wait       time.Duration

	tries map[string][]*simTry
	// sends and pages are the times it arrived.
	sends map[string][]time.Time
	pages []time.Time

	// What the storage committed.
	addedAt, lastCommit, acked time.Time
	durable                    map[string]time.Time // results by target
	removed                    time.Time            // withdrawn
	pageDue                    time.Time
	brokenBefore               time.Duration
	setbacksBefore             int // without the one that goes on
	unheard                    int // claims that no process knows of
	// knownTo are the processes that took it from a sender or the storage, and
	// claims are the times they got it from the storage.
	knownTo map[*simProcess]bool
	claims  []simClaim
	// unasked are the pages sent while the storage did not say whether to.
	unasked []simUnasked
	// lostBy is set while the storage has lost the alert.
	lostBy *simEvent
	// lostWith are the times the storage lost something of it.
	lostWith []*simEvent
	// refusedBy has the services that answered that they don't take it.
	refusedBy map[string]bool
	// endedBefore is set when every result was stored before the last of them:
	// then no process has to know the alert any more.
	endedBefore bool
	// excused are the events that explained a repeat, by target.
	excused map[string]bool
	// somebodyAcked stays set when the storage loses the acknowledgement.
	somebodyAcked bool
	lost          bool
	// shown is what the history said when it was finished, and missing since
	// when it does not have it although it is not.
	shown     *storage.IncidentRecord
	missing   time.Time
	leftEarly bool
	inHistory bool // at the end
	whileDown bool // it came when the storage was down, and took no place
}

func newSimAlert(title string) *simAlert {
	return &simAlert{title: title, asked: time.Now(), tries: map[string][]*simTry{}, sends: map[string][]time.Time{}, durable: map[string]time.Time{},
		knownTo: map[*simProcess]bool{}, excused: map[string]bool{}}
}

// simEvent is something that may keep a result from being stored.
type simEvent struct {
	number   int
	from, to time.Time // to is zero while it lasts
	alive    []*simProcess
}

func (e *simEvent) lasted(now time.Time) time.Duration {
	if !e.to.IsZero() {
		now = e.to
	}
	return now.Sub(e.from)
}

func (w *simWorld) newEventLocked() *simEvent {
	w.events++
	return &simEvent{number: w.events, from: time.Now()}
}

// accept counts something that is allowed because nothing could prevent it.
func (w *simWorld) acceptLocked(what string, a *simAlert) {
	w.accepted[what]++
	w.noteLocked("accepted: %s, %s", a.title, what)
}

// The storage tells what it has committed.

func (w *simWorld) added(p *simProcess, recs []*storage.IncidentRecord, pending []*storage.PendingDelivery) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now, left := time.Now(), map[string]*storage.PendingDelivery{}
	for _, d := range pending {
		left[d.IncidentID] = d
	}
	for _, rec := range recs {
		a := w.byID[rec.ID]
		if a == nil {
			continue
		}
		// An incident that is added to its delivery says nothing about that.
		alone := left[rec.ID] == nil && a.openAt.After(a.removed)
		a.addedAt, a.lastCommit, a.lostBy, a.removed = now, now, nil, time.Time{}
		a.knownTo[p] = true
		w.noteLocked("%s is stored by %s", a.title, p.name)
		if !alone {
			a.finished(left[rec.ID], now)
		}
		if d := left[rec.ID]; d != nil && d.PageIn != nil && a.pageDue.IsZero() {
			a.pageDue = now.Add(*d.PageIn)
		}
	}
	for id, d := range left {
		if a := w.byID[id]; a != nil && len(recs) == 0 {
			a.lastCommit = now
			a.finished(d, now)
		}
	}
}

// finished notes which results the storage has now, by what is left.
func (a *simAlert) finished(left *storage.PendingDelivery, now time.Time) {
	open := map[string]bool{}
	a.openAt = time.Time{}
	if left != nil {
		a.openAt = now
		open[onCallPage] = left.PageIn != nil
		for _, channel := range simTargets[:2] {
			open[channel] = left.Step == storage.StepSending
		}
		for _, channel := range left.State.Channels {
			open[channel.Name] = !channel.Done
		}
	}
	for _, target := range simTargets {
		if open[target] {
			delete(a.durable, target) // also when an older write came last
		} else if a.durable[target].IsZero() {
			a.durable[target] = now
		}
	}
	switch sent := !open[lark] && !open[teams]; {
	case !sent:
		a.freed = time.Time{}
	case a.freed.IsZero():
		a.freed = now
	}
}

// unheard notes alerts that a process has without knowing it, because its claim
// had no answer. They wait until its hold runs out.
func (w *simWorld) unheard(claimed []*storage.PendingDelivery) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, d := range claimed {
		if a := w.byID[d.IncidentID]; a != nil {
			a.unheard++
		}
	}
}

func (w *simWorld) claimed(p *simProcess, claimed []*storage.PendingDelivery) {
	for _, d := range claimed {
		title := w.titleOf(d.IncidentID)
		unreadable := w.plan.unreadable && w.draw(title+" unreadable") < max(0.05, w.plan.unreadableShare)
		w.mu.Lock()
		w.noteLocked("%s claims %s in step %s late=%v", p.name, title, d.Step, d.Late)
		if a := w.byID[d.IncidentID]; a != nil {
			a.knownTo[p], a.lastCommit = true, time.Now()
			a.claims = append(a.claims, simClaim{p, a.lastCommit})
			if a.unreadable = a.unreadable || unreadable; a.unreadable {
				d.State, d.Unreadable = storage.DeliveryState{}, true
			}
		}
		w.mu.Unlock()
	}
}

func (w *simWorld) touched(ids ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range ids {
		if a := w.byID[id]; a != nil {
			a.lastCommit = time.Now()
		}
	}
}

// keepsFinished is how many finished incidents the history of the file storage
// has room for.
const keepsFinished = 1000

// isFinished reports whether the storage has every result of the alert.
func (a *simAlert) isFinished() bool {
	return !slices.ContainsFunc(a.targets(), func(target string) bool { return a.durable[target].IsZero() })
}

// looksAtHistory reads the history of the file storage after a write that
// changed these incidents. It holds a limited number of finished ones, and none
// that is not finished may leave it.
func (w *simWorld) looksAtHistory(ids ...string) {
	if !w.plan.file {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	for _, a := range w.alerts {
		finished := a.isFinished()
		if a.addedAt.IsZero() || !a.removed.IsZero() || finished && !slices.Contains(ids, a.id) {
			continue
		}
		switch rec, _ := w.backend.GetIncident(a.id); {
		case rec != nil && finished:
			a.shown = rec
		case rec != nil || finished:
			a.missing = time.Time{}
		case a.missing.IsZero():
			a.missing = now // its last result may be noted in a moment
		case now.After(a.missing):
			w.leftTooEarlyLocked(a)
		}
	}
}

func (w *simWorld) leftTooEarlyLocked(a *simAlert) {
	if !a.leftEarly {
		a.leftEarly = true
		w.failLocked("history", "%s left the history before it was finished", a.title)
	}
}

// hasIncident is told whether the file storage had the incident of a result.
func (w *simWorld) hasIncident(id string, had bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.byID[id]; w.plan.file && !had && a != nil && !a.addedAt.IsZero() && a.removed.IsZero() && !a.isFinished() {
		w.leftTooEarlyLocked(a)
	}
}

// finishedAt is when the storage got the last result of a finished alert.
func (a *simAlert) finishedAt() (last time.Time) {
	for _, target := range a.targets() {
		last = later(last, a.durable[target])
	}
	return last
}

// madeRoomLocked reports whether a finished incident had to leave the history
// of the file storage, because enough others were finished after it.
func (w *simWorld) madeRoomLocked(a *simAlert) bool {
	if !w.plan.file || a.leftEarly || !a.isFinished() {
		return false
	}
	later := 0
	for _, other := range w.alerts {
		switch {
		case other == a:
		case other.inHistory && other.isFinished() && !other.finishedAt().Before(a.finishedAt()), other.removed.After(a.finishedAt()):
			later++
		}
	}
	return later >= keepsFinished
}

func (w *simWorld) recorded(id string, left *storage.PendingDelivery) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.byID[id]; a != nil {
		a.lastCommit = time.Now()
		a.finished(left, a.lastCommit)
	}
}

func (w *simWorld) acknowledged(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.byID[id]; a != nil && a.acked.IsZero() {
		a.acked, a.lastCommit, a.somebodyAcked = time.Now(), time.Now(), true
		w.noteLocked("%s is acknowledged", a.title)
	}
}

// wentBack notes that the storage is again what it was at that time.
func (w *simWorld) wentBack(to time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	event := w.newEventLocked()
	event.from, event.to = to, time.Now()
	for _, p := range w.procs {
		if p.gone().IsZero() {
			event.alive = append(event.alive, p)
		}
	}
	w.noteLocked("the storage lost what it got since %s", to.Format("15:04:05.000"))
	for _, a := range w.alerts {
		if !a.lastCommit.After(to) {
			continue
		}
		a.lostWith = append(a.lostWith, event)
		a.endedBefore = !slices.ContainsFunc(a.targets(), func(target string) bool { return a.durable[target].IsZero() })
		for target, at := range a.durable {
			if at.After(to) {
				delete(a.durable, target)
			}
		}
		if a.freed.After(to) {
			a.freed = time.Time{}
		}
		if a.openAt.After(to) {
			a.openAt = time.Time{}
		}
		if a.acked.After(to) {
			a.acked = time.Time{}
		}
		if a.removed.After(to) {
			a.removed = time.Time{}
		}
		if a.addedAt.After(to) {
			a.lostBy, a.addedAt = event, time.Time{}
		}
	}
}

// The services tell what they got.

// arrives checks one alert that reaches a service now.
func (w *simWorld) arrives(p *simProcess, a *simAlert, to string) *simTry {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	try := &simTry{by: p, began: now, arrived: true, unsure: p.asksInVainFor(a.id, now)}
	w.noteLocked("%s -> %s: %s", p.name, to, a.title)
	if a.resolved && to == onCallPage {
		w.failLocked("resolved", "%s pages although it says that all is well", a.title)
	}
	w.checkRefusedLocked(p, a, to)
	if to == onCallPage {
		w.checkAcknowledgedLocked(p, a)
		question := p.lastQuestion(a.id)
		try.blind = question.failed
		if p.knowsFor(a.id) > time.Second && now.Sub(question.at) > askedWithin && len(a.lostWith) == 0 {
			w.failLocked("unasked", "%s was paged by %s, which did not ask the storage before", a.title, p.name)
		}
		if w.askedInVainLocked(p, a) {
			a.unasked = append(a.unasked, simUnasked{w.newEventLocked(), p})
		}
	}
	before := a.arrivals(to)
	if len(before) == 0 {
		// When it was refused that was looked at then. A result the storage has
		// is final, so nobody may try again after that.
		if !a.refusedBy[to] || !a.durable[to].IsZero() {
			w.checkInTimeLocked(a, to)
		}
	} else if last := before[len(before)-1]; !w.mayRepeatLocked(a, to, last, try) {
		w.failLocked("repeat", "%s went to %s %d times, last by %s at %s and now by %s", a.title, to, len(before)+1, last.by.name, last.began.Format("15:04:05.000"), p.name)
	}
	if to == onCallPage {
		a.pages = append(a.pages, now)
	} else {
		a.sends[to] = append(a.sends[to], now)
	}
	return try
}

func (a *simAlert) arrivals(to string) []*simTry {
	return slices.DeleteFunc(slices.Clone(a.tries[to]), func(try *simTry) bool { return !try.arrived })
}

func (w *simWorld) checkRefusedLocked(p *simProcess, a *simAlert, to string) {
	within := withdrawsWithin
	if w.plan.stressed() {
		within *= 2 // it waits in line with new alerts
	}
	switch now := time.Now(); {
	case a.refused.IsZero() || !now.After(a.refused):
	case p == a.takenBy && !a.hadBy(p):
		w.failLocked("refused", "%s went to %s from the process that told its sender to send it again", a.title, to)
	case len(a.lostWith) > 0:
		w.acceptLocked("sent after a refusal, because the storage lost that it was withdrawn", a)
	case a.addedAt.IsZero():
		w.failLocked("refused", "%s went to %s after it was refused", a.title, to)
	case a.takenBy.couldReachFor(later(a.refused, a.addedAt), a.takenFrom(a.takenBy, now)) >= within:
		w.failLocked("refused", "%s went to %s although its sender was told to send it again %s ago, and the storage answered meanwhile", a.title, to, now.Sub(a.refused))
	default:
		w.acceptLocked("sent after a refusal, because the process was gone or cut off before it could withdraw it", a)
	}
}

// takenFromBefore reports whether another process had the alert when this try
// began, so its result could not be stored.
func (a *simAlert) takenFromBefore(try *simTry) bool {
	return slices.ContainsFunc(a.claims, func(claim simClaim) bool {
		return claim.by != try.by && claim.at.Before(try.began) && !a.hadAgain(try, claim.at)
	})
}

// takenFrom is when another process first had the alert: from then on p can't
// withdraw it, and it is an alert like any other.
func (a *simAlert) takenFrom(p *simProcess, now time.Time) time.Time {
	for _, claim := range a.claims {
		if claim.by != p {
			return claim.at
		}
	}
	return now
}

// hadAgain reports whether the process of the try claimed the alert after at,
// and before the try.
func (a *simAlert) hadAgain(try *simTry, at time.Time) bool {
	return slices.ContainsFunc(a.claims, func(claim simClaim) bool {
		return claim.by == try.by && claim.at.After(at) && !claim.at.After(try.began)
	})
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (w *simWorld) checkAcknowledgedLocked(p *simProcess, a *simAlert) {
	now := time.Now()
	if a.acked.IsZero() {
		return
	}
	limit := time.Second
	if p.hadTrouble(now.Add(-checkedWithin), now) {
		limit = checkedWithin
	}
	switch ago := now.Sub(a.acked); {
	case ago <= limit:
	case p.wasSilent(now), w.askedInVainLocked(p, a):
		w.acceptLocked("paged after an acknowledgement, because the storage gave no answer", a)
	default:
		w.failLocked("acknowledged", "%s was paged by %s %s after it was acknowledged", a.title, p.name, ago)
	}
}

// askedInVainLocked reports whether the storage, while it had trouble, did not
// say for long whether somebody acknowledged this alert.
func (w *simWorld) askedInVainLocked(p *simProcess, a *simAlert) bool {
	since := p.asksSince(a.id)
	return !since.IsZero() && time.Since(since) >= blindAfterSilence && p.hadTrouble(since, time.Now())
}

// checkInTimeLocked looks at the alerts of quiet sources only: those of a flood
// wait for each other.
func (w *simWorld) checkInTimeLocked(a *simAlert, to string) {
	if !strings.HasPrefix(a.title, "quiet") {
		return
	}
	due, broken, setbacks := a.asked, w.brokenLocked()-a.brokenBefore, w.setbacks-a.setbacksBefore
	var paused time.Duration
	if to == onCallPage {
		if due = a.pageDue; due.IsZero() {
			return
		}
	}
	if to == teams && !w.knowsSettings(due) {
		due = w.began.Add(w.plan.settingsAt)
		// All that waited for the settings are due at once, so one pause that
		// the service asks for holds up all of them.
		paused = w.pausedByServiceLocked(to, due)
	}
	// After each of them it may take one more hold until somebody goes on.
	limit := 45 * time.Second
	limit += time.Duration(a.unheard) * (heldFor + 10*time.Second)
	if w.sentAlone {
		limit += 2 * time.Minute // those that were sent next to a deadly one twice go out one by one
	}
	if late := time.Since(due); late > limit+paused+2*broken+time.Duration(setbacks)*100*time.Second {
		w.failLocked("late", "%s went to %s %s late, with %d faults of %s in all", a.title, to, late, setbacks, broken)
	}
}

// pausedByServiceLocked is for how long since then a service had asked for a
// pause. Pauses at the same time count once.
func (w *simWorld) pausedByServiceLocked(to string, since time.Time) (paused time.Duration) {
	now := time.Now()
	for _, at := range w.pauses[to] {
		from, end := later(at, since), at.Add(asksToWait)
		if end.After(now) {
			end = now
		}
		if end.After(from) {
			paused += end.Sub(from)
			since = end
		}
	}
	return paused
}

// mayRepeatLocked finds what kept the result of last from being stored, or from
// being known to p. Each such event explains one repeat.
func (w *simWorld) mayRepeatLocked(a *simAlert, to string, last, try *simTry) bool {
	p := try.by
	now, atLeast := time.Now(), cutOffAfter
	changedHands := last.by != p
	for _, claim := range a.claims {
		switch {
		case claim.by != last.by && a.hadAgain(last, claim.at):
			continue // it says nothing about what last.by did after that
		case claim.by != last.by:
			// Since then the other one can't store its result.
			now, changedHands = later(claim.at, last.began), true
		case claim.at.Before(last.began):
			continue
		}
		if changedHands && !claim.at.Before(last.began.Add(-cutOffAfter)) {
			break
		}
	}
	if to == onCallPage {
		atLeast = blindAfterSilence
	}
	use := func(event *simEvent) bool {
		key := fmt.Sprint(to, event.number)
		if a.excused[key] {
			return false
		}
		a.excused[key] = true
		switch {
		case to != onCallPage:
			w.acceptLocked("a repeat to "+to, a)
		case last.blind || try.blind:
			w.acceptLocked("a second page, and the question before one of the two had no answer", a)
		default:
			w.acceptLocked("a second page, because the first was under way or not stored at a crash, stop, cut-off or failover", a)
		}
		return true
	}
	durable := a.durable[to]
	stored := func(before time.Time) bool { return !durable.IsZero() && !durable.After(before) }
	if end := last.by.unfinished(last, to != onCallPage && a.refused.IsZero()); end != nil && changedHands && !stored(end.from) && use(end) {
		return true
	}
	for _, cut := range last.by.cutOffs(now) {
		// It is long enough also when the storage was too slow for renewals before.
		long := cut.lasted(now) >= atLeast || to != onCallPage && cut.from.Before(now) && last.by.couldNotKeep(a.id, now)
		if changedHands && long && !stored(cut.from) && (cut.to.IsZero() || now.Before(cut.to.Add(catchesUpWithin))) && use(cut) {
			if cut.lasted(now) < atLeast {
				w.acceptLocked("a repeat, because no renewal had an answer for as long as a hold lasts", a)
			}
			return true
		}
	}
	for _, unasked := range a.unasked {
		if (unasked.by == last.by || unasked.by == p) && use(unasked.simEvent) {
			return true
		}
	}
	now = time.Now()
	if key := fmt.Sprint(to, " no answer to ", p.name); to != onCallPage && changedHands && !a.excused[key] && (try.unsure || last.unsure && a.takenFromBefore(last)) {
		a.excused[key] = true
		w.acceptLocked("a repeat, because the storage did not say for as long as a hold lasts who has the alert", a)
		return true
	}
	for _, cut := range p.cutOffs(now) {
		if changedHands && cut.lasted(now) >= atLeast && (cut.to.IsZero() || now.Before(cut.to.Add(checkedWithin))) && use(cut) {
			return true
		}
	}
	// Last, because the others explain less.
	return slices.ContainsFunc(a.lostWith, use)
}

// checkAnswerLocked looks at what the sender is told.
func (w *simWorld) checkAnswerLocked(p *simProcess, a *simAlert, outcome IntakeOutcome) {
	if outcome.Err != nil {
		if reason := w.reasonToRefuseLocked(p, a, outcome.Err); reason == "" {
			w.failLocked("needless", "%s was refused by %s without a reason: %v", a.title, p.name, outcome.Err)
		}
		return
	}
	switch {
	case outcome.Stored && (a.addedAt.IsZero() || !a.removed.IsZero()) && a.lostBy == nil:
		w.failLocked("answer", "%s is said to be stored and is not", a.title)
	case !outcome.Stored:
		for _, target := range a.targets() {
			tries := a.tries[target]
			if target != onCallPage && len(tries) == 0 && strings.Contains(outcome.NotifyError, target+": ") && len(a.tries[onCallPage]) > 0 {
				continue // on-call was paged, and the sender is told what failed
			}
			if len(tries) == 0 || !tries[len(tries)-1].final(target) {
				w.failLocked("answer", "%s was accepted without being stored, and %s has no result yet", a.title, target)
			}
		}
	}
	if outcome.NotifyStatus == "sent" {
		for _, channel := range simTargets[:2] {
			if len(a.sends[channel]) == 0 {
				w.failLocked("settings", "%s is said to be sent, and never went to %s", a.title, channel)
			}
		}
	}
}

// final reports whether nothing more is to be done after the try. A page that
// failed has to be tried again by the sender.
func (try *simTry) final(target string) bool {
	return !try.ended.IsZero() && !try.limited && (target != onCallPage || !try.failed)
}

func (a *simAlert) targets() []string {
	if a.resolved {
		return simTargets[:2]
	}
	return simTargets
}

// reasonToRefuseLocked is empty when the process could have taken the alert.
func (w *simWorld) reasonToRefuseLocked(p *simProcess, a *simAlert, err error) string {
	now := time.Now()
	if errors.Is(err, ErrNoRoom) {
		if w.isFullLocked(a) {
			return "its source has all the places it may have"
		}
		if !a.storeTried && p.openRequests() >= busyStoring {
			return "too many new alerts are being stored"
		}
		// Alerts that were sent never take the room of others.
		if w.plan.memory == 0 {
			return ""
		}
		open := 0
		for _, other := range w.alerts {
			if other.refused.IsZero() && (!other.done() || other.failedSomewhere()) {
				open++
			}
		}
		if open < w.plan.memory/2 {
			return ""
		}
		return "the memory is full of alerts that are not sent"
	}
	switch {
	case w.waitsForPageOnlyLocked(p, a):
		return ""
	case p.hadTrouble(a.asked.Add(-checkedWithin), now):
		return "the storage had trouble"
	case p.isStopping():
		return "the process stops"
	case len(a.lostWith) > 0:
		return "the storage has just lost it"
	case !w.knowsSettings(a.asked):
		return "the settings are not known"
	case w.plan.stressed():
		return "the storage has more to do than it can"
	}
	return ""
}

// failedSomewhere reports whether a service refused it: until that is stored,
// only the memory tells.
func (a *simAlert) failedSomewhere() bool {
	return slices.ContainsFunc(a.targets(), func(target string) bool {
		tries := a.tries[target]
		return len(tries) > 0 && !tries[len(tries)-1].arrived
	})
}

// done reports whether every service has the alert or refused it.
func (a *simAlert) done() bool {
	for _, target := range a.targets() {
		if tries := a.tries[target]; len(tries) == 0 || tries[len(tries)-1].ended.IsZero() || tries[len(tries)-1].limited {
			return false
		}
	}
	return true
}

// waitsForPageOnlyLocked reports whether the storage never had the alert, every
// channel has had it for a while, and on-call, which answers, was not even
// asked. An outage is no reason for that, and the channels get the alert again
// from the sender.
func (w *simWorld) waitsForPageOnlyLocked(p *simProcess, a *simAlert) bool {
	now := time.Now()
	if p.isStopping() || a.resolved || a.deadly || !a.addedAt.IsZero() || len(a.lostWith) > 0 || len(a.tries[onCallPage]) > 0 {
		return false
	}
	for _, channel := range simTargets[:2] {
		if sends := a.sends[channel]; len(sends) == 0 || now.Sub(sends[0]) < pagedAfterChannels {
			return false
		}
	}
	for _, other := range w.alerts {
		for _, try := range other.tries[onCallPage] {
			slow := try.ended.IsZero() || try.ended.Sub(try.began) > time.Second
			if try.by == p && (slow || try.limited) && (try.ended.IsZero() || try.ended.After(a.asked.Add(-asksToWait))) {
				return false
			}
		}
	}
	return true
}

// check looks at every alert when all is over.
func (w *simWorld) check() {
	w.mu.Lock()
	alerts := make([]*simAlert, 0, len(w.alerts))
	var ids []string
	for _, a := range w.alerts {
		alerts = append(alerts, a)
		if a.id != "" {
			ids = append(ids, a.id)
		}
	}
	w.mu.Unlock()
	slices.SortFunc(alerts, func(a, b *simAlert) int { return strings.Compare(a.title, b.title) })
	w.backend.tick()
	// This names every delivery there is, and changes none.
	left, err := w.backend.HoldDeliveries(context.Background(), storage.DeliveryHold{Owner: "nobody", For: time.Second}, ids, nil)
	if err != nil {
		w.failf("harness", "the storage does not say what is left: %v", err)
	}
	recs := map[*simAlert]*storage.IncidentRecord{}
	for _, a := range alerts {
		if a.id != "" {
			recs[a], _ = w.backend.GetIncident(a.id)
			a.inHistory = recs[a] != nil
		}
	}
	for _, a := range alerts {
		w.checkEnd(a, recs[a], left[a.id] != storage.HeldByNone)
	}
	if watched, ok := w.backend.(interface{ wrongHolds() []string }); ok {
		for _, wrong := range watched.wrongHolds() {
			w.failf("hold", "%s", wrong)
		}
	}
}

func (w *simWorld) checkEnd(a *simAlert, rec *storage.IncidentRecord, open bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if open {
		w.failLocked("open", "%s is still not finished", a.title)
	}
	if !a.answered && !a.deadly {
		return
	}
	madeRoom := rec == nil && w.madeRoomLocked(a)
	if madeRoom {
		w.acceptLocked("a finished incident made room for newer ones", a)
		rec = a.shown // a failure that nobody could read there does not count
	}
	if rec == nil {
		rec = &storage.IncidentRecord{}
	}
	for _, target := range a.targets() {
		failure := rec.OnCallError
		if target != onCallPage {
			failure = ""
			if strings.Contains(rec.NotifyError, target) || rec.NotifyStatus == "failed" || strings.Contains(rec.NotifyError, "Some channels may not have got this alert") {
				failure = rec.NotifyError
			}
		}
		switch {
		case len(a.arrivals(target)) > 0:
		case !a.stored && len(a.tries[target]) > 0: // the answer named the failure
		case target == onCallPage && a.somebodyAcked:
		case failure != "" && w.reallyFailedLocked(a, target):
			w.checkGivenUpLocked(a, target)
		case failure != "":
			w.failLocked("gave up", "%s never went to %s, which nobody tried: %q", a.title, target, failure)
		case a.lostBy != nil && a.done() && (a.endedBefore || !w.hadTimeLocked(a, 3*time.Minute)):
			w.acceptLocked("the record of a failure was lost with the database", a)
		case a.lostBy != nil && w.hadTimeLocked(a, 10*time.Second) && !w.hadTimeLocked(a, time.Minute):
			w.acceptLocked("lost with the database, and the process that knew it ended within a minute", a)
		case a.lostBy != nil && !w.hadTimeLocked(a, time.Minute):
			w.acceptLocked("lost with the database, and no process that knew it was left", a)
		default:
			w.failLocked("lost", "%s never went to %s, and its incident says %q %q %q", a.title, target, rec.NotifyStatus, rec.NotifyError, rec.OnCallError)
		}
	}
	if rec.Resolved && !a.resolved && w.plan.staysOpen {
		w.failLocked("setting", "%s was resolved by itself, and the setting is that nothing is", a.title)
	}
	if a.stored && rec.ID == "" && a.lostBy == nil && !madeRoom {
		w.failLocked("history", "%s is not in the history", a.title)
	}
	if rec.NotifyStatus == "pending" && !open {
		w.failLocked("open", "%s is shown as being sent for good", a.title)
	}
}

// reallyFailedLocked reports whether the failure an incident shows is one: the
// service was asked, or nothing ran for so long that the alert is too old. An
// alert that ended the process too often is not sent any more, but it still
// pages.
func (w *simWorld) reallyFailedLocked(a *simAlert, target string) bool {
	return len(a.tries[target]) > 0 || target != onCallPage && a.endedProcess() >= failsFrom || a.unreadable || len(a.lostWith) > 0 || w.nobodyRan >= 50*time.Minute
}

// hadTimeLocked reports whether a process that knew an alert had this long to
// store it again after the database lost it.
func (w *simWorld) hadTimeLocked(a *simAlert, long time.Duration) bool {
	return slices.ContainsFunc(a.lostBy.alive, func(p *simProcess) bool {
		return a.knownTo[p] && p.couldReachFor(a.lostBy.to, time.Now()) >= long
	})
}
