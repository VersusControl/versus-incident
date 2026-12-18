package changes

import "time"

// The change feed's sweep cadence, shared by the collector that sweeps and
// the change list that judges whether a pair is caught up. Both sides must
// read the same numbers: a list that gives up on a pair before its normal
// sweep can land reports a healthy pair as not checked for a few seconds of
// every sweep.
//
// Only a sweep claims coverage, and it claims up to the sweep's poll time
// minus the overlap (the unsettled tail). The coverage end therefore ages
// between sweeps, and a poll sweeps once the coverage is SweepDue old.
//
// With the defaults (5 min polls, 15 min overlap):
//
//   - SweepDue is 15 + 3*5 - 2.5 = 27.5 min. The polls after a sweep see
//     the coverage 20 and 25 min old and read steady; the third sees it
//     about 30 min old and sweeps. Half an interval below the exact
//     multiple keeps a poll that comes a little early from skipping its
//     sweep.
//   - The latest a sweep can land on a pair polled every pollEvery: the
//     poll before it saw the coverage just under SweepDue old, so the next
//     poll sees it SweepDue + pollEvery old. That poll can itself come late
//     (scheduler drift, a slow read before the claim commits); a healthy
//     poll is at most one more pollEvery late, since a later one is the
//     next poll. CaughtUpWithin is SweepDue + 2*pollEvery: 37.5 min.
//
// A pair whose polls stopped, or whose sweeps keep failing without a label,
// still ages past CaughtUpWithin and is reported not checked once its
// coverage end is CaughtUpWithin old: 37.5 min with the defaults, at most
// 22.5 min after its last sweep.
const SweepEvery = 3

// SweepDue is the coverage age at which a poll sweeps, for polls every
// interval with the given overlap.
func SweepDue(overlap, interval time.Duration) time.Duration {
	return overlap + SweepEvery*interval - interval/2
}

// CaughtUpWithin is the oldest coverage end a pair polled every pollEvery
// reaches on its normal cadence. interval is the collector's base change
// interval, which sets SweepDue; pollEvery is the pair's own poll interval,
// never shorter than interval (a Region read more slowly polls less often).
func CaughtUpWithin(overlap, interval, pollEvery time.Duration) time.Duration {
	pollEvery = max(pollEvery, interval)
	return SweepDue(overlap, interval) + 2*pollEvery
}

// StaleAfter is how many of its own poll intervals a pair may go without an
// attempt before the collector counts as no longer polling it.
const StaleAfter = 3

// PolledWithin is the longest a pair polled every pollEvery goes between
// attempts while the collector still polls it: StaleAfter of its own poll
// intervals, never shorter than the base interval, plus the overlap for a
// poll that comes late. A Region read more slowly polls less often, so its
// bound widens with its interval: with the defaults (5 min polls, 15 min
// overlap) it is 30 min on the normal cadence and 105 min for a pair polled
// every 30 min. A pair whose polls stopped turns collector_down once its
// last attempt is older than this.
func PolledWithin(overlap, interval, pollEvery time.Duration) time.Duration {
	return StaleAfter*max(pollEvery, interval) + overlap
}
