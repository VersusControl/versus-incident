package collect

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// Default cadences. Every call is an event the customer's GuardDuty, extra
// trail copies and log pipeline price, so a unit runs no more often than
// what it reads changes: health often, and faster while something is
// wrong; inventory in full a few times a day, with the change feed driving
// re-reads of what changed in between.
const (
	// DefaultHealthInterval is how often a healthy health unit runs.
	DefaultHealthInterval = 10 * time.Minute
	// DefaultHealthHotInterval is how often a health unit runs while it
	// is unhealthy or its service changed recently.
	DefaultHealthHotInterval = 2 * time.Minute
	// DefaultHotFor is how long a health unit stays on the fast cadence
	// after it was last unhealthy or changed.
	DefaultHotFor = time.Hour
	// MaxHot is the longest a health unit stays on the fast cadence in one
	// spell: a unit that stays unhealthy for longer goes back to the
	// normal cadence, so one long outage does not cost five times the
	// calls all day.
	MaxHot = 6 * time.Hour
	// FeedFallbackInterval is the inventory cadence of a Region whose
	// change feed cannot drive re-reads (denied, capped or more than
	// FeedLagLimit behind): the full read cadence of before the feed.
	FeedFallbackInterval = 15 * time.Minute
	// FeedLagLimit is how far behind a Region's change feed may fall
	// before its inventory falls back to FeedFallbackInterval.
	FeedLagLimit = 2 * time.Hour
	// DefaultInventoryInterval is how often every inventory unit is read
	// in full.
	DefaultInventoryInterval = 6 * time.Hour
	// DefaultIdentityInterval is how often the account's identities are
	// read.
	DefaultIdentityInterval = time.Hour
	// DefaultTrailsInterval is how often the account's trails are read.
	DefaultTrailsInterval = 24 * time.Hour
	// DefaultRegionOffInterval is how often a unit runs in a Region that
	// is not turned on, or for a feature the account's plan lacks.
	DefaultRegionOffInterval = 24 * time.Hour
	// QuietRegionInterval is how often a unit runs in a quiet Region: one
	// turned on where no unit found anything someone put there and no
	// detection service is on. Its change feed polls every
	// QuietChangesInterval; a change event there, or a read that finds
	// something, brings the Region back to the normal cadence.
	QuietRegionInterval = 24 * time.Hour
	// QuietChangesInterval is how often a quiet Region's change feed polls:
	// a write there wakes the Region within it.
	QuietChangesInterval = 20 * time.Minute
	// QuietWakeFor is how long a change event in a quiet Region keeps it on
	// the normal cadence when the reads it triggers find nothing.
	QuietWakeFor = time.Hour
	// DefaultCredentialReportInterval and DefaultFindingsInterval are the
	// cadences of the credential report and imported findings.
	DefaultCredentialReportInterval = 4 * time.Hour
	DefaultFindingsInterval         = time.Hour
)

// Intervals is how often each kind of unit is re-read. A zero field takes
// its default.
type Intervals struct {
	// Inventory is the full inventory read; the change feed re-reads
	// changed units in between.
	Inventory time.Duration
	// Health is the cadence of a healthy health unit.
	Health time.Duration
	// Changes is the CloudTrail poll.
	Changes time.Duration
	// HealthHot is the cadence of an unhealthy or recently changed health
	// unit; it is never slower than Health.
	HealthHot time.Duration
	// HotFor is how long a unit stays hot once it is clear.
	HotFor time.Duration
	// Identity is the IAM read.
	Identity time.Duration
	// Policies is the resource policy read; never more often than the
	// full inventory.
	Policies time.Duration
	// Trails is the trail and event selector read.
	Trails time.Duration
	// RegionsOff is the cadence of a unit in a Region that is not turned
	// on, or one whose feature is not on the account's plan.
	RegionsOff time.Duration
	// CredentialReport and Findings are the cadences of those sources.
	CredentialReport time.Duration
	Findings         time.Duration
}

