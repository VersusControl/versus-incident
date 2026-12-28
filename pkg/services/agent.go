package services

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// CreateIncidentFromFinding maps an AI SRE finding into the standard
// content map and delegates to CreateIncident so all existing channels
// (Slack, Telegram, MS Teams, Lark, Email, Viber) and the on-call
// workflow trigger with no per-channel changes.
//
// Source identifies the agent + signal source (e.g. "agent:elasticsearch:prod-app").
// Service is the operator-facing service name extracted from the log
// pattern; "_unknown" when no service_pattern matched.
//
// All keys added here are stable and additive — existing template files
// keep working unchanged. Operators who want to surface AI-specific
// detail can reference {{ .Summary }}, {{ .Suggestions }},
// {{ .Confidence }}, {{ .PatternID }}, {{ .Verdict }}.
func CreateIncidentFromFinding(f *core.AIFinding, r core.AgentResult, source, service string) error {
	return createIncidentFromFindingWithLease(f, r, source, service, storage.DefaultDetectionNotificationLease)
}

// CreateIncidentFromFindingContext is CreateIncidentFromFinding under ctx:
// the detection-episode claim, its guard and the send stop when ctx ends.
// A claim that ctx ends returns an error matching ctx's error and leaves no
// episode, incident or notification. Once the notification is sent, its
// completion is still recorded (see detectionCompletionContext).
func CreateIncidentFromFindingContext(ctx context.Context, f *core.AIFinding, r core.AgentResult, source, service string) error {
	return createIncidentFromFindingWithLease(f, r, source, service, storage.DefaultDetectionNotificationLease, ctx)
}

func createIncidentFromFindingWithLease(f *core.AIFinding, r core.AgentResult, source, service string, claimLease time.Duration, contexts ...context.Context) error {
	if f == nil {
		return nil
	}
	if service == "" {
		service = "_unknown"
	}

	// First sample message, if any, becomes Logs/Description so the
	// existing channel templates that key off .Logs or .description
	// render useful context out of the box.
	var firstSample string
	if len(r.SampleSignals) > 0 {
		firstSample = r.SampleSignals[0].Message
	}

	content := map[string]interface{}{
		// AI-supplied
		"AlertName":   f.Title,
		"Summary":     f.Summary,
		"Severity":    f.Severity,
		"Category":    f.Category,
		"Confidence":  f.Confidence,
		"Suggestions": f.Suggestions,

		// Pattern context
		"PatternID":       r.PatternID,
		"PatternTemplate": r.Template,
		"Frequency":       r.Frequency,
		"Baseline":        r.Baseline,
		"Verdict":         r.Verdict.String(),

		// Provenance
		"ServiceName": service,
		"Service":     service, // alias used by some default templates
		"Source":      source,

		// Default-template friendliness
		"Logs":        firstSample,
		"description": f.Summary,

		// "firing" so isResolved returns false → AckURL injected, on-call
		// escalation triggers when configured.
		"Status": "firing",
	}

	// High/critical findings page wherever an on-call provider is set up
	// (see severeDetectionOnCallParams). Lower severities skip on-call even
	// when it is enabled — agent medium/low findings are informational and
	// should not page.
	params := map[string]string{"oncall_enable": "false"}
	switch f.Severity {
	case "critical", "high":
		params = severeDetectionOnCallParams(context.Background())
	}

	agentKind := strings.TrimSpace(r.AgentKind)
	if agentKind == "" {
		agentKind = "detect"
	}
	signalKind := strings.TrimSpace(r.SignalKind)
	if signalKind == "" {
		signalKind = "logs"
	}
	return emitGuardedDetection(r.ClaimGuard, 0, content, storage.DetectionIdentity{
		AgentKind: agentKind, Source: source, Service: service, SignalKind: signalKind, ConditionKey: r.PatternID,
	}, f.Severity, params, "", r.Frequency, r.DetectionEmission, claimLease, contexts...)
}

