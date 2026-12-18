package collect

import (
	"context"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/awsauth"
	"github.com/VersusControl/versus-incident/pkg/logging"
)

// ledgerFlushTimeout bounds the ledger write a stopping scheduler makes.
const ledgerFlushTimeout = 5 * time.Second

// schedulerTick is how often the scheduler looks for due work.
const schedulerTick = 10 * time.Second

// kindOrder runs health first so a first sync shows what is broken early,
// then changes, then the slower inventory, then the policy reads.
var kindOrder = []Kind{KindHealth, KindChanges, KindInventory, KindPolicy}

// Scheduler runs the collector for every connected account on its interval
// per kind. One goroutine does all the work, account after account, so the
// collectors never compete with each other for an account's budget.
type Scheduler struct {
	collector *Collector
	targets   func(context.Context) []Target
	intervals func() Intervals
	enabled   func() bool
	now       func() time.Time
	tick      time.Duration
	accounts  func(context.Context) ([]string, error)

	// callTarget is the daily call target per account and callTotals
	// reads each account's calls in the last 24 hours from the ledger.
	// Without both nothing is ever stretched.
	callTarget func() int
	callTotals func(ctx context.Context, since time.Time) (map[string]int64, error)
	// callHistory reads, per account, what the call ledger holds since a
	// time: where its record starts and the re-reads of named resources,
	// whatever process or replica made them.
	callHistory func(ctx context.Context, since time.Time) (map[string]CallHistory, error)
	// callWindow reads, per account, the steady calls the ledger holds
	// between two times; pacing is each account's governor that holds them
	// to the target's pace (pacing.go).
	callWindow func(ctx context.Context, from, to time.Time) (map[string]int64, error)
	callFirst  func(ctx context.Context, account string) (time.Time, bool, error)
	// steadyWindow reads the steady calls between two times, which tell a
	// warm-up's front-load from overspend.
	steadyWindow func(ctx context.Context, from, to time.Time) (map[string]int64, error)
	paceHours    map[paceHourKey]float64
	// paceForwards holds, for the pass under way, each account's forward
	// room once it has a whole day on record (paceForward).
	paceForwards map[string]float64
	// paceFlushes is the collector's count of held-count writes the kept
	// hours were read after.
	paceFlushes int64
	// recentPricing is set while a headroom check projects the day with
	// change polls priced at their recent runs.
	// paceReads and paceFirsts are the ledger reads of the pass in
	// progress (windowRead, firstRead).
	paceReads     map[paceRead]map[string]int64
	paceFirsts    map[string]paceFirst
	recentPricing bool
	pacing        map[string]*pacing
	// budgets is each account's backstop for the pass under way
	// (backstopStart), and errorf writes the line of an account whose
	// floors alone run over the cap.
	budgets map[string]*budgetHold
	errorf  func(format string, args ...any)
	// floorsLatched is, per account, whether its floors alone run over the
	// daily call budget, held until they are clearly under it for a while
	// (latchFloorsOver).
	floorsLatched map[string]*floorsLatch
	// neverRead reports whether a unit's next committed run is its first
	// read, the read the cap does not count on an account's first day; nil
	// asks the collector (hasRead).
	neverRead func(model.Unit) bool
	// paceOff keeps the pacing governor's level at none, so the backstop
	// alone holds the cap.
	paceOff bool
	// changes reads the change feed that drives re-reads; nil reads the
	// collector's store.
	changes func(ctx context.Context, account string, since, until time.Time) ([]model.Change, error)

	mu      sync.Mutex
	policy  map[string]policyState
	pending map[string]bool
	// units is each unit's state from this process's own runs.
	units map[string]*unitState
	// policyChanged holds policy units a change made stale, and
	// policyStale what in them: named resources or the whole unit.
	policyChanged map[string]bool
	policyStale   map[string]*staleItems
	// observedSince is when this process first read each account's change
	// feed: what this process holds in memory (re-reads, hot spells) is
	// scaled to a day over the time since. history is what the call
	// ledger holds of the account (read with the totals): its re-reads are
	// scaled over the time since its record starts, so a restart does not
	// start a new first day.
	observedSince map[string]time.Time
	history       map[string]CallHistory
	// planViews are, per account, the projected day the plan in force was
	// chosen from, and why.
	planViews map[string]PlanView
	// seen holds, per account, the change IDs already acted on and when
	// they were first seen; scanned is the last scan of the feed.
	seen    map[string]map[string]time.Time
	scanned map[string]time.Time
	// totals caches the ledger's 24-hour totals per account, and
	// stretched the factor each account runs at: it rises when the
	// account is over its target and falls only below StretchRelease of
	// it.
	totals    map[string]int64
	totalsAt  time.Time
	stretched map[string]int
	// ledgerStretch is the inventory stretch the ledger's last 24 hours
	// alone call for, per account, held until they fall below
	// StretchRelease of the target. A stretch the projected day chose is
	// not held by it.
	ledgerStretch map[string]int
	// plans are the stretch each account runs at, from its projected day
	// against the daily target; levels the index in stretchLevels.
	plans  map[string]StretchPlan
	levels map[string]int
	// feedsDown holds the account Regions ("account/region") whose change
	// feed cannot drive re-reads.
	feedsDown map[string]bool
	// fallbackEvery is, per account, the interval the reads an exposure or
	// identity rule needs fall back to while a change feed leaves stretches
	// unread, zero when none fits the daily target.
	fallbackEvery map[string]time.Duration
	// hardFallbacks is, per account, its feed-down fallback (hardFallback).
	hardFallbacks map[string]*hardChoice
	// seeded holds the accounts whose units were given their stored last
	// runs (seedFromStore).
	seeded map[string]bool
	// unpriced holds the accounts seedFromStore seeded whose units the
	// call ledger has not priced yet (priceSeeded).
	unpriced map[string]bool
	// woken holds, per account Region, until when a change event there
	// keeps a quiet Region on the normal cadence.
	woken map[string]time.Time
	// holder names this scheduler's claims on units in a store several
	// replicas share; feedReadAt is when any replica last polled each
	// account's change feed, as the shared store recorded it.
	holder     string
	feedReadAt map[string]time.Time
	// unscanned is, per account, when the oldest poll of its change feed
	// started that no successful scan has read since: a scan that fails
	// leaves it, so the next scan marks that poll's changes too.
	unscanned map[string]time.Time
	// sharedRead holds the accounts whose shared unit records this process
	// has read; unitRecords reads them (nil: the store).
	sharedRead  map[string]bool
	unitRecords func(ctx context.Context, account string) ([]snapshot.UnitRecord, error)
	// guards is, per account, its purge epoch when the current pass
	// started: the pass's claims are refused once the account or one of
	// its Regions is purged.
	guards map[string]*uint64
	// releaseUnits ends a pass's claims, and seeHolderAt marks this
	// replica running, at the start of a pass (pass) and on every tick of
	// its heartbeat (nil: the store). beating are the accounts of the
	// latest pass, which the heartbeat marks.
	releaseUnits func(ctx context.Context, account string, released []snapshot.UnitRelease) error
	seeHolderAt  func(ctx context.Context, account string, pass bool) error
	beating      []string
	// renewEvery is how often a running read renews its claims, and
	// renewClaims renews them (nil: the store). warnf writes the warning
	// a read stopped for its claims logs; claimWarnings throttles it.
	renewEvery    time.Duration
	renewClaims   func(ctx context.Context, account string, units []model.Unit) (int, error)
	warnf         func(format string, args ...any)
	claimWarnings map[string]*claimWarning
	// syncUnits runs the units a pass found due; nil runs the collector.
	syncUnits func(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error)
	wake      chan struct{}
	stopped   chan struct{}
	once      sync.Once
}

// SchedulerOption adjusts a Scheduler.
type SchedulerOption func(*Scheduler)

// WithSchedulerClock injects the clock that decides what is due.
func WithSchedulerClock(now func() time.Time) SchedulerOption {
	return func(scheduler *Scheduler) {
		if now != nil {
			scheduler.now = now
		}
	}
}

// WithAccounts names every connected account. Stored data for any other
// account (removed from config or deleted elsewhere) is purged on each pass.
// When the list cannot be read nothing is purged.
func WithAccounts(accounts func(context.Context) ([]string, error)) SchedulerOption {
	return func(scheduler *Scheduler) { scheduler.accounts = accounts }
}

// WithTick sets how often the loop looks for due work.
func WithTick(tick time.Duration) SchedulerOption {
	return func(scheduler *Scheduler) {
		if tick > 0 {
			scheduler.tick = tick
		}
	}
}

// WithCallTarget sets the daily call target the account's projected day
// is held to, and totals, the account's calls in the last 24 hours as the
// call ledger stores them, without the catch-up row (CatchUpSource): over
// the target they stretch the inventory and policy cadences with every
// cheaper stretch. Health is never stretched.
func WithCallTarget(target func() int, totals func(ctx context.Context, since time.Time) (map[string]int64, error)) SchedulerOption {
	return func(scheduler *Scheduler) {
		scheduler.callTarget = target
		scheduler.callTotals = totals
	}
}

// WithCallHistory sets how the scheduler learns, per account, what the
// call ledger holds within the window from since: where its record starts
// and the re-reads of named resources by unit. The projected day prices
// re-reads by them, every replica's and every earlier process's, scaled
// over that record rather than over this process's uptime.
func WithCallHistory(history func(ctx context.Context, since time.Time) (map[string]CallHistory, error)) SchedulerOption {
	return func(scheduler *Scheduler) { scheduler.callHistory = history }
}

// WithChangeFeed replaces the change feed the scheduler reads to re-read
// changed units; the default reads the collector's store.
func WithChangeFeed(read func(ctx context.Context, account string, since, until time.Time) ([]model.Change, error)) SchedulerOption {
	return func(scheduler *Scheduler) {
		if read != nil {
			scheduler.changes = read
		}
	}
}

// NewScheduler builds a scheduler. targets lists the accounts to read with
// their credentials; intervals and enabled are read live on every pass.
func NewScheduler(collector *Collector, targets func(context.Context) []Target, intervals func() Intervals, enabled func() bool, options ...SchedulerOption) *Scheduler {
	scheduler := &Scheduler{
		collector:     collector,
		targets:       targets,
		intervals:     intervals,
		enabled:       enabled,
		now:           time.Now,
		tick:          schedulerTick,
		policy:        make(map[string]policyState),
		pending:       make(map[string]bool),
		units:         make(map[string]*unitState),
		policyChanged: make(map[string]bool),
		policyStale:   make(map[string]*staleItems),
		observedSince: make(map[string]time.Time),
		history:       make(map[string]CallHistory),
		ledgerStretch: make(map[string]int),
		pacing:        make(map[string]*pacing),
		budgets:       make(map[string]*budgetHold),
		floorsLatched: make(map[string]*floorsLatch),
		errorf:        logging.Errorf,
		paceHours:     make(map[paceHourKey]float64),
		paceForwards:  make(map[string]float64),
		planViews:     make(map[string]PlanView),
		seen:          make(map[string]map[string]time.Time),
		stretched:     make(map[string]int),
		plans:         make(map[string]StretchPlan),
		levels:        make(map[string]int),
		feedsDown:     make(map[string]bool),
		woken:         make(map[string]time.Time),
		fallbackEvery: make(map[string]time.Duration),
		hardFallbacks: make(map[string]*hardChoice),
		seeded:        make(map[string]bool),
		paceReads:     make(map[paceRead]map[string]int64),
		paceFirsts:    make(map[string]paceFirst),
		unpriced:      make(map[string]bool),
		scanned:       make(map[string]time.Time),
		holder:        newHolder(),
		feedReadAt:    make(map[string]time.Time),
		unscanned:     make(map[string]time.Time),
		guards:        make(map[string]*uint64),
		sharedRead:    make(map[string]bool),
		renewEvery:    claimRenewEvery,
		warnf:         logging.Warnf,
		claimWarnings: make(map[string]*claimWarning),
		wake:          make(chan struct{}, 1),
		stopped:       make(chan struct{}),
	}
	for _, option := range options {
		option(scheduler)
	}
	return scheduler
}

// Collector returns the collector the scheduler runs.
func (scheduler *Scheduler) Collector() *Collector { return scheduler.collector }

// Trigger asks for a full sync of one account on the next pass, for example
// right after it is connected so the first sync fills in live.
func (scheduler *Scheduler) Trigger(accountID string) {
	if scheduler == nil {
		return
	}
	scheduler.mu.Lock()
	scheduler.pending[accountID] = true
	scheduler.mu.Unlock()
	select {
	case scheduler.wake <- struct{}{}:
	default:
	}
}

// Start runs the loop until ctx ends. It is inert when collection is off;
// the loop re-reads the switch on every pass, so turning it on at runtime
// takes effect without a restart.
func (scheduler *Scheduler) Start(ctx context.Context) {
	if scheduler == nil || ctx == nil {
		return
	}
	go func() {
		defer scheduler.once.Do(func() { close(scheduler.stopped) })
		// Counts a failed ledger write kept are written once more on the
		// way out, best effort.
		defer func() {
			flush, cancel := context.WithTimeout(context.Background(), ledgerFlushTimeout)
			defer cancel()
			_ = scheduler.collector.FlushLedger(flush)
		}()
		// The heartbeat marks this replica running on every tick, beside
		// passes however long they take, and stops before the loop is
		// reported stopped, so the other replicas stop counting it within
		// a few ticks.
		beats, stopBeats := context.WithCancel(ctx)
		beaten := make(chan struct{})
		ticker := time.NewTicker(scheduler.tick)
		go func() {
			defer close(beaten)
			defer ticker.Stop()
			scheduler.beatLoop(beats, ticker.C)
		}()
		defer func() {
			stopBeats()
			<-beaten
		}()
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			case <-scheduler.wake:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
			}
			scheduler.RunDue(ctx)
			timer.Reset(scheduler.tick)
		}
	}()
}

// Stopped closes once the loop started by Start has exited.
func (scheduler *Scheduler) Stopped() <-chan struct{} { return scheduler.stopped }

