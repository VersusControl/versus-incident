package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/utils"
)

const (
	DetectionIdentityVersion           = "v1"
	DefaultDetectionEpisodeQuietPeriod = 10 * time.Minute
	DefaultDetectionNotificationLease  = time.Minute
	MaxClosedDetectionEpisodesDefault  = 1000
)

var (
	ErrInvalidDetectionOccurrence = errors.New("storage: invalid detection occurrence")
	ErrDetectionClaimLost         = errors.New("storage: detection notification claim lost")
	// ErrDetectionClaimFenced wraps the error of an occurrence's Guard. The
	// occurrence wrote nothing and claimed no notification; the caller must
	// not notify for it.
	ErrDetectionClaimFenced = errors.New("storage: detection claim refused by its guard")
)

// ErrDetectionClaimInterrupted marks a detection-episode claim that the
// caller's context ended before it was recorded: the store was slow or
// locked, nothing was recorded or sent, and the caller retries later.
var ErrDetectionClaimInterrupted = errors.New("storage: detection claim ended before it was recorded")

// DetectionClaimGuard checks, inside the write that records an occurrence
// and claims its notification, that the caller may still make that write.
// It runs after the episode row is written and before the write commits;
// an error undoes the whole write.
//
// ctx is the context the write runs under: the caller's for the Context
// methods, context.Background() for the others. On Postgres tx is the
// write's transaction, so a check that reads or locks a row through tx holds
// until the commit. Backends without transactions
// (file, memory) pass a nil tx and run the guard under the lock that
// serializes their episode writes, before they change anything.
type DetectionClaimGuard func(ctx context.Context, tx *sql.Tx) error

// MaxOpenDetectionEpisodeRead caps the rows one ListOpenDetectionEpisodes
// call returns, whatever limit the query asks for.
const MaxOpenDetectionEpisodeRead = 1000

// OpenDetectionEpisodeQuery selects open detection episodes for one bounded
// read.
type OpenDetectionEpisodeQuery struct {
	// Orgs is the org scope. Empty reads the default org.
	Orgs []string
	// Since keeps episodes last seen at or after it. It is required: open
	// episodes close only when their condition fires again, so without it
	// the read would take every episode that ever stayed open.
	Since time.Time
	// AgentKinds and SignalKinds keep only episodes of these kinds; empty
	// keeps every kind. Compared case-insensitively.
	AgentKinds  []string
	SignalKinds []string
	// ExcludeSourcePrefixes drops episodes whose source starts with any of
	// them, compared case-insensitively.
	ExcludeSourcePrefixes []string
	// Limit bounds the rows returned; zero, less, or more than
	// MaxOpenDetectionEpisodeRead reads MaxOpenDetectionEpisodeRead.
	Limit int
}

// OpenDetectionEpisode is one open episode: what fired, where, and when.
type OpenDetectionEpisode struct {
	OrgID        string
	EpisodeID    string
	AgentKind    string
	Source       string
	Service      string
	SignalKind   string
	ConditionKey string
	FirstSeen    time.Time
	LastSeen     time.Time
}

// OpenDetectionEpisodeReader is an optional capability of episode backends:
// one bounded read of the open episodes, newest last-seen first.
type OpenDetectionEpisodeReader interface {
	ListOpenDetectionEpisodes(ctx context.Context, query OpenDetectionEpisodeQuery) ([]OpenDetectionEpisode, error)
}

// ErrInvalidOpenDetectionEpisodeQuery refuses a read of open episodes
// without a Since.
var ErrInvalidOpenDetectionEpisodeQuery = errors.New("storage: open detection episode read needs a since time")

// validateOpenDetectionEpisodeQuery refuses a query the backends cannot
// bound.
func validateOpenDetectionEpisodeQuery(query OpenDetectionEpisodeQuery) error {
	if query.Since.IsZero() {
		return ErrInvalidOpenDetectionEpisodeQuery
	}
	return nil
}

// openDetectionEpisodeLimit is the row bound of a query.
func openDetectionEpisodeLimit(limit int) int {
	if limit <= 0 || limit > MaxOpenDetectionEpisodeRead {
		return MaxOpenDetectionEpisodeRead
	}
	return limit
}

// normalizedKinds lowercases and trims kinds the way identities store them,
// dropping empty ones.
func normalizedKinds(kinds []string) []string {
	out := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		if kind = strings.ToLower(strings.TrimSpace(kind)); kind != "" {
			out = append(out, kind)
		}
	}
	return out
}

