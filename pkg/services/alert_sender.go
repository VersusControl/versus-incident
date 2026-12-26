package services

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
	"github.com/google/uuid"
)

const (
	// removing is the loop that removes refused alerts.
	removing = "incident: removing refused alerts"
	// onCallLane is the lane that pages on-call. No channel has this name.
	onCallLane = "on-call"
	// loneLane sends one alert at a time, to whichever channel: those that may
	// have ended a process.
	loneLane = "alone"
	// keptMemory bounds the alerts that are kept in memory until they are
	// sent. The stored ones beyond it are read back when their turn comes.
	keptMemory = 24 << 20
	// largeCost is the memory from which an alert is a large one: about 64 KB
	// of text. Large ones leave a quarter of keptMemory to the others.
	largeCost = 256 << 10

	// holdFor is how long an alert stays with the replica that works on it
	// after its last sign of life. It gives one when the last is holdEvery old.
	holdFor   = 60 * time.Second
	holdEvery = 10 * time.Second
	// resumeWithin is how old an alert may be to be sent, and how late a page
	// may go out, when Versus was not running. Older ones are recorded as
	// failed.
	resumeWithin = time.Hour
	// unseenBefore is added to it: a process may have been running for a while
	// without reaching the storage before it stopped, and nothing shows that.
	unseenBefore = 10 * time.Minute
	// settleTime is how long a process that has just started, and one that
	// could not reach the storage, leaves alone what others may be working on:
	// they had no way to say that they are alive or what they have sent.
	settleTime = 30 * time.Second
	// maxResumed bounds the due pages that are in work after they were taken
	// over, and also the other alerts. While more than maxBusy alerts are in
	// work, only fewResumed of those others are taken: they would find no room.
	maxResumed = 200
	fewResumed = 20
	// manyResumed is from how many alerts of a source on nothing but its due
	// pages are taken over while there is little room.
	manyResumed = 20
	// settlers is how many alerts are looked up at the same time.
	settlers = 8
	// maxWithdrawn bounds the alerts that are remembered to be removed, and
	// withdrawnAtOnce those that one call removes.
	maxWithdrawn    = 20000
	withdrawnAtOnce = 5000
	// removeEvery is how often that is done again.
	removeEvery = 5 * time.Second
	// heldAtOnce is how many alerts one call renews.
	heldAtOnce = 2000
	// maxSentRecords bounds the alerts that were sent and only wait to be
	// stored. They use about one and a half kilobytes each.
	maxSentRecords = 20000
)

var deliveryWarnings logging.Throttle

// alertSends sends the alerts of every request.
var alertSends = newAlertSender()

// alertSender owns the lanes and knows every alert that is not finished.
type alertSender struct {
	// owner names this process in the storage.
	owner   string
	started time.Time
	kept    *memoryGate
	storage storeCalls
	// asides are the calls an alert can do without. That they are slow says
	// nothing about the storage.
	asides storeCalls
	room   *storedRoom
	// waiting is the memory of the alerts without their content.
	waiting *waitingBytes
	// keptFor is how long the storage has to have an alert before this process
	// may forget it. A database that goes back to an earlier state, as at a
	// failover, loses what it got shortly before, and then only the process
	// knows of it.
	keptFor time.Duration
	// holdEvery is how often this process says that an alert is still with it.
	holdEvery time.Duration
	// tendEvery is how often this process looks after its alerts and looks for
	// those nobody works on; settleFor is settleTime.
	tendEvery, settleFor time.Duration
	// maxPageWaits is how many alerts are in memory until those that only wait
	// are left to the storage; see mayLeaveLocked. For maxBusy see maxResumed.
	maxPageWaits, maxBusy int
	// lanePlaces is how many alerts may wait in each lane.
	lanePlaces int
	stopping   chan struct{}  // closed when the process shuts down
	resuming   sync.WaitGroup // the loop that takes over alerts
	claims     atomic.Int32   // how many calls that take over alerts are under way
	// refused has a value when an alert was withdrawn just now.
	refused chan struct{}
	// turns bounds the results that are written at once. The rest is put off,
	// which wakes the loop that writes them.
	turns writeTurns
	// resultCame is set when a result was put off since the last look at them.
	resultCame atomic.Bool
	turn       *loneTurn
	// results are for the interceptor that wants them.
	results emitResults
	// counting has room for one count of what others hold, and counted is set
	// once there was one. See countFirst.
	counting chan struct{}
	counted  atomic.Bool
	putOff   chan struct{}
	// toTell has a value when the storage is to hear at once what was sent.
	toTell chan struct{}
	// page pages on-call, and channelsOf makes the channels of a config.
	page       func(ctx context.Context, incidentID string, cfg config.OnCallConfig) error
	channelsOf func(ctx context.Context, cfg *config.Config) []core.AlertProvider

	mu     sync.Mutex
	lanes  map[string]*sendLane
	active map[string]*alertDelivery // by key
	// questions are those that wait for their turn in asking.
	questions map[storage.PendingDeliveryStore]*heldQuestion
	asking    chan struct{}
	// admitted counts them.
	admitted uint64
	tending  map[string]bool
	// withdrawn are alerts the sender was told to send again. They must not
	// stay in the storage, where a save that was given up may still arrive.
	withdrawn map[string]withdrawal
	// untold is what was done for alerts that others have now, until the storage
	// knows.
	untold map[string]untold
	over   bool // no more sending: the shutdown is past its time for that
	// startsUntil is set at a stop: a send that starts later may not end in time.
	startsUntil atomic.Pointer[time.Time]
}

