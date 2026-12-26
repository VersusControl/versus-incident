package services

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// deadlyChannel never ends a send of an alert whose title has its word: the
// process that sends one is gone before that. It notes every send.
type deadlyChannel struct {
	word string
	hold chan struct{}

	mu          sync.Mutex
	full, short []string
}

func (c *deadlyChannel) Name() string { return "lark" }

func (c *deadlyChannel) note(sent *[]string, i *m.Incident) {
	c.mu.Lock()
	defer c.mu.Unlock()
	*sent = append(*sent, titleOf(i))
}

// hangs is what ends the process.
func (c *deadlyChannel) hangs(i *m.Incident) {
	c.mu.Lock()
	deadly := strings.Contains(titleOf(i), c.word)
	c.mu.Unlock()
	if deadly {
		<-c.hold
	}
}

func titleOf(i *m.Incident) string {
	title, _ := (*i.Content)["title"].(string)
	return title
}

// processChannel is the channel as one process reaches it: nothing of that
// arrives any more once the process is gone.
type processChannel struct {
	*deadlyChannel
	process *mortalStore
}

func (c processChannel) SendAlert(i *m.Incident) error { return c.sendTo(&c.full, i) }

func (c processChannel) SendShortVersion(i *m.Incident) (string, error) {
	return "Sent short.", c.sendTo(&c.short, i)
}

func (c processChannel) sendTo(sent *[]string, i *m.Incident) error {
	if !c.arrives(sent, i) {
		return errSim
	}
	c.hangs(i)
	return nil
}

func (c processChannel) arrives(sent *[]string, i *m.Incident) bool {
	c.process.mu.RLock()
	defer c.process.mu.RUnlock()
	if !c.process.gone {
		c.note(sent, i)
	}
	return !c.process.gone
}

// sends is how often the alert was sent in full and as a short version.
func (c *deadlyChannel) sends(title string) (full, short int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, sent := range c.full {
		if sent == title {
			full++
		}
	}
	for _, sent := range c.short {
		if sent == title {
			short++
		}
	}
	return full, short
}

func (c *deadlyChannel) started(title string) int {
	full, short := c.sends(title)
	return full + short
}

// useDeadlyChannel is useChats with that channel for each process of the test.
func useDeadlyChannel(t *testing.T, word string) (*deadlyChannel, func()) {
	t.Helper()
	useChats(t, newFakeChat(t, false), nil)
	channel := &deadlyChannel{word: word, hold: make(chan struct{})}
	mem := Storage()
	connect := func() {
		process := newMortalStore(mem)
		SetStorage(process)
		alertSends.channelsOf = func(context.Context, *config.Config) []core.AlertProvider {
			return []core.AlertProvider{processChannel{channel, process}}
		}
	}
	connect()
	var gone []*alertSender
	t.Cleanup(func() {
		close(channel.hold)
		for _, sender := range append(gone, alertSends) {
			sender.answer()
			sender.resuming.Wait()
			for _, d := range sender.activeList() {
				d.lost()
			}
		}
	})
	// crash ends the process without a word to the storage, and starts the next.
	return channel, func() {
		dead := alertSends
		Storage().(*mortalStore).die()
		gone = append(gone, dead)
		dead.answer()
		dead.resuming.Wait()
		dead.mu.Lock()
		dead.over = true
		dead.mu.Unlock()
		var ids []string
		for _, d := range dead.activeList() {
			ids = append(ids, d.key)
			d.lost()
		}
		pending := mem.(storage.PendingDeliveryStore)
		if _, err := pending.HoldDeliveries(t.Context(), storage.DeliveryHold{Owner: dead.owner, For: time.Nanosecond}, ids, nil); err != nil {
			t.Fatal(err)
		}
		alertSends = newTestSender()
		alertSends.tendEvery, alertSends.settleFor, alertSends.page = time.Millisecond, 0, dead.page
		connect()
		ResumeSends(Storage())
	}
}

// mortalStore is the storage as one process reaches it: nothing of that arrives
// any more once the process is gone.
type mortalStore struct {
	storage.Provider
	storage.PendingDeliveryStore
	mu   sync.RWMutex
	gone bool
}

func newMortalStore(saved storage.Provider) *mortalStore {
	return &mortalStore{Provider: saved, PendingDeliveryStore: saved.(storage.PendingDeliveryStore)}
}

func (s *mortalStore) die() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gone = true
}

func (s *mortalStore) RecordDelivery(ctx context.Context, ref storage.DeliveryRef, result storage.IncidentDelivery, left *storage.PendingDelivery, hold storage.DeliveryHold) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.gone {
		return errSim
	}
	return s.PendingDeliveryStore.RecordDelivery(ctx, ref, result, left, hold)
}

