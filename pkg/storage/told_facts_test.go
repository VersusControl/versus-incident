package storage

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// What was sent stays known, whoever has the delivery: the next process sends
// only the rest, and pages nobody a second time.
func TestDeliveryFacts_HoldWhoeverHasTheDelivery(t *testing.T) {
	one, two := DeliveryHold{Owner: "one", For: testHold}, DeliveryHold{Owner: "two", For: testHold}
	sent := IncidentDelivery{Channels: &ChannelDelivery{Enabled: []string{"slack", "lark"}, Notified: []string{"slack"}, Status: "pending"}, OnCall: &OnCallDelivery{Triggered: true}}
	ways := map[string]func(ctx context.Context, store PendingDeliveryStore, id string) error{
		"in a renewal": func(ctx context.Context, store PendingDeliveryStore, id string) error {
			hold := one
			hold.Facts = []DeliveryFact{{ID: id, Sent: []string{"slack"}, Paged: true}, {ID: id + "gone", Sent: []string{"slack"}, Paged: true}}
			_, err := store.HoldDeliveries(ctx, hold, nil, nil)
			return err
		},
		"in a refused result": func(ctx context.Context, store PendingDeliveryStore, id string) error {
			_, left := toSend(id, "", nil)
			left.Version = 100 // it counts for nothing here
			if err := store.RecordDelivery(ctx, refOf(id), sent, left, one); !errors.Is(err, ErrDeliveryTaken) {
				return errors.Join(errors.New("the result was not refused"), err)
			}
			return nil
		},
	}
	for name, store := range pendingStores(t) {
		for way, tell := range ways {
			t.Run(name+" "+way, func(t *testing.T) {
				org, page := testOrg(), time.Hour
				id := org + "a"
				rec, d := toSend(id, org, &page)
				rec.NotifyStatus = "pending"
				add(t, store, DeliveryHold{Owner: "two", For: -time.Minute}, rec, d) // that process is gone
				if err := tell(t.Context(), store, id); err != nil {
					t.Fatal(err)
				}
				claimed, err := store.ClaimDeliveries(t.Context(), claimFor(org, "three"))
				if err != nil || len(claimed) != 1 {
					t.Fatalf("%d claimed, %v", len(claimed), err)
				}
				got := claimed[0]
				if got.PageIn != nil || !got.State.ToldPaged || !got.State.Channels[0].Done || got.State.Channels[1].Done {
					t.Errorf("the next process gets %+v, want the page and only slack done", got)
				}
			})
		}
		t.Run(name+" the owner learns it", func(t *testing.T) {
			org, page := testOrg(), time.Hour
			id := org + "a"
			rec, d := toSend(id, org, &page)
			add(t, store, two, rec, d)
			hold := one
			hold.Facts = []DeliveryFact{{ID: id, Sent: []string{"slack"}, Paged: true}}
			if _, err := store.HoldDeliveries(t.Context(), hold, nil, nil); err != nil {
				t.Fatal(err)
			}
			if check, err := store.TakePage(t.Context(), two, refOf(id)); err != nil || check.Holder != HeldByOwner || !check.Paged {
				t.Errorf("before its page the owner hears %+v, %v", check, err)
			}
			var news DeliveryDoneElsewhere
			for _, left := range []*PendingDelivery{d, nil} {
				if err := store.RecordDelivery(t.Context(), refOf(id), IncidentDelivery{}, left, two); !errors.As(err, &news) || !slices.Equal(news.Sent, []string{"slack"}) || !news.Paged {
					t.Fatalf("a result without it ended with %v (%+v)", err, news)
				}
			}
			d.PageIn, d.State.Channels[0].Done = nil, true
			if err := store.RecordDelivery(t.Context(), refOf(id), sent, d, two); err != nil {
				t.Fatalf("a result with it ended with %v", err)
			}
			if err := store.RecordDelivery(t.Context(), refOf(id), IncidentDelivery{}, nil, two); err != nil {
				t.Errorf("the last result ended with %v", err)
			}
		})
		t.Run(name+" several of one call", func(t *testing.T) {
			org := testOrg()
			first, second := org+"first", org+"second"
			for _, id := range []string{first, second} {
				rec, d := toSend(id, org, nil)
				add(t, store, DeliveryHold{Owner: "two", For: -time.Minute}, rec, d)
			}
			hold := one
			hold.Facts = []DeliveryFact{{ID: first, Sent: []string{"slack"}}, {ID: second, Sent: []string{"lark"}}, {ID: first, Sent: []string{"lark"}}}
			if _, err := store.HoldDeliveries(t.Context(), hold, nil, nil); err != nil {
				t.Fatal(err)
			}
			for _, d := range claims(t, store, claimFor(org, "three")) {
				if slack, lark := d.State.Channels[0].Done, d.State.Channels[1].Done; !lark || slack != (d.ID == first) {
					t.Errorf("%s has slack %t and lark %t", d.ID, slack, lark)
				}
			}
		})
		t.Run(name+" a page that is due", func(t *testing.T) {
			org := testOrg()
			due, waits := org+"due", org+"waits"
			for id, step := range map[string]DeliveryStep{due: StepPaging, waits: StepWaiting} {
				rec, d := toPage(id, org, time.Hour)
				d.Step, d.State.Channels = step, []DeliveryChannel{{Name: "slack", Done: true}, {Name: "lark", Done: true, Error: "no answer"}}
				add(t, store, DeliveryHold{Owner: "two", For: -time.Minute}, rec, d)
			}
			hold := one
			hold.Facts = []DeliveryFact{{ID: due, Paged: true, Sent: []string{}}, {ID: waits, Paged: true, Sent: []string{}}}
			if _, err := store.HoldDeliveries(t.Context(), hold, nil, nil); err != nil {
				t.Fatal(err)
			}
			claimed, err := store.ClaimDeliveries(t.Context(), claimFor(org, "three"))
			if err != nil || len(claimed) != 2 {
				t.Fatalf("%d claimed, %v; somebody has to write their last result", len(claimed), err)
			}
			for _, d := range claimed {
				if d.PageIn != nil || !d.State.ToldPaged || d.State.Channels[1].Error == "" {
					t.Errorf("claimed %+v, want no page and the failure of lark", d)
				}
			}
		})
		t.Run(name+" a page that only waits is not made", func(t *testing.T) {
			org, page := testOrg(), time.Hour
			id := org + "a"
			rec, d := toSend(id, org, &page)
			add(t, store, two, rec, d)
			_, left := toPage(id, org, page)
			if err := store.RecordDelivery(t.Context(), refOf(id), sent, left, one); !errors.Is(err, ErrDeliveryTaken) {
				t.Fatal(err)
			}
			if check, err := store.TakePage(t.Context(), two, refOf(id)); err != nil || check.Paged {
				t.Errorf("the owner hears %+v, %v, but nobody was paged", check, err)
			}
		})
	}
}

