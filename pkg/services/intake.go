package services

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VersusControl/versus-incident/pkg/common"
	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// answerWithin is how long a sender waits for its alerts to be sent. It is
// longer than a channel may take by default and shorter than the 15 seconds
// some senders wait before they send the alert again.
var answerWithin = 12 * time.Second

// IntakeOutcome is what an inbound alert produced. Stored reports whether the
// incident record was written. NotifyStatus and NotifyError carry the channel
// fan-out result ("sent", "partial", "failed", "none", or "pending" while the
// alert is still being sent), and OnCallError the escalation failure, all of
// which are also persisted on the incident.
type IntakeOutcome struct {
	IncidentID   string
	Stored       bool
	NotifyStatus string
	NotifyError  string
	OnCallError  string
	// RoutingNotice says that a parameter asked for a target that
	// can't be used. It is on the incident as well.
	RoutingNotice string
	// Err is set when the alert was neither stored nor finished, so the sender
	// has to send it again. It is ErrNoRoom when Versus had no room for it.
	Err error
}

// ErrNoRoom refuses an alert when too many others wait to be sent.
var ErrNoRoom = errors.New("Too many alerts wait to be sent. Send this one again in a moment")

// These are an ErrNoRoom with another reason than how many alerts wait.
const (
	errNoMemory  noRoom = "Versus has no memory left for more waiting alerts. Send this one again in a moment"
	errTooFast   noRoom = "Versus can't store alerts as fast as they arrive. Send this one again in a moment"
	errNotStored noRoom = "Too many alerts wait to be sent, and this one could not be stored to wait for its turn. Send it again in a moment"
)

type noRoom string

func (e noRoom) Error() string { return string(e) }

func (noRoom) Is(target error) bool { return target == ErrNoRoom }

var errNotAccepted = errors.New("The alert could not be stored, and it was not sent in time. Send it again")

// CreateIncident ingests one inbound alert. It returns an error only when the
// incident could not be recorded: once the record is stored, a channel or
// on-call failure is written onto the incident instead of being returned, so a
// sender that retries on error never turns one alert into many incidents.
func CreateIncident(teamID string, content *map[string]interface{}, params ...*map[string]string) error {
	return IngestIncident(teamID, content, params...).Err
}

// IngestIncident is CreateIncident with the full outcome, for intake
// endpoints that report the delivery result to the sender.
func IngestIncident(teamID string, content *map[string]interface{}, params ...*map[string]string) IntakeOutcome {
	var overwrite *map[string]string
	if len(params) > 0 {
		overwrite = params[0]
	}
	return IngestIncidents(teamID, []map[string]interface{}{*content}, overwrite, nil)[0]
}

// IngestIncidents stores the alerts of one request, sends them, and reports
// each. It returns when all are sent and after answerWithin at the latest;
// alerts that are not sent by then have the status "pending" and are sent in
// the background.
//
// It takes the alerts out of contents. stored, when not nil, is called once
// they are saved: from then on this package counts the memory they use.
func IngestIncidents(teamID string, contents []map[string]interface{}, params *map[string]string, stored func()) []IntakeOutcome {
	return IngestIncidentsFrom("", teamID, contents, params, stored)
}

// readLimit bounds what happens before the alerts of a request are stored:
// reading settings, and asking whether to hold an alert back.
const readLimit = 4 * time.Second

// IngestIncidentsFrom is IngestIncidents for a known source, such as the address
// of the sender. Sources take turns, so one that sends a flood does not keep the
// alerts of another waiting.
func IngestIncidentsFrom(source, teamID string, contents []map[string]interface{}, params *map[string]string, stored func()) []IntakeOutcome {
	return alertSends.ingest(store, source, teamID, contents, params, stored)
}

