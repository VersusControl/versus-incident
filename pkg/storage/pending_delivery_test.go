package storage

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	testHold         = time.Hour
	testHistoryBytes = 64 << 10
)

func pendingStores(t *testing.T) map[string]PendingDeliveryStore {
	t.Helper()
	stores := map[string]PendingDeliveryStore{}
	for name, store := range deliveryStores(t) {
		stores[name] = store.(PendingDeliveryStore)
	}
	return stores
}

// testOrg keeps the deliveries of one test apart in a shared database.
func testOrg() string { return fmt.Sprintf("org-%d-%d", time.Now().UnixNano(), rand.Int()) }

func toSend(id, org string, page *time.Duration) (*IncidentRecord, *PendingDelivery) {
	return &IncidentRecord{ID: id, OrgID: org, Title: "disk full", CreatedAt: time.Now()},
		&PendingDelivery{DeliveryRef: refOf(id), OrgID: org, Step: StepSending, PageIn: page, State: DeliveryState{
			Routing: map[string]string{"slack_channel_id": "C2"}, Channels: []DeliveryChannel{{Name: "slack"}, {Name: "lark"}}}}
}

// toPage is what is left of a delivery that only waits for its page.
func toPage(id, org string, in time.Duration) (*IncidentRecord, *PendingDelivery) {
	rec, d := toSend(id, org, &in)
	d.Step, d.State.Channels = StepWaiting, nil
	return rec, d
}

func refOf(id string) DeliveryRef { return DeliveryRef{id, id} }

func add(t *testing.T, store PendingDeliveryStore, owner DeliveryHold, rec *IncidentRecord, d *PendingDelivery) {
	t.Helper()
	if err := store.AddIncidents(t.Context(), []*IncidentRecord{rec}, []*PendingDelivery{d}, owner); err != nil {
		t.Fatal(err)
	}
}

func claimFor(org, owner string) DeliveryClaim {
	return DeliveryClaim{OrgID: org, Hold: DeliveryHold{Owner: owner, For: testHold}, Pages: 100, Sends: 100, GiveUpAfter: 24 * time.Hour}
}

func claims(t *testing.T, store PendingDeliveryStore, claim DeliveryClaim) []*PendingDelivery {
	t.Helper()
	claimed, err := store.ClaimDeliveries(t.Context(), claim)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(claimed, func(a, b *PendingDelivery) int { return strings.Compare(a.ID, b.ID) })
	return claimed
}

func claimedIDs(t *testing.T, store PendingDeliveryStore, org, owner string) []string {
	t.Helper()
	ids := []string{}
	for _, d := range claims(t, store, claimFor(org, owner)) {
		ids = append(ids, d.ID)
	}
	return ids
}

// A delivery belongs to one process at a time: another gets it when the first
// one hands it over or its time is over, and only then. The first can't write a
// result any more.
func TestPendingDelivery_OneOwnerAtATime(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx, org := t.Context(), testOrg()
			one, two := DeliveryHold{Owner: "one", For: testHold}, DeliveryHold{Owner: "two", For: testHold}
			a, b, c := org+"a", org+"b", org+"c"
			var recs []*IncidentRecord
			var pending []*PendingDelivery
			for _, id := range []string{a, b, c} {
				rec, d := toSend(id, org, nil)
				recs, pending = append(recs, rec), append(pending, d)
			}
			if err := store.AddIncidents(ctx, recs, pending, one); err != nil {
				t.Fatal(err)
			}
			if got := claimedIDs(t, store, org, "two"); len(got) != 0 {
				t.Fatalf("claimed %v from a live owner", got)
			}
			// The time of a is over, b is handed over, c stays.
			for id, hold := range map[string]DeliveryHold{a: {Owner: "one", For: -time.Second}, b: {Owner: "one"}} {
				if holders, err := store.HoldDeliveries(ctx, hold, []string{id}, nil); err != nil || holders[id] != HeldByOwner {
					t.Fatalf("holders %v (%v)", holders, err)
				}
			}
			if got := claimedIDs(t, store, testOrg(), "two"); len(got) != 0 {
				t.Fatalf("claimed %v of another organization", got)
			}
			// Only b is known to be in nobody's hands.
			handedOver := claimFor(org, "two")
			handedOver.HandedOver = true
			if claimed := claims(t, store, handedOver); len(claimed) != 1 || claimed[0].ID != b {
				t.Fatalf("claimed %+v, want what was handed over", claimed)
			}
			claimed := claims(t, store, claimFor(org, "two"))
			if len(claimed) != 1 || claimed[0].ID != a {
				t.Fatalf("claimed %+v, want a", claimed)
			}
			if d := claimed[0]; d.IncidentID != a || d.State.Routing["slack_channel_id"] != "C2" || len(d.State.Channels) != 2 || d.PageIn != nil || d.Late || d.Unreadable || d.Step != StepSending {
				t.Fatalf("claimed %+v", d)
			}
			if got := claimedIDs(t, store, org, "three"); len(got) != 0 {
				t.Fatalf("claimed %v twice", got)
			}
			holders, err := store.HoldDeliveries(ctx, one, []string{a, b, c, org + "x"}, nil)
			if err != nil || !maps.Equal(holders, map[string]DeliveryHolder{a: HeldByAnother, b: HeldByAnother, c: HeldByOwner}) {
				t.Fatalf("holders %v (%v), want c with the first owner", holders, err)
			}
			if check, err := store.TakePage(ctx, one, refOf(a)); err != nil || check.Holder != HeldByAnother {
				t.Fatalf("check = %+v (%v)", check, err)
			}
			failed := IncidentDelivery{Channels: &ChannelDelivery{Status: "failed"}}
			if err := store.RecordDelivery(ctx, refOf(a), failed, nil, one); !errors.Is(err, ErrDeliveryTaken) {
				t.Fatalf("a result of the former owner: %v", err)
			}
			if rec, err := store.(Provider).GetIncident(a); err != nil || rec.NotifyStatus != "" {
				t.Fatalf("stored %+v (%v)", rec, err)
			}
			sent := IncidentDelivery{Channels: &ChannelDelivery{Status: "sent", Notified: []string{"slack"}}}
			if err := store.RecordDelivery(ctx, refOf(a), sent, nil, two); err != nil {
				t.Fatal(err)
			}
			if rec, err := store.(Provider).GetIncident(a); err != nil || rec.NotifyStatus != "sent" {
				t.Fatalf("stored %+v (%v)", rec, err)
			}
			// Done is another answer than taken.
			if err := store.RecordDelivery(ctx, refOf(a), sent, nil, two); !errors.Is(err, ErrDeliveryMissing) {
				t.Fatalf("a result after the last one: %v", err)
			}
			if check, err := store.TakePage(ctx, two, refOf(a)); err != nil || check.Holder != HeldByNone || check.Status != "sent" {
				t.Fatalf("check = %+v (%v), want it finished", check, err)
			}
			history, ok := store.(Lifecycle)
			if !ok {
				return // the file store has no delete
			}
			if err := history.DeleteByID(DomainIncidents, b); err != nil {
				t.Fatal(err)
			}
			if check, err := store.TakePage(ctx, two, refOf(b)); err != nil || check.Status != "" {
				t.Fatalf("check = %+v (%v), want no incident", check, err)
			}
			if err := store.RecordDelivery(ctx, refOf(b), sent, nil, two); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a result for a deleted incident: %v", err)
			}
			if holders, err := store.HoldDeliveries(ctx, two, []string{b}, nil); err != nil || len(holders) != 0 {
				t.Fatalf("holders %v (%v) of a deleted incident", holders, err)
			}
		})
	}
}

