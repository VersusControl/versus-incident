package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// hookStore runs a hook of the test before each call on the way of an alert.
// The hook may block, panic or return an error for the caller.
type hookStore struct {
	storage.Provider
	storage.PendingDeliveryStore
	hook atomic.Pointer[func(call string) error]
}

func useHookStore(t *testing.T) *hookStore {
	mem := useMemoryStore(t)
	s := &hookStore{Provider: mem, PendingDeliveryStore: mem.(storage.PendingDeliveryStore)}
	SetStorage(s)
	return s
}

func (s *hookStore) on(hook func(call string) error) { s.hook.Store(&hook) }

func (s *hookStore) ask(call string) error {
	if hook := s.hook.Load(); hook != nil {
		return (*hook)(call)
	}
	return nil
}

func (s *hookStore) ReadBlob(name string) ([]byte, error) {
	if err := s.ask("settings"); err != nil {
		return nil, err
	}
	return s.Provider.ReadBlob(name)
}

func (s *hookStore) GetIncident(id string) (*storage.IncidentRecord, error) {
	if err := s.ask("read"); err != nil {
		return nil, err
	}
	return s.Provider.GetIncident(id)
}

func (s *hookStore) SaveIncident(rec *storage.IncidentRecord) error {
	if err := s.ask("save"); err != nil {
		return err
	}
	return s.Provider.SaveIncident(rec)
}

func (s *hookStore) AddIncidents(ctx context.Context, recs []*storage.IncidentRecord, pending []*storage.PendingDelivery, hold storage.DeliveryHold) error {
	if err := s.ask("save"); err != nil {
		return err
	}
	return s.PendingDeliveryStore.AddIncidents(ctx, recs, pending, hold)
}

func (s *hookStore) CountDeliveries(ctx context.Context, owner string, limit int) (map[string]int, error) {
	if err := s.ask("count"); err != nil {
		return nil, err
	}
	return s.PendingDeliveryStore.(storage.DeliveryCounter).CountDeliveries(ctx, owner, limit)
}

func (s *hookStore) TakePage(ctx context.Context, hold storage.DeliveryHold, ref storage.DeliveryRef) (storage.DeliveryCheck, error) {
	if err := s.ask("check"); err != nil {
		return storage.DeliveryCheck{}, err
	}
	return s.PendingDeliveryStore.TakePage(ctx, hold, ref)
}

func (s *hookStore) HoldDeliveries(ctx context.Context, hold storage.DeliveryHold, ids, paged []string) (map[string]storage.DeliveryHolder, error) {
	if err := s.ask("hold"); err != nil {
		return nil, err
	}
	return s.PendingDeliveryStore.HoldDeliveries(ctx, hold, ids, paged)
}

func (s *hookStore) RecordDelivery(ctx context.Context, ref storage.DeliveryRef, result storage.IncidentDelivery, left *storage.PendingDelivery, hold storage.DeliveryHold) error {
	if err := s.ask("result"); err != nil {
		return err
	}
	return s.PendingDeliveryStore.RecordDelivery(ctx, ref, result, left, hold)
}

// hang makes the named calls, or all, block until the returned func runs.
func (s *hookStore) hang(t *testing.T, calls ...string) (release func()) {
	held := make(chan struct{})
	release = sync.OnceFunc(func() { close(held) })
	t.Cleanup(release)
	s.on(func(call string) error {
		if len(calls) == 0 || slices.Contains(calls, call) {
			<-held
		}
		return nil
	})
	return release
}

func shorten[T any](t *testing.T, value *T, to T) {
	previous := *value
	*value = to
	t.Cleanup(func() { *value = previous })
}

func shortenLimit(t *testing.T, limit *timeLimit, to time.Duration) {
	previous := limit.get()
	limit.set(to)
	t.Cleanup(func() { limit.set(previous) })
}

// useWaitingOnCall gives people a time to acknowledge before the page.
func useWaitingOnCall(t *testing.T, wait time.Duration) *modeOnCallProvider {
	provider := useOnCallMode(t, onCallModes[0])
	config.GetConfig().OnCall.WaitMinutes = 1
	shorten(t, &onCallWaitUnit, wait)
	return provider
}