func (s *alertSender) ingest(saved storage.Provider, source, teamID string, contents []map[string]interface{}, params *map[string]string, stored func()) []IntakeOutcome {
	answer := time.NewTimer(answerWithin)
	defer answer.Stop()

	outcomes := make([]IntakeOutcome, len(contents))
	deliveries := make([]*alertDelivery, len(contents))
	// Whatever stops this early gives back what the alerts hold.
	handedOver := false
	defer func() {
		if !handedOver {
			s.refuseAll(deliveries, errNotAccepted)
		}
	}()
	request := &intakeRequest{sender: s, saved: saved, params: params, share: shareOf(source), alerts: len(contents), readUntil: time.Now().Add(readLimit)}
	request.settings = s.readIntakeSettings(saved)
	for i, content := range contents {
		if content == nil {
			outcomes[i].Err = errNotAccepted
			continue
		}
		if err := safego.Call("incident: reading an alert", func() (err error) {
			deliveries[i], err = request.prepare(teamID, content)
			return err
		}); err != nil {
			outcomes[i].Err = errNotAccepted
		}
		contents[i] = nil
	}
	ready := request.store(deliveries)
	if stored != nil {
		stored()
	}
	for _, delivery := range ready {
		s.start(delivery)
	}
	handedOver = true

	waiting := true
	for i, delivery := range deliveries {
		if delivery == nil {
			continue
		}
		if waiting {
			select {
			case <-delivery.finished:
			case <-answer.C:
				waiting = false
			case <-s.stopping:
				waiting = false
			}
		}
		outcomes[i] = delivery.answer()
	}
	return outcomes
}

// shareOf names a source without giving it away: it is stored with the alert.
// All processes of a deployment give it the same name, made with the key they
// share for acknowledge links. Until that can be read, one uses its own.
func shareOf(source string) string {
	if source == "" {
		return ""
	}
	key := AckSigningKey()
	if len(key) == 0 {
		key = ownShareKey()
	}
	name := hmac.New(sha256.New, key)
	_, _ = name.Write([]byte("source of an alert: " + source))
	return strconv.FormatUint(binary.BigEndian.Uint64(name.Sum(nil)), 36)
}

var ownShareKey = sync.OnceValue(func() []byte {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return key
})

var (
	lastSettings atomic.Pointer[IntakeSettings]
	// settingsLimit is how long an alert waits for the settings.
	settingsLimit = time.Second
)

// readIntakeSettings reads the settings, or uses the last ones when they can't
// be read. When none are known, nothing is resolved automatically: an incident
// that stays open does less harm than one nobody sees.
func (s *alertSender) readIntakeSettings(saved storage.Provider) IntakeSettings {
	if saved == nil {
		return DefaultIntakeSettings()
	}
	limit := settingsLimit
	if s.storage.isDown() {
		limit = 0
	}
	settings, err := stored(&s.asides, limit, func(context.Context) (IntakeSettings, error) {
		return LoadIntakeSettings(saved)
	})
	if err == nil {
		lastSettings.Store(&settings)
		deliveryWarnings.Clear("settings", "incident: the intake settings can be read again")
		return settings
	}
	last := lastSettings.Load()
	if last == nil {
		deliveryWarnings.Fail(slog.LevelWarn, "settings", "unknown", "incident: the intake settings can't be read, so alerts are not resolved automatically until they can; check the storage: %s", utils.SafeErrorText(err))
		return IntakeSettings{}
	}
	return *last
}

// intakeRequest is what the alerts of one request share while they are stored.
type intakeRequest struct {
	sender   *alertSender
	saved    storage.Provider
	params   *map[string]string
	settings IntakeSettings
	share    string
	alerts   int
	// readUntil is when an alert stops waiting for whether it is held back.
	readUntil time.Time

	built     bool
	known     bool // whether the channel settings could be read
	cfg       *config.Config
	providers []core.AlertProvider
	notice    string
	routing   map[string]string
}