// Nobody has a delivery that waits for its page, until that is due. While the
// page is on its way it belongs to one process, whatever the time of the page.
func TestPendingDelivery_OnePagerAtATime(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx, org := t.Context(), testOrg()
			one, two := DeliveryHold{Owner: "one", For: testHold}, DeliveryHold{Owner: "two", For: testHold}
			over := -time.Minute
			sending, due, later := org+"sending", org+"due", org+"later"
			for id, page := range map[string]time.Duration{sending: over, due: over, later: 2 * time.Hour} {
				rec, d := toSend(id, org, &page)
				add(t, store, one, rec, d)
			}
			if got := claimedIDs(t, store, org, "two"); len(got) != 0 {
				t.Fatalf("claimed %v while the alerts are being sent", got)
			}
			// Channels that are not done, and a page that has started, keep their
			// owner although the page was due before.
			_, left := toSend(sending, org, &over)
			left.State.Channels[0].Done = true
			if err := store.RecordDelivery(ctx, refOf(sending), IncidentDelivery{}, left, one); err != nil {
				t.Fatal(err)
			}
			for _, step := range []DeliveryStep{StepPaging, StepWaiting} {
				if step == StepWaiting {
					// A late write does not free a page that has started.
					_, left := toPage(due, org, over)
					if err := store.RecordDelivery(ctx, refOf(due), IncidentDelivery{}, left, one); err != nil {
						t.Fatal(err)
					}
					if got := claims(t, store, claimFor(org, "two")); len(got) != 0 {
						t.Fatalf("claimed %+v while it is paged", got)
					}
					for id, page := range map[string]time.Duration{due: over, later: 2 * time.Hour} {
						if err := store.RecordDelivery(ctx, refOf(id), IncidentDelivery{}, nil, one); err != nil {
							t.Fatal(err)
						}
						_, d := toSend(id, org, &page)
						if err := store.AddIncidents(ctx, nil, []*PendingDelivery{d}, one); err != nil {
							t.Fatal(err)
						}
					}
				}
				for _, id := range []string{due, later} {
					_, left := toPage(id, org, over)
					left.Step = step
					if err := store.RecordDelivery(ctx, refOf(id), IncidentDelivery{Channels: &ChannelDelivery{Status: "sent"}}, left, one); err != nil {
						t.Fatal(err)
					}
				}
				// The time of the page is over in both cases, so its owner keeps it.
				got, want := claims(t, store, claimFor(org, "two")), 0
				if step == StepWaiting && len(got) == 0 {
					_, left := toPage(due, org, over)
					if err := store.RecordDelivery(ctx, refOf(due), IncidentDelivery{}, left, DeliveryHold{Owner: "one"}); err != nil {
						t.Fatal(err)
					}
					got, want = claims(t, store, claimFor(org, "two")), 1
				}
				if len(got) != want {
					t.Fatalf("%s: claimed %+v, want %d", step, got, want)
				}
				if want == 1 && (got[0].ID != due || got[0].Step != StepPaging || *got[0].PageIn > over || *got[0].PageIn < over-testHold) {
					t.Fatalf("claimed %+v, want the page that is due", got[0])
				}
			}
			if check, err := store.TakePage(ctx, one, refOf(due)); err != nil || check.Holder != HeldByAnother {
				t.Fatalf("check = %+v (%v), want it with the other process", check, err)
			}
			if check, err := store.TakePage(ctx, two, refOf(due)); err != nil || check.Holder != HeldByOwner || check.Acked || check.Resolved {
				t.Fatalf("check = %+v (%v)", check, err)
			}
			if holders, err := store.HoldDeliveries(ctx, one, []string{later}, nil); err != nil || holders[later] != HeldUntilPage {
				t.Fatalf("holders = %v (%v), want it with nobody", holders, err)
			}
			// It was sent, so it is never sent again.
			_, again := toSend(later, org, &over)
			if err := store.RecordDelivery(ctx, refOf(later), IncidentDelivery{}, again, one); !errors.Is(err, ErrDeliveryTaken) {
				t.Fatalf("back to sending: %v", err)
			}
			first := time.Now().UTC().Truncate(time.Millisecond)
			for _, at := range []time.Time{first, first.Add(time.Hour)} {
				if err := store.(Provider).UpdateIncidentAck(due, at); err != nil {
					t.Fatal(err)
				}
			}
			if check, err := store.TakePage(ctx, two, refOf(due)); err != nil || check.Holder != HeldByOwner || !check.Acked || check.Resolved {
				t.Fatalf("check = %+v (%v)", check, err)
			}
			if rec, err := store.(Provider).GetIncident(due); err != nil || !rec.AckedAt.Equal(first) {
				t.Fatalf("acknowledged at %v (%v), want the first time %v", rec.AckedAt, err, first)
			}
		})
	}
}

// A process that paged on-call while it could not reach the storage takes the
// delivery with its next renewal, unless another one has it by then.
func TestHoldDeliveries_TakesWhatWasPaged(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx, org, one, two := t.Context(), testOrg(), DeliveryHold{Owner: "one", For: testHold}, DeliveryHold{Owner: "two", For: testHold}
			paged, waits := org+"-paged", org+"-waits"
			for _, id := range []string{paged, waits} {
				rec, d := toPage(id, org, time.Hour)
				add(t, store, one, rec, d)
			}
			for _, test := range []struct {
				hold DeliveryHold
				want map[string]DeliveryHolder
			}{
				{one, map[string]DeliveryHolder{paged: HeldByOwner, waits: HeldUntilPage}},
				{two, map[string]DeliveryHolder{paged: HeldByAnother, waits: HeldUntilPage}},
			} {
				if holders, err := store.HoldDeliveries(ctx, test.hold, []string{paged, waits}, []string{paged}); err != nil || !maps.Equal(holders, test.want) {
					t.Fatalf("%s: holders %v (%v), want %v", test.hold.Owner, holders, err, test.want)
				}
			}
		})
	}
}

// Due pages have their own limit, and the sources take turns: one with many
// does not keep the page of another waiting.
func TestClaimDeliveries_SourcesTakeTurns(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			org := testOrg()
			for i := range 20 {
				rec, page := toPage(fmt.Sprintf("%spage-%02d", org, i), org, -time.Hour)
				page.State.Share = "flood"
				add(t, store, DeliveryHold{}, rec, page)
				rec, send := toSend(fmt.Sprintf("%ssend-%02d", org, i), org, nil)
				add(t, store, DeliveryHold{}, rec, send)
			}
			rec, quiet := toPage(org+"quiet", org, -time.Second)
			quiet.State.Share = "quiet"
			add(t, store, DeliveryHold{}, rec, quiet)
			claim := claimFor(org, "one")
			claim.Pages, claim.Sends = 2, 1
			claimed := claims(t, store, claim)
			if len(claimed) != 3 || !strings.Contains(claimed[0].ID, "page") || claimed[1].ID != org+"quiet" || !strings.Contains(claimed[2].ID, "send") {
				t.Fatalf("claimed %+v, want a page of each source and one send", claimed)
			}
		})
	}
}

// lookedLast makes the last look of any process at the deliveries as long ago
// as ago.
func lookedLast(t *testing.T, store PendingDeliveryStore, ago time.Duration) {
	t.Helper()
	at := time.Now().Add(-ago)
	switch store := store.(type) {
	case *memoryProvider:
		*store.deliveries.watch = deliveryWatch{seenAt: at}
	case *fileProvider:
		*store.deliveries.watch = deliveryWatch{seenAt: at}
	case *postgresProvider:
		if _, err := store.db.ExecContext(t.Context(), `INSERT INTO vs_incident_delivery_watch (seen_at) VALUES ($1)
			ON CONFLICT (only_row) DO UPDATE SET seen_at = $1, late_before = NULL`, at); err != nil {
			t.Fatal(err)
		}
	}
}

// Late is what was due before a time in which no process ran. A backlog that
// running processes have not come to is not.
func TestClaimDeliveries_OnlyTimeWithoutAProcessCounts(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			org := testOrg()
			for i := range 3 {
				rec, d := toSend(fmt.Sprintf("%sold-%d", org, i), org, nil)
				add(t, store, DeliveryHold{Owner: "gone", For: time.Duration(i-5) * time.Hour}, rec, d)
			}
			claim := claimFor(org, "one")
			claim.Sends, claim.GiveUpAfter = 1, time.Hour
			lookedLast(t, store, 5*time.Second)
			if got := claims(t, store, claim); len(got) != 1 || got[0].Late {
				t.Fatalf("claimed %+v, want one that is not late, because processes were running", got)
			}
			lookedLast(t, store, 2*time.Hour)
			claim.Hold.Running = 90 * time.Minute
			if got := claims(t, store, claim); len(got) != 1 || got[0].Late {
				t.Fatalf("claimed %+v, want one that is not late, because this process was running", got)
			}
			rec, fresh := toSend(org+"young", org, nil)
			add(t, store, DeliveryHold{Owner: "gone", For: -time.Minute}, rec, fresh)
			lookedLast(t, store, 2*time.Hour)
			claim.Hold.Running, claim.HandedOver = 0, true
			claims(t, store, claim) // does not hide that nobody was running
			if _, err := store.HoldDeliveries(t.Context(), claim.Hold, nil, nil); err != nil {
				t.Fatal(err)
			}
			claim.HandedOver, claim.Sends = false, 0
			claims(t, store, claim)
			claim.Sends = 2
			late := map[bool]int{}
			for _, d := range claims(t, store, claim) {
				late[d.Late]++
			}
			if late[true] != 1 || late[false] != 1 {
				t.Fatalf("late: %v, want the old one, and not the one of a minute ago", late)
			}
		})
	}
}

