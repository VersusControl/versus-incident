package storage

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
)

// staleOpenIssues lists, in the order a save catches them up, the open
// issues of a scope last seen before seenBefore, up to limit of them.
func staleOpenIssues(t *testing.T, p *postgresProvider, key string, seenBefore time.Time, limit int) []string {
	t.Helper()
	rows, err := p.db.QueryContext(t.Context(), `SELECT occurrence_id FROM kubernetes_evidence_issues WHERE scope_key=$1 AND closed_at IS NULL AND NOT observation_only AND last_seen<$2 ORDER BY last_seen,occurrence_id COLLATE "C" LIMIT $3`, key, seenBefore, limit)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func staleOpenCount(t *testing.T, p *postgresProvider, key string, seenBefore time.Time) int {
	t.Helper()
	var count int
	if err := p.db.QueryRowContext(t.Context(), `SELECT count(*) FROM kubernetes_evidence_issues WHERE scope_key=$1 AND closed_at IS NULL AND NOT observation_only AND last_seen<$2`, key, seenBefore).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func closedAmong(t *testing.T, p *postgresProvider, key string, ids []string) int {
	t.Helper()
	var count int
	if err := p.db.QueryRowContext(t.Context(), `SELECT count(*) FROM kubernetes_evidence_issues WHERE scope_key=$1 AND occurrence_id=ANY($2::text[]) AND closed_at IS NOT NULL`, key, ids).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// Issues keep going stale while a backlog drains: each save, fifty issues
// last seen before the whole backlog and fifty last seen ten capture
// intervals ago join the queue. Every save catches up exactly the oldest
// issues waiting, by last sighting and then occurrence id, so the backlog,
// old and new alike, closes in total/cap saves, and the coverage is recorded
// by the save that leaves none waiting and by no other.
func TestPostgresStaleJoinersDrainOldestFirstWithoutStarving(t *testing.T) {
	const backlog, liveCount, joining, joinSaves = 50000, 300, 100, 20
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	scope := EvidenceScope{OrgID: "default", ClusterID: "stale-joiners", ClusterUID: "physical"}
	key, err := evidenceScopeKey(scope)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	live := backlogKeys("live", liveCount)
	commitTo(t, p, scope, "c0", start, live, nil)
	seedOpenBacklog(t, p, key, "gone", backlog, start.Add(-2*time.Hour))

	total := backlog + joining*joinSaves
	if total%MaxCatchUpResolutionsPerSave != 0 {
		t.Fatal("the last save must find exactly one full batch waiting")
	}
	saves := total / MaxCatchUpResolutionsPerSave
	at := start
	for save := 1; save <= saves; save++ {
		at = at.Add(time.Minute)
		if save <= joinSaves {
			// Older than every waiting issue: they go to the head of the
			// queue. Ten intervals stale: they go to its tail.
			seedOpenBacklog(t, p, key, fmt.Sprintf("old%02d", save), joining/2, start.Add(-3*time.Hour))
			seedOpenBacklog(t, p, key, fmt.Sprintf("late%02d", save), joining/2, at.Add(-10*time.Minute))
		}
		// Live issues were seen a minute ago; every other open issue is a
		// catch-up.
		stale := at.Add(-4 * time.Minute)
		waiting := staleOpenCount(t, p, key, stale)
		next := staleOpenIssues(t, p, key, stale, MaxCatchUpResolutionsPerSave)
		caughtUpBefore := eventCount(t, p, key, EvidenceIssueCaughtUp)
		resolvedBefore := eventCount(t, p, key, "issue_resolved")
		covered := at
		commitTo(t, p, scope, fmt.Sprintf("c%d", save), at, live, func(batch *EvidenceBatch) {
			batch.CoveredThrough, batch.CaptureInterval = covered, time.Minute
		})
		read := p.lastIssueRead()
		if limit := liveCount + MaxCatchUpResolutionsPerSave + 1; read.rows > limit {
			t.Fatalf("save %d read %d issue rows with %d waiting, want at most %d", save, read.rows, waiting, limit)
		}
		if caughtUp := eventCount(t, p, key, EvidenceIssueCaughtUp) - caughtUpBefore; caughtUp != len(next) {
			t.Fatalf("save %d caught up %d issues with %d waiting, want %d", save, caughtUp, waiting, len(next))
		}
		if closed := closedAmong(t, p, key, next); closed != len(next) {
			t.Fatalf("save %d closed %d of the %d oldest waiting issues: it caught up others first", save, closed, len(next))
		}
		if resolved := eventCount(t, p, key, "issue_resolved") - resolvedBefore; resolved != 0 {
			t.Fatalf("save %d resolved %d issues as ordinary resolutions, want none", save, resolved)
		}
		left := staleOpenCount(t, p, key, stale)
		if left != waiting-len(next) {
			t.Fatalf("save %d left %d waiting, want %d", save, left, waiting-len(next))
		}
		if (left == 0) != (save == saves) {
			t.Fatalf("save %d of %d left %d issues waiting: the drain is not bounded by total/cap", save, saves, left)
		}
		cp, err := p.EvidenceCheckpoint(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		if recorded := !cp.CoveredThrough.IsZero(); recorded != (left == 0) {
			t.Fatalf("save %d with %d issues still waiting records coverage %t", save, left, recorded)
		}
	}
	for _, prefix := range []string{"gone", "old", "late"} {
		if open := openCount(t, p, key, prefix); open != 0 {
			t.Fatalf("%d %s issues still open after the drain", open, prefix)
		}
	}
	if open := openCount(t, p, key, "live"); open != liveCount {
		t.Fatalf("%d live issues open, want %d", open, liveCount)
	}
}

// boundedAndEveryOpenOutcomes applies batch in one save transaction, rolled
// back, twice: to the rows the bounded read returns, payloads read again
// as the save does, and to every open issue of the scope read in full (with
// the observation-only occurrences the bounded read names), as the save read
// before the reads were bounded.
func boundedAndEveryOpenOutcomes(t *testing.T, p *postgresProvider, key string, scope EvidenceScope, batch EvidenceBatch) (bounded, everyOpen saveOutcome, rowsRead, openRows int) {
	t.Helper()
	tx, err := p.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	base, err := loadEvidenceSaveBase(t.Context(), tx, key, scope, batch, false)
	if err != nil {
		t.Fatal(err)
	}
	all, err := queryEvidenceIssueRows(t.Context(), tx, true, `SELECT `+evidenceIssueColumns+evidenceOpenIssue, key)
	if err != nil {
		t.Fatal(err)
	}
	openRows = len(all)
	open := map[string]bool{}
	for _, row := range all {
		open[row.occurrenceID] = true
	}
	for _, row := range base.rows {
		if !open[row.occurrenceID] {
			if row.payload == nil {
				t.Fatalf("observation-only row %s read without its payload", row.occurrenceID)
			}
			all = append(all, row)
		}
	}
	every := evidenceSaveBase{checkpoint: base.checkpoint, storedHigh: base.storedHigh, rows: all}
	state, err := every.state()
	if err != nil {
		t.Fatal(err)
	}
	records, err := applyEvidence(&state, batch)
	if err != nil {
		t.Fatal(err)
	}
	everyOpen = outcomeOf(t, state, records, batch.ObservationHeartbeat)
	rowsRead = len(base.rows)
	state, records, err = p.applyEvidenceToBase(t.Context(), tx, key, &base, batch)
	if err != nil {
		t.Fatal(err)
	}
	bounded = outcomeOf(t, state, records, batch.ObservationHeartbeat)
	return bounded, everyOpen, rowsRead, openRows
}

// The bounded read derives, for every kind of capture, exactly the writes a
// save derives from every open issue of the scope: a recovery after a
// ten-interval gap while a backlog over the cap waits, a backlog issue
// reported again beside a held root, a capture without an interval and with
// a low change limit, historical-only captures, and the first capture of a
// scope with no previous checkpoint.
func TestPostgresBoundedReadSavesWhatEveryOpenIssueSaves(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Microsecond)
	backlog := backlogKeys("gone", MaxCatchUpResolutionsPerSave+300)
	live := backlogKeys("live", 10)
	// The first save after the gap catches up all but the last 300 of the
	// backlog in this order, and the one without an interval the next 50;
	// the issue reported again and the held one are among the rest.
	order := make([]string, 0, len(backlog))
	for issueKey := range backlog {
		order = append(order, issueKey)
	}
	sort.Slice(order, func(a, b int) bool { return evidenceDigest("c0", order[a]) < evidenceDigest("c0", order[b]) })
	reported, held := order[len(order)-1], order[len(order)-2]
	type step struct {
		name     string
		at       time.Duration
		issues   map[string]string
		edit     func(batch *EvidenceBatch, at time.Time)
		fewer    bool // the bounded read must leave open issues unread
		resolves bool // the capture must resolve something
	}
	interval := func(batch *EvidenceBatch, at time.Time) {
		batch.CoveredThrough, batch.CaptureInterval = at, time.Minute
	}
	steps := []step{
		{name: "recovery ten intervals after the previous capture", at: 10 * time.Minute, issues: without(live, "live-00003"), edit: interval, fewer: true, resolves: true},
		{name: "no capture interval and a low change limit", at: time.Minute, issues: without(live, "live-00003", "live-00004"), edit: func(batch *EvidenceBatch, at time.Time) {
			batch.CoveredThrough, batch.ChangeLimit = at, 50
		}, fewer: true, resolves: true},
		{name: "backlog issue reported again beside a held root", at: time.Minute, issues: withKeys(without(live, "live-00003", "live-00004", "live-00006"), map[string]string{reported: "low"}), edit: func(batch *EvidenceBatch, at time.Time) {
			interval(batch, at)
			batch.HoldOpen = []string{held + "-uid", "live-00005-uid"}
		}, resolves: true},
		{name: "historical only", at: time.Minute, issues: map[string]string{"live-00006": "high", "gone-00010": "low"}, edit: func(batch *EvidenceBatch, at time.Time) {
			batch.HistoricalOnly = true
			for i := range batch.Issues {
				batch.Issues[i].LastSeen = at.Add(-2 * time.Hour)
			}
		}, fewer: true},
		{name: "historical only again, extending its observations", at: time.Minute, issues: map[string]string{"live-00006": "critical", "gone-00010": "low"}, edit: func(batch *EvidenceBatch, at time.Time) {
			batch.HistoricalOnly = true
			for i := range batch.Issues {
				batch.Issues[i].LastSeen = at.Add(-2 * time.Hour)
			}
		}, fewer: true},
		{name: "drain the rest", at: time.Minute, issues: without(live, "live-00003", "live-00004", "live-00006"), edit: interval, resolves: true},
	}

	scope := EvidenceScope{OrgID: "default", ClusterID: "bounded-parity", ClusterUID: "physical"}
	key, err := evidenceScopeKey(scope)
	if err != nil {
		t.Fatal(err)
	}
	compare := func(name string, batch EvidenceBatch, fewer, resolves bool) {
		t.Helper()
		bounded, everyOpen, rowsRead, openRows := boundedAndEveryOpenOutcomes(t, p, key, scope, batch)
		for field, pair := range map[string][2]string{"records": {everyOpen.records, bounded.records}, "issue rows": {everyOpen.rows, bounded.rows}, "narrow updates": {everyOpen.seen, bounded.seen}, "versions": {everyOpen.versions, bounded.versions}, "observations": {everyOpen.observations, bounded.observations}, "checkpoint": {everyOpen.checkpoint, bounded.checkpoint}} {
			if pair[0] != pair[1] {
				t.Fatalf("%s: %s differ from a save over every open issue\nevery open: %.600s\nbounded:    %.600s", name, field, pair[0], pair[1])
			}
		}
		if fewer && rowsRead >= openRows {
			t.Fatalf("%s: the bounded read took %d rows of %d open issues, want fewer", name, rowsRead, openRows)
		}
		if resolves && !strings.Contains(bounded.records, "resolved") {
			t.Fatalf("%s: nothing resolved", name)
		}
		t.Logf("%s: %d of %d open issues read", name, rowsRead, openRows)
	}

	// The first capture of a scope has no previous checkpoint.
	cp, err := p.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	first := issueCapture(t, "c0", cp.ID, cp.Generation, start, 1, withKeys(backlog, live))
	interval(&first, start)
	first = normalizeEvidenceBatch(first)
	compare("first capture", first, false, false)
	if err = p.CommitEvidence(t.Context(), scope, first); err != nil {
		t.Fatal(err)
	}
	at := start.Add(time.Hour)
	commitTo(t, p, scope, "c1", at, live, func(batch *EvidenceBatch) { batch.CaptureInterval = time.Minute })
	for i, s := range steps {
		at = at.Add(s.at)
		cp, err := p.EvidenceCheckpoint(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		batch := issueCapture(t, fmt.Sprintf("c%d", i+2), cp.ID, cp.Generation, at, 1, s.issues)
		s.edit(&batch, at)
		batch = normalizeEvidenceBatch(batch)
		compare(s.name, batch, s.fewer, s.resolves)
		if err = p.CommitEvidence(t.Context(), scope, batch); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
	}
	if open := openCount(t, p, key, "gone"); open != 0 {
		t.Fatalf("%d backlog issues open after the drain, want none", open)
	}
	if open := openCount(t, p, key, "live"); open != len(live)-3 {
		t.Fatalf("%d live issues open, want %d", open, len(live)-3)
	}
}

// heldScope is a scope whose 2,500 oldest open issues belong to one root and
// whose next oldest are exactly one catch-up batch of ordinary issues.
func heldScope(t *testing.T) (*postgresProvider, EvidenceScope, string, map[string]string, time.Time) {
	t.Helper()
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	scope := EvidenceScope{OrgID: "default", ClusterID: "held-root", ClusterUID: "physical"}
	key, err := evidenceScopeKey(scope)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	live := backlogKeys("live", 10)
	commitTo(t, p, scope, "c0", start, live, nil)
	seedOpenBacklog(t, p, key, "held", 2500, start.Add(-3*time.Hour))
	if _, err = p.db.ExecContext(t.Context(), `UPDATE kubernetes_evidence_issues SET root_uid='held-root',payload=jsonb_set(payload,'{uid}','"held-root"') WHERE scope_key=$1 AND issue_key LIKE 'held-%'`, key); err != nil {
		t.Fatal(err)
	}
	seedOpenBacklog(t, p, key, "gone", MaxCatchUpResolutionsPerSave, start.Add(-2*time.Hour))
	return p, scope, key, live, start
}

// A held root's issues, older than every other waiting issue and more than a
// catch-up batch of them, neither take the batch's places nor close: the
// save catches up the batch of other issues behind them and, with none of
// those left, records the coverage. Released, they catch up oldest first.
func TestPostgresHeldRootNeitherFillsNorClosesInTheCatchUpBatch(t *testing.T) {
	p, scope, key, live, start := heldScope(t)
	at := start.Add(time.Minute)
	commitTo(t, p, scope, "c1", at, live, func(batch *EvidenceBatch) {
		batch.CoveredThrough, batch.CaptureInterval = at, time.Minute
		batch.HoldOpen = []string{"held-root"}
	})
	if open := openCount(t, p, key, "held"); open != 2500 {
		t.Fatalf("%d of the held root's 2500 issues open after a save that holds it", open)
	}
	if open := openCount(t, p, key, "gone"); open != 0 {
		t.Fatalf("%d other waiting issues still open: the held root took the catch-up batch", open)
	}
	if read, limit := p.lastIssueRead(), len(live)+MaxCatchUpResolutionsPerSave+1; read.rows > limit {
		t.Fatalf("the save read %d issue rows, want at most %d", read.rows, limit)
	}
	cp, err := p.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if !cp.CoveredThrough.Equal(at) {
		t.Fatalf("coverage %s after a save that left only held issues, want %s", cp.CoveredThrough, at)
	}
	// Released, the held issues catch up a batch a save.
	held := at
	for save, wantOpen := range []int{500, 0} {
		at = at.Add(time.Minute)
		commitTo(t, p, scope, fmt.Sprintf("r%d", save), at, live, func(batch *EvidenceBatch) {
			batch.CoveredThrough, batch.CaptureInterval = at, time.Minute
		})
		if open := openCount(t, p, key, "held"); open != wantOpen {
			t.Fatalf("released save %d: %d held issues open, want %d", save, open, wantOpen)
		}
		cp, err = p.EvidenceCheckpoint(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		want := held
		if wantOpen == 0 {
			want = at
		}
		if !cp.CoveredThrough.Equal(want) {
			t.Fatalf("released save %d: coverage %s, want %s", save, cp.CoveredThrough, want)
		}
	}
}

// storedScope is everything a scope stores about its issues: the rows, the
// journal and the coverage.
func storedScope(t *testing.T, p *postgresProvider, scope EvidenceScope) string {
	t.Helper()
	key, err := evidenceScopeKey(scope)
	if err != nil {
		t.Fatal(err)
	}
	read := func(query string) []string {
		t.Helper()
		rows, err := p.db.QueryContext(t.Context(), query, key)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := []string{}
		for rows.Next() {
			var line string
			if err = rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out = append(out, line)
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	issues := read(`SELECT concat_ws(' ',occurrence_id,issue_key,last_seen,closed_at,payload_version,last_observed_at,payload::text) FROM kubernetes_evidence_issues WHERE scope_key=$1 ORDER BY occurrence_id`)
	events := read(`SELECT concat_ws(' ',event_type,event_at,payload::text) FROM kubernetes_evidence_events WHERE scope_key=$1 ORDER BY 1`)
	cp, err := p.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(cp.CoveredThrough.UTC(), len(issues), issues, len(events), events)
}

// A save whose payload guess names nothing reads by id the payloads of the
// issues it touched, those alone, applies the capture again, and stores
// exactly what a save that guessed right stores.
func TestPostgresPayloadRereadTakesOnlyTouchedIssuesAndStoresWhatAGoodGuessStores(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Microsecond)
	backlog := backlogKeys("gone", MaxCatchUpResolutionsPerSave+300)
	live := backlogKeys("live", 10)
	still := without(live, "live-00003")
	prepare := func(cluster string) EvidenceScope {
		scope := EvidenceScope{OrgID: "default", ClusterID: cluster, ClusterUID: "physical"}
		commitTo(t, p, scope, "c0", start, withKeys(backlog, live), func(batch *EvidenceBatch) { batch.CaptureInterval = time.Minute })
		commitTo(t, p, scope, "c1", start.Add(time.Hour), live, func(batch *EvidenceBatch) { batch.CaptureInterval = time.Minute })
		return scope
	}
	at := start.Add(time.Hour + time.Minute)
	save := func(scope EvidenceScope) {
		commitTo(t, p, scope, "c2", at, still, func(batch *EvidenceBatch) {
			batch.CoveredThrough, batch.CaptureInterval = at, time.Minute
		})
	}
	guessed, forced := prepare("reread-guessed"), prepare("reread-forced")
	save(guessed)
	before := p.lastIssueRead()
	if before.rereads != 0 {
		t.Fatalf("%d payload re-reads with the save's own guess, want none", before.rereads)
	}
	issuePayloadRule = func([]evidenceIssueRow, EvidenceBatch, time.Time) map[string]bool { return nil }
	t.Cleanup(func() { issuePayloadRule = issuePayloadsWanted })
	save(forced)
	issuePayloadRule = issuePayloadsWanted
	read := p.lastIssueRead()
	// Touched: the nine live issues reported, the recovered one and a
	// catch-up batch. Read and left alone: the row that shows more wait.
	touched := len(still) + 1 + MaxCatchUpResolutionsPerSave
	// A save whose derived records do not fit one part runs its final
	// transaction twice (once to find that out, once after the parts); each
	// reads the touched payloads once.
	rereads, reread := read.rereads-before.rereads, read.rereadIssues-before.rereadIssues
	if rereads < 1 || rereads > 2 || reread != rereads*touched {
		t.Fatalf("%d payload re-reads of %d issues, want one per final transaction, each of the %d touched issues", rereads, reread, touched)
	}
	if read.payloads != touched || read.rows != touched+1 {
		t.Fatalf("the save read %d rows, %d with payload; want %d rows and the %d touched with payload", read.rows, read.payloads, touched+1, touched)
	}
	if got, want := storedScope(t, p, forced), storedScope(t, p, guessed); got != want {
		t.Fatalf("a save that read payloads again stored other rows than one that guessed right\nre-read: %.600s\nguessed: %.600s", got, want)
	}
}

func without(keys map[string]string, drop ...string) map[string]string {
	kept := withKeys(keys)
	for _, issueKey := range drop {
		delete(kept, issueKey)
	}
	return kept
}
