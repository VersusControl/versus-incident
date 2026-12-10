package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// errWindowsNeedJournalCheck reports a batched window read whose candidates
// need the first-scope journal check; the windows are then read one by one.
var errWindowsNeedJournalCheck = errors.New("storage: history windows need the journal check")

// QueryEvidenceWindows reads the first pages of several change windows in one
// transaction: one read of the scopes and the journal's setup for them all,
// one statement for the candidates of every window that shares an authority,
// one for their payloads, and the same two for the gaps kept apart. Each page
// equals what QueryEvidence answers for its query. Reads that cannot be
// batched are answered one by one.
func (p *postgresProvider) QueryEvidenceWindows(parent context.Context, scope EvidenceScope, queries []EvidenceQuery) ([]EvidencePage, []error) {
	batch, alone := []int{}, []int{}
	for i, query := range queries {
		if evidenceWindowBatchable(query) {
			batch = append(batch, i)
		} else {
			alone = append(alone, i)
		}
	}
	pages, failures := make([]EvidencePage, len(queries)), make([]error, len(queries))
	if len(batch) < 2 {
		alone, batch = append(alone, batch...), nil
	}
	if len(batch) > 0 {
		selected := make([]EvidenceQuery, len(batch))
		for j, i := range batch {
			selected[j] = queries[i]
		}
		read, err := p.queryEvidenceWindows(parent, scope, selected)
		if evidenceMonthDropped(err) {
			read, err = p.queryEvidenceWindows(parent, scope, selected)
		}
		if errors.Is(err, errWindowsNeedJournalCheck) {
			alone = append(alone, batch...)
		} else {
			for j, i := range batch {
				if err != nil {
					failures[i] = err
					continue
				}
				pages[i] = read[j]
			}
		}
	}
	for _, i := range alone {
		pages[i], failures[i] = p.QueryEvidence(parent, scope, queries[i])
	}
	return pages, failures
}