type DetectionEpisodeStore interface {
	RecordDetectionOccurrence(DetectionOccurrence) (DetectionEpisodeDecision, error)
	RenewDetectionNotificationClaim(DetectionNotificationRenewal) error
	CompleteDetectionNotification(DetectionNotificationCompletion) error
	CloseDetectionEpisodeByIncident(incidentID string, closedAt time.Time) error
}

type ScopedDetectionEpisodeStore interface {
	RecordDetectionOccurrenceForOrg(orgID string, occurrence DetectionOccurrence) (DetectionEpisodeDecision, error)
	RenewDetectionNotificationClaimForOrg(orgID string, renewal DetectionNotificationRenewal) error
	CompleteDetectionNotificationForOrg(orgID string, completion DetectionNotificationCompletion) error
	CloseDetectionEpisodeByIncidentForOrg(orgID, incidentID string, closedAt time.Time) error
}

// DetectionEpisodeContextStore is an optional capability of episode
// backends: the claim and the completion run under the caller's context. A
// call whose context ends returns an error that matches the context's error
// and leaves no change behind.
type DetectionEpisodeContextStore interface {
	RecordDetectionOccurrenceContext(ctx context.Context, occurrence DetectionOccurrence) (DetectionEpisodeDecision, error)
	CompleteDetectionNotificationContext(ctx context.Context, completion DetectionNotificationCompletion) error
}

// ScopedDetectionEpisodeContextStore is DetectionEpisodeContextStore for
// backends that keep orgs apart.
type ScopedDetectionEpisodeContextStore interface {
	RecordDetectionOccurrenceForOrgContext(ctx context.Context, orgID string, occurrence DetectionOccurrence) (DetectionEpisodeDecision, error)
	CompleteDetectionNotificationForOrgContext(ctx context.Context, orgID string, completion DetectionNotificationCompletion) error
}

// detectionContextError makes an error of a call whose context ended match
// the context's error, whatever the driver wrapped it in.
func detectionContextError(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil || errors.Is(err, ctx.Err()) {
		return err
	}
	return fmt.Errorf("%w: %w", ctx.Err(), err)
}

// DetectionIncidentStore is an optional companion capability for episode
// backends. It persists detection-owned evidence and delivery state without
// replacing lifecycle, acknowledgement, or assignment fields owned by an
// operator racing the notification fan-out. An update with an empty
// NotifyStatus changes evidence and episode progress only; existing channel,
// notification, and on-call outcome fields remain unchanged.
type DetectionIncidentStore interface {
	SaveDetectionIncident(*IncidentRecord) error
}

type DetectionIdentity struct {
	// OrgID isolates optional single-namespace backends without changing default identities.
	OrgID        string `json:"org_id,omitempty"`
	Version      string `json:"version"`
	AgentKind    string `json:"agent_kind"`
	Source       string `json:"source"`
	Service      string `json:"service"`
	SignalKind   string `json:"signal_kind"`
	ConditionKey string `json:"condition_key"`
}

type DetectionOccurrence struct {
	Identity     DetectionIdentity
	Frequency    int64
	Severity     string
	ReceivedAt   time.Time
	QuietPeriod  time.Duration
	ClaimOwner   string
	ClaimLease   time.Duration
	ExistingOnly bool
	// Guard, when set, runs inside the write that records this occurrence;
	// its error rolls the write back and is returned wrapped in
	// ErrDetectionClaimFenced. nil records the occurrence unguarded.
	Guard DetectionClaimGuard
}

type DetectionEpisodeAction string

const (
	DetectionEpisodeOpened    DetectionEpisodeAction = "opened"
	DetectionEpisodeCoalesced DetectionEpisodeAction = "coalesced"
	DetectionEpisodeEscalated DetectionEpisodeAction = "escalated"
	DetectionEpisodeReopened  DetectionEpisodeAction = "reopened"
)

type DetectionNotificationKind string

const (
	DetectionNotificationInitial    DetectionNotificationKind = "initial"
	DetectionNotificationEscalation DetectionNotificationKind = "escalation"
)

type DetectionEpisodeDecision struct {
	Fingerprint             string
	EpisodeID               string
	IncidentID              string
	OccurrenceDelta         int64
	OccurrenceCount         int64
	FirstSeen               time.Time
	LastSeen                time.Time
	HighestObservedSeverity string
	HighestNotifiedSeverity string
	Action                  DetectionEpisodeAction
	NotificationClaimed     bool
	NotificationKind        DetectionNotificationKind
	ClaimToken              string
	ClaimExpiresAt          time.Time
	// NotificationSequence numbers the claimed notification within its
	// episode: 1 for the first, one more for each notification that came to
	// an end before it. A replay of a notification whose claim expired, or a
	// retry after a send that failed, keeps the number, so DeliveryID is the
	// same on every attempt and a receiver can drop the repeat.
	NotificationSequence int64
}

