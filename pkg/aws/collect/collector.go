package collect

import (
	"cmp"
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/optin"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/awsauth"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// Defaults for the change poller and for one unit's run time.
const (
	// DefaultChangeLookback is how far back the first poll of a region reads,
	// and the oldest gap later polls try to fill.
	DefaultChangeLookback = 24 * time.Hour
	// DefaultChangeOverlap re-reads the newest stretch of coverage on every
	// poll, because CloudTrail can deliver an event several minutes late.
	DefaultChangeOverlap = 15 * time.Minute
	// unitTimeout bounds one unit so a stalled endpoint cannot hold the whole
	// account sync.
	unitTimeout = 5 * time.Minute
	// defaultRetries is how many times a throttled call is retried after
	// waiting out the shared limiter's backoff.
	defaultRetries = 2
	// defaultUnitWorkers is how many units of one account run at once. A
	// unit spends most of its time waiting on AWS round trips, not on the
	// request budget, so one at a time leaves the budget unused: an account
	// of about 700 units took close to an hour. Plan order puts the Regions
	// of one service next to each other, so the workers mostly read
	// different Regions, each with its own share of the budget.
	defaultUnitWorkers = 8
)

// Target is one connected account: its ID, the regions to read and the
// credentials of its assumed reader role.
type Target struct {
	AccountID   string
	Regions     []string
	Credentials aws.CredentialsProvider
	// ReaderRole is the role Versus reads the account through, when it
	// assumes one: its own calls in the change feed are not an actor's.
	ReaderRole string
	// healthStretch is how many times the health interval the daily target
	// lets the healthy target groups go unread (StretchPlan.Healthy).
	healthStretch int
	// named holds, by unit key, the resources a re-read after changes
	// fetches alone; a unit not in it is read whole.
	named map[string][]string
	// driven holds, by unit key, the IDs of the changes that drove a
	// re-read.
	driven map[string][]string
	// rereads holds the unit keys due only because changes made them
	// stale: their runs go on the unit's re-read ledger row.
	rereads map[string]bool
	// cadences holds, by unit key, the interval the scheduler runs each
	// due unit at.
	cadences map[string]time.Duration
	// switches holds the change polls due only because their pair's
	// stored poll interval is shorter than the one now planned: the poll
	// runs only if the pair's record still says so.
	switches map[string]bool
	// changeShare is the daily share of the call target, in pages, of each
	// Region whose change feed is read more slowly; zero without a daily
	// target. changesOver is set while no plan of the account fits the
	// target.
	changeShare int
	changesOver bool
	// changePageShare is the daily pages each Region read more slowly may
	// read, after the exposure fallback is paid for; changeFallback is the
	// interval that fallback runs at, zero for none.
	changePageShare int
	changeFallback  time.Duration
	// changeSqueeze is the Region whose change reading the plan widens while
	// the account is over its target with the inventory at its widest
	// stretch, empty for none; changeRelease the Region it lets narrow one
	// step; changeHeadroom is how many calls a day the projected day leaves
	// under the target's release mark.
	changeSqueeze  string
	changeRelease  string
	changeHeadroom float64
	// changeBusy holds the busy Regions (sharesBusyPages): read more slowly
	// after their polls were cut short.
	changeBusy map[string]bool
	// changePaced is set while the pacing governor holds every slowed
	// change feed to its part of the busy Regions' pages; changeSqueezeAll
	// while it widens every change reading that has a wider step, each at
	// its next poll.
	changePaced, changeSqueezeAll bool
	// changeGoverned is set while the governor holds any step.
	changeGoverned bool
	// changeBudget is what a capped feed's cause adds while the backstop
	// holds the account's reads (backstopCause); changeHeld is set while
	// the backstop holds every change poll to one page.
	changeBudget string
	changeHeld   bool
	// changeFloods holds each Region's flood state from its polls: a
	// stretch a flooded Region leaves unread is too busy, never the
	// budget's.
	changeFloods map[string]floodState
	// changeCosts are, by Region, what its change polls cost at their
	// interval in force.
	changeCosts map[string]changeCost
}

// Options are the live collection settings read at the start of each sync.
type Options struct {
	// TagAllowlist names the tag keys whose values are kept. Every other
	// value is replaced before anything is stored.
	TagAllowlist []string
	// GenerateCredentialReport lets the credential report read ask IAM
	// for a new report when none is recent (optional data; the reader
	// needs iam:GenerateCredentialReport). Off, it never asks.
	GenerateCredentialReport bool
	// SecurityHub lets the Security Hub unit read failed controls
	// (optional data; the reader needs securityhub:GetFindings and
	// securityhub:ListFindingAggregators). Off, it reads nothing.
	SecurityHub bool
	// AppTagKeys are the tag keys the tag application source reads.
	AppTagKeys []string
	// ChangeLookback and ChangeOverlap shape the CloudTrail windows.
	ChangeLookback time.Duration
	ChangeOverlap  time.Duration
	// HealthInterval is the normal health cadence (zero takes
	// DefaultHealthInterval): a health run on the fast cadence re-reads
	// every item at most this often, and only what is unhealthy or changed
	// in between.
	HealthInterval time.Duration
	// ChangesInterval is the poll interval; the automatic page budget is
	// sized from it. ChangePageBudget, when positive, overrides it.
	ChangesInterval  time.Duration
	ChangePageBudget int
	// RoutineEvents (service:Action) are counted, not stored row by row.
	// Nil takes DefaultRoutineEvents; an empty list counts nothing.
	RoutineEvents []string
	// FailureKeep is how many failed attempts per principal, error code,
	// event and hour are kept as rows.
	FailureKeep int
	// CallBudgets caps the requests one unit run makes, by source (pages
	// for the change poller). A missing or zero source has no cap.
	CallBudgets map[string]int
}

// DefaultAppTagKeys is the tag application source when none is configured.
func DefaultAppTagKeys() []string { return []string{"app", "service"} }

// Collector reads targets into the committed snapshot store. It owns no
// limiter of its own: it is handed the one the settings probes use, so both
// share one budget per account and region.
type Collector struct {
	store      *snapshot.Store
	limiter    *limit.Manager
	httpClient aws.HTTPClient
	now        func() time.Time
	sleep      func(context.Context, time.Duration) error
	retries    int
	// workers is how many units of one account run at once.
	workers int
	// callDeadline bounds one AWS call; nil gives callTimeout.
	callDeadline func(context.Context) (context.Context, context.CancelFunc)
	options      func() Options
	logf         func(format string, args ...any)
	// accountHealth reads the account's identity check; unknown when nil.
	accountHealth func(account string) AccountHealth
	// ledger receives the unit runs' request counts; nil keeps none. held
	// are the counts a failed write kept for the next one, and
	// ledgerFailedAt when a write last failed.
	ledger         func(context.Context, []storage.AWSCallCount) error
	ledgerMu       sync.Mutex
	held           map[storage.AWSCallCountKey]storage.AWSCallCount
	ledgerFailedAt time.Time
	// heldFlushes counts the writes of held counts: they land in past
	// hours, which the pacing governor must read again.
	heldFlushes atomic.Int64
	// rotations are where each unit's per-item detail reads start on its
	// next run, so a budget that cannot cover every item still reads each
	// one within a few runs.
	rotationMu sync.Mutex
	rotations  map[string]map[string]rotation
	// fullReads holds, by unit key, when this process last read every item
	// of a health unit that reads only part of them on its fast cadence.
	fullReads sync.Map
	// readOnce holds, by unit key, the units known to have a stored
	// generation: a later run is not the unit's first read.
	readOnce sync.Map
	// generationKnown replaces the store's answer to whether a unit has a
	// stored generation; nil asks the store.
	generationKnown func(model.Unit) (bool, error)

	mu      sync.Mutex
	running map[string]bool
	// failing holds, for each unit whose failure (or missing service) was
	// logged and has not cleared, the code that was logged: a failure that
	// persists (a denied read, a refused credential, a feature not on the
	// plan, a service with no endpoint in the Region) stays until someone
	// changes something, so it is logged when it starts and when its code
	// changes, not on every run.
	failingMu sync.Mutex
	failing   map[string]string
	// optIn are each account's attempts to read its Regions' opt-in
	// status; regions holds the status itself, which alone decides that an
	// ambiguous refusal is a Region that is off. It is shared with the
	// settings health check, so the account is read once for both.
	optInMu sync.Mutex
	optIn   map[string]*regionOptIn
	regions *optin.Resolver
	// pairTurns hold, per account and CloudTrail lock Region, the turn of
	// the one change poll in this process that may take the pair's lock.
	// pairWaiting, when set, is told each time a poll waits for its turn.
	pairTurns   sync.Map
	pairWaiting func()
	// newestEvents holds, by account pair ("account/region"), the newest
	// event time its last poll in this process read, and readEnds where
	// that poll's read ended, in AWS time: a steady poll reads from a few
	// minutes before the later of the two.
	newestEvents sync.Map
	readEnds     sync.Map
	// causes holds, by account and Region, the last cause a capped change
	// poll could name, with its advice: a poll held to the governor's page
	// floor reads too little to name one and keeps it.
	causes sync.Map
	// clockAheads holds, by account, how far the local clock may run ahead
	// of AWS, as the account's last change poll measured it.
	clockAheads sync.Map
}

// clockAhead is how far the local clock may run ahead of AWS for the
// account, as its last change poll measured it; zero when none did.
func (collector *Collector) clockAhead(account string) time.Duration {
	if collector == nil {
		return 0
	}
	value, _ := collector.clockAheads.Load(account)
	ahead, _ := value.(time.Duration)
	return ahead
}

// Option adjusts a Collector.
type Option func(*Collector)

// WithHTTPClient injects the transport every collector call uses.
func WithHTTPClient(client aws.HTTPClient) Option {
	return func(collector *Collector) {
		if client != nil {
			collector.httpClient = client
		}
	}
}

// WithClock injects the clock used for change windows and event ages.
func WithClock(now func() time.Time) Option {
	return func(collector *Collector) {
		if now != nil {
			collector.now = now
		}
	}
}

// WithSleep injects the pause used between throttled retries.
func WithSleep(sleep func(context.Context, time.Duration) error) Option {
	return func(collector *Collector) {
		if sleep != nil {
			collector.sleep = sleep
		}
	}
}

// WithRetries sets how often a throttled call is retried. Zero disables
// retries.
func WithRetries(retries int) Option {
	return func(collector *Collector) {
		if retries >= 0 {
			collector.retries = retries
		}
	}
}

// WithUnitWorkers sets how many units of one account run at once; values
// below one run them one at a time.
func WithUnitWorkers(workers int) Option {
	return func(collector *Collector) {
		collector.workers = max(workers, 1)
	}
}

// WithOptions wires the live collection settings.
func WithOptions(read func() Options) Option {
	return func(collector *Collector) {
		if read != nil {
			collector.options = read
		}
	}
}

// WithAccountHealth reads an account's last identity check, which decides
// whether a per-region UnrecognizedClientException is the account's
// credential failure or one refused call.
func WithAccountHealth(read func(account string) AccountHealth) Option {
	return func(collector *Collector) {
		if read != nil {
			collector.accountHealth = read
		}
	}
}

// WithLogger receives one line per failed unit. Lines carry identifiers and
// closed error codes only, never provider text or resource data.
func WithLogger(logf func(format string, args ...any)) Option {
	return func(collector *Collector) {
		if logf != nil {
			collector.logf = logf
		}
	}
}

// New builds a collector over store and the shared limiter.
func New(store *snapshot.Store, limiter *limit.Manager, options ...Option) *Collector {
	collector := &Collector{
		store:      store,
		limiter:    limiter,
		httpClient: awsauth.NewHTTPClient(),
		now:        time.Now,
		retries:    defaultRetries,
		workers:    defaultUnitWorkers,
		options:    func() Options { return Options{} },
		logf:       func(string, ...any) {},
		running:    make(map[string]bool),
	}
	for _, option := range options {
		option(collector)
	}
	if collector.regions == nil {
		collector.regions = optin.NewResolver()
	}
	return collector
}

// WithRegionStatus shares the accounts' Region opt-in status with the
// settings health check: a status either of them read serves both.
func WithRegionStatus(resolver *optin.Resolver) Option {
	return func(collector *Collector) {
		if resolver != nil {
			collector.regions = resolver
		}
	}
}

// Limiter returns the limiter every collector call waits on.
func (collector *Collector) Limiter() *limit.Manager { return collector.limiter }

// Store returns the snapshot store the collector commits to.
func (collector *Collector) Store() *snapshot.Store { return collector.store }

// Outcome is what happened to one unit in one sync.
type Outcome string

const (
	// OutcomeCommitted means a new or re-verified generation is current.
	OutcomeCommitted Outcome = "committed"
	// OutcomeKept means the attempt failed and the last good generation, if
	// any, stays current.
	OutcomeKept Outcome = "kept"
	// OutcomeSkipped means another replica holds the unit's poll; this one
	// read nothing and wrote nothing.
	OutcomeSkipped Outcome = "skipped"
)

// UnitReport is one unit's result.
type UnitReport struct {
	Unit      model.Unit `json:"unit"`
	Outcome   Outcome    `json:"outcome"`
	ErrorCode string     `json:"error_code,omitempty"`
	Resources int        `json:"resources"`
	// Unhealthy is set when the committed generation reports a problem
	// in the unit's own data (unhealthy targets, a failed stack, an
	// alarm firing).
	Unhealthy bool `json:"unhealthy,omitempty"`
	// Calls is how many AWS requests the run made.
	Calls int `json:"calls"`
	// RecheckAt, on a committed run, is when the unit reads again because
	// AWS was still preparing part of its answer; zero follows the
	// cadence.
	RecheckAt time.Time `json:"recheck_at,omitzero"`
	// Busy, on a skipped run, says another replica held the unit's lock:
	// nothing was read, and the unit is still due.
	Busy bool `json:"busy,omitempty"`
	// Partial, on a committed health run, says it read only the items that
	// made it fast (the unhealthy or changed target groups): the daily
	// projection prices the fast cadence by these runs. PartialCalls, on a
	// full run of such a unit, is what one would cost now, which prices it
	// until one has run.
	Partial      bool `json:"partial,omitempty"`
	PartialCalls int  `json:"partial_calls,omitempty"`
	// NeverRead, on a run that did not commit, says the unit has never
	// read: its account's first read is still waiting on it.
	NeverRead bool `json:"never_read,omitempty"`
	// Deferred, on a re-read of named resources, says nothing was written
	// because other replicas kept committing the unit while it merged: the
	// resources stay stale for the next poll.
	Deferred bool `json:"deferred,omitempty"`
	// Held, on a re-read of named resources that merged into another
	// replica's newer generation, are the named resources it left as that
	// generation holds them: they stay stale for the next poll.
	Held []string `json:"held,omitempty"`
	// Named, on a re-read after changes, is how many named resources it
	// read alone, merged into the stored generation; 0 for a whole read.
	Named int `json:"named,omitempty"`
	// FirstRead, on a committed run, says it stored the unit's first
	// generation: its calls are on the first-read ledger row.
	FirstRead bool `json:"first_read,omitempty"`
	// CatchUp, on a change poll, is how many of its calls read history a
	// steady poll does not (the first day's back-fill, a gap after an
	// outage): calls that will not repeat, so the daily projection leaves
	// them out.
	CatchUp int `json:"catch_up,omitempty"`
	// Backlog, on a change poll, says it caught up on history (CatchUp):
	// the day before the account was connected, or an outage's backlog.
	Backlog bool `json:"backlog,omitempty"`
	// Workload, on a committed run, says the unit found something in its
	// Region that someone put there or turned on: a resource beyond what
	// AWS gives every Region, or a detection service that is on. A Region
	// where no unit finds any is read on the quiet cadence.
	Workload bool `json:"workload,omitempty"`
	// ReadEvery, on a change poll, is the widened interval its Region's
	// change feed is read at, zero on the normal cadence. Waiting, on a
	// skipped poll, says the Region read more slowly was polled, by any
	// replica or an earlier process, at PolledAt, less than that interval
	// ago.
	ReadEvery time.Duration `json:"read_every,omitempty"`
	Waiting   bool          `json:"waiting,omitempty"`
	PolledAt  time.Time     `json:"polled_at,omitzero"`
	// PairEvery, on a change poll, is the poll interval its pair's
	// shared record holds after the poll, as read or written under the
	// pair's lock; zero when the poll could not tell.
	PairEvery time.Duration `json:"-"`
	// PolledEvery, on a change poll that read, is the interval it read at;
	// Cut says a stretch it was to read was cut short and left marked
	// incomplete.
	PolledEvery time.Duration `json:"polled_every,omitempty"`
	Cut         bool          `json:"cut,omitempty"`
	// Paced, on a change poll, says it read under the pacing governor's
	// page floor.
	Paced bool `json:"paced,omitempty"`
	// Events and ReadMinutes, on a change poll, are the write events it
	// read in its Region and the minutes it read in full.
	Events      int     `json:"events,omitempty"`
	ReadMinutes float64 `json:"read_minutes,omitempty"`
	// CutRate, on a change poll its page budget cut short, is the write
	// events a minute its pages held: what fills its Region's polls, read
	// even from a page that covers less than a minute.
	CutRate float64 `json:"cut_rate,omitempty"`
}

// Report lists every unit a sync attempted.
type Report struct {
	Units []UnitReport `json:"units"`
}

// Failed counts units whose attempt did not commit.
func (report Report) Failed() int {
	failed := 0
	for _, unit := range report.Units {
		if unit.Outcome != OutcomeCommitted && unit.Outcome != OutcomeSkipped {
			failed++
		}
	}
	return failed
}

// ErrBusy means a sync for the same account is already running.
var ErrBusy = errors.New("aws collection already running for account")

type plannedUnit struct {
	spec           spec
	unit           model.Unit
	limiterRegion  string
	endpointRegion string
}

// Plan returns the units a sync of kinds would attempt for regions, in run
// order. Global services run once per account, against the global region.
func Plan(accountID string, regions []string, kinds ...Kind) []model.Unit {
	planned := plan(accountID, regions, kinds)
	units := make([]model.Unit, 0, len(planned))
	for _, item := range planned {
		units = append(units, item.unit)
	}
	return units
}

func wantKind(kinds []Kind, kind Kind) bool {
	if len(kinds) == 0 {
		return true
	}
	for _, wanted := range kinds {
		if wanted == kind {
			return true
		}
	}
	return false
}

// cleanRegions validates, de-duplicates and sorts the target regions.
func cleanRegions(regions []string) []string {
	seen := make(map[string]bool, len(regions))
	out := make([]string, 0, len(regions))
	for _, region := range regions {
		region = strings.TrimSpace(region)
		if awsauth.ValidateRegion(region) != nil || seen[region] {
			continue
		}
		seen[region] = true
		out = append(out, region)
	}
	sort.Strings(out)
	return out
}

func plan(accountID string, regions []string, kinds []Kind) []plannedUnit {
	regions = cleanRegions(regions)
	var planned []plannedUnit
	for _, entry := range specs {
		if !wantKind(kinds, entry.kind) {
			continue
		}
		if entry.global {
			planned = append(planned, plannedUnit{
				spec:           entry,
				unit:           model.Unit{Account: accountID, Region: model.GlobalRegion, Service: entry.service},
				limiterRegion:  catalog.GlobalHomeRegion,
				endpointRegion: catalog.GlobalHomeRegion,
			})
			continue
		}
		for _, region := range regions {
			planned = append(planned, plannedUnit{
				spec:           entry,
				unit:           model.Unit{Account: accountID, Region: region, Service: entry.service},
				limiterRegion:  region,
				endpointRegion: region,
			})
		}
	}
	if wantKind(kinds, KindChanges) && len(regions) > 0 {
		for _, region := range regions {
			planned = append(planned, plannedUnit{
				spec:           spec{service: snapshot.ChangeService, kind: KindChanges},
				unit:           model.Unit{Account: accountID, Region: region, Service: snapshot.ChangeService},
				limiterRegion:  region,
				endpointRegion: region,
			})
		}
		// Global-service events live only in us-east-1: one global stream
		// per account reads them whether or not us-east-1 is selected.
		planned = append(planned, globalChangeUnit(accountID))
	}
	return planned
}

func (collector *Collector) effectiveOptions() Options {
	options := collector.options()
	if len(options.AppTagKeys) == 0 {
		options.AppTagKeys = DefaultAppTagKeys()
	}
	if options.ChangeLookback <= 0 {
		options.ChangeLookback = DefaultChangeLookback
	}
	if options.ChangeOverlap <= 0 {
		options.ChangeOverlap = DefaultChangeOverlap
	}
	if options.RoutineEvents == nil {
		options.RoutineEvents = DefaultRoutineEvents()
	}
	return options
}

// Sync reads every unit of kinds (all kinds when none is given) for one
// target and commits each unit on its own. A unit that fails keeps its last
// good generation and records why; it never affects another unit. Only one
// sync per account runs at a time.
func (collector *Collector) Sync(ctx context.Context, target Target, kinds ...Kind) (Report, error) {
	return collector.sync(ctx, target, kinds, nil)
}

// sync is Sync limited, when only is set, to the units whose keys it holds.
func (collector *Collector) sync(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
	if collector == nil || collector.store == nil {
		return Report{}, snapshot.ErrNoStorage
	}
	if !snapshot.ValidUnit(model.Unit{Account: target.AccountID, Region: model.GlobalRegion, Service: "iam"}) {
		return Report{}, snapshot.ErrInvalidUnit
	}
	collector.mu.Lock()
	if collector.running[target.AccountID] {
		collector.mu.Unlock()
		return Report{}, ErrBusy
	}
	collector.running[target.AccountID] = true
	collector.mu.Unlock()
	defer func() {
		collector.mu.Lock()
		delete(collector.running, target.AccountID)
		collector.mu.Unlock()
	}()

	// Regions dropped from the account's selection are purged, so their
	// last snapshot does not linger as if it were still watched.
	if err := collector.purgeDroppedRegions(target); err != nil {
		return Report{}, err
	}
	writer := collector.store.Writer(target.AccountID)
	planned := plan(target.AccountID, target.Regions, kinds)
	if only != nil {
		kept := planned[:0]
		for _, item := range planned {
			if only[item.unit.Key()] {
				kept = append(kept, item)
			}
		}
		planned = kept
	}
	// Every unit of every kind is registered before the first one runs, so
	// first-sync progress has a fixed total from the start and never reads
	// as finished between kinds.
	units := Plan(target.AccountID, target.Regions)
	if err := writer.RecordPending(units); err != nil {
		return Report{}, err
	}
	options := collector.effectiveOptions()
	allowlist := make(map[string]bool, len(options.TagAllowlist))
	for _, key := range options.TagAllowlist {
		allowlist[key] = true
	}

	identity := AccountHealthUnknown
	if collector.accountHealth != nil {
		identity = collector.accountHealth(target.AccountID)
	}
	run := func(item plannedUnit) UnitReport {
		previous := collector.rotationsOf(item.unit)
		environment := env{
			identity:    identity,
			account:     target.AccountID,
			region:      item.limiterRegion,
			credentials: target.Credentials,
			httpClient:  collector.httpClient,
			limiter:     collector.limiter,
			retries:     collector.retries,
			sleep:       collector.sleep,
			deadline:    collector.callDeadline,
			meter:       newMeter(unitBudget(options, item.unit.Service), previous),
		}
		environment.regionOff = func() bool { return collector.regionOff(ctx, environment, item.unit.Region) }
		c := &call{
			env:              environment,
			unit:             item.unit,
			partition:        model.PartitionForRegion(item.endpointRegion),
			endpointRegion:   item.endpointRegion,
			allowlist:        allowlist,
			appTagKeys:       options.AppTagKeys,
			now:              collector.now().UTC(),
			writer:           writer,
			changes:          collector.store.Changes,
			inventory:        collector.store.Resources,
			storedHealth:     collector.store.Health,
			generateReports:  options.GenerateCredentialReport,
			healthInterval:   cmp.Or(options.HealthInterval, DefaultHealthInterval) * time.Duration(min(max(target.healthStretch, 1), MaxHealthyStretch)),
			securityHub:      options.SecurityHub,
			readerRole:       target.ReaderRole,
			regions:          target.Regions,
			logf:             collector.logf,
			changeShare:      target.changeShare,
			changesOver:      target.changesOver,
			changeCost:       target.changeCosts[item.unit.Region],
			changePageShare:  target.changePageShare,
			changeFallback:   target.changeFallback,
			changeSqueeze:    target.changeSqueeze,
			changeRelease:    target.changeRelease == item.unit.Region,
			changeHeadroom:   target.changeHeadroom,
			changeBusy:       target.changeBusy[item.unit.Region],
			changePaced:      target.changePaced,
			changeSqueezeAll: target.changeSqueezeAll,
			changeGoverned:   target.changeGoverned,
			changeBudget:     target.changeBudget,
			changeHeld:       target.changeHeld,
			flood:            target.changeFloods[item.unit.Region],
			changeEvery:      target.cadences[item.unit.Key()],
			changeSwitch:     target.switches[item.unit.Key()],
		}
		if at, ok := collector.fullReads.Load(item.unit.Key()); ok {
			c.fullReadAt = at.(time.Time)
		}
		c.changeDriven = target.rereads[item.unit.Key()]
		if ids := target.driven[item.unit.Key()]; len(ids) > 0 {
			c.driven = askedSet(ids)
		}
		var unitReport UnitReport
		if item.unit.Service == snapshot.ChangeService {
			unitReport = collector.pollChanges(ctx, c, options)
		} else {
			first := !collector.hasRead(item.unit)
			unitReport = collector.runUnit(ctx, c, collector.namedRun(item.spec, target.named[item.unit.Key()]))
			unitReport.Named = c.namedRead
			if unitReport.Outcome == OutcomeCommitted {
				unitReport.Held = c.heldNamed
				collector.readOnce.Store(item.unit.Key(), true)
				c.firstRead = first && c.namedRead == 0
				unitReport.FirstRead = c.firstRead
			}
		}
		unitReport.Calls, _, _, _ = c.env.meter.counts()
		if unitReport.Outcome == OutcomeCommitted && item.unit.Service == "elbv2" {
			if c.fullRead {
				collector.fullReads.Store(item.unit.Key(), c.now)
				unitReport.PartialCalls = c.partialCalls
			} else {
				unitReport.Partial = true
			}
		}
		if unitReport.Outcome == OutcomeKept && item.unit.Service != snapshot.ChangeService && transientCode(unitReport.ErrorCode) {
			unitReport.NeverRead = !collector.store.HasGeneration(item.unit)
		}
		next := c.env.meter.nextRotations()
		if unitReport.Outcome != OutcomeCommitted {
			// Nothing this run read was stored: the per-item windows,
			// how far changes were matched and the changed items carried
			// over stay where the last committed run left them.
			next = keepWindows(next, previous)
		}
		collector.keepRotations(item.unit, next)
		collector.recordCalls(ctx, c)
		return unitReport
	}
	return collector.runPlanned(ctx, writer, planned, run)
}

// runPlanned runs the planned units on up to unitWorkers at once, in plan
// order: each worker takes the next unit not yet started, so a slow unit
// or Region holds only its own worker. Every call still waits on the shared
// limiter, so the account's request budget per Region is the same as with
// one unit at a time. The report lists the units that ran, in plan order.
// A cancelled context or a purge stops new units from starting; the units
// already running finish.
func (collector *Collector) runPlanned(ctx context.Context, writer *snapshot.Writer, planned []plannedUnit, run func(plannedUnit) UnitReport) (Report, error) {
	workers := collector.workers
	if workers < 1 {
		workers = 1
	}
	if workers > len(planned) {
		workers = len(planned)
	}
	results := make([]UnitReport, len(planned))
	ran := make([]bool, len(planned))
	var (
		mu      sync.Mutex
		next    int
		stopErr error
		group   sync.WaitGroup
	)
	take := func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if stopErr != nil || next >= len(planned) {
			return 0, false
		}
		if err := ctx.Err(); err != nil {
			stopErr = err
			return 0, false
		}
		if writer.Stale() {
			stopErr = snapshot.ErrPurged
			return 0, false
		}
		index := next
		next++
		return index, true
	}
	for range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			for {
				index, ok := take()
				if !ok {
					return
				}
				results[index] = run(planned[index])
				ran[index] = true
			}
		}()
	}
	group.Wait()
	report := Report{Units: make([]UnitReport, 0, len(planned))}
	for index, done := range ran {
		if done {
			report.Units = append(report.Units, results[index])
		}
	}
	return report, stopErr
}

