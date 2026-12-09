package collect

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// Reduced reading of a busy Region's change feed.
//
// LookupEvents cannot leave an event name out, so a Region with more write
// events than a poll's page budget reads (a log agent retrying a denied
// call thousands of times an hour) fills every poll. Read every five
// minutes, that one Region would cost more than the account's daily call
// target. Instead, its polls are planned inside the target:
//
//   - A Region whose polls keep filling their page budget gets a fixed share
//     of the daily target, BusyRegionShare of it split evenly between the
//     account's Regions read this way, so quiet Regions and the inventory
//     keep the rest whatever the busy Regions write.
//   - Its poll interval widens one step at a time (readingSteps) while its
//     polls at that interval would cost more than its share, or while no
//     plan of the account fits the target. Each poll then reads the
//     stretch that settled since the last one, once, never more pages
//     than the share gives a poll.
//   - What a poll cannot read is given up: the stretch keeps its too_busy
//     label, the change unit reports the cap on Coverage, and counts over
//     it are lower bounds. Nothing goes back for it later.
//   - Once the Region's polls use at most half their budget for a few polls
//     in a row, the interval narrows back one step at a time.
//
// The state lives with the pair's poll state in the shared store, written
// in the same transaction as the poll, so every replica and a restarted
// process read the Region at the same interval.

// BusyRegionShare is the share of the daily call target the change polls
// of the Regions read more slowly may spend together.
const BusyRegionShare = 0.3

// quietLeavePolls polls in a row that use at most half their page budget
// narrow the interval one step, when the narrower step fits; maxReadingRun
// bounds the stored count.
const (
	quietLeavePolls = 3
	maxReadingRun   = 1000
)

// readingSteps are the poll intervals a busy Region steps through, the
// normal one first.
func readingSteps(base time.Duration) []time.Duration {
	steps := []time.Duration{base}
	for _, every := range []time.Duration{10 * time.Minute, 15 * time.Minute, 30 * time.Minute} {
		if every > steps[len(steps)-1] {
			steps = append(steps, every)
		}
	}
	return steps
}

// readingEvery is the poll interval in force: the pair's widened one,
// never shorter than the normal one.
func readingEvery(reading storage.AWSChangeReading, base time.Duration) time.Duration {
	return max(reading.Every, base)
}

// pollsADay is how many polls a day runs at every.
func pollsADay(every time.Duration) float64 { return float64(24*time.Hour) / float64(every) }

// readingBudget is the page budget of one poll of a Region read more
// slowly: the normal budget, never more than its daily share spread over
// its polls. A share of zero (no daily target) leaves the budget as it is.
func readingBudget(budget int, every time.Duration, share int) int {
	if share <= 0 {
		return budget
	}
	return max(1, min(budget, int(float64(share)/pollsADay(every))))
}

// readingPlan is what the account's plan says of one Region's change
// reading in this pass: share is its daily share in pages before the
// exposure fallback is paid for (zero without a daily target, which never
// reads a Region more slowly) and pageShare what it may read after that;
// over says no plan of the account fits the daily target; squeeze says
// this Region is the one to read more slowly while the account is over the
// target with its inventory at the widest stretch; headroom is how many
// calls a day the projected day leaves under the target's release mark,
// and over the target the most a narrower step may add.
type readingPlan struct {
	share, pageShare int
	over, squeeze    bool
	headroom         float64
	// recovering says the Region is busy (sharesBusyPages): read more
	// slowly after its polls were cut short, so it may be quieting down.
	recovering bool
	// release says the plan lets this Region, read more slowly though its
	// polls read to their end, narrow one step (changeSqueeze).
	release bool
	// paced says the pacing governor runs the account over its pace: a
	// Region it squeezes goes to the widest step at once. governed says it
	// holds any step: a Region that widens then goes to the widest step
	// too, and none narrows, so no reading changes twice while the
	// governor holds.
	paced, governed bool
}

