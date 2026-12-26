package storage

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The tests named TestDeliverySQL check how the database behaves where the
// simulation of alert delivery in pkg/services relies on it.

// Several processes that claim at the same time never get the same delivery.
func TestClaimDeliveries_SeveralProcessesAtOnce(t *testing.T) {
	const processes, claimers, deliveries = 4, 4, 3000
	stores := map[string][]PendingDeliveryStore{}
	memory := NewMemory().(PendingDeliveryStore)
	stores["memory"] = []PendingDeliveryStore{memory, memory, memory, memory}
	if dsn := optionalDatabase(t); dsn != "" {
		for range processes {
			stores["postgres"] = append(stores["postgres"], worstCaseProvider(t, dsn, PostgresOptions{}))
		}
	}
	for name, replicas := range stores {
		t.Run(name, func(t *testing.T) {
			var recs []*IncidentRecord
			var pending []*PendingDelivery
			for i := range deliveries {
				id := fmt.Sprint("alert-", i)
				rec, d := toSend(id, "", nil)
				if i%2 == 0 {
					rec, d = toPage(id, "", -time.Second)
				}
				d.State.Share = fmt.Sprint("source-", i%7)
				recs, pending = append(recs, rec), append(pending, d)
			}
			for i := range slices.Chunk(pending, 500) {
				first := slices.Index(pending, i[0])
				if err := replicas[0].AddIncidents(t.Context(), recs[first:first+len(i)], i, DeliveryHold{}); err != nil {
					t.Fatal(err)
				}
			}
			var mu sync.Mutex
			owners := map[string][]string{}
			start := make(chan struct{})
			var working sync.WaitGroup
			for i := range processes * claimers {
				owner := fmt.Sprint("process-", i%processes, "-", i/processes)
				working.Go(func() {
					<-start
					for empty := 0; empty < 3; {
						got, err := replicas[i%processes].ClaimDeliveries(t.Context(), DeliveryClaim{Hold: DeliveryHold{Owner: owner, For: testHold}, Pages: 5, Sends: 5, GiveUpAfter: 24 * time.Hour})
						if err != nil {
							t.Error(err)
							return
						}
						mu.Lock()
						for _, d := range got {
							owners[d.ID] = append(owners[d.ID], owner)
						}
						done := len(owners) == deliveries
						mu.Unlock()
						// Others can have locked all that this one saw.
						if len(got) > 0 {
							empty = 0
						} else if done {
							empty++
						}
					}
				})
			}
			close(start)
			working.Wait()
			twice := 0
			for id, by := range owners {
				if len(by) > 1 {
					if twice++; twice <= 3 {
						t.Errorf("%s was given to %v", id, by)
					}
				}
			}
			if twice > 0 || len(owners) != deliveries {
				t.Errorf("%d of %d deliveries were claimed, %d of them more than once", len(owners), deliveries, twice)
			}
		})
	}
}

// optionalDatabase is worstCaseDatabase for tests that also run without one.
func optionalDatabase(t *testing.T) string {
	if os.Getenv("TEST_POSTGRES_DSN") == "" {
		return ""
	}
	return worstCaseDatabase(t)
}

