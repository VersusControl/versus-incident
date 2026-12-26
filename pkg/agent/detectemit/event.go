package detectemit

import (
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
)

// DetectEvent is the audit record for a single detect-mode handling
// of a pattern: what was sent to the model, what came back, what the
// final structured finding looked like, and what the worker did with
// it. Surfaced to the UI so operators can validate AI behavior end to
// end.
//
// One DetectEvent is recorded per worker decision — including
// "cached", the "emitted_basic*" templated-alert outcomes, and
// "send_error" — so the log doubles as a debugging aid when alerts
// disappear.
type DetectEvent struct {
	ID        string    `json:"id"`        // 16-byte hex; stable over restarts
	Timestamp time.Time `json:"timestamp"` // worker decision time

	// Pattern context
	Source    string  `json:"source"`
	PatternID string  `json:"pattern_id"`
	Template  string  `json:"template"`
	Service   string  `json:"service,omitempty"`
	Verdict   string  `json:"verdict"` // unknown | spike
	Frequency int     `json:"frequency"`
	Baseline  float64 `json:"baseline"`
	// BaselineStd is the learned standard deviation the spike z-score was
	// computed against (0 when not a spike or no dispersion learned yet).
	// Together with Baseline (the mean) and Score (the z-score) it makes every
	// spike verdict reconstructable from the stored numbers.
	BaselineStd float64 `json:"baseline_std,omitempty"`
	// Score is the spike z-score: how many standard deviations the tick's
	// per-second rate sat above the learned baseline.
	Score float64 `json:"score,omitempty"`
	// Explanation is the detector's own sentence, e.g. "Seen 6 times a second,
	// usually 0.4 times a second (15 times as often), in 3 checks in a row."
	// Records from before that wording hold it as a formula.
	Explanation string   `json:"explanation,omitempty"`
	Samples     []string `json:"samples,omitempty"` // up to 3, redacted
	// RuleSeverity is the operator-declared severity floor carried from the
	// source signals (empty for auto-discovered signals). Persisted so the
	// declared-severity-honoured path is auditable/testable.
	RuleSeverity        string `json:"rule_severity,omitempty"`
	EpisodeID           string `json:"episode_id,omitempty"`
	IncidentID          string `json:"incident_id,omitempty"`
	OccurrenceDelta     int64  `json:"occurrence_delta,omitempty"`
	OccurrenceCount     int64  `json:"occurrence_count,omitempty"`
	EpisodeAction       string `json:"episode_action,omitempty"`
	NotificationOutcome string `json:"notification_outcome,omitempty"`
	EpisodeError        string `json:"episode_error,omitempty"`

	// AI call (empty when the model was not invoked — cached and the
	// "emitted_basic*" templated-alert outcomes carry no model call;
	// Model is "heuristic" for the deterministic templated alerts).
	Model       string `json:"model,omitempty"`
	UserPrompt  string `json:"user_prompt,omitempty"`
	RawResponse string `json:"raw_response,omitempty"`
	DurationMs  int64  `json:"duration_ms,omitempty"`

	// Final structured finding (nil when no finding was produced).
	Finding *core.AIFinding `json:"finding,omitempty"`

	// Outcome label — see Worker.emitDetect: emitted | cached |
	// emitted_basic | emitted_basic_quota | emitted_basic_error |
	// send_error.
	Outcome string `json:"outcome"`
	// Error message when Outcome is emitted_basic_error / send_error.
	Error string `json:"error,omitempty"`
}

// StampEmission copies the episode and notification result onto the audit
// record. A nil emission changes nothing.
func (event *DetectEvent) StampEmission(emission *core.DetectionEmissionResult) {
	if emission != nil {
		event.EpisodeID = emission.EpisodeID
		event.IncidentID = emission.IncidentID
		event.OccurrenceDelta = emission.OccurrenceDelta
		event.OccurrenceCount = emission.OccurrenceCount
		event.EpisodeAction = emission.EpisodeAction
		event.NotificationOutcome = emission.NotificationOutcome
		event.EpisodeError = emission.EpisodeError
	}
}
