package snapshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// Auxiliary units feed other resources rather than listing their own.
const (
	// TagService holds tag sets read through the tagging API. They are merged
	// into the matching resources and never listed on their own.
	TagService = "tagging"
	// AppRegistryService holds AppRegistry applications and their
	// associations.
	AppRegistryService = "appregistry"
	// AlarmService is the unit whose committed snapshot proves which
	// resources have alarms.
	AlarmService = "cloudwatch"
)

// Application sources, in the default resolver order.
const (
	AppSourceAppRegistry    = "appregistry"
	AppSourceCloudFormation = "cloudformation"
	AppSourceTags           = model.AppSourceTags
)

// DefaultAppSources is the resolver order when none is configured.
func DefaultAppSources() []string {
	return []string{AppSourceAppRegistry, AppSourceCloudFormation, AppSourceTags}
}

// Query selects part of the snapshot. Every field is optional. AsOf zero
// means the latest committed generations; otherwise each unit answers with
// the generation that was current at AsOf.
type Query struct {
	Account string
	Region  string
	Service string
	Type    string
	App     string
	ARN     string
	AsOf    time.Time
	// PolicyEntries includes the policy entries (model.ResourcePolicyType)
	// a topology reader joins; every other reader leaves them out.
	PolicyEntries bool
	// Trails includes the trails (model.TrailType) the cost estimate
	// reads; every other reader leaves them out.
	Trails bool
}

// UnitStatus is one unit's answer to a query: its sync state and the
// generation the query read, if any.
type UnitStatus struct {
	Unit        model.Unit      `json:"unit"`
	Sync        model.SyncState `json:"sync"`
	CommittedAt time.Time       `json:"committed_at,omitzero"`
	VerifiedAt  time.Time       `json:"verified_at,omitzero"`
	Count       int             `json:"count"`
	HasData     bool            `json:"has_data"`
	// ReadNothing says the unit's committed generation was made without
	// asking AWS anything (an optional read the settings leave off): it
	// holds data, but it is no read of its Region.
	ReadNothing bool `json:"read_nothing,omitempty"`
}

// ResourcesResult is the Resources answer: resources plus every unit status
// and gap behind them, so a missing unit is never read as zero.
type ResourcesResult struct {
	AsOf      time.Time        `json:"as_of,omitzero"`
	Resources []model.Resource `json:"resources"`
	Units     []UnitStatus     `json:"units"`
	Gaps      []model.Gap      `json:"gaps"`
}

// HealthResult is the Health answer.
type HealthResult struct {
	AsOf   time.Time      `json:"as_of,omitzero"`
	Health []model.Health `json:"health"`
	Units  []UnitStatus   `json:"units"`
	Gaps   []model.Gap    `json:"gaps"`
}

// FlagsResult is the SecurityFlags answer.
type FlagsResult struct {
	AsOf  time.Time            `json:"as_of,omitzero"`
	Flags []model.SecurityFlag `json:"flags"`
	// NotRead are the resources whose flags are not read: a call budget
	// skipped the detail that sets them. No flag on one of them is
	// unknown, never clear.
	NotRead []NotReadResource `json:"not_read"`
	Units   []UnitStatus      `json:"units"`
	Gaps    []model.Gap       `json:"gaps"`
}

// NotReadResource is one resource whose detail reads a call budget
// skipped, and which reads they were.
type NotReadResource struct {
	ARN        string   `json:"arn"`
	Operations []string `json:"operations"`
}

type accountView struct {
	// key is what the view was built from (viewKey): equal keys, equal
	// views.
	key       string
	resources []model.Resource
	health    []model.Health
	flags     []model.SecurityFlag
	units     []UnitStatus
	gaps      []model.Gap
}

type cachedView struct {
	fingerprint string
	view        accountView
}

