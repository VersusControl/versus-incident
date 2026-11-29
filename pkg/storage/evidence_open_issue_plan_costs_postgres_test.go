package storage

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// seedIssueRows adds n issue rows to a scope with a payload of about the size
// production rows carry: open ones last seen at seen, closed ones closed an
// hour after it, observation-only ones open but never part of the open set.
func seedIssueRows(t *testing.T, p *postgresProvider, key, prefix string, n int, seen time.Time, state string) {
	t.Helper()
	closed, observation := "NULL::timestamptz", "FALSE"
	switch state {
	case "closed":
		closed = "$2::timestamptz+interval '1 hour'"
	case "observation":
		observation = "TRUE"
	}
	_, err := p.db.ExecContext(t.Context(), `INSERT INTO kubernetes_evidence_issues(scope_key,occurrence_id,issue_key,first_seen,last_seen,closed_at,payload,payload_version,root_uid,namespace,kind,rule,authorization_kind,broken,severity,broke_at,last_observed_at,observation_only,model_ready)
 SELECT $1,o.id,o.issue_key,$2::timestamptz,$2::timestamptz+(g%600)*interval '1 second',`+closed+`,
 jsonb_build_object('key',o.issue_key,'occurrence_id',o.id,'kind','Pod','uid',o.issue_key||'-uid','rule','event.warning','namespace','shop','authorization_kind','Pod','broken',TRUE,'first_seen',$2::timestamptz,'last_seen',$2::timestamptz,'epoch','stable','payload',jsonb_build_object('rule','event.warning','severity','low','message',repeat(md5(o.id),12))),
 md5('version'||o.id),o.issue_key||'-uid','shop','Pod','event.warning','Pod',TRUE,'low',NULL,$2::timestamptz,`+observation+`,TRUE
 FROM generate_series(1,$4::int) g, LATERAL (SELECT $3::text||'-'||g AS issue_key,md5($1||$3::text||'-'||g)||md5('occurrence'||$3::text||'-'||g) AS id) o`, key, seen, prefix, n)
	if err != nil {
		t.Fatal(err)
	}
}

