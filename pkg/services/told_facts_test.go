package services

import (
	"context"
	"errors"
	"fmt"
	"github.com/VersusControl/versus-incident/pkg/config"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// takenAlert is an alert in work with two channels and a page, which another
// process has taken over and then stopped working on.
func takenAlert(t *testing.T, saved *hookStore) *alertDelivery {
	t.Helper()
	alertSends.tendEvery, alertSends.settleFor = time.Hour, 0 // the test does the work
	d := missingAlerts(t, saved, 1)[0]
	d.channels, d.targets, d.states = []string{"lark", "msteams"}, make([][]string, 2), make([]sendState, 2)
	d.providers = make([]core.AlertProvider, 2)
	d.pending, d.onCall, d.waits, d.pageIn, d.pageFrom = saved, true, true, time.Hour, time.Now()
	left := d.leftLocked()
	err := saved.PendingDeliveryStore.AddIncidents(t.Context(), []*storage.IncidentRecord{d.record}, []*storage.PendingDelivery{left}, storage.DeliveryHold{Owner: "gone", For: -time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	d.stored, d.unsettledAt = true, time.Time{}
	return d
}

// leftOf is what another process would still do for the alert.
func leftOf(t *testing.T, saved *hookStore) *storage.PendingDelivery {
	t.Helper()
	return claimOne(t, saved, storage.DeliveryHold{Owner: "next", For: -time.Minute})
}

func claimOne(t *testing.T, saved *hookStore, hold storage.DeliveryHold) *storage.PendingDelivery {
	t.Helper()
	claimed, err := saved.PendingDeliveryStore.ClaimDeliveries(t.Context(), storage.DeliveryClaim{Hold: hold, Pages: 10, Sends: 10, GiveUpAfter: time.Hour})
	if err != nil || len(claimed) != 1 {
		t.Fatalf("%d are left to do, %v", len(claimed), err)
	}
	return claimed[0]
}

// A process that lost its alert to another still says what it did for it, also
// what was under way then and also when the storage does not answer at first.
func TestLostAlert_WhatWasSentIsKept(t *testing.T) {
	noAnswer := errors.New("no answer")
	for name, loses := range map[string]func(t *testing.T, d *alertDelivery, saved *hookStore){
		"a renewal says so": func(t *testing.T, d *alertDelivery, saved *hookStore) {
			d.heldBy(storage.HeldByAnother, time.Now().Add(time.Hour))
		},
		"a result is refused": func(t *testing.T, d *alertDelivery, saved *hookStore) {
			if err := d.recordResult(); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			saved := useHookStore(t)
			d := takenAlert(t, saved)
			if _, ok := d.begin(1); !ok || !d.beginPage() {
				t.Fatal("it can't be sent")
			}
			d.states[0].finish(nil)
			d.putOff()
			alertSends.tendEvery = time.Millisecond
			var refused atomic.Bool
			loses(t, d, saved)
			saved.on(func(string) error { refused.Store(true); return noAnswer })
			if !d.isClosed() {
				t.Fatal("it goes on with the alert of another process")
			}
			d.sent(1, "", nil)
			eventually(t, "a call without an answer", refused.Load)
			saved.on(func(string) error { return nil })
			eventually(t, "the storage was told", func() bool { return len(alertSends.untoldNow()) == 0 })
			if left := leftOf(t, saved); !left.State.Channels[0].Done || !left.State.Channels[1].Done || left.State.ToldPaged {
				t.Errorf("another process would do %+v, want only the page", left)
			}
		})
	}
}

// What was sent goes to the storage in one call before the results, so another
// process repeats nothing while those are written one by one.
func TestResults_WhatWasSentIsToldFirst(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	alerts := missingAlerts(t, saved, 3*maxWriting)
	for _, d := range alerts {
		d.channels, d.targets, d.states = []string{"lark", "msteams"}, make([][]string, 2), make([]sendState, 2)
		if err := saved.PendingDeliveryStore.AddIncidents(t.Context(), []*storage.IncidentRecord{d.record}, []*storage.PendingDelivery{d.leftLocked()}, alertSends.hold()); err != nil {
			t.Fatal(err)
		}
		d.stored, d.pending = true, saved
		d.states[0].finish(nil)
	}
	saved.on(func(call string) error {
		if call == "result" {
			return errStoreSlow
		}
		return nil
	})
	alertSends.settle()
	if len(alertSends.toTell) == 0 {
		t.Fatal("the storage is not told at once")
	}
	if err := alertSends.tellAll(time.Minute); err != nil {
		t.Fatal(err)
	}
	claimed, err := saved.PendingDeliveryStore.ClaimDeliveries(t.Context(), storage.DeliveryClaim{Hold: storage.DeliveryHold{Owner: "next", For: time.Minute}, Sends: 1000, GiveUpAfter: time.Hour})
	if err != nil || len(claimed) != 0 {
		t.Fatalf("another process gets %d alerts in work, %v", len(claimed), err)
	}
	if _, err := saved.PendingDeliveryStore.HoldDeliveries(t.Context(), storage.DeliveryHold{Owner: alertSends.owner, For: -time.Minute}, keysOf(alerts), nil); err != nil {
		t.Fatal(err)
	}
	claimed, err = saved.PendingDeliveryStore.ClaimDeliveries(t.Context(), storage.DeliveryClaim{Hold: storage.DeliveryHold{Owner: "next", For: time.Minute}, Sends: 1000, GiveUpAfter: time.Hour})
	if err != nil || len(claimed) != len(alerts) {
		t.Fatalf("%d of %d are claimed, %v", len(claimed), len(alerts), err)
	}
	for _, left := range claimed {
		if !left.State.Channels[0].Done || left.State.Channels[1].Done {
			t.Fatalf("another process would do %+v, want only the second channel", left)
		}
	}
}

func keysOf(alerts []*alertDelivery) (keys []string) {
	for _, d := range alerts {
		keys = append(keys, d.key)
	}
	return keys
}

// A process that has the alert takes over what another one did for it.
func TestResult_TakesOverWhatAnotherProcessDid(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	d := takenAlert(t, saved)
	hold := storage.DeliveryHold{Owner: "gone", For: -time.Minute}
	hold.Facts = []storage.DeliveryFact{{ID: d.key, Sent: []string{"lark", "email"}, Paged: true}}
	if _, err := saved.PendingDeliveryStore.HoldDeliveries(t.Context(), hold, nil, nil); err != nil {
		t.Fatal(err)
	}
	claimed, err := saved.PendingDeliveryStore.ClaimDeliveries(t.Context(), storage.DeliveryClaim{Hold: alertSends.hold(), Sends: 10, GiveUpAfter: time.Hour})
	if err != nil || len(claimed) != 1 {
		t.Fatalf("%d claimed, %v", len(claimed), err)
	}
	d.suspect, d.version = true, 10 // so the next send is written before it starts
	if _, ok := d.begin(0); !ok || d.markSend(0) {
		t.Fatal("it sends what another process sent")
	}
	d.states[1].finish(nil)
	if err := d.recordResult(); err != nil {
		t.Fatal(err)
	}
	rec, err := saved.GetIncident(d.id)
	if err != nil || rec.NotifyStatus != "sent" || len(rec.ChannelsNotified) != 3 || !rec.OnCallTriggered {
		t.Fatalf("the incident says %+v, %v", rec, err)
	}
}

// A resumed alert whose page was made has it on its incident, and no second one.
func TestResume_PageThatWasMadeIsNotRepeated(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	pages := useWaitingOnCall(t, 0)
	d := takenAlert(t, saved)
	hold := storage.DeliveryHold{Owner: "gone", For: -time.Minute}
	hold.Facts = []storage.DeliveryFact{{ID: d.key, Sent: []string{"lark", "msteams"}, Paged: true}}
	if _, err := saved.PendingDeliveryStore.HoldDeliveries(t.Context(), hold, nil, nil); err != nil {
		t.Fatal(err)
	}
	restartSends(t, saved)
	eventually(t, "the result is written", func() bool {
		rec, err := saved.GetIncident(d.id)
		return err == nil && rec.NotifyStatus == "sent" && rec.OnCallTriggered
	})
	if got := pages.calls.Load(); got != 0 {
		t.Errorf("on-call was paged %d more times", got)
	}
}

// A refused alert that another process had since then is an alert like any other:
// that may have sent it, and somebody may have acknowledged it. So it is neither
// removed nor taken from there, also when nobody has it while it waits for its
// page, and this process goes on with it when the other one is gone.
func TestRefusedAlert_IsLeftAloneOnceAnotherProcessHadIt(t *testing.T) {
	for _, learnt := range []bool{false, true} {
		t.Run(fmt.Sprint("learnt by renewing ", learnt), func(t *testing.T) {
			chat := newFakeChat(t, false)
			useChats(t, chat, nil)
			saved := useHookStore(t)
			alertSends.tendEvery, alertSends.settleFor = time.Hour, 0
			pending, page := saved.PendingDeliveryStore, time.Hour
			ref := storage.DeliveryRef{ID: "refused", IncidentID: "refused"}
			left := &storage.PendingDelivery{DeliveryRef: ref, OrgID: "default", Step: storage.StepSending, PageIn: &page, State: storage.DeliveryState{Channels: []storage.DeliveryChannel{{Name: "lark"}}}}
			rec := &storage.IncidentRecord{ID: ref.ID, Title: ref.ID, CreatedAt: time.Now(), NotifyStatus: "pending"}
			if err := pending.AddIncidents(t.Context(), []*storage.IncidentRecord{rec}, []*storage.PendingDelivery{left}, storage.DeliveryHold{Owner: alertSends.owner}); err != nil {
				t.Fatal(err)
			}
			other := storage.DeliveryHold{Owner: "other", For: time.Hour}
			got, err := pending.ClaimDeliveries(t.Context(), storage.DeliveryClaim{Hold: other, Pages: 1, Sends: 1})
			if err != nil || len(got) != 1 {
				t.Fatalf("claimed %d: %v", len(got), err)
			}
			left.Step, left.Version = storage.StepWaiting, 1
			left.State.Channels[0].Done = true
			sent := storage.IncidentDelivery{Channels: &storage.ChannelDelivery{Enabled: []string{"lark"}, Notified: []string{"lark"}, Status: "sent"}}
			if err := pending.RecordDelivery(t.Context(), ref, sent, left, other); err != nil {
				t.Fatal(err)
			}
			alertSends.mu.Lock()
			alertSends.withdrawn[ref.ID] = withdrawal{from: saved, at: time.Now().Add(-2 * holdFor)}
			alertSends.mu.Unlock()
			if learnt {
				if !alertSends.holdAll() {
					t.Fatal("the storage did not answer")
				}
				if alertSends.isWithdrawn(ref.ID) {
					t.Error("it is still to be removed")
				}
			}
			if err := alertSends.removeWithdrawn(time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			if _, err := saved.GetIncident(ref.ID); err != nil {
				t.Fatalf("the incident that another process sent: %v", err)
			}
			if holders, err := pending.HoldDeliveries(t.Context(), other, []string{ref.ID}, nil); err != nil || holders[ref.ID] != storage.HeldUntilPage {
				t.Fatalf("it does not wait for its page any more: %v (%v)", holders, err)
			}
			// The page comes due, and its process is gone.
			if _, err := pending.HoldDeliveries(t.Context(), storage.DeliveryHold{Owner: "other", For: -time.Minute}, []string{ref.ID}, []string{ref.ID}); err != nil {
				t.Fatal(err)
			}
			alertSends.claimLeft(saved, saved)
			if alertSends.isWithdrawn(ref.ID) {
				t.Error("it is still to be removed")
			}
			if d := alertSends.activeOf(ref.ID); d == nil {
				if rec, err := saved.GetIncident(ref.ID); err != nil || rec.NotifyStatus != "sent" {
					t.Errorf("nobody went on with it: %+v (%v)", rec, err)
				}
			}
			eventually(t, "its page has had its turn", func() bool {
				d := alertSends.activeOf(ref.ID)
				return d == nil || d.isPaged()
			})
			if got := chat.got(""); got != 0 {
				t.Errorf("the channel got it %d more times", got)
			}
		})
	}
}

// The late save of a refused alert is removed when no other process had it.
func TestRefusedAlert_ItsLateSaveIsNotSent(t *testing.T) {
	chat := newFakeChat(t, false)
	useChats(t, chat, nil)
	saved := useHookStore(t)
	alertSends.tendEvery, alertSends.settleFor = time.Hour, 0
	ref := storage.DeliveryRef{ID: "refused", IncidentID: "refused"}
	left := &storage.PendingDelivery{DeliveryRef: ref, OrgID: "default", Step: storage.StepSending, State: storage.DeliveryState{Channels: []storage.DeliveryChannel{{Name: "lark"}}}}
	rec := &storage.IncidentRecord{ID: ref.ID, Title: ref.ID, CreatedAt: time.Now(), NotifyStatus: "pending"}
	if err := saved.PendingDeliveryStore.AddIncidents(t.Context(), []*storage.IncidentRecord{rec}, []*storage.PendingDelivery{left}, storage.DeliveryHold{Owner: alertSends.owner, For: -time.Minute}); err != nil {
		t.Fatal(err)
	}
	alertSends.mu.Lock()
	alertSends.withdrawn[ref.ID] = withdrawal{from: saved, at: time.Now().Add(-2 * holdFor)}
	alertSends.mu.Unlock()
	alertSends.claimLeft(saved, saved)
	if !alertSends.isWithdrawn(ref.ID) || alertSends.activeOf(ref.ID) != nil {
		t.Fatal("the refused alert is sent after all")
	}
	if !alertSends.holdAll() {
		t.Fatal("the storage did not answer")
	}
	if err := alertSends.removeWithdrawn(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := saved.GetIncident(ref.ID); !errors.Is(err, storage.ErrNotFound) || chat.got("alert") != 0 {
		t.Errorf("the refused alert is still there (%v) or was sent %d times", err, chat.got("alert"))
	}
	if alertSends.isWithdrawn(ref.ID) {
		t.Error("the refusal is kept for ever")
	}
}

// withdrawStore answers no withdrawal in time, and notes what it was asked for.
type withdrawStore struct {
	*hookStore
	asked []string
}

func (s *withdrawStore) WithdrawIncidents(_ context.Context, _ string, ids []string) error {
	s.asked = append(s.asked, ids...)
	return context.DeadlineExceeded
}

// While the storage is slow, all refused alerts have their turn to be removed, and
// not the same ones again and again: others send the rest after a minute.
func TestRemoveWithdrawn_AllHaveTheirTurnInASlowStorage(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := &withdrawStore{hookStore: useHookStore(t)}
	alertSends.mu.Lock()
	for i := range 2*withdrawnAtOnce + 1 {
		alertSends.withdrawn[fmt.Sprint(i)] = withdrawal{from: saved, at: time.Now()}
	}
	alertSends.mu.Unlock()
	for range 3 {
		if err := alertSends.removeWithdrawn(time.Now().Add(time.Minute)); err == nil {
			t.Fatal("it did not say that the storage gave no answer")
		}
	}
	slices.Sort(saved.asked)
	if had := len(slices.Compact(saved.asked)); had != 2*withdrawnAtOnce+1 {
		t.Errorf("%d of %d had their turn", had, 2*withdrawnAtOnce+1)
	}
}

// The incident of an alert that can't be read says so also when another process
// had sent it to a channel: to the only one that is known, or when none is.
func TestUnreadableAlert_SaysSoAfterItLearnsWhatWasSent(t *testing.T) {
	for _, known := range [][]string{{"lark"}, nil} {
		t.Run(fmt.Sprint("known ", known), func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			saved := useHookStore(t)
			d := takenAlert(t, saved)
			d.record.ChannelsEnabled = known
			if err := saved.Provider.SaveIncident(d.record); err != nil {
				t.Fatal(err)
			}
			alertSends.mu.Lock()
			clear(alertSends.active)
			alertSends.mu.Unlock()
			hold := storage.DeliveryHold{Owner: "gone", For: -time.Minute}
			hold.Facts = []storage.DeliveryFact{{ID: d.key, Sent: []string{"lark"}, Paged: true}}
			if _, err := saved.PendingDeliveryStore.HoldDeliveries(t.Context(), hold, nil, nil); err != nil {
				t.Fatal(err)
			}
			left := claimOne(t, saved, alertSends.hold())
			left.State, left.Unreadable = storage.DeliveryState{}, true
			alertSends.failUnreadable(saved, saved, left)
			eventually(t, "its result is written", func() bool {
				rec, err := saved.GetIncident(d.id)
				return err == nil && rec.NotifyStatus != "pending"
			})
			if rec, err := saved.GetIncident(d.id); err != nil || rec.NotifyStatus != "partial" || rec.NotifyError != errMaybeUnread.Error() {
				t.Errorf("the incident says %q %q, %v", rec.NotifyStatus, rec.NotifyError, err)
			}
		})
	}
}

// What waits is not started here while nobody can say who has the alert, or once
// another process has sent it.
func TestLostAlert_NothingMoreIsStarted(t *testing.T) {
	t.Run("another process sent it and it waits for its page", func(t *testing.T) {
		useChats(t, newFakeChat(t, false), nil)
		d := takenAlert(t, useHookStore(t))
		d.heldBy(storage.HeldUntilPage, time.Now().Add(time.Hour))
		if _, ok := d.begin(0); ok {
			t.Error("it is sent again")
		}
	})
	t.Run("a send asks first when the alert was not renewed for long", func(t *testing.T) {
		chat := newFakeChat(t, false)
		useChats(t, chat, nil)
		d := takenAlert(t, useHookStore(t))
		d.record.Content = map[string]interface{}{"title": d.id}
		d.incident.Content, d.thereAt = &d.record.Content, time.Now().Add(-2*holdFor)
		_, d.providers, _ = d.sender.buildChannels(d.params)
		if d.send(0); !d.isClosed() || chat.got(d.id) > 0 {
			t.Error("it is sent although another process has it")
		}
	})
	t.Run("a write that leaves it had no answer", func(t *testing.T) {
		useChats(t, newFakeChat(t, false), nil)
		d := takenAlert(t, useHookStore(t))
		d.states[0].shelved, d.page.shelved, d.unsureSince = true, true, time.Now()
		if len(d.shelvedChannels()) > 0 || d.takeOffShelf(0) || d.unshelvePage() {
			t.Error("it is started while another process may have it")
		}
		d.unsureSince = time.Now().Add(-2 * holdFor)
		if len(d.shelvedChannels()) != 1 || !d.takeOffShelf(0) || !d.unshelvePage() {
			t.Error("it is never started")
		}
	})
}

// A stored alert that waits outside of its queues does not hold its content.
func TestShelvedAlert_GivesUpItsContent(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	d := takenAlert(t, useHookStore(t))
	if !d.shelve(0) || d.incident == nil {
		t.Fatal("one channel is still in its queue and needs the content")
	}
	if !d.shelve(1) || d.incident != nil {
		t.Error("it waits everywhere and still holds its content")
	}
}

// An answer about who has the alert says nothing any more once a later write has
// stored it.
func TestHeldBy_IgnoresAnAnswerFromBeforeTheLastWrite(t *testing.T) {
	for _, holder := range []storage.DeliveryHolder{storage.HeldByAnother, storage.HeldByNone} {
		useChats(t, newFakeChat(t, false), nil)
		d := takenAlert(t, useHookStore(t))
		asked := time.Now()
		d.thereAt = asked.Add(time.Second)
		if d.heldBy(holder, asked); d.isClosed() || d.thereAt.IsZero() {
			t.Errorf("%v from before the write ends the alert", holder)
		}
		if d.heldBy(holder, asked.Add(2*time.Second)); !d.isClosed() && !d.thereAt.IsZero() {
			t.Errorf("%v from after it is ignored", holder)
		}
	}
}

// In a lane whose tasks change while they wait, one that can't start after it was
// read is read again when it can.
func TestSendLane_ReadsAgainWhatHadToWait(t *testing.T) {
	for _, fresh := range []bool{true, false} {
		lane := newSendLane()
		lane.fresh, lane.running, lane.loading = fresh, maxSends, 1
		task := &sendTask{source: "one"}
		lane.sourceLocked("one").loading = 1
		if lane.reads[""]++; !lane.wasRead(task, true) {
			t.Fatal("the task is gone")
		}
		if kept := lane.loaded == 1; kept == fresh || lane.waiting+lane.loaded != 1 {
			t.Errorf("fresh %t: %d wait to be read and %d to be sent", fresh, lane.waiting, lane.loaded)
		}
	}
}

// Why nobody was paged goes along with an alert that others go on with, so the
// incident says it again when the storage has lost it.
func TestResume_SaysAgainWhyNobodyWasPaged(t *testing.T) {
	chat := newFakeChat(t, false)
	useChats(t, chat, nil)
	saved := useHookStore(t)
	d := takenAlert(t, saved)
	d.record.Content = map[string]interface{}{"title": d.id}
	const why = "status 400"
	d.page.finish(errors.New(why))
	left := d.leftLocked()
	if left == nil || left.PageIn != nil || left.State.PageError != why {
		t.Fatalf("what is left is %+v", left)
	}
	if plain := (outcomeToWrite{left: left}).plain().left.State.PageError; plain != refusedText {
		t.Errorf("a database that refuses the text gets it again: %q", plain)
	}
	left.State.Channels = left.State.Channels[:1]
	if err := saved.PendingDeliveryStore.RecordDelivery(t.Context(), left.DeliveryRef, storage.IncidentDelivery{}, left, storage.DeliveryHold{Owner: "gone"}); err != nil {
		t.Fatal(err)
	}
	next := newTestSender()
	next.tendEvery, next.settleFor = time.Hour, 0
	next.claimLeft(saved, saved)
	t.Cleanup(func() { next.drain(time.Second) })
	eventually(t, "the incident says why nobody was paged", func() bool {
		rec, err := saved.Provider.GetIncident(d.id)
		return err == nil && rec.NotifyStatus == "sent" && rec.OnCallError == why && !rec.OnCallTriggered
	})
}

// A page that was under way when another process got the alert is told to the
// storage once it went out, so the other one does not page again. One that failed
// is not.
func TestPageUnderWay_IsToldWhenTheAlertIsLost(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprint("fails ", fails), func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			saved := useHookStore(t)
			alertSends.tendEvery = time.Hour
			d := takenAlert(t, saved)
			d.onCall = true
			d.saved = saved
			alertSends.page = func(context.Context, string, config.OnCallConfig) error {
				d.lost()
				if fails {
					return errors.New("it did not work")
				}
				return nil
			}
			d.sendPage()
			told, ok := alertSends.untoldNow()[d.key]
			if ok == fails || ok && !told.fact.Paged {
				t.Errorf("the storage is to be told %+v", told.fact)
			}
		})
	}
}

