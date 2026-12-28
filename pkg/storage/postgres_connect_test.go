package storage

// postgres_connect_test.go — covers the bounded, redacted, retried Postgres
// connect hardening: redactDSN must never leak a password, and an unreachable
// DSN must fail within its configured budget instead of hanging. It also covers
// how the startup options for Kubernetes history are resolved.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestEvidenceRetentionOption(t *testing.T) {
	tests := []struct {
		name       string
		configured string
		env        string
		want       time.Duration
		invalid    bool
	}{
		{name: "empty means seven days", want: 168 * time.Hour},
		{name: "zero keeps everything", configured: "0", want: 0},
		{name: "configured value", configured: "720h", want: 720 * time.Hour},
		{name: "environment overrides the configured value", configured: "720h", env: "0", want: 0},
		{name: "environment alone", env: "9504h", want: 9504 * time.Hour},
		{name: "negative is rejected", configured: "-1h", invalid: true},
		{name: "unreadable is rejected", configured: "7d", invalid: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("KUBERNETES_EVIDENCE_RETENTION", test.env)
			got, err := evidenceRetentionOption(test.configured)
			if test.invalid {
				if err == nil {
					t.Fatalf("retention %q accepted as %s, want an error", test.configured, got)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("retention = %s, %v; want %s", got, err, test.want)
			}
		})
	}
}

func TestEvidenceRetentionZeroDeletesAndThinsNothing(t *testing.T) {
	// No database: with retention off neither path may reach one.
	p := &postgresProvider{evidenceRetention: 0}
	if cutoff := p.evidenceCutoff(); !cutoff.IsZero() {
		t.Fatalf("save cutoff = %s, want none so every record is written", cutoff)
	}
	ran, err := p.compactEvidenceBatch(context.Background())
	if ran || err != nil {
		t.Fatalf("compaction ran = %v, err = %v; want no month drop and no thinning", ran, err)
	}
}

func TestEvidenceRetentionDefaultSetsSaveCutoff(t *testing.T) {
	t.Setenv("KUBERNETES_EVIDENCE_RETENTION", "")
	retention, err := evidenceRetentionOption("")
	if err != nil {
		t.Fatal(err)
	}
	p := &postgresProvider{evidenceRetention: retention}
	before := time.Now().UTC().Add(-168 * time.Hour)
	cutoff := p.evidenceCutoff()
	if cutoff.Before(before) || cutoff.After(time.Now().UTC().Add(-168*time.Hour)) {
		t.Fatalf("save cutoff = %s, want seven days ago", cutoff)
	}
}

func TestRedactDSN(t *testing.T) {
	cases := []struct {
		name   string
		dsn    string
		want   string
		absent string // substring that must NOT appear (e.g. the password)
	}{
		{
			name:   "url form with password",
			dsn:    "postgres://versus:s3cr3t@db.internal:5432/incidents?sslmode=disable",
			want:   "versus@db.internal:5432/incidents",
			absent: "s3cr3t",
		},
		{
			name:   "url form without user",
			dsn:    "postgres://db.internal:5432/incidents",
			want:   "db.internal:5432/incidents",
			absent: "@",
		},
		{
			name:   "keyword form with password",
			dsn:    "host=db.internal port=5432 dbname=incidents user=versus password=s3cr3t sslmode=disable",
			want:   "db.internal:5432/incidents",
			absent: "s3cr3t",
		},
		{
			name:   "malformed dsn falls back to constant",
			dsn:    "::::not a dsn::::password=leakme",
			want:   "postgres",
			absent: "leakme",
		},
		{
			name: "empty dsn falls back to constant",
			dsn:  "",
			want: "postgres",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redactDSN(tc.dsn)
			if got != tc.want {
				t.Fatalf("redactDSN(%q) = %q, want %q", tc.dsn, got, tc.want)
			}
			if tc.absent != "" && strings.Contains(got, tc.absent) {
				t.Fatalf("redactDSN(%q) = %q leaked %q", tc.dsn, got, tc.absent)
			}
		})
	}
}