type withdrawal struct {
	from storage.PendingDeliveryStore
	at   time.Time
	// removedAt is when removing it worked last. It is done again, because a
	// save can arrive after that. heldAt is when it was renewed last.
	removedAt, heldAt time.Time
	// triedAt is when removing it was tried last, also without an answer. They
	// take turns by it, so while the storage is slow each still has one.
	triedAt time.Time
}

type untold struct {
	to   storage.PendingDeliveryStore
	fact storage.DeliveryFact
}

func newAlertSender() *alertSender {
	return &alertSender{
		owner: uuid.NewString(), started: time.Now(), kept: newKeptGate(), counting: make(chan struct{}, 1), room: newStoredRoom(), waiting: newWaitingBytes(),
		keptFor: time.Minute, holdEvery: holdEvery, tendEvery: 5 * time.Second, settleFor: settleTime, maxPageWaits: 5000, maxBusy: maxWaitingSends / 2, lanePlaces: maxWaitingSends, stopping: make(chan struct{}), refused: make(chan struct{}, 1), putOff: make(chan struct{}, 1), toTell: make(chan struct{}, 1), turn: newLoneTurn(),
		page: pageOnCall, channelsOf: channelsOf,
		lanes: map[string]*sendLane{}, active: map[string]*alertDelivery{}, tending: map[string]bool{}, withdrawn: map[string]withdrawal{}, untold: map[string]untold{},
		questions: map[storage.PendingDeliveryStore]*heldQuestion{}, asking: make(chan struct{}, 1),
	}
}

func pageOnCall(ctx context.Context, incidentID string, cfg config.OnCallConfig) error {
	return core.GetOnCallWorkflow().Page(ctx, incidentID, cfg)
}

func (s *alertSender) hold() storage.DeliveryHold {
	return storage.DeliveryHold{Owner: s.owner, For: holdFor, Running: time.Since(s.started)}
}

func (s *alertSender) lane(name string) *sendLane {
	s.mu.Lock()
	defer s.mu.Unlock()
	lane := s.lanes[name]
	if lane == nil {
		lane = newSendLane()
		lane.places = s.lanePlaces
		lane.fresh = name == onCallLane || name == loneLane // somebody may acknowledge meanwhile
		if name == loneLane {
			lane.sends = 1
		}
		if s.over {
			lane.close()
		}
		s.lanes[name] = lane
	}
	return lane
}

// admit counts an alert that has been through the storage. It reports false
// for one that came after the shutdown stopped sending.
func (s *alertSender) admit(d *alertDelivery) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	d.sender = s
	if s.over {
		return false
	}
	s.admitted++
	d.number = s.admitted
	s.active[d.key] = d
	s.tendLocked()
	return true
}

// weighAgain notes the memory of an alert that did not come with a request.
func (d *alertDelivery) weighAgain() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.weighAgainLocked()
}

// tendLocked starts the loops that look after the alerts. Each has its own, so
// no slow one keeps another waiting: neither keeping the alerts with this
// replica nor removing those that were refused can wait for a slow storage to
// take the results.
func (s *alertSender) tendLocked() {
	if s.over {
		return
	}
	for what, work := range map[string]func(){
		"incident: keeping alerts":  func() { s.holdAll() },
		settling:                    s.settle,
		telling:                     func() { _ = s.tellAll(storeLimit.get()) },
		"incident: leaving alerts":  s.leaveMany,
		"incident: finding alerts":  s.findMissing,
		removing:                    func() { _ = s.removeWithdrawn(time.Now().Add(holdFor)) },
		"incident: adding channels": s.addMissing,
	} {
		if !s.tending[what] {
			s.tending[what] = true
			safego.Go(what, func() { s.tend(what, work) })
		}
	}
}

// withdraw makes sure that an alert that was refused is not in the storage.
func (s *alertSender) withdraw(from storage.PendingDeliveryStore, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.withdrawn) >= maxWithdrawn {
		deliveryWarnings.Fail(slog.LevelWarn, "withdraw", "full", "incident: the storage does not answer and %d refused alerts may still be in it, so an alert may be sent twice, once from there and once when its sender tries again; check the storage", maxWithdrawn)
		return
	}
	s.withdrawn[key] = withdrawal{from: from, at: time.Now()}
	if s.over {
		// The loops have ended.
		safego.Go(removing, func() { _ = s.removeWithdrawn(time.Now().Add(storeLimit.get())) })
		return
	}
	s.tendLocked()
	signal(s.refused)
}

