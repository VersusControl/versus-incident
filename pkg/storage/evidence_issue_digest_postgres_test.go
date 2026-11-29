package storage

import (
	"encoding/json"
	"fmt"
	"sort"
	"testing"
	"time"
)

// digestIssue is one issue as a capture reports it.
type digestIssue struct {
	severity string
	brokeAt  time.Time
	broken   bool
}

// digestCapture is a capture of issues whose payloads carry a break time and
// measurements (count, evidence) that move on every capture.
func digestCapture(t *testing.T, store EvidenceStore, scope EvidenceScope, id string, at time.Time, count int, issues map[string]digestIssue) EvidenceBatch {
	t.Helper()
	cp, err := store.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	batch := EvidenceBatch{ID: id, Expected: cp.ID, Generation: cp.Generation, At: at, Epoch: "stable", ObservationHeartbeat: 5 * time.Minute}
	keys := make([]string, 0, len(issues))
	for issueKey := range issues {
		keys = append(keys, issueKey)
	}
	sort.Strings(keys)
	for _, issueKey := range keys {
		issue := issues[issueKey]
		payload, err := json.Marshal(map[string]any{"rule": "pod.crashloop", "severity": issue.severity, "broke_at": issue.brokeAt, "broke_at_source": "status", "count": count, "last_seen": at, "evidence": map[string]any{"restarts": count}})
		if err != nil {
			t.Fatal(err)
		}
		batch.Issues = append(batch.Issues, EvidenceIssue{Key: issueKey, Kind: "Deployment", UID: issueKey + "-uid", Rule: "pod.crashloop", Namespace: "shop", AuthorizationKind: "Pod", Broken: issue.broken, LastSeen: at, Payload: payload})
	}
	return batch
}

func digestIssues(n int, brokeAt time.Time) map[string]digestIssue {
	issues := map[string]digestIssue{}
	for i := range n {
		issues[fmt.Sprintf("svc-%03d", i)] = digestIssue{severity: "high", brokeAt: brokeAt, broken: true}
	}
	return issues
}

func commitDigestCapture(t *testing.T, p *postgresProvider, scope EvidenceScope, batch EvidenceBatch) evidenceIssueRead {
	t.Helper()
	if err := p.CommitEvidence(t.Context(), scope, batch); err != nil {
		t.Fatal(err)
	}
	return p.lastIssueRead()
}

// At steady state a save reads the payloads of the issues the capture
// changed, not of every issue it reports: the others' stored digests show
// their evidence is unchanged.
func TestPostgresSteadySaveReadsOnlyChangedPayloads(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	scope := EvidenceScope{OrgID: "default", ClusterID: "digest-steady", ClusterUID: "physical"}
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	issues := digestIssues(50, start.Add(-time.Hour))
	commitDigestCapture(t, p, scope, digestCapture(t, p, scope, "c0", start, 1, issues))
	for i, changed := range []string{"svc-001", "svc-017", "svc-001"} {
		at := start.Add(time.Duration(i+1) * 30 * time.Second)
		issues[changed] = digestIssue{severity: fmt.Sprintf("level-%d", i), brokeAt: issues[changed].brokeAt, broken: true}
		read := commitDigestCapture(t, p, scope, digestCapture(t, p, scope, fmt.Sprintf("c%d", i+1), at, i+2, issues))
		if read.rows != len(issues) || read.payloads != 1 || read.rereads != 0 {
			t.Fatalf("save %d read %d rows, %d payloads, %d re-reads; want %d rows and only the changed issue's payload", i+1, read.rows, read.payloads, read.rereads, len(issues))
		}
	}
}