func beginLocking(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

// What another process works on at this moment keeps no claim waiting.
func TestDeliverySQL_ClaimPassesLockedDeliveries(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	for _, id := range []string{"locked", "free"} {
		rec, d := toSend(id, "", nil)
		add(t, p, DeliveryHold{}, rec, d)
	}
	beginLocking(t, p.db, `SELECT 1 FROM vs_incident_deliveries WHERE id = 'locked' FOR UPDATE`)
	if got := claimedIDs(t, p, "", "one"); !slices.Equal(got, []string{"free"}) {
		t.Fatalf("claimed %v", got)
	}
}

// Whoever asks for a claim has the answer as soon as it is committed. Work that
// a claim does for the deliveries it leaves must not use up the time of its
// caller, who would then not know of what it has.
func TestDeliverySQL_ClaimIsAnsweredWhenItIsCommitted(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	for i := range 5 {
		rec, d := toSend(fmt.Sprint("old-", i), "", nil)
		add(t, p, DeliveryHold{For: -30 * time.Minute, Owner: "gone"}, rec, d)
	}
	// A change that gives no delivery to anybody takes for ever.
	if _, err := p.db.ExecContext(t.Context(), `
		CREATE FUNCTION wait_for_the_test() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN PERFORM pg_advisory_xact_lock(4711); RETURN NEW; END';
		CREATE TRIGGER slow_marking BEFORE UPDATE ON vs_incident_deliveries FOR EACH ROW
			WHEN (OLD.owner = NEW.owner AND OLD.step = NEW.step) EXECUTE FUNCTION wait_for_the_test()`); err != nil {
		t.Fatal(err)
	}
	beginLocking(t, p.db, `SELECT pg_advisory_xact_lock(4711)`)
	ctx, cancel := context.WithTimeout(t.Context(), IncidentCallTimeout)
	defer cancel()
	got, err := p.ClaimDeliveries(ctx, DeliveryClaim{Hold: DeliveryHold{Owner: "one", For: testHold}, Pages: 1, Sends: 1, GiveUpAfter: 24 * time.Hour})
	if err != nil || len(got) != 1 {
		t.Fatalf("claimed %d: %v", len(got), err)
	}
	if ctx.Err() != nil {
		t.Fatal("the claim was committed, but its caller got no answer in time")
	}
}

// A process writes its results one after the other, but one that the network
// held up can arrive late, when the page has been taken for the same process.
// It must not give the page to another one.
func TestRecordDelivery_LateResultLeavesATakenPage(t *testing.T) {
	for name, store := range pendingStores(t) {
		t.Run(name, func(t *testing.T) {
			org, one, due := testOrg(), DeliveryHold{Owner: "one", For: testHold}, -time.Second
			rec, d := toSend(org+"a", org, &due)
			add(t, store, one, rec, d)
			if check, err := store.TakePage(t.Context(), one, refOf(org+"a")); err != nil || check.Holder != HeldByOwner {
				t.Fatalf("take: %+v %v", check, err)
			}
			_, late := toPage(org+"a", org, due)
			if err := store.RecordDelivery(t.Context(), refOf(org+"a"), IncidentDelivery{Channels: &ChannelDelivery{Status: "sent"}}, late, one); err != nil {
				t.Fatal(err)
			}
			if got := claimedIDs(t, store, org, "two"); len(got) > 0 {
				t.Fatal("another process got the page while the first one pages")
			}
		})
	}
}

var preparedStatement = regexp.MustCompile(`(stmtcache_[0-9a-f]+)\x00([^\x00]+)\x00`)

// freezingProxy passes everything to the database until it freezes: then the
// answers stay in it.
type freezingProxy struct {
	mu     sync.Mutex
	frozen bool
	// freezeAfter freezes once a client has sent this.
	freezeAfter []byte
	// prepared are the statements that clients have prepared, by name.
	prepared map[string]string
	conns    []net.Conn
}

func startProxy(t *testing.T, dsn string) (*freezingProxy, string) {
	t.Helper()
	target, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy, server := &freezingProxy{prepared: map[string]string{}}, target.Host
	if target.Port() == "" {
		server += ":5432"
	}
	var passing sync.WaitGroup
	passing.Go(func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			up, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", server)
			if err != nil {
				_ = client.Close()
				continue
			}
			proxy.mu.Lock()
			proxy.conns = append(proxy.conns, client, up)
			proxy.mu.Unlock()
			passing.Go(func() { proxy.pass(up, client, true) })
			passing.Go(func() { proxy.pass(client, up, false) })
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		proxy.cut()
		passing.Wait()
	})
	query := target.Query()
	query.Set("sslmode", "disable")
	query.Set("application_name", "behind_the_proxy")
	target.Host, target.RawQuery = listener.Addr().String(), query.Encode()
	return proxy, target.String()
}

func (p *freezingProxy) pass(to, from net.Conn, asks bool) {
	buf := make([]byte, 64<<10)
	for {
		n, err := from.Read(buf)
		if n > 0 && p.lets(buf[:n], asks) {
			_, _ = to.Write(buf[:n])
		}
		if err != nil {
			_ = to.Close()
			return
		}
	}
}