// One delivery that can't be read does not keep the others.
func TestClaimDeliveries_UnreadableOneIsMarked(t *testing.T) {
	store, ok := pendingStores(t)["postgres"].(*postgresProvider)
	if !ok {
		t.Skip("needs TEST_POSTGRES_DSN")
	}
	org := testOrg()
	for _, id := range []string{"a", "b"} {
		rec, d := toSend(org+id, org, nil)
		add(t, store, DeliveryHold{}, rec, d)
	}
	if _, err := store.db.ExecContext(t.Context(), `UPDATE vs_incident_deliveries SET state = '{"channels": 7}' WHERE id = $1`, org+"a"); err != nil {
		t.Fatal(err)
	}
	if got := claims(t, store, claimFor(org, "one")); len(got) != 2 || !got[0].Unreadable || got[1].Unreadable {
		t.Fatalf("claimed %+v, want both and the first marked", got)
	}
}

// A flood that nobody has sent yet costs a claim nothing: it finds the page of
// a quiet source at once, and what it took is not lost to anything that comes
// after.
func TestClaimDeliveries_LargeBacklog(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	const backlog = 300000
	if _, err := p.db.ExecContext(t.Context(), `
		INSERT INTO vs_incident_deliveries (id, incident_id, org_id, share, step, owner, expires_at, free_at, page_at, state)
		SELECT 'flood-' || n, 'flood-' || n, 'default', 'flood', CASE WHEN n % 2 = 0 THEN 'waiting' ELSE 'sending' END, '',
			now() - interval '3 hours' + n * interval '10 milliseconds', now() - interval '3 hours' + n * interval '10 milliseconds', now() - interval '3 hours' + n * interval '10 milliseconds', '{"share":"flood"}'
		FROM generate_series(1, $1::int) n`, backlog); err != nil {
		t.Fatal(err)
	}
	rec, quiet := toPage("quiet", "default", -time.Second)
	quiet.State.Share = "quiet"
	add(t, p, DeliveryHold{}, rec, quiet)
	read := func() (rows int64) {
		// What a session read counts when the session ends.
		if _, err := p.db.ExecContext(t.Context(), `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		if err := p.db.QueryRowContext(t.Context(), `SELECT seq_tup_read + idx_tup_fetch + (SELECT sum(idx_tup_read) FROM pg_stat_user_indexes WHERE relname = 'vs_incident_deliveries')
			FROM pg_stat_user_tables WHERE relname = 'vs_incident_deliveries'`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	flushUrgent := func() {
		if _, err := p.deliveryDB.ExecContext(t.Context(), `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
	}
	p.deliveryDB.SetMaxOpenConns(1)
	flushUrgent()
	before := read()
	claim := DeliveryClaim{Hold: DeliveryHold{Owner: "one", For: testHold}, Pages: 20, Sends: 20, GiveUpAfter: time.Hour}
	claimed := claims(t, p, claim)
	flushUrgent()
	if len(claimed) != 40 || !slices.ContainsFunc(claimed, func(d *PendingDelivery) bool { return d.ID == "quiet" }) {
		t.Fatalf("claimed %d without the quiet one", len(claimed))
	}
	if rows := read() - before; rows > backlog/20 {
		t.Fatalf("a claim of 40 read %d rows of %d, want no more than it may take of each source", rows, backlog)
	}
}

// With more sources than one claim looks at, each still gets its turn.
func TestClaimDeliveries_ManySources(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	const sources = 3*maxSourcesPerClaim + 7
	if _, err := p.db.ExecContext(t.Context(), `
		INSERT INTO vs_incident_deliveries (id, incident_id, org_id, share, step, owner, expires_at, free_at, page_at, queued, state)
		SELECT s || '-' || n, s || '-' || n, 'default', 'source-' || s, 'waiting', '', now(), now(), now(), TRUE, '{}'
		FROM generate_series(1, $1::int) s, generate_series(1, 100) n`, sources); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	claim := DeliveryClaim{Hold: DeliveryHold{Owner: "one", For: testHold}, Pages: maxSourcesPerClaim, GiveUpAfter: time.Hour}
	for range 5 {
		for _, d := range claims(t, p, claim) {
			source, _, _ := strings.Cut(d.ID, "-")
			seen[source] = true
		}
	}
	if len(seen) != sources {
		t.Fatalf("%d of %d sources had a turn in five claims", len(seen), sources)
	}

	counts, err := p.CountDeliveries(t.Context(), "a process", 1000000)
	if err != nil || len(counts) != sources || counts["source-7"] != 100 {
		t.Fatalf("counted %d sources, %d of one (%v)", len(counts), counts["source-7"], err)
	}
	some, err := p.CountDeliveries(t.Context(), "a process", 150)
	total := 0
	for _, count := range some {
		total += count
	}
	if err != nil || total != 150 {
		t.Fatalf("counted %d (%v), want no more than 150", total, err)
	}
}

// New alerts that fill every connection they may use, as during a flood on a
// slow disk, keep none of the calls waiting that decide who sends and pages.
func TestUrgentCalls_WorkWhileNewAlertsStall(t *testing.T) {
	dsn := worstCaseDatabase(t)
	p := worstCaseProvider(t, dsn, PostgresOptions{})
	hold := DeliveryHold{Owner: "one", For: testHold}
	rec, d := toSend("mine", "default", nil)
	add(t, p, hold, rec, d)
	rec, d = toPage("due", "default", -time.Second)
	add(t, p, hold, rec, d)
	stall := func(write func(context.Context, func(context.Context) error) error, slots chan struct{}, full int) (release func()) {
		held := make(chan struct{})
		var stalled sync.WaitGroup
		for range full - len(slots) {
			stalled.Go(func() { _ = write(context.Background(), func(context.Context) error { <-held; return nil }) })
		}
		eventually(t, "writes holding every slot they may", func() bool { return len(slots) == full })
		return sync.OnceFunc(func() { close(held); stalled.Wait() })
	}
	defer stall(p.intakeWrite, p.intakeWrites, cap(p.intakeWrites))()
	// Not even other incident writes keep the urgent ones waiting.
	release := stall(p.incidentWrite, p.incidentWrites, cap(p.incidentWrites))
	defer release()
	if holders, err := p.HoldDeliveries(t.Context(), hold, []string{"mine"}, nil); err != nil || holders["mine"] != HeldByOwner {
		t.Fatalf("renewal: %v %v", holders, err)
	}
	if got := claims(t, p, DeliveryClaim{Hold: hold, Pages: 1, GiveUpAfter: time.Hour}); len(got) != 1 {
		t.Fatalf("claim: %+v", got)
	}
	if check, err := p.TakePage(t.Context(), hold, refOf("due")); err != nil || check.Holder != HeldByOwner {
		t.Fatalf("page check: %+v %v", check, err)
	}
	if err := p.UpdateIncidentAck("due", time.Now()); err != nil {
		t.Fatalf("acknowledgement: %v", err)
	}
	release()
	if err := p.RecordDelivery(t.Context(), refOf("mine"), IncidentDelivery{Channels: &ChannelDelivery{Status: "sent"}}, nil, hold); err != nil {
		t.Fatalf("result: %v", err)
	}
	if err := p.WithdrawIncidents(t.Context(), "one", []string{"due"}); err != nil {
		t.Fatalf("withdrawal: %v", err)
	}
}

// Texts come from alerts and from the answers of channels, so they can hold
// anything. None of it keeps a result out of the storage.
func TestDeliveries_AnyBytesAreStored(t *testing.T) {
	const odd = "caf\xe9 \x00 \\u0000 end"
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			org, hold := testOrg(), DeliveryHold{Owner: "one", For: testHold}
			rec, d := toSend(org+"a", org, nil)
			rec.Title, rec.Service, rec.Source, rec.TeamID = odd, strings.Repeat("\xe9", 5000), odd, odd
			rec.Content = map[string]any{"text": odd, odd: []any{odd}}
			d.State.Routing = map[string]string{"email_subject": odd}
			d.State.Share, d.State.DeliveryID = odd, odd
			add(t, store, hold, rec, d)
			d.State.Channels[0] = DeliveryChannel{Name: "slack", Done: true, Error: odd}
			result := IncidentDelivery{Channels: &ChannelDelivery{Enabled: []string{"slack", odd}, Status: "failed", Error: odd}, OnCall: &OnCallDelivery{Error: odd}}
			if err := store.RecordDelivery(t.Context(), refOf(org+"a"), result, d, hold); err != nil {
				t.Fatalf("a result with more to do: %v", err)
			}
			if err := store.RecordDelivery(t.Context(), refOf(org+"a"), result, nil, hold); err != nil {
				t.Fatalf("the last result: %v", err)
			}
			got, err := store.(Provider).GetIncident(org + "a")
			if err != nil || got.NotifyStatus != "failed" || !strings.HasPrefix(got.NotifyError, "caf") || !strings.HasSuffix(got.NotifyError, `\u0000 end`) {
				t.Fatalf("stored %+v: %v", got, err)
			}
		})
	}
}

