package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// The simulation runs up to three processes with the real intake, sender and
// store code on one storage, under a fake clock, and breaks things: processes
// are killed, stopped and cut off, the storage hangs, fails, is slow, full of
// other work or goes back to an earlier state, its answers get lost, services
// are slow, silent or refuse alerts, people acknowledge, a source sends a flood.
// Then everything works again for a while, and the rules in
// delivery_simulation_rules_test.go must hold.
//
// A seed is a whole run. A failing one is printed; run it again with
//
//	DELIVERY_SIM_SEED=7 go test ./pkg/services -run 'TestDeliverySimulation$' -v
//
// DELIVERY_SIM_FOR=10m runs random seeds for that long, on every processor.
// DELIVERY_SIM_REPLAYS=20 runs the one seed so often and counts how many
// different histories came out.

var errSim = errors.New("simulated failure")

// lastSeeds is how long a seed on a busy Postgres may take.
const lastSeeds = 3 * time.Minute

// passTime lets the fake clock run; no test waits for it.
func passTime(d time.Duration) {
	time.Sleep(d) // testlint:allow the clock of the simulation is fake
}

// simPlan is what the seed decides at the start.
type simPlan struct {
	processes int
	file      bool // a file store, which one process has for itself
	memory    int  // how many alerts fit into the memory of a process; 0 is no limit
	slots     int  // connections for writes, for each process
	rowCost   time.Duration
	// largeTable has half a million other deliveries.
	largeTable bool
	// settingsAt is when the settings that only the storage has can be read.
	settingsAt time.Duration
	// unreadable makes some rows impossible to read, and badText makes services
	// answer with text the storage refuses.
	unreadable, badText bool
	unreadableShare     float64 // when it is more than usual
	// otherOrg leaves an alert behind under the name of another organization.
	otherOrg bool
	// crowded is what the storage counts besides the alerts of the simulation.
	crowded            map[string]int
	busy, steady, long bool
	// sticky sends every flood to the same process, as a sender does that
	// keeps its connection. The others have the time to take over from it.
	sticky bool
	faults int
	// landsWithin is how long after its caller gave up a save can still land;
	// zero is the usual time.
	landsWithin time.Duration
	// landsNever is set when a save that was given up never lands.
	landsNever bool
	// queue is how many alerts may wait for a channel in a process; zero is the
	// usual number, which few floods reach.
	queue int
	// staysOpen is the setting that incidents are not resolved by themselves.
	staysOpen bool
	// brief makes the longest floods shorter, for a store that takes real time.
	brief bool
}

// floodOf is how many requests a long flood has.
func (p simPlan) floodOf(requests int) int {
	if p.brief {
		return requests / 4
	}
	return requests
}

// stressed reports whether floods need more connections than there are.
func (p simPlan) stressed() bool { return p.busy }

func planOf(w *simWorld) simPlan {
	often := func(what string, chance float64) bool { return w.draw(what) < chance }
	p := simPlan{processes: 1 + int(w.draw("processes")*3), slots: 8, faults: 5}
	if often("memory", 0.3) {
		p.memory = 15 + int(w.draw("memory size")*60)
	}
	p.largeTable = often("large table", 0.12)
	if often("settings", 0.15) {
		p.settingsAt = w.between("settings at", 5*time.Second, 12*time.Minute)
	}
	p.unreadable, p.badText, p.otherOrg = often("unreadable", 0.1), often("bad text", 0.2), often("organization", 0.08)
	p.steady, p.long = often("steady flood", 0.2), often("long break", 0.1)
	if p.busy = !p.steady && often("busy", 0.2); p.busy {
		p.slots, p.rowCost = 2, 250*time.Millisecond
	}
	p.sticky, p.staysOpen = often("sticky", 0.6), often("stays open", 0.5)
	if w.situation = situationOf(w); w.situation != nil {
		p = simPlan{processes: p.processes, slots: 8, staysOpen: p.staysOpen}
		w.situation.plan(w, &p)
		if p.busy {
			p.slots, p.rowCost = 2, 250*time.Millisecond
		}
	}
	return p
}

// simWorld is one run.
type simWorld struct {
	t       *testing.T
	seed    uint64
	backend simBackend
	began   time.Time
	plan    simPlan
	wait    time.Duration // to acknowledge, for alerts that don't say
	steady  bool          // services never refuse an alert
	sending sync.WaitGroup
	// situation is what happens; nil when faults come at random.
	situation *simSituation

	// storing is held while one call works in the store.
	storing sync.Mutex

	mu    sync.Mutex
	procs []*simProcess
	draws map[string]uint64
	// alerts by title, and by incident ID.
	alerts map[string]*simAlert
	byID   map[string]*simAlert
	pauses map[string][]time.Time // from when each service asked for one
	// channel and pager say how long the services take to answer.
	channel, pager time.Duration
	// refusing is how many of the alerts the services refuse for good.
	refusing float64
	// limiting is set while the channels ask for a pause each time.
	limiting bool
	// sentAlone is set once an alert may have to be sent alone.
	sentAlone bool
	// deadly is the alert whose sending ends the process, while it does.
	deadly      *simDeadly
	link        linkState
	faults      int           // going on now
	broken      time.Duration // how long something was broken in all
	brokenSince time.Time     // set while something is
	repairedAt  time.Time     // the last time something was
	nobodyRan   time.Duration // the longest time without a process
	setbacks    int           // crashes, stops, cut-offs and lost writes so far
	events      int
	accepted    map[string]int
	log         []string
	failed      []string
}

// draw is a random number that depends on the seed, on what it is for and on
// how often that was asked, and not on which goroutine asks first.
func (w *simWorld) draw(what string) float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.draws[what]++
	hash := fnv.New64a()
	fmt.Fprint(hash, w.seed, " ", what, " ", w.draws[what])
	return rand.New(rand.NewPCG(hash.Sum64(), w.seed)).Float64()
}

func (w *simWorld) between(what string, from, to time.Duration) time.Duration {
	return from + time.Duration(w.draw(what)*float64(to-from))
}

func (w *simWorld) notef(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.noteLocked(format, args...)
}

func (w *simWorld) noteLocked(format string, args ...any) {
	w.log = append(w.log, time.Now().Format("15:04:05.000 ")+fmt.Sprintf(format, args...))
}

func (w *simWorld) failf(rule, format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.failLocked(rule, format, args...)
}

// failLocked notes a broken rule, by its short name.
func (w *simWorld) failLocked(rule, format string, args ...any) {
	text := "[" + rule + "] " + fmt.Sprintf(format, args...)
	w.failed = append(w.failed, text)
	w.noteLocked("WRONG %s", text)
}

// simProcess is one Versus, with its own way to the storage.
type simProcess struct {
	simBackend
	world  *simWorld
	name   string
	sender *alertSender
	slots  map[string]chan struct{}
	// waiting is how many calls wait for a connection.
	waiting atomic.Int64

	mu       sync.Mutex
	dead     *simEvent
	stopping bool // takes no more requests
	renewals map[string]simRenewals
	// debts are what it has to store, wroteLast its last try for each alert and
	// wrote that for any.
	debts     map[string]*simDebt
	notMine   map[string]time.Time // when the storage said so
	openTry   map[string]time.Time // the last try to store it, when that did not succeed
	sameTurn  map[string]bool      // was in a batch of which some are there already
	unsaved   map[string]bool      // the storage does not have them, as far as it knows
	wroteLast map[string]time.Time
	wrote     time.Time
	// far is how much longer the channels take to answer this process.
	far time.Duration
	// farOnly is the only channel with that way; empty for all.
	farOnly string
	// left are the alerts that it left to whoever claims them, and knows it. It
	// may not send one of them until the storage says again that it has it.
	left map[string]bool
	// handedBack is how many alerts it left to whoever claims them, and
	// interrupted how many times it learnt something new while it did.
	handedBack, interrupted int
	requests                int
	slow                    map[string]time.Duration // more time for calls by name
	// all is how the storage does for everybody, and own for this process.
	all, own linkState
	healed   chan struct{} // closed when the storage answers again, or the process is gone
	spans    []simSpan
	// handing is when a stop began to end what was still going on.
	handing  *simEvent
	lastWord time.Time // the last answer of the storage
	// silences are the times without one while the storage had trouble.
	silences []*simEvent
	// asked is since when it asks whether to page for an alert, without an
	// answer.
	asked map[string]time.Time
	// question is the last time it asked that for each alert, and told since
	// when it knows that the storage has the alert.
	question map[string]simQuestion
	told     map[string]time.Time
}