// signal wakes the loop that listens to now.
func signal(now chan struct{}) {
	select {
	case now <- struct{}{}:
	default:
	}
}

// shrinkSent gives up the content of the oldest alerts that were sent and could
// not be stored, until need bytes are free.
func (s *alertSender) shrinkSent(need int64) bool {
	active := s.activeList()
	freed := int64(0)
	for _, d := range active {
		if freed >= need {
			break
		}
		if cost := d.shrink(); cost > 0 {
			freed += cost
			deliveryWarnings.Fail(slog.LevelError, "forgotten", "memory", "incident: %s was sent, but its details will be missing from the history, because newer alerts need the memory while the storage does not work; check the storage", d.id)
		}
	}
	return freed >= need
}

// giveUpSent bounds the alerts that were sent and only wait to be stored. The
// oldest go first, those that failed last.
func (s *alertSender) giveUpSent() {
	var sent []*alertDelivery
	for _, d := range s.activeList() {
		if d.isOnlyRecord() {
			sent = append(sent, d)
		}
	}
	tooMany := len(sent) - maxSentRecords
	if tooMany <= 0 {
		return
	}
	slices.SortFunc(sent, func(a, b *alertDelivery) int {
		if af, bf := a.hasFailed(), b.hasFailed(); af != bf {
			return map[bool]int{false: -1, true: 1}[af]
		}
		return a.accepted.Compare(b.accepted)
	})
	for _, d := range sent[:tooMany] {
		d.giveUp()
	}
	deliveryWarnings.Fail(slog.LevelError, "given up", "memory", "incident: %d alerts were sent or have failed and will be missing from the history, because more than %d wait for a storage that does not work. If it got one of them all the same, that is sent twice; check the storage", tooMany, maxSentRecords)
}

// findMissing finds out why the storage does not have some alerts: they are done,
// or it lost them.
func (s *alertSender) findMissing() {
	var missing []*alertDelivery
	for _, d := range s.activeList() {
		if d.isMissing() {
			missing = append(missing, d)
		}
	}
	inParallel("incident: finding an alert", settlers, missing, (*alertDelivery).lookFor)
}

// leaveMany leaves to the storage what this process has no place for. The rest
// that only waits stays, unless there is a lot of it. What has to be written for
// that takes turns with the results.
func (s *alertSender) leaveMany() {
	tooMany, toHand := s.inWork()-s.maxPageWaits, false
	for _, d := range s.activeList() {
		switch d.howToLeave(tooMany > 0) {
		case stays:
			continue
		case isFree:
			d.lost()
		case toHandOver:
			toHand = true
		}
		tooMany--
	}
	if toHand {
		signal(s.putOff)
	}
}

func (s *alertSender) ended(d *alertDelivery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[d.key] == d {
		delete(s.active, d.key)
	}
}

func (s *alertSender) activeOf(key string) *alertDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[key]
}

func (s *alertSender) isWithdrawn(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, withdrawn := s.withdrawn[key]
	return withdrawn
}

// activeList are the alerts in work, in the order they came.
func (s *alertSender) activeList() []*alertDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	active := make([]*alertDelivery, 0, len(s.active))
	for _, d := range s.active {
		active = append(active, d)
	}
	slices.SortFunc(active, func(a, b *alertDelivery) int { return cmp.Compare(a.number, b.number) })
	return active
}

// start sends an alert to the channels it has a place in and pages on-call. It
// does not wait for the storage.
func (s *alertSender) start(d *alertDelivery) {
	if !s.admit(d) {
		s.giveBackPlaces(d)
		if !d.isStored() && d.share != findingShare {
			d.refuse(errNotAccepted)
			return
		}
		safego.Go("incident: an alert that came too late", func() { d.stop(storeLimit.get()) })
		return
	}
	d.weighAgain()
	if err := d.keep(); err != nil {
		s.giveBackPlaces(d)
		d.refuse(err)
		return
	}
	if d.endStored() {
		return
	}
	places := d.places
	d.places = nil
	d.startPageTimer()
	for _, i := range places {
		lane := d.laneOf(i)
		lane.queue(d.channelTask(i, lane.memory))
	}
	switch {
	case len(places) > 0:
	case d.isShelved():
		d.waitsForPlace()
	case d.missesChannels():
		d.answerEarly()
	case errors.Is(d.missed, errUnreadable):
		safego.Go("incident: an alert that can't be read", func() {
			d.failChannels()
			d.channelsDone()
		})
	default:
		// The result of the channels was stored with the alert.
		safego.Go("incident: an alert without a channel", d.channelsDone)
	}
}

func (s *alertSender) giveBackPlaces(d *alertDelivery) {
	for _, i := range d.places {
		d.laneOf(i).cancel(d.queueName())
	}
	d.places = nil
}

