package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/pkg/utils"
	"github.com/google/uuid"

	m "github.com/VersusControl/versus-incident/pkg/models"
)

type incidentCreateOptions struct {
	Context    context.Context
	OrgID      string
	IncidentID string
	Detection  *storage.DetectionEpisodeDecision
	SkipOnCall bool
}

type incidentCreateResult struct {
	IncidentID   string
	Decision     EmitDecision
	Stored       bool
	NotifyStatus string
	NotifyError  string
	OnCallError  string
	// RoutingNotice says that a parameter asked for a target that
	// can't be used.
	RoutingNotice string
	// OnCallTriggered reports that the on-call workflow accepted this
	// incident for escalation.
	OnCallTriggered bool
	Err             error
}

// createIncident stores an incident Versus found itself and sends it the way
// IngestIncidents sends inbound alerts. It returns with the result, or after
// answerWithin with what is known by then.
func createIncident(teamID string, content *map[string]interface{}, options incidentCreateOptions, params ...*map[string]string) incidentCreateResult {
	result := incidentCreateResult{}
	ctx := options.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if options.OrgID != "" {
		ctx = tenancy.WithOrgScope(ctx, tenancy.NewOrgScope(options.OrgID))
	}
	if err := ctx.Err(); err != nil {
		result.Err = err
		return result
	}
	// Where it goes is resolved for this incident with runtime override, YAML
	// and default precedence, on a clone of the config.
	var p *map[string]string
	if len(params) > 0 {
		p = params[0]
	}
	known := config.AlertSettingsKnown()
	resolve := sync.OnceValues(func() (*config.Config, string) { return config.ResolveForAlert(ctx, p) })

	// Emit interception — the alert-fatigue choke point. It runs before any
	// provider is built, and only one that wants the targets needs the config. A nil
	// interceptor (community mode) or a panic fails open to EmitProceed, so an
	// untouched OSS binary pages exactly as before. EmitSuppress/Group/Delay
	// mean "do not page the primary channels" — the wrapper has already
	// recorded the finding in its own store; OSS records nothing extra and
	// returns without error. EmitDivert restricts the fan-out to the named
	// channels below.
	attempt := EmitAttempt{Content: *content, TeamID: teamID}
	if wantsTargets(emitInterceptor()) {
		cfg, _ := resolve()
		attempt.Targets = emitTargets(cfg)
	}
	decision := resolveEmitDecision(attempt)
	result.Decision = decision
	switch decision.Action {
	case EmitSuppress, EmitGroup:
		if options.Detection != nil && store != nil {
			persistTerminalDetectionIncident(&result, teamID, *content, options, decision)
		}
		return result
	case EmitDelay:
		return result
	case EmitDivert:
		if decision.DeliveryHandled && options.Detection != nil {
			result.Err = utils.SafeError(decision.DeliveryError)
			if store != nil {
				persistTerminalDetectionIncident(&result, teamID, *content, options, decision)
			}
			return result
		}
	}

	cfg, notice := resolve()
	result.RoutingNotice = notice

	hint := sourceHint(params...)
	draft := draftIncident(teamID, *content, cfg, notice, options.IncidentID, options.SkipOnCall)
	result.IncidentID = draft.incident.ID
	// EmitDivert restricts the channels to the interceptor's; every other
	// verdict keeps all of them. The rest is the same for both.
	d := alertSends.newDelivery(cfg, applyEmitRouting(decision, alertSends.channelsOf(context.Background(), cfg)), draft, !options.SkipOnCall)
	d.saved, d.params, d.routing, d.notice, d.teamID = store, p, config.RoutingParams(ctx, p), notice, teamID
	d.orgID, d.share, d.onResult, d.factBytes = storage.NormalizeOrgID(options.OrgID), findingShare, decision.OnResult, decision.factBytes
	d.mayMissChannels(known, decision)
	d.autoResolve = shouldAutoResolveWebhook(draft.resolved, resolveSource(*content, hint), alertSends.readIntakeSettings(store))
	d.setCost(alertCost(draft.content, 1))
	if options.Detection != nil {
		d.deliveryID = options.Detection.DeliveryID()
	}

	rec, exists := buildIncidentRecord(draft.incident, cfg, draft.content, draft.resolved, hint), false
	rec.OrgID = d.orgID
	if options.Detection != nil {
		if store != nil {
			if existing, err := store.GetIncident(rec.ID); err == nil {
				exists = true
				rec = withNewContent(existing, draft.content, hint)
			}
		}
		applyDetectionDecision(rec, *options.Detection)
	}
	if !options.SkipOnCall {
		// On-call is recorded as started only once it is.
		rec.OnCallTriggered = false
	}
	if rec.Resolved {
		d.onCall = false
	}
	if rec.DetectionLastSeen != nil {
		at := *rec.DetectionLastSeen
		d.seenAt = &at
	}
	d.takePlaces(rec)
	withDeliveryID(draft.incident, d.deliveryID)

	err := errNoStorage
	if store != nil {
		err = saveFinding(d, rec, exists, options.Detection != nil)
	}
	if err != nil && store != nil && utils.IsKubernetesIssueIncident(draft.content) {
		// Its claim is retried, and with it the incident.
		alertSends.refuseAll([]*alertDelivery{d}, errNotAccepted)
		result.Err = fmt.Errorf("persist detection incident: %w: %w", storage.ErrIncidentNotStored, err)
		return result
	}
	d.stores(err)
	d.failShelved()
	if err == nil && d.waitsForAck() {
		core.GetOnCallWorkflow().MarkWaiting([]string{d.id}, d.pageIn)
	}
	alertSends.start(d)
	d.await(ctx)

	outcome := d.outcome()
	result.Stored = outcome.Stored
	if store != nil {
		result.NotifyStatus, result.NotifyError = outcome.NotifyStatus, outcome.NotifyError
	}
	result.OnCallError = outcome.OnCallError
	result.OnCallTriggered, result.Err = d.findingResult()
	return result
}

