package agent

import (
	"fmt"
	"strings"
	"sync"
)

// catalog_store.go — the optional pattern-catalog load/persist/read strategy
// seam.
//
// It lets a consumer (the enterprise boot path) supply an alternative way to
// load, persist, read and curate the log-pattern catalog without OSS knowing
// anything about how that strategy works. It mirrors the SetModeResolver /
// scheduler.SetOwnership / middleware.SetOrgResolver last-wins seams: one
// process-wide slot, registered once at boot, mutex-guarded so a boot-time
// registration is safely visible to the worker goroutine.
//
// It is deliberately tier-neutral — it names no instance, partition, replica,
// or HA concept. nil (the default) ⇒ the Catalog runs its current inline
// ReadBlob("patterns") / WriteBlob("patterns") / in-memory paths verbatim, so
// community and single-instance behaviour is byte-for-byte unchanged (one
// nil-check per routed call, no allocations, no goroutines). OSS installs
// nothing; we do NOT ship a default store — the nil branch IS the default.

// CatalogStore is the OPTIONAL load/persist/read strategy for the pattern
// catalog. nil (the default) ⇒ the Catalog runs its current inline whole-blob
// path unchanged. A consumer installs a strategy via SetCatalogStore; OSS
// installs nothing.
//
// Implementations must not retain the map arguments passed to Persist beyond
// the call (the Catalog passes its live maps under its own lock; the store is
// expected to serialize them synchronously, exactly as the inline path
// marshals under lock).
type CatalogStore interface {
	// Load returns the working-set this consumer wants the Catalog to hold in
	// memory after boot. Either returned map may be nil to mean "empty".
	Load() (patterns map[string]*Pattern, services map[string]*ServiceInfo, err error)

	// Persist writes the Catalog's current in-memory working set.
	//
	// Persist carries re-observation updates as well as fresh patterns: an
	// existing pattern's Service is REFRESHED in the working set whenever a real
	// attribution (an operator override or regex detection) resolves for it on a
	// tick (see Catalog.Upsert). A store MUST apply upsert semantics for the
	// Service field — overwrite the stored Service from the working-set value
	// rather than treating an existing pattern as immutable — or an operator's
	// "Reassign to service" never re-points an already-learned pattern in the
	// read view. Upsert stays off the store hot path (it never calls Curate);
	// this Service change rides Persist like every other working-set mutation.
	Persist(patterns map[string]*Pattern, services map[string]*ServiceInfo) error

	// Snapshot returns the unified read view for the bulk/admin list reads
	// (Catalog.All / Catalog.AllServices) and the miner seed.
	Snapshot() (patterns []*Pattern, services map[string]ServiceInfo, err error)

	// Curate persists ONE operator edit (label/verdict/tags, delete,
	// mark-known, end/restart service grace, or a whole-catalog reset) so it
	// is visible to the read view. It carries exactly the mutations the
	// Catalog's own curation methods perform inline.
	Curate(edit CatalogEdit) error
}

// DefaultCatalogPageSize is the bounded page the pattern/service list reads
// return when the caller does not request a specific size. It is the catalog
// twin of storage.DefaultIncidentPageSize / DefaultAnalysisPageSize: on a
// backend with an unbounded catalog (Postgres) the list serves one cheap
// COUNT plus one bounded page rather than the whole table, so a large learned
// catalog never ships whole to render one list load.
const DefaultCatalogPageSize = 1000

// CatalogPageOptions is one bounded read request against the catalog: skip
// Offset rows and return at most Limit, optionally filtered to Search. A
// non-positive Limit means DefaultCatalogPageSize; a negative Offset is
// treated as 0. Search is a case-insensitive substring matched against the
// pattern template/id/service (patterns) or the service name (services); an
// empty Search returns the unfiltered ordering. Sort orders the pattern list
// (the service list ignores it); its zero value is Count descending, the order
// every caller had before the option existed.
type CatalogPageOptions struct {
	Offset  int
	Limit   int
	Search  string
	Service string
	Sort    PatternSort
}

// PatternSortKey names the column a pattern page is ordered by.
type PatternSortKey string

const (
	// PatternSortCount orders by the pattern's total match count.
	PatternSortCount PatternSortKey = "count"
	// PatternSortLastSeen orders by when the agent last matched a log line to
	// the pattern (the newest stamp across the read scope).
	PatternSortLastSeen PatternSortKey = "last_seen"
)

// PatternSortKeys and PatternSortDirections are the values ParsePatternSort
// accepts, in the order an error message lists them.
var (
	PatternSortKeys       = []string{string(PatternSortCount), string(PatternSortLastSeen)}
	PatternSortDirections = []string{"desc", "asc"}
)

// PatternSort is the order of a pattern page. The zero value is Count
// descending. Rows with equal sort values always fall back to id ascending in
// both directions, so offset pages never repeat or skip a row.
type PatternSort struct {
	Key       PatternSortKey
	Ascending bool
}

