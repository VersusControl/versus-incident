package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

type postgresDetectionEpisode struct {
	EpisodeID               string
	Fingerprint             string
	IncidentID              string
	OccurrenceCount         int64
	FirstSeen               time.Time
	LastSeen                time.Time
	HighestObservedSeverity string
	HighestHandledSeverity  string
	HighestNotifiedSeverity string
	PendingKind             DetectionNotificationKind
	PendingSeverity         string
	PendingToken            string
	PendingOwner            string
	PendingExpiresAt        time.Time
	LastCompletedToken      string
	LastNotificationOutcome string
	HandledNotifications    int64
}

func (p *postgresProvider) RecordDetectionOccurrence(occurrence DetectionOccurrence) (DetectionEpisodeDecision, error) {
	return p.RecordDetectionOccurrenceForOrg(DefaultOrgID, occurrence)
}

func (p *postgresProvider) RecordDetectionOccurrenceForOrg(orgID string, occurrence DetectionOccurrence) (DetectionEpisodeDecision, error) {
	return p.RecordDetectionOccurrenceForOrgContext(context.Background(), orgID, occurrence)
}

// RecordDetectionOccurrenceContext implements DetectionEpisodeContextStore.
func (p *postgresProvider) RecordDetectionOccurrenceContext(ctx context.Context, occurrence DetectionOccurrence) (DetectionEpisodeDecision, error) {
	return p.RecordDetectionOccurrenceForOrgContext(ctx, DefaultOrgID, occurrence)
}

// RecordDetectionOccurrenceForOrgContext implements
// ScopedDetectionEpisodeContextStore: every statement of the claim, the
// write slot it waits for and its guard run under ctx, so a claim blocked on
// a locked episode row ends with ctx and leaves nothing behind.
func (p *postgresProvider) RecordDetectionOccurrenceForOrgContext(ctx context.Context, orgID string, occurrence DetectionOccurrence) (DetectionEpisodeDecision, error) {
	decision, err := p.recordDetectionOccurrence(ctx, orgID, occurrence)
	return decision, detectionContextError(ctx, err)
}

