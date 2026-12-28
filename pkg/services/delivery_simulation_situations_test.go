package services

import (
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// simSituation is a course of events that is known to be hard. The seed decides
// the details. Faults that come at random seldom meet in this way.
type simSituation struct {
	name string
	plan func(w *simWorld, p *simPlan)
	run  func(w *simWorld)
}

// slowChannels and quickServices are how long the services take.
const (
	slowChannels  = 4 * time.Second
	quickServices = 50 * time.Millisecond
)

var simSituations = []simSituation{
	{"a process stops while it sends", func(_ *simWorld, p *simPlan) { p.processes = 2 }, func(w *simWorld) {
		w.setServices(slowChannels, quickServices)
		for i := range 3 {
			p := w.alive()[0]
			w.floodTo(p, fmt.Sprint("a", i), 100, 0)
			w.floodTo(p, fmt.Sprint("b", i), 30, 1)
			passTime(w.between("stop after", 6*time.Second, 40*time.Second))
			w.stop(p)
			passTime(w.between("start after", 0, 5*time.Second))
			w.start(fmt.Sprint("next", i))
			passTime(2 * time.Minute)
		}
	}},
	{"rows that can't be read, and a slow storage", func(_ *simWorld, p *simPlan) { p.processes, p.unreadable, p.unreadableShare = 3, true, 0.2 }, func(w *simWorld) {
		w.setServices(slowChannels, quickServices)
		p := w.alive()[0]
		w.floodTo(p, "a", 150, 0)
		w.floodTo(p, "b", 150, 1)
		passTime(w.between("kill after", 8*time.Second, 20*time.Second))
		w.killedDuring(p, func() {
			w.setLinks(linkSlow)
			passTime(4 * time.Minute)
			w.setLinks(linkWorks)
		})
	}},
	{"a process gets more alerts than the storage can take", func(_ *simWorld, p *simPlan) { p.processes, p.busy = 2, true }, func(w *simWorld) {
		w.setServices(slowChannels, quickServices)
		p := w.alive()[0]
		w.floodTo(p, "a", 60, 0)
		w.floodTo(p, "b", 60, 3)
		passTime(5 * time.Second)
		w.setServices(quickServices, quickServices)
		for i := range w.plan.floodOf(1000) {
			w.floodTo(p, fmt.Sprint("c", i), 3, 0)
			passTime(w.between("next request", 100*time.Millisecond, 200*time.Millisecond))
		}
	}},
	{"a source that never pauses, and little memory", func(w *simWorld, p *simPlan) {
		p.processes, p.memory = 1, 15+int(w.draw("little memory")*40)
	}, func(w *simWorld) {
		w.setServices(slowChannels, quickServices)
		for i := range 60 {
			w.floodTo(w.alive()[0], fmt.Sprint("a", i), 25, 0)
			passTime(4 * time.Second)
		}
	}},
	{"little memory, and the storage does not answer", func(w *simWorld, p *simPlan) {
		p.processes, p.memory = 1, 16+int(w.draw("little memory")*30)
	}, func(w *simWorld) {
		w.setServices(quickServices, quickServices)
		w.manySmall()
		w.during(linkHangs, w.between("hangs for", 50*time.Second, 70*time.Second))
	}},
	{"many pages wait when the storage goes back", func(_ *simWorld, p *simPlan) { p.processes = 1 + p.processes%2 }, func(w *simWorld) {
		w.setServices(quickServices, quickServices)
		p := w.alive()[0]
		w.floodTo(p, "a", 60, 3)
		passTime(w.between("more after", 0, 3*time.Second))
		at, restore := w.remember()
		w.floodTo(p, "b", 90, 3)
		w.floodTo(p, "c", 90, 1)
		passTime(w.between("goes back after", 1500*time.Millisecond, 7*time.Second))
		w.lose(at, restore)
	}},
	{"many alerts are refused, and the storage is slow", func(_ *simWorld, p *simPlan) { p.processes = 3 }, func(w *simWorld) {
		w.setServices(silent, quickServices)
		p := w.alive()[0]
		for i := range 30 {
			w.floodTo(p, fmt.Sprint("a", i), 20, 0)
		}
		passTime(w.between("hangs after", 50*time.Millisecond, time.Second))
		w.during(linkHangs, w.between("hangs for", 6*time.Second, 20*time.Second))
		w.during(linkSlow, 4*time.Minute)
	}},
	{"pages are taken over during a flood", func(_ *simWorld, p *simPlan) { p.processes = 2 }, func(w *simWorld) {
		w.setServices(quickServices, quickServices)
		alive := w.alive()
		for i := range 10 {
			w.sending.Go(func() {
				w.request(simRequest{source: "quiet", name: fmt.Sprint("quiet-over-", i), count: 3, tries: 1, wait: 1, to: alive[1]})
			})
		}
		passTime(10 * time.Second)
		w.setServices(slowChannels, quickServices)
		for i := range 60 {
			if i == 1 {
				for n := range 6 { // some of these are not sent when it is killed
					w.sending.Go(func() {
						w.request(simRequest{source: fmt.Sprint("quiet-send", n), name: fmt.Sprint("quiet-send-", n), count: 6, tries: 1, to: alive[1]})
					})
				}
			}
			if i == 2 {
				repaired := w.breaks()
				w.kill(alive[1])
				repaired() // the other one can go on at once
				defer w.start("next")
			}
			w.floodTo(alive[0], fmt.Sprint("a", i), 25, 0)
			passTime(4 * time.Second)
		}
	}},
	{"the storage goes back, and renewals don't work", func(_ *simWorld, p *simPlan) { p.processes = 1 + p.processes%2 }, func(w *simWorld) {
		w.setServices(slowChannels, quickServices)
		p := w.alive()[0]
		at, restore := w.remember()
		w.floodTo(p, "a", 40, 0)
		w.floodTo(p, "b", 40, 1)
		passTime(w.between("goes back after", 300*time.Millisecond, 4*time.Second))
		p.delayCalls("hold", 10*time.Minute)
		w.lose(at, restore)
		passTime(40 * time.Second)
		p.delayCalls("hold", 0)
	}},
	{"pages go out while the storage is slow", func(_ *simWorld, p *simPlan) { p.processes = 2 }, func(w *simWorld) {
		w.setServices(quickServices, slowChannels)
		w.floodTo(w.alive()[0], "results", 250, 0) // whose results wait for the storage
		passTime(w.between("hangs after", 300*time.Millisecond, 1500*time.Millisecond))
		w.during(linkHangs, w.between("hangs for", 10*time.Second, 25*time.Second))
		sends := make(chan struct{})
		w.sending.Go(func() {
			defer close(sends)
			for i := range 40 {
				w.floodTo(w.alive()[i%2], fmt.Sprint("a", i), 6, i%2)
				passTime(4 * time.Second)
			}
		})
		w.during(linkSlow, w.between("slow for", 90*time.Second, 3*time.Minute))
		<-sends
	}},
	{"one source has all the alerts it may have", placesLeft(80), func(w *simWorld) { w.fillUp(false) }},
	{"the storage has all the alerts it may have", func(_ *simWorld, p *simPlan) {
		p.processes, p.crowded = 1, map[string]int{shareOf("others"): maxLeft}
	}, func(w *simWorld) { w.fillUp(true) }},
	{"alerts wait for their page, and more come", placesLeft(60), func(w *simWorld) {
		w.setServices(quickServices, quickServices)
		passTime(10 * time.Second) // until it has counted
		for i := range 8 {
			w.floodTo(w.alive()[0], fmt.Sprint("a", i), 25, 3)
			passTime(w.between("next request", 3*time.Second, 8*time.Second))
		}
	}},
	{"a source sends for long, and little at a time", placesLeft(40), func(w *simWorld) {
		w.setServices(quickServices, quickServices)
		passTime(10 * time.Second)
		for i := range 40 {
			w.floodTo(w.alive()[0], fmt.Sprint("a", i), 10, i%3/2)
			passTime(w.between("next request", 1500*time.Millisecond, 3*time.Second))
			if i == 20 {
				w.during(linkFails, w.between("fails for", 5*time.Second, 40*time.Second))
			}
		}
	}},
	{"the storage does not answer, and a source goes on", placesLeft(60), func(w *simWorld) {
		w.setServices(quickServices, quickServices)
		passTime(10 * time.Second)
		w.sending.Go(func() {
			for i := range 36 { // and goes on after it
				w.floodTo(w.alive()[0], fmt.Sprint("a", i), 20, 0)
				passTime(5 * time.Second)
			}
		})
		w.during(linkHangs, w.between("lasts", 60*time.Second, 90*time.Second))
		w.during(linkFails, w.between("fails for", 0, 30*time.Second))
	}},
	{"a channel is silent, and its queue gets full", placesLeft(6500), func(w *simWorld) {
		w.setServices(silent, quickServices)
		passTime(10 * time.Second)
		for i := range 15 {
			w.floodTo(w.alive()[0], fmt.Sprint("a", i), 500, 0)
			passTime(time.Second)
		}
		passTime(time.Minute)
	}},
	{"very many senders at once, and pages were acknowledged", func(_ *simWorld, p *simPlan) { p.processes, p.busy = 1, true }, func(w *simWorld) {
		w.setServices(quickServices, quickServices)
		p := w.alive()[0]
		for i := range 10 {
			w.sending.Go(func() {
				w.request(simRequest{source: fmt.Sprint("quiet", i), name: fmt.Sprint("quiet-page-", i), count: 3, tries: 1, wait: 1, to: p})
			})
		}
		passTime(w.between("many after", 50*time.Second, 55*time.Second))
		for round := range 3 {
			for i := range 1300 {
				w.sending.Go(func() {
					w.request(simRequest{source: fmt.Sprint("many", i%50), name: fmt.Sprint("busy-many-", round, "-", i), count: 1, tries: 4, to: p})
				})
			}
			passTime(4 * time.Second)
		}
	}},
	{"a process is cut off, and another one sends its alerts", func(_ *simWorld, p *simPlan) { p.processes = 2 }, func(w *simWorld) {
		// Its way to the channels is slow, so the other one overtakes it.
		w.setServices(quickServices, quickServices)
		p := w.alive()[0]
		p.mu.Lock()
		p.far = 7 * time.Second
		p.mu.Unlock()
		w.floodTo(p, "a", 250, 3)
		w.floodTo(p, "b", 50, 0)
		passTime(w.between("cut off after", 2*time.Second, 10*time.Second))
		defer w.breaks()()
		w.notef("%s is cut off", p.name)
		p.setLink(linkHangs)
		passTime(w.between("cut off for", 68*time.Second, 85*time.Second))
		p.setLink(linkWorks)
		w.notef("%s is back", p.name)
		passTime(time.Minute)
	}},
	{"sending one alert ends the process", func(_ *simWorld, p *simPlan) { p.processes = 1 }, func(w *simWorld) {
		w.setServices(slowChannels, quickServices)
		w.mu.Lock()
		w.deadly = &simDeadly{title: "deadly-0-try4", channel: simTargets[w.seed/5%2]}
		w.mu.Unlock()
		p := w.alive()[0]
		w.floodTo(p, "a", 40, 0)
		w.floodTo(p, "b", 20, 3)
		passTime(9 * time.Second) // the others have their answers
		w.sending.Go(func() {
			w.request(simRequest{source: "deadly", name: "deadly", count: 1, tries: 4, wait: 9, to: p})
		})
		// Each time it takes a minute until another process may have it.
		passTime(16 * time.Minute)
	}},
	{"the process ends again and again while alerts wait", func(_ *simWorld, p *simPlan) { p.processes = 1 }, func(w *simWorld) {
		w.setServices(slowChannels, quickServices)
		p := w.alive()[0]
		w.floodTo(p, "a", 200, 0)
		w.floodTo(p, "b", 30, 9)
		passTime(w.between("first after", 9*time.Second, 12*time.Second))
		for range failsFrom + 1 {
			w.killedDuring(w.alive()[0], func() { passTime(time.Second) })
			passTime(w.between("again after", 62*time.Second, 80*time.Second))
		}
	}},
	{"alerts are refused while the storage hangs for long", func(_ *simWorld, p *simPlan) {
		p.processes, p.slots, p.landsWithin = 2, 60, 12*time.Second
	}, func(w *simWorld) {
		w.setServices(silent, quickServices)
		p := w.alive()[0]
		w.sending.Go(func() {
			for i := range 80 {
				w.floodTo(p, fmt.Sprint("a", i), 2, 0)
				passTime(2 * time.Millisecond)
			}
		})
		passTime(w.between("hangs after", 60*time.Millisecond, 120*time.Millisecond))
		w.during(linkHangs, w.between("hangs for", 75*time.Second, 150*time.Second))
		passTime(3 * time.Minute)
	}},
	{"pages fail, and with little memory the storage goes back", func(w *simWorld, p *simPlan) {
		p.processes, p.memory, p.landsNever = 1, 30+int(w.draw("little memory")*20), true
	}, func(w *simWorld) {
		w.setServices(quickServices, quickServices)
		p := w.alive()[0]
		at, restore := w.remember()
		w.floodTo(p, "a", 12, 1)
		passTime(w.between("goes back after", 3*time.Second, 10*time.Second))
		w.lose(at, restore)
		// What it lost can't be stored again until long after the pages failed.
		defer w.breaks()()
		p.delayCalls("add", 10*time.Minute)
		passTime(46 * time.Second)
		w.refuse(0.6) // when the pages are due
		passTime(20 * time.Second)
		w.refuse(0)
		w.manySmall()
		passTime(65 * time.Second)
		p.delayCalls("add", 0)
	}},
	{"a process starts while the storage does not answer", func(_ *simWorld, p *simPlan) { p.processes, p.staysOpen = 1, true }, func(w *simWorld) {
		w.setServices(quickServices, quickServices)
		defer w.breaks()()
		w.setLinks(linkHangs)
		w.kill(w.alive()[0])
		p := w.start("next")
		for i := range 6 {
			w.sending.Go(func() {
				w.request(simRequest{source: "small", name: fmt.Sprint("small-", i), count: 2, tries: 3, to: p})
			})
			passTime(5 * time.Second)
		}
		w.setLinks(linkWorks)
	}},
}

// plays are the situations of a test in which each seed plays one of a list; nil
// for the mix of simSituations and faults at random.
var plays []simSituation

// handovers are about who sends, pages and forgets an alert when two processes
// or a person come at the same moment. They have seeds of their own, so those of
// simSituations keep their meaning.
var handovers = []simSituation{
	{"pages are due while a process stops", func(_ *simWorld, p *simPlan) { p.processes = 2 }, func(w *simWorld) {
		w.setServices(quickServices, []time.Duration{quickServices, slowChannels, silent}[int(w.draw("pager")*3)])
		for i := range 3 {
			p := w.alive()[0]
			for n := range 12 { // due within the time of the stop, one after another
				w.sending.Go(func() {
					passTime(time.Duration(n) * 2 * time.Second)
					w.request(simRequest{source: "due", name: fmt.Sprint("due-", i, "-", n), count: 3, tries: 1, wait: 1, to: p})
				})
			}
			passTime(w.between("stop after", 50*time.Second, 80*time.Second))
			w.stop(p)
			passTime(w.between("start after", 0, 5*time.Second))
			w.start(fmt.Sprint("next", i))
			passTime(2 * time.Minute)
		}
	}},
	{"somebody acknowledges when the page is due", func(_ *simWorld, p *simPlan) { p.processes = 2 }, func(w *simWorld) {
		w.setServices(quickServices, []time.Duration{quickServices, slowChannels}[int(w.draw("pager")*2)])
		for i := range 4 {
			w.floodTo(w.alive()[i%2], fmt.Sprint("ack", i), 25, 1)
		}
		w.acknowledgeLater("flood-ack", time.Minute-3*time.Second, time.Minute+20*time.Second)
		if w.draw("slow") < 0.5 {
			passTime(50 * time.Second)
			w.during(linkSlow, 30*time.Second)
		}
		passTime(2 * time.Minute)
	}},
	{"a refused alert is sent by another process", func(_ *simWorld, p *simPlan) { p.processes, p.slots, p.landsWithin = 2, 60, 2*time.Second }, func(w *simWorld) {
		w.setServices(silent, silent) // so it is not sent in time either
		p := w.alive()[0]
		// The storage gets the alerts, and the process does not hear of it.
		p.delayCalls("add", 6*time.Second)
		for i := range 12 {
			w.floodTo(p, fmt.Sprint("late", i), 5, 3)
		}
		w.acknowledgeLater("flood-late", 80*time.Second, 170*time.Second)
		passTime(w.between("cut off after", 7*time.Second, 9*time.Second))
		defer w.breaks()()
		w.notef("%s is cut off", p.name)
		p.setLink(linkHangs)
		p.delayCalls("add", 0)
		passTime(10 * time.Second)
		w.setServices(quickServices, quickServices)
		passTime(w.between("cut off for", 60*time.Second, 90*time.Second))
		p.setLink(linkWorks)
		w.notef("%s is back", p.name)
		passTime(3 * time.Minute)
	}},
	{"a late report meets an alert that is handed over", func(_ *simWorld, p *simPlan) { p.processes, p.queue = 2, 20 }, func(w *simWorld) {
		// One process has sent to the first channel when it is cut off. The
		// other takes over, and has no place in its queues.
		w.setServices(slowChannels, quickServices)
		alive := w.alive()
		first, second := alive[0], alive[1]
		first.mu.Lock()
		first.far, first.farOnly = silent-slowChannels, teams
		first.mu.Unlock()
		w.floodTo(second, "b", 100, 0) // they came first, so they go first
		passTime(2 * time.Second)
		w.floodTo(first, "a", 12, 0)
		passTime(w.between("cut off after", 3*time.Second, 4500*time.Millisecond))
		repaired := w.breaks()
		w.notef("%s is cut off", first.name)
		first.setLink(linkHangs)
		first.mu.Lock()
		first.far = 0
		first.mu.Unlock()
		w.limit(true) // no place gets free for long
		second.waitsUntil(func() bool { return second.handedBack > 0 }, 5*time.Minute)
		// It gets the alert again, and leaves it once more after a minute.
		passTime(w.between("another starts after", 15*time.Second, 20*time.Second))
		w.start("another") // looks for alerts at other moments than these two
		passTime(w.between("reports after", 15*time.Second, 30*time.Second))
		first.setLink(linkWorks) // now it reports what it has sent
		repaired()
		w.notef("%s is back", first.name)
		second.waitsUntil(func() bool { return second.interrupted > 0 }, time.Minute)
		// The queue gets empty at once, and what waited for a place goes out.
		w.setServices(quickServices, quickServices)
		w.limit(false)
		passTime(w.between("slow after", 300*time.Millisecond, 2500*time.Millisecond))
		w.setServices(slowChannels, quickServices)
		passTime(3 * time.Minute)
	}},
}

// tightMoments are about a limit that is looked at, and is no longer true when it
// matters: the time that is left to a stop, and the memory that was made free.
var tightMoments = []simSituation{
	{"a process stops while the count of its sends is slow", func(_ *simWorld, p *simPlan) { p.processes = 1 }, func(w *simWorld) {
		w.setServices(slowChannels, quickServices)
		for i := range 3 {
			p := w.alive()[0]
			w.floodTo(p, fmt.Sprint("a", i), 60, 0)
			passTime(w.between("kill after", time.Second, 6*time.Second))
			repaired := w.breaks()
			w.kill(p) // what it was sending is counted from now on, before each send
			next := w.start(fmt.Sprint("next", i))
			passTime(w.between("taken over after", 58*time.Second, 66*time.Second))
			next.delayCalls("record", w.between("a count takes", 3*time.Second, 9*time.Second))
			passTime(w.between("stop after", 0, 10*time.Second))
			w.stop(next)
			w.start(fmt.Sprint("last", i))
			repaired()
			passTime(2 * time.Minute)
		}
	}},
	{"many alerts at once need the memory of those that were sent", func(w *simWorld, p *simPlan) {
		p.processes, p.memory = 1, 24+int(w.draw("little memory")*24)
	}, func(w *simWorld) {
		w.setServices(quickServices, quickServices)
		yieldsInLog.Store(true)
		defer yieldsInLog.Store(false)
		defer w.breaks()()
		w.setLinks(linkHangs)
		w.manySmall() // they fill the memory, because their results can't be stored
		passTime(w.between("full after", 30*time.Second, 45*time.Second))
		for i := range 10 {
			deliveryWarnings.Forget("forgotten") // each log line lets others go first
			for n := range w.plan.memory / 6 {
				w.sending.Go(func() {
					w.request(simRequest{source: fmt.Sprint("small", n), name: fmt.Sprint("small-once-", i, "-", n), count: 1, tries: 4, to: w.alive()[0]})
				})
			}
			passTime(w.between("next ones", 2*time.Second, 5*time.Second))
		}
		w.setLinks(linkWorks)
	}},
}

// yieldsInLog makes every line of the log a moment in which the other goroutines
// go on, as on a machine with more than one processor.
var yieldsInLog atomic.Bool

type simLog struct{}

func (simLog) Write(line []byte) (int, error) {
	if yieldsInLog.Load() {
		runtime.Gosched()
	}
	return len(line), nil
}

// acknowledgeLater makes people acknowledge most alerts with such names, each at
// some moment between these times from now.
func (w *simWorld) acknowledgeLater(names string, from, to time.Duration) {
	began := time.Now()
	w.sending.Go(func() {
		passTime(from)
		w.mu.Lock()
		var all []*simAlert
		for title, a := range w.alerts {
			if strings.HasPrefix(title, names) && a.id != "" {
				all = append(all, a)
			}
		}
		w.mu.Unlock()
		slices.SortFunc(all, func(a, b *simAlert) int { return strings.Compare(a.title, b.title) })
		for _, a := range all {
			if w.draw(a.title+" late ack") > 0.7 {
				continue
			}
			at := began.Add(w.between(a.title+" late ack at", from, to))
			w.sending.Go(func() {
				passTime(time.Until(at))
				if p := w.pick(a.title + " late ack by"); p != nil {
					_ = p.UpdateIncidentAck(a.id, time.Now())
				}
			})
		}
	})
}

// manySmall sends more than the memory can hold, one alert after another. Each
// has room when it comes, because those before it were sent.
func (w *simWorld) manySmall() {
	w.sending.Go(func() {
		for i := range 90 {
			w.sending.Go(func() {
				w.request(simRequest{source: "small", name: fmt.Sprint("small-", i), count: 1, tries: 3, to: w.alive()[0]})
			})
			passTime(700 * time.Millisecond)
		}
	})
}

// refuse makes the services refuse that many of the alerts.
func (w *simWorld) refuse(share float64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.refusing = share
}

// limit makes the channels ask for a pause each time, or stops that.
func (w *simWorld) limit(on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.limiting = on
	w.noteLocked("the channels ask for a pause: %v", on)
}

// placesLeft is a plan with one process, in which others have taken all but
// this many places of the source "flood".
func placesLeft(count int) func(*simWorld, *simPlan) {
	return func(_ *simWorld, p *simPlan) {
		p.processes, p.crowded = 1, map[string]int{shareOf("flood"): maxLeftOfSource - count}
	}
}

// fillUp sends more alerts of one source than have a place, to channels that
// can't keep up. Quiet sources go on meanwhile, and none of their alerts may be
// refused. When the storage is full, an array that is larger than the places
// left gets in, because its source has nothing waiting.
func (w *simWorld) fillUp(full bool) {
	w.setServices(slowChannels, quickServices)
	p := w.alive()[0]
	passTime(10 * time.Second) // until it has counted
	for i := range 8 {
		w.floodTo(p, fmt.Sprint("a", i), 30, i%2)
		passTime(w.between("next flood", 500*time.Millisecond, 3*time.Second))
	}
	if full {
		w.sending.Go(func() {
			w.request(simRequest{source: "array", name: "flood-array", count: alwaysLeft * 3 / 2, tries: 1, to: p})
		})
	}
}

// countCrowd counts as the database does, with the rows that are not simulated.
func (w *simWorld) countCrowd() map[string]int {
	w.mu.Lock()
	defer w.mu.Unlock()
	counts := maps.Clone(w.plan.crowded)
	if !sqlShape.countsOwn {
		return counts // there is one process in these plans
	}
	for _, a := range w.alerts {
		waits := sqlShape.countsWaits && a.durable[onCallPage].IsZero() && !a.addedAt.IsZero() && a.removed.IsZero() && a.lostBy == nil
		if waits || a.hasPlace() {
			counts[shareOf(a.source)]++
		}
	}
	return counts
}

// situationOf is the situation of a seed; nil when faults come at random.
func situationOf(w *simWorld) *simSituation {
	if plays != nil {
		return &plays[w.seed%uint64(len(plays))]
	}
	// Three of five seeds play one, in turn, so that a few seeds see them all.
	if w.seed%5 >= 3 {
		return nil
	}
	return &simSituations[(w.seed/5*3+w.seed%5)%uint64(len(simSituations))]
}

// floodTo is a request with many alerts for one process.
func (w *simWorld) floodTo(p *simProcess, name string, count, wait int) {
	w.sending.Go(func() {
		w.request(simRequest{source: "flood", name: "flood-" + name, count: count, tries: 3, wait: wait, to: p})
	})
}

// killedDuring kills p and starts another one when what happens then is over.
func (w *simWorld) killedDuring(p *simProcess, happens func()) {
	defer w.breaks()()
	w.kill(p)
	happens()
	w.start(p.name + " next")
}

// during lets the storage be in a state for some time.
func (w *simWorld) during(state linkState, lasts time.Duration) {
	defer w.breaks()()
	w.notef("the storage is in state %d for %s", state, lasts)
	w.setLinks(state)
	passTime(lasts)
	w.setLinks(linkWorks)
	w.notef("the storage works")
}

// remember is the state the storage goes back to with lose.
func (w *simWorld) remember() (at time.Time, restore func()) {
	w.storing.Lock()
	defer w.storing.Unlock()
	return time.Now(), w.backend.snapshot()
}

func (w *simWorld) lose(at time.Time, restore func()) {
	defer w.breaks()()
	w.failover(at, restore)
}