type simQuestion struct {
	at     time.Time // of the answer, or when it gave up
	failed bool
}

func (p *simProcess) questioned(id string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.question[id] = simQuestion{time.Now(), err != nil}
}

func (p *simProcess) lastQuestion(id string) simQuestion {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.question[id]
}

func (p *simProcess) learns(ids ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range ids {
		if p.told[id].IsZero() {
			p.told[id] = time.Now()
		}
	}
}

// handsBack notes a write that leaves an alert of the first process of the
// late report to whoever claims it.
func (p *simProcess) handsBack(title string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var news storage.DeliveryDoneElsewhere
	switch {
	case !strings.HasPrefix(title, "flood-a-"):
	case err == nil:
		p.handedBack++
	case errors.As(err, &news):
		p.interrupted++
	}
}

// leaves notes that the process knows an alert is for whoever claims it, or that
// it has it again.
func (p *simProcess) leaves(id string, left bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case !left:
		delete(p.left, id)
	case p.left == nil:
		p.left = map[string]bool{id: true}
	default:
		p.left[id] = true
	}
}

func (p *simProcess) hasLeft(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.left[id]
}

// waitsUntil lets time pass until is true, for at most that long.
func (p *simProcess) waitsUntil(is func() bool, atMost time.Duration) {
	for end := time.Now().Add(atMost); time.Now().Before(end); passTime(100 * time.Millisecond) {
		p.mu.Lock()
		done := is()
		p.mu.Unlock()
		if done {
			return
		}
	}
}

// knowsFor is how long the process knows that the storage has an alert.
func (p *simProcess) knowsFor(id string) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.told[id].IsZero() {
		return 0
	}
	return time.Since(p.told[id])
}

// simSpan is a time in which the storage did not work as it should for a
// process.
type simSpan struct {
	simEvent
	state linkState
	// slowHold is how much longer a renewal took in it.
	slowHold time.Duration
}

func (w *simWorld) start(name string) *simProcess {
	lastSettings.Store(nil) // a new process knows none
	p := &simProcess{simBackend: w.backend, world: w, name: name, sender: newAlertSender(), healed: make(chan struct{}), lastWord: time.Now(), asked: map[string]time.Time{}, question: map[string]simQuestion{}, told: map[string]time.Time{}, slots: map[string]chan struct{}{}}
	for _, kind := range []string{"shared", "urgent", "withdraw"} {
		p.slots[kind] = make(chan struct{}, max(w.plan.slots, 1))
	}
	p.slots["checks"] = make(chan struct{}, max(w.plan.slots-1, 1))
	p.slots["intake"] = make(chan struct{}, max(w.plan.slots*2/3, 1))
	p.sender.channelsOf = func(_ context.Context, cfg *config.Config) (channels []core.AlertProvider) {
		if cfg.Alert.Lark.Enable {
			channels = append(channels, &simChannel{p, lark})
		}
		if cfg.Alert.MSTeams.Enable {
			channels = append(channels, &simChannel{p, teams})
		}
		return channels
	}
	p.sender.page = p.page
	p.sender.maxPageWaits, p.sender.maxBusy = 40, 30
	if w.plan.queue > 0 {
		p.sender.lanePlaces = w.plan.queue
	}
	if w.plan.memory > 0 {
		p.sender.kept = newMemoryGate(int64(w.plan.memory) * alertCost(map[string]interface{}{"title": "quiet-10-0-try1", "firing": "yes"}, 1))
	}
	w.mu.Lock()
	w.procs = append(w.procs, p)
	link := w.link
	w.mu.Unlock()
	p.setLinks(link, linkWorks)
	w.notef("%s starts", name)
	p.sender.resumeSends(p.saved(), p)
	return p
}

func (p *simProcess) isDead() bool { return p.end() != nil }

// end is what ended the process; nil while it runs.
func (p *simProcess) end() *simEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dead
}

func (p *simProcess) handsOver(event *simEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handing = event
}

// unfinished is the end of a process for what it hands over without an answer
// of the service, also a little before it is gone. told is set when the process
// can say in the storage what may have arrived.
func (p *simProcess) unfinished(try *simTry, told bool) *simEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.handing != nil && told && !p.world.plan.stressed() && !p.hadTroubleLocked(p.handing.from.Add(-checkedWithin), time.Now()) {
		return nil
	}
	if p.dead == nil && p.handing != nil && (try.ended.IsZero() || try.ended.After(p.handing.from)) {
		return p.handing
	}
	return p.dead
}

func (p *simProcess) gone() time.Time {
	if end := p.end(); end != nil {
		return end.from
	}
	return time.Time{}
}

func (p *simProcess) isStopping() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dead != nil || p.stopping
}

// takesRequest reports whether the server of the process takes one more.
func (p *simProcess) takesRequest() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopping || p.dead != nil {
		return false
	}
	p.requests++
	return true
}

func (p *simProcess) answeredRequest() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests--
}

// closeServer returns when every request has its answer.
func (p *simProcess) closeServer() {
	for {
		p.mu.Lock()
		p.stopping = true
		left := p.requests
		p.mu.Unlock()
		if left == 0 {
			return
		}
		passTime(10 * time.Millisecond)
	}
}

func (p *simProcess) setLink(state linkState) {
	p.mu.Lock()
	all := p.all
	p.mu.Unlock()
	p.setLinks(all, state)
}

func (p *simProcess) setLinks(all, own linkState) {
	event := p.world.newEvent()
	p.mu.Lock()
	defer p.mu.Unlock()
	was := max(p.all, p.own)
	p.all, p.own = all, own
	state := max(all, own)
	if state == was {
		return
	}
	p.endSpanLocked(false)
	if state != linkWorks {
		p.spans = append(p.spans, simSpan{simEvent: *event, state: state})
	}
	if was == linkHangs {
		close(p.healed)
		p.healed = make(chan struct{})
	}
}

// endSpanLocked ends the trouble of now: that of all calls, or that of some.
func (p *simProcess) endSpanLocked(some bool) {
	for i := range p.spans {
		if span := &p.spans[i]; span.to.IsZero() && some == (span.state == linkWorks) {
			span.to = time.Now()
		}
	}
}

// delayCalls makes the calls of one kind take longer.
func (p *simProcess) delayCalls(call string, by time.Duration) {
	event := p.world.newEvent()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.slow == nil {
		p.slow = map[string]time.Duration{}
	}
	p.slow[call] = by
	p.endSpanLocked(true)
	for _, by := range p.slow {
		if by > 0 {
			p.spans = append(p.spans, simSpan{simEvent: *event, state: linkWorks, slowHold: p.slow["hold"]})
			break
		}
	}
}

func (p *simProcess) linkFor(op string) (state linkState, healed <-chan struct{}, slower time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return max(p.all, p.own), p.healed, p.slow[op]
}

func (p *simProcess) gotAnswer() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if silent := p.silenceLocked(now); silent != nil {
		p.silences = append(p.silences, silent)
	}
	p.lastWord = now
}

// silenceLocked is the time since the last answer, when it is a long one and
// the storage had trouble in it.
func (p *simProcess) silenceLocked(now time.Time) *simEvent {
	if now.Sub(p.lastWord) < blindAfterSilence || !p.hadTroubleLocked(p.lastWord, now) {
		return nil
	}
	// Its number stays the same while it lasts.
	return &simEvent{number: -int(p.lastWord.Sub(p.world.began)), from: p.lastWord, to: now}
}

// wasSilent reports whether the storage gives the process no answer, or did not
// until a moment ago.
func (p *simProcess) wasSilent(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	last := len(p.silences) - 1
	return p.silenceLocked(now) != nil || last >= 0 && now.Sub(p.silences[last].to) < time.Second
}