// While the storage does not answer at all, the sender gets an answer, the
// channel its alert and on-call its page.
func TestIngestIncident_StorageThatHangsHoldsUpNothing(t *testing.T) {
	provider := useWaitingOnCall(t, time.Hour)
	chat := newFakeChat(t, false)
	useChats(t, chat, nil)
	config.GetConfig().OnCall.Enable = true
	saved := useHookStore(t)
	shortenLimit(t, storeLimit, 20*time.Millisecond)
	shorten(t, &settingsLimit, 20*time.Millisecond)
	release := saved.hang(t)

	outcome := IngestIncident("", &map[string]interface{}{"title": "unseen"})
	if outcome.Stored || outcome.Err != nil || outcome.NotifyStatus != "sent" {
		t.Fatalf("outcome = %+v, want sent and not stored", outcome)
	}
	eventually(t, "on-call was paged without a wait", func() bool { return provider.calls.Load() == 1 })
	release()
	storeLimit.set(hangGuard)
	eventually(t, "the incident is stored once the storage answers", func() bool {
		alertSends.settle()
		return activeAlerts() == 0
	})
	if rec := onlyStoredIncident(t, saved.Provider); rec.NotifyStatus != "sent" || !rec.OnCallTriggered || chat.got("unseen") != 1 {
		t.Fatalf("stored %+v, sent %d times", rec, chat.got("unseen"))
	}
}

// A result that can't be written takes no place from the next alerts.
func TestResultThatHangsHoldsNoPlaceOfTheChannel(t *testing.T) {
	chat := newFakeChat(t, false)
	useChats(t, chat, nil)
	saved := useHookStore(t)
	shortenLimit(t, storeLimit, hangGuard)
	release := saved.hang(t, "result")
	answerWithin = time.Millisecond
	const count = 3 * maxSends
	IngestIncidents("", alertsNamed("alert", count), nil, nil)
	eventually(t, "the channel got every alert", func() bool { return chat.got("alert") == count })
	release()
	eventually(t, "every result is stored", func() bool { return statusCounts(t, saved.Provider)["sent"] == count })
}

// A panic of the storage ends neither the delivery of the alert nor the
// memory, the places and the locks of the channel.
func TestStoragePanicsAreSurvived(t *testing.T) {
	provider := useOnCallMode(t, onCallModes[0])
	chat := newFakeChat(t, false)
	useChats(t, chat, nil)
	config.GetConfig().OnCall.Enable = true
	saved := useHookStore(t)
	alertSends.kept = newMemoryGate(1) // every alert is read back
	alertSends.tendEvery = time.Millisecond
	var reads, results atomic.Int32
	saved.on(func(call string) error {
		if call == "read" && reads.Add(1) <= 3 || call == "result" && results.Add(1) <= 3 {
			panic("boom")
		}
		return nil
	})
	for range 2 {
		outcome := IngestIncident("", &map[string]interface{}{"title": "alert"})
		if !outcome.Stored || outcome.NotifyStatus != "sent" {
			t.Fatalf("outcome = %+v, want stored and sent", outcome)
		}
	}
	eventually(t, "every result is stored", func() bool { return statusCounts(t, saved.Provider)["sent"] == 2 })
	eventually(t, "on-call was paged for both", func() bool { return provider.calls.Load() == 2 })
	memory := alertSends.lane("lark").memory
	eventually(t, "the memory is free again", func() bool {
		memory.mu.Lock()
		defer memory.mu.Unlock()
		return memory.held == 0
	})
	if reads.Load() < 4 || results.Load() < 4 || chat.got("alert") != 2 {
		t.Fatalf("%d reads, %d results, %d messages", reads.Load(), results.Load(), chat.got("alert"))
	}
}

// laneOrder is a lane whose tasks note when they run. It sends nothing before
// release.
type laneOrder struct {
	*sendLane
	mu   sync.Mutex
	ran  []string
	hold chan struct{}
}

