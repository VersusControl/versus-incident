package storage

import (
	"fmt"
	"sort"
	"testing"
	"time"
)

// openIssueSnapshot is what a store holds after a save, in a form every
// backend can produce: the open issues by key with their last sighting, the
// resolved occurrences with when they resolved, and the coverage the
// checkpoint records.
type openIssueSnapshot struct {
	open, closed string
	covered      time.Time
}

// storeIssues lists a store's issues: the open ones by key with their last
// sighting, and the resolved occurrences by id with when they resolved.
func storeIssues(t *testing.T, store EvidenceStore, scope EvidenceScope) (open, closed []string) {
	t.Helper()
	if p, ok := store.(*postgresProvider); ok {
		key, err := evidenceScopeKey(scope)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := p.db.QueryContext(t.Context(), `SELECT issue_key,occurrence_id,last_seen,closed_at FROM kubernetes_evidence_issues WHERE scope_key=$1 AND NOT observation_only`, key)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var issueKey, id string
			var seen time.Time
			var closedAt *time.Time
			if err = rows.Scan(&issueKey, &id, &seen, &closedAt); err != nil {
				t.Fatal(err)
			}
			if closedAt == nil {
				open = append(open, issueKey+"@"+seen.UTC().Format(time.RFC3339Nano))
			} else {
				closed = append(closed, id+"@"+closedAt.UTC().Format(time.RFC3339Nano))
			}
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
	} else {
		state, err := blobEvidenceRead(t.Context(), store.(Provider), scope)
		if err != nil {
			t.Fatal(err)
		}
		for issueKey, issue := range state.Active {
			open = append(open, issueKey+"@"+issue.LastSeen.UTC().Format(time.RFC3339Nano))
		}
		for id, issue := range state.Occurrences {
			if issue.ClosedAt != nil && !issue.ObservationOnly {
				closed = append(closed, id+"@"+issue.ClosedAt.UTC().Format(time.RFC3339Nano))
			}
		}
	}
	sort.Strings(open)
	sort.Strings(closed)
	return open, closed
}

func snapshotOf(t *testing.T, store EvidenceStore, scope EvidenceScope) openIssueSnapshot {
	t.Helper()
	open, closed := storeIssues(t, store, scope)
	cp, err := store.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	return openIssueSnapshot{open: fmt.Sprint(len(open), open), closed: fmt.Sprint(len(closed), closed), covered: cp.CoveredThrough.UTC()}
}

// backlogKeys are n issue keys gone long ago, and liveKeys the issues a
// cluster reports on every capture.
func backlogKeys(prefix string, n int) map[string]string {
	keys := map[string]string{}
	for i := range n {
		keys[fmt.Sprintf("%s-%05d", prefix, i)] = "low"
	}
	return keys
}

func withKeys(maps ...map[string]string) map[string]string {
	all := map[string]string{}
	for _, keys := range maps {
		for issueKey, severity := range keys {
			all[issueKey] = severity
		}
	}
	return all
}

// firstAndLastInResolveOrder are the keys of a backlog opened by one capture
// that a save resolves first and last: equal last sightings resolve in
// occurrence order, and an occurrence is named after its opening capture.
func firstAndLastInResolveOrder(captureID string, backlog map[string]string) (string, string) {
	keys := make([]string, 0, len(backlog))
	for issueKey := range backlog {
		keys = append(keys, issueKey)
	}
	sort.Slice(keys, func(a, b int) bool {
		return evidenceDigest(captureID, keys[a]) < evidenceDigest(captureID, keys[b])
	})
	return keys[0], keys[len(keys)-1]
}

