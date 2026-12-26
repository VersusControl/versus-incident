package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/logging"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// These are shown on the incident and to the sender.
var (
	errLaneFull     = fmt.Errorf("Not sent, because %d alerts already wait for this channel. Check that the channel answers, and what sends so many alerts", maxWaitingSends)
	errPagesFull    = fmt.Errorf("Nobody was paged, because %d alerts already wait for on-call. Check that your on-call service answers, and what sends so many alerts", maxWaitingSends)
	errSendStopped  = errors.New("Not sent, because Versus was stopped before its turn")
	errPageStopped  = errors.New("Nobody was paged, because Versus was stopped before that")
	errMaybeSent    = errors.New("This alert may or may not have arrived: Versus was stopped while it was being sent. Check the channel")
	errMaybePaged   = errors.New("On-call may or may not have been paged: Versus was stopped while it was paging. Check with your on-call service")
	errAlertGone    = errors.New("Not sent, because the alert was no longer in the storage when its turn came")
	errChannelOff   = errors.New("Not sent, because the channel was turned off before its turn")
	errNotReadable  = errors.New("Not sent, because Versus could not prepare the alert for this channel. The log of Versus has the details")
	errNotAskable   = errors.New("Versus could not page on-call because of an internal error. The log of Versus has the details")
	errEndsVersus   = fmt.Errorf("Not sent, because Versus was stopped %d times while it was sending this alert, and the alert may be the reason. Check why Versus stopped, for example whether it ran out of memory", maxCrashes)
	errStillLimited = errors.New("Not sent, because the channel kept asking for a pause. It gets more messages than it takes")

	errUnreadable     = errors.New("Not sent, because Versus could not read what was left to do for this alert. The log of Versus has the details")
	errMaybeUnread    = errors.New("Some channels may not have got this alert, because Versus could not read what was left to do for it. The log of Versus has the details")
	errPageUnreadable = errors.New("Nobody was paged, because Versus could not read what was left to do for this alert. The log of Versus has the details")

	errNoStorage = errors.New("no storage is configured")
)

const (
	// maxTries bounds how often an alert is sent again to a service that asks
	// for a pause.
	maxTries = 10
	// maxCrashes is how often a process may be gone while it is sending an alert
	// until the alert is given up.
	maxCrashes = 5
	// The pause is kept between these, also when the service names another one.
	minPause, maxPause = time.Second, time.Minute
	// settleWithin is how long a result that can't be stored is kept.
	settleWithin = 6 * time.Hour
)

// sendState is how far one channel, or the page, has come.
type sendState struct {
	running bool // the service has it, or may have
	done    bool
	err     error
	// unclear is set with err when the channel may have got the alert all the
	// same.
	unclear bool
	tries   int
	// parked is set while the channel can't be built, because its settings
	// can't be read. It is not in its lane then; see addMissing.
	parked bool
	// shelved is set when the queue had no place: the storage keeps it until a
	// process that has one takes the alert.
	shelved bool
	// fromFile see storage.DeliveryChannel.
	fromFile bool
	// note says how an alert that arrived differs from what it should look like.
	note string
}

func (s *sendState) finish(err error) {
	s.running, s.done, s.err, s.unclear = false, true, utils.SafeError(err), mayHaveArrived(err)
}

// alertDelivery is one alert on its way to its channels and to on-call. Its
// storage.DeliveryStep follows from it; see leftLocked.
type alertDelivery struct {
	sender *alertSender
	saved  storage.Provider
	// pending is set while the storage knows what is left to do for the
	// alert, so another process finishes it when this one can't.
	pending storage.PendingDeliveryStore
	params  *map[string]string
	// routing is what of params is stored with the alert. onlyRouting is set once
	// params are no more than that.
	routing     map[string]string
	onlyRouting bool
	// factBytes is what onResult keeps, and weighed what the alert counts for in
	// sender.waiting.
	factBytes, weighed int64
	notice             string
	id, orgID          string // of the incident
	// key names this delivery in the storage. It is id, except for an incident
	// that is sent again.
	key        string
	teamID     string
	deliveryID string
	// share is the source of the alert, for the turns in the lanes.
	share string
	// accepted orders the alerts in the lanes; pageIn counts from pageFrom.
	accepted, pageFrom time.Time
	// triedAt is when a result was written last, or that was tried.
	triedAt time.Time
	// number is the order in which the sender got the alerts.
	number      uint64
	resolved    bool
	autoResolve bool
	// resumed is set for one that another process left, and duePage when it was
	// taken over for its page.
	resumed, duePage bool
	// crashes see storage.PendingDelivery. suspect is set for an alert that may
	// have ended a process, so its sends are counted before they start.
	crashes int
	// unclearEnd is set when a process ended before that and nobody knows
	// whether it was sending this alert, because the first send is not counted.
	unclearEnd bool
	suspect    bool
	// version is that of the last write; see storage.PendingDelivery.
	version int64
	onCall  bool
	// waits is set when people get pageIn to acknowledge the incident. Without
	// it on-call is paged once the channels are done, after pageIn at the
	// latest.
	waits    bool
	pageIn   time.Duration
	channels []string
	// targets are the recipients of each channel; onCallTargets those of on-call.
	targets       [][]string
	onCallTargets []string
	// places are the channels that have room for the alert.
	places   []int
	cost     int64
	finished chan struct{} // closed when the sender can get its answer
	// seenAt is what this delivery wrote as the last time of a detection. An
	// incident with an earlier one does not have the write.
	seenAt *time.Time

	// recording has a value while a result is written, so they are written one
	// at a time. It is a channel and no lock, because that takes time.
	recording chan struct{}

	mu sync.Mutex
	// incident and providers are nil once the content was given up; freeKept
	// gives back the memory they count for.
	incident  *m.Incident
	providers []core.AlertProvider
	freeKept  func()
	loaded    map[int]loadedSend
	// missingSince is since when channels may be missing, because the settings
	// can't be read; zero when they are all known. onlyTo then names those it
	// may go to; nil means all. missed is set when they stay missing.
	missingSince time.Time
	onlyTo       []string
	missed       error
	// record is the incident for the storage. It has no content when the memory
	// for that was given up.
	record *storage.IncidentRecord
	stored bool
	// thereSince is since when the storage has the alert without a break, and
	// thereAt when it last said so. See mayLeaveLocked.
	thereSince, thereAt time.Time
	// free is set when it last said that others may page for the alert.
	free bool
	// unstorable is set when the storage works and refuses the alert.
	unstorable bool
	// saveTried is set once the storage was asked to save the alert.
	saveTried bool
	refused   error
	// counted is set while the alert takes a place in sender.room, and placed
	// while it has one for a save that has no answer yet. See
	// countPlaceLocked.
	counted, placed bool
	// leaving is set while a result is written that leaves the alert to whoever
	// claims it next.
	leaving bool
	// unsureSince is set after one that had no answer: another process may have
	// the alert since then. Only a later write ends that, because the storage
	// refuses the earlier one after it. See mayStartLocked.
	unsureSince time.Time
	// leaves is when it was decided that the next result does that, zero without
	// such a decision.
	leaves time.Time
	// marked is set while the storage has the count of a send in progress.
	marked bool

	states    []sendState
	page      sendState
	paging    bool // on-call has its turn or had it
	askedAt   time.Time
	asks      int
	acked     bool
	pageTimer *time.Timer

	unsettledAt time.Time // when a write failed or was put off; zero when there is nothing to write
	newResult   bool      // since the last write began
	resolvedAt  *time.Time
	onResult    func(EmitResult) // nil once it was called
	// large see setCost.
	large    bool
	answered bool
	closed   bool
	// taken is set when it ended because another process has it. What is under
	// way then is still told to the storage once it was sent.
	taken bool
}

