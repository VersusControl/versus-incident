package services

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

func TestWriteTurns_FollowTheStorage(t *testing.T) {
	var turns writeTurns
	for want := maxWriting / 2; want > 0; want /= 2 {
		turns.learn(errStoreSlow)
		if got := turns.atOnce(); got != want {
			t.Fatalf("%d at once after another slow call, want %d", got, want)
		}
	}
	if turns.learn(errStoreBusy); turns.atOnce() != 1 {
		t.Fatalf("%d at once, want one to go on", turns.atOnce())
	}
	if !turns.enter() || turns.enter() {
		t.Fatal("not exactly one result is written at a time")
	}
	turns.leave(nil)
	for range 2 * maxWriting {
		turns.learn(errors.New("an answer"))
	}
	if turns.atOnce() != maxWriting {
		t.Fatalf("%d at once with a fast storage, want %d", turns.atOnce(), maxWriting)
	}
	turns.settle(true)
	if turns.enter() {
		t.Fatal("a new result is written before the older ones")
	}
	if turns.settle(false); !turns.enter() {
		t.Fatal("a new result still waits")
	}
}

// A result that is put off while an earlier one of the same alert is being
// written is written after it.
func TestResultPutOffDuringAWrite_IsStored(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour // the test writes the results
	d := missingAlerts(t, saved, 1)[0]
	if err := d.recordResult(); err != nil {
		t.Fatal(err)
	}
	arrived, release := make(chan struct{}), make(chan struct{})
	var results atomic.Int32
	saved.on(func(call string) error {
		if call == "result" && results.Add(1) == 1 {
			close(arrived)
			<-release
		}
		return nil
	})
	written := make(chan error, 1)
	go func() { written <- d.recordResult() }()
	<-arrived
	d.putOff()
	close(release)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if alertSends.settle(); results.Load() != 2 {
		t.Fatalf("%d results were written, want the one put off too", results.Load())
	}
}

// missingAlerts are alerts in work that the storage does not have.
func missingAlerts(t *testing.T, saved storage.Provider, count int) []*alertDelivery {
	t.Helper()
	alerts := make([]*alertDelivery, count)
	t.Cleanup(func() { // nothing sends them, but others are still being sent
		alertSends.mu.Lock()
		defer alertSends.mu.Unlock()
		maps.DeleteFunc(alertSends.active, func(_ string, d *alertDelivery) bool { return slices.Contains(alerts, d) })
	})
	for i := range alerts {
		id := fmt.Sprintf("alert-%03d", i)
		d := &alertDelivery{sender: alertSends, id: id, key: id, deliveryID: id, saved: saved, recording: make(chan struct{}, 1), finished: make(chan struct{}),
			incident: &m.Incident{}, channels: []string{"lark"}, states: make([]sendState, 1),
			record:      &storage.IncidentRecord{ID: id, Title: id, NotifyStatus: "pending", CreatedAt: time.Now().UTC(), Content: map[string]interface{}{"title": id}},
			unsettledAt: time.Now()}
		alertSends.mu.Lock()
		alertSends.active[d.key] = d
		alertSends.mu.Unlock()
		alerts[i] = d
	}
	return alerts
}

// addStore notes how many alerts each call adds.
type addStore struct {
	*hookStore
	added chan int
	again chan bool
}

func (s *addStore) AddIncidents(ctx context.Context, recs []*storage.IncidentRecord, pending []*storage.PendingDelivery, hold storage.DeliveryHold) error {
	s.added <- len(recs)
	s.again <- hold.Again
	return s.hookStore.AddIncidents(ctx, recs, pending, hold)
}

