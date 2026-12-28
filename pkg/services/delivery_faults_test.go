package services

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// Each test here is one fault, with the processes and the clock of the
// simulation.

// withProcesses runs test with some processes on one memory store. The channels
// and on-call answer at once. Afterwards the rules of the simulation must hold.
func withProcesses(t *testing.T, count int, wait time.Duration, test func(w *simWorld)) {
	t.Helper()
	useSimulation(t)
	synctest.Test(t, func(t *testing.T) {
		w := newSimWorld(t, 1, newSimMemory())
		w.steady = true
		w.waits(wait)
		w.setServices(10*time.Millisecond, 10*time.Millisecond)
		for i := range count {
			w.start(fmt.Sprintf("p%d", i))
		}
		passTime(settleTime + time.Second)
		test(w)
		passTime(10 * time.Minute)
		w.check()
		for _, p := range w.alive() {
			w.stop(p)
		}
		passTime(time.Minute)
		for i, failed := range w.failed {
			if i < 5 {
				t.Error(failed)
			}
		}
		if t.Failed() {
			t.Log(strings.Join(w.log[:min(400, len(w.log))], "\n"))
		}
	})
}

// post sends count alerts of one request to p and returns them.
func (w *simWorld) post(p *simProcess, source, name string, count int) []*simAlert {
	var alerts []*simAlert
	var contents []map[string]interface{}
	for i := range count {
		a := newSimAlert(fmt.Sprintf("%s-%d", name, i))
		alerts, contents = append(alerts, a), append(contents, map[string]interface{}{"title": a.title})
		w.mu.Lock()
		w.alerts[a.title] = a
		w.mu.Unlock()
	}
	asked := time.Now()
	for i, outcome := range p.sender.ingest(p, source, "", contents, nil, nil) {
		w.answered(p, alerts[i], outcome, asked)
	}
	return alerts
}

func (w *simWorld) counts(alerts []*simAlert) (sent, paged, refused int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range alerts {
		if len(a.sends["lark"]) > 0 {
			sent++
		}
		if len(a.pages) > 0 {
			paged++
		}
		if !a.refused.IsZero() {
			refused++
		}
	}
	return sent, paged, refused
}

func (p *simProcess) slowDown(call string, by time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.slow == nil {
		p.slow = map[string]time.Duration{}
	}
	p.slow[call] = by
}

// A page that waits for its turn, or for an on-call service that takes long, is
// not taken over by another process.
func TestFault_SlowOnCallIsPagedOnceByTwoProcesses(t *testing.T) {
	withProcesses(t, 2, time.Minute, func(w *simWorld) {
		w.setServices(10*time.Millisecond, 8*time.Second)
		alerts := w.post(w.procs[0], "a", "alert", 30)
		passTime(5 * time.Minute)
		if _, paged, _ := w.counts(alerts); paged != len(alerts) {
			t.Errorf("paged for %d of %d", paged, len(alerts))
		}
	})
}

// During a flood the page of another source comes in time, also when its wait
// is in the storage only.
func TestFault_PageComesInTimeDuringAFlood(t *testing.T) {
	withProcesses(t, 1, time.Minute, func(w *simWorld) {
		p := w.procs[0]
		for i := range 2 {
			go w.post(p, "flood", fmt.Sprint("flood", i), 100)
		}
		passTime(30 * time.Second)
		w.setServices(8*time.Second, 10*time.Millisecond)
		go func() {
			for i := range 10 {
				go w.post(p, "flood", fmt.Sprint("more", i), 40)
				passTime(10 * time.Second)
			}
		}()
		quiet := w.post(p, "quiet", "quiet", 1)[0]
		passTime(time.Minute + 45*time.Second)
		if _, paged, _ := w.counts([]*simAlert{quiet}); paged != 1 {
			t.Error("nobody was paged for the quiet source")
		}
		w.setServices(10*time.Millisecond, 10*time.Millisecond)
	})
}

// While the storage is down, records of alerts that were sent make room for
// new alerts.
func TestFault_SentAlertsDoNotUseUpTheMemory(t *testing.T) {
	withProcesses(t, 1, 0, func(w *simWorld) {
		p := w.procs[0]
		p.sender.kept = newMemoryGate(40 * alertCost(map[string]interface{}{"title": "alert-0"}, 1))
		p.setLink(linkHangs)
		var alerts []*simAlert
		for i := range 100 {
			alerts = append(alerts, w.post(p, "a", fmt.Sprint("alert", i), 1)...)
		}
		if sent, paged, refused := w.counts(alerts); sent != len(alerts) || paged != len(alerts) || refused != 0 {
			t.Errorf("sent %d, paged %d, refused %d of %d", sent, paged, refused, len(alerts))
		}
		p.setLink(linkWorks)
		for _, a := range alerts { // the oldest are missing in the history
			a.lost = true
		}
	})
}

