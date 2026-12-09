package issues

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// Read is how the latest read of one input ended for an account.
type Read string

// Read outcomes. Only ReadOK and ReadNotOffered leave nothing missing.
const (
	ReadOK         Read = "ok"
	ReadNotRead    Read = "not_read"
	ReadCapped     Read = "capped"
	ReadOffInAWS   Read = "off_in_aws"
	ReadNotOffered Read = "not_offered"
)

// ReadFor maps a gap's read outcome onto a Read.
func ReadFor(outcome model.ReadOutcome) Read {
	switch outcome {
	case model.OutcomeCapped:
		return ReadCapped
	case model.OutcomeOffInAWS:
		return ReadOffInAWS
	case model.OutcomeNotOffered:
		return ReadNotOffered
	}
	return ReadNotRead
}

// Combine folds the reads of one input across an account's Regions. A
// Region not read or capped leaves the account's read missing; otherwise
// one Region read is a read, since a feature off in one Region or a
// service not offered there leaves nothing missing. Only an input off in
// every Region it was tried in is off in AWS.
func Combine(a, b Read) Read {
	rank := func(read Read) int {
		switch read {
		case ReadNotOffered:
			return 0
		case ReadOffInAWS:
			return 1
		case ReadOK:
			return 2
		case ReadCapped:
			return 3
		}
		return 4
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

// Input is one source a rule reads: a collector unit service.
type Input struct {
	Service string `json:"service"`
}

// ViewData is what a View is built from.
type ViewData struct {
	Account   string
	AsOf      time.Time
	Resources []model.Resource
	// PolicyEntries are the resource-policy entries (model.ResourcePolicyType)
	// that hold the grants on a resource; Relations reads them.
	PolicyEntries []model.Resource
	Health        []model.Health
	Gaps          []model.Gap
	// Reads is the latest read of each input service in each Region. A
	// unit with no entry was never read.
	Reads map[ReadKey]Read
	// ReadAt is when each unit last committed or confirmed its data: when
	// what a rule sees was observed in AWS. A unit with no entry falls
	// back to AsOf.
	ReadAt map[ReadKey]time.Time
	// CheckedAt is when each unit was last tried, whether the read
	// answered or not: when its gaps were last seen in AWS. A unit with
	// no entry was never tried.
	CheckedAt map[ReadKey]time.Time
	// Labels are the topology's labels of the accounts the relations
	// name. Nil means they could not be read.
	Labels map[string]AccountLabel
	// Savings are the monthly savings, in micros, FinOps found for
	// deleting the account's resources, by resource ID (a volume ID): the
	// Cost Optimization Hub's estimates as of its last refresh. A resource
	// with no entry has no known saving. Savings are volatile: a rule never
	// puts them in Material.
	Savings map[string]int64
	// SecurityGroups, NetworkACLs and RouteTables are the network rules a
	// reachability rule follows; empty until the collectors read them,
	// which their inputs' reads say.
	SecurityGroups []SecurityGroup
	NetworkACLs    []NetworkACL
	RouteTables    []RouteTable
	// Changes are the account's stored change-feed events of the last
	// ChangeWindow, failed attempts included: who did what, and when. A
	// rule judges state from the reads and takes who and when from here.
	Changes []model.Change
	// ChangesComplete is set when Changes were read in full.
	ChangesComplete bool
	// ChangesCapped is set when Changes were read but capped: they hold
	// the newest events only. A rule may open or raise from them; nothing
	// it found before resolves or lowers on such a read.
	ChangesCapped bool
	// FailedChangesCapped is set when the denied attempts among Changes
	// were capped: they hold the newest only, so a rule that counts them
	// counts a lower bound and is assessed in part.
	FailedChangesCapped bool
	// DeniedCounts are the feed's per-minute counts of the denied
	// attempts: past the first few rows per principal, API, error and
	// hour, only they hold the calls. DeniedCountsComplete is set when
	// they were read in full.
	DeniedCounts         []snapshot.DeniedCount
	DeniedCountsComplete bool
	// FailureKeep is the feed's keep of failed attempts per principal,
	// API, error and hour; past it only DeniedCounts hold the calls.
	FailureKeep int
	// ChangesSkipped is set when the feed recorded a stretch it did not
	// read inside the change window, FailedChangesSkipped inside the
	// denied attempts' window, and FailedUncounted when some denied
	// attempts may be in neither rows nor counts. Each makes the rules
	// that judge those changes assessed in part.
	ChangesSkipped       bool
	FailedChangesSkipped bool
	FailedUncounted      bool
	// DeniedMinutes are the per-minute, per-API denied calls of each
	// caller that could make a burst; FailedCallersCapped is set when
	// those callers were not all read, and DeniedMinutesCapped names the
	// callers whose minutes were capped. Either makes a count a lower
	// bound.
	DeniedMinutes       []snapshot.DeniedMinute
	FailedCallersCapped bool
	DeniedMinutesCapped map[snapshot.DeniedCallerID]bool
}

// ChangeWindow is how far back a view's changes reach: the feed's
// retention.
const ChangeWindow = 14 * 24 * time.Hour

// ReadKey names one unit's read: a service in a Region.
type ReadKey struct {
	Service string
	Region  string
}

// View is a read-only snapshot of one account that rules evaluate.
type View struct{ data ViewData }

// NewView builds a view; it copies what it is given.
func NewView(data ViewData) View {
	return View{data: cloneViewData(data)}
}

// Data returns a copy of what the view was built from.
func (view View) Data() ViewData { return cloneViewData(view.data) }

// ObservedAt is when the data that shows a transient rule's finding in
// region was last read: the newest read among its confirming inputs, there
// or globally (account-wide: in any Region). Other inputs never move it,
// and two evaluations of one read share it, so a finding is confirmed only
// by a re-read of what shows it. Inputs with no read time are skipped;
// zero when none has one, or the rule names no confirming inputs.
func (view View) ObservedAt(rule Rule, region string) time.Time {
	var newest time.Time
	for _, input := range confirmInputs(rule) {
		if at := view.readTime(input.Service, region); at.After(newest) {
			newest = at
		}
	}
	return newest
}

// readTime is the latest read time of one service in region, or of its
// global read; with no region, its latest in any Region.
func (view View) readTime(service, region string) time.Time {
	if region != "" {
		if at, ok := view.data.ReadAt[ReadKey{Service: service, Region: region}]; ok {
			return at
		}
		return view.data.ReadAt[ReadKey{Service: service, Region: model.GlobalRegion}]
	}
	var latest time.Time
	for key, at := range view.data.ReadAt {
		if key.Service == service && at.After(latest) {
			latest = at
		}
	}
	return latest
}

// checkedAt is when the read of one service in region was last tried:
// its unit there, else its global one; with no region, its latest try in
// any Region. A read with no time takes the account's latest try, so a gap
// of an account read again since counts as seen then, and one of an
// account not read since stays old.
func (view View) checkedAt(service, region string) time.Time {
	var latest time.Time
	if region != "" {
		if at, ok := view.data.CheckedAt[ReadKey{Service: service, Region: region}]; ok {
			return at
		}
		if at, ok := view.data.CheckedAt[ReadKey{Service: service, Region: model.GlobalRegion}]; ok {
			return at
		}
	} else {
		for key, at := range view.data.CheckedAt {
			if key.Service == service && at.After(latest) {
				latest = at
			}
		}
	}
	if !latest.IsZero() {
		return latest
	}
	for _, at := range view.data.CheckedAt {
		if at.After(latest) {
			latest = at
		}
	}
	return latest
}

// Account is the account the view describes.
func (view View) Account() string { return view.data.Account }

// AsOf is when the view's data was read.
func (view View) AsOf() time.Time { return view.data.AsOf }

// Resources returns a copy of the account's resources.
func (view View) Resources() []model.Resource { return cloneResources(view.data.Resources) }

// Health returns a copy of the account's health items.
func (view View) Health() []model.Health { return slices.Clone(view.data.Health) }

// Gaps returns a copy of the account's gaps.
// Changes returns the view's change-feed events, oldest first.
func (view View) Changes() []model.Change { return slices.Clone(view.data.Changes) }

// ChangesComplete reports whether the view's changes were read in full.
func (view View) ChangesComplete() bool { return view.data.ChangesComplete }

// ChangesRead reports whether the view's changes were read, in full or
// capped to the newest; a rule judges nothing from changes not read.
func (view View) ChangesRead() bool { return view.data.ChangesComplete || view.data.ChangesCapped }

// ChangesCapped reports whether the view's changes were read but capped.
func (view View) ChangesCapped() bool { return view.data.ChangesCapped }

// FailedChangesCapped reports whether the view's denied attempts were
// capped.
func (view View) FailedChangesCapped() bool { return view.data.FailedChangesCapped }

// ChangesSkipped reports whether the feed skipped a stretch of the
// change window.
func (view View) ChangesSkipped() bool { return view.data.ChangesSkipped }

// FailedChangesSkipped reports whether the feed skipped a stretch of the
// denied attempts' window.
func (view View) FailedChangesSkipped() bool { return view.data.FailedChangesSkipped }

// FailedUncounted reports whether some denied attempts may be missing
// from both the rows and the counts.
func (view View) FailedUncounted() bool { return view.data.FailedUncounted }

// FailureKeep is the feed's keep of failed attempts per principal, API,
// error and hour.
func (view View) FailureKeep() int { return view.data.FailureKeep }

// DeniedMinutes returns a copy of the per-minute denied calls of the
// callers that could make a burst, whether every such caller was read, and
// which callers' minutes were capped.
func (view View) DeniedMinutes() ([]snapshot.DeniedMinute, bool, map[snapshot.DeniedCallerID]bool) {
	return slices.Clone(view.data.DeniedMinutes), !view.data.FailedCallersCapped, maps.Clone(view.data.DeniedMinutesCapped)
}

// changesPartialFor reports whether the part of the change read rule
// judges was read in part: the denied attempts (capped, skipped or
// uncounted) for a rule that counts them, the named events (capped or
// skipped) for any other rule that reads the feed. A rule may open or
// raise from a partial read, never close or lower.
func changesPartialFor(rule Rule, view View) bool {
	data := view.data
	switch {
	case countsFailures(rule):
		return data.FailedChangesCapped || data.FailedChangesSkipped || data.FailedUncounted || data.FailedCallersCapped || len(data.DeniedMinutesCapped) > 0
	case readsChanges(rule):
		return data.ChangesCapped || data.ChangesSkipped
	}
	return false
}

// BoundHolder is a rule whose material holds a count read as a lower
// bound. On a partial read, HoldBound gets a finding and the digest of the
// stored issue it matches; when that digest is the same material with a
// higher bound it returns the finding with the stored bound, so a lower
// bound never reads as a drop. Otherwise it returns false and the finding
// stands, a higher bound included.
type BoundHolder interface {
	HoldBound(finding Finding, storedDigest string) (Finding, bool)
}

// DeniedCounts returns a copy of the view's per-minute denied-call
// counts, and whether they were read in full.
func (view View) DeniedCounts() ([]snapshot.DeniedCount, bool) {
	return slices.Clone(view.data.DeniedCounts), view.data.DeniedCountsComplete
}

func (view View) Gaps() []model.Gap { return slices.Clone(view.data.Gaps) }

// Read is the latest read of one input service across the account's
// Regions, for an account-wide rule; never read is not read.
func (view View) Read(service string) Read {
	var read Read
	for key, one := range view.data.Reads {
		if key.Service != service {
			continue
		}
		if read == "" {
			read = one
			continue
		}
		read = Combine(read, one)
	}
	if read == "" {
		return ReadNotRead
	}
	return read
}

// ReadIn is the latest read of one input service in one Region. A service
// read only globally (IAM, the S3 bucket list) answers with its global
// read; a gap in another Region never counts. Never read is not read.
func (view View) ReadIn(service, region string) Read {
	if region == "" {
		return view.Read(service)
	}
	if read, ok := view.data.Reads[ReadKey{Service: service, Region: region}]; ok {
		return read
	}
	if read, ok := view.data.Reads[ReadKey{Service: service, Region: model.GlobalRegion}]; ok {
		return read
	}
	return ReadNotRead
}

// Regions lists the Regions the view has reads for, sorted, without the
// global pseudo-Region.
func (view View) Regions() []string {
	seen := map[string]bool{}
	var out []string
	for key := range view.data.Reads {
		if key.Region != "" && key.Region != model.GlobalRegion && !seen[key.Region] {
			seen[key.Region] = true
			out = append(out, key.Region)
		}
	}
	sort.Strings(out)
	return out
}

// Finding is one problem a rule found on one owner.
type Finding struct {
	// Owner is the stable owner: an ARN, or a key such as "root" that the
	// issue ID scopes to the account. Never an instance that churns.
	Owner string
	// FormerOwner, when set, is the owner an earlier version of the rule
	// filed the same finding under (the account, before the rule could
	// name the resource). An issue still open or rejected under it keeps
	// its ID, so it neither resolves nor opens again as new; with no such
	// issue the finding opens under Owner.
	FormerOwner string
	Region      string
	GroupID     string
	Severity    Severity
	// Tier is optional; empty uses TierFor(Severity).
	Tier     Tier
	Title    string
	Evidence []Evidence
	Steps    []Step
	// Since is when the problem started, or zero when unknown.
	Since time.Time
	// Material is what a rejection's digest covers. Volatile facts (a
	// last-used time, a count) stay out of it.
	Material     Material
	HygieneCount int
	// FirstPass is set on a finding from the first answer of an item a
	// capped, rotating read's first pass covers: unless SubjectAt (the
	// item's own creation time) or a raise from a change event is after
	// PassStartedAt (when that pass began), it existed when first read,
	// and opens as such without paging.
	FirstPass     bool
	SubjectAt     time.Time
	PassStartedAt time.Time
}

// Rule finds one kind of problem. Evaluate is a pure function over the
// view: it never calls AWS and never writes.
type Rule interface {
	ID() string
	Kind() Kind
	Inputs() []Input
	Evaluate(View) []Finding
}

// LabelReader is implemented by a rule that judges accounts by the
// topology's labels (connected, same organization, known, unknown). When
// the view carries no labels, because the label read failed or no labeler
// is set, the rule is not assessed (missing "labels"): it opens nothing and
// resolves nothing. Labels that were read but name no account are a read.
type LabelReader interface {
	ReadsLabels() bool
}

// Noter is implemented by a rule that is assessed but leaves some items
// unjudged on purpose, and says so: Notes returns one short line per kind
// of item ("2 CI roles use an unrecognised OIDC provider"). A note is
// never an issue and never names a permission to add.
type Noter interface {
	Notes(View) []string
}

// OffJudge is implemented by a rule that judges a service off in AWS
// itself: such an input is a read for it, not a reason to leave the whole
// rule not assessed. The rule that reports detection switched off reads a
// service never turned on as coverage and judges the others.
type OffJudge interface {
	JudgesOff() bool
}

// judgesOff reports whether rule judges inputs off in AWS itself.
func judgesOff(rule Rule) bool {
	judge, ok := rule.(OffJudge)
	return ok && judge.JudgesOff()
}

// FailureCounter is implemented by a rule that counts failed attempts in
// the change feed: it is not assessed while they were capped, so it opens
// and resolves nothing from a partial count.
type FailureCounter interface {
	CountsFailures() bool
}

// countsFailures reports whether rule counts failed attempts.
func countsFailures(rule Rule) bool {
	counter, ok := rule.(FailureCounter)
	return ok && counter.CountsFailures()
}

// readsLabels reports whether rule needs the account labels.
func readsLabels(rule Rule) bool {
	reader, ok := rule.(LabelReader)
	return ok && reader.ReadsLabels()
}

// ConfirmAfter is how far apart the two reads that confirm a transient
// rule's finding must be.
const ConfirmAfter = 5 * time.Minute

// MinConfirmWindow is the shortest time a pending mark waits for its
// confirming read; a slower cadence of the confirming inputs lengthens it
// (ConfirmWindowFor).
const MinConfirmWindow = 3 * ConfirmAfter

// Transient is implemented by a rule whose findings come and go on their
// own: a target group with no healthy targets mid-deploy, an ECS service
// mid-rollout. ConfirmInputs names the input whose re-read shows the
// problem again: one health read, never the inventory (the rule kit
// refuses any other). The finding
// opens an issue only when two reads of those inputs at least
// ConfirmAfter apart both find it; until then it is a pending mark that is
// never shown, counted or alerted.
type Transient interface {
	ConfirmInputs() []Input
}

// confirmInputs are the inputs that confirm rule's findings; none for a
// rule that needs no confirming.
func confirmInputs(rule Rule) []Input {
	if transient, ok := rule.(Transient); ok {
		return transient.ConfirmInputs()
	}
	return nil
}

// isTransient reports whether rule's findings need confirming.
func isTransient(rule Rule) bool { return len(confirmInputs(rule)) > 0 }

// ConfirmWindowFor is how long rule's pending mark waits for its
// confirming read: three times the slowest cadence of its confirming
// inputs, and never less than MinConfirmWindow, so a slower health cadence
// can still confirm. cadence may be nil.
func ConfirmWindowFor(rule Rule, cadence func(service string) time.Duration) time.Duration {
	window := MinConfirmWindow
	if cadence == nil {
		return window
	}
	for _, input := range confirmInputs(rule) {
		window = max(window, 3*cadence(input.Service))
	}
	return window
}

// ruleIDPattern is a rule ID: lowercase, stable, stored with every issue.
var ruleIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,127}$`)

// Registry errors.
var (
	ErrInvalidRuleID = errors.New("issues: invalid rule id")
	ErrDuplicateRule = errors.New("issues: rule id already registered")
	ErrUnknownRule   = errors.New("issues: unknown rule id")
)

// Registry holds the rules the evaluator runs. A rule ID is stored with
// every issue and hashed into its ID, so it never changes: a rule that is
// renamed keeps its old ID through Alias, and its issues, rejections
// included, keep theirs.
type Registry struct {
	mu      sync.RWMutex
	rules   map[string]Rule
	aliases map[string]string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{rules: map[string]Rule{}, aliases: map[string]string{}}
}

// Default is the registry the evaluator runs.
var Default = NewRegistry()

// Register adds a rule.
func (registry *Registry) Register(rule Rule) error {
	id := rule.ID()
	if !ruleIDPattern.MatchString(id) || (rule.Kind() != KindReliability && rule.Kind() != KindSecurity) {
		return ErrInvalidRuleID
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if _, ok := registry.rules[id]; ok {
		return ErrDuplicateRule
	}
	if _, ok := registry.aliases[id]; ok {
		return ErrDuplicateRule
	}
	registry.rules[id] = rule
	return nil
}

// Alias records that the rule once registered as old is now current, so
// issues raised under old keep their IDs. current is a registered ID or an
// older alias in the same line; renaming twice chains the aliases.
func (registry *Registry) Alias(old, current string) error {
	if !ruleIDPattern.MatchString(old) {
		return ErrInvalidRuleID
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	_, registered := registry.rules[current]
	_, renamed := registry.aliases[current]
	if !registered && !renamed {
		return ErrUnknownRule
	}
	if _, ok := registry.rules[old]; ok {
		return ErrDuplicateRule
	}
	if _, ok := registry.aliases[old]; ok {
		return ErrDuplicateRule
	}
	for _, next := range registry.aliases {
		// One rule keeps one line of old IDs; two old IDs on one rule
		// would leave its issues two IDs.
		if next == current {
			return ErrDuplicateRule
		}
	}
	registry.aliases[old] = current
	return nil
}

// Rules returns the registered rules in ID order.
func (registry *Registry) Rules() []Rule {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	out := make([]Rule, 0, len(registry.rules))
	for _, rule := range registry.rules {
		out = append(out, rule)
	}
	sort.Slice(out, func(left, right int) bool { return out[left].ID() < out[right].ID() })
	return out
}

// IDs returns every rule ID an issue may carry: the registered IDs and the
// old IDs kept by Alias, sorted.
func (registry *Registry) IDs() []string {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	out := make([]string, 0, len(registry.rules)+len(registry.aliases))
	for id := range registry.rules {
		out = append(out, id)
	}
	for id := range registry.aliases {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// Lookup returns the rule for id, following aliases.
func (registry *Registry) Lookup(id string) (Rule, bool) {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	for range len(registry.aliases) + 1 {
		if rule, ok := registry.rules[id]; ok {
			return rule, true
		}
		next, ok := registry.aliases[id]
		if !ok {
			return nil, false
		}
		id = next
	}
	return nil, false
}

// StableID is the ID a rule's issues are keyed on: the oldest ID the rule
// was known by.
func (registry *Registry) StableID(current string) string {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	for range len(registry.aliases) {
		found := false
		for old, next := range registry.aliases {
			if next == current {
				current, found = old, true
				break
			}
		}
		if !found {
			break
		}
	}
	return current
}

// names is every ID the issues of the rule current may carry: current and
// its old IDs.
func (registry *Registry) names(current string) []string {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	out := []string{current}
	for range len(registry.aliases) {
		found := false
		for old, next := range registry.aliases {
			if next == out[len(out)-1] {
				out, found = append(out, old), true
				break
			}
		}
		if !found {
			break
		}
	}
	return out
}
