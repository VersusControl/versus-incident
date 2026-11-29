package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
)

// evidenceIssueRow is one issue row as a save reads it. A row read without
// its payload carries, from it, the last_seen it was written with
// (payloadSeen), the epoch and the break time fields a capture keeps, and the
// digest of its evidence the save wrote beside it (see issuePayloadDigest).
type evidenceIssueRow struct {
	occurrenceID, issueKey, version               string
	rootUID, namespace, kind, rule, authorization string
	broken, modelReady                            bool
	firstSeen, lastSeen                           time.Time
	lastObserved                                  sql.NullTime
	payloadSeen                                   string
	digest                                        sql.NullString
	firstSeenText, epoch, brokeAt, brokeAtSource  string
	payload                                       []byte
	// standIn, set by issuePayloadsWanted, is the payload a reported row
	// whose digest matches the capture enters the state with instead of its
	// stored one: the capture's payload with the stored break time. Its
	// evidence is the stored payload's; only measurements and times differ.
	standIn json.RawMessage
}

// evidenceIssueNarrowColumns are the columns of a row read without its
// payload, in the order scanEvidenceIssueRow expects.
const evidenceIssueNarrowColumns = `occurrence_id,issue_key,payload_version,root_uid,namespace,kind,rule,authorization_kind,broken,model_ready,first_seen,last_seen,last_observed_at,COALESCE(payload->>'last_seen',''),payload_digest,COALESCE(payload->>'first_seen',''),COALESCE(payload->>'epoch',''),COALESCE((payload->'payload'->'broke_at')::text,''),COALESCE((payload->'payload'->'broke_at_source')::text,'')`

// evidenceIssueColumns are the same columns and the payload.
const evidenceIssueColumns = evidenceIssueNarrowColumns + `,payload`

// evidenceOpenIssue limits a read to the scope's open issues.
const evidenceOpenIssue = ` FROM kubernetes_evidence_issues WHERE scope_key=$1 AND closed_at IS NULL AND NOT observation_only`

func scanEvidenceIssueRow(rows *sql.Rows, withPayload bool) (evidenceIssueRow, error) {
	var row evidenceIssueRow
	targets := []any{&row.occurrenceID, &row.issueKey, &row.version, &row.rootUID, &row.namespace, &row.kind, &row.rule, &row.authorization, &row.broken, &row.modelReady, &row.firstSeen, &row.lastSeen, &row.lastObserved, &row.payloadSeen, &row.digest, &row.firstSeenText, &row.epoch, &row.brokeAt, &row.brokeAtSource}
	if withPayload {
		targets = append(targets, &row.payload)
	}
	return row, rows.Scan(targets...)
}

