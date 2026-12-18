package collect

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/cloudtrail"
	cloudtrailtypes "github.com/aws/aws-sdk-go-v2/service/cloudtrail/types"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/awsauth"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// maxChangePages bounds one window's read when readWindow is called
// directly. A poll sizes its own budget from the CloudTrail rate and the
// poll interval (pageBudget).
var maxChangePages = 20

// changePageSize is the largest page LookupEvents serves.
var changePageSize int32 = 50

// Page budget bounds. The automatic budget spends at most half of the
// CloudTrail rate over one poll interval, and never more than fits in one
// unit's run time.
const (
	minChangePageBudget = 20
	maxChangePageBudget = 480
)

// clockSkewTolerance is how far the local clock may run ahead of AWS
// before coverage is capped at AWS time. The Date header has one-second
// resolution.
const clockSkewTolerance = 2 * time.Second

// DefaultRoutineEvents are counted per minute, not stored one row each:
// agents and schedulers repeat them per instance or task, so they grow
// with fleet size rather than with real change. AWS Config writes one
// PutEvaluations per rule evaluation.
func DefaultRoutineEvents() []string {
	return []string{"ssm:UpdateInstanceInformation", "ecs:SubmitTaskStateChange", "ecs:SubmitContainerStateChange", "logs:CreateLogStream", "config:PutEvaluations"}
}

// globalSources are the services whose events CloudTrail records only in
// us-east-1. They are read once per account as the global stream and stored
// under the global region, whether or not us-east-1 is selected.
var globalSources = map[string]bool{
	"iam.amazonaws.com":            true,
	"sts.amazonaws.com":            true,
	"organizations.amazonaws.com":  true,
	"cloudfront.amazonaws.com":     true,
	"route53.amazonaws.com":        true,
	"route53domains.amazonaws.com": true,
	"waf.amazonaws.com":            true,
	"account.amazonaws.com":        true,
}

// IsGlobalSource reports whether an event source belongs to the global
// stream.
func IsGlobalSource(source string) bool { return globalSources[source] }

// keepEvent reports whether a pair's poll keeps an event: the global pair
// keeps only global sources, and the us-east-1 pair leaves them to it.
func keepEvent(region, source string) bool {
	if region == model.GlobalRegion {
		return globalSources[source]
	}
	return !globalSources[source]
}

func cloudTrailClient(c *call) (*cloudtrail.Client, error) {
	endpoint, client, stack, err := c.env.endpoint("cloudtrail", c.endpointRegion)
	if err != nil {
		return nil, err
	}
	return cloudtrail.NewFromConfig(c.env.config(c.endpointRegion), func(options *cloudtrail.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	}), nil
}

// pageBudget is how many LookupEvents pages one poll may spend.
func pageBudget(options Options) int {
	if options.ChangePageBudget > 0 {
		return options.ChangePageBudget
	}
	interval := options.ChangesInterval
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	pages := min(max(int(float64(limit.CloudTrailMaxRPS)*interval.Seconds()/2), minChangePageBudget), maxChangePageBudget)
	// The per-cycle call budget of the change source bounds the automatic
	// size; an explicit page budget is the user's choice and wins.
	if cycle := callBudget(options, snapshot.ChangeService); cycle > 0 {
		pages = min(pages, cycle)
	}
	return pages
}

// routineKey renders an event as service:Action, the form the routine list
// and the change list use.
func routineKey(source, name string) string {
	return strings.TrimSuffix(source, ".amazonaws.com") + ":" + name
}

