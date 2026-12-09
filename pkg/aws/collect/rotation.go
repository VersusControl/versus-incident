package collect

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// A per-item read with a cap of its own (snapshot sharing, function URLs,
// API authorization) reads, each run, at most its cap of items in this
// order: the items a stored change touched, then items never answered,
// then a window that rotates through the rest from where the last run
// stopped. At least a quarter of the cap is kept for the window, so the
// stored answers keep refreshing even while changed or new items would
// fill the cap. An item not read keeps the answer its last read stored,
// so a Region of any size is answered in full in a few runs.
//
// Changes are matched from where the last run's matching stopped to the
// change poller's settled horizon (read with no gap, and older than
// CloudTrail's late delivery), so a change ingested late is still matched
// on a later run. A changed item the cap left unread is carried over and
// leads the next run.
//
// The reads are counted but not budgeted: the cap bounds them, and the
// budget's own window would skip items the rotation counts as read.

// rotationPlan is the order one run reads a capped per-item read in.
type rotationPlan struct {
	// order are the item positions to read, in reading order.
	order []int
	// spans are, for each item of order taken from the rotation window,
	// how far past start it sits; start is where that window began.
	spans []int
	start int
	name  string
	items int
	// changed are the items a change touched (or the last run left
	// pending), by position; through is where this run's change matching
	// stopped.
	changed []int
	keys    []string
	through time.Time
}

// planRotation orders a run's reads of keys (in a stable order): the items
// of an unfinished first pass not yet attempted (first), its changed ones
// first, within three quarters of limit; then changed, then the never
// answered, within three quarters of limit (up to limit while a pass
// runs); then the rotation window up to limit. changes are the stored
// changes matched this run.
func (c *call) planRotation(name string, keys []string, changes matchedChanges, changed func(key string) bool, answered map[string]bool, limit int,
	first ...map[string]bool) rotationPlan {
	plan := rotationPlan{name: name, items: len(keys), keys: keys, through: changes.through}
	pending := map[string]bool{}
	for _, key := range c.env.meter.windowPending(name) {
		pending[key] = true
	}
	if len(keys) == 0 {
		return plan
	}
	reserve := max(limit/4, 1)
	if limit-reserve < 1 {
		reserve = 0
	}
	taken := make([]bool, len(keys))
	take := func(index, upTo int) bool {
		if len(plan.order) >= upTo || taken[index] {
			return false
		}
		taken[index] = true
		plan.order = append(plan.order, index)
		return true
	}
	// An unfinished first pass takes up to three quarters of the cap, so
	// it ends within ceil(items / (3/4 cap)) runs: its changed items first,
	// then the rest. The quarter left goes to items outside it (changed,
	// new, then the window), so they are never held back by the pass.
	outside := limit - reserve
	for _, pass := range first {
		if len(pass) == 0 {
			continue
		}
		outside = limit
		for index, key := range keys {
			if pass[key] && (changed(key) || pending[key]) {
				take(index, limit-reserve)
			}
		}
		for index, key := range keys {
			if pass[key] {
				take(index, limit-reserve)
			}
		}
	}
	for index, key := range keys {
		if changed(key) || pending[key] {
			plan.changed = append(plan.changed, index)
			take(index, outside)
		}
	}
	for index, key := range keys {
		if !answered[key] {
			take(index, outside)
		}
	}
	plan.start = c.env.meter.windowStart(name, len(keys))
	for offset := range len(keys) {
		if len(plan.order) >= limit {
			break
		}
		if take((plan.start+offset)%len(keys), limit) {
			plan.spans = append(plan.spans, offset)
		}
	}
	return plan
}

// rotationDone records where the rotation starts next run, just past the
// last window item this run read; how far changes were matched; and the
// changed items left unread, which lead the next run. read is how many of
// plan.order were read before the run stopped.
func (c *call) rotationDone(plan rotationPlan, read int) {
	served := map[int]bool{}
	for _, index := range plan.order[:min(read, len(plan.order))] {
		served[index] = true
	}
	var pending []string
	for _, index := range plan.changed {
		if !served[index] {
			pending = append(pending, plan.keys[index])
		}
	}
	windowRead := read - (len(plan.order) - len(plan.spans))
	if windowRead <= 0 || plan.items == 0 {
		c.env.meter.windowRead(plan.name, plan.start, 0, plan.items, plan.through, pending)
		return
	}
	c.env.meter.windowRead(plan.name, plan.start, plan.spans[windowRead-1]+1, plan.items, plan.through, pending)
}