// queryEvidenceIssueRows runs one issue read and returns its rows.
func queryEvidenceIssueRows(ctx context.Context, tx *sql.Tx, withPayload bool, query string, args ...any) ([]evidenceIssueRow, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	read := []evidenceIssueRow{}
	for rows.Next() {
		row, err := scanEvidenceIssueRow(rows, withPayload)
		if err != nil {
			return nil, err
		}
		read = append(read, row)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return read, nil
}

// evidenceSaveBase is what a save read before applying a capture: the
// locked checkpoint as stored, and the issue rows it read. The save builds
// its state from it, and builds it again after reading more payloads.
type evidenceSaveBase struct {
	checkpoint []byte
	storedHigh uint64
	rows       []evidenceIssueRow
	// payloads counts the rows read with their payload.
	payloads int
	// catchUps counts the catch-up candidates read: issues waiting to be
	// caught up that the capture does not report. It is -1 when the save
	// read none because its capture asks for no catching up.
	catchUps int
}

// state builds the issue state a save applies a capture to.
func (base evidenceSaveBase) state() (evidenceState, error) {
	state := evidenceState{Active: map[string]EvidenceIssue{}, Occurrences: map[string]EvidenceIssue{}, OccurrenceVersions: map[string]EvidenceIssue{}, OccurrenceHeads: map[string]string{}, storedIssues: map[string]storedIssue{}}
	if err := json.Unmarshal(base.checkpoint, &state.Checkpoint); err != nil {
		return evidenceState{}, err
	}
	state.Checkpoint.HighSequence = max(state.Checkpoint.HighSequence, base.storedHigh)
	for _, row := range base.rows {
		if err := addStoredIssue(&state, row); err != nil {
			return evidenceState{}, err
		}
	}
	return state, nil
}

// errEvidenceIssueMissing reports an issue row that a save read without its
// payload and could not read again with it.
var errEvidenceIssueMissing = errors.New("storage: an issue row read by the save is gone")

// loadPayloads reads the payloads of the given rows, by id.
func (base *evidenceSaveBase) loadPayloads(ctx context.Context, tx *sql.Tx, key string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	read, err := queryEvidenceIssueRows(ctx, tx, true, `SELECT `+evidenceIssueColumns+` FROM kubernetes_evidence_issues WHERE scope_key=$1 AND occurrence_id=ANY($2::text[])`, key, ids)
	if err != nil {
		return err
	}
	base.payloads += len(read)
	full := make(map[string]evidenceIssueRow, len(read))
	for _, row := range read {
		full[row.occurrenceID] = row
	}
	for i, row := range base.rows {
		if loaded, found := full[row.occurrenceID]; found {
			base.rows[i] = loaded
			delete(full, row.occurrenceID)
		}
	}
	for _, id := range ids {
		if _, found := full[id]; found {
			// Named by id but not among the open rows: an observation-only
			// occurrence a historical capture extends.
			base.rows = append(base.rows, full[id])
			delete(full, id)
		}
	}
	return nil
}

// readEvidenceIssues reads the issue rows a save applies a capture to. The
// rows read never grow with a backlog of issues waiting to resolve; they are
// bounded by the issues the cluster has now plus one catch-up batch:
//
//   - reported: the open issues the capture reports, by issue key;
//   - recent: the open issues last seen since three capture intervals before
//     the previous saved capture, which can resolve now as ordinary
//     resolutions;
//   - catch-up: the oldest open issues seen before that, by last_seen and
//     then occurrence_id, the order the save resolves them in, up to one
//     more resolvable issue than the save may resolve. That extra issue keeps
//     the coverage unrecorded while issues wait.
//
// An open issue outside the three reads is one the capture cannot change: it
// waits behind the catch-up batch (oldest first, so none starves), or its
// root is held open, or it was seen after the coverage. A historical capture
// also gets the observation-only occurrences it may extend, by id.
//
// Unless full is set, the rows are read without their payloads, which are
// most of each row, and a payload is read only for an issue the save is
// expected to write (see issuePayloadsWanted). The others enter the state as
// payloadless issues built from their columns; a save never writes one, and
// reads the payloads of those it touched after all (payloadlessIssuesTouched).
func readEvidenceIssues(ctx context.Context, tx *sql.Tx, key string, batch EvidenceBatch, previous EvidenceCheckpoint, full bool) (evidenceSaveBase, error) {
	base := evidenceSaveBase{catchUps: -1}
	historical := []string{}
	if batch.HistoricalOnly {
		for _, issue := range batch.Issues {
			at := issue.FirstSeen
			if at.IsZero() {
				at = issue.LastSeen
			}
			if at.IsZero() {
				at = batch.At
			}
			historical = append(historical, evidenceDigest(issue.Key, "observation", at.UTC().Format("2006-01-02")))
		}
	}
	columns := evidenceIssueNarrowColumns
	if full {
		columns = evidenceIssueColumns
	}
	read := map[string]bool{}
	add := func(rows []evidenceIssueRow) {
		for _, row := range rows {
			if !read[row.occurrenceID] {
				read[row.occurrenceID] = true
				base.rows = append(base.rows, row)
				if full {
					base.payloads++
				}
			}
		}
	}
	present := evidenceBatchIssueKeys(batch)
	if len(present) > 0 {
		keys := make([]string, 0, len(present))
		for issueKey := range present {
			keys = append(keys, issueKey)
		}
		sort.Strings(keys)
		rows, err := queryEvidenceIssueRows(ctx, tx, full, `SELECT `+columns+evidenceOpenIssue+` AND issue_key=ANY($2::text[])`, key, keys)
		if err != nil {
			return base, err
		}
		add(rows)
	}
	window := evidenceResolutionWindow(batch, previous.At)
	if window.limit > 0 {
		if !window.recentFrom.IsZero() {
			rows, err := queryEvidenceIssueRows(ctx, tx, full, `SELECT `+columns+evidenceOpenIssue+` AND last_seen>=$2`, key, window.recentFrom)
			if err != nil {
				return base, err
			}
			add(rows)
		}
		// A save that runs out of time from here on was slowed by its
		// catch-up read, among other things.
		if started, ok := ctx.Value(catchUpReadStartedKey{}).(*bool); ok {
			*started = true
		}
		base.catchUps = 0
		held := append([]string{}, batch.HoldOpen...)
		resolvable := 0
		var last *evidenceIssueRow
		for resolvable < window.limit {
			want := window.limit - resolvable
			query := `SELECT ` + columns + evidenceOpenIssue + ` AND last_seen<$2 AND NOT (root_uid=ANY($3::text[]))`
			args := []any{key, window.olderBefore, held, want}
			if last != nil {
				// The next rows after the last one read, in the same order.
				query += ` AND (last_seen,occurrence_id COLLATE "C")>($5,$6::text COLLATE "C")`
				args = append(args, last.lastSeen, last.occurrenceID)
			}
			query += ` ORDER BY last_seen,occurrence_id COLLATE "C" LIMIT $4`
			rows, err := queryEvidenceIssueRows(ctx, tx, full, query, args...)
			if err != nil {
				return base, err
			}
			add(rows)
			for _, row := range rows {
				if !present[row.issueKey] {
					resolvable++
				}
			}
			base.catchUps = resolvable
			if len(rows) < want {
				break
			}
			last = &rows[len(rows)-1]
		}
	}
	wanted := historical
	if !full {
		payloads := issuePayloadRule(base.rows, batch, previous.At)
		for _, row := range base.rows {
			if payloads[row.occurrenceID] {
				wanted = append(wanted, row.occurrenceID)
			}
		}
	}
	if err := base.loadPayloads(ctx, tx, key, wanted); err != nil {
		return base, err
	}
	sort.Slice(base.rows, func(i, j int) bool { return base.rows[i].occurrenceID < base.rows[j].occurrenceID })
	return base, nil
}

// evidenceResolutionReads bounds the reads of the issues a capture can
// resolve. limit is zero when it resolves none.
type evidenceResolutionReads struct {
	// recentFrom is the last_seen from which every open issue is read; zero
	// reads none this way.
	recentFrom time.Time
	// olderBefore bounds the oldest-first read, of at most limit
	// resolvable issues.
	olderBefore time.Time
	limit       int
}

// evidenceResolutionWindow is where a save reads the issues the capture can
// resolve, given when the previous saved capture was taken. With a capture
// interval, issues last seen from three intervals before that capture are
// ordinary resolutions and all are read; older ones are catch-up resolutions,
// read oldest first up to one more than the save may resolve. Without one,
// every resolution is ordinary and the oldest are read up to one more than
// the change limit allows. Times are rounded up to the database's
// microsecond, so a stored last_seen compares as in evidenceResolution.
func evidenceResolutionWindow(batch EvidenceBatch, previous time.Time) evidenceResolutionReads {
	if batch.HistoricalOnly || batch.CoveredThrough.IsZero() {
		return evidenceResolutionReads{}
	}
	budget := batch.ChangeLimit
	if budget <= 0 {
		budget = DefaultEvidenceChangeLimit
	}
	covered := ceilMicrosecond(batch.CoveredThrough)
	if batch.CaptureInterval <= 0 || previous.IsZero() {
		return evidenceResolutionReads{olderBefore: covered, limit: budget + 1}
	}
	recent := ceilMicrosecond(previous.Add(-3 * batch.CaptureInterval))
	older := recent
	if covered.Before(older) {
		older = covered
	}
	return evidenceResolutionReads{recentFrom: recent, olderBefore: older, limit: min(batch.catchUpLimit(), budget) + 1}
}

func ceilMicrosecond(at time.Time) time.Time {
	at = at.UTC()
	rounded := at.Truncate(time.Microsecond)
	if rounded.Before(at) {
		rounded = rounded.Add(time.Microsecond)
	}
	return rounded
}

// issuePayloadRule decides which issue rows the narrow read loads with their
// payload; tests replace it to exercise the read of payloads after applying.
var issuePayloadRule = issuePayloadsWanted

// evidenceBatchIssueKeys are the keys of the open issues a live capture
// reports; a historical capture reports none.
func evidenceBatchIssueKeys(batch EvidenceBatch) map[string]bool {
	keys := map[string]bool{}
	if batch.HistoricalOnly {
		return keys
	}
	for _, issue := range batch.Issues {
		keys[issue.Key] = true
	}
	return keys
}

// issuePayloadsWanted names the rows, by occurrence id, whose payloads a save
// is expected to need: the rows issueNeedsPayload names, except reported
// rows whose stored digest shows the capture leaves their evidence as it is
// (those get a stand-in payload, see issueStandIn), and the issues the
// capture is expected to resolve, in the order and within the caps
// applyEvidence resolves them in. Issues that wait (catch-ups over the cap,
// held roots, issues seen after the coverage) are left out. The change limit
// spent on openings is not known before applying, so the guess can name
// more than resolve, never fewer.
func issuePayloadsWanted(rows []evidenceIssueRow, batch EvidenceBatch, previous time.Time) map[string]bool {
	present := evidenceBatchIssueKeys(batch)
	held := map[string]bool{}
	for _, uid := range batch.HoldOpen {
		held[uid] = true
	}
	observed := map[string]EvidenceIssue{}
	if !batch.HistoricalOnly {
		for _, issue := range batch.Issues {
			observed[issue.Key] = issue
		}
	}
	wanted := map[string]bool{}
	resolving := []evidenceIssueRow{}
	for i, row := range rows {
		if issueNeedsPayload(row, batch, present) {
			if standIn, ok := issueStandIn(row, observed[row.issueKey], batch); ok {
				rows[i].standIn = standIn
			} else {
				wanted[row.occurrenceID] = true
			}
		}
		if !batch.CoveredThrough.IsZero() && !present[row.issueKey] && !held[row.rootUID] && row.lastSeen.Before(batch.CoveredThrough) {
			resolving = append(resolving, row)
		}
	}
	sort.Slice(resolving, func(a, b int) bool {
		if !resolving[a].lastSeen.Equal(resolving[b].lastSeen) {
			return resolving[a].lastSeen.Before(resolving[b].lastSeen)
		}
		return resolving[a].occurrenceID < resolving[b].occurrenceID
	})
	budget := batch.ChangeLimit
	if budget <= 0 {
		budget = DefaultEvidenceChangeLimit
	}
	used, caughtUp := 0, 0
	for _, row := range resolving {
		if used >= budget {
			break
		}
		if _, kind := evidenceResolution(row.lastSeen, previous, batch); kind == EvidenceIssueCaughtUp {
			if caughtUp >= batch.catchUpLimit() {
				continue
			}
			caughtUp++
		}
		used++
		wanted[row.occurrenceID] = true
	}
	return wanted
}

// issueNeedsPayload reports whether a save rewrites an open issue's row
// whatever the capture says, or must compare its payload, so its payload
// must be read: the capture reports it, its row is not a complete read model
// or has no version, or its payload trails its last_seen by a heartbeat or
// more. Resolutions are predicted over all rows by issuePayloadsWanted.
func issueNeedsPayload(row evidenceIssueRow, batch EvidenceBatch, present map[string]bool) bool {
	if row.payload != nil || !row.modelReady || row.version == "" || present[row.issueKey] {
		return true
	}
	payloadSeen, ok := parsePayloadSeen(row.payloadSeen)
	return !ok || row.lastSeen.Sub(payloadSeen) >= evidenceHeartbeat(batch.ObservationHeartbeat)
}

// issueStandIn answers the payload an unchanged reported row can enter the
// state with in place of its stored one, and whether it may. It may only when
// the stored row needs its payload for nothing but the comparison with the
// capture, and that comparison is known from the row: the capture's broken
// flag and authorization kind equal the row's, and its payload, with the
// stored break time kept as a save keeps it, has the evidence the row's
// digest names. A row without a digest, or with any difference, reads its
// payload.
func issueStandIn(row evidenceIssueRow, observed EvidenceIssue, batch EvidenceBatch) (json.RawMessage, bool) {
	if !issueDigestsUsed || !row.digest.Valid || observed.Key != row.issueKey || observed.Broken != row.broken || observed.AuthorizationKind != row.authorization {
		return nil, false
	}
	if issueNeedsPayload(row, batch, map[string]bool{}) {
		return nil, false
	}
	previous := map[string]json.RawMessage{}
	if row.brokeAt != "" {
		previous["broke_at"] = json.RawMessage(row.brokeAt)
	}
	if row.brokeAtSource != "" {
		previous["broke_at_source"] = json.RawMessage(row.brokeAtSource)
	}
	raw, err := json.Marshal(previous)
	if err != nil {
		return nil, false
	}
	payload := pinIssueBreakTime(raw, observed.Payload)
	if issuePayloadDigest(row.version, payload) != row.digest.String {
		return nil, false
	}
	return append(json.RawMessage(nil), payload...), true
}

// issueDigestsUsed lets tests compare saves that use the stored digests with
// saves that read every reported payload.
var issueDigestsUsed = true

// issuePayloadDigest names a payload's evidence: exactly what
// sameIssueEvidence compares, so measurements and times are left out, bound
// to the payload version written with it. A row whose payload was rewritten
// without its digest, by an earlier release, has a new version, so its old
// digest matches nothing and its payload is read.
func issuePayloadDigest(version string, payload json.RawMessage) string {
	return evidenceDigest(version, string(issueEvidenceIdentity(payload)))
}

func parsePayloadSeen(value string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, value)
	return at, err == nil
}