// units returns the visible units for an account and region as of asOf,
// each answered by the organization the account view takes it from.
// filter is the read's view of the connected accounts.
func (store *Store) units(filter inheritedFilter, account, region, service string, asOf time.Time) ([]storage.AWSUnitStatus, error) {
	if !store.ready() {
		return nil, ErrNoStorage
	}
	ctx := context.Background()
	query := storage.AWSUnitQuery{Account: account, Region: region, Service: service, AsOf: asOf}
	units, err := store.inventory.AWSUnits(ctx, store.scope, query)
	if err != nil {
		return nil, err
	}
	return store.keepUnits(filter, units), nil
}

// statusAt describes a unit as the query sees it. A historical query reports
// the generation it found; it cannot know an attempt's state at that time,
// so a unit without a generation then is not checked.
func statusAt(unit storage.AWSUnitStatus, asOf time.Time) (UnitStatus, []model.Gap) {
	status := UnitStatus{Unit: modelUnit(unit.Unit)}
	generation := unit.Generation
	if generation != nil {
		status.CommittedAt = generation.CommittedAt
		status.VerifiedAt = generation.VerifiedAt
		status.Count = generation.Count
		if status.Unit.Service == model.PolicyEntryService || status.Unit.Service == model.TrailService {
			// A policy entry or a trail is not a resource.
			status.Count = 0
		}
		status.HasData = true
		// A document that cannot be decoded cannot show AWS was read: it
		// is not counted as a read.
		if _, readNothing, err := decodeDetail(generation.Gaps); err != nil || readNothing {
			status.ReadNothing = true
		}
	}
	var gaps []model.Gap
	sync, readable := syncOf(unit.Sync)
	if !readable {
		sync.State = model.SyncFailed
		gaps = append(gaps, unreadableGaps(status.Unit, sync.LastGoodAt)...)
	}
	if asOf.IsZero() {
		status.Sync = sync
		switch sync.State {
		case model.SyncFailed:
			if readable {
				gaps = append(gaps, sync.Gaps...)
			}
		case model.SyncPending, "":
			gaps = append(gaps, model.Gap{Account: status.Unit.Account, Region: status.Unit.Region, Service: status.Unit.Service, Reason: model.GapNotChecked})
		default:
			if readable {
				gaps = append(gaps, sync.Gaps...)
			}
		}
	} else if generation != nil {
		// A generation keeps only its latest verification. When that is
		// after asOf, the last verification known at asOf is the commit
		// itself, so a historical read never reports a time after asOf.
		if generation.VerifiedAt.After(asOf) {
			status.VerifiedAt = generation.CommittedAt
		}
		status.Sync = model.SyncState{State: model.SyncOK, LastGoodAt: status.VerifiedAt}
	} else {
		status.Sync = model.SyncState{State: model.SyncPending}
		// A service AWS does not offer in the Region, or that the
		// account's plan does not include, had nothing to read then
		// either: the past read names that, not a pending check.
		reason := model.GapNotChecked
		for _, standing := range []model.GapReason{model.GapNotInRegion, model.GapNotOnPlan} {
			if readable && hasGapReason(sync.Gaps, standing) {
				reason = standing
			}
		}
		gaps = append(gaps, model.Gap{Account: status.Unit.Account, Region: status.Unit.Region, Service: status.Unit.Service, Reason: reason})
	}
	return status, gaps
}

// The view cache keeps the assembled account views, keyed by what they
// were built from, so many as-of reads that land on the same generations
// share one entry, and every page over unchanged generations reads no
// rows. It keeps one latest view per account (a newer one replaces it)
// and is bounded twice: at most maxCachedViews views, and at most
// maxCachedResources resources across them, the least recently used
// dropped first. A resource is held once in the cache, about 1 to 2 KB
// with its tags, relations and attributes, so the cache stays under about
// 100 to 200 MB; each read copies only the account views it serves.
const (
	maxCachedViews     = 256
	maxCachedResources = 100_000
)