// pollChanges reads CloudTrail write events for one pair from the end of
// the checkpoint's coverage, plus the most recent gap, and records exactly
// the intervals it read to the end. A failed window is never marked covered
// and the stretch it could not read keeps its own reason. Only one replica
// polls a pair at a time; another replica skips it and writes nothing.
//
// The global stream reads CloudTrail in us-east-1 and shares the us-east-1
// pair's lock. When us-east-1 is read, one poll of the us-east-1 pair reads
// its pages once for both pairs: each keeps the events of its own sources
// and its own windows, and records its own coverage; the global stream's
// unit itself then reads nothing. In one process polls of the shared lock take
// turns. Only a lock another replica holds skips the poll, and that skip
// is reported Busy: the unit stays due.
func (collector *Collector) pollChanges(ctx context.Context, c *call, options Options) UnitReport {
	report := UnitReport{Unit: c.unit, Outcome: OutcomeKept}
	if readWithGlobalHome(c.unit, c.regions) {
		// The us-east-1 pair's poll reads the global stream too, from the
		// same pages, and records its outcome.
		report.Outcome = OutcomeSkipped
		return report
	}
	release, err := collector.pairTurn(ctx, c.unit.Account, c.unit.Region)
	if err != nil {
		// The sync stopped while waiting.
		return report
	}
	defer release()
	unlock, acquired, err := collector.store.LockChangePair(ctx, c.unit.Account, c.unit.Region)
	if err != nil {
		report.ErrorCode = CodeStorage
		return report
	}
	if !acquired {
		report.Outcome, report.Busy = OutcomeSkipped, true
		return report
	}
	defer unlock()
	// The schedule is per replica; the pair's last poll and its reading are
	// shared. Under the lock, a pair any replica polled within half an
	// interval is left alone, so N replicas still poll each pair about once
	// per interval; a Region read more slowly waits for its own interval,
	// after a restart too.
	pair, err := collector.store.ChangePair(ctx, c.unit.Account, c.unit.Region)
	if err != nil {
		report.ErrorCode = CodeStorage
		return report
	}
	base := changesInterval(options)
	every := readingEvery(pair.Reading, base)
	reduced := every > base
	if reduced {
		report.ReadEvery = every
	}
	report.PairEvery = pair.PollEvery
	if !pair.PolledAt.IsZero() {
		// The interval the change list judges the pair on now.
		judged := max(pair.PollEvery, base)
		switch since := c.now.Sub(pair.PolledAt); {
		case c.changeSwitch && (judged >= c.changeEvery || since < judged-base/2):
			// Due only to store a longer interval: the record already
			// holds it, as another replica's poll left it, or the pair
			// was polled on its stored interval since. Nothing is read
			// and the poll waits from the last one.
			report.Outcome, report.Waiting, report.PolledAt = OutcomeSkipped, true, pair.PolledAt
			return report
		case reduced && since < every-base/2:
			report.Outcome, report.Waiting, report.PolledAt = OutcomeSkipped, true, pair.PolledAt
			return report
		case options.ChangesInterval > 0 && since < options.ChangesInterval/2:
			report.Outcome = OutcomeSkipped
			return report
		}
	}
	if c.env.credentials == nil {
		report.ErrorCode = awsauth.ErrNoServerIdentity.Error()
		collector.failChanges(ctx, c, report.ErrorCode, options)
		return report
	}
	// The pairs this poll records: its own, and, for us-east-1, the
	// account's global stream, whose events come from the same CloudTrail
	// pages.
	pairs := []string{c.unit.Region}
	if c.unit.Region == catalog.GlobalHomeRegion {
		pairs = append(pairs, model.GlobalRegion)
	}
	checkpoints := make([]changes.Checkpoint, len(pairs))
	for index, region := range pairs {
		checkpoint, err := collector.store.Checkpoint(c.unit.Account, region)
		if err != nil {
			report.ErrorCode = CodeStorage
			collector.fail(ctx, c, report.ErrorCode, nil)
			return report
		}
		checkpoints[index] = checkpoint
	}
	trail := *c
	trail.env.lane = collector.trailLimiter()
	api, err := cloudTrailClient(&trail)
	if err != nil {
		report.ErrorCode = c.env.resolve(errorCode(err))
		collector.failChanges(ctx, c, report.ErrorCode, options)
		return report
	}

	unitCtx, cancel := context.WithTimeout(ctx, unitTimeout)
	defer cancel()
	// Never look further back than the store keeps changes: older reads
	// would be pruned at once and claimed coverage would be a lie.
	lookback := options.ChangeLookback
	if retention := collector.store.ChangeRetention(); retention > 0 && retention < lookback {
		lookback = retention
	}
	// Each pair's windows, and the windows read: their union, so a page
	// two pairs need is read once.
	polls := make([]*pairPoll, len(pairs))
	var wanted, bands []changes.Interval
	settling := false
	for index, region := range pairs {
		// The pair's own poll interval, stored for the change list: a quiet
		// Region's cadence or a reduced reading polls less often than the
		// base interval, and its sweeps land that much later.
		one := &pairPoll{region: region, poll: snapshot.ChangePoll{FailureKeep: options.FailureKeep, PollEvery: max(every, c.changeEvery)},
			events: newPollEvents(c.unit.Account, region, options.RoutineEvents)}
		newest, _ := collector.newestEvents.Load(c.unit.Account + "/" + region)
		newestAt, _ := newest.(time.Time)
		ended, _ := collector.readEnds.Load(c.unit.Account + "/" + region)
		endedAt, _ := ended.(time.Time)
		span := planChangeSpan(checkpoints[index], c.now, lookback, newestAt, endedAt, options)
		if reduced {
			span = reducedSpan(checkpoints[index], c.now, lookback, every, options)
		}
		var band changes.Interval
		// A slow poll weighs the claim by when it was made: after a jump to
		// a much wider interval the claim is long past, yet unsettled.
		claimedAt := time.Time{}
		if reduced {
			claimedAt = pair.PolledAt
		}
		found, unsettled := unsettledBand(checkpoints[index], lookback, c.now, claimedAt, options)
		one.unsettled = found
		if reduced && unsettled {
			// A slow poll after a claim on the normal cadence (the first
			// one, or the first after a restart or a gap): that claim's end
			// was made before late deliveries were in. It is given up and
			// read again first, up to where this poll's stretch settles;
			// what follows it is read after.
			settling = true
			until := checkpoints[index].CoveredUntil()
			one.poll.Uncovered = append(one.poll.Uncovered, changes.Interval{From: found.From, To: until})
			settled := c.now.Add(-max(changeLateness, options.ChangeOverlap))
			band = changes.Interval{From: found.From, To: minTime(until, settled)}
			span.windows = nil
			if until.Before(settled) {
				span.windows = []changes.Interval{{From: until, To: settled}}
			}
		}
		one.steady = !span.sweep
		for _, window := range span.windows {
			// Windows start on a whole minute, so every minute a read
			// claims is read in full and its counts are exact.
			window.From = window.From.Truncate(time.Minute)
			one.windows = append(one.windows, window)
			wanted = append(wanted, window)
		}
		if band.From.Before(band.To) {
			one.windows = append(one.windows, band)
			bands = append(bands, band)
		}
		polls[index] = one
	}
	normalBudget := pageBudget(options)
	budget := normalBudget
	if reduced && (c.changeBusy || c.changePaced) {
		// A busy Region reads within its part of the busy Regions' pages; a
		// Region the plan squeezed reads its slower polls to their end,
		// unless the pacing governor holds every slowed feed to that part.
		// A feed on the normal cadence is never held to it: its unread
		// stretches would take its Region off the quiet cadence and put its
		// exposure reads on the fallback, which cost more than they save.
		budget = readingBudget(normalBudget, every, c.changePageShare)
	}
	if c.changeHeld {
		// The backstop holds the account at the daily call budget: every
		// poll, on the normal cadence too, reads one page, the price the
		// backstop's reserve sets on it. What that page leaves unread is
		// labelled with the budget as its cause.
		budget = 1
	}
	// A cut under a page budget the daily call budget lowered (the pacing
	// governor's floor, the backstop's page, a slowed Region's share) is
	// labelled the budget's while read, and too busy at the end of the
	// poll if its Region is flooded; a cut at the normal budget is the
	// Region's own writes.
	lowered := budget < normalBudget
	capped := false
	var skew clockSkew
	// A steady poll reads the stretch since the last one plus the
	// overlaps; pages beyond what that stretch's events fill are catch-up.
	sincePoll := time.Duration(0)
	if !pair.PolledAt.IsZero() {
		sincePoll = c.now.Sub(pair.PolledAt)
	}
	steadyFrom := c.now.Add(-steadySpan(options, sincePoll))
	pagesRead, steady := 0, 0
	reads := unionNewestFirst(wanted)
	if settling {
		// The band claimed before it settled is read before anything newer.
		// Every window is gone through, a read the budget leaves no page
		// for included, so each stretch this poll does not finish is
		// labelled, never left as if read.
		reads = append(unionNewestFirst(bands), reads...)
		if budget < len(reads) {
			// Too few pages for one per read (the backstop's single page): the
			// band and the stretch after it touch, so they are read as one.
			// A page with no next page then reads both to the end, and
			// only a read the page limit stopped is left unread.
			reads = unionNewestFirst(append(slices.Clone(bands), wanted...))
		}
	}
	for _, window := range reads {
		result := readWindowPages(unitCtx, api, window, budget, collector.now)
		budget -= result.pages
		pagesRead += result.pages
		steady += result.steadyPages(steadyFrom)
		skew.merge(result.skew)
		capped = capped || result.capped
		for _, one := range polls {
			one.take(result, c.env.resolve, lowered)
		}
		if result.err != nil || budget <= 0 && !settling {
			break
		}
	}
	if !settling {
		// A read that was to cover the end of a claim made before late
		// deliveries were in, and was cut short, gives up the part of it
		// it did not read: the next read covers that part only once it is
		// settled, and until then it is labelled, never left claimed.
		for _, one := range polls {
			band := one.unsettled
			for _, item := range one.reads {
				from, to := maxTime(item.window.From, band.From), minTime(item.from, band.To)
				if from.Before(to) {
					one.poll.Uncovered = append(one.poll.Uncovered, changes.Interval{From: from, To: to})
				}
			}
		}
	}
	if ctx.Err() != nil {
		// Shutdown: nothing from a cut-short poll is recorded.
		return report
	}
	report.CatchUp = max(pagesRead-steady, 0)
	if reduced {
		// A Region read more slowly reads only what settled since its last
		// poll: nothing it reads is history a steady poll would not.
		report.CatchUp, steady = 0, pagesRead
	}
	report.Backlog = report.CatchUp > 0
	c.catchUp = report.CatchUp
	// CloudTrail delivers events minutes late, so the newest stretch of a
	// window is read but not claimed: it stays a gap until a later poll
	// re-reads it through the overlap. A local clock ahead of AWS never
	// claims coverage past AWS time.
	now := c.now
	ahead := skew.ahead()
	if skew.bounded {
		collector.clockAheads.Store(c.unit.Account, ahead)
	}
	if ahead > clockSkewTolerance {
		// The bound, not the estimate: coverage never passes AWS time.
		now = c.now.Add(-ahead)
	}
	settled := now.Add(-options.ChangeOverlap)
	// Coverage claims keep one rule at every reading speed: a minute is
	// claimed read only when the read that claims it came at least
	// changeLateness after the minute ended, so CloudTrail's late
	// deliveries are in, or when a later read that is still due (the
	// normal cadence's next sweep, which reads changeLateness back from
	// the claim's end) covers it before it settles. A Region that starts
	// being read more slowly runs no such sweep: its first slow poll gives
	// the unsettled end of the claim up and reads it again first, and any
	// poll whose read of that end is cut short gives up what it did not
	// read (unsettledBand).
	for _, one := range polls {
		if skew.known {
			one.poll.ClockSkew = skew.value.Round(time.Second)
		}
		for _, item := range one.reads {
			end := item.window.To
			if end.After(settled) {
				end = settled
			}
			// A steady poll's forward read starts after what is covered:
			// it claims nothing, and the next sweep covers the stretch.
			// Its back-fill of a gap claims as usual.
			steadyForward := one.steady && item.window == one.windows[0]
			if item.from.Before(end) && !steadyForward {
				one.poll.Covered = append(one.poll.Covered, changes.Interval{From: item.from, To: end})
			}
			if item.from.Before(item.window.To) {
				one.poll.Read = append(one.poll.Read, changes.Interval{From: item.from, To: item.window.To})
			}
		}
		checkpoint := checkpoints[0]
		for index, region := range pairs {
			if region == one.region {
				checkpoint = checkpoints[index]
			}
		}
		one.poll.Found, one.poll.Counts = one.events.found, one.events.countList()
		one.poll.NotChanges = one.events.notChangeCount(checkpoint, one.poll.Covered)
		one.poll.ErrorCode = one.code
	}
	// The pair's reading after this poll: only a poll that read without
	// error moves it. A poll fills its budget when its own stretch (not
	// history) used every page and more were left.
	var cause, advice string
	after := every
	current := pair.Reading
	// The poll's own stretch, not its catch-up of history (a back-fill of an
	// older gap), is what it costs and what it cut short.
	ownCut := capped && (reduced || steady >= pagesRead)
	report.PolledEvery, report.Cut, report.Paced = every, ownCut, c.changePaced
	for _, item := range polls[0].reads {
		if item.from.Before(item.window.To) {
			report.Events += len(item.events)
			report.ReadMinutes += item.window.To.Sub(item.from).Minutes()
		}
	}
	if ownCut {
		report.CutRate = cutRate(polls[0].reads, c.now)
	}
	flooded := c.flood.with(pollReading(ownCut, report.CutRate, report.Events, report.ReadMinutes, base, normalBudget)).flooded()
	// The poll's own stretch was cut by its Region's own writes: at the
	// normal page budget, or under a lowered one in a flooded Region. A
	// lowered budget's cut elsewhere is the daily call budget's.
	writesCut := ownCut && (!lowered || flooded)
	if lowered && flooded {
		// The Region's flood state, with this poll's own reading, says its
		// own writes flood it: what the lowered budget left unread is too
		// busy, not the budget's.
		for _, one := range polls {
			for index := range one.poll.Gaps {
				if one.poll.Gaps[index].Reason == snapshot.GapDailyCallBudget {
					one.poll.Gaps[index].Reason = snapshot.GapTooBusy
				}
			}
		}
	}
	if polls[0].code == "" {
		// A poll that read its stretch to the end is light, whatever its
		// pages: a Region on its floor of one page a poll still quiets down.
		light := !capped
		// This poll counts in its Region's cost over the cycle, with the
		// runs before it at the same interval.
		cost := c.changeCost.with(pagesRead-report.CatchUp, report.Events, report.ReadMinutes, ownCut, every)
		reading := nextReading(current, base, light, cost, readingPlan{share: c.changeShare, pageShare: c.changePageShare, over: c.changesOver,
			squeeze: c.changeSqueeze == c.unit.Region || c.changeSqueezeAll, headroom: c.changeHeadroom, recovering: c.changeBusy, release: c.changeRelease, paced: c.changePaced, governed: c.changeGoverned})
		polls[0].poll.Reading = &reading
		after = readingEvery(reading, base)
		for _, one := range polls {
			one.poll.PollEvery = max(after, c.changeEvery)
		}
		if capped && (reduced || after > base || c.changeHeld) {
			cause, advice = readingCause(c.unit.Region, c.unit.Account, polls[0].events)
			key := c.unit.Account + "/" + c.unit.Region
			if cause != "" {
				collector.causes.Store(key, [2]string{cause, advice})
			} else if known, ok := collector.causes.Load(key); ok && c.changePaced {
				cause, advice = known.([2]string)[0], known.([2]string)[1]
			}
			if c.changePaced || c.changeHeld {
				// Under the pacing governor's page floor a poll reads too
				// little to name who writes most: the row keeps the cause
				// last named, and says the daily call budget limits it.
				cause = withBudget(cause, c.unit.Region, c.changeBudget)
			}
			cause = withFallback(cause, c.changeFallback)
		}
	}
	if !collector.store.ChangePairLockHeld(ctx, c.unit.Account, c.unit.Region) {
		// The lock was lost while reading: nothing is written, and the
		// pair is read again on the next pass.
		report.Outcome, report.Busy = OutcomeSkipped, true
		return report
	}
	for _, one := range polls {
		if err := c.writer.RecordChangePoll(one.region, one.poll); err != nil {
			if errors.Is(err, snapshot.ErrPurged) {
				return report
			}
			report.ErrorCode = CodeStorage
			collector.fail(ctx, c, report.ErrorCode, nil)
			return report
		}
		if one.region == c.unit.Region && one.poll.PollEvery > 0 {
			report.PairEvery = one.poll.PollEvery
		}
		key := c.unit.Account + "/" + one.region
		if !one.newest.IsZero() {
			if held, ok := collector.newestEvents.Load(key); !ok || one.newest.After(held.(time.Time)) {
				collector.newestEvents.Store(key, one.newest)
			}
		}
		if one.code == "" && len(one.windows) > 0 {
			// The forward window was read from its newest end down: the
			// next steady poll starts near where this one ended, in AWS
			// time, however quiet the pair is.
			collector.readEnds.Store(key, one.windows[0].To.Add(-max(ahead, 0)))
		}
	}
	// The global stream read along with us-east-1 takes its outcome; its
	// own unit reads nothing.
	for _, one := range polls[1:] {
		unit := model.Unit{Account: c.unit.Account, Region: one.region, Service: snapshot.ChangeService}
		var err error
		if one.code != "" {
			err = c.writer.RecordFailure(unit, one.code)
		} else {
			err = c.writer.RecordSuccess(unit, nil)
		}
		if err != nil && !errors.Is(err, snapshot.ErrPurged) {
			report.ErrorCode = CodeStorage
			return report
		}
	}
	if code := polls[0].code; code != "" {
		report.ErrorCode = code
		collector.fail(ctx, c, code, nil)
		return report
	}
	// A Region read more slowly whose poll could not read all that settled
	// says so on Coverage until a poll reads its stretch in full.
	var gaps []model.Gap
	if capped && (reduced || after > base || c.changeHeld) {
		gaps = []model.Gap{{Account: c.unit.Account, Region: c.unit.Region, Service: snapshot.ChangeService, Reason: model.GapCapped,
			Operation: "LookupEvents", Cause: cause}}
	}
	if err := c.writer.RecordSuccess(c.unit, gaps); err != nil {
		report.ErrorCode = CodeStorage
		return report
	}
	collector.logReading(c, every, after, base, normalBudget, c.changeShare, cause, advice, writesCut, ownCut && !writesCut)
	report.ReadEvery = 0
	if after > base {
		report.ReadEvery = after
	}
	report.Outcome = OutcomeCommitted
	for _, one := range polls {
		report.Resources += len(one.poll.Found)
	}
	collector.cleared(c.unit)
	return report
}