// tend does work again and again while there are alerts.
func (s *alertSender) tend(what string, work func()) {
	tick := time.NewTicker(s.tendEvery)
	defer tick.Stop()
	now := map[string]chan struct{}{removing: s.refused, settling: s.putOff, telling: s.toTell}[what]
	for {
		select {
		case <-tick.C:
		case <-now:
		}
		if s.tended(what) {
			return
		}
		safego.Do(what, work)
	}
}

func (s *alertSender) tended(what string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over || len(s.active)+len(s.withdrawn)+len(s.untold) == 0 {
		s.tending[what] = false
		return true
	}
	return false
}

// holdAll keeps the alerts of this replica with it, and learns which of them
// another one has and which the storage lost. That is all the storage has or may
// still get from it: also what it saved without an answer, and what it withdraws.
// After an outage these calls also say which were paged meanwhile, before others
// may take them over. It reports false when the storage gave no answer; the next
// call goes on with those that were not renewed for the longest time.
func (s *alertSender) holdAll() bool {
	inWork := map[storage.PendingDeliveryStore][]*alertDelivery{}
	for _, d := range s.activeList() {
		if pending := d.toRenew(); pending != nil {
			inWork[pending] = append(inWork[pending], d)
		}
	}
	for pending, all := range inWork {
		slices.SortStableFunc(all, func(a, b *alertDelivery) int { return a.lastSeen().Compare(b.lastSeen()) })
		for some := range slices.Chunk(all, heldAtOnce) {
			if err := s.renew(pending, some); err != nil {
				return false
			}
		}
	}
	// Last, because they matter least. Their pages count as started, so nobody
	// else takes those either.
	for pending, all := range s.withdrawnByStore(func(w withdrawal) bool { return time.Since(w.heldAt) >= s.holdEvery }) {
		for ids := range slices.Chunk(all, heldAtOnce) {
			hold := s.hold()
			hold.Refused = true
			holders, err := s.holdSome(pending, hold, ids, ids)
			if err != nil {
				return false
			}
			s.withdrawnAre(ids, func(_ string, w *withdrawal) { w.heldAt = time.Now() })
			for _, id := range ids {
				if holders[id] == storage.HeldByAnother {
					s.forgetWithdrawn(id)
				}
			}
		}
	}
	return true
}

// renew says that this process works on these alerts, and learns who has them.
func (s *alertSender) renew(pending storage.PendingDeliveryStore, some []*alertDelivery) error {
	var ids, paged []string
	var facts []storage.DeliveryFact
	for _, d := range some {
		ids = append(ids, d.key)
		if fact := d.untold(); len(fact.Sent) > 0 || fact.Paged {
			facts = append(facts, fact)
		}
		if d.isPagedHere() {
			paged = append(paged, d.key)
		}
	}
	asked := time.Now()
	hold := s.hold()
	hold.Facts = facts
	holders, err := s.holdSome(pending, hold, ids, paged)
	if err != nil {
		return err
	}
	for _, d := range some {
		d.heldBy(holders[d.key], asked)
	}
	return nil
}

// heldQuestion is one call that asks for several alerts.
type heldQuestion struct {
	alerts []*alertDelivery
	done   chan struct{}
	err    error
}

// tellLater keeps what was done for an alert that another process has now, until
// the storage was told.
func (s *alertSender) tellLater(to storage.PendingDeliveryStore, fact storage.DeliveryFact) {
	if to == nil || len(fact.Sent) == 0 && !fact.Paged {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	known, ok := s.untold[fact.ID]
	if !ok && len(s.untold) >= maxSentRecords {
		deliveryWarnings.Fail(slog.LevelWarn, "untold", "full", "incident: the storage does not take what was sent for more than %d alerts that other processes have now, so some may be sent twice; check the storage", maxSentRecords)
		return
	}
	for _, channel := range known.fact.Sent {
		if !slices.Contains(fact.Sent, channel) {
			fact.Sent = append(fact.Sent, channel)
		}
	}
	fact.Paged = fact.Paged || known.fact.Paged
	s.untold[fact.ID] = untold{to, fact}
	s.tendLocked()
	signal(s.toTell)
}

// tellAll tells the storage what was sent and not written, many alerts in one
// call. The results follow one by one, which takes longer after an outage, and
// until then other processes would send those alerts again.
func (s *alertSender) tellAll(limit time.Duration) error {
	facts := map[storage.PendingDeliveryStore][]storage.DeliveryFact{}
	add := func(to storage.PendingDeliveryStore, fact storage.DeliveryFact) {
		if to != nil && (len(fact.Sent) > 0 || fact.Paged) {
			facts[to] = append(facts[to], fact)
		}
	}
	for _, d := range s.activeList() {
		if to := d.toldTo(); to != nil {
			add(to, d.untold())
		}
	}
	of := s.untoldNow()
	for _, u := range of {
		add(u.to, u.fact)
	}
	for to, all := range facts {
		for some := range slices.Chunk(all, heldAtOnce) {
			if err := s.storage.do(limit, func(ctx context.Context) error {
				hold := s.hold()
				hold.Facts = some
				_, err := to.HoldDeliveries(ctx, hold, nil, nil)
				return err
			}); err != nil {
				return err
			}
			s.told(some, of)
		}
	}
	return nil
}

func (s *alertSender) untoldNow() map[string]untold {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.untold)
}

