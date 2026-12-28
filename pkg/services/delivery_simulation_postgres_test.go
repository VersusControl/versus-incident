package services

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/jackc/pgx/v5"
)

// simPostgres is a database whose now() is the clock of the simulation: the
// tables use a function of that name from a schema which comes first.
type simPostgres struct {
	simBackendParts
	t     *testing.T
	admin *pgx.Conn
	// using is held during a statement of admin. It is a channel, because the
	// clock of the simulation stands still while somebody waits for a lock.
	using  chan struct{}
	clock  time.Time
	tables []string
}

// Two rules about who has a row are looked at in the database, with every change:
// nobody gets one that another process still holds, and one that is free can be
// found by the indexes from then on. A row changes hands early only when its owner
// lets go of it.
const simWatch = `
	CREATE UNLOGGED TABLE sim.wrong (what TEXT);
	CREATE FUNCTION sim.watch() RETURNS TRIGGER LANGUAGE plpgsql AS $$
	BEGIN
		IF NEW.free_at > NEW.expires_at THEN
			INSERT INTO sim.wrong SELECT format('%s is free from %s on and can be found from %s on (step %s, owner %s)', NEW.incident_id, NEW.expires_at, NEW.free_at, NEW.step, NEW.owner);
		END IF;
		IF TG_OP = 'UPDATE' AND OLD.owner <> '' AND NEW.owner NOT IN (OLD.owner, '') AND OLD.expires_at > now() THEN
			INSERT INTO sim.wrong SELECT format('%s goes from %s to %s at %s, and was held until %s', NEW.incident_id, OLD.owner, NEW.owner, now(), OLD.expires_at);
		END IF;
		RETURN NEW;
	END $$;
	CREATE TRIGGER sim_watch BEFORE INSERT OR UPDATE ON vs_incident_deliveries FOR EACH ROW EXECUTE FUNCTION sim.watch()`

func (s *simPostgres) wrongHolds() []string {
	s.using <- struct{}{}
	defer func() { <-s.using }()
	rows, _ := s.admin.Query(context.Background(), `SELECT what FROM sim.wrong LIMIT 5`)
	wrong, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		s.t.Errorf("the database of the simulation: %v", err)
	}
	return wrong
}

// The clock is a sequence, because setting one is no transaction and needs no
// vacuum: every statement of every process sets it.
const simSchema = `
	CREATE SCHEMA sim;
	CREATE SEQUENCE sim.clock MINVALUE 0;
	CREATE FUNCTION sim.now() RETURNS TIMESTAMPTZ LANGUAGE sql STABLE AS
		'SELECT to_timestamp(0) + last_value * interval ''1 microsecond'' FROM sim.clock'`

func (s *simPostgres) exec(sql string, args ...any) {
	s.using <- struct{}{}
	defer func() { <-s.using }()
	if _, err := s.admin.Exec(context.Background(), sql, args...); err != nil {
		s.t.Errorf("the database of the simulation: %v", err)
	}
}

func (s *simPostgres) tick() {
	if now := time.Now(); now.After(s.clock) {
		s.clock = now
		s.exec(`SELECT setval('sim.clock', $1)`, now.UnixMicro())
	}
}

func (s *simPostgres) each(statement string) string {
	var all strings.Builder
	for _, table := range s.tables {
		all.WriteString(strings.ReplaceAll(statement, "@", table) + ";")
	}
	return all.String()
}

func (s *simPostgres) snapshot() (restore func()) {
	s.exec(s.each(`CREATE UNLOGGED TABLE sim.old_@ AS SELECT * FROM @`))
	return func() {
		s.exec("BEGIN;" + s.each(`DELETE FROM @`) + s.each(`INSERT INTO @ SELECT * FROM sim.old_@`) + "COMMIT;" + s.each(`DROP TABLE sim.old_@`))
	}
}

// onPostgres makes a storage in a database of its own, which its runs share.
func onPostgres(t *testing.T) simBackends {
	dsn, err := url.Parse(isolatedPostgresDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, simSchema); err != nil {
		t.Fatal(err)
	}
	if err := admin.Close(ctx); err != nil {
		t.Fatal(err)
	}
	query := dsn.Query()
	query.Set("search_path", "sim,pg_catalog,public")
	dsn.RawQuery = query.Encode()
	watches := false
	return func(plan *simPlan) (simBackend, func()) {
		plan.brief = true
		provider, err := storage.New(storage.Config{Type: "postgres", Postgres: storage.PostgresOptions{DSN: dsn.String(), MaxOpenConns: 20, WithoutHistoryMaintenance: true}})
		if err != nil {
			t.Fatal(err)
		}
		admin, err := pgx.Connect(ctx, dsn.String())
		if err != nil {
			t.Fatal(err)
		}
		shared := &simPostgres{simBackendParts: simBackendParts{provider, provider.(storage.PendingDeliveryStore), provider.(storage.IncidentDeliveryStore)}, t: t, admin: admin, using: make(chan struct{}, 1)}
		rows, _ := admin.Query(ctx, `SELECT tablename::text FROM pg_tables WHERE tablename = 'vs_incidents' OR tablename LIKE 'vs\_incident\_deliver%' ORDER BY tablename DESC`)
		if shared.tables, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || len(shared.tables) < 2 {
			t.Fatalf("the tables of the simulation are %q: %v", shared.tables, err)
		}
		if !watches {
			shared.exec(simWatch)
			watches = true
		}
		shared.exec("TRUNCATE " + strings.Join(shared.tables, ", ") + ", sim.wrong CASCADE")
		shared.tick()
		return shared, func() {
			_ = admin.Close(ctx)
			_ = provider.Close()
		}
	}
}

// The same as TestDeliverySimulation, with the SQL.
func TestDeliverySimulation_Postgres(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_DSN") == "" {
		t.Skip("TEST_POSTGRES_DSN not set; skipping postgres test")
	}
	if simulatesHere() {
		simulateMany(t, 0, 0, 1, onPostgres(t))
		return
	}
	// Each share has a database of its own, and mostly waits for it.
	simulateMany(t, 24, 8, 3, nil)
}
