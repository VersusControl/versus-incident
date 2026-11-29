package storage

import (
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// keepDigestsAsBefore leaves the scope's payload digests as they were before
// a save, the way a release that does not know the digest column leaves them:
// the rows it rewrote keep the digest an earlier save wrote, and the rows it
// opened have none.
func keepDigestsAsBefore(t *testing.T, p *postgresProvider, key string, before map[string]sql.NullString) {
	t.Helper()
	if _, err := p.db.ExecContext(t.Context(), `UPDATE kubernetes_evidence_issues SET payload_digest=NULL WHERE scope_key=$1`, key); err != nil {
		t.Fatal(err)
	}
	ids, digests := []string{}, []string{}
	for id, digest := range before {
		if digest.Valid {
			ids, digests = append(ids, id), append(digests, digest.String)
		}
	}
	if _, err := p.db.ExecContext(t.Context(), `UPDATE kubernetes_evidence_issues i SET payload_digest=x.digest FROM unnest($2::text[],$3::text[]) AS x(id,digest) WHERE i.scope_key=$1 AND i.occurrence_id=x.id`, key, ids, digests); err != nil {
		t.Fatal(err)
	}
}

func storedDigests(t *testing.T, p *postgresProvider, key string) map[string]sql.NullString {
	t.Helper()
	rows, err := p.db.QueryContext(t.Context(), `SELECT occurrence_id,payload_digest FROM kubernetes_evidence_issues WHERE scope_key=$1`, key)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	digests := map[string]sql.NullString{}
	for rows.Next() {
		var id string
		var digest sql.NullString
		if err = rows.Scan(&id, &digest); err != nil {
			t.Fatal(err)
		}
		digests[id] = digest
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return digests
}

// A rolling update interleaves saves by a release that writes no digests
// with saves that trust them. Rows with no digest, rows an older save
// rewrote under a digest it did not update, evidence that the older release
// changed and the newer capture changes back, heartbeat rewrites by each
// release, a moved break time, a broken flag that flips and a recovery: the
// mixed scope stores exactly the rows, journal and coverage that a scope
// whose saves all read every reported payload stores, and once the newer
// release has rewritten every row a steady save reads no payload.
func TestPostgresDigestsWrittenAroundAnOlderReleaseSaveWhatFullReadsSave(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	t.Cleanup(func() { issueDigestsUsed = true })
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	broke := start.Add(-time.Hour)
	type step struct {
		older  bool // saved by the release that writes no digests
		after  time.Duration
		change func(map[string]digestIssue)
	}
	severity := func(issueKey, level string) func(map[string]digestIssue) {
		return func(issues map[string]digestIssue) {
			issue := issues[issueKey]
			issue.severity = level
			issues[issueKey] = issue
		}
	}
	steady := func(map[string]digestIssue) {}
	steps := []step{
		{older: true, after: 30 * time.Second, change: severity("svc-002", "critical")},
		{after: 30 * time.Second, change: severity("svc-002", "high")},
		{older: true, after: 30 * time.Second, change: steady},
		{after: 30 * time.Second, change: func(issues map[string]digestIssue) {
			issues["svc-004"] = digestIssue{severity: "high", brokeAt: start, broken: true}
		}},
		{older: true, after: 6 * time.Minute, change: steady},
		{after: 30 * time.Second, change: func(issues map[string]digestIssue) {
			issues["svc-003"] = digestIssue{severity: "high", brokeAt: broke, broken: false}
		}},
		{after: 6 * time.Minute, change: steady},
		{older: true, after: 30 * time.Second, change: severity("svc-006", "low")},
		{after: 30 * time.Second, change: severity("svc-006", "high")},
		{after: 30 * time.Second, change: func(issues map[string]digestIssue) { delete(issues, "svc-005") }},
		{after: 30 * time.Second, change: steady},
	}
	run := func(cluster string, mixed bool) (string, []evidenceIssueRead) {
		scope := EvidenceScope{OrgID: "default", ClusterID: cluster, ClusterUID: "physical"}
		key, err := evidenceScopeKey(scope)
		if err != nil {
			t.Fatal(err)
		}
		issues := digestIssues(10, broke)
		issueDigestsUsed = mixed
		commitDigestCapture(t, p, scope, digestCapture(t, p, scope, "c0", start, 1, issues))
		if mixed {
			// Two rows as the older release left them: no digest.
			if _, err = p.db.ExecContext(t.Context(), `UPDATE kubernetes_evidence_issues SET payload_digest=NULL WHERE scope_key=$1 AND issue_key IN ('svc-007','svc-008')`, key); err != nil {
				t.Fatal(err)
			}
		}
		reads := []evidenceIssueRead{}
		at := start
		for i, s := range steps {
			at = at.Add(s.after)
			s.change(issues)
			batch := digestCapture(t, p, scope, fmt.Sprintf("c%d", i+1), at, i+2, issues)
			batch.CoveredThrough = at
			older := mixed && s.older
			var before map[string]sql.NullString
			if older {
				before = storedDigests(t, p, key)
				issueDigestsUsed = false
			}
			reads = append(reads, commitDigestCapture(t, p, scope, batch))
			if older {
				keepDigestsAsBefore(t, p, key, before)
				issueDigestsUsed = true
			}
		}
		issueDigestsUsed = true
		return storedScope(t, p, scope), reads
	}
	full, _ := run("digest-rolling-full", false)
	mixed, reads := run("digest-rolling-mixed", true)
	if full != mixed {
		t.Fatalf("a scope saved across an older release stored other rows than one whose saves read every payload\nmixed: %.2000s\nfull:  %.2000s", mixed, full)
	}
	if last := reads[len(reads)-1]; last.payloads != 0 || last.rereads != 0 {
		t.Fatalf("a steady save after the newer release rewrote every row read %d payloads and re-read %d times, want none", last.payloads, last.rereads)
	}
}