// told forgets those that did not get more since then.
func (s *alertSender) told(facts []storage.DeliveryFact, since map[string]untold) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, fact := range facts {
		if now, was := s.untold[fact.ID].fact, since[fact.ID].fact; len(now.Sent) == len(was.Sent) && now.Paged == was.Paged {
			delete(s.untold, fact.ID)
		}
	}
}

// ask is renew for one alert that is to be sent now. Those that come while
// another question runs are asked for together, so many sends take one
// connection.
func (s *alertSender) ask(pending storage.PendingDeliveryStore, d *alertDelivery) error {
	question := s.join(pending, d)
	<-question.done
	return question.err
}

func (s *alertSender) join(pending storage.PendingDeliveryStore, d *alertDelivery) *heldQuestion {
	s.mu.Lock()
	defer s.mu.Unlock()
	question := s.questions[pending]
	if question == nil || len(question.alerts) >= heldAtOnce {
		question = &heldQuestion{done: make(chan struct{}), err: errStoreSlow}
		s.questions[pending] = question
		safego.Go("incident: asking who has alerts", func() { s.askFor(pending, question) })
	}
	question.alerts = append(question.alerts, d)
	return question
}

func (s *alertSender) askFor(pending storage.PendingDeliveryStore, question *heldQuestion) {
	defer close(question.done)
	s.asking <- struct{}{}
	defer func() { <-s.asking }()
	question.err = s.renew(pending, s.closeQuestion(pending, question))
}

// closeQuestion returns the alerts of a question; later ones get another.
func (s *alertSender) closeQuestion(pending storage.PendingDeliveryStore, question *heldQuestion) []*alertDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.questions[pending] == question {
		delete(s.questions, pending)
	}
	return question.alerts
}

func (s *alertSender) holdSome(pending storage.PendingDeliveryStore, hold storage.DeliveryHold, ids, paged []string) (map[string]storage.DeliveryHolder, error) {
	holders, err := stored(&s.storage, storeLimit.get(), func(ctx context.Context) (map[string]storage.DeliveryHolder, error) {
		return pending.HoldDeliveries(ctx, hold, ids, paged)
	})
	if err != nil {
		deliveryWarnings.Fail(slog.LevelDebug, "hold", "storage", "incident: could not renew %d alerts in work: %s", len(ids), utils.SafeErrorText(err))
	}
	return holders, err
}

// inParallel calls work for each of them, count at a time, until one call
// returns false, and waits for those that run.
func inParallel[T any](what string, count int, all []T, work func(T) bool) {
	var working sync.WaitGroup
	var next atomic.Int64
	for range min(count, len(all)) {
		working.Add(1)
		safego.Go(what, func() {
			defer working.Done()
			for {
				i := int(next.Add(1)) - 1
				goOn := false
				if i < len(all) {
					safego.Do(what, func() { goOn = true; goOn = work(all[i]) })
				}
				if !goOn {
					return
				}
			}
		})
	}
	working.Wait()
}

// removeWithdrawn removes each alert until it worked after a time in which the
// last save of it must have ended: while the storage has trouble, a save that
// nobody waits for any more can still arrive. It stops at end.
func (s *alertSender) removeWithdrawn(end time.Time) error {
	now := time.Now()
	for from, all := range s.withdrawnByStore(func(w withdrawal) bool { return time.Since(w.removedAt) >= removeEvery }) {
		for ids := range slices.Chunk(all, withdrawnAtOnce) {
			limit := min(storeLimit.get(), time.Until(end))
			s.withdrawnAre(ids, func(_ string, w *withdrawal) { w.triedAt = time.Now() })
			if err := s.storage.do(limit, func(ctx context.Context) error { return from.WithdrawIncidents(ctx, s.owner, ids) }); isStoreFailure(err) {
				deliveryWarnings.Fail(slog.LevelWarn, "remove", "storage", "incident: %d alerts that were refused may still be in the storage and be sent from there, although their senders were told to send them again; removing them is tried again, so check the storage: %s", len(ids), utils.SafeErrorText(err))
				return err
			}
			deliveryWarnings.Clear("remove", "incident: removing refused alerts from the storage works again")
			if before := now.Add(-holdFor); s.storage.failedSince(before) {
				s.withdrawnAre(ids, func(_ string, w *withdrawal) { w.removedAt = time.Now() })
			} else {
				s.removed(ids, before)
			}
		}
	}
	return nil
}