// cutRate is the write events a minute the pages of a cut-short poll held
// in its settled reads (windows that end changeLateness or more before the
// poll, when CloudTrail's late deliveries are in): their events over the
// time from the oldest of them to the end of the stretch those reads
// covered. A flood fills that time evenly, late deliveries included; a
// burst that ended before the end of the stretch is spread over the quiet
// after it, so it reads as the rate the Region writes at, not how dense
// the burst was. Zero (no rate) with no settled read, or no event in one.
func cutRate(reads []windowRead, now time.Time) float64 {
	count := 0
	var oldest, end time.Time
	settled := now.Add(-changeLateness)
	for _, read := range reads {
		if read.window.To.After(settled) {
			continue
		}
		if read.window.To.After(end) {
			end = read.window.To
		}
		for _, event := range read.events {
			count++
			if oldest.IsZero() || event.Time.Before(oldest) {
				oldest = event.Time
			}
		}
	}
	if count == 0 || !end.After(oldest) {
		return 0
	}
	return float64(count) / end.Sub(oldest).Minutes()
}

// pairPoll is one pair's part of a change poll: its own windows, and what
// the reads gave it.
type pairPoll struct {
	region  string
	windows []changes.Interval
	poll    snapshot.ChangePoll
	events  *pollEvents
	reads   []windowRead
	code    string
	// unsettled is the end of the pair's coverage claimed before late
	// deliveries were in, zero when there is none.
	unsettled changes.Interval
	// steady is set on a poll between sweeps: its forward window starts
	// shortly before the newest event read so far and claims no coverage.
	// newest is the newest event of the pair's sources this poll read.
	steady bool
	newest time.Time
}