// What is withdrawn leaves no trace, unless another process has it.
func TestWithdrawIncidents(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			org := testOrg()
			for id, owner := range map[string]string{"mine": "one", "other": "two"} {
				rec, d := toSend(org+id, org, nil)
				add(t, store, DeliveryHold{Owner: owner, For: testHold}, rec, d)
			}
			if err := store.WithdrawIncidents(t.Context(), "one", []string{org + "mine", org + "other", org + "x"}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.(Provider).GetIncident(org + "mine"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("the withdrawn incident: %v", err)
			}
			if _, err := store.(Provider).GetIncident(org + "other"); err != nil {
				t.Fatalf("the incident of another process: %v", err)
			}
			if holders, err := store.HoldDeliveries(t.Context(), DeliveryHold{Owner: "two", For: testHold}, []string{org + "mine", org + "other"}, nil); err != nil || len(holders) != 1 {
				t.Fatalf("holders %v (%v)", holders, err)
			}
		})
	}
}

// An incident that is sent again has a second delivery, but waits for one page.
func TestAddIncidents_SecondDelivery(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx, org, one := t.Context(), testOrg(), DeliveryHold{Owner: "one", For: testHold}
			rec, first := toPage(org, org, time.Hour)
			add(t, store, one, rec, first)
			later := time.Hour
			_, second := toSend(org, org, &later)
			second.ID += "-2"
			if err := store.AddIncidents(ctx, nil, []*PendingDelivery{second}, one); !errors.Is(err, ErrDeliveryExists) {
				t.Fatalf("a second page: %v", err)
			}
			second.PageIn = nil
			if err := store.AddIncidents(ctx, nil, []*PendingDelivery{second}, one); err != nil {
				t.Fatal(err)
			}
			if err := store.RecordDelivery(ctx, second.DeliveryRef, IncidentDelivery{Channels: &ChannelDelivery{Status: "failed"}}, nil, one); err != nil {
				t.Fatal(err)
			}
			if holders, err := store.HoldDeliveries(ctx, one, []string{org, second.ID}, nil); err != nil || !maps.Equal(holders, map[string]DeliveryHolder{org: HeldUntilPage}) {
				t.Fatalf("holders %v (%v), want the first alone", holders, err)
			}
			if rec, err := store.(Provider).GetIncident(org); err != nil || rec.NotifyStatus != "failed" {
				t.Fatalf("stored %+v (%v)", rec, err)
			}
		})
	}
}

// The outcome of the channels goes onto the incident once, also when the
// storage went back to a time before that. What came later is kept.
func TestRecordDelivery_WritesTheChannelsOnce(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx, org, one := t.Context(), testOrg(), DeliveryHold{Owner: "one", For: time.Minute}
			provider := store.(Provider)
			record := func(id, failure string, left *PendingDelivery) *IncidentRecord {
				t.Helper()
				result := IncidentDelivery{Channels: &ChannelDelivery{Status: "failed", Error: failure}}
				if err := store.RecordDelivery(ctx, refOf(id), result, left, one); err != nil {
					t.Fatal(err)
				}
				rec, err := provider.GetIncident(id)
				if err != nil {
					t.Fatal(err)
				}
				return rec
			}
			soon := time.Hour
			sent, paged := "sent-"+org, "paged-"+org
			rec, d := toSend(sent, org, &soon)
			add(t, store, one, rec, d)
			if rec := record(sent, "first", nil); rec.NotifyError != "first" {
				t.Fatalf("the incident says %q", rec.NotifyError)
			}
			rec, d = toSend(paged, org, &soon)
			add(t, store, one, rec, d)
			_, waits := toPage(paged, org, time.Hour)
			if rec := record(paged, "first", waits); rec.NotifyError != "first" {
				t.Fatalf("the incident says %q", rec.NotifyError)
			}
			if rec := record(paged, "second", nil); rec.NotifyError != "first" {
				t.Fatalf("the result of the page changed the channels to %q", rec.NotifyError)
			}
		})
	}
}

// New incidents are stored all or not at all, and never over another one. A
// delivery can be added for an incident that is stored, unless it has one.
func TestAddIncidents_AllOrNothing(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx, org, one := t.Context(), testOrg(), DeliveryHold{Owner: "one", For: testHold}
			first, d := toSend(org+"1", org, nil)
			if err := store.AddIncidents(ctx, []*IncidentRecord{first}, nil, one); err != nil {
				t.Fatal(err)
			}
			second, _ := toSend(org+"2", org, nil)
			again, _ := toSend(org+"1", org, nil)
			again.Title = "replaced"
			if err := store.AddIncidents(ctx, []*IncidentRecord{second, again}, nil, one); !errors.Is(err, ErrIncidentExists) {
				t.Fatalf("an incident that exists: %v", err)
			}
			if err := store.AddIncidents(ctx, []*IncidentRecord{second, {}}, nil, one); err == nil {
				t.Fatal("an incident without an ID was accepted")
			}
			if _, err := store.(Provider).GetIncident(org + "2"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("part of a refused batch is stored: %v", err)
			}
			if rec, err := store.(Provider).GetIncident(org + "1"); err != nil || rec.Title != "disk full" {
				t.Fatalf("stored %+v (%v)", rec, err)
			}
			if err := store.AddIncidents(ctx, nil, []*PendingDelivery{d}, one); err != nil {
				t.Fatal(err)
			}
			if err := store.AddIncidents(ctx, []*IncidentRecord{second}, []*PendingDelivery{d}, DeliveryHold{Owner: "two", For: testHold}); !errors.Is(err, ErrDeliveryExists) {
				t.Fatalf("a second delivery: %v", err)
			}
			if _, err := store.(Provider).GetIncident(org + "2"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("part of a refused batch is stored: %v", err)
			}
			if holders, err := store.HoldDeliveries(ctx, one, []string{org + "1"}, nil); err != nil || holders[org+"1"] != HeldByOwner {
				t.Fatalf("holders = %v (%v), want it with the first owner", holders, err)
			}
		})
	}
}

// An assignment changes nothing else.
func TestAssignIncident_KeepsTheRest(t *testing.T) {
	for name, store := range deliveryStores(t) {
		t.Run(name, func(t *testing.T) {
			id := testOrg()
			if err := store.SaveIncident(&IncidentRecord{ID: id, Title: "disk full", CreatedAt: time.Now(), NotifyStatus: "pending"}); err != nil {
				t.Fatal(err)
			}
			if err := store.(IncidentAssigner).AssignIncident(id, "team", []string{"m1", "m2"}); err != nil {
				t.Fatal(err)
			}
			rec, err := store.GetIncident(id)
			if err != nil || rec.AssignedTeamID != "team" || len(rec.AssignedMemberIDs) != 2 || rec.NotifyStatus != "pending" || rec.Title != "disk full" {
				t.Fatalf("stored %+v (%v)", rec, err)
			}
			if err := store.(IncidentAssigner).AssignIncident(id+"x", "team", nil); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a missing incident: %v", err)
			}
		})
	}
}

// A service name too long for the database index is stored in part, the same
// part in every store.
func TestSaveIncident_LongServiceName(t *testing.T) {
	letters := []rune("abcdefghijklmnopqrstuvwxyz0123456789éüß漢字")
	random := rand.New(rand.NewSource(1))
	var long strings.Builder
	for range 6000 {
		long.WriteRune(letters[random.Intn(len(letters))])
	}
	for name, store := range deliveryStores(t) {
		t.Run(name, func(t *testing.T) {
			for _, rec := range []*IncidentRecord{
				{Service: long.String()},
				{Content: map[string]interface{}{"service": long.String()}},
			} {
				rec.ID = testOrg()
				rec.OrgID, rec.CreatedAt = rec.ID, time.Now()
				if err := store.(PendingDeliveryStore).AddIncidents(t.Context(), []*IncidentRecord{rec}, nil, DeliveryHold{}); err != nil {
					t.Fatal(err)
				}
				kept, err := store.GetIncident(rec.ID)
				if err != nil {
					t.Fatal(err)
				}
				service := kept.ServiceLabel()
				if len(service) > maxServiceBytes || len(service) < maxServiceBytes-utf8.UTFMax || !utf8.ValidString(service) || !strings.HasPrefix(long.String(), service) {
					t.Fatalf("service has %d bytes, valid %v", len(service), utf8.ValidString(service))
				}
			}
		})
	}
}

func openFileStore(t *testing.T, dir string, options FileOptions) *fileProvider {
	t.Helper()
	options.DataDir = dir
	store, err := NewFile(options)
	if err != nil {
		t.Fatal(err)
	}
	return store.(*fileProvider)
}

