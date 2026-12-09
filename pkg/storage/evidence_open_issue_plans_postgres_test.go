package storage

import (
	"strings"
	"testing"
	"time"
)

// Every read of the issues table is served by an index once the migrations
// have run: the save's bounded reads by the open-issue sighting index, and the
// open-set read an older build runs during a rolling update, the payload read
// by id, the occurrence lookups and the read-model conversion by theirs. With
// sequential scans priced out, a plan that still scans the table has no index
// to use.
func TestPostgresIssueReadsUseAnIndex(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	scope := EvidenceScope{OrgID: "default", ClusterID: "issue-read-plans", ClusterUID: "physical"}
	key, err := evidenceScopeKey(scope)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	commitTo(t, p, scope, "c0", start, backlogKeys("live", 20), nil)
	seedOpenBacklog(t, p, key, "gone", 2000, start.Add(-2*time.Hour))
	if _, err = p.db.ExecContext(t.Context(), `ANALYZE kubernetes_evidence_issues`); err != nil {
		t.Fatal(err)
	}
	threshold := start.Add(-3 * time.Minute)
	// The catch-up reads take a batch much smaller than the backlog, as in
	// production; a batch as large as this small table is read whole.
	reads := []struct {
		name, index, sql string
		args             []any
	}{
		{"reported issues", "kubernetes_evidence_active_issue", `SELECT ` + evidenceIssueNarrowColumns + evidenceOpenIssue + ` AND issue_key=ANY($2::text[])`, []any{key, []string{"live-00001", "live-00002"}}},
		{"recent issues", "kubernetes_evidence_open_issue_seen", `SELECT ` + evidenceIssueNarrowColumns + evidenceOpenIssue + ` AND last_seen>=$2`, []any{key, threshold}},
		{"catch-up batch", "kubernetes_evidence_open_issue_seen", `SELECT ` + evidenceIssueNarrowColumns + evidenceOpenIssue + ` AND last_seen<$2 AND NOT (root_uid=ANY($3::text[])) ORDER BY last_seen,occurrence_id COLLATE "C" LIMIT $4`, []any{key, threshold, []string{}, 100}},
		{"next catch-up rows", "kubernetes_evidence_open_issue_seen", `SELECT ` + evidenceIssueNarrowColumns + evidenceOpenIssue + ` AND last_seen<$2 AND NOT (root_uid=ANY($3::text[])) AND (last_seen,occurrence_id COLLATE "C")>($5,$6::text COLLATE "C") ORDER BY last_seen,occurrence_id COLLATE "C" LIMIT $4`, []any{key, threshold, []string{"held"}, 100, start.Add(-2 * time.Hour), "8"}},
		{"payloads by id", "", `SELECT ` + evidenceIssueColumns + ` FROM kubernetes_evidence_issues WHERE scope_key=$1 AND occurrence_id=ANY($2::text[])`, []any{key, []string{"a", "b"}}},
		{"every open issue, as an older build reads them", "", `SELECT ` + evidenceIssueNarrowColumns + evidenceOpenIssue, []any{key}},
		{"occurrence lookup", "", `SELECT payload FROM kubernetes_evidence_issues i WHERE i.scope_key=$1 AND i.occurrence_id=$2 ORDER BY i.last_seen DESC,i.occurrence_id DESC LIMIT 1`, []any{key, "a"}},
		{"root lookup", "", `SELECT payload FROM kubernetes_evidence_issues i WHERE i.scope_key=$1 AND i.root_uid=$2 ORDER BY i.last_seen DESC,i.occurrence_id DESC LIMIT 1`, []any{key, "live-00001-uid"}},
		{"read-model conversion", "", `SELECT payload,last_seen,payload_version FROM kubernetes_evidence_issues WHERE scope_key=$1 AND NOT model_ready ORDER BY occurrence_id LIMIT $2`, []any{key, 100}},
	}
	for _, read := range reads {
		plan := explainWithoutSeqScan(t, p, read.sql, read.args...)
		t.Logf("%s:\n%s", read.name, plan)
		if strings.Contains(plan, "Seq Scan on kubernetes_evidence_issues") {
			t.Errorf("%s scans the whole issues table:\n%s", read.name, plan)
		}
		if read.index != "" && !strings.Contains(plan, read.index) {
			t.Errorf("%s does not use %s:\n%s", read.name, read.index, plan)
		}
	}
}

// explainWithoutSeqScan returns a statement's plan with sequential scans
// priced out, in a transaction it rolls back.
func explainWithoutSeqScan(t *testing.T, p *postgresProvider, statement string, args ...any) string {
	t.Helper()
	tx, err := p.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(t.Context(), `SET LOCAL enable_seqscan=off; SET LOCAL plan_cache_mode=force_custom_plan`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.QueryContext(t.Context(), `EXPLAIN `+statement, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	lines := []string{}
	for rows.Next() {
		var line string
		if err = rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

// A fresh database never gets the open-issue index the sighting index
// replaced, and a database an earlier build gave that index loses it when the
// sighting index's migration runs.
func TestPostgresMigrationsLeaveNoOldOpenIssueIndex(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	indexes := func() (old, seen bool) {
		t.Helper()
		if err := p.db.QueryRowContext(t.Context(), `SELECT
 EXISTS(SELECT 1 FROM pg_indexes WHERE tablename='kubernetes_evidence_issues' AND indexname='kubernetes_evidence_open_issue'),
 EXISTS(SELECT 1 FROM pg_indexes WHERE tablename='kubernetes_evidence_issues' AND indexname='kubernetes_evidence_open_issue_seen')`).Scan(&old, &seen); err != nil {
			t.Fatal(err)
		}
		return old, seen
	}
	if old, seen := indexes(); old || !seen {
		t.Fatalf("after migrating an empty database: old open-issue index %t, sighting index %t; want only the sighting index", old, seen)
	}
	var created int
	if err := p.db.QueryRowContext(t.Context(), `SELECT count(*) FROM versus_schema_migrations WHERE filename LIKE '%open_issue_index%'`).Scan(&created); err != nil {
		t.Fatal(err)
	}
	if created != 0 {
		t.Fatalf("%d migrations creating the old open-issue index ran on an empty database, want none", created)
	}

	// The state an earlier build left: the old index, and the sighting
	// index's migration not yet run.
	for _, statement := range []string{
		`CREATE INDEX kubernetes_evidence_open_issue ON kubernetes_evidence_issues(scope_key,occurrence_id) WHERE closed_at IS NULL AND NOT observation_only`,
		`DROP INDEX kubernetes_evidence_open_issue_seen`,
		`DELETE FROM versus_schema_migrations WHERE filename='054_kubernetes_evidence_open_issue_seen.sql'`,
	} {
		if _, err := p.db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.migrate(); err != nil {
		t.Fatal(err)
	}
	if old, seen := indexes(); old || !seen {
		t.Fatalf("after upgrading a database with the old index: old open-issue index %t, sighting index %t; want only the sighting index", old, seen)
	}
}