// take gives the pair its part of one read: the events in its windows and
// of its sources, the coverage of each of its windows the read holds, and
// the gaps it left. A malformed event of the read counts once, on the pair
// that keeps its source, however many of the pair's windows the read
// holds. resolve names an error's cause.
func (one *pairPoll) take(result windowRead, resolve func(string) string, lowered bool) {
	counted := false
	for _, own := range one.windows {
		part, ok := result.within(own)
		if !ok {
			continue
		}
		if one.poll.HistoryFrom.IsZero() || own.From.Before(one.poll.HistoryFrom) {
			one.poll.HistoryFrom = own.From
		}
		if !counted {
			for _, source := range part.malformed {
				if keepEvent(one.region, source) {
					one.poll.Dropped++
				}
			}
			counted = true
		}
		for _, event := range part.events {
			one.events.add(event, part.from)
			if keepEvent(one.region, event.Source) && event.Time.After(one.newest) {
				one.newest = event.Time
			}
		}
		one.reads = append(one.reads, part)
		switch {
		case part.err != nil:
			one.code = resolve(errorCode(part.err))
			one.poll.Gaps = append(one.poll.Gaps, snapshot.ChangeGapLabel{From: own.From, To: part.from, Reason: snapshot.ChangeGapReasonForCode(one.code),
				Detail: deniedPermission(one.code)})
		case part.capped:
			reason := snapshot.GapTooBusy
			if lowered {
				reason = snapshot.GapDailyCallBudget
			}
			one.poll.Gaps = append(one.poll.Gaps, snapshot.ChangeGapLabel{From: own.From, To: part.from, Reason: reason, Detail: eventRate(part)})
		}
	}
}