func (s *mortalStore) HoldDeliveries(ctx context.Context, hold storage.DeliveryHold, ids, paged []string) (map[string]storage.DeliveryHolder, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.gone {
		return nil, errSim
	}
	return s.PendingDeliveryStore.HoldDeliveries(ctx, hold, ids, paged)
}

func statusOf(t *testing.T, saved storage.Provider, title string) *storage.IncidentRecord {
	t.Helper()
	recs, err := storedIncidents(saved)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(recs, func(rec *storage.IncidentRecord) bool { return rec.Title == title })
	if i < 0 {
		t.Fatalf("%s is not stored", title)
	}
	return recs[i]
}

// An alert that ends each process that sends it is sent short after it ended two
// of them and given up after the fifth, and on-call is paged for it. The
// alerts beside it all go out.
func TestAlertThatEndsTheProcess_IsGivenUp(t *testing.T) {
	useWaitingOnCall(t, time.Millisecond)
	mem := useMemoryStore(t)
	channel, crash := useDeadlyChannel(t, "killer")
	config.GetConfig().OnCall.Enable = true
	var pages sync.Map
	var crashes atomic.Int32
	alertSends.page = func(_ context.Context, id string, _ config.OnCallConfig) error {
		if crashes.Load() < maxCrashes {
			<-channel.hold // no process gets to page before the last one
			return errSim
		}
		pages.Store(id, true)
		return nil
	}
	answerWithin = time.Millisecond
	outcomes := alertSends.ingest(Storage(), "one", "", append(numbered("innocent", 0, 30), map[string]interface{}{"title": "killer"}), nil, nil)
	for sends := 1; sends <= maxCrashes; sends++ {
		eventually(t, fmt.Sprint("send ", sends), func() bool { return channel.started("killer") == sends })
		if full, short := channel.sends("killer"); full != min(sends, 2) || short != max(0, sends-2) {
			t.Fatalf("after %d sends %d were in full and %d short, want only the first two in full", sends, full, short)
		}
		crashes.Add(1)
		crash()
	}
	eventually(t, "it is given up", func() bool { return statusOf(t, mem, "killer").NotifyStatus == "failed" })
	if rec := statusOf(t, mem, "killer"); !strings.Contains(rec.NotifyError, errEndsVersus.Error()) {
		t.Errorf("the incident says %q", rec.NotifyError)
	}
	id := outcomes[len(outcomes)-1].IncidentID
	eventually(t, "on-call is paged for it", func() bool { _, paged := pages.Load(id); return paged })
	for i := range 30 {
		title := fmt.Sprintf("innocent-%06d.", i)
		eventually(t, title+" is sent", func() bool { return statusOf(t, mem, title).NotifyStatus == "sent" })
	}
	if got := channel.started("killer"); got != maxCrashes {
		t.Errorf("it was sent %d times, want %d", got, maxCrashes)
	}
}

// Processes that end while many alerts wait for a silent channel give up none
// that only waited, and those are sent in full.
func TestCrashes_AlertsThatOnlyWaitedAreSent(t *testing.T) {
	mem := useMemoryStore(t)
	channel, crash := useDeadlyChannel(t, "a-")
	answerWithin = time.Millisecond
	const alerts = 80
	alertSends.ingest(Storage(), "one", "", numbered("a", 0, alerts), nil, nil)
	inAll := func() int {
		channel.mu.Lock()
		defer channel.mu.Unlock()
		return len(channel.full) + len(channel.short)
	}
	shorts := func() int {
		channel.mu.Lock()
		defer channel.mu.Unlock()
		return len(channel.short)
	}
	for range maxCrashes + 2 {
		before, shortBefore := inAll(), shorts()
		eventually(t, "sends have started", func() bool { return inAll() > before || alertSends.lane("lark").isFull() })
		if count := shorts() - shortBefore; count > 1 {
			t.Fatalf("%d alerts that may end the process were sent next to each other", count)
		}
		crash()
	}
	var waited []string
	for i := range alerts {
		if title := fmt.Sprintf("a-%06d.", i); channel.started(title) == 0 {
			waited = append(waited, title)
		}
	}
	if len(waited) == 0 {
		t.Fatal("every alert was being sent when a process ended")
	}
	channel.mu.Lock()
	channel.word = "answers again"
	channel.mu.Unlock()
	crash()
	inFull := 0
	for _, title := range waited {
		eventually(t, title+" is sent", func() bool { return statusOf(t, mem, title).NotifyStatus == "sent" })
		full, _ := channel.sends(title)
		inFull += min(full, 1)
	}
	// A process can end after it counted a send and before that starts.
	if inFull < len(waited)/2 {
		t.Errorf("only %d of %d alerts that waited were sent in full", inFull, len(waited))
	}
}

