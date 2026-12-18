package snapshot

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// ChangeGap is one stretch of a change window that was not read. Reason says
// why when the last poll failed; otherwise the stretch is simply not checked.
type ChangeGap struct {
	Account string          `json:"account"`
	Region  string          `json:"region"`
	From    time.Time       `json:"from"`
	To      time.Time       `json:"to"`
	Reason  model.GapReason `json:"reason"`
}

// ChangesResult is the Changes answer. Complete is true only when every
// account and region in scope has a checkpoint covering the whole window, so
// "no changes" may be claimed only when Complete is true.
type ChangesResult struct {
	AsOf     time.Time      `json:"as_of,omitzero"`
	Since    time.Time      `json:"since"`
	Until    time.Time      `json:"until"`
	Changes  []model.Change `json:"changes"`
	Gaps     []ChangeGap    `json:"gaps"`
	Complete bool           `json:"complete"`
	// Truncated is set when the read cap stopped the read; the answer is
	// then incomplete.
	Truncated bool `json:"truncated,omitempty"`
	// Unavailable names why nothing could be answered, for example an
	// as-of time before the window starts.
	Unavailable string `json:"unavailable,omitempty"`
	// Recorded is when each change was first stored, by ID, on the clock
	// of the process that polled it; a change stored before that was kept
	// is absent.
	Recorded map[string]time.Time `json:"-"`
}

// UnavailableBeforeWindow means the as-of time is before the window: the
// data stops before the window starts, so the window is unknown, not empty.
const UnavailableBeforeWindow = "as_of_before_window"

// Checkpoint returns the write organization's change coverage for one
// account and region, with the poller's last attempt, success and error.
func (store *Store) Checkpoint(account, region string) (changes.Checkpoint, error) {
	if !store.ready() {
		return changes.Checkpoint{}, ErrNoStorage
	}
	checkpoint := changes.Checkpoint{Account: account, Region: region}
	ctx := context.Background()
	coverage, err := store.inventory.AWSChangeCoverage(ctx, store.writeScope(), account, region)
	if err != nil {
		return changes.Checkpoint{}, err
	}
	for _, pair := range coverage {
		for _, interval := range pair.Intervals {
			checkpoint.Covered = append(checkpoint.Covered, changes.Interval{From: interval.From, To: interval.To})
		}
	}
	units, err := store.inventory.AWSUnits(ctx, store.writeScope(), storage.AWSUnitQuery{Account: account, Region: region, Service: ChangeService})
	if err != nil {
		return changes.Checkpoint{}, err
	}
	if len(units) == 1 {
		checkpoint.LastAttemptAt, checkpoint.LastSuccessAt, checkpoint.ErrorCode = units[0].Sync.AttemptedAt, units[0].Sync.LastGoodAt, units[0].Sync.ErrorCode
	}
	return checkpoint, nil
}

// AppendChanges records one poll: the changes it found, the intervals it read
// to the end and the error code of a failed or partial poll. The changes and
// the coverage they prove commit in one transaction, so coverage is never
// claimed for changes that were not stored.
func (store *Store) AppendChanges(account, region string, found []model.Change, covered []changes.Interval, errorCode string) error {
	return store.appendChanges(account, region, found, covered, errorCode, nil)
}

func (store *Store) appendChanges(account, region string, found []model.Change, covered []changes.Interval, errorCode string, guard *uint64) error {
	return store.recordChangePoll(account, region, ChangePoll{Found: found, Covered: covered, ErrorCode: errorCode}, guard)
}

// Changes lists changes in [since, until) for the query's account, region,
// service and ARN. AsOf, when set, caps until; an AsOf before since is
// unavailable, never complete. Coverage and rows come from one snapshot, so
// a retention sweep between them can never leave coverage over rows that
// are gone. Every account and region the store expects coverage for reports
// its uncovered stretches as gaps.
func (store *Store) Changes(ctx context.Context, query Query, since, until time.Time) (ChangesResult, error) {
	return store.readChanges(ctx, query, since, until, true)
}