// nextReading is the pair's reading after one poll that read without
// error. light says the poll read its stretch to the end. cost is what the
// Region's polls cost at the interval in force over their latest sweep
// cycle.
//
// The interval widens one step when the Region's polls were cut short in
// that cycle and their pages a day at this interval are more than its
// share, or than one page a poll of what it may read, or no plan fits the
// target: the cost over a cycle decides, so polls that take turns filling
// and sparing their budget widen too. It also widens, cut short or not,
// when the plan squeezes it. It narrows one step after quietLeavePolls
// light polls in a row: a busy Region (recovering) when the narrower
// step's day at its measured write rate would fit its share with room to
// spare, or the projected day has room for what the step adds (over the
// target, both and a small step); any other Region only when the plan
// releases it, one Region at a time, so Regions the squeeze widened do not
// all narrow together and put the account back over.
func nextReading(reading storage.AWSChangeReading, base time.Duration, light bool, cost changeCost, plan readingPlan) storage.AWSChangeReading {
	every := readingEvery(reading, base)
	run := 0
	if light {
		run = max(min(reading.Run, 0)-1, -maxReadingRun)
	}
	steps := readingSteps(base)
	at := 0
	for index, step := range steps {
		if step <= every {
			at = index
		}
	}
	stored := func(index, run int) storage.AWSChangeReading {
		if index == 0 {
			return storage.AWSChangeReading{Run: run}
		}
		return storage.AWSChangeReading{Every: steps[index], Run: run}
	}
	narrowerFits := func() bool {
		if cost.Minutes <= 0 {
			return false
		}
		narrower := readingDayPages(cost.perMinute(), steps[at-1], base)
		adds := narrower - readingDayPages(cost.perMinute(), steps[at], base)
		switch {
		case !plan.recovering:
			return plan.release
		case plan.over:
			// Over the target: a Region recovering from a flood, by a step
			// that adds little.
			return adds <= plan.headroom && narrower <= PlanRelease*float64(plan.share)
		}
		return narrower <= PlanRelease*float64(plan.share) || adds <= plan.headroom
	}
	starved := plan.pageShare > 0 && float64(plan.pageShare) < pollsADay(steps[at])
	widen := cost.Capped && (plan.over || starved || cost.PagesADay > float64(plan.share)) || plan.squeeze
	switch {
	case plan.share > 0 && at+1 < len(steps) && plan.paced && plan.squeeze:
		// The pacing governor squeezes to the widest step in one change,
		// so no Region's reading changes more than once while it is held.
		return stored(len(steps)-1, 0)
	case plan.share > 0 && at+1 < len(steps) && cost.Polls >= changeCostWindow && widen:
		if plan.governed {
			return stored(len(steps)-1, 0)
		}
		return stored(at+1, 0)
	case run <= -quietLeavePolls && at > 0 && !plan.governed && narrowerFits():
		return stored(at-1, 0)
	}
	return stored(at, run)
}

// readingDayPages is the pages a day of a Region's change polls takes at a
// write rate (events a minute) when read every every: on the normal
// cadence with its overlaps and sweeps, more slowly each stretch once.
func readingDayPages(perMinute float64, every, base time.Duration) float64 {
	if every <= base {
		return normalDayPages(perMinute, base)
	}
	return stretchPages(perMinute, every) * pollsADay(every)
}

// stretchPages is the pages one read of a stretch takes at a write rate
// (events a minute): at least one.
func stretchPages(perMinute float64, stretch time.Duration) float64 {
	return max(1, math.Ceil(perMinute*stretch.Minutes()/float64(changePageSize)))
}

// normalDayPages is the pages a day of polls on the normal cadence takes at
// a write rate: in each sweep cycle, the polls between sweeps read about
// an interval and the steady lead, and the sweep reads back the lateness
// allowance and the cycle.
func normalDayPages(perMinute float64, base time.Duration) float64 {
	cycles := pollsADay(base) / changeSweepEvery
	steady := stretchPages(perMinute, base+changeSteadyLead) * (changeSweepEvery - 1)
	sweep := stretchPages(perMinute, changeLateness+changeSweepEvery*base)
	return cycles * (steady + sweep)
}

// withFallback adds to a busy Region's cause how often the reads of its
// exposure and identity rules run while its feed is incomplete.
// withBudget is the cause of a feed the pacing governor or the backstop
// holds to its floor of pages: what is known of its writes, and that the
// deployment's daily call budget limits its reads, or held, what the
// backstop says (backstopCause).
func withBudget(cause, region, held string) string {
	if cause == "" {
		cause = "Writes in " + region + " fill its polls"
	}
	if held != "" {
		return cause + "; " + held
	}
	return cause + "; " + snapshot.BudgetLimitsCause
}