// RunDue runs every unit that is due for every target, once. Health runs
// first so a first sync shows what is broken early, then the change poll,
// whose new changes mark the units they make stale, then inventory and the
// policy reads. A trigger runs every unit but the policy reads, which keep
// their own cadence in the store.
func (scheduler *Scheduler) RunDue(ctx context.Context) {
	if scheduler.enabled != nil && !scheduler.enabled() {
		return
	}
	scheduler.purgeRemovedAccounts(ctx)
	intervals := scheduler.intervals().Effective()
	targets := scheduler.targets(ctx)
	scheduler.beatAccounts(targets)
	for _, target := range targets {
		if ctx.Err() != nil {
			return
		}
		scheduler.mu.Lock()
		forced := scheduler.pending[target.AccountID]
		delete(scheduler.pending, target.AccountID)
		scheduler.mu.Unlock()
		shared := scheduler.sharesUnits()
		if !shared {
			scheduler.seedFromStore(ctx, target, intervals)
			scheduler.priceSeeded(ctx, target.AccountID)
		}
		if shared {
			scheduler.seeHolder(ctx, target.AccountID, true)
			scheduler.guardPass(ctx, target.AccountID)
			scheduler.refreshShared(ctx, target)
		}
		scheduler.pace(ctx, target)
		plan := scheduler.planFor(ctx, target, intervals)
		floorPages := scheduler.backstopStart(ctx, target, intervals, plan)
		if floorPages {
			// Held by the backstop, the health reads run at the cadence its
			// reserve prices them at.
			plan = floorPlan(plan)
		}
		scheduler.hardFallback(target, intervals)
		target.healthStretch = plan.Healthy
		target.changeShare, target.changePageShare, target.changesOver, target.changeFallback = scheduler.changeShare(target, intervals)
		target.changeCosts = scheduler.changeCosts(target, intervals)
		target.changeSqueeze, target.changeRelease, target.changeHeadroom = scheduler.changeSqueeze(target, intervals)
		target.changeBusy = scheduler.changeBusy(target, intervals)
		target.changeFloods = scheduler.changeFloods(target)
		scheduler.mu.Lock()
		level, live := scheduler.pacingOf(target.AccountID)
		target.changePaced = budgetSlowsFeeds(live, scheduler.budgets[target.AccountID])
		scheduler.mu.Unlock()
		target.changeGoverned = level > paceNone
		target.changeBudget = scheduler.backstopCause(target.AccountID)
		target.changeHeld = floorPages
		target.changeSqueezeAll = live >= paceSqueeze

		for _, kind := range kindOrder {
			switch kind {
			case KindPolicy:
				if !scheduler.runPolicy(ctx, target, intervals.Policies*time.Duration(plan.Inventory), forced) {
					return
				}
			case KindChanges:
				polledFrom := scheduler.now()
				ran, ok := scheduler.runUnitsReport(ctx, target, kind, intervals, plan, forced)
				if !ok {
					return
				}
				// With replicas, each reads what another's poll stored too,
				// but marks for re-reading only what its own polls stored,
				// from the oldest poll no scan has read yet. The first scan
				// after a start marks every change no committed whole read
				// covers: nothing else re-reads what changed while it was
				// down.
				scheduler.mu.Lock()
				if _, waiting := scheduler.unscanned[target.AccountID]; ran && !waiting {
					scheduler.unscanned[target.AccountID] = polledFrom
				}
				from, waiting := scheduler.unscanned[target.AccountID]
				scheduler.mu.Unlock()
				// A single process that started from the stored records
				// (seedFromStore) marks like a replica after its start: its
				// units did not all run.
				scheduler.mu.Lock()
				restart := shared || scheduler.seeded[target.AccountID]
				scheduler.mu.Unlock()
				marks := changeMarks{all: !shared, restart: restart, regions: target.Regions}
				if shared && waiting {
					marks.from = from
				}
				if waiting || shared && scheduler.feedMoved(target.AccountID) {
					scheduler.checkFeeds(target)
					scheduler.hardFallback(target, intervals)
					if scheduler.scanFeed(ctx, target.AccountID, intervals, marks) {
						scheduler.mu.Lock()
						delete(scheduler.unscanned, target.AccountID)
						scheduler.mu.Unlock()
					}
				}
			default:
				if !scheduler.runUnits(ctx, target, kind, intervals, plan, forced) {
					return
				}
			}
		}
	}
}

// Cadence returns the interval one unit runs at now, as this process
// schedules it.
func (scheduler *Scheduler) Cadence(unit model.Unit) UnitCadence {
	now := scheduler.now()
	scheduler.mu.Lock()
	var state unitState
	if known := scheduler.units[unit.Key()]; known != nil {
		state = *known
	}
	quiet := scheduler.quietRegion(unit.Account, unit.Region, now)
	scheduler.mu.Unlock()
	plan := StretchPlan{Inventory: scheduler.stretchFactor(context.Background(), unit.Account)}
	if scheduler.callTarget != nil {
		for _, target := range scheduler.targets(context.Background()) {
			if target.AccountID == unit.Account {
				plan = scheduler.planFor(context.Background(), target, scheduler.intervals())
			}
		}
	}
	scheduler.mu.Lock()
	fallback := scheduler.fallbackOf(unit, scheduler.intervals(), now)
	scheduler.mu.Unlock()
	return planCadenceWith(unit, &state, scheduler.intervals(), plan, now, fallback, quiet)
}

// sync runs the units a pass found due.
func (scheduler *Scheduler) sync(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
	if scheduler.syncUnits != nil {
		return scheduler.syncUnits(ctx, target, kinds, only)
	}
	return scheduler.collector.sync(ctx, target, kinds, only)
}

// quietRegion reports whether an account's Region is quiet at now: turned
// on, every unit planned there has committed a run, none found anything
// someone put there or a detection service that is on, its change feed and
// the account's global one can drive re-reads, and no change event there
// woke it within QuietWakeFor. The global units and the change feed never
// count as units.
// The caller holds scheduler.mu.
func (scheduler *Scheduler) quietRegion(account, region string, now time.Time) bool {
	// With the Region's change feed, or the account's global one, down
	// (denied, cut short or behind), no write could wake it.
	if scheduler.feedsDown[account+"/"+region] || scheduler.feedsDown[account+"/"+model.GlobalRegion] {
		return false
	}
	return scheduler.quietFloor(account, region, now)
}

// quietFloor reports whether a Region's health reads keep the quiet
// cadence while the backstop holds the account: quiet as quietRegion has
// it, its change feed aside. Reading a quiet Region's health faster while
// its feed is down stands in for the feed, as the feed-down fallback does,
// and waits with the other deferrable reads. The caller holds
// scheduler.mu.
func (scheduler *Scheduler) quietFloor(account, region string, now time.Time) bool {
	if region == "" || region == model.GlobalRegion || now.Before(scheduler.woken[account+"/"+region]) {
		return false
	}
	// The Region's units are those Plan lists for it: one per regional
	// spec, for a Region name Plan accepts as given.
	if strings.TrimSpace(region) != region || awsauth.ValidateRegion(region) != nil {
		return true
	}
	for _, service := range regionalServices {
		state := scheduler.units[model.Unit{Account: account, Region: region, Service: service}.Key()]
		if state == nil || !state.committed || state.off || state.workload {
			return false
		}
	}
	return true
}

// regionalServices are the services of the regional specs, in spec order:
// a Region's units bar its change feed. quietFloor walks them for every
// Region and unit the scheduler prices on a tick, without building the
// Region's plan each time.
var regionalServices = func() []string {
	var services []string
	for _, entry := range specs {
		if !entry.global {
			services = append(services, entry.service)
		}
	}
	return services
}()

// feedDown reports whether the change feed of a unit's Region cannot drive
// re-reads; a global unit follows the account's global stream.
func (scheduler *Scheduler) feedDown(unit model.Unit) bool {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	return scheduler.fallbackOf(unit, scheduler.intervals(), scheduler.now()).every > 0
}

// fallbackOf is the fallback a unit runs on: FeedFallbackInterval for the
// inventory of a Region whose change feed is down (denied, failing or
// more than FeedLagLimit behind), or, for a read an exposure or identity
// rule needs whose change feed leaves stretches unread (partialFeed), the
// account's fallback interval in force, which the daily target bounds (zero
// when even its widest step does not fit). The caller holds scheduler.mu.
func (scheduler *Scheduler) fallbackOf(unit model.Unit, intervals Intervals, now time.Time) unitFallback {
	if scheduler.feedsDown[unit.Account+"/"+unit.Region] {
		// The fallback of a feed that is down runs at the step the pacing
		// governor's room allows (hardFallback), or not at all: never on an
		// interval no one priced.
		if choice := scheduler.hardFallbacks[unit.Account]; choice != nil && choice.running {
			return unitFallback{every: choice.every}
		}
		return unitFallback{}
	}
	if every := scheduler.fallbackEvery[unit.Account]; every > 0 {
		if partial, paged := scheduler.partialFeedWhy(unit, intervals, now); partial {
			return unitFallback{every: pagedFallback(every, paged), wide: true}
		}
	}
	return unitFallback{}
}

// partialFeed reports whether a read an exposure or identity rule needs
// may miss a change its feed did not read: a Regional unit when its
// Region's feed leaves stretches unread; the buckets and their policies,
// whose events every Region's feed carries, when any Region's does; and
// the other global reads when the feed that reads the global stream (the
// us-east-1 pair when it is read, the global pair otherwise) does. The
// caller holds scheduler.mu.
func (scheduler *Scheduler) partialFeed(unit model.Unit, intervals Intervals, now time.Time) bool {
	partial, _ := scheduler.partialFeedWhy(unit, intervals, now)
	return partial
}

// partialFeedWhy is partialFeed, and whether the feeds it follows are
// partial only because the page floor has cut their polls for
// pagedCutHold. The caller holds scheduler.mu.
func (scheduler *Scheduler) partialFeedWhy(unit model.Unit, intervals Intervals, now time.Time) (partial, paged bool) {
	if unit.Service == snapshot.ChangeService || !FeedsSecurityRules(unit.Service) {
		return false, false
	}
	base := intervals.Effective().Changes
	feed := func(region string) *unitState {
		return scheduler.units[model.Unit{Account: unit.Account, Region: region, Service: snapshot.ChangeService}.Key()]
	}
	if unit.Region != model.GlobalRegion {
		return feed(unit.Region).feedPartialWhy(base, now)
	}
	if unit.Service == "s3" || unit.Service == serviceS3Policy {
		prefix := unit.Account + "/"
		paged = true
		for key, state := range scheduler.units {
			if !strings.HasPrefix(key, prefix) || !strings.HasSuffix(key, "/"+snapshot.ChangeService) {
				continue
			}
			if one, onlyPaged := state.feedPartialWhy(base, now); one {
				partial, paged = true, paged && onlyPaged
			}
		}
		return partial, partial && paged
	}
	if home := feed(catalog.GlobalHomeRegion); home != nil {
		return home.feedPartialWhy(base, now)
	}
	return feed(model.GlobalRegion).feedPartialWhy(base, now)
}

// pagedFallback is the fallback interval of a read whose feed is partial:
// the account's step, or, when only the page floor's cuts make it partial,
// the widest step.
func pagedFallback(every time.Duration, paged bool) time.Duration {
	if paged {
		return max(every, fallbackSteps[len(fallbackSteps)-1])
	}
	return every
}

// runUnits runs the units of one kind that are due: never run here, made
// stale by a change, or past their interval. It reports false only when
// ctx ended.
func (scheduler *Scheduler) runUnits(ctx context.Context, target Target, kind Kind, intervals Intervals, plan StretchPlan, forced bool) bool {
	_, ok := scheduler.runUnitsReport(ctx, target, kind, intervals, plan, forced)
	return ok
}