func (p *simProcess) asks(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.asked[id].IsZero() {
		p.asked[id] = time.Now()
	}
	p.question[id] = simQuestion{time.Now(), true} // until there is an answer
}

func (p *simProcess) wasTold(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.asked, id)
}

func (p *simProcess) asksSince(id string) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.asked[id]
}

// simRenewals is how a process kept an alert.
type simRenewals struct {
	kept, asked time.Time // last, by the storage, and by the process since then
	paused      bool      // since then it did not ask for a while
	inVain      time.Time // when a question for this one ended without an answer
}

const (
	// heldFor is how long an alert stays with a process that says nothing.
	heldFor = time.Minute
	// keepsAsking is the longest time between two tries to renew an alert.
	keepsAsking = 16 * time.Second
)

func (p *simProcess) asksToKeep(ids []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range ids {
		if r, ok := p.renewals[id]; ok {
			p.renewals[id] = simRenewals{r.kept, time.Now(), r.paused || time.Since(r.asked) > keepsAsking, r.inVain}
		}
	}
}

// keeps notes that the storage has the process as the one that works on them.
func (p *simProcess) keeps(holders map[string]storage.DeliveryHolder) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.renewals == nil {
		p.renewals = map[string]simRenewals{}
	}
	for id, holder := range holders {
		if holder == storage.HeldByOwner {
			p.renewals[id] = simRenewals{kept: time.Now(), asked: time.Now()}
		}
	}
}

// asksInVainFor reports whether the process has just asked for an alert, also
// before that, and got no answer about it for as long as an alert is held.
func (p *simProcess) asksInVainFor(id string, now time.Time) bool {
	p.mu.Lock()
	asked := p.renewals[id].inVain
	p.mu.Unlock()
	return p.couldNotKeep(id, now) && now.Sub(asked) <= time.Second
}

// asksInVain notes that a renewal had no answer. It ends the round, so the
// alerts that come later in it are not asked for, and wait like those in it.
func (p *simProcess) asksInVain(ids []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, r := range p.renewals {
		p.renewals[id] = simRenewals{r.kept, time.Now(), r.paused || time.Since(r.asked) > keepsAsking, r.inVain}
	}
	for _, id := range ids {
		if r, ok := p.renewals[id]; ok {
			r.inVain = time.Now()
			p.renewals[id] = r
		}
	}
}

// couldNotKeep reports whether an alert was free by then although the process
// did what it could: it asked for it all the time, and got no answer for as long
// as an alert is held.
func (p *simProcess) couldNotKeep(id string, by time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.renewals[id]
	return ok && !r.paused && by.Sub(r.kept) >= heldFor && by.Sub(r.asked) <= keepsAsking
}

// cutOffs are the times in which the storage gave the process no answer, or
// took no renewal from it.
func (p *simProcess) cutOffs(now time.Time) (cuts []*simEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.spans {
		if span := &p.spans[i]; span.state == linkHangs || span.state == linkWorks && span.slowHold > storage.IncidentCallTimeout {
			cuts = append(cuts, &span.simEvent)
		}
	}
	silences := p.silences
	if silent := p.silenceLocked(now); silent != nil {
		silences = append(slices.Clone(silences), silent)
	}
	for _, silent := range silences {
		i := slices.IndexFunc(cuts, func(cut *simEvent) bool {
			return cut.from.Before(silent.to) && (cut.to.IsZero() || cut.to.After(silent.from))
		})
		if i < 0 {
			cuts = append(cuts, silent)
		} else if silent.from.Before(cuts[i].from) { // one outage counts once
			longer := *cuts[i]
			longer.from = silent.from
			cuts[i] = &longer
		}
	}
	return cuts
}

// hadTrouble reports whether anything was wrong with the storage of the process
// in that time.
func (p *simProcess) hadTrouble(from, to time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hadTroubleLocked(from, to)
}

func (p *simProcess) hadTroubleLocked(from, to time.Time) bool {
	return slices.ContainsFunc(p.spans, func(span simSpan) bool {
		return span.from.Before(to) && (span.to.IsZero() || span.to.After(from))
	})
}

// couldReachFor is the longest time between from and to in which the process
// ran and the storage answered it.
func (p *simProcess) couldReachFor(from, to time.Time) (longest time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dead != nil && p.dead.from.Before(to) {
		to = p.dead.from
	}
	for _, span := range p.spans {
		if span.state == linkSlow || !span.to.IsZero() && !span.to.After(from) || !span.from.Before(to) {
			continue
		}
		longest = max(longest, span.from.Sub(from))
		if span.to.IsZero() {
			return longest
		}
		from = span.to
	}
	return max(longest, to.Sub(from))
}

func (w *simWorld) newEvent() *simEvent {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.newEventLocked()
}

// simChannel is a channel of one process.
type simChannel struct {
	process *simProcess
	name    string
}

func (c *simChannel) Name() string             { return c.name }
func (c *simChannel) SendLimit() time.Duration { return 10 * time.Second }

func (c *simChannel) SendAlert(incident *m.Incident) error { return c.send(incident, false) }

func (c *simChannel) SendShortVersion(incident *m.Incident) (string, error) {
	return "", c.send(incident, true)
}

func (c *simChannel) send(incident *m.Incident, short bool) error {
	title, _ := (*incident.Content)["title"].(string)
	w := c.process.world
	w.named(incident.ID, title)
	if w.endsProcess(c.process, c.name, incident, short) {
		return errSim
	}
	w.mu.Lock()
	delay := w.channel
	w.mu.Unlock()
	c.process.mu.Lock()
	if c.process.farOnly == "" || c.process.farOnly == c.name {
		delay += c.process.far
	}
	c.process.mu.Unlock()
	return w.deliver(c.process, incident.ID, c.name, delay)
}

func (p *simProcess) page(_ context.Context, id string, _ config.OnCallConfig) error {
	w := p.world
	w.mu.Lock()
	delay := w.pager
	w.mu.Unlock()
	return w.deliver(p, id, onCallPage, delay)
}

// isNotTaken notes that a service answers with an error. One that refuses the
// alert got it in time or too late like one that takes it.
func (w *simWorld) isNotTaken(a *simAlert, to string, delay time.Duration, answer error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.noteLocked("%s does not take %s: %v", to, a.title, answer)
	var limited *core.RateLimitError
	switch {
	case errors.As(answer, &limited):
		w.pauses[to] = append(w.pauses[to], time.Now().Add(delay)) // from its answer on
	case strings.HasPrefix(answer.Error(), "status 400") && !a.refusedBy[to]:
		if to == onCallPage && a.pageDue.IsZero() && time.Since(a.asked) > pagesUnstoredWithin {
			return // the storage never said when it was due, and this was not at once
		}
		if len(a.arrivals(to)) == 0 {
			w.checkInTimeLocked(a, to)
		}
		if a.refusedBy == nil {
			a.refusedBy = map[string]bool{}
		}
		a.refusedBy[to] = true
	}
}

// deliver hands a message or a page to the service, which has it at once and
// answers after a while. A silent service never got it.
func (w *simWorld) deliver(p *simProcess, id, to string, delay time.Duration) error {
	if p.isDead() {
		return errSim
	}
	w.mu.Lock()
	a, refusing, limiting := w.byID[id], w.refusing, w.limiting && to != onCallPage
	w.mu.Unlock()
	if a == nil {
		w.failf("not asked", "%s sends an alert to %s that the storage was never asked to keep", p.name, to)
		return nil
	}
	if p.hasLeft(id) {
		w.failf("left", "%s sends %s to %s after it left it to the other processes", p.name, a.title, to)
	}
	var answer error
	if chance := w.draw(a.title + to + " answer"); !w.steady {
		switch {
		case chance < 0.03, limiting:
			answer = &core.RateLimitError{After: asksToWait, Err: errors.New("status 429")}
		case chance < max(0.05, refusing):
			answer = errors.New("status 400: the service does not like the alert")
		case chance < 0.10 && w.plan.badText:
			answer = errors.New("status 400: caf\xe9 \x00 is not a word")
		case delay >= silent:
			answer = errors.New("the service did not answer")
		}
	}
	if answer != nil {
		w.isNotTaken(a, to, delay, answer)
	}
	w.startsInTime(p, a, to)
	try := &simTry{by: p, began: time.Now()}
	if answer == nil && delay < silent {
		try = w.arrives(p, a, to)
	} else if answer == nil {
		answer = errors.New("the service did not answer")
	}
	w.mu.Lock()
	a.tries[to] = append(a.tries[to], try)
	w.mu.Unlock()
	passTime(delay + w.between(a.title+to, 0, 50*time.Millisecond))
	w.mu.Lock()
	defer w.mu.Unlock()
	if p.isDead() {
		return errSim
	}
	var limited *core.RateLimitError
	try.ended, try.failed, try.limited = time.Now(), answer != nil, errors.As(answer, &limited)
	return answer
}