func (p *postgresProvider) queryEvidenceWindows(parent context.Context, scope EvidenceScope, queries []EvidenceQuery) ([]EvidencePage, error) {
	prepared := make([]EvidenceQuery, len(queries))
	cursors := make([]evidenceCursor, len(queries))
	for i, query := range queries {
		var err error
		if prepared[i], cursors[i], err = prepareEvidenceQuery(scope, query); err != nil {
			return nil, err
		}
	}
	readScopes, err := evidenceReadScopes(scope)
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(readScopes))
	for i, readScope := range readScopes {
		if keys[i], err = evidenceScopeKey(readScope); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	tx, err := p.beginEvidenceRead(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	checkpoint := EvidenceCheckpoint{}
	generations, prunes, highs := make([]uint64, len(keys)), make([]uint64, len(keys)), make([]uint64, len(keys))
	ready := true
	rows, err := tx.QueryContext(ctx, `SELECT scope_key,checkpoint,high_sequence,read_model_ready FROM kubernetes_evidence_scopes WHERE scope_key=ANY($1::text[])`, keys)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var key string
		var raw []byte
		var high uint64
		var modelReady bool
		if err = rows.Scan(&key, &raw, &high, &modelReady); err != nil {
			rows.Close()
			return nil, err
		}
		var cp EvidenceCheckpoint
		if err = json.Unmarshal(raw, &cp); err != nil {
			rows.Close()
			return nil, err
		}
		ready = ready && modelReady
		for i, candidate := range keys {
			if candidate == key {
				generations[i], prunes[i], highs[i] = cp.Generation, cp.PruneRevision, high
			}
		}
		checkpoint = mergeEvidenceCheckpoint(checkpoint, cp)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if !ready {
		return nil, ErrEvidenceNotReady
	}
	for _, high := range highs {
		if high > uint64(1<<63-1) {
			return nil, ErrInvalidEvidence
		}
	}
	for i := range cursors {
		cursors[i].Generations, cursors[i].PruneRevisions, cursors[i].Highs = generations, prunes, highs
	}
	shape, months, _, _, err := journalReadSetup(ctx, tx, keys, prepared[0])
	if err != nil {
		return nil, err
	}
	if p.evidenceMonthsListed != nil {
		p.evidenceMonthsListed()
	}
	if _, err = tx.ExecContext(ctx, journalWalkSettings); err != nil {
		return nil, err
	}
	pages := make([]EvidencePage, len(prepared))
	for i, query := range prepared {
		pages[i] = EvidencePage{Policy: p.EvidencePolicy(), Since: query.Since, Until: query.Until, Counts: map[string]int{}, Checkpoint: checkpoint}
	}
	groups, order := map[string][]int{}, []string{}
	for i, query := range prepared {
		key := evidenceWindowGroup(query)
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], i)
	}
	// The items of every window, then their payloads.
	found := make([][]journalRow, len(prepared))
	for _, key := range order {
		members := groups[key]
		read, err := windowCandidates(ctx, tx, keys, prepared, cursors, members, shape, months, false, nil)
		if err != nil {
			return nil, err
		}
		for _, i := range members {
			found[i] = read[i]
		}
	}
	all := []journalRow{}
	for _, rows := range found {
		all = append(all, rows...)
	}
	bodies, err := journalBodies(ctx, tx, all, months, func(row journalRow) bool { return row.permitted })
	if err != nil {
		return nil, err
	}
	for i, query := range prepared {
		for _, row := range found[i] {
			record := row.record
			record.Payload = json.RawMessage(`{}`)
			if body, ok := bodies[row.sequence]; ok && row.permitted {
				record.Payload = body
			}
			pages[i].Items = append(pages[i].Items, projectEvidenceAuthority(record, query))
		}
		pages[i] = finishEvidencePage(pages[i], query, cursors[i])
	}
	// The gaps kept apart: coverage gaps and rows the reader may not see in
	// the range each page covers.
	ranges := make([][2]time.Time, len(prepared))
	for i, query := range prepared {
		lower, upper := evidencePageRange(pages[i], query, cursors[i])
		ranges[i] = [2]time.Time{lower, upper}
	}
	gapRows := make([][]journalRow, len(prepared))
	for _, key := range order {
		members := groups[key]
		read, err := windowCandidates(ctx, tx, keys, prepared, cursors, members, shape, months, true, ranges)
		if err != nil {
			return nil, err
		}
		for _, i := range members {
			gapRows[i] = read[i]
		}
	}
	all = all[:0]
	for _, rows := range gapRows {
		all = append(all, rows...)
	}
	gapBodies, err := journalBodies(ctx, tx, all, months, func(row journalRow) bool { return row.record.Type == "coverage_gap" })
	if err != nil {
		return nil, err
	}
	for i, query := range prepared {
		gaps := []EvidenceRecord{}
		for _, row := range gapRows[i] {
			record := row.record
			record.Payload = json.RawMessage(`{}`)
			if body, ok := gapBodies[row.sequence]; ok && record.Type == "coverage_gap" {
				record.Payload = body
			}
			if record.Type != "coverage_gap" {
				record = projectEvidenceAuthority(EvidenceRecord{ID: record.ID, Type: record.Type, At: record.At, ObservedAt: record.ObservedAt}, EvidenceQuery{EnforceAuthority: true})
			}
			gaps = append(gaps, record)
		}
		pages[i].Gaps = boundEvidenceGaps(gaps, query, ranges[i][0], ranges[i][1])
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return pages, nil
}