// findingShare is the source of the incidents Versus found itself.
const findingShare = "versus"

// withNewContent merges a later notification into the incident that exists.
func withNewContent(rec *storage.IncidentRecord, content map[string]interface{}, hint string) *storage.IncidentRecord {
	merged := make(map[string]interface{}, len(rec.Content)+len(content))
	for key, value := range rec.Content {
		merged[key] = value
	}
	for key, value := range content {
		merged[key] = value
	}
	rec.Title, rec.Service, rec.Source = ExtractTitle(content), ExtractService(content), resolveSource(content, hint)
	rec.Content = merged
	return rec
}

// saveFinding stores the incident with what is to be done for it.
func saveFinding(d *alertDelivery, rec *storage.IncidentRecord, exists, detection bool) error {
	_, resumable := store.(storage.PendingDeliveryStore)
	if resumable && !exists {
		if err := alertSends.saveDeliveries(store, storeLimit.get(), []*alertDelivery{d}); !errors.Is(err, storage.ErrIncidentExists) {
			return err
		}
	}
	saved := *rec
	if err := alertSends.storage.doIn(workCalls, storeLimit.get(), func(context.Context) error { return saveIncidentRecord(&saved, detection) }); err != nil {
		return err
	}
	if !resumable {
		return nil
	}
	// The first notification may not be finished, so this one has its own name.
	d.key = d.id + "/" + uuid.NewString()
	pending := store.(storage.PendingDeliveryStore)
	add := func() error {
		left := d.leftToSave()
		if left == nil {
			return nil
		}
		err := alertSends.storage.doIn(workCalls, storeLimit.get(), func(ctx context.Context) error {
			return pending.AddIncidents(ctx, nil, []*storage.PendingDelivery{left}, alertSends.hold())
		})
		if err == nil {
			d.pending = pending
		}
		return err
	}
	err := add()
	if errors.Is(err, storage.ErrDeliveryExists) {
		// An earlier notification still waits to page, and one page is enough.
		d.onCall = false
		err = add()
	}
	if errors.Is(err, storage.ErrUnsupported) {
		return nil
	}
	return err
}