func (p *postgresProvider) recordDetectionOccurrence(ctx context.Context, orgID string, occurrence DetectionOccurrence) (DetectionEpisodeDecision, error) {
	identity := normalizeDetectionIdentity(occurrence.Identity)
	fingerprint, err := DetectionIdentityFingerprint(identity)
	if err != nil || occurrence.Frequency <= 0 {
		return DetectionEpisodeDecision{}, ErrInvalidDetectionOccurrence
	}
	orgID = NormalizeOrgID(orgID)
	now := occurrence.ReceivedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	quietPeriod := occurrence.QuietPeriod
	if quietPeriod <= 0 {
		quietPeriod = DefaultDetectionEpisodeQuietPeriod
	}
	lease := occurrence.ClaimLease
	if lease <= 0 {
		lease = DefaultDetectionNotificationLease
	}
	severity := canonicalDetectionSeverity(occurrence.Severity)

	// An occurrence of a known incident also updates its incident row. Its
	// incident write slot is taken before the transaction opens: a
	// transaction waiting for a slot would hold a shared connection the
	// bound is there to keep free.
	if occurrence.ExistingOnly {
		release, err := p.holdIncidentWriteContext(ctx)
		if err != nil {
			return DetectionEpisodeDecision{}, err
		}
		defer release()
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return DetectionEpisodeDecision{}, fmt.Errorf("storage: begin detection occurrence: %w", err)
	}
	defer tx.Rollback()
	// commit runs the occurrence's guard in the transaction, after every
	// write of it, so a refused guard leaves no trace of the occurrence.
	commit := func(what string) error {
		if occurrence.Guard != nil {
			if err := occurrence.Guard(ctx, tx); err != nil {
				return fmt.Errorf("%w: %w", ErrDetectionClaimFenced, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("storage: commit %s: %w", what, err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, orgID+":"+fingerprint); err != nil {
		return DetectionEpisodeDecision{}, fmt.Errorf("storage: lock detection identity: %w", err)
	}

	episode, err := scanPostgresDetectionEpisode(tx.QueryRowContext(ctx, `
		SELECT episode_id, fingerprint, incident_id, occurrence_count, first_seen, last_seen,
		       highest_observed_severity, highest_handled_severity, highest_notified_severity,
		       pending_kind, pending_severity, pending_token, pending_owner,
		       pending_expires_at, last_completed_token, last_notification_outcome, handled_notifications
		FROM vs_detection_episodes
		WHERE org_id = $1 AND fingerprint = $2 AND closed_at IS NULL
		FOR UPDATE`, orgID, fingerprint))
	legacyIdentity := false
	if errors.Is(err, sql.ErrNoRows) {
		episode, err = scanPostgresDetectionEpisode(tx.QueryRowContext(ctx, `
			SELECT episode_id, fingerprint, incident_id, occurrence_count, first_seen, last_seen,
			       highest_observed_severity, highest_handled_severity, highest_notified_severity,
			       pending_kind, pending_severity, pending_token, pending_owner,
			       pending_expires_at, last_completed_token, last_notification_outcome, handled_notifications
			FROM vs_detection_episodes
			WHERE org_id = $1 AND identity_version = $2
			  AND lower(btrim(agent_kind)) = $3 AND lower(btrim(source)) = $4
			  AND lower(btrim(service)) = $5 AND lower(btrim(signal_kind)) = $6
			  AND btrim(condition_key) = $7 AND closed_at IS NULL
			FOR UPDATE`, orgID, identity.Version, identity.AgentKind, identity.Source,
			identity.Service, identity.SignalKind, identity.ConditionKey))
		legacyIdentity = err == nil
	}
	reopened := false
	if errors.Is(err, sql.ErrNoRows) {
		episode = nil
		if occurrence.ExistingOnly {
			return DetectionEpisodeDecision{}, ErrNotFound
		}
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM vs_detection_episodes WHERE org_id = $1 AND fingerprint = $2
		)`, orgID, fingerprint).Scan(&reopened); err != nil {
			return DetectionEpisodeDecision{}, fmt.Errorf("storage: inspect detection history: %w", err)
		}
	} else if err != nil {
		return DetectionEpisodeDecision{}, fmt.Errorf("storage: read detection episode: %w", err)
	}
	if legacyIdentity {
		if _, err := tx.ExecContext(ctx, `UPDATE vs_detection_episodes SET
			fingerprint = $3, agent_kind = $4, source = $5, service = $6, signal_kind = $7
			WHERE org_id = $1 AND episode_id = $2`, orgID, episode.EpisodeID, fingerprint,
			identity.AgentKind, identity.Source, identity.Service, identity.SignalKind); err != nil {
			return DetectionEpisodeDecision{}, fmt.Errorf("storage: canonicalize detection identity: %w", err)
		}
		episode.Fingerprint = fingerprint
	}
	if episode != nil && !now.Before(episode.LastSeen.Add(quietPeriod)) {
		if _, err := tx.ExecContext(ctx, `UPDATE vs_detection_episodes SET closed_at = $3
			WHERE org_id = $1 AND episode_id = $2`, orgID, episode.EpisodeID, now); err != nil {
			return DetectionEpisodeDecision{}, fmt.Errorf("storage: close quiet detection episode: %w", err)
		}
		reopened = true
		episode = nil
		if occurrence.ExistingOnly {
			if err := commit("quiet detection close"); err != nil {
				return DetectionEpisodeDecision{}, err
			}
			return DetectionEpisodeDecision{}, ErrNotFound
		}
	}
	if episode != nil {
		var incidentResolved bool
		incidentErr := tx.QueryRowContext(ctx, `SELECT resolved FROM vs_incidents WHERE org_id = $1 AND id = $2`, orgID, episode.IncidentID).Scan(&incidentResolved)
		if incidentErr != nil && !errors.Is(incidentErr, sql.ErrNoRows) {
			return DetectionEpisodeDecision{}, fmt.Errorf("storage: inspect linked detection incident: %w", incidentErr)
		}
		orphaned := errors.Is(incidentErr, sql.ErrNoRows) && episode.PendingToken == "" && detectionNotificationDelivered(episode.LastNotificationOutcome)
		if incidentResolved || orphaned {
			if _, err := tx.ExecContext(ctx, `UPDATE vs_detection_episodes SET closed_at = $3 WHERE org_id = $1 AND episode_id = $2`, orgID, episode.EpisodeID, now); err != nil {
				return DetectionEpisodeDecision{}, fmt.Errorf("storage: close inactive detection episode: %w", err)
			}
			reopened = true
			episode = nil
			if occurrence.ExistingOnly {
				if err := commit("orphaned detection close"); err != nil {
					return DetectionEpisodeDecision{}, err
				}
				return DetectionEpisodeDecision{}, ErrNotFound
			}
		}
	}

	if episode == nil {
		owner := occurrence.ClaimOwner
		if owner == "" {
			owner = uuid.NewString()
		}
		episode = &postgresDetectionEpisode{
			EpisodeID: uuid.NewString(), IncidentID: uuid.NewString(), OccurrenceCount: occurrence.Frequency,
			FirstSeen: now, LastSeen: now, HighestObservedSeverity: severity,
			PendingKind: DetectionNotificationInitial, PendingSeverity: severity,
			PendingToken: uuid.NewString(), PendingOwner: owner, PendingExpiresAt: now.Add(lease),
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO vs_detection_episodes (
			episode_id, org_id, identity_version, agent_kind, source, service, signal_kind,
			condition_key, fingerprint, incident_id, occurrence_count, first_seen, last_seen,
			highest_observed_severity, pending_kind, pending_severity, pending_token,
			pending_owner, pending_expires_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`,
			episode.EpisodeID, orgID, identity.Version, identity.AgentKind, identity.Source,
			identity.Service, identity.SignalKind, identity.ConditionKey, fingerprint,
			episode.IncidentID, episode.OccurrenceCount, now, now, severity,
			episode.PendingKind, episode.PendingSeverity, episode.PendingToken,
			episode.PendingOwner, episode.PendingExpiresAt)
		if err != nil {
			return DetectionEpisodeDecision{}, fmt.Errorf("storage: insert detection episode: %w", err)
		}
		decision := postgresDetectionDecision(fingerprint, episode)
		decision.Action = DetectionEpisodeOpened
		if reopened {
			decision.Action = DetectionEpisodeReopened
		}
		decision.OccurrenceDelta = occurrence.Frequency
		decision.NotificationClaimed = true
		decision.NotificationKind = DetectionNotificationInitial
		decision.ClaimToken = episode.PendingToken
		decision.ClaimExpiresAt = episode.PendingExpiresAt
		decision.NotificationSequence = 1
		if err := commit("detection episode open"); err != nil {
			return DetectionEpisodeDecision{}, err
		}
		return decision, nil
	}

	episode.OccurrenceCount += occurrence.Frequency
	episode.LastSeen = now
	if detectionSeverityHigher(severity, episode.HighestObservedSeverity) {
		episode.HighestObservedSeverity = severity
	}
	action := DetectionEpisodeCoalesced
	claimKind := DetectionNotificationKind("")
	if !occurrence.ExistingOnly {
		if episode.PendingToken != "" && !now.Before(episode.PendingExpiresAt) {
			claimKind = episode.PendingKind
			if claimKind == DetectionNotificationEscalation {
				action = DetectionEpisodeEscalated
			}
			episode.PendingToken = ""
		} else if episode.PendingToken == "" {
			switch {
			case episode.HighestHandledSeverity == "":
				claimKind = DetectionNotificationInitial
			case detectionSeverityHigher(episode.HighestObservedSeverity, episode.HighestHandledSeverity):
				claimKind = DetectionNotificationEscalation
				action = DetectionEpisodeEscalated
			}
		}
	}
	if claimKind != "" {
		owner := occurrence.ClaimOwner
		if owner == "" {
			owner = uuid.NewString()
		}
		if supersededBySeverity(episode.PendingSeverity, episode.HighestObservedSeverity) {
			episode.HandledNotifications = nextNotificationSequence(episode.HandledNotifications, episode.HighestHandledSeverity)
		}
		episode.PendingKind = claimKind
		episode.PendingSeverity = episode.HighestObservedSeverity
		episode.PendingToken = uuid.NewString()
		episode.PendingOwner = owner
		episode.PendingExpiresAt = now.Add(lease)
	}
	_, err = tx.ExecContext(ctx, `UPDATE vs_detection_episodes SET
		occurrence_count = $3, last_seen = $4, highest_observed_severity = $5,
		pending_kind = NULLIF($6, ''), pending_severity = NULLIF($7, ''),
		pending_token = NULLIF($8, ''), pending_owner = NULLIF($9, ''),
		pending_expires_at = $10, handled_notifications = $11
		WHERE org_id = $1 AND episode_id = $2`, orgID, episode.EpisodeID,
		episode.OccurrenceCount, episode.LastSeen, episode.HighestObservedSeverity,
		episode.PendingKind, episode.PendingSeverity, episode.PendingToken,
		episode.PendingOwner, nullTime(episode.PendingExpiresAt), episode.HandledNotifications)
	if err != nil {
		return DetectionEpisodeDecision{}, fmt.Errorf("storage: update detection episode: %w", err)
	}
	if occurrence.ExistingOnly {
		_, err = tx.ExecContext(ctx, `UPDATE vs_incidents SET
			detection_fingerprint = $3, detection_episode_id = $2,
			occurrence_count = $4, detection_first_seen = $5, detection_last_seen = $6,
			highest_observed_severity = $7, highest_notified_severity = NULLIF($8, ''),
			content = jsonb_set(
				jsonb_set(COALESCE(content, '{}'::jsonb), '{Frequency}', to_jsonb($4::bigint), true),
				'{Severity}', to_jsonb($10::text), true),
			severity = $10::text
			WHERE org_id = $1 AND id = $9`, orgID, episode.EpisodeID, fingerprint,
			episode.OccurrenceCount, episode.FirstSeen, episode.LastSeen,
			episode.HighestObservedSeverity, episode.HighestNotifiedSeverity, episode.IncidentID,
			canonicalDetectionIncidentSeverity(episode.HighestObservedSeverity, episode.HighestNotifiedSeverity))
		if err != nil {
			return DetectionEpisodeDecision{}, fmt.Errorf("storage: reconcile known detection continuation: %w", err)
		}
	}
	decision := postgresDetectionDecision(fingerprint, episode)
	decision.Action = action
	decision.OccurrenceDelta = occurrence.Frequency
	if claimKind != "" {
		decision.NotificationClaimed = true
		decision.NotificationKind = claimKind
		decision.ClaimToken = episode.PendingToken
		decision.ClaimExpiresAt = episode.PendingExpiresAt
		decision.NotificationSequence = nextNotificationSequence(episode.HandledNotifications, episode.HighestHandledSeverity)
	}
	if err := commit("detection occurrence"); err != nil {
		return DetectionEpisodeDecision{}, err
	}
	return decision, nil
}

func (p *postgresProvider) RenewDetectionNotificationClaim(renewal DetectionNotificationRenewal) error {
	return p.RenewDetectionNotificationClaimForOrg(DefaultOrgID, renewal)
}

func (p *postgresProvider) RenewDetectionNotificationClaimForOrg(orgID string, renewal DetectionNotificationRenewal) error {
	now := renewal.RenewedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	lease := renewal.ClaimLease
	if lease <= 0 {
		lease = DefaultDetectionNotificationLease
	}
	if renewal.ClaimToken == "" {
		return ErrDetectionClaimLost
	}
	orgID = NormalizeOrgID(orgID)
	result, err := p.db.Exec(`UPDATE vs_detection_episodes
		SET pending_expires_at = $4
		WHERE org_id = $1 AND episode_id = $2 AND pending_token = $3
		  AND pending_expires_at > $5`, orgID, renewal.EpisodeID, renewal.ClaimToken, now.Add(lease), now)
	if err != nil {
		return fmt.Errorf("storage: renew detection claim: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("storage: inspect detection claim renewal: %w", err)
	}
	if rows == 1 {
		return nil
	}
	var exists bool
	if err := p.db.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM vs_detection_episodes WHERE org_id = $1 AND episode_id = $2
	)`, orgID, renewal.EpisodeID).Scan(&exists); err != nil {
		return fmt.Errorf("storage: inspect detection claim: %w", err)
	}
	if !exists {
		return ErrNotFound
	}
	return ErrDetectionClaimLost
}

func (p *postgresProvider) CompleteDetectionNotification(completion DetectionNotificationCompletion) error {
	return p.CompleteDetectionNotificationForOrg(DefaultOrgID, completion)
}

func (p *postgresProvider) CompleteDetectionNotificationForOrg(orgID string, completion DetectionNotificationCompletion) error {
	return p.CompleteDetectionNotificationForOrgContext(context.Background(), orgID, completion)
}

// CompleteDetectionNotificationContext implements DetectionEpisodeContextStore.
func (p *postgresProvider) CompleteDetectionNotificationContext(ctx context.Context, completion DetectionNotificationCompletion) error {
	return p.CompleteDetectionNotificationForOrgContext(ctx, DefaultOrgID, completion)
}

// CompleteDetectionNotificationForOrgContext implements
// ScopedDetectionEpisodeContextStore.
func (p *postgresProvider) CompleteDetectionNotificationForOrgContext(ctx context.Context, orgID string, completion DetectionNotificationCompletion) error {
	return detectionContextError(ctx, p.completeDetectionNotification(ctx, orgID, completion))
}

func (p *postgresProvider) completeDetectionNotification(ctx context.Context, orgID string, completion DetectionNotificationCompletion) error {
	orgID = NormalizeOrgID(orgID)
	// The completion updates the incident row: its incident write slot is
	// taken before the transaction opens, never inside it.
	release, err := p.holdIncidentWriteContext(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin detection completion: %w", err)
	}
	defer tx.Rollback()
	episode, err := scanPostgresDetectionEpisode(tx.QueryRowContext(ctx, `
		SELECT episode_id, fingerprint, incident_id, occurrence_count, first_seen, last_seen,
		       highest_observed_severity, highest_handled_severity, highest_notified_severity,
		       pending_kind, pending_severity, pending_token, pending_owner,
		       pending_expires_at, last_completed_token, last_notification_outcome, handled_notifications
		FROM vs_detection_episodes WHERE org_id = $1 AND episode_id = $2 FOR UPDATE`, orgID, completion.EpisodeID))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("storage: read detection completion: %w", err)
	}
	if episode.LastCompletedToken == completion.ClaimToken && completion.ClaimToken != "" {
		return tx.Commit()
	}
	if completion.ClaimToken == "" || completion.ClaimToken != episode.PendingToken {
		return ErrDetectionClaimLost
	}
	if detectionNotificationTerminal(completion.Outcome) {
		episode.HandledNotifications = nextNotificationSequence(episode.HandledNotifications, episode.HighestHandledSeverity)
		episode.HighestHandledSeverity = episode.PendingSeverity
		if detectionNotificationDelivered(completion.Outcome) {
			episode.HighestNotifiedSeverity = episode.PendingSeverity
		}
	}
	// An unfinished notification keeps the severity it was attempted with,
	// so a retry at a higher severity is numbered anew.
	attempted := episode.PendingSeverity
	if detectionNotificationTerminal(completion.Outcome) {
		attempted = ""
	}
	_, err = tx.ExecContext(ctx, `UPDATE vs_detection_episodes SET
		highest_handled_severity = NULLIF($3, ''), highest_notified_severity = NULLIF($4, ''),
		last_completed_token = $5, last_notification_outcome = $6, pending_kind = NULL, pending_severity = NULLIF($8, ''),
		pending_token = NULL, pending_owner = NULL, pending_expires_at = NULL, handled_notifications = $7
		WHERE org_id = $1 AND episode_id = $2`, orgID, episode.EpisodeID,
		episode.HighestHandledSeverity, episode.HighestNotifiedSeverity, completion.ClaimToken, completion.Outcome,
		episode.HandledNotifications, attempted)
	if err != nil {
		return fmt.Errorf("storage: update detection completion: %w", err)
	}
	_, err = tx.ExecContext(ctx, `UPDATE vs_incidents SET
		detection_fingerprint = $3, detection_episode_id = $2,
		occurrence_count = $4, detection_first_seen = $5, detection_last_seen = $6,
		highest_observed_severity = $7, highest_notified_severity = NULLIF($8, ''),
		content = jsonb_set(
			jsonb_set(COALESCE(content, '{}'::jsonb), '{Frequency}', to_jsonb($4::bigint), true),
			'{Severity}', to_jsonb($10::text), true),
		severity = $10::text
		WHERE org_id = $1 AND id = $9`, orgID, episode.EpisodeID, episode.Fingerprint, episode.OccurrenceCount,
		episode.FirstSeen, episode.LastSeen, episode.HighestObservedSeverity,
		episode.HighestNotifiedSeverity, episode.IncidentID,
		canonicalDetectionIncidentSeverity(episode.HighestObservedSeverity, episode.HighestNotifiedSeverity))
	if err != nil {
		return fmt.Errorf("storage: reconcile detection incident: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit detection completion: %w", err)
	}
	return nil
}

func (p *postgresProvider) CloseDetectionEpisodeByIncident(incidentID string, closedAt time.Time) error {
	return p.CloseDetectionEpisodeByIncidentForOrg(DefaultOrgID, incidentID, closedAt)
}

func (p *postgresProvider) CloseDetectionEpisodeByIncidentForOrg(orgID, incidentID string, closedAt time.Time) error {
	closedAt = closedAt.UTC()
	if closedAt.IsZero() {
		closedAt = time.Now().UTC()
	}
	result, err := p.db.Exec(`UPDATE vs_detection_episodes SET closed_at = $3
		WHERE org_id = $1 AND incident_id = $2 AND closed_at IS NULL`, NormalizeOrgID(orgID), incidentID, closedAt)
	if err != nil {
		return fmt.Errorf("storage: close detection episode: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("storage: inspect closed detection episode: %w", err)
	}
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

func scanPostgresDetectionEpisode(row rowScanner) (*postgresDetectionEpisode, error) {
	var episode postgresDetectionEpisode
	var handled, notified, pendingKind, pendingSeverity, pendingToken, pendingOwner, completed, notificationOutcome sql.NullString
	var pendingExpires sql.NullTime
	if err := row.Scan(&episode.EpisodeID, &episode.Fingerprint, &episode.IncidentID, &episode.OccurrenceCount,
		&episode.FirstSeen, &episode.LastSeen, &episode.HighestObservedSeverity,
		&handled, &notified, &pendingKind, &pendingSeverity, &pendingToken, &pendingOwner,
		&pendingExpires, &completed, &notificationOutcome, &episode.HandledNotifications); err != nil {
		return nil, err
	}
	episode.FirstSeen = episode.FirstSeen.UTC()
	episode.LastSeen = episode.LastSeen.UTC()
	episode.HighestHandledSeverity = handled.String
	episode.HighestNotifiedSeverity = notified.String
	episode.PendingKind = DetectionNotificationKind(pendingKind.String)
	episode.PendingSeverity = pendingSeverity.String
	episode.PendingToken = pendingToken.String
	episode.PendingOwner = pendingOwner.String
	if pendingExpires.Valid {
		episode.PendingExpiresAt = pendingExpires.Time.UTC()
	}
	episode.LastCompletedToken = completed.String
	episode.LastNotificationOutcome = notificationOutcome.String
	return &episode, nil
}

func postgresDetectionDecision(fingerprint string, episode *postgresDetectionEpisode) DetectionEpisodeDecision {
	return DetectionEpisodeDecision{
		Fingerprint: fingerprint, EpisodeID: episode.EpisodeID, IncidentID: episode.IncidentID,
		OccurrenceCount: episode.OccurrenceCount, FirstSeen: episode.FirstSeen, LastSeen: episode.LastSeen,
		HighestObservedSeverity: episode.HighestObservedSeverity,
		HighestNotifiedSeverity: episode.HighestNotifiedSeverity,
	}
}

func nullTime(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return value.UTC()
}

// ListOpenDetectionEpisodes implements OpenDetectionEpisodeReader. It is one
// statement: a bitmap scan of the open-episode index over the orgs and the
// Since range, then a sort of those rows, of which it returns at most the
// query's limit. The Since range is what bounds the rows read.
func (p *postgresProvider) ListOpenDetectionEpisodes(ctx context.Context, query OpenDetectionEpisodeQuery) ([]OpenDetectionEpisode, error) {
	if err := validateOpenDetectionEpisodeQuery(query); err != nil {
		return nil, err
	}
	statement, args := openDetectionEpisodeStatement(query)
	rows, err := p.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: list open detection episodes: %w", err)
	}
	defer rows.Close()
	var episodes []OpenDetectionEpisode
	for rows.Next() {
		var episode OpenDetectionEpisode
		if err := rows.Scan(&episode.OrgID, &episode.EpisodeID, &episode.AgentKind, &episode.Source,
			&episode.Service, &episode.SignalKind, &episode.ConditionKey, &episode.FirstSeen, &episode.LastSeen); err != nil {
			return nil, fmt.Errorf("storage: scan open detection episode: %w", err)
		}
		episode.FirstSeen, episode.LastSeen = episode.FirstSeen.UTC(), episode.LastSeen.UTC()
		episodes = append(episodes, episode)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list open detection episodes: %w", err)
	}
	return episodes, nil
}

// openDetectionEpisodeStatement is the read's statement and arguments. Only
// the filters the query sets add a condition, so each variant plans on its
// own.
func openDetectionEpisodeStatement(query OpenDetectionEpisodeQuery) (string, []any) {
	orgs := make([]string, 0, max(1, len(query.Orgs)))
	for _, org := range query.Orgs {
		orgs = append(orgs, NormalizeOrgID(org))
	}
	if len(orgs) == 0 {
		orgs = append(orgs, DefaultOrgID)
	}
	statement := `SELECT org_id, episode_id, agent_kind, source, service, signal_kind, condition_key, first_seen, last_seen
		FROM vs_detection_episodes
		WHERE org_id = ANY($1::text[]) AND closed_at IS NULL`
	args := []any{orgs}
	arg := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	statement += ` AND last_seen >= ` + arg(query.Since.UTC())
	if kinds := normalizedKinds(query.AgentKinds); len(kinds) > 0 {
		statement += ` AND agent_kind = ANY(` + arg(kinds) + `::text[])`
	}
	if kinds := normalizedKinds(query.SignalKinds); len(kinds) > 0 {
		statement += ` AND signal_kind = ANY(` + arg(kinds) + `::text[])`
	}
	if prefixes := normalizedKinds(query.ExcludeSourcePrefixes); len(prefixes) > 0 {
		patterns := make([]string, len(prefixes))
		for i, prefix := range prefixes {
			patterns[i] = likePrefixPattern(prefix)
		}
		statement += ` AND NOT (source LIKE ANY(` + arg(patterns) + `::text[]))`
	}
	statement += ` ORDER BY last_seen DESC, episode_id LIMIT ` + arg(openDetectionEpisodeLimit(query.Limit))
	return statement, args
}

// likePrefixPattern is a LIKE pattern matching strings that start with
// prefix, with LIKE's wildcards in prefix taken literally.
func likePrefixPattern(prefix string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(prefix) + "%"
}