// severeDetectionOnCallParams is the on-call routing for a critical or high
// detection. On-call has three modes: enabled (every firing incident pages),
// initialized only (providers are set up, and a request opts in with
// oncall_enable=true), and off (no provider at all). A severe detection opts
// in whenever a provider is set up — enabled or initialized only, read from
// the effective config including any runtime override — and leaves on-call
// untouched when it is off, so it never tries to page through a provider that
// does not exist.
func severeDetectionOnCallParams(ctx context.Context) map[string]string {
	if ctx == nil {
		ctx = context.Background()
	}
	if config.GetConfigOrNil() == nil {
		return map[string]string{}
	}
	cfg := config.GetConfigForAlert(ctx, nil)
	if cfg != nil && (cfg.OnCall.Enable || cfg.OnCall.InitializedOnly) {
		return map[string]string{"oncall_enable": "true"}
	}
	return map[string]string{}
}

// detectionNow is the clock of episode occurrences and completions; tests
// move it to place attempts further apart than the quiet period.
var detectionNow = time.Now

// emitDetection is the single episode claim, heartbeat and completion path for detectors.
func emitDetection(content map[string]interface{}, identity storage.DetectionIdentity, severity string, params map[string]string, org string, frequency int, emission *core.DetectionEmissionResult, claimLease time.Duration, contexts ...context.Context) error {
	return emitDetectionQuiet(0, content, identity, severity, params, org, frequency, emission, claimLease, contexts...)
}

// emitDetectionQuiet is emitDetection with the episode's quiet period: an
// occurrence within it of the last joins the same episode and incident.
// Zero keeps the store's default.
func emitDetectionQuiet(quiet time.Duration, content map[string]interface{}, identity storage.DetectionIdentity, severity string, params map[string]string, org string, frequency int, emission *core.DetectionEmissionResult, claimLease time.Duration, contexts ...context.Context) error {
	return emitGuardedDetection(nil, quiet, content, identity, severity, params, org, frequency, emission, claimLease, contexts...)
}

// errUnguardedDetectionStore refuses a guarded emission the store cannot
// fence: without an episode claim there is no write for the guard to run in.
var errUnguardedDetectionStore = errors.New("detection claim guard needs a store that records detection episodes")