// What a process had not finished is claimed by the next one that opens the
// directory: a send at once, a page when it is due.
func TestFileStore_DeliveriesSurviveARestart(t *testing.T) {
	dir, later := t.TempDir(), time.Hour
	store := openFileStore(t, dir, FileOptions{})
	hold := DeliveryHold{Owner: "one", For: testHold}
	for _, id := range []string{"send", "page"} {
		rec, d := toSend(id, "default", &later)
		if id == "page" {
			rec, d = toPage(id, "default", later)
		}
		add(t, store, hold, rec, d)
	}
	fresh := openFileStore(t, dir, FileOptions{})
	claim := claimFor("default", "two")
	claim.HandedOver, claim.GiveUpAfter = true, time.Hour
	claimed := claims(t, fresh, claim)
	if len(claimed) != 1 || claimed[0].ID != "send" || claimed[0].State.Routing["slack_channel_id"] != "C2" || claimed[0].PageIn == nil {
		t.Fatalf("claimed %+v, want the send", claimed)
	}
	if fresh.deliveries.byID["page"] == nil {
		t.Fatal("the page is forgotten")
	}
}

// Incidents that wait to be sent are not dropped to make room, after a restart
// either. When they need all the room, a new one is refused and leaves no trace.
func TestFileStore_PendingIncidentsAreNotTrimmed(t *testing.T) {
	dir, hold := t.TempDir(), DeliveryHold{Owner: "one", For: testHold}
	options := FileOptions{MaxIncidents: 5, MaxHistoryBytes: testHistoryBytes}
	store := openFileStore(t, dir, options)
	save := func(id string, waits bool) error {
		rec, d := toSend(id, "default", nil)
		rec.Content = map[string]interface{}{"text": strings.Repeat("x", testHistoryBytes/20)}
		var pending []*PendingDelivery
		if waits {
			pending = append(pending, d)
		}
		return store.AddIncidents(t.Context(), []*IncidentRecord{rec}, pending, hold)
	}
	stored := 0
	for ; stored < 100; stored++ {
		if err := save(fmt.Sprint("waits-", stored), true); errors.Is(err, ErrHistoryFull) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if stored < 6 || stored == 100 {
		t.Fatalf("%d waiting incidents fit, want more than the count limit and an end", stored)
	}
	for i := range 10 {
		if err := save(fmt.Sprint("done-", i), false); err != nil {
			t.Fatal(err)
		}
	}
	check := func(store *fileProvider) {
		t.Helper()
		for i := range stored {
			if _, err := store.GetIncident(fmt.Sprint("waits-", i)); err != nil {
				t.Fatalf("waiting incident %d of %d: %v", i, stored, err)
			}
		}
		if _, err := store.GetIncident(fmt.Sprint("waits-", stored)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the refused incident: %v", err)
		}
	}
	check(store)
	check(openFileStore(t, dir, options))
	if err := store.RecordDelivery(t.Context(), refOf("waits-0"), IncidentDelivery{}, nil, hold); err != nil {
		t.Fatal(err)
	}
	if err := save("another", true); err != nil {
		t.Fatalf("no room after one was sent: %v", err)
	}
}

// Those that wait take no place of the others under the count limit, so the
// alerts of a flood that were not sent can still be found.
func TestFileStore_WaitingIncidentsLeaveThePlacesOfTheOthers(t *testing.T) {
	store := openFileStore(t, t.TempDir(), FileOptions{MaxIncidents: 5})
	for i := range 40 {
		rec, d := toSend(fmt.Sprint("i-", i), "default", nil)
		var pending []*PendingDelivery
		if i%2 == 0 {
			pending = append(pending, d)
		}
		if err := store.AddIncidents(t.Context(), []*IncidentRecord{rec}, pending, DeliveryHold{Owner: "one", For: testHold}); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.incidents) != 25 {
		t.Fatalf("%d incidents are kept, want the 20 that wait and 5 others", len(store.incidents))
	}
}

// An incident whose write failed is not written by the next save.
func TestFileStore_FailedWriteLeavesNothing(t *testing.T) {
	dir, hold := t.TempDir(), DeliveryHold{Owner: "one", For: testHold}
	store := openFileStore(t, dir, FileOptions{})
	kept, _ := toSend("kept", "default", nil)
	if err := store.SaveIncident(kept); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(dir, incidentsFile)
	aside := filepath.Join(t.TempDir(), "aside")
	if err := errors.Join(os.Rename(blocked, aside), os.Mkdir(blocked, 0o755)); err != nil {
		t.Fatal(err)
	}
	rec, d := toSend("lost", "default", nil)
	if err := store.AddIncidents(t.Context(), []*IncidentRecord{rec}, []*PendingDelivery{d}, hold); err == nil {
		t.Fatal("the write did not fail")
	}
	if err := store.SaveIncident(rec); err == nil {
		t.Fatal("the write did not fail")
	}
	if err := errors.Join(os.Remove(blocked), os.Rename(aside, blocked)); err != nil {
		t.Fatal(err)
	}
	next, _ := toSend("next", "default", nil)
	if err := store.SaveIncident(next); err != nil {
		t.Fatal(err)
	}
	for name, store := range map[string]*fileProvider{"open": store, "opened again": openFileStore(t, dir, FileOptions{})} {
		if recs, err := store.ListIncidents(0); err != nil || len(recs) != 2 || len(store.deliveries.byID) != 0 {
			t.Errorf("%s: %d incidents and %d deliveries (%v), want the two that were saved", name, len(recs), len(store.deliveries.byID), err)
		}
	}
}

// A panic while a record is changed or merged does not lock the store.
func TestFileStore_PanicKeepsTheStoreUsable(t *testing.T) {
	store := openFileStore(t, t.TempDir(), FileOptions{})
	rec, _ := toSend("one", "default", nil)
	if err := store.SaveIncident(rec); err != nil {
		t.Fatal(err)
	}
	for name, panics := range map[string]func(){
		"update": func() { _ = store.updateIncident("one", func(*IncidentRecord) { panic("boom") }) },
		"merge": func() {
			_ = store.saveIncident(rec, func(_, _ *IncidentRecord) *IncidentRecord { panic("boom") })
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s did not panic", name)
				}
			}()
			panics()
		}()
		if !store.mu.TryLock() {
			t.Fatalf("%s: the store is locked", name)
		}
		store.mu.Unlock()
		if err := store.UpdateIncidentAck("one", time.Now()); err != nil {
			t.Errorf("%s: the next write: %v", name, err)
		}
	}
}

// A rename is made to last, and a file that a killed write left behind goes
// at the next start. One that may still be written stays.
func TestFileStore_RenamesLastAndLeftoversGo(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	synced := map[string]bool{}
	previous := syncDir
	t.Cleanup(func() { syncDir = previous })
	syncDir = func(d *os.File) error { synced[d.Name()] = true; return previous(d) }
	store := openFileStore(t, dir, FileOptions{})
	rec, _ := toSend("one", "default", nil)
	if err := store.SaveIncident(rec); err != nil {
		t.Fatal(err)
	}
	if !synced[dir] {
		t.Errorf("synced %v, want %s after the incidents were written", synced, dir)
	}
	before := len(synced)
	if err := store.WriteBlob("models/settings/one", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if len(synced) != before+1 {
		t.Errorf("synced %v, want the directory of the blob too", synced)
	}
	old, fresh := filepath.Join(dir, "."+incidentsFile+".1.tmp"), filepath.Join(dir, "."+incidentsFile+".2.tmp")
	for _, path := range []string{old, fresh} {
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	openFileStore(t, dir, FileOptions{})
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old temporary file: %v, want it gone", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("the new temporary file: %v, want it kept", err)
	}
}

// Only alerts that still have to be sent count for the limit, and a process
// knows its own itself.
func TestCountDeliveries(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			mine, theirs := DeliveryHold{Owner: ("mine" + testOrg()), For: testHold}, DeliveryHold{Owner: ("theirs" + testOrg()), For: testHold}
			source := ("source" + testOrg())
			put := func(hold DeliveryHold, change func(*PendingDelivery)) string {
				rec, d := toSend(("count" + testOrg()), "default", nil)
				d.State.Share, d.Queued = source, true
				change(d)
				add(t, store, hold, rec, d)
				return rec.ID
			}
			count := func() int {
				t.Helper()
				counts, err := store.(DeliveryCounter).CountDeliveries(t.Context(), mine.Owner, 1000000)
				if err != nil {
					t.Fatal(err)
				}
				return counts[source]
			}
			put(mine, func(*PendingDelivery) {})
			put(theirs, func(d *PendingDelivery) { d.Queued = false })
			if got := count(); got != 0 {
				t.Fatalf("counted %d, want neither its own nor one that has nothing to send", got)
			}
			put(theirs, func(*PendingDelivery) {})
			left := put(DeliveryHold{Owner: mine.Owner}, func(*PendingDelivery) {})
			if got := count(); got != 2 {
				t.Fatalf("counted %d, want the one of another process and the one nobody has", got)
			}
			// Its result says that nothing is to be sent any more.
			if claimed := claims(t, store, DeliveryClaim{Hold: mine, Sends: 1000, GiveUpAfter: time.Hour}); !slices.ContainsFunc(claimed, func(d *PendingDelivery) bool { return d.ID == left && d.Queued }) {
				t.Fatal("the one that was left was not claimed as one to send")
			}
			if got := count(); got != 1 {
				t.Fatalf("counted %d after a claim, want 1", got)
			}
			_, d := toSend(left, "default", nil)
			d.State.Share = source
			if err := store.RecordDelivery(t.Context(), refOf(left), IncidentDelivery{}, d, DeliveryHold{Owner: mine.Owner}); err != nil {
				t.Fatal(err)
			}
			if got := count(); got != 1 {
				t.Fatalf("counted %d, one of them has nothing to send", got)
			}
		})
	}
}