// That refused alerts can't be removed is said with what it means and what to
// check.
func TestRemoveWithdrawn_SaysWhenItFails(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := &withdrawStore{hookStore: useHookStore(t)}
	alertSends.mu.Lock()
	alertSends.withdrawn["refused"] = withdrawal{from: saved, at: time.Now()}
	alertSends.mu.Unlock()
	deliveryWarnings.Forget("remove")
	logged := captureLogText(t)
	_ = alertSends.removeWithdrawn(time.Now().Add(time.Minute))
	if text := logged.String(); !strings.Contains(text, "refused") || !strings.Contains(text, "check the storage") {
		t.Errorf("logged %q", text)
	}
}

// A save without an answer may have worked. Until that is known this process
// says that it has the alert, or another one would send it as well.
func TestHoldAll_KeepsAnAlertWhoseSaveHadNoAnswer(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	d := missingAlerts(t, saved, 1)[0]
	ref := storage.DeliveryRef{ID: d.key, IncidentID: d.id}
	left := &storage.PendingDelivery{DeliveryRef: ref, OrgID: "default", Step: storage.StepSending, State: storage.DeliveryState{Channels: []storage.DeliveryChannel{{Name: "lark"}}}}
	past := storage.DeliveryHold{Owner: alertSends.owner, For: -time.Minute}
	if err := saved.PendingDeliveryStore.AddIncidents(t.Context(), []*storage.IncidentRecord{d.record}, []*storage.PendingDelivery{left}, past); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.saveTried, d.thereAt = true, time.Now().Add(-holdFor)
	stored := d.stored
	d.mu.Unlock()
	if stored {
		t.Fatal("the process already knows that the alert is stored")
	}
	if !alertSends.holdAll() {
		t.Fatal("the storage did not answer")
	}
	claim := storage.DeliveryClaim{Hold: storage.DeliveryHold{Owner: "other", For: time.Hour}, Pages: 1, Sends: 1}
	if got, err := saved.PendingDeliveryStore.ClaimDeliveries(t.Context(), claim); err != nil || len(got) != 0 {
		t.Errorf("another process gets %d alerts that this one is sending: %v", len(got), err)
	}
}

