package storage

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/utils"
	"github.com/jackc/pgx/v5/pgconn"
)

// incidentWrite runs one incident write under IncidentCallTimeout, the wait for
// its write slot included.
func (p *postgresProvider) incidentWrite(ctx context.Context, write func(ctx context.Context) error) error {
	return p.writeWithSlots(ctx, write, p.incidentWrites)
}

// intakeWrite is incidentWrite for new alerts. They leave some of the slots to
// the results of the alerts that are in work.
func (p *postgresProvider) intakeWrite(ctx context.Context, write func(ctx context.Context) error) error {
	began := false
	err := p.writeWithSlots(ctx, func(ctx context.Context) error { began = true; return write(ctx) }, p.intakeWrites, p.incidentWrites)
	if err != nil && !began {
		return errors.Join(ErrTooManyWrites, err)
	}
	return err
}

func (p *postgresProvider) writeWithSlots(ctx context.Context, write func(ctx context.Context) error, slots ...chan struct{}) error {
	ctx, cancel := context.WithTimeout(ctx, IncidentCallTimeout)
	defer cancel()
	for _, slot := range slots {
		release, err := holdSlot(ctx, slot)
		if err != nil {
			return fmt.Errorf("storage: wait for an incident write: %w", err)
		}
		defer release()
	}
	return write(ctx)
}

// urgent runs a short call that must not wait behind new alerts: who works on
// what, whether to page, what is withdrawn, and that somebody acknowledged. It has connections of
// its own.
func (p *postgresProvider) urgent(ctx context.Context, call func(ctx context.Context, db *sql.DB) error) error {
	ctx, cancel := context.WithTimeout(ctx, IncidentCallTimeout)
	defer cancel()
	if p.deliveryDB != nil {
		return call(ctx, p.deliveryDB)
	}
	return call(ctx, p.db)
}

// RefusesRecord reports whether err says that the database works and doesn't
// take this record, so trying it again is no use.
func RefusesRecord(err error) bool {
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || len(refused.Code) < 2 {
		return false
	}
	switch refused.Code[:2] {
	case "22", "23", "54": // bad data, a broken constraint, a program limit
		return true
	}
	return false
}

// recordDeliverySQL writes a delivery result onto an incident, the part about
// the channels only on a condition. $10 is when it was resolved.
func recordDeliverySQL(channels string) string {
	return strings.ReplaceAll(`
	UPDATE vs_incidents SET
		channels_enabled  = CASE WHEN $2 THEN $3 ELSE channels_enabled END,
		channels_notified = CASE WHEN $2 THEN $4 ELSE channels_notified END,
		notify_status     = CASE WHEN $2 THEN $5 ELSE notify_status END,
		notify_error      = CASE WHEN $2 THEN $6 ELSE notify_error END,
		notify_notes      = CASE WHEN $2 THEN $11::jsonb ELSE notify_notes END,
		oncall_triggered  = CASE WHEN $7 THEN $8 ELSE oncall_triggered END,
		oncall_error      = CASE WHEN $7 THEN $9 ELSE oncall_error END,
		resolved_at       = CASE WHEN $10::timestamptz IS NOT NULL AND resolved IS NOT TRUE THEN $10::timestamptz ELSE resolved_at END,
		resolved          = COALESCE(resolved, FALSE) OR $10::timestamptz IS NOT NULL
	WHERE id = $1`, "$2", channels)
}

func recordDeliveryArgs(id string, delivery IncidentDelivery) []any {
	channels, onCall := delivery.Channels, delivery.OnCall
	setChannels, setOnCall := channels != nil, onCall != nil
	if !setChannels {
		channels = &ChannelDelivery{}
	}
	if !setOnCall {
		onCall = &OnCallDelivery{}
	}
	return []any{id, setChannels, textArrayParam(channels.Enabled), textArrayParam(channels.Notified), channels.Status, storable(channels.Error),
		setOnCall, onCall.Triggered, storable(onCall.Error), utcPtr(delivery.ResolvedAt), notesParam(channels.Notes)}
}

// notesParam is nil without notes.
func notesParam(notes map[string]string) any {
	if len(notes) == 0 {
		return nil
	}
	encoded, err := storableJSON(notes)
	if err != nil {
		return nil
	}
	return encoded
}

func (p *postgresProvider) RecordIncidentDelivery(id string, delivery IncidentDelivery) error {
	return p.updateOneIncident("record incident delivery", recordDeliverySQL("$2"), recordDeliveryArgs(id, delivery)...)
}