// An alert that was refused is removed also when it was stored for whoever
// takes it, but not when a process has taken it.
func TestWithdrawIncidents_RemovesWhatNobodyHas(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			mine, theirs := DeliveryHold{Owner: "mine", For: testHold}, DeliveryHold{Owner: "theirs", For: testHold}
			free, freeLeft := toSend(("free" + testOrg()), "default", nil)
			taken, takenLeft := toSend(("taken" + testOrg()), "default", nil)
			add(t, store, DeliveryHold{Owner: mine.Owner}, free, freeLeft)
			add(t, store, theirs, taken, takenLeft)
			if err := store.WithdrawIncidents(t.Context(), mine.Owner, []string{free.ID, taken.ID}); err != nil {
				t.Fatal(err)
			}
			saved := store.(Provider)
			if _, err := saved.GetIncident(free.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("the one nobody had is still there: %v", err)
			}
			if _, err := saved.GetIncident(taken.ID); err != nil {
				t.Errorf("the one of another process is gone: %v", err)
			}
		})
	}
}

// What an incident says of a channel that got the alert in another form is kept
// through every write, and is part of lists too.
func TestNotifyNotes_AreKept(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			saved, notes := store.(Provider), map[string]string{"lark": "Sent as a short version."}
			hold := DeliveryHold{Owner: "one", For: testHold}
			rec, d := toSend(("notes" + testOrg()), "default", nil)
			add(t, store, hold, rec, d)
			result := IncidentDelivery{Channels: &ChannelDelivery{Enabled: []string{"lark"}, Notified: []string{"lark"}, Status: "sent", Notes: notes}}
			if err := store.RecordDelivery(t.Context(), d.DeliveryRef, result, nil, hold); err != nil {
				t.Fatal(err)
			}
			check := func(when string) {
				t.Helper()
				got, err := saved.GetIncident(rec.ID)
				if err != nil || !maps.Equal(got.NotifyNotes, notes) {
					t.Fatalf("%s: notes = %v, %v", when, got, err)
				}
			}
			check("after the result")
			if err := saved.UpdateIncidentAck(rec.ID, time.Now()); err != nil {
				t.Fatal(err)
			}
			check("after an acknowledgement")
			got, err := saved.GetIncident(rec.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := saved.SaveIncident(got); err != nil {
				t.Fatal(err)
			}
			check("after a save")
			listed, err := saved.ListIncidents(0)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(listed, func(r *IncidentRecord) bool { return r.ID == rec.ID && maps.Equal(r.NotifyNotes, notes) }) {
				t.Fatal("the list does not have the notes")
			}
			// The next result is without a note.
			result.Channels.Notes = nil
			if err := saved.(IncidentDeliveryStore).RecordIncidentDelivery(rec.ID, result); err != nil {
				t.Fatal(err)
			}
			if got, err := saved.GetIncident(rec.ID); err != nil || len(got.NotifyNotes) != 0 {
				t.Fatalf("notes = %v, %v; want none", got, err)
			}
		})
	}
}

// brokenHistory makes every write of the incidents fail until mend is called.
func brokenHistory(t *testing.T, dir string) (mend func()) {
	t.Helper()
	path, aside := filepath.Join(dir, incidentsFile), filepath.Join(t.TempDir(), "aside")
	if err := errors.Join(os.Rename(path, aside), os.Mkdir(path, 0o755)); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := errors.Join(os.Remove(path), os.Rename(aside, path)); err != nil {
			t.Fatal(err)
		}
	}
}

// A save answers with what happened to its own incident. The failed write of
// another call that covered it is its own failure, also when the next works.
func TestFileStore_SaveCoveredByAFailedWriteFails(t *testing.T) {
	dir, hold := t.TempDir(), DeliveryHold{Owner: "one", For: testHold}
	store := openFileStore(t, dir, FileOptions{})
	first, _ := toSend("first", "default", nil)
	if err := store.SaveIncident(first); err != nil {
		t.Fatal(err)
	}
	mend := brokenHistory(t, dir)
	rec, d := toSend("second", "default", nil)
	added, err := store.addLocked([]*IncidentRecord{rec}, []*PendingDelivery{d}, hold)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.persistIncidents(); err == nil { // of another call
		t.Fatal("the write worked")
	}
	mend()
	if err := store.persistAdded(added); err == nil {
		t.Fatal("the save says it worked")
	}
	again := openFileStore(t, dir, FileOptions{})
	if _, err := again.GetIncident("second"); !errors.Is(err, ErrNotFound) || len(again.deliveries.byID) != 0 {
		t.Fatalf("the incident is there (%v) with %d deliveries, although its save failed", err, len(again.deliveries.byID))
	}
	// The other way round: it is on disk, and a later write fails.
	rec, d = toSend("third", "default", nil)
	if added, err = store.addLocked([]*IncidentRecord{rec}, []*PendingDelivery{d}, hold); err != nil {
		t.Fatal(err)
	}
	if err := store.persistIncidents(); err != nil {
		t.Fatal(err)
	}
	mend = brokenHistory(t, dir)
	if err := store.persistAdded(added); err != nil {
		t.Fatalf("the save of an incident on disk failed: %v", err)
	}
	mend()
	if _, err := store.GetIncident("third"); err != nil {
		t.Fatalf("the incident on disk is forgotten: %v", err)
	}
}

// A result or a removal whose write failed reaches the disk when it is tried
// again, although nothing is left to change in memory.
func TestFileStore_FailedChangesAreWrittenLater(t *testing.T) {
	dir, hold := t.TempDir(), DeliveryHold{Owner: "one", For: testHold}
	store := openFileStore(t, dir, FileOptions{})
	for _, id := range []string{"result", "removal"} {
		rec, d := toSend(id, "default", nil)
		add(t, store, hold, rec, d)
	}
	sent := IncidentDelivery{Channels: &ChannelDelivery{Status: "sent"}}
	record := func() error { return store.RecordDelivery(t.Context(), refOf("result"), sent, nil, hold) }
	remove := func() error { return store.WithdrawIncidents(t.Context(), hold.Owner, []string{"removal"}) }
	for name, change := range map[string]func() error{"result": record, "removal": remove} {
		mend := brokenHistory(t, dir)
		if err := change(); err == nil {
			t.Fatalf("%s: the write worked", name)
		}
		if err := change(); err == nil || errors.Is(err, ErrDeliveryMissing) {
			t.Fatalf("%s: the second try says %v while nothing can be written", name, err)
		}
		mend()
		if err := change(); err != nil && !errors.Is(err, ErrDeliveryMissing) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	again := openFileStore(t, dir, FileOptions{})
	if rec, err := again.GetIncident("result"); err != nil || rec.NotifyStatus != "sent" {
		t.Errorf("result: %+v, %v", rec, err)
	}
	if _, err := again.GetIncident("removal"); !errors.Is(err, ErrNotFound) || len(again.deliveries.byID) != 0 {
		t.Errorf("removal: %v, and %d deliveries", err, len(again.deliveries.byID))
	}
}

// A claim says whether the owner before was gone while the alert still had to
// be sent, and how often a process was gone while it was sending it.
func TestClaimDeliveries_SaysWhatWasAbandoned(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			org := testOrg()
			gone := DeliveryHold{Owner: "gone", For: time.Nanosecond}
			next := func(owner string) *PendingDelivery {
				t.Helper()
				var claimed []*PendingDelivery
				eventually(t, "it can be claimed", func() bool {
					claimed = claims(t, store, claimFor(org, owner))
					return len(claimed) == 1
				})
				return claimed[0]
			}
			id := "abandoned" + org
			rec, d := toSend(id, org, nil)
			add(t, store, gone, rec, d)
			if got := next("second"); !got.Abandoned || got.Crashes != 0 {
				t.Fatalf("abandoned %v after %d crashes, want true and 0", got.Abandoned, got.Crashes)
			}
			// The second counts its send and is gone.
			d.Crashes = 1
			if err := store.RecordDelivery(t.Context(), refOf(id), IncidentDelivery{}, d, DeliveryHold{Owner: "second", For: time.Nanosecond}); err != nil {
				t.Fatal(err)
			}
			if got := next("third"); !got.Abandoned || got.Crashes != 1 {
				t.Fatalf("abandoned %v after %d crashes, want true and 1", got.Abandoned, got.Crashes)
			}
			// The third hands it over.
			if err := store.RecordDelivery(t.Context(), refOf(id), IncidentDelivery{}, d, DeliveryHold{Owner: "third"}); err != nil {
				t.Fatal(err)
			}
			if got := next("fourth"); got.Abandoned || got.Crashes != 1 {
				t.Fatalf("abandoned %v after %d crashes, want false and 1", got.Abandoned, got.Crashes)
			}
		})
	}
}