// ChangeList lists the same changes as Changes, with when each was
// recorded, but works out no coverage: Gaps stays empty and Complete
// means nothing (it is true only for an empty window). It is for callers
// that only look at the changes themselves, so they skip the unit and
// Region reads the coverage needs.
func (store *Store) ChangeList(ctx context.Context, query Query, since, until time.Time) (ChangesResult, error) {
	return store.readChanges(ctx, query, since, until, false)
}

func (store *Store) readChanges(ctx context.Context, query Query, since, until time.Time, coverage bool) (ChangesResult, error) {
	if !store.ready() {
		return ChangesResult{}, ErrNoStorage
	}
	feeds, ok := store.inventory.(storage.AWSChangeFeedStore)
	if !ok {
		return ChangesResult{}, ErrNoStorage
	}
	result := ChangesResult{AsOf: query.AsOf, Since: since, Until: until, Changes: []model.Change{}, Gaps: []ChangeGap{}}
	if !query.AsOf.IsZero() && query.AsOf.Before(since) {
		result.Until, result.Unavailable = query.AsOf, UnavailableBeforeWindow
		return result, nil
	}
	if !query.AsOf.IsZero() && query.AsOf.Before(until) {
		until = query.AsOf
		result.Until = until
	}
	if !until.After(since) {
		result.Complete = true
		return result, nil
	}
	feedQuery := storage.AWSChangeFeedQuery{Account: query.Account, Region: query.Region, Service: query.Service,
		ResourceARN: query.ARN, ResourceKey: changes.ResourceKey(query.ARN), Since: since, Until: until, IncludeDetail: true}
	filter := store.inherited(ctx)
	feedQuery.Inherited = filter.limit()
	stored, err := feeds.AWSChangeFeed(ctx, store.scope, feedQuery)
	if err != nil {
		return ChangesResult{}, err
	}

	if !coverage {
		appendRows(&result, stored, query, feedQuery.ResourceKey, since, until)
		return result, nil
	}

	type pair struct {
		account  string
		region   string
		covered  []changes.Interval
		sync     storage.AWSSyncState
		coverage bool
	}
	pairs := make(map[string]*pair)
	for _, entry := range stored.Coverage {
		item := &pair{account: entry.Account, region: entry.Region, coverage: true}
		for _, interval := range entry.Intervals {
			item.covered = append(item.covered, changes.Interval{From: interval.From, To: interval.To})
		}
		pairs[pairKey(entry.Account, entry.Region)] = item
	}
	// One read of the units answers both the change poller's state and
	// which Regions are off, judged on every unit (inventory and change
	// reads alike) as the change list does.
	units, err := store.units(filter, query.Account, query.Region, "", time.Time{})
	if err != nil {
		return ChangesResult{}, err
	}
	expected, err := store.expectedRegions(ctx)
	if err != nil {
		return ChangesResult{}, err
	}
	// A Region the account has not turned on has no changes to read: its
	// stretches are no gap, so it never makes the read incomplete. The
	// change list decides the same way (regionsOff), with the same
	// Settings scope.
	off := RegionsOff(expected, units)
	for key, entry := range pairs {
		if off[entry.account][entry.region] {
			delete(pairs, key)
		}
	}
	for _, unit := range units {
		if unit.Unit.Service != ChangeService {
			continue
		}
		key := pairKey(unit.Unit.Account, unit.Unit.Region)
		if off[unit.Unit.Account][unit.Unit.Region] {
			continue
		}
		if pairs[key] == nil {
			pairs[key] = &pair{account: unit.Unit.Account, region: unit.Unit.Region}
		}
		pairs[key].sync = unit.Sync
	}

	keys := make([]string, 0, len(pairs))
	for key := range pairs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		entry := pairs[key]
		reason := model.GapNotChecked
		if entry.sync.ErrorCode != "" {
			reason = model.GapReasonForCode(entry.sync.ErrorCode)
		}
		if !entry.coverage {
			result.Gaps = append(result.Gaps, ChangeGap{Account: entry.account, Region: entry.region, From: since, To: until, Reason: reason})
			continue
		}
		for _, gap := range (changes.Checkpoint{Covered: entry.covered}).Gaps(since, until) {
			result.Gaps = append(result.Gaps, ChangeGap{Account: entry.account, Region: entry.region, From: gap.From, To: gap.To, Reason: reason})
		}
	}
	appendRows(&result, stored, query, feedQuery.ResourceKey, since, until)
	result.Complete = len(result.Gaps) == 0 && len(pairs) > 0 && !stored.Truncated
	return result, nil
}