func (w *simWorld) named(id, title string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.alerts[title]; a != nil {
		a.id, w.byID[id] = id, a
	}
}

func (w *simWorld) alertNamed(title string) *simAlert {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.alerts[title]
}

func (w *simWorld) titleOf(id string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.byID[id]; a != nil {
		return a.title
	}
	return "?"
}

func (w *simWorld) knowsSettings(at time.Time) bool { return at.Sub(w.began) >= w.plan.settingsAt }

// ResolveAlert is the setup of the channels that only the storage has: until it
// was read, there is one channel, the one of the config file.
func (w *simWorld) ResolveAlert(_ context.Context, base *config.AlertConfig) bool {
	if !w.knowsSettings(time.Now()) {
		return false
	}
	base.MSTeams.Enable = true
	return true
}

func (w *simWorld) AlertSettingsKnown() bool { return w.knowsSettings(time.Now()) }

// send is one request. Refused alerts are sent again, as new ones.
func (w *simWorld) send(source, name string, count, tries int) {
	w.request(simRequest{source: source, name: name, count: count, tries: tries, wait: -1})
}

// simRequest is one request. It is sent again until tries is 4.
type simRequest struct {
	source, name string
	count, tries int
	wait         int         // minutes to acknowledge; negative is at random
	to           *simProcess // while it lives; nil is any
}

func (w *simWorld) request(req simRequest) {
	source, name, count, tries := req.source, req.name, req.count, req.tries
	p := w.pick("send" + name)
	if alive := w.alive(); w.plan.sticky && !strings.HasPrefix(source, "quiet") && len(alive) > 0 {
		p = alive[0]
	}
	if req.to != nil && !req.to.isStopping() {
		p = req.to
	}
	if p == nil || !p.takesRequest() {
		return
	}
	minutes := []int{0, 1, 3}[int(w.draw(name+" wait")*3)]
	if source == "small" {
		minutes = 0 // a page that waits needs memory, and these must be done soon
	}
	if req.wait >= 0 {
		minutes = req.wait
	}
	params := &map[string]string{"oncall_wait_minutes": strconv.Itoa(minutes)}
	var alerts []*simAlert
	var contents []map[string]interface{}
	for i := range count {
		a := newSimAlert(fmt.Sprintf("%s-%d-try%d", name, i, tries))
		content := map[string]interface{}{"title": a.title, "firing": "yes"}
		if w.draw(a.title+" resolved") < 0.05 {
			a.resolved, content["status"] = true, "resolved"
		}
		if w.plan.badText && w.draw(a.title+" text") < 0.1 {
			content["detail"] = "a line\x00 of a log"
		}
		a.wait, a.source = time.Duration(minutes)*time.Minute, source
		alerts, contents = append(alerts, a), append(contents, content)
	}
	w.mu.Lock()
	for _, a := range alerts {
		w.alerts[a.title], a.together, a.request = a, len(alerts), alerts[0].title
		a.brokenBefore, a.setbacksBefore = w.brokenLocked(), w.setbacks-w.faults
		if !w.repairedAt.IsZero() && time.Since(w.repairedAt) < catchesUpWithin {
			a.setbacksBefore-- // what waited for that goes first
		}
	}
	w.mu.Unlock()
	asked := time.Now()
	again := 0
	outcomes := p.sender.ingest(p.saved(), source, "", contents, params, nil)
	w.checkRequest(p, alerts, outcomes)
	for i, outcome := range outcomes {
		again += w.answered(p, alerts[i], outcome, asked)
	}
	p.answeredRequest()
	for _, a := range alerts {
		w.sending.Go(func() { w.maybeAcknowledge(a) })
	}
	if again > 0 && tries < 4 {
		passTime(w.between(name+" again", 9*time.Second, 11*time.Second))
		req.count, req.tries = again, tries+1
		w.request(req)
	}
}

// answered notes what the sender is told, and returns 1 when that is to send
// the alert again.
func (w *simWorld) answered(p *simProcess, a *simAlert, outcome IntakeOutcome, asked time.Time) (again int) {
	dead := p.isDead()
	w.mu.Lock()
	defer w.mu.Unlock()
	a.takenBy = p
	if dead { // the connection broke, and the sender does not know
		a.broken = true
		return 1
	}
	if took := time.Since(asked); took > answerWithin+storeLimit.get()+time.Second {
		w.failLocked("answer", "%s was answered after %s", a.title, took)
	}
	w.checkAnswerLocked(p, a, outcome)
	if outcome.Err != nil {
		w.noteLocked("%s refuses %s: %v", p.name, a.title, outcome.Err)
		a.refused, a.noRoom = time.Now(), errors.Is(outcome.Err, ErrNoRoom)
		return 1
	}
	a.answered, a.stored = true, outcome.Stored
	w.noteLocked("%s takes %s stored=%v", p.name, a.title, outcome.Stored)
	return 0
}

// maybeAcknowledge makes a person acknowledge some of the alerts while they
// wait, or a little too late.
func (w *simWorld) maybeAcknowledge(a *simAlert) {
	chance := 0.4
	if !strings.HasPrefix(a.title, "quiet") {
		chance = 0.03 // nobody acknowledges hundreds of alerts in a minute
	}
	if a.wait == 0 || w.draw(a.title+" ack") > chance {
		return
	}
	passTime(w.between(a.title+" ack in", 0, a.wait*5/4))
	p := w.pick(a.title + " ack at")
	w.mu.Lock()
	id := a.id
	w.mu.Unlock()
	if p != nil && id != "" {
		_ = p.UpdateIncidentAck(id, time.Now())
	}
}

// pick returns a process that takes requests.
func (w *simWorld) pick(what string) *simProcess {
	draw := w.draw(what)
	w.mu.Lock()
	defer w.mu.Unlock()
	alive := slices.DeleteFunc(slices.Clone(w.procs), (*simProcess).isStopping)
	if len(alive) == 0 {
		return nil
	}
	return alive[int(draw*float64(len(alive)))]
}

// kill ends a process between two of its steps.
func (w *simWorld) kill(p *simProcess) {
	w.notef("%s is killed", p.name)
	w.bury(p)
	p.sender.drain(0) // ends its goroutines; nothing it does has an effect
	p.freeReaders()
	w.reopen()
}

// stop ends a process the way SIGTERM does.
func (w *simWorld) stop(p *simProcess) {
	w.notef("%s stops", p.name)
	began := time.Now()
	p.sender.answer()
	p.closeServer()
	if took := time.Since(began); took > storeLimit.get()+2*time.Second {
		w.failf("shutdown", "%s still had requests after %s", p.name, took)
	}
	began = time.Now()
	p.handsOver(w.newEvent())
	p.sender.drain(stopsWithin)
	if took := time.Since(began); took > stopsWithin {
		w.failf("shutdown", "%s stopped after %s", p.name, took)
	}
	w.bury(p)
	p.freeReaders()
	w.notef("%s has stopped", p.name)
	w.reopen()
}

// freeReaders ends the goroutines of a process that is gone which wait for the
// memory of a closed lane. A real process takes them along.
func (p *simProcess) freeReaders() {
	p.sender.mu.Lock()
	defer p.sender.mu.Unlock()
	for _, lane := range p.sender.lanes {
		lane.memory.mu.Lock()
		lane.memory.held = math.MinInt64 / 2
		lane.memory.freed.Broadcast()
		lane.memory.mu.Unlock()
	}
}