// ParsePatternSort turns the list API's sort and direction values into a
// PatternSort. An empty value means the default (count, desc); any other value
// outside PatternSortKeys / PatternSortDirections is an error, so a caller can
// reject it instead of silently falling back.
func ParsePatternSort(key, dir string) (PatternSort, error) {
	var out PatternSort
	switch PatternSortKey(key) {
	case "", PatternSortCount:
		out.Key = PatternSortCount
	case PatternSortLastSeen:
		out.Key = PatternSortLastSeen
	default:
		return PatternSort{}, fmt.Errorf("sort must be one of %s", strings.Join(PatternSortKeys, ", "))
	}
	switch dir {
	case "", "desc":
	case "asc":
		out.Ascending = true
	default:
		return PatternSort{}, fmt.Errorf("dir must be one of %s", strings.Join(PatternSortDirections, ", "))
	}
	return out, nil
}

// lessPattern reports whether a sorts before b under s. It is the in-memory
// twin of the Postgres page ORDER BY variants: the chosen column in the chosen
// direction, then id ascending. An unknown key orders by count.
func (s PatternSort) lessPattern(a, b *Pattern) bool {
	switch s.Key {
	case PatternSortLastSeen:
		if !a.LastSeen.Equal(b.LastSeen) {
			if s.Ascending {
				return a.LastSeen.Before(b.LastSeen)
			}
			return a.LastSeen.After(b.LastSeen)
		}
	default:
		if a.Count != b.Count {
			if s.Ascending {
				return a.Count < b.Count
			}
			return a.Count > b.Count
		}
	}
	return a.ID < b.ID
}

// ServiceRow is one ordered service list row: the service name plus its
// ServiceInfo. The paged service read returns an ordered slice (services
// sorted by FirstSeen then name) rather than the map AllServices returns,
// because a page needs a stable order the map cannot carry.
type ServiceRow struct {
	Name string
	Info ServiceInfo
}

// CatalogPager is the OPTIONAL paged-read capability a CatalogStore may
// implement on top of the base seam, mirroring storage.IncidentPager /
// AnalysisPager: it splits the two things the list endpoints need — a cheap
// total COUNT and one bounded page — so an unbounded backend (Postgres) pushes
// both into SQL (LIMIT/OFFSET + COUNT with an optional ILIKE search) instead
// of loading the whole catalog per list load. A store that does not implement
// it (a store with only the base Snapshot) is served by the Catalog folding
// Snapshot into an in-memory page, so callers get one uniform seam; the OSS
// Postgres store implements it directly. Consumers discover it via a type
// assertion, exactly like the storage pagers.
type CatalogPager interface {
	// ListPatternsPage returns one bounded page of patterns ordered by
	// opts.Sort (zero value: Count descending, the same order Catalog.All
	// sorts by) with id ascending as a stable tie-break in both directions,
	// filtered to opts.Search when set, plus the
	// whole-(filtered-)set total computed without materializing the page.
	ListPatternsPage(opts CatalogPageOptions) (patterns []*Pattern, total int, err error)
	// ListServicesPage returns one bounded page of services ordered by
	// FirstSeen ascending (name ascending as a stable tie-break), filtered to
	// opts.Search when set, plus the whole-(filtered-)set total.
	ListServicesPage(opts CatalogPageOptions) (services []ServiceRow, total int, err error)
}

// CatalogEntityLookup is the OPTIONAL exact-read capability for consumers
// that need one logical catalog entity without materializing Snapshot. The
// returned entity follows the same organization precedence and tombstone
// rules as Snapshot; a missing or tombstoned entity returns nil, nil.
type CatalogEntityLookup interface {
	LookupPattern(id string) (*Pattern, error)
	LookupService(name string) (*ServiceInfo, error)
}

// CatalogEditKind discriminates which operator mutation a CatalogEdit carries.
// The set mirrors the Catalog curation method set one-for-one.
type CatalogEditKind string