// countPlaceLocked is deferred by everything that changes the delivery. An alert
// takes a place while it is stored, or may be after a save without an answer, and
// still has to be sent to a channel that can be reached. That is brought up to
// date in the step that changes it, and so is who wants to know whether the alert
// was delivered.
func (d *alertDelivery) countPlaceLocked() {
	d.tellLocked()
	mayBeStored := d.stored || d.saveTried && !d.unstorable
	takes := !d.closed && (d.placed || mayBeStored && d.queuedLocked())
	switch {
	case takes == d.counted:
		return
	case takes:
		d.sender.room.add(d.share)
	default:
		d.sender.room.giveBack(d.share)
	}
	d.counted = takes
}

// hasRoom notes that the request took a place for the alert.
func (d *alertDelivery) hasRoom() {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.queuedLocked() {
		d.placed, d.counted = true, true
	}
}

// queuedLocked reports whether a channel that can be reached still has to get
// the alert.
func (d *alertDelivery) queuedLocked() bool {
	return slices.ContainsFunc(d.states, func(state sendState) bool { return !state.done && !state.parked })
}

func (d *alertDelivery) isQueued() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.queuedLocked()
}

func (d *alertDelivery) isShelved() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.isShelvedLocked()
}

// leaveBefore is how long before its page an alert is not left to others any
// more. They need some time to take it, more so when a late renewal still names
// this process.
const leaveBefore = holdFor + 20*time.Second

// mayLeaveLocked reports whether this process may forget the alert, because the
// storage has it for good and nothing of it is in progress here. There is no
// other way to give up an alert that is not finished.
func (d *alertDelivery) mayLeaveLocked() bool {
	return !d.closed && d.stored && d.pending != nil && d.unsureSince.IsZero() && d.thereAt.Sub(d.thereSince) >= d.sender.keptFor && d.canWaitLocked()
}

// canWaitLocked reports whether all that is left waits for something that this
// process does not work on: a place in a queue, the settings of a channel or
// the time of the page.
func (d *alertDelivery) canWaitLocked() bool {
	if d.channelsDoneLocked() && d.pageDoneLocked() {
		return false // only its result is left
	}
	for _, state := range d.states {
		if !state.done && !state.parked && !state.shelved {
			return false
		}
	}
	return !d.page.running && (d.pageDoneLocked() || d.page.shelved || d.waits && !d.paging && d.pageIn-time.Since(d.pageFrom) > leaveBefore)
}

// isShelvedLocked reports whether something waits for a place in a queue.
func (d *alertDelivery) isShelvedLocked() bool {
	return d.page.shelved && !d.page.done || slices.ContainsFunc(d.states, func(state sendState) bool { return state.shelved && !state.done })
}

type leaving int

const (
	stays leaving = iota
	// isFree is an alert that others may take already.
	isFree
	// toHandOver is one that has to be written for that.
	toHandOver
)

// howToLeave tells how to give up an alert that may be left: one with something
// that waits for a queue, or when crowded also any other.
func (d *alertDelivery) howToLeave(crowded bool) leaving {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case !d.mayLeaveLocked() || d.leaving || !crowded && !d.isShelvedLocked():
		d.leaves = time.Time{}
		return stays
	case d.stepLocked() != storage.StepWaiting:
		if d.leaves.IsZero() {
			d.leaves = time.Now()
		}
		return toHandOver
	case d.free && d.unsettledAt.IsZero():
		return isFree
	}
	return stays
}

// unshelve gives an alert that waits for a place another try.
func (d *alertDelivery) unshelve() {
	for i := range d.shelvedChannels() {
		if d.laneOf(i).reserve(d.queueName(), d.accepted) {
			d.queueShelved(i)
		}
	}
	if d.unshelvePage() {
		d.queuePage()
	}
}

func (d *alertDelivery) shelvedChannels() map[int]bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	shelved := map[int]bool{}
	for i, state := range d.states {
		if state.shelved && !state.done && d.mayStartLocked() {
			shelved[i] = true
		}
	}
	return shelved
}

func (d *alertDelivery) queueShelved(i int) {
	lane := d.laneOf(i)
	if !d.takeOffShelf(i) {
		lane.cancel(d.queueName())
		return
	}
	lane.queue(d.channelTask(i, lane.memory))
}

func (d *alertDelivery) takeOffShelf(i int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if !d.mayStartLocked() || !d.states[i].shelved {
		return false
	}
	d.states[i].shelved = false
	return true
}

func (d *alertDelivery) unshelvePage() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if !d.mayStartLocked() || !d.page.shelved || d.page.done {
		return false
	}
	d.page.shelved = false
	return true
}

// keeps reports whether this process keeps the alert. While the write that
// leaves it in the storage has no answer, it waits for that: the storage may
// have given the alert to this process again already.
func (d *alertDelivery) keeps() bool {
	if d.isLeaving() {
		d.recording <- struct{}{}
		<-d.recording
	}
	return !d.isClosed()
}

// mayStartLocked reports whether what waited may be sent from here now. While it
// is not known whether the alert was left it is not, for as long as another
// process would need to say that it has it.
func (d *alertDelivery) mayStartLocked() bool {
	return !d.closed && !d.leaving && time.Since(d.unsureSince) >= holdFor
}

func (d *alertDelivery) isLeaving() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.leaving
}

// leaveLocked ends an alert that the storage has for whoever claims it.
func (d *alertDelivery) leaveLocked() {
	if d.counted {
		d.sender.room.putBack(d.share)
		d.counted = false
	}
	d.endLocked()
}

// failShelved gives up what waits for a place when the storage does not have
// the alert, for one that has no sender who could send it again.
func (d *alertDelivery) failShelved() {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.stored && d.pending != nil {
		return
	}
	for i := range d.states {
		if state := &d.states[i]; state.shelved {
			state.shelved = false
			state.finish(errLaneFull)
		}
	}
}

func (d *alertDelivery) ref() storage.DeliveryRef {
	return storage.DeliveryRef{ID: d.key, IncidentID: d.id}
}

// loadedSend is what one send needs.
type loadedSend struct {
	incident *m.Incident
	provider core.AlertProvider
	release  func()
	err      error
}

func (d *alertDelivery) addChannel(name string, targets []string) {
	d.channels, d.targets, d.states = append(d.channels, name), append(d.targets, targets), append(d.states, sendState{})
}

// channelAt is for those who don't have the lock: channels can be added.
func (d *alertDelivery) channelAt(i int) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.channels[i]
}

