package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// allowWaiting sets how many alerts may wait. useChats restores it.
func allowWaiting(all, perSource int) {
	config.GetConfig().Alert.MaxWaitingAlerts, config.GetConfig().Alert.MaxWaitingAlertsPerSource = all, perSource
}

// numbered are alerts with titles that differ.
func numbered(word string, from, count int) []map[string]interface{} {
	alerts := make([]map[string]interface{}, count)
	for i := range alerts {
		alerts[i] = map[string]interface{}{"title": fmt.Sprintf("%s-%06d.", word, from+i)}
	}
	return alerts
}

// answersOf counts the alerts that were accepted, and those refused for lack of
// room. Any other answer fails the test.
func answersOf(t *testing.T, outcomes []IntakeOutcome) (accepted, refused int) {
	t.Helper()
	for _, outcome := range outcomes {
		switch {
		case outcome.Err == nil:
			accepted++
		case errors.Is(outcome.Err, ErrNoRoom):
			refused++
		default:
			t.Fatalf("answer = %+v", outcome)
		}
	}
	return accepted, refused
}

func placesTaken(room *storedRoom, source string) (own, total int) {
	room.mu.Lock()
	defer room.mu.Unlock()
	return room.takenLocked(source)
}

func TestStoredRoom_Limits(t *testing.T) {
	useChats(t, nil, nil)
	allowWaiting(1000, 200)
	room := newStoredRoom()
	if !room.take("a", 150) || room.take("a", 51) || !room.take("a", 50) {
		t.Fatal("a source has another limit than 200")
	}
	if own, total := placesTaken(room, "a"); own != 200 || total != 200 {
		t.Fatalf("%d of %d places, want 200 of 200: a refused request took some", own, total)
	}
	if !room.take("large", 700) {
		t.Fatal("an array above the limit of its source is refused although nothing of it waits")
	}
	if room.take("large", 1) {
		t.Fatal("the source with the large array gets more")
	}
	if !room.take("b", 60) || !room.take("b", 40) {
		t.Fatal("a source has less than 100 places while others use nearly all")
	}
	// All places are taken now. What is left are 100 for each source, for all
	// sources together up to the number for that.
	if room.take("b", 1) {
		t.Fatal("a source has more than 100 places when none are left")
	}
	forged := 0
	for room.take(fmt.Sprint("forged", forged), alwaysRoom) {
		if forged++; forged > extraRoom {
			t.Fatal("forged sources get places without end")
		}
	}
	if forged != extraRoom/alwaysRoom {
		t.Fatalf("%d sources got places, want %d", forged, extraRoom/alwaysRoom)
	}
}

// What others hold comes from the last count and what this process moved since.
// A count that fails changes nothing.
func TestStoredRoom_CountsWhatOthersHold(t *testing.T) {
	useChats(t, nil, nil)
	allowWaiting(1000, 200)
	room := newStoredRoom()
	want := func(when string, own int) {
		t.Helper()
		if got, _ := placesTaken(room, "a"); got != own {
			t.Fatalf("%s %d places are taken, want %d", when, got, own)
		}
	}
	room.add("a")
	room.startCount()
	room.endCount(map[string]int{"a": 150}, true)
	want("with others", 151)
	room.putBack("a")
	want("after leaving one there", 151)
	room.startCount()
	room.claimed("a") // the count may or may not have seen this
	room.endCount(map[string]int{"a": 151}, true)
	want("after a claim during the count", 150)
	room.add("a")
	want("with the claimed one", 151)
	room.startCount()
	room.endCount(nil, false)
	want("after a count that failed", 151)
	room.startCount()
	room.endCount(map[string]int{"a": 150}, true)
	want("with a new count", 151)
}