// withdrawnByStore are the withdrawn alerts it is time for, those that had no turn
// for the longest time first.
func (s *alertSender) withdrawnByStore(isTime func(withdrawal) bool) map[storage.PendingDeliveryStore][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := map[storage.PendingDeliveryStore][]string{}
	for id, w := range s.withdrawn {
		if isTime(w) {
			ids[w.from] = append(ids[w.from], id)
		}
	}
	for _, some := range ids {
		slices.SortFunc(some, func(a, b string) int { return s.withdrawn[a].triedAt.Compare(s.withdrawn[b].triedAt) })
	}
	return ids
}

// removed forgets the withdrawn alerts from before; for the others it notes that
// removing them worked.
func (s *alertSender) removed(ids []string, before time.Time) {
	s.withdrawnAre(ids, func(_ string, w *withdrawal) { w.removedAt = time.Now() })
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if w := s.withdrawn[id]; w.at.Before(before) && !w.heldAt.IsZero() {
			delete(s.withdrawn, id)
		}
	}
}

// forgetWithdrawn is for an alert that another process had since it was refused.
// That may have sent it, and somebody may have acknowledged it, so it is an alert
// like any other now.
func (s *alertSender) forgetWithdrawn(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.withdrawn, id)
}

func (s *alertSender) withdrawnAre(ids []string, change func(id string, w *withdrawal)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if w, ok := s.withdrawn[id]; ok {
			change(id, &w)
			s.withdrawn[id] = w
		}
	}
}

// AnswerWaitingSenders ends the wait of the senders whose alerts are still
// being sent, now and from now on. Call it when the process starts to shut
// down, so their requests don't hold up the server.
func AnswerWaitingSenders() { alertSends.answer() }

func (s *alertSender) answer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.stopping:
	default:
		close(s.stopping)
	}
}

func (s *alertSender) isStopping() bool {
	select {
	case <-s.stopping:
		return true
	default:
		return false
	}
}

// DrainSends finishes the alerts that are still being sent when the process
// shuts down, after the server stopped taking requests. The end of grace is for
// handing over what is left: another replica, or the next start, sends that. A
// send that has started gets the time before it, so a stored alert is not
// started any more when its channel may need longer than that. It returns within
// grace.
func DrainSends(grace time.Duration) { alertSends.drain(grace) }

func (s *alertSender) drain(grace time.Duration) {
	end := time.Now().Add(grace)
	limit := time.NewTimer(grace)
	defer limit.Stop()
	s.answer()
	finished := make(chan struct{})
	safego.Go("shutdown: sending alerts", func() {
		defer close(finished)
		last := end.Add(-min(grace/3, storeLimit.get()))
		startsUntil := last.Add(-core.LongestSend(config.GetConfig().Alert.SendLimit()))
		s.startsUntil.Store(&startsUntil)
		s.finishSending(last)
		s.handOver(end)
	})
	select {
	case <-finished:
	case <-limit.C:
		log.Printf("incident: the storage did not answer while Versus was stopping, so some incidents may still show as being sent; the next start sends them")
	}
}

// finishSending returns when nothing is being sent any more, at the latest at
// end. An alert that is being taken over is waited for, or nobody would hand it
// over again.
func (s *alertSender) finishSending(end time.Time) {
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for time.Now().Before(end) {
		busy := s.claims.Load() > 0
		for _, d := range s.activeList() {
			d.pageNow()
			busy = busy || d.holdsUpStop()
		}
		if !busy {
			return
		}
		<-poll.C
	}
}

// startsNoMore reports whether Versus stops and there is no time left for a send
// that starts now.
func (s *alertSender) startsNoMore() bool {
	until := s.startsUntil.Load()
	return until != nil && !time.Now().Before(*until)
}

// handOver ends all sending and gives up what was not sent.
func (s *alertSender) handOver(end time.Time) {
	for _, lane := range s.finishLanes() {
		lane.close()
	}
	var left []*alertDelivery
	for _, d := range s.activeList() {
		if d.isFree() {
			d.lost() // it only waits for its page, and any process can take that
		} else {
			left = append(left, d)
		}
	}
	var others sync.WaitGroup
	others.Add(2)
	defer others.Wait()
	safego.Go(removing, func() {
		defer others.Done()
		_ = s.removeWithdrawn(end)
	})
	// This is one call. Writing each result may take longer than there is time.
	safego.Go("shutdown: telling what was sent", func() {
		defer others.Done()
		_ = s.tellAll(min(storeLimit.get(), time.Until(end)))
	})
	inParallel("shutdown: handing over an alert", 32, left, func(d *alertDelivery) bool {
		d.stop(min(storeLimit.get(), time.Until(end)))
		return time.Now().Before(end)
	})
}

func (s *alertSender) finishLanes() []*sendLane {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.over = true
	lanes := make([]*sendLane, 0, len(s.lanes))
	for _, lane := range s.lanes {
		lanes = append(lanes, lane)
	}
	return lanes
}