// buildAccount assembles one account's view at asOf: resources with merged
// tags, stack membership and resolved applications; health; collector and
// derived security flags; unit statuses and gaps. The answer is always a
// copy the caller may change freely.
//
// A view is keyed by what it is built from: the unit statuses and their
// committed generations. For the latest view the key is read from the
// unit statuses alone, so an unchanged account answers from the cache
// without reading its rows; a new commit changes the key. Within one read
// (a context from ReadContext) every step shares the first view of each
// account. Views hold what was stored: callers apply the live tag-value
// allowlist to their copy.
func (store *Store) buildAccount(filter inheritedFilter, account string, asOf time.Time) (accountView, error) {
	view, err := store.sharedView(filter, account, asOf)
	if err != nil {
		return accountView{}, err
	}
	return copyView(view), nil
}

// sharedView is buildAccount without the copy: the view is the cache's
// own, shared by every reader, and nobody may change it or anything it
// holds. Read-only steps use it directly; everything else copies it.
func (store *Store) sharedView(filter inheritedFilter, account string, asOf time.Time) (accountView, error) {
	if !store.ready() {
		return accountView{}, ErrNoStorage
	}
	if view, ok := filter.views.get(account, asOf); ok {
		return view, nil
	}
	ctx := context.Background()
	// The cheap key read pays only when a view of the account is cached;
	// otherwise the rows are read at once.
	if asOf.IsZero() && store.hasCachedAccount(account) {
		units, err := store.inventory.AWSUnits(ctx, store.scope, storage.AWSUnitQuery{Account: account})
		if err != nil {
			return accountView{}, err
		}
		key, _, _, _, err := store.viewKey(filter, account, units, asOf)
		if err != nil {
			return accountView{}, err
		}
		if view, ok := store.cachedView(key); ok {
			filter.views.put(account, asOf, view)
			return view, nil
		}
	}
	// Units and rows come from one consistent read, so a concurrent commit
	// or purge can never pair one generation's status with another's rows.
	snapshot, err := store.inventory.AWSAccountView(ctx, store.scope, account, asOf)
	if err != nil {
		return accountView{}, err
	}
	// Rows belong to the units that answer for them; a hidden unit's rows
	// are never served, because only held units' rows are assembled.
	snapshot.Units = store.keepUnits(filter, snapshot.Units)
	viewKey, statuses, gaps, held, err := store.viewKey(filter, account, snapshot.Units, asOf)
	if err != nil {
		return accountView{}, err
	}
	if cached, ok := store.cachedView(viewKey); ok {
		filter.views.put(account, asOf, cached)
		return cached, nil
	}

	generations := accountGenerations(snapshot, held)
	view := assemble(generations, store.effectiveOptions().AppSources)
	view.key = viewKey
	view.units = statuses
	view.gaps = gaps

	store.mu.Lock()
	store.addViewLocked(viewKey, account, asOf.IsZero(), view)
	store.mu.Unlock()
	filter.views.put(account, asOf, view)
	return view, nil
}

// hasCachedAccount reports whether a latest view of account is cached:
// only then can its unit statuses alone answer a read. A local write
// drops the account's views, so a cached latest view is stale only when
// another process committed since.
func (store *Store) hasCachedAccount(account string) bool {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.latestViews[account] != ""
}

// addViewLocked caches a view. A latest view replaces the account's older
// latest one; then the least recently used views are dropped until both
// bounds hold, never the one just added.
func (store *Store) addViewLocked(key, account string, latest bool, view accountView) {
	if _, ok := store.views[key]; ok {
		return
	}
	if latest {
		if old := store.latestViews[account]; old != "" {
			store.dropViewLocked(old)
		}
		store.latestViews[account] = key
	}
	store.views[key] = cachedView{fingerprint: key, view: view}
	store.viewOrder = append(store.viewOrder, key)
	store.cachedResources += len(view.resources)
	for len(store.viewOrder) > 1 && (len(store.viewOrder) > maxCachedViews || store.cachedResources > maxCachedResources) {
		store.dropViewLocked(store.viewOrder[0])
	}
}