// appendRows adds the stored rows in [since, until) that match the query
// to result, oldest first, with when each was recorded.
func appendRows(result *ChangesResult, stored storage.AWSChangeFeed, query Query, resourceKey string, since, until time.Time) {
	for _, row := range stored.Rows {
		if query.ARN != "" && resourceKey == "" {
			// Not an ARN: a short name never matches (canonical ARNs only).
			break
		}
		change, ok := changeOf(row)
		if !ok || change.Time.Before(since) || !change.Time.Before(until) {
			continue
		}
		if query.ARN != "" && !changeTouches(change, query.ARN) {
			continue
		}
		if !row.RecordedAt.IsZero() {
			if result.Recorded == nil {
				result.Recorded = map[string]time.Time{}
			}
			result.Recorded[change.ID] = row.RecordedAt
		}
		result.Changes = append(result.Changes, change)
	}
	sortChanges(result.Changes)
	result.Truncated = stored.Truncated
}

func sortChanges(list []model.Change) {
	sort.Slice(list, func(left, right int) bool {
		if !list[left].Time.Equal(list[right].Time) {
			return list[left].Time.Before(list[right].Time)
		}
		return list[left].ID < list[right].ID
	})
}

// changeTouches reports whether a change names the ARN. Only canonical
// ARNs match, folded so two valid ARNs of one resource agree: a short name
// such as "api" is shared by a Lambda function and an ECS service in any
// account, so matching on it would cross resources.
func changeTouches(change model.Change, arn string) bool {
	key := changes.ResourceKey(arn)
	if key == "" {
		return false
	}
	for _, resource := range change.Resources {
		if resource == arn || changes.ResourceKey(resource) == key {
			return true
		}
	}
	return false
}

// RuleChangeCap bounds the named rule events a rule view reads,
// RuleFailureCap the denied attempts (newest first) and
// RuleDeniedGroupCap the denied-call groups (one per caller, API, error
// and hour, newest hour first).
const (
	RuleChangeCap      = 5000
	RuleFailureCap     = 5000
	RuleDeniedGroupCap = 20000
	// RuleDeniedCallerCap bounds the callers a rule view reads per-minute
	// counts for, highest total first, and RuleDeniedMinuteCap the
	// per-minute, per-API counts it reads for one caller, newest first.
	RuleDeniedCallerCap = 20000
	RuleDeniedMinuteCap = 20000
	// RuleDeniedCellBudget bounds the per-minute counts one rule view
	// reads over all callers: ten callers at the per-caller cap, about
	// 20 MB of counts, so many invented caller names cannot grow one
	// evaluation without limit. Callers past it, the least busy, are read
	// as capped.
	RuleDeniedCellBudget = 10 * RuleDeniedMinuteCap
)

// A burst of denied calls is at least DeniedBurstCalls calls to at least
// DeniedBurstAPIs distinct APIs inside one DeniedBurstWindow.
const (
	DeniedBurstCalls  = 20
	DeniedBurstAPIs   = 5
	DeniedBurstWindow = time.Hour
)

// DeniedPoint is a number of denied calls to one API at one time: one row
// at its own time, or one counted minute at its start.
type DeniedPoint struct {
	At    time.Time
	API   string
	Calls int64
}