// A storage that lost its last writes, as after a failover, stops neither the
// alerts in work nor their pages.
func TestFault_StorageThatLostItsLastWritesLosesNoAlert(t *testing.T) {
	withProcesses(t, 2, time.Minute, func(w *simWorld) {
		w.setServices(4*time.Second, 10*time.Millisecond)
		at, restore := time.Now(), w.backend.snapshot()
		done := make(chan []*simAlert)
		go func() { done <- w.post(w.procs[0], "a", "alert", 30) }()
		passTime(2 * time.Second)
		w.failover(at, restore)
		alerts := <-done
		passTime(3 * time.Minute)
		if sent, paged, _ := w.counts(alerts); sent != len(alerts) || paged != len(alerts) {
			t.Errorf("sent %d and paged %d of %d", sent, paged, len(alerts))
		}
	})
}

// An alert whose sender was told to send it again is not sent or paged as well,
// also when its save came through after all.
func TestFault_RefusedAlertIsWithdrawn(t *testing.T) {
	withProcesses(t, 1, 0, func(w *simWorld) {
		p := w.procs[0]
		w.setServices(silent, 10*time.Millisecond)
		w.post(p, "a", "before", maxSends) // no place is free
		p.setLink(linkHangs)
		alerts := w.post(p, "a", "alert", 30)
		_, _, refused := w.counts(alerts)
		if refused == 0 {
			t.Fatal("every alert was accepted")
		}
		p.setLink(linkWorks)
		w.setServices(10*time.Millisecond, 10*time.Millisecond)
	})
}

// Results that take long to store do not keep a process from saying that it
// still works on its alerts.
func TestFault_SlowResultsDoNotLoseTheHold(t *testing.T) {
	withProcesses(t, 2, 0, func(w *simWorld) {
		w.procs[0].slowDown("record", time.Hour)
		w.post(w.procs[0], "a", "alert", 100)
		w.procs[0].slowDown("record", 4*time.Second)
		passTime(4 * time.Minute)
		w.procs[0].slowDown("record", 0)
	})
}

// The time in which a process ran and could not reach the storage does not make
// an alert too old to be sent.
func TestFault_LongOutageMakesNoAlertTooLate(t *testing.T) {
	withProcesses(t, 2, 0, func(w *simWorld) {
		w.setServices(silent, 10*time.Millisecond)
		go w.post(w.procs[0], "a", "alert", 30)
		passTime(time.Second)
		defer w.breaks()()
		w.kill(w.procs[0])
		w.procs[1].setLink(linkHangs)
		passTime(2 * time.Hour)
		w.setServices(10*time.Millisecond, 10*time.Millisecond)
		w.procs[1].setLink(linkWorks)
		passTime(5 * time.Minute)
		var alerts []*simAlert
		for i := range 30 {
			alerts = append(alerts, w.alertNamed(fmt.Sprint("alert-", i)))
		}
		if sent, _, _ := w.counts(alerts); sent != len(alerts) {
			t.Errorf("sent %d of %d", sent, len(alerts))
		}
	})
}

// A break of less than an hour makes no alert too late either, also when the
// storage did not work before it.
func TestFault_BreakOfLessThanAnHourMakesNoAlertTooLate(t *testing.T) {
	withProcesses(t, 1, 0, func(w *simWorld) {
		w.setServices(silent, 10*time.Millisecond)
		go w.post(w.procs[0], "a", "alert", 1)
		passTime(time.Second)
		defer w.breaks()()
		w.setLinks(linkHangs)
		w.kill(w.procs[0])
		w.start("blind")
		passTime(8 * time.Minute)
		w.kill(w.procs[1])
		w.setLinks(linkWorks)
		passTime(58 * time.Minute)
		w.setServices(10*time.Millisecond, 10*time.Millisecond)
		w.start("next")
		passTime(5 * time.Minute)
		if rec, err := w.backend.GetIncident(w.alertNamed("alert-0").id); err != nil || rec.NotifyStatus != "sent" || rec.OnCallError != "" {
			t.Errorf("the incident is %q, %q, %q (%v), want it sent and paged", rec.NotifyStatus, rec.NotifyError, rec.OnCallError, err)
		}
	})
}