// runUnitsReport is runUnits that also reports whether any unit ran. A
// unit whose last run did not commit is due at its retry time.
func (scheduler *Scheduler) runUnitsReport(ctx context.Context, target Target, kind Kind, intervals Intervals, plan StretchPlan, forced bool) (bool, bool) {
	now := scheduler.now()
	due := map[string]bool{}
	changeDriven := map[string]bool{}
	named := map[string][]string{}
	driven := map[string][]string{}
	// why is, per due unit, what its claim asks when replicas share it.
	why := map[string]claimWhy{}
	// unread are changes this replica noticed on units it waits to retry:
	// with replicas they are shared, so another one reads them now rather
	// than after the retry.
	unread := map[model.Unit]time.Duration{}
	shared := scheduler.sharesUnits()
	// planned is each unit's interval on this pass: a change poll stores
	// it as its pair's poll interval.
	planned := map[string]time.Duration{}
	switches := map[string]bool{}
	scheduler.mu.Lock()
	quiet := map[string]bool{}
	held := kind == KindHealth && scheduler.budgets[target.AccountID].pagesFloored()
	for _, region := range cleanRegions(target.Regions) {
		quiet[region] = scheduler.quietRegion(target.AccountID, region, now) || held && scheduler.quietFloor(target.AccountID, region, now)
	}
	for _, unit := range Plan(target.AccountID, target.Regions, kind) {
		state := scheduler.units[unit.Key()]
		cadenceState := state
		if cadenceState == nil {
			cadenceState = &unitState{}
		}
		if held {
			// Held by the backstop, a fast health spell runs at the normal
			// health cadence; it is back on the fast one once the hold ends.
			cadenceState = calmed(cadenceState)
		}
		every := planCadenceWith(unit, cadenceState, intervals, plan, now, scheduler.fallbackOf(unit, intervals, now), quiet[unit.Region]).Interval
		why[unit.Key()] = claimWhy{every: every, force: forced}
		planned[unit.Key()] = every
		switch {
		case forced || state == nil:
			due[unit.Key()] = true
		case shared && now.Before(state.unstoredUntil) && !state.off:
			// This replica's last attempt failed and the store did not
			// record it, so the shared record cannot make it wait: it
			// keeps off the unit until its own backoff ends, and shares a
			// change it noticed so another replica reads it.
			due[unit.Key()] = false
			if state.changed && state.markedAt.After(state.markShared) {
				unread[unit] = max(now.Sub(state.markedAt), time.Millisecond)
			}
		case shared && state.shared.pending() && !state.off:
			// An attempt failed since the last committed whole read, by
			// any replica: the unit's shared failure record says when
			// this replica may retry it, a change it noticed included.
			// A change it cannot read now is shared, so another replica
			// reads it.
			var changedAt time.Time
			if state.changed {
				changedAt = state.markedAt
				why[unit.Key()] = claimWhy{every: every, changed: max(now.Sub(state.markedAt), time.Nanosecond)}
			}
			due[unit.Key()] = !now.Before(state.shared.claimAt(changedAt, scheduler.yield()))
			if !due[unit.Key()] && state.changed && state.markedAt.After(state.markShared) {
				unread[unit] = max(now.Sub(state.markedAt), time.Millisecond)
			}
		case state.failures > 0 && !state.off:
			// A unit that is failing waits for its retry, even with a
			// change to read: the change stays marked until a run
			// commits. Only one process counts failures here: with
			// replicas the shared record does (above).
			due[unit.Key()] = !now.Before(state.retryAt)
			if state.changed {
				// The retry reads the change too: a committed whole read
				// since is the only thing that refuses it.
				why[unit.Key()] = claimWhy{every: every, changed: max(now.Sub(state.markedAt), time.Nanosecond)}
			}
			if !due[unit.Key()] && state.changed && state.markedAt.After(state.markShared) {
				unread[unit] = max(now.Sub(state.markedAt), time.Millisecond)
			}
		case state.changed && (FeedsSecurityRules(unit.Service) && state.stale.urgent() || now.Sub(state.changeReadAt) >= ChangeRereadWindow ||
			state.stale.laterDue(now)):
			// A unit a security rule reads is re-read on every poll that
			// names it. Any other: the first change after a quiet spell is
			// re-read at once, and the changes after it, inside
			// ChangeRereadWindow, wait and are read together at its end
			// (or by a run the cadence makes due). The re-read fetches only
			// the resources the changes named, when it can, unless the
			// cadence makes the whole unit due anyway: that run is the
			// cadence's, and the projected day counts it once, there.
			due[unit.Key()] = true
			onCadence := now.Sub(state.last) >= every
			changeDriven[unit.Key()] = !onCadence
			// Read unless a whole read started since the change was
			// noticed, by any replica.
			why[unit.Key()] = claimWhy{every: every, changed: max(now.Sub(state.markedAt), time.Nanosecond)}
			// A whole read that waited for the window is due with it.
			if arns := state.stale.targeted(); arns != nil && !onCadence && !state.stale.laterDue(now) {
				named[unit.Key()] = arns
			}
			if rotationServices[unit.Service] {
				driven[unit.Key()] = state.stale.changeIDs()
			}
		case !state.recheckAt.IsZero() && !now.Before(state.recheckAt):
			// The last run committed an answer AWS was still preparing.
			due[unit.Key()] = true
			why[unit.Key()] = claimWhy{every: every, force: true}
		case unit.Service == snapshot.ChangeService && state.pairEvery > 0 && every > state.pairEvery && now.Sub(state.last) >= state.pairEvery:
			// The change poll's interval grew (its Region went quiet), and
			// the pair's record last held the shorter one: the change list
			// judges the pair's coverage on it, so waiting the longer one
			// would read a pair still polled as not checked. The poll due
			// on the old cadence is the switch: under the pair's lock it
			// runs and stores the new interval only if the record still
			// holds a shorter one, so one replica makes it, and a poll that
			// stored nothing never counts as it.
			due[unit.Key()] = true
			switches[unit.Key()] = true
			why[unit.Key()] = claimWhy{every: state.pairEvery, force: forced}
		case now.Sub(state.last) >= every:
			due[unit.Key()] = true
		}
	}
	scheduler.mu.Unlock()
	if len(unread) > 0 && shared {
		scheduler.shareUnread(ctx, target.AccountID, unread, now)
	}
	for key, run := range due {
		if !run {
			delete(due, key)
		}
	}
	if kind != KindChanges {
		// What the backstop may defer: every read here but a health read on
		// its cadence.
		var deferrable []model.Unit
		for key := range due {
			if unit, ok := unitOfKey(key); ok && (kind != KindHealth || changeDriven[key]) {
				deferrable = append(deferrable, unit)
			}
		}
		if len(deferrable) > 0 {
			for _, unit := range scheduler.backstopDefers(target.AccountID, deferrable) {
				delete(due, unit.Key())
				delete(changeDriven, unit.Key())
				delete(named, unit.Key())
				delete(driven, unit.Key())
			}
		}
	}
	if len(due) == 0 {
		return false, true
	}
	var claimed map[string]model.Unit
	keeper := &claimKeeper{ctx: ctx}
	if scheduler.sharesUnits() {
		// Replicas sharing the store read each due unit once: this one
		// reads only the units it claims.
		claimed = scheduler.claimDue(ctx, target.AccountID, due, why, now)
		for key := range changeDriven {
			if !due[key] {
				delete(changeDriven, key)
				delete(named, key)
				delete(driven, key)
			}
		}
		if len(due) == 0 {
			return false, true
		}
		keeper = scheduler.keepClaims(ctx, target.AccountID, claimed)
	}
	// The renewals stop however the read ends, a panic included.
	defer keeper.stop()
	if len(named) > 0 {
		target.named = named
	}
	if len(driven) > 0 {
		target.driven = driven
	}
	target.rereads = trueKeys(changeDriven)
	target.cadences = make(map[string]time.Duration, len(due))
	for key := range due {
		target.cadences[key] = planned[key]
		if switches[key] {
			if target.switches == nil {
				target.switches = map[string]bool{}
			}
			target.switches[key] = true
		}
	}
	report, err := scheduler.sync(keeper.ctx, target, []Kind{kind}, due)
	scheduler.backstopSpend(target.AccountID, report)
	lost := keeper.stop()
	if err != nil && ctx.Err() != nil {
		scheduler.releaseClaims(target.AccountID, claimed, why, intervals, Report{})
		return true, false
	}
	if lost != nil {
		// The claims ran out or passed to another replica mid-read: what
		// had not committed was stopped, and the read records nothing
		// but what did.
		report = committedOnly(report)
		scheduler.warnLostClaims(target.AccountID, len(claimed), lost)
		scheduler.note(report, intervals, now)
		scheduler.noteChangeReads(report, changeDriven, now)
		scheduler.releaseClaims(target.AccountID, claimed, why, intervals, Report{})
		return true, true
	}
	scheduler.note(report, intervals, now)
	scheduler.noteChangeReads(report, changeDriven, now)
	scheduler.releaseClaims(target.AccountID, claimed, why, intervals, report)
	return true, true
}

