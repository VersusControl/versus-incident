package storage

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An incident whose alert still has to be sent, or that waits for its page, stays
// in the history with its delivery, however small the limits and however many
// come after it. That also holds for a second notification of an old incident,
// and after a restart. The next write after it is done may drop it.
func TestFileStore_UnfinishedAlertsNeverLeaveTheHistory(t *testing.T) {
	hold := DeliveryHold{Owner: "one", For: testHold}
	page := time.Hour
	for _, options := range []FileOptions{{MaxIncidents: 1}, {MaxIncidents: 2}, {MaxIncidents: 7}, {MaxIncidents: 50, MaxHistoryBytes: testHistoryBytes}} {
		t.Run(fmt.Sprintf("%d incidents and %d bytes", options.MaxIncidents, options.MaxHistoryBytes), func(t *testing.T) {
			dir := t.TempDir()
			store := openFileStore(t, dir, options)
			others := 0
			flood := func() {
				t.Helper()
				for range 30 {
					others++
					rec, d := toSend(fmt.Sprint("other-", others), "default", nil)
					add(t, store, hold, rec, d)
					if err := store.RecordDelivery(t.Context(), refOf(rec.ID), IncidentDelivery{}, nil, hold); err != nil {
						t.Fatal(err)
					}
				}
			}
			refs := map[string]DeliveryRef{}
			sends, sending := toSend("sending", "default", &page)
			add(t, store, hold, sends, sending)
			refs["sending"] = sending.DeliveryRef
			waits, waiting := toPage("waiting", "default", page)
			add(t, store, hold, waits, waiting)
			refs["waiting"] = waiting.DeliveryRef
			// This one was sent, and only its page is left.
			sent, before := toSend("sent", "default", &page)
			add(t, store, hold, sent, before)
			after := *before
			after.Step, after.Version = StepWaiting, 1
			if err := store.RecordDelivery(t.Context(), before.DeliveryRef, IncidentDelivery{}, &after, hold); err != nil {
				t.Fatal(err)
			}
			refs["sent"] = before.DeliveryRef
			// This one is done, and is sent a second time.
			old, first := toSend("again", "default", nil)
			add(t, store, hold, old, first)
			second := *first
			second.DeliveryRef = DeliveryRef{ID: "again/2", IncidentID: "again"}
			if err := store.AddIncidents(t.Context(), nil, []*PendingDelivery{&second}, hold); err != nil {
				t.Fatal(err)
			}
			if err := store.RecordDelivery(t.Context(), first.DeliveryRef, IncidentDelivery{}, nil, hold); err != nil {
				t.Fatal(err)
			}
			refs["again"] = second.DeliveryRef

			check := func(when string) {
				t.Helper()
				for id, ref := range refs {
					if _, err := store.GetIncident(id); err != nil {
						t.Errorf("%s: the incident %q is not in the history: %v", when, id, err)
					}
					if store.deliveries.byID[ref.ID] == nil {
						t.Errorf("%s: what is left to do for %q is gone", when, id)
					}
				}
			}
			flood()
			check("after others")
			store = openFileStore(t, dir, options)
			check("after a restart")
			flood()
			check("after a restart and others")
			for id, ref := range refs {
				if err := store.RecordDelivery(t.Context(), ref, IncidentDelivery{}, nil, DeliveryHold{Owner: "one", For: testHold}); err != nil {
					t.Errorf("the result of %q: %v", id, err)
				}
			}
			if options.MaxIncidents > 7 {
				return
			}
			flood()
			for id := range refs {
				if _, err := store.GetIncident(id); !errors.Is(err, ErrNotFound) {
					t.Errorf("%q is done and still takes a place: %v", id, err)
				}
			}
		})
	}
}