func (p *postgresProvider) AssignIncident(id, teamID string, memberIDs []string) error {
	return p.updateOneIncident("assign incident", `UPDATE vs_incidents SET assigned_team_id = $2, assigned_member_ids = $3 WHERE id = $1`,
		id, storable(teamID), textArrayParam(memberIDs))
}

func (p *postgresProvider) updateOneIncident(what, query string, args ...any) error {
	return p.incidentWrite(context.Background(), func(ctx context.Context) error {
		return changeOneIncident(ctx, p.db, what, query, args...)
	})
}

func changeOneIncident(ctx context.Context, db *sql.DB, what, query string, args ...any) error {
	res, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("storage: %s: %w", what, err)
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("storage: %s: %w", what, err)
	}
	if changed == 0 {
		return ErrNotFound
	}
	return nil
}

// newDelivery is one row for the insert in AddIncidents.
type newDelivery struct {
	ID       string        `json:"id"`
	Incident string        `json:"incident_id"`
	OrgID    string        `json:"org_id"`
	Share    string        `json:"share"`
	Step     DeliveryStep  `json:"step"`
	Page     *float64      `json:"page"`
	State    DeliveryState `json:"state"`
	Queued   bool          `json:"queued"`
	Crashes  int           `json:"crashes"`
	Version  int64         `json:"version"`
}