// windowCandidates reads, in one statement, the candidates of every member
// window: its first-page rows, or with gaps set the gap read of the range in
// ranges. It returns them per window, newest first.
func windowCandidates(ctx context.Context, tx *sql.Tx, keys []string, queries []EvidenceQuery, cursors []evidenceCursor, members []int, base journalShape, months []time.Time, gaps bool, ranges [][2]time.Time) (map[int][]journalRow, error) {
	statement, values, err := windowCandidatesSQL(keys, queries, cursors, members, base, months, gaps, ranges)
	if err != nil {
		return nil, err
	}
	result := map[int][]journalRow{}
	if statement == "" {
		return result, nil
	}
	rows, err := tx.QueryContext(ctx, statement, values...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var window int64
		var row journalRow
		var from, to sql.NullTime
		record := &row.record
		if err = rows.Scan(&window, &row.scope, &row.sequence, &record.ID, &record.Type, &record.At, &record.ObservedAt, &record.Namespace, &record.Name, &record.Kind, &record.UID, &record.RootUID, &record.PodUID, &record.Rule, &record.Epoch,
			&record.Broken, &from, &to, &record.Priority, &record.AuthorizationKind, &row.recheck, &row.permitted); err != nil {
			return nil, err
		}
		if row.recheck {
			return nil, errWindowsNeedJournalCheck
		}
		record.GapFrom, record.GapTo = from.Time, to.Time
		result[int(window)] = append(result[int(window)], row)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// windowCandidatesSQL builds the statement windowCandidates runs and its
// arguments. A window whose range holds no stored month adds no branch and
// binds nothing, so every placeholder the statement names is one argument it
// is given, numbered in the order they are emitted. An empty statement means
// no window has a month to read.
func windowCandidatesSQL(keys []string, queries []EvidenceQuery, cursors []evidenceCursor, members []int, base journalShape, months []time.Time, gaps bool, ranges [][2]time.Time) (string, []any, error) {
	args := historySQLArgs{}
	branches := []string{}
	for _, i := range members {
		query := queries[i]
		// Arguments bound for this window before it turns out to have no
		// month are dropped with its branch.
		mark := len(args)
		limit := query.Limit + 1
		var condition string
		var err error
		if gaps {
			query.Since, query.Until, query.GapsApart, query.WithGaps = ranges[i][0], ranges[i][1], false, true
			limit = evidencePageGapLimit + 1
			condition = "FALSE"
			if queries[i].EnforceAuthority {
				values := []any(args)
				var expression string
				expression, err = evidenceAuthoritySQL(queries[i], &values, "e.authorization_kind", "e.namespace")
				args = historySQLArgs(values)
				condition = "NOT COALESCE(" + expression + ",FALSE)"
			}
		} else {
			condition, err = historyListableSQL(query, &args)
		}
		if err != nil {
			return "", nil, err
		}
		shape := base
		if len(months) > 0 {
			low, top := query.Since, monthStart(query.Until).AddDate(0, 1, 0)
			if gaps {
				if !base.gapReach.IsZero() && base.gapReach.Before(low) {
					low = base.gapReach
				}
				top = months[len(months)-1].AddDate(0, 1, 0)
			}
			shape.windowFrom, shape.windowTo = monthStart(low), top
			shape.leaves = journalLeaves(months, shape.windowFrom, shape.windowTo)
			if len(shape.leaves) == 0 {
				args = args[:mark]
				continue
			}
		}
		candidates := journalCandidates(keys, query, cursors[i], limit, true, condition, shape, &args)
		branches = append(branches, "(SELECT "+args.add(int64(i))+"::bigint AS w,v.* FROM("+candidates+") v)")
	}
	if len(branches) == 0 {
		return "", nil, nil
	}
	values := []any(args)
	authority, err := evidenceAuthoritySQL(queries[members[0]], &values, "m.authorization_kind", "m.namespace")
	if err != nil {
		return "", nil, err
	}
	return `WITH candidates AS MATERIALIZED(` + strings.Join(branches, " UNION ALL ") + `)
 SELECT m.w,m.scope_key,m.sequence,m.event_id,m.event_type,m.event_at,m.observed_at,m.namespace,m.resource_name,m.kind,m.resource_uid,m.root_uid,m.pod_uid,m.rule,m.epoch,
 m.is_break,m.gap_from,m.gap_to,m.priority,m.authorization_kind,m.recheck,(m.event_type='coverage_gap' OR COALESCE(` + authority + `,FALSE))
 FROM candidates m ORDER BY m.w,m.event_at DESC,m.event_id DESC`, values, nil
}