// emitGuardedDetection is emitDetectionQuiet with a claim guard. A non-nil
// guard runs inside the episode claim; when it refuses, or when there is
// no claim for it to run in, nothing is notified and the error is returned.
func emitGuardedDetection(guard storage.DetectionClaimGuard, quiet time.Duration, content map[string]interface{}, identity storage.DetectionIdentity, severity string, params map[string]string, org string, frequency int, emission *core.DetectionEmissionResult, claimLease time.Duration, contexts ...context.Context) error {
	ctx := context.Background()
	if len(contexts) > 0 && contexts[0] != nil {
		ctx = contexts[0]
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	episodeStore, episodeCapable := store.(storage.DetectionEpisodeStore)
	if scoped, ok := store.(storage.ScopedDetectionEpisodeStore); ok && org != "" {
		episodeStore, episodeCapable = scopedEpisodeStore{scoped, storage.NormalizeOrgID(org)}, true
	} else if storage.NormalizeOrgID(org) != storage.DefaultOrgID {
		identity.OrgID = storage.NormalizeOrgID(org)
	}
	if !episodeCapable || strings.TrimSpace(identity.ConditionKey) == "" || frequency <= 0 {
		if guard != nil {
			setDetectionEmissionError(emission, errUnguardedDetectionStore)
			return errUnguardedDetectionStore
		}
		if content["AlertKind"] == "kubernetes_issue" {
			return storage.ErrUnsupported
		}
		result := createIncident("", &content, incidentCreateOptions{OrgID: org, Context: ctx}, &params)
		if emission != nil {
			emission.IncidentID = cmp.Or(emission.IncidentID, result.IncidentID)
			emission.NotificationOutcome = detectionNotificationOutcome(result)
			emission.OnCallTriggered = result.OnCallTriggered
		}
		return result.Err
	}
	decision, err := recordDetectionOccurrence(ctx, episodeStore, storage.DetectionOccurrence{
		Identity:  identity,
		Frequency: int64(frequency), Severity: severity, ReceivedAt: detectionNow().UTC(), ClaimLease: claimLease, QuietPeriod: quiet,
		Guard: guard,
	})
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("%w: %w", storage.ErrDetectionClaimInterrupted, err)
	}
	if err != nil {
		// A guarded claim never falls back to an unclaimed send: the guard
		// either refused or could not run.
		if content["AlertKind"] == "kubernetes_issue" || guard != nil {
			setDetectionEmissionError(emission, err)
			return err
		}
		if !errors.Is(err, storage.ErrUnsupported) {
			setDetectionEmissionError(emission, err)
			// The caller's own deadline or cancel is not a store fault.
			if ctx.Err() == nil {
				logBoundedEpisodeError("record", err)
			}
		}
		result := createIncident("", &content, incidentCreateOptions{OrgID: org, Context: ctx}, &params)
		if emission != nil {
			emission.NotificationOutcome = detectionNotificationOutcome(result)
			emission.OnCallTriggered = result.OnCallTriggered
		}
		return result.Err
	}
	setDetectionEmissionDecision(emission, decision)
	content["Frequency"] = decision.OccurrenceCount
	if !decision.NotificationClaimed {
		notifyStatus, err := updateCoalescedDetectionIncident(decision, content)
		if emission != nil {
			emission.NotificationOutcome = "not_applicable"
			emission.CoalescedNotifyStatus = notifyStatus
		}
		return err
	}
	heartbeat := startDetectionClaimHeartbeat(episodeStore, decision, claimLease)

	// On-call pages once per incident. A claim on an incident that already
	// exists leaves on-call alone when the incident records it as started:
	// an escalation, or a retry of a notification whose channels failed
	// after on-call was started. The flag is set only after the on-call
	// provider accepted the page, so an attempt that died before then
	// left it off and its retry pages. Somebody who acknowledged the
	// incident is not paged for it again. Only an escalation needs the
	// answer; an initial claim whose incident cannot be read is sent as
	// before.
	skipOnCall := false
	existing, getErr := store.GetIncident(decision.IncidentID)
	switch {
	case getErr == nil:
		skipOnCall = existing.OnCallTriggered || existing.AckedAt != nil
	case errors.Is(getErr, storage.ErrNotFound):
	case decision.NotificationKind == storage.DetectionNotificationEscalation:
		if emission != nil {
			emission.NotificationOutcome = "failed"
		}
		renewalErr := heartbeat.stop()
		completionErr := completeDetectionNotification(ctx, claimLease, episodeStore, storage.DetectionNotificationCompletion{
			EpisodeID: decision.EpisodeID, ClaimToken: decision.ClaimToken,
			Outcome: "failed", CompletedAt: detectionNow().UTC(),
		})
		return errors.Join(fmt.Errorf("inspect escalation incident: %w", getErr), renewalErr, completionErr)
	}
	result := createIncident("", &content, incidentCreateOptions{
		OrgID:      org,
		Context:    ctx,
		IncidentID: decision.IncidentID,
		Detection:  &decision,
		SkipOnCall: skipOnCall,
	}, &params)
	outcome := detectionNotificationOutcome(result)
	if emission != nil {
		emission.NotificationOutcome = outcome
		emission.OnCallTriggered = result.OnCallTriggered
	}
	renewalErr := heartbeat.stop()
	if renewalErr != nil {
		logBoundedEpisodeError("renew", renewalErr)
	}
	completionErr := completeDetectionNotification(ctx, claimLease, episodeStore, storage.DetectionNotificationCompletion{
		EpisodeID: decision.EpisodeID, ClaimToken: decision.ClaimToken,
		Outcome: outcome, CompletedAt: detectionNow().UTC(),
	})
	if completionErr != nil {
		logBoundedEpisodeError("complete", completionErr)
	}
	if completionErr != nil || errors.Is(renewalErr, storage.ErrDetectionClaimLost) || errors.Is(renewalErr, storage.ErrNotFound) {
		return errors.Join(result.Err, renewalErr, completionErr)
	}
	return result.Err
}