// stores notes the result of storing the alert. One that is not stored yet is
// stored later, with what is left to do by then. It is paged at once, because
// nobody can acknowledge it and its sender wants an answer.
func (d *alertDelivery) stores(err error) {
	if err != nil && !errors.Is(err, errNoStorage) {
		deliveryWarnings.Fail(slog.LevelError, "store", "storage", "incident: %s could not be stored and is sent all the same; check the storage: %s", d.id, utils.SafeErrorText(err))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	d.stored, d.placed = err == nil, false
	if d.stored {
		d.isThereLocked(true)
		return
	}
	if d.saved != nil {
		d.unsettledAt = time.Now()
	}
	if !errors.Is(err, errStoreBusy) {
		d.waits, d.pageIn = false, 0
	}
}

// keep holds on to the content when there is memory for it. An alert that is
// not in storage can't do without, so records of alerts that were sent make
// room for it.
func (d *alertDelivery) keep() error {
	if d.tryKeep() {
		return nil
	}
	// Another new alert may take the room that this one made.
	for range 100 {
		if !d.sender.shrinkSent(d.cost) {
			break
		}
		if d.tryKeep() {
			return nil
		}
	}
	deliveryWarnings.Fail(slog.LevelWarn, "content memory", "full", "incident: the texts of the alerts that wait to be sent use all the memory they may have (%d MB), so the next ones are refused and their senders have to send them again; check that your channels answer, and what sends so many or such large alerts", keptMemory>>20)
	return errNoMemory
}

func (d *alertDelivery) tryKeep() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.incident == nil || d.freeKept != nil {
		return true
	}
	if free, ok := d.sender.kept.tryTake(d.cost); ok {
		d.freeKept = free
		return true
	}
	if d.stored {
		d.dropContentLocked()
	}
	return d.stored
}

// isThereLocked notes that the storage has the alert; anew when it did not have
// it before.
func (d *alertDelivery) isThereLocked(anew bool) {
	d.thereAt = time.Now()
	if anew || d.thereSince.IsZero() {
		d.thereSince = d.thereAt
	}
}

// shrink gives up the content of an alert that was sent and only waits to be
// stored. It keeps the result: the storage may get the alert from a call that
// had no answer, and it must not be sent again from there. It returns the
// memory that is free then.
func (d *alertDelivery) shrink() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if !d.onlyRecordLocked() || d.freeKept == nil {
		return 0
	}
	d.dropContentLocked()
	return d.cost
}

// giveUp ends an alert that was sent and can't be stored.
func (d *alertDelivery) giveUp() {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.onlyRecordLocked() {
		d.logFailureLocked()
		d.endLocked()
	}
}

// hasFailed reports whether something failed, which only this process knows as
// long as the alert is not stored.
func (d *alertDelivery) hasFailed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.page.err != nil || slices.ContainsFunc(d.states, func(state sendState) bool { return state.err != nil })
}

// waitsForPlace lets the sender go when the storage has an alert whose queues
// are all full.
func (d *alertDelivery) waitsForPlace() {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	d.dropIdleLocked()
	if d.stored {
		d.answerLocked()
	}
}

func (d *alertDelivery) isOnlyRecord() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.onlyRecordLocked()
}

func (d *alertDelivery) onlyRecordLocked() bool {
	return !d.closed && !d.stored && d.channelsDoneLocked() && d.pageDoneLocked()
}

// refuse ends an alert that its sender has to send again.
func (d *alertDelivery) refuse(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	d.refuseLocked(err)
}

// refuseLocked stops what was not started. The storage may have the alert
// although a save failed, and nobody must send it from there.
func (d *alertDelivery) refuseLocked(err error) {
	d.refused = err
	if pending, ok := d.saved.(storage.PendingDeliveryStore); ok && d.saveTried {
		d.sender.withdraw(pending, d.key)
	}
	if !d.closed {
		d.endLocked()
	}
}

// takenLocked ends an alert that another process has. That has to learn what this
// one did, unless the storage has it already.
func (d *alertDelivery) takenLocked() {
	if d.closed {
		return
	}
	logging.Debugf("incident: another process goes on with %s", d.id)
	if !d.unsettledAt.IsZero() || d.newResult {
		d.sender.tellLater(d.toldTo(), d.factLocked())
	}
	d.taken = true
	d.endLocked()
}

// factLocked is what this process did for the alert.
func (d *alertDelivery) factLocked() storage.DeliveryFact {
	fact := storage.DeliveryFact{ID: d.key, Sent: []string{}, Paged: d.onCall && !d.acked && d.page.done && d.page.err == nil}
	for i, state := range d.states {
		if state.done && state.err == nil {
			fact.Sent = append(fact.Sent, d.channels[i])
		}
	}
	return fact
}

// untold is what the storage does not have of it yet.
func (d *alertDelivery) untold() storage.DeliveryFact {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || !d.stored && !d.saveTried || d.unsettledAt.IsZero() && !d.newResult {
		return storage.DeliveryFact{}
	}
	return d.factLocked()
}

// toldTo is the storage that has the alert, or may have it; nil without one that
// keeps what is left to do.
func (d *alertDelivery) toldTo() storage.PendingDeliveryStore {
	pending, _ := d.saved.(storage.PendingDeliveryStore)
	return pending
}

// learn takes over what another process did for the alert.
func (d *alertDelivery) learn(news storage.DeliveryFact) {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.closed {
		return
	}
	for _, channel := range news.Sent {
		i := slices.Index(d.channels, channel)
		if i < 0 {
			i = len(d.channels)
			d.addChannel(channel, nil)
			if d.incident != nil {
				d.providers = append(d.providers, nil) // nothing is sent there any more
			}
		}
		if errors.Is(d.states[i].err, errUnreadable) || errors.Is(d.missed, errUnreadable) {
			d.missed = errMaybeUnread // that error stood for all channels
		}
		d.states[i].finish(nil)
	}
	if news.Paged {
		d.onCall, d.acked = true, false
		d.page.finish(nil)
	}
}

func (d *alertDelivery) endLocked() {
	d.closed = true
	d.dropContentLocked()
	d.weighAgainLocked()
	if d.pageTimer != nil {
		d.pageTimer.Stop()
	}
	d.answerLocked()
	d.sender.ended(d)
}

func (d *alertDelivery) answerLocked() {
	if !d.answered {
		d.answered = true
		close(d.finished)
	}
}

func (d *alertDelivery) dropContentLocked() {
	d.incident, d.providers, d.record = nil, nil, withoutContent(d.record)
	if d.freeKept != nil {
		d.freeKept()
		d.freeKept = nil
	}
	for i := range d.loaded {
		d.releaseLocked(i)
	}
	if d.stored && d.pending != nil && !d.closed && !d.onlyRouting {
		// From now on it is like one that another process left.
		d.params, d.onlyRouting = &d.routing, true
		d.weighAgainLocked()
	}
}

// paramsNow are the parameters of the alert.
func (d *alertDelivery) paramsNow() *map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.params
}

// maxSmallTitle bounds the texts of a record without its content.
const maxSmallTitle = 300

// withoutContent is what is kept of a stored incident, in case the storage
// loses it.
func withoutContent(rec *storage.IncidentRecord) *storage.IncidentRecord {
	if rec == nil || rec.Content == nil {
		return rec
	}
	small := *rec
	small.Content = nil
	small.Title = strings.Clone(utils.FirstBytes(small.Title, maxSmallTitle))
	small.Service = strings.Clone(utils.FirstBytes(small.ServiceLabel(), maxSmallTitle))
	small.Source, small.Severity, small.Verdict = strings.Clone(utils.FirstBytes(small.Source, maxSmallTitle)), "", ""
	return &small
}

func (d *alertDelivery) releaseLocked(i int) {
	if release := d.loaded[i].release; release != nil {
		release()
	}
	delete(d.loaded, i)
}