// The storage answers the write that hands an alert over with something another
// process did for it. The next write decides anew who has the alert: either this
// process keeps it, or it is free for others, never both.
func TestHandOver_LeavesAnAlertWithOneProcess(t *testing.T) {
	for name, told := range map[string]storage.DeliveryFact{
		"sent to one of two channels": {Sent: []string{"lark"}},
		"sent to both":                {Sent: []string{"lark", "msteams"}},
		"paged":                       {Paged: true, Sent: []string{}},
		"nothing":                     {},
	} {
		t.Run(name, func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			saved := useHookStore(t)
			alertSends.tendEvery, alertSends.keptFor = time.Hour, 0
			d := missingAlerts(t, saved, 1)[0]
			d.mu.Lock()
			d.channels, d.states = []string{"lark", "msteams"}, []sendState{{shelved: true}, {shelved: true}}
			d.providers = make([]core.AlertProvider, 2)
			d.onCall, d.waits, d.pageIn, d.pageFrom = true, true, time.Hour, time.Now()
			left := d.leftLocked()
			record := d.record
			d.stored, d.pending, d.record, d.unsettledAt = true, saved, nil, time.Time{}
			d.thereSince, d.thereAt = time.Now().Add(-time.Minute), time.Now()
			d.mu.Unlock()
			if err := saved.PendingDeliveryStore.AddIncidents(t.Context(), []*storage.IncidentRecord{record}, []*storage.PendingDelivery{left}, alertSends.hold()); err != nil {
				t.Fatal(err)
			}
			if told.ID = d.key; len(told.Sent) > 0 || told.Paged {
				late := storage.DeliveryHold{Owner: "late", For: time.Hour, Facts: []storage.DeliveryFact{told}}
				if _, err := saved.PendingDeliveryStore.HoldDeliveries(t.Context(), late, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			if d.howToLeave(true) != toHandOver {
				t.Fatal("the alert is not one to hand over")
			}
			if err := d.recordResult(); err != nil {
				t.Fatal(err)
			}
			keeps := alertSends.activeOf(d.key) != nil
			claim := storage.DeliveryClaim{Hold: storage.DeliveryHold{Owner: "next", For: time.Hour}, HandedOver: true, Pages: 1, Sends: 1, GiveUpAfter: time.Hour}
			got, err := saved.PendingDeliveryStore.ClaimDeliveries(t.Context(), claim)
			if err != nil {
				t.Fatal(err)
			}
			if keeps && len(got) != 0 {
				t.Error("this process keeps the alert, and another one gets it too")
			}
			if waits := len(told.Sent) < 2; waits && !keeps && len(got) == 0 {
				t.Error("nobody has the alert, and it was not sent")
			}
		})
	}
}