// recordDetectionOccurrence claims under ctx when the store can, and
// otherwise refuses an ended ctx before the store's own call.
func recordDetectionOccurrence(ctx context.Context, store storage.DetectionEpisodeStore, occurrence storage.DetectionOccurrence) (storage.DetectionEpisodeDecision, error) {
	if contextual, ok := store.(storage.DetectionEpisodeContextStore); ok {
		return contextual.RecordDetectionOccurrenceContext(ctx, occurrence)
	}
	if err := ctx.Err(); err != nil {
		return storage.DetectionEpisodeDecision{}, err
	}
	return store.RecordDetectionOccurrence(occurrence)
}

// completeDetectionNotification records how a claimed notification ended.
// It runs under detectionCompletionContext, not ctx itself: a completion the
// caller's deadline cut short would leave the claim to expire, and the
// notification would be sent again.
func completeDetectionNotification(ctx context.Context, claimLease time.Duration, store storage.DetectionEpisodeStore, completion storage.DetectionNotificationCompletion) error {
	ctx, cancel := detectionCompletionContext(ctx, claimLease)
	defer cancel()
	if contextual, ok := store.(storage.DetectionEpisodeContextStore); ok {
		return contextual.CompleteDetectionNotificationContext(ctx, completion)
	}
	return store.CompleteDetectionNotification(completion)
}

// detectionCompletionContext keeps ctx's values but not its end. A caller
// with a deadline still gets a bounded call: the completion has the claim
// lease, the time the claim stays its own. A caller without a deadline waits
// as before.
func detectionCompletionContext(ctx context.Context, claimLease time.Duration) (context.Context, context.CancelFunc) {
	detached := context.WithoutCancel(ctx)
	if _, bounded := ctx.Deadline(); !bounded {
		return detached, func() {}
	}
	if claimLease <= 0 {
		claimLease = storage.DefaultDetectionNotificationLease
	}
	return context.WithTimeout(detached, claimLease)
}

type detectionClaimHeartbeat struct {
	stopOnce sync.Once
	stopCh   chan struct{}
	done     chan error
	err      error
}

func startDetectionClaimHeartbeat(store storage.DetectionEpisodeStore, decision storage.DetectionEpisodeDecision, claimLease time.Duration) *detectionClaimHeartbeat {
	if claimLease <= 0 {
		claimLease = storage.DefaultDetectionNotificationLease
	}
	interval := claimLease / 3
	if interval <= 0 {
		interval = time.Nanosecond
	}
	heartbeat := &detectionClaimHeartbeat{stopCh: make(chan struct{}), done: make(chan error, 1)}
	safego.Go("detection claim renewal", func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		var firstErr error
		for {
			select {
			case <-heartbeat.stopCh:
				heartbeat.done <- firstErr
				return
			case <-ticker.C:
				err := safego.Call("detection claim renewal", func() error {
					return store.RenewDetectionNotificationClaim(storage.DetectionNotificationRenewal{
						EpisodeID: decision.EpisodeID, ClaimToken: decision.ClaimToken,
						ClaimLease: claimLease, RenewedAt: time.Now().UTC(),
					})
				})
				if err == nil {
					continue
				}
				renewalErr := fmt.Errorf("renew detection notification claim: %w", err)
				if firstErr == nil {
					firstErr = renewalErr
				}
				if errors.Is(err, storage.ErrDetectionClaimLost) || errors.Is(err, storage.ErrNotFound) {
					if !errors.Is(firstErr, err) {
						firstErr = errors.Join(firstErr, renewalErr)
					}
					heartbeat.done <- firstErr
					return
				}
			}
		}
	})
	return heartbeat
}