func (d *alertDelivery) channelTask(i int, memory *memoryGate) *sendTask {
	d.mu.Lock()
	defer d.mu.Unlock()
	task := &sendTask{
		source: d.queueName(), targets: d.targets[i], since: d.accepted,
		run:     func() time.Duration { return d.send(i) },
		after:   func() { d.channelDone(i) },
		gaveWay: func() { d.gaveWay(i) },
	}
	if d.incident == nil {
		task.load = func() bool { return d.load(i, memory) }
	}
	return task
}

// load gets the alert back from storage and builds its channel again. The
// memory it takes is given back also when that panics.
func (d *alertDelivery) load(i int, memory *memoryGate) bool {
	if d.isDone(i) {
		return false
	}
	release := memory.take(d.cost)
	handed := false
	defer func() {
		if !handed {
			release()
		}
	}()
	loaded := loadedSend{release: release}
	err := safego.Call("incident: reading an alert", func() (err error) {
		loaded.incident, loaded.provider, err = d.read(d.channelAt(i))
		return err
	})
	if errors.Is(err, errSettingsUnread) {
		d.park(i)
		return false
	}
	if isUnreadable(err) {
		// The alert is safe in the storage. It is sent once that answers.
		deliveryWarnings.Fail(slog.LevelError, "read", "storage", "incident: %s could not be read from the storage, so it is sent later; check the storage: %s", d.id, utils.SafeErrorText(err))
		safego.AfterFunc(d.sender.tendEvery, "incident: reading an alert again", func() { d.queueAgain(i) })
		return false
	}
	loaded.err = err
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.closed {
		return false
	}
	if d.loaded == nil {
		d.loaded = map[int]loadedSend{}
	}
	d.loaded[i], handed = loaded, true
	return true
}

// storeReadError is a storage that did not answer, not an alert that is wrong.
type storeReadError struct{ error }

func isUnreadable(err error) bool {
	var unread storeReadError
	return errors.As(err, &unread)
}

func (d *alertDelivery) read(channel string) (*m.Incident, core.AlertProvider, error) {
	rec, err := storedIn(&d.sender.storage, workCalls, storeLimit.get(), func(context.Context) (*storage.IncidentRecord, error) { return storage.DeliveryIncident(d.saved, d.id) })
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil, errAlertGone
	}
	if err != nil {
		return nil, nil, storeReadError{err}
	}
	if rec.EffectiveOrigin() == storage.OriginAIDetect && rec.DetectionEpisodeID != "" {
		// Versus made this one itself. A sender can write only the mark.
		utils.RestoreInternalAlert(rec.Content)
	}
	known := config.AlertSettingsKnown() // before the channels are built from them
	_, providers, _ := d.sender.buildChannels(d.paramsNow())
	for _, provider := range providers {
		if provider.Name() == channel {
			incident := &m.Incident{ID: d.id, TeamID: rec.TeamID, Content: &rec.Content, Resolved: d.resolved}
			withDeliveryID(incident, d.deliveryID)
			return incident, provider, nil
		}
	}
	if !known {
		return nil, nil, errSettingsUnread
	}
	return nil, nil, errChannelOff
}

// withDeliveryID carries the ID of a detection notification to every channel:
// in the template data, and as a header where the channel is a webhook. It is
// the same on every attempt and is not stored on the incident.
func withDeliveryID(incident *m.Incident, deliveryID string) {
	if deliveryID == "" || incident.Content == nil {
		return
	}
	content := make(map[string]interface{}, len(*incident.Content)+1)
	for key, value := range *incident.Content {
		content[key] = value
	}
	content["DeliveryID"] = deliveryID
	incident.Content, incident.DeliveryID = &content, deliveryID
}

func (d *alertDelivery) isDone(i int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closed || d.states[i].done
}

// begin notes that the service gets the alert now.
func (d *alertDelivery) begin(i int) (loadedSend, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.closed || d.states[i].done || d.isKnownLocked() && d.sender.startsNoMore() {
		return loadedSend{}, false
	}
	d.states[i].running = true
	d.states[i].tries++
	if send, ok := d.loaded[i]; ok {
		return send, true
	}
	return loadedSend{incident: d.incident, provider: d.providers[i]}, true
}

// laneOf is where channel i waits for its turn. An alert that was being sent
// when a process ended may do that again, so such alerts go one at a time and
// not next to each other.
func (d *alertDelivery) laneOf(i int) *sendLane {
	if d.crashes > 0 {
		return d.sender.lane(loneLane)
	}
	return d.sender.lane(d.channelAt(i))
}

// setCost notes the memory the alert takes. The large alerts of a source wait in
// a row of their own, which takes turns with that of its others.
func (d *alertDelivery) setCost(cost int64) { d.cost, d.large = cost, cost > largeCost }

// queueName is the row of the lanes the alert waits in.
func (d *alertDelivery) queueName() string {
	if d.large {
		return d.share + " large"
	}
	return d.share
}

// markSend counts the send that starts now, in case it ends the process. It
// reports false when the alert is not to be sent here any more. Without an
// answer of the storage it is sent all the same.
func (d *alertDelivery) markSend(i int) bool {
	if d.suspect && !d.isMarked() {
		_ = d.recordResult()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.closed || d.states[i].done { // another process may have sent it
		return false
	}
	if d.isKnownLocked() && d.sender.startsNoMore() {
		// Versus stops, and the time for this send went into that write.
		d.states[i].running = false
		d.states[i].tries--
		return false
	}
	return true
}

// ends is how often a process may have ended while it was sending the alert.
func (d *alertDelivery) ends() int {
	if d.unclearEnd && d.crashes > 0 {
		return d.crashes + 1
	}
	return d.crashes
}

func (d *alertDelivery) isMarked() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.marked
}

func (d *alertDelivery) crashesLocked() int {
	if d.suspect && slices.ContainsFunc(d.states, func(state sendState) bool { return state.running }) {
		return d.crashes + 1
	}
	return d.crashes
}

// maxHereAsks is how often the storage is asked who has an alert before it is
// sent without an answer.
const maxHereAsks = 3

// isStillHere reports whether this process may send the alert. When it could not
// say for longer than holdFor that it has it, another process may have it since
// then, so it asks first. While the storage does not work, nothing waits for it.
func (d *alertDelivery) isStillHere() bool {
	for range maxHereAsks {
		pending := d.toAskFor()
		if pending == nil || d.sender.storage.isDown() {
			break
		}
		if d.sender.ask(pending, d) == nil && d.lookFor() {
			break
		}
	}
	return !d.isClosed()
}

// toAskFor returns the storage to ask who has the alert, nil when that is known.
func (d *alertDelivery) toAskFor() storage.PendingDeliveryStore {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || !d.stored || d.unsureSince.IsZero() && time.Since(d.thereAt) < holdFor {
		return nil
	}
	return d.pending
}