// lets reports whether data goes on. Questions always do.
func (p *freezingProxy) lets(data []byte, asks bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if asks {
		for _, found := range preparedStatement.FindAllSubmatch(data, -1) {
			if name := string(found[1]); p.prepared[name] == "" { // later messages only name it
				p.prepared[name] = strings.ToLower(string(found[2]))
			}
		}
		p.frozen = p.frozen || len(p.freezeAfter) > 0 && bytes.Contains(bytes.ToLower(data), p.freezeAfter)
		return true
	}
	return !p.frozen
}

// freeze keeps all answers from now on, or from when a client sends a statement
// that contains this, in lower case. It must have sent it before.
func (p *freezingProxy) freeze(after string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frozen, p.freezeAfter = after == "", []byte(after)
	for name, statement := range p.prepared {
		if strings.Contains(statement, after) {
			p.freezeAfter = []byte(name)
		}
	}
}

// cut ends all connections.
func (p *freezingProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, conn := range p.conns {
		_ = conn.Close()
	}
}

// A call that got no answer can have come through all the same, once its last
// statement was on the way. New alerts are a transaction: without the commit
// nothing of it stays.
func TestDeliverySQL_WhatComesThroughWithoutAnAnswer(t *testing.T) {
	hold := DeliveryHold{Owner: "one", For: testHold}
	addNew := func(ctx context.Context, p *postgresProvider, id string) error {
		rec, d := toSend(id, "", nil)
		return p.AddIncidents(ctx, []*IncidentRecord{rec}, []*PendingDelivery{d}, hold)
	}
	stored := func(id string) string { return `SELECT count(*) FROM vs_incidents WHERE id = '` + id + `'` }
	for _, c := range []struct {
		name, freezeAfter string
		call              func(ctx context.Context, p *postgresProvider, id string) error
		check             string
		through           int
	}{
		{"claim", "with due as (", func(ctx context.Context, p *postgresProvider, _ string) error {
			_, err := p.ClaimDeliveries(ctx, claimFor("", "one"))
			return err
		}, `SELECT count(*) FROM vs_incident_deliveries WHERE id = 'due' AND owner = 'one'`, 1},
		{"result", "with mine as (delete", func(ctx context.Context, p *postgresProvider, id string) error {
			return p.RecordDelivery(ctx, refOf(id), IncidentDelivery{Channels: &ChannelDelivery{Status: "sent"}}, nil, hold)
		}, stored("second") + ` AND notify_status = 'sent'`, 1},
		{"new alert", "", func(ctx context.Context, p *postgresProvider, id string) error { return addNew(ctx, p, "new-"+id) }, stored("new-second"), 0},
		{"new alert at its commit", "commit", func(ctx context.Context, p *postgresProvider, id string) error { return addNew(ctx, p, "new-"+id) }, stored("new-second"), 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			dsn := worstCaseDatabase(t)
			direct := worstCaseProvider(t, dsn, PostgresOptions{})
			for _, id := range []string{"first", "second"} {
				rec, d := toSend(id, "", nil)
				add(t, direct, hold, rec, d)
			}
			proxy, address := startProxy(t, dsn)
			p := worstCaseProvider(t, address, PostgresOptions{})
			addDue := func(id string) {
				rec, d := toSend(id, "", nil)
				add(t, direct, DeliveryHold{}, rec, d)
			}
			addDue("due-first")
			// The first time prepares the statements.
			if err := c.call(t.Context(), p, "first"); err != nil {
				t.Fatal(err)
			}
			addDue("due")
			proxy.freeze(c.freezeAfter)
			ctx, cancel := context.WithTimeout(t.Context(), IncidentCallTimeout)
			defer cancel()
			if err := c.call(ctx, p, "second"); err == nil {
				t.Fatal("it got an answer")
			}
			proxy.cut()
			count := func(query string) (n int) {
				if err := direct.db.QueryRowContext(t.Context(), query).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			eventually(t, "the database to end the calls of the process", func() bool {
				return count(`SELECT count(*) FROM pg_stat_activity WHERE application_name = 'behind_the_proxy' AND datname = current_database()`) == 0
			})
			if got := count(c.check); got != c.through {
				t.Fatalf("%d came through, want %d", got, c.through)
			}
		})
	}
}