// Even after a while without an answer the storage is asked once more right
// before the page: it may work again, and somebody may have acknowledged.
func TestFault_StorageIsAskedBeforeEveryPage(t *testing.T) {
	withProcesses(t, 1, time.Minute, func(w *simWorld) {
		p := w.procs[0]
		a := w.post(p, "a", "alert", 1)[0]
		passTime(20 * time.Second)
		p.slowDown("hold", time.Hour)
		p.slowDown("claim", time.Hour)
		if err := w.backend.UpdateIncidentAck(a.id, time.Now()); err != nil {
			t.Fatal(err)
		}
		a.acked, a.somebodyAcked = time.Now(), true
		passTime(35 * time.Second)
		if !p.sender.storage.isDown() {
			t.Fatal("the storage does not count as down, so this tests nothing")
		}
		passTime(2 * time.Minute)
		if _, paged, _ := w.counts([]*simAlert{a}); paged != 0 {
			t.Error("on-call was paged although the incident is acknowledged")
		}
		p.slowDown("hold", 0)
		p.slowDown("claim", 0)
	})
}

// One slow call is no outage: the next page still asks for an acknowledgement.
func TestFault_OneSlowCallStillAsksForTheAcknowledgement(t *testing.T) {
	withProcesses(t, 1, time.Minute, func(w *simWorld) {
		p := w.procs[0]
		a := w.post(p, "a", "alert", 1)[0]
		passTime(50 * time.Second)
		if err := p.UpdateIncidentAck(a.id, time.Now()); err != nil {
			t.Fatal(err)
		}
		a.acked = time.Now()
		p.slowDown("hold", time.Hour)
		p.slowDown("take", 6*time.Second)
		passTime(12 * time.Second)
		p.slowDown("take", 0)
		passTime(time.Minute)
		if len(a.pages) != 0 {
			t.Error("on-call was paged although somebody had acknowledged")
		}
	})
}

// A few asks without an answer are no outage either, while other calls work.
func TestFault_FewFailedAsksDoNotPageAnAcknowledgedAlert(t *testing.T) {
	withProcesses(t, 1, time.Minute, func(w *simWorld) {
		p := w.procs[0]
		a := w.post(p, "a", "alert", 1)[0]
		passTime(50 * time.Second)
		if err := p.UpdateIncidentAck(a.id, time.Now()); err != nil {
			t.Fatal(err)
		}
		a.acked = time.Now()
		p.slowDown("take", 6*time.Second)
		passTime(28 * time.Second)
		p.slowDown("take", 0)
		passTime(time.Minute)
		if len(a.pages) != 0 {
			t.Error("on-call was paged although somebody had acknowledged")
		}
	})
}

// Whatever decides whether to hold alerts back may take its time. That says
// nothing about the storage.
func TestFault_SlowDecisionIsNoOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		SetEmitInterceptor(func(map[string]interface{}, string) EmitDecision {
			passTime(5 * time.Second)
			return EmitDecision{Action: EmitSuppress}
		})
		defer func() {
			passTime(time.Minute)
			synctest.Wait() // the late decisions are over
			SetEmitInterceptor(nil)
		}()
		sender := &alertSender{}
		for range 10 {
			request := &intakeRequest{sender: sender, cfg: config.GetConfig(), readUntil: time.Now().Add(4 * time.Second)}
			if got := request.decide("", nil); got.Action != EmitProceed {
				t.Fatalf("the alert is held back: %+v", got)
			}
			if sender.storage.isDown() || sender.storage.settling(settleTime) {
				t.Fatal("the storage counts as down")
			}
		}
	})
}

// A page that is under way when the process stops is tried again by another
// one: twice is better than not at all.
func TestFault_PageInProgressAtShutdownIsHandedOver(t *testing.T) {
	withProcesses(t, 2, 0, func(w *simWorld) {
		w.setServices(10*time.Millisecond, time.Minute) // it never answers
		go w.post(w.procs[0], "a", "alert", 1)
		passTime(5 * time.Second)
		w.stop(w.procs[0])
		w.setServices(10*time.Millisecond, 10*time.Millisecond)
		passTime(20 * time.Second)
		a := w.alertNamed("alert-0")
		if len(a.pages) != 1 {
			t.Errorf("paged %d times by the other process, want once", len(a.pages))
		}
	})
}