// AddIncidents stores everything in one transaction, so a batch waits for the
// disk once.
func (p *postgresProvider) AddIncidents(ctx context.Context, recs []*IncidentRecord, pending []*PendingDelivery, hold DeliveryHold) error {
	rows := make([]newDelivery, len(pending))
	for i, d := range pending {
		rows[i] = newDelivery{ID: d.ID, Incident: d.IncidentID, OrgID: NormalizeOrgID(d.OrgID), Share: storable(d.State.Share), Step: d.Step, State: d.State, Queued: d.Queued, Crashes: d.Crashes, Version: d.Version}
		if d.PageIn != nil {
			seconds := d.PageIn.Seconds()
			rows[i].Page = &seconds
		}
	}
	deliveries, err := storableJSON(rows)
	if err != nil {
		return fmt.Errorf("storage: encode deliveries: %w", err)
	}
	write := p.incidentWrite
	if len(recs) > 0 && !hold.Again {
		write = p.intakeWrite
	}
	return write(ctx, func(ctx context.Context) error {
		tx, err := p.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("storage: add incidents: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		for _, rec := range recs {
			added, err := writeIncident(ctx, tx, rec, keepIncident)
			if err != nil {
				return err
			}
			if added == 0 {
				return ErrIncidentExists
			}
		}
		if len(rows) > 0 {
			res, err := tx.ExecContext(ctx, `
				INSERT INTO vs_incident_deliveries (id, incident_id, org_id, share, step, stored_by, owner, expires_at, free_at, page_at, queued, crashes, version, state)
				SELECT d.id, d.incident_id, d.org_id, d.share, d.step, $2,
					CASE WHEN d.step = 'waiting' OR $3::float8 = 0 THEN '' ELSE $2 END,
					t.expires_at, t.expires_at,
					now() + make_interval(secs => d.page),
					d.queued, d.crashes, d.version, d.state
				FROM jsonb_to_recordset($1::jsonb) AS d(id TEXT, incident_id TEXT, org_id TEXT, share TEXT, step TEXT, page DOUBLE PRECISION, queued BOOLEAN, crashes INTEGER, version BIGINT, state JSONB)
				CROSS JOIN LATERAL (SELECT now() + make_interval(secs => CASE WHEN d.step = 'waiting' THEN COALESCE(d.page, 0) ELSE $3::float8 END) AS expires_at) t
				ON CONFLICT DO NOTHING`, deliveries, hold.Owner, hold.For.Seconds())
			if err != nil {
				return fmt.Errorf("storage: add deliveries: %w", err)
			}
			if added, err := res.RowsAffected(); err != nil {
				return fmt.Errorf("storage: add deliveries: %w", err)
			} else if added < int64(len(rows)) {
				return ErrDeliveryExists
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("storage: add incidents: %w", err)
		}
		return nil
	})
}

// watchSQL notes that a process looks for deliveries now, and returns what was
// due before no process could take it: see deliveryWatch. It writes once a
// minute, because every process asks every few seconds, also with nothing to do.
const watchSQL = `
	WITH known AS (
		SELECT late_before FROM vs_incident_delivery_watch
		WHERE seen_at >= now() - LEAST(interval '1 minute', make_interval(secs => $1)) AND COALESCE(late_before <= now(), TRUE)
	), written AS (
		INSERT INTO vs_incident_delivery_watch AS w (only_row, seen_at) SELECT TRUE, now() WHERE NOT EXISTS (SELECT 1 FROM known)
		ON CONFLICT (only_row) DO UPDATE SET seen_at = now(),
			late_before = CASE
				WHEN w.seen_at < now() - make_interval(secs => $1) THEN now() - make_interval(secs => $1)
				WHEN w.late_before <= now() THEN w.late_before
			END
		RETURNING late_before
	)
	SELECT late_before FROM known UNION ALL SELECT late_before FROM written`

// watchedSQL notes the same for a call that does not judge the time before the
// process started. Once a minute is enough.
const watchedSQL = `
	UPDATE vs_incident_delivery_watch SET seen_at = now()
	WHERE seen_at >= now() - make_interval(secs => $1) AND seen_at < now() - interval '1 minute'`

const (
	// maxSourcesPerClaim bounds the sources one claim looks at. With more the
	// next claim goes on with the others.
	maxSourcesPerClaim = 200
	// maxHandedOver bounds the handed over deliveries a claim chooses from.
	maxHandedOver = 5000
)

// sourcesSQL lists the next sources from $1 on that have a delivery which
// matches the condition. It jumps from one source to the next in the index, so
// it takes no longer when a source has many.
func sourcesSQL(condition string) string {
	return `
	WITH RECURSIVE sources AS (
		(SELECT share FROM vs_incident_deliveries WHERE ` + condition + ` AND share >= $1 ORDER BY share LIMIT 1)
		UNION ALL
		SELECT (SELECT d.share FROM vs_incident_deliveries d WHERE ` + condition + ` AND d.share > s.share ORDER BY d.share LIMIT 1)
		FROM sources s WHERE s.share IS NOT NULL
	)
	SELECT share FROM sources WHERE share IS NOT NULL LIMIT $2`
}

var (
	pageSourcesSQL = sourcesSQL("page_at IS NOT NULL")
	sendSourcesSQL = sourcesSQL("step = 'sending'")
)

// amongSQL is the condition that column is one of the IDs of list, a part of the
// statement before it. It finds each of them in the index. As a join, the
// database may go through all rows for each ID instead: it does that while it
// believes the table to be as empty as it was before a flood.
func amongSQL(column, list string) string {
	return column + ` = ANY(ARRAY(SELECT id FROM ` + list + `))`
}

// claimSQL takes over the deliveries that due chooses, at most $4 pages and $5
// others in the order of their turns, so one source with many keeps no other
// waiting. $6 is watchSQL's answer.
func claimSQL(due string) string {
	return `
	WITH due AS (` + due + `
	), pages AS (
		SELECT id FROM due WHERE page ORDER BY turn, since LIMIT $4
	), picked AS (
		SELECT id FROM pages
		UNION ALL
		(SELECT id FROM due WHERE NOT page AND id NOT IN (SELECT id FROM pages) ORDER BY turn, since LIMIT $5)
	), locked AS (
		SELECT id, expires_at, owner FROM vs_incident_deliveries
		WHERE ` + amongSQL("id", "picked") + ` AND expires_at <= now() FOR UPDATE SKIP LOCKED
	)
	UPDATE vs_incident_deliveries d SET owner = $2, expires_at = now() + make_interval(secs => $3), free_at = now() + make_interval(secs => $3),
		step = CASE WHEN step = 'waiting' THEN 'paging' ELSE step END, ` + hadBy("$2") + `
	FROM locked WHERE d.id = locked.id AND ` + amongSQL("d.id", "locked") + `
	RETURNING d.id, d.incident_id, d.org_id, d.step, d.queued, d.crashes, d.version, locked.owner <> '' AND d.step = 'sending', d.state,
		EXTRACT(EPOCH FROM d.page_at - now())::float8, COALESCE(locked.expires_at < $6::timestamptz, FALSE), d.stored_by <> ''`
}

// hadBy sets who stored a delivery when owner gets it; see DeliveryHold.Refused.
func hadBy(owner string) string {
	return `stored_by = CASE WHEN stored_by = ` + owner + ` THEN stored_by ELSE '' END`
}

var (
	// For each source it reads only as many rows as can be taken, from the
	// start of its range in the index. A send whose page is due can be in both
	// halves.
	claimDueSQL = claimSQL(`
		SELECT d.id, TRUE AS page, d.page_at AS since, d.turn
		FROM unnest($7::text[]) s(share) CROSS JOIN LATERAL (
			SELECT id, page_at, row_number() OVER (ORDER BY page_at) AS turn FROM (
				SELECT id, page_at FROM vs_incident_deliveries
				WHERE share = s.share AND page_at <= now() AND expires_at <= now() AND ($1 = '' OR org_id = $1)
				ORDER BY page_at LIMIT $4
			) first
		) d
		UNION ALL
		SELECT d.id, FALSE, d.free_at, d.turn
		FROM unnest($8::text[]) s(share) CROSS JOIN LATERAL (
			SELECT id, free_at, row_number() OVER (ORDER BY free_at) AS turn FROM (
				SELECT id, free_at FROM vs_incident_deliveries
				WHERE share = s.share AND step = 'sending' AND free_at <= now() AND expires_at <= now() AND ($1 = '' OR org_id = $1)
				ORDER BY free_at LIMIT $4::int + $5::int
			) first
		) d
		WHERE s.share <> ALL(COALESCE($9::text[], '{}'))`)
	// $7 is how old is too old for it, and $8 are the sources to leave out.
	claimHandedOverSQL = claimSQL(`
		SELECT id, page, since, row_number() OVER (PARTITION BY page, share ORDER BY since) AS turn FROM (
			SELECT id, share, COALESCE(page_at <= now(), FALSE) AS page, free_at AS since FROM vs_incident_deliveries
			WHERE owner = '' AND step <> 'waiting' AND free_at <= now() AND free_at >= now() - make_interval(secs => $7)
				AND ($1 = '' OR org_id = $1) AND (page_at <= now() IS TRUE OR share <> ALL(COALESCE($8::text[], '{}')))
			ORDER BY free_at LIMIT ` + strconv.Itoa(maxHandedOver) + `
		) first`)
)

// lockedSQL locks the deliveries of a condition in one order for all, so two
// calls for the same ones don't wait for each other.
func lockedSQL(condition string) string {
	return `(SELECT id FROM vs_incident_deliveries WHERE ` + condition + ` ORDER BY id FOR UPDATE)`
}

// tellSQL notes facts, which come by delivery; see DeliveryHold. A delivery that
// waits for its page, or has its page due, goes on as one whose channels are done,
// so whoever claims it writes its last result.
//
// Each row looks up its fact. A join would compare every row with every fact, and
// an OR for the last condition would go through all pages and sends.
var tellSQL = `
	WITH locked AS ` + lockedSQL(`id = ANY(ARRAY(SELECT jsonb_object_keys($1::jsonb)))`) + `
	UPDATE vs_incident_deliveries d SET
		step = 'sending',
		page_at = CASE WHEN ` + toldPaged + ` THEN NULL ELSE page_at END,
		expires_at = CASE WHEN step = 'waiting' THEN now() ELSE expires_at END,
		free_at = CASE WHEN step = 'waiting' THEN now() ELSE free_at END,
		state = d.state || jsonb_build_object(
			'told_paged', (` + toldPaged + ` AND page_at IS NOT NULL) OR COALESCE((d.state->>'told_paged')::boolean, FALSE),
			'told_sent', COALESCE(d.state->'told_sent', '[]') || ` + toldSent + ` || CASE WHEN step = 'sending' THEN '[]' ELSE ` + sentSQL + ` END)
	WHERE ` + amongSQL("d.id", "locked") + ` AND jsonb_typeof(d.state) = 'object'
		AND CASE WHEN ` + toldPaged + ` AND page_at IS NOT NULL THEN TRUE
			ELSE step = 'sending' AND NOT COALESCE(d.state->'told_sent', '[]') || ` + sentSQL + ` @> ` + toldSent + ` END`

const (
	toldPaged = `($1::jsonb->d.id->>'paged')::boolean`
	toldSent  = `($1::jsonb->d.id->'sent')`
)

// sentSQL are the channels that have the alert, by a written result.
const sentSQL = `(SELECT COALESCE(jsonb_agg(c->'name'), '[]') FROM jsonb_array_elements(COALESCE(d.state->'channels', '[]')) c
	WHERE (c->>'done')::boolean AND COALESCE(c->>'error', '') = '')`

// factsByID are the facts as tellSQL takes them. Several of one delivery are one.
func factsByID(facts []DeliveryFact) map[string]DeliveryFact {
	byID := make(map[string]DeliveryFact, len(facts))
	for _, fact := range facts {
		before := byID[fact.ID]
		sent := append([]string{}, before.Sent...)
		byID[fact.ID] = DeliveryFact{ID: fact.ID, Sent: append(sent, fact.Sent...), Paged: before.Paged || fact.Paged}
	}
	return byID
}

func tell(ctx context.Context, db *sql.DB, facts []DeliveryFact) error {
	if len(facts) == 0 {
		return nil
	}
	told, err := storableJSON(factsByID(facts))
	if err != nil {
		return fmt.Errorf("storage: encode what was sent: %w", err)
	}
	if _, err := db.ExecContext(ctx, tellSQL, told); err != nil {
		return fmt.Errorf("storage: note what was sent: %w", err)
	}
	return nil
}

// refusedResult finds out why a result was refused, and notes what it says was
// done.
func refusedResult(ctx context.Context, db *sql.DB, owner string, fact DeliveryFact) error {
	var mine bool
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT owner IN ($2, ''), state FROM vs_incident_deliveries WHERE id = $1`, fact.ID, owner).Scan(&mine, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDeliveryMissing
	}
	if err != nil {
		return fmt.Errorf("storage: record delivery: %w", err)
	}
	if err := tell(ctx, db, []DeliveryFact{fact}); err != nil {
		return err
	}
	var state DeliveryState
	if mine && json.Unmarshal(raw, &state) == nil {
		if news := state.notIn(fact); !news.isEmpty() {
			return DeliveryDoneElsewhere{news}
		}
	}
	return ErrDeliveryTaken
}

// ClaimDeliveries commits last, so nothing that comes after can lose what was
// claimed. What it reads does not grow with the deliveries that wait.
func (p *postgresProvider) ClaimDeliveries(ctx context.Context, claim DeliveryClaim) (claimed []*PendingDelivery, _ error) {
	pages, sends := max(claim.Pages, 0), max(claim.Sends, 0)
	err := p.urgent(ctx, func(ctx context.Context, db *sql.DB) error {
		var lateBefore *time.Time
		tooOld := (claim.Hold.Running + claim.GiveUpAfter).Seconds()
		args := []any{claim.OrgID, claim.Hold.Owner, claim.Hold.For.Seconds(), pages, sends, nil, tooOld, textArrayParam(claim.NoSendsOf)}
		query := claimHandedOverSQL
		if claim.HandedOver {
			if err := watched(ctx, db, claim.Hold); err != nil {
				return err
			}
		} else {
			if err := db.QueryRowContext(ctx, watchSQL, tooOld).Scan(&lateBefore); err != nil {
				return fmt.Errorf("storage: look for deliveries: %w", err)
			}
			withPage, err := p.pageSources.next(ctx, db, pageSourcesSQL)
			if err != nil {
				return err
			}
			withSend, err := p.sendSources.next(ctx, db, sendSourcesSQL)
			if err != nil {
				return err
			}
			query, args = claimDueSQL, append(args[:5], lateBefore, withPage, withSend, textArrayParam(claim.NoSendsOf))
		}
		var err error
		claimed, err = readClaimed(ctx, db, query, args)
		return err
	})
	return claimed, err
}

func readClaimed(ctx context.Context, db *sql.DB, query string, args []any) (claimed []*PendingDelivery, _ error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: claim deliveries: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		d, state, page := &PendingDelivery{}, []byte(nil), (*float64)(nil)
		if err := rows.Scan(&d.ID, &d.IncidentID, &d.OrgID, &d.Step, &d.Queued, &d.Crashes, &d.Version, &d.Abandoned, &state, &page, &d.Late, &d.Own); err != nil {
			return nil, fmt.Errorf("storage: claim deliveries: %w", err)
		}
		if err := json.Unmarshal(state, &d.State); err != nil {
			d.State, d.Unreadable = DeliveryState{}, true
		}
		d.State = d.State.withTold()
		if page != nil {
			in := time.Duration(*page * float64(time.Second))
			d.PageIn = &in
		}
		claimed = append(claimed, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: claim deliveries: %w", err)
	}
	return claimed, nil
}

// watched notes that a process looks after deliveries.
func watched(ctx context.Context, db *sql.DB, hold DeliveryHold) error {
	if _, err := db.ExecContext(ctx, watchedSQL, hold.Running.Seconds()); err != nil {
		return fmt.Errorf("storage: note that deliveries are looked after: %w", err)
	}
	return nil
}

// sourceTurns goes through the sources of a table, some with each call.
type sourceTurns struct {
	mu   sync.Mutex
	from string
}

func (t *sourceTurns) next(ctx context.Context, db *sql.DB, query string) ([]string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	sources, err := listSources(ctx, db, query, t.from, maxSourcesPerClaim+1)
	if err != nil {
		return nil, err
	}
	if len(sources) > maxSourcesPerClaim {
		t.from = sources[maxSourcesPerClaim]
		return sources[:maxSourcesPerClaim], nil
	}
	if t.from == "" {
		return sources, nil
	}
	// The end is reached, so it goes on at the start.
	rest, err := listSources(ctx, db, query, "", maxSourcesPerClaim-len(sources)+1)
	if err != nil {
		return nil, err
	}
	next := ""
	for i, source := range rest {
		if source >= t.from {
			break
		}
		if len(sources) == maxSourcesPerClaim {
			next = rest[i]
			break
		}
		sources = append(sources, source)
	}
	t.from = next
	return sources, nil
}

func listSources(ctx context.Context, db *sql.DB, query, from string, limit int) (sources []string, _ error) {
	rows, err := db.QueryContext(ctx, query, from, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list the sources of deliveries: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var source string
		if err := rows.Scan(&source); err != nil {
			return nil, fmt.Errorf("storage: list the sources of deliveries: %w", err)
		}
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list the sources of deliveries: %w", err)
	}
	return sources, nil
}

func (p *postgresProvider) CountDeliveries(ctx context.Context, owner string, limit int) (map[string]int, error) {
	counts := map[string]int{}
	err := p.urgent(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `
			SELECT share, count(*) FROM (SELECT share FROM vs_incident_deliveries WHERE queued AND owner <> $2 LIMIT $1) first GROUP BY share`, limit, owner)
		if err != nil {
			return fmt.Errorf("storage: count deliveries: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var share string
			var count int
			if err := rows.Scan(&share, &count); err != nil {
				return fmt.Errorf("storage: count deliveries: %w", err)
			}
			counts[share] = count
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("storage: count deliveries: %w", err)
		}
		return nil
	})
	return counts, err
}

// holdSQL renews or hands over deliveries, and returns who has them; see
// DeliveryHold.
var holdSQL = `
	WITH held AS ` + lockedSQL(`id = ANY($1) AND CASE WHEN step = 'waiting' THEN id = ANY($4) ELSE owner = $2 END AND (NOT $5 OR stored_by = $2)`) + `, mine AS (
		UPDATE vs_incident_deliveries SET expires_at = now() + make_interval(secs => $3), owner = CASE WHEN $3::float8 = 0 THEN '' ELSE $2 END,
			free_at = CASE WHEN step = 'waiting' THEN now() + make_interval(secs => $3) ELSE LEAST(free_at, now() + make_interval(secs => $3)) END,
			step = CASE WHEN step = 'waiting' THEN 'paging' ELSE step END,
			page_at = CASE WHEN id = ANY($4) AND page_at > now() THEN now() ELSE page_at END,
			` + hadBy("$2") + `
		WHERE ` + amongSQL("id", "held") + ` AND CASE WHEN step = 'waiting' THEN id = ANY($4) ELSE owner = $2 END RETURNING id
	)
	SELECT id, step = 'waiting' AND (NOT $5 OR stored_by = $2), id IN (SELECT id FROM mine) FROM vs_incident_deliveries WHERE id = ANY($1)`

func (p *postgresProvider) HoldDeliveries(ctx context.Context, hold DeliveryHold, ids, paged []string) (map[string]DeliveryHolder, error) {
	holders := make(map[string]DeliveryHolder, len(ids))
	err := p.urgent(ctx, func(ctx context.Context, db *sql.DB) error {
		if err := cmp.Or(watched(ctx, db, hold), tell(ctx, db, hold.Facts)); err != nil {
			return err
		}
		rows, err := db.QueryContext(ctx, holdSQL,
			textArrayParam(ids), hold.Owner, hold.For.Seconds(), textArrayParam(paged), hold.Refused)
		if err != nil {
			return fmt.Errorf("storage: hold deliveries: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var waits, mine bool
			if err := rows.Scan(&id, &waits, &mine); err != nil {
				return fmt.Errorf("storage: hold deliveries: %w", err)
			}
			switch {
			case mine:
				holders[id] = HeldByOwner
			case waits:
				holders[id] = HeldUntilPage
			default:
				holders[id] = HeldByAnother
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("storage: hold deliveries: %w", err)
		}
		return nil
	})
	return holders, err
}

func (p *postgresProvider) TakePage(ctx context.Context, hold DeliveryHold, ref DeliveryRef) (check DeliveryCheck, _ error) {
	ctx, cancel := context.WithTimeout(ctx, IncidentCallTimeout)
	defer cancel()
	release, err := holdSlot(ctx, p.pageChecks)
	if err != nil {
		return check, fmt.Errorf("storage: wait to take a page: %w", err)
	}
	defer release()
	err = p.urgent(ctx, func(ctx context.Context, db *sql.DB) error {
		// The incident is read once the delivery is taken. One statement would
		// read it as it was before a wait for that, and miss that somebody
		// acknowledged it meanwhile.
		var mine, exists bool
		if err := db.QueryRowContext(ctx, `
			WITH mine AS (
				UPDATE vs_incident_deliveries SET owner = $2, expires_at = now() + make_interval(secs => $3),
					free_at = CASE WHEN owner = $2 THEN LEAST(free_at, now() + make_interval(secs => $3)) ELSE now() + make_interval(secs => $3) END,
					step = CASE WHEN step = 'waiting' THEN 'paging' ELSE step END,
					page_at = CASE WHEN page_at > now() THEN now() ELSE page_at END, `+hadBy("$2")+`
				WHERE id = $1 AND owner IN ($2, '') RETURNING id
			)
			SELECT EXISTS (SELECT 1 FROM mine)`, ref.ID, hold.Owner, hold.For.Seconds()).Scan(&mine); err != nil {
			return fmt.Errorf("storage: take a page: %w", err)
		}
		if err := db.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM vs_incident_deliveries WHERE id = $1),
				EXISTS (SELECT 1 FROM vs_incident_deliveries WHERE id = $1 AND state @> '{"told_paged": true}'),
				i.acked_at IS NOT NULL, COALESCE(i.resolved, FALSE), COALESCE(i.notify_status, ''), i.detection_last_seen
			FROM (SELECT) one LEFT JOIN vs_incidents i ON i.id = $2`,
			ref.ID, ref.IncidentID).Scan(&exists, &check.Paged, &check.Acked, &check.Resolved, &check.Status, &check.LastSeen); err != nil {
			return fmt.Errorf("storage: take a page: %w", err)
		}
		switch {
		case mine:
			check.Holder = HeldByOwner
		case exists:
			check.Holder = HeldByAnother
		}
		return nil
	})
	return check, err
}