// DeniedWindow is one window of denied calls, From to From plus
// DeniedBurstWindow: its calls, its distinct APIs, and its last call.
type DeniedWindow struct {
	From, Last time.Time
	Calls      int64
	APIs       []string
}

// BestDeniedWindow slides a window [t, t+DeniedBurstWindow) over points
// and returns the window with the most calls among the windows that hold
// at least minCalls calls to at least minAPIs distinct APIs and whose last
// call is at or after since; ties go to more APIs, then to the later
// window. A window that does not qualify never hides one that does, an
// older window never hides a recent one, and windows are never added
// together. Points before since still count: a window may start before it.
func BestDeniedWindow(points []DeniedPoint, minCalls int64, minAPIs int, since time.Time) (DeniedWindow, bool) {
	sorted := slices.Clone(points)
	slices.SortStableFunc(sorted, func(left, right DeniedPoint) int { return left.At.Compare(right.At) })
	var best DeniedWindow
	found := false
	apis := map[string]int{}
	var sum int64
	end := 0
	for start := 0; start < len(sorted); {
		from := sorted[start].At
		for end < len(sorted) && sorted[end].At.Before(from.Add(DeniedBurstWindow)) {
			sum += sorted[end].Calls
			apis[sorted[end].API]++
			end++
		}
		if sum >= minCalls && len(apis) >= minAPIs && !sorted[end-1].At.Before(since) &&
			(!found || sum > best.Calls || sum == best.Calls && len(apis) >= len(best.APIs)) {
			names := make([]string, 0, len(apis))
			for name := range apis {
				names = append(names, name)
			}
			slices.Sort(names)
			best, found = DeniedWindow{From: from, Last: sorted[end-1].At, Calls: sum, APIs: names}, true
		}
		// The next window starts at the next distinct time.
		for start < len(sorted) && sorted[start].At.Equal(from) {
			sum -= sorted[start].Calls
			if apis[sorted[start].API]--; apis[sorted[start].API] == 0 {
				delete(apis, sorted[start].API)
			}
			start++
		}
	}
	return best, found
}

// DeniedMinute is one caller's counted denied calls to one API in one
// minute. Principal is as stored; Key is the caller's keyed hash when it
// is masked.
type DeniedMinute struct {
	Principal  string
	Key        string
	ActorClass model.ActorClass
	EventName  string
	Minute     time.Time
	Calls      int64
}

// DeniedCallerID names one caller of the denied-call reads.
type DeniedCallerID struct{ Principal, Key string }

// DeniedCount is how many denied calls one principal made to one API with
// one error code in one clock hour, as the feed counted them, summed over
// Regions and session classes. The feed counts only minutes it read in
// full; First and Last are the first and the last minute it counted.
type DeniedCount struct {
	Principal string
	// Key is the caller's keyed hash when Principal is masked; empty for
	// any other principal, and for masked callers counted with no hash.
	Key         string
	ActorClass  model.ActorClass
	EventName   string
	ErrorCode   string
	Hour        time.Time
	First, Last time.Time
	Calls       int64
}

// RuleFailureWindow is how far back a rule view reads denied attempts:
// the probing rule judges a day, plus the hour a burst may span.
const RuleFailureWindow = 25 * time.Hour

// RuleChanges is RuleChangesRead's changes, and whether the named events
// were read in full.
func (store *Store) RuleChanges(ctx context.Context, account string, names []string, since, until time.Time) ([]model.Change, bool, error) {
	read, err := store.RuleChangesRead(ctx, account, names, since, until)
	return read.Changes, read.Complete, err
}

