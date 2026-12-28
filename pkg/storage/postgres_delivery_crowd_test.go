package storage

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"
)

// The delivery table with very many alerts, and with several processes at once.

// crowd fills the table with alerts from first to last, i % sources being the
// source of each.
func crowd(t *testing.T, p *postgresProvider, first, last, sources int, step, owner, expires string) {
	t.Helper()
	execSQL(t, p, fmt.Sprintf(`
		INSERT INTO vs_incident_deliveries (id, incident_id, org_id, share, step, stored_by, owner, expires_at, free_at, page_at, queued, state)
		SELECT 'a' || i, 'a' || i, 'default', 's' || lpad((i %% $3)::text, 4, '0'), %s, 'one', %s, now() + %s, now() - interval '1 hour' + i * interval '1 millisecond',
			CASE WHEN i %% 4 < 2 THEN now() - interval '1 minute' END, i %% 4 > 0, '{"channels":[{"name":"lark"}]}'
		FROM generate_series($1::int, $2::int) i`, step, owner, expires), first, last, sources)
}

func execSQL(t *testing.T, p *postgresProvider, query string, args ...any) {
	t.Helper()
	if _, err := p.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// Other processes hold very many alerts that changed hands long ago. A claim
// takes none of them and finds each one that is free.
func TestClaimDeliveries_AmongVeryMany(t *testing.T) {
	const count, free, claimsOfNothing = 20000, 40, 8
	for _, sources := range []int{1, 500} {
		t.Run(fmt.Sprint(sources, " sources"), func(t *testing.T) {
			p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
			crowd(t, p, 1, count, sources, `'sending'`, `'one'`, `interval '1 hour'`)
			var ids []string
			for i := range count {
				ids = append(ids, fmt.Sprint("a", i+1))
			}
			for range 3 { // renewals leave dead rows behind
				for some := range slices.Chunk(ids, 2000) {
					if _, err := p.HoldDeliveries(t.Context(), DeliveryHold{Owner: "one", For: testHold}, some, nil); err != nil {
						t.Fatal(err)
					}
				}
			}
			claim := DeliveryClaim{Hold: DeliveryHold{Owner: "two", For: testHold}, Pages: 50, Sends: 50, GiveUpAfter: 100 * time.Hour}
			for range claimsOfNothing {
				if got := claims(t, p, claim); len(got) != 0 {
					t.Fatalf("%d of the alerts that another process holds are claimed", len(got))
				}
			}
			// The process is gone for some, anywhere among the others.
			gone := map[string]bool{}
			for len(gone) < free {
				gone[ids[rand.IntN(count)]] = true
			}
			for id := range gone {
				execSQL(t, p, `UPDATE vs_incident_deliveries SET expires_at = now() WHERE id = $1`, id)
			}
			for range free {
				for _, d := range claims(t, p, claim) {
					if !gone[d.ID] {
						t.Errorf("%s is claimed, and another process holds it", d.ID)
					}
					delete(gone, d.ID)
				}
			}
			if len(gone) != 0 {
				t.Errorf("%d of %d free alerts were not found", len(gone), free)
			}
		})
	}
}

// Two processes claim at once from a full table that the database knows nothing
// about, or only how it was when it was nearly empty. Together they get all, and
// each alert goes to one of them.
func TestClaimDeliveries_TwoAtOnceWithOldStatistics(t *testing.T) {
	const count = 10000
	for _, known := range []string{"nothing", "an empty table", "twenty rows"} {
		for _, sources := range []int{1, 500} {
			for _, handedOver := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %d sources, handed over %t", known, sources, handedOver), func(t *testing.T) {
					p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
					owner := `CASE WHEN i % 4 = 0 THEN '' ELSE 'gone' END`
					if handedOver {
						owner = `''`
					}
					fill := func(first, last int) {
						crowd(t, p, first, last, sources, `CASE i % 4 WHEN 0 THEN 'waiting' ELSE 'sending' END`, owner, `interval '-1 minute'`)
					}
					execSQL(t, p, `ALTER TABLE vs_incident_deliveries SET (autovacuum_enabled = false)`)
					first := 1
					switch known {
					case "an empty table":
						execSQL(t, p, `VACUUM ANALYZE vs_incident_deliveries`)
					case "twenty rows":
						fill(1, 20)
						execSQL(t, p, `VACUUM ANALYZE vs_incident_deliveries`)
						first = 21
					}
					fill(first, count)
					var mu sync.Mutex
					owners := map[string]string{}
					claimAll := func(owner string) {
						// Waiting ones aren't handed over, so half of the claims find the
						// others first and the usual claims find the rest.
						for i, none := 0, 0; none < 4; i++ {
							claim := DeliveryClaim{Hold: DeliveryHold{Owner: owner, For: testHold}, HandedOver: handedOver && i%2 == 0, Pages: 200, Sends: 200, GiveUpAfter: 100 * time.Hour}
							got, err := p.ClaimDeliveries(t.Context(), claim)
							if err != nil {
								t.Error(err)
								return
							}
							if none++; len(got) > 0 {
								none = 0
							}
							mu.Lock()
							for _, d := range got {
								if other := owners[d.ID]; other != "" {
									t.Errorf("%s is claimed by %s and by %s", d.ID, other, owner)
								}
								owners[d.ID] = owner
							}
							mu.Unlock()
						}
					}
					var both sync.WaitGroup
					both.Go(func() { claimAll("two") })
					both.Go(func() { claimAll("three") })
					both.Wait()
					if len(owners) != count {
						t.Errorf("%d of %d were claimed", len(owners), count)
					}
				})
			}
		}
	}
}