// The process looks at what others hold by itself, so a flood that they stored
// is refused here before anything is stored. Others are not.
func TestFloodInTheStorage_IsRefusedBeforeItIsStored(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	allowWaiting(1000, 100)
	saved := useHookStore(t)
	for i := range 100 {
		id := fmt.Sprint("theirs-", i)
		if err := saved.PendingDeliveryStore.AddIncidents(t.Context(), []*storage.IncidentRecord{{ID: id, CreatedAt: time.Now()}},
			[]*storage.PendingDelivery{{DeliveryRef: storage.DeliveryRef{ID: id, IncidentID: id}, Step: storage.StepSending, Queued: true, State: storage.DeliveryState{Share: shareOf("flood")}}},
			storage.DeliveryHold{Owner: "another", For: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
	alertSends.settleFor, alertSends.tendEvery = 0, time.Millisecond
	ResumeSends(saved)
	sender := alertSends
	t.Cleanup(func() { sender.answer(); sender.resuming.Wait() })
	eventually(t, "the alerts of the other process are counted", func() bool {
		own, _ := placesTaken(alertSends.room, shareOf("flood"))
		return own == 100
	})
	answerWithin = hangGuard
	var saves atomic.Int32
	saved.on(func(call string) error {
		if call == "save" {
			saves.Add(1)
		}
		return nil
	})
	if _, refused := answersOf(t, alertSends.ingest(saved, "flood", "", alertsNamed("alert", 1), nil, nil)); refused != 1 || saves.Load() != 0 {
		t.Fatalf("%d refused after %d saves, want the flood refused before", refused, saves.Load())
	}
	if accepted, _ := answersOf(t, alertSends.ingest(saved, "quiet", "", alertsNamed("alert", 1), nil, nil)); accepted != 1 {
		t.Fatal("another sender is refused too")
	}
}

// While the storage is down nothing is added to it, so its limit does not stop
// alerts that a channel takes.
func TestOutage_MoreAlertsThanTheLimitAreSent(t *testing.T) {
	chat := newFakeChat(t, false)
	useChats(t, chat, nil)
	allowWaiting(100, 100)
	answerWithin = hangGuard
	saved := useHookStore(t)
	alertSends.tendEvery = time.Millisecond
	saved.on(func(string) error { return errSim })
	for batch := range 10 {
		if accepted, _ := answersOf(t, alertSends.ingest(saved, "one", "", numbered("a", batch*50, 50), nil, nil)); accepted != 50 {
			t.Fatalf("batch %d: %d of 50 accepted", batch, accepted)
		}
	}
	if got := chat.got("a-"); got != 500 {
		t.Fatalf("the channel got %d of 500", got)
	}
	if own, _ := placesTaken(alertSends.room, shareOf("one")); own != 0 {
		t.Fatalf("%d places are taken by alerts that are not stored", own)
	}
	// The same while the places are taken by alerts from before the outage.
	for range 100 {
		alertSends.room.add(shareOf("one"))
	}
	alertSends.storage.mu.Lock()
	alertSends.storage.failingSince, alertSends.storage.failedAt = time.Now().Add(-2*blindAfter), time.Now()
	alertSends.storage.mu.Unlock()
	if accepted, _ := answersOf(t, alertSends.ingest(saved, "one", "", numbered("b", 0, 50), nil, nil)); accepted != 50 {
		t.Fatalf("%d of 50 accepted when no more could be stored", accepted)
	}
	saved.on(func(string) error { return nil })
}

// A request gets places for all its alerts or for none, so the sender that
// repeats it repeats nothing that was sent.
func TestArrayNearTheLimit_IsRefusedAsAWhole(t *testing.T) {
	chat := newFakeChat(t, true)
	useChats(t, chat, nil)
	allowWaiting(1000, 100)
	answerWithin = time.Millisecond
	saved := useHookStore(t)
	alertSends.tendEvery = time.Millisecond
	answersOf(t, alertSends.ingest(saved, "one", "", numbered("first", 0, 60), nil, nil))
	for try := range 3 {
		if accepted, refused := answersOf(t, alertSends.ingest(saved, "one", "", numbered("array", 0, 50), nil, nil)); accepted != 0 || refused != 50 {
			t.Fatalf("try %d: %d accepted and %d refused, want none and 50", try, accepted, refused)
		}
	}
	if recs, err := storedIncidents(saved.Provider); err != nil || len(recs) != 60 {
		t.Fatalf("%d incidents are stored (%v), want the first 60", len(recs), err)
	}
	chat.release()
	eventually(t, "the first alerts are sent and their places free", func() bool {
		own, _ := placesTaken(alertSends.room, shareOf("one"))
		return own == 0
	})
	answerWithin = hangGuard
	if accepted, _ := answersOf(t, alertSends.ingest(saved, "one", "", numbered("array", 0, 150), nil, nil)); accepted != 150 {
		t.Fatalf("%d of 150 accepted with nothing waiting", accepted)
	}
	for i := range 150 {
		if got := chat.got(fmt.Sprintf("array-%06d.", i)); got != 1 {
			t.Fatalf("alert %d arrived %d times", i, got)
		}
	}
}

// Alerts that were sent and wait for an acknowledgement take no place.
func TestAlertsThatWaitForTheirPage_TakeNoPlace(t *testing.T) {
	useWaitingOnCall(t, time.Hour)
	useChats(t, newFakeChat(t, false), nil)
	config.GetConfig().OnCall.Enable = true
	allowWaiting(100, 100)
	answerWithin = hangGuard
	saved := useHookStore(t)
	for batch := range 5 {
		if accepted, _ := answersOf(t, alertSends.ingest(saved, "one", "", numbered("a", batch*50, 50), nil, nil)); accepted != 50 {
			t.Fatalf("batch %d: %d of 50 accepted", batch, accepted)
		}
	}
	if waiting := activeAlerts(); waiting != 250 {
		t.Fatalf("%d alerts wait for their page, want 250", waiting)
	}
	for _, d := range alertSends.activeList() {
		d.lost()
	}
}

func TestParkedChannel_TakesNoPlace(t *testing.T) {
	d := &alertDelivery{sender: newAlertSender(), share: "one", stored: true, states: []sendState{{}, {done: true}}}
	change := func(to func(*sendState)) int {
		d.mu.Lock()
		to(&d.states[0])
		d.countPlaceLocked()
		d.mu.Unlock()
		own, _ := placesTaken(d.sender.room, "one")
		return own
	}
	if got := change(func(*sendState) {}); got != 1 {
		t.Fatalf("an alert that has to be sent takes %d places", got)
	}
	if got := change(func(s *sendState) { s.parked = true }); got != 0 {
		t.Fatalf("one whose settings can't be read takes %d places", got)
	}
	if got := change(func(s *sendState) { s.parked = false }); got != 1 {
		t.Fatalf("one whose settings can be read again takes %d places", got)
	}
	if got := change(func(s *sendState) { s.finish(nil) }); got != 0 {
		t.Fatalf("one that was sent takes %d places", got)
	}
}

// An alert that finds its queue full, or makes room there, stays in the storage
// as one that has to be sent, and gets its turn later.
func TestFullQueue_AlertsWaitInTheStorage(t *testing.T) {
	const alerts = 60
	chat := newFakeChat(t, true)
	useChats(t, chat, nil)
	saved := useHookStore(t)
	alertSends.lanePlaces, alertSends.settleFor, alertSends.keptFor, alertSends.tendEvery = 5, 0, 0, time.Millisecond
	answerWithin = time.Millisecond
	for i := range alerts {
		outcome := alertSends.ingest(saved, fmt.Sprint("sender", i%3), "", numbered("a", i, 1), nil, nil)[0]
		if outcome.Err != nil || !outcome.Stored || outcome.NotifyStatus != "pending" {
			t.Fatalf("alert %d: outcome = %+v, want stored and pending", i, outcome)
		}
	}
	eventually(t, "what has no place is left in the storage", func() bool { return activeAlerts() <= maxSends+5 })
	if counts := statusCounts(t, saved.Provider); counts["pending"] != alerts {
		t.Fatalf("stored = %v, want %d pending", counts, alerts)
	}
	if _, total := placesTaken(alertSends.room, ""); total != alerts {
		t.Fatalf("%d places are taken, want all %d", total, alerts)
	}
	chat.release()
	pending := saved.PendingDeliveryStore
	eventually(t, "every alert is sent", func() bool {
		alertSends.claimLeft(saved, pending)
		return statusCounts(t, saved.Provider)["sent"] == alerts
	})
	for i := range alerts {
		if got := chat.got(fmt.Sprintf("a-%06d.", i)); got != 1 {
			t.Errorf("alert %d arrived %d times", i, got)
		}
	}
	eventually(t, "every place is free", func() bool { _, total := placesTaken(alertSends.room, ""); return total == 0 })
}

// While the storage is down the alerts without a place can't be left there, so
// they get one here as soon as there is one.
func TestFullQueue_AlertsAreSentDuringAnOutage(t *testing.T) {
	chat := newFakeChat(t, true)
	useChats(t, chat, nil)
	saved := useHookStore(t)
	alertSends.lanePlaces = 2
	alertSends.tendEvery = time.Millisecond
	answerWithin = time.Millisecond
	for i := range maxSendsPerTarget {
		answersOf(t, alertSends.ingest(saved, "one", "", numbered("a", i, 1), nil, nil))
		eventually(t, "it is being sent", func() bool { return int(chat.now.Load()) == i+1 })
	}
	answersOf(t, alertSends.ingest(saved, "one", "", numbered("a", maxSendsPerTarget, 2), nil, nil))
	saved.on(func(call string) error {
		if call == "result" {
			return errSim
		}
		return nil
	})
	// These push the last two of the first sender out.
	answersOf(t, alertSends.ingest(saved, "two", "", numbered("b", 0, 1), nil, nil))
	eventually(t, "one waits without a place", func() bool {
		for _, d := range alertSends.activeList() {
			if d.isShelved() {
				return true
			}
		}
		return false
	})
	chat.release()
	eventually(t, "every alert arrives", func() bool { return chat.got("a-") == maxSendsPerTarget+2 && chat.got("b-") == 1 })
	saved.on(func(string) error { return nil })
}

// The page of an alert without a place in its queue goes out on time, and an
// on-call queue that is full keeps the page for later.
func TestFullQueue_PagesAreNotLost(t *testing.T) {
	useWaitingOnCall(t, time.Millisecond)
	chat := newFakeChat(t, true)
	useChats(t, chat, nil)
	config.GetConfig().OnCall.Enable = true
	saved := useHookStore(t)
	alertSends.lanePlaces, alertSends.settleFor, alertSends.keptFor, alertSends.tendEvery = 3, 0, 0, time.Millisecond
	answerWithin = time.Millisecond
	var paged atomic.Int32
	hold := make(chan struct{})
	alertSends.page = func(context.Context, string, config.OnCallConfig) error {
		<-hold
		paged.Add(1)
		return nil
	}
	const alerts = 40
	answersOf(t, alertSends.ingest(saved, "one", "", numbered("a", 0, alerts), nil, nil))
	eventually(t, "pages without a place are left in the storage", func() bool { return activeAlerts() < alerts })
	close(hold)
	pending := saved.PendingDeliveryStore
	eventually(t, "every alert is paged", func() bool {
		alertSends.claimLeft(saved, pending)
		return paged.Load() == alerts
	})
	chat.release()
	eventually(t, "every alert is sent", func() bool {
		alertSends.claimLeft(saved, pending)
		return statusCounts(t, saved.Provider)["sent"] == alerts
	})
	if paged.Load() != alerts {
		t.Fatalf("%d pages for %d alerts", paged.Load(), alerts)
	}
}

// New alerts use only their own calls. When those are all in use the sender has
// to send again, and nothing is sent, paged or kept from its storage.
func TestManyNewAlerts_LeaveOtherCallsAlone(t *testing.T) {
	useWaitingOnCall(t, time.Hour)
	chat := newFakeChat(t, false)
	useChats(t, chat, nil)
	config.GetConfig().OnCall.Enable = true
	shorten(t, &maxStoreCalls[newCalls], 1)
	saved := useHookStore(t)
	release := saved.hang(t, "save")
	answerWithin = hangGuard
	shortenLimit(t, storeLimit, hangGuard)
	var paged atomic.Int32
	alertSends.page = func(context.Context, string, config.OnCallConfig) error { paged.Add(1); return nil }
	first := make(chan []IntakeOutcome, 1)
	go func() { first <- alertSends.ingest(saved, "one", "", alertsNamed("first", 1), nil, nil) }()
	eventually(t, "the first save runs", func() bool { return alertSends.storage.running() == 1 })
	if _, refused := answersOf(t, alertSends.ingest(saved, "two", "", alertsNamed("second", 1), nil, nil)); refused != 1 {
		t.Fatal("an alert without a turn at the storage is accepted")
	}
	if chat.got("second") != 0 || paged.Load() != 0 {
		t.Fatalf("the refused alert was sent %d times and paged %d times", chat.got("second"), paged.Load())
	}
	for _, in := range []callLane{urgentCalls, workCalls} {
		if err := alertSends.storage.doIn(in, hangGuard, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("a call of kind %d gets no turn: %v", in, err)
		}
	}
	if alertSends.storage.isDown() {
		t.Fatal("a storage with many calls counts as down")
	}
	release()
	if accepted, _ := answersOf(t, <-first); accepted != 1 {
		t.Fatal("the first alert is refused")
	}
	for _, d := range alertSends.activeList() {
		d.lost()
	}
}

// A renewal says who has each alert. What the storage lost is stored again, and
// what another process took is left to it.
func TestRenewal_LearnsWhoHasTheAlerts(t *testing.T) {
	chat := newFakeChat(t, true)
	useChats(t, chat, nil)
	saved := useHookStore(t)
	answerWithin = time.Millisecond
	outcomes := alertSends.ingest(saved, "one", "", numbered("a", 0, 2), nil, nil)
	answersOf(t, outcomes)
	lost, taken := outcomes[0].IncidentID, outcomes[1].IncidentID
	pending := saved.PendingDeliveryStore
	if err := pending.WithdrawIncidents(t.Context(), alertSends.owner, []string{lost}); err != nil {
		t.Fatal(err)
	}
	if _, err := pending.HoldDeliveries(t.Context(), storage.DeliveryHold{Owner: alertSends.owner}, []string{taken}, nil); err != nil {
		t.Fatal(err)
	}
	if claimed, err := pending.ClaimDeliveries(t.Context(), storage.DeliveryClaim{Hold: storage.DeliveryHold{Owner: "another", For: time.Hour}, Sends: 5, GiveUpAfter: time.Hour}); err != nil || len(claimed) != 1 {
		t.Fatalf("another process claimed %d alerts (%v), want 1", len(claimed), err)
	}
	alertSends.holdEvery = 0
	if !alertSends.holdAll() {
		t.Fatal("the renewal had no answer")
	}
	if alertSends.activeOf(taken) != nil {
		t.Error("the alert another process has is still in work here")
	}
	if own, _ := placesTaken(alertSends.room, shareOf("one")); own != 1 {
		t.Errorf("%d places are taken, want the one of the alert that is left", own)
	}
	alertSends.settle()
	if rec, err := saved.Provider.GetIncident(lost); err != nil || !strings.Contains(rec.Title, "a-000000") {
		t.Errorf("the alert the storage lost is not back: %+v, %v", rec, err)
	}
}

// One failed read of the settings changes nothing, and when they were never
// read no alert is resolved on its own.
func TestUnreadIntakeSettings_NothingIsResolved(t *testing.T) {
	for _, readBefore := range []bool{true, false} {
		useChats(t, newFakeChat(t, false), nil)
		saved := useHookStore(t)
		answerWithin = hangGuard
		previous := lastSettings.Swap(nil)
		t.Cleanup(func() { lastSettings.Store(previous) })
		if readBefore {
			if err := SaveIntakeSettings(saved, IntakeSettings{}); err != nil {
				t.Fatal(err)
			}
			alertSends.readIntakeSettings(saved)
		}
		saved.on(func(call string) error {
			if call == "settings" {
				return errSim
			}
			return nil
		})
		outcome := IngestIncident("", &map[string]interface{}{"title": "alert"})
		if rec := incidentNow(t, saved.Provider, outcome.IncidentID); rec.Resolved {
			t.Fatalf("read before: %v; the incident is resolved although the settings are not known to say so", readBefore)
		}
	}
}

func TestLoadIntakeSettings_UnreadableIsAnError(t *testing.T) {
	saved := storage.NewMemory()
	if err := saved.WriteBlob(IntakeSettingsBlobName, []byte("{")); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadIntakeSettings(saved); err == nil || got.AutoResolveWebhook {
		t.Fatalf("settings = %+v, %v; want an error", got, err)
	}
}

// The name of a source needs the key of the deployment, so the addresses can't
// be found by trying all of them.
func TestShareOf_NeedsTheKeyOfTheDeployment(t *testing.T) {
	previous := ackSigningKey.Load()
	t.Cleanup(func() { ackSigningKey.Store(previous) })
	with := func(key string) string {
		value := []byte(key)
		ackSigningKey.Store(&value)
		return shareOf("10.0.0.7")
	}
	first := with("first key of a deployment 0123456789")
	if with("first key of a deployment 0123456789") != first {
		t.Error("two processes with one key name a source differently")
	}
	if with("other key of a deployment 0123456789") == first {
		t.Error("the name does not depend on the key")
	}
	ackSigningKey.Store(nil)
	if own := shareOf("10.0.0.7"); own == first || own != shareOf("10.0.0.7") || own == shareOf("10.0.0.8") {
		t.Error("without the key of the deployment the names are not those of this process")
	}
	if shareOf("") != "" {
		t.Error("no source has a name")
	}
}

// An alert whose save had no answer may be in the storage, so it takes a place
// until it is sent. One that the storage refuses for good takes none.
func TestCountPlace_AfterASaveWithoutAnAnswer(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	d := missingAlerts(t, saved, 1)[0]
	taken := func() int {
		own, _ := placesTaken(alertSends.room, d.share)
		return own
	}
	before := taken()
	d.triesToSave()
	d.stores(errStoreSlow)
	if taken() != before+1 {
		t.Fatalf("%d places are taken, want %d", taken(), before+1)
	}
	d.mu.Lock()
	d.unstorable = true
	d.countPlaceLocked()
	d.mu.Unlock()
	if taken() != before {
		t.Fatalf("%d places are taken by an alert that can't be stored, want %d", taken(), before)
	}
}

// A count that is still used because no newer one came refuses only what it has
// no room for.
func TestStoredRoom_AnOldCountRefusesOnlyAtTheLimit(t *testing.T) {
	useChats(t, nil, nil)
	allowWaiting(1000, 200)
	room := newStoredRoom()
	room.startCount()
	room.endCount(map[string]int{"a": 197}, true)
	room.startCount()
	room.endCount(nil, false)
	if !room.take("a", 3) || !room.take("b", 200) {
		t.Fatal("refused below the limit")
	}
	if room.take("a", 1) {
		t.Fatal("accepted above the limit")
	}
	room.startCount()
	room.endCount(map[string]int{}, true)
	if !room.take("a", 1) {
		t.Fatal("refused although the new count has room")
	}
}

// Right after a start the alerts of others were not counted yet, so the first
// request counts them before it is let in, once.
func TestFloodInTheStorage_IsRefusedByTheFirstRequest(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	allowWaiting(1000, 100)
	saved := useHookStore(t)
	for i := range 100 {
		id := fmt.Sprint("theirs-", i)
		if err := saved.PendingDeliveryStore.AddIncidents(t.Context(), []*storage.IncidentRecord{{ID: id, CreatedAt: time.Now()}},
			[]*storage.PendingDelivery{{DeliveryRef: storage.DeliveryRef{ID: id, IncidentID: id}, Step: storage.StepSending, Queued: true, State: storage.DeliveryState{Share: shareOf("flood")}}},
			storage.DeliveryHold{Owner: "another", For: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
	answerWithin = hangGuard
	if _, refused := answersOf(t, alertSends.ingest(saved, "flood", "", alertsNamed("alert", 1), nil, nil)); refused != 1 {
		t.Fatal("the first alert is let in although the source has all its places")
	}
	if _, refused := answersOf(t, alertSends.ingest(saved, "quiet", "", alertsNamed("alert", 1), nil, nil)); refused != 0 {
		t.Fatal("another source is refused")
	}
}

// A count that hangs keeps no new alert waiting, once there was one.
func TestCountFirst_DoesNotWaitForALaterCount(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.countFirst(saved)
	alertSends.counting <- struct{}{} // a count that runs
	defer func() { <-alertSends.counting }()
	passed := make(chan struct{})
	go func() { defer close(passed); alertSends.countFirst(saved) }()
	select {
	case <-passed:
	case <-time.After(hangGuard):
		t.Fatal("it waits for the count")
	}
}

func waitingMemoryHeld() (all, sources int64) {
	w := alertSends.waiting
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.held, int64(len(w.of))
}

// What alerts take while they wait is counted until they end, whichever way that
// is, and less once they keep only what finds them in the storage.
func TestWaitingMemory_IsGivenBack(t *testing.T) {
	chat := newFakeChat(t, true)
	useChats(t, chat, nil)
	saved := useHookStore(t)
	alertSends.lanePlaces, answerWithin = 5, time.Millisecond
	config.GetConfig().Alert.Slack.OtherChannelIDs = []string{"C2"}
	params := map[string]string{"email_subject": strings.Repeat("x", 1000), "slack_channel_id": "stranger"}
	outcomes := IngestIncidentsFrom("a", "", alertsNamed("alert", 20), &params, nil)
	held, sources := waitingMemoryHeld()
	if held < 20*deliveryBytes || sources != 1 {
		t.Fatalf("%d bytes of %d sources for 20 alerts", held, sources)
	}
	shelved := 0
	for _, d := range alertSends.activeList() {
		if d.isShelved() {
			shelved++
			if _, kept := (*d.paramsNow())["slack_channel_id"]; kept || d.weight() > deliveryBytes+2*paramsBytes+1000 {
				t.Errorf("one that waits in the storage keeps %d bytes and %v", d.weight(), *d.paramsNow())
			}
		}
	}
	if shelved == 0 {
		t.Fatal("none waits in the storage")
	}
	chat.release()
	eventually(t, "all are sent", func() bool {
		alertSends.addMissing()
		return statusCounts(t, saved)["sent"] == len(outcomes) && activeAlerts() == 0
	})
	if held, sources := waitingMemoryHeld(); held != 0 || sources != 0 {
		t.Errorf("%d bytes of %d sources are still counted", held, sources)
	}
}

// When there is no memory for what alerts take while they wait, a request is
// refused as a whole with the same answer as when too many wait, and stores
// nothing. A source with little in work still gets some.
func TestWaitingMemory_RefusesWhenItIsFull(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.waiting.change("others", waitingMemory-10*deliveryBytes)
	answerWithin = hangGuard
	const many = alwaysMemory/deliveryBytes + 1
	deliveryWarnings.Forget("waiting memory")
	logged := captureLogText(t)
	outcomes := alertSends.ingest(saved, "flood", "", alertsNamed("alert", many), nil, nil)
	// The sender and the log hear that it is the memory, and not how many wait.
	if err := outcomes[0].Err; !errors.Is(err, ErrNoRoom) || !strings.Contains(err.Error(), "memory") {
		t.Errorf("the sender is told %v", err)
	}
	if text := logged.String(); !strings.Contains(text, "memory they may have (96 MB)") || strings.Contains(text, "max_waiting_alerts") {
		t.Errorf("logged %q", text)
	}
	if accepted, refused := answersOf(t, outcomes); refused != many || accepted != 0 {
		t.Fatalf("%d are let in and %d refused", accepted, refused)
	}
	if counts := statusCounts(t, saved); len(counts) != 0 {
		t.Errorf("stored %v of a refused request", counts)
	}
	if _, refused := answersOf(t, alertSends.ingest(saved, "quiet", "", alertsNamed("alert", 20), nil, nil)); refused != 0 {
		t.Error("a quiet source is refused")
	}
	alertSends.waiting.change("others", extraMemory)
	if _, refused := answersOf(t, alertSends.ingest(saved, "quiet", "", alertsNamed("alert", 20), nil, nil)); refused != 20 {
		t.Error("there is no end to what quiet sources get")
	}
}

// A sender that has to send an alert again is told why: the reasons need different
// things from whoever runs Versus. None of them tells how Versus works inside, and
// the log has the reason too.
func TestRefusedAlert_IsToldTheReason(t *testing.T) {
	for _, c := range []struct {
		name   string
		reason error
		logged string
		full   func(t *testing.T, saved *hookStore)
	}{
		{"too many wait", ErrNoRoom, "alerts of one sender", func(t *testing.T, saved *hookStore) {
			allowWaiting(100, 100)
			alertSends.room.held["sender"], alertSends.room.held["others"] = 100, extraRoom
		}},
		{"no memory", errNoMemory, "all the memory", func(t *testing.T, saved *hookStore) {
			alertSends.waiting.change("others", waitingMemory+extraMemory)
		}},
		{"a storage that can't keep up", errTooFast, "than the storage takes", func(t *testing.T, saved *hookStore) {
			lane := alertSends.storage.lane(newCalls)
			for range cap(lane) {
				lane <- struct{}{}
			}
			t.Cleanup(func() {
				for range cap(lane) {
					<-lane
				}
			})
		}},
		{"full queues and no storage", errNotStored, "wait for the channels", func(t *testing.T, saved *hookStore) {
			alertSends.lanePlaces = 0
			saved.on(func(call string) error {
				if call == "save" {
					return errors.New("connection refused to db.internal")
				}
				return nil
			})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			saved := useHookStore(t)
			alertSends.countFirst(saved)
			c.full(t, saved)
			for _, key := range []string{"room", "waiting memory", "busy", "queues"} {
				deliveryWarnings.Forget(key)
			}
			logged := captureLogText(t)
			outcomes := alertSends.ingest(saved, "sender", "", alertsNamed("alert", 1), nil, nil)
			if err := outcomes[0].Err; err == nil || err.Error() != c.reason.Error() || !errors.Is(err, ErrNoRoom) {
				t.Errorf("the sender is told %v, want %v", err, c.reason)
			}
			if !strings.Contains(logged.String(), c.logged) {
				t.Errorf("logged %q", logged.String())
			}
		})
	}
}