// readWithGlobalHome reports whether a change unit is read by another's
// poll: the account's global stream, when us-east-1 (whose CloudTrail holds
// it) is read, is read by the us-east-1 pair's poll from the same pages.
func readWithGlobalHome(unit model.Unit, regions []string) bool {
	if unit.Region != model.GlobalRegion {
		return false
	}
	for _, region := range regions {
		if region == catalog.GlobalHomeRegion {
			return true
		}
	}
	return false
}

// unionNewestFirst merges windows that touch into one read each, newest
// first, the order a poll reads them in.
func unionNewestFirst(windows []changes.Interval) []changes.Interval {
	sorted := append([]changes.Interval(nil), windows...)
	sort.Slice(sorted, func(left, right int) bool { return sorted[left].From.Before(sorted[right].From) })
	var merged []changes.Interval
	for _, window := range sorted {
		if count := len(merged); count > 0 && !window.From.After(merged[count-1].To) {
			if window.To.After(merged[count-1].To) {
				merged[count-1].To = window.To
			}
			continue
		}
		merged = append(merged, window)
	}
	slices.Reverse(merged)
	return merged
}

// within is the part of a read that lies in one pair's window, as that
// pair's own read of it would have been: its events in the window, and the
// time from which it is read in full (from), never before the window. ok is
// false when the read does not cover the window.
func (result windowRead) within(window changes.Interval) (windowRead, bool) {
	if window.From.Before(result.window.From) || window.To.After(result.window.To) {
		return windowRead{}, false
	}
	part := windowRead{window: window, err: result.err, capped: result.capped, pages: result.pages, skew: result.skew,
		malformed: result.malformed, from: result.from}
	if part.from.Before(window.From) {
		part.from = window.From
	}
	if part.from.After(window.To) {
		part.from = window.To
	}
	if !part.from.After(window.From) {
		// Read in full: neither cut short nor failed for this window.
		part.err, part.capped = nil, false
	}
	for _, event := range result.events {
		if !event.Time.Before(window.From) && event.Time.Before(window.To) {
			part.events = append(part.events, event)
		}
	}
	return part, true
}

// The change feed's span. CloudTrail delivers most events within minutes,
// a few up to changeLateness late. A steady poll reads from changeSteadyLead
// before the newest event read so far, which costs about the pages of the
// new events. Every changeSweepEvery-th poll sweeps back changeLateness
// before what the last sweep left unsettled, so an event up to
// changeLateness late is still read; event IDs dedupe what two polls read.
const (
	changeSteadyLead = 5 * time.Minute
	changeLateness   = 35 * time.Minute
	changeSweepEvery = changes.SweepEvery
)

// changeSpan is one pair's poll plan: its windows, and whether it is a
// sweep.
type changeSpan struct {
	windows []changes.Interval
	sweep   bool
}