const (
	// CatalogEditLabel carries Label(PatternID, Verdict, Tags).
	CatalogEditLabel CatalogEditKind = "label"
	// CatalogEditDelete carries Delete(PatternID).
	CatalogEditDelete CatalogEditKind = "delete"
	// CatalogEditMarkKnown carries MarkKnown(PatternID).
	CatalogEditMarkKnown CatalogEditKind = "mark_known"
	// CatalogEditRepointService carries RepointService(PatternID, Service): set
	// an EXISTING pattern's Service immediately — the retroactive half of an
	// operator "Reassign to service" correction. Unlike a Persist-carried
	// re-observation re-point (which only lands when a fresh matching log line
	// re-clusters the pattern via Upsert), this takes effect on the very next
	// read view, so a reassignment of a pattern that is not currently receiving
	// traffic is reflected immediately. It carries PatternID + Service (Service
	// is the NEW target, guaranteed by the caller to be a real, non-"_unknown"
	// service). A store MUST treat a missing PatternID as a no-op (the log
	// override match can be a message substring, not a pattern id) rather than
	// an error, exactly as the in-memory path does.
	CatalogEditRepointService CatalogEditKind = "repoint_service"
	// CatalogEditEndServiceGrace carries EndServiceGrace(Service).
	CatalogEditEndServiceGrace CatalogEditKind = "end_service_grace"
	// CatalogEditRestartServiceGrace carries RestartServiceGrace(Service).
	CatalogEditRestartServiceGrace CatalogEditKind = "restart_service_grace"
	// CatalogEditResetPatterns carries ResetPatterns(): wipe EVERY learned +
	// curated log pattern and persist the empty pattern set, LEAVING services
	// untouched. It carries no PatternID/Service — it targets the whole pattern
	// half, not one entry — so a store implementation empties only its pattern
	// read view.
	CatalogEditResetPatterns CatalogEditKind = "reset_patterns"
	// CatalogEditResetServices carries ResetServices(): wipe EVERY discovered +
	// manual service and persist the empty service set, LEAVING patterns
	// untouched. It carries no PatternID/Service — it targets the whole service
	// half, not one entry — so a store implementation empties only its service
	// read view.
	CatalogEditResetServices CatalogEditKind = "reset_services"
	// CatalogEditCreateService carries CreateService(Service): record an
	// operator-created (manual) service so it is selectable before any signal.
	CatalogEditCreateService CatalogEditKind = "create_service"
	// CatalogEditRenameService carries RenameService(Service, NewService): move
	// a manual service entry to a new name, preserving FirstSeen + manual flag.
	CatalogEditRenameService CatalogEditKind = "rename_service"
	// CatalogEditDelRepointService     → PatternID, Service (new target)
	//   - CatalogEditeteService carries DeleteService(Service): remove a manual
	// service entry.
	CatalogEditDeleteService CatalogEditKind = "delete_service"
)

// CatalogEdit is one operator mutation, modelled on the Catalog curation
// method set so a CatalogStore can apply it without importing the controllers.
// Kind selects which fields are meaningful:
//
//   - CatalogEditLabel              → PatternID, Verdict, Tags
//   - CatalogEditDelete             → PatternID
//   - CatalogEditMarkKnown          → PatternID
//   - CatalogEditEndServiceGrace    → Service
//   - CatalogEditRestartServiceGrace→ Service
//   - CatalogEditResetPatterns       → (no fields — clears every pattern)
//   - CatalogEditResetServices       → (no fields — clears every service)
//   - CatalogEditCreateService      → Service (manual service name)
//   - CatalogEditRenameService      → Service (old), NewService (new)
//   - CatalogEditDeleteService      → Service (manual service name)
type CatalogEdit struct {
	Kind CatalogEditKind
	// PatternID identifies the pattern for the label/delete/mark-known edits.
	PatternID string
	// Verdict is the operator verdict for a label edit — a tri-state pointer
	// matching Catalog.Label: nil leaves the stored verdict unchanged (a
	// tags-only edit), a non-nil pointer SETS it, and a non-nil pointer to the
	// empty string CLEARS it. A store MUST honour the &"" case (clear) — a
	// plain empty string can never clear, which is exactly the "Clear verdict"
	// no-op bug this seam change fixes.
	Verdict *string
	// Tags are the operator tags for a label edit (nil leaves them unchanged,
	// matching Catalog.Label).
	Tags []string
	// Service identifies the service for the grace and manual-service edits
	// (the OLD name for a rename) and the NEW target service for a
	// CatalogEditRepointService.
	Service string
	// NewService is the target name for a rename edit; unused otherwise.
	NewService string
}

// Process-wide single slot. A consumer registers a store at boot; the Catalog
// reads it once per routed call. Mutex-guarded so a boot-time registration is
// safely visible to the worker goroutine.
var (
	catalogStoreMu   sync.Mutex
	catalogStoreSlot CatalogStore
)

// SetCatalogStore installs the process-wide catalog load/persist/read
// strategy. Last-wins: a second call replaces the first. Passing nil clears
// the slot (back to the inline whole-blob path). Call at boot, before the
// worker starts and before LoadCatalog. OSS ships none, so the Catalog runs
// its current inline code unchanged. This is the entry point a consumer (e.g.
// the enterprise boot path) attaches to — mirror of scheduler.SetOwnership /
// SetModeResolver.
func SetCatalogStore(s CatalogStore) {
	catalogStoreMu.Lock()
	defer catalogStoreMu.Unlock()
	catalogStoreSlot = s
}

// catalogStore returns the installed store, or nil when none is set
// (community / single-instance inline whole-blob path).
func catalogStore() CatalogStore {
	catalogStoreMu.Lock()
	defer catalogStoreMu.Unlock()
	return catalogStoreSlot
}