// channelTargets are the recipients a channel sends to under cfg, which has the
// parameters of the request applied. Requests that end up at the same
// recipient have the same one here, whatever they asked for.
func channelTargets(cfg *config.AlertConfig, channel string) []string {
	switch channel {
	case "slack":
		return []string{cfg.Slack.ChannelID}
	case "telegram":
		return []string{cfg.Telegram.ChatID}
	case "viber":
		if cfg.Viber.SendsToUser() {
			return []string{cfg.Viber.UserID}
		}
		return []string{cfg.Viber.ChannelID}
	case "email":
		// Each address counts, so one that does not answer has the same limit
		// in every combination with others.
		var addresses []string
		for _, address := range strings.Split(cfg.Email.To, ",") {
			address = strings.ToLower(strings.TrimSpace(address))
			if address != "" && !slices.Contains(addresses, address) {
				addresses = append(addresses, address)
			}
		}
		return addresses
	case "msteams":
		return []string{cfg.MSTeams.PowerAutomateURL}
	case "lark":
		return []string{cfg.Lark.WebhookURL}
	}
	return []string{""}
}

// onCallTarget is the same for on-call, where one provider is in use.
func onCallTarget(cfg *config.OnCallConfig) []string {
	switch cfg.Provider {
	case "pagerduty":
		return []string{cfg.PagerDuty.RoutingKey}
	case "servicenow":
		return []string{cfg.ServiceNow.InstanceURL}
	case "incident_io":
		return []string{cfg.Incidentio.AlertSourceConfigID}
	}
	return []string{cfg.AwsIncidentManager.ResponsePlanArn}
}

// buildChannels resolves the config for the alerts of a request, with
// runtime-override → YAML → default precedence, on a per-request clone (never
// mutating global config). It runs for every request, so a runtime channel
// change takes effect on the next one with no restart.
//
// A channel with incomplete settings is among the providers and fails each send
// with the reason, so the others still get the alert.
func (s *alertSender) buildChannels(params *map[string]string) (cfg *config.Config, providers []core.AlertProvider, notice string) {
	ctx := context.Background()
	cfg, notice = config.ResolveForAlert(ctx, params)
	return cfg, s.channelsOf(ctx, cfg), notice
}

func channelsOf(ctx context.Context, cfg *config.Config) []core.AlertProvider {
	factory := common.NewAlertProviderFactory(cfg)
	factory.SetContext(ctx)
	return factory.AllProviders()
}

// decide asks whether to hold an alert back. An answer that does not come in
// time lets the alert through; the interceptor still hears what became of it.
func (r *intakeRequest) decide(teamID string, content map[string]interface{}) EmitDecision {
	interceptor := emitInterceptor()
	if interceptor == nil {
		return EmitDecision{Action: EmitProceed}
	}
	attempt := EmitAttempt{Content: content, TeamID: teamID}
	if wantsTargets(interceptor) {
		attempt.Targets = emitTargets(r.cfg)
	}
	late := &lateAnswer{results: &r.sender.results}
	decision, err := stored(&r.sender.asides, time.Until(r.readUntil), func(context.Context) (decision EmitDecision, _ error) {
		if late.ask() {
			decision = resolveEmitDecision(attempt)
			late.answer(decision)
		}
		return decision, nil
	})
	if err == nil {
		return decision
	}
	if late.abandon() {
		return EmitDecision{Action: EmitProceed, OnResult: late.sent}
	}
	// The time for all questions of the request is up, or there are too many.
	observer, ok := interceptor.(EmitUnaskedObserver)
	if !ok {
		return EmitDecision{Action: EmitProceed}
	}
	facts := factsOf(attempt, time.Now())
	return EmitDecision{Action: EmitProceed, factBytes: facts.bytes(), OnResult: func(result EmitResult) { observer.SentWithoutAsking(facts, result) }}
}