func withFallback(cause string, every time.Duration) string {
	if cause == "" || every <= 0 {
		return cause
	}
	return cause + "; its exposure and identity reads run every " + minutesText(every) + " meanwhile"
}

// reducedSpan is the poll of a Region read more slowly: the stretch that
// settled since its coverage ends, read once, newest first. It claims what
// it reads in full; what the page budget leaves keeps its too_busy label
// and is not read again. A stretch is settled once CloudTrail's late
// deliveries are in: changeLateness back, as the normal sweep allows, so
// an event delivered up to that late is read with its stretch rather than
// after the stretch was claimed. A pair with no coverage starts one
// interval back.
func reducedSpan(checkpoint changes.Checkpoint, now time.Time, lookback, every time.Duration, options Options) changeSpan {
	settled := now.Add(-max(changeLateness, options.ChangeOverlap))
	from := checkpoint.CoveredUntil()
	if from.IsZero() {
		from = settled.Add(-every)
	}
	if floor := now.Add(-lookback); from.Before(floor) {
		from = floor
	}
	if !from.Before(settled) {
		from = settled.Add(-time.Minute)
	}
	return changeSpan{windows: []changes.Interval{{From: from, To: settled}}, sweep: true}
}

// unsettledBand is the end of a pair's coverage that was claimed before
// CloudTrail's late deliveries were in, and is still to be read again: a
// normal poll claims up to the overlap back and leaves the rest of the
// lateness allowance to its next sweep. A claim is that recent while the
// coverage ends less than changeLateness (and half a normal interval, for
// a poll's jitter) before now, or when the poll that made it (claimedAt,
// the pair's last poll) came less than changeLateness after the coverage
// end: then it was made before the late deliveries were in, however long
// ago, as when a reading jumps to a much wider interval. A slow poll's
// claim ends changeLateness and a whole interval back, so it is settled.
// Zero when there is none.
func unsettledBand(checkpoint changes.Checkpoint, lookback time.Duration, now, claimedAt time.Time, options Options) (changes.Interval, bool) {
	until := checkpoint.CoveredUntil()
	recent := now.Sub(until) < changeLateness+changesInterval(options)/2
	early := !claimedAt.IsZero() && claimedAt.Sub(until) < changeLateness
	if until.IsZero() || !recent && !early {
		return changes.Interval{}, false
	}
	from := until.Add(-max(changeLateness-options.ChangeOverlap, 0)).Truncate(time.Minute)
	if floor := now.Add(-lookback); from.Before(floor) {
		from = floor
	}
	if !from.Before(until) {
		return changes.Interval{}, false
	}
	return changes.Interval{From: from, To: until}, true
}

// readingCause says in plain words what fills a busy Region's polls, when
// one caller making one call is most of what the poll read: "Most changes
// in ap-southeast-5 are denied CreateLogStream calls from one role
// (node-group)", with the caller's account when it is not the one read.
// advice is the neutral check for the log line: "check why role
// node-group is denied CreateLogStream, or stop it retrying". Both are
// empty when no single call is most of them. Only names of the shape AWS
// gives an API and an IAM role or user are repeated; any other is said as
// "one API" or left out.
func readingCause(region, account string, events *pollEvents) (cause, advice string) {
	type call struct{ name, actor, code string }
	totals := map[call]int64{}
	var total int64
	for _, count := range events.counts {
		totals[call{count.EventName, count.Actor, count.ErrorCode}] += count.Events
		total += count.Events
	}
	for _, change := range events.found {
		totals[call{change.EventName, change.Actor.PrincipalARN, change.ErrorCode}]++
		total++
	}
	var top call
	var most int64
	for key, events := range totals {
		if events > most || events == most && key.name+key.actor < top.name+top.actor {
			top, most = key, events
		}
	}
	if total == 0 || 2*most <= total {
		return "", ""
	}
	api, calls := top.name, top.name+" calls"
	if !apiName.MatchString(top.name) {
		api, calls = "one API", "calls to one API"
	}
	kind, name := callerOf(top.actor)
	who := "that caller"
	caller := "one " + kind
	if name != "" {
		caller += " (" + name + ")"
		who = kind + " " + name
	}
	if other := callerAccount(top.actor); other != "" && other != account {
		caller += " of account " + other
		who += " of account " + other
	}
	switch {
	case storage.AWSDeniedErrorCode(top.code):
		return fmt.Sprintf("Most changes in %s are denied %s from %s", region, calls, caller), fmt.Sprintf("check why %s is denied %s, or stop it retrying", who, api)
	case top.code != "":
		return fmt.Sprintf("Most changes in %s are failed %s from %s", region, calls, caller), fmt.Sprintf("check why %s fails to call %s, or stop it retrying", who, api)
	}
	return fmt.Sprintf("Most changes in %s are %s from %s", region, calls, caller), fmt.Sprintf("check why %s calls %s so often", who, api)
}