// dropViewLocked removes one cached view.
func (store *Store) dropViewLocked(key string) {
	cached, ok := store.views[key]
	if !ok {
		return
	}
	delete(store.views, key)
	store.cachedResources -= len(cached.view.resources)
	for account, latest := range store.latestViews {
		if latest == key {
			delete(store.latestViews, account)
		}
	}
	for position, existing := range store.viewOrder {
		if existing == key {
			store.viewOrder = append(store.viewOrder[:position:position], store.viewOrder[position+1:]...)
			break
		}
	}
}

// cachedView answers a cached view by key, marking it recently used. The
// view is the cache's own: callers copy it.
func (store *Store) cachedView(key string) (accountView, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	cached, ok := store.views[key]
	if ok {
		store.touchViewLocked(key)
	}
	return cached.view, ok
}

// viewKey keys one account's view by its unit statuses at asOf (hidden
// units dropped), their gaps, their committed generations and the
// application sources, and returns the statuses, gaps and held units the
// view is built from.
func (store *Store) viewKey(filter inheritedFilter, account string, units []storage.AWSUnitStatus, asOf time.Time) (string, []UnitStatus,
	[]model.Gap, map[string]storage.AWSUnitStatus, error) {
	units = store.keepUnits(filter, units)
	sort.Slice(units, func(left, right int) bool {
		if units[left].Org != units[right].Org {
			return units[left].Org < units[right].Org
		}
		return modelUnit(units[left].Unit).Key() < modelUnit(units[right].Unit).Key()
	})
	statuses := make([]UnitStatus, 0, len(units))
	gaps := make([]model.Gap, 0)
	sequences := make(map[string]uint64, len(units))
	held := make(map[string]storage.AWSUnitStatus, len(units))
	for _, unit := range units {
		status, unitGaps := statusAt(unit, asOf)
		statuses = append(statuses, status)
		gaps = append(gaps, unitGaps...)
		if unit.Generation == nil {
			continue
		}
		held[status.Unit.Key()] = unit
		sequences[unit.Org+"|"+status.Unit.Key()] = unit.Generation.Seq
		// A historical read reports the gaps the generation was committed
		// with; the latest read already has them in the unit's sync state.
		if !asOf.IsZero() {
			detail, _ := generationGaps(unit)
			gaps = append(gaps, detail...)
		}
	}
	encoded, err := json.Marshal(struct {
		Latest    bool              `json:"l"`
		Units     []UnitStatus      `json:"u"`
		Gaps      []model.Gap       `json:"g"`
		Sequences map[string]uint64 `json:"s"`
		Sources   []string          `json:"a"`
	}{asOf.IsZero(), statuses, gaps, sequences, store.effectiveOptions().AppSources})
	if err != nil {
		return "", nil, nil, nil, err
	}
	sum := sha256.Sum256(encoded)
	return account + "|" + hex.EncodeToString(sum[:]), statuses, gaps, held, nil
}

// accountGenerations groups one consistent snapshot's rows into the units
// that held a generation at the query time. Rows of a unit without one
// (history pruned past asOf) are never served.
func accountGenerations(snapshot storage.AWSSnapshotView, held map[string]storage.AWSUnitStatus) map[string]*Generation {
	generations := make(map[string]*Generation, len(held))
	for key, unit := range held {
		detail, readNothing := generationGaps(unit)
		generations[key] = &Generation{Seq: unit.Generation.Seq, Unit: modelUnit(unit.Unit), CommittedAt: unit.Generation.CommittedAt,
			DetailGaps: detail, ReadNothing: readNothing}
	}
	if len(generations) == 0 {
		return generations
	}
	for _, row := range snapshot.Resources {
		if generation := generations[modelUnit(storage.AWSUnit{Account: row.Account, Region: row.Region, Service: row.Service}).Key()]; generation != nil {
			generation.Resources = append(generation.Resources, resourceOf(row))
		}
	}
	for _, row := range snapshot.Health {
		if generation := generations[modelUnit(storage.AWSUnit{Account: row.Account, Region: row.Region, Service: row.Service}).Key()]; generation != nil {
			generation.Health = append(generation.Health, healthOf(row))
		}
	}
	for _, row := range snapshot.Flags {
		if generation := generations[modelUnit(storage.AWSUnit{Account: row.Account, Region: row.Region, Service: row.Service}).Key()]; generation != nil {
			generation.Flags = append(generation.Flags, flagOf(row))
		}
	}
	return generations
}

