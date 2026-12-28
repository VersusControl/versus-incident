package services

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// A stop waits for the sends that have started and stores their results. What
// has not started is left for the next start when a send may take longer than
// there is time, so it is neither cut off nor repeated.
func TestStop_FinishesWhatStartedAndStartsNoMore(t *testing.T) {
	chat := newFakeChat(t, true)
	useChats(t, chat, nil)
	mem := useMemoryStore(t)
	answerWithin = time.Millisecond
	const count = 3 * maxSendsPerTarget
	IngestIncidents("", alertsNamed("alert", count), nil, nil)
	eventually(t, "the channel has all it may have", func() bool { return chat.now.Load() == maxSendsPerTarget })

	// The stop has as long as one send may take, so none can start any more.
	stopped := make(chan struct{})
	go func() { defer close(stopped); DrainSends(time.Hour) }()
	eventually(t, "the stop has begun", alertSends.startsNoMore)
	select {
	case <-stopped:
		t.Fatal("it did not wait for the sends that had started")
	default:
	}
	chat.release()
	<-stopped
	if stored := statusCounts(t, mem); stored["sent"] != maxSendsPerTarget || stored["pending"] != count-maxSendsPerTarget {
		t.Fatalf("stored = %v, want %d sent and the others waiting", stored, maxSendsPerTarget)
	}
	restartSends(t, mem)
	eventually(t, "the next start sent the rest", func() bool { return statusCounts(t, mem)["sent"] == count })
	if got := chat.got("alert"); got != count {
		t.Fatalf("the channel got %d alerts, want each of the %d once", got, count)
	}
}

// A finding that no storage has can't be left to the next start and has no
// sender that repeats it, so it is sent for as long as there is time.
func TestStop_SendsWhatNobodyElseCan(t *testing.T) {
	chat := newFakeChat(t, true)
	useChats(t, chat, nil)
	SetStorage(nil)
	const count = 3 * maxSendsPerTarget
	for range count {
		go createIncident("", &map[string]interface{}{"title": "finding"}, incidentCreateOptions{SkipOnCall: true})
	}
	eventually(t, "a send started and the others wait", func() bool { return chat.now.Load() > 0 && activeAlerts() == count })
	stopped := make(chan struct{})
	go func() { defer close(stopped); DrainSends(time.Hour) }()
	eventually(t, "the stop has begun", alertSends.startsNoMore)
	chat.release()
	<-stopped
	if got := chat.got("finding"); got != count {
		t.Fatalf("the channel got %d of %d findings", got, count)
	}
}

// An alert stays with its process for longer than any send takes, so no other
// one sends it meanwhile.
func TestHoldFor_IsLongerThanAnySend(t *testing.T) {
	if longest := core.LongestSend(config.MaxSendTimeout); holdFor <= longest {
		t.Fatalf("an alert is held for %s and a send can take %s", holdFor, longest)
	}
}

// A stop starts no page it can't finish: the next process pages for a stored alert.
func TestStop_StartsNoPageItCannotFinish(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	d := takenAlert(t, saved)
	d.onCall = true
	past := time.Now().Add(-time.Second)
	alertSends.startsUntil.Store(&past)
	if d.beginPage() {
		t.Error("it starts a page")
	}
	d.mu.Lock()
	d.stored = false
	d.mu.Unlock()
	if !d.beginPage() {
		t.Error("nobody pages for an alert that is not stored")
	}
}

// A send that is counted first starts no more when that took the time it had. The
// alert is left to the next process, and is not counted for this send.
func TestStop_StartsNoSendAfterALongCount(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	d := takenAlert(t, saved)
	claimOne(t, saved, alertSends.hold())
	d.suspect, d.crashes, d.version = true, 1, 10
	past := time.Now().Add(-time.Second)
	counts := 0
	saved.on(func(call string) error {
		if call == "result" {
			counts++
			alertSends.startsUntil.Store(&past)
		}
		return nil
	})
	d.send(0)
	if counts != 1 || d.isClosed() || d.states[0].running || d.states[0].done {
		t.Fatalf("%d calls, want the count alone, and the alert is still here", counts)
	}
	saved.on(func(string) error { return nil })
	d.stop(time.Minute)
	if left := claimOne(t, saved, storage.DeliveryHold{Owner: "next", For: time.Minute}); left.Crashes != 1 || left.State.Channels[0].Done {
		t.Errorf("the next process gets %+v", left)
	}
}