// lastRead is when the unit last committed a read, from the store; zero
// when it never did or the store can't say.
func (c *call) lastRead(ctx context.Context) time.Time {
	if c.inventory == nil {
		return time.Time{}
	}
	stored, err := c.inventory(ctx, snapshot.Query{Account: c.unit.Account, Region: c.unit.Region, Service: c.unit.Service})
	if err != nil {
		return time.Time{}
	}
	for _, status := range stored.Units {
		if status.Unit.Service == c.unit.Service && status.Unit.Region == c.unit.Region {
			return status.Sync.LastGoodAt
		}
	}
	return time.Time{}
}

// matchedChanges are the names, identifiers and ARNs the stored changes a
// run matched name, and the span of change time they cover.
type matchedChanges struct {
	names   map[string]bool
	through time.Time
	// matched are the matched changes, oldest first.
	matched []model.Change
}

// touches reports whether a matched change named an item by any of its
// keys.
func (changes matchedChanges) touches(keys ...string) bool {
	for _, key := range keys {
		if key != "" && changes.names[key] {
			return true
		}
	}
	return false
}

// changedSince matches the stored changes of the unit's Region that match
// accepts, from where the read's last run stopped matching to the change
// poller's settled horizon: the first stretch the poller has not read,
// and never past CloudTrail's late delivery. The items a change that drove
// this run touched count as touched whatever its time. With no stored place (a
// restart) it matches from the unit's last read, less the late delivery;
// a unit never read matches nothing: every item is unanswered anyway.
func (c *call) changedSince(ctx context.Context, name string, match func(change model.Change) bool) matchedChanges {
	since := c.env.meter.windowSince(name)
	if last := c.lastRead(ctx); since.IsZero() && !last.IsZero() {
		since = last.Add(-trailLateDelivery)
	}
	out := matchedChanges{names: map[string]bool{}, through: since}
	if c.changes == nil {
		return out
	}
	from := since
	if from.IsZero() {
		from = c.now.Add(-trailLateDelivery)
	}
	stored, err := c.changes(ctx, snapshot.Query{Account: c.unit.Account, Region: c.unit.Region}, from, c.now)
	if err != nil || stored.Truncated || (!stored.Complete && len(stored.Gaps) == 0) {
		return out
	}
	horizon := c.now.Add(-trailLateDelivery)
	for _, gap := range stored.Gaps {
		if gap.Region != model.GlobalRegion && gap.From.Before(horizon) {
			horizon = gap.From
		}
	}
	if horizon.Before(from) {
		horizon = from
	}
	out.through = horizon
	if since.IsZero() {
		return out
	}
	for _, change := range stored.Changes {
		if change.Time.Before(since) || !match(change) {
			continue
		}
		if !change.Time.Before(horizon) {
			// Not settled yet, so not matched; but a change that drove this
			// run is read now: its items are touched, and it is matched
			// again once it settles.
			if c.driven[change.ID] {
				out.touch(change)
			}
			continue
		}
		out.matched = append(out.matched, change)
		out.touch(change)
	}
	return out
}

// touch adds the names, identifiers and ARNs a change names.
func (changes matchedChanges) touch(change model.Change) {
	for _, value := range change.Resources {
		changes.names[value] = true
	}
	for _, value := range change.Unresolved {
		changes.names[value] = true
	}
	for _, value := range change.Fields {
		changes.names[value] = true
	}
}

// storedSettings are the setting records the unit's last read stored, by
// ARN.
func (c *call) storedSettings(ctx context.Context) map[string]model.Resource {
	out := map[string]model.Resource{}
	if c.inventory == nil {
		return out
	}
	stored, err := c.inventory(ctx, snapshot.Query{Account: c.unit.Account, Region: c.unit.Region, Service: c.unit.Service, PolicyEntries: true})
	if err != nil {
		return out
	}
	for _, resource := range stored.Resources {
		if resource.Type == model.SettingType {
			out[resource.ARN] = resource
		}
	}
	return out
}

func eventIn(names ...string) func(model.Change) bool {
	return func(change model.Change) bool {
		for _, name := range names {
			// CloudTrail names some events with their API version
			// after the operation (CreateFunctionUrlConfig20211031).
			if strings.HasPrefix(strings.ToLower(change.EventName), strings.ToLower(name)) {
				return true
			}
		}
		return false
	}
}