// touchViewLocked marks a cached view as most recently used.
func (store *Store) touchViewLocked(key string) {
	for position, existing := range store.viewOrder {
		if existing == key {
			store.viewOrder = append(append(store.viewOrder[:position:position], store.viewOrder[position+1:]...), key)
			return
		}
	}
}

// copyView deep-copies a view so no caller shares the cache's maps or
// slices.
func copyView(view accountView) accountView {
	out := accountView{
		key:       view.key,
		resources: make([]model.Resource, len(view.resources)),
		health:    make([]model.Health, len(view.health)),
		flags:     append([]model.SecurityFlag(nil), view.flags...),
		units:     make([]UnitStatus, len(view.units)),
		gaps:      append([]model.Gap(nil), view.gaps...),
	}
	for index, resource := range view.resources {
		out.resources[index] = cloneResource(resource)
	}
	for index, item := range view.health {
		item.Children = append([]string(nil), item.Children...)
		out.health[index] = item
	}
	for index, status := range view.units {
		status.Sync.Gaps = append([]model.Gap(nil), status.Sync.Gaps...)
		out.units[index] = status
	}
	return out
}

// accounts lists every account visible to the store.
func (store *Store) accounts(filter inheritedFilter) ([]string, error) {
	units, err := store.units(filter, "", "", "", time.Time{})
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	accounts := make([]string, 0)
	for _, unit := range units {
		if !seen[unit.Unit.Account] {
			seen[unit.Unit.Account] = true
			accounts = append(accounts, unit.Unit.Account)
		}
	}
	sort.Strings(accounts)
	return accounts, nil
}

func (store *Store) accountViews(filter inheritedFilter, query Query) ([]accountView, error) {
	return store.accountViewsWith(filter, query, false)
}

// accountViewsWith is accountViews; keepTags leaves stored tag values in
// place (names and applications are still redacted) for a caller that only
// compares them and hides the values itself.
func (store *Store) accountViewsWith(filter inheritedFilter, query Query, keepTags bool) ([]accountView, error) {
	accounts := []string{query.Account}
	if query.Account == "" {
		listed, err := store.accounts(filter)
		if err != nil {
			return nil, err
		}
		accounts = listed
	}
	views := make([]accountView, 0, len(accounts))
	allowlist := store.allowlistFor(filter)
	for _, account := range accounts {
		view, err := store.buildAccount(filter, account, query.AsOf)
		if err != nil {
			return nil, err
		}
		if allowlist != nil {
			// The view is the caller's copy; the cache keeps what was stored.
			for index := range view.resources {
				tags := view.resources[index].Tags
				model.RedactName(&view.resources[index], allowlist)
				if keepTags {
					view.resources[index].Tags = tags
				}
			}
		}
		views = append(views, view)
	}
	return views, nil
}

// allowlistFor is the allowlist a read uses: the one its ReadContext read,
// else the live one now.
func (store *Store) allowlistFor(filter inheritedFilter) map[string]bool {
	if filter.allowlistRead {
		return filter.allowlist
	}
	return store.readAllowlist()
}

// readAllowlist is the live tag-value allowlist as a set; nil when the store
// has none wired.
func (store *Store) readAllowlist() map[string]bool {
	if store.allowlist == nil {
		return nil
	}
	keys := store.allowlist()
	set := make(map[string]bool, len(keys))
	for _, key := range keys {
		set[key] = true
	}
	return set
}