func (d *alertDelivery) send(i int) (pause time.Duration) {
	alone := d.crashes > 0
	d.sender.turn.enter(alone)
	defer d.sender.turn.leave(alone)
	if !d.isStillHere() {
		return 0
	}
	send, ok := d.begin(i)
	if !ok || !d.markSend(i) {
		return 0
	}
	defer func() {
		if pause > 0 && d.suspect {
			_ = d.recordResult() // nothing is being sent meanwhile
		}
	}()
	err, note := send.err, ""
	if err == nil {
		err = safego.Call("incident: sending an alert", func() error {
			alert, name := core.NewAlert(send.provider), send.provider.Name()
			sendAll := alert.SendAllAlerts
			if d.crashes > 0 {
				sendAll = alert.SendShortAlerts
			}
			result := sendAll(send.incident)
			note = result.Notes[name]
			return result.Failed[name]
		})
	}
	return d.sent(i, note, err)
}

// sent notes how a send went. It returns the pause when the channel asked for
// one; then the alert is sent again.
func (d *alertDelivery) sent(i int, note string, err error) time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	d.releaseLocked(i)
	if d.taken && err == nil {
		d.sender.tellLater(d.toldTo(), storage.DeliveryFact{ID: d.key, Sent: []string{d.channels[i]}})
	}
	if d.closed || d.states[i].done {
		return 0
	}
	if err == nil {
		d.states[i].note = note
	}
	return d.states[i].ended(err)
}

func (s *sendState) ended(err error) time.Duration {
	var limited *core.RateLimitError
	if !errors.As(err, &limited) {
		unclear := mayHaveArrived(err)
		if errors.Is(err, safego.ErrPanic) {
			err = errNotReadable
		}
		s.finish(err)
		s.unclear = unclear
		return 0
	}
	if s.tries >= maxTries {
		s.finish(fmt.Errorf("%w. Its last answer: %w", errStillLimited, limited))
		return 0
	}
	s.running = false
	pause := limited.After
	if pause <= 0 {
		pause = minPause << min(s.tries, 6)
	}
	return min(max(pause, minPause), maxPause)
}

// gaveWay is for a channel without a place in its queue.
func (d *alertDelivery) gaveWay(i int) {
	if !d.shelve(i) {
		d.channelDone(i)
	}
}

// shelve lets channel i wait outside of its queue. An alert that is not stored
// goes back to its sender while that waits, and else gets another try.
func (d *alertDelivery) shelve(i int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	state := &d.states[i]
	switch {
	case d.closed || state.done:
		return false
	case d.stored && d.pending != nil:
		state.shelved = true
		d.dropIdleLocked()
		return true
	case d.stored || d.saved == nil && d.answered || d.share == findingShare:
		state.finish(errLaneFull) // nobody can keep it for later
	case d.answered:
		safego.AfterFunc(d.sender.tendEvery, "incident: waiting for a place in a queue", func() { d.queueAgain(i) })
	default:
		d.refuseLocked(errNotAccepted)
	}
	return false
}

// channelDone runs after the send of channel i, when its place is free again.
func (d *alertDelivery) channelDone(i int) {
	if d.channelsAreDone() {
		d.channelsDone()
	} else if d.isDone(i) && d.pendingStore() != nil {
		d.recordSoon()
	}
}

func (d *alertDelivery) channelsAreDone() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.channelsDoneLocked()
}

// channelsDone starts on-call and puts the result of all channels onto the
// incident.
func (d *alertDelivery) channelsDone() {
	d.pageNow()
	d.dropContent()
	d.recordSoon()
}

// dropIdleLocked gives up the content of a stored alert that waits for a place
// everywhere. It is read again when it has one.
func (d *alertDelivery) dropIdleLocked() {
	if d.stored && d.pending != nil && d.canWaitLocked() {
		d.dropContentLocked()
	}
}

func (d *alertDelivery) dropContent() {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	// The memory of an alert that is not stored still holds its record.
	if d.stored {
		d.dropContentLocked()
	}
}

func (d *alertDelivery) channelsDoneLocked() bool {
	if !d.missingSince.IsZero() {
		return false
	}
	for _, state := range d.states {
		if !state.done {
			return false
		}
	}
	return true
}

func (d *alertDelivery) pageDoneLocked() bool { return !d.onCall || d.page.done }

// channelsLocked is the outcome of the channels.
func (d *alertDelivery) channelsLocked() storage.ChannelDelivery {
	var notified []string
	var errs []error
	var notes map[string]string
	for i, channel := range d.channels {
		switch state := d.states[i]; {
		case !state.done:
		case state.err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", channel, state.err))
		default:
			notified = append(notified, channel)
			if state.note != "" {
				if notes == nil {
					notes = map[string]string{}
				}
				notes[channel] = state.note
			}
		}
	}
	if !d.channelsDoneLocked() {
		pending := storage.ChannelDelivery{Enabled: slices.Clone(d.channels), Notified: notified, Status: "pending", Notes: notes}
		if !d.missingSince.IsZero() {
			pending.Error = errChannelsMissing.Error()
		}
		return pending
	}
	if d.missed != nil {
		errs = append(errs, d.missed)
	}
	result := channelDelivery(d.channels, notified, errors.Join(errs...))
	result.Notes = notes
	return result
}

// channelDelivery names the outcome of a fan-out. Enabled is every channel it
// tried and Notified the ones that succeeded; their difference is the failed
// set. "none" means there was no channel to try, which is not the same as a
// delivery.
func channelDelivery(enabled, notified []string, err error) storage.ChannelDelivery {
	result := storage.ChannelDelivery{Enabled: enabled, Notified: notified, Status: "sent"}
	switch {
	case err == nil && len(enabled) == 0:
		result.Status = "none"
	case err == nil:
	case len(notified) == 0:
		result.Status, result.Error = "failed", utils.SafeErrorText(err)
	default:
		result.Status, result.Error = "partial", utils.SafeErrorText(err)
	}
	return result
}

// resultLocked is what goes onto the incident. A webhook incident that is to be
// resolved is, after everything a normal incident does.
func (d *alertDelivery) resultLocked() storage.IncidentDelivery {
	channels := d.channelsLocked()
	result := storage.IncidentDelivery{Channels: &channels, OnCall: d.onCallLocked()}
	if d.autoResolve && d.channelsDoneLocked() && (d.pageDoneLocked() || d.waits) {
		if d.resolvedAt == nil {
			now := time.Now().UTC()
			d.resolvedAt = &now
		}
		result.ResolvedAt = d.resolvedAt
	}
	return result
}

// stepLocked is how far the delivery has come. Only one that waits for its page
// is free for other processes.
func (d *alertDelivery) stepLocked() storage.DeliveryStep {
	switch {
	case !d.channelsDoneLocked():
		return storage.StepSending
	case d.waits && !d.paging:
		return storage.StepWaiting
	}
	return storage.StepPaging
}

// leftLocked is what is still to be done; nil when nothing is.
func (d *alertDelivery) leftLocked() *storage.PendingDelivery {
	if d.channelsDoneLocked() && d.pageDoneLocked() {
		return nil
	}
	left := &storage.PendingDelivery{DeliveryRef: d.ref(), OrgID: d.orgID, Step: d.stepLocked(), Queued: d.queuedLocked(), Crashes: d.crashesLocked(), Version: d.version, State: storage.DeliveryState{
		Routing: d.routing, Share: d.share, DeliveryID: d.deliveryID, Resolved: d.resolved, AutoResolve: d.autoResolve, UnclearEnd: d.unclearEnd, Large: d.large}}
	for i, channel := range d.channels {
		state := storage.DeliveryChannel{Name: channel, Done: d.states[i].done, Note: d.states[i].note}
		state.FromFile = d.states[i].fromFile
		if d.states[i].err != nil {
			state.Error = d.states[i].err.Error()
		}
		left.State.Channels = append(left.State.Channels, state)
	}
	d.missingStateLocked(&left.State)
	if d.onCall && !d.acked && d.page.done && d.page.err != nil {
		left.State.PageError = d.page.err.Error()
	}
	if !d.pageDoneLocked() {
		in := d.pageIn - time.Since(d.pageFrom)
		left.PageIn = &in
	}
	return left
}