// RecordDelivery does everything in one statement, so a kill leaves either the
// result with what is left, or neither.
func (p *postgresProvider) RecordDelivery(ctx context.Context, ref DeliveryRef, result IncidentDelivery, left *PendingDelivery, hold DeliveryHold) error {
	args := append(recordDeliveryArgs(ref.IncidentID, result), hold.Owner, ref.ID)
	fact := factOf(ref.ID, result, left)
	// It has to have all that the storage was told.
	sent, err := storableJSON(fact.Sent)
	if err != nil {
		return fmt.Errorf("storage: encode what was sent: %w", err)
	}
	args = append(args, sent, fact.Paged)
	const knows = ` AND COALESCE(state->'told_sent', '[]') <@ $14::jsonb AND ($15 OR NOT state @> '{"told_paged": true}')`
	// The whole statement sees the step from before it.
	record := recordDeliverySQL(`($2 AND EXISTS (SELECT 1 FROM vs_incident_deliveries WHERE id = $13 AND step = 'sending'))`)
	mine := `DELETE FROM vs_incident_deliveries WHERE id = $13 AND owner IN ($12, '')` + knows + ` RETURNING id`
	if left != nil {
		state, err := storableJSON(left.State)
		if err != nil {
			return fmt.Errorf("storage: encode delivery: %w", err)
		}
		args = append(args, hold.For.Seconds(), state, left.PageIn != nil, string(left.Step), left.Queued, left.Crashes, left.Version)
		// A late write never takes a delivery back: a page that has started stays
		// started, and what was sent is not to be sent again.
		const waits = `($19 = 'waiting' AND step <> 'paging' AND COALESCE(page_at > now(), TRUE))`
		mine = `UPDATE vs_incident_deliveries SET state = $17::jsonb, queued = $20, crashes = $21, version = $22,
				step = CASE WHEN $19 = 'sending' OR ` + waits + ` THEN $19 ELSE 'paging' END,
				page_at = CASE WHEN NOT $18 THEN NULL WHEN $19 = 'paging' THEN LEAST(page_at, now()) ELSE page_at END,
				owner = CASE WHEN ` + waits + ` OR $16::float8 = 0 THEN '' ELSE $12 END,
				expires_at = CASE WHEN ` + waits + ` THEN COALESCE(page_at, now()) ELSE now() + make_interval(secs => $16) END,
				free_at = CASE WHEN ` + waits + ` THEN COALESCE(page_at, now()) WHEN owner = $12 AND $16::float8 > 0 THEN LEAST(free_at, now() + make_interval(secs => $16)) ELSE now() + make_interval(secs => $16) END,
				` + hadBy("$12") + `
			WHERE id = $13 AND owner IN ($12, '') AND version <= $22 AND ($19 <> 'sending' OR step = 'sending')` + knows + ` RETURNING id`
	}
	return p.incidentWrite(ctx, func(ctx context.Context) error {
		var held, exists, changed bool
		if err := p.db.QueryRowContext(ctx, `WITH mine AS (`+mine+`), changed AS (`+record+`
				AND EXISTS (SELECT 1 FROM mine) RETURNING id)
			SELECT EXISTS (SELECT 1 FROM mine), EXISTS (SELECT 1 FROM vs_incident_deliveries WHERE id = $13), EXISTS (SELECT 1 FROM changed)`,
			args...).Scan(&held, &exists, &changed); err != nil {
			return fmt.Errorf("storage: record delivery: %w", err)
		}
		switch {
		case !held && exists:
			return refusedResult(ctx, p.db, hold.Owner, fact)
		case !held:
			return ErrDeliveryMissing
		case !changed:
			return ErrNotFound
		}
		return nil
	})
}