// TagValueAllowed reports whether reads show the values of tag key under
// the live allowlist, so a caller may filter or count by them. Without an
// allowlist wired no value is known to be shown, and it answers false.
func (store *Store) TagValueAllowed(key string) bool {
	allowlist := store.readAllowlist()
	return allowlist != nil && model.TagAllowed(allowlist, key)
}

func matchUnit(query Query, unit model.Unit) bool {
	if query.Region != "" && unit.Region != query.Region {
		return false
	}
	if query.Service != "" && unit.Service != query.Service {
		return false
	}
	return true
}

func matchResource(query Query, resource model.Resource) bool {
	if resource.Type == model.ResourcePolicyType && !query.PolicyEntries {
		return false
	}
	if resource.Type == model.TrailType && !query.Trails {
		return false
	}
	// A health event record only carries a not-read marker: readers that
	// join records beside the inventory (coverage, topology) see it.
	if resource.Type == model.HealthEventType && !query.PolicyEntries {
		return false
	}
	// An access setting is read beside its resource, like a policy entry.
	if resource.Type == model.SettingType && !query.PolicyEntries {
		return false
	}
	if query.Region != "" && resource.Region != query.Region {
		return false
	}
	if query.Service != "" && resource.Service != query.Service {
		return false
	}
	if query.Type != "" && resource.Type != query.Type {
		return false
	}
	if query.App != "" && resource.App != query.App {
		return false
	}
	if query.ARN != "" && resource.ARN != query.ARN && !sameResource(resource.ARN, query.ARN) {
		return false
	}
	return true
}

// sameResource reports two valid ARNs of one resource (an Auto Scaling
// group or stack by ID and by name, a role with or without its path).
func sameResource(left, right string) bool {
	key := changes.ResourceKey(left)
	return key != "" && key == changes.ResourceKey(right)
}

func dataUnit(service string) bool {
	return service != ChangeService
}

func filterUnits(query Query, statuses []UnitStatus, gaps []model.Gap) ([]UnitStatus, []model.Gap) {
	units := make([]UnitStatus, 0)
	for _, status := range statuses {
		if dataUnit(status.Unit.Service) && matchUnit(query, status.Unit) {
			units = append(units, status)
		}
	}
	kept := make([]model.Gap, 0)
	for _, gap := range gaps {
		if dataUnit(gap.Service) && matchUnit(query, model.Unit{Account: gap.Account, Region: gap.Region, Service: gap.Service}) {
			kept = append(kept, gap)
		}
	}
	return units, kept
}

// Resources lists resources matching the query as of query.AsOf, with the
// status and gaps of every unit behind them.
func (store *Store) Resources(ctx context.Context, query Query) (ResourcesResult, error) {
	return store.resources(store.inherited(ctx), query, false)
}

// SharedResources is Resources for a reader that only reads: the
// resources are not copied, so their tag maps, attributes and relations
// are the store's own, shared with every other reader, and must never be
// changed. Names, applications and tag values are redacted by the live
// allowlist as Resources redacts them, each resource that needs it getting
// its own tag map. A page over a large estate costs one slice of resource
// values, not a copy of the estate.
func (store *Store) SharedResources(ctx context.Context, query Query) (ResourcesResult, error) {
	filter := store.inherited(ctx)
	accounts := []string{query.Account}
	if query.Account == "" {
		listed, err := store.accounts(filter)
		if err != nil {
			return ResourcesResult{}, err
		}
		accounts = listed
	}
	allowlist := store.allowlistFor(filter)
	views := make([]accountView, 0, len(accounts))
	total := 0
	for _, account := range accounts {
		view, err := store.sharedView(filter, account, query.AsOf)
		if err != nil {
			return ResourcesResult{}, err
		}
		views = append(views, view)
		total += len(view.resources)
	}
	result := ResourcesResult{AsOf: query.AsOf, Resources: make([]model.Resource, 0, total), Units: []UnitStatus{}, Gaps: []model.Gap{}}
	for _, view := range views {
		for _, resource := range view.resources {
			if allowlist != nil {
				resource = model.Redacted(resource, allowlist)
			}
			if matchResource(query, resource) {
				result.Resources = append(result.Resources, resource)
			}
		}
		units, gaps := filterUnits(query, view.units, view.gaps)
		for _, unit := range units {
			unit.Sync.Gaps = append([]model.Gap(nil), unit.Sync.Gaps...)
			result.Units = append(result.Units, unit)
		}
		result.Gaps = append(result.Gaps, gaps...)
	}
	return result, nil
}