// RuleRead is one read of the changes the rules judge.
type RuleRead struct {
	// Changes are the named events and the denied attempts, oldest first.
	Changes []model.Change
	// Complete is set when the named events were read in full.
	Complete bool
	// Capped is set when the named events were read but capped: Changes
	// hold the newest RuleChangeCap of them. With neither set the read
	// failed.
	Capped bool
	// FailedCapped is set when the denied attempts were capped: Changes
	// hold the newest RuleFailureCap of them, so a count of them is a
	// lower bound.
	FailedCapped bool
	// DeniedCounts are the denied calls per caller, API, error and clock
	// hour over the same window, newest hour first.
	// DeniedCountsComplete is set when they were read and not capped.
	DeniedCounts         []DeniedCount
	DeniedCountsComplete bool
	// FailureKeep is how many failed attempts per principal, error code,
	// event and hour the feed keeps as rows; past it only the counts hold
	// them.
	FailureKeep int
	// Skipped is set when the feed recorded a stretch it did not read
	// (too busy, throttled, denied, the collector down) inside the named
	// events' window, FailedSkipped inside the denied attempts' window:
	// what the read does not hold there is not known to be absent. A store
	// that cannot say sets both.
	Skipped       bool
	FailedSkipped bool
	// FailedUncounted is set when some denied attempts may be missing from
	// both rows and counts: UncountedGroups is not empty.
	FailedUncounted bool
	// DeniedMinutes are, for each caller whose 25 hours hold at least
	// DeniedBurstCalls calls to DeniedBurstAPIs APIs, its per-minute,
	// per-API denied calls. FailedCallersCapped is set when those callers
	// were not all read (capped, or a store that cannot read them), and
	// DeniedMinutesCapped names the callers whose minutes were capped: a
	// count is then a lower bound and the rules that count denials are
	// assessed in part.
	DeniedMinutes       []DeniedMinute
	FailedCallersCapped bool
	DeniedMinutesCapped map[DeniedCallerID]bool
}

// ThinnedGroup is one caller's denied calls to one API with one error
// code in one hour, the unit the feed thins: past its keep, calls are
// held only by the per-minute counts. Principal is as stored, masked for
// an email-named user; Key is then the caller's keyed hash, which the
// feed thins by, and empty for any other principal.
type ThinnedGroup struct {
	Principal, Key, ErrorCode, EventName string
	Hour                                 time.Time
}

// ThinnedGroupOf is the thinning group a stored denied row belongs to.
func ThinnedGroupOf(change model.Change) ThinnedGroup {
	group := ThinnedGroup{Principal: change.Actor.PrincipalARN, ErrorCode: change.ErrorCode, EventName: change.EventName, Hour: change.Time.UTC().Truncate(time.Hour)}
	if strings.Contains(group.Principal, changes.MaskedEmail) {
		group.Key = change.Actor.Key
	}
	return group
}

// UncountedGroups lists the groups among rows whose denied rows
// reached keep, so the feed may have dropped calls of them, and whose
// calls no count can be trusted to hold: no count was read for that hour,
// the counts were read in part, or the principal is masked with no keyed
// hash (such callers share one keep and one count). Session classes are
// summed, which only ever finds more groups.
func UncountedGroups(rows []model.Change, counts []DeniedCount, countsComplete bool, keep int) map[ThinnedGroup]bool {
	if keep <= 0 {
		keep = storage.DefaultAWSChangeFailureKeep
	}
	byGroup := map[ThinnedGroup]int{}
	for _, change := range rows {
		if storage.AWSDeniedErrorCode(change.ErrorCode) {
			byGroup[ThinnedGroupOf(change)]++
		}
	}
	counted := map[ThinnedGroup]bool{}
	for _, count := range counts {
		counted[ThinnedGroup{Principal: count.Principal, Key: count.Key, ErrorCode: count.ErrorCode, EventName: count.EventName, Hour: count.Hour.UTC()}] = true
	}
	out := map[ThinnedGroup]bool{}
	for group, number := range byGroup {
		if number >= keep && (!countsComplete || !counted[group] || (group.Key == "" && strings.Contains(group.Principal, changes.MaskedEmail))) {
			out[group] = true
		}
	}
	return out
}

