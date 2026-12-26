package storage

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// maxCountedSeverities bounds the distinct severities one service count
// returns; an alert may write any text there.
const maxCountedSeverities = 1000

// incidentListColumns is what every read of more than one incident selects.
// It never names the content column, so Postgres does not even load it, and
// it cuts the text an alert chose. The order is that of incidentColumns, with
// severity and verdict added at the end.
var incidentListColumns = fmt.Sprintf(`id, created_at, acked_at, org_id,
	left(team_id, %[2]d) AS team_id, left(title, %[1]d) AS title,
	left(source, %[2]d) AS source, left(service, %[2]d) AS service, origin, resolved,
	to_jsonb(channels_enabled)    AS channels_enabled,
	to_jsonb(channels_notified)   AS channels_notified,
	oncall_triggered, left(oncall_error, %[3]d) AS oncall_error,
	notify_status, left(notify_error, %[3]d) AS notify_error,
	resolved_at, NULL::jsonb, assigned_team_id,
	to_jsonb(assigned_member_ids) AS assigned_member_ids,
	detection_fingerprint, detection_episode_id, occurrence_count,
	detection_first_seen, detection_last_seen,
	highest_observed_severity, highest_notified_severity, notify_notes,
	COALESCE(severity, ''), COALESCE(verdict, '')`, listedTitleChars, listedLabelChars, listedErrorChars)

// listedRow scans the two extra columns of incidentListColumns behind the ones
// scanIncidentRow reads.
type listedRow struct {
	row               rowScanner
	severity, verdict *string
}

func (r listedRow) Scan(dest ...any) error {
	return r.row.Scan(append(dest, r.severity, r.verdict)...)
}

func scanListedIncident(row rowScanner) (*IncidentRecord, error) {
	var severity, verdict string
	rec, err := scanIncidentRow(listedRow{row: row, severity: &severity, verdict: &verdict})
	if err != nil {
		return nil, fmt.Errorf("storage: scan incident row: %w", err)
	}
	rec.Severity, rec.Verdict = severity, verdict
	return rec, nil
}

func scanListedIncidents(rows *sql.Rows) ([]*IncidentRecord, error) {
	var out []*IncidentRecord
	for rows.Next() {
		rec, err := scanListedIncident(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

var (
	_ OpenIncidentServiceCounter = (*postgresProvider)(nil)
	_ IncidentRangeWalker        = (*postgresProvider)(nil)
	_ ScopedIncidentRangeWalker  = (*postgresProvider)(nil)
)

// CountOpenIncidentsByServiceContext implements OpenIncidentServiceCounter
// with one grouped count over the index of unresolved incidents.
func (p *postgresProvider) CountOpenIncidentsByServiceContext(ctx context.Context, orgID string, first []string, maxServices int) (map[string]int, bool, error) {
	var counts map[string]int
	more := false
	err := p.withCountDeadline(ctx, "count open incidents by service", func(ctx context.Context, tx *sql.Tx) error {
		counts, more = map[string]int{}, false
		rows, err := tx.QueryContext(ctx, `
			SELECT left(service, $2), COUNT(*)
			FROM vs_incidents
			WHERE org_id = $1 AND resolved = false AND service <> ''
			GROUP BY service
			ORDER BY (service = ANY($4::text[])) DESC, COUNT(*) DESC, service
			LIMIT $3`, NormalizeOrgID(orgID), listedLabelChars, maxServices+1, append([]string{}, first...))
		if err != nil {
			return err
		}
		defer rows.Close()
		read := 0
		for rows.Next() {
			var service string
			var count int
			if err := rows.Scan(&service, &count); err != nil {
				return fmt.Errorf("scan open incident count: %w", err)
			}
			if read++; read > maxServices {
				more = true
				continue
			}
			counts[service] += count
		}
		return rows.Err()
	})
	if err != nil {
		return nil, false, err
	}
	return counts, more, nil
}

// WalkIncidentsInRange implements IncidentRangeWalker for the default
// organization.
func (p *postgresProvider) WalkIncidentsInRange(ctx context.Context, start, end time.Time, visit func(*IncidentRecord) error) error {
	return p.WalkIncidentsInRangeForScope(ctx, tenancy.DefaultOrgScope(), start, end, visit)
}

// WalkIncidentsInRangeForScope reads the window row by row. visit runs while
// the row's connection is held, so it must not call the store.
func (p *postgresProvider) WalkIncidentsInRangeForScope(ctx context.Context, scope tenancy.OrgScope, start, end time.Time, visit func(*IncidentRecord) error) error {
	var upperBound any
	if !end.IsZero() {
		upperBound = end.UTC()
	}
	return p.withReadDeadline(ctx, "walk incidents in range", IncidentWalkTimeout, ErrListTimeout, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+incidentListColumns+` FROM vs_incidents
			WHERE org_id = ANY($1) AND created_at >= $2
			  AND ($3::timestamptz IS NULL OR created_at < $3)
			ORDER BY created_at DESC`, scope.OrgIDs(), start.UTC(), upperBound)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			rec, err := scanListedIncident(rows)
			if err != nil {
				return err
			}
			if err := visit(rec); err != nil {
				return err
			}
		}
		return rows.Err()
	})
}
