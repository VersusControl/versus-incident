package services

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

const (
	// stopsWithin is how long a process gets to stop.
	stopsWithin = 20 * time.Second
	// triedWithin is how long a result that could not be stored, or an alert
	// that only its process has, waits before its turns are counted: until its
	// next try, and until the next pass begins.
	triedWithin = 5*time.Second + 5*time.Second
	// Every fourth turn is for the one that has waited longest, so each turn of
	// an older one lets this many younger ones go first. goFirst more may,
	// because they were on their way.
	goFirstEach = 3
	goFirst     = 2 * maxWriting
	// inOneTurn is how many calls in a row may be for the other kind: a turn
	// can take a few for each alert when some of them are there already, and
	// more than one turn can be under way.
	inOneTurn = 4 * 4 * storedAtOnce
	// idleFor is how long a process may write nothing at all with one waiting.
	idleFor = 20 * time.Second
	// younger is by how much one must be: the process counts from the end of a
	// call that failed, or from a later result of the same alert.
	younger = 30 * time.Second
)

// simDebt is something that only the memory of a process has.
type simDebt struct {
	since time.Time // the last try, or when it was lost
	works time.Time // the storage does since then
	// first is how many calls for younger ones went first, once it was overdue,
	// and older how many were for one that has waited longer or about as long.
	first, older int
	// others is how many calls in a row were for the other kind.
	others int
	// all is set when the storage does not have the alert. These have a row of
	// their own, which takes turns with that of the results.
	all bool
	// like is one that went first.
	like string
}

// owes notes that p has to store something of these alerts again.
func (p *simProcess) owes(since time.Time, all bool, ids ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.debts == nil {
		p.debts = map[string]*simDebt{}
	}
	for _, id := range ids {
		if p.debts[id] == nil {
			p.debts[id] = &simDebt{since: since, works: time.Now(), all: all}
		}
	}
}

func (p *simProcess) owesNothing(ids ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range ids {
		delete(p.debts, id)
	}
}

// isNotMine notes that the storage told p that it does not have the alert.
func (p *simProcess) isNotMine(id string) {
	p.owesNothing(id)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.notMine == nil {
		p.notMine = map[string]time.Time{}
	}
	p.notMine[id] = time.Now()
}

// owesResult notes that the storage has the alert, and p at most a result of it.
func (p *simProcess) owesResult(id string) {
	if first, _ := p.world.waitsSince(p, id); first.IsZero() {
		p.owesNothing(id) // nothing was sent, so there is no result
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.unsaved, id)
	if d := p.debts[id]; d != nil {
		d.all = false
	}
}

// writes notes a try to store something of these alerts, and returns what to do
// with its outcome.
func (p *simProcess) writes(all bool, ids ...string) (done func(error)) {
	began := time.Now()
	p.owesNothing(ids...)
	p.mu.Lock()
	if p.unsaved == nil {
		p.unsaved = map[string]bool{}
	}
	for _, id := range ids {
		all = all || p.unsaved[id] // an alert to save can turn out to be there
	}
	for _, id := range ids {
		p.unsaved[id] = all
	}
	p.mu.Unlock()
	p.goesFirst(all, began, ids...)
	return func(err error) {
		if errors.Is(err, storage.ErrDeliveryMissing) && !slices.ContainsFunc(ids, func(id string) bool { return !p.world.isDone(id) }) {
			for _, id := range ids {
				p.isNotMine(id) // another process has finished it
			}
			return
		}
		failed := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errSim) || errors.Is(err, storage.ErrDeliveryMissing)
		p.mu.Lock()
		if p.wroteLast == nil {
			p.wroteLast = map[string]time.Time{}
		}
		if p.openTry == nil {
			p.openTry = map[string]time.Time{}
		}
		for _, id := range ids {
			if err == nil || failed { // after another answer the same try goes on
				p.wroteLast[id] = began
			}
			if err == nil {
				delete(p.unsaved, id)
				delete(p.openTry, id)
			} else {
				p.openTry[id] = began
			}
			if err == nil || failed {
				delete(p.sameTurn, id)
			} else if len(ids) > 1 { // now it stores them one by one
				if p.sameTurn == nil {
					p.sameTurn = map[string]bool{}
				}
				p.sameTurn[id] = true
			}
		}
		p.mu.Unlock()
		if err == nil {
			p.owesNothing(ids...) // a renewal can have found it gone meanwhile
		}
		if failed {
			p.mu.Lock()
			mine := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return p.notMine[id].After(began) })
			p.mu.Unlock()
			p.owes(began, all || errors.Is(err, storage.ErrDeliveryMissing), mine...)
		}
	}
}

