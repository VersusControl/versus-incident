package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// hangGuard is how long a test waits for an event before it calls the wait a
// hang. A passing test never comes near it.
const hangGuard = 2 * time.Minute

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(hangGuard); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond) // testlint:allow the wait helper's own poll pause
	}
}

// fakeChat is a chat service. While held, it takes alerts and doesn't answer.
type fakeChat struct {
	url      string
	held     chan struct{}
	release  func()
	now, max atomic.Int32

	mu    sync.Mutex
	texts []string
}

func newFakeChat(t *testing.T, hold bool) *fakeChat {
	t.Helper()
	chat := &fakeChat{held: make(chan struct{})}
	chat.release = sync.OnceFunc(func() { close(chat.held) })
	if !hold {
		chat.release()
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		now := chat.now.Add(1)
		defer chat.now.Add(-1)
		for most := chat.max.Load(); now > most && !chat.max.CompareAndSwap(most, now); most = chat.max.Load() {
		}
		chat.mu.Lock()
		chat.texts = append(chat.texts, string(body))
		chat.mu.Unlock()
		<-chat.held
	}))
	chat.url = server.URL
	t.Cleanup(server.Close)
	t.Cleanup(chat.release)
	return chat
}

// got is how many alerts whose text has word arrived.
func (c *fakeChat) got(word string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, text := range c.texts {
		if strings.Contains(text, word) {
			count++
		}
	}
	return count
}