// runUnit runs one inventory or health unit and commits or keeps it.
func (collector *Collector) runUnit(ctx context.Context, c *call, entry spec) UnitReport {
	report := UnitReport{Unit: c.unit, Outcome: OutcomeKept}
	if c.env.credentials == nil {
		report.ErrorCode = awsauth.ErrNoServerIdentity.Error()
		collector.fail(ctx, c, report.ErrorCode, nil)
		return report
	}
	unitCtx, cancel := context.WithTimeout(ctx, unitTimeout)
	out, err := entry.run(unitCtx, c)
	cancel()
	out.gaps = c.mergeDetailGaps(out.gaps)
	if ctx.Err() != nil {
		// Shutdown: whatever the unit read is incomplete and is not kept.
		return report
	}
	// A unit whose own lists ran past the list ceiling is an extreme
	// estate: it keeps its whole last good read and says it is capped.
	if c.env.meter.overCeiling() {
		report.ErrorCode = CodeCapped
		collector.fail(ctx, c, report.ErrorCode, append(out.gaps, c.budgetGap()))
		return report
	}
	if err != nil {
		report.ErrorCode = c.env.resolve(errorCode(err))
		if report.ErrorCode == CodeNotInRegion {
			if !collector.store.HasGeneration(c.unit) {
				return collector.notInRegion(c, report)
			}
			// The unit has read data here before, so the endpoint exists:
			// a host that stopped resolving is an egress or DNS fault, and
			// the stored data must not look fresh.
			report.ErrorCode = awsauth.ErrNetwork.Error()
		}
		collector.failWith(ctx, c, report.ErrorCode, failureCause(err), nil)
		return report
	}

	// A run whose budget skipped per-item detail calls commits: its lists
	// ran to the end, so the resource set is exact, and the skipped items
	// read "not read" with the calls named as capped. Nothing of the last
	// read is carried over. The next run starts its detail where this one
	// stopped.
	_, _, capped, _ := c.env.meter.counts()
	budgetOnly := capped && c.transientCode == ""
	if budgetOnly {
		report.ErrorCode = CodeCapped
		out.health = append(out.health, c.notRead()...)
		c.markNotRead(&out)
		collector.keepLinks(ctx, c, &out)
		collector.keepIdentity(ctx, c, &out)
	} else if c.transientCode != "" && collector.store.HasGeneration(c.unit) {
		// A detail call that failed for a passing reason (throttling, a
		// timeout) would replace good detail with nothing. Keep the last
		// good generation and name the gaps instead; only a unit that has
		// never committed takes the partial candidate, because something
		// is better than nothing there.
		report.ErrorCode = c.transientCode
		collector.fail(ctx, c, report.ErrorCode, out.gaps)
		return report
	}

	candidate := func(out result, on uint64) snapshot.Candidate {
		resources := make([]model.Resource, 0, len(out.resources))
		for _, resource := range out.resources {
			if resource.ARN == "" {
				continue
			}
			resources = append(resources, resource)
		}
		return snapshot.Candidate{Resources: resources, Health: out.health, Flags: out.flags, DetailGaps: out.gaps, NotSet: c.notSetCount, ExpectSeq: on,
			ReadNothing: out.readNothing}
	}
	generation, err := c.writer.Commit(c.unit, candidate(out, c.mergedOn))
	// A merge of named records lands only on the generation it was built
	// on. Another replica committed in between: the same records are
	// merged into its generation instead.
	for attempt := 0; errors.Is(err, snapshot.ErrGenerationMoved) && c.remerge != nil && attempt < remergeAttempts; attempt++ {
		merged, seq, ok := c.remerge(ctx)
		if !ok {
			break
		}
		merged.gaps = c.mergeDetailGaps(merged.gaps)
		generation, err = c.writer.Commit(c.unit, candidate(merged, seq))
	}
	if errors.Is(err, snapshot.ErrGenerationMoved) {
		// Still moving: nothing is written and the named resources stay
		// stale for the next poll.
		report.Outcome, report.Deferred = OutcomeSkipped, true
		return report
	}
	if errors.Is(err, snapshot.ErrPurged) {
		return report
	}
	if err != nil {
		report.ErrorCode = CodeInvalid
		if !errors.Is(err, snapshot.ErrInvalidCandidate) {
			report.ErrorCode = CodeStorage
		}
		collector.fail(ctx, c, report.ErrorCode, nil)
		return report
	}
	report.Outcome = OutcomeCommitted
	if c.recheck > 0 {
		report.RecheckAt = c.now.Add(c.recheck)
	}
	collector.cleared(c.unit)
	for _, item := range generation.Health {
		if item.Status == model.HealthWarning || item.Status == model.HealthCritical {
			report.Unhealthy = true
		}
	}
	for _, resource := range generation.Resources {
		if resource.Type != model.ResourcePolicyType && resource.Type != model.TrailType && resource.Type != model.HealthEventType &&
			resource.Type != model.SettingType {
			report.Resources++
		}
		report.Workload = report.Workload || workload(c.unit.Service, resource)
	}
	return report
}