// ResumeSends sends the alerts and pages that another process left unfinished,
// until AnswerWaitingSenders. saved is the storage of the deployment. Call it
// once on-call is set up.
func ResumeSends(saved storage.Provider) {
	if pending, ok := saved.(storage.PendingDeliveryStore); ok {
		alertSends.resumeSends(saved, pending)
	}
}

func (s *alertSender) resumeSends(saved storage.Provider, pending storage.PendingDeliveryStore) {
	s.resuming.Add(1)
	safego.Go("incident: resuming alerts", func() {
		defer s.resuming.Done()
		tick := time.NewTicker(s.tendEvery)
		defer tick.Stop()
		for {
			safego.Do("incident: resuming alerts", func() { s.claimLeft(saved, pending) })
			select {
			case <-s.stopping:
				return
			case <-tick.C:
			}
		}
	})
}

func (s *alertSender) claimLeft(saved storage.Provider, pending storage.PendingDeliveryStore) {
	s.claims.Add(1) // first, so a stop sees it or is seen here
	defer s.claims.Add(-1)
	if s.isStopping() {
		return
	}
	if s.storage.settling(s.settleFor) {
		s.seeWhetherItAnswers(pending)
		return
	}
	claim := storage.DeliveryClaim{Hold: s.hold(), HandedOver: time.Since(s.started) < s.settleFor, GiveUpAfter: resumeWithin + unseenBefore}
	claim.Pages, claim.Sends, claim.NoSendsOf = s.roomToResume()
	claimed, err := stored(&s.storage, storeLimit.get(), func(ctx context.Context) ([]*storage.PendingDelivery, error) {
		return pending.ClaimDeliveries(ctx, claim)
	})
	if err != nil {
		if isStoreFailure(err) {
			deliveryWarnings.Fail(slog.LevelWarn, "resume", "storage", "incident: could not look for alerts that still have to be sent; check the storage: %s", utils.SafeErrorText(err))
		}
		return
	}
	deliveryWarnings.Clear("resume", "incident: looking for alerts that still have to be sent works again")
	for _, left := range claimed {
		if s.isWithdrawn(left.ID) {
			if left.Own {
				continue // its save arrived late, and it is removed soon
			}
			s.forgetWithdrawn(left.ID)
		}
		if d := s.activeOf(left.ID); d != nil && d.keeps() {
			d.catchUp(left)
			if left.Step == storage.StepPaging {
				d.startPage() // its time is over here as well
			}
			continue
		}
		if left.Queued {
			s.room.claimed(left.State.Share)
		}
		err := safego.Call("incident: resuming an alert", func() error { return s.resume(saved, pending, left) })
		if err != nil && s.activeOf(left.ID) == nil {
			s.failUnreadable(saved, pending, left)
		}
	}
	s.countOthers(saved)
}

// seeWhetherItAnswers makes a call that changes nothing. A process without
// alerts makes no other, and would not learn that an outage is over, or that
// there is a new one.
func (s *alertSender) seeWhetherItAnswers(pending storage.PendingDeliveryStore) {
	if err := s.storage.do(storeLimit.get(), func(ctx context.Context) error {
		_, err := pending.HoldDeliveries(ctx, s.hold(), nil, nil)
		return err
	}); err != nil {
		logging.Debugf("incident: the storage does not answer yet: %s", utils.SafeErrorText(err))
	}
}

// roomToResume is how many due pages and other alerts may be taken over now. A
// flood leaves less room for the others, but never none: the sources take turns,
// and when one has all the room, some are taken from those that have little in
// work. noSendsOf are the ones that have to wait then. Only pages that fill the
// queue of on-call stop the next.
func (s *alertSender) roomToResume() (pages, sends int, noSendsOf []string) {
	pages, sends = maxResumed, maxResumed
	busy, duePages, resumed := 0, 0, map[string]int{}
	for _, d := range s.activeList() {
		if !d.isWorking() {
			continue
		}
		busy++
		switch {
		case d.duePage && !d.isPaged():
			duePages++
		case d.resumed:
			sends--
			resumed[d.share]++
		}
	}
	if busy > s.maxBusy {
		sends = min(sends, fewResumed)
	}
	if duePages < s.lanePlaces {
		pages = max(pages-duePages, fewResumed)
	} else {
		pages = 0
	}
	if sends < fewResumed {
		sends = fewResumed
		for source, count := range resumed {
			if count >= manyResumed {
				noSendsOf = append(noSendsOf, source)
			}
		}
	}
	return pages, sends, noSendsOf
}

// failUnreadable ends an alert that can't be resumed as failed, so it is neither
// lost in silence nor tried forever. It goes the way of every other result, and
// keeps nothing else waiting.
func (s *alertSender) failUnreadable(saved storage.Provider, pending storage.PendingDeliveryStore, left *storage.PendingDelivery) {
	log.Printf("incident: what was left to do for %s could not be read, so it is marked as failed; please report this", left.IncidentID)
	d := s.resumed(saved, pending, left)
	d.missed = errUnreadable
	if left.PageIn != nil {
		d.onCall = true
		d.page.finish(errPageUnreadable)
	}
	s.start(d)
}