func (w *simWorld) bury(p *simProcess) {
	event := w.newEvent()
	event.to = event.from
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.handing != nil {
		event.number = p.handing.number // a stop and its end count once
	}
	p.dead, p.stopping = event, true
	if max(p.all, p.own) == linkHangs {
		close(p.healed)
		p.healed = make(chan struct{})
	}
	p.all, p.own = linkWorks, linkWorks
}

// reopen gives the next process what is on disk, when the storage is a file.
func (w *simWorld) reopen() {
	if file, ok := w.backend.(*simFile); ok {
		w.storing.Lock()
		defer w.storing.Unlock()
		file.reopen()
	}
}

// failover takes the storage back to what it was at that time.
func (w *simWorld) failover(to time.Time, restore func()) {
	w.storing.Lock()
	defer w.storing.Unlock()
	restore()
	if !w.plan.file { // a file has no other copy to go back to
		w.wentBack(to)
	}
}

func (w *simWorld) alive() []*simProcess {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(w.procs), (*simProcess).isDead)
}

func (w *simWorld) setLinks(state linkState) {
	w.mu.Lock()
	w.link = state
	w.mu.Unlock()
	for _, p := range w.alive() {
		p.mu.Lock()
		own := p.own
		p.mu.Unlock()
		p.setLinks(state, own)
	}
}

// isFrozen reports whether the storage works on nothing now.
func (w *simWorld) isFrozen() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.link == linkHangs
}

func (w *simWorld) setServices(channel, pager time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.channel, w.pager = channel, pager
	w.noteLocked("channels take %s, on-call takes %s", channel, pager)
}

// breaks notes that something is broken until the returned function is called.
func (w *simWorld) breaks() (repaired func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.setbacks++
	if w.faults++; w.faults == 1 {
		w.brokenSince = time.Now()
	}
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.repairedAt = time.Now()
		if w.faults--; w.faults == 0 {
			w.broken += time.Since(w.brokenSince)
			w.brokenSince = time.Time{}
		}
	}
}

func (w *simWorld) brokenLocked() time.Duration {
	if w.brokenSince.IsZero() {
		return w.broken
	}
	return w.broken + time.Since(w.brokenSince)
}

// storageFault breaks the storage for everybody and repairs it.
func (w *simWorld) storageFault(what string) {
	defer w.breaks()()
	lasts := w.between(what+" lasts", 2*time.Second, 100*time.Second)
	switch kind := int(w.draw(what) * 7); kind {
	case 6:
		w.backlog(what)
	case 0, 1, 2, 3:
		state := []linkState{linkFails, linkSlow, linkHangs, linkHangs}[kind]
		w.notef("the storage is in state %d for %s", state, lasts)
		w.setLinks(state)
		passTime(lasts)
		if state == linkHangs && w.draw(what+" then") < 0.5 {
			w.notef("the storage comes back under load, and is slow")
			w.setLinks(linkSlow)
			passTime(2 * time.Minute)
		}
		w.setLinks(linkWorks)
		w.notef("the storage works")
	default:
		w.storing.Lock()
		at, restore := time.Now(), w.backend.snapshot()
		w.storing.Unlock()
		passTime(w.between(what+" loses", 100*time.Millisecond, 4*time.Second))
		w.failover(at, restore)
		if w.draw(what+" renewals") < 0.3 {
			// Nobody learns from a renewal what is missing.
			for _, p := range w.alive() {
				p.delayCalls("hold", 10*time.Minute)
				defer p.delayCalls("hold", 0)
			}
			defer passTime(w.between(what+" renewals fail", 10*time.Second, 50*time.Second))
		}
		if p := w.pick(what + " who"); p != nil && w.draw(what+" and") < 0.3 && !w.plan.file {
			// One goes down with it.
			w.kill(p)
			passTime(w.between(what+" down", 0, time.Minute))
			w.start(what + " next")
		}
	}
}

// backlog is an outage in which many results pile up that the storage then takes
// slowly, while what was accepted before it is still being sent.
func (w *simWorld) backlog(what string) {
	flood := func(name string) {
		w.sending.Go(func() { w.send("flood", fmt.Sprint("flood-", what, name), 150, 2) })
	}
	w.setServices(4*time.Second, 50*time.Millisecond)
	flood("before")
	passTime(8 * time.Second)
	w.notef("the storage hangs, and is slow after that")
	w.setLinks(linkHangs)
	w.setServices(50*time.Millisecond, 50*time.Millisecond)
	if w.plan.memory > 0 {
		// Each request has room, and is sent before the next one comes.
		for i := range 12 {
			w.sending.Go(func() { w.send("small", fmt.Sprint("small-", what, "-", i), max(w.plan.memory/4, 1), 2) })
			passTime(4 * time.Second)
		}
	} else {
		flood("meanwhile")
		flood("too")
		passTime(w.between(what+" lasts", 20*time.Second, 50*time.Second))
	}
	w.setLinks(linkSlow)
	passTime(4 * time.Minute)
	w.setLinks(linkWorks)
	w.notef("the storage works")
}

// processFault breaks one process, or its way to the storage, and repairs it.
func (w *simWorld) processFault(what string) {
	defer w.breaks()()
	p := w.pick(what + " who")
	if p == nil {
		return
	}
	lasts := w.between(what+" lasts", 2*time.Second, 100*time.Second)
	switch kind := int(w.draw(what) * 6); kind {
	case 0, 1, 2:
		if kind == 0 {
			w.stop(p)
		} else {
			w.kill(p)
		}
		if w.draw(what+" soon") < 0.5 {
			lasts /= 20
		}
		passTime(lasts)
		w.start(what + " next")
	case 3, 4:
		w.notef("%s is cut off for %s", p.name, lasts)
		p.setLink(linkHangs)
		passTime(lasts)
		p.setLink(linkWorks)
		w.notef("%s is back", p.name)
	case 5:
		op := []string{"hold", "claim", "take", "record", "withdraw", "add", "get"}[int(w.draw(what+" call")*7)]
		by := []time.Duration{4 * time.Second, 10 * time.Minute}[int(w.draw(what+" by")*2)]
		w.notef("the %s calls of %s take %s more for %s", op, p.name, by, lasts)
		p.delayCalls(op, by)
		passTime(lasts)
		p.delayCalls(op, 0)
		w.notef("the %s calls of %s work", op, p.name)
	}
}

// longBreak is nobody running for longer than an alert is good for.
func (w *simWorld) longBreak() {
	defer w.breaks()()
	for _, p := range w.alive() {
		w.kill(p)
	}
	lasts := w.between("break", 30*time.Minute, 2*time.Hour)
	w.notef("nothing runs for %s", lasts)
	passTime(lasts)
	w.mu.Lock()
	w.nobodyRan = lasts
	w.mu.Unlock()
	for i := range w.plan.processes {
		w.start(fmt.Sprint("late", i))
	}
}