// noteChangeReads records the re-reads changes drove in one pass, with the
// calls each made: the projected day counts them, as they repeat while the
// account keeps changing.
func (scheduler *Scheduler) noteChangeReads(report Report, driven map[string]bool, now time.Time) {
	if len(driven) == 0 {
		return
	}
	calls := map[string]int{}
	whole := map[string]bool{}
	for _, unit := range report.Units {
		calls[unit.Unit.Key()] += unit.Calls
		whole[unit.Unit.Key()] = unit.Named == 0
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	for key, changeDriven := range driven {
		if state := scheduler.units[key]; state != nil && changeDriven {
			state.changeReadAt = now
			state.changeReads = append(state.changeReads, changeRead{at: now, calls: calls[key], whole: whole[key]})
		}
	}
}

// note records what each unit run said: when it ran, whether its Region or
// plan is off, and whether a health unit is unhealthy, which keeps it on
// the fast cadence for an hour after it is clear.
func (scheduler *Scheduler) note(report Report, intervals Intervals, now time.Time) {
	// With replicas the store keeps the unit's failures (releaseClaims).
	shared := scheduler.sharesUnits()
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	for _, unit := range report.Units {
		state := scheduler.units[unit.Unit.Key()]
		if state == nil {
			state = &unitState{}
			scheduler.units[unit.Unit.Key()] = state
		}
		if unit.Deferred {
			// Other replicas kept committing the unit while it merged named
			// records: nothing was written, and what changed stays to read.
			continue
		}
		if unit.Unit.Service == snapshot.ChangeService && (unit.Outcome == OutcomeCommitted || unit.Waiting || unit.ReadEvery > 0) {
			state.readEvery = unit.ReadEvery
		}
		if unit.Unit.Service == snapshot.ChangeService && unit.PairEvery > 0 && !unit.Busy {
			// What the pair's shared record holds, as the poll found or
			// left it.
			state.pairEvery = unit.PairEvery
		}
		if unit.Waiting {
			// A Region read more slowly was polled less than its interval
			// ago, by any replica or an earlier process: its cadence runs
			// from that poll, and this skip is no run to price.
			if !unit.PolledAt.IsZero() {
				state.last = unit.PolledAt
			}
			state.busySince, state.busyLogged = time.Time{}, false
			continue
		}
		if unit.Busy {
			// Another replica held the lock: nothing was read, so the
			// unit is not done and stays due for the next pass. A streak
			// that outlasts the unit's interval is logged once.
			if state.busySince.IsZero() {
				state.busySince = now
			}
			interval := cadenceOf(unit.Unit, state, intervals, 1, now).Interval
			if !state.busyLogged && now.Sub(state.busySince) >= interval {
				state.busyLogged = true
				scheduler.collector.logf("aws collect: account=%s region=%s service=%s not read for %s: another replica holds its poll lock; "+
					"check that every replica sharing this database is running and not stuck", unit.Unit.Account, unit.Unit.Region, unit.Unit.Service,
					now.Sub(state.busySince).Truncate(time.Second))
			}
			continue
		}
		state.busySince, state.busyLogged = time.Time{}, false
		if unit.Named == 0 {
			// A re-read of a few named resources leaves the whole read's
			// cadence where it was.
			state.last = now
		}
		if unit.FirstRead || unit.Backlog {
			state.oneTimeAt = now
		}
		// Catch-up calls do not repeat: the steady average leaves them out
		// (the ledger keeps them under CatchUpSource, which the floor's
		// totals leave out).
		switch {
		case unit.Unit.Service == snapshot.ChangeService:
			state.measureCycle(unit.Calls-unit.CatchUp, now, unit.PolledEvery, unit.Cut, unit.Paced, unit.Events, unit.ReadMinutes)
			state.polls[len(state.polls)-1].cutRate = unit.CutRate
		case unit.Named > 0:
			// A re-read of a few named resources says nothing of what a
			// whole run costs: it is priced as a change-driven re-read.
		case unit.Partial:
			state.measurePartial(unit.Calls)
		default:
			state.measure(unit.Calls - unit.CatchUp)
			if unit.PartialCalls > 0 && !state.partialMeasured {
				// What a run on the fast cadence will cost, until one runs.
				state.partialCalls = float64(unit.PartialCalls)
			}
		}
		state.recheckAt = unit.RecheckAt
		state.off = unit.ErrorCode == awsauth.ErrRegionDisabled.Error() || unit.ErrorCode == CodeNotOnPlan
		if unit.Outcome == OutcomeCommitted {
			state.workload, state.committed = unit.Workload, true
		}
		if unit.Outcome == OutcomeCommitted && unit.Named == 0 {
			state.wholeReadAt = now
		}
		if unit.Outcome == OutcomeCommitted && unit.Named == 0 {
			// Only a committed whole read clears the unit's failures; a
			// re-read of named resources leaves them, its retry time
			// included.
			state.shared = sharedFailure{}
		}
		switch {
		case unit.Outcome == OutcomeCommitted || unit.Outcome == OutcomeSkipped:
			later, laterSince := unit.Named > 0 && state.stale.later, state.stale.laterSince
			state.changed = false
			state.stale = staleItems{}
			state.failures, state.retryAt = 0, time.Time{}
			if later {
				// A re-read of named resources ran before the whole read
				// that waits for the window: that one is still to run.
				state.changed, state.stale.later, state.stale.laterSince = true, true, laterSince
			}
			if len(unit.Held) > 0 {
				// Another replica's generation holds these as it may have
				// read them later: they are read again on the next poll.
				state.changed = true
				state.stale.add(unit.Held, true)
			}
		case !state.off && !shared:
			// The run did not commit: a change it was to read stays
			// unread, and the unit retries soon rather than a full
			// interval later, so a permission granted now shows within
			// the backoff.
			state.failures++
			interval := cadenceOf(unit.Unit, state, intervals, 1, now).Interval
			state.retryAt = now.Add(retryBackoff(unit.Unit, state.failures, intervals, interval, unit.NeverRead))
		}
		if unit.Outcome == OutcomeCommitted && unit.Unhealthy {
			state.heat(now, now.Add(intervals.HotFor))
		}
	}
}

// changeScanOverlap re-reads the newest stretch of the feed on each scan,
// because CloudTrail delivers events late. IDs already acted on are not
// acted on again.
const changeScanOverlap = 2 * time.Hour

// scanChanges reads the account's new changes from the feed and marks the
// units they make stale: an inventory or identity unit is read again on
// this pass, a policy unit only for an event that can change a policy,
// and a health unit goes on the fast cadence for an hour from the change.
// The first scan of a process only learns what is there: every unit runs
// once at start anyway.
func (scheduler *Scheduler) scanChanges(ctx context.Context, account string, intervals Intervals) {
	scheduler.scanFeed(ctx, account, intervals, changeMarks{all: true})
}

// scanFeed is scanChanges with marks saying which of the changes mark units
// for re-reading: with replicas sharing the store, every replica reads
// every change (a health spell, a Region woken), but only the replica whose
// poll stored a change re-reads what it changed, so no change is re-read
// twice. It reports whether it read the feed: a scan that could not
// leaves what it was to mark to the next one.
//
// A scan reads back changeScanOverlap, or to changeLateness before the
// last scan when that is earlier, so an event delivered late after a gap
// shorter than the overlap is read; never past the change lookback. After
// a gap the overlap does not cover: the first scan after a start that marks (shared claims), or a
// scan more than changeScanOverlap after the last one read the feed (its
// passes skipped, or the store out of reach, with the process up). That
// scan reaches back to the oldest committed whole read of the account's
// units, within the change lookback, so a change stored while no scan ran
// is marked; readSince still skips what a read already holds.
func (scheduler *Scheduler) scanFeed(ctx context.Context, account string, intervals Intervals, marks changeMarks) bool {
	now := scheduler.now()
	ahead := scheduler.collector.clockAhead(account)
	since := now.Add(-changeScanOverlap)
	scheduler.mu.Lock()
	last, before := scheduler.scanned[account]
	if !before && marks.restart && !scheduler.sharedRead[account] {
		// The first scan after a start marks what no committed whole
		// read covers, which it learns from the shared records: without
		// them it waits for a pass that reads them.
		scheduler.mu.Unlock()
		return false
	}
	if before {
		// An event CloudTrail delivered late, up to changeLateness after
		// it happened, may be older than the overlap when the last scan
		// was over an hour and a half ago.
		if from := last.Add(-changeLateness); from.Before(since) {
			since = from
		}
	}
	if !before && marks.restart || before && now.Sub(last) > changeScanOverlap {
		if reach := scheduler.scanReach(account, marks.regions, now, ahead); reach.Before(since) {
			since = reach
		}
	}
	if floor := now.Add(-scheduler.changeLookback()); since.Before(floor) {
		since = floor
	}
	scheduler.mu.Unlock()
	changes, recorded, err := scheduler.readChanges(ctx, account, since, now.Add(time.Minute))
	if err != nil {
		return false
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	scheduler.scanned[account] = now
	if _, ok := scheduler.observedSince[account]; !ok {
		scheduler.observedSince[account] = now
	}
	seen := scheduler.seen[account]
	if seen == nil {
		seen = map[string]time.Time{}
		scheduler.seen[account] = seen
	}
	for id, at := range seen {
		if now.Sub(at) > 2*changeScanOverlap {
			delete(seen, id)
		}
	}
	for _, change := range changes {
		if _, known := seen[change.ID]; known {
			continue
		}
		seen[change.ID] = now
		// The first scan of a process only learns the feed, unless units
		// do not all run at start (shared claims): then it marks every
		// change no committed whole read covers (readSince below).
		marking := before && marks.marks(change, recorded) || !before && marks.restart
		for _, unit := range unitsForChange(change) {
			if before && change.ErrorCode == "" && unit.Region != model.GlobalRegion && unit.Region == change.Region {
				// A write in the Region: a quiet Region is read on the
				// normal cadence again, at least for QuietWakeFor.
				key := account + "/" + unit.Region
				if until := now.Add(QuietWakeFor); until.After(scheduler.woken[key]) {
					scheduler.woken[key] = until
				}
			}
			state := scheduler.units[unit.Key()]
			switch KindOf(unit.Service) {
			case KindHealth:
				if until := change.Time.Add(intervals.HotFor); now.Before(until) {
					if state == nil {
						state = &unitState{}
						scheduler.units[unit.Key()] = state
					}
					state.heat(now, until)
				}
			case KindPolicy:
				if marking && !readSince(state, change, ahead) {
					scheduler.policyChanged[unit.Key()] = true
					stale := scheduler.policyStale[unit.Key()]
					if stale == nil {
						stale = &staleItems{}
						scheduler.policyStale[unit.Key()] = stale
					}
					stale.add(namedFor(change, unit))
				}
			default:
				if marking && state != nil && !readSince(state, change, ahead) {
					state.changed, state.markedAt = true, now
					if arns, ok := namedFor(change, unit); !ok && wholeLater(change, unit) {
						state.stale.readLater(now)
					} else {
						state.stale.add(arns, ok)
					}
					state.stale.drove(change.ID)
				}
			}
		}
	}
	return true
}

// scanReach is how far back a scan after a gap reads the feed: to just
// before the oldest committed whole read of the account's planned units in
// regions (every unit the scheduler knows of the account when regions is
// nil), so every change no such read holds is in reach, and never further
// back than the change lookback. A unit never read whole is left out: its
// first whole read reads everything. The caller holds scheduler.mu.
func (scheduler *Scheduler) scanReach(account string, regions []string, now time.Time, ahead time.Duration) time.Time {
	floor := now.Add(-scheduler.changeLookback())
	var oldest time.Time
	consider := func(unit model.Unit) {
		if unit.Service == snapshot.ChangeService {
			return
		}
		state := scheduler.units[unit.Key()]
		if state == nil || state.wholeReadAt.IsZero() {
			return
		}
		if oldest.IsZero() || state.wholeReadAt.Before(oldest) {
			oldest = state.wholeReadAt
		}
	}
	if regions != nil {
		for _, unit := range Plan(account, regions) {
			consider(unit)
		}
	} else {
		for key := range scheduler.units {
			if unit, ok := unitOfKey(key); ok && unit.Account == account {
				consider(unit)
			}
		}
	}
	if oldest.IsZero() {
		return floor
	}
	if reach := oldest.Add(-changeReadSlack - max(ahead, 0)); reach.After(floor) {
		return reach
	}
	return floor
}

// changeLookback is how far back the change poll reads, never further
// than the store keeps changes.
func (scheduler *Scheduler) changeLookback() time.Duration {
	if scheduler.collector == nil {
		return DefaultChangeLookback
	}
	lookback := scheduler.collector.effectiveOptions().ChangeLookback
	if store := scheduler.collector.Store(); store != nil {
		if retention := store.ChangeRetention(); retention > 0 && retention < lookback {
			lookback = retention
		}
	}
	return lookback
}

// changeReadSlack is how long after a change a read may still miss it:
// AWS's reads catch up with a write within seconds.
const changeReadSlack = 2 * time.Minute

// readSince reports whether the unit's last whole read started after the
// change, so it already holds it: history the change feed catches up on
// (a new account's first day, a gap after an outage) drives no re-read.
// The read's start is on the local clock and the change's time on AWS's:
// ahead is how far the local clock may run ahead of AWS, as the change
// poll measured it, so a fresh change is never taken for history.
func readSince(state *unitState, change model.Change, ahead time.Duration) bool {
	return state != nil && !state.wholeReadAt.IsZero() && change.Time.Before(state.wholeReadAt.Add(-changeReadSlack-max(ahead, 0)))
}

// changeMarks says which changes a scan marks units for re-reading: all of
// them (one process), or, with replicas, the ones this replica's own poll
// stored from from on, none when it polled nothing. restart is set when
// units do not all run at a process's start (shared claims): its first
// scan then marks every change, and only a committed whole read that
// started after a change leaves it unmarked.
type changeMarks struct {
	all     bool
	from    time.Time
	restart bool
	// regions are the account's Regions, whose planned units bound how far
	// back a scan after a gap reads.
	regions []string
}

// marks reports whether change marks units for re-reading. A change whose
// storing time is not known is marked by the replica that polled.
func (marks changeMarks) marks(change model.Change, recorded map[string]time.Time) bool {
	if marks.all {
		return true
	}
	if marks.from.IsZero() {
		return false
	}
	at, known := recorded[change.ID]
	return !known || !at.Before(marks.from)
}

// readChanges reads the account's changes and, when the feed keeps it,
// when each was first stored.
func (scheduler *Scheduler) readChanges(ctx context.Context, account string, since, until time.Time) ([]model.Change, map[string]time.Time, error) {
	if scheduler.changes != nil {
		changes, err := scheduler.changes(ctx, account, since, until)
		return changes, nil, err
	}
	result, err := scheduler.collector.Store().ChangeList(ctx, snapshot.Query{Account: account}, since, until)
	if err != nil {
		return nil, nil, err
	}
	return result.Changes, result.Recorded, nil
}

// ChangeRereadWindow merges the re-reads changes drive on units no
// security rule reads (tags, volumes and other inventory): a unit's first
// change after a quiet spell is re-read on the next pass, and its later
// changes within the window are read together in one run at its end.
const ChangeRereadWindow = 15 * time.Minute

// securityRuleInputs are the units the exposure, identity, activity and
// imported-findings rules read: security groups, network ACLs and routes,
// buckets and their policies, functions and their URLs, APIs and their
// authorization, IAM, load balancers and their listeners, databases and
// snapshot sharing, images, repositories, clusters, keys, trails, Config
// and the detection services. A change to one is re-read on every poll
// that names it: a second change to a security group must not wait for a
// merged re-read.
var securityRuleInputs = map[string]bool{
	"ec2": true, "vpc": true, serviceNetworkACLs: true, "elbv2": true, serviceListeners: true, "rds": true, serviceDBSnapshots: true,
	"s3": true, serviceS3Policy: true, "lambda": true, serviceFunctionURLs: true, "api-gateway": true, serviceAPIAuth: true,
	servicePublicImages: true, serviceECR: true, "eks": true, identityService: true, serviceRoleUse: true, serviceCredentialReport: true,
	serviceKMS: true, serviceTrails: true, serviceConfig: true, snapshot.ChangeService: true, serviceGuardDuty: true, serviceInspector: true,
	serviceAccessAnalyzer: true, serviceSecurityHub: true,
}

// FeedsSecurityRules reports whether a unit service is read by a security
// rule, so a change to it is never held in a merged re-read.
func FeedsSecurityRules(service string) bool { return securityRuleInputs[service] }

// totalsRefresh is how often the ledger's 24-hour totals are read again.
const totalsRefresh = 5 * time.Minute

// stretchFactor is how much the account's inventory and policy cadences
// are slowed by the daily call target.
func (scheduler *Scheduler) stretchFactor(ctx context.Context, account string) int {
	if scheduler.callTarget == nil || scheduler.callTotals == nil {
		return 1
	}
	target := scheduler.callTarget()
	if target <= 0 {
		return 1
	}
	now := scheduler.now()
	scheduler.mu.Lock()
	stale := scheduler.totals == nil || now.Sub(scheduler.totalsAt) >= totalsRefresh || now.Before(scheduler.totalsAt)
	scheduler.mu.Unlock()
	if stale {
		totals, err := scheduler.callTotals(ctx, now.Add(-24*time.Hour))
		var history map[string]CallHistory
		var historyErr error
		if scheduler.callHistory != nil {
			history, historyErr = scheduler.callHistory(ctx, now.Add(-24*time.Hour))
		}
		scheduler.mu.Lock()
		if err == nil {
			scheduler.totals = totals
		}
		if scheduler.callHistory != nil && historyErr == nil {
			scheduler.history = history
		}
		scheduler.totalsAt = now
		scheduler.mu.Unlock()
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	calls := scheduler.totals[account]
	factor := StretchFactor(calls, target)
	if previous := scheduler.ledgerStretch[account]; factor < previous && float64(calls) >= StretchRelease*float64(target) {
		factor = previous
	}
	if factor > 1 {
		scheduler.ledgerStretch[account] = factor
		scheduler.stretched[account] = factor
	} else {
		delete(scheduler.ledgerStretch, account)
		delete(scheduler.stretched, account)
	}
	return factor
}

// planFor is the stretch the account's reads run at in this pass. With a
// daily target, and once its units have run, it is the least stretched
// plan (stretchLevels) whose projected day fits the target, and at least
// the inventory stretch the ledger's last 24 hours call for with every
// cheaper stretch; a stretch is released only down to the least stretched
// plan that projects under PlanRelease of the target, so the cadence does
// not flap. Until its
// units have run, the account's inventory and policy reads follow the
// ledger alone.
func (scheduler *Scheduler) planFor(ctx context.Context, target Target, intervals Intervals) StretchPlan {
	account := target.AccountID
	ledger := scheduler.stretchFactor(ctx, account)
	plan := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: ledger}
	if scheduler.callTarget == nil {
		return plan
	}
	limit := scheduler.callTarget()
	if limit <= 0 {
		return plan
	}
	now := scheduler.now()
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	quiet := map[string]bool{}
	for _, region := range cleanRegions(target.Regions) {
		quiet[region] = scheduler.quietRegion(account, region, now)
	}
	projected := make([]float64, len(stretchLevels))
	measured := false
	observed := scheduler.observedFor(account, now)
	for index, level := range stretchLevels {
		projected[index], measured = scheduler.projectDay(account, intervals, level, quiet, now)
		if !measured {
			delete(scheduler.plans, account)
			delete(scheduler.levels, account)
			scheduler.planViews[account] = PlanView{Account: account, Plan: plan, Target: limit, Reason: PlanMeasuring,
				FirstDay: observed < 24*time.Hour, ObservedSeconds: int64(observed / time.Second)}
			step, _ := scheduler.pacingOf(account)
			return paced(plan, step)
		}
	}
	previous, held := scheduler.levels[account]
	// The projected day is never less than what the account was measured
	// to spend: a read the model misprices shows up in the ledger as real
	// calls, and the plan stretches or squeezes for it.
	if spend := scheduler.measuredSpend(target, now); spend > 0 {
		for index := range projected {
			projected[index] = max(projected[index], spend)
		}
	}
	level := chooseLevel(projected, limit, previous, held)
	if held && level < previous && !scheduler.paceRoom(account, scheduler.recentExtra(account, intervals, quiet, now, level, previous)) {
		// Measured spend has no room for what the less stretched plan adds:
		// the plan stays where it is. It never waits to stretch further.
		level = previous
	}
	reason := planReason(projected, limit, level)
	if ledger > 1 {
		// The ledger's last 24 hours are over the target although the
		// projection fits: something the projection can't see costs more.
		// Every cheaper stretch is taken with the ledger's inventory
		// stretch.
		if forced := slices.Index(stretchLevels, StretchPlan{Quiet: 4, Healthy: MaxHealthyStretch, Rotation: 4, Inventory: ledger}); forced > level {
			level, reason = forced, PlanLedgerOverTarget
		}
	}
	scheduler.levels[account] = level
	scheduler.plans[account] = stretchLevels[level]
	scheduler.planViews[account] = PlanView{Account: account, Plan: stretchLevels[level], ProjectedCalls: int64(math.Round(projected[level])),
		Target: limit, Reason: reason, FirstDay: observed < 24*time.Hour, ObservedSeconds: int64(observed / time.Second)}
	if stretchLevels[level].Inventory > 1 {
		scheduler.stretched[account] = stretchLevels[level].Inventory
	} else {
		delete(scheduler.stretched, account)
	}
	// The pacing governor's steps, taken on measured spend, stretch further
	// than the projection chose.
	step, _ := scheduler.pacingOf(account)
	return paced(stretchLevels[level], step)
}

// recentExtra is what the plan at level adds a day over the plan at
// previous with its change polls priced at their recent runs, the price
// the headroom checks are cautious with. The caller holds scheduler.mu.
func (scheduler *Scheduler) recentExtra(account string, intervals Intervals, quiet map[string]bool, now time.Time, level, previous int) float64 {
	scheduler.recentPricing = true
	defer func() { scheduler.recentPricing = false }()
	at, _ := scheduler.projectDay(account, intervals, stretchLevels[level], quiet, now)
	from, _ := scheduler.projectDay(account, intervals, stretchLevels[previous], quiet, now)
	return at - from
}

// measuredSpend is the account's steady calls of the last 24 hours as the
// call ledger, which every replica writes, holds them, once the account
// has been settled (accountSettled) for a whole day: zero before then,
// when the projection is the model's alone. First reads and catch-up are
// not in it (the ledger keeps them on their own rows). The caller holds
// scheduler.mu.
func (scheduler *Scheduler) measuredSpend(target Target, now time.Time) float64 {
	if since, ok := scheduler.settledSince(target, now); !ok || now.Sub(since) < 24*time.Hour {
		return 0
	}
	return float64(scheduler.totals[target.AccountID])
}

// PlanView is the stretch an account's reads run at, the projected day it
// was chosen from, and why.
type PlanView struct {
	Account string      `json:"account"`
	Plan    StretchPlan `json:"plan"`
	// ProjectedCalls is the calls a day of the account's reads projects to
	// under Plan: every unit at its cadence, the change feed at its real
	// span, a health spell on the fast cadence and the re-reads changes
	// drive at their rate. Target is the daily target it is held to.
	ProjectedCalls int64 `json:"projected_calls_per_day"`
	Target         int   `json:"target"`
	// Reason says why this plan (Plan* constants).
	Reason string `json:"reason"`
	// FirstDay is set while the reads have been watched for less than a
	// day (ObservedSeconds): what was seen so far is scaled to a day, so
	// the projected day, not the last 24 hours' calls, explains the plan.
	FirstDay        bool  `json:"first_day"`
	ObservedSeconds int64 `json:"observed_seconds"`
}

// Plan reasons.
const (
	// PlanWithinTarget: nothing is stretched, the day fits the target.
	PlanWithinTarget = "within_target"
	// PlanDailyTarget: the least stretched plan whose day fits the target.
	PlanDailyTarget = "daily_target"
	// PlanHeld: a less stretched plan fits, but not under PlanRelease of
	// the target, so the stretch in force is kept.
	PlanHeld = "held"
	// PlanOverTarget: no plan fits; the most stretched one runs.
	PlanOverTarget = "over_target"
	// PlanLedgerOverTarget: the calls of the last 24 hours, catch-up left
	// out, are over the target although the projection fits.
	PlanLedgerOverTarget = "ledger_over_target"
	// PlanMeasuring: not every unit has run yet; the last 24 hours' calls
	// decide.
	PlanMeasuring = "measuring"
)

// planReason says why level was chosen from the projected days.
func planReason(projected []float64, limit, level int) string {
	fits := -1
	for index, day := range projected {
		if day <= float64(limit) {
			fits = index
			break
		}
	}
	switch {
	case fits < 0:
		return PlanOverTarget
	case level > fits:
		return PlanHeld
	case level == 0:
		return PlanWithinTarget
	}
	return PlanDailyTarget
}

// Plans returns, per account, the plan its reads run at, the projected
// day it was chosen from, and why. It reads only what the scheduler holds.
func (scheduler *Scheduler) Plans() map[string]PlanView {
	if scheduler == nil {
		return nil
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	out := make(map[string]PlanView, len(scheduler.planViews))
	for account, view := range scheduler.planViews {
		out[account] = view
	}
	return out
}

// observedFor is how long the account's reads have been recorded: since
// this process first read its change feed, or since the ledger's record of
// its reads starts when that is older than the hour this process started
// in (a restart). It is the window the ledger's re-reads cover. The caller
// holds scheduler.mu.
func (scheduler *Scheduler) observedFor(account string, now time.Time) time.Duration {
	since, ok := scheduler.observedSince[account]
	if !ok {
		return 0
	}
	if recorded, found := scheduler.history[account]; found && recorded.Since.Before(since.Truncate(time.Hour)) {
		since = recorded.Since
	}
	if now.Before(since) {
		return 0
	}
	return now.Sub(since)
}

// watchedFor is how long this process has read the account's change feed:
// the window what it holds in memory covers. The caller holds
// scheduler.mu.
func (scheduler *Scheduler) watchedFor(account string, now time.Time) time.Duration {
	since, ok := scheduler.observedSince[account]
	if !ok || now.Before(since) {
		return 0
	}
	return now.Sub(since)
}

// rereadScaleFloor is how much of the account's change feed must be
// watched before its re-reads are scaled to a day from what was seen: a
// burst after a start is not a day's rate.
const rereadScaleFloor = time.Hour

// dayScale turns what this process holds in memory, seen since it first
// read the account's change feed, into a day: never from less than
// rereadScaleFloor, and never over a window the sample does not cover.
// The caller holds scheduler.mu.
func (scheduler *Scheduler) dayScale(account string, now time.Time) float64 {
	return scaleOver(scheduler.watchedFor(account, now))
}

// scaleOver turns a sample covering window into a day, never from less
// than rereadScaleFloor.
func scaleOver(window time.Duration) float64 {
	if window <= 0 {
		return 1
	}
	return float64(24*time.Hour) / float64(min(max(window, rereadScaleFloor), 24*time.Hour))
}

// modelledRereads is the most re-reads a day changes can drive on a unit:
// one a change poll for a unit a security rule reads, one a re-read window
// for any other.
func modelledRereads(service string, intervals Intervals) float64 {
	every := ChangeRereadWindow
	if FeedsSecurityRules(service) {
		every = intervals.Effective().Changes
	}
	return float64(24*time.Hour) / float64(every)
}

// chooseLevel is the stretch level a pass runs at, from each level's
// projected day: the least stretched that fits the target; a stretch in
// force (previous, when held) is released only down to the least
// stretched plan that projects under PlanRelease of the target, so two
// plans either side of the target never take turns.
func chooseLevel(projected []float64, limit, previous int, held bool) int {
	fits := len(projected) - 1
	for index := len(projected) - 1; index >= 0; index-- {
		if projected[index] <= float64(limit) {
			fits = index
		}
	}
	if !held || fits >= previous {
		return fits
	}
	for index := fits; index < previous; index++ {
		if projected[index] <= PlanRelease*float64(limit) {
			return index
		}
	}
	return previous
}

// projectDay is the calls a day of the account's reads makes under plan:
// each unit that has run, its average calls a run times its runs a day at
// the plan's cadence. A health unit on its fast cadence is projected fast
// for at most MaxHot of the day. ok is false while no unit has run. The
// caller holds scheduler.mu.
func (scheduler *Scheduler) projectDay(account string, intervals Intervals, plan StretchPlan, quiet map[string]bool, now time.Time) (float64, bool) {
	effective := intervals.Effective()
	day := float64(24 * time.Hour)
	total, ok := 0.0, false
	prefix := account + "/"
	scale := scheduler.dayScale(account, now)
	early := scheduler.watchedFor(account, now) < rereadScaleFloor
	history, fromLedger := scheduler.history[account]
	fromLedger = fromLedger && scheduler.callHistory != nil
	recorded := scheduler.observedFor(account, now)
	for key, state := range scheduler.units {
		if !strings.HasPrefix(key, prefix) || !state.measured {
			continue
		}
		if scheduler.recentPricing && state.recentCalls > 0 {
			// The headroom checks price a change poll at its recent runs.
			priced := *state
			priced.calls = state.recentCalls
			state = &priced
		}
		region, service, found := strings.Cut(strings.TrimPrefix(key, prefix), "/")
		if !found {
			continue
		}
		ok = true
		unit := model.Unit{Account: account, Region: region, Service: service}
		calm := *state
		calm.hotUntil, calm.hotSince = time.Time{}, time.Time{}
		cadence := planCadenceWith(unit, &calm, intervals, plan, now, scheduler.fallbackOf(unit, intervals, now), quiet[region])
		// The re-reads changes drove over the last day repeat as the
		// account keeps changing: their calls, scaled to a day while less
		// than one was seen, never over a window the sample does not
		// cover. Until rereadScaleFloor was seen, never past the most the
		// unit's re-read rule lets changes drive.
		// whole is what the unit's whole runs cost a day: its cadence's
		// runs and, for a health unit, its spell on the fast cadence.
		var whole float64
		if fromLedger {
			// The ledger's change-driven runs, every replica's and every
			// earlier process's, over the window it records. Each whole
			// re-read among them started the cadence again: it stands in
			// for one of the cadence's runs, which is not counted twice.
			count := history.Rereads[region+"/"+service]
			total += float64(count.Calls) * scaleOver(recorded)
			whole = state.calls * max(day/float64(cadence.Interval)-float64(count.Runs)*scaleOver(recorded), 0)
		} else {
			reads, calls, wholeReads := state.recentChangeReads(now)
			rereads, wholeRereads := float64(reads)*scale, float64(wholeReads)*scale
			if early && reads > 0 {
				if most := modelledRereads(service, intervals); rereads > most {
					wholeRereads *= most / rereads
					rereads = most
				}
			}
			if reads > 0 {
				total += float64(calls) / float64(reads) * rereads
			}
			// A whole re-read starts the unit's cadence again: it is the
			// run the cadence would have made, so it is counted once, as a
			// re-read, and the cadence's runs it took the place of are not.
			whole = state.calls * max(day/float64(cadence.Interval)-wholeRereads, 0)
		}
		// A health unit whose spell on the fast cadence started within the
		// last day is projected with as long on the fast cadence a day as
		// it was over the last day (scaled to a day on the first), at most
		// a full spell, and a full spell while one is running: the runs it
		// adds read only what made it fast when the unit reads so
		// (partialCalls). A unit unhealthy since before that runs no fast
		// spell again until it clears.
		recentlyHot := !state.hotSince.IsZero() && now.Sub(state.hotSince) < 24*time.Hour
		if hot := state.hotTime(now); recentlyHot && hot > 0 && effective.HealthHot < cadence.Interval {
			fast := min(float64(MaxHot), float64(hot)*scale)
			if state.hot(now) {
				fast = float64(MaxHot)
			}
			extra := fast/float64(effective.HealthHot) - fast/float64(cadence.Interval)
			calls := state.calls
			if state.partialMeasured || state.partialCalls > 0 {
				calls = state.partialCalls
			}
			whole += calls * extra
		}
		total += whole
	}
	return total, ok
}

// fallbackSteps are the intervals the exposure fallback steps through,
// shortest first, until its reads fit what the busy Regions' allowance
// leaves.
var fallbackSteps = []time.Duration{FeedFallbackInterval, 2 * FeedFallbackInterval, 4 * FeedFallbackInterval, 8 * FeedFallbackInterval}

// seedFromStore gives a process started with no unit state, once per
// account, what the store keeps of each unit's last run: its sync status
// says when it was last attempted and whether it committed, and its
// committed resources say whether it holds a workload. Without it a
// restart on a single-process store (file or SQLite, whose ledger survives
// it) would run every unit at once, past the pacing governor. Only a unit
// with no stored record runs at once. A time in the future, after the
// clock stepped back, is taken as now. A unit whose last attempt failed
// retries on the first backoff from it. With shared unit records
// (refreshShared) this is not needed.
//
// The stored last attempt is also moved by a re-read of named resources,
// and a seeded unit has no price: until priceSeeded reads the call ledger,
// or the unit runs, it is priced by unitPrice, never as free.
func (scheduler *Scheduler) seedFromStore(ctx context.Context, target Target, intervals Intervals) {
	account := target.AccountID
	scheduler.mu.Lock()
	done := scheduler.seeded[account]
	scheduler.seeded[account] = true
	scheduler.mu.Unlock()
	if done || scheduler.collector == nil || scheduler.collector.Store() == nil {
		return
	}
	statuses, err := scheduler.collector.Store().Sync(ctx, snapshot.Query{Account: account})
	if err != nil {
		scheduler.mu.Lock()
		delete(scheduler.seeded, account)
		scheduler.mu.Unlock()
		return
	}
	// A Regional unit whose last committed read held something someone
	// put in the Region keeps its Region off the quiet cadence, as the run
	// itself would have said.
	held := map[string]bool{}
	if found, err := scheduler.collector.Store().Resources(ctx, snapshot.Query{Account: account}); err == nil {
		for _, resource := range found.Resources {
			if resource.Region != model.GlobalRegion && workload(resource.Service, resource) {
				held[model.Unit{Account: account, Region: resource.Region, Service: resource.Service}.Key()] = true
			}
		}
	}
	now := scheduler.now()
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	for _, status := range statuses {
		key := status.Unit.Key()
		if scheduler.units[key] != nil || status.Sync.AttemptedAt.IsZero() {
			continue
		}
		at := status.Sync.AttemptedAt
		if at.After(now) {
			at = now
		}
		code := status.Sync.ErrorCode
		state := &unitState{last: at, seededLast: at, committed: !status.CommittedAt.IsZero() || status.Sync.State == model.SyncOK,
			off: code == awsauth.ErrRegionDisabled.Error() || code == CodeNotOnPlan, workload: held[key]}
		if good := status.Sync.LastGoodAt; !good.IsZero() && scheduler.callHistory == nil {
			// With no ledger, the first scan marks every change since the
			// last committed read (readSince). With one, the last good read
			// may be a later re-read of named resources: until the ledger
			// says when the last whole read was, it is taken as unknown and
			// the first scan marks every change in the change lookback.
			state.wholeReadAt = good
			if good.After(now) {
				state.wholeReadAt = now
			}
		}
		if status.Sync.State == model.SyncFailed && !state.off {
			// The last attempt failed: the unit retries after the first
			// backoff from it, as it would have, not a whole interval later.
			state.failures = 1
			state.retryAt = at.Add(retryBackoff(status.Unit, 1, intervals, cadenceOf(status.Unit, state, intervals, 1, now).Interval))
		}
		scheduler.units[key] = state
	}
	// The first change scan never waits for the ledger: until the ledger
	// is read it marks every change in the change lookback, and unitPrice
	// makes the governor pay for the re-reads that drives.
	scheduler.sharedRead[account] = true
	if scheduler.callHistory != nil {
		scheduler.unpriced[account] = true
	}
}

// priceSeeded reads the call ledger, at most once a pass, for an account
// whose units seedFromStore gave stored records but no prices, until a
// read succeeds. It reads back seedHistoryWindow, so a unit the daily
// target stretched past a day still finds its runs. Each seeded unit that
// has not run since is priced from its cadence runs (one with none is
// priced by unitPrice until it runs), and its last read is moved back to
// its last whole read: lastWholeRead. A change already marked stays
// marked.
func (scheduler *Scheduler) priceSeeded(ctx context.Context, account string) {
	scheduler.mu.Lock()
	waiting := scheduler.unpriced[account]
	scheduler.mu.Unlock()
	if !waiting || scheduler.callHistory == nil {
		return
	}
	now := scheduler.now()
	histories, err := scheduler.callHistory(ctx, now.Add(-seedHistoryWindow(scheduler.changeLookback())))
	if err != nil {
		return
	}
	history := histories[account]
	prefix := account + "/"
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	for key, state := range scheduler.units {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		row := strings.TrimPrefix(key, prefix)
		// Health units, whose rows mix their fast partial reads with whole
		// ones, and the change polls, which price themselves from their
		// polls, wait for a run.
		unit, _ := unitOfKey(key)
		if count := history.Cadence[row]; !state.measured && count.Runs > 0 && unit.Service != snapshot.ChangeService && KindOf(unit.Service) != KindHealth {
			state.calls, state.measured = float64(count.Calls)/float64(count.Runs), true
		}
		if KindOf(unit.Service) == KindHealth && state.hotSince.IsZero() {
			resumeSpell(state, history.HealthRuns[row], scheduler.intervals().Effective(), now)
		}
		if state.seededLast.IsZero() {
			continue
		}
		// The whole read is taken from the ledger's last day only: the
		// wider read is for prices. A unit with no whole run in that day
		// keeps its whole read unknown, and the change scans mark it
		// across the change lookback.
		dayAgo := now.Add(-24 * time.Hour)
		wholeHour, named := history.LastWhole[row], history.Named[row]
		if wholeHour.Before(dayAgo) {
			wholeHour = time.Time{}
		}
		if state.last.Equal(state.seededLast) {
			whole := lastWholeRead(state.seededLast, wholeHour, !named.Before(dayAgo))
			state.last = whole
			// For later scans; one that already ran keeps its marks.
			if !wholeHour.IsZero() && (state.wholeReadAt.IsZero() || whole.Before(state.wholeReadAt)) {
				state.wholeReadAt = whole
			}
		}
		state.seededLast = time.Time{}
	}
	scheduler.finishSeed(account)
}

// resumeSpell gives a restarted process's health unit the fast spell its
// ledger record shows, so a restart does not open a new one: its latest
// block of whole hours run faster than the normal health cadence. A block
// that reaches the last hour before now is a spell under way, resumed from
// its start; one that ran a whole MaxHot within the last day hit the cap,
// and the unit stays off the fast cadence until it has been clear for
// HotFor, as a process that kept running holds it.
func resumeSpell(state *unitState, runs map[time.Time]int64, intervals Intervals, now time.Time) {
	if len(runs) == 0 || intervals.HealthHot <= 0 || intervals.HealthHot >= intervals.Health {
		return
	}
	// An hour is fast when it ran more than half again the normal
	// cadence's runs.
	fast := func(hour time.Time) bool {
		return float64(runs[hour]) > 1.5*float64(time.Hour)/float64(intervals.Health)
	}
	current := now.Truncate(time.Hour)
	var end time.Time
	for hour := current.Add(-time.Hour); hour.After(now.Add(-24 * time.Hour)); hour = hour.Add(-time.Hour) {
		if fast(hour) {
			end = hour.Add(time.Hour)
			break
		}
	}
	if end.IsZero() {
		return
	}
	start := end.Add(-time.Hour)
	for fast(start.Add(-time.Hour)) {
		start = start.Add(-time.Hour)
	}
	if end.Equal(current) || fast(current) || end.Sub(start) >= MaxHot-time.Hour {
		state.hotSince, state.hotUntil = start, now.Add(intervals.HotFor)
	}
}

// seedHistoryWindow is how far back a restarted process reads the call
// ledger for its units' runs: a day, or the change lookback when longer,
// at most three days. The daily target stretches inventory reads past a
// day; a narrower read would find no run of them.
func seedHistoryWindow(lookback time.Duration) time.Duration {
	return min(max(24*time.Hour, lookback), 72*time.Hour)
}

// unitPrices returns how the plans that price reads count a run of each of
// the account's units: its measured runs, or, for a unit that has not run
// in this process or the ledger's window, the model price: the mean of the
// same service's measured runs in other Regions, else of its kind's, else
// of all the account's. Never zero, and never the per-run budget ceiling.
// With nothing measured there is nothing to price from, and a unit is
// priced as unaffordable (+Inf): a fallback that would run it waits for a
// measure rather than run on a guess. The means are taken once, so a
// caller pricing every unit pays for one pass over them. The caller holds
// scheduler.mu.
func (scheduler *Scheduler) unitPrices(account string) func(unit model.Unit, state *unitState) float64 {
	type mean struct {
		total float64
		count int
	}
	services, kinds := map[string]*mean{}, map[Kind]*mean{}
	all := &mean{}
	prefix := account + "/"
	for key, state := range scheduler.units {
		if !strings.HasPrefix(key, prefix) || !state.measured {
			continue
		}
		unit, ok := unitOfKey(key)
		if !ok || unit.Service == snapshot.ChangeService {
			continue
		}
		if services[unit.Service] == nil {
			services[unit.Service] = &mean{}
		}
		if kinds[KindOf(unit.Service)] == nil {
			kinds[KindOf(unit.Service)] = &mean{}
		}
		for _, into := range []*mean{services[unit.Service], kinds[KindOf(unit.Service)], all} {
			into.total += state.calls
			into.count++
		}
	}
	return func(unit model.Unit, state *unitState) float64 {
		if state != nil && state.measured {
			return state.calls
		}
		for _, from := range []*mean{services[unit.Service], kinds[KindOf(unit.Service)], all} {
			if from != nil && from.count > 0 {
				return max(from.total/float64(from.count), 1)
			}
		}
		return math.Inf(1)
	}
}

// unitPrice is unitPrices for one unit. The caller holds scheduler.mu.
func (scheduler *Scheduler) unitPrice(unit model.Unit, state *unitState) float64 {
	return scheduler.unitPrices(unit.Account)(unit, state)
}

// lastWholeRead is when a unit last read everything, from its stored last
// attempt and the call ledger's latest hour with a whole run of it. A re-read
// of named resources moves the stored attempt but runs no whole read: an
// attempt after the end of that hour is a later named re-read, and the
// whole read is taken at the hour's end, at most an hour late and never
// moved by more named re-reads. A unit with named re-reads but no whole
// run in the ledger's day read everything before it: it is due now.
func lastWholeRead(attempted, wholeHour time.Time, named bool) time.Time {
	switch {
	case !wholeHour.IsZero():
		if end := wholeHour.Add(time.Hour); attempted.After(end) {
			return end
		}
		return attempted
	case named:
		return time.Time{}
	}
	return attempted
}

// finishSeed ends an account's seeding: no later pass reads the ledger
// for it. The caller holds scheduler.mu.
func (scheduler *Scheduler) finishSeed(account string) {
	delete(scheduler.unpriced, account)
}

// hardFallback picks the interval the inventory reads of the account's
// Regions whose change feed is down run at: the shortest of fallbackSteps
// whose added calls a day fit the pacing governor's room (paceRoomLeft,
// negative when over), or none when even the widest does not fit. It runs
// at the start of each pass and again right after the feeds are checked,
// so a feed found down never runs a pass on an unpriced interval.
//
// The choice outlives a recovery by paceStepHold: a feed that goes down
// again resumes at the step it had, never shorter, and a step is priced
// against the one in force only while it runs. Detecting a feed that is
// down, and labelling what it leaves unread, are never deferred.
//
// The choice is this process's: a restarted one, or another replica that
// did not see the outage, prices from nothing in force, which only ever
// picks a wider step.
func (scheduler *Scheduler) hardFallback(target Target, intervals Intervals) {
	account := target.AccountID
	now := scheduler.now()
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	down := false
	for _, region := range append(cleanRegions(target.Regions), model.GlobalRegion) {
		down = down || scheduler.feedsDown[account+"/"+region]
	}
	choice := scheduler.hardFallbacks[account]
	if !down {
		if choice != nil {
			choice.running = false
			if now.Sub(choice.downAt) >= paceStepHold {
				delete(scheduler.hardFallbacks, account)
			}
		}
		return
	}
	if choice == nil {
		choice = &hardChoice{}
		scheduler.hardFallbacks[account] = choice
	}
	inForce := 0.0
	from := 0
	if choice.running {
		inForce = scheduler.hardFallbackCost(target, intervals, now, choice.every)
	} else if choice.every != 0 || !choice.downAt.IsZero() {
		// Resuming after a recovery: never shorter than the step it had.
		from = len(fallbackSteps)
		for index, every := range fallbackSteps {
			if every == choice.every {
				from = index
			}
		}
	}
	room := scheduler.paceRoomLeft(account)
	pick := time.Duration(0)
	for _, every := range fallbackSteps[min(from, len(fallbackSteps)):] {
		if scheduler.hardFallbackCost(target, intervals, now, every)-inForce <= room {
			pick = every
			break
		}
	}
	choice.every, choice.running, choice.downAt = pick, true, now
}

// hardChoice is an account's feed-down fallback: its interval (zero for
// none), whether it runs now, and when a feed was last seen down.
type hardChoice struct {
	every   time.Duration
	running bool
	downAt  time.Time
}

// hardFallbackCost is the calls a day the inventory reads of the Regions
// whose change feed is down add on a fallback every every (none for zero).
// The caller holds scheduler.mu.
func (scheduler *Scheduler) hardFallbackCost(target Target, intervals Intervals, now time.Time, every time.Duration) float64 {
	if every <= 0 {
		return 0
	}
	plan := scheduler.plans[target.AccountID]
	if plan == (StretchPlan{}) {
		plan = stretchLevels[0]
	}
	day := float64(24 * time.Hour)
	cost := 0.0
	price := scheduler.unitPrices(target.AccountID)
	for _, unit := range Plan(target.AccountID, target.Regions) {
		state := scheduler.units[unit.Key()]
		if !scheduler.feedsDown[unit.Account+"/"+unit.Region] {
			continue
		}
		cadenceState := state
		if cadenceState == nil {
			cadenceState = &unitState{}
		}
		quiet := scheduler.quietRegion(unit.Account, unit.Region, now)
		normal := planCadenceWith(unit, cadenceState, intervals, plan, now, unitFallback{}, quiet).Interval
		fallback := planCadenceWith(unit, cadenceState, intervals, plan, now, unitFallback{every: every}, quiet).Interval
		if fallback < normal {
			cost += price(unit, state) * (day/float64(fallback) - day/float64(normal))
		}
	}
	return cost
}

// changeShare plans, for one pass of the account, what the Regions whose
// change feed leaves stretches unread may spend inside BusyRegionShare of
// the daily target (the allowance), funded in this order:
//
//   - each busy Region (read more slowly after its polls were cut short,
//     sharesBusyPages) keeps a floor of one page a poll at the widest
//     interval;
//   - the exposure fallback gets what remains: the shortest fallbackSteps
//     interval whose reads fit, or none when even the widest does not (its
//     units then keep their own cadence);
//   - the busy feeds share the rest evenly, never below their floor
//     (pageShare, which bounds their pages).
//
// share, which decides when a Region widens or narrows, is the allowance
// split between the busy Regions before the fallback is taken out, so the
// fallback never keeps a Region read slowly after its writes quiet down.
// over is set while no plan of the account fits the target. Without a
// daily target everything is zero and no Region is read more slowly.
func (scheduler *Scheduler) changeShare(target Target, intervals Intervals) (share, pageShare int, over bool, fallback time.Duration) {
	if scheduler.callTarget == nil {
		return 0, 0, false, 0
	}
	limit := scheduler.callTarget()
	if limit <= 0 {
		return 0, 0, false, 0
	}
	base := intervals.Effective().Changes
	now := scheduler.now()
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	busy := 0
	for _, region := range cleanRegions(target.Regions) {
		unit := model.Unit{Account: target.AccountID, Region: region, Service: snapshot.ChangeService}
		if scheduler.units[unit.Key()].sharesBusyPages(base, now) {
			busy++
		}
	}
	allowance := BusyRegionShare * float64(limit)
	floor := pollsADay(readingSteps(base)[len(readingSteps(base))-1])
	left := allowance - float64(busy)*floor
	previous := scheduler.fallbackEvery[target.AccountID]
	cost := 0.0
	for _, every := range fallbackSteps {
		if price := scheduler.fallbackCost(target, intervals, now, every); price <= left {
			fallback, cost = every, price
			break
		}
	}
	if !scheduler.anyPartialFeed(target, intervals, now) {
		// No read is on the fallback: nothing to log, and the next one to
		// need it logs its interval.
		fallback, cost = 0, 0
	} else if previous != fallback {
		scheduler.logFallback(target.AccountID, previous, fallback)
	}
	scheduler.fallbackEvery[target.AccountID] = fallback
	busy = max(busy, 1)
	share = int(allowance / float64(busy))
	pageShare = int(max((allowance-cost)/float64(busy), floor))
	if _, live := scheduler.pacingOf(target.AccountID); live >= paceFeedPages || scheduler.budgets[target.AccountID].pagesFloored() {
		// Over its pace, or held by the backstop, the account's busy feeds
		// read their floor of pages, never less.
		pageShare = int(floor)
	}
	return share, pageShare, scheduler.planViews[target.AccountID].Reason == PlanOverTarget, fallback
}

// anyPartialFeed reports whether any read of the account would be on the
// exposure fallback. The caller holds scheduler.mu.
func (scheduler *Scheduler) anyPartialFeed(target Target, intervals Intervals, now time.Time) bool {
	for _, unit := range Plan(target.AccountID, target.Regions) {
		if scheduler.partialFeed(unit, intervals, now) {
			return true
		}
	}
	return false
}

// logFallback writes the one line of a change of the exposure fallback.
func (scheduler *Scheduler) logFallback(account string, _, after time.Duration) {
	if scheduler.collector == nil {
		return
	}
	switch {
	case after > 0:
		scheduler.collector.logf("aws collect: account=%s the exposure and identity reads of Regions whose change feed is incomplete run every %s, within the daily call target; "+
			"a change the feed missed there is read within that", account, minutesText(after))
	default:
		scheduler.collector.logf("aws collect: account=%s the exposure and identity reads of Regions whose change feed is incomplete keep their own cadence: no faster one fits the daily call target; "+
			"a change the feed missed there is read on that cadence (see the incomplete stretches on Changes and Coverage)", account)
	}
}

// fallbackCost is what the exposure fallback at every adds to the
// account's day: the reads it puts on the fallback run at every instead of
// their cadence under the most stretched plan, at what their runs
// measured. Pricing against the most stretched cadence keeps it from
// moving with the plan in force, and can only overstate it, so a restart
// or a replica plans the same fallback and it never takes more than it
// was given. A Region whose feed is down is on its own fallback and not
// counted. The caller holds scheduler.mu.
func (scheduler *Scheduler) fallbackCost(target Target, intervals Intervals, now time.Time, every time.Duration) float64 {
	plan := stretchLevels[len(stretchLevels)-1]
	day := float64(24 * time.Hour)
	cost := 0.0
	quiet := map[string]bool{}
	for _, region := range cleanRegions(target.Regions) {
		quiet[region] = scheduler.quietRegion(target.AccountID, region, now)
	}
	price := scheduler.unitPrices(target.AccountID)
	for _, unit := range Plan(target.AccountID, target.Regions) {
		// A unit this process knows of (it ran, or a restart seeded it) is
		// priced, measured or not (unitPrices): never as free. One it
		// never knew of runs at once anyway.
		state := scheduler.units[unit.Key()]
		if state == nil || scheduler.feedsDown[unit.Account+"/"+unit.Region] {
			continue
		}
		partial, paged := scheduler.partialFeedWhy(unit, intervals, now)
		if !partial {
			continue
		}
		normal := planCadenceWith(unit, state, intervals, plan, now, unitFallback{}, quiet[unit.Region]).Interval
		fallback := planCadenceWith(unit, state, intervals, plan, now, unitFallback{every: pagedFallback(every, paged), wide: true}, quiet[unit.Region]).Interval
		if fallback < normal {
			cost += price(unit, state) * (day/float64(fallback) - day/float64(normal))
		}
	}
	return cost
}

// squeezeSaving is the most share of the daily target a narrower step may
// add while the account is over the target, and then only for a busy
// Region recovering from a flood (sharesBusyPages); a Region the plan
// squeezed narrows only when the plan releases it, never while the account
// is over.
const squeezeSaving = 0.02

// changeSqueeze names the Region whose change reading the plan widens one
// step, cut short or not: while no plan of the account fits the daily
// target and the inventory is already at its widest stretch, the Region
// whose next step saves the most pages a day at its measured write rate,
// however little once the ledger's last 24 hours are over the target, at
// least modelSqueezeSaving of it while only the model is, the first by
// name on a tie, so every replica picks the same one. A step saves what the Region's polls spend now, at most what
// its reading models, less what the wider step models, so a quiet Region
// polled less often than its reading saves nothing. Only a Region whose
// reading held for readingHold is squeezed, so no reading steps twice
// within it. None when the account fits or no
// step saves.
//
// release names the Region the plan lets narrow one step: while the
// account fits, of the Regions read more slowly though their polls read to
// their end (not busy, sharesBusyPages) and whose reading held for
// readingHold, the one whose narrower step adds the fewest pages a day at
// its measured spend, if they fit in the headroom or are under
// freeRelease of the target, the first by name on a tie. One at a time, so the
// next is judged on a projection that counts the last.
//
// headroom is how many calls a day the projected day leaves under
// PlanRelease of the target: a busy Region narrows when what its narrower
// step adds fits in it.
func (scheduler *Scheduler) changeSqueeze(target Target, intervals Intervals) (region, release string, headroom float64) {
	if scheduler.callTarget == nil {
		return "", "", 0
	}
	limit := scheduler.callTarget()
	if limit <= 0 {
		return "", "", 0
	}
	base := intervals.Effective().Changes
	now := scheduler.now()
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	view := scheduler.planViews[target.AccountID]
	if view.ProjectedCalls > 0 {
		headroom = PlanRelease*float64(limit) - float64(view.ProjectedCalls)
	}
	if view.Reason == PlanOverTarget {
		// Over the target, a step narrower may add only less than a
		// squeeze would save.
		headroom = squeezeSaving * float64(limit)
	}
	regions := cleanRegions(target.Regions)
	sort.Strings(regions)
	steps := readingSteps(base)
	level, live := scheduler.pacingOf(target.AccountID)
	if live >= paceSqueeze {
		// The pacing governor, its window far enough over its pace, widens
		// every change reading at its next poll (Target.changeSqueezeAll),
		// the costliest named here, held or not and however little each
		// saves.
		return scheduler.largestSaving(target, steps, base, now, 0, false), "", headroom
	}
	if level > paceNone {
		// Nothing is released while the governor holds a step.
		return "", "", headroom
	}
	for _, name := range regions {
		if scheduler.units[model.Unit{Account: target.AccountID, Region: name, Service: snapshot.ChangeService}.Key()].readingChangedWithin(paceStepHold, base, now) {
			// One Region's reading changes per paceStepHold: what the
			// governor squeezed comes back one Region at a time, the same
			// on every replica.
			return "", "", headroom
		}
	}
	if view.Reason != PlanOverTarget {
		least := headroom
		for _, name := range regions {
			state := scheduler.units[model.Unit{Account: target.AccountID, Region: name, Service: snapshot.ChangeService}.Key()]
			if state == nil || state.readEvery <= base || state.sharesBusyPages(base, now) || state.readingChangedWithin(readingHold, base, now) {
				continue
			}
			at := 0
			for index, step := range steps {
				if step <= state.readEvery {
					at = index
				}
			}
			rate := state.changeCost(state.readEvery, now).perMinute()
			current, narrower := readingDayPages(rate, steps[at], base), readingDayPages(rate, steps[at-1], base)
			adds := narrower - current
			// At its measured spend: a Region polled less often than its
			// reading (quiet) adds as much less.
			if spent, ok := state.spentDayPages(state.readEvery, base, now); ok && spent < current && current > 0 {
				adds *= spent / current
			}
			// A step that costs less than freeRelease of the target goes
			// without the headroom: it frees a Region squeezed for nothing.
			// Whatever the projection says, the release must fit the room the
			// measured spend leaves.
			if (adds <= headroom || adds < freeRelease*float64(limit)) && scheduler.paceRoom(target.AccountID, adds) && (release == "" || adds < least) {
				release, least = name, adds
			}
		}
		return "", release, headroom
	}
	// Nothing is squeezed while the account warms up: until it settled
	// (accountSettled), its over-target is met by the inventory stretch.
	if scheduler.plans[target.AccountID] != stretchLevels[len(stretchLevels)-1] || !scheduler.accountSettled(target, now) {
		return "", "", headroom
	}
	// On the model alone, which errs high, a step must save at least
	// modelSqueezeSaving of the target; with the ledger's last 24 hours
	// over the target, real overspend, the largest saving goes however
	// small.
	least := modelSqueezeSaving * float64(limit)
	if scheduler.measuredSpend(target, now) > float64(limit) {
		least = 0
	}
	return scheduler.largestSaving(target, steps, base, now, least, true), "", headroom
}

// largestSaving names the Region whose change reading's next step saves the
// most pages a day, at least least, the first by name on a tie: what a
// step saves is what the Region's polls spend now, at most what its
// reading models, less what the wider step models. With hold, a Region
// whose reading changed within readingHold is passed over. The caller
// holds scheduler.mu.
func (scheduler *Scheduler) largestSaving(target Target, steps []time.Duration, base time.Duration, now time.Time, least float64, hold bool) string {
	regions := cleanRegions(target.Regions)
	sort.Strings(regions)
	region := ""
	best := 0.0
	for _, name := range regions {
		state := scheduler.units[model.Unit{Account: target.AccountID, Region: name, Service: snapshot.ChangeService}.Key()]
		if state == nil || hold && state.readingChangedWithin(readingHold, base, now) {
			continue
		}
		every := max(state.readEvery, base)
		at := 0
		for index, step := range steps {
			if step <= every {
				at = index
			}
		}
		cost := state.changeCost(every, now)
		if at+1 >= len(steps) || cost.Polls == 0 || cost.Minutes <= 0 {
			continue
		}
		// What the Region's polls spend now, at most what its reading
		// models: a Region whose polls run less often than its reading
		// (quiet, on QuietChangesInterval) saves nothing by a wider one.
		spent, ok := state.spentDayPages(every, base, now)
		if !ok {
			continue
		}
		saving := min(spent, readingDayPages(cost.perMinute(), steps[at], base)) - readingDayPages(cost.perMinute(), steps[at+1], base)
		if saving > 0 && saving >= least && saving > best {
			region, best = name, saving
		}
	}
	return region
}

// modelSqueezeSaving is the least share of the daily target a squeeze
// step must save while only the model, not the ledger, puts the account
// over its target.
const modelSqueezeSaving = 0.01

// freeRelease is the share of the daily target under which a squeezed
// Region's narrower step, at its measured spend, is released without the
// headroom while the account fits.
const freeRelease = 0.01

// accountSettled reports whether the account's reads are past their warm
// up: every unit planned for it has committed a run (or is off), none made
// calls that do not repeat (a first whole read, a change poll catching up
// on its backlog) within rereadScaleFloor, and its reads have been recorded for
// rereadScaleFloor. The units' records are shared between replicas and
// survive a restart, so every process answers the same. The caller holds
// scheduler.mu.
func (scheduler *Scheduler) accountSettled(target Target, now time.Time) bool {
	since, ok := scheduler.settledSince(target, now)
	return ok && !now.Before(since)
}

// settledSince is when the account settled, or will settle with nothing
// more to read once: rereadScaleFloor after its reads started being
// recorded and after its last calls that do not repeat. ok is false while
// a unit planned for it has yet to commit a run. The caller holds
// scheduler.mu.
func (scheduler *Scheduler) settledSince(target Target, now time.Time) (time.Time, bool) {
	account := target.AccountID
	observed := scheduler.observedFor(account, now)
	if observed <= 0 {
		return time.Time{}, false
	}
	since := now.Add(-observed).Add(rereadScaleFloor)
	for _, unit := range Plan(account, cleanRegions(target.Regions)) {
		state := scheduler.units[unit.Key()]
		if unit.Service != snapshot.ChangeService && (state == nil || !state.committed && !state.off) {
			return time.Time{}, false
		}
		if state != nil && !state.oneTimeAt.IsZero() {
			since = maxTime(since, state.oneTimeAt.Add(rereadScaleFloor))
		}
	}
	return since, true
}

// changeFloods is each Region's flood state (floodState) from its change
// polls, the shared unit state, so replicas agree.
func (scheduler *Scheduler) changeFloods(target Target) map[string]floodState {
	now := scheduler.now()
	base, budget := scheduler.intervals().Effective().Changes, 0
	if scheduler.collector != nil {
		options := scheduler.collector.effectiveOptions()
		base, budget = changesInterval(options), pageBudget(options)
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	out := map[string]floodState{}
	for _, region := range cleanRegions(target.Regions) {
		out[region] = scheduler.units[model.Unit{Account: target.AccountID, Region: region, Service: snapshot.ChangeService}.Key()].floodState(now, base, budget)
	}
	return out
}

// changeFlooded names the Regions whose own writes flood them now
// (floodState.flooded).
func (scheduler *Scheduler) changeFlooded(target Target) map[string]bool {
	out := map[string]bool{}
	for region, flood := range scheduler.changeFloods(target) {
		if flood.flooded() {
			out[region] = true
		}
	}
	return out
}

// changeBusy names the busy Regions (sharesBusyPages): those read more
// slowly after their polls were cut short.
func (scheduler *Scheduler) changeBusy(target Target, intervals Intervals) map[string]bool {
	base := intervals.Effective().Changes
	now := scheduler.now()
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	out := map[string]bool{}
	for _, region := range cleanRegions(target.Regions) {
		if scheduler.units[model.Unit{Account: target.AccountID, Region: region, Service: snapshot.ChangeService}.Key()].sharesBusyPages(base, now) {
			out[region] = true
		}
	}
	return out
}

// changeCosts prices each Region's change polls at their interval in
// force, from this replica's record of their runs (shared between the
// replicas with the unit's measured state).
func (scheduler *Scheduler) changeCosts(target Target, intervals Intervals) map[string]changeCost {
	base := intervals.Effective().Changes
	now := scheduler.now()
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	out := map[string]changeCost{}
	for _, region := range cleanRegions(target.Regions) {
		unit := model.Unit{Account: target.AccountID, Region: region, Service: snapshot.ChangeService}
		if state := scheduler.units[unit.Key()]; state != nil {
			out[region] = state.changeCost(max(state.readEvery, base), now)
		}
	}
	return out
}

// SlowedRead is a read that runs slower than its normal cadence, and why:
// a quiet Region (every read there, and its change poll), the daily call
// target (a kind of read, on every Region of the account), or the daily
// call budget the backstop holds the account at (a kind of read that
// waits, or a Region's health reads on the quiet cadence).
type SlowedRead struct {
	Account string `json:"account"`
	// Region is set for a quiet Region; Service names the read the daily
	// target slowed ("inventory", "policies", or a rotating read's unit).
	Region  string `json:"region,omitempty"`
	Service string `json:"service,omitempty"`
	// IntervalSeconds is how often it runs now, zero for a read that waits
	// for the daily call budget; ChangesSeconds how often a quiet Region's
	// change feed polls.
	IntervalSeconds int64 `json:"interval_seconds"`
	ChangesSeconds  int64 `json:"changes_seconds,omitempty"`
	// Why is "quiet_region", "daily_target" or "daily_call_budget".
	// Service "health-reads" names a Region's own health reads.
	Why string `json:"why"`
}

// Slowed reasons.
const (
	SlowedQuietRegion = "quiet_region"
	SlowedDailyTarget = "daily_target"
	SlowedCallBudget  = "daily_call_budget"
)

// SlowedChangeRereads names, on a SlowedRead, the re-reads changes drive,
// and SlowedHealthReads a Region's health reads.
const (
	SlowedChangeRereads = "change-rereads"
	SlowedHealthReads   = "health-reads"
)

// slowedSourceOf is the SlowedRead service a deferred read of unit is
// listed under: a rotating read by its unit, any other by its source.
func slowedSourceOf(unit model.Unit) string {
	if rotationServices[unit.Service] {
		return unit.Service
	}
	return SourceOf(unit.Service)
}

// SlowedReads lists the reads running slower than their normal cadence
// now, with their real interval, for the accounts and Regions this process
// has read. It reads only what the scheduler holds: no target, ledger or
// AWS call.
func (scheduler *Scheduler) SlowedReads(context.Context) []SlowedRead {
	if scheduler == nil {
		return nil
	}
	intervals := scheduler.intervals().Effective()
	now := scheduler.now()
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	regions := map[string]map[string]bool{}
	for key := range scheduler.units {
		account, rest, ok := strings.Cut(key, "/")
		region, _, found := strings.Cut(rest, "/")
		if !ok || !found || region == model.GlobalRegion {
			continue
		}
		if regions[account] == nil {
			regions[account] = map[string]bool{}
		}
		regions[account][region] = true
	}
	accounts := make([]string, 0, len(regions))
	for account := range regions {
		accounts = append(accounts, account)
	}
	sort.Strings(accounts)
	out := []SlowedRead{}
	for _, account := range accounts {
		plan, planned := scheduler.plans[account]
		if !planned {
			plan = StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: max(scheduler.stretched[account], 1)}
		}
		hold := scheduler.budgets[account]
		floored := hold.pagesFloored()
		if floored {
			// Held by the backstop: the health reads at its floor.
			plan = floorPlan(plan)
		}
		// waiting is set while the backstop defers the account's reads.
		waiting := floored || hold != nil && hold.held
		factor := int64(max(plan.Quiet, 1))
		names := make([]string, 0, len(regions[account]))
		for region := range regions[account] {
			names = append(names, region)
		}
		sort.Strings(names)
		for _, region := range names {
			switch {
			case scheduler.quietRegion(account, region, now):
				out = append(out, SlowedRead{Account: account, Region: region, Why: SlowedQuietRegion,
					IntervalSeconds: int64(QuietRegionInterval/time.Second) * factor, ChangesSeconds: int64(QuietChangesInterval / time.Second)})
			case floored && scheduler.quietFloor(account, region, now):
				// A quiet Region whose feed is down keeps the quiet health
				// cadence while the backstop holds the account.
				out = append(out, SlowedRead{Account: account, Region: region, Service: SlowedHealthReads, Why: SlowedCallBudget,
					IntervalSeconds: int64(QuietRegionInterval/time.Second) * factor})
			}
		}
		for _, region := range names {
			// A busy Region's change feed, read more slowly to fit the
			// daily target.
			unit := model.Unit{Account: account, Region: region, Service: snapshot.ChangeService}
			if state := scheduler.units[unit.Key()]; state != nil && state.readEvery > intervals.Changes {
				out = append(out, SlowedRead{Account: account, Region: region, Service: snapshot.ChangeService,
					IntervalSeconds: int64(state.readEvery / time.Second), Why: SlowedDailyTarget})
			}
		}
		if plan.Healthy > 1 {
			why := SlowedDailyTarget
			if floored {
				why = SlowedCallBudget
			}
			out = append(out, SlowedRead{Account: account, Service: fastHealthUnit, Why: why,
				IntervalSeconds: int64(intervals.Health/time.Second) * int64(min(plan.Healthy, MaxHealthyStretch))})
		}
		if waiting {
			// Every read the backstop may defer waits: one row per kind of
			// read the account has, and the re-reads changes drive.
			listed := map[string]bool{}
			prefix := account + "/"
			for key := range scheduler.units {
				unit, ok := unitOfKey(key)
				if !ok || !strings.HasPrefix(key, prefix) || unit.Service == snapshot.ChangeService || KindOf(unit.Service) == KindHealth {
					continue
				}
				listed[slowedSourceOf(unit)] = true
			}
			listed[SlowedChangeRereads] = true
			for _, service := range slices.Sorted(maps.Keys(listed)) {
				out = append(out, SlowedRead{Account: account, Service: service, Why: SlowedCallBudget})
			}
			continue
		}
		if plan.Rotation > 1 {
			for _, service := range []string{serviceFunctionURLs, serviceAPIAuth, serviceDBSnapshots, serviceRoleUse} {
				interval := planCadence(model.Unit{Account: account, Service: service}, nil, intervals, plan, now, false, false).Interval
				out = append(out, SlowedRead{Account: account, Service: service, IntervalSeconds: int64(interval / time.Second), Why: SlowedDailyTarget})
			}
		}
		if plan.Inventory > 1 {
			out = append(out,
				SlowedRead{Account: account, Service: SourceInventory, IntervalSeconds: int64(intervals.Inventory/time.Second) * int64(plan.Inventory), Why: SlowedDailyTarget},
				SlowedRead{Account: account, Service: SourcePolicies, IntervalSeconds: int64(intervals.Policies/time.Second) * int64(plan.Inventory), Why: SlowedDailyTarget})
		}
	}
	return out
}

// PlanRelease is the share of the daily target a less stretched plan must
// project under before a stretch in force is released to it.
const PlanRelease = 0.9

// StretchRelease is the share of the daily target an account must fall
// below before a stretch is released, so the cadence does not flap at the
// target.
const StretchRelease = 0.8

// Stretched returns the stretch each account runs at now; an account not
// slowed down is absent.
func (scheduler *Scheduler) Stretched() map[string]int {
	if scheduler == nil {
		return nil
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	out := make(map[string]int, len(scheduler.stretched))
	for account, factor := range scheduler.stretched {
		out[account] = factor
	}
	return out
}

// checkFeeds marks each Region of the account whose change feed cannot
// drive re-reads: the last poll failed or was cut short, or the stretch
// read to the end is more than FeedLagLimit old. Inventory there falls
// back to FeedFallbackInterval until the feed recovers. A Region that is
// not turned on has no feed to miss.
func (scheduler *Scheduler) checkFeeds(target Target) {
	now := scheduler.now()
	store := scheduler.collector.Store()
	regions := append(cleanRegions(target.Regions), model.GlobalRegion)
	down := make(map[string]bool, len(regions))
	for _, region := range regions {
		unit := model.Unit{Account: target.AccountID, Region: region, Service: snapshot.ChangeService}
		scheduler.mu.Lock()
		state := scheduler.units[unit.Key()]
		off := state != nil && state.off
		// The global stream read with us-east-1 is read as slowly as it.
		reader := state
		if region == model.GlobalRegion && readWithGlobalHome(unit, target.Regions) {
			reader = scheduler.units[model.Unit{Account: target.AccountID, Region: catalog.GlobalHomeRegion, Service: snapshot.ChangeService}.Key()]
		}
		slowed := reader != nil && reader.readEvery > scheduler.intervals().Effective().Changes
		scheduler.mu.Unlock()
		if off {
			continue
		}
		checkpoint, err := store.Checkpoint(target.AccountID, region)
		if err != nil {
			down[region] = true
			continue
		}
		var end time.Time
		for _, interval := range checkpoint.Covered {
			if interval.To.After(end) {
				end = interval.To
			}
		}
		// A Region read more slowly is polled on purpose with too few pages
		// to read its stretches to the end: while its polls succeed, the
		// stretches they leave are labelled and its exposure reads are on
		// the budgeted fallback, so its feed is not down for lagging.
		lagging := end.IsZero() || now.Sub(end) > FeedLagLimit
		if slowed && !checkpoint.LastSuccessAt.IsZero() && now.Sub(checkpoint.LastSuccessAt) <= FeedLagLimit {
			lagging = false
		}
		down[region] = checkpoint.ErrorCode != "" || lagging
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	for region, bad := range down {
		key := target.AccountID + "/" + region
		if bad {
			scheduler.feedsDown[key] = true
		} else {
			delete(scheduler.feedsDown, key)
		}
	}
}

// policyRetry is how soon a policy read that failed is tried again.
const policyRetry = time.Hour

// policyState is what this process knows of one account's policy reads:
// the units it planned and when the next of them is due.
type policyState struct {
	units string
	next  time.Time
	// fallback names the policy reads on the exposure fallback, with its
	// interval, when next was worked out: a change to it looks again.
	fallback string
}

// runPolicy reads the account's policy units that are due. The cadence is
// per unit and kept in the store, not in this process: a unit is due when
// its own stored attempt, as any replica recorded it, is older than the
// interval, or it was never attempted. A restart or a second replica never
// reads a unit again inside the interval, and a new Region or a pass cut
// short reads only the units that need it. A trigger does not force a unit
// read inside its interval, but it always looks at the store again, so a
// unit never attempted (a first sync, an account connected again after a
// purge) runs at once. The replicas share one lock per account, and a
// replica that does not get it leaves the read to the one that did. It
// reports false only when ctx ended.
func (scheduler *Scheduler) runPolicy(ctx context.Context, target Target, interval time.Duration, forced bool) bool {
	now := scheduler.now()
	units := Plan(target.AccountID, target.Regions, KindPolicy)
	keys := make([]string, 0, len(units))
	for _, unit := range units {
		keys = append(keys, unit.Key())
	}
	fingerprint := strings.Join(keys, "\x00")
	scheduler.mu.Lock()
	state, known := scheduler.policy[target.AccountID]
	changed := map[string]bool{}
	stale := map[string][]string{}
	wholeAt, namedAt := map[string]time.Time{}, map[string]time.Time{}
	// fallback is, per policy read an exposure rule needs, the interval it
	// runs at least as often as while its change feed is incomplete.
	fallback := map[string]time.Duration{}
	for _, unit := range units {
		if every := scheduler.fallbackOf(unit, scheduler.intervals(), now); every.wide {
			fallback[unit.Key()] = every.every
		}
	}
	for _, key := range keys {
		if unit := scheduler.units[key]; unit != nil {
			wholeAt[key], namedAt[key] = unit.wholeReadAt, unit.namedReadAt
		}
		if scheduler.policyChanged[key] {
			changed[key] = true
			if items := scheduler.policyStale[key]; items != nil {
				stale[key] = items.targeted()
			}
		}
	}
	scheduler.mu.Unlock()
	fallbackKeys := make([]string, 0, len(fallback))
	for key, every := range fallback {
		fallbackKeys = append(fallbackKeys, key+"="+every.String())
	}
	sort.Strings(fallbackKeys)
	fallbackPrint := strings.Join(fallbackKeys, "\x00")
	// next counts the fallback in force when it was worked out: until it
	// changes, nothing is due before next.
	if !forced && len(changed) == 0 && known && state.units == fingerprint && state.fallback == fallbackPrint && now.Before(state.next) {
		return true
	}
	if scheduler.backstopHolds(target.AccountID, units) {
		// The backstop holds the pass and would defer every policy read:
		// nothing is locked or read for it, and they stay due.
		return true
	}
	store := scheduler.collector.Store()
	unlock, acquired, err := store.LockPolicyReads(ctx, target.AccountID)
	if err != nil || !acquired {
		return ctx.Err() == nil
	}
	defer unlock()
	statuses, err := store.Sync(ctx, snapshot.Query{Account: target.AccountID})
	if err != nil {
		return ctx.Err() == nil
	}
	attempted := map[string]time.Time{}
	failed := map[string]bool{}
	off := map[string]bool{}
	for _, status := range statuses {
		attempted[status.Unit.Key()] = status.Sync.AttemptedAt
		code := status.Sync.ErrorCode
		off[status.Unit.Key()] = code == awsauth.ErrRegionDisabled.Error() || code == CodeNotOnPlan
		failed[status.Unit.Key()] = status.Sync.State == model.SyncFailed && !off[status.Unit.Key()]
	}
	due := map[string]bool{}
	named := map[string][]string{}
	// driven are the units due only for a change: the projected day counts
	// their runs as re-reads, a run the cadence made due as its own.
	driven := map[string]bool{}
	why := map[string]claimWhy{}
	next := now.Add(interval)
	for _, every := range fallback {
		// A read on the exposure fallback is due again within it.
		if candidate := now.Add(every); candidate.Before(next) {
			next = candidate
		}
	}
	for _, key := range keys {
		at := attempted[key]
		// A change the scheduler saw after another replica's read is
		// read again; one older than the stored attempt is already in it.
		wait := interval
		if off[key] {
			// A Region that is not turned on is tried again once a day.
			wait = max(interval, scheduler.intervals().Effective().RegionsOff)
		}
		if failed[key] {
			// A failed read retries within the hour, not a full interval
			// later.
			wait = min(interval, policyRetry)
		}
		if every, ok := fallback[key]; ok && every < wait {
			wait = every
		}
		// A re-read of named resources is an attempt too: while the stored
		// attempt is this process's named re-read, the unit is also held to
		// its last whole read. A later attempt is another replica's.
		whole, partial := wholeAt[key], namedAt[key]
		wholeDue := !whole.IsZero() && now.Sub(whole) >= wait && partial.After(whole) && !at.After(partial.Add(unitTimeout))
		if at.IsZero() || now.Sub(at) >= wait || wholeDue || changed[key] {
			due[key] = true
			// With replicas, a read on the cadence is claimed on it, so
			// two replicas never both read inside the interval; a retry or
			// a change this replica polled is read now.
			why[key] = claimWhy{every: wait, force: failed[key] || changed[key]}
			// Due only for a change: the re-read fetches the resources the
			// changes named, when it can.
			onlyChanged := !at.IsZero() && now.Sub(at) < wait && !wholeDue
			driven[key] = changed[key] && onlyChanged
			if onlyChanged && len(stale[key]) > 0 {
				named[key] = stale[key]
			}
			continue
		}
		if !whole.IsZero() && partial.After(whole) && whole.Add(wait).Before(next) {
			next = whole.Add(wait)
		}
		if at.Add(wait).Before(next) {
			next = at.Add(wait)
		}
	}
	if len(due) > 0 {
		deferrable := make([]model.Unit, 0, len(due))
		for _, unit := range units {
			if due[unit.Key()] {
				deferrable = append(deferrable, unit)
			}
		}
		for _, unit := range scheduler.backstopDefers(target.AccountID, deferrable) {
			// The backstop holds the read: it stays due, its change marked,
			// for a later pass.
			delete(due, unit.Key())
			delete(named, unit.Key())
			delete(driven, unit.Key())
			delete(changed, unit.Key())
			next = now
		}
		if len(due) == 0 {
			return true
		}
	}
	var claimed map[string]model.Unit
	keeper := &claimKeeper{ctx: ctx}
	// The renewals stop however the read ends, a panic included.
	defer keeper.stop()
	if len(due) > 0 && scheduler.sharesUnits() {
		claimed = scheduler.claimDue(ctx, target.AccountID, due, why, now)
		for key := range changed {
			if !due[key] {
				// Another replica is reading it: the change stays to read.
				delete(changed, key)
			}
		}
		for key := range named {
			if !due[key] {
				delete(named, key)
			}
		}
		for key := range driven {
			if !due[key] {
				delete(driven, key)
			}
		}
		if len(due) > 0 {
			keeper = scheduler.keepClaims(ctx, target.AccountID, claimed)
		}
	}
	if len(due) > 0 {
		if len(named) > 0 {
			target.named = named
		}
		target.rereads = trueKeys(driven)
		report, err := scheduler.sync(keeper.ctx, target, []Kind{KindPolicy}, due)
		scheduler.backstopSpend(target.AccountID, report)
		if lost := keeper.stop(); lost != nil && ctx.Err() == nil {
			// The claims ran out or passed to another replica mid-read:
			// what had not committed was stopped and is read again; the
			// read records nothing but what did.
			report, err = committedOnly(report), nil
			scheduler.warnLostClaims(target.AccountID, len(claimed), lost)
			scheduler.releaseClaims(target.AccountID, claimed, why, Intervals{}, Report{})
			claimed = nil
			for key := range changed {
				delete(changed, key)
			}
			for _, unit := range report.Units {
				changed[unit.Unit.Key()] = true
			}
		}
		if err != nil {
			scheduler.releaseClaims(target.AccountID, claimed, why, Intervals{}, Report{})
			return ctx.Err() == nil
		}
		scheduler.notePolicies(report, now)
		scheduler.noteChangeReads(report, driven, now)
		scheduler.releaseClaims(target.AccountID, claimed, why, Intervals{}, report)
		for _, unit := range report.Units {
			if unit.Deferred {
				// Nothing was written: the change stays to read.
				delete(changed, unit.Unit.Key())
			}
		}
		defer func() {
			scheduler.mu.Lock()
			defer scheduler.mu.Unlock()
			for _, unit := range report.Units {
				if len(unit.Held) > 0 {
					// Another replica's generation holds these as it may
					// have read them later: read again on the next pass.
					scheduler.policyChanged[unit.Unit.Key()] = true
					stale := &staleItems{}
					stale.add(unit.Held, true)
					scheduler.policyStale[unit.Unit.Key()] = stale
				}
			}
		}()
	}
	scheduler.mu.Lock()
	scheduler.policy[target.AccountID] = policyState{units: fingerprint, next: next, fallback: fallbackPrint}
	for key := range changed {
		delete(scheduler.policyChanged, key)
		delete(scheduler.policyStale, key)
	}
	scheduler.mu.Unlock()
	return true
}

// notePolicies records what each policy unit run found, so a Region's
// keys and repositories count towards whether it is quiet. Their cadence
// stays in the store.
func (scheduler *Scheduler) notePolicies(report Report, now time.Time) {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	for _, unit := range report.Units {
		if unit.Busy || unit.Deferred {
			continue
		}
		state := scheduler.units[unit.Unit.Key()]
		if state == nil {
			state = &unitState{}
			scheduler.units[unit.Unit.Key()] = state
		}
		state.last = now
		if unit.Named == 0 {
			state.measure(unit.Calls)
		}
		state.off = unit.ErrorCode == awsauth.ErrRegionDisabled.Error() || unit.ErrorCode == CodeNotOnPlan
		if unit.Outcome == OutcomeCommitted {
			state.workload, state.committed = unit.Workload, true
			if unit.Named == 0 {
				state.wholeReadAt = now
			} else {
				state.namedReadAt = now
			}
		}
	}
}

// forget drops what this process knows of an account's units.
func (scheduler *Scheduler) forget(account string) {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	delete(scheduler.policy, account)
	delete(scheduler.seen, account)
	delete(scheduler.scanned, account)
	delete(scheduler.stretched, account)
	delete(scheduler.plans, account)
	delete(scheduler.levels, account)
	delete(scheduler.planViews, account)
	delete(scheduler.observedSince, account)
	delete(scheduler.history, account)
	delete(scheduler.ledgerStretch, account)
	delete(scheduler.feedReadAt, account)
	delete(scheduler.fallbackEvery, account)
	delete(scheduler.unscanned, account)
	delete(scheduler.guards, account)
	delete(scheduler.sharedRead, account)
	delete(scheduler.budgets, account)
	scheduler.collector.forgetReads(account)
	for key := range scheduler.woken {
		if strings.HasPrefix(key, account+"/") {
			delete(scheduler.woken, key)
		}
	}
	for key := range scheduler.feedsDown {
		if strings.HasPrefix(key, account+"/") {
			delete(scheduler.feedsDown, key)
		}
	}
	prefix := account + "/"
	for key := range scheduler.units {
		if strings.HasPrefix(key, prefix) {
			delete(scheduler.units, key)
		}
	}
	for key := range scheduler.policyChanged {
		if strings.HasPrefix(key, prefix) {
			delete(scheduler.policyChanged, key)
		}
	}
	for key := range scheduler.policyStale {
		if strings.HasPrefix(key, prefix) {
			delete(scheduler.policyStale, key)
		}
	}
}

func (scheduler *Scheduler) purgeRemovedAccounts(ctx context.Context) {
	if scheduler.accounts == nil {
		return
	}
	known, err := scheduler.accounts(ctx)
	if err != nil {
		// An incomplete account list must never read as "removed": skip the
		// whole purge pass and say so with a closed code.
		scheduler.collector.logf("aws collect: purge skipped code=account_list_unavailable")
		return
	}
	connected := make(map[string]bool, len(known))
	for _, account := range known {
		connected[account] = true
	}
	store := scheduler.collector.Store()
	stored, err := store.Accounts()
	if err != nil {
		return
	}
	for _, account := range stored {
		if !connected[account] {
			scheduler.forget(account)
			if err := store.PurgeAccount(account); err == nil {
				scheduler.collector.logf("aws collect: account=%s purged after it was removed", account)
			}
		}
	}
}

// trueKeys is the keys set to true, nil when none is.
func trueKeys(set map[string]bool) map[string]bool {
	var out map[string]bool
	for key, on := range set {
		if on {
			if out == nil {
				out = map[string]bool{}
			}
			out[key] = true
		}
	}
	return out
}