// failChannels takes from the incident which channels did not get an alert that
// can't be read. Without an answer the incident only says that it was not sent.
func (d *alertDelivery) failChannels() {
	rec, err := storedIn(&d.sender.storage, workCalls, storeLimit.get(), func(context.Context) (*storage.IncidentRecord, error) { return storage.DeliveryIncident(d.saved, d.id) })
	if err != nil || len(rec.ChannelsEnabled) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	d.missed = errMaybeUnread
	for i, name := range rec.ChannelsEnabled {
		d.addChannel(name, nil)
		if slices.Contains(rec.ChannelsNotified, name) {
			d.states[i].done = true
		} else {
			d.states[i].finish(errUnreadable)
			d.missed = nil // this says it
		}
	}
}

// resumed is a delivery that this process has taken over, without its channels
// and its page.
func (s *alertSender) resumed(saved storage.Provider, pending storage.PendingDeliveryStore, left *storage.PendingDelivery) *alertDelivery {
	now := time.Now()
	return &alertDelivery{
		sender: s, saved: saved, pending: pending, params: &left.State.Routing, routing: left.State.Routing, onlyRouting: true,
		id: left.IncidentID, key: left.ID, orgID: left.OrgID, deliveryID: left.State.DeliveryID, share: left.State.Share,
		resolved: left.State.Resolved, autoResolve: left.State.AutoResolve, accepted: s.started, pageFrom: now,
		version: left.Version, stored: true, thereSince: now, thereAt: now, resumed: true, cost: laneMemory / 8, large: left.State.Large, finished: make(chan struct{}), recording: make(chan struct{}, 1),
	}
}

var (
	errTooLate     = errors.New("Not sent, because Versus was not running for more than an hour. Check why it stopped")
	errPageTooLate = errors.New("Nobody was paged, because Versus was not running for more than an hour. Check why it stopped")
	errOnCallOff   = errors.New("Nobody was paged, because on-call was turned off in the meantime")
)

// resume goes on with an alert another process has left. Where it goes is
// decided again under the settings of now, for a channel when its turn comes.
func (s *alertSender) resume(saved storage.Provider, pending storage.PendingDeliveryStore, left *storage.PendingDelivery) error {
	if left.Unreadable {
		return errUnreadable
	}
	d := s.resumed(saved, pending, left)
	cfg, _ := config.ResolveForAlert(context.Background(), d.params)
	d.crashes, d.suspect = left.Crashes, left.Abandoned || left.Crashes > 0
	d.unclearEnd = left.State.UnclearEnd || left.Abandoned && left.Crashes == 0
	for _, channel := range left.State.Channels {
		i := len(d.channels)
		d.addChannel(channel.Name, channelTargets(&cfg.Alert, channel.Name))
		d.states[i].fromFile = channel.FromFile
		switch {
		case channel.Done:
			d.states[i] = channelState(channel)
		case d.ends() >= maxCrashes:
			d.states[i].finish(errEndsVersus)
		case left.Late:
			d.states[i].finish(errTooLate)
		case d.laneOf(i).reserve(d.queueName(), d.accepted):
			d.places = append(d.places, i)
		default:
			d.states[i].shelved = true
		}
	}
	if left.State.Missed != "" {
		d.missed = errors.New(left.State.Missed)
	}
	switch {
	case left.State.MissingSince == nil:
	case left.Late:
		d.missed = errChannelsMissed
	default:
		d.missingSince, d.onlyTo = *left.State.MissingSince, left.State.OnlyTo
	}
	if left.State.PageError != "" {
		d.onCall = true
		d.page.finish(errors.New(left.State.PageError))
	}
	if left.PageIn != nil {
		d.onCall, d.waits, d.pageIn = true, true, *left.PageIn
		if left.Step == storage.StepPaging {
			d.pageIn = min(d.pageIn, 0) // its turn had come already
		}
		d.duePage = d.pageIn <= 0
		d.onCallTargets = onCallTarget(&cfg.OnCall)
		switch {
		case left.Late && d.pageIn < -resumeWithin:
			d.page.finish(errPageTooLate)
		case !cfg.OnCall.Enable || !onCallReady(d.id):
			d.page.finish(errOnCallOff)
		}
	}
	if d.crashes > 0 {
		deliveryWarnings.Fail(slog.LevelWarn, "crash "+d.id, fmt.Sprint(d.ends()), "incident: Versus was stopped %d times while it was sending %s, so that is sent alone and as a short version, or given up after %d times; check why the process or its container ended, for example whether it ran out of memory", d.ends(), d.id, maxCrashes)
	}
	logging.Debugf("incident: going on with %s, which another process left with %d channels", d.id, len(d.places))
	s.start(d)
	return nil
}