// Alerts that the storage does not have are stored together, on the connections
// for results. One of them that is there after all does not keep out the others.
func TestMissingAlerts_AreStoredTogether(t *testing.T) {
	for _, there := range []bool{false, true} {
		t.Run(fmt.Sprintf("one is there %t", there), func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			hooks := useHookStore(t)
			saved := &addStore{hookStore: hooks, added: make(chan int, 1000), again: make(chan bool, 1000)}
			SetStorage(saved)
			alertSends.tendEvery = time.Hour
			const count = 4 * storedAtOnce
			alerts := missingAlerts(t, saved, count)
			if there {
				if err := hooks.Provider.SaveIncident(alerts[0].record); err != nil {
					t.Fatal(err)
				}
			}
			alertSends.settle()
			for _, d := range alerts {
				if !d.isStored() {
					t.Fatalf("%s is not stored", d.id)
				}
				if _, err := hooks.Provider.GetIncident(d.id); err != nil {
					t.Fatalf("%s: %v", d.id, err)
				}
			}
			if calls := len(saved.added); !there && calls != count/storedAtOnce {
				t.Errorf("%d calls for %d alerts, want %d", calls, count, count/storedAtOnce)
			}
			if !there && <-saved.added < 2 {
				t.Error("every alert has a call of its own")
			}
			for range len(saved.again) {
				if !<-saved.again {
					t.Fatal("an alert was stored again like a new one")
				}
			}
		})
	}
}

// What was not sent yet would be lost with the process, and a page that others
// don't know of would be repeated. Both are stored before the rest.
func TestNextWrites_MostImportantFirst(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	alerts := missingAlerts(t, saved, 8)
	now := time.Now()
	for i, d := range alerts {
		d.unsettledAt = now.Add(-time.Duration(len(alerts)-i) * time.Minute)
	}
	sent, unsent, tried := alerts[0], alerts[1], alerts[2]
	sent.states[0].done = true
	tried.triedAt = now
	plain, paged, newer, takenOver, unsure := alerts[3], alerts[4], alerts[5], alerts[6], alerts[7]
	for _, d := range alerts[3:] {
		d.stored = true
	}
	for _, d := range []*alertDelivery{paged, takenOver} {
		d.onCall, d.page.done = true, true
	}
	takenOver.resumed = true
	unsure.unsureSince = now
	newer.triedAt, newer.newResult = now, true

	order := func(d *alertDelivery) (int, bool, bool) {
		u, ok := d.toSettle(now)
		return u.order, u.missing, ok
	}
	for name, c := range map[string]struct {
		d           *alertDelivery
		order       int
		missing, ok bool
	}{
		"sent and missing":              {sent, 2, true, true},
		"not sent and missing":          {unsent, 1, true, true},
		"tried in this pass":            {tried, 0, false, false},
		"sent":                          {plain, 2, false, true},
		"paged":                         {paged, 1, false, true},
		"paged, taken from another":     {takenOver, 0, false, true},
		"maybe left to others":          {unsure, 1, false, true},
		"tried, with a result of later": {newer, 2, false, true},
	} {
		if o, missing, ok := order(c.d); ok != c.ok || ok && (o != c.order || missing != c.missing) {
			t.Errorf("%s: order %d, missing %t, to do %t", name, o, missing, ok)
		}
	}
	if calls, _ := alertSends.nextWrites(now, 1); len(calls) != 2 {
		t.Fatalf("%d calls, want one for missing alerts and one for a result", len(calls))
	} else if err := calls[1](); err != nil || takenOver.newResult || takenOver.triedAt.IsZero() {
		t.Fatalf("the page taken over is not the first result: %v", err)
	}
}

// Pages that were taken over and still wait for on-call leave some places to
// others, so a source with one alert has its turn next to one with thousands.
// Only a full queue takes no more.
func TestRoomToResume_KeepsPlacesForOtherPages(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	alertSends.lanePlaces = 2 * maxResumed
	alerts := missingAlerts(t, saved, 2*maxResumed)
	due := func(count int, paged bool) {
		for i, d := range alerts {
			d.onCall, d.duePage, d.resumed, d.page.done = i < count, i < count, i < count, paged
		}
	}
	for name, c := range map[string]struct {
		due   int
		paged bool
		want  int
	}{
		"none":             {0, false, maxResumed},
		"some":             {maxResumed / 2, false, maxResumed / 2},
		"many":             {maxResumed + 1, false, fewResumed},
		"as many as can":   {2 * maxResumed, false, 0},
		"all paged by now": {2 * maxResumed, true, maxResumed},
	} {
		if due(c.due, c.paged); true {
			if pages, _, _ := alertSends.roomToResume(); pages != c.want {
				t.Errorf("%s: room for %d pages, want %d", name, pages, c.want)
			}
		}
	}
}