func newLaneOrder(t *testing.T) *laneOrder {
	shortenLimit(t, slowSend, time.Hour)
	return &laneOrder{sendLane: newSendLane(), hold: make(chan struct{})}
}

func (o *laneOrder) task(source, target string) *sendTask {
	return &sendTask{source: source, targets: []string{target}, run: func() time.Duration {
		<-o.hold
		o.mu.Lock()
		defer o.mu.Unlock()
		o.ran = append(o.ran, source+target)
		return 0
	}}
}

func (o *laneOrder) order() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.ran)
}

// Sources take turns, and so do the recipients of one source.
func TestSendLane_SourcesTakeTurns(t *testing.T) {
	lane := newSendLane()
	lane.running = maxSends // the test takes the tasks itself
	var ran []string
	next := func() {
		lane.mu.Lock()
		defer lane.mu.Unlock()
		task := lane.nextToSendLocked()
		ran = append(ran, task.source+" "+task.targets[0])
		lower(lane.targets, task.targets)
	}
	for range 100 {
		lane.add(&sendTask{source: "flood", targets: []string{"x"}})
	}
	next()
	lane.add(&sendTask{source: "flood", targets: []string{"y"}})
	lane.add(&sendTask{source: "quiet", targets: []string{"x"}})
	lane.add(&sendTask{source: "quiet", targets: []string{"x"}})
	for range 5 {
		next()
	}
	if want := []string{"flood x", "flood x", "quiet x", "flood y", "quiet x", "flood x"}; !slices.Equal(ran, want) {
		t.Fatalf("order %q, want %q", ran, want)
	}
	for lane.waiting > 0 {
		next()
	}
	if len(lane.sources) != 0 || len(lane.targets) != 0 {
		t.Errorf("%d sources and %d recipients are kept without an alert", len(lane.sources), len(lane.targets))
	}
}

// In a full lane the newest alert of the largest source makes room. The
// largest source itself gets no more.
func TestSendLane_FullLaneTakesFromTheLargestSource(t *testing.T) {
	lane := newSendLane()
	fillLane(lane, "flood")
	gave := make(chan uint64, 1)
	lane.mu.Lock()
	queue := lane.sources[0].queues[0].tasks
	newest := queue[len(queue)-1]
	newest.gaveWay = func() { gave <- newest.number }
	lane.mu.Unlock()
	if lane.reserve("flood", time.Time{}) {
		t.Error("the largest source got one more place")
	}
	if !lane.reserve("quiet", time.Time{}) {
		t.Fatal("another source got no place")
	}
	if number := <-gave; number != maxWaitingSends {
		t.Errorf("alert %d made room, want the newest", number)
	}
	lane.cancel("quiet")
	if lane.waiting != maxWaitingSends-1 || lane.reserved != 0 || len(lane.sources) != 1 {
		t.Errorf("%d waiting, %d reserved, %d sources", lane.waiting, lane.reserved, len(lane.sources))
	}
}

// Among sources with equally many alerts the newest one makes room, so nothing
// that has waited long is lost.
func TestSendLane_NewestMakesRoomAmongEqualSources(t *testing.T) {
	lane := newSendLane()
	lane.running = maxSends // nothing starts
	accepted := time.Now()
	for i := range maxWaitingSends {
		lane.add(&sendTask{source: fmt.Sprint(i % 10), targets: []string{"x"}, since: accepted.Add(time.Duration(i) * time.Second)})
	}
	lane.mu.Lock()
	defer lane.mu.Unlock()
	if got, want := lane.takeNewestLocked(func(*sendSource) bool { return true }, time.Time{}).since, accepted.Add((maxWaitingSends-1)*time.Second); !got.Equal(want) {
		t.Fatalf("the alert of second %v made room, want the newest", got.Sub(accepted).Seconds())
	}
}