// Fingerprint names what SharedResources would answer for query: the
// views of its accounts and the live allowlist that redacts them. Two
// reads with one fingerprint answer the same resources, whichever process
// reads them, so a caller may keep what it builds from them under it. It
// reads no rows when the views are cached, and shares them with the
// read's later steps.
func (store *Store) Fingerprint(ctx context.Context, query Query) (string, error) {
	filter := store.inherited(ctx)
	views, err := store.sharedViews(filter, query)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	for _, view := range views {
		hash.Write([]byte(view.key))
		hash.Write([]byte{0})
	}
	allowlist := store.allowlistFor(filter)
	keys := make([]string, 0, len(allowlist))
	for key := range allowlist {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	fmt.Fprintf(hash, "%t|%q|%+v", allowlist != nil, keys, query)
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// sharedViews are the views of the query's accounts as the cache holds
// them, for a step that only reads them: unredacted, and never changed.
func (store *Store) sharedViews(filter inheritedFilter, query Query) ([]accountView, error) {
	accounts := []string{query.Account}
	if query.Account == "" {
		listed, err := store.accounts(filter)
		if err != nil {
			return nil, err
		}
		accounts = listed
	}
	views := make([]accountView, 0, len(accounts))
	for _, account := range accounts {
		view, err := store.sharedView(filter, account, query.AsOf)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

func (store *Store) resources(filter inheritedFilter, query Query, keepTags bool) (ResourcesResult, error) {
	views, err := store.accountViewsWith(filter, query, keepTags)
	if err != nil {
		return ResourcesResult{}, err
	}
	result := ResourcesResult{AsOf: query.AsOf, Resources: []model.Resource{}}
	for _, view := range views {
		for _, resource := range view.resources {
			if matchResource(query, resource) {
				result.Resources = append(result.Resources, resource)
			}
		}
		units, gaps := filterUnits(query, view.units, view.gaps)
		result.Units = append(result.Units, units...)
		result.Gaps = append(result.Gaps, gaps...)
	}
	if result.Units == nil {
		result.Units = []UnitStatus{}
	}
	if result.Gaps == nil {
		result.Gaps = []model.Gap{}
	}
	return result, nil
}

// Resource returns one resource by ARN as of asOf, with the status of the
// unit that holds it.
func (store *Store) Resource(ctx context.Context, arn string, asOf time.Time) (model.Resource, UnitStatus, bool, error) {
	account := accountFromARN(arn)
	result, err := store.Resources(ctx, Query{Account: account, ARN: arn, AsOf: asOf})
	if err != nil || len(result.Resources) == 0 {
		return model.Resource{}, UnitStatus{}, false, err
	}
	resource := result.Resources[0]
	for _, status := range result.Units {
		if status.Unit.Service == resource.Service && (status.Unit.Region == resource.Region || status.Unit.Region == model.GlobalRegion) {
			return resource, status, true, nil
		}
	}
	return resource, UnitStatus{}, true, nil
}

// Health lists health signals matching the query. Service filters on the
// unit that produced the signal; ARN matches the affected resource or the
// alarm or event itself; App matches the affected resource's application.
func (store *Store) Health(ctx context.Context, query Query) (HealthResult, error) {
	views, err := store.accountViews(store.inherited(ctx), query)
	if err != nil {
		return HealthResult{}, err
	}
	result := HealthResult{AsOf: query.AsOf, Health: []model.Health{}}
	for _, view := range views {
		apps := make(map[string]string, len(view.resources))
		for _, resource := range view.resources {
			apps[resource.ARN] = resource.App
		}
		for _, item := range view.health {
			if query.Region != "" && item.Region != query.Region {
				continue
			}
			if query.Service != "" && healthService(item) != query.Service {
				continue
			}
			if query.ARN != "" && item.Resource != query.ARN && item.Ref != query.ARN {
				continue
			}
			if query.App != "" && apps[item.Resource] != query.App {
				continue
			}
			result.Health = append(result.Health, item)
		}
		units, gaps := filterUnits(query, view.units, view.gaps)
		result.Units = append(result.Units, units...)
		result.Gaps = append(result.Gaps, gaps...)
	}
	if result.Units == nil {
		result.Units = []UnitStatus{}
	}
	if result.Gaps == nil {
		result.Gaps = []model.Gap{}
	}
	return result, nil
}

// SecurityFlags lists collector and derived flags matching the query.
func (store *Store) SecurityFlags(ctx context.Context, query Query) (FlagsResult, error) {
	views, err := store.accountViews(store.inherited(ctx), query)
	if err != nil {
		return FlagsResult{}, err
	}
	result := FlagsResult{AsOf: query.AsOf, Flags: []model.SecurityFlag{}, NotRead: []NotReadResource{}}
	for _, view := range views {
		byARN := make(map[string]model.Resource, len(view.resources))
		for _, resource := range view.resources {
			byARN[resource.ARN] = resource
			operations := model.NotReadOperations(resource)
			if len(operations) == 0 || query.Region != "" && resource.Region != query.Region ||
				query.Service != "" && resource.Service != query.Service || query.ARN != "" && resource.ARN != query.ARN ||
				query.App != "" && resource.App != query.App {
				continue
			}
			result.NotRead = append(result.NotRead, NotReadResource{ARN: resource.ARN, Operations: operations})
		}
		for _, flag := range view.flags {
			resource := byARN[flag.Resource]
			if query.Region != "" && flag.Region != query.Region {
				continue
			}
			if query.Service != "" && resource.Service != query.Service {
				continue
			}
			if query.ARN != "" && flag.Resource != query.ARN {
				continue
			}
			if query.App != "" && resource.App != query.App {
				continue
			}
			result.Flags = append(result.Flags, flag)
		}
		units, gaps := filterUnits(query, view.units, view.gaps)
		result.Units = append(result.Units, units...)
		result.Gaps = append(result.Gaps, gaps...)
	}
	if result.Units == nil {
		result.Units = []UnitStatus{}
	}
	if result.Gaps == nil {
		result.Gaps = []model.Gap{}
	}
	return result, nil
}

// Sync returns the status of every unit matching the query, including the
// change poller.
func (store *Store) Sync(ctx context.Context, query Query) ([]UnitStatus, error) {
	units, err := store.units(store.inherited(ctx), query.Account, query.Region, query.Service, query.AsOf)
	if err != nil {
		return nil, err
	}
	statuses := make([]UnitStatus, 0, len(units))
	for _, unit := range units {
		status, _ := statusAt(unit, query.AsOf)
		statuses = append(statuses, status)
	}
	return statuses, nil
}

func healthService(item model.Health) string {
	switch item.Source {
	case model.SourceAlarm:
		return "cloudwatch"
	case model.SourceInstanceStatus:
		return "ec2"
	case model.SourceTargetHealth:
		return "elbv2"
	case model.SourceRollout:
		return "ecs"
	case model.SourceDatabaseEvent:
		return "rds"
	case model.SourceAWSHealth:
		return "aws-health"
	case model.SourceStackStatus:
		return "cloudformation"
	}
	return ""
}

func accountFromARN(arn string) string {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 {
		return ""
	}
	return parts[4]
}

func hasGapReason(gaps []model.Gap, reason model.GapReason) bool {
	for _, gap := range gaps {
		if gap.Reason == reason {
			return true
		}
	}
	return false
}