// A process that could not say for a minute that it has an alert asks before it
// sends. When nobody has it, only an incident with a result keeps it from being
// sent; without an answer it is sent.
func TestAskBeforeSending_NobodyHasTheAlert(t *testing.T) {
	for name, c := range map[string]struct {
		status string // of the incident; empty when that is gone too
		fails  string // the call that has no answer
		send   bool
	}{
		"the storage lost everything":   {"", "", true},
		"the incident waits":            {"pending", "", true},
		"another process has sent it":   {"sent", "", false},
		"another process has failed":    {"failed", "", false},
		"nobody says who has it":        {"sent", "hold", true},
		"nobody says what became of it": {"sent", "read", true},
	} {
		t.Run(name, func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			saved := useHookStore(t)
			alertSends.tendEvery = time.Hour
			d := missingAlerts(t, saved, 1)[0]
			d.stored, d.pending, d.thereAt = true, saved, time.Now().Add(-2*holdFor)
			if c.status != "" {
				rec := *d.record
				rec.NotifyStatus = c.status
				if err := saved.Provider.SaveIncident(&rec); err != nil {
					t.Fatal(err)
				}
			}
			saved.on(func(call string) error {
				if call == c.fails {
					return errors.New("no answer")
				}
				return nil
			})
			if got := d.isStillHere(); got != c.send {
				t.Fatalf("it is sent: %t, want %t", got, c.send)
			}
		})
	}
}

// A write that leaves an alert to others makes it unsure who has it when it had
// no answer, but not when the storage never got it.
func TestRecorded_UnsureOnlyWhenTheStorageMayHaveSeenIt(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	for _, c := range []struct {
		err    error
		unsure bool
	}{{errStoreBusy, false}, {errStoreSlow, true}} {
		d := missingAlerts(t, saved, 1)[0]
		d.stored = true
		w, ok := d.toWrite()
		if !ok || w.left == nil {
			t.Fatal("nothing is left to write")
		}
		w.leave = true
		d.recorded(w, c.err)
		if unsure := !d.unsureSince.IsZero(); unsure != c.unsure {
			t.Errorf("after %v: unsure %t, want %t", c.err, unsure, c.unsure)
		}
	}
}

// failOnceStore is too slow for the first write of one alert.
type failOnceStore struct {
	*hookStore
	mu     sync.Mutex
	victim string
	tries  int
	wrote  func() // after each write of another alert
}

func (s *failOnceStore) tried(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id != s.victim {
		if s.tries > 0 {
			s.wrote()
		}
		return nil
	}
	if s.tries++; s.tries == 1 {
		return context.DeadlineExceeded
	}
	return nil
}

func (s *failOnceStore) AddIncidents(ctx context.Context, recs []*storage.IncidentRecord, pending []*storage.PendingDelivery, hold storage.DeliveryHold) error {
	for _, rec := range recs {
		if err := s.tried(rec.ID); err != nil {
			return err
		}
	}
	return s.hookStore.AddIncidents(ctx, recs, pending, hold)
}

func (s *failOnceStore) RecordDelivery(ctx context.Context, ref storage.DeliveryRef, result storage.IncidentDelivery, left *storage.PendingDelivery, hold storage.DeliveryHold) error {
	if err := s.tried(ref.IncidentID); err != nil {
		return err
	}
	return s.hookStore.RecordDelivery(ctx, ref, result, left, hold)
}

// A result that could not be stored has its next turn while new ones come in.
func TestResultThatFailedOnce_HasItsTurnAmongNewOnes(t *testing.T) {
	const others, enough = 40, 2000
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("only in memory %t", missing), func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			hooks := useHookStore(t)
			saved := &failOnceStore{hookStore: hooks, wrote: func() {}}
			SetStorage(saved)
			alertSends.tendEvery = time.Hour
			alerts := missingAlerts(t, saved, others+1)
			alertSends.settle() // the storage has them all
			// The pause of a failed one is over at once.
			pause := retryResultAfter.get()
			retryResultAfter.set(0)
			t.Cleanup(func() { retryResultAfter.set(pause) })
			victim := alerts[0]
			if missing {
				victim = missingAlerts(t, saved, 1)[0]
				victim.id, victim.key, victim.deliveryID = "victim", "victim", "victim"
				victim.record.ID = "victim"
			}
			writes, before := 0, -1
			saved.victim, saved.wrote = victim.id, func() {
				if saved.tries > 1 {
					if before < 0 {
						before = writes
					}
					return // the stream ends
				}
				if writes++; writes < enough {
					alerts[1+writes%others].putOff()
				}
			}
			victim.putOff()
			for _, d := range alerts[1:] {
				d.putOff()
			}
			alertSends.settle()
			if saved.tries < 2 || writes >= enough {
				t.Fatalf("tried %d times, and %d results of others were stored meanwhile", saved.tries, writes)
			}
		})
	}
}