// Memory, file and Postgres apply the same captures to a backlog larger than
// one save's catch-up batch, with a recovery, a backlog issue reported again
// and a held root, and hold the same open issues, coverage and journal
// counts after every save.
func TestOpenIssueReadsKeepEveryStoreInStep(t *testing.T) {
	stores := everyEvidenceStore()
	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Microsecond)
	backlog := backlogKeys("gone", MaxCatchUpResolutionsPerSave+200)
	live := backlogKeys("live", 10)
	reported, _ := firstAndLastInResolveOrder("c0", backlog)
	held := "gone-00007"
	type step struct {
		issues  map[string]string
		covered bool
		hold    []string
	}
	steps := []step{
		{issues: withKeys(backlog, live)},
		{issues: live},
		{issues: withKeys(live, map[string]string{reported: "low"}), covered: true, hold: []string{held + "-uid"}},
		{issues: backlogKeys("live", 9), covered: true},
		{issues: backlogKeys("live", 9), covered: true},
	}
	snapshots := map[string][]openIssueSnapshot{}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			store := open(t)
			scope := EvidenceScope{OrgID: "default", ClusterID: "open-issue-parity", ClusterUID: "physical"}
			at := start
			for i, s := range steps {
				if i == 1 {
					at = at.Add(time.Hour)
				} else if i > 1 {
					at = at.Add(time.Minute)
				}
				covered := at
				commitTo(t, store, scope, fmt.Sprintf("c%d", i), at, s.issues, func(batch *EvidenceBatch) {
					batch.CaptureInterval = time.Minute
					batch.HoldOpen = s.hold
					if s.covered {
						batch.CoveredThrough = covered
					}
				})
				snapshots[name] = append(snapshots[name], snapshotOf(t, store, scope))
			}
		})
	}
	reference, ok := snapshots["memory"]
	if !ok || len(reference) != len(steps) {
		t.Fatal("the memory store did not save every capture")
	}
	for name, got := range snapshots {
		if len(got) != len(steps) {
			continue // skipped without a test database
		}
		for i := range steps {
			if got[i].open != reference[i].open {
				t.Fatalf("%s after save %d holds other open issues than memory:\n%s: %.400s\nmemory: %.400s", name, i, name, got[i].open, reference[i].open)
			}
			if got[i].closed != reference[i].closed {
				t.Fatalf("%s after save %d resolved other issues than memory:\n%s: %.400s\nmemory: %.400s", name, i, name, got[i].closed, reference[i].closed)
			}
			if !got[i].covered.Equal(reference[i].covered) {
				t.Fatalf("%s after save %d records coverage %s, memory %s", name, i, got[i].covered, reference[i].covered)
			}
		}
	}
	last := reference[len(reference)-1]
	if last.covered.IsZero() {
		t.Fatal("the backlog drained but the coverage was never recorded")
	}
}

// seedOpenBacklog adds n open issues to a scope, all last seen at seen, the
// shape a cluster's backlog of long-gone issues has in production.
func seedOpenBacklog(t *testing.T, p *postgresProvider, key, prefix string, n int, seen time.Time) {
	t.Helper()
	_, err := p.db.ExecContext(t.Context(), `INSERT INTO kubernetes_evidence_issues(scope_key,occurrence_id,issue_key,first_seen,last_seen,closed_at,payload,payload_version,root_uid,namespace,kind,rule,authorization_kind,broken,severity,broke_at,last_observed_at,observation_only,model_ready)
 SELECT $1,o.id,o.issue_key,$2::timestamptz,$2::timestamptz,NULL,
 jsonb_build_object('key',o.issue_key,'occurrence_id',o.id,'kind','Pod','uid',o.issue_key||'-uid','rule','event.warning','namespace','shop','authorization_kind','Pod','broken',TRUE,'first_seen',$2::timestamptz,'last_seen',$2::timestamptz,'epoch','stable','payload',jsonb_build_object('rule','event.warning','severity','low')),
 md5('version'||o.id),o.issue_key||'-uid','shop','Pod','event.warning','Pod',TRUE,'low',NULL,$2::timestamptz,FALSE,TRUE
 FROM (SELECT $3::text||'-'||g AS issue_key,md5($3::text||g)||md5('occurrence'||$3::text||g) AS id FROM generate_series(1,$4::int) g) o`, key, seen, prefix, n)
	if err != nil {
		t.Fatal(err)
	}
}

func openCount(t *testing.T, p *postgresProvider, key, prefix string) int {
	t.Helper()
	var open int
	if err := p.db.QueryRowContext(t.Context(), `SELECT count(*) FROM kubernetes_evidence_issues WHERE scope_key=$1 AND closed_at IS NULL AND issue_key LIKE $2||'-%'`, key, prefix).Scan(&open); err != nil {
		t.Fatal(err)
	}
	return open
}