// await returns when the delivery has its result. When the storage has the
// delivery it returns earlier too: with ctx, when Versus stops, and after
// answerWithin. The rest then goes on without the caller.
func (d *alertDelivery) await(ctx context.Context) {
	if d.pendingStore() == nil {
		select {
		case <-d.finished:
		case <-alertSends.stopping:
		}
		return
	}
	limit := time.NewTimer(answerWithin)
	defer limit.Stop()
	select {
	case <-d.finished:
	case <-limit.C:
	case <-ctx.Done():
	case <-alertSends.stopping:
	}
}

// findingResult is what the agent learns: whether on-call was started, and what
// failed so far.
func (d *alertDelivery) findingResult() (onCallStarted bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var failed []error
	for i, channel := range d.channels {
		if d.states[i].err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", channel, d.states[i].err))
		}
	}
	if d.refused != nil {
		failed = append(failed, d.refused)
	}
	if d.page.err != nil {
		failed = append(failed, fmt.Errorf("oncall: %w", d.page.err))
	}
	return d.onCall && !d.acked && d.page.err == nil && (d.waits || d.page.done), errors.Join(failed...)
}

// incidentDraft is an alert turned into an incident that is not stored yet.
type incidentDraft struct {
	incident *m.Incident
	// content is what is stored: the alert, its AckURL, and a notice when it
	// asked for a target that can't be used.
	content  map[string]interface{}
	resolved bool
}

// draftIncident gives an alert its incident ID and, when on-call will wait for
// an acknowledgement, the link for it. id names an incident that exists
// already; empty makes a new one.
//
// A webhook incident that is resolved on intake gets the same treatment as any
// other: it runs the FULL normal unresolved flow (AckURL, persist, fan out,
// start on-call escalation) and is stamped resolved after that. That is
// default ON and operator-toggleable, and scoped STRICTLY to the webhook
// origin (durable source == "webhook"), so SNS/SQS transports and agent-emitted
// incidents are never auto-resolved.
func draftIncident(teamID string, content map[string]interface{}, cfg *config.Config, routingNotice, id string, skipOnCall bool) incidentDraft {
	draft := incidentDraft{resolved: isResolved(content), content: make(map[string]interface{}, len(content)+1)}
	for key, value := range content {
		draft.content[key] = value
	}
	if routingNotice != "" {
		draft.content["RoutingNotice"] = routingNotice
	}
	// Only Versus makes the acknowledge link. A sender could lead people elsewhere.
	if _, set := draft.content["AckURL"]; set {
		delete(draft.content, "AckURL")
		content = draft.content
	}
	draft.incident = m.NewIncident(teamID, &content, draft.resolved)
	if id != "" {
		draft.incident.ID = id
	}

	// The ack link only has value until on-call escalates, so its lifetime is
	// the effective on-call acknowledgment wait window for THIS incident
	// (cfg.OnCall.WaitMinutes already reflects any oncall_wait_minutes override
	// applied during config resolution). When that window is zero on-call
	// triggers immediately, so an ack can never forestall escalation — a
	// dead/instantly-expired link is worse than none, so we emit no AckURL.
	// The same goes for a link made while the shared signing key is missing.
	if !draft.resolved && !ackKeyMissing.Load() && cfg.OnCall.Enable && !skipOnCall && cfg.OnCall.WaitMinutes > 0 && (!utils.IsKubernetesIssueIncident(content) || cfg.PublicHost != "") {
		ttl := time.Duration(cfg.OnCall.WaitMinutes) * time.Minute
		draft.content["AckURL"] = AckURL(cfg, draft.incident.ID, ttl)
		draft.incident.Content = &draft.content
	}
	return draft
}

func saveIncidentRecord(rec *storage.IncidentRecord, detection bool) error {
	if detection {
		if detectionStore, ok := store.(storage.DetectionIncidentStore); ok {
			return detectionStore.SaveDetectionIncident(rec)
		}
	}
	return store.SaveIncident(rec)
}