// Every fourth turn goes to the result that waits longest, so more important ones
// that keep coming don't hold it back for ever. What only this process has comes
// before the results of alerts the storage has.
func TestNextWrites_TheOldestHasItsTurn(t *testing.T) {
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprint("in the storage ", stored), func(t *testing.T) {
			useChats(t, newFakeChat(t, false), nil)
			saved := useHookStore(t)
			alertSends.tendEvery = time.Hour
			alerts := missingAlerts(t, saved, 40)
			now := time.Now()
			for i, d := range alerts {
				d.unsettledAt = now.Add(-time.Duration(i) * time.Second)
				d.stored, d.onCall, d.page.done = stored, true, true
				d.pending = saved
			}
			oldest := alerts[len(alerts)-1]
			oldest.onCall, oldest.page.done = false, false
			oldest.states[0].done = true
			turns := 0
			for ; turns < 2*oldestOf && oldest.lastTried().IsZero(); turns++ {
				calls, _ := alertSends.nextWrites(now, 1)
				for _, call := range calls {
					if err := call(); err != nil {
						t.Fatal(err)
					}
				}
			}
			if turns > oldestOf || !stored && turns > 0 && oldest.isStored() != true {
				t.Errorf("the oldest had its turn after %d others", turns-1)
			}
		})
	}
}

func (d *alertDelivery) lastTried() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.triedAt
}