// outcomeToWrite is one state of the delivery, for the storage.
type outcomeToWrite struct {
	result storage.IncidentDelivery
	left   *storage.PendingDelivery
	// record is the whole incident with the result, for one that is not stored.
	record *storage.IncidentRecord
	// leave is set when the alert is left to whoever claims it next.
	leave bool
}

// The texts for a result or an alert that the database refuses.
const (
	refusedText   = "It failed, but the database did not take the reason. The log of Versus has the details"
	refusedNotice = "The database did not take the details of this alert. The log of Versus has the reason"
)

// plain is the same outcome with nothing in it that came from outside. A
// database that refuses a text would refuse it every time, and the alert would
// be sent again and again.
func (w outcomeToWrite) plain() outcomeToWrite {
	if w.result.Channels != nil && w.result.Channels.Error != "" {
		channels := *w.result.Channels
		channels.Error = refusedText
		w.result.Channels = &channels
	}
	if w.result.OnCall != nil && w.result.OnCall.Error != "" {
		onCall := *w.result.OnCall
		onCall.Error = refusedText
		w.result.OnCall = &onCall
	}
	if w.left != nil {
		left := *w.left
		left.State.Routing = maps.Clone(left.State.Routing)
		delete(left.State.Routing, "email_subject")
		left.State.Channels = slices.Clone(left.State.Channels)
		for i := range left.State.Channels {
			if left.State.Channels[i].Error != "" {
				left.State.Channels[i].Error = refusedText
			}
		}
		if left.State.PageError != "" {
			left.State.PageError = refusedText
		}
		w.left = &left
	}
	if w.record != nil {
		record := *w.record
		record.Title, record.Service, record.Severity, record.Verdict = "Alert without details", "", "", ""
		record.Content = map[string]interface{}{"title": record.Title, "Notice": refusedNotice}
		w.result.Apply(&record)
		w.record = &record
	}
	return w
}

func (d *alertDelivery) toWriteLocked() outcomeToWrite {
	d.version++
	w := outcomeToWrite{result: d.resultLocked(), left: d.leftLocked()}
	w.leave = w.left != nil && !d.leaves.IsZero() && d.mayLeaveLocked()
	if d.record != nil {
		record := *d.record
		if record.Content == nil {
			record.Content = map[string]interface{}{"title": record.Title, "service": record.Service, "Notice": "The details of this alert are missing, because the storage did not work when it came"}
		}
		w.result.Apply(&record)
		w.record = &record
	}
	return w
}

// recordResult writes the result onto the incident, with what is left to do. When
// nothing is, the delivery ends. A result that can't be stored is kept and
// tried again later.
func (d *alertDelivery) recordResult() error { return d.recordWithin(storeLimit.get()) }

// maxLearnt is how often a result is written again at once because the storage
// was told more. Other processes seldom do that twice.
const maxLearnt = 3

func (d *alertDelivery) recordWithin(limit time.Duration) error {
	d.recording <- struct{}{}
	defer func() { <-d.recording }()
	w, ok := d.toWrite()
	if !ok {
		return nil
	}
	err := d.write(limit, w, d.holdOf(w))
	var news storage.DeliveryDoneElsewhere
	for range maxLearnt {
		if !errors.As(err, &news) {
			break
		}
		d.learn(news.DeliveryFact)
		if w, ok = d.toWrite(); !ok {
			return nil
		}
		err = d.write(limit, w, d.holdOf(w))
	}
	if storage.RefusesRecord(err) {
		deliveryWarnings.Fail(slog.LevelWarn, "refused", "text", "incident: the database refused the result of %s, so it is stored without its texts; please report this: %s", d.id, utils.SafeErrorText(err))
		err = d.write(limit, w.plain(), d.holdOf(w))
	}
	if w.left == nil && storage.RefusesRecord(err) {
		// The incident can't be changed. Nobody must send it again for that.
		err = errors.Join(err, d.write(limit, outcomeToWrite{}, d.sender.hold()))
	}
	if errors.Is(err, storage.ErrDeliveryTaken) {
		d.lost()
		return nil
	}
	if !isStoreFailure(err) {
		err = nil
	}
	d.recorded(w, err)
	return err
}

// holdOf is who has the alert once w is written: this process, or whoever claims
// it next when w leaves it. Each write decides that anew.
func (d *alertDelivery) holdOf(w outcomeToWrite) storage.DeliveryHold {
	hold := d.sender.hold()
	if w.leave {
		hold.For = 0
	}
	return hold
}

func (d *alertDelivery) toWrite() (outcomeToWrite, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.closed {
		return outcomeToWrite{}, false
	}
	d.triedAt = time.Now()
	w := d.toWriteLocked()
	d.leaving, d.leaves, d.free, d.newResult = w.leave, time.Time{}, false, false
	if w.left == nil || w.left.Crashes <= d.crashes {
		d.marked = false // this write takes the count back
	}
	return w, true
}

// write stores one result. It returns ErrDeliveryTaken when the delivery is in
// the hands of another process, or was finished by one.
func (d *alertDelivery) write(limit time.Duration, w outcomeToWrite, hold storage.DeliveryHold) error {
	calls, pending := &d.sender.storage, d.pendingStore()
	switch {
	case d.saved == nil:
		return nil
	case !d.isStored():
		return d.store(limit, w, hold)
	case pending == nil:
		return calls.doIn(workCalls, limit, func(context.Context) error { return recordDelivery(d.saved, d.id, w.result) })
	}
	err := calls.doIn(workCalls, limit, func(ctx context.Context) error { return pending.RecordDelivery(ctx, d.ref(), w.result, w.left, hold) })
	if !errors.Is(err, storage.ErrDeliveryMissing) {
		return err
	}
	if err := d.missing(limit); err != nil {
		return err
	}
	return d.store(limit, w, hold)
}

// missing finds out why the storage has no such delivery. ErrDeliveryTaken means
// that it is done. After nil the storage lost it, and it is stored again.
func (d *alertDelivery) missing(limit time.Duration) error {
	rec, err := storedIn(&d.sender.storage, workCalls, limit, func(context.Context) (*storage.IncidentRecord, error) { return storage.DeliveryIncident(d.saved, d.id) })
	switch {
	case err != nil && !errors.Is(err, storage.ErrNotFound):
		return err
	case err == nil && d.isFinished(rec.NotifyStatus, rec.DetectionLastSeen):
		return storage.ErrDeliveryTaken
	}
	deliveryWarnings.Fail(slog.LevelError, "lost", "storage", "incident: the storage lost %s, so it is stored again; check whether the database went back to an earlier state, as after a failover", d.id)
	d.wasLost()
	return nil
}

// isLost reports whether the storage had the delivery and lost it.
func (d *alertDelivery) isLost() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.stored && d.pending != nil
}

// isMissing reports whether a renewal did not find the delivery.
func (d *alertDelivery) isMissing() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.closed && d.stored && d.pending != nil && d.thereAt.IsZero()
}

