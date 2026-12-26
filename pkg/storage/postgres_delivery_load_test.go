package storage

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// What the delivery tables cost a database when nothing is decided: alerts that
// wait for a channel and processes that have nothing to do.

// addMany stores alerts like many requests do, so no call takes long. Their IDs
// are as long and in as little order as real ones, which decides how the index
// of them looks.
func addMany(t *testing.T, p *postgresProvider, count int, hold DeliveryHold) (ids []string) {
	t.Helper()
	var recs []*IncidentRecord
	var pending []*PendingDelivery
	for i := range count {
		rec, d := toSend(uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprint("alert ", i))).String(), "", nil)
		recs, pending, ids = append(recs, rec), append(pending, d), append(ids, rec.ID)
	}
	const perCall = 250
	for from := 0; from < count; from += perCall {
		to := min(from+perCall, count)
		if err := p.AddIncidents(t.Context(), recs[from:to], pending[from:to], hold); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

// A renewal says only that a process still has its alerts. It writes no entry
// into any index, however many alerts wait.
func TestHoldDeliveries_RenewalsLeaveTheIndexesAlone(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	hold := DeliveryHold{Owner: "one", For: testHold}
	const count, rounds = 1000, 6
	ids := addMany(t, p, count, hold)
	p.deliveryDB.SetMaxOpenConns(1)
	for range rounds {
		holders, err := p.HoldDeliveries(t.Context(), hold, ids, nil)
		if err != nil || len(holders) != count {
			t.Fatalf("%d are held, %v", len(holders), err)
		}
	}
	if _, err := p.deliveryDB.ExecContext(t.Context(), `SELECT pg_stat_force_next_flush()`); err != nil {
		t.Fatal(err)
	}
	var updated, inPlace int
	if err := p.db.QueryRowContext(t.Context(), `SELECT n_tup_upd, n_tup_hot_upd FROM pg_stat_user_tables WHERE relname = 'vs_incident_deliveries'`).Scan(&updated, &inPlace); err != nil {
		t.Fatal(err)
	}
	if updated != rounds*count || inPlace < updated*95/100 {
		t.Errorf("%d of %d renewals did not touch an index", inPlace, updated)
	}
}

// An alert whose process is gone is found by the time it changed hands. Many that
// changed hands before it, and that another process still has, don't hide it.
func TestClaimDeliveries_FindsTheFreeOneAmongManyInWork(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	ids := addMany(t, p, 50, DeliveryHold{Owner: "one", For: testHold})
	free := ids[len(ids)-1]
	if _, err := p.HoldDeliveries(t.Context(), DeliveryHold{Owner: "one", For: -time.Second}, []string{free}, nil); err != nil {
		t.Fatal(err)
	}
	// As if they had been stored a while ago and renewed since then.
	if _, err := p.db.ExecContext(t.Context(), `UPDATE vs_incident_deliveries SET free_at = now() - interval '1 hour' WHERE id <> $1`, free); err != nil {
		t.Fatal(err)
	}
	got := claims(t, p, DeliveryClaim{Hold: DeliveryHold{Owner: "two", For: testHold}, Pages: 5, Sends: 5, GiveUpAfter: time.Hour})
	if len(got) != 1 || got[0].ID != free {
		t.Fatalf("%d are claimed, want the one of the process that is gone", len(got))
	}
}

// Every process looks for alerts every few seconds. With nothing to do that
// writes nothing.
func TestClaimDeliveries_WritesNothingWhenIdle(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	claim := DeliveryClaim{Hold: DeliveryHold{Owner: "one", For: testHold, Running: time.Hour}, Pages: 5, Sends: 5, GiveUpAfter: time.Hour}
	row := func() (version string) {
		if err := p.db.QueryRowContext(t.Context(), `SELECT xmin || ' ' || ctid FROM vs_incident_delivery_watch`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		return version
	}
	claims(t, p, claim)
	first := row()
	for range 5 {
		claims(t, p, claim)
	}
	if last := row(); last != first {
		t.Errorf("the row was written again: %s, then %s", first, last)
	}
	if _, err := p.db.ExecContext(t.Context(), `UPDATE vs_incident_delivery_watch SET seen_at = now() - interval '2 minutes'`); err != nil {
		t.Fatal(err)
	}
	if first = row(); len(claims(t, p, claim)) != 0 || row() == first {
		t.Error("nobody notes that a process looked for alerts")
	}
}

// The table is empty between two floods. What the database learnt of it then is
// used while the next one fills it, so each statement has to find its rows in an
// index and must not go through all of them, not even once for the whole call.
func TestDeliveryPlans_DoNotReadAllOfATableThatWasEmpty(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	p.db.SetMaxOpenConns(1)
	run := func(statement string) {
		t.Helper()
		if _, err := p.db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	run(`ALTER TABLE vs_incident_deliveries SET (autovacuum_enabled = false)`)
	hold := DeliveryHold{Owner: "one"}
	addMany(t, p, 5000, hold)
	run(`DELETE FROM vs_incident_deliveries`)
	run(`DELETE FROM vs_incidents`)
	run(`VACUUM ANALYZE vs_incident_deliveries`)
	t.Run("still empty", func(t *testing.T) { checkDeliveryPlans(t, p, []string{"a", "b"}) })
	ids := addMany(t, p, 200, hold)
	run(`INSERT INTO vs_incident_deliveries (id, incident_id, org_id, share, step, owner, expires_at, free_at, queued, state)
		SELECT gen_random_uuid(), gen_random_uuid(), org_id, share, step, owner, expires_at, free_at, queued, state
		FROM (SELECT * FROM vs_incident_deliveries LIMIT 1) one, generate_series(1, 30000)`)
	t.Run("full again", func(t *testing.T) { checkDeliveryPlans(t, p, ids) })
}

func checkDeliveryPlans(t *testing.T, p *postgresProvider, some []string) {
	var facts []DeliveryFact
	for _, id := range some {
		facts = append(facts, DeliveryFact{ID: id, Sent: []string{"lark"}, Paged: true})
	}
	told, err := storableJSON(factsByID(facts))
	if err != nil {
		t.Fatal(err)
	}
	ids, none, sources := textArrayParam(some), textArrayParam(nil), textArrayParam([]string{"", "a", "b"})
	for name, call := range map[string]struct {
		query string
		args  []any
	}{
		"claim":             {claimDueSQL, []any{"", "one", 60.0, 200, 200, nil, sources, sources, none}},
		"claim handed over": {claimHandedOverSQL, []any{"", "one", 60.0, 200, 200, nil, 3600.0, none}},
		"renew":             {holdSQL, []any{ids, "one", 60.0, none, false}},
		"tell":              {tellSQL, []any{told}},
		"withdraw":          {withdrawSQL, []any{ids, "one", RefusedLate}},
		"record":            {`UPDATE vs_incident_deliveries SET version = version + 1 WHERE id = $1 AND owner IN ($2, '')`, []any{"a", "one"}},
	} {
		t.Run(name, func(t *testing.T) {
			var raw []byte
			if err := p.db.QueryRowContext(t.Context(), `EXPLAIN (FORMAT JSON) `+call.query, call.args...).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var plans []struct{ Plan planNode }
			if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
				t.Fatalf("%d plans, %v", len(plans), err)
			}
			if scans, whole := plans[0].Plan.deliveryScans(); scans == 0 || len(whole) > 0 {
				t.Errorf("%d scans of the table, and these read all of it: %q\n%s", scans, whole, raw)
			}
			// One call tells thousands of facts or renews thousands of rows.
			// Comparing each with each of the others takes seconds then.
			if (name == "tell" || name == "renew") && strings.Contains(string(raw), `"Nested Loop"`) {
				t.Errorf("it compares rows with each other:\n%s", raw)
			}
		})
	}
}

// planNode is a step of a plan as the database explains it.
type planNode struct {
	Type      string     `json:"Node Type"`
	Table     string     `json:"Relation Name"`
	Index     string     `json:"Index Name"`
	IndexCond string     `json:"Index Cond"`
	Plans     []planNode `json:"Plans"`
}

// deliveryScans counts the steps that look for deliveries, and returns those that
// go through all rows of the table or of an index.
func (n planNode) deliveryScans() (scans int, whole []string) {
	ofTable := n.Table == "vs_incident_deliveries" || strings.HasPrefix(n.Index, "idx_incident_deliveries") || n.Index == "vs_incident_deliveries_pkey"
	// The index of a bitmap is a step of its own below it.
	if ofTable && strings.HasSuffix(n.Type, "Scan") && n.Type != "Bitmap Heap Scan" {
		scans++
		if n.IndexCond == "" {
			whole = append(whole, n.Type+" "+n.Index)
		}
	}
	for _, child := range n.Plans {
		more, all := child.deliveryScans()
		scans, whole = scans+more, append(whole, all...)
	}
	return scans, whole
}