// While the alerts of one source have all the room for alerts that are taken over,
// other sources still get theirs.
func TestRoomToResume_OneSourceDoesNotKeepOthersOut(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery, alertSends.settleFor = time.Hour, 0
	for i, d := range missingAlerts(t, saved, maxResumed+5) {
		d.resumed, d.share = true, "many"
		if i < 3 {
			d.share = "few"
		}
	}
	if _, sends, without := alertSends.roomToResume(); sends != fewResumed || !slices.Equal(without, []string{"many"}) {
		t.Fatalf("room for %d without %q", sends, without)
	}
	for _, source := range []string{"many", "few", "quiet"} {
		left := &storage.PendingDelivery{DeliveryRef: storage.DeliveryRef{ID: source, IncidentID: source}, Step: storage.StepSending, State: storage.DeliveryState{Share: source, Channels: []storage.DeliveryChannel{{Name: "lark"}}}}
		if err := saved.PendingDeliveryStore.AddIncidents(t.Context(), []*storage.IncidentRecord{{ID: source, Title: source, CreatedAt: time.Now()}}, []*storage.PendingDelivery{left}, storage.DeliveryHold{Owner: "gone"}); err != nil {
			t.Fatal(err)
		}
	}
	alertSends.claimLeft(saved, saved)
	holders, err := saved.PendingDeliveryStore.HoldDeliveries(t.Context(), storage.DeliveryHold{Owner: "nobody", For: time.Minute}, []string{"many", "few", "quiet"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	left, err := saved.PendingDeliveryStore.ClaimDeliveries(t.Context(), storage.DeliveryClaim{Hold: storage.DeliveryHold{Owner: "nobody", For: time.Minute}, Pages: 9, Sends: 9})
	if err != nil || len(left) != 1 || left[0].ID != "many" {
		t.Errorf("left behind: %+v of %v (%v)", left, holders, err)
	}
}

// While the storage refuses everything at once, a pass tries each result and looks
// only a few times which are next: with thousands of them every look takes long.
func TestSettle_LooksSeldomAtAStorageThatIsDown(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	const many = 4000
	alerts := missingAlerts(t, saved, many)
	saved.on(func(string) error { return errors.New("connection refused") })
	began := time.Now()
	alertSends.settle()
	for _, d := range alerts {
		if d.isStored() || d.triedAt.Before(began) {
			t.Fatal("a result was not tried")
		}
	}
	// A new result that starts the next pass has its turn at once. The others
	// were tried a moment ago and wait for theirs.
	var calls atomic.Int64
	saved.on(func(string) error { calls.Add(1); return errors.New("connection refused") })
	alerts[0].putOff()
	alertSends.settle()
	if n := calls.Load(); n != 1 {
		t.Errorf("a pass for one new result makes %d calls", n)
	}
	looks := 0
	for pairs, tried := maxWriting, 0; tried < many; pairs = max(maxWriting, pairsAfter(pairs, false)) {
		looks, tried = looks+1, tried+pairs*storedAtOnce
	}
	if looks > 6 {
		t.Errorf("it looks %d times", looks)
	}
	if pairs := pairsAfter(maxPairs, false); pairs > maxPairs {
		t.Errorf("a look chooses %d calls when many failed before", pairs)
	}
	if pairs := pairsAfter(1000, true); pairs > maxWriting {
		t.Errorf("%d calls come before the next look when the storage works", pairs)
	}
}

// An alert that the storage does not take and that finds no memory for its text is
// refused with that reason, and the log says so as well.
func TestKeep_SaysThatTheMemoryIsFull(t *testing.T) {
	useChats(t, newFakeChat(t, true), nil)
	saved := useHookStore(t)
	defer alertSends.kept.take(keptMemory - 1000)()
	saved.on(func(string) error { return errors.New("connection refused") })
	deliveryWarnings.Forget("content memory")
	logged := captureLogText(t)
	outcomes := alertSends.ingest(saved, "sender", "", alertsNamed(strings.Repeat("x", 10000), 1), nil, nil)
	if err := outcomes[0].Err; !errors.Is(err, ErrNoRoom) || !strings.Contains(err.Error(), "memory") {
		t.Errorf("the sender is told %v", err)
	}
	if text := logged.String(); !strings.Contains(text, "all the memory they may have (24 MB)") {
		t.Errorf("logged %q", text)
	}
}

// Many new alerts come at once while the memory is full of alerts that were sent.
// One may take the room another one made. That one makes room again, and none is
// refused.
func TestKeep_MakesRoomAgainWhenAnotherAlertTakesIt(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	const old, comeNow = 4000, 64
	sent := missingAlerts(t, saved, old+comeNow)
	alertSends.kept = newMemoryGate(old)
	for _, d := range sent {
		d.cost = 1
	}
	for _, d := range sent[:old] {
		d.states[0].finish(nil) // only their record is left to store
		if d.freeKept = nil; !d.tryKeep() {
			t.Fatal("the memory is full too early")
		}
	}
	for start := 0; start+comeNow <= old; start += comeNow {
		var refused atomic.Int64
		var all sync.WaitGroup
		begin := make(chan struct{})
		for _, d := range sent[old:] {
			d.freeKept = nil
			all.Go(func() {
				<-begin
				if d.keep() != nil {
					refused.Add(1)
				}
			})
		}
		close(begin)
		all.Wait()
		if n := refused.Load(); n > 0 {
			t.Fatalf("%d alerts are refused, although sent ones could make room", n)
		}
	}
}

// longLook starts a pass over many results while the storage refuses all of them
// quickly, so the looks get long. In the middle of a long one an alert that still
// has to be sent gets a new result. It returns how many calls were made from then
// until that was tried. answer is what the storage says from then on.
func longLook(t *testing.T, answer error) int64 {
	t.Helper()
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	alerts := missingAlerts(t, saved, 4000)
	for _, d := range alerts[1:] {
		d.states[0].finish(nil) // only their record is left to store
	}
	important := alerts[0]
	important.unsettledAt = time.Time{}
	const arrivesAt = 150 // the fourth look has 128 calls, the 113th to the 240th
	var calls, tried atomic.Int64
	refused := errors.New("connection refused")
	saved.on(func(string) error {
		n := calls.Add(1)
		if n == arrivesAt {
			important.putOff()
		}
		important.mu.Lock()
		if !important.triedAt.IsZero() {
			tried.CompareAndSwap(0, n)
		}
		important.mu.Unlock()
		switch {
		case n < arrivesAt:
			return refused
		case tried.Load() > 0:
			return nil // the test has what it wants, and the pass can end
		}
		return answer
	})
	alertSends.settle()
	if tried.Load() == 0 {
		t.Fatal("the new result was not tried")
	}
	return tried.Load() - arrivesAt
}

// A new result that matters more than those that wait is the first of the next
// look, however many others the storage has refused.
func TestSettle_ANewResultIsNextAfterALongLook(t *testing.T) {
	if calls := longLook(t, errors.New("connection refused")); calls > 128+maxWriting {
		t.Errorf("%d calls came before it, want at most the rest of the look", calls)
	}
}

// Once the storage works again, a new result does not wait for the rest of a look
// that was chosen while it did not.
func TestSettle_ALongLookEndsWhenTheStorageIsBack(t *testing.T) {
	if calls := longLook(t, nil); calls > 3*maxWriting {
		t.Errorf("%d calls came before the new result", calls)
	}
}

// A storage can take a while to refuse a call. A long look ends when the first
// ones it tried are due again, so a new result does not wait for all the others.
func TestSettle_ALongLookEndsInTime(t *testing.T) {
	shortenLimit(t, retryResultAfter, 0)
	if calls := longLook(t, errors.New("connection refused")); calls > 3*maxWriting {
		t.Errorf("%d calls came before the new result", calls)
	}
}

// The storage comes back while a pass writes thousands of results that it
// refused before. An important new result has its turn soon all the same.
func TestSettle_NewResultDoesNotWaitForALongLook(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	missingAlerts(t, saved, 9000) // enough for looks of 512 calls
	victim := takenVictim(t, saved)
	var mu sync.Mutex
	calls, back, waited := 0, 0, -1
	saved.on(func(string) error {
		mu.Lock()
		defer mu.Unlock()
		if calls++; calls <= 600 {
			return errors.New("connection refused")
		}
		if back++; back == 1 {
			victim.putOff() // it comes when the storage works again
			if victim.isClosed() {
				t.Error("the alert is closed already")
			}
		}
		if waited < 0 {
			victim.mu.Lock()
			if !victim.newResult {
				waited = back
			}
			victim.mu.Unlock()
		}
		return nil
	})
	alertSends.settle()
	if victim.isClosed() {
		t.Fatal("the new result was dropped before its turn")
	}
	if waited < 0 || waited > 4*maxWriting {
		t.Errorf("the new result had its turn after %d calls, want at most %d", waited, 4*maxWriting)
	}
}

// takenVictim is an alert that was taken over from another process, and whose
// page was made.
func takenVictim(t *testing.T, saved *hookStore) *alertDelivery {
	t.Helper()
	d := &alertDelivery{sender: alertSends, id: "victim", key: "victim", deliveryID: "victim", saved: saved, pending: saved, recording: make(chan struct{}, 1), finished: make(chan struct{}),
		channels: []string{"lark"}, states: make([]sendState, 1), stored: true, resumed: true, onCall: true,
		record: &storage.IncidentRecord{ID: "victim", Title: "victim", NotifyStatus: "pending", CreatedAt: time.Now().UTC()}}
	if err := saved.PendingDeliveryStore.AddIncidents(t.Context(), []*storage.IncidentRecord{d.record}, []*storage.PendingDelivery{d.leftLocked()}, alertSends.hold()); err != nil {
		t.Fatal(err)
	}
	d.page.finish(nil)
	t.Cleanup(func() { // nothing sends it
		alertSends.mu.Lock()
		defer alertSends.mu.Unlock()
		delete(alertSends.active, d.key)
	})
	alertSends.mu.Lock()
	defer alertSends.mu.Unlock()
	alertSends.active[d.key] = d
	return d
}

// Alerts that are only handed over never keep a result waiting: they are
// written in the same turns, after the results. One that has waited longest gets
// the turn for that, and once Versus stops they are left to the end of the stop.
func TestLeaveMany_TakesTurnsWithTheResults(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery, alertSends.keptFor = time.Hour, 0
	const handedOver = 3 * maxWriting
	alerts := missingAlerts(t, saved, handedOver+maxWriting)
	var incidents []*storage.IncidentRecord
	var pending []*storage.PendingDelivery
	for _, d := range alerts {
		incidents = append(incidents, d.record)
		pending = append(pending, &storage.PendingDelivery{DeliveryRef: d.ref(), OrgID: "default", Step: storage.StepSending, State: storage.DeliveryState{Channels: []storage.DeliveryChannel{{Name: "lark"}}}})
	}
	if err := saved.PendingDeliveryStore.AddIncidents(t.Context(), incidents, pending, alertSends.hold()); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	for i, d := range alerts {
		d.stored, d.pending, d.record = true, saved, nil
		d.thereSince, d.thereAt = began.Add(-time.Minute), began
		if i < handedOver {
			d.unsettledAt, d.newResult = time.Time{}, false
			for j := range d.states {
				d.states[j].shelved = true
			}
			continue
		}
		d.states[0].done = true
		d.unsettledAt, d.newResult = began, true
	}
	results := alerts[handedOver:]

	alertSends.leaveMany()
	if left := alertSends.inWork(); left != len(alerts) {
		t.Fatalf("%d of %d alerts are left without a turn", len(alerts)-left, len(alerts))
	}
	var order []int
	for _, d := range alerts {
		u, ok := d.toSettle(began)
		if !ok {
			t.Fatal("an alert has no turn")
		}
		order = append(order, u.order)
	}
	if last, first := slices.Min(order[:handedOver]), slices.Max(order[handedOver:]); last <= first {
		t.Errorf("handing over has order %d, before a result with %d", last, first)
	}

	now := began
	alertSends.startsUntil.Store(&now)
	if calls, _ := alertSends.nextWrites(began, len(alerts)); len(calls) != len(results) {
		t.Errorf("%d calls while Versus stops, want the %d results only", len(calls), len(results))
	}
	alertSends.startsUntil.Store(nil)

	alertSends.settle()
	for i, d := range alerts[:handedOver] {
		if alertSends.activeOf(d.key) != nil {
			t.Fatalf("alert %d was not handed over", i)
		}
	}
	for _, d := range results {
		if !d.settled() {
			t.Error("a result was not written")
		}
	}
}

func (d *alertDelivery) settled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closed || d.unsettledAt.IsZero()
}

// Handing over very many alerts looks at them all only a few times, and still
// stops for a result that comes meanwhile.
func TestSettle_HandsOverManyAtOnce(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery, alertSends.keptFor = time.Hour, 0
	alerts := missingAlerts(t, saved, 2*maxWriting)
	for _, d := range alerts {
		d.stored, d.pending, d.record, d.unsettledAt = true, saved, nil, time.Time{}
		d.thereSince, d.thereAt = time.Now().Add(-time.Minute), time.Now()
		d.states[0].shelved = true
	}
	alertSends.leaveMany()
	if calls, only := alertSends.nextWrites(time.Now(), 1); len(calls) != len(alerts) || !only {
		t.Errorf("one look finds %d of %d alerts to hand over, no others: %t", len(calls), len(alerts), only)
	}
	result := alerts[len(alerts)-1]
	written, at := 0, 0
	var mu sync.Mutex
	saved.on(func(call string) error {
		if call != "result" {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		if written++; written == 1 {
			result.mu.Lock()
			result.states[0].shelved, result.states[0].done = false, true
			result.mu.Unlock()
			result.putOff()
		}
		if at == 0 && written > 1 && result.isRecording() {
			at = written
		}
		return nil
	})
	alertSends.settle()
	// Those that were under way end first, and each has had one more turn.
	if most := 2 * maxWriting; at == 0 || at > most-maxWriting+2 {
		t.Errorf("the result was write %d of %d", at, written)
	}
}

func (d *alertDelivery) isRecording() bool { return len(d.recording) > 0 }

// The memory for the alerts that lanes read back counts one lane for each
// channel there is, and the one for alerts that are sent alone.
func TestMemoryCountsEveryLane(t *testing.T) {
	cfg := &config.Config{}
	alert := &cfg.Alert
	alert.Slack.Enable, alert.Telegram.Enable, alert.Viber.Enable, alert.Email.Enable, alert.MSTeams.Enable, alert.Lark.Enable = true, true, true, true, true, true
	if lanes := len(enabledChannels(cfg)) + 1; lanes != memoryLanes {
		t.Errorf("the memory is counted for %d lanes, and there are %d", memoryLanes, lanes)
	}
}