// planChangeSpan plans one pair's poll from its checkpoint, the newest
// event its last poll read and where that poll's read ended (zero when this
// process has not polled the pair). Only a sweep claims coverage, so the
// time since the end of coverage says when the next sweep is due: about
// every changeSweepEvery polls. A pair with no coverage yet sweeps; a quiet
// pair, with no event read, polls steady from where its last read ended.
// A back-fill of the latest gap rides along on every poll.
func planChangeSpan(checkpoint changes.Checkpoint, now time.Time, lookback time.Duration, newest, readEnd time.Time, options Options) changeSpan {
	interval := changesInterval(options)
	windows := checkpoint.Windows(now, lookback, options.ChangeOverlap)
	covered := checkpoint.CoveredUntil()
	floor := now.Add(-lookback)
	sweep := covered.IsZero() || now.Sub(covered) >= changes.SweepDue(options.ChangeOverlap, interval)
	if readEnd.After(newest) {
		newest = readEnd
	}
	forward := &windows[0]
	switch {
	case sweep && !covered.IsZero():
		// Back changeLateness from where the last sweep stopped reading
		// in full: the settle the coverage claim left plus the rest.
		from := covered.Add(-max(changeLateness-options.ChangeOverlap, 0))
		if from.Before(floor) {
			from = floor
		}
		if from.Before(forward.From) {
			forward.From = from
		}
	case !sweep:
		if from := newest.Add(-changeSteadyLead); from.After(forward.From) && from.Before(now) {
			forward.From = from
		}
	}
	return changeSpan{windows: windows, sweep: sweep}
}

// changesInterval is the change poll's interval.
func changesInterval(options Options) time.Duration {
	if options.ChangesInterval > 0 {
		return options.ChangesInterval
	}
	return 5 * time.Minute
}

// steadySpan is the stretch a poll of a pair that keeps up reads: a sweep
// reads changeLateness back from the end of the stretch the previous sweep
// settled, a sweep interval ago. The interval is the pair's own, as long
// as the time since its last poll and at most QuietChangesInterval, so a
// quiet Region's polls are steady too. Pages older than that are catch-up:
// the day before the account was connected, or an outage's backlog.
func steadySpan(options Options, sincePoll time.Duration) time.Duration {
	interval := changesInterval(options)
	if sincePoll > interval {
		interval = min(sincePoll, max(interval, QuietChangesInterval))
	}
	return changeLateness + changeSweepEvery*interval
}

// steadyPages is how many of a read's pages a steady poll reads too: the
// pages, newest first, down to the first that reaches before steadyFrom.
// A window wholly before steadyFrom (a back-fill) has none.
func (result windowRead) steadyPages(steadyFrom time.Time) int {
	if !result.window.To.After(steadyFrom) {
		return 0
	}
	for index, oldest := range result.pageOldest {
		if !oldest.IsZero() && oldest.Before(steadyFrom) {
			return index + 1
		}
	}
	return result.pages
}

// failChanges records a poll that could not start: the sync state, and the
// reason over the stretch it would have read, so that stretch does not take
// a later error's reason.
func (collector *Collector) failChanges(ctx context.Context, c *call, code string, options Options) {
	if ctx.Err() != nil {
		return
	}
	if collector.firstInStreak(c.unit, code) {
		collector.logf("aws collect: account=%s region=%s service=%s failed code=%s", c.unit.Account, c.unit.Region, c.unit.Service, code)
	}
	// The us-east-1 poll reads the global stream too: it failed as well.
	regions := []string{c.unit.Region}
	if c.unit.Region == catalog.GlobalHomeRegion {
		regions = append(regions, model.GlobalRegion)
	}
	for _, region := range regions {
		checkpoint, readErr := collector.store.Checkpoint(c.unit.Account, region)
		poll := snapshot.ChangePoll{ErrorCode: code, PollEvery: c.changeEvery}
		if readErr == nil {
			lookback := options.ChangeLookback
			if retention := collector.store.ChangeRetention(); retention > 0 && retention < lookback {
				lookback = retention
			}
			for _, window := range checkpoint.Windows(c.now, lookback, options.ChangeOverlap) {
				poll.Gaps = append(poll.Gaps, snapshot.ChangeGapLabel{From: window.From.Truncate(time.Minute), To: window.To,
					Reason: snapshot.ChangeGapReasonForCode(code), Detail: deniedPermission(code)})
			}
		}
		unit := model.Unit{Account: c.unit.Account, Region: region, Service: c.unit.Service}
		if writeErr := c.writer.RecordChangePoll(region, poll); writeErr != nil && !errors.Is(writeErr, snapshot.ErrPurged) {
			collector.logf("aws collect: account=%s region=%s service=%s state not saved", unit.Account, unit.Region, unit.Service)
			return
		}
		if err := c.writer.RecordFailure(unit, code); err != nil && !errors.Is(err, snapshot.ErrPurged) {
			collector.logf("aws collect: account=%s region=%s service=%s state not saved", unit.Account, unit.Region, unit.Service)
		}
	}
}

// deniedPermission names the permission a denied poll lacked.
func deniedPermission(code string) string {
	if code == CodeDenied {
		return "cloudtrail:LookupEvents"
	}
	return ""
}

// eventRate describes a window the page budget could not finish, as the
// event rate over the stretch that was read.
func eventRate(result windowRead) string {
	span := result.window.To.Sub(result.from)
	if span <= 0 || len(result.events) == 0 {
		return ""
	}
	perHour := int64(float64(len(result.events)) / span.Hours())
	return "events_per_hour=" + strconv.FormatInt(perHour, 10)
}

// pollEvents collects one poll's events across its windows. Each EventId
// is taken once: the forward window and a back-fill, or a repeated page,
// can return the same event, and counts must never double it.
type pollEvents struct {
	account, region string
	routine         map[string]bool
	// counted and stored hold the EventIds taken into the counts and into
	// the rows. An event is marked only when it is taken, so one that a
	// cut-short window could not count is still counted when a later
	// window of the same poll reads its minute in full.
	counted map[string]bool
	stored  map[string]bool
	counts  map[string]*storage.AWSChangeCount
	found   []model.Change
	// notChanges holds the time of each event, by EventId, that CloudTrail
	// flagged as a write but changes nothing (sign-ins, tokens, reads).
	notChanges map[string]time.Time
}