func evidenceHeartbeat(heartbeat time.Duration) time.Duration {
	if heartbeat <= 0 {
		return 5 * time.Minute
	}
	return heartbeat
}

// addStoredIssue adds one issue row to the state a save applies a capture to.
// A row without a payload enters as a payloadless issue built from its
// columns, which only stands in for the stored row and is never written; with
// a stand-in payload it enters whole, as the stored issue with the capture's
// measurements.
func addStoredIssue(state *evidenceState, row evidenceIssueRow) error {
	var issue EvidenceIssue
	var payloadSeen time.Time
	payloadless := row.payload == nil && row.standIn == nil
	if row.payload == nil {
		payloadSeen, _ = parsePayloadSeen(row.payloadSeen)
		issue = EvidenceIssue{OccurrenceID: row.occurrenceID, Key: row.issueKey, UID: row.rootUID, Namespace: row.namespace, Kind: row.kind, Rule: row.rule, AuthorizationKind: row.authorization, Broken: row.broken, FirstSeen: row.firstSeen}
		if row.standIn != nil {
			// The stored issue as written, its first sighting with the zone
			// it was written in.
			issue.Epoch, issue.Payload = row.epoch, row.standIn
			if firstSeen, ok := parsePayloadSeen(row.firstSeenText); ok {
				issue.FirstSeen = firstSeen
			}
		}
	} else {
		if err := json.Unmarshal(row.payload, &issue); err != nil {
			return err
		}
		payloadSeen = issue.LastSeen
	}
	issue.LastSeen = row.lastSeen
	state.storedIssues[issue.OccurrenceID] = storedIssue{issue: issue, payloadSeen: payloadSeen, version: row.version, lastObserved: row.lastObserved.Time, modelReady: row.modelReady, payloadless: payloadless}
	if !issue.ObservationOnly {
		state.Active[issue.Key] = issue
	}
	state.Occurrences[issue.OccurrenceID] = issue
	state.OccurrenceHeads[issue.OccurrenceID] = row.version
	if state.LastObservations == nil {
		state.LastObservations = map[string]time.Time{}
	}
	state.LastObservations[issue.OccurrenceID] = row.lastObserved.Time
	if row.version == "" {
		addOccurrenceObservation(state, issue, state.Checkpoint.OccurrenceRevision, true)
	}
	return nil
}

