package storage_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// inventoryTableState renders everything Postgres keeps for one cluster's
// inventory: the head row, purge mark included, and every row, removed ones
// included.
func inventoryTableState(t *testing.T, db *sql.DB, cluster string) string {
	t.Helper()
	var out strings.Builder
	var seq, purged, mark int64
	var revision, header string
	var markAt, published time.Time
	err := db.QueryRowContext(t.Context(), `SELECT seq, revision, purged_seq, purge_mark_seq, purge_mark_at, published_at, encode(header, 'escape')
 FROM kubernetes_inventory_heads WHERE cluster_id=$1`, cluster).Scan(&seq, &revision, &purged, &mark, &markAt, &published, &header)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		out.WriteString("no head\n")
	case err != nil:
		t.Fatalf("read head: %v", err)
	default:
		fmt.Fprintf(&out, "head seq=%d revision=%s purged=%d mark=%d@%s published=%s header=%s\n", seq, revision, purged, mark, markAt.UTC().Format(time.RFC3339Nano), published.UTC().Format(time.RFC3339Nano), header)
	}
	rows, err := db.QueryContext(t.Context(), `SELECT part, scope, object_key, seq, coalesce(encode(data, 'escape'), '<removed>')
 FROM kubernetes_inventory_objects WHERE cluster_id=$1 ORDER BY part, scope, object_key`, cluster)
	if err != nil {
		t.Fatalf("read rows: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var part int16
		var scope, key, data string
		var rowSeq int64
		if err := rows.Scan(&part, &scope, &key, &rowSeq, &data); err != nil {
			t.Fatalf("scan row: %v", err)
		}
		fmt.Fprintf(&out, "%d/%s/%s@%d=%s\n", part, scope, key, rowSeq, data)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read rows: %v", err)
	}
	return out.String()
}