func newPollEvents(account, region string, routineEvents []string) *pollEvents {
	routine := make(map[string]bool, len(routineEvents))
	for _, name := range routineEvents {
		routine[name] = true
	}
	return &pollEvents{account: account, region: region, routine: routine, counted: map[string]bool{}, stored: map[string]bool{},
		counts: map[string]*storage.AWSChangeCount{}, notChanges: map[string]time.Time{}}
}

// add takes one event. Routine events and failed attempts are counted, but
// only in minutes the window read in full (from on); the rest of a cut-short
// window is counted when it is read again. Routine events are not stored.
func (events *pollEvents) add(event changes.Event, from time.Time) {
	if !keepEvent(events.region, event.Source) || events.counted[event.ID] && events.stored[event.ID] {
		return
	}
	if changes.IsNotChange(event.Source, event.Name) {
		events.notChanges[event.ID] = event.Time
		return
	}
	change, ok := changes.Normalize(events.account, events.region, event)
	if !ok {
		return
	}
	routine := events.routine[routineKey(change.EventSource, change.EventName)]
	if (routine || change.ErrorCode != "") && !events.counted[event.ID] && !event.Time.Before(from) {
		addCount(events.counts, change, routine)
		events.counted[event.ID] = true
	}
	if routine || events.stored[event.ID] {
		return
	}
	events.stored[event.ID] = true
	events.found = append(events.found, change)
}

// notChangeCount counts the non-change events in the stretch this poll
// newly claims: inside its covered intervals and outside what an earlier
// poll already covered. An overlap re-read or an unsettled tail is counted
// once, by the poll that settles it.
func (events *pollEvents) notChangeCount(checkpoint changes.Checkpoint, covered []changes.Interval) int64 {
	var count int64
	for _, at := range events.notChanges {
		if within(at, covered) && !within(at, checkpoint.Covered) {
			count++
		}
	}
	return count
}

func within(at time.Time, intervals []changes.Interval) bool {
	for _, interval := range intervals {
		if !at.Before(interval.From) && at.Before(interval.To) {
			return true
		}
	}
	return false
}

func (events *pollEvents) countList() []storage.AWSChangeCount {
	out := make([]storage.AWSChangeCount, 0, len(events.counts))
	for _, count := range events.counts {
		out = append(out, *count)
	}
	return out
}

func addCount(counts map[string]*storage.AWSChangeCount, change model.Change, routine bool) {
	kind := storage.AWSChangeCountFailure
	if routine {
		kind = storage.AWSChangeCountRoutine
	}
	minute := change.Time.UTC().Truncate(time.Minute)
	// A masked ARN stands for every email-named user: each one's failed
	// attempts are counted under its keyed hash. With no hash loaded they
	// share the masked ARN's count, which the rules read as uncounted.
	actorKey := ""
	if strings.Contains(change.Actor.PrincipalARN, changes.MaskedEmail) {
		actorKey = change.Actor.Key
	}
	key := kind + "\x00" + change.EventName + "\x00" + change.Actor.PrincipalARN + "\x00" + actorKey + "\x00" + change.Actor.SessionClass + "\x00" + change.ErrorCode + "\x00" +
		minute.Format(time.RFC3339)
	if existing := counts[key]; existing != nil {
		existing.Events++
		return
	}
	counts[key] = &storage.AWSChangeCount{
		Kind: kind, EventName: change.EventName, Actor: change.Actor.PrincipalARN, ActorKey: actorKey, SessionClass: change.Actor.SessionClass, ErrorCode: change.ErrorCode,
		Minute: minute, Service: change.Service, EventSource: change.EventSource, ActorClass: string(change.Actor.Class), Events: 1,
	}
}

// windowRead is one window's read.
type windowRead struct {
	window changes.Interval
	events []changes.Event
	// from is the earliest time the read can vouch for: window.From when
	// every page was read, otherwise the minute after the oldest event
	// seen, or window.To when nothing could be read.
	from   time.Time
	err    error
	pages  int
	capped bool
	// malformed holds the event source of each event skipped for a missing
	// ID or time.
	malformed []string
	// skew is the read's clock skew estimate.
	skew clockSkew
	// pageOldest is the oldest event time of each page read, in reading
	// order (newest first); zero for a page with no event.
	pageOldest []time.Time
}

// readWindow pages LookupEvents for write events in window, newest first,
// with the package page cap.
func readWindow(ctx context.Context, api *cloudtrail.Client, window changes.Interval) ([]changes.Event, time.Time, error) {
	result := readWindowPages(ctx, api, window, maxChangePages, time.Now)
	return result.events, result.from, result.err
}