// leaveBehind stores an alert that a process of another organization accepted
// and did not finish.
func (w *simWorld) leaveBehind() {
	a := newSimAlert("earlier-0")
	a.answered, a.stored, a.id = true, true, "earlier"
	due := time.Duration(0)
	left := &storage.PendingDelivery{DeliveryRef: storage.DeliveryRef{ID: a.id, IncidentID: a.id}, OrgID: "acme", Step: storage.StepSending, PageIn: &due,
		State: storage.DeliveryState{Channels: []storage.DeliveryChannel{{Name: lark}, {Name: teams}}}}
	rec := &storage.IncidentRecord{ID: a.id, OrgID: "acme", Title: a.title, CreatedAt: time.Now(), NotifyStatus: "pending", Content: map[string]interface{}{"title": a.title}}
	if err := w.backend.AddIncidents(context.Background(), []*storage.IncidentRecord{rec}, []*storage.PendingDelivery{left}, storage.DeliveryHold{Owner: "gone", For: time.Second}); err != nil {
		w.failf("harness", "an alert could not be left behind: %v", err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	a.addedAt = time.Now()
	w.alerts[a.title], w.byID[a.id] = a, a
}

func (w *simWorld) run() {
	w.backend.tick()
	if w.plan.staysOpen {
		if err := SaveIntakeSettings(w.backend, IntakeSettings{AutoResolveWebhook: false}); err != nil {
			w.failf("harness", "the settings could not be stored: %v", err)
		}
	}
	if w.plan.otherOrg {
		w.leaveBehind()
	}
	for i := range w.plan.processes {
		w.start(fmt.Sprintf("p%d", i))
	}
	ends := make(chan struct{})
	w.sending.Go(func() { // quiet sources
		for i := 0; ; i++ {
			select {
			case <-ends:
				return
			case <-time.After(w.between("quiet", time.Second, 20*time.Second)):
			}
			w.sending.Go(func() { w.send(fmt.Sprint("quiet", i%7), fmt.Sprint("quiet", i), 1+int(w.draw("size")*4), 1) })
		}
	})
	switch {
	case w.situation != nil:
		passTime(w.between("before", time.Second, 20*time.Second))
		w.notef("situation: %s", w.situation.name)
		w.situation.run(w)
	case w.plan.steady:
		// The channels can't keep up, for longer than people get to acknowledge.
		w.setServices(4*time.Second, 50*time.Millisecond)
		for i := range 75 {
			w.sending.Go(func() { w.send("steady", fmt.Sprint("steady", i), 25, 4) })
			passTime(4 * time.Second)
		}
	case w.plan.busy:
		// The storage can't keep up with the new alerts.
		w.setServices(50*time.Millisecond, 50*time.Millisecond)
		for i := range w.plan.floodOf(900) {
			w.sending.Go(func() { w.send("busy", fmt.Sprint("busy", i), 3, 3) })
			passTime(w.between("busy", 100*time.Millisecond, 200*time.Millisecond))
		}
	}
	for n := range w.plan.faults {
		delays := []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 4 * time.Second, silent}
		w.setServices(delays[int(w.draw("channel")*4)], delays[int(w.draw("pager")*3)])
		if w.draw("flood") < 0.4 {
			w.sending.Go(func() { w.send("flood", fmt.Sprint("flood", n), 150, 1) })
		}
		passTime(w.between("before", time.Second, time.Minute))
		var faults sync.WaitGroup
		kind := w.draw("faults")
		if kind < 0.7 {
			faults.Go(func() { w.storageFault(fmt.Sprint("s", n)) })
		}
		if kind > 0.45 { // both at once, now and then
			faults.Go(func() {
				passTime(w.between("then", 0, 40*time.Second))
				w.processFault(fmt.Sprint("p", n))
			})
		}
		faults.Wait()
	}
	if w.plan.long {
		w.longBreak()
	}
	close(ends)
	w.setServices(50*time.Millisecond, 50*time.Millisecond)
	w.sending.Wait()
	w.notef("everything works")
	passTime(max(40*time.Minute, w.plan.settingsAt))
	w.check()
	for _, p := range w.alive() {
		w.stop(p)
	}
	passTime(15 * time.Minute) // for calls that are still under way
}

func newSimWorld(t *testing.T, seed uint64, backend simBackend) *simWorld {
	return &simWorld{t: t, seed: seed, backend: backend, began: time.Now(), draws: map[string]uint64{}, alerts: map[string]*simAlert{}, byID: map[string]*simAlert{}, pauses: map[string][]time.Time{}, accepted: map[string]int{},
		plan: simPlan{slots: 8}}
}

// waits sets how long people get to acknowledge.
func (w *simWorld) waits(wait time.Duration) {
	w.wait = wait
	config.GetConfig().OnCall.WaitMinutes = int(wait / time.Minute)
}

// simResult is what one seed gave.
type simResult struct {
	Seed     uint64
	Course   string         `json:",omitempty"` // the situation, if it was one
	Failed   []string       `json:",omitempty"`
	Accepted map[string]int `json:",omitempty"`
	Alerts   int
	Arrived  int
	History  uint64 // a hash of the log
	Took     time.Duration
	log      []string
}

// seededIDs makes the IDs of incidents and processes depend on the seed.
type seededIDs struct {
	mu     sync.Mutex
	random *rand.ChaCha8
}

func (s *seededIDs) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.random.Read(p)
}

// simBackends makes the storage of a run. change can alter the plan.
type simBackends func(plan *simPlan) (backend simBackend, done func())

// simulate runs one seed.
func simulate(t *testing.T, seed uint64, backends simBackends) (result simResult) {
	uuid.SetRand(&seededIDs{random: rand.NewChaCha8([32]byte{byte(seed), byte(seed >> 8), byte(seed >> 16), byte(seed >> 24), byte(seed >> 32), byte(seed >> 40)})})
	defer uuid.SetRand(nil)
	lastSettings.Store(nil)
	synctest.Test(t, func(t *testing.T) {
		w := newSimWorld(t, seed, nil)
		w.plan = planOf(w)
		var done func()
		w.backend, done = backends(&w.plan)
		defer done()
		if w.plan.file && w.situation != nil {
			w.situation, w.plan.faults = nil, 2 // most of them need two processes
		}
		if w.plan.settingsAt > 0 {
			teamsInFile := config.GetConfig().Alert.MSTeams.Enable
			config.GetConfig().Alert.MSTeams.Enable = false
			config.SetAlertConfigResolver(w)
			defer func() {
				config.SetAlertConfigResolver(nil)
				config.GetConfig().Alert.MSTeams.Enable = teamsInFile
			}()
		}
		w.notef("plan %+v", w.plan)
		w.run()
		w.mu.Lock()
		defer w.mu.Unlock()
		hash := fnv.New64a()
		for _, line := range w.log {
			_, _ = io.WriteString(hash, line+"\n")
		}
		result = simResult{Seed: seed, Failed: w.failed, Accepted: w.accepted, Alerts: len(w.alerts), History: hash.Sum64(), log: w.log}
		if w.situation != nil {
			result.Course = w.situation.name
		}
		for _, a := range w.alerts {
			for _, target := range simTargets {
				result.Arrived += len(a.arrivals(target))
			}
		}
	})
	return result
}

// useSimulation sets up what all runs share.
func useSimulation(t *testing.T) {
	loadAgentTestConfig(t)
	cfg := config.GetConfig()
	onCall, alert := cfg.OnCall, cfg.Alert
	t.Cleanup(func() { cfg.OnCall, cfg.Alert = onCall, alert })
	cfg.OnCall.Enable, cfg.Alert.Lark.Enable, cfg.Alert.MSTeams.Enable = true, true, true
	core.SetOnCallWorkflow(core.NewOnCallWorkflow(nil, &modeOnCallProvider{}))
	t.Cleanup(func() { core.SetOnCallWorkflow(nil) })
	previous := log.Writer()
	log.SetOutput(simLog{})
	t.Cleanup(func() { log.SetOutput(previous) })
}

const (
	simWorkerEnv = "DELIVERY_SIM_WORKER" // the seeds of a worker: "first count step"
	simResultTag = "SIMULATED "
)

// simulatesHere reports whether this process runs seeds itself.
func simulatesHere() bool {
	return os.Getenv(simWorkerEnv) != "" || os.Getenv("DELIVERY_SIM_SEED") != ""
}

// simulateMany runs fixed seeds and some random ones, each processor its share.
// A run changes settings of the whole process, and one that has a processor for
// itself goes the same way each time, so the shares run in processes of their
// own: this test again, with the seeds in its environment. workersEach is how
// many of them share a processor.
func simulateMany(t *testing.T, fixed, random, workersEach int, backends simBackends) {
	if work := os.Getenv(simWorkerEnv); work != "" {
		var first, count, step uint64
		if _, err := fmt.Sscan(work, &first, &count, &step); err != nil {
			t.Fatal(err)
		}
		simulateShare(t, first, count, step, backends)
		return
	}
	if text := os.Getenv("DELIVERY_SIM_SEED"); text != "" {
		simulateOne(t, text, backends)
		return
	}
	lasts, err := time.ParseDuration(os.Getenv("DELIVERY_SIM_FOR"))
	if err != nil {
		lasts = 0
	}
	if end, limited := t.Deadline(); limited && lasts > 0 && time.Until(end) < lasts+lastSeeds {
		t.Fatalf("the seeds that run at the end of %s need up to %s more: set -timeout", lasts, lastSeeds)
	}
	workers := uint64(max(1, runtime.GOMAXPROCS(0)*workersEach))
	first := rand.Uint64N(1 << 40)
	var shares []string
	for i := range workers {
		if lasts > 0 {
			shares = append(shares, fmt.Sprint(first+i, " ", 1<<40, " ", workers))
			continue
		}
		each := func(count int) uint64 { return (uint64(count) + workers - 1 - i) / workers }
		shares = append(shares, fmt.Sprint(1+i, " ", each(fixed), " ", workers), fmt.Sprint(first+i, " ", each(random), " ", workers))
	}
	runShares(t, shares, int(workers), lasts)
}