// The file keeps what a claim must know after the process was gone.
func TestFileStore_KnowsWhatWasAbandoned(t *testing.T) {
	dir, org := t.TempDir(), "default"
	hold := DeliveryHold{Owner: "one", For: testHold}
	store := openFileStore(t, dir, FileOptions{})
	for _, id := range []string{"left", "handed over"} {
		rec, d := toSend(id, org, nil)
		add(t, store, hold, rec, d)
		if id == "handed over" {
			if err := store.RecordDelivery(t.Context(), refOf(id), IncidentDelivery{}, d, DeliveryHold{Owner: "one"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for start, want := range []map[string]bool{
		{"left": true, "handed over": false},
		// The process before had both.
		{"left": true, "handed over": true},
	} {
		// A write for something else changes nothing of it.
		store = openFileStore(t, dir, FileOptions{})
		other, _ := toSend(fmt.Sprint("other", start), org, nil)
		if err := store.SaveIncident(other); err != nil {
			t.Fatal(err)
		}
		store = openFileStore(t, dir, FileOptions{})
		for _, d := range claims(t, store, claimFor(org, "next")) {
			if d.Abandoned != want[d.ID] {
				t.Errorf("start %d: %s is abandoned: %v, want %v", start, d.ID, d.Abandoned, want[d.ID])
			}
		}
	}
}

// A result that arrives after a later one changes nothing: it can free a
// delivery that its process works on again, or bring back an old state.
func TestRecordDelivery_OlderResultIsRefused(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			org, one := testOrg(), DeliveryHold{Owner: "one", For: testHold}
			id := org + "a"
			rec, d := toSend(id, org, nil)
			add(t, store, one, rec, d)
			left := func(version int64) *PendingDelivery {
				_, left := toSend(id, org, nil)
				left.Version = version
				return left
			}
			if err := store.RecordDelivery(t.Context(), refOf(id), IncidentDelivery{}, left(2), one); err != nil {
				t.Fatal(err)
			}
			if err := store.RecordDelivery(t.Context(), refOf(id), IncidentDelivery{}, left(1), DeliveryHold{Owner: "one"}); !errors.Is(err, ErrDeliveryTaken) {
				t.Errorf("the older result ended with %v, want a refusal", err)
			}
			if got := claimedIDs(t, store, org, "two"); len(got) > 0 {
				t.Error("the older result handed the delivery over")
			}
		})
	}
}

// A renewal does not take back what the process has just handed over: nobody
// works on it then, and the others would wait until that hold is over.
func TestHoldDeliveries_LeavesWhatWasHandedOver(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			org, one, page := testOrg(), DeliveryHold{Owner: "one", For: testHold}, time.Hour
			id := org + "a"
			rec, d := toSend(id, org, &page)
			add(t, store, one, rec, d)
			if err := store.RecordDelivery(t.Context(), refOf(id), IncidentDelivery{}, d, DeliveryHold{Owner: "one"}); err != nil {
				t.Fatal(err)
			}
			for _, paged := range [][]string{nil, {id}} {
				if holders, err := store.HoldDeliveries(t.Context(), one, []string{id}, paged); err != nil || holders[id] != HeldByAnother {
					t.Errorf("the renewal says %v (%v), want that somebody else may have it", holders[id], err)
				}
			}
			if got := claimedIDs(t, store, org, "two"); len(got) != 1 {
				t.Errorf("another process gets %d deliveries, want the one handed over", len(got))
			}
		})
	}
}

// While new alerts hold all the connections they may have, one that was
// accepted before is still stored. A page check leaves one to the renewals.
func TestPostgres_ConnectionsThatOthersLeave(t *testing.T) {
	p, ok := pendingStores(t)["postgres"].(*postgresProvider)
	if !ok {
		t.Skip("needs TEST_POSTGRES_DSN")
	}
	org := testOrg()
	fill := func(slots chan struct{}) {
		for range cap(slots) {
			slots <- struct{}{}
		}
		t.Cleanup(func() {
			for range cap(slots) {
				<-slots
			}
		})
	}
	fill(p.intakeWrites)
	rec, d := toSend(org+"new", org, nil)
	ctx, cancel := context.WithCancel(t.Context())
	added := make(chan error, 1)
	go func() {
		added <- p.AddIncidents(ctx, []*IncidentRecord{rec}, []*PendingDelivery{d}, DeliveryHold{Owner: "one", For: testHold})
	}()
	rec2, d2 := toSend(org+"again", org, nil)
	if err := p.AddIncidents(t.Context(), []*IncidentRecord{rec2}, []*PendingDelivery{d2}, DeliveryHold{Owner: "one", For: testHold, Again: true}); err != nil {
		t.Fatalf("an alert that was accepted before is not stored: %v", err)
	}
	cancel()
	if err := waitFor(t, added, "the save of the new alert"); !errors.Is(err, ErrTooManyWrites) {
		t.Fatalf("the new alert got %v, want too many writes", err)
	}

	if p.pageChecks == nil {
		t.Fatal("page checks may take every connection")
	}
	fill(p.pageChecks)
	checkCtx, stop := context.WithCancel(t.Context())
	checked := make(chan error, 1)
	go func() {
		_, err := p.TakePage(checkCtx, DeliveryHold{Owner: "one", For: testHold}, d2.DeliveryRef)
		checked <- err
	}()
	if holders, err := p.HoldDeliveries(t.Context(), DeliveryHold{Owner: "one", For: testHold}, []string{d2.ID}, nil); err != nil || holders[d2.ID] != HeldByOwner {
		t.Fatalf("the renewal got %v, %v", holders, err)
	}
	stop()
	if err := waitFor(t, checked, "the page check"); err == nil {
		t.Fatal("a page check took the connection that is left to the renewals")
	}
}

// Large incidents that wait to be sent leave room for small ones.
func TestFileStore_LargePendingIncidentsLeaveRoom(t *testing.T) {
	const room = 40 * largeIncident
	store := openFileStore(t, t.TempDir(), FileOptions{MaxHistoryBytes: room})
	fill := func(name string, text int) (stored int) {
		for ; stored < 1000; stored++ {
			rec, d := toSend(fmt.Sprint(name, "-", stored), "default", nil)
			rec.Content = map[string]interface{}{"text": strings.Repeat("x", text)}
			err := store.AddIncidents(t.Context(), []*IncidentRecord{rec}, []*PendingDelivery{d}, DeliveryHold{Owner: "one", For: testHold})
			if errors.Is(err, ErrHistoryFull) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
		}
		return stored
	}
	if large := fill("large", 2*largeIncident); large < 12 || large > 15 {
		t.Fatalf("%d large incidents wait, want as many as fit three quarters of the room", large)
	}
	if small := fill("small", largeIncident/2); small < 15 {
		t.Fatalf("only %d small incidents fit beside the large ones", small)
	}
}

