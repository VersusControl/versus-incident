package storage_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// breakLogTableState renders everything Postgres keeps for one cluster's
// break logs: the head and every snapshot and record row.
func breakLogTableState(t *testing.T, db *sql.DB, cluster string) string {
	t.Helper()
	var out strings.Builder
	var seq int64
	var header string
	var updated time.Time
	err := db.QueryRowContext(t.Context(), `SELECT seq, encode(header, 'escape'), updated_at FROM kubernetes_break_log_heads WHERE cluster_id=$1`, cluster).Scan(&seq, &header, &updated)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		out.WriteString("no head\n")
	case err != nil:
		t.Fatalf("read head: %v", err)
	default:
		fmt.Fprintf(&out, "head seq=%d updated=%s header=%s\n", seq, updated.UTC().Format(time.RFC3339Nano), header)
	}
	for _, query := range []string{
		`SELECT 'snapshot/' || snapshot_id || '/' || namespace || '/' || root_uid || '@' || captured_at::text || '=' || encode(data, 'escape') FROM kubernetes_break_log_snapshots WHERE cluster_id=$1 ORDER BY snapshot_id`,
		`SELECT 'record/' || kind || '/' || record_key || '@' || coalesce(expires_at::text, 'current') || '=' || encode(data, 'hex') FROM kubernetes_break_log_records WHERE cluster_id=$1 ORDER BY kind, record_key`,
	} {
		rows, err := db.QueryContext(t.Context(), query, cluster)
		if err != nil {
			t.Fatalf("read rows: %v", err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				_ = rows.Close()
				t.Fatalf("scan row: %v", err)
			}
			out.WriteString(line + "\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read rows: %v", err)
		}
		_ = rows.Close()
	}
	return out.String()
}

