package collect

import (
	"context"
	"math"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// The pacing governor holds an account's measured spend to its daily call
// target whatever the projection says. The projection only chooses the
// cheapest plan that should fit; the governor reads what the call ledger,
// which every replica writes, holds of the account's calls that count
// toward the cap (capWindow: all but a newly connected account's first
// read and its first day's catch-up) and defers reads while they run
// ahead of the target's pace.
//
// Its level is a function of the shared ledger alone, so every replica and
// a restarted process compute the same one: nothing it decides is kept in
// memory. The window W runs from the account's first ledger record, or a
// day back when that is older; it may hold target × W / 24 h plus a burst
// allowance that starts at paceBurst of the target and turns into a guard
// of paceGuard under it as W reaches a day (paceAllowed), so a warm-up's
// front-loaded hours fit and a full day is held under the target. The
// burst is only for a warm-up: a window whose last hour ran faster than
// paceBurstRate times the target's pace gets none. Pacing starts at the
// first pass after every unit planned for the account committed a run,
// over a window of at least paceFloorWindow.
//
// The level is the band the excess over that pace falls in (paceBand of
// the target each): over at all is the first step, each further band the
// next. Within an hour the window is held to the pace at the hour's end,
// so the level only rises during an hour and can fall only at an hour's
// turn. The stretch steps carry from hour to hour: a whole hour that ends
// over the pace sets them to its band, one that ends paceMargin or more
// under it and itself ran within a day's pace clears them, any other
// keeps what the hour before had.
// The steps the last two whole hours ended with are held, so a step is
// given back no sooner than two hours after it was last needed. The page
// floor and the squeeze act while the window runs over its pace now, at
// the band it calls for, or within paceMargin of it at the band the held
// hours reached, and so are the first given back.
//
// The governor never slows a health spell on the fast cadence, never slows
// a change feed below its floor, never hides a feed that is down, and never
// moves the exposure fallback off its budgeted interval.

// pacingStep is a step the governor defers reads by, in the order taken.
type pacingStep int

const (
	paceNone pacingStep = iota
	// paceInventory runs the inventory and policy reads at their widest
	// stretch.
	paceInventory
	// paceRotations runs the rotating per-item reads at their widest
	// stretch.
	paceRotations
	// paceQuietHealth runs quiet Regions' reads and the health reads (not
	// a fast-cadence spell) at their widest stretch.
	paceQuietHealth
	// paceFeedPages holds every slowed change feed, busy or squeezed, to
	// the busy feeds' floor of pages, a page a poll at the least.
	paceFeedPages
	// paceSqueeze widens every change reading one step at its next poll,
	// the costliest first: one Region a pass cannot keep up with sixteen
	// busy ones.
	paceSqueeze
)

const (
	// paceBurst is the share of the daily target a window just begun may
	// run over its straight-line pace.
	paceBurst = 0.15
	// paceGuard is the share of the daily target under it a full day's
	// pace sits.
	paceGuard = 0.02
	// paceBand is the share of the daily target each step's band of excess
	// spans.
	paceBand = 0.0025
	// paceBurstRate is how many times the target's pace a window's last
	// hour may run and still be a warm-up that gets the burst.
	paceBurstRate = 2
	// paceFloorWindow is the shortest window a pace is taken over, so one
	// pass's noise cannot trip it.
	paceFloorWindow = 15 * time.Minute
	// paceMargin is the share of the daily target under the pace a whole
	// hour must end before the stretch steps it held are given back.
	paceMargin = 0.05
	// paceStepHold is how far apart two Regions' readings are released.
	paceStepHold = 2 * time.Hour
)

// pacing is the governor's level for an account as the last pass computed
// it from the ledger, kept for the views and the pass's reads only.
type pacing struct {
	// step is the level; live the level the window's excess calls for
	// now, which the page floor and the squeeze follow.
	step, live     pacingStep
	spent, allowed float64
	// daySpent is the steady calls of the window that ends now, window
	// long: what the plan's relaxing and the releases are weighed against
	// on the first day.
	daySpent float64
	window   time.Duration
	// forward is, once a whole day is on record, how many more calls a day
	// fit the window at its tightest in the next 24 hours.
	forward float64
	full    bool
}

// WithCallWindow sets how the scheduler reads, per account, every call the
// call ledger holds between from and to (first reads and catch-up
// included; capWindow takes out what the cap leaves out), and first, when
// each account's ledger record starts: every replica's when the ledger is
// shared, this process's own in file or memory mode. The pacing governor
// reads them.
func WithCallWindow(window func(ctx context.Context, from, to time.Time) (map[string]int64, error),
	first func(ctx context.Context, account string) (time.Time, bool, error)) SchedulerOption {
	return func(scheduler *Scheduler) { scheduler.callWindow, scheduler.callFirst = window, first }
}

// WithSteadyWindow sets how the scheduler reads, per account, the steady
// calls between from and to (first reads and catch-up left out): what
// says whether a window's front-load is a warm-up of steady reading, which
// gets the pacing burst, or not. Without it the governor reads every call.
func WithSteadyWindow(steady func(ctx context.Context, from, to time.Time) (map[string]int64, error)) SchedulerOption {
	return func(scheduler *Scheduler) { scheduler.steadyWindow = steady }
}

// paceAllowed is the steady calls a window that is share of a day may
// hold: the target's share of the day, with a burst allowance of
// paceBurst of the target on a window just begun that turns into a guard
// of paceGuard under it at a full day.
func paceAllowed(limit, share float64) float64 {
	return limit*share + limit*(paceBurst*(1-share)-paceGuard*share)
}

// paceBandOf is the level an excess over the pace calls for.
func paceBandOf(excess, limit float64) pacingStep {
	if excess <= 0 {
		return paceNone
	}
	return min(paceSqueeze, paceInventory+pacingStep(math.Floor(excess/(paceBand*limit))))
}

// pace computes the account's governor level from the ledger for this
// pass. Nothing is paced without a daily target or a ledger, or before the
// ledger holds an hour of the account's reads.
func (scheduler *Scheduler) pace(ctx context.Context, target Target) pacingStep {
	account := target.AccountID
	scheduler.mu.Lock()
	delete(scheduler.paceForwards, account)
	if flushes := scheduler.collector.HeldFlushes(); flushes != scheduler.paceFlushes {
		// Counts held through a ledger outage were written into hours
		// already past: every kept hour is read again.
		clear(scheduler.paceHours)
		scheduler.paceFlushes = flushes
	}
	scheduler.mu.Unlock()
	level, live, spent, allowed := scheduler.paceLevel(ctx, target)
	if scheduler.paceOff {
		level, live = paceNone, paceNone
	}
	daySpent, window := scheduler.paceDay(ctx, target)
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	forward, full := scheduler.paceForwards[account]
	scheduler.pacing[account] = &pacing{step: level, live: live, spent: spent, allowed: allowed, daySpent: daySpent, window: window,
		forward: forward, full: full}
	return level
}

// paceLevel is the governor's level for the account at now, from the
// ledger alone, and the level its excess calls for now.
func (scheduler *Scheduler) paceLevel(ctx context.Context, target Target) (level, live pacingStep, spent, allowed float64) {
	account := target.AccountID
	// Each computation of the level reads the ledger afresh, once a
	// window; what the pass reads after it (paceDay) reuses its reads.
	scheduler.mu.Lock()
	clear(scheduler.paceReads)
	clear(scheduler.paceFirsts)
	scheduler.mu.Unlock()
	if scheduler.callTarget == nil || scheduler.callWindow == nil || scheduler.callFirst == nil {
		return paceNone, paceNone, 0, 0
	}
	limit := float64(scheduler.callTarget())
	if limit <= 0 {
		return paceNone, paceNone, 0, 0
	}
	first, ok, err := scheduler.firstRead(ctx, account)
	now := scheduler.now()
	committed := ok && scheduler.paceStarted(target, now, first)
	if err != nil || !ok || !committed {
		return paceNone, paceNone, 0, 0
	}
	hour := now.Truncate(time.Hour)
	if now.Sub(first) >= 24*time.Hour+time.Hour {
		return scheduler.paceForward(ctx, target, hour, now, limit)
	}
	// Now: the calls so far against the pace at the hour's end.
	excess, spent, allowed, ok := scheduler.paceExcess(ctx, account, first, now, hour.Add(time.Hour), limit)
	if !ok {
		return paceNone, paceNone, 0, 0
	}
	// The first day's spend never runs ahead of what the rest of the day,
	// at a conservative floor, still leaves under the cap: the floor is a
	// fixed 90% of the pace target, or what a whole hour at the widest step
	// made, when more (an account that cannot fit at all). The bound reads
	// settled whole hours only (paceCacheable), so every replica reads the
	// same rows; the first settled hour, which holds the first reads, is
	// left to the pace.
	settled := hour
	if !scheduler.paceCacheable(settled) {
		settled = settled.Add(-time.Hour)
	}
	if settled.Sub(first) >= 2*time.Hour {
		floor := paceDayOneFloor * paceAllowed(limit, 1)
		// Whether the last settled hour ran at the widest step is read from
		// the ledger, as the level is: its own excess over the pace called
		// for the widest step.
		if past, ok := scheduler.paceHourExcess(ctx, account, first, settled, limit); ok && paceBandOf(past, limit) >= paceSqueeze {
			if calls, ok := scheduler.paceWholeHour(ctx, account, settled); ok {
				floor = max(floor, calls*24)
			}
		}
		if left := first.Add(24 * time.Hour).Sub(settled); left > 0 {
			if done, err := scheduler.capWindow(ctx, account, first, settled); err == nil {
				bound := paceAllowed(limit, 1) - floor*float64(left)/float64(24*time.Hour)
				if over := float64(done[account]) - bound; over > excess {
					excess = over
				}
			}
		}
	}
	live = paceBandOf(excess, limit)

	// The stretch steps the whole hours of the last day carried, oldest
	// first; the last two are held.
	carried, held := paceNone, paceNone
	for back := paceCarryHours - 1; back >= 0; back-- {
		end := hour.Add(-time.Duration(back) * time.Hour)
		if end.Sub(first) < paceFloorWindow {
			continue
		}
		past, ok := scheduler.paceHourExcess(ctx, account, first, end, limit)
		if !ok {
			continue
		}
		switch {
		case past > 0:
			carried = paceBandOf(past, limit)
		case past <= -paceMargin*limit && scheduler.paceRateFits(ctx, account, end, limit):
			carried = paceNone
		}
		if back < 2 {
			held = max(held, carried)
		}
	}
	// The page floor and the squeeze the held hours reached stay until the
	// window runs paceMargin under its pace and the last whole hour ran
	// within it; the stretch steps stay regardless.
	if excess > -paceMargin*limit || !scheduler.paceRateFits(ctx, account, hour, limit) {
		live = max(live, held)
	}
	return max(live, min(held, paceQuietHealth)), live, spent, allowed
}

// paceForward is the governor's level once the account has a whole day on
// record. A trailing window cannot tell what it will hold in a few hours,
// so the governor looks ahead: kept(h) is what of the current day stays in
// the window h hours from now (the day without its oldest h hours), and
// the rate is the last whole hour's steady calls.
//
//   - It engages, one band at a time, when kept(h) + rate × h goes over a
//     full day's cap for any whole h from 1 to 24 (paceForwardExcess).
//   - A step is given back only when kept(h) + (rate + what the step saves)
//     × h stays a band under the cap for every h (paceStepSaving prices the
//     saving at the recent price; for the page floor, what the capped feeds
//     would read uncapped). The steps carry from whole hour to whole hour,
//     one given back an hour, the last two hours' held.
//
// The whole hours come from the ledger and do not change once past, so
// every replica and a restarted process compute the same level.
func (scheduler *Scheduler) paceForward(ctx context.Context, target Target, hour, now time.Time, limit float64) (level, live pacingStep, spent, allowed float64) {
	account := target.AccountID
	cap := paceAllowed(limit, 1)
	hours := make([]float64, 2*paceCarryHours+1)
	for back := 1; back < len(hours); back++ {
		calls, ok := scheduler.paceWholeHour(ctx, account, hour.Add(-time.Duration(back-1)*time.Hour))
		if !ok {
			return paceNone, paceNone, 0, 0
		}
		hours[back] = calls
	}
	current, err := scheduler.capWindow(ctx, account, hour, now)
	if err != nil {
		return paceNone, paceNone, 0, 0
	}
	hours[0] = float64(current[account])
	scheduler.mu.Lock()
	savings := scheduler.paceStepSavings(target)
	scheduler.mu.Unlock()
	// Now: the day so far is the current hour and the 23 whole hours
	// before it.
	excess := paceForwardExcess(hours, 0, hours[1], cap)
	live = paceBandOf(excess, limit)
	carried, held := paceNone, paceNone
	for back := paceCarryHours - 1; back >= 0; back-- {
		// The day that ended back whole hours ago: the 24 whole hours before
		// that hour end, the newest standing for the current hour.
		day := hours[back+1:]
		past := paceForwardExcess(day, 0, day[0], cap)
		switch {
		case past > 0:
			carried = max(carried, paceBandOf(past, limit))
		case carried > paceNone && paceForwardExcess(day, 0, day[0]+savings[carried]/24, cap) <= -paceBand*limit:
			carried--
		}
		if back < 2 {
			held = max(held, carried)
		}
	}
	window := 0.0
	for _, calls := range hours[:24] {
		window += calls
	}
	scheduler.mu.Lock()
	scheduler.paceForwards[account] = paceForwardRoom(hours, hours[1], cap-paceBand*limit)
	scheduler.mu.Unlock()
	return max(live, held), max(live, held), window, cap
}

// paceForwardExcess is how far the window would run over the cap at its
// worst in the next 24 hours: kept(h) + rate × h - cap, at the greatest h.
// hours[0] is the current hour so far and hours[k] the k-th whole hour
// back; the window is the current hour and the 23 whole hours before it.
func paceForwardExcess(hours []float64, _ int, rate, cap float64) float64 {
	worst := math.Inf(-1)
	for h := 1; h <= 24; h++ {
		kept := 0.0
		// What stays: the current hour and the newest 23-h whole hours.
		for back := 0; back <= 23-h && back < len(hours); back++ {
			kept += hours[back]
		}
		if h == 24 {
			kept = 0
		}
		worst = max(worst, kept+rate*float64(h)-cap)
	}
	return worst
}

// paceForwardRoom is how many more calls a day the window has room for at
// its tightest in the next 24 hours, a band under the cap.
func paceForwardRoom(hours []float64, rate, room float64) float64 {
	tightest := math.Inf(1)
	for h := 1; h <= 24; h++ {
		kept := 0.0
		for back := 0; back <= 23-h && back < len(hours); back++ {
			kept += hours[back]
		}
		if h == 24 {
			kept = 0
		}
		tightest = min(tightest, (room-kept-rate*float64(h))*24/float64(h))
	}
	return tightest
}

// paceWholeHour is the account's steady calls in the whole hour that ends
// at end, kept once read: a past hour's ledger rows no longer change.
func (scheduler *Scheduler) paceWholeHour(ctx context.Context, account string, end time.Time) (float64, bool) {
	key := paceHourKey{account: account, end: end, limit: -1}
	scheduler.mu.Lock()
	calls, known := scheduler.paceHours[key]
	scheduler.mu.Unlock()
	if known {
		return calls, true
	}
	got, err := scheduler.capWindow(ctx, account, end.Add(-time.Hour), end)
	if err != nil {
		return 0, false
	}
	calls = float64(got[account])
	scheduler.mu.Lock()
	for held := range scheduler.paceHours {
		if held.account == account && end.Sub(held.end) > 50*time.Hour {
			delete(scheduler.paceHours, held)
		}
	}
	if scheduler.paceCacheable(end) {
		scheduler.paceHours[key] = calls
	}
	scheduler.mu.Unlock()
	return calls, true
}

// paceStepSavings is, by step, the calls a day giving it back would add, at
// the recent price: the stretch steps by the projected day with and
// without them, the page floor by what the slowed feeds would read
// uncapped over what they read now, the squeeze by nothing (its readings
// come back through the releases). The caller holds scheduler.mu.
func (scheduler *Scheduler) paceStepSavings(target Target) [paceSqueeze + 1]float64 {
	var out [paceSqueeze + 1]float64
	account := target.AccountID
	intervals := scheduler.intervals()
	now := scheduler.now()
	quiet := map[string]bool{}
	for _, region := range cleanRegions(target.Regions) {
		quiet[region] = scheduler.quietRegion(account, region, now)
	}
	plan := scheduler.plans[account]
	if plan == (StretchPlan{}) {
		plan = stretchLevels[0]
	}
	scheduler.recentPricing = true
	for step := paceInventory; step <= paceQuietHealth; step++ {
		with, _ := scheduler.projectDay(account, intervals, paced(plan, step), quiet, now)
		without, _ := scheduler.projectDay(account, intervals, paced(plan, step-1), quiet, now)
		out[step] = max(without-with, 0)
	}
	scheduler.recentPricing = false
	base := intervals.Effective().Changes
	for _, region := range cleanRegions(target.Regions) {
		state := scheduler.units[model.Unit{Account: account, Region: region, Service: snapshot.ChangeService}.Key()]
		if state == nil || state.readEvery <= base {
			continue
		}
		cost := state.changeCost(state.readEvery, now)
		spent, ok := state.spentDayPages(state.readEvery, base, now)
		if !ok {
			continue
		}
		out[paceFeedPages] += max(readingDayPages(cost.perMinute(), state.readEvery, base)-spent, 0)
	}
	return out
}

// paceDayOneFloor is the share of the pace target the first day's floor
// holds back for the rest of the day: an account whose day at the
// governor's widest step fits in it fits the cap.
const paceDayOneFloor = 0.90

// paceDay is the account's steady calls in the window that ends now (from
// its first ledger record, or a day back) and the window's length; zero
// before pacing starts.
func (scheduler *Scheduler) paceDay(ctx context.Context, target Target) (float64, time.Duration) {
	if scheduler.callTarget == nil || scheduler.callWindow == nil || scheduler.callFirst == nil {
		return 0, 0
	}
	account := target.AccountID
	first, ok, err := scheduler.firstRead(ctx, account)
	now := scheduler.now()
	committed := ok && scheduler.paceStarted(target, now, first)
	if err != nil || !ok || !committed {
		return 0, 0
	}
	from := maxTime(first, now.Add(-24*time.Hour))
	calls, err := scheduler.capWindow(ctx, account, from, now)
	if err != nil {
		return 0, 0
	}
	return float64(calls[account]), max(now.Sub(from), paceFloorWindow)
}

// paceRoom reports whether a step that adds extra calls a day fits the
// measured headroom: on the first day, the window's steady calls plus
// extra over the hours left in the day stay at or under a full day's pace
// less one band; once a whole day is on record, the forward check. Before pacing
// starts there is nothing measured and every step fits; a step that adds
// nothing always does. The caller holds scheduler.mu.
func (scheduler *Scheduler) paceRoom(account string, extra float64) bool {
	return extra <= 0 || extra <= scheduler.paceRoomLeft(account)
}

// paceRoomLeft is how many more calls a day the measured spend has room
// for, a band under the cap: negative when it already runs over, infinite
// before pacing starts. The caller holds scheduler.mu.
func (scheduler *Scheduler) paceRoomLeft(account string) float64 {
	state := scheduler.pacing[account]
	if state == nil || state.window <= 0 || scheduler.callTarget == nil {
		return math.Inf(1)
	}
	if state.full {
		// The same forward check the governor gives steps back by.
		return state.forward
	}
	limit := float64(scheduler.callTarget())
	// The first day: the window's calls so far, and what a step adds over
	// the hours the day still has to run.
	left := max(24*time.Hour-state.window, 0)
	if left <= 0 {
		return paceAllowed(limit, 1) - paceBand*limit - state.daySpent
	}
	return (paceAllowed(limit, 1) - paceBand*limit - state.daySpent) * float64(24*time.Hour) / float64(left)
}

// paceStarted reports whether pacing has started for the account: every
// unit planned for it made its attempt (allCommitted), or the ledger holds
// a quarter of an hour of its calls, so a unit that never commits cannot
// hold the governor off.
func (scheduler *Scheduler) paceStarted(target Target, now, first time.Time) bool {
	if now.Sub(first) >= paceFloorWindow {
		return true
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	return scheduler.allCommitted(target)
}

// allCommitted reports whether every unit planned for the account has
// made its attempt: committed a run, failed one, or is off, from the units' records, which replicas
// share and a restarted process reads back. The caller holds
// scheduler.mu.
//
// With shared records, a unit no record names (one that is off, whose
// state no replica stores) does not hold pacing off once another unit has
// committed: a restarted process paces from its first pass, as the
// processes before it did.
func (scheduler *Scheduler) allCommitted(target Target) bool {
	unknown, committed := false, false
	for _, unit := range Plan(target.AccountID, cleanRegions(target.Regions)) {
		if unit.Service == snapshot.ChangeService {
			continue
		}
		switch state := scheduler.units[unit.Key()]; {
		case state == nil:
			unknown = true
		case state.committed || state.off || state.failures > 0:
			// Committed, off, or tried and failed: a unit that keeps failing
			// has had its attempt.
			committed = committed || state.committed || state.failures > 0
		default:
			return false
		}
	}
	return !unknown || committed && scheduler.sharedRead[target.AccountID]
}

// paceCarryHours is how many whole hours back the stretch steps are
// carried from.
const paceCarryHours = 24

// paceHourExcess is paceExcess for the window that ends at the whole hour
// end. A whole hour's ledger rows no longer change, so its value is kept
// once read: a cache of what the ledger says, not a decision.
func (scheduler *Scheduler) paceHourExcess(ctx context.Context, account string, first, end time.Time, limit float64) (float64, bool) {
	key := paceHourKey{account: account, first: first, end: end, limit: limit}
	scheduler.mu.Lock()
	excess, known := scheduler.paceHours[key]
	scheduler.mu.Unlock()
	if known {
		return excess, true
	}
	excess, _, _, ok := scheduler.paceExcess(ctx, account, first, end, end, limit)
	if !ok {
		return 0, false
	}
	scheduler.mu.Lock()
	for held := range scheduler.paceHours {
		if held.account == account && end.Sub(held.end) > 25*time.Hour {
			delete(scheduler.paceHours, held)
		}
	}
	if scheduler.paceCacheable(end) {
		scheduler.paceHours[key] = excess
	}
	scheduler.mu.Unlock()
	return excess, true
}

// paceRateFits reports whether the whole hour that ends at end ran, scaled
// to a day, at or under a full day's pace less one band: a step is given
// back only then, however far under its pace the window is. A window can
// sit under its pace on an earlier governed day while the reads it lets
// back run far over. A whole hour's ledger rows no longer change, so its
// answer is kept once read.
func (scheduler *Scheduler) paceRateFits(ctx context.Context, account string, end time.Time, limit float64) bool {
	key := paceHourKey{account: account, end: end, limit: -limit}
	scheduler.mu.Lock()
	calls, known := scheduler.paceHours[key]
	scheduler.mu.Unlock()
	if !known {
		got, err := scheduler.capWindow(ctx, account, end.Add(-time.Hour), end)
		if err != nil {
			return false
		}
		calls = float64(got[account])
		scheduler.mu.Lock()
		if scheduler.paceCacheable(end) {
			scheduler.paceHours[key] = calls
		}
		scheduler.mu.Unlock()
	}
	return calls*24 <= paceAllowed(limit, 1)-paceBand*limit
}

// capWindow is the account's calls between from and to that count toward
// the daily cap: every call but the first read of a newly connected
// account and the backlog catch-up of its first day (from its first ledger
// record to a day later), which the ledger keeps on their own rows (every
// call less the steady ones). Catch-up after an outage or a restart, past
// the first day, counts. It reads the ledger alone, through the pass's
// reads (windowRead, firstRead).
func (scheduler *Scheduler) capWindow(ctx context.Context, account string, from, to time.Time) (map[string]int64, error) {
	return scheduler.capCount(ctx, account, from, to, scheduler.windowRead, scheduler.firstRead)
}

// capCount is capWindow over the given ledger reads: the pass's, which it
// keeps for the rest of the pass, or the ledger's own, read afresh.
func (scheduler *Scheduler) capCount(ctx context.Context, account string, from, to time.Time,
	read func(ctx context.Context, steady bool, from, to time.Time) (map[string]int64, error),
	firstOf func(ctx context.Context, account string) (time.Time, bool, error)) (map[string]int64, error) {
	all, err := read(ctx, false, from, to)
	if err != nil || scheduler.steadyWindow == nil || scheduler.callFirst == nil {
		return all, err
	}
	first, ok, err := firstOf(ctx, account)
	if err != nil {
		return nil, err
	}
	if !ok {
		return all, nil
	}
	lo, hi := maxTime(from, first), minTime(to, first.Add(24*time.Hour))
	if !lo.Before(hi) {
		return all, nil
	}
	whole, err := read(ctx, false, lo, hi)
	if err != nil {
		return nil, err
	}
	steady, err := read(ctx, true, lo, hi)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for key, calls := range all {
		out[key] = calls
	}
	out[account] -= max(whole[account]-steady[account], 0)
	return out, nil
}

// paceCacheMargin is how long after its end a whole hour's ledger rows
// are taken as final: a pass that crossed the hour stamps its calls with
// the hour it started in, and writes them when it ends, up to a unit's
// timeout later.
const paceCacheMargin = 2 * unitTimeout

// paceCacheable reports whether the whole hour that ended at end is old
// enough to keep its ledger answer. The caller holds scheduler.mu.
func (scheduler *Scheduler) paceCacheable(end time.Time) bool {
	return scheduler.now().Sub(end) >= paceCacheMargin
}

// paceHourKey names a whole hour's excess over the pace (or, keyed with
// a negative limit, the hour's steady calls).
type paceHourKey struct {
	account    string
	first, end time.Time
	limit      float64
}

// paceExcess is how far the account's steady calls from the window's start
// to to run over the pace of the window that ends at end.
func (scheduler *Scheduler) paceExcess(ctx context.Context, account string, first, to, end time.Time, limit float64) (excess, spent, allowed float64, ok bool) {
	from := maxTime(first, end.Add(-24*time.Hour))
	calls, err := scheduler.capWindow(ctx, account, from, to)
	if err != nil {
		return 0, 0, 0, false
	}
	window := max(end.Sub(from), paceFloorWindow)
	share := min(float64(window)/float64(24*time.Hour), 1)
	allowed = limit * share
	// The burst is for a warm-up: a window whose last hour (or all of it,
	// when shorter) ran faster than paceBurstRate times the target's
	// pace is not warming up and gets none.
	recent := min(max(to.Sub(from), paceFloorWindow), time.Hour)
	last, err := scheduler.windowRead(ctx, scheduler.steadyWindow != nil, to.Add(-recent), to)
	if err != nil {
		return 0, 0, 0, false
	}
	if float64(last[account]) <= paceBurstRate*limit*float64(recent)/float64(24*time.Hour) {
		allowed = paceAllowed(limit, share)
	}
	spent = float64(calls[account])
	return spent - allowed, spent, allowed, true
}

// paced is the plan with the governor's stretch steps taken: never less
// stretched than the projection chose.
func paced(plan StretchPlan, step pacingStep) StretchPlan {
	widest := stretchLevels[len(stretchLevels)-1]
	if step >= paceInventory {
		plan.Inventory = max(plan.Inventory, widest.Inventory)
	}
	if step >= paceRotations {
		plan.Rotation = max(plan.Rotation, widest.Rotation)
	}
	if step >= paceQuietHealth {
		plan.Quiet = max(plan.Quiet, widest.Quiet)
		plan.Healthy = max(plan.Healthy, widest.Healthy)
	}
	return plan
}

// pacingOf is the account's governor level and the level its excess calls
// for now, which the page floor and the squeeze follow. The caller holds
// scheduler.mu.
func (scheduler *Scheduler) pacingOf(account string) (level, live pacingStep) {
	state := scheduler.pacing[account]
	if state == nil {
		return paceNone, paceNone
	}
	return state.step, state.live
}

// budgetSlowsFeeds reports whether the daily call budget slows an
// account's change feeds: the governor holds them at its page floor, or
// the backstop holds them at one page. A capped feed's Coverage row then
// says the budget limits its reads, and the Settings row says the same.
func budgetSlowsFeeds(live pacingStep, hold *budgetHold) bool {
	return live >= paceFeedPages || hold.pagesFloored()
}

// PaceView is an account's pacing governor as the last pass computed it.
type PaceView struct {
	Step    int     `json:"step"`
	Live    int     `json:"live"`
	Spent   float64 `json:"spent"`
	Allowed float64 `json:"allowed"`
}

// Pacing reports each account's pacing governor.
func (scheduler *Scheduler) Pacing() map[string]PaceView {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	out := map[string]PaceView{}
	for account, state := range scheduler.pacing {
		out[account] = PaceView{Step: int(state.step), Live: int(state.live), Spent: state.spent, Allowed: state.allowed}
	}
	return out
}

// paceRead is one ledger window read: all calls, or the steady ones.
type paceRead struct {
	steady   bool
	from, to time.Time
}

// windowRead reads a ledger window, the steady calls when steady, once a
// pass: the governor, its first-day look-ahead and the cap window ask for
// the same windows, and every read is a pass over the ledger's rows. The
// reads are dropped each time the level is computed (paceLevel).
func (scheduler *Scheduler) windowRead(ctx context.Context, steady bool, from, to time.Time) (map[string]int64, error) {
	key := paceRead{steady: steady, from: from, to: to}
	scheduler.mu.Lock()
	held, ok := scheduler.paceReads[key]
	scheduler.mu.Unlock()
	if ok {
		return held, nil
	}
	read := scheduler.callWindow
	if steady {
		read = scheduler.steadyWindow
	}
	got, err := read(ctx, from, to)
	if err != nil {
		return nil, err
	}
	scheduler.mu.Lock()
	scheduler.paceReads[key] = got
	scheduler.mu.Unlock()
	return got, nil
}

// firstRead is callFirst, once a pass.
func (scheduler *Scheduler) firstRead(ctx context.Context, account string) (time.Time, bool, error) {
	scheduler.mu.Lock()
	held, ok := scheduler.paceFirsts[account]
	scheduler.mu.Unlock()
	if ok {
		return held.at, held.found, nil
	}
	at, found, err := scheduler.callFirst(ctx, account)
	if err != nil {
		return at, found, err
	}
	scheduler.mu.Lock()
	scheduler.paceFirsts[account] = paceFirst{at: at, found: found}
	scheduler.mu.Unlock()
	return at, found, nil
}

// paceFirst is an account's first ledger record as a pass read it.
type paceFirst struct {
	at    time.Time
	found bool
}

// The backstop holds every counted 24 hours under the cap, whatever the
// governor above predicts. At the start of each account's pass it reads,
// fresh from the call ledger, the calls the cap counts in the 24 hours to
// now (C, the current partial hour included), and prices the reads it
// never defers for the next hour (R): the health reads at their cadence,
// each change feed's polls at one page a poll, and so the polls that tell
// a feed is down. Before a pass runs anything it may defer (inventory,
// rotations, re-reads, the fallbacks, the plan's and the catch-up's reads)
// it adds what those reads cost (P) and this process's calls of the pass
// so far: when C + R + P reaches backstopShare of the cap, every
// deferrable read waits for a later pass, and the change feeds read their
// floor of pages and the health reads their widest stretch, a fast health
// spell at the normal health cadence, the cadence R prices them at. On a
// new account's first day, its first reads, which the cap does not count,
// are never deferred; every other read is, a read again after a restart
// or by a replica that joined included. It also looks ahead: on the first
// day to the end of the first day's window, every hour of which stays in
// it, with the floors priced up to then; after it, to each coming hour's
// end, with the hours that leave the window by then taken out and the
// floors priced up to it, so a window whose old hours are light, after an
// outage, cannot fill up with floors alone. It releases as old hours leave
// the window; nothing is held in memory past the pass, so replicas and a
// restarted process agree to within one pass's calls.

// backstopShare is the share of the cap at which deferrable reads wait.
const backstopShare = 0.99

// budgetHold is an account's backstop for the pass under way.
type budgetHold struct {
	// counted is C and reserve R; spent is this process's calls of the
	// pass so far; kept[k] is what of the window stays in the 24 hours
	// that end k+1 hour ends from now, and toHour the hours to the next
	// one. On the first day dayLeft is the hours to its end.
	counted, reserve, spent float64
	kept                    []float64
	toHour, dayLeft         float64
	limit                   float64
	// rate is what the floors cost an hour on average, and lump one run of
	// each: over h hours they cost at most lump + rate x h (floorsFor).
	rate, lump float64
	// dayOne is set while the account's first read is not counted: a
	// unit's first read costs the cap nothing. priced is set once every
	// floor has a measured price, the only time the floors are judged.
	dayOne, priced bool
	// held is set once a check deferred the pass's deferrable reads, or
	// the ledger could not be read; floorsOver when the floors alone run
	// over the cap in a day; paged when the change feeds read their floor
	// of pages this pass.
	held, floorsOver, paged bool
}

// pagesFloored reports whether the backstop holds the account's change
// feeds to their floor of pages this pass.
func (hold *budgetHold) pagesFloored() bool { return hold != nil && hold.paged }

// backstopOver reports whether a pass's deferrable reads that cost pass
// calls must wait: C + R + P at or over the line; on the first day, C, P
// and the floors up to its end; after it, at any coming hour's end, what
// stays of the window, P and the floors up to then.
func backstopOver(hold *budgetHold, pass float64) bool {
	line := backstopShare * hold.limit
	if hold.counted+hold.spent+hold.reserve+pass >= line {
		return true
	}
	if hold.priced && hold.counted+hold.spent+pass+hold.floorsFor(hold.dayLeft) >= line {
		return true
	}
	for k, kept := range hold.kept {
		if kept+hold.spent+pass+hold.floorsFor(hold.toHour+float64(k)) >= line {
			return true
		}
	}
	return false
}

// floorsFor is what the floors cost at most over the next hours: R an
// hour, or, for a read on a cadence of hours or days that R prices at a
// whole run in the hour, one run of each and their average rate after.
func (hold *budgetHold) floorsFor(hours float64) float64 {
	return min(hold.reserve*max(hours, 1), hold.lump+hold.rate*hours)
}

// floorPlan is the plan with the health reads at their widest stretch, as
// the backstop holds them (a fast health spell is calmed first).
func floorPlan(plan StretchPlan) StretchPlan {
	widest := stretchLevels[len(stretchLevels)-1]
	plan.Quiet = max(plan.Quiet, widest.Quiet)
	plan.Healthy = max(plan.Healthy, widest.Healthy)
	return plan
}

// backstopStart reads the account's counted calls and prices its floors
// for the pass, and reports whether the change feeds read their floor of
// pages: the last pass held, or the floors alone fill what is left.
func (scheduler *Scheduler) backstopStart(ctx context.Context, target Target, intervals Intervals, plan StretchPlan) bool {
	account := target.AccountID
	limit := 0.0
	if scheduler.callTarget != nil && scheduler.callWindow != nil {
		limit = float64(scheduler.callTarget())
	}
	if limit <= 0 {
		scheduler.mu.Lock()
		delete(scheduler.budgets, account)
		scheduler.mu.Unlock()
		return false
	}
	// The last pass's hold stays in place while the ledger is read, and
	// the new one replaces it in one step: a request in between reads the
	// one or the other, never an account without a hold.
	now := scheduler.now()
	hold := &budgetHold{limit: limit}
	hold.counted, hold.kept, hold.toHour, hold.dayLeft, hold.dayOne, hold.held = scheduler.backstopWindow(ctx, account, now)
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	previous := scheduler.budgets[account]
	floors := scheduler.floorCosts(target, intervals, plan, now)
	hold.reserve, hold.rate, hold.lump, hold.priced = floors.reserve, floors.rate, floors.lump, floors.priced
	hold.floorsOver = scheduler.latchFloorsOver(account, hold, now)
	scheduler.budgets[account] = hold
	hold.paged = hold.held || previous != nil && previous.held || backstopOver(hold, 0)
	return hold.paged
}

// backstopWindow reads C fresh: what this pass read before of windows
// that end now is read again. A ledger that cannot be read holds the pass.
func (scheduler *Scheduler) backstopWindow(ctx context.Context, account string, now time.Time) (counted float64, kept []float64, toHour, dayLeft float64, dayOne, failed bool) {
	scheduler.mu.Lock()
	for key := range scheduler.paceReads {
		if !key.to.Before(now) {
			delete(scheduler.paceReads, key)
		}
	}
	scheduler.mu.Unlock()
	dayOne, dayEnd := true, now.Add(24*time.Hour)
	if scheduler.callFirst != nil {
		first, ok, err := scheduler.firstRead(ctx, account)
		if err != nil {
			return 0, nil, 0, 0, false, true
		}
		dayOne = !ok || now.Before(first.Add(24*time.Hour))
		if ok {
			dayEnd = first.Add(24 * time.Hour)
		}
	}
	calls, err := scheduler.capWindow(ctx, account, now.Add(-24*time.Hour), now)
	if err != nil {
		return 0, nil, 0, 0, dayOne, true
	}
	counted = float64(calls[account])
	hour := now.Truncate(time.Hour)
	toHour = float64(hour.Add(time.Hour).Sub(now)) / float64(time.Hour)
	if dayOne {
		// Every hour of the first day stays in the window to its end: C
		// and the floors up to then are what that window counts.
		return counted, nil, toHour, float64(dayEnd.Sub(now)) / float64(time.Hour), dayOne, false
	}
	current, err := scheduler.capWindow(ctx, account, hour, now)
	if err != nil {
		return counted, nil, toHour, 0, dayOne, true
	}
	// whole[b] is the whole hour that started b+1 hours before this one.
	whole := make([]float64, 23)
	for b := range whole {
		calls, ok := scheduler.paceWholeHour(ctx, account, hour.Add(-time.Duration(b)*time.Hour))
		if !ok {
			return counted, nil, toHour, 0, dayOne, true
		}
		whole[b] = calls
	}
	// The 24 hours that end k+1 hour ends from now keep the current hour
	// and the 23-k whole hours before it.
	kept = make([]float64, 24)
	for k := range kept {
		kept[k] = float64(current[account])
		for b := 0; b < 23-k; b++ {
			kept[k] += whole[b]
		}
	}
	return counted, kept, toHour, 0, dayOne, false
}

// floorCost is what the floors cost: reserve (R) in the next hour, each
// read due in it at a whole run; rate an hour on average; lump one run of
// each.
type floorCost struct {
	reserve, rate, lump float64
	priced              bool
}

// floorCosts is what the reads the backstop never defers cost at the
// cadence it holds them to: the health reads at their widest stretch
// (floorPlan, quietFloor), a fast spell at the normal health cadence
// (calmed), and each change feed's poll at one page. reserve is R, their
// cost in the next hour; rate their average an hour; lump one run of each.
// A health read is priced as the fallbacks are (unitPrices); before any
// read of the account is measured, at one call, and priced is false. The
// caller holds scheduler.mu.
func (scheduler *Scheduler) floorCosts(target Target, intervals Intervals, plan StretchPlan, now time.Time) floorCost {
	var out floorCost
	price := scheduler.unitPrices(target.AccountID)
	plan = floorPlan(plan)
	// The change polls keep the cadence they have; the health reads that
	// of a held account (quietFloor).
	quiet, quietHealth := map[string]bool{}, map[string]bool{}
	for _, region := range cleanRegions(target.Regions) {
		quiet[region] = scheduler.quietRegion(target.AccountID, region, now)
		quietHealth[region] = quiet[region] || scheduler.quietFloor(target.AccountID, region, now)
	}
	out.priced = true
	for _, unit := range Plan(target.AccountID, target.Regions, KindHealth, KindChanges) {
		state := scheduler.units[unit.Key()]
		cost, still := 1.0, quiet[unit.Region]
		if unit.Service != snapshot.ChangeService {
			still = quietHealth[unit.Region]
			if cost = price(unit, state); math.IsInf(cost, 1) {
				cost, out.priced = 1, false
			}
		}
		cadence := &unitState{}
		if state != nil {
			cadence = calmed(state)
		}
		every := planCadenceWith(unit, cadence, intervals, plan, now, scheduler.fallbackOf(unit, intervals, now), still).Interval
		if every > 0 {
			out.reserve += math.Ceil(float64(time.Hour)/float64(every)) * cost
			out.rate += float64(time.Hour) / float64(every) * cost
			out.lump += cost
		}
	}
	return out
}

// calmed is a unit's state with no fast health spell running, for the
// cadence the backstop holds it to.
func calmed(state *unitState) *unitState {
	calm := *state
	calm.hotUntil, calm.hotSince = time.Time{}, time.Time{}
	return &calm
}

// backstopDefers is which of the account's due deferrable reads wait this
// pass: none, or all but a new account's first reads on its first day,
// which the cap does not count. Once one check of a pass defers, the rest
// of the pass does too. A read priced at nothing measured yet is priced at
// its run budget.
func (scheduler *Scheduler) backstopDefers(account string, due []model.Unit) []model.Unit {
	scheduler.mu.Lock()
	hold := scheduler.budgets[account]
	dayOne := hold != nil && hold.dayOne
	scheduler.mu.Unlock()
	if hold == nil {
		return nil
	}
	first := map[string]bool{}
	if dayOne {
		// Asked outside the lock: the collector may ask the store.
		for _, unit := range due {
			first[unit.Key()] = scheduler.firstReadOf(unit)
		}
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	if hold != scheduler.budgets[account] {
		return nil
	}
	price := scheduler.unitPrices(account)
	budgets := DefaultCallBudgets()
	pass := 0.0
	var deferrable []model.Unit
	for _, unit := range due {
		state := scheduler.units[unit.Key()]
		if first[unit.Key()] {
			continue
		}
		deferrable = append(deferrable, unit)
		cost := price(unit, state)
		if math.IsInf(cost, 1) {
			cost = float64(budgets[SourceOf(unit.Service)])
		}
		pass += cost
	}
	if !hold.held {
		hold.held = backstopOver(hold, pass)
	}
	if !hold.held {
		return nil
	}
	return deferrable
}

// firstReadOf reports whether a unit's next committed run is its first
// read.
func (scheduler *Scheduler) firstReadOf(unit model.Unit) bool {
	if scheduler.neverRead != nil {
		return scheduler.neverRead(unit)
	}
	return scheduler.collector != nil && !scheduler.collector.hasRead(unit)
}

// backstopHolds reports whether the backstop holds the account's pass,
// with a check of it deferred or nothing left under the line, and would
// defer every one of units: none is a first read on the first day.
func (scheduler *Scheduler) backstopHolds(account string, units []model.Unit) bool {
	scheduler.mu.Lock()
	hold := scheduler.budgets[account]
	held := hold != nil && (hold.held || backstopOver(hold, 0))
	dayOne := held && hold.dayOne
	scheduler.mu.Unlock()
	if !held {
		return false
	}
	for _, unit := range units {
		if dayOne && scheduler.firstReadOf(unit) {
			return false
		}
	}
	return true
}

// backstopSpend adds a pass's calls to what the backstop weighs the rest
// of the pass against.
func (scheduler *Scheduler) backstopSpend(account string, report Report) {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	hold := scheduler.budgets[account]
	if hold == nil {
		return
	}
	for _, unit := range report.Units {
		hold.spent += float64(unit.Calls)
	}
}

// backstopCause is what a capped change feed row adds while the backstop
// holds the account's reads: empty when it does not.
func (scheduler *Scheduler) backstopCause(account string) string {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	hold := scheduler.budgets[account]
	switch {
	case hold == nil:
		return ""
	case hold.floorsOver:
		return snapshot.BudgetFloorsCause
	case hold.held || backstopOver(hold, 0):
		return snapshot.BudgetReachedCause
	}
	return ""
}

// floorsClearFor is how long an account's floors must stay clearly under
// the daily call budget (floorsClearShare of it) before they are no longer
// said to run over it: floors that wake and quiet near the budget keep one
// state, and one log line.
const (
	floorsClearFor   = 6 * time.Hour
	floorsClearShare = 0.95
)

// floorsLatch is an account's floors-over state.
type floorsLatch struct {
	over       bool
	underSince time.Time
}

// latchFloorsOver reports whether the account's floors alone run over the
// daily call budget, judged on what they cost over a day (floorsFor), and
// writes the one error line when that starts. Once over, the account stays
// over until its floors have been clearly under the budget for
// floorsClearFor. The caller holds scheduler.mu.
func (scheduler *Scheduler) latchFloorsOver(account string, hold *budgetHold, now time.Time) bool {
	latch := scheduler.floorsLatched[account]
	if latch == nil {
		latch = &floorsLatch{}
		scheduler.floorsLatched[account] = latch
	}
	if !hold.priced {
		return latch.over
	}
	day := hold.floorsFor(24)
	switch {
	case day > hold.limit:
		latch.underSince = time.Time{}
		if !latch.over {
			latch.over = true
			if scheduler.errorf != nil {
				scheduler.errorf("aws collect: account=%s the health and change-feed reads alone cost about %.0f calls a day, over the daily call budget of %.0f; "+
					"raise the budget, or turn off Regions or slow the health interval for this account", account, day, hold.limit)
			}
		}
	case !latch.over:
	case day > floorsClearShare*hold.limit:
		latch.underSince = time.Time{}
	case latch.underSince.IsZero():
		latch.underSince = now
	case now.Sub(latch.underSince) >= floorsClearFor:
		latch.over, latch.underSince = false, time.Time{}
	}
	return latch.over
}