// What a process refused is removed only as long as no other had it and nobody
// acknowledged it. While a sent alert waits for its page nobody has it, and that
// is no reason to remove it.
func TestWithdrawIncidents_KeepsWhatAnotherProcessHad(t *testing.T) {
	refuses, other := DeliveryHold{Owner: "refuses"}, DeliveryHold{Owner: "other", For: testHold}
	for name, c := range map[string]struct {
		then func(t *testing.T, store PendingDeliveryStore, d *PendingDelivery)
		// gone is whether the incident is, and left whether it is still sent.
		gone, left bool
	}{
		"nothing happened": {func(*testing.T, PendingDeliveryStore, *PendingDelivery) {}, true, false},
		"it was sent and waits for its page": {func(t *testing.T, store PendingDeliveryStore, d *PendingDelivery) {
			got := claims(t, store, claimFor(d.OrgID, other.Owner))
			if len(got) != 1 || got[0].Own {
				t.Fatalf("claimed %+v", got)
			}
			waits := *d
			waits.Step, waits.Version = StepWaiting, got[0].Version+1
			if err := store.RecordDelivery(t.Context(), d.DeliveryRef, IncidentDelivery{Channels: &ChannelDelivery{Notified: []string{"lark"}, Status: "sent"}}, &waits, other); err != nil {
				t.Fatal(err)
			}
		}, false, true},
		"it was claimed and handed over": {func(t *testing.T, store PendingDeliveryStore, d *PendingDelivery) {
			claims(t, store, claimFor(d.OrgID, other.Owner))
			if _, err := store.HoldDeliveries(t.Context(), DeliveryHold{Owner: other.Owner}, []string{d.ID}, nil); err != nil {
				t.Fatal(err)
			}
		}, false, true},
		"its page was taken": {func(t *testing.T, store PendingDeliveryStore, d *PendingDelivery) {
			if _, err := store.TakePage(t.Context(), DeliveryHold{Owner: other.Owner}, d.DeliveryRef); err != nil {
				t.Fatal(err)
			}
		}, false, true},
		"another wrote a result": {func(t *testing.T, store PendingDeliveryStore, d *PendingDelivery) {
			if err := store.RecordDelivery(t.Context(), d.DeliveryRef, IncidentDelivery{}, d, DeliveryHold{Owner: other.Owner}); err != nil {
				t.Fatal(err)
			}
		}, false, true},
		"it came back": {func(t *testing.T, store PendingDeliveryStore, d *PendingDelivery) {
			gone := claimFor(d.OrgID, other.Owner)
			gone.Hold.For = -time.Minute
			claims(t, store, gone)
			if got := claims(t, store, claimFor(d.OrgID, refuses.Owner)); len(got) != 1 || got[0].Own {
				t.Fatalf("claimed %+v", got)
			}
		}, false, true},
		"it was claimed again by the same": {func(t *testing.T, store PendingDeliveryStore, d *PendingDelivery) {
			if got := claims(t, store, claimFor(d.OrgID, refuses.Owner)); len(got) != 1 || !got[0].Own {
				t.Fatalf("claimed %+v", got)
			}
		}, true, false},
		"somebody acknowledged it": {func(t *testing.T, store PendingDeliveryStore, d *PendingDelivery) {
			if err := store.(Provider).UpdateIncidentAck(d.IncidentID, time.Now()); err != nil {
				t.Fatal(err)
			}
		}, false, false},
	} {
		for kind, store := range pendingStores(t) {
			t.Run(name+", "+kind, func(t *testing.T) {
				org, page := testOrg(), time.Hour
				rec, d := toSend(org, org, &page)
				rec.NotifyStatus = "pending"
				add(t, store, refuses, rec, d)
				c.then(t, store, d)
				if err := store.WithdrawIncidents(t.Context(), refuses.Owner, []string{d.ID}); err != nil {
					t.Fatal(err)
				}
				got, err := store.(Provider).GetIncident(rec.ID)
				if errors.Is(err, ErrNotFound) != c.gone || err != nil && !c.gone {
					t.Fatalf("the incident: %v, removed is right: %t", err, c.gone)
				}
				holders, err := store.HoldDeliveries(t.Context(), other, []string{d.ID}, nil)
				if err != nil || (len(holders) == 1) != c.left {
					t.Errorf("its delivery is there: %v (%v), want %t", holders, err, c.left)
				}
				if !c.gone && !c.left && (got.AckedAt == nil || got.NotifyStatus != "failed" || got.NotifyError != RefusedLate) {
					t.Errorf("the incident says %q %q, acknowledged %v", got.NotifyStatus, got.NotifyError, got.AckedAt)
				}
			})
		}
	}
}

// Renewing refused alerts takes none that another process had since then, not
// even one that only waits for its page.
func TestHoldDeliveries_RefusedOnes(t *testing.T) {
	for kind, store := range pendingStores(t) {
		t.Run(kind, func(t *testing.T) {
			org := testOrg()
			hold := DeliveryHold{Owner: "mine", For: testHold, Refused: true}
			ids := []string{org + "mine", org + "theirs", org + "waits", org + "mine waits"}
			for _, id := range ids[:2] {
				rec, d := toSend(id, org, nil)
				add(t, store, DeliveryHold{Owner: map[bool]string{true: "mine", false: "theirs"}[id == ids[0]], For: testHold}, rec, d)
			}
			for _, id := range ids[2:] {
				rec, d := toPage(id, org, time.Hour)
				add(t, store, DeliveryHold{Owner: map[bool]string{true: "mine", false: "theirs"}[id == ids[3]], For: testHold}, rec, d)
			}
			holders, err := store.HoldDeliveries(t.Context(), hold, ids, ids)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]DeliveryHolder{ids[0]: HeldByOwner, ids[1]: HeldByAnother, ids[2]: HeldByAnother, ids[3]: HeldByOwner}
			if !maps.Equal(holders, want) {
				t.Errorf("held by %v, want %v", holders, want)
			}
			if holders, err := store.HoldDeliveries(t.Context(), DeliveryHold{Owner: "theirs", For: testHold}, ids[2:3], nil); err != nil || holders[ids[2]] != HeldUntilPage {
				t.Errorf("the page of another does not wait any more: %v (%v)", holders, err)
			}
		})
	}
}

// A claim can leave out the alerts of some sources, but never their due pages.
func TestClaimDeliveries_WithoutSomeSources(t *testing.T) {
	for kind, store := range pendingStores(t) {
		for _, handedOver := range []bool{false, true} {
			t.Run(fmt.Sprint(kind, " handed over ", handedOver), func(t *testing.T) {
				org, due := testOrg(), -time.Second
				for id, share := range map[string]string{"a": "many", "b": "few", "c": "many"} {
					page := &due
					if id != "c" {
						page = nil
					}
					rec, d := toSend(org+id, org, page)
					d.State.Share = org + share
					add(t, store, DeliveryHold{}, rec, d)
				}
				claim := claimFor(org, "one")
				claim.HandedOver, claim.NoSendsOf = handedOver, []string{org + "many"}
				var got []string
				for _, d := range claims(t, store, claim) {
					got = append(got, d.ID)
				}
				if !slices.Equal(got, []string{org + "b", org + "c"}) {
					t.Errorf("claimed %v", got)
				}
			})
		}
	}
}

// waitForDeliveryLock returns once a statement waits for a row of the deliveries.
func waitForDeliveryLock(t *testing.T, p *postgresProvider) {
	t.Helper()
	for guard := time.Now().Add(2 * time.Minute); ; {
		var waiting int
		if err := p.db.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%vs_incident_deliveries%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		if time.Now().After(guard) {
			t.Fatal("hang guard reached: nothing waits for the row")
		}
		time.Sleep(time.Millisecond) // testlint:allow poll pause; pg_stat_activity has no notification
	}
}

// Two calls that lock the same deliveries do it in the same order, so none
// waits for the other for ever.
func TestWithdrawIncidents_LocksInOrder(t *testing.T) {
	dsn := worstCaseDatabase(t)
	at, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Without an index the rows come as they lie in the table.
	query := at.Query()
	query.Set("options", "-c enable_indexscan=off -c enable_bitmapscan=off -c enable_indexonlyscan=off")
	at.RawQuery = query.Encode()
	p := worstCaseProvider(t, at.String(), PostgresOptions{})
	mine := DeliveryHold{Owner: "mine", For: testHold}
	ids := []string{"c", "b", "a"}
	for _, id := range ids {
		rec, d := toSend(id, "default", nil)
		add(t, p, mine, rec, d)
	}
	tx, err := p.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(t.Context(), `SELECT id FROM vs_incident_deliveries WHERE id = 'a' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- p.WithdrawIncidents(context.WithoutCancel(t.Context()), mine.Owner, ids) }()
	waitForDeliveryLock(t, p)
	if _, err := tx.ExecContext(t.Context(), `SELECT id FROM vs_incident_deliveries WHERE id IN ('b', 'c') FOR UPDATE NOWAIT`); err != nil {
		t.Errorf("it has later ones already while it waits for the first: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Taking a page can wait for a row. What somebody did meanwhile counts.
func TestTakePage_SeesAnAcknowledgementDuringItsWait(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	mine := DeliveryHold{Owner: "mine", For: testHold}
	rec, d := toPage("a", "default", time.Hour)
	add(t, p, mine, rec, d)
	tx, err := p.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(t.Context(), `SELECT id FROM vs_incident_deliveries FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		check DeliveryCheck
		err   error
	}
	done := make(chan answer, 1)
	go func() {
		check, err := p.TakePage(context.WithoutCancel(t.Context()), mine, d.DeliveryRef)
		done <- answer{check, err}
	}()
	waitForDeliveryLock(t, p)
	if err := p.UpdateIncidentAck(rec.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.err != nil || got.check.Holder != HeldByOwner || !got.check.Acked {
		t.Errorf("took %+v (%v), want it acknowledged", got.check, got.err)
	}
}