// remergeAttempts is how many times a re-read of named resources merges its
// records again into a generation another replica committed meanwhile.
const remergeAttempts = 3

// regionBaseline are the units whose resources AWS gives every Region (the
// default VPC with its subnets, route table, gateway, security group and
// network ACL) or that only describe other units' resources (their tags):
// they never make a Region hold a workload.
var regionBaseline = map[string]bool{"vpc": true, serviceNetworkACLs: true, snapshot.TagService: true}

// workload reports whether a resource a unit read is one someone put in
// the Region or turned on there: anything but the Region's baseline, an
// AWS managed key, a trail or a setting, and a detection service whose
// status reads on, or a Config recorder that records.
func workload(service string, resource model.Resource) bool {
	switch {
	case regionBaseline[service]:
		return false
	case resource.Type == model.SettingType:
		return resource.Attributes[model.AttrKind] == findingKindStatus && resource.State == findingsOn
	case resource.Type == "configuration-recorder":
		return resource.State == recorderRecording
	case resource.Type == model.ResourcePolicyType, resource.Type == model.TrailType, resource.Type == model.HealthEventType:
		return false
	case service == serviceKMS && resource.Attributes[model.AttrKeyManager] == "AWS":
		return false
	}
	return true
}

// notInRegion records a unit whose service has no endpoint in its region,
// and that never read data there, as read with a gap that says so: there
// is nothing to read there, so it is neither a failure nor an empty answer.
func (collector *Collector) notInRegion(c *call, report UnitReport) UnitReport {
	unit := c.unit
	if collector.firstInStreak(unit, CodeNotInRegion) {
		collector.logf("aws collect: account=%s region=%s service=%s not available in region", unit.Account, unit.Region, unit.Service)
	}
	gap := model.Gap{Account: unit.Account, Region: unit.Region, Service: unit.Service, Reason: model.GapNotInRegion}
	if err := c.writer.RecordSuccess(unit, []model.Gap{gap}); err != nil {
		if !errors.Is(err, snapshot.ErrPurged) {
			collector.logf("aws collect: account=%s region=%s service=%s state not saved", unit.Account, unit.Region, unit.Service)
		}
		return report
	}
	report.Outcome = OutcomeCommitted
	return report
}