// firstPassKind marks a capped, rotating read's first-pass record: the
// stored marker that says whether every item it lists has been read once.
const firstPassKind = model.FirstPassKind

// firstPassARN is the ARN of the first-pass record of the capped read
// name.
func (c *call) firstPassARN(name string) string {
	return model.ARN(c.partition, c.unit.Service, c.unit.Region, c.unit.Account, firstPassKind+"/"+name)
}

// Values of an item's AttrFirstPass besides the time of its first answer:
// an item listed when its read's first pass began and not yet attempted,
// and one attempted whose read failed.
const (
	passPending = "pending"
	passFailed  = "failed"
)

// firstPass is one capped, rotating read's first pass over its items, as
// one run sees it. The pass covers the items listed when it began (its
// first run): each gets a stored record at once, a placeholder until it
// is attempted. It completes when every one of them still listed has been
// attempted, a failed read included, so it ends within ceil(N / cap) runs
// whatever happens to the set; an item listed later is not part of it.
// Its state and start are a stored record of the unit, so a restart and
// every replica read the same, and once complete it stays complete.
type firstPass struct {
	name, suffix string
	stored       map[string]model.Resource
	// starting is set on the pass's first run; complete once it is done.
	starting, complete bool
	started            string
	// open is set until a run has listed every item: until then each
	// item first listed joins the pass, so an item a failed listing
	// missed is not taken for one created later. listed is whether this
	// run's listing was complete, refused whether it was refused partway
	// (as listed as it will get).
	open, listed, refused bool
	// wasRefused is set when the pass's listing was last refused partway;
	// regen when this run lists in full after that: the items it lists
	// for the first time start a new first pass, anchored at this run.
	wasRefused, regen bool
}

// openPass reads the capped read name's first pass from its stored record.
// A read that already holds answers but no first-pass record (stored
// before first passes were kept) starts none: it counts as complete, so an
// upgrade never holds back its change reads.
func (c *call) openPass(name, suffix string, stored map[string]model.Resource) *firstPass {
	held, ok := stored[c.firstPassARN(name)]
	pass := &firstPass{name: name, suffix: suffix, stored: stored, starting: !ok, complete: held.State == "complete",
		started: held.Attributes[model.AttrPassStarted], open: held.Attributes[model.AttrPassListed] == "", listed: true,
		wasRefused: held.Attributes[model.AttrPassListed] == passListedRefused}
	if !ok {
		for arn, record := range stored {
			if strings.HasSuffix(arn, suffix) && record.Attributes[model.AttrKind] != firstPassKind {
				pass.starting, pass.complete, pass.open = false, true, false
				break
			}
		}
	}
	if pass.starting {
		pass.started = c.now.UTC().Format(time.RFC3339)
	}
	return pass
}

// listingStopClears reports whether a listing that stopped with reason
// may go through by itself next run (a timeout, a network error,
// throttling), the same classes a never-read unit waits for.
func listingStopClears(reason model.GapReason) bool {
	return reason == model.GapNotChecked || reason == model.GapThrottled
}

// Values of a first-pass record's AttrPassListed.
const (
	passListedComplete = "complete"
	passListedRefused  = "refused"
)

// listing records how this run's listing went, before any item is read: a
// stop that clears by itself leaves it open; a refusal partway counts as
// listed. A run that lists in full after a refusal starts a new first pass
// for the items it lists for the first time, anchored at this run: they
// existed before the permission was granted.
func (c *call) listing(pass *firstPass, partial, refused bool) {
	pass.listed, pass.refused = !partial, refused
	if !pass.starting && pass.wasRefused && !partial && !refused {
		pass.regen, pass.complete = true, false
		pass.started = c.now.UTC().Format(time.RFC3339)
	}
}

// joins reports whether an item first listed this run joins a first pass:
// on its first run, on every run until one has listed every item, and on
// the run that lists in full after a refusal.
func (pass *firstPass) joins() bool {
	return pass.regen || (!pass.complete && (pass.starting || pass.open))
}

