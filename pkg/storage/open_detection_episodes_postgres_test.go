package storage

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// detectionEpisodePostgres is a provider on a fresh database of the test
// server; the test skips without TEST_POSTGRES_DSN.
func detectionEpisodePostgres(t *testing.T) *postgresProvider {
	t.Helper()
	provider, err := NewPostgres(PostgresOptions{DSN: worstCaseDatabase(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	return provider.(*postgresProvider)
}

func TestPostgresListOpenDetectionEpisodes(t *testing.T) {
	p := detectionEpisodePostgres(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	seedOpenDetectionEpisodes(t, p, now)
	checkOpenDetectionEpisodeReads(t, p, now, nil)

	if _, err := p.RecordDetectionOccurrenceForOrg("acme", DetectionOccurrence{
		Identity: guardIdentity("licensed-org"), Frequency: 1, Severity: "high", ReceivedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := p.ListOpenDetectionEpisodes(t.Context(), OpenDetectionEpisodeQuery{Orgs: []string{"acme", "default"}, Since: now.Add(-time.Hour), Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if conditions := episodeConditions(got); !slices.Equal(conditions, []string{"licensed-org", "underscore"}) || got[0].OrgID != "acme" || got[1].OrgID != DefaultOrgID {
		t.Fatalf("two-org read = %+v", got)
	}
	got, err = p.ListOpenDetectionEpisodes(t.Context(), OpenDetectionEpisodeQuery{Since: now.Add(-24 * time.Hour)})
	if err != nil || slices.Contains(episodeConditions(got), "licensed-org") {
		t.Fatalf("default-org read includes another org: %v (%v)", episodeConditions(got), err)
	}
}

// The read scans the open-episode index over the orgs and the Since range,
// never the whole table, with any combination of filters.
func TestPostgresOpenDetectionEpisodeReadUsesAnIndex(t *testing.T) {
	p := detectionEpisodePostgres(t)
	if _, err := p.db.ExecContext(t.Context(), `
		INSERT INTO vs_detection_episodes (episode_id, org_id, identity_version, agent_kind, source, service,
			signal_kind, condition_key, fingerprint, incident_id, occurrence_count, first_seen, last_seen,
			highest_observed_severity, closed_at)
		SELECT 'e' || n, CASE WHEN n % 3 = 0 THEN 'other' ELSE 'default' END, 'v1', 'detect', 'loki', 'svc' || (n % 50),
			'logs', 'c' || n, 'f' || n, 'i' || n, 1, now() - n * interval '1 minute', now() - n * interval '1 minute',
			'high', CASE WHEN n % 2 = 0 THEN now() END
		FROM generate_series(1, 5000) AS n`); err != nil {
		t.Fatal(err)
	}
	if _, err := p.db.ExecContext(t.Context(), `ANALYZE vs_detection_episodes`); err != nil {
		t.Fatal(err)
	}
	day := time.Now().Add(-24 * time.Hour)
	queries := map[string]OpenDetectionEpisodeQuery{
		"scope only": {Since: day},
		"two orgs":   {Orgs: []string{"acme", "default"}, Since: day, Limit: 100},
		"every filter": {Orgs: []string{"acme", "default"}, Since: day, AgentKinds: []string{"detect"},
			SignalKinds: []string{"logs", "metrics"}, ExcludeSourcePrefixes: []string{"anomaly:"}, Limit: 1000},
	}
	for name, query := range queries {
		statement, args := openDetectionEpisodeStatement(query)
		plan := explainWithoutSeqScan(t, p, statement, args...)
		t.Logf("%s:\n%s", name, plan)
		if strings.Contains(plan, "Seq Scan") || !strings.Contains(plan, "idx_detection_episodes_open_last_seen") {
			t.Errorf("%s does not read through idx_detection_episodes_open_last_seen:\n%s", name, plan)
		}
		if !strings.Contains(plan, "Index Cond: ((org_id = ANY") || !strings.Contains(plan, "(last_seen >= ") {
			t.Errorf("%s does not bound the index scan by org and since:\n%s", name, plan)
		}
		if !strings.Contains(plan, "Limit") {
			t.Errorf("%s is not bounded by a limit:\n%s", name, plan)
		}
	}
}

// The guard sees the claim's own uncommitted episode through its
// transaction; a refusal leaves no episode behind.
func TestPostgresDetectionClaimGuardSharesTheClaimTransaction(t *testing.T) {
	p := detectionEpisodePostgres(t)
	now := time.Now().UTC()
	openEpisodes := func(ctx context.Context, q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}) int {
		t.Helper()
		var n int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM vs_detection_episodes WHERE condition_key = 'fenced' AND closed_at IS NULL`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	seenInTransaction := -1
	_, err := p.RecordDetectionOccurrenceForOrg(DefaultOrgID, DetectionOccurrence{
		Identity: guardIdentity("fenced"), Frequency: 1, Severity: "high", ReceivedAt: now,
		Guard: func(ctx context.Context, tx *sql.Tx) error {
			seenInTransaction = openEpisodes(ctx, tx)
			return errStaleClaimer
		},
	})
	if !errors.Is(err, ErrDetectionClaimFenced) || !errors.Is(err, errStaleClaimer) {
		t.Fatalf("refused guard error = %v", err)
	}
	if seenInTransaction != 1 {
		t.Fatalf("guard saw %d open episodes in its transaction, want the claim's own 1", seenInTransaction)
	}
	if n := openEpisodes(t.Context(), p.db); n != 0 {
		t.Fatalf("a refused guard left %d episodes", n)
	}

	decision, err := p.RecordDetectionOccurrenceForOrg(DefaultOrgID, DetectionOccurrence{
		Identity: guardIdentity("fenced"), Frequency: 1, Severity: "high", ReceivedAt: now,
		Guard: func(context.Context, *sql.Tx) error { return nil },
	})
	if err != nil || !decision.NotificationClaimed || decision.Action != DetectionEpisodeOpened {
		t.Fatalf("accepted guard decision = %+v (%v)", decision, err)
	}
	if n := openEpisodes(t.Context(), p.db); n != 1 {
		t.Fatalf("an accepted guard left %d episodes, want 1", n)
	}
}
