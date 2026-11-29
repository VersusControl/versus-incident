package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// beforeQueryDriver wraps the Postgres driver so a test can act between two
// statements of one transaction: before runs ahead of every query, on the
// query's own connection.
type beforeQueryDriver struct {
	inner  driver.Driver
	mu     sync.Mutex
	before func(query string)
}

func (d *beforeQueryDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	full, ok := conn.(beforeQueryInner)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("the Postgres driver connection lacks a context method")
	}
	return beforeQueryConn{full, d}, nil
}

func (d *beforeQueryDriver) hook(query string) {
	d.mu.Lock()
	before := d.before
	d.mu.Unlock()
	if before != nil {
		before(query)
	}
}

type beforeQueryInner interface {
	driver.Conn
	driver.ConnBeginTx
	driver.QueryerContext
	driver.ExecerContext
	driver.NamedValueChecker
}

type beforeQueryConn struct {
	beforeQueryInner
	driver *beforeQueryDriver
}

func (c beforeQueryConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.driver.hook(query)
	return c.beforeQueryInner.QueryContext(ctx, query, args)
}

var (
	beforeQueryOnce     sync.Once
	beforeQueryRegister *beforeQueryDriver
)

// A read of a cluster's inventory sees one publish even when another one
// commits between its read of the head and its read of the rows: the rows it
// returns are the ones of the head it returns, in a full read and in a read
// of changes.
func TestPostgresKubernetesInventoryReadIsOneSnapshot(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	provider, err := NewPostgres(PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	writer := provider.(KubernetesInventoryStore)

	plain, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	beforeQueryOnce.Do(func() {
		beforeQueryRegister = &beforeQueryDriver{inner: plain.Driver()}
		sql.Register("pgx-before-query", beforeQueryRegister)
	})
	_ = plain.Close()
	hooked, err := sql.Open("pgx-before-query", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hooked.Close() })
	reader := &postgresProvider{db: hooked}

	scope := KubernetesInventoryScope{OrgID: "default", ClusterID: "snapshot-" + uuid.NewString()}
	leaseKey := "kubernetes/inventory-lease/" + scope.ClusterID
	lease, err := json.Marshal(struct {
		Owner   string
		Expires time.Time
	}{"owner", time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.WriteBlob(leaseKey, lease); err != nil {
		t.Fatal(err)
	}
	seq := int64(0)
	publish := func(rows ...KubernetesInventoryRow) {
		t.Helper()
		next, err := writer.PublishKubernetesInventory(context.Background(), KubernetesInventoryPublish{
			Scope: scope, LeaseKey: leaseKey, Owner: "owner", BaseSeq: seq, Revision: "r" + string(rune('0'+seq+1)),
			Header: []byte(`{}`), Rows: rows, TombstoneAge: time.Hour,
		})
		if err != nil {
			t.Fatalf("publish on %d: %v", seq, err)
		}
		seq = next
	}
	value := func(key, data string) KubernetesInventoryRow {
		return KubernetesInventoryRow{Scope: "", Key: key, Data: []byte(data)}
	}
	publish(value("a", "1"), value("b", "1"), value("c", "1"))
	publish(value("a", "2"), KubernetesInventoryRow{Key: "c"})

	// readWithPublishBetween reads since, and commits one more publish right
	// before the read asks for the rows.
	readWithPublishBetween := func(since int64, rows ...KubernetesInventoryRow) KubernetesInventoryRead {
		t.Helper()
		done := false
		beforeQueryRegister.mu.Lock()
		beforeQueryRegister.before = func(query string) {
			if done || !strings.Contains(query, "FROM kubernetes_inventory_objects") {
				return
			}
			done = true
			publish(rows...)
		}
		beforeQueryRegister.mu.Unlock()
		defer func() {
			beforeQueryRegister.mu.Lock()
			beforeQueryRegister.before = nil
			beforeQueryRegister.mu.Unlock()
		}()
		read, found, err := reader.ReadKubernetesInventory(t.Context(), scope, since)
		if err != nil || !found || !done {
			t.Fatalf("read since %d: found=%v err=%v publish between=%v", since, found, err, done)
		}
		return read
	}
	text := func(read KubernetesInventoryRead) string {
		var out []string
		for _, row := range read.Rows {
			data := "-"
			if row.Data != nil {
				data = string(row.Data)
			}
			out = append(out, row.Key+"@"+string(rune('0'+row.Seq))+"="+data)
		}
		return strings.Join(out, " ")
	}

	full := readWithPublishBetween(0, value("a", "3"), KubernetesInventoryRow{Key: "b"})
	if full.Head.Seq != 2 || !full.Full || text(full) != "a@2=2 b@1=1" {
		t.Fatalf("full read with a publish between: head %d full %v rows %q, want a@2=2 b@1=1 at 2", full.Head.Seq, full.Full, text(full))
	}
	delta := readWithPublishBetween(2, value("a", "4"), value("d", "4"))
	if delta.Head.Seq != 3 || delta.Full || text(delta) != "a@3=3 b@3=-" {
		t.Fatalf("delta read with a publish between: head %d full %v rows %q, want a@3=3 b@3=- at 3", delta.Head.Seq, delta.Full, text(delta))
	}
}