func orDefault(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

// Effective fills every zero field with its default.
func (intervals Intervals) Effective() Intervals {
	if intervals.Inventory > 0 && intervals.Health > 0 && intervals.Changes > 0 && intervals.HealthHot > 0 && intervals.HealthHot <= intervals.Health &&
		intervals.HotFor > 0 && intervals.Identity > 0 && intervals.Policies > 0 && intervals.Trails > 0 && intervals.RegionsOff > 0 &&
		intervals.CredentialReport > 0 && intervals.Findings > 0 {
		// Already filled: the scheduler fills them once a pass and the
		// cadence of every unit asks again.
		return intervals
	}
	out := intervals
	out.Inventory = orDefault(intervals.Inventory, DefaultInventoryInterval)
	out.Health = orDefault(intervals.Health, DefaultHealthInterval)
	out.Changes = orDefault(intervals.Changes, 5*time.Minute)
	out.HealthHot = min(orDefault(intervals.HealthHot, DefaultHealthHotInterval), out.Health)
	out.HotFor = orDefault(intervals.HotFor, DefaultHotFor)
	out.Identity = orDefault(intervals.Identity, DefaultIdentityInterval)
	// A policy interval left unset follows a slower inventory; one that
	// is set is the user's, and configuration refuses one below the
	// inventory interval.
	out.Policies = orDefault(intervals.Policies, max(PolicyInterval, out.Inventory))
	out.Trails = orDefault(intervals.Trails, DefaultTrailsInterval)
	out.RegionsOff = orDefault(intervals.RegionsOff, DefaultRegionOffInterval)
	out.CredentialReport = orDefault(intervals.CredentialReport, DefaultCredentialReportInterval)
	out.Findings = orDefault(intervals.Findings, DefaultFindingsInterval)
	return out
}

func (intervals Intervals) of(kind Kind) time.Duration {
	effective := intervals.Effective()
	switch kind {
	case KindHealth:
		return effective.Health
	case KindChanges:
		return effective.Changes
	case KindPolicy:
		return effective.Policies
	default:
		return effective.Inventory
	}
}

// unitState is what the scheduler knows of one unit from its own runs.
type unitState struct {
	// last is when the unit last ran.
	last time.Time
	// hotUntil keeps a health unit on the fast cadence: an hour after it
	// was last unhealthy or its service last changed. hotSince is when the
	// current spell started.
	hotUntil time.Time
	hotSince time.Time
	// spells are the unit's earlier spells on the fast cadence that ended
	// within the last day, each cut at MaxHot.
	spells []changeInterval
	// off is set while the unit's Region is not turned on, or its feature
	// is not on the account's plan.
	off bool
	// changed is set when the change feed showed a change the unit has
	// not read yet. It clears only when a run commits.
	changed bool
	// failures counts the runs in a row that did not commit, and retryAt
	// is when the next is due: a short, growing backoff, never the full
	// interval.
	failures int
	retryAt  time.Time
	// shared is, with replicas sharing the store, the unit's failure
	// record as the store last showed it. failures and retryAt stay unset
	// then: the store's record is the only count.
	shared sharedFailure
	// unstoredUntil is, with replicas, when this replica may claim the
	// unit again after a failed attempt whose release the store did not
	// record: the store's record does not hold that failure, so this
	// replica keeps its own backoff until then, or until its next write to
	// the store succeeds.
	unstoredUntil time.Time
	// markShared is the newest change mark this replica shared for
	// another replica to read while its own attempts of the unit fail.
	markShared time.Time
	// recheckAt is when a run that committed an answer AWS was still
	// preparing (a credential report being generated) reads again,
	// sooner than its cadence.
	recheckAt time.Time
	// busySince is when the unit's runs started finding its lock held by
	// another replica, zero when the last run was not busy; busyLogged is
	// set once that streak is logged.
	busySince  time.Time
	busyLogged bool
	// workload is set while the unit's last committed run found something
	// someone put in its Region or turned on there (UnitReport.Workload).
	workload bool
	// committed is set once a run of the unit committed: until then it
	// can't say its Region holds nothing.
	committed bool
	// calls is the calls a run of the unit makes, averaged over its recent
	// runs; measured is set once one has run.
	calls    float64
	measured bool
	// seededLast is, until the call ledger is read, the last read a
	// restarted process took from the unit's stored record (its last
	// attempt, which a re-read of named resources also moves).
	seededLast time.Time
	// partialCalls averages the runs on the fast cadence that read only
	// what made the unit fast; partialMeasured is set once one has run.
	partialCalls    float64
	partialMeasured bool
	// changeReadAt is when changes last drove a re-read of the unit, and
	// changeReads the re-reads they drove over the last day, with their
	// calls.
	changeReadAt time.Time
	changeReads  []changeRead
	// stale is what changes made stale that no run has read yet: named
	// resources a re-read fetches alone, or the whole unit.
	stale staleItems
	// wholeReadAt is when the unit's last committed run that read it whole
	// started: a change older than that is already in what it read.
	wholeReadAt time.Time
	// namedReadAt is when a committed re-read of named resources of a
	// policy unit last started: its stored attempt is not a whole read.
	namedReadAt time.Time
	// markedAt is when the change feed last marked the unit changed;
	// stateAt is when what its reads measured was last stored for the
	// other replicas, or taken from them.
	markedAt time.Time
	stateAt  time.Time
	// readEvery is, for a change poll, the widened interval its Region is
	// read at while its writes are more than its share of the daily call
	// target reads (zero on the normal cadence), as its last poll said.
	readEvery time.Duration
	// pairEvery is, for a change poll, the poll interval its pair's shared
	// record held when this process last polled it or found it polled
	// (UnitReport.PairEvery). It only says when to check the record: the
	// poll itself decides from the record, under the pair's lock.
	pairEvery time.Duration
	// recentCalls is, for a change poll, its price at its recent runs
	// (measureCycle); zero for any other unit.
	recentCalls float64
	// oneTimeAt is when the unit last made calls that do not repeat: its
	// first whole read, or a change poll catching up on its backlog.
	oneTimeAt time.Time
	// polls holds the calls of a change poll's runs over the last day:
	// the poll is priced by their mean, so the sweeps between steady polls
	// and the account's quiet and busy hours all count, and a busy half
	// hour is not taken for the whole day's rate.
	polls []changeRead
}

// changeRead is one re-read changes drove, its calls, and whether it read
// the whole unit; for a change poll, the interval it read at and whether
// a stretch it was to read was cut short.
type changeRead struct {
	at    time.Time
	calls int
	whole bool
	every time.Duration
	cut   bool
	// paced says the poll read under the pacing governor's page floor: a
	// cut it made is the governor's, not its Region's writes.
	paced bool
	// events and minutes are the write events a change poll read and the
	// minutes it read in full: its Region's write rate. cutRate is the
	// events a minute the pages of a cut-short poll held.
	events  int
	minutes float64
	cutRate float64
}

// recentChangeReads counts the change-driven re-reads of the last day,
// their calls and how many read the whole unit, forgetting older ones.
func (state *unitState) recentChangeReads(now time.Time) (reads, calls, whole int) {
	kept := state.changeReads[:0]
	for _, read := range state.changeReads {
		if now.Sub(read.at) < 24*time.Hour {
			kept = append(kept, read)
			reads++
			calls += read.calls
			if read.whole {
				whole++
			}
		}
	}
	state.changeReads = kept
	return reads, calls, whole
}

// measureCycle prices a change poll, the run at now included, two ways.
// The plan's price (calls) is the higher of the day's mean and the rate
// each of the last three hours held at least (once the record spans half
// a day; before that its mean is recent enough): a half-hour spell does
// not read as a day's rate, a rise that lasts three hours does. The recent price (recentCalls),
// which the squeeze and the headroom checks are cautious with, is the
// higher of the latest changeCostWindow runs (a sweep cycle) and the last
// hour's runs. The runs of the last day are kept.
func (state *unitState) measureCycle(calls int, now time.Time, every time.Duration, cut, paced bool, events int, minutes float64) {
	kept := state.polls[:0]
	for _, poll := range state.polls {
		if now.Sub(poll.at) < 24*time.Hour {
			kept = append(kept, poll)
		}
	}
	state.polls = append(kept, changeRead{at: now, calls: calls, every: every, cut: cut, paced: paced, events: events, minutes: minutes})
	window, windowRuns, hour, hourRuns, day := 0, 0, 0, 0, 0
	var hours [3]struct{ calls, runs int }
	for index := len(state.polls) - 1; index >= 0; index-- {
		poll := state.polls[index]
		day += poll.calls
		if windowRuns < changeCostWindow {
			window += poll.calls
			windowRuns++
		}
		if now.Sub(poll.at) < time.Hour {
			hour += poll.calls
			hourRuns++
		}
		if back := int(now.Sub(poll.at) / time.Hour); back < len(hours) {
			hours[back].calls += poll.calls
			hours[back].runs++
		}
	}
	state.recentCalls = float64(window) / float64(windowRuns)
	if hourRuns > 0 {
		state.recentCalls = max(state.recentCalls, float64(hour)/float64(hourRuns))
	}
	state.calls, state.measured = float64(day)/float64(len(state.polls)), true
	// The rate the last three hours each held at least: a rise counts
	// once it has lasted all three.
	sustained := math.Inf(1)
	for _, each := range hours {
		if each.runs == 0 {
			sustained = 0
			break
		}
		sustained = min(sustained, float64(each.calls)/float64(each.runs))
	}
	// While the record is shorter than half a day its mean is already
	// recent; past that a lasting rise lifts it.
	if now.Sub(state.polls[0].at) >= 12*time.Hour {
		state.calls = max(state.calls, sustained)
	}
}

// measurePartial folds the calls of a run that read only what made the
// unit fast into that kind of run's average.
func (state *unitState) measurePartial(calls int) {
	if !state.partialMeasured {
		state.partialCalls, state.partialMeasured = float64(calls), true
		return
	}
	state.partialCalls = (3*state.partialCalls + float64(calls)) / 4
}

// measure folds one run's calls into the unit's average.
func (state *unitState) measure(calls int) {
	if !state.measured {
		state.calls, state.measured = float64(calls), true
		return
	}
	state.calls = (3*state.calls + float64(calls)) / 4
}

// changeInterval is a stretch of time.
type changeInterval struct{ from, to time.Time }

// sharedFailure is a unit's run of failed whole attempts since its last
// committed whole read, by any replica, as the shared store holds it:
// streak attempts in a row, the last one at failedAt, by this replica when
// mine. retryAt, while set, is when the streak's backoff ends; only a
// committed whole read clears it.
type sharedFailure struct {
	streak   int
	mine     bool
	failedAt time.Time
	retryAt  time.Time
}

// pending reports whether a retry of the unit is pending.
func (failure sharedFailure) pending() bool { return !failure.retryAt.IsZero() }

// claimAt is the earliest time the store may grant this replica the unit
// while a retry is pending, by its rule (grantAWSUnitClaim in
// pkg/storage): after one failure the replica that failed waits for the
// retry time and any other yield after the failure, and a change this
// replica noticed (changedAt) is read at once, but by the replica that
// failed only after yield. After two or more failures every replica waits
// for the retry time; for a change, yield after the last failure, or at
// once when every running replica is sick and the change is newer than
// the failure, which only the store knows, so a replica with a change
// asks at once. A replica whose last pass did not fail is granted yield
// after the last failure, which only the store knows too, so every
// replica but the one that failed last asks from then. Whether this
// replica is sick only the store knows as well: a sick one asks as any
// other and is refused.
func (failure sharedFailure) claimAt(changedAt time.Time, yield time.Duration) time.Time {
	changed := !changedAt.IsZero()
	switch {
	case failure.streak <= 1 && failure.mine:
		if changed {
			return minTime(failure.failedAt.Add(yield), failure.retryAt)
		}
		return failure.retryAt
	case changed:
		return time.Time{}
	case failure.streak <= 1 || !failure.mine:
		return minTime(failure.failedAt.Add(yield), failure.retryAt)
	default:
		return failure.retryAt
	}
}

// heat puts a health unit on the fast cadence until until, starting a new
// spell when it was not hot at now.
func (state *unitState) heat(now, until time.Time) {
	if !now.Before(state.hotUntil) {
		if !state.hotSince.IsZero() {
			state.spells = append(state.spells, changeInterval{from: state.hotSince, to: minTime(state.hotUntil, state.hotSince.Add(MaxHot))})
		}
		state.hotSince = now
	}
	if until.After(state.hotUntil) {
		state.hotUntil = until
	}
}

// hotTime is how long the unit was on the fast cadence over the last day
// to now, the current spell included, forgetting older spells.
func (state *unitState) hotTime(now time.Time) time.Duration {
	since := now.Add(-24 * time.Hour)
	within := func(from, to time.Time) time.Duration {
		from, to = maxTime(from, since), minTime(to, now)
		return max(to.Sub(from), 0)
	}
	var total time.Duration
	kept := state.spells[:0]
	for _, spell := range state.spells {
		if spell.to.After(since) {
			kept = append(kept, spell)
			total += within(spell.from, spell.to)
		}
	}
	state.spells = kept
	if !state.hotSince.IsZero() {
		total += within(state.hotSince, minTime(state.hotUntil, state.hotSince.Add(MaxHot)))
	}
	return total
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// hot reports whether a health unit is on the fast cadence at now: inside
// its spell, and for no longer than MaxHot.
func (state *unitState) hot(now time.Time) bool {
	return state != nil && now.Before(state.hotUntil) && now.Sub(state.hotSince) < MaxHot
}

// firstReadRetries are the waits before each retry of a unit that has
// never read and failed for a passing reason (a timeout, a network error,
// throttling): its account's first read, and so the first-read summary,
// waits on it. After them it falls back to its kind's backoff.
var firstReadRetries = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 2 * time.Minute, 2 * time.Minute}

// retryBackoff is how long a unit waits after failures runs in a row did
// not commit: health from 2 minutes, inventory from 15, doubling, capped
// at the health interval and at an hour, and never longer than the unit's
// own interval. A unit that has never read and failed for a passing reason
// (firstRead) first retries on firstReadRetries.
func retryBackoff(unit model.Unit, failures int, intervals Intervals, interval time.Duration, firstRead ...bool) time.Duration {
	if len(firstRead) > 0 && firstRead[0] && failures >= 1 && failures <= len(firstReadRetries) {
		return min(firstReadRetries[failures-1], interval)
	}
	effective := intervals.Effective()
	base, ceiling := FeedFallbackInterval, time.Hour
	switch {
	case unit.Service == snapshot.ChangeService:
		base, ceiling = effective.Changes, effective.Changes
	case KindOf(unit.Service) == KindHealth:
		base, ceiling = effective.HealthHot, effective.Health
	}
	wait := base
	for step := 1; step < failures && wait < ceiling; step++ {
		wait *= 2
	}
	return min(wait, ceiling, interval)
}

// UnitCadence is how often one unit runs at a moment: the interval in
// force and why.
type UnitCadence struct {
	Interval time.Duration
	// Hot is set when a health unit is on the fast cadence.
	Hot bool
	// Stretched is set when the daily call target slowed the unit down.
	Stretched bool
	// FeedDown is set when the Region's change feed cannot drive re-reads
	// and the full read runs on the fallback cadence.
	FeedDown bool
	// Quiet is set when the unit's Region holds nothing to read often and
	// the unit runs on QuietRegionInterval.
	Quiet bool
}

// quietCadence slows a unit of a quiet Region to QuietRegionInterval times
// factor (the daily target's stretch of quiet Regions), and its change feed
// to QuietChangesInterval, which no stretch lengthens: never a health unit
// on its fast cadence after a change, nor a policy read, whose cadence is
// the account's.
func quietCadence(cadence UnitCadence, unit model.Unit, quiet bool, factor int) UnitCadence {
	if !quiet || cadence.Hot || KindOf(unit.Service) == KindPolicy {
		return cadence
	}
	if unit.Service == snapshot.ChangeService {
		// The us-east-1 poll reads the account's global stream too: it
		// keeps the global stream's cadence.
		if unit.Region == catalog.GlobalHomeRegion {
			return cadence
		}
		// The change poll is what wakes the Region: never stretched.
		if cadence.Interval >= QuietChangesInterval {
			return cadence
		}
		return UnitCadence{Interval: QuietChangesInterval, Quiet: true}
	}
	factor = max(factor, 1)
	interval := QuietRegionInterval * time.Duration(factor)
	if cadence.Interval >= interval {
		return cadence
	}
	return UnitCadence{Interval: interval, Quiet: true, Stretched: factor > 1}
}

// StretchPlan is how far the daily call target slows an account's reads.
// Over the target the scheduler stretches the least valuable reads first:
// the quiet Regions' reads (never their change polls), then the health
// read of a populated Region's healthy target groups (at most to
// MaxHealthyStretch times the health interval; unhealthy, new or changed
// groups keep the fast read), then the per-item rotating reads (function
// URLs, API authorization, database snapshots, role use), then the
// inventory and policy reads. No other health read and no change read of
// a Region that holds something is stretched. A field of 1 (or 0) is not
// stretched.
type StretchPlan struct {
	Quiet     int `json:"quiet"`
	Rotation  int `json:"rotation"`
	Inventory int `json:"inventory"`
	Healthy   int `json:"healthy_target_groups"`
}

// MaxHealthyStretch is the most the daily target lengthens the health read
// of healthy target groups: from 10 minutes to 20 at the defaults.
const MaxHealthyStretch = 2

// stretchLevels are the plans the scheduler steps through, least to most
// stretched.
var stretchLevels = []StretchPlan{
	{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1},
	{Quiet: 2, Healthy: 1, Rotation: 1, Inventory: 1},
	{Quiet: 4, Healthy: 1, Rotation: 1, Inventory: 1},
	{Quiet: 4, Healthy: MaxHealthyStretch, Rotation: 1, Inventory: 1},
	{Quiet: 4, Healthy: MaxHealthyStretch, Rotation: 2, Inventory: 1},
	{Quiet: 4, Healthy: MaxHealthyStretch, Rotation: 4, Inventory: 1},
	{Quiet: 4, Healthy: MaxHealthyStretch, Rotation: 4, Inventory: 2},
	{Quiet: 4, Healthy: MaxHealthyStretch, Rotation: 4, Inventory: 4},
	{Quiet: 4, Healthy: MaxHealthyStretch, Rotation: 4, Inventory: 8},
}

// fastHealthUnit is the health unit whose full read covers every target
// group, healthy or not; its fast runs read only the unhealthy, new or
// changed ones.
const fastHealthUnit = "elbv2"

// rotationServices are the per-item reads that rotate through their items
// a capped number at a time.
var rotationServices = map[string]bool{serviceFunctionURLs: true, serviceAPIAuth: true, serviceDBSnapshots: true, serviceRoleUse: true}

// planCadence is the interval a unit runs at under a stretch plan, in a
// quiet Region or not; feedDown puts it on FeedFallbackInterval.
func planCadence(unit model.Unit, state *unitState, intervals Intervals, plan StretchPlan, now time.Time, feedDown, quiet bool) UnitCadence {
	fallback := time.Duration(0)
	if feedDown {
		fallback = FeedFallbackInterval
	}
	return planCadenceWith(unit, state, intervals, plan, now, unitFallback{every: fallback}, quiet)
}

// unitFallback is the interval a unit falls back to while its change feed
// cannot be relied on, zero for none. A feed that is down (denied,
// failing, behind) puts the inventory reads on it; a feed that leaves
// stretches unread (wide) puts every read an exposure or identity rule
// needs on it, the identity and policy reads included.
type unitFallback struct {
	every time.Duration
	wide  bool
}

// planCadenceWith is planCadence with the unit's fallback. A unit on the
// fallback is not slowed by the rotation stretch or a quiet Region.
func planCadenceWith(unit model.Unit, state *unitState, intervals Intervals, plan StretchPlan, now time.Time, fallback unitFallback, quiet bool) UnitCadence {
	cadence := cadenceWith(unit, state, intervals, max(plan.Inventory, 1), now, fallback)
	if unit.Service == fastHealthUnit && plan.Healthy > 1 && !cadence.Hot && !quiet && !(state != nil && state.off) {
		// The healthy groups' read: a fast run, which reads the others,
		// keeps its own cadence.
		cadence.Interval *= time.Duration(min(plan.Healthy, MaxHealthyStretch))
		cadence.Stretched = true
	}
	if rotationServices[unit.Service] && plan.Rotation > 1 && !(cadence.FeedDown && fallback.wide) && !(state != nil && state.off) {
		cadence.Interval *= time.Duration(plan.Rotation)
		cadence.Stretched = true
	}
	// A Region whose change feed is down is read on the feed's fallback:
	// no write could wake it. A feed that leaves stretches unread takes a
	// unit off the quiet cadence only when the fallback sets its interval.
	leaveQuiet := fallback.every > 0 && (!fallback.wide || cadence.FeedDown)
	return quietCadence(cadence, unit, quiet && !leaveQuiet, plan.Quiet)
}

// cadenceOf is the interval a unit runs at. factor stretches the inventory
// and policy cadences when the account is over its daily call target;
// health, changes and identity are never stretched.
//
// feedDown is set when the change feed of the unit's Region cannot drive
// re-reads: inventory then falls back to FeedFallbackInterval.
func cadenceOf(unit model.Unit, state *unitState, intervals Intervals, factor int, now time.Time, feedDown ...bool) UnitCadence {
	fallback := time.Duration(0)
	if len(feedDown) > 0 && feedDown[0] {
		fallback = FeedFallbackInterval
	}
	return cadenceWith(unit, state, intervals, factor, now, unitFallback{every: fallback})
}

// cadenceWith is cadenceOf with the unit's fallback: an inventory read,
// and on a wide fallback an identity or policy read too, runs at least
// that often.
func cadenceWith(unit model.Unit, state *unitState, intervals Intervals, factor int, now time.Time, fallback unitFallback) UnitCadence {
	effective := intervals.Effective()
	factor = max(factor, 1)
	if state != nil && state.off {
		return UnitCadence{Interval: effective.RegionsOff}
	}
	onFallback := func(cadence UnitCadence, wide bool) UnitCadence {
		if fallback.every > 0 && (fallback.wide || !wide) && cadence.Interval > fallback.every {
			return UnitCadence{Interval: fallback.every, FeedDown: true}
		}
		return cadence
	}
	switch {
	case unit.Service == snapshot.ChangeService:
		if state != nil && state.readEvery > effective.Changes {
			// A busy Region's feed, read more slowly to fit the daily target.
			return UnitCadence{Interval: state.readEvery, Stretched: true}
		}
		return UnitCadence{Interval: effective.Changes}
	case unit.Service == identityService:
		return onFallback(UnitCadence{Interval: effective.Identity}, true)
	case unit.Service == serviceCredentialReport:
		return UnitCadence{Interval: effective.CredentialReport}
	case unit.Service == serviceTrails:
		return UnitCadence{Interval: effective.Trails}
	case findingsServices[unit.Service]:
		// Slowed by the daily target like the other hourly reads.
		return UnitCadence{Interval: effective.Findings * time.Duration(factor), Stretched: factor > 1}
	}
	if interval, ok := fixedCadences[unit.Service]; ok {
		// The hourly check units are inventory reads on a cadence of their
		// own: the daily target slows them like the rest of the inventory.
		// A daily read, like the trails, is left alone.
		if interval >= DefaultTrailsInterval || unit.Service == serviceDatabaseEvents {
			// The RDS event read is never slowed: an event older than a
			// day leaves its window, so a slower read would miss it.
			return UnitCadence{Interval: interval}
		}
		return UnitCadence{Interval: interval * time.Duration(factor), Stretched: factor > 1}
	}
	switch KindOf(unit.Service) {
	case KindHealth:
		if state.hot(now) && effective.HealthHot < effective.Health {
			return UnitCadence{Interval: effective.HealthHot, Hot: true}
		}
		return UnitCadence{Interval: effective.Health}
	case KindPolicy:
		return onFallback(UnitCadence{Interval: effective.Policies * time.Duration(factor), Stretched: factor > 1}, true)
	}
	return onFallback(UnitCadence{Interval: effective.Inventory * time.Duration(factor), Stretched: factor > 1}, false)
}

// StretchFactor is how much slower the inventory and policy reads run for
// an account that made calls24h requests in the last 24 hours against a
// daily target. At or under the target nothing is stretched.
func StretchFactor(calls24h int64, target int) int {
	if target <= 0 || calls24h <= int64(target) {
		return 1
	}
	ratio := float64(calls24h) / float64(target)
	switch {
	case ratio <= 1.5:
		return 2
	case ratio <= 3:
		return 4
	}
	return 8
}

// StretchedSources are the sources the daily target slows down first;
// health is protected.
func StretchedSources() []string { return []string{SourceInventory, SourcePolicies} }

// derivedUnit is a unit a change to another service's API can make stale,
// for the events that can.
type derivedUnit struct {
	service string
	events  func(name string) bool
}

// changeUnits are the units a change re-reads beside the unit named after
// its service: the EC2 API also answers the network and transit gateway
// reads, and S3 the bucket policy read. Instance churn (an autoscaler
// launching nodes) is an EC2 change too, so only network events re-read
// the network units.
var changeUnits = map[string][]derivedUnit{
	"ec2": {
		{service: "vpc", events: vpcEvent},
		{service: serviceNetworkACLs, events: func(name string) bool { return strings.Contains(name, "NetworkAcl") }},
		{service: servicePublicImages, events: func(name string) bool {
			return strings.Contains(name, "SnapshotAttribute") || strings.Contains(name, "ImageAttribute")
		}},
		{service: serviceTransitGateway, events: func(name string) bool { return strings.Contains(name, "TransitGateway") }},
		{service: serviceVolumes, events: func(name string) bool { return strings.HasSuffix(name, "Volume") }},
	},
	"s3": {{service: serviceS3Policy, events: policyEvent}},
	"elbv2": {{service: serviceListeners, events: func(name string) bool {
		return strings.Contains(name, "Listener") || strings.Contains(name, "LoadBalancer")
	}}},
	"lambda": {{service: serviceFunctionURLs, events: func(name string) bool {
		return strings.Contains(name, "FunctionUrl") || strings.HasPrefix(name, "CreateFunction")
	}}},
	"api-gateway": {{service: serviceAPIAuth, events: func(string) bool { return true }}},
	"rds":         {{service: serviceDBSnapshots, events: func(name string) bool { return strings.Contains(name, "Snapshot") }}},
	"iam": {{service: serviceRoleUse, events: func(name string) bool {
		return strings.Contains(name, "Role") && !strings.Contains(name, "InstanceProfile")
	}}},
}

// networkWords name the EC2 events that change a network: VPCs, subnets,
// routes, gateways, security groups, network ACLs, endpoints and peering.
var networkWords = []string{"Vpc", "Subnet", "Route", "Gateway", "SecurityGroup", "NetworkAcl", "Peering", "Endpoint", "Address"}

func networkEvent(name string) bool {
	for _, word := range networkWords {
		if strings.Contains(name, word) {
			return true
		}
	}
	return false
}

// policyEvent reports whether an event can change a resource policy or the
// set of resources that have one. Policy reads are metered, so other
// changes to the service wait for the policy cadence.
func policyEvent(name string) bool {
	return strings.Contains(name, "Policy") || strings.HasPrefix(name, "Create") || strings.HasPrefix(name, "Delete") ||
		strings.HasPrefix(name, "ScheduleKeyDeletion") || strings.HasPrefix(name, "CancelKeyDeletion")
}

// serviceAliases are services whose changes the change list names after
// the API, where the collector reads them under another unit.
var serviceAliases = map[string]string{
	"servicecatalog":       snapshot.AppRegistryService,
	"cloudtrail":           serviceTrails,
	"elasticloadbalancing": "elbv2",
	"monitoring":           "cloudwatch",
	"autoscaling":          "auto-scaling",
	"events":               "eventbridge",
	"states":               "step-functions",
	"apigateway":           "api-gateway",
	"health":               "aws-health",
}

// unitsForChange lists the units a change makes stale, in the account.
// The collector re-reads a whole unit, so a change it cannot pin to one
// resource still refreshes everything that resource could be.
func unitsForChange(change model.Change) []model.Unit {
	service := change.Service
	if alias, ok := serviceAliases[service]; ok {
		service = alias
	}
	// A failed call changed nothing, and a dry run (which AWS always
	// answers with an error, Client.DryRunOperation when it would have
	// worked) changes nothing either: neither re-reads anything. Busy
	// clusters dry-run every fleet and interface they create.
	if churnEvents[change.EventName] && !reassigns(change) || change.ErrorCode != "" {
		return nil
	}
	if reassigns(change) {
		// The address and its Elastic IP land on the interface: the
		// network read re-reads it. The instance's own public address is
		// its primary one, which cannot be moved.
		return []model.Unit{{Account: change.Account, Region: change.Region, Service: "vpc"}}
	}
	services := []string{service}
	for _, derived := range changeUnits[service] {
		if derived.events(change.EventName) {
			services = append(services, derived.service)
		}
	}
	if tagEvent(change.EventName) {
		services = append(services, snapshot.TagService)
	}
	var out []model.Unit
	for index, name := range services {
		for _, entry := range specs {
			if entry.service != name {
				continue
			}
			// The unit named after the event's API is re-read only for the
			// events that change what it reads; a derived unit's events are
			// already its own.
			if index == 0 && !wakes(name, entry.kind, change.EventName) {
				continue
			}
			if index > 0 && entry.kind == KindPolicy && !policyEvent(change.EventName) {
				continue
			}
			region := change.Region
			if entry.global {
				region = model.GlobalRegion
			}
			out = append(out, model.Unit{Account: change.Account, Region: region, Service: name})
		}
	}
	return out
}

// CadenceOf is how often a unit service is read at the given intervals:
// its kind's effective interval (a health unit's base interval, not its
// fast one).
func CadenceOf(service string, intervals Intervals) time.Duration {
	if interval, ok := fixedCadences[service]; ok {
		return interval
	}
	switch {
	case service == serviceTrails:
		return intervals.Effective().Trails
	case findingsServices[service]:
		return intervals.Effective().Findings
	}
	if service == serviceCredentialReport {
		return intervals.Effective().CredentialReport
	}
	return intervals.of(KindOf(service))
}

// changeCostWindow is how many of a change poll's latest runs at its
// interval in force decide whether its Region is read more slowly: a
// sweep cycle, so the costly sweep and the cheap polls between are priced
// together. The scheduler gathers the runs before a poll and the poll adds
// itself, so exactly that many are priced.
const changeCostWindow = changeSweepEvery

// changeCost is what a Region's change polls cost at the interval in force,
// over its latest changeCostWindow runs at that interval: how many there
// are, their pages a day at that interval, whether one was cut short, and
// the write events they read over the minutes they read in full (the
// Region's write rate, which says what a narrower step would cost).
type changeCost struct {
	Every     time.Duration
	Polls     int
	PagesADay float64
	Capped    bool
	Events    int
	Minutes   float64
}

// with adds one run at every to the cost; runs priced at another interval
// are left out.
func (cost changeCost) with(pages, events int, minutes float64, capped bool, every time.Duration) changeCost {
	if cost.Every != every {
		cost = changeCost{}
	}
	perDay := float64(24*time.Hour) / float64(every)
	total := cost.PagesADay/perDay*float64(cost.Polls) + float64(pages)
	return changeCost{Every: every, Polls: cost.Polls + 1, PagesADay: total / float64(cost.Polls+1) * perDay, Capped: cost.Capped || capped,
		Events: cost.Events + events, Minutes: cost.Minutes + minutes}
}

// sharesBusyPages reports whether a Region's change reading takes a part
// of the busy Regions' page allowance: its reading is slowed and its polls
// were cut short within the last day, or none is on record yet (after a
// restart). A Region the squeeze widened whose polls read to their end
// takes none, so it neither shrinks the floods' page budget nor is cut
// short by it.
func (state *unitState) sharesBusyPages(base time.Duration, now time.Time) bool {
	if state == nil || state.readEvery <= base {
		return false
	}
	return state.recentlyCut(now) || !slices.ContainsFunc(state.polls, func(poll changeRead) bool { return poll.calls > 0 })
}

// readingHold is how long a Region's change reading holds before the plan
// squeezes or releases it.
const readingHold = 6 * time.Hour

// readingChangedWithin reports whether the Region's change reading changed
// within hold: a poll on record within it ran at another interval than
// the one in force, so the reading changed after that poll.
func (state *unitState) readingChangedWithin(hold, base time.Duration, now time.Time) bool {
	if state == nil {
		return false
	}
	every := max(state.readEvery, base)
	for index := len(state.polls) - 1; index >= 0 && now.Sub(state.polls[index].at) < hold; index-- {
		if max(state.polls[index].every, base) != every {
			return true
		}
	}
	return false
}

// spentDayPages is the pages a day the Region's change polls spend at the
// reading interval every, from their runs since the interval last changed:
// the higher of their latest changeCostWindow runs and their runs of the
// last hour, each over the time since the first of them, so a rise in
// writes counts within the hour. ok is false with fewer than two such
// polls.
func (state *unitState) spentDayPages(every, base time.Duration, now time.Time) (float64, bool) {
	window, windowRuns, hour, hourRuns, polls := 0, 0, 0, 0, 0
	var windowFirst, hourFirst time.Time
	for index := len(state.polls) - 1; index >= 0; index-- {
		poll := state.polls[index]
		if now.Sub(poll.at) >= 24*time.Hour || max(poll.every, base) != every {
			break
		}
		polls++
		if windowRuns < changeCostWindow {
			window += poll.calls
			windowRuns++
			windowFirst = poll.at
		}
		if now.Sub(poll.at) < time.Hour {
			hour += poll.calls
			hourRuns++
			hourFirst = poll.at
		}
	}
	if polls < 2 || !now.After(windowFirst) {
		return 0, false
	}
	day := float64(24 * time.Hour)
	spent := float64(window) * day / float64(now.Sub(windowFirst))
	if hourRuns >= 2 && now.After(hourFirst) {
		spent = max(spent, float64(hour)*day/float64(now.Sub(hourFirst)))
	}
	return spent, true
}

// recentlyCut reports whether a change poll was cut short within the last
// day by its Region's writes, not by the pacing governor's page floor.
func (state *unitState) recentlyCut(now time.Time) bool {
	return state != nil && slices.ContainsFunc(state.polls, func(poll changeRead) bool { return poll.cut && !poll.paced && now.Sub(poll.at) < 24*time.Hour })
}

// floodWindow is how far back a Region's flood state looks: its polls'
// settled readings of the last two hours, nothing older.
const floodWindow = 2 * time.Hour

// floodReading is one poll's measure of its Region's writes: whether they
// flood it (pollReading).
type floodReading struct {
	high bool
}

// floodState is what a Region's polls say of a flood: their settled
// readings within floodWindow, oldest first, and whether any poll of the
// last day is on record at all.
type floodState struct {
	readings []floodReading
	measured bool
}

// pageSampleMargin is how far over the rate that fills a normal poll the
// pages of a cut-short poll must read to count as a flood. A cut poll's
// settled pages (under the page floor, one page) cover under a minute: they
// sample how dense the writes were just there, and a Region's ordinary
// bursts read well over its rate. Minutes read in full measure the rate
// itself and count at the line.
const pageSampleMargin = 2

// pollReading is what one change poll measured of its Region's writes:
// for a cut-short poll, the rate its pages held in its settled reads
// (cutRate); for one read in full, its events over the minutes it read.
// ok is false when it measured nothing; high says the rate floods.
func pollReading(cut bool, cutRate float64, events int, minutes float64, base time.Duration, budget int) (high, ok bool) {
	switch {
	case cut && cutRate > 0:
		return fillsNormalPolls(cutRate/pageSampleMargin, base, budget), true
	case !cut && minutes > 0 && events > 0:
		return fillsNormalPolls(float64(events)/minutes, base, budget), true
	}
	return false, false
}

// floodState is the Region's flood evidence from its recorded polls.
func (state *unitState) floodState(now time.Time, base time.Duration, budget int) floodState {
	var out floodState
	if state == nil {
		return out
	}
	for _, poll := range state.polls {
		if now.Sub(poll.at) >= 24*time.Hour {
			continue
		}
		out.measured = true
		if high, ok := pollReading(poll.cut, poll.cutRate, poll.events, poll.minutes, base, budget); ok && now.Sub(poll.at) < floodWindow {
			out.readings = append(out.readings, floodReading{high: high})
		}
	}
	return out
}

// with adds one more poll's reading, if it measured one.
func (flood floodState) with(high, ok bool) floodState {
	if !ok {
		return flood
	}
	readings := append(append([]floodReading(nil), flood.readings...), floodReading{high: high})
	return floodState{readings: readings, measured: flood.measured}
}

// flooded reports whether the Region's own writes flood it. Through the
// window's readings, oldest first, it enters a flood after two high ones in
// a row and leaves after two low ones in a row: one page that held a burst
// never enters, one quiet page in a flood never leaves, and a window with
// no high reading is no flood. With no poll on record before (a restarted
// process has none yet), a poll's one reading decides.
func (flood floodState) flooded() bool {
	if !flood.measured {
		return len(flood.readings) == 1 && flood.readings[0].high
	}
	in, run := false, 0
	for _, reading := range flood.readings {
		if reading.high == in {
			run = 0
			continue
		}
		run++
		if run == 2 {
			in, run = !in, 0
		}
	}
	return in
}

// fillsNormalPolls reports whether a write rate fills the normal page
// budget of a sweep on the normal cadence: a poll cut short at that rate
// is cut by the Region's own writes, whatever page floor it read under.
func fillsNormalPolls(perMinute float64, base time.Duration, budget int) bool {
	return perMinute > 0 && budget > 0 && stretchPages(perMinute, changeLateness+changeSweepEvery*base) > float64(budget)
}

// perMinute is the Region's write rate the cost measured, zero when it
// read no minute in full.
func (cost changeCost) perMinute() float64 {
	if cost.Minutes <= 0 {
		return 0
	}
	return float64(cost.Events) / cost.Minutes
}

// changeCost prices the change poll at every from its latest runs at that
// interval within the last day, since the interval last changed: the
// changeCostWindow-1 before the next poll, which adds itself. A skip that
// read nothing is not a run.
func (state *unitState) changeCost(every time.Duration, now time.Time) changeCost {
	cost := changeCost{Every: every}
	pages := 0
	for index := len(state.polls) - 1; index >= 0 && cost.Polls < changeCostWindow-1; index-- {
		poll := state.polls[index]
		if now.Sub(poll.at) >= 24*time.Hour {
			break
		}
		if poll.calls <= 0 {
			continue
		}
		if poll.every != every {
			// Only the runs since the interval last changed.
			break
		}
		cost.Polls++
		pages += poll.calls
		cost.Capped = cost.Capped || poll.cut
		cost.Events += poll.events
		cost.Minutes += poll.minutes
	}
	if cost.Polls > 0 {
		cost.PagesADay = float64(pages) / float64(cost.Polls) * float64(24*time.Hour) / float64(every)
	}
	return cost
}

// pagedCutHold is how long a Region's polls must all be cut short by the
// page floor, events left unread, before its exposure reads go on the
// fallback anyway: writes spread over many Regions would otherwise leave
// its changes unread for as long as the floor holds.
const pagedCutHold = 2 * time.Hour

// pagedCut reports whether every poll of the Region in the last
// pagedCutHold, and since, was cut short with events left unread. It reads
// the polls this process holds.
func (state *unitState) pagedCut(now time.Time) bool {
	if state == nil {
		return false
	}
	since := time.Time{}
	for index := len(state.polls) - 1; index >= 0; index-- {
		poll := state.polls[index]
		if poll.calls <= 0 {
			continue
		}
		if !poll.cut {
			break
		}
		since = poll.at
	}
	return !since.IsZero() && now.Sub(since) >= pagedCutHold
}

// feedPartial reports whether a change poll leaves stretches of its
// Region unread: its latest run cut short, or one cut short within the
// last FeedFallbackInterval. A Region read more slowly that reads each
// stretch to the end leaves nothing unread; one read more slowly with no
// run on record yet (a restarted process) is taken as leaving some until
// a run says otherwise. A change missed in a stretch left unread is found
// by the next read of the unit that holds it.
func (state *unitState) feedPartial(base time.Duration, now time.Time) bool {
	partial, _ := state.feedPartialWhy(base, now)
	return partial
}

// feedPartialWhy is feedPartial, and whether the Region is partial only
// because the page floor has cut its polls for pagedCutHold.
func (state *unitState) feedPartialWhy(base time.Duration, now time.Time) (partial, paged bool) {
	if state == nil {
		return false, false
	}
	if state.readEvery > base && !slices.ContainsFunc(state.polls, func(poll changeRead) bool { return poll.calls > 0 }) {
		return true, false
	}
	latest := true
	for index := len(state.polls) - 1; index >= 0; index-- {
		poll := state.polls[index]
		if poll.calls <= 0 {
			continue
		}
		// A cut the pacing governor's page floor made in a Region its own
		// writes have not cut short within a day is the daily target's: it
		// does not put the Region's exposure reads on the fallback, which
		// would spend what the governor just saved on every Region's reads
		// at once. In a Region its writes flood it does.
		if poll.cut && (!poll.paced || state.recentlyCut(now)) && (latest || now.Sub(poll.at) < FeedFallbackInterval) {
			return true, false
		}
		latest = false
		if now.Sub(poll.at) >= FeedFallbackInterval {
			break
		}
	}
	// Cut short by the page floor for long enough: its exposure reads go on
	// the widest fallback step, so its changes are read within hours.
	if state.pagedCut(now) {
		return true, true
	}
	return false, false
}