// prepare turns one alert into a delivery. It returns nil without an error for
// an alert that an interceptor held back.
func (r *intakeRequest) prepare(teamID string, content map[string]interface{}) (*alertDelivery, error) {
	validText(content)
	if !r.built {
		r.known = config.AlertSettingsKnown()
		r.cfg, r.providers, r.notice = r.sender.buildChannels(r.params)
		r.routing = config.RoutingParams(context.Background(), r.params)
		r.built = true
	}
	decision := r.decide(teamID, content)
	switch decision.Action {
	case EmitSuppress, EmitGroup, EmitDelay:
		return nil, nil
	}
	hint := sourceHint(r.params)
	draft := draftIncident(teamID, content, r.cfg, r.notice, "", false)
	d := r.sender.newDelivery(r.cfg, applyEmitRouting(decision, r.providers), draft, !draft.resolved)
	d.saved, d.params, d.routing, d.notice, d.share = r.saved, r.params, r.routing, r.notice, r.share
	d.teamID, d.onResult, d.factBytes = teamID, decision.OnResult, decision.factBytes
	d.mayMissChannels(r.known, decision)
	d.autoResolve = shouldAutoResolveWebhook(draft.resolved, resolveSource(content, hint), r.settings)
	d.setCost(alertCost(draft.content, r.alerts))
	d.record = buildIncidentRecord(draft.incident, r.cfg, draft.content, draft.resolved, hint)
	return d, nil
}

// onCallWaitUnit is the unit of OnCallConfig.WaitMinutes. Tests shorten it.
var onCallWaitUnit = time.Minute

// newDelivery is a delivery of an incident to providers, with a page when page
// is set and on-call is on.
func (s *alertSender) newDelivery(cfg *config.Config, providers []core.AlertProvider, draft incidentDraft, page bool) *alertDelivery {
	d := &alertDelivery{
		sender: s, id: draft.incident.ID, key: draft.incident.ID, accepted: time.Now(), pageFrom: time.Now(), orgID: storage.DefaultOrgID, resolved: draft.resolved,
		onCall: page && cfg.OnCall.Enable && onCallReady(draft.incident.ID), onCallTargets: onCallTarget(&cfg.OnCall),
		incident: draft.incident, providers: providers, finished: make(chan struct{}), recording: make(chan struct{}, 1),
		// Alerts that wait behind a channel that does not answer page after
		// the time one send may take.
		pageIn: cfg.Alert.SendLimit() + 2*time.Second,
	}
	if d.onCall && !core.GetOnCallWorkflow().HasProvider() {
		d.page.finish(core.ErrNoProvider) // no use in waiting for it
	}
	if cfg.OnCall.WaitMinutes > 0 {
		d.waits, d.pageIn = true, time.Duration(cfg.OnCall.WaitMinutes)*onCallWaitUnit
	}
	for _, provider := range providers {
		d.addChannel(provider.Name(), channelTargets(&cfg.Alert, provider.Name()))
	}
	return d
}

// takePlaces asks every channel for a place in its queue and puts what is known
// of the result onto record. Where there is none, the alert waits in the
// storage.
func (d *alertDelivery) takePlaces(record *storage.IncidentRecord) {
	for i, channel := range d.channels {
		if d.sender.lane(channel).reserve(d.queueName(), d.accepted) {
			d.places = append(d.places, i)
		} else {
			d.states[i].shelved = true
		}
	}
	d.record = record
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	d.resultLocked().Apply(record)
}