func runShares(t *testing.T, shares []string, workers int, lasts time.Duration) {
	began := time.Now()
	var mu sync.Mutex
	var results []simResult
	var working sync.WaitGroup
	places := make(chan struct{}, workers)
	for _, share := range shares {
		working.Go(func() {
			places <- struct{}{}
			defer func() { <-places }()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.timeout=14m")
			cmd.Env = append(os.Environ(), simWorkerEnv+"="+share, "DELIVERY_SIM_FOR="+lasts.String(), "GOMAXPROCS=1", "GODEBUG=asyncpreemptoff=1", "GOGC=400")
			out, err := cmd.CombinedOutput()
			mu.Lock()
			defer mu.Unlock()
			for line := range strings.Lines(string(out)) {
				if text, ok := strings.CutPrefix(line, simResultTag); ok {
					var result simResult
					if err := json.Unmarshal([]byte(text), &result); err != nil {
						t.Error(err)
					}
					results = append(results, result)
				}
			}
			if err != nil {
				t.Errorf("the seeds %q did not end: %v\n%s", share, err, out[max(0, len(out)-3000):])
			}
		})
	}
	working.Wait()
	sumUp(t, results, time.Since(began))
}

func sumUp(t *testing.T, results []simResult, took time.Duration) {
	slices.SortFunc(results, func(a, b simResult) int { return int(int64(a.Seed) - int64(b.Seed)) })
	alerts, arrived, accepted, broken, shown := 0, 0, map[string]int{}, map[string]int{}, 0
	for _, result := range results {
		alerts, arrived = alerts+result.Alerts, arrived+result.Arrived
		for what, count := range result.Accepted {
			accepted[what] += count
		}
		if len(result.Failed) == 0 {
			continue
		}
		rules := map[string]bool{}
		for _, failed := range result.Failed {
			rule, _, _ := strings.Cut(failed, "]")
			rules[rule+"]"] = true
		}
		for rule := range rules {
			broken[rule]++
		}
		if shown++; shown <= 5 {
			t.Errorf("seed %d, %d rules broken; run it again with DELIVERY_SIM_SEED=%d:\n%s", result.Seed, len(result.Failed), result.Seed, strings.Join(result.Failed[:min(4, len(result.Failed))], "\n"))
		}
	}
	slowest := slices.MaxFunc(append(results, simResult{}), func(a, b simResult) int { return int(a.Took - b.Took) })
	if len(results) == 0 {
		t.Error("no seed ran")
	}
	t.Logf("%d seeds in %s, %d failed; %d alerts, %d messages and pages; the longest was seed %d with %s", len(results), took.Round(time.Second/10), shown, alerts, arrived, slowest.Seed, slowest.Took.Round(time.Second/10))
	if shown > 0 {
		t.Logf("seeds by broken rule: %v", broken)
	}
	t.Logf("accepted, because nothing could prevent it: %v", accepted)
}

func simulateShare(t *testing.T, first, count, step uint64, backends simBackends) {
	useSimulation(t)
	end := time.Time{}
	if lasts, err := time.ParseDuration(os.Getenv("DELIVERY_SIM_FOR")); err == nil && lasts > 0 {
		end = time.Now().Add(lasts)
	}
	for i := uint64(0); i < count && (end.IsZero() || time.Now().Before(end)); i++ {
		began := time.Now()
		result := simulate(t, first+i*step, backends)
		result.Took = time.Since(began)
		if len(result.Failed) > 0 {
			keepLog(t, result) // a replay is not always the same
		}
		text, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("%s%s\n", simResultTag, text)
	}
}

// keepLog writes the history of a seed to a file and returns its name.
func keepLog(t *testing.T, result simResult) string {
	name := filepath.Join(os.TempDir(), fmt.Sprintf("delivery-simulation-%d.log", result.Seed))
	if err := os.WriteFile(name, []byte(strings.Join(result.log, "\n")), 0o600); err != nil {
		t.Log(err)
	}
	return name
}

// simulateOne runs one seed again and keeps its history. It needs the one
// processor the seed had.
func simulateOne(t *testing.T, text string, backends simBackends) {
	seed, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	useSimulation(t)
	replays, _ := strconv.Atoi(os.Getenv("DELIVERY_SIM_REPLAYS"))
	histories, failed := map[uint64]int{}, 0
	var last simResult
	for range max(1, replays) {
		result := simulate(t, seed, backends)
		histories[result.History]++
		if len(result.Failed) > 0 {
			failed++
		}
		if last.log == nil || len(result.Failed) > 0 {
			last = result
		}
	}
	name := keepLog(t, last)
	t.Logf("seed %d failed %d of %d times, with %d different histories; one is in %s", seed, failed, max(1, replays), len(histories), name)
	if failed > 0 {
		t.Errorf("%d rules broken:\n%s", len(last.Failed), strings.Join(last.Failed[:min(12, len(last.Failed))], "\n"))
	}
}

func onMemory(*simPlan) (simBackend, func()) { return newSimMemory(), func() {} }

// Each seed plays one of the situations in which two processes, or a process and
// a person, meet.
func TestDeliverySimulation_Handovers(t *testing.T) {
	playAll(t, handovers)
}

// The same for the moments in which a limit was looked at too early.
func TestDeliverySimulation_TightMoments(t *testing.T) { playAll(t, tightMoments) }

func playAll(t *testing.T, all []simSituation) {
	plays = all
	t.Cleanup(func() { plays = nil })
	if simRaces {
		simulateMany(t, 6, 3, 1, onMemory)
		return
	}
	simulateMany(t, 60, 30, 1, onMemory)
}

// Every alert that was accepted is sent and paged once, or shows why not,
// whatever breaks.
func TestDeliverySimulation(t *testing.T) {
	if simRaces { // a seed takes ten times as long, and needs to run only once
		simulateMany(t, 24, 8, 1, onMemory)
		return
	}
	simulateMany(t, 120, 60, 1, onMemory)
}

// The same with the file store, which one process has for itself. A seed is slow,
// because each save writes the whole file and waits for the disk.
func TestDeliverySimulation_File(t *testing.T) {
	dir := t.TempDir()
	runs, seeds := 0, 3
	if simRaces {
		seeds = 2
	}
	simulateMany(t, seeds, 0, 1, func(plan *simPlan) (simBackend, func()) {
		runs++
		plan.file, plan.processes, plan.largeTable, plan.busy, plan.steady = true, 1, false, false, false
		plan.slots, plan.rowCost = 8, 0                                        // those are of a database
		plan.brief, plan.long, plan.memory = true, false, min(plan.memory, 60) // each save writes the whole file
		return newSimFile(filepath.Join(dir, strconv.Itoa(runs))), func() {}
	})
}

// active are the alerts a process works on.
func (p *simProcess) active() []*alertDelivery { return p.sender.activeList() }

// excuse does nothing: the rules find out by themselves what may repeat.
func (w *simWorld) excuse(*simProcess, []*alertDelivery) {}

// Only the time in which renewals were slow is a cut-off, whatever is slow later.
func TestCutOffs_AreThoseOfTheirTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSimWorld(t, 1, nil)
		p := &simProcess{world: w, lastWord: time.Now()}
		answers := func() { // for a minute, to all other calls
			for range 12 {
				passTime(5 * time.Second)
				p.gotAnswer()
			}
		}
		slow := func(call string) {
			p.delayCalls(call, 10*time.Minute)
			answers()
			p.delayCalls(call, 0)
			answers()
		}
		slow("record")
		began := time.Now()
		slow("hold")
		p.delayCalls("record", 10*time.Minute)
		cuts := p.cutOffs(time.Now())
		if len(cuts) != 1 || !cuts[0].from.Equal(began) || cuts[0].lasted(time.Now()) != time.Minute {
			t.Fatalf("%d cut-offs, want the one minute in which renewals were slow", len(cuts))
		}
	})
}