// withdrawSQL removes incidents that were refused, with what was to be done for
// them. One that somebody acknowledged stays, and says that it was refused.
var withdrawSQL = `
	WITH refused AS ` + lockedSQL(`id = ANY($1) AND stored_by = $2`) + `, withdrawn AS (
		DELETE FROM vs_incident_deliveries WHERE ` + amongSQL("id", "refused") + ` RETURNING incident_id AS id
	), acknowledged AS (
		UPDATE vs_incidents SET notify_status = 'failed', notify_error = $3
		WHERE ` + amongSQL("id", "withdrawn") + ` AND acked_at IS NOT NULL AND notify_status = 'pending'
	)
	DELETE FROM vs_incidents WHERE ` + amongSQL("id", "withdrawn") + ` AND acked_at IS NULL`

func (p *postgresProvider) WithdrawIncidents(ctx context.Context, owner string, ids []string) error {
	return p.urgent(ctx, func(ctx context.Context, db *sql.DB) error {
		if _, err := db.ExecContext(ctx, withdrawSQL, textArrayParam(ids), owner, RefusedLate); err != nil {
			return fmt.Errorf("storage: withdraw incidents: %w", err)
		}
		return nil
	})
}

// storable returns s without what Postgres refuses in a text.
func storable(s string) string { return utils.ValidText(s) }