// store saves the alerts and returns those to send. An alert that can't be
// saved is sent all the same, and saving it is tried again meanwhile. When there
// is no room for one of them, all are refused, so a sender that tries again
// repeats nothing.
func (r *intakeRequest) store(deliveries []*alertDelivery) []*alertDelivery {
	s := r.sender
	ready := make([]*alertDelivery, 0, len(deliveries))
	queued := 0
	for _, d := range deliveries {
		if d == nil {
			continue
		}
		ready = append(ready, d)
		if d.isQueued() {
			queued++
		}
	}
	refuse := func(reason error) []*alertDelivery {
		s.refuseAll(ready, reason)
		return nil
	}
	// While the storage is down nothing is added to it, and only the memory
	// limits what is sent without it.
	if r.saved != nil && !s.storage.isDown() {
		if queued > 0 {
			s.countFirst(r.saved)
		}
		if !s.room.take(r.share, queued) {
			return refuse(ErrNoRoom)
		}
		for _, d := range ready {
			d.hasRoom()
		}
	}
	if !s.waiting.takeAll(r.share, ready) {
		return refuse(errNoMemory)
	}
	_, waitsThere := r.saved.(storage.PendingDeliveryStore)
	for _, d := range ready {
		if d.takePlaces(d.record); d.isShelved() && !waitsThere {
			return refuse(ErrNoRoom)
		}
	}
	results := r.save(ready)
	if slices.ContainsFunc(results, func(err error) bool { return errors.Is(err, errStoreBusy) }) {
		deliveryWarnings.Fail(slog.LevelWarn, "busy", "full", "incident: more alerts arrive than the storage takes, so some are refused and their senders have to send them again; check what sends so many alerts, and the load of the storage")
		return refuse(errTooFast)
	}
	for i, err := range results {
		ready[i].stores(err)
	}
	for _, d := range ready {
		if d.isShelved() && !d.isStored() {
			deliveryWarnings.Fail(slog.LevelWarn, "queues", "full", "incident: many alerts wait for the channels and the storage does not take more of them, so new ones are refused and their senders have to send them again; check the storage, and that your channels answer")
			return refuse(errNotStored)
		}
		if err := d.keep(); err != nil {
			return refuse(err)
		}
	}
	var waiting []string
	var wait time.Duration
	for _, d := range ready {
		if d.waitsForAck() {
			waiting, wait = append(waiting, d.id), d.pageIn
		}
	}
	if len(waiting) > 0 {
		core.GetOnCallWorkflow().MarkWaiting(waiting, wait)
	}
	return ready
}

// refuseAll refuses alerts that were not started, and gives back what they hold.
func (s *alertSender) refuseAll(deliveries []*alertDelivery, err error) {
	for _, d := range deliveries {
		if d != nil && !d.isClosed() {
			s.giveBackPlaces(d)
			d.refuse(err)
		}
	}
}

// save stores the alerts, in one write when the storage can, and returns the
// result of each. All of it takes at most storeLimit, and newCallWait for each
// turn at the storage.
func (r *intakeRequest) save(deliveries []*alertDelivery) []error {
	results := make([]error, len(deliveries))
	all := func(err error) []error {
		for i := range results {
			results[i] = err
		}
		return results
	}
	if r.saved == nil {
		return all(errNoStorage)
	}
	end := time.Now().Add(storeLimit.get())
	limit := storeLimit.get()
	if r.sender.storage.isDown() {
		limit /= 5 // it gets a chance, but not the time of the sender
	}
	if len(deliveries) > 1 {
		err := r.sender.saveDeliveries(r.saved, limit, deliveries)
		if err == nil || errors.Is(err, errStoreBusy) {
			return all(err)
		}
		// One at a time, so an alert the storage refuses fails alone.
	}
	for i, d := range deliveries {
		err := r.sender.saveDeliveries(r.saved, min(limit, time.Until(end)), []*alertDelivery{d})
		if errors.Is(err, errStoreBusy) {
			return all(err)
		}
		if pending, ok := r.saved.(storage.PendingDeliveryStore); ok && errors.Is(err, storage.ErrIncidentExists) {
			// Its ID is new, so this is the save before, which had no answer.
			d.pending, err = pending, nil
		}
		results[i] = err
	}
	return results
}