// The same captures saved with the stored digests and with every reported
// payload read store exactly the same rows, journal and digests: unchanged
// issues, measurements that move, a severity change, a broken flag that
// flips, a break time the capture moves (the stored one is kept), a
// heartbeat rewrite and a recovery.
func TestPostgresSavesWithDigestsStoreWhatFullReadsStore(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	broke := start.Add(-time.Hour)
	steps := []func(map[string]digestIssue){
		func(map[string]digestIssue) {},
		func(issues map[string]digestIssue) {
			issues["svc-002"] = digestIssue{severity: "critical", brokeAt: broke, broken: true}
		},
		func(issues map[string]digestIssue) {
			issues["svc-003"] = digestIssue{severity: "high", brokeAt: broke, broken: false}
		},
		func(issues map[string]digestIssue) {
			issues["svc-004"] = digestIssue{severity: "high", brokeAt: start, broken: true}
		},
		func(map[string]digestIssue) {},
		func(issues map[string]digestIssue) { delete(issues, "svc-005") },
	}
	run := func(cluster string, useDigests bool) string {
		scope := EvidenceScope{OrgID: "default", ClusterID: cluster, ClusterUID: "physical"}
		issues := digestIssues(10, broke)
		commitDigestCapture(t, p, scope, digestCapture(t, p, scope, "c0", start, 1, issues))
		issueDigestsUsed = useDigests
		defer func() { issueDigestsUsed = true }()
		at := start
		for i, step := range steps {
			at = at.Add(30 * time.Second)
			if i == 4 {
				at = at.Add(6 * time.Minute) // past the heartbeat
			}
			step(issues)
			batch := digestCapture(t, p, scope, fmt.Sprintf("c%d", i+1), at, i+2, issues)
			batch.CoveredThrough = at
			commitDigestCapture(t, p, scope, batch)
		}
		key, err := evidenceScopeKey(scope)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := p.db.QueryContext(t.Context(), `SELECT concat_ws(' ',occurrence_id,payload_digest,broke_at) FROM kubernetes_evidence_issues WHERE scope_key=$1 ORDER BY occurrence_id`, key)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		digests := []string{}
		for rows.Next() {
			var line string
			if err = rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			digests = append(digests, line)
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		return storedScope(t, p, scope) + fmt.Sprint(digests)
	}
	full := run("digest-parity-full", false)
	digested := run("digest-parity-digests", true)
	if full != digested {
		t.Fatalf("saves that trust the stored digests stored other rows than saves that read every payload\ndigests: %.1500s\nfull:    %.1500s", digested, full)
	}
}

// A reported issue whose stored digest is missing or does not match the
// capture always has its payload read, and a change the digest hides from
// no one is saved.
func TestPostgresDigestMismatchReadsThePayload(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	scope := EvidenceScope{OrgID: "default", ClusterID: "digest-mismatch", ClusterUID: "physical"}
	key, err := evidenceScopeKey(scope)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	issues := digestIssues(10, start.Add(-time.Hour))
	commitDigestCapture(t, p, scope, digestCapture(t, p, scope, "c0", start, 1, issues))
	// One row as an earlier release left it, with no digest, and one whose
	// digest names other evidence.
	if _, err = p.db.ExecContext(t.Context(), `UPDATE kubernetes_evidence_issues SET payload_digest=CASE issue_key WHEN 'svc-001' THEN NULL ELSE 'other' END WHERE scope_key=$1 AND issue_key IN ('svc-001','svc-002')`, key); err != nil {
		t.Fatal(err)
	}
	read := commitDigestCapture(t, p, scope, digestCapture(t, p, scope, "c1", start.Add(30*time.Second), 2, issues))
	if read.payloads != 2 {
		t.Fatalf("the save read %d payloads, want the two rows without a matching digest", read.payloads)
	}
	// The digest is written with the next whole rewrite, the heartbeat's at
	// the latest; until then their payloads are read on every save. The
	// heartbeat rewrites the others from the capture without reading theirs.
	read = commitDigestCapture(t, p, scope, digestCapture(t, p, scope, "c2", start.Add(time.Minute), 3, issues))
	if read.payloads != 2 {
		t.Fatalf("the save read %d payloads, want the same two rows again", read.payloads)
	}
	read = commitDigestCapture(t, p, scope, digestCapture(t, p, scope, "c3", start.Add(7*time.Minute), 4, issues))
	if read.payloads != 2 {
		t.Fatalf("the heartbeat save read %d payloads, want the two rows without a matching digest", read.payloads)
	}
	read = commitDigestCapture(t, p, scope, digestCapture(t, p, scope, "c4", start.Add(7*time.Minute+30*time.Second), 5, issues))
	if read.payloads != 0 {
		t.Fatalf("the save read %d payloads of unchanged issues after the rewrite, want none", read.payloads)
	}
	// A changed issue never matches its digest: its payload is read and the
	// change is saved.
	issues["svc-003"] = digestIssue{severity: "critical", brokeAt: issues["svc-003"].brokeAt, broken: true}
	read = commitDigestCapture(t, p, scope, digestCapture(t, p, scope, "c5", start.Add(8*time.Minute), 6, issues))
	if read.payloads != 1 {
		t.Fatalf("the save read %d payloads, want the changed issue's", read.payloads)
	}
	var severity string
	if err = p.db.QueryRowContext(t.Context(), `SELECT payload->'payload'->>'severity' FROM kubernetes_evidence_issues WHERE scope_key=$1 AND issue_key='svc-003' AND closed_at IS NULL`, key).Scan(&severity); err != nil {
		t.Fatal(err)
	}
	if severity != "critical" {
		t.Fatalf("the changed issue is stored with severity %q, want critical", severity)
	}
}