// fail records a unit's failed attempt. A sync cut short by shutdown records
// nothing: the unit did not fail, the process stopped, and its last state
// is still the truth.
func (collector *Collector) fail(ctx context.Context, c *call, code string, gaps []model.Gap) {
	collector.failWith(ctx, c, code, "", gaps)
}

// failWith is fail with the failed call and AWS's error code appended to
// the log line (failureCause), so a failure names what AWS answered.
func (collector *Collector) failWith(ctx context.Context, c *call, code, cause string, gaps []model.Gap) {
	if ctx.Err() != nil {
		return
	}
	unit := c.unit
	if code != CodeCapped && collector.firstInStreak(unit, code) {
		collector.logf("aws collect: account=%s region=%s service=%s failed code=%s%s", unit.Account, unit.Region, unit.Service, code, cause)
	}
	if err := c.writer.RecordFailure(unit, code, gaps...); err != nil && !errors.Is(err, snapshot.ErrPurged) {
		collector.logf("aws collect: account=%s region=%s service=%s state not saved", unit.Account, unit.Region, unit.Service)
	}
}

// firstInStreak reports whether a failure should be logged: the first
// failure of a unit in a row, and the first after its code changes. The
// coverage page keeps showing the failure for as long as it lasts.
func (collector *Collector) firstInStreak(unit model.Unit, code string) bool {
	collector.failingMu.Lock()
	defer collector.failingMu.Unlock()
	if logged, ok := collector.failing[unit.Key()]; ok && logged == code {
		return false
	}
	if collector.failing == nil {
		collector.failing = map[string]string{}
	}
	collector.failing[unit.Key()] = code
	return true
}