// saveDeliveries stores new alerts together with what is to be done for them.
func (s *alertSender) saveDeliveries(saved storage.Provider, limit time.Duration, deliveries []*alertDelivery) error {
	// Copies, because the storage may still use them when nobody waits for it
	// any more.
	records := make([]*storage.IncidentRecord, len(deliveries))
	var left []*storage.PendingDelivery
	for i, d := range deliveries {
		record := *d.record
		records[i] = &record
		if todo := d.leftToSave(); todo != nil {
			left = append(left, todo)
		}
	}
	err := storage.ErrUnsupported
	pending, ok := saved.(storage.PendingDeliveryStore)
	if ok {
		err = s.storage.doIn(newCalls, limit, func(ctx context.Context) error { return pending.AddIncidents(ctx, records, left, s.hold()) })
		if err == nil {
			for _, d := range deliveries {
				d.pending = pending
			}
		}
	}
	if !errors.Is(err, errStoreBusy) { // the storage has not seen it then
		for _, d := range deliveries {
			d.triesToSave()
		}
	}
	if errors.Is(err, storage.ErrUnsupported) && len(records) == 1 {
		return s.storage.doIn(newCalls, limit, func(context.Context) error { return saved.SaveIncident(records[0]) })
	}
	return err
}

// leftToSave is what is stored with a new alert.
func (d *alertDelivery) leftToSave() *storage.PendingDelivery {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	return d.leftLocked()
}

// outcome is how the alert is doing now.
func (d *alertDelivery) outcome() IntakeOutcome {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.outcomeLocked()
}

// answer is what the sender is told. An alert it has to send again is not sent
// or paged any more, and does not stay in the storage.
func (d *alertDelivery) answer() IntakeOutcome {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	out := d.outcomeLocked()
	if out.Err != nil && d.refused == nil {
		d.refuseLocked(out.Err)
	}
	return out
}

func (d *alertDelivery) outcomeLocked() IntakeOutcome {
	channels := d.channelsLocked()
	out := IntakeOutcome{IncidentID: d.id, Stored: d.stored, NotifyStatus: channels.Status, NotifyError: channels.Error, RoutingNotice: d.notice}
	if d.page.err != nil {
		out.OnCallError = d.page.err.Error()
	}
	switch {
	case d.refused != nil:
		out.Err = d.refused
	case !d.stored && !d.finishedLocked(channels):
		out.Err = errNotAccepted
	}
	return out
}

// finishedLocked reports whether an alert that is not stored needs nothing more:
// every channel has its result, somebody got it, and on-call took the page.
// Nothing else would show that it is missing.
func (d *alertDelivery) finishedLocked(channels storage.ChannelDelivery) bool {
	if !d.channelsDoneLocked() || d.onCall && (!d.page.done || d.page.err != nil) {
		return false
	}
	return d.onCall || len(channels.Notified) > 0 || d.saved == nil && len(d.channels) == 0
}

// validText makes every text valid in place, see utils.ValidText. One bad byte
// in a log line would keep the whole alert out of the history.
func validText(value interface{}) interface{} {
	switch typed := value.(type) {
	case string:
		return utils.ValidText(typed)
	case map[string]interface{}:
		for key, item := range typed {
			if valid := utils.ValidText(key); valid != key {
				delete(typed, key)
				key = valid
			}
			typed[key] = validText(item)
		}
	case []interface{}:
		for i, item := range typed {
			typed[i] = validText(item)
		}
	}
	return value
}

// alertCost estimates the memory an alert uses while it waits and is sent,
// with its share of the settings and channel clients of its request.
func alertCost(content map[string]interface{}, alerts int) int64 {
	const perRequest = 32 << 10
	return contentCost(content) + perRequest/int64(alerts)
}

func contentCost(value interface{}) int64 {
	const perValue, perByte = 200, 4
	cost := int64(perValue)
	switch typed := value.(type) {
	case string:
		cost += perByte * int64(len(typed))
	case map[string]interface{}:
		for key, item := range typed {
			cost += perByte*int64(len(key)) + contentCost(item)
		}
	case []interface{}:
		for _, item := range typed {
			cost += contentCost(item)
		}
	}
	return cost
}