// useChats turns on Lark and MS Teams, or only one of them, for the test, with
// its own sender and a send limit no test reaches.
func useChats(t *testing.T, lark, teams *fakeChat) {
	t.Helper()
	loadAgentTestConfig(t)
	template := filepath.Join(t.TempDir(), "alert.tmpl")
	if err := os.WriteFile(template, []byte(`{{.title}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.GetConfig()
	previous, sender, wait := cfg.Alert, alertSends, answerWithin
	cfg.Alert.SendTimeout = time.Hour
	if lark != nil {
		cfg.Alert.Lark = config.LarkConfig{Enable: true, WebhookURL: lark.url, TemplatePath: template}
	}
	if teams != nil {
		cfg.Alert.MSTeams = config.MSTeamsConfig{Enable: true, PowerAutomateURL: teams.url, TemplatePath: template}
	}
	senders := testSenders
	testSenders = nil
	alertSends = newTestSender()
	shortenLimit(t, slowSend, time.Millisecond)
	t.Cleanup(func() {
		for _, chat := range []*fakeChat{lark, teams} {
			if chat != nil {
				chat.release()
			}
		}
		eventually(t, "every alert finished", func() bool { return activeAlerts() == 0 })
		waitForSenders(t)
		cfg.Alert, alertSends, answerWithin, testSenders = previous, sender, wait, senders
	})
}

// testSenders are the senders since useChats, each like one process.
var testSenders []*alertSender

func newTestSender() *alertSender {
	sender := newAlertSender()
	testSenders = append(testSenders, sender)
	return sender
}

// waitForSenders returns when no sender of the test reads or sends an alert any
// more. One that was stopped may still read one, and gives it up afterwards. A
// real process takes that along, but here it would read the settings while the
// test changes them.
func waitForSenders(t *testing.T) {
	t.Helper()
	for _, sender := range testSenders {
		eventually(t, "the sender does nothing any more", sender.isQuiet)
	}
}

func (s *alertSender) isQuiet() bool {
	s.mu.Lock()
	lanes := slices.Collect(maps.Values(s.lanes))
	s.mu.Unlock()
	return s.claims.Load() == 0 && s.storage.running() == 0 && !slices.ContainsFunc(lanes, func(lane *sendLane) bool {
		lane.mu.Lock()
		defer lane.mu.Unlock()
		return lane.loading+lane.running > 0
	})
}

func activeAlerts() int {
	alertSends.mu.Lock()
	defer alertSends.mu.Unlock()
	return len(alertSends.active)
}

func alertsNamed(word string, count int) []map[string]interface{} {
	alerts := make([]map[string]interface{}, count)
	for i := range alerts {
		alerts[i] = map[string]interface{}{"title": word}
	}
	return alerts
}

func statusCounts(t *testing.T, saved storage.Provider) map[string]int {
	t.Helper()
	recs, err := storedIncidents(saved)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, rec := range recs {
		counts[rec.NotifyStatus]++
	}
	return counts
}

// One channel that does not answer: the sender gets its answer, the other
// channel gets every alert, later alerts are sent too, and the final result
// is on the incident once the channel answers.
func TestIngestIncidents_ChannelThatDoesNotAnswerHoldsUpNothingElse(t *testing.T) {
	good, silent := newFakeChat(t, false), newFakeChat(t, true)
	useChats(t, good, silent)
	mem := useMemoryStore(t)
	answerWithin = time.Millisecond

	const count = 60
	for _, outcome := range IngestIncidents("", alertsNamed("batch-alert", count), nil, nil) {
		if outcome.Err != nil || !outcome.Stored || outcome.NotifyStatus != "pending" {
			t.Fatalf("outcome = %+v, want stored and pending", outcome)
		}
	}
	if stored := statusCounts(t, mem); stored["pending"] != count {
		t.Fatalf("stored = %v, want %d pending", stored, count)
	}
	eventually(t, "the other channel got every alert", func() bool { return good.got("batch-alert") == count })
	IngestIncidents("", alertsNamed("later-alert", 1), nil, nil)
	eventually(t, "the other channel got the later alert", func() bool { return good.got("later-alert") == 1 })

	eventually(t, "the silent channel is full", func() bool { return silent.now.Load() == maxSendsPerTarget })
	silent.release()
	eventually(t, "every result is stored", func() bool { return statusCounts(t, mem)["sent"] == count+1 })
	for _, name := range []string{"lark", "msteams"} {
		lane := alertSends.lane(name)
		lane.mu.Lock()
		if lane.reserved != 0 {
			t.Errorf("%s keeps %d places for alerts that were sent", name, lane.reserved)
		}
		lane.mu.Unlock()
	}
	eventually(t, "the memory of the alerts is free again", func() bool {
		alertSends.kept.mu.Lock()
		defer alertSends.kept.mu.Unlock()
		return alertSends.kept.held == 0
	})
	if most := silent.max.Load(); most > maxSends {
		t.Fatalf("%d sends at once to one channel, want at most %d", most, maxSends)
	}
	if got := silent.got("alert"); got != count+1 {
		t.Fatalf("the silent channel got %d alerts, want %d", got, count+1)
	}
}

// Content beyond the kept memory is read back when its turn comes.
func TestIngestIncidents_ContentIsReadBackFromStorage(t *testing.T) {
	chat := newFakeChat(t, false)
	useChats(t, chat, nil)
	mem := useMemoryStore(t)
	alertSends.kept = newMemoryGate(1)

	outcomes := IngestIncidents("", alertsNamed("read-back", 20), nil, nil)
	for _, outcome := range outcomes {
		if outcome.NotifyStatus != "sent" {
			t.Fatalf("outcome = %+v, want sent", outcome)
		}
	}
	if got := chat.got("read-back"); got != 20 {
		t.Fatalf("sent with their content = %d, want 20", got)
	}
	if stored := statusCounts(t, mem); stored["sent"] != 20 {
		t.Fatalf("stored = %v, want 20 sent", stored)
	}
}

// The caller learns that the alerts are stored before any is sent, and no
// longer holds their content.
func TestIngestIncidents_TellsWhenTheAlertsAreStored(t *testing.T) {
	silent := newFakeChat(t, true)
	useChats(t, nil, silent)
	mem := useMemoryStore(t)
	answerWithin = time.Millisecond

	alerts := alertsNamed("alert", 3)
	called := 0
	IngestIncidents("", alerts, nil, func() {
		called++
		if stored := statusCounts(t, mem); stored["pending"] != 3 {
			t.Errorf("stored when told = %v, want 3 pending", stored)
		}
		for i, alert := range alerts {
			if alert != nil {
				t.Errorf("alert %d is still held by the caller", i)
			}
		}
	})
	if called != 1 {
		t.Fatalf("told %d times, want once", called)
	}
}

// fillLane leaves no room in lane. The alerts in it come from source and are
// never sent.
func fillLane(lane *sendLane, source string) {
	lane.mu.Lock()
	defer lane.mu.Unlock()
	lane.paused["nobody"] = time.Now().Add(time.Hour)
	for lane.waiting < maxWaitingSends {
		lane.number++
		lane.waitLocked(lane.sourceLocked(source), &sendTask{source: source, targets: []string{"nobody"}, number: lane.number, gaveWay: func() {}}, false)
	}
}

// refusingStore fails the saves of new incidents while refusing.
type refusingStore struct {
	storage.Provider
	refusing atomic.Bool
}

func (s *refusingStore) SaveIncident(rec *storage.IncidentRecord) error {
	if s.refusing.Load() {
		return errors.New("disk full")
	}
	return s.Provider.SaveIncident(rec)
}

// An alert that can't be stored is sent all the same, and the answer says so.
// It is no error, so the sender does not send it again. Storage that works
// again by then has the incident and its result.
func TestIngestIncidents_AlertThatIsNotStoredIsStillSent(t *testing.T) {
	for _, recovers := range []bool{false, true} {
		chat := newFakeChat(t, true)
		useChats(t, chat, nil)
		saved := &refusingStore{Provider: useMemoryStore(t)}
		saved.refusing.Store(true)
		SetStorage(saved)

		answered := make(chan IntakeOutcome, 1)
		go func() { answered <- IngestIncidents("", alertsNamed("unstored", 1), nil, nil)[0] }()
		eventually(t, "the alert was sent", func() bool { return chat.got("unstored") == 1 })
		saved.refusing.Store(!recovers)
		chat.release()
		outcome := <-answered
		if outcome.Stored != recovers || outcome.Err != nil || outcome.NotifyStatus != "sent" {
			t.Fatalf("storage recovers=%v: outcome = %+v", recovers, outcome)
		}
		shortenLimit(t, retryResultAfter, 0)
		saved.refusing.Store(false)
		alertSends.settle()
		if stored := statusCounts(t, saved); stored["sent"] != 1 {
			t.Fatalf("stored = %v once the storage works, want the alert as sent", stored)
		}
		if recovers {
			if stored := statusCounts(t, saved); stored["sent"] != 1 {
				t.Fatalf("stored = %v, want the alert as sent", stored)
			}
		}
	}
}

// pickyStore refuses the alerts with one title, also as part of a batch.
type pickyStore struct {
	storage.Provider
	storage.PendingDeliveryStore
	refuses string
	works   atomic.Bool
}

func (s *pickyStore) SaveIncident(rec *storage.IncidentRecord) error {
	if rec.Title == s.refuses && !s.works.Load() {
		return errors.New("refused")
	}
	return s.Provider.SaveIncident(rec)
}

func (s *pickyStore) AddIncidents(ctx context.Context, recs []*storage.IncidentRecord, pending []*storage.PendingDelivery, hold storage.DeliveryHold) error {
	for _, rec := range recs {
		if rec.Title == s.refuses && !s.works.Load() {
			return errors.New("refused")
		}
	}
	return s.PendingDeliveryStore.AddIncidents(ctx, recs, pending, hold)
}

// An alert the storage refuses does not keep the others of its request out.
func TestIngestIncidents_RefusedAlertFailsAlone(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	mem := useMemoryStore(t)
	picky := &pickyStore{Provider: mem, PendingDeliveryStore: mem.(storage.PendingDeliveryStore), refuses: "bad"}
	SetStorage(picky)
	outcomes := IngestIncidents("", append(alertsNamed("good", 2), alertsNamed("bad", 1)...), nil, func() {
		// Before anything is sent, so not by the second try after sending.
		if recs, err := storedIncidents(mem); err != nil || len(recs) != 2 {
			t.Errorf("%d alerts are stored before sending (%v), want 2", len(recs), err)
		}
	})
	if !outcomes[0].Stored || !outcomes[1].Stored || outcomes[2].Stored || outcomes[2].Err != nil || outcomes[2].NotifyStatus != "sent" {
		t.Fatalf("outcomes = %+v, want all sent and only the last one not stored", outcomes)
	}
	if stored := statusCounts(t, mem); stored["sent"] != 2 {
		t.Fatalf("stored = %v, want the two good alerts as sent", stored)
	}
	shortenLimit(t, retryResultAfter, 0)
	picky.works.Store(true)
	alertSends.settle()
	if stored := statusCounts(t, mem); stored["sent"] != 3 {
		t.Fatalf("stored = %v once the storage takes it, want all as sent", stored)
	}
}

// Postgres refuses text with a NUL character, so none reaches the storage.
func TestIngestIncidents_NULCharactersAreReplaced(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	mem := useMemoryStore(t)
	outcome := IngestIncident("", &map[string]interface{}{
		"title": "disk\x00full", "lines": []interface{}{map[string]interface{}{"a\x00b": "c\x00d"}},
	})
	if !outcome.Stored {
		t.Fatalf("outcome = %+v", outcome)
	}
	rec := onlyStoredIncident(t, mem)
	text, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(text), `\u0000`) || !strings.Contains(string(text), "a\uFFFDb") || !strings.Contains(string(text), "c\uFFFDd") {
		t.Fatalf("stored = %s, want every NUL replaced", text)
	}
}

// Paging does not wait behind a channel that does not answer.
func TestIngestIncidents_OnCallStartsWhileTheChannelIsSilent(t *testing.T) {
	provider := useOnCallMode(t, onCallModes[0])
	silent := newFakeChat(t, true)
	useChats(t, nil, silent)
	config.GetConfig().OnCall.Enable = true
	mem := useMemoryStore(t)

	request := &intakeRequest{sender: alertSends, saved: mem, alerts: 1}
	delivery, err := request.prepare("", map[string]interface{}{"title": "page"})
	if err != nil {
		t.Fatal(err)
	}
	if wait := delivery.pageIn; wait <= config.GetConfig().Alert.SendLimit() {
		t.Fatalf("on-call waits %s, want longer than one send may take", wait)
	}
	delivery.pageIn = time.Millisecond
	for _, ready := range request.store([]*alertDelivery{delivery}) {
		alertSends.start(ready)
	}
	eventually(t, "on-call started", func() bool { return onlyStoredIncident(t, mem).OnCallTriggered })
	if status := onlyStoredIncident(t, mem).NotifyStatus; status != "pending" {
		t.Fatalf("notify status = %q, want pending", status)
	}
	silent.release()
	eventually(t, "the channel result is stored", func() bool { return onlyStoredIncident(t, mem).NotifyStatus == "sent" })
	if rec := onlyStoredIncident(t, mem); !rec.OnCallTriggered || provider.calls.Load() != 1 {
		t.Fatalf("triggered=%v pages=%d, want one page kept on the incident", rec.OnCallTriggered, provider.calls.Load())
	}
}

// Shutdown answers waiting senders, sends what it can and records the rest.
func TestDrainSends(t *testing.T) {
	t.Run("finishes", func(t *testing.T) {
		chat := newFakeChat(t, true)
		useChats(t, chat, nil)
		mem := useMemoryStore(t)
		answerWithin = time.Hour
		answered := make(chan []IntakeOutcome, 1)
		go func() { answered <- IngestIncidents("", alertsNamed("alert", 30), nil, nil) }()
		eventually(t, "a send started", func() bool { return chat.now.Load() > 0 })

		drained := make(chan struct{})
		go func() { defer close(drained); DrainSends(3 * time.Hour) }() // enough for sends that start now
		for _, outcome := range <-answered {
			if !outcome.Stored || outcome.NotifyStatus != "pending" {
				t.Fatalf("outcome = %+v, want stored and pending", outcome)
			}
		}
		select {
		case <-drained:
			t.Fatal("the drain ended with alerts still being sent")
		default:
		}
		chat.release()
		<-drained
		if stored := statusCounts(t, mem); stored["sent"] != 30 {
			t.Fatalf("stored = %v, want 30 sent", stored)
		}
	})
	t.Run("keeps a late alert for the next start", func(t *testing.T) {
		chat := newFakeChat(t, false)
		useChats(t, chat, nil)
		mem := useMemoryStore(t)
		DrainSends(time.Hour)
		outcome := IngestIncident("", &map[string]interface{}{"title": "late"})
		if !outcome.Stored || outcome.Err != nil || outcome.NotifyStatus != "pending" || chat.got("late") != 0 {
			t.Fatalf("outcome = %+v, want stored and pending", outcome)
		}
		restartSends(t, mem)
		eventually(t, "the next start sent it", func() bool { return statusCounts(t, mem)["sent"] == 1 && chat.got("late") == 1 })
	})
	t.Run("the senders are answered before it", func(t *testing.T) {
		chat := newFakeChat(t, true)
		useChats(t, chat, nil)
		mem := useMemoryStore(t)
		answerWithin = time.Hour
		answered := make(chan IntakeOutcome, 1)
		go func() { answered <- IngestIncidents("", alertsNamed("alert", 1), nil, nil)[0] }()
		eventually(t, "the send started", func() bool { return chat.now.Load() == 1 })
		AnswerWaitingSenders()
		if outcome := <-answered; !outcome.Stored || outcome.NotifyStatus != "pending" {
			t.Fatalf("outcome = %+v, want stored and pending", outcome)
		}
		chat.release()
		DrainSends(time.Hour)
		if stored := statusCounts(t, mem); stored["sent"] != 1 {
			t.Fatalf("stored = %v, want it sent by the drain", stored)
		}
	})
	t.Run("hands over the rest", func(t *testing.T) {
		chat := newFakeChat(t, true)
		useChats(t, chat, nil)
		mem := useMemoryStore(t)
		answerWithin = time.Millisecond
		IngestIncidents("", alertsNamed("alert", 30), nil, nil)
		eventually(t, "the channel has all it may have", func() bool { return chat.now.Load() == maxSendsPerTarget })
		DrainSends(time.Second)
		if stored := statusCounts(t, mem); stored["pending"] != 30 {
			t.Fatalf("stored = %v, want all waiting for the next start", stored)
		}
		chat.release()
		restartSends(t, mem)
		eventually(t, "the next start sent the rest", func() bool { return statusCounts(t, mem)["sent"] == 30 })
		if got := chat.got("alert"); got != 30+maxSendsPerTarget {
			t.Fatalf("the channel got %d alerts, want each of the 30 once", got)
		}
	})
}

// slackTargets stands for Slack and tells which channel each alert went to.
type slackTargets struct {
	channel string
	sent    chan<- string
}

func (s slackTargets) Name() string { return "slack" }

func (s slackTargets) SendAlert(*m.Incident) error {
	s.sent <- s.channel
	return nil
}

// An alert that waits keeps the channel its request picked, also when another
// process sends it, whether the config lists the channel or has no list.
func TestStoredAlertKeepsThePickedRecipient(t *testing.T) {
	for name, others := range map[string][]string{"no list": nil, "listed": {"C2"}} {
		t.Run(name, func(t *testing.T) {
			useChats(t, nil, nil)
			config.GetConfig().Alert.Slack = config.SlackConfig{Enable: true, Token: "token", ChannelID: "C1", OtherChannelIDs: others}
			mem, sent := useMemoryStore(t), make(chan string, 10)
			toSlack := func(_ context.Context, cfg *config.Config) []core.AlertProvider {
				return []core.AlertProvider{slackTargets{cfg.Alert.Slack.ChannelID, sent}}
			}
			alertSends.channelsOf = toSlack
			DrainSends(time.Hour)
			outcome := IngestIncidents("", alertsNamed("late", 1), &map[string]string{"slack_channel_id": "C2"}, nil)[0]
			if !outcome.Stored || outcome.NotifyStatus != "pending" || outcome.RoutingNotice != "" || len(sent) != 0 {
				t.Fatalf("outcome = %+v, want stored and pending", outcome)
			}
			next := newTestSender()
			next.tendEvery, next.settleFor, next.channelsOf = time.Millisecond, 0, toSlack
			alertSends = next
			ResumeSends(mem)
			t.Cleanup(func() { next.answer(); next.resuming.Wait() })
			eventually(t, "the next process sent it", func() bool { return statusCounts(t, mem)["sent"] == 1 })
			if channel := <-sent; channel != "C2" {
				t.Errorf("it went to %s, want C2", channel)
			}
		})
	}
}

// restartSends is a new process on the same storage. It looks for work often.
func restartSends(t *testing.T, saved storage.Provider) *alertSender {
	t.Helper()
	sender := newTestSender()
	sender.tendEvery, sender.settleFor = time.Millisecond, 0
	alertSends = sender
	ResumeSends(saved)
	t.Cleanup(func() { sender.answer(); sender.resuming.Wait() })
	return sender
}

// While a channel answers at once it gets few alerts at the same time; one
// that is slow gets more, up to the limit, and none of its targets takes all.
func TestSendLane_Limits(t *testing.T) {
	shortenLimit(t, slowSend, slowSend.get())
	for _, test := range []struct {
		name     string
		slow     time.Duration
		targets  []string
		slowOnes int
		want     int
	}{
		{"quick", time.Hour, []string{"a"}, 0, steadySends},
		{"slow, one target", time.Millisecond, []string{"a"}, maxSendsPerTarget, maxSendsPerTarget},
		{"slow, two targets", time.Millisecond, []string{"a", "b"}, maxSends, maxSends},
	} {
		t.Run(test.name, func(t *testing.T) {
			slowSend.set(test.slow)
			lane, hold := newSendLane(), make(chan struct{})
			var now, most, done atomic.Int32
			const perTarget = 40
			for _, target := range test.targets {
				for range perTarget {
					if !lane.add(&sendTask{targets: []string{target}, run: func() time.Duration {
						if n := now.Add(1); n > most.Load() {
							most.Store(n)
						}
						<-hold
						now.Add(-1)
						done.Add(1)
						return 0
					}}) {
						t.Fatal("the lane is full")
					}
				}
			}
			// Every send that will count as slow does, so no other one starts.
			eventually(t, "the lane is busy", func() bool {
				lane.mu.Lock()
				defer lane.mu.Unlock()
				return lane.slow == test.slowOnes
			})
			lane.mu.Lock()
			running := lane.running
			lane.mu.Unlock()
			if running != test.want {
				t.Fatalf("%d at once, want %d", running, test.want)
			}
			close(hold)
			eventually(t, "every alert was sent", func() bool { return int(done.Load()) == perTarget*len(test.targets) })
			if int(most.Load()) > test.want {
				t.Fatalf("%d at once, want at most %d", most.Load(), test.want)
			}
		})
	}
}

// What limits a recipient is where the alert goes, not what the request says:
// other parameters and targets that a list in the config leaves out change nothing.
func TestPrepare_RequestsForOneRecipientShareItsLimit(t *testing.T) {
	lark, teams := newFakeChat(t, false), newFakeChat(t, false)
	useChats(t, lark, teams)
	alert := &config.GetConfig().Alert
	alert.Lark.OtherWebhookURLs = map[string]string{"dev": lark.url + "/dev"}
	alert.Slack = config.SlackConfig{Enable: true, Token: "token", ChannelID: "C1", OtherChannelIDs: []string{"C2"}, TemplatePath: alert.Lark.TemplatePath}
	alert.Email = config.EmailConfig{Enable: true, SMTPHost: "127.0.0.1", SMTPPort: "1", Username: "from@example.com", Password: "secret",
		To: "ops@example.com, dev@example.com", OtherRecipients: []string{"qa@example.com"}, Subject: "alert", TemplatePath: alert.Lark.TemplatePath}

	targets := func(params map[string]string) map[string][]string {
		request := &intakeRequest{sender: alertSends, saved: storage.NewMemory(), params: &params, alerts: 1}
		delivery, err := request.prepare("", map[string]interface{}{"title": "alert"})
		if err != nil {
			t.Fatal(err)
		}
		byChannel := map[string][]string{onCallLane: delivery.onCallTargets}
		for i, channel := range delivery.channels {
			byChannel[channel] = delivery.targets[i]
		}
		return byChannel
	}
	byDefault := targets(nil)
	for channel, want := range map[string][]string{"slack": {"C1"}, "email": {"ops@example.com", "dev@example.com"}, "lark": {lark.url}, "msteams": {teams.url}} {
		if !slices.Equal(byDefault[channel], want) {
			t.Fatalf("%s goes to %v, want %v", channel, byDefault[channel], want)
		}
	}
	for _, params := range []map[string]string{
		{"email_subject": "one"}, {"email_subject": "two"}, {"x": "1"}, {"slack_channel_id": "unlisted"}, {"email_to": "someone@example.org"},
		{"msteams_other_power_url": "unlisted", "lark_other_webhook_url": "unlisted"}, {"awsim_other_response_plan": "unlisted"},
	} {
		if got := targets(params); !reflect.DeepEqual(got, byDefault) {
			t.Errorf("%v goes to %v, want the default %v", params, got, byDefault)
		}
	}
	listed := targets(map[string]string{"slack_channel_id": "C2", "lark_other_webhook_url": "dev", "email_to": "QA@example.com,ops@example.com"})
	if listed["slack"][0] != "C2" || listed["lark"][0] != lark.url+"/dev" || !slices.Equal(listed["email"], []string{"qa@example.com", "ops@example.com"}) {
		t.Errorf("listed targets = %v", listed)
	}
}

// One recipient that does not answer leaves room for the others, however the
// requests that go to it differ.
func TestIngestIncidents_SilentRecipientLeavesRoomForOthers(t *testing.T) {
	silent, good := newFakeChat(t, true), newFakeChat(t, false)
	useChats(t, silent, nil)
	config.GetConfig().Alert.Lark.OtherWebhookURLs = map[string]string{"dev": good.url}
	useMemoryStore(t)
	answerWithin = time.Millisecond
	for i := range 40 {
		IngestIncidents("", alertsNamed("silent", 1), &map[string]string{"email_subject": fmt.Sprint(i), "lark_other_webhook_url": fmt.Sprint("unlisted-", i)}, nil)
	}
	eventually(t, "the silent recipient has all it may have", func() bool { return silent.now.Load() == maxSendsPerTarget })
	IngestIncidents("", alertsNamed("good", 1), &map[string]string{"lark_other_webhook_url": "dev"}, nil)
	eventually(t, "the other recipient got its alert", func() bool { return good.got("good") == 1 })
	if held := silent.now.Load(); held != maxSendsPerTarget {
		t.Fatalf("the silent recipient has %d sends, want %d", held, maxSendsPerTarget)
	}
}

// An address that does not answer has the same limit in every combination.
func TestSendLane_EveryAddressOfASendCounts(t *testing.T) {
	shortenLimit(t, slowSend, time.Millisecond)
	lane, hold := newSendLane(), make(chan struct{})
	t.Cleanup(func() { close(hold) })
	for i := range 40 {
		lane.add(&sendTask{targets: []string{"dead", fmt.Sprint(i)}, run: func() time.Duration { <-hold; return 0 }})
	}
	eventually(t, "the address has all it may have", func() bool {
		lane.mu.Lock()
		defer lane.mu.Unlock()
		return lane.slow == maxSendsPerTarget
	})
	sent := make(chan struct{})
	lane.add(&sendTask{targets: []string{"other"}, run: func() time.Duration { close(sent); return 0 }})
	select {
	case <-sent:
	case <-time.After(hangGuard):
		t.Fatal("another address had to wait")
	}
}

// A send that panics is over: the next one gets its place.
func TestSendLane_PanicFreesThePlace(t *testing.T) {
	lane := newSendLane()
	var done atomic.Int32
	for range 3 * maxSends {
		lane.add(&sendTask{run: func() time.Duration { panic("boom") }, after: func() { done.Add(1) }})
	}
	eventually(t, "every task ran", func() bool { return done.Load() == 3*maxSends })
}