// A channel that asks for a pause gets the alert again after it, and only the
// recipient that asked has to wait.
func TestRateLimitedAlertIsSentAgain(t *testing.T) {
	var asked atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if asked.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	t.Cleanup(server.Close)
	useChats(t, &fakeChat{url: server.URL, release: func() {}}, nil)
	mem := useMemoryStore(t)
	answerWithin = hangGuard
	if outcome := IngestIncident("", &map[string]interface{}{"title": "a"}); outcome.NotifyStatus != "sent" || asked.Load() != 2 {
		t.Fatalf("outcome = %+v after %d requests, want sent with the second", outcome, asked.Load())
	}
	if rec := onlyStoredIncident(t, mem); rec.NotifyStatus != "sent" {
		t.Fatalf("stored as %q", rec.NotifyStatus)
	}

	lane := newLaneOrder(t)
	close(lane.hold)
	paused := make(chan struct{})
	lane.add(&sendTask{targets: []string{"slow"}, run: func() time.Duration { close(paused); return time.Hour }})
	<-paused
	eventually(t, "the recipient has its pause", func() bool {
		lane.sendLane.mu.Lock()
		defer lane.sendLane.mu.Unlock()
		return !lane.paused["slow"].IsZero()
	})
	lane.add(lane.task("", "slow"))
	lane.add(lane.task("", "other"))
	eventually(t, "the other recipient got its alert", func() bool { return slices.Equal(lane.order(), []string{"other"}) })
}

func TestRateLimitPauseIsBounded(t *testing.T) {
	for _, test := range []struct {
		tries       int
		asked, want time.Duration
	}{
		{1, 5 * time.Second, 5 * time.Second},
		{1, time.Hour, maxPause},
		{1, time.Millisecond, minPause},
		{1, 0, 2 * time.Second},
		{9, 0, maxPause},
		{maxTries, time.Second, 0},
	} {
		state := sendState{running: true, tries: test.tries}
		got := state.ended(&core.RateLimitError{After: test.asked, Err: errors.New("status 429")})
		if got != test.want || state.done != (test.want == 0) || state.running {
			t.Errorf("try %d asked for %s: pause %s, state %+v", test.tries, test.asked, got, state)
		}
		if state.done && (!strings.Contains(state.err.Error(), errStillLimited.Error()) || !strings.Contains(state.err.Error(), "status 429")) {
			t.Errorf("the incident says %q, want the reason and the last answer", state.err)
		}
	}
}

// Two processes on one storage send each alert once between them.
func TestResume_AnotherProcessSendsWhatIsLeftOnce(t *testing.T) {
	chat := newFakeChat(t, false)
	useChats(t, chat, nil)
	mem := useMemoryStore(t)
	DrainSends(time.Hour)
	for range 50 {
		IngestIncident("", &map[string]interface{}{"title": "left"})
	}
	if got := chat.got("left"); got != 0 {
		t.Fatalf("a stopped process sent %d alerts", got)
	}
	senders := []*alertSender{restartSends(t, mem), restartSends(t, mem)}
	eventually(t, "every alert is sent", func() bool { return statusCounts(t, mem)["sent"] == 50 })
	eventually(t, "both are done", func() bool {
		busy := func(d *alertDelivery) bool { return d.isBusy() }
		return !slices.ContainsFunc(append(senders[0].activeList(), senders[1].activeList()...), busy)
	})
	if got := chat.got("left"); got != 50 {
		t.Fatalf("the channel got %d alerts, want each of the 50 once", got)
	}
}

// claimStore hands out one delivery of the test.
type claimStore struct {
	storage.Provider
	storage.PendingDeliveryStore
	left atomic.Pointer[storage.PendingDelivery]
}

func (s *claimStore) ClaimDeliveries(ctx context.Context, claim storage.DeliveryClaim) ([]*storage.PendingDelivery, error) {
	claimed, err := s.PendingDeliveryStore.ClaimDeliveries(ctx, claim)
	if left := s.left.Load(); left != nil && len(claimed) == 1 {
		claimed[0].Late, claimed[0].Unreadable, claimed[0].PageIn = left.Late, left.Unreadable, left.PageIn
		if left.State.Channels != nil {
			claimed[0].State.Channels = left.State.Channels
		}
	}
	return claimed, err
}