// RuleChangesRead reads the account's changes a rule judges: the named
// events over [since, until) and the denied attempts of the last
// RuleFailureWindow before until, each read with its own cap, newest
// first, and returned oldest first. Each says whether it was capped, so
// a busy stream of denials caps only itself; other failed writes are not
// read. It reads no aggregate and no coverage.
func (store *Store) RuleChangesRead(ctx context.Context, account string, names []string, since, until time.Time) (RuleRead, error) {
	if !store.ready() {
		return RuleRead{}, ErrNoStorage
	}
	var out []model.Change
	failedSince := until.Add(-RuleFailureWindow)
	if failedSince.Before(since) {
		failedSince = since
	}
	rows, ok := store.inventory.(storage.AWSChangeRowStore)
	if !ok {
		result, err := store.Changes(ctx, Query{Account: account}, since, until)
		if err != nil {
			return RuleRead{}, err
		}
		for _, change := range result.Changes {
			if slices.Contains(names, change.EventName) || (storage.AWSDeniedErrorCode(change.ErrorCode) && !change.Time.Before(failedSince)) {
				out = append(out, change)
			}
		}
		// The change list names every stretch it could not vouch for.
		skipped := len(result.Gaps) > 0 || result.Unavailable != ""
		read := RuleRead{Changes: out, Complete: !result.Truncated, Capped: result.Truncated, FailedCapped: result.Truncated,
			FailureKeep: store.failureKeep(), Skipped: skipped, FailedSkipped: skipped, FailedCallersCapped: true}
		read.FailedUncounted = len(UncountedGroups(out, nil, false, read.FailureKeep)) > 0
		return read, nil
	}
	filter := store.inherited(ctx)
	named, truncated, err := rows.AWSChangeRows(ctx, store.scope, storage.AWSChangeRowsQuery{Account: account, EventNames: names,
		Since: since, Until: until, RowLimit: RuleChangeCap, Inherited: filter.limit()})
	if err != nil {
		return RuleRead{}, err
	}
	failed, failedCapped, err := rows.AWSChangeRows(ctx, store.scope, storage.AWSChangeRowsQuery{Account: account, Failed: true,
		Since: failedSince, Until: until, RowLimit: RuleFailureCap, Inherited: filter.limit()})
	if err != nil {
		return RuleRead{}, err
	}
	seen := map[string]bool{}
	for _, row := range append(named, failed...) {
		if seen[row.EventID] {
			continue
		}
		seen[row.EventID] = true
		if change, ok := changeOf(row); ok {
			out = append(out, change)
		}
	}
	sortChanges(out)
	read := RuleRead{Changes: out, Complete: !truncated, Capped: truncated, FailedCapped: failedCapped, FailureKeep: store.failureKeep()}
	if counter, ok := store.inventory.(storage.AWSDeniedCallStore); ok {
		groups, groupsCapped, err := counter.AWSDeniedCallGroups(ctx, store.scope, storage.AWSChangeRowsQuery{Account: account,
			Since: failedSince, Until: until, RowLimit: RuleDeniedGroupCap, Inherited: filter.limit()})
		if err != nil {
			return RuleRead{}, err
		}
		read.DeniedCounts, read.DeniedCountsComplete = deniedCounts(groups), !groupsCapped
	}
	var failedRows []model.Change
	for _, change := range out {
		if !change.Time.Before(failedSince) {
			failedRows = append(failedRows, change)
		}
	}
	read.FailedUncounted = len(UncountedGroups(failedRows, read.DeniedCounts, read.DeniedCountsComplete, read.FailureKeep)) > 0
	read.FailedCallersCapped = true
	if reader, ok := store.inventory.(storage.AWSDeniedCallerStore); ok {
		caps := store.deniedCaps.withDefaults()
		query := storage.AWSChangeRowsQuery{Account: account, Since: failedSince, Until: until, RowLimit: caps.callers, Inherited: filter.limit()}
		callers, callersCapped, err := reader.AWSDeniedCallers(ctx, store.scope, query, DeniedBurstCalls, DeniedBurstAPIs)
		if err != nil {
			return RuleRead{}, err
		}
		minutes, minutesCapped, err := deniedMinutesWithin(ctx, reader, store.scope, query, callers, caps.minutes, caps.cells)
		if err != nil {
			return RuleRead{}, err
		}
		read.FailedCallersCapped = callersCapped
		for _, minute := range minutes {
			read.DeniedMinutes = append(read.DeniedMinutes, DeniedMinute{Principal: minute.Actor, Key: minute.ActorKey, ActorClass: model.ActorClass(minute.ActorClass),
				EventName: minute.EventName, Minute: minute.Minute.UTC(), Calls: minute.Calls})
		}
		for _, caller := range minutesCapped {
			if read.DeniedMinutesCapped == nil {
				read.DeniedMinutesCapped = map[DeniedCallerID]bool{}
			}
			read.DeniedMinutesCapped[DeniedCallerID{caller.Actor, caller.ActorKey}] = true
		}
	}
	read.Skipped, read.FailedSkipped = true, true
	if skips, ok := store.inventory.(storage.AWSChangeSkipStore); ok {
		labels, err := skips.AWSChangeSkips(ctx, store.scope, storage.AWSChangeRowsQuery{Account: account, Since: since, Until: until, Inherited: filter.limit()})
		if err != nil {
			return RuleRead{}, err
		}
		read.Skipped, read.FailedSkipped = len(labels) > 0, false
		for _, label := range labels {
			if label.To.After(failedSince) {
				read.FailedSkipped = true
			}
		}
	}
	return read, nil
}