// triesFirst notes since when new alerts wait that could not be saved.
func (p *simProcess) triesFirst(ids ...string) (done func(error)) {
	began := time.Now()
	return func(err error) {
		if err == nil {
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.openTry == nil {
			p.openTry = map[string]time.Time{}
		}
		for _, id := range ids {
			p.openTry[id] = began
		}
	}
}

// goesFirst looks for alerts that waited too long, and longer than these, which
// one call stores.
func (p *simProcess) goesFirst(all bool, now time.Time, ids ...string) {
	var waits time.Time // the one of them that waited longest
	var like string
	takenOver := false
	for _, id := range ids {
		since, over := p.world.waitsSince(p, id)
		p.mu.Lock()
		since = later(since, p.wroteLast[id])
		if tried, ok := p.openTry[id]; ok {
			since = tried // it waits since then, whatever was sent later
		}
		p.mu.Unlock()
		takenOver = takenOver || over
		if waits.IsZero() || since.Before(waits) {
			waits, like = since, id
		}
	}
	p.mu.Lock()
	p.wrote = now
	same := !slices.ContainsFunc(ids, func(id string) bool { return !p.sameTurn[id] })
	var late []string
	for other, d := range p.overdueLocked(now) {
		if d.others++; d.all == all {
			d.others = 0
		}
		switch {
		case d.others > inOneTurn: // the two kinds take turns
			d.like = like
			late = append(late, other)
		case same: // counted with the batch
		case !waits.After(d.since.Add(younger)):
			d.older++
		case !takenOver && d.all == all:
			d.like = like
			if d.first++; d.first > goFirst+goFirstEach*d.older {
				late = append(late, other)
			}
		}
	}
	p.mu.Unlock()
	p.waitsTooLong("while others went first", late)
}

// looksAtDebts finds what waits although the process has the time to store it.
func (p *simProcess) looksAtDebts() {
	now := time.Now()
	var late []string
	p.mu.Lock()
	if now.Sub(p.wrote) >= idleFor {
		for id := range p.overdueLocked(now) {
			late = append(late, id)
		}
	}
	p.mu.Unlock()
	p.waitsTooLong("and it stored nothing else either", late)
}

func (p *simProcess) overdueLocked(now time.Time) map[string]*simDebt {
	overdue := map[string]*simDebt{}
	if p.dead != nil || p.handing != nil {
		return overdue
	}
	for id, d := range p.debts {
		if p.hadTroubleLocked(d.works, now) {
			d.works = now
		}
		if now.Sub(d.works) >= triedWithin {
			overdue[id] = d
		}
	}
	return overdue
}

func (p *simProcess) waitsTooLong(meanwhile string, ids []string) {
	w := p.world
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range ids {
		p.mu.Lock()
		d := p.debts[id]
		delete(p.debts, id)
		p.mu.Unlock()
		if a := w.byID[id]; d != nil && a != nil && a.isUpTo(d.since) {
			what := "a result of"
			if d.all {
				what = "all of"
			}
			w.failLocked("waits", "%s %s is only in the memory of %s for %s, %s: %q; %d younger and %d older calls, and the last %d were all of the other kind", what, a.title, p.name, time.Since(d.since), meanwhile, w.titleOfLocked(d.like), d.first, d.older, d.others)
		}
	}
}

// isUpTo reports whether the process that had the alert then still has to store
// something of it. Whoever claimed it since, also the same one, starts from what
// the storage has.
func (a *simAlert) isUpTo(since time.Time) bool {
	if !a.refused.IsZero() || !a.removed.IsZero() || a.isFinished() {
		return false
	}
	return !slices.ContainsFunc(a.claims, func(claim simClaim) bool { return claim.at.After(since) })
}

// waitsSince is when the first send of the alert began. takenOver is set when p
// has it from another process: then each send is noted before it starts, and its
// results come first.
func (w *simWorld) waitsSince(p *simProcess, id string) (first time.Time, takenOver bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	a := w.byID[id]
	if a == nil {
		return first, false
	}
	for _, tries := range a.tries {
		for _, try := range tries {
			if first.IsZero() || try.began.Before(first) {
				first = try.began
			}
		}
	}
	return first, slices.ContainsFunc(a.claims, func(claim simClaim) bool { return claim.by == p })
}

// isDone reports whether nothing is left to do for the alert.
func (w *simWorld) isDone(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	a := w.byID[id]
	return a != nil && a.lostBy == nil && a.isFinished()
}

// isGone reports whether the storage lost an alert that is not finished.
func (w *simWorld) isGone(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	a := w.byID[id]
	return a != nil && a.lostBy != nil
}

func (w *simWorld) titleOfLocked(id string) string {
	if a := w.byID[id]; a != nil {
		return a.title
	}
	return id
}

// withdraws notes which alerts p removed. It must not remove an incident that
// somebody acknowledged or that another process has had: that one may have sent
// it, and on-call would be paged although somebody is on it.
func (w *simWorld) withdraws(p *simProcess, ids []string) {
	for _, id := range ids {
		w.mu.Lock()
		a := w.byID[id]
		there := a != nil && a.removed.IsZero() && !a.addedAt.IsZero() && a.lostBy == nil
		w.mu.Unlock()
		if !there {
			continue
		}
		if _, err := w.backend.GetIncident(id); !errors.Is(err, storage.ErrNotFound) {
			continue
		}
		w.mu.Lock()
		a.removed, a.lastCommit = time.Now(), time.Now()
		if a.freed.IsZero() {
			a.freed = a.removed
		}
		w.noteLocked("%s is withdrawn by %s", a.title, p.name)
		if a.hadBy(p) {
			w.failLocked("withdrawn", "%s was removed by %s although another process has had it", a.title, p.name)
		}
		if !a.acked.IsZero() {
			w.failLocked("withdrawn", "%s was removed by %s although it was acknowledged %s ago", a.title, p.name, time.Since(a.acked))
		}
		w.mu.Unlock()
	}
}

// hadBy reports whether another process than p has ever taken the alert from
// the storage.
func (a *simAlert) hadBy(p *simProcess) bool {
	return slices.ContainsFunc(a.claims, func(claim simClaim) bool { return claim.by != p })
}

// startsInTime checks that a process that stops starts no stored alert that may
// still be under way at the end.
func (w *simWorld) startsInTime(p *simProcess, a *simAlert, to string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	p.mu.Lock()
	handing, known := p.handing, !p.told[a.id].IsZero()
	p.mu.Unlock()
	if handing == nil {
		return
	}
	left := time.Until(handing.from.Add(stopsWithin))
	if known && a.lostBy == nil && left < config.GetConfig().Alert.SendLimit() {
		w.failLocked("stop", "%s started to send %s to %s with %s left of the time to stop", p.name, a.title, to, left)
	}
}