// What is left is looked at again under the settings and the time of now.
func TestResume_LooksAgainAtWhatIsLeft(t *testing.T) {
	hours := func(n int) *time.Duration { d := time.Duration(n) * time.Hour; return &d }
	for name, test := range map[string]struct {
		left        storage.PendingDelivery
		change      func()
		acked       bool
		status      string
		notifyError string
		onCallError string
		sent, pages int
	}{
		"in time":           {left: storage.PendingDelivery{}, status: "sent", sent: 1},
		"too old":           {left: storage.PendingDelivery{Late: true}, status: "failed", notifyError: "more than an hour"},
		"channel off":       {change: func() { config.GetConfig().Alert.Lark.Enable = false }, status: "failed", notifyError: "turned off"},
		"channel sent":      {left: storage.PendingDelivery{State: storage.DeliveryState{Channels: []storage.DeliveryChannel{{Name: "lark", Done: true}}}, PageIn: hours(0)}, status: "sent", pages: 1},
		"page due":          {left: storage.PendingDelivery{PageIn: hours(-1) /* and a little less */}, status: "sent", sent: 1, pages: 1},
		"page too late":     {left: storage.PendingDelivery{Late: true, PageIn: hours(-2), State: storage.DeliveryState{Channels: []storage.DeliveryChannel{{Name: "lark", Done: true}}}}, status: "sent", onCallError: "more than an hour"},
		"held back":         {left: storage.PendingDelivery{PageIn: hours(-2)}, status: "sent", sent: 1, pages: 1},
		"unreadable":        {left: storage.PendingDelivery{Unreadable: true, PageIn: hours(0)}, status: "failed", notifyError: "could not read", onCallError: "could not read"},
		"page acknowledged": {left: storage.PendingDelivery{PageIn: hours(0)}, acked: true, status: "sent", sent: 1},
		"on-call off":       {left: storage.PendingDelivery{PageIn: hours(0)}, change: func() { config.GetConfig().OnCall.Enable = false }, status: "sent", sent: 1, onCallError: "turned off"},
	} {
		t.Run(name, func(t *testing.T) {
			provider := useOnCallMode(t, onCallModes[0])
			chat := newFakeChat(t, false)
			useChats(t, chat, nil)
			config.GetConfig().OnCall.Enable = test.left.PageIn != nil
			mem := useMemoryStore(t)
			DrainSends(time.Hour)
			id := IngestIncident("", &map[string]interface{}{"title": "left"}).IncidentID
			if test.acked {
				if err := mem.UpdateIncidentAck(id, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if test.change != nil {
				waitForSenders(t)
				test.change()
			}
			if test.left.PageIn != nil && *test.left.PageIn == -time.Hour {
				*test.left.PageIn += time.Minute
			}
			saved := &claimStore{Provider: mem, PendingDeliveryStore: mem.(storage.PendingDeliveryStore)}
			saved.left.Store(&test.left)
			SetStorage(saved)
			restartSends(t, saved)
			eventually(t, "the alert is finished", func() bool {
				return onlyStoredIncident(t, mem).NotifyStatus != "pending" && activeAlerts() == 0
			})
			rec := onlyStoredIncident(t, mem)
			if rec.NotifyStatus != test.status || !strings.Contains(rec.NotifyError, test.notifyError) || (rec.NotifyError == "") != (test.notifyError == "") ||
				!strings.Contains(rec.OnCallError, test.onCallError) || (rec.OnCallError == "") != (test.onCallError == "") {
				t.Errorf("stored %q, %q, on-call %q", rec.NotifyStatus, rec.NotifyError, rec.OnCallError)
			}
			if chat.got("left") != test.sent || int(provider.calls.Load()) != test.pages {
				t.Errorf("%d messages and %d pages, want %d and %d", chat.got("left"), provider.calls.Load(), test.sent, test.pages)
			}
		})
	}
}

// The wait for an acknowledgement goes on in the next process, and what people
// did in between counts.
func TestOnCallWaitSurvivesARestart(t *testing.T) {
	for _, acked := range []bool{false, true} {
		t.Run(fmt.Sprintf("acknowledged %v", acked), func(t *testing.T) {
			provider := useWaitingOnCall(t, time.Hour)
			chat := newFakeChat(t, false)
			useChats(t, chat, nil)
			mem := useMemoryStore(t)
			outcome := IngestIncident("", &map[string]interface{}{"title": "wait"})
			if outcome.NotifyStatus != "sent" || provider.calls.Load() != 0 {
				t.Fatalf("outcome = %+v, %d pages, want sent and a wait", outcome, provider.calls.Load())
			}
			DrainSends(time.Hour)
			if acked {
				if err := mem.UpdateIncidentAck(outcome.IncidentID, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			// The hour is over. The storage has the time, so the test sets it there.
			pending, over := mem.(storage.PendingDeliveryStore), time.Duration(0)
			left := &storage.PendingDelivery{DeliveryRef: storage.DeliveryRef{ID: outcome.IncidentID, IncidentID: outcome.IncidentID}, PageIn: &over, Step: storage.StepWaiting,
				State: storage.DeliveryState{AutoResolve: true, Channels: []storage.DeliveryChannel{{Name: "lark", Done: true}}}}
			if err := pending.RecordDelivery(t.Context(), left.DeliveryRef, storage.IncidentDelivery{}, nil, alertSends.hold()); err != nil {
				t.Fatal(err) // not kept over the shutdown
			}
			if err := pending.AddIncidents(t.Context(), nil, []*storage.PendingDelivery{left}, alertSends.hold()); err != nil {
				t.Fatal(err)
			}
			restartSends(t, mem)
			isLeft := func() bool {
				holders, err := pending.HoldDeliveries(t.Context(), alertSends.hold(), []string{left.ID}, nil)
				return err != nil || len(holders) != 0
			}
			want := int32(1)
			if acked {
				want = 0
			}
			eventually(t, "the wait ended", func() bool { return provider.calls.Load() == want && activeAlerts() == 0 && !isLeft() })
			if got := chat.got("wait"); got != 1 {
				t.Fatalf("the channel got the alert %d times", got)
			}
		})
	}
}

// An acknowledgement counts from the moment the incident is stored, also while
// the channels still get the alert.
func TestEarlyAcknowledgementStopsThePage(t *testing.T) {
	provider := useWaitingOnCall(t, time.Hour)
	silent := newFakeChat(t, true)
	useChats(t, silent, nil)
	mem := useMemoryStore(t)
	answerWithin = time.Millisecond
	id := IngestIncident("", &map[string]interface{}{"title": "early"}).IncidentID
	if err := mem.UpdateIncidentAck(id, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, d := range alertSends.activeList() {
		d.startPage() // the time is over
	}
	eventually(t, "on-call was looked at", func() bool {
		return !slices.ContainsFunc(alertSends.activeList(), func(d *alertDelivery) bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			return !d.page.done
		})
	})
	silent.release()
	eventually(t, "the alert is finished", func() bool { return activeAlerts() == 0 })
	if rec := onlyStoredIncident(t, mem); provider.calls.Load() != 0 || rec.AckedAt == nil || rec.NotifyStatus != "sent" {
		t.Fatalf("%d pages, stored %+v", provider.calls.Load(), rec)
	}
}

// A storage that can't say whether somebody acknowledged does not stop the page.
func TestPageGoesOutWhileTheStorageHangs(t *testing.T) {
	provider := useWaitingOnCall(t, time.Millisecond)
	saved := useHookStore(t)
	shorten(t, &alertSends, newAlertSender())
	shortenLimit(t, storeLimit, 20*time.Millisecond)
	release := saved.hang(t, "check")
	IngestIncident("", &map[string]interface{}{"title": "page"})
	eventually(t, "on-call was paged", func() bool { return provider.calls.Load() == 1 })
	release()
	eventually(t, "the alert is finished", func() bool { return activeAlerts() == 0 })
}

// The shutdown returns in its time also when the storage hangs and the pages
// have no room.
func TestDrainSends_ReturnsWhileTheStorageHangs(t *testing.T) {
	useOnCallMode(t, onCallModes[0])
	silent := newFakeChat(t, true)
	useChats(t, silent, nil)
	config.GetConfig().OnCall.Enable = true
	saved := useHookStore(t)
	answerWithin = time.Millisecond
	shortenLimit(t, storeLimit, hangGuard)
	IngestIncidents("", alertsNamed("alert", 50), nil, nil)
	fillLane(alertSends.lane(onCallLane), "")
	release := saved.hang(t)
	// The storage answers only after the drain, so a drain that waits for it
	// never returns.
	drained := make(chan struct{})
	go func() { defer close(drained); DrainSends(50 * time.Millisecond) }()
	select {
	case <-drained:
	case <-time.After(hangGuard):
		t.Fatal("the shutdown waits for the storage")
	}
	release()
	silent.release()
	// The process would be gone now. What it did not get to is in the storage.
	stopped := alertSends
	eventually(t, "nothing runs any more", func() bool {
		return stopped.storage.running() == 0 && silent.now.Load() == 0
	})
	alertSends = newTestSender()
}

// A finding of an agent follows the same rules: the agent does not wait for a
// silent channel when Versus stops, and the next start sends the finding.
func TestFindingIsHandedOverAtShutdown(t *testing.T) {
	silent := newFakeChat(t, true)
	useChats(t, silent, nil)
	mem := useMemoryStore(t)
	t.Chdir(t.TempDir()) // the templates of the agent have a fixed place
	if err := os.MkdirAll("config", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.FromSlash(utils.AgentLarkTemplatePath), []byte("a finding"), 0o600); err != nil {
		t.Fatal(err)
	}
	answerWithin = 2 * hangGuard
	emitted := make(chan error, 2*maxSendsPerTarget)
	for i := range cap(emitted) {
		go func() {
			emitted <- CreateIncidentFromFinding(&core.AIFinding{Title: "finding", Severity: "high"},
				core.AgentResult{PatternID: fmt.Sprintf("p%d", i), Frequency: 1, AgentKind: "detect", SignalKind: "logs"}, "loki", "checkout")
		}()
	}
	eventually(t, "the channel is busy and the rest is stored", func() bool {
		return silent.now.Load() == maxSendsPerTarget && statusCounts(t, mem)["pending"] == cap(emitted)
	})
	DrainSends(100 * time.Millisecond)
	for range cap(emitted) {
		if err := <-emitted; err != nil && !strings.Contains(err.Error(), "may or may not have arrived") {
			t.Errorf("the agent was told %v", err)
		}
	}
	if stored := statusCounts(t, mem); stored["pending"] != cap(emitted) {
		t.Fatalf("stored = %v, want all waiting for the next start", stored)
	}
	silent.release()
	restartSends(t, mem)
	eventually(t, "the next start sent the rest", func() bool { return statusCounts(t, mem)["sent"] == cap(emitted) })
	if got := silent.got("finding"); got != cap(emitted)+maxSendsPerTarget {
		t.Fatalf("the channel got %d findings, want %d and again the %d that were cut off", got, cap(emitted), maxSendsPerTarget)
	}
}

// What people read on an incident or in an answer is a sentence, without
// names of settings or codes.
func TestDeliveryTextsAreSentences(t *testing.T) {
	code := regexp.MustCompile(`[a-z]_[a-z]|[a-z]\.[a-z]|[a-z][A-Z]`)
	for _, err := range []error{errLaneFull, errPagesFull, errSendStopped, errPageStopped, errMaybeSent, errMaybePaged, errMaybeUnread, errEndsVersus, errAlertGone, errChannelOff,
		errNotReadable, errNotAskable, errStillLimited, errUnreadable, errPageUnreadable, errTooLate, errPageTooLate, errOnCallOff, errChannelsMissing, errChannelsMissed, errChannelUnread, sentByFile([]string{"lark", "msteams"}), errors.New(refusedText), errors.New(refusedNotice), errors.New(storage.RefusedLate), ErrNoRoom, errNoMemory, errTooFast, errNotStored, errNotAccepted, core.ErrNoProvider} {
		text := err.Error()
		if code.MatchString(text) || text[:1] != strings.ToUpper(text[:1]) {
			t.Errorf("not a sentence for a user: %q", text)
		}
	}
}

// An alert that says that its problem is over pages nobody, in the words of each
// tool that sends such alerts. A page that waits already is not changed by it.
func TestAlertThatIsOver_PagesNobody(t *testing.T) {
	for name, over := range map[string]map[string]interface{}{
		"resolved":    {"title": "over", "status": "resolved"},
		"CloudWatch":  {"AlarmName": "over", "NewStateValue": "OK", "OldStateValue": "ALARM"},
		"old Grafana": {"title": "over", "ruleId": float64(7), "ruleName": "over", "state": "ok"},
		"Sentry":      {"action": "resolved", "data": map[string]interface{}{"issue": map[string]interface{}{"title": "over"}}},
	} {
		t.Run(name, func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			provider := useWaitingOnCall(t, time.Hour)
			useHookStore(t)
			waiting := func() (pages int) {
				for _, d := range alertSends.activeList() {
					if d.waitsForAck() {
						pages++
					}
				}
				return pages
			}
			IngestIncident("", &map[string]interface{}{"title": "firing", "status": "firing"})
			eventually(t, "a page waits", func() bool { return waiting() == 1 })
			IngestIncident("", &over)
			eventually(t, "the other alert is finished", func() bool { return activeAlerts() == 1 })
			if waiting() != 1 || provider.calls.Load() != 0 {
				t.Errorf("%d pages wait and %d went out, want the first one to wait on", waiting(), provider.calls.Load())
			}
			for _, d := range alertSends.activeList() {
				d.lost()
			}
		})
	}
}

// The acknowledge link of an alert comes from Versus only. One that a sender
// put into its alert reaches neither the channels nor the incident.
func TestAcknowledgeLink_IsNotTakenFromTheAlert(t *testing.T) {
	const foreign = "https://other.example/x"
	for name, c := range map[string]struct {
		onCall  bool
		content map[string]interface{}
	}{
		"resolved":    {true, map[string]interface{}{"title": "mine", "AckURL": foreign, "status": "resolved"}},
		"no on-call":  {false, map[string]interface{}{"title": "mine", "AckURL": foreign}},
		"has its own": {true, map[string]interface{}{"title": "mine", "AckURL": foreign}},
	} {
		t.Run(name, func(t *testing.T) {
			chat := newFakeChat(t, false)
			useChats(t, chat, nil)
			useWaitingOnCall(t, time.Hour)
			cfg := config.GetConfig()
			cfg.OnCall.Enable = c.onCall
			template := filepath.Join(t.TempDir(), "link.tmpl")
			if err := os.WriteFile(template, []byte(`{{.title}} link={{.AckURL}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg.Alert.Lark.TemplatePath = template
			saved := useHookStore(t)
			outcome := IngestIncident("", &c.content)
			if outcome.Err != nil {
				t.Fatal(outcome.Err)
			}
			eventually(t, "the channel got the alert", func() bool { return chat.got("mine") == 1 })
			if chat.got("other.example") != 0 {
				t.Error("the channel shows the link of the sender")
			}
			own := c.onCall && c.content["status"] == nil
			if got := chat.got("/api/ack") == 1; got != own {
				t.Errorf("the channel shows a link of Versus: %t, want %t", got, own)
			}
			rec := onlyStoredIncident(t, saved.Provider)
			if link := fmt.Sprint(rec.Content["AckURL"]); strings.Contains(link, "other.example") {
				t.Errorf("the incident has the link %s", link)
			}
			if c.content["AckURL"] != foreign {
				t.Error("the content of the caller was changed")
			}
			for _, d := range alertSends.activeList() {
				d.startPage() // the time is over
			}
			eventually(t, "the page went out", func() bool { return activeAlerts() == 0 })
		})
	}
}
