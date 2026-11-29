package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A break-log read sees one commit even when another commit lands between
// its read of the head and its reads of the snapshot and record rows.
func TestPostgresKubernetesBreakLogReadIsOneSnapshot(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	provider, err := NewPostgres(PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	writer := provider.(KubernetesBreakLogStore)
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

	scope := KubernetesBreakLogScope{OrgID: "default", ClusterID: "break-snapshot-" + uuid.NewString()}
	leaseKey := "kubernetes/capture-lease/" + scope.ClusterID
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
	now := time.Now().UTC().Truncate(time.Microsecond)
	snapshot := func(id, text string) KubernetesBreakLogSnapshot {
		return KubernetesBreakLogSnapshot{ID: id, Namespace: "shop", RootUID: "root", CapturedAt: now, Data: []byte(`{"text":"` + text + `"}`)}
	}
	seq := int64(0)
	commit := func(header string, snapshots []KubernetesBreakLogSnapshot, records []KubernetesBreakLogRecord, removed []string) {
		t.Helper()
		next, err := writer.CommitKubernetesBreakLogs(context.Background(), KubernetesBreakLogCommit{Scope: scope, LeaseKey: leaseKey, Owner: "owner", BaseSeq: seq,
			Header: []byte(header), Snapshots: snapshots, Records: records, RemovedSnapshots: removed})
		if err != nil {
			t.Fatalf("commit on %d: %v", seq, err)
		}
		seq = next
	}
	commit(`{"g":1}`, []KubernetesBreakLogSnapshot{snapshot("a", "1"), snapshot("b", "1")}, []KubernetesBreakLogRecord{{Kind: 3, Key: "job", Data: []byte(`"1"`)}}, nil)

	// Before the read asks for its rows, another commit replaces a, removes
	// b, adds c and rewrites the job.
	done := false
	beforeQueryRegister.mu.Lock()
	beforeQueryRegister.before = func(query string) {
		if done || !strings.Contains(query, "FROM kubernetes_break_log_snapshots") {
			return
		}
		done = true
		commit(`{"g":2}`, []KubernetesBreakLogSnapshot{snapshot("a", "2"), snapshot("c", "2")}, []KubernetesBreakLogRecord{{Kind: 3, Key: "job", Data: []byte(`"2"`)}}, []string{"b"})
	}
	beforeQueryRegister.mu.Unlock()
	defer func() {
		beforeQueryRegister.mu.Lock()
		beforeQueryRegister.before = nil
		beforeQueryRegister.mu.Unlock()
	}()
	read, found, err := reader.ReadKubernetesBreakLogs(t.Context(), scope)
	if err != nil || !found || !done {
		t.Fatalf("read: found=%v err=%v commit between=%v", found, err, done)
	}
	var got []string
	for _, item := range read.Snapshots {
		got = append(got, item.ID+"="+string(item.Data))
	}
	for _, item := range read.Records {
		got = append(got, item.Key+"="+string(item.Data))
	}
	want := `a={"text":"1"} b={"text":"1"} job="1"`
	if read.Seq != 1 || string(read.Header) != `{"g":1}` || strings.Join(got, " ") != want {
		t.Fatalf("read with a commit between = seq %d header %s rows %q, want seq 1 and %q", read.Seq, read.Header, strings.Join(got, " "), want)
	}
}