// lookFor finds out why a renewal did not find the delivery, and reports false
// when the storage does not answer. A result being written finds that out too.
func (d *alertDelivery) lookFor() bool {
	d.recording <- struct{}{}
	defer func() { <-d.recording }()
	if !d.isMissing() {
		return true
	}
	err := d.missing(storeLimit.get())
	if errors.Is(err, storage.ErrDeliveryTaken) {
		d.lost()
	}
	return err == nil || !isStoreFailure(err)
}

func (d *alertDelivery) wasLost() {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	d.stored = false
}

// isFinished reports whether the incident, whose delivery is gone, has its
// result, and not one of an earlier time.
func (d *alertDelivery) isFinished(status string, lastSeen *time.Time) bool {
	if d.seenAt != nil && (lastSeen == nil || lastSeen.Before(d.seenAt.Add(-time.Millisecond))) {
		return false
	}
	return status != "pending"
}

// store saves an alert that is not in the storage, with its result and what is
// left to do. An earlier attempt may have come through without an answer, and
// the storage may go back to an earlier state between two of the calls.
func (d *alertDelivery) store(limit time.Duration, w outcomeToWrite, hold storage.DeliveryHold) error {
	calls := &d.sender.storage
	if w.record == nil || w.left != nil && d.isUnstorable() {
		return nil
	}
	pending, resumable := d.saved.(storage.PendingDeliveryStore)
	hold.Again = true
	d.triesToSave()
	var left []*storage.PendingDelivery
	if w.left != nil {
		left = append(left, w.left)
	}
	err := storage.ErrUnsupported
	if resumable {
		err = calls.doIn(workCalls, limit, func(ctx context.Context) error {
			err := pending.AddIncidents(ctx, []*storage.IncidentRecord{w.record}, left, hold)
			if !errors.Is(err, storage.ErrIncidentExists) {
				return err
			}
			if err := pending.RecordDelivery(ctx, d.ref(), w.result, w.left, hold); !errors.Is(err, storage.ErrDeliveryMissing) {
				return err
			}
			if w.left != nil {
				if err := pending.AddIncidents(ctx, nil, left, hold); err != nil {
					return err
				}
			}
			if err := recordDelivery(d.saved, d.id, w.result); !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			// The storage had the incident a moment ago.
			return pending.AddIncidents(ctx, []*storage.IncidentRecord{w.record}, nil, hold)
		})
	}
	if errors.Is(err, storage.ErrUnsupported) {
		if w.left != nil {
			return nil // it is stored once, with its final result
		}
		err = calls.doIn(workCalls, limit, func(context.Context) error { return d.saved.SaveIncident(w.record) })
	}
	if err == nil {
		d.isStoredWith(pending)
	}
	return err
}

func (d *alertDelivery) isStoredWith(pending storage.PendingDeliveryStore) {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	d.isStoredLocked(pending)
}

func (d *alertDelivery) isStoredLocked(pending storage.PendingDeliveryStore) {
	d.stored = true
	d.isThereLocked(true)
	if pending != nil {
		d.pending = pending
	}
}

// triesToSave notes that the storage may get the alert from now on, also when it
// does not say so.
func (d *alertDelivery) triesToSave() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.saveTried = true
}

func (d *alertDelivery) pendingStore() storage.PendingDeliveryStore {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pending
}

func (d *alertDelivery) isUnstorable() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.unstorable
}

// ResolveIncident marks an incident as resolved and changes nothing else of it.
func ResolveIncident(saved storage.Provider, id string, at time.Time) error {
	return recordDelivery(saved, id, storage.IncidentDelivery{ResolvedAt: &at})
}

func recordDelivery(saved storage.Provider, id string, delivery storage.IncidentDelivery) error {
	if direct, ok := saved.(storage.IncidentDeliveryStore); ok {
		return direct.RecordIncidentDelivery(id, delivery)
	}
	rec, err := saved.GetIncident(id)
	if err != nil {
		return err
	}
	delivery.Apply(rec)
	if detections, ok := saved.(storage.DetectionIncidentStore); ok && rec.DetectionEpisodeID != "" {
		// The other save keeps the earlier result of the same detection.
		return detections.SaveDetectionIncident(rec)
	}
	return saved.SaveIncident(rec)
}

// recorded notes whether the result is stored, answers the sender, and ends
// the delivery with its last result.
func (d *alertDelivery) recorded(w outcomeToWrite, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	d.leaving = false
	if d.closed {
		return
	}
	last := w.left == nil
	if last || d.waits && w.left.Step != storage.StepSending || d.onlyMissesChannelsLocked() {
		d.answerLocked() // whoever looks at the incident now sees that result
	}
	if err != nil {
		if d.unsettledAt.IsZero() {
			d.unsettledAt = time.Now()
		}
		if w.leave && !errors.Is(err, errStoreBusy) { // the storage has not seen it then
			d.unsureSince = time.Now()
		}
		deliveryWarnings.Fail(slog.LevelError, "result", "storage", "incident: the result of sending %s could not be stored and is tried again; check the storage: %s", d.id, utils.SafeErrorText(err))
		refused := storage.RefusesRecord(err)
		switch {
		case !refused && (!last || time.Since(d.unsettledAt) < settleWithin):
			return
		case !last:
			d.unstorable = true // sending goes on, and the last result is tried once more
		default:
			log.Printf("incident: gave up storing the result of %s; its last state was %q", d.id, d.channelsLocked().Status)
		}
	}
	d.unsureSince = time.Time{}
	if !d.newResult {
		d.unsettledAt = time.Time{}
	}
	if d.stored {
		d.isThereLocked(false)
	}
	d.marked = !last && w.left.Crashes > d.crashes
	switch {
	case last:
		d.logFailureLocked()
		d.endLocked()
	case w.leave && d.stored && d.pending != nil:
		d.leaveLocked()
	}
}

func (s *alertSender) inWork() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active)
}

func (d *alertDelivery) logFailureLocked() {
	failed := d.channelsLocked().Error
	if d.page.err != nil {
		if failed != "" {
			failed += "; "
		}
		failed += "on-call: " + d.page.err.Error()
	}
	switch {
	case failed == "":
	case d.stored && d.onlyLacksRoomLocked():
		// A flood brings thousands of these.
		deliveryWarnings.Fail(slog.LevelWarn, "room", "full", "incident: %s was not delivered in full, and others may follow; the incident shows it: %s", d.id, failed)
	case d.stored:
		log.Printf("incident: %s was not delivered in full; the incident shows it: %s", d.id, failed)
	default:
		log.Printf("incident: %s is not stored and was not delivered: %s", d.id, failed)
	}
}

// onlyLacksRoomLocked reports whether every failure is a queue that was full.
func (d *alertDelivery) onlyLacksRoomLocked() bool {
	for _, state := range append(slices.Clone(d.states), d.page) {
		if state.err != nil && !errors.Is(state.err, errLaneFull) && !errors.Is(state.err, errPagesFull) {
			return false
		}
	}
	return true
}

func (d *alertDelivery) waitsForAck() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.onCall && d.waits && !d.page.done
}

func (d *alertDelivery) isClosed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closed
}

func (d *alertDelivery) isStored() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stored
}