// An alert that fails long after it came is newer than all that were finished
// before it, although those came later. It is seen until as many were finished
// after it as the history holds, also over a restart.
func TestFileStore_ALateFailureStaysInTheHistory(t *testing.T) {
	const limit = 5
	hold, dir := DeliveryHold{Owner: "one", For: testHold}, t.TempDir()
	for name, options := range map[string]FileOptions{"by count": {MaxIncidents: limit}, "by size": {MaxIncidents: 1000, MaxHistoryBytes: testHistoryBytes}} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(dir, name)
			store := openFileStore(t, dir, options)
			finish := func(id string, status string) {
				t.Helper()
				if err := store.RecordDelivery(t.Context(), refOf(id), IncidentDelivery{Channels: &ChannelDelivery{Status: status}}, nil, hold); err != nil {
					t.Fatal(err)
				}
			}
			text := map[string]interface{}{"text": strings.Repeat("x", testHistoryBytes/10)}
			come := func(id string) {
				t.Helper()
				rec, d := toSend(id, "default", nil)
				rec.Content = text
				add(t, store, hold, rec, d)
			}
			const fails = "fails"
			come(fails)
			for i := range 4 * limit {
				come(fmt.Sprint("before-", i))
				finish(fmt.Sprint("before-", i), "sent")
			}
			finish(fails, "failed")
			seen := func(when string) {
				t.Helper()
				if rec, err := store.GetIncident(fails); err != nil || rec.NotifyStatus != "failed" {
					t.Fatalf("%s nobody can see the failure: %v", when, err)
				}
			}
			seen("at once")
			store = openFileStore(t, dir, options)
			seen("after a restart")
			for i := range limit - 1 {
				come(fmt.Sprint("after-", i))
				finish(fmt.Sprint("after-", i), "failed")
			}
			seen("after a few more")
			for i := range 4 * limit {
				come(fmt.Sprint("flood-", i))
				finish(fmt.Sprint("flood-", i), "failed")
			}
			if _, err := store.GetIncident(fails); !errors.Is(err, ErrNotFound) {
				t.Errorf("it is kept for ever: %v", err)
			}
			if len(store.incidents) > 2*limit || len(store.finished) > len(store.incidents) {
				t.Errorf("a flood of failures leaves %d incidents and %d times", len(store.incidents), len(store.finished))
			}
		})
	}
}

// Alerts that are withdrawn leave nothing behind.
func TestFileStore_WithdrawnIncidentsLeaveNoTime(t *testing.T) {
	store, hold := openFileStore(t, t.TempDir(), FileOptions{}), DeliveryHold{Owner: "one", For: testHold}
	for i := range 5 {
		rec, d := toSend(fmt.Sprint("i-", i), "default", nil)
		add(t, store, hold, rec, d)
		if err := store.WithdrawIncidents(t.Context(), "one", []string{rec.ID}); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.finished) != 0 {
		t.Errorf("%d times of incidents that are gone", len(store.finished))
	}
}

// An old incident that is sent once more is saved first, and what is left to do for
// that is added next. Other writes in between don't take it out of the history.
func TestFileStore_AnOldIncidentThatIsSentAgainStays(t *testing.T) {
	const limit = 3
	store, hold := openFileStore(t, t.TempDir(), FileOptions{MaxIncidents: limit}), DeliveryHold{Owner: "one", For: testHold}
	save := func(id, status string) {
		t.Helper()
		if err := store.SaveIncident(&IncidentRecord{ID: id, Title: id, CreatedAt: time.Now(), NotifyStatus: status}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range limit {
		save(fmt.Sprint("i-", i), "sent")
	}
	save("i-0", "pending")
	save("other", "sent")
	again := toSendAgain("i-0")
	if err := store.AddIncidents(t.Context(), nil, []*PendingDelivery{again}, hold); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetIncident("i-0"); err != nil {
		t.Errorf("the incident that is being sent: %v", err)
	}
	if _, err := store.GetIncident("i-1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the oldest of the others: %v", err)
	}
}

func toSendAgain(id string) *PendingDelivery {
	_, d := toSend(id, "default", nil)
	d.ID = id + "/again"
	return d
}

// A clock that was ahead when an alert came does not hold its page back for ever:
// after a restart it waits as long as it was to.
func TestFileStore_APageFromAClockThatWasAhead(t *testing.T) {
	dir, hold := t.TempDir(), DeliveryHold{Owner: "one", For: testHold}
	store := openFileStore(t, dir, FileOptions{})
	const ahead = 1000 * time.Hour
	for id, step := range map[string]DeliveryStep{"waits": StepWaiting, "its turn": StepPaging} {
		rec, d := toPage(id, "default", 10*time.Minute)
		d.Step = step
		add(t, store, hold, rec, d)
	}
	for _, d := range store.deliveries.byID {
		d.AcceptedAt = d.AcceptedAt.Add(ahead)
		at := d.PageAt.Add(ahead)
		d.PageAt = &at
	}
	rec, d := toSend("sent", "default", nil)
	add(t, store, hold, rec, d)
	store.finished["sent"] = time.Now().Add(ahead)
	if err := store.persistIncidents(); err != nil {
		t.Fatal(err)
	}
	store = openFileStore(t, dir, FileOptions{})
	if _, err := store.ListIncidents(1); err != nil {
		t.Fatal(err)
	}
	if at := store.finished["sent"]; at.IsZero() || at.After(time.Now()) {
		t.Errorf("an incident was finished %s from now", time.Until(at))
	}
	waits, turn := store.deliveries.byID["waits"], store.deliveries.byID["its turn"]
	if in := time.Until(*waits.PageAt); in > 10*time.Minute || in < 5*time.Minute {
		t.Errorf("the page waits %s", in)
	}
	if in := time.Until(*turn.PageAt); in > 0 {
		t.Errorf("the page whose turn had come waits %s", in)
	}
}