// payloadlessIssuesTouched names, in order, the issues read without their
// payload that applying a capture changed, or left in a state the save would
// rewrite whole. Their payloads were needed after all.
func payloadlessIssuesTouched(state evidenceState, heartbeat time.Duration) []string {
	heartbeat = evidenceHeartbeat(heartbeat)
	touched := map[string]bool{}
	payloadless := map[string]bool{}
	for id, stored := range state.storedIssues {
		if !stored.payloadless {
			continue
		}
		payloadless[id] = true
		if _, updated := state.updatedOccurrences[id]; updated {
			touched[id] = true
			continue
		}
		issue := state.Occurrences[id]
		if issue.ClosedAt != nil || !issue.LastSeen.Equal(stored.issue.LastSeen) || !storedPayloadFresh(stored, issue, state.OccurrenceHeads[id], heartbeat) {
			touched[id] = true
		}
	}
	if len(payloadless) > 0 {
		for _, observation := range state.Observations {
			if payloadless[observation.OccurrenceID] {
				touched[observation.OccurrenceID] = true
			}
		}
		for _, issue := range state.OccurrenceVersions {
			if payloadless[issue.OccurrenceID] {
				touched[issue.OccurrenceID] = true
			}
		}
	}
	ids := make([]string, 0, len(touched))
	for id := range touched {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// applyEvidenceToBase applies a capture to the state built from what the
// save read. When the capture touched issues read without their payloads,
// it reads those payloads by id and applies the capture again to a state
// built afresh; the checkpoint row stays locked, so both applications see
// one stored state. Each round loads at least one more payload, so it ends.
func (p *postgresProvider) applyEvidenceToBase(ctx context.Context, tx *sql.Tx, key string, base *evidenceSaveBase, batch EvidenceBatch) (evidenceState, []EvidenceRecord, error) {
	for {
		state, err := base.state()
		if err != nil {
			return evidenceState{}, nil, err
		}
		records, err := applyEvidence(&state, batch)
		if err != nil {
			return evidenceState{}, nil, err
		}
		touched := payloadlessIssuesTouched(state, batch.ObservationHeartbeat)
		if len(touched) == 0 {
			p.noteIssueRead(len(base.rows), base.payloads)
			return state, records, nil
		}
		p.noteIssuePayloadReread(len(touched))
		before := base.payloads
		if err = base.loadPayloads(ctx, tx, key, touched); err != nil {
			return evidenceState{}, nil, err
		}
		if base.payloads-before != len(touched) {
			return evidenceState{}, nil, errEvidenceIssueMissing
		}
	}
}

// evidenceIssueRead is how many issue rows the last save read, and how many
// of them with their payload; how many times a save read payloads again
// after applying the capture, and how many rows those reads took.
type evidenceIssueRead struct {
	rows, payloads        int
	rereads, rereadIssues int
}

// noteIssueRead records the issue rows a save read, at debug level.
func (p *postgresProvider) noteIssueRead(rows, payloads int) {
	p.writeMu.Lock()
	p.issueRead.rows, p.issueRead.payloads = rows, payloads
	p.writeMu.Unlock()
	logging.Debugf("storage: evidence save read %d issue rows, %d with their payload", rows, payloads)
}

// noteIssuePayloadReread counts a save that read payloads again after
// applying the capture: it changed issues read without theirs. It should be
// rare; the count shows how rare.
func (p *postgresProvider) noteIssuePayloadReread(issues int) {
	p.writeMu.Lock()
	p.issueRead.rereads++
	p.issueRead.rereadIssues += issues
	count := p.issueRead.rereads
	p.writeMu.Unlock()
	logging.Debugf("storage: evidence save read %d issue payloads again after applying the capture (%d times)", issues, count)
}

// lastIssueRead is what the last save read, and the payload rereads so far.
func (p *postgresProvider) lastIssueRead() evidenceIssueRead {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return p.issueRead
}