func eventCount(t *testing.T, p *postgresProvider, key, eventType string) int {
	t.Helper()
	var count int
	if err := p.db.QueryRowContext(t.Context(), `SELECT count(*) FROM kubernetes_evidence_events WHERE scope_key=$1 AND event_type=$2`, key, eventType).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// A save over a backlog of 50,000 long-gone issues reads the issues the
// cluster has now, the ones that just went away and one catch-up batch, never
// the backlog: the backlog drains a batch a save, oldest first, while new
// issues keep going away, and the coverage is recorded only by the save that
// leaves nothing waiting.
func TestPostgresSaveReadsABoundedSetWhileABacklogDrains(t *testing.T) {
	const backlog, liveCount, joining = 50000, 300, 100
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	scope := EvidenceScope{OrgID: "default", ClusterID: "open-issue-drain", ClusterUID: "physical"}
	key, err := evidenceScopeKey(scope)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	live := backlogKeys("live", liveCount)
	commitTo(t, p, scope, "c0", start, live, nil)
	seedOpenBacklog(t, p, key, "gone", backlog, start.Add(-2*time.Hour))

	saves := (backlog + MaxCatchUpResolutionsPerSave - 1) / MaxCatchUpResolutionsPerSave
	at := start
	var reads []time.Duration
	for save := 1; save <= saves; save++ {
		at = at.Add(time.Minute)
		// The cluster reports its live issues and a hundred new ones; the
		// hundred of the previous capture are gone.
		cp, err := p.EvidenceCheckpoint(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		batch := issueCapture(t, fmt.Sprintf("c%d", save), cp.ID, cp.Generation, at, 1, withKeys(live, backlogKeys(fmt.Sprintf("flash%d", save), joining)))
		batch.CoveredThrough, batch.CaptureInterval = at, time.Minute
		batch = normalizeEvidenceBatch(batch)
		reads = append(reads, timeIssueRead(t, p, key, scope, batch))
		closedBefore := eventCount(t, p, key, EvidenceIssueCaughtUp)
		resolvedBefore := eventCount(t, p, key, "issue_resolved")
		if err = p.CommitEvidence(t.Context(), scope, batch); err != nil {
			t.Fatal(err)
		}
		read := p.lastIssueRead()
		recentlyGone := 0
		if save > 1 {
			recentlyGone = joining
		}
		// Reported (live) + recent (the ones that just went away) + one
		// catch-up batch and the row that shows more wait.
		if limit := liveCount + recentlyGone + MaxCatchUpResolutionsPerSave + 1; read.rows > limit {
			t.Fatalf("save %d read %d issue rows, want at most %d (live %d, gone since the last capture %d, catch-up %d+1)", save, read.rows, limit, liveCount, recentlyGone, MaxCatchUpResolutionsPerSave)
		}
		if limit := liveCount + recentlyGone + MaxCatchUpResolutionsPerSave; read.payloads > limit {
			t.Fatalf("save %d read %d payloads, want at most %d: only the issues it writes", save, read.payloads, limit)
		}
		if read.rereads != 0 {
			t.Fatalf("save %d read payloads again after applying the capture %d times, want none", save, read.rereads)
		}
		t.Logf("save %d: %d issue rows read, %d with payload; read took %s", save, read.rows, read.payloads, reads[len(reads)-1])
		if caughtUp := eventCount(t, p, key, EvidenceIssueCaughtUp) - closedBefore; caughtUp != MaxCatchUpResolutionsPerSave {
			t.Fatalf("save %d caught up %d issues, want %d", save, caughtUp, MaxCatchUpResolutionsPerSave)
		}
		if resolved := eventCount(t, p, key, "issue_resolved") - resolvedBefore; resolved != recentlyGone {
			t.Fatalf("save %d resolved %d issues that just went away, want %d", save, resolved, recentlyGone)
		}
		if open, want := openCount(t, p, key, "gone"), backlog-save*MaxCatchUpResolutionsPerSave; open != want {
			t.Fatalf("after save %d the backlog has %d open issues, want %d", save, open, want)
		}
		cp, err = p.EvidenceCheckpoint(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		if recorded := !cp.CoveredThrough.IsZero(); recorded != (save == saves) {
			t.Fatalf("save %d of %d: coverage recorded %t, want it recorded only when nothing waits", save, saves, recorded)
		}
	}
	// Once drained, a save reads the live issues and the ones just gone.
	at = at.Add(time.Minute)
	cp, err := p.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	steady := issueCapture(t, "steady", cp.ID, cp.Generation, at, 1, live)
	steady.CoveredThrough, steady.CaptureInterval = at, time.Minute
	steady = normalizeEvidenceBatch(steady)
	t.Logf("issue read once drained: %s", timeIssueRead(t, p, key, scope, steady))
	if err = p.CommitEvidence(t.Context(), scope, steady); err != nil {
		t.Fatal(err)
	}
	if read, limit := p.lastIssueRead(), liveCount+joining; read.rows > limit {
		t.Fatalf("once drained a save read %d issue rows, want at most %d", read.rows, limit)
	}
	if open := openCount(t, p, key, "live"); open != liveCount {
		t.Fatalf("%d live issues open after the drain, want %d", open, liveCount)
	}
	var total time.Duration
	slowest := time.Duration(0)
	for _, read := range reads {
		total += read
		slowest = max(slowest, read)
	}
	t.Logf("issue read per save over %d saves: mean %s, slowest %s", len(reads), total/time.Duration(len(reads)), slowest)
}

// timeIssueRead reads, in a save transaction it rolls back, the issue rows a
// save of batch reads, and reports how long that took.
func timeIssueRead(t *testing.T, p *postgresProvider, key string, scope EvidenceScope, batch EvidenceBatch) time.Duration {
	t.Helper()
	ctx, cancel, tx, err := p.beginEvidenceSave(t.Context(), &batch)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	defer func() { _ = tx.Rollback() }()
	began := time.Now()
	if _, err = loadEvidenceSaveBase(ctx, tx, key, scope, batch, false); err != nil {
		t.Fatal(err)
	}
	return time.Since(began)
}

// backlogScope is a Postgres scope with a backlog larger than one catch-up
// batch, opened by capture c0, and live issues reported by c1 an hour later.
func backlogScope(t *testing.T, cluster string) (*postgresProvider, EvidenceScope, string, map[string]string, map[string]string, time.Time) {
	t.Helper()
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	scope := EvidenceScope{OrgID: "default", ClusterID: cluster, ClusterUID: "physical"}
	key, err := evidenceScopeKey(scope)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Microsecond)
	backlog := backlogKeys("gone", MaxCatchUpResolutionsPerSave+500)
	live := backlogKeys("live", 10)
	commitTo(t, p, scope, "c0", start, backlog, nil)
	at := start.Add(time.Hour)
	commitTo(t, p, scope, "c1", at, live, nil)
	return p, scope, key, backlog, live, at
}

func issueState(t *testing.T, p *postgresProvider, key, issueKey string) (closed bool, seen time.Time) {
	t.Helper()
	var closedAt *time.Time
	if err := p.db.QueryRowContext(t.Context(), `SELECT closed_at,last_seen FROM kubernetes_evidence_issues WHERE scope_key=$1 AND issue_key=$2 ORDER BY first_seen DESC LIMIT 1`, key, issueKey).Scan(&closedAt, &seen); err != nil {
		t.Fatal(err)
	}
	return closedAt != nil, seen
}

func caughtUpRecordFor(t *testing.T, p *postgresProvider, key, issueKey string) bool {
	t.Helper()
	var found bool
	if err := p.db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM kubernetes_evidence_events WHERE scope_key=$1 AND event_type=$2 AND payload->>'key'=$3)`, key, EvidenceIssueCaughtUp, issueKey).Scan(&found); err != nil {
		t.Fatal(err)
	}
	return found
}

// A backlog issue the capture reports again, whether it is first or last in
// the catch-up order, is updated and stays open; the save still catches up a
// full batch of the others and leaves the coverage unrecorded while some
// wait.
func TestPostgresBacklogIssueReportedAgainStaysOpen(t *testing.T) {
	p, scope, key, backlog, live, at := backlogScope(t, "open-issue-reported")
	first, last := firstAndLastInResolveOrder("c0", backlog)
	at = at.Add(time.Minute)
	commitTo(t, p, scope, "c2", at, withKeys(live, map[string]string{first: "low", last: "low"}), func(batch *EvidenceBatch) {
		batch.CoveredThrough, batch.CaptureInterval = at, time.Minute
	})
	for _, issueKey := range []string{first, last} {
		closed, seen := issueState(t, p, key, issueKey)
		if closed || !seen.Equal(at) {
			t.Fatalf("backlog issue %s reported again: closed %t, last seen %s; want open and seen at %s", issueKey, closed, seen, at)
		}
		if caughtUpRecordFor(t, p, key, issueKey) {
			t.Fatalf("backlog issue %s reported again has a catch-up record", issueKey)
		}
	}
	if caughtUp := eventCount(t, p, key, EvidenceIssueCaughtUp); caughtUp != MaxCatchUpResolutionsPerSave {
		t.Fatalf("%d catch-ups, want a full batch of %d", caughtUp, MaxCatchUpResolutionsPerSave)
	}
	cp, err := p.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if !cp.CoveredThrough.IsZero() {
		t.Fatalf("coverage recorded at %s while %d backlog issues wait", cp.CoveredThrough, openCount(t, p, key, "gone")-2)
	}
	// Gone again in the next capture: they were just seen, so theirs are
	// ordinary resolutions, and the rest of the backlog catches up.
	at = at.Add(time.Minute)
	commitTo(t, p, scope, "c3", at, live, func(batch *EvidenceBatch) {
		batch.CoveredThrough, batch.CaptureInterval = at, time.Minute
	})
	for _, issueKey := range []string{first, last} {
		if closed, _ := issueState(t, p, key, issueKey); !closed || caughtUpRecordFor(t, p, key, issueKey) {
			t.Fatalf("backlog issue %s gone after being reported again: closed %t, want an ordinary resolution", issueKey, closed)
		}
	}
	if open := openCount(t, p, key, "gone"); open != 0 {
		t.Fatalf("%d backlog issues still open, want none", open)
	}
}

// A live issue that recovers while a backlog drains resolves in that save,
// as an ordinary resolution, even when the save comes ten capture intervals
// after the previous one.
func TestPostgresRecoveryDuringADrainResolvesAtOnce(t *testing.T) {
	p, scope, key, _, live, at := backlogScope(t, "open-issue-recovery")
	recovering := "live-00003"
	still := map[string]string{}
	for issueKey, severity := range live {
		if issueKey != recovering {
			still[issueKey] = severity
		}
	}
	at = at.Add(10 * time.Minute)
	commitTo(t, p, scope, "c2", at, still, func(batch *EvidenceBatch) {
		batch.CoveredThrough, batch.CaptureInterval = at, time.Minute
	})
	if closed, _ := issueState(t, p, key, recovering); !closed {
		t.Fatal("the recovered issue is still open after a save that covers it")
	}
	if caughtUpRecordFor(t, p, key, recovering) {
		t.Fatal("the recovered issue resolved as a catch-up, want an ordinary resolution")
	}
	if resolved := eventCount(t, p, key, "issue_resolved"); resolved != 1 {
		t.Fatalf("%d ordinary resolutions, want the recovered issue's", resolved)
	}
	if caughtUp := eventCount(t, p, key, EvidenceIssueCaughtUp); caughtUp != MaxCatchUpResolutionsPerSave {
		t.Fatalf("%d catch-ups beside the recovery, want %d", caughtUp, MaxCatchUpResolutionsPerSave)
	}
}

// Two providers on one database that take turns saving a draining scope
// store exactly what one provider saving every capture stores.
func TestPostgresReplicasTakingTurnsStoreWhatOneStores(t *testing.T) {
	dsn := worstCaseDatabase(t)
	first := worstCaseProvider(t, dsn, PostgresOptions{})
	second := worstCaseProvider(t, dsn, PostgresOptions{})
	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Microsecond)
	backlog := backlogKeys("gone", MaxCatchUpResolutionsPerSave+300)
	live := backlogKeys("live", 10)
	run := func(cluster string, writers ...*postgresProvider) string {
		scope := EvidenceScope{OrgID: "default", ClusterID: cluster, ClusterUID: "physical"}
		captures := []map[string]string{withKeys(backlog, live), live, backlogKeys("live", 8), backlogKeys("live", 8), backlogKeys("live", 9)}
		at := start
		for i, issues := range captures {
			if i == 1 {
				at = at.Add(time.Hour)
			} else if i > 1 {
				at = at.Add(time.Minute)
			}
			covered := at
			commitTo(t, writers[i%len(writers)], scope, fmt.Sprintf("c%d", i), at, issues, func(batch *EvidenceBatch) {
				batch.CaptureInterval = time.Minute
				if i > 1 {
					batch.CoveredThrough = covered
				}
			})
		}
		key, err := evidenceScopeKey(scope)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := first.db.QueryContext(t.Context(), `SELECT issue_key,occurrence_id,last_seen,closed_at,payload_version FROM kubernetes_evidence_issues WHERE scope_key=$1 ORDER BY occurrence_id`, key)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		stored := []string{}
		for rows.Next() {
			var issueKey, id, version string
			var seen time.Time
			var closed *time.Time
			if err = rows.Scan(&issueKey, &id, &seen, &closed, &version); err != nil {
				t.Fatal(err)
			}
			closedAt := "open"
			if closed != nil {
				closedAt = closed.UTC().Format(time.RFC3339Nano)
			}
			stored = append(stored, fmt.Sprintf("%s %s %s %s %s", issueKey, id, seen.UTC().Format(time.RFC3339Nano), closedAt, version))
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		cp, err := writers[0].EvidenceCheckpoint(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(cp.CoveredThrough.UTC(), stored)
	}
	alone := run("open-issue-one-writer", first)
	turns := run("open-issue-two-writers", first, second)
	if alone != turns {
		t.Fatal("two providers taking turns stored different issues from one provider saving every capture")
	}
}