// explainWithCosts returns a statement's plan as the planner chooses it with
// its own costs, planned for the given values as a save plans it.
func explainWithCosts(t *testing.T, p *postgresProvider, statement string, args ...any) string {
	t.Helper()
	tx, err := p.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(t.Context(), `SET LOCAL plan_cache_mode=force_custom_plan`); err != nil {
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

// With the migrations run (the open-issue sighting index built, the older
// open-issue index dropped) and the table shaped as production's is (one
// cluster with 47,000 stale open issues, another with 18,000, a small one,
// closed history several times the open set, observation-only rows), every
// read of open issues is planned on an index by the planner's own costs, not
// only with sequential scans priced out: the bounded save reads, the payload
// read by id, the lookups and the read-model conversion. The open-set read of
// the previous release, which runs during a rolling update, has an index to
// use, and the planner takes it wherever it took the dropped index.
func TestPostgresOpenIssueReadsPlanOnAnIndexAtProductionShape(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	var dropped, built bool
	if err := p.db.QueryRowContext(t.Context(), `SELECT NOT EXISTS(SELECT 1 FROM pg_indexes WHERE indexname='kubernetes_evidence_open_issue'),EXISTS(SELECT 1 FROM pg_indexes WHERE indexname='kubernetes_evidence_open_issue_seen')`).Scan(&dropped, &built); err != nil {
		t.Fatal(err)
	}
	if !dropped || !built {
		t.Fatalf("after the migrations the older open-issue index is dropped %t and the sighting index built %t, want both", dropped, built)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	stale := now.Add(-48 * time.Hour)
	type shape struct {
		cluster                          string
		staleOpen, liveOpen, closed, obs int
	}
	keys := map[string]string{}
	for _, s := range []shape{{"large", 47000, 300, 120000, 6000}, {"medium", 18000, 200, 40000, 2000}, {"small", 0, 268, 20000, 500}} {
		key, err := evidenceScopeKey(EvidenceScope{OrgID: "default", ClusterID: s.cluster, ClusterUID: "physical"})
		if err != nil {
			t.Fatal(err)
		}
		keys[s.cluster] = key
		if _, err = p.db.ExecContext(t.Context(), `INSERT INTO kubernetes_evidence_scopes(scope_key,org_id,cluster_id,cluster_uid,read_model_ready,heads_backfill,observed_lag_scan) VALUES($1,'default',$2,'physical',TRUE,NULL,NULL)`, key, s.cluster); err != nil {
			t.Fatal(err)
		}
		seedIssueRows(t, p, key, "stale", s.staleOpen, stale, "open")
		seedIssueRows(t, p, key, "live", s.liveOpen, now.Add(-time.Minute), "open")
		seedIssueRows(t, p, key, "closed", s.closed, now.Add(-10*24*time.Hour), "closed")
		seedIssueRows(t, p, key, "observed", s.obs, now.Add(-24*time.Hour), "observation")
	}
	if _, err := p.db.ExecContext(t.Context(), `ANALYZE kubernetes_evidence_issues`); err != nil {
		t.Fatal(err)
	}
	recent := now.Add(-4 * time.Minute)
	// The open-set read of the release before the bounded reads, as it ran.
	previousOpenSet := `SELECT occurrence_id,issue_key,payload_version,root_uid,namespace,kind,rule,authorization_kind,broken,model_ready,first_seen,last_seen,last_observed_at,COALESCE(payload->>'last_seen',''),payload FROM kubernetes_evidence_issues WHERE scope_key=$1 AND closed_at IS NULL AND NOT observation_only`
	reported := []string{"live-1", "live-2", "live-3", "stale-7"}
	for _, cluster := range []string{"large", "medium", "small"} {
		key := keys[cluster]
		reads := []struct {
			name, sql string
			args      []any
			bounded   bool
		}{
			{"reported issues", `SELECT ` + evidenceIssueNarrowColumns + evidenceOpenIssue + ` AND issue_key=ANY($2::text[])`, []any{key, reported}, true},
			{"recent issues", `SELECT ` + evidenceIssueNarrowColumns + evidenceOpenIssue + ` AND last_seen>=$2`, []any{key, recent}, true},
			{"catch-up batch", `SELECT ` + evidenceIssueNarrowColumns + evidenceOpenIssue + ` AND last_seen<$2 AND NOT (root_uid=ANY($3::text[])) ORDER BY last_seen,occurrence_id COLLATE "C" LIMIT $4`, []any{key, recent, []string{}, MaxCatchUpResolutionsPerSave + 1}, true},
			{"next catch-up rows", `SELECT ` + evidenceIssueNarrowColumns + evidenceOpenIssue + ` AND last_seen<$2 AND NOT (root_uid=ANY($3::text[])) AND (last_seen,occurrence_id COLLATE "C")>($5,$6::text COLLATE "C") ORDER BY last_seen,occurrence_id COLLATE "C" LIMIT $4`, []any{key, recent, []string{"held"}, 1000, stale.Add(5 * time.Minute), "8"}, true},
			{"payloads by id", `SELECT ` + evidenceIssueColumns + ` FROM kubernetes_evidence_issues WHERE scope_key=$1 AND occurrence_id=ANY($2::text[])`, []any{key, []string{"a", "b", "c"}}, true},
			{"open set of the previous release", previousOpenSet, []any{key}, false},
			{"occurrence lookup", `SELECT payload FROM kubernetes_evidence_issues i WHERE i.scope_key=ANY($1::text[]) AND i.occurrence_id=$2 ORDER BY i.last_seen DESC,i.occurrence_id DESC LIMIT 1`, []any{[]string{key}, "a"}, false},
			{"root lookup", `SELECT payload FROM kubernetes_evidence_issues i WHERE i.scope_key=ANY($1::text[]) AND i.root_uid=$2 ORDER BY i.last_seen DESC,i.occurrence_id DESC LIMIT 1`, []any{[]string{key}, "live-1-uid"}, false},
			{"read-model conversion", `SELECT payload,last_seen,payload_version FROM kubernetes_evidence_issues WHERE scope_key=$1 AND NOT model_ready ORDER BY occurrence_id LIMIT $2`, []any{key, 100}, false},
		}
		for _, read := range reads {
			plans := map[string]string{"sequential scans priced out": explainWithoutSeqScan(t, p, read.sql, read.args...)}
			if read.sql == previousOpenSet {
				// The previous release reads the whole open set; for the
				// largest cluster a sequential scan can be the cheaper plan
				// whatever indexes exist. Dropping the older index must not
				// be what moves it off one.
				withOlder := explainWithOlderOpenIssueIndex(t, p, read.sql, read.args...)
				plan := explainWithCosts(t, p, read.sql, read.args...)
				if !strings.Contains(withOlder, "Seq Scan on kubernetes_evidence_issues") && strings.Contains(plan, "Seq Scan on kubernetes_evidence_issues") {
					t.Errorf("%s cluster, %s: uses an index with the older open-issue index and scans the table without it:\nwith it:\n%s\nwithout it:\n%s", cluster, read.name, withOlder, plan)
				}
				t.Logf("%s cluster, %s by the planner's costs\nwith the older index:\n%s\nwithout it:\n%s", cluster, read.name, withOlder, plan)
			} else {
				plans["planner costs"] = explainWithCosts(t, p, read.sql, read.args...)
			}
			if read.bounded {
				// Served by the index in the scope's own range: the pages a
				// read touches follow the rows it returns, not the table or
				// the other clusters' open issues.
				rows, pages := readCost(t, p, read.sql, read.args...)
				if pages > 3*rows+64 {
					t.Errorf("%s cluster, %s: touched %d pages to return %d rows", cluster, read.name, pages, rows)
				}
				t.Logf("%s cluster, %s: %d rows, %d pages", cluster, read.name, rows, pages)
			}
			for mode, plan := range plans {
				if strings.Contains(plan, "Seq Scan on kubernetes_evidence_issues") {
					t.Errorf("%s cluster, %s, %s: scans the whole issues table:\n%s", cluster, read.name, mode, plan)
				}
			}
		}
	}
}

// explainWithOlderOpenIssueIndex is explainWithCosts with the open-issue
// index the migrations drop built again, in a transaction it rolls back.
func explainWithOlderOpenIssueIndex(t *testing.T, p *postgresProvider, statement string, args ...any) string {
	t.Helper()
	tx, err := p.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(t.Context(), `CREATE INDEX kubernetes_evidence_open_issue ON kubernetes_evidence_issues(scope_key,occurrence_id) WHERE closed_at IS NULL AND NOT observation_only; SET LOCAL plan_cache_mode=force_custom_plan`); err != nil {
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

// readCost runs a statement, in a transaction it rolls back, and returns the
// rows it returned and the table and index pages it touched.
func readCost(t *testing.T, p *postgresProvider, statement string, args ...any) (rows, pages int) {
	t.Helper()
	tx, err := p.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(t.Context(), `SET LOCAL plan_cache_mode=force_custom_plan`); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err = tx.QueryRowContext(t.Context(), `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) `+statement, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var explained []struct {
		Plan struct {
			Rows int `json:"Actual Rows"`
			Hit  int `json:"Shared Hit Blocks"`
			Read int `json:"Shared Read Blocks"`
		} `json:"Plan"`
	}
	if err = json.Unmarshal(raw, &explained); err != nil || len(explained) != 1 {
		t.Fatalf("explain output %s: %v", raw, err)
	}
	return explained[0].Plan.Rows, explained[0].Plan.Hit + explained[0].Plan.Read
}