// DeliveryID names one notification of an episode across every attempt to
// send it. It is empty for a decision that claimed no notification.
func (decision DetectionEpisodeDecision) DeliveryID() string {
	if !decision.NotificationClaimed || decision.EpisodeID == "" || decision.NotificationSequence <= 0 {
		return ""
	}
	return decision.EpisodeID + "-" + strconv.FormatInt(decision.NotificationSequence, 10)
}

// supersededBySeverity reports a claim whose severity rose above the earlier,
// unfinished attempt of the same notification: a replay after the claim
// expired, or a retry after a send that failed. The earlier attempt may have
// reached the receiver, so the rise is sent as a new notification with its
// own number; a receiver that drops repeats still sees it.
func supersededBySeverity(attempted, observed string) bool {
	return attempted != "" && detectionSeverityHigher(observed, attempted)
}

// nextNotificationSequence is the sequence of a notification claimed after
// handled notifications came to an end. An episode recorded before the count
// was kept has handled its first notification when it has a handled severity.
func nextNotificationSequence(handled int64, handledSeverity string) int64 {
	if handled <= 0 && handledSeverity != "" {
		handled = 1
	}
	return max(handled, 0) + 1
}

type DetectionNotificationCompletion struct {
	EpisodeID   string
	ClaimToken  string
	Outcome     string
	CompletedAt time.Time
}

type DetectionNotificationRenewal struct {
	EpisodeID  string
	ClaimToken string
	ClaimLease time.Duration
	RenewedAt  time.Time
}

func DetectionIdentityFingerprint(identity DetectionIdentity) (string, error) {
	identity = normalizeDetectionIdentity(identity)
	if identity.AgentKind == "" || identity.Source == "" || identity.Service == "" || identity.SignalKind == "" || identity.ConditionKey == "" {
		return "", ErrInvalidDetectionOccurrence
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func normalizeDetectionIdentity(identity DetectionIdentity) DetectionIdentity {
	if identity.OrgID == DefaultOrgID {
		identity.OrgID = ""
	}
	if strings.TrimSpace(identity.Version) == "" {
		identity.Version = DetectionIdentityVersion
	}
	identity.Version = strings.TrimSpace(identity.Version)
	identity.AgentKind = strings.ToLower(strings.TrimSpace(identity.AgentKind))
	identity.Source = strings.ToLower(strings.TrimSpace(identity.Source))
	identity.Service = strings.ToLower(strings.TrimSpace(identity.Service))
	identity.SignalKind = strings.ToLower(strings.TrimSpace(identity.SignalKind))
	identity.ConditionKey = strings.TrimSpace(identity.ConditionKey)
	return identity
}

func canonicalDetectionSeverity(severity string) string {
	return utils.NormalizeSeverity(severity)
}

func detectionSeverityHigher(candidate, current string) bool {
	return utils.SeverityRank(candidate) > utils.SeverityRank(current)
}

func canonicalDetectionIncidentSeverity(observed, notified string) string {
	severity := canonicalDetectionSeverity(observed)
	if detectionSeverityHigher(notified, severity) {
		severity = canonicalDetectionSeverity(notified)
	}
	return severity
}

// detectionNotificationDelivered treats "none" (no channel enabled) like a
// delivery: the incident is recorded and there is nothing left to retry.
func detectionNotificationDelivered(outcome string) bool {
	switch outcome {
	case "sent", "partial", "diverted", "none":
		return true
	default:
		return false
	}
}

func detectionNotificationTerminal(outcome string) bool {
	switch outcome {
	case "sent", "partial", "suppressed", "grouped", "diverted", "none":
		return true
	default:
		return false
	}
}

func applyDetectionEpisodeDecision(incident *IncidentRecord, decision DetectionEpisodeDecision) {
	firstSeen := decision.FirstSeen
	lastSeen := decision.LastSeen
	incident.DetectionFingerprint = decision.Fingerprint
	incident.DetectionEpisodeID = decision.EpisodeID
	incident.OccurrenceCount = decision.OccurrenceCount
	incident.DetectionFirstSeen = &firstSeen
	incident.DetectionLastSeen = &lastSeen
	incident.HighestObservedSeverity = decision.HighestObservedSeverity
	incident.HighestNotifiedSeverity = decision.HighestNotifiedSeverity
	if incident.Content == nil {
		incident.Content = make(map[string]interface{})
	}
	incident.Content["Frequency"] = decision.OccurrenceCount
	severity := canonicalDetectionIncidentSeverity(decision.HighestObservedSeverity, decision.HighestNotifiedSeverity)
	if severity != "" {
		incident.Content["Severity"] = severity
	}
}