// The next start knows from the disk what was sent.
func TestFileStore_FactsAreOnDisk(t *testing.T) {
	dir, org := t.TempDir(), testOrg()
	open := func() PendingDeliveryStore {
		store, err := NewFile(FileOptions{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		return store.(PendingDeliveryStore)
	}
	first := open()
	rec, d := toSend(org, org, nil)
	add(t, first, DeliveryHold{Owner: "one", For: testHold}, rec, d)
	if _, err := first.HoldDeliveries(t.Context(), DeliveryHold{Owner: "one", For: testHold, Facts: []DeliveryFact{{ID: org, Sent: []string{"lark"}}}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	claimed, err := open().ClaimDeliveries(t.Context(), claimFor(org, "two"))
	if err != nil || len(claimed) != 1 || !claimed[0].State.Channels[1].Done {
		t.Fatalf("after a restart %+v is left, %v", claimed, err)
	}
}

// A delivery that nobody holds is paged by the first process that asks, and no
// other one.
func TestTakePage_TakesWhatWasHandedOver(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			org, page := testOrg(), time.Hour
			id := org + "a"
			one, two, three := DeliveryHold{Owner: "one", For: testHold}, DeliveryHold{Owner: "two", For: testHold}, DeliveryHold{Owner: "three", For: testHold}
			rec, d := toSend(id, org, &page)
			add(t, store, one, rec, d)
			if err := store.RecordDelivery(t.Context(), refOf(id), IncidentDelivery{}, d, DeliveryHold{Owner: "one"}); err != nil {
				t.Fatal(err)
			}
			if check, err := store.TakePage(t.Context(), two, refOf(id)); err != nil || check.Holder != HeldByOwner {
				t.Errorf("the first one to ask hears %+v, %v", check, err)
			}
			if check, err := store.TakePage(t.Context(), three, refOf(id)); err != nil || check.Holder != HeldByAnother {
				t.Errorf("the next one hears %+v, %v", check, err)
			}
		})
	}
}

// The questions before a page never take every connection of the urgent calls,
// so results can still be written.
func TestSplitIncidentWrites_PageChecksLeaveAConnection(t *testing.T) {
	p := &postgresProvider{db: openPostgresPool("postgres://nobody@127.0.0.1:1/none")}
	p.splitIncidentWrites("postgres://nobody@127.0.0.1:1/none", 20)
	t.Cleanup(func() { _ = p.db.Close(); _ = p.deliveryDB.Close() })
	if own := deliveryConnections(20); own < 2 || cap(p.pageChecks) >= own {
		t.Errorf("%d questions at once with %d connections", cap(p.pageChecks), own)
	}
}