// cleared forgets a unit's logged failure once it commits.
func (collector *Collector) cleared(unit model.Unit) {
	collector.failingMu.Lock()
	defer collector.failingMu.Unlock()
	delete(collector.failing, unit.Key())
}

func (collector *Collector) purgeDroppedRegions(target Target) error {
	stored, err := collector.store.Regions(target.AccountID)
	if err != nil {
		return err
	}
	wanted := make(map[string]bool, len(target.Regions))
	for _, region := range cleanRegions(target.Regions) {
		wanted[region] = true
	}
	if len(wanted) == 0 {
		return nil
	}
	for _, region := range stored {
		if wanted[region] {
			continue
		}
		if err := collector.store.PurgeRegion(target.AccountID, region); err != nil {
			return err
		}
		collector.logf("aws collect: account=%s region=%s purged after leaving the selection", target.AccountID, region)
	}
	return nil
}

// hasRead reports whether the unit has a stored generation. Once it has
// one it is remembered, so the store is asked at most until then.
// A store that cannot answer is not taken for "never read": the run counts
// as steady.
func (collector *Collector) hasRead(unit model.Unit) bool {
	if _, ok := collector.readOnce.Load(unit.Key()); ok {
		return true
	}
	known := collector.generationKnown
	if known == nil {
		known = collector.store.GenerationKnown
	}
	read, err := known(unit)
	if err != nil {
		return true
	}
	if read {
		collector.readOnce.Store(unit.Key(), true)
	}
	return read
}

// forgetReads drops what this process knows of an account's stored
// generations: a purged account read again starts with first reads.
func (collector *Collector) forgetReads(account string) {
	if collector == nil {
		return
	}
	collector.readOnce.Range(func(key, _ any) bool {
		if name, ok := key.(string); ok && strings.HasPrefix(name, account+"/") {
			collector.readOnce.Delete(key)
		}
		return true
	})
}