// failInventoryStep installs a trigger that fails one step of a publish for
// one cluster only, so other tests sharing the database are untouched, and
// returns a function that removes it.
func failInventoryStep(t *testing.T, db *sql.DB, trigger string) func() {
	t.Helper()
	name := "inventory_abort_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	table := "kubernetes_inventory_objects"
	if strings.Contains(trigger, "kubernetes_inventory_heads") {
		table = "kubernetes_inventory_heads"
	}
	statements := []string{
		`CREATE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'injected inventory failure'; END$$`,
		strings.ReplaceAll(trigger, "{name}", name),
	}
	for _, statement := range statements {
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

// A publish that fails at any step, or is abandoned while it waits, leaves the
// previous generation exactly as it was: the head, its purge mark, every row
// and every removed row. The next publish on the same base then commits.
func TestPostgresKubernetesInventoryAbortedPublishKeepsThePreviousGeneration(t *testing.T) {
	provider := newTestPostgres(t)
	db, err := sql.Open("pgx", os.Getenv("TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	fixture := newInventoryFixture(t, provider)
	cluster := fixture.scope.ClusterID

	// Three publishes with no tombstone age leave the removal of b due for
	// purging at the next publish, so that publish runs every step.
	fixture.mustPublish(0, "r1", 0, row(0, "", "a", `1`), row(0, "", "b", `1`), row(0, "", "c", `1`))
	fixture.mustPublish(1, "r2", 0, removed(0, "", "b"))
	fixture.mustPublish(2, "r3", 0, row(0, "", "a", `3`))
	before := inventoryTableState(t, db, cluster)
	if !strings.Contains(before, "0//b@2=<removed>") || !strings.Contains(before, "mark=2@") {
		t.Fatalf("the removal of b is not due for purging:\n%s", before)
	}
	// The next generation spans two upsert statements.
	next := []storage.KubernetesInventoryRow{row(0, "", "a", `4`), removed(0, "", "c"), row(0, "", "d", `4`)}
	for i := range 1500 {
		next = append(next, row(2, "fill", fmt.Sprintf("fill-%04d", i), `{"n":`+strconv.Itoa(i)+`}`))
	}
	unchanged := func(what string) {
		t.Helper()
		if after := inventoryTableState(t, db, cluster); after != before {
			t.Fatalf("%s changed the stored inventory:\nbefore\n%s\nafter\n%s", what, before, after)
		}
		read := fixture.read(0)
		if read.Head.Seq != 3 || read.Head.Revision != "r3" {
			t.Fatalf("%s: a reader sees head %+v", what, read.Head)
		}
	}

	when := `WHEN (NEW.cluster_id = '` + cluster + `')`
	steps := []struct{ step, trigger string }{
		{"an upsert of the second row batch", `CREATE TRIGGER {name} BEFORE INSERT OR UPDATE ON kubernetes_inventory_objects FOR EACH ROW WHEN (NEW.cluster_id = '` + cluster + `' AND NEW.object_key = 'fill-1200') EXECUTE FUNCTION {name}()`},
		{"the purge of removed rows", `CREATE TRIGGER {name} BEFORE DELETE ON kubernetes_inventory_objects FOR EACH ROW WHEN (OLD.cluster_id = '` + cluster + `') EXECUTE FUNCTION {name}()`},
		{"the head update", `CREATE TRIGGER {name} BEFORE UPDATE ON kubernetes_inventory_heads FOR EACH ROW ` + when + ` EXECUTE FUNCTION {name}()`},
		{"the commit", `CREATE CONSTRAINT TRIGGER {name} AFTER UPDATE ON kubernetes_inventory_heads DEFERRABLE INITIALLY DEFERRED FOR EACH ROW ` + when + ` EXECUTE FUNCTION {name}()`},
	}
	for _, step := range steps {
		remove := failInventoryStep(t, db, step.trigger)
		_, err := fixture.publish(3, "aborted", 0, next...)
		remove()
		if err == nil || !strings.Contains(err.Error(), "injected inventory failure") {
			t.Fatalf("a publish failing at %s answered %v", step.step, err)
		}
		unchanged("a publish failing at " + step.step)
	}

	// A publish abandoned while it waits on a row lock, after it holds the
	// lease and the head, rolls back.
	locker, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := locker.ExecContext(t.Context(), `SELECT 1 FROM kubernetes_inventory_objects WHERE cluster_id=$1 AND object_key='a' FOR UPDATE`, cluster); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	answered := make(chan error, 1)
	go func() {
		_, err := fixture.store.PublishKubernetesInventory(ctx, storage.KubernetesInventoryPublish{
			Scope: fixture.scope, LeaseKey: fixture.leaseKey, Owner: "owner", BaseSeq: 3, Revision: "abandoned",
			Header: []byte(`{"revision":"abandoned"}`), Rows: next,
		})
		answered <- err
	}()
	waitForInventoryLockWaiter(t, db)
	cancel()
	select {
	case err := <-answered:
		if err == nil {
			t.Fatal("an abandoned publish committed")
		}
	case <-time.After(postgresHangGuard):
		t.Fatalf("hang guard (%s) reached: the abandoned publish never answered", postgresHangGuard)
	}
	if err := locker.Rollback(); err != nil {
		t.Fatal(err)
	}
	unchanged("an abandoned publish")

	// The first publish of a cluster that fails at its head insert leaves no
	// rows behind.
	first := newInventoryFixture(t, provider)
	remove := failInventoryStep(t, db, `CREATE TRIGGER {name} BEFORE INSERT ON kubernetes_inventory_heads FOR EACH ROW WHEN (NEW.cluster_id = '`+first.scope.ClusterID+`') EXECUTE FUNCTION {name}()`)
	if _, err := first.publish(0, "first", 0, next...); err == nil || !strings.Contains(err.Error(), "injected inventory failure") {
		t.Fatalf("a first publish failing at the head insert answered %v", err)
	}
	remove()
	if state := inventoryTableState(t, db, first.scope.ClusterID); state != "no head\n" {
		t.Fatalf("a failed first publish left:\n%s", state)
	}

	// The same publish on the same base then commits every step.
	fixture.mustPublish(3, "r4", 0, next...)
	after := fixture.read(0)
	if after.Head.Seq != 4 || after.Head.PurgedSeq != 2 || len(after.Rows) != 1502 {
		t.Fatalf("the publish after the aborted ones: head %+v with %d rows", after.Head, len(after.Rows))
	}
	if state := inventoryTableState(t, db, cluster); strings.Contains(state, "0//b@") || !strings.Contains(state, "0//c@4=<removed>") {
		t.Fatalf("the publish after the aborted ones did not purge b or remove c:\n%s", state)
	}
}

// waitForInventoryLockWaiter waits until a statement on this database waits
// for a lock while writing inventory rows: the event that shows the publish
// reached its row upsert and is held there.
func waitForInventoryLockWaiter(t *testing.T, db *sql.DB) {
	t.Helper()
	deadline := time.Now().Add(postgresHangGuard)
	for pause := time.Millisecond; ; pause = min(2*pause, 10*time.Millisecond) {
		var waiting int
		err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'INSERT INTO kubernetes_inventory_objects%'`).Scan(&waiting)
		if err != nil {
			t.Fatalf("read lock waiters: %v", err)
		}
		if waiting > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("hang guard (%s) reached: the publish never waited on the row lock", postgresHangGuard)
		}
		time.Sleep(pause) // testlint:allow poll pause of the lock-waiter wait; pg_stat_activity has no notification
	}
}