func persistTerminalDetectionIncident(result *incidentCreateResult, teamID string, content map[string]interface{}, options incidentCreateOptions, decision EmitDecision) {
	rec, err := buildHandledDetectionIncident(teamID, content, options, decision)
	if err != nil {
		result.NotifyStatus = "failed"
		result.Err = errors.Join(result.Err, err)
		return
	}
	result.IncidentID = rec.ID
	result.NotifyStatus = rec.NotifyStatus
	if err := saveIncidentRecord(rec, true); err != nil {
		result.NotifyStatus = "failed"
		result.Err = errors.Join(result.Err, err)
	}
}

func buildHandledDetectionIncident(teamID string, content map[string]interface{}, options incidentCreateOptions, decision EmitDecision) (*storage.IncidentRecord, error) {
	contentClone := make(map[string]interface{}, len(content))
	for key, value := range content {
		contentClone[key] = value
	}
	notifyStatus := "diverted"
	switch decision.Action {
	case EmitSuppress:
		notifyStatus = "suppressed"
	case EmitGroup:
		notifyStatus = "grouped"
	}
	notifyError := ""
	if decision.DeliveryError != nil {
		notifyStatus = "failed"
		notifyError = utils.SafeErrorText(decision.DeliveryError)
	}
	rec, err := store.GetIncident(options.IncidentID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	if rec == nil {
		rec = &storage.IncidentRecord{
			ID: options.IncidentID, OrgID: storage.NormalizeOrgID(options.OrgID), TeamID: teamID,
			Origin: storage.OriginAIDetect, CreatedAt: time.Now().UTC(),
			Content: make(map[string]interface{}),
		}
	}
	if rec.Content == nil {
		rec.Content = make(map[string]interface{})
	}
	for key, value := range contentClone {
		rec.Content[key] = value
	}
	rec.Title = ExtractTitle(rec.Content)
	rec.Service = ExtractService(rec.Content)
	rec.Source = resolveSource(rec.Content, "")
	rec.NotifyStatus = notifyStatus
	rec.NotifyError = notifyError
	applyDetectionDecision(rec, *options.Detection)
	return rec, nil
}

func applyDetectionDecision(rec *storage.IncidentRecord, decision storage.DetectionEpisodeDecision) {
	firstSeen := decision.FirstSeen.UTC()
	lastSeen := decision.LastSeen.UTC()
	rec.DetectionFingerprint = decision.Fingerprint
	rec.DetectionEpisodeID = decision.EpisodeID
	rec.OccurrenceCount = decision.OccurrenceCount
	rec.DetectionFirstSeen = &firstSeen
	rec.DetectionLastSeen = &lastSeen
	rec.HighestObservedSeverity = decision.HighestObservedSeverity
	if decision.HighestNotifiedSeverity != "" {
		rec.HighestNotifiedSeverity = decision.HighestNotifiedSeverity
	}
	if rec.Content == nil {
		rec.Content = make(map[string]interface{})
	}
	rec.Content["Frequency"] = decision.OccurrenceCount
	severity := utils.NormalizeSeverity(decision.HighestObservedSeverity)
	if utils.SeverityRank(decision.HighestNotifiedSeverity) > utils.SeverityRank(severity) {
		severity = utils.NormalizeSeverity(decision.HighestNotifiedSeverity)
	}
	if severity != "" {
		rec.Content["Severity"] = severity
	}
}

// buildIncidentRecord copies the alert into a durable IncidentRecord.
// ChannelsEnabled snapshots the channels configured at fire time;
// ChannelsNotified stays empty here and is filled in after the
// fan-out so it reflects channels that ACTUALLY succeeded.
// OnCallTriggered starts off and is set once the on-call workflow
// accepts the page. hint is the ingress
// source hint ("sns"/"sqs"/...) supplied by the calling adapter; it is
// ignored for agent-originated incidents, which carry their own Source.
func buildIncidentRecord(incident *m.Incident, cfg *config.Config, content map[string]interface{}, resolved bool, hint string) *storage.IncidentRecord {
	// Origin is the coarse classifier the UI uses to separate the
	// AI-detected feed from the inbound-alert firehose. Agent-originated
	// incidents (built by CreateIncidentFromFinding) classify as
	// OriginAIDetect; every ingress path — the public webhook plus the
	// SNS/SQS hints — classifies as OriginWebhook.
	origin := storage.OriginWebhook
	if utils.IsAgentIncident(content) {
		origin = storage.OriginAIDetect
	}
	rec := &storage.IncidentRecord{
		ID:              incident.ID,
		OrgID:           storage.DefaultOrgID,
		TeamID:          incident.TeamID,
		Title:           ExtractTitle(content),
		Service:         ExtractService(content),
		Source:          resolveSource(content, hint),
		Origin:          origin,
		Resolved:        resolved,
		ChannelsEnabled: enabledChannels(cfg),
		CreatedAt:       time.Now().UTC(),
		Content:         content,
	}
	return rec
}

// sourceHintKey is the reserved params key used by ingress adapters
// (SNS, SQS) to tell buildIncidentRecord which transport delivered the
// alert. It is NOT a config-overwrite key: GetConfigWitParamsOverwrite
// ignores it. The public HTTP webhook strips any caller-supplied value
// so it cannot be spoofed via query string.
const sourceHintKey = "incident_source"

// sourceHint extracts the ingress source hint from the optional params
// overwrite map. Empty when no hint was supplied.
func sourceHint(params ...*map[string]string) string {
	if len(params) == 0 || params[0] == nil {
		return ""
	}
	return strings.TrimSpace((*params[0])[sourceHintKey])
}

// webhookSource is the durable Source label resolveSource assigns to the plain
// public-webhook intake path (no transport hint, not agent-emitted). The
// webhook auto-resolve gate keys on it, so only true webhook-origin incidents
// are affected — SNS/SQS transports and agent emits carry a different Source.
const webhookSource = "webhook"

// resolveSource decides the durable Source label for an incident.
// Agent-originated incidents are self-describing: they carry a Source
// like "agent:elasticsearch:prod-app" in their content, so that value
// wins. Otherwise the ingress hint ("sns"/"sqs") is used, falling back
// to "webhook" for the standard webhook path.
//
// The content lookup goes through the shared extraction — the same accessor the
// dedup fingerprint's source component reads — so the durable column and the
// fingerprint can never resolve one payload's source two different ways.
func resolveSource(content map[string]interface{}, hint string) string {
	if utils.IsAgentIncident(content) {
		if s := utils.ExtractSource(content); s != "" {
			return s
		}
		return "agent"
	}
	if hint != "" {
		return hint
	}
	return webhookSource
}

// shouldAutoResolveWebhook decides whether an incident should be auto-resolved
// on intake: it must have arrived via the PUBLIC webhook (durable source ==
// "webhook"), must NOT already be resolved by its payload, and the operator
// must have the auto-resolve toggle enabled. It is the single decision point
// that keeps SNS/SQS transports and agent-emitted incidents (whose source is
// never "webhook") out of the auto-resolve path.
func shouldAutoResolveWebhook(alreadyResolved bool, source string, settings IntakeSettings) bool {
	if alreadyResolved {
		return false
	}
	if !settings.AutoResolveWebhook {
		return false
	}
	return source == webhookSource
}

// enabledChannels returns the names of every alert channel currently
// enabled in cfg. Order is stable for snapshot diffs.
func enabledChannels(cfg *config.Config) []string {
	var out []string
	if cfg.Alert.Slack.Enable {
		out = append(out, "slack")
	}
	if cfg.Alert.Telegram.Enable {
		out = append(out, "telegram")
	}
	if cfg.Alert.Viber.Enable {
		out = append(out, "viber")
	}
	if cfg.Alert.Email.Enable {
		out = append(out, "email")
	}
	if cfg.Alert.MSTeams.Enable {
		out = append(out, "msteams")
	}
	if cfg.Alert.Lark.Enable {
		out = append(out, "lark")
	}
	return out
}

// isResolved reports whether the sender says that the problem is over. Such an
// alert starts no on-call page.
func isResolved(content map[string]interface{}) bool {
	return utils.ReadAlertState(content) == utils.AlertOver
}