// A save that came through without an answer is found when it is tried again,
// so nobody is told that the alert is not stored.
func TestFault_SaveWithoutAnAnswerCountsAsStored(t *testing.T) {
	useSimulation(t)
	saved := useHookStore(t)
	sender := newAlertSender()
	request := &intakeRequest{sender: sender, saved: saved, alerts: 2}
	var deliveries []*alertDelivery
	for i := range 2 {
		d, err := request.prepare("", map[string]interface{}{"title": fmt.Sprint("alert", i)})
		if err != nil {
			t.Fatal(err)
		}
		deliveries = append(deliveries, d)
	}
	if err := sender.saveDeliveries(saved, storeLimit.get(), deliveries); err != nil {
		t.Fatal(err)
	}
	if results := request.save(deliveries); slices.ContainsFunc(results, func(err error) bool { return err != nil }) {
		t.Fatalf("results = %v, want both stored", results)
	}
}

// Another notification of an incident has a delivery of its own, so it is
// finished after a crash as well, and it pages once with the first.
func TestFault_LaterNotificationHasItsOwnDelivery(t *testing.T) {
	useSimulation(t)
	mem := useMemoryStore(t)
	pending := mem.(storage.PendingDeliveryStore)
	previous := alertSends
	t.Cleanup(func() { alertSends = previous })
	alertSends = newAlertSender()
	var keys []string
	for i := range 2 {
		rec := &storage.IncidentRecord{ID: "incident", Title: "alert", Content: map[string]interface{}{"title": "alert"}}
		d := &alertDelivery{sender: alertSends, saved: mem, id: rec.ID, key: rec.ID, record: rec, onCall: true, waits: true, pageIn: time.Hour, pageFrom: time.Now(),
			finished: make(chan struct{}), recording: make(chan struct{}, 1)}
		d.addChannel("lark", nil)
		if err := saveFinding(d, rec, i > 0, false); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, d.key)
	}
	holders, err := pending.HoldDeliveries(t.Context(), alertSends.hold(), keys, nil)
	if err != nil || len(holders) != 2 {
		t.Fatalf("%v (%v), want a delivery for each of %q", holders, err, keys)
	}
}

// While the storage is silent, the pages of stored alerts wait for it. A new
// alert that could not be stored doesn't wait behind them: its sender would send
// it again, and the channels have it already.
func TestFault_DuePagesDoNotDelayAnUnstoredAlert(t *testing.T) {
	withProcesses(t, 1, time.Minute, func(w *simWorld) {
		p := w.procs[0]
		stored := w.post(p, "a", "stored", 100)
		passTime(50 * time.Second)
		defer w.breaks()()
		p.setLink(linkHangs)
		passTime(9 * time.Second)
		var news []*simAlert
		var senders sync.WaitGroup
		for i := range 60 {
			senders.Go(func() {
				alerts := w.post(p, "a", fmt.Sprintf("new-%d", i), 1)
				w.mu.Lock()
				defer w.mu.Unlock()
				news = append(news, alerts...)
			})
			passTime(500 * time.Millisecond)
		}
		senders.Wait()
		if sent, paged, refused := w.counts(news); sent != len(news) || paged != len(news) || refused != 0 {
			t.Errorf("of %d new alerts %d were sent, %d paged and %d refused", len(news), sent, paged, refused)
		}
		passTime(2 * time.Minute)
		if _, paged, _ := w.counts(stored); paged != len(stored) {
			t.Errorf("on-call was paged for %d of %d stored alerts during the outage", paged, len(stored))
		}
		for _, a := range slices.Concat(stored, news) {
			if len(a.pages) > 1 {
				t.Errorf("on-call was paged %d times for %s", len(a.pages), a.title)
			}
		}
		p.setLink(linkWorks)
	})
}

// A flood of new alerts that could not be stored doesn't keep the page of a
// stored one waiting until it ends.
func TestFault_UnstoredAlertsDoNotStarveADuePage(t *testing.T) {
	withProcesses(t, 1, time.Minute, func(w *simWorld) {
		p := w.procs[0]
		w.setServices(50*time.Millisecond, time.Second)
		stored := w.post(p, "a", "stored", 1)
		passTime(30 * time.Second)
		defer w.breaks()()
		p.setLink(linkHangs)
		var senders sync.WaitGroup
		for i := range 600 {
			senders.Go(func() { w.post(p, "a", fmt.Sprintf("new-%d", i), 1) })
			passTime(100 * time.Millisecond)
		}
		if _, paged, _ := w.counts(stored); paged != 1 {
			t.Errorf("on-call was not paged for the stored alert during the flood")
		}
		senders.Wait()
		p.setLink(linkWorks)
	})
}