// apiName and iamName are the shapes of an AWS API name and an IAM role or
// user name; a name of any other shape is not repeated.
var (
	apiName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,127}$`)
	iamName = regexp.MustCompile(`^[A-Za-z0-9+=,.@_-]{1,64}$`)
)

// callerOf names the kind of a principal and, for a role or a user that is
// not an email address and has an IAM name, its name.
func callerOf(arn string) (kind, name string) {
	switch {
	case arn == "":
		return "caller", ""
	case strings.Contains(arn, changes.MaskedEmail):
		return "user", ""
	case strings.Contains(arn, ":assumed-role/"):
		rest := arn[strings.Index(arn, ":assumed-role/")+len(":assumed-role/"):]
		role, _, _ := strings.Cut(rest, "/")
		kind, name = "role", role
	case strings.Contains(arn, ":role/"):
		kind, name = "role", arn[strings.LastIndex(arn, "/")+1:]
	case strings.Contains(arn, ":user/"):
		kind, name = "user", arn[strings.LastIndex(arn, "/")+1:]
	default:
		return "caller", ""
	}
	if !iamName.MatchString(name) {
		name = ""
	}
	return kind, name
}

// callerAccount is the account a principal ARN names, empty when it names
// none.
func callerAccount(arn string) string {
	if account := principalAccount(arn); account != arn {
		return account
	}
	return ""
}

// logReading writes the one line of a Region that starts or stops being
// read more slowly; a step between two widened intervals writes none. full
// is set when its Region's own writes cut short the poll that slowed it,
// in its own stretch (not a back-fill of older history); budgetCut when a
// page budget the daily call budget lowered cut that stretch instead.
func (collector *Collector) logReading(c *call, before, after, base time.Duration, budget, share int, cause, advice string, full, budgetCut bool) {
	switch {
	case before <= base && after > base && budgetCut:
		// Neither line is true of it: its writes do not fill its polls,
		// yet its stretches are not read to the end. Its Coverage row
		// names the daily call budget as what limits its reads.
	case before <= base && after > base && !full:
		// A Region slowed with polls that read to the end: the daily
		// target's plan slowed it, not its writes, and nothing goes unread.
		collector.logf("aws collect: account=%s region=%s change feed now reads more slowly, every %s instead of every %s, to keep the account within its daily call target; "+
			"its polls still read each stretch to the end, so nothing is marked incomplete", c.unit.Account, c.unit.Region, minutesText(after), minutesText(base))
	case before <= base && after > base:
		why := "check which caller writes most there on the Changes page"
		if cause != "" {
			why = strings.ToLower(cause[:1]) + cause[1:] + ": " + advice
		}
		collector.logf("aws collect: account=%s region=%s change feed now reads more slowly, every %s instead of every %s: its CloudTrail write events fill its %d-page polls, "+
			"more than its share of the daily call target (%d calls a day) can read, so the stretches it cannot read are marked incomplete; %s",
			c.unit.Account, c.unit.Region, minutesText(after), minutesText(base), budget, share, why)
	case before > base && after <= base:
		collector.logf("aws collect: account=%s region=%s change feed reads every %s again: its write events fit the poll's page budget", c.unit.Account, c.unit.Region,
			minutesText(base))
	}
}

// minutesText is an interval in whole minutes, "15 min".
func minutesText(every time.Duration) string {
	return fmt.Sprintf("%d min", int(every.Round(time.Minute)/time.Minute))
}