// anchor sets on an item's record the start of the pass it belongs to: the
// one it joins now, or the one its stored record names.
func (pass *firstPass) anchor(key string, record *model.Resource, joining bool) {
	if joining {
		record.Attributes[model.AttrPassStarted] = pass.started
		return
	}
	if at := pass.stored[key+pass.suffix].Attributes[model.AttrPassStarted]; at != "" {
		record.Attributes[model.AttrPassStarted] = at
	}
}

// value is the item's stored first-pass value, "" when it is not part of
// the pass.
func (pass *firstPass) value(key string) string {
	return pass.stored[key+pass.suffix].Attributes[model.AttrFirstPass]
}

// first are the pass's items not yet attempted: a run reads them before
// anything else, so the pass ends in as few runs as the cap allows.
func (pass *firstPass) first(keys []string) map[string]bool {
	out := map[string]bool{}
	if pass.complete {
		return out
	}
	for _, key := range keys {
		if pass.value(key) == passPending {
			out[key] = true
		}
	}
	return out
}

// answered marks an item's fresh answer: an item of the pass answered for
// the first time keeps the time of that answer, for good; any other answer
// carries the value the item had. A rule reads an answer as the pass's
// first answer only while its check time is that time, so a later change
// to the item is an ordinary change. Called before unchangedAnswer, so an
// unchanged item stays unchanged.
func (pass *firstPass) answered(key string, record *model.Resource) {
	switch value := pass.value(key); {
	case value == "" && pass.joins():
		record.Attributes[model.AttrFirstPass] = record.Attributes[model.AttrCheckedAt]
		pass.anchor(key, record, true)
	case value == passPending || value == passFailed:
		record.Attributes[model.AttrFirstPass] = record.Attributes[model.AttrCheckedAt]
		pass.anchor(key, record, false)
	case value != "":
		record.Attributes[model.AttrFirstPass] = value
		pass.anchor(key, record, false)
	}
}

// failed is the record of a pass item whose read failed: attempted, with
// no answer. Not for an item outside the pass.
func (pass *firstPass) failed(c *call, key, name string) (model.Resource, bool) {
	if value := pass.value(key); value != passPending && !(value == "" && pass.joins()) {
		return model.Resource{}, false
	}
	record := c.settingRecord(key, pass.suffix, name)
	record.Attributes[model.AttrFirstPass] = passFailed
	pass.anchor(key, &record, pass.value(key) == "")
	return unchangedAnswer(record, pass.stored), true
}

// finish adds, on the pass's first run, a placeholder for every listed
// item the run did not attempt, and the pass's record. answers are the
// items' records as kept this run. It returns the records to add and how
// many items have a real answer.
func (pass *firstPass) finish(c *call, keys []string, names map[string]string, answers map[string]model.Resource) ([]model.Resource, int) {
	var out []model.Resource
	members, pending, real := 0, 0, 0
	for _, key := range keys {
		record, ok := answers[key]
		if !ok && pass.joins() {
			record = c.settingRecord(key, pass.suffix, names[key])
			record.Attributes[model.AttrFirstPass] = passPending
			pass.anchor(key, &record, true)
			out = append(out, record)
			ok = true
		}
		if !ok {
			continue
		}
		switch value := record.Attributes[model.AttrFirstPass]; value {
		case "":
			real++
		case passPending:
			members++
			pending++
		case passFailed:
			members++
		default:
			members++
			real++
		}
	}
	marker := c.settingRecord(c.firstPassARN(pass.name), "", pass.name)
	marker.Attributes[model.AttrKind] = firstPassKind
	if pass.started != "" {
		marker.Attributes[model.AttrPassStarted] = pass.started
	}
	held := pass.stored[marker.ARN].Attributes[model.AttrPassListed]
	switch {
	case held == passListedComplete || (pass.listed && !pass.refused):
		marker.Attributes[model.AttrPassListed] = passListedComplete
	case pass.refused || held == passListedRefused:
		marker.Attributes[model.AttrPassListed] = passListedRefused
	}
	marker.State = "complete"
	if !pass.complete && (pending > 0 || marker.Attributes[model.AttrPassListed] == "") {
		marker.State = "partial"
		marker.Attributes[model.AttrPassRead] = strconv.Itoa(members - pending)
		marker.Attributes[model.AttrPassTotal] = strconv.Itoa(members)
	}
	if held, ok := pass.stored[marker.ARN]; ok && held.State == marker.State {
		marker = unchangedAnswer(marker, pass.stored)
	}
	return append(out, marker), real
}