func (l *sendLane) isFull() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.running >= maxSendsPerTarget
}

// A process that stops in order takes its sends off the count again.
func TestCleanStop_IsNotCounted(t *testing.T) {
	mem := useMemoryStore(t)
	channel, crash := useDeadlyChannel(t, "slow")
	answerWithin = time.Millisecond
	alertSends.ingest(Storage(), "one", "", alertsNamed("slow", 1), nil, nil)
	eventually(t, "it is being sent", func() bool { return channel.started("slow") == 1 })
	crash()
	eventually(t, "it is sent again", func() bool { return channel.started("slow") == 2 })
	pending := mem.(storage.PendingDeliveryStore)
	d := alertSends.activeList()[0]
	if got := d.leftToSave(); got.Crashes != 1 {
		t.Fatalf("%d sends are counted while the first of the new process runs, want 1", got.Crashes)
	}
	alertSends.answer()
	alertSends.resuming.Wait()
	d.mu.Lock() // the pause of a channel that asked for one
	d.states[0].running = false
	d.countPlaceLocked()
	d.mu.Unlock()
	d.stop(storeLimit.get())
	claimed, err := pending.ClaimDeliveries(t.Context(), storage.DeliveryClaim{Hold: storage.DeliveryHold{Owner: "next", For: time.Hour}, Sends: 1, GiveUpAfter: time.Hour})
	if err != nil || len(claimed) != 1 || claimed[0].Crashes != 0 || claimed[0].Abandoned {
		t.Fatalf("the next process gets %+v (%v), want one that is not suspect", claimed, err)
	}
}

// claimingStore gives an alert that was just left in it to the same process
// again, before that has the answer to its write.
type claimingStore struct {
	*hookStore
	claim func()
	once  sync.Once
	// claimed is closed by the first claim after the alert was left.
	claimed chan struct{}
	left    atomic.Bool
}

func (s *claimingStore) RecordDelivery(ctx context.Context, ref storage.DeliveryRef, result storage.IncidentDelivery, left *storage.PendingDelivery, hold storage.DeliveryHold) error {
	err := s.hookStore.RecordDelivery(ctx, ref, result, left, hold)
	if err == nil && left != nil && hold.For == 0 {
		s.once.Do(func() {
			s.left.Store(true)
			safego.Go("test: claiming", s.claim)
			<-s.claimed
		})
	}
	return err
}

func (s *claimingStore) ClaimDeliveries(ctx context.Context, claim storage.DeliveryClaim) ([]*storage.PendingDelivery, error) {
	claimed, err := s.PendingDeliveryStore.ClaimDeliveries(ctx, claim)
	if s.left.CompareAndSwap(true, false) {
		close(s.claimed)
	}
	return claimed, err
}

func TestLeftAlert_IsNotLostWhenItComesBackAtOnce(t *testing.T) {
	chat := newFakeChat(t, true)
	useChats(t, chat, nil)
	saved := &claimingStore{hookStore: useHookStore(t), claimed: make(chan struct{})}
	SetStorage(saved)
	alertSends.lanePlaces, alertSends.settleFor, alertSends.keptFor, alertSends.tendEvery = 1, 0, 0, time.Millisecond
	answerWithin = time.Millisecond
	looked := make(chan struct{})
	saved.claim = func() {
		defer close(looked)
		alertSends.claimLeft(saved, saved)
	}
	for i := range maxSendsPerTarget {
		alertSends.ingest(saved, "one", "", numbered("a", i, 1), nil, nil)
		eventually(t, "it is being sent", func() bool { return int(chat.now.Load()) == i+1 })
	}
	// Some are read ahead, one waits, and the others have no place.
	const more = maxSendsPerTarget + 3
	for i := range more {
		alertSends.ingest(saved, "one", "", numbered("a", maxSendsPerTarget+i, 1), nil, nil)
	}
	<-looked
	chat.release()
	began := time.Now()
	eventually(t, "every alert is sent", func() bool {
		alertSends.claimLeft(saved, saved)
		return statusCounts(t, saved.Provider)["sent"] == maxSendsPerTarget+more
	})
	if took := time.Since(began); took > holdFor/2 {
		t.Fatalf("it took %s: an alert waited until this process lost it", took)
	}
}