// failBreakLogStep installs a trigger on table that fails one step of a
// commit for one cluster only, and returns a function that removes it.
func failBreakLogStep(t *testing.T, db *sql.DB, table, trigger string) func() {
	t.Helper()
	name := "break_log_abort_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	for _, statement := range []string{
		`CREATE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'injected break-log failure'; END$$`,
		strings.ReplaceAll(strings.ReplaceAll(trigger, "{name}", name), "{table}", table),
	} {
		if _, err := db.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("install failure: %v\n%s", err, statement)
		}
	}
	removed := false
	remove := func() {
		if removed {
			return
		}
		removed = true
		if _, err := db.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS `+name+` ON `+table); err != nil {
			t.Errorf("drop trigger: %v", err)
		}
		if _, err := db.ExecContext(context.Background(), `DROP FUNCTION IF EXISTS `+name+`()`); err != nil {
			t.Errorf("drop function: %v", err)
		}
	}
	t.Cleanup(remove)
	return remove
}

// A break-log commit that fails at any of its steps, or is abandoned while it
// waits, leaves the previous seq, head and rows exactly as they were; the
// same commit on the same base then lands.
func TestPostgresKubernetesBreakLogCommitAbortedAtEachStepKeepsThePreviousState(t *testing.T) {
	provider := newTestPostgres(t)
	db, err := sql.Open("pgx", os.Getenv("TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	fixture := newBreakLogFixture(t, provider)
	cluster := fixture.scope.ClusterID
	now := time.Now().UTC()
	fixture.lease("owner", time.Minute, time.Time{})
	if _, err := fixture.commit(storage.KubernetesBreakLogCommit{Owner: "owner", Header: []byte(`{"n":1}`),
		Snapshots: []storage.KubernetesBreakLogSnapshot{breakLogSnapshot("gone", now, "removed next"), breakLogSnapshot("old", now.Add(-30*time.Hour), "past retention"), breakLogSnapshot("kept", now, "kept")},
		Records: []storage.KubernetesBreakLogRecord{{Kind: 3, Key: "gone", ExpiresAt: now.Add(time.Hour), Data: []byte(`"t"`)}, {Kind: 3, Key: "expired", ExpiresAt: now.Add(-2 * time.Hour), Data: []byte(`"t"`)},
			{Kind: 5, Key: "pod", Data: []byte(`{"uid":"pod"}`)}}}); err != nil {
		t.Fatal(err)
	}
	before := breakLogTableState(t, db, cluster)
	next := storage.KubernetesBreakLogCommit{Owner: "owner", BaseSeq: 1, Header: []byte(`{"n":2}`),
		Snapshots:            []storage.KubernetesBreakLogSnapshot{breakLogSnapshot("new", now, "new"), breakLogSnapshot("kept", now, "kept, longer")},
		Records:              []storage.KubernetesBreakLogRecord{{Kind: 1, Key: "gap", ExpiresAt: now.Add(time.Hour), Data: []byte(`{}`)}, {Kind: 5, Key: "pod", Data: []byte(`{"uid":"pod","v":2}`)}},
		RemovedSnapshots:     []string{"gone"},
		RemovedRecords:       []storage.KubernetesBreakLogRecordKey{{Kind: 3, Key: "gone"}},
		SnapshotsBefore:      now.Add(-25 * time.Hour),
		RecordsExpiredBefore: now.Add(-time.Hour),
	}
	unchanged := func(what string) {
		t.Helper()
		if after := breakLogTableState(t, db, cluster); after != before {
			t.Fatalf("%s changed the stored break logs:\nbefore\n%s\nafter\n%s", what, before, after)
		}
		if seq, _, err := fixture.store.KubernetesBreakLogHead(t.Context(), fixture.scope); err != nil || seq != 1 {
			t.Fatalf("%s: head %d %v", what, seq, err)
		}
	}
	on := func(row string) string { return `(` + row + `.cluster_id = '` + cluster + `')` }
	steps := []struct{ step, table, trigger string }{
		{"the removal of a snapshot", "kubernetes_break_log_snapshots", `CREATE TRIGGER {name} BEFORE DELETE ON {table} FOR EACH ROW WHEN ` + on("OLD") + ` EXECUTE FUNCTION {name}()`},
		{"the removal of a record", "kubernetes_break_log_records", `CREATE TRIGGER {name} BEFORE DELETE ON {table} FOR EACH ROW WHEN (OLD.cluster_id = '` + cluster + `' AND OLD.record_key = 'gone') EXECUTE FUNCTION {name}()`},
		{"the snapshot upsert", "kubernetes_break_log_snapshots", `CREATE TRIGGER {name} BEFORE INSERT OR UPDATE ON {table} FOR EACH ROW WHEN (NEW.cluster_id = '` + cluster + `' AND NEW.snapshot_id = 'kept') EXECUTE FUNCTION {name}()`},
		{"the record upsert", "kubernetes_break_log_records", `CREATE TRIGGER {name} BEFORE INSERT OR UPDATE ON {table} FOR EACH ROW WHEN (NEW.cluster_id = '` + cluster + `' AND NEW.record_key = 'pod') EXECUTE FUNCTION {name}()`},
		{"the retention of old snapshots", "kubernetes_break_log_snapshots", `CREATE TRIGGER {name} BEFORE DELETE ON {table} FOR EACH ROW WHEN (OLD.cluster_id = '` + cluster + `' AND OLD.snapshot_id = 'old') EXECUTE FUNCTION {name}()`},
		{"the retention of expired records", "kubernetes_break_log_records", `CREATE TRIGGER {name} BEFORE DELETE ON {table} FOR EACH ROW WHEN (OLD.cluster_id = '` + cluster + `' AND OLD.record_key = 'expired') EXECUTE FUNCTION {name}()`},
		{"the head update", "kubernetes_break_log_heads", `CREATE TRIGGER {name} BEFORE UPDATE ON {table} FOR EACH ROW WHEN ` + on("NEW") + ` EXECUTE FUNCTION {name}()`},
		{"the commit", "kubernetes_break_log_heads", `CREATE CONSTRAINT TRIGGER {name} AFTER UPDATE ON {table} DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN ` + on("NEW") + ` EXECUTE FUNCTION {name}()`},
	}
	for _, step := range steps {
		remove := failBreakLogStep(t, db, step.table, step.trigger)
		_, err := fixture.commit(next)
		remove()
		if err == nil || !strings.Contains(err.Error(), "injected break-log failure") {
			t.Fatalf("a commit failing at %s answered %v", step.step, err)
		}
		unchanged("a commit failing at " + step.step)
	}

	// A commit abandoned while it waits on a row lock, after it holds the
	// lease and the head, rolls back.
	locker, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := locker.ExecContext(t.Context(), `SELECT 1 FROM kubernetes_break_log_records WHERE cluster_id=$1 AND record_key='pod' FOR UPDATE`, cluster); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	answered := make(chan error, 1)
	go func() {
		commit := next
		commit.Scope, commit.LeaseKey = fixture.scope, fixture.leaseKey
		_, err := fixture.store.CommitKubernetesBreakLogs(ctx, commit)
		answered <- err
	}()
	deadline := time.Now().Add(postgresHangGuard)
	for pause := time.Millisecond; ; pause = min(2*pause, 10*time.Millisecond) {
		var waiting int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%kubernetes_break_log_records%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("hang guard (%s) reached: the commit never waited on the row lock", postgresHangGuard)
		}
		time.Sleep(pause) // testlint:allow poll pause of the lock-waiter wait; pg_stat_activity has no notification
	}
	cancel()
	select {
	case err := <-answered:
		if err == nil {
			t.Fatal("an abandoned commit landed")
		}
	case <-time.After(postgresHangGuard):
		t.Fatalf("hang guard (%s) reached: the abandoned commit never answered", postgresHangGuard)
	}
	if err := locker.Rollback(); err != nil {
		t.Fatal(err)
	}
	unchanged("an abandoned commit")

	// The first commit of a cluster that fails at its head insert leaves no
	// rows behind.
	first := newBreakLogFixture(t, provider)
	remove := failBreakLogStep(t, db, "kubernetes_break_log_heads", `CREATE TRIGGER {name} BEFORE INSERT ON {table} FOR EACH ROW WHEN (NEW.cluster_id = '`+first.scope.ClusterID+`') EXECUTE FUNCTION {name}()`)
	if _, err := first.commit(storage.KubernetesBreakLogCommit{Snapshots: []storage.KubernetesBreakLogSnapshot{breakLogSnapshot("a", now, "a")}, Records: []storage.KubernetesBreakLogRecord{{Kind: 1, Key: "g", Data: []byte(`{}`)}}}); err == nil || !strings.Contains(err.Error(), "injected break-log failure") {
		t.Fatalf("a first commit failing at the head insert answered %v", err)
	}
	remove()
	if state := breakLogTableState(t, db, first.scope.ClusterID); state != "no head\n" {
		t.Fatalf("a failed first commit left:\n%s", state)
	}

	// The same commit on the same base then lands whole.
	if seq, err := fixture.commit(next); err != nil || seq != 2 {
		t.Fatalf("the commit after the aborted ones: %d %v", seq, err)
	}
	after := breakLogTableState(t, db, cluster)
	for _, want := range []string{"head seq=2", "snapshot/new/", "snapshot/kept/", "record/1/gap@", "record/5/pod@current"} {
		if !strings.Contains(after, want) {
			t.Fatalf("the landed commit lacks %q:\n%s", want, after)
		}
	}
	for _, gone := range []string{"snapshot/gone/", "snapshot/old/", "record/3/gone@", "record/3/expired@"} {
		if strings.Contains(after, gone) {
			t.Fatalf("the landed commit kept %q:\n%s", gone, after)
		}
	}
}