func (heartbeat *detectionClaimHeartbeat) stop() error {
	heartbeat.stopOnce.Do(func() {
		close(heartbeat.stopCh)
		heartbeat.err = <-heartbeat.done
	})
	return heartbeat.err
}

// ContinueDetectionEpisode records normal traffic only when the same condition
// already has an active detection episode. It never opens an episode or claims
// a notification.
func ContinueDetectionEpisode(occurrence storage.DetectionOccurrence) (storage.DetectionEpisodeDecision, error) {
	episodeStore, ok := store.(storage.DetectionEpisodeStore)
	if !ok {
		return storage.DetectionEpisodeDecision{}, storage.ErrUnsupported
	}
	occurrence.ExistingOnly = true
	decision, err := episodeStore.RecordDetectionOccurrence(occurrence)
	if err != nil {
		return storage.DetectionEpisodeDecision{}, err
	}
	return decision, nil
}

func setDetectionEmissionDecision(emission *core.DetectionEmissionResult, decision storage.DetectionEpisodeDecision) {
	if emission == nil {
		return
	}
	emission.Fingerprint = decision.Fingerprint
	emission.EpisodeID = decision.EpisodeID
	emission.IncidentID = decision.IncidentID
	emission.OccurrenceDelta = decision.OccurrenceDelta
	emission.OccurrenceCount = decision.OccurrenceCount
	emission.EpisodeAction = string(decision.Action)
}

func setDetectionEmissionError(emission *core.DetectionEmissionResult, err error) {
	if emission == nil {
		return
	}
	message := utils.SafeErrorText(err)
	if len(message) > 256 {
		message = message[:256]
	}
	emission.EpisodeAction = "episode_error"
	emission.EpisodeError = message
}

// updateCoalescedDetectionIncident merges a coalesced occurrence into the
// episode's incident and returns the delivery status the incident held
// before it: empty when the incident is not stored yet.
func updateCoalescedDetectionIncident(decision storage.DetectionEpisodeDecision, content map[string]interface{}) (string, error) {
	detectionStore, ok := store.(storage.DetectionIncidentStore)
	if !ok {
		return "", storage.ErrUnsupported
	}
	rec, err := store.GetIncident(decision.IncidentID)
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	notifyStatus := rec.NotifyStatus
	merged := make(map[string]interface{}, len(rec.Content)+len(content))
	for key, value := range rec.Content {
		merged[key] = value
	}
	for key, value := range content {
		merged[key] = value
	}
	rec.Content = merged
	rec.Title = ExtractTitle(merged)
	rec.Service = ExtractService(merged)
	applyDetectionDecision(rec, decision)
	rec.NotifyStatus = ""
	return notifyStatus, detectionStore.SaveDetectionIncident(rec)
}

func detectionNotificationOutcome(result incidentCreateResult) string {
	if result.NotifyStatus == "failed" {
		return "failed"
	}
	switch result.Decision.Action {
	case EmitSuppress:
		return "suppressed"
	case EmitDelay:
		return "delayed"
	case EmitGroup:
		return "grouped"
	case EmitDivert:
		if result.Err == nil {
			return "diverted"
		}
	}
	if result.NotifyStatus != "" {
		return result.NotifyStatus
	}
	if result.Err != nil {
		return "failed"
	}
	return "sent"
}

func logBoundedEpisodeError(operation string, err error) {
	message := utils.SafeErrorText(err)
	if len(message) > 256 {
		message = message[:256]
	}
	log.Printf("incident: episode_error operation=%s error=%q", operation, message)
}