// isBusy reports whether more is going on than a wait for an acknowledgement.
func (d *alertDelivery) isBusy() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	waits := d.channelsDoneLocked() && !d.pageDoneLocked() && d.stepLocked() == storage.StepWaiting
	return !d.closed && (!waits || !d.answered || !d.unsettledAt.IsZero())
}

// isWorking reports whether this process still does something for the alert
// that others would have to wait for.
func (d *alertDelivery) isWorking() bool {
	if !d.isBusy() {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.canWaitLocked()
}

// holdsUpStop reports whether a stop waits for the alert. Once nothing new is
// started, it waits only for what is under way and for what nobody else can do.
func (d *alertDelivery) holdsUpStop() bool {
	if !d.isWorking() {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.isKnownLocked() || !d.sender.startsNoMore() || !d.unsettledAt.IsZero() || d.page.running ||
		slices.ContainsFunc(d.states, func(state sendState) bool { return state.running })
}

// isKnownLocked reports whether the storage has the alert, so that another
// process can go on with it.
func (d *alertDelivery) isKnownLocked() bool { return d.pending != nil && d.stored }

func (d *alertDelivery) onlyMissesChannels() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.onlyMissesChannelsLocked()
}

// answerEarly lets the sender go although channels may be missing, when the
// storage has the alert.
func (d *alertDelivery) answerEarly() {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.stored {
		d.answerLocked()
	}
}

// toRenew returns the storage that has the delivery, or may have it from a save
// without an answer, when it is time to say again that this process works on it;
// nil otherwise.
func (d *alertDelivery) toRenew() storage.PendingDeliveryStore {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case d.closed || time.Since(d.thereAt) < d.sender.holdEvery:
		return nil
	case !d.stored && d.saveTried:
		pending, _ := d.saved.(storage.PendingDeliveryStore)
		return pending
	case d.stored:
		return d.pending
	}
	return nil
}

// isFree reports whether the storage said that others may page for the alert, and
// this process has nothing to add to that.
func (d *alertDelivery) isFree() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.free && d.unsettledAt.IsZero() && d.stepLocked() == storage.StepWaiting
}

func (d *alertDelivery) lastSeen() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.thereAt
}

// catchUp takes over what the storage knows better when this process gets an
// alert again that it had lost for a while: another one may have gone on with it.
func (d *alertDelivery) catchUp(left *storage.PendingDelivery) {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	d.version = max(d.version, left.Version)
	if d.closed || left.Unreadable {
		return
	}
	for _, channel := range left.State.Channels {
		i := slices.Index(d.channels, channel.Name)
		if !channel.Done || i >= 0 && (d.states[i].done || d.states[i].running) {
			continue
		}
		if i < 0 {
			i = len(d.channels)
			d.addChannel(channel.Name, nil)
			if d.incident != nil {
				d.providers = append(d.providers, nil) // nothing is sent there any more
			}
		}
		d.states[i] = channelState(channel)
	}
	if left.Step != storage.StepSending && !d.missingSince.IsZero() {
		d.missingSince = time.Time{}
		if left.State.Missed != "" {
			d.missed = errors.New(left.State.Missed)
		}
	}
}

// channelState is the state of a channel with a result, from the storage.
func channelState(channel storage.DeliveryChannel) sendState {
	state := sendState{done: true, note: channel.Note, fromFile: channel.FromFile}
	if channel.Error != "" {
		state.finish(errors.New(channel.Error))
		state.unclear = true // the text does not say it
	}
	return state
}

// isKnown reports whether the storage has the delivery, or should have.
func (d *alertDelivery) isKnown() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.closed && d.pending != nil && d.stored
}

// heldBy notes who has the delivery, by the storage. asked is when that was asked.
func (d *alertDelivery) heldBy(holder storage.DeliveryHolder, asked time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.closed || holder != storage.HeldByOwner && !d.thereAt.Before(asked) {
		return // it was stored since then
	}
	d.free = holder == storage.HeldUntilPage
	switch there := holder == storage.HeldByOwner || holder == storage.HeldUntilPage; {
	case holder == storage.HeldByNone:
		d.thereSince, d.thereAt = time.Time{}, time.Time{}
	case !d.stored:
		// The save had no answer and came through all the same. The result of now
		// is written over it.
		pending, _ := d.saved.(storage.PendingDeliveryStore)
		d.isStoredLocked(pending)
	case there:
		d.isThereLocked(false)
	}
	switch {
	case d.free && d.stepLocked() == storage.StepSending:
		// Another process had it meanwhile and has sent it.
		d.takenLocked()
	case holder == storage.HeldByOwner && d.unsettledAt.IsZero() && d.stepLocked() == storage.StepWaiting:
		// The storage went back to the time before, or that is just being written.
		d.unsettledAt = time.Now()
	case holder == storage.HeldByAnother:
		d.takenLocked()
	case holder == storage.HeldByNone && d.unsettledAt.IsZero():
		// Done, or lost by the storage. The next write finds out.
		d.unsettledAt = time.Now()
	}
}

// endStored ends an alert whose whole result was stored with it. It reports
// false when there is more to do.
func (d *alertDelivery) endStored() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.resumed || !d.stored || len(d.places) > 0 || d.leftLocked() != nil {
		return false
	}
	d.logFailureLocked()
	d.endLocked()
	return true
}

// lost ends an alert that another process has.
func (d *alertDelivery) lost() {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	d.takenLocked()
}

// queueAgain gives channel i another turn.
func (d *alertDelivery) queueAgain(i int) {
	if d.isDone(i) {
		return
	}
	lane := d.laneOf(i)
	if !lane.add(d.channelTask(i, lane.memory)) {
		d.gaveWay(i)
	}
}

// stop gives the alert up, because the process ends. What was not started is
// handed over; without a storage that knows of it, it is recorded as failed.
func (d *alertDelivery) stop(limit time.Duration) {
	d.recording <- struct{}{}
	defer func() { <-d.recording }()
	w, ok := d.stopped()
	if !ok {
		return
	}
	err := d.write(limit, w, storage.DeliveryHold{Owner: d.sender.owner})
	var news storage.DeliveryDoneElsewhere
	if errors.As(err, &news) {
		d.learn(news.DeliveryFact)
		if w, ok = d.stopped(); !ok {
			return
		}
		err = d.write(limit, w, storage.DeliveryHold{Owner: d.sender.owner})
	}
	if isStoreFailure(err) {
		deliveryWarnings.Fail(slog.LevelError, "handover", "storage", "incident: %s was not finished before Versus stopped, and the storage did not take the result; check the storage: %s", d.id, utils.SafeErrorText(err))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if w.left == nil {
		d.logFailureLocked()
	}
	d.endLocked()
}

// stopped returns what to write when the process ends. Without a storage that
// knows of the alert, everything that is left has failed. Otherwise it is handed
// over, also a send or page in progress: twice is better than not at all.
func (d *alertDelivery) stopped() (outcomeToWrite, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.closed {
		return outcomeToWrite{}, false
	}
	known := d.isKnownLocked()
	for i := range d.states {
		switch state := &d.states[i]; {
		case state.done:
		case known:
			state.running = false
		case state.running:
			state.finish(errMaybeSent)
		default:
			state.finish(errSendStopped)
		}
	}
	switch {
	case known || d.pageDoneLocked():
	case d.page.running:
		d.page.finish(errMaybePaged)
	default:
		d.page.finish(errPageStopped)
	}
	return d.toWriteLocked(), true
}