// cleanTexts makes every text of the record one that Postgres takes.
func (r *IncidentRecord) cleanTexts() {
	for _, text := range []*string{&r.TeamID, &r.Title, &r.Source, &r.OnCallError, &r.NotifyStatus, &r.NotifyError, &r.AssignedTeamID,
		&r.DetectionFingerprint, &r.DetectionEpisodeID, &r.HighestObservedSeverity, &r.HighestNotifiedSeverity} {
		*text = storable(*text)
	}
}

// storableJSON encodes value without the zero characters that JSONB refuses.
func storableJSON(value any) (string, error) {
	raw, err := json.Marshal(value)
	return withoutZeros(raw), err
}

// withoutZeros replaces the escaped zero characters of a JSON text.
func withoutZeros(raw []byte) string {
	const zero = `\u0000`
	if !bytes.Contains(raw, []byte(zero)) {
		return string(raw)
	}
	var out strings.Builder
	for i := 0; i < len(raw); {
		size := 1
		if raw[i] == '\\' {
			size = 2 // an escaped backslash is no start of the next escape
			if bytes.HasPrefix(raw[i:], []byte(zero)) {
				out.WriteString("\uFFFD")
				i += len(zero)
				continue
			}
		}
		out.Write(raw[i:min(i+size, len(raw))])
		i += size
	}
	return out.String()
}