// The time a send may take is all of it, the wait for its turn to be rendered
// included.
func TestStop_LeavesTimeForTheLongestSend(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	useHookStore(t)
	longest := core.LongestSend(config.GetConfig().Alert.SendLimit())
	began := time.Now()
	DrainSends(longest + 2*storeLimit.get())
	until := alertSends.startsUntil.Load()
	if until == nil || until.After(began.Add(storeLimit.get()+time.Since(began))) {
		t.Errorf("sends start until %s after the stop began", until.Sub(began))
	}
}

// A page that waited for the write that hands its alert over does not take the
// alert back: this process pages nobody any more, and the next one would have to
// wait until the hold is over. The same goes for an alert that is left to others
// while the process runs.
func TestPage_DoesNotTakeBackWhatIsLeftToOthers(t *testing.T) {
	past := time.Now().Add(-time.Second)
	for name, leave := range map[string]func(*testing.T, *alertDelivery){
		"handed over at a stop": func(_ *testing.T, d *alertDelivery) { d.stop(time.Minute) },
		"left while it runs": func(t *testing.T, d *alertDelivery) {
			d.mu.Lock()
			d.states[0].shelved, d.states[1].shelved, d.leaves = true, true, time.Now()
			d.sender.keptFor = 0
			d.mu.Unlock()
			if err := d.recordResult(); err != nil {
				t.Fatal(err)
			}
		},
		"no page starts any more": func(*testing.T, *alertDelivery) { alertSends.startsUntil.Store(&past) },
	} {
		t.Run(name, func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			saved := useHookStore(t)
			d := takenAlert(t, saved)
			taken := 0
			saved.on(func(call string) error {
				if call == "check" {
					taken++
				}
				return nil
			})
			d.recording <- struct{}{} // the write that leaves it is on its way
			d.mu.Lock()
			d.paging = name != "left while it runs" // there the page comes due during the write
			d.mu.Unlock()
			<-d.recording
			leave(t, d)
			if page, err := d.mayPage(storeLimit.get()); page || err != nil {
				t.Errorf("it pages %t, %v", page, err)
			}
			if taken != 0 {
				t.Error("it takes the alert back")
			}
			if name != "no page starts any more" {
				claimOne(t, saved, storage.DeliveryHold{Owner: "next", For: time.Minute})
			}
		})
	}
}

// A stop waits for the call that takes over alerts. Without that, nobody would
// know that this process has them, until its hold is over.
func TestStop_HandsOverWhatItWasJustGiven(t *testing.T) {
	chat := newFakeChat(t, false)
	useChats(t, chat, nil)
	saved := useHookStore(t)
	d := takenAlert(t, saved)
	alertSends.mu.Lock()
	delete(alertSends.active, d.key)
	alertSends.mu.Unlock()
	claiming, release := make(chan struct{}), make(chan struct{})
	saved.PendingDeliveryStore = slowClaims{saved.PendingDeliveryStore, saved.PendingDeliveryStore.(storage.DeliveryCounter), sync.OnceFunc(func() { close(claiming); <-release })}
	claimed := make(chan struct{})
	go func() { defer close(claimed); alertSends.claimLeft(saved, saved) }()
	<-claiming
	alertSends.answer()
	past := time.Now().Add(-time.Second)
	alertSends.startsUntil.Store(&past)
	end := time.Now().Add(time.Second)
	if alertSends.finishSending(end); time.Now().Before(end) {
		t.Error("the stop goes on while alerts are being taken over")
	}
	close(release)
	<-claimed
	alertSends.drain(time.Hour)
	claimOne(t, saved, storage.DeliveryHold{Owner: "next", For: time.Minute})
}

// slowClaims waits after it has taken the alerts.
type slowClaims struct {
	storage.PendingDeliveryStore
	storage.DeliveryCounter
	wait func()
}

func (s slowClaims) ClaimDeliveries(ctx context.Context, claim storage.DeliveryClaim) ([]*storage.PendingDelivery, error) {
	claimed, err := s.PendingDeliveryStore.ClaimDeliveries(ctx, claim)
	s.wait()
	return claimed, err
}

// What another process did can be learnt while the stop looks for pages.
func TestStop_LooksForPagesWhileOneIsLearnt(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	d := takenAlert(t, useHookStore(t))
	var both sync.WaitGroup
	both.Go(d.pageNow)
	both.Go(func() { d.learn(storage.DeliveryFact{ID: d.key, Paged: true}) })
	both.Wait()
	if !d.isPaged() {
		t.Error("the page of the other process is not known")
	}
}