// Processes claim, renew, write, hand over and die at the same time. The rows
// themselves say when one had two owners, or was free and not to be found.
func TestDeliveries_HaveOneOwnerUnderLoad(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{MaxOpenConns: 20})
	execSQL(t, p, `
		CREATE TABLE wrong (what TEXT);
		CREATE FUNCTION watch() RETURNS TRIGGER LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.free_at > NEW.expires_at THEN INSERT INTO wrong VALUES ('can be found too late: ' || NEW.id || ' ' || NEW.step); END IF;
			IF TG_OP = 'UPDATE' AND OLD.owner <> '' AND NEW.owner NOT IN (OLD.owner, '') AND OLD.expires_at > now() THEN INSERT INTO wrong VALUES ('two owners: ' || NEW.id || ' ' || OLD.owner || ' ' || NEW.owner); END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER watch BEFORE INSERT OR UPDATE ON vs_incident_deliveries FOR EACH ROW EXECUTE FUNCTION watch()`)
	const count, perCall = 1000, 200
	var recs []*IncidentRecord
	var pending []*PendingDelivery
	for i := range count {
		in := time.Duration(i) * time.Millisecond
		rec, d := toSend(fmt.Sprintf("alert-%05d", i), "", &in)
		d.State.Share = fmt.Sprint("s", i%7)
		recs, pending = append(recs, rec), append(pending, d)
	}
	// So short that alerts change hands while others are at work on them.
	hold := func(owner string) DeliveryHold { return DeliveryHold{Owner: owner, For: 200 * time.Millisecond} }
	for from := 0; from < count; from += perCall {
		if err := p.AddIncidents(t.Context(), recs[from:from+perCall], pending[from:from+perCall], hold("gone")); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	done := map[string]int{}
	finished := func() int { mu.Lock(); defer mu.Unlock(); return len(done) }
	stop := make(chan struct{})
	var all sync.WaitGroup
	for n := range 12 {
		all.Go(func() {
			owner := fmt.Sprint("p", n)
			for {
				select {
				case <-stop:
					return
				default:
				}
				got, err := p.ClaimDeliveries(t.Context(), DeliveryClaim{Hold: hold(owner), HandedOver: rand.IntN(4) == 0, Pages: 30, Sends: 30, GiveUpAfter: time.Hour})
				if err != nil {
					t.Error(err)
					return
				}
				if rand.IntN(3) == 0 {
					continue // it is gone, and another one takes them after the hold
				}
				var ids []string
				for _, d := range got {
					ids = append(ids, d.ID)
				}
				if _, err := p.HoldDeliveries(t.Context(), hold(owner), ids, nil); err != nil {
					t.Error(err)
				}
				for _, d := range got {
					var left *PendingDelivery
					h := hold(owner)
					switch rand.IntN(5) {
					case 0: // hands it over
						left, h.For = d, 0
					case 1: // goes on
						left = d
					case 2: // it waits for its page
						if d.Step == StepSending {
							left = d
							d.Step = StepWaiting
						}
					}
					if left != nil {
						left.Version++
						in := 50 * time.Millisecond
						left.PageIn = &in
					}
					// Another process may have it by now, and then this one is refused.
					if err := p.RecordDelivery(t.Context(), d.DeliveryRef, IncidentDelivery{}, left, h); err == nil && left == nil {
						mu.Lock()
						done[d.ID]++
						mu.Unlock()
					}
				}
			}
		})
	}
	t.Cleanup(all.Wait)
	stopAll := sync.OnceFunc(func() { close(stop) })
	t.Cleanup(stopAll)
	eventually(t, "every alert is finished", func() bool { return finished() == count })
	stopAll()
	all.Wait()
	rows, err := p.db.QueryContext(t.Context(), `SELECT what FROM wrong LIMIT 5`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var what string
		if err := rows.Scan(&what); err != nil {
			t.Fatal(err)
		}
		t.Error(what)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for id, times := range done {
		if times > 1 {
			t.Errorf("%s was finished %d times", id, times)
		}
	}
}