// failureKeep is the feed's configured keep of failed attempts per hour.
func (store *Store) failureKeep() int {
	if keep := store.options().FailureKeep; keep > 0 {
		return keep
	}
	return storage.DefaultAWSChangeFailureKeep
}

// deniedCounts is the store's groups as the rules read them.
func deniedCounts(groups []storage.AWSDeniedCallGroup) []DeniedCount {
	out := make([]DeniedCount, 0, len(groups))
	for _, group := range groups {
		out = append(out, DeniedCount{Principal: group.Actor, Key: group.ActorKey, ActorClass: model.ActorClass(group.ActorClass), EventName: group.EventName,
			ErrorCode: group.ErrorCode, Hour: group.Hour.UTC(), First: group.First.UTC(), Last: group.Last.UTC(), Calls: group.Calls})
	}
	return out
}

// deniedMinutesWithin reads callers' per-minute counts busiest first, in
// batches whose largest answer fits what is left of budget: a batch takes
// as many callers as the remaining budget holds at the per-caller cap, or
// one caller capped to the remaining budget. Callers left when the budget
// is spent are returned as capped, with no minutes.
func deniedMinutesWithin(ctx context.Context, reader storage.AWSDeniedCallerStore, scope tenancy.OrgScope, query storage.AWSChangeRowsQuery,
	callers []storage.AWSDeniedCaller, minuteCap, budget int) ([]storage.AWSDeniedCallMinute, []storage.AWSDeniedCaller, error) {
	var minutes []storage.AWSDeniedCallMinute
	var capped []storage.AWSDeniedCaller
	next := 0
	for next < len(callers) && budget > 0 {
		perCaller := min(minuteCap, budget)
		batch := callers[next:min(len(callers), next+max(1, budget/perCaller))]
		read, batchCapped, err := reader.AWSDeniedCallMinutes(ctx, scope, query, batch, perCaller)
		if err != nil {
			return nil, nil, err
		}
		minutes, capped = append(minutes, read...), append(capped, batchCapped...)
		budget -= len(read)
		next += len(batch)
	}
	return minutes, append(capped, callers[next:]...), nil
}

// deniedCaps are the caps of one denied-call read.
type deniedCaps struct{ callers, minutes, cells int }

func (caps deniedCaps) withDefaults() deniedCaps {
	if caps.callers <= 0 {
		caps.callers = RuleDeniedCallerCap
	}
	if caps.minutes <= 0 {
		caps.minutes = RuleDeniedMinuteCap
	}
	if caps.cells <= 0 {
		caps.cells = RuleDeniedCellBudget
	}
	return caps
}