// A service that refuses an alert in time has settled whether it came in time,
// one that asks for a pause has not.
func TestInTime_CountsTheFirstAnswerOfTheService(t *testing.T) {
	refuses, waits := errors.New("status 400: no"), &core.RateLimitError{After: asksToWait, Err: errors.New("status 429")}
	for name, c := range map[string]struct {
		to       string
		answer   error
		after    time.Duration
		stored   bool // that it was refused
		failures int
	}{
		"refused in time":               {lark, refuses, 40 * time.Second, false, 0},
		"refused too late":              {lark, refuses, 50 * time.Second, false, 1},
		"asked for a pause":             {lark, waits, 40 * time.Second, false, 1},
		"refused, and that was stored":  {lark, refuses, 40 * time.Second, true, 1},
		"page refused in time":          {onCallPage, refuses, 40 * time.Second, false, 0},
		"page refused too late":         {onCallPage, refuses, 50 * time.Second, false, 1},
		"page asked for a pause":        {onCallPage, waits, 40 * time.Second, false, 1},
		"page refused, that was stored": {onCallPage, refuses, 40 * time.Second, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newSimWorld(t, 1, nil)
				a, p := newSimAlert("quiet"), &simProcess{world: w}
				passTime(c.after)
				w.isNotTaken(a, c.to, 0, c.answer) // of a page before the storage has the alert
				if a.pageDue = a.asked; c.stored {
					a.durable[c.to] = time.Now()
				}
				passTime(3 * time.Minute)
				w.arrives(p, a, c.to)
				if len(w.failed) != c.failures {
					t.Fatalf("failures %q, want %d", w.failed, c.failures)
				}
			})
		})
	}
}

// Alerts that waited for the settings may be later by the pauses that the
// service asked for since then, and by nothing else.
func TestInTime_AllowsForThePausesOfTheService(t *testing.T) {
	waits := &core.RateLimitError{After: asksToWait, Err: errors.New("status 429")}
	for name, c := range map[string]struct {
		to       string
		after    time.Duration
		failures int
	}{
		"within the pauses": {teams, 48 * time.Second, 0},
		"later than that":   {teams, 50 * time.Second, 1},
		"another channel":   {lark, 10 * time.Second, 1}, // it did not wait for settings
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newSimWorld(t, 1, nil)
				w.plan.settingsAt = time.Minute
				a, p, other := &simAlert{title: "quiet", asked: time.Now(), sends: map[string][]time.Time{}, tries: map[string][]*simTry{}}, &simProcess{world: w}, &simAlert{title: "other"}
				w.isNotTaken(other, c.to, 0, waits) // before they were known
				passTime(time.Minute)
				w.isNotTaken(other, c.to, 0, waits)
				w.isNotTaken(other, c.to, 0, waits) // at the same time
				passTime(10 * time.Second)
				w.isNotTaken(other, c.to, 0, waits)
				passTime(c.after - 10*time.Second)
				w.arrives(p, a, c.to)
				if len(w.failed) != c.failures {
					t.Fatalf("failures %q, want %d", w.failed, c.failures)
				}
			})
		})
	}
}

// simHistory is a file storage whose history lacks some incidents.
type simHistory struct {
	simBackend
	gone map[string]bool
	says storage.IncidentRecord
}

func (h *simHistory) tick() {}

func (h *simHistory) GetIncident(id string) (*storage.IncidentRecord, error) {
	if h.gone[id] {
		return nil, storage.ErrNotFound
	}
	rec := h.says
	rec.ID = id
	return &rec, nil
}

func (h *simHistory) HoldDeliveries(context.Context, storage.DeliveryHold, []string, []string) (map[string]storage.DeliveryHolder, error) {
	return nil, nil
}

// Only a finished incident may leave the history, only when there are enough
// newer ones, and not with a failure that nobody could read there.
func TestHistory_OnlyFinishedIncidentsMakeRoom(t *testing.T) {
	for name, c := range map[string]struct {
		newer            int
		leavesUnfinished bool
		finishesLast     bool // of all, and then leaves
		neverSent        bool // to one channel, and the service refused it
		says             string
		neverShown       bool
		rule             string
	}{
		"finished, and enough are newer":      {newer: keepsFinished},
		"finished, and one too few are newer": {newer: keepsFinished - 1, rule: "[history]"},
		"not finished":                        {newer: keepsFinished, leavesUnfinished: true, rule: "[history]"},
		"finished after all others":           {newer: keepsFinished, finishesLast: true, rule: "[history]"},
		"a failure that was shown":            {newer: keepsFinished, neverSent: true, says: lark + ": status 400"},
		"a failure that was not shown":        {newer: keepsFinished, neverSent: true, says: lark + ": status 400", neverShown: true, rule: "[lost]"},
		"a failure that was left out":         {newer: keepsFinished, neverSent: true, rule: "[lost]"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backend := &simHistory{gone: map[string]bool{}, says: storage.IncidentRecord{NotifyStatus: "partial", NotifyError: c.says}}
				w := newSimWorld(t, 1, backend)
				w.plan.file = true
				p := &simProcess{world: w}
				add := func(id string, left ...*storage.PendingDelivery) *simAlert {
					a := newSimAlert(id)
					a.id, a.answered, a.stored = id, true, true
					for _, target := range simTargets {
						a.tries[target] = []*simTry{{by: p, began: time.Now(), ended: time.Now(), arrived: true}}
						a.sends[target] = []time.Time{time.Now()}
					}
					a.pages = a.sends[onCallPage]
					w.alerts[id], w.byID[id] = a, a
					w.added(p, []*storage.IncidentRecord{{ID: id}}, left)
					w.looksAtHistory(id)
					passTime(time.Millisecond)
					return a
				}
				due := time.Minute
				old := add("old", &storage.PendingDelivery{ID: "old", IncidentID: "old", Step: storage.StepWaiting, PageIn: &due})
				if c.neverSent {
					old.sends[lark], old.tries[lark][0].arrived, old.tries[lark][0].failed = nil, false, true
				}
				finishes := func() {
					w.hasIncident("old", !backend.gone["old"])
					w.recorded("old", nil)
					w.looksAtHistory("old")
				}
				if !c.leavesUnfinished && !c.finishesLast {
					backend.gone["old"] = c.neverShown
					w.recorded("old", nil)
					w.looksAtHistory("old")
				}
				backend.gone["old"] = !c.finishesLast
				for i := range c.newer {
					add(fmt.Sprint("new-", i))
				}
				if c.leavesUnfinished {
					finishes() // its late result must not hide that
				}
				if c.finishesLast {
					finishes()
					backend.gone["old"] = true
				}
				w.check()
				switch {
				case c.rule == "" && len(w.failed) > 0, c.rule != "" && (len(w.failed) == 0 || !strings.HasPrefix(w.failed[0], c.rule)):
					t.Fatalf("failures %.300q, want %q", w.failed, c.rule)
				}
			})
		})
	}
}

// An alert can be taken from a process that asked for it all the time and got no
// answer, and not from one that stopped asking or was heard a moment ago.
func TestCouldNotKeep_AsksAllTheTime(t *testing.T) {
	for name, c := range map[string]struct {
		every, since time.Duration
		want         bool
	}{
		"asks all the time":   {5 * time.Second, 61 * time.Second, true},
		"asks too rarely":     {20 * time.Second, 61 * time.Second, false},
		"does not ask at all": {time.Hour, 61 * time.Second, false},
		"is still held":       {5 * time.Second, 55 * time.Second, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &simProcess{}
				p.keeps(map[string]storage.DeliveryHolder{"a": storage.HeldByOwner})
				for began := time.Now(); time.Since(began)+c.every < c.since; {
					passTime(c.every)
					p.asksToKeep([]string{"a"})
				}
				if got := p.couldNotKeep("a", time.Now().Add(c.since%c.every)); got != c.want {
					t.Fatalf("got %v", got)
				}
			})
		})
	}
}