func readWindowPages(ctx context.Context, api *cloudtrail.Client, window changes.Interval, pages int, clock func() time.Time) windowRead {
	from, to := window.From, window.To
	input := &cloudtrail.LookupEventsInput{
		StartTime:        &from,
		EndTime:          &to,
		MaxResults:       aws.Int32(changePageSize),
		LookupAttributes: []cloudtrailtypes.LookupAttribute{{AttributeKey: cloudtrailtypes.LookupAttributeKeyReadOnly, AttributeValue: aws.String("false")}},
	}
	result := windowRead{window: window, from: window.To}
	oldest := window.To
	// partial is the coverage of a read that stopped early. The minute of
	// the oldest event seen is left to the next read, so a claimed minute
	// is always read in full.
	partial := func() time.Time {
		if !oldest.Before(window.To) {
			return window.To
		}
		readFrom := oldest.Truncate(time.Minute).Add(time.Minute)
		if readFrom.Before(window.From) {
			return window.From
		}
		if readFrom.After(window.To) {
			return window.To
		}
		return readFrom
	}
	if pages <= 0 {
		result.capped = true
		return result
	}
	for page := 0; page < pages; page++ {
		sent := clock()
		output, err := api.LookupEvents(ctx, input)
		received := clock()
		result.pages++
		if err != nil {
			result.err, result.from = err, partial()
			return result
		}
		result.skew.sample(sent, received, responseTime(output.ResultMetadata))
		var pageOldest time.Time
		for _, item := range output.Events {
			if at := derefTime(item.EventTime); !at.IsZero() && (pageOldest.IsZero() || at.Before(pageOldest)) {
				pageOldest = at
			}
			event := changes.Event{
				ID:     deref(item.EventId),
				Name:   deref(item.EventName),
				Source: deref(item.EventSource),
				Time:   derefTime(item.EventTime),
				Raw:    deref(item.CloudTrailEvent),
			}
			event.ReadOnly = deref(item.ReadOnly)
			for _, resource := range item.Resources {
				if name := deref(resource.ResourceName); name != "" {
					event.Resources = append(event.Resources, name)
				}
			}
			if event.ID == "" || event.Time.IsZero() {
				// A malformed event is counted and skipped; it never
				// stops the rest of the page from being stored.
				result.malformed = append(result.malformed, event.Source)
				continue
			}
			result.events = append(result.events, event)
			if event.Time.Before(oldest) {
				oldest = event.Time
			}
		}
		result.pageOldest = append(result.pageOldest, pageOldest)
		if deref(output.NextToken) == "" {
			result.from = window.From
			return result
		}
		input.NextToken = output.NextToken
	}
	// The page budget stopped the read: the newest stretch down to the
	// oldest event seen is covered; the rest stays a too_busy gap.
	result.capped, result.from = true, partial()
	return result
}

// maxSkewRoundTrip is the longest request whose Date still estimates the
// clock: a longer one (a slow page, or retries after throttling inside
// the call) leaves too much doubt about when AWS stamped it.
const maxSkewRoundTrip = 5 * time.Second

// clockSkew estimates the local-minus-AWS clock offset from successful
// answers. Each answer's Date, whole seconds, was stamped somewhere inside
// the local round trip:
//   - value is the shown estimate: the Date against the middle of the
//     round trip, smallest absolute value first, from round trips of at
//     most maxSkewRoundTrip; only when there are none, from the slower
//     ones, so a busy account still gets a measure;
//   - upper is the most the local clock can be ahead (the arrival time
//     minus the Date, tightest over all answers). Coverage is capped with
//     it, so no estimate can claim coverage past AWS time.
type clockSkew struct {
	value   time.Duration
	known   bool
	precise bool
	upper   time.Duration
	bounded bool
}

func (skew *clockSkew) sample(sent, received, date time.Time) {
	if date.IsZero() || received.Before(sent) {
		return
	}
	if upper := received.Sub(date); !skew.bounded || upper < skew.upper {
		skew.upper, skew.bounded = upper, true
	}
	middle := sent.Add(received.Sub(sent) / 2)
	// Date truncates AWS time to the second: its middle is half a second on.
	value := middle.Sub(date.Add(500 * time.Millisecond))
	skew.add(value, received.Sub(sent) <= maxSkewRoundTrip)
}

func (skew *clockSkew) add(value time.Duration, precise bool) {
	switch {
	case precise && !skew.precise, !skew.known:
	case precise != skew.precise:
		return
	case absDuration(value) >= absDuration(skew.value):
		return
	}
	skew.value, skew.known, skew.precise = value, true, precise
}

func (skew *clockSkew) merge(other clockSkew) {
	if other.known {
		skew.add(other.value, other.precise)
	}
	if other.bounded && (!skew.bounded || other.upper < skew.upper) {
		skew.upper, skew.bounded = other.upper, true
	}
}

// ahead is how far the local clock may be ahead of AWS at most, for
// capping coverage; zero when nothing bounds it.
func (skew clockSkew) ahead() time.Duration {
	if !skew.bounded || skew.upper < 0 {
		return 0
	}
	return skew.upper
}

func absDuration(value time.Duration) time.Duration {
	if value < 0 {
		return -value
	}
	return value
}

// responseTime reads the Date header of the raw AWS response.
func responseTime(metadata middleware.Metadata) time.Time {
	raw, ok := awsmiddleware.GetRawResponse(metadata).(*smithyhttp.Response)
	if !ok || raw == nil || raw.Response == nil {
		return time.Time{}
	}
	at, err := http.ParseTime(raw.Header.Get("Date"))
	if err != nil {
		return time.Time{}
	}
	return at.UTC()
}

// trailLimiter is the CloudTrail lane of the shared limiter: LookupEvents
// never runs above the rate AWS allows, and a CloudTrail throttle pauses
// only CloudTrail.
func (collector *Collector) trailLimiter() *limit.Manager {
	if collector.limiter == nil {
		return nil
	}
	return collector.limiter.Lane(limit.CloudTrailLane, limit.CloudTrailMaxRPS)
}

// pairTurn waits until no other poll in this process reads the same
// account's CloudTrail lock (the global stream and the us-east-1 pair
// share one) and returns its release. It waits on the other poll's end,
// never on a timer; ctx ending stops the wait.
func (collector *Collector) pairTurn(ctx context.Context, account, region string) (func(), error) {
	if region == model.GlobalRegion {
		region = catalog.GlobalHomeRegion
	}
	value, _ := collector.pairTurns.LoadOrStore(account+"/"+region, make(chan struct{}, 1))
	turn := value.(chan struct{})
	select {
	case turn <- struct{}{}:
	default:
		if collector.pairWaiting != nil {
			collector.pairWaiting()
		}
		select {
		case turn <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return func() { <-turn }, nil
}

// globalChangeUnit is the account's global stream: read from us-east-1 and
// stored under the global region.
func globalChangeUnit(accountID string) plannedUnit {
	return plannedUnit{
		spec:           spec{service: snapshot.ChangeService, kind: KindChanges},
		unit:           model.Unit{Account: accountID, Region: model.GlobalRegion, Service: snapshot.ChangeService},
		limiterRegion:  catalog.GlobalHomeRegion,
		endpointRegion: catalog.GlobalHomeRegion,
	}
}