// TestRedactDSN_NeverLeaksPassword sweeps a range of DSN shapes to assert the
// literal password token never survives redaction.
func TestRedactDSN_NeverLeaksPassword(t *testing.T) {
	const password = "TOPSECRET_PW"
	dsns := []string{
		"postgres://user:" + password + "@host:5432/db?sslmode=disable",
		"postgresql://user:" + password + "@host/db",
		"host=host port=5432 dbname=db user=user password=" + password,
		"password=" + password + " host=host dbname=db",
	}
	for _, dsn := range dsns {
		if got := redactDSN(dsn); strings.Contains(got, password) {
			t.Fatalf("redactDSN(%q) leaked password: %q", dsn, got)
		}
	}
}

// TestNewPostgres_UnreachableIsBounded proves the connect no longer hangs: a
// DSN pointing at a closed port with a tiny budget returns an error quickly
// instead of blocking on the OS TCP connect timeout.
func TestNewPostgres_UnreachableIsBounded(t *testing.T) {
	t.Setenv("POSTGRES_CONNECT_TIMEOUT", "2s")

	const dsn = "postgres://versus:versus@127.0.0.1:1/versus?sslmode=disable"

	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := NewPostgres(PostgresOptions{DSN: dsn})
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("NewPostgres to a closed port should return an error")
		}
		if strings.Contains(err.Error(), "versus:versus") {
			t.Fatalf("error leaked DSN credentials: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("NewPostgres hung on unreachable host (>%s); bound not enforced", time.Since(start))
	}
}

// A provider opened without history maintenance starts no maintenance
// goroutine and no history pool, and every path it serves stays inside the
// one pool the caller sized, even when the environment sizes the main server
// larger. The default provider keeps both.
func TestPostgresWithoutHistoryMaintenanceStartsNoMaintenanceAndKeepsItsPool(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("explicit isolated harness Postgres required")
	}
	t.Setenv("POSTGRES_MAX_OPEN_CONNS", "16")
	t.Setenv("POSTGRES_HISTORY_READ_CONCURRENCY", "8")
	open := func(options PostgresOptions) *postgresProvider {
		options.DSN = dsn
		provider, err := NewPostgres(options)
		if err != nil {
			t.Fatal("isolated Postgres initialization failed")
		}
		t.Cleanup(func() { _ = provider.Close() })
		return provider.(*postgresProvider)
	}

	defaults := open(PostgresOptions{})
	if defaults.maintenanceDone == nil || defaults.historyDB == nil {
		t.Fatal("the default provider no longer runs history maintenance or its read pool")
	}

	worker := open(PostgresOptions{WithoutHistoryMaintenance: true, MaxOpenConns: 2})
	if worker.maintenanceDone != nil || worker.maintenanceCancel != nil {
		t.Fatal("a provider without history maintenance started its maintenance goroutine")
	}
	if worker.historyDB != nil || worker.historySaveDB != nil {
		t.Fatal("a provider without history maintenance opened a history pool")
	}
	if got := worker.db.Stats().MaxOpenConnections; got != 2 {
		t.Fatalf("pool cap = %d, want the 2 the caller gave", got)
	}

	scope := EvidenceScope{OrgID: "synthetic-worker-pool", ClusterID: fmt.Sprintf("cluster-%d", time.Now().UnixNano()), ClusterUID: "physical"}
	at := time.Now().UTC().Add(-time.Hour)
	const callers = 12
	errs := make(chan error, callers)
	for i := range callers {
		go func() {
			var err error
			switch i % 3 {
			case 0:
				err = worker.SaveIncident(&IncidentRecord{ID: fmt.Sprintf("worker-pool-%d-%d", time.Now().UnixNano(), i), CreatedAt: time.Now().UTC(), Title: "worker pool"})
			case 1:
				_, err = worker.ListIncidents(5)
			default:
				_, err = worker.QueryEvidence(t.Context(), scope, EvidenceQuery{Since: at, Until: at.Add(2 * time.Hour), Type: "issue", Limit: 1})
			}
			errs <- err
		}()
	}
	for range callers {
		if err := waitFor(t, errs, "a call through the capped pool"); err != nil {
			t.Fatalf("call through the capped pool: %v", err)
		}
	}
	if stats := worker.db.Stats(); stats.MaxOpenConnections != 2 || stats.OpenConnections > 2 {
		t.Fatalf("pool after the calls = %+v, want at most 2 connections", stats)
	}
	if worker.maintenanceDone != nil || worker.historyDB != nil {
		t.Fatal("serving calls started history maintenance or a history pool")
	}
}
