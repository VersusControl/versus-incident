// Package storage is the persistence layer used by the agent (pattern
// catalog, shadow log, service registry) and by the incident service
// (incident history). One Provider is constructed at boot from
// `storage:` in config.yaml and passed to every consumer that needs to
// read or write durable state.
//
// The interface is split into two concerns:
//
//   - Blob: opaque byte slices keyed by short name. Used by the agent
//     catalog and shadow log, both of which already serialize themselves
//     to JSON. Backends translate the name into a file path / Redis key
//     / row.
//   - Incident: first-class CRUD-ish operations because the UI lists,
//     filters, and acks incidents.
//
// Backends today:
//   - file (pkg/storage/file.go) — production
//   - memory (pkg/storage/memory.go) — tests only
//   - redis (pkg/storage/redis.go) — config stub, returns ErrUnsupported
//   - database (pkg/storage/database.go) — config stub
package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// ErrNotFound is returned by Get* methods when the key/id is missing.
// File and memory backends translate os.ErrNotExist into ErrNotFound so
// callers can rely on errors.Is(err, storage.ErrNotFound).
var ErrNotFound = errors.New("storage: not found")

// ErrUnsupported is returned by the redis/database stub backends, and by
// the model-state purge path when the configured backend does not
// implement the optional storage.Lifecycle capability.
var ErrUnsupported = errors.New("storage: backend not implemented")

// ErrUnknownDomain is returned by Lifecycle methods when domain is not
// one of the fixed {DomainIncidents, DomainAnalyses, DomainBlobs} set.
var ErrUnknownDomain = errors.New("storage: unknown lifecycle domain")

// ErrReadOnlyIncident is returned when a mutation targets an incident that is
// visible through a read scope but does not belong to its write org.
var ErrReadOnlyIncident = errors.New("This incident belongs to an earlier installation and can't be changed")

// ErrReadOnlyAnalysis is returned when a mutation targets an analysis that is
// visible through a read scope but does not belong to its write org.
var ErrReadOnlyAnalysis = errors.New("storage: analysis belongs to read-only archive")

// answers are the errors with which a working store answers a call: a record
// that is not there, a checkpoint another writer moved, a page cursor that no
// longer matches, a request the store refuses, a read model still being built.
var answers = []error{
	ErrNotFound,
	ErrUnsupported,
	ErrUnknownDomain,
	ErrReadOnlyIncident,
	ErrReadOnlyAnalysis,
	ErrInvalidBlobName,
	ErrInvalidModelKey,
	ErrInvalidEvidence,
	ErrEvidenceConflict,
	ErrEvidenceLimit,
	ErrEvidenceNotReady,
	ErrInvalidDetectionOccurrence,
	ErrDetectionClaimLost,
	ErrKubernetesInventoryLeaseLost,
	ErrKubernetesInventoryBaseMoved,
	ErrInvalidKubernetesInventory,
	ErrKubernetesBreakLogLeaseLost,
	ErrKubernetesBreakLogBaseMoved,
	ErrInvalidKubernetesBreakLogs,
	ErrInvalidKubernetesClusterPrune,
}

// IsAnswer reports whether err is an answer the store gave rather than a sign
// that it did not answer. A caller that tells a store outage from a store
// answer (to name a failure for the store, say) treats these as answers.
func IsAnswer(err error) bool {
	for _, answer := range answers {
		if errors.Is(err, answer) {
			return true
		}
	}
	return false
}

// Lifecycle domains. A small fixed set so a backend can map each to its
// physical table(s) without ever trusting caller-supplied input.
const (
	// DomainIncidents targets incident history (IncidentRecord); age is
	// compared against created_at.
	DomainIncidents = "incidents"
	// DomainAnalyses targets analyze-mode runs (AnalysisRecord); age is
	// compared against requested_at.
	DomainAnalyses = "analyses"
	// DomainBlobs targets opaque blobs written via WriteBlob — including
	// the learned model-state artifacts under the models/ namespace;
	// age is compared against the blob's updated_at.
	DomainBlobs = "blobs"
)

// DefaultDataDir is the application's persistent data directory. The
// `file` storage backend persists its JSON here (incidents, pattern
// catalog, shadow/detect logs, AI cache, runbook corpus); on-disk assets
// that are independent of the configured storage backend also live here,
// such as the runbook source files under runbooks/. It is relative to the
// process working directory; in the container image (WORKDIR /app) it
// resolves to /app/data.
const DefaultDataDir = "data"

// DefaultOrgID is the org every record carries when no explicit
// organization is supplied. Single-tenant OSS deployments never set an
// org, so every persisted record transparently belongs to "default" and
// no behaviour changes. Multi-tenant scoping (enterprise) overrides this
// per request via the org-injection seam (pkg/middleware).
const DefaultOrgID = tenancy.DefaultOrgID

// NormalizeOrgID returns a non-empty org id, falling back to
// DefaultOrgID when s is blank. Backends call this on the persistence
// path so a record is never stored with an empty OrgID.
func NormalizeOrgID(s string) string {
	return tenancy.NormalizeOrgID(s)
}

// Origin is the coarse, tier-neutral classifier for HOW an incident
// entered the system. It is deliberately small and extensible: the UI
// separates the AI-detected feed from the inbound-alert firehose so a
// flood of webhook incidents cannot bury the high-signal ones. New
// origins (e.g. a future "api" or "scheduler" source) can be added
// without changing existing rows.
const (
	// OriginAIDetect marks incidents emitted by the AI detect agent
	// (services.CreateIncidentFromFinding).
	OriginAIDetect = "ai_detect"
	// OriginWebhook marks incidents ingested from an inbound alert —
	// the public webhook plus every transport hint (sns, sqs, ...).
	OriginWebhook = "webhook"
)

// OriginFromSource derives an Origin from the durable Source label. It is
// the back-compat path for records persisted before the Origin field
// existed: agent-emitted incidents carry a Source of "agent" or
// "agent:<...>", so they classify as OriginAIDetect; every other Source
// (webhook/sns/sqs/empty) is inbound ingestion and classifies as
// OriginWebhook. Choosing OriginWebhook for the unknown/empty case never
// misattributes an inbound alert as AI-detected — the conservative
// default the UI relies on.
func OriginFromSource(source string) string {
	s := strings.TrimSpace(source)
	if s == "agent" || strings.HasPrefix(s, "agent:") {
		return OriginAIDetect
	}
	return OriginWebhook
}

// Provider is the storage interface used by the agent and incident
// service.
type Provider interface {
	// ReadBlob returns the contents previously written under name.
	// Missing blobs MUST return (nil, nil) — not ErrNotFound — so the
	// agent's "fresh start" path stays a single line.
	ReadBlob(name string) ([]byte, error)
	// WriteBlob atomically replaces the blob stored under name.
	WriteBlob(name string, data []byte) error
	// ListBlobs returns every blob whose name begins with prefix, as
	// (name, data) pairs in no guaranteed order. It is the enumeration
	// primitive the model-state seam (ModelStore.List) rides to list all
	// learned artifacts under a namespace (models/<org>/<agent>/…). A
	// prefix that matches nothing returns an empty result, never
	// ErrNotFound, mirroring the ReadBlob "fresh start" contract. The
	// returned Data slices are copies the caller owns. The list is
	// unbounded — a namespace is naturally bounded per org × agent (one
	// artifact per learned key), so callers that need a cap apply it.
	ListBlobs(prefix string) ([]Blob, error)

	// SaveIncident appends a new incident to the store. Subsequent
	// SaveIncident calls with the same ID overwrite the existing record
	// (used by the ack path). The file backend caps its single-file
	// history at MaxIncidents (dropping the oldest on save); database
	// backends keep history unbounded and rely on storage.Lifecycle for
	// retention instead.
	SaveIncident(rec *IncidentRecord) error
	// UpdateIncidentAck stamps an existing incident as acknowledged.
	// Returns ErrNotFound when the id is unknown.
	UpdateIncidentAck(id string, ackedAt time.Time) error
	// GetIncident returns one incident or ErrNotFound.
	GetIncident(id string) (*IncidentRecord, error)
	// ListIncidents returns the most recent incidents, newest first. Like
	// every read of more than one incident it leaves Content out and fills
	// Severity and Verdict instead (see ListedIncident); GetIncident returns
	// the content of one.
	// limit <= 0 returns the full window.
	ListIncidents(limit int) ([]*IncidentRecord, error)

	// SaveAnalysis stores (or replaces by ID) one analyze-mode run.
	SaveAnalysis(rec *AnalysisRecord) error
	// GetAnalysis returns one analysis or ErrNotFound.
	GetAnalysis(id string) (*AnalysisRecord, error)
	// ListAnalysesByIncident returns all analyses for one incident,
	// newest first. limit <= 0 returns the full window.
	ListAnalysesByIncident(incidentID string, limit int) ([]*AnalysisRecord, error)
	// ListAnalyses returns analyses across all incidents, newest first.
	// limit <= 0 returns the full window.
	ListAnalyses(limit int) ([]*AnalysisRecord, error)
	// DeleteAnalysis removes one analysis. Returns ErrNotFound when the
	// id is unknown.
	DeleteAnalysis(id string) error

	// Close releases any underlying resources (file handles, redis
	// connections, db pools). Calling Close on a closed provider is a
	// no-op.
	Close() error
}

// BlobPageLister is an optional bounded enumeration capability. Implementations
// return at most limit blobs in lexical name order, strictly after cursor.
// Callers that require bounded storage work must fail closed when it is absent.
type BlobPageLister interface {
	ListBlobsPage(ctx context.Context, prefix, cursor string, limit int) ([]Blob, error)
}

// BoundedBlobPageLister is the stronger paging capability used when callers
// must account for skipped index entries as well as returned blobs. Next is
// the last key examined, so malformed or concurrently removed entries cannot
// strand a caller on the same page. Implementations must bound all work by
// limit and report the bytes read from artifact files.
type BoundedBlobPageLister interface {
	ListBlobsPageBounded(ctx context.Context, prefix, cursor string, limit int) (BlobPage, error)
}

// BlobDeleter is an optional exact-key blob deletion capability.
type BlobDeleter interface {
	DeleteBlob(name string) error
}

// BlobPage is one resource-bounded keyset page.
type BlobPage struct {
	Blobs   []Blob
	Next    string
	Scanned int
	Bytes   int64
	Done    bool
}

// IncidentMutationChecker is an optional capability for scoped providers that
// can expose whether a visible incident belongs to an immutable read archive.
type IncidentMutationChecker interface {
	CheckIncidentMutable(id string) error
}

// Blob is one entry returned by Provider.ListBlobs: a stored blob's
// logical name (the same name passed to WriteBlob/ReadBlob) and its raw
// bytes. Data is a copy the caller owns and may mutate freely.
type Blob struct {
	Name string
	Data []byte
}

// DefaultIncidentPageSize is the bounded page the incident list read returns
// when the caller does not request a specific size: the most-recent 1000
// rows. It caps the first list load so a backend with unbounded history
// (Postgres) never ships the whole table to render one page — the UI shows
// the total from the cheap count and loads further pages only on demand.
const DefaultIncidentPageSize = 1000

// DefaultAnalysisPageSize is the bounded page the analyses list read returns
// when the caller does not request a specific size: the most-recent 1000
// analyze-mode runs. It is the analyses twin of DefaultIncidentPageSize —
// vs_analyses grows unbounded on Postgres, so the list serves one cheap count
// plus one bounded page rather than the whole table.
const DefaultAnalysisPageSize = 1000

// IncidentCounts is the cheap, whole-set tally the list surfaces show: how
// many UNRESOLVED (open) incidents are AI-detected vs inbound webhook/alert,
// and the open grand total. Counts reflect OPEN WORK — resolved incidents are
// excluded — so the badge shows the backlog, not the full history (webhook
// incidents auto-resolve on arrival, so the full history is dominated by
// resolved rows). It is computed WITHOUT materializing rows (COUNT/GROUP BY on
// SQL backends, a len()/map tally in memory) so a 100k+ history never has to
// be loaded to render a count badge. AIDetect+Webhook always equals Total.
//
// Because the counts are unresolved-only they can no longer double as the
// list's pagination total (the list stays all-incidents so resolved rows
// remain reachable); the list endpoint drives "load more" off page-fullness
// instead.
type IncidentCounts struct {
	AIDetect int
	Webhook  int
	Total    int
}

// StatusCounts is the per-status split of a set of incidents: how many are
// open, acked, and resolved, with Total the sum of the three. The buckets are
// mutually exclusive and match both how the UI labels an incident and how the
// row is stored:
//
//	Open     = resolved = false AND acked_at IS NULL
//	Acked    = resolved = false AND acked_at IS NOT NULL
//	Resolved = resolved = true
//	Total    = Open + Acked + Resolved (every row)
type StatusCounts struct {
	Open     int
	Acked    int
	Resolved int
	Total    int
}

// IncidentStatusCounts is the whole-set per-origin × per-status tally the
// count surfaces (the Now page, the header badge, the Incidents page) display.
// Each origin bucket carries its own open/acked/resolved/total and Total is
// the both-origins sum, so AIDetect.X + Webhook.X == Total.X for every status
// X. Like IncidentCounts it is computed WITHOUT materializing rows — one
// COUNT(*) FILTER (…) on SQL backends, a single pass over the capped in-memory
// slice on file/memory — so a large history never has to be loaded to render a
// count. It is the single authoritative source for every number the count
// surfaces show, so those surfaces can never disagree.
type IncidentStatusCounts struct {
	AIDetect StatusCounts
	Webhook  StatusCounts
	Total    StatusCounts
}

// StatusCountsOf tallies a materialized set of records into the per-origin ×
// per-status breakdown, classifying each row via EffectiveOrigin (so legacy
// empty-origin rows land in webhook) and bucketing by its stored status. The
// file and memory backends use it over their capped in-memory slice, and the
// controllers' fallback path (a backend with no bounded pager) uses it over
// the materialized window, so every path produces the identical shape.
func StatusCountsOf(recs []*IncidentRecord) IncidentStatusCounts {
	var out IncidentStatusCounts
	for _, rec := range recs {
		bucket := &out.Webhook
		if rec.EffectiveOrigin() == OriginAIDetect {
			bucket = &out.AIDetect
		}
		switch {
		case rec.Resolved:
			bucket.Resolved++
			out.Total.Resolved++
		case rec.AckedAt != nil:
			bucket.Acked++
			out.Total.Acked++
		default:
			bucket.Open++
			out.Total.Open++
		}
		bucket.Total++
		out.Total.Total++
	}
	return out
}

// StatusCountsSince is StatusCountsOf bounded to records created at or after
// since. A zero since is unbounded, so the two agree exactly — the contract
// IncidentWindowCounter promises.
func StatusCountsSince(recs []*IncidentRecord, since time.Time) IncidentStatusCounts {
	if since.IsZero() {
		return StatusCountsOf(recs)
	}
	kept := make([]*IncidentRecord, 0, len(recs))
	for _, rec := range recs {
		if rec != nil && !rec.CreatedAt.Before(since) {
			kept = append(kept, rec)
		}
	}
	return StatusCountsOf(kept)
}

// AssembleStatusCounts builds the per-origin × per-status result from the
// whole-set totals and the ai_detect slice, deriving webhook as the complement
// (total − ai_detect) so AIDetect + Webhook == Total for every status
// regardless of how a legacy empty-origin row is classified in SQL. SQL
// backends compute `total` and `ai_detect` with COUNT/FILTER and hand them
// here rather than counting webhook separately.
func AssembleStatusCounts(total, ai StatusCounts) IncidentStatusCounts {
	web := StatusCounts{
		Open:     total.Open - ai.Open,
		Acked:    total.Acked - ai.Acked,
		Resolved: total.Resolved - ai.Resolved,
		Total:    total.Total - ai.Total,
	}
	return IncidentStatusCounts{AIDetect: ai, Webhook: web, Total: total}
}

// IncidentPager is an optional capability a backend may implement on top of
// Provider to serve the incident list without ever loading the whole table.
// It splits the two things the list endpoint needs — a cheap count and a
// bounded page — so a large backend (Postgres, unbounded history) can push
// both into SQL: the per-origin tally becomes a COUNT with FILTER and a page
// becomes ORDER BY created_at DESC LIMIT/OFFSET. File and memory backends
// implement it over their already-capped in-memory slice (a len()/map tally
// and a slice window), so callers get one uniform seam. Backends that cannot
// (the redis stub) do not implement it; callers type-assert and fall back to
// ListIncidents, exactly like Searcher/Lifecycle.
type IncidentPager interface {
	// CountIncidents returns the whole-set per-origin tally and grand total of
	// UNRESOLVED (open) incidents, computed without materializing rows.
	// Resolved incidents are excluded so the count reflects open work. Legacy
	// rows with no explicit Origin are classified from Source exactly as
	// EffectiveOrigin does, so they are never dropped into an empty bucket.
	CountIncidents() (IncidentCounts, error)
	// CountIncidentsByStatus returns the whole-set per-origin × per-status
	// tally (open / acked / resolved / total, each split ai_detect vs webhook),
	// computed without materializing rows. It is the authoritative source for
	// every count the list surfaces display, so the header badge, the Now page
	// and the Incidents page can never disagree. Legacy rows with no explicit
	// Origin are classified from Source exactly as EffectiveOrigin does, so
	// AIDetect + Webhook always equals Total for each status.
	CountIncidentsByStatus() (IncidentStatusCounts, error)
	// ListIncidentsPage returns one bounded page of incidents, newest first,
	// skipping the first offset rows and returning at most limit rows. The
	// page lists ALL incidents (resolved and open alike) so resolved
	// incidents remain reachable — only the counts are unresolved-only. When
	// origin is OriginAIDetect or OriginWebhook the page is filtered to that
	// origin in the backend so a filtered page stays bounded; any other value
	// returns all origins. limit <= 0 uses DefaultIncidentPageSize; a
	// negative offset is treated as 0.
	ListIncidentsPage(origin string, offset, limit int) ([]*IncidentRecord, error)
}

// ScopedIncidentPager is the organization-aware form of IncidentPager. A
// multi-organization wrapper uses it to keep count and pagination in the
// backend; callers fall back to IncidentPager when the capability is absent.
type ScopedIncidentPager interface {
	CountIncidentsForScope(scope tenancy.OrgScope) (IncidentCounts, error)
	CountIncidentsByStatusForScope(scope tenancy.OrgScope) (IncidentStatusCounts, error)
	ListIncidentsPageForScope(scope tenancy.OrgScope, origin string, offset, limit int) ([]*IncidentRecord, error)
}

// IncidentWindowCounter is an optional capability on top of IncidentPager: the
// same per-origin × per-status tally, bounded to incidents created at or after
// `since`. It backs the operator-configurable count window, so the numbers
// describe current load rather than an all-time total that only grows.
//
// A zero `since` means unbounded and MUST return exactly what
// CountIncidentsByStatus returns. Backends that cannot express the bound do not
// implement it; callers type-assert and fall back to the unbounded count,
// exactly like Searcher / Lifecycle / IncidentPager.
type IncidentWindowCounter interface {
	CountIncidentsByStatusSince(since time.Time) (IncidentStatusCounts, error)
}

// ScopedIncidentWindowCounter is the organization-aware recent-window count.
type ScopedIncidentWindowCounter interface {
	CountIncidentsByStatusSinceForScope(scope tenancy.OrgScope, since time.Time) (IncidentStatusCounts, error)
}

// IncidentCountTimeout is the longest one incident count may run in the
// database. A count that reaches it is cancelled there, not only abandoned by
// the caller, so counts cannot pile up behind a slow table.
const IncidentCountTimeout = 5 * time.Second

// ErrCountTimeout marks a count that ran out of time. The returned error also
// wraps the driver's own error.
var ErrCountTimeout = errors.New("storage: incident count timed out")

// IncidentListTimeout is the longest one incident list or search page read
// may run in the database. Like a count, a read that reaches it is cancelled
// there, so a stalled incident table cannot hold pool connections that other
// work, such as Kubernetes history saves, needs.
const IncidentListTimeout = 5 * time.Second

// ErrListTimeout marks an incident page read that ran out of time. The page is
// not served: a partial or empty page must never read as the complete list.
var ErrListTimeout = errors.New("storage: incident list timed out")

// ContextIncidentPager is IncidentPager's page read with a caller context: it
// stops when ctx ends and never runs past IncidentListTimeout.
type ContextIncidentPager interface {
	ListIncidentsPageContext(ctx context.Context, origin string, offset, limit int) ([]*IncidentRecord, error)
}

// ScopedContextIncidentPager is the organization-aware ContextIncidentPager.
type ScopedContextIncidentPager interface {
	ListIncidentsPageForScopeContext(ctx context.Context, scope tenancy.OrgScope, origin string, offset, limit int) ([]*IncidentRecord, error)
}

// ContextIncidentSearchPager is IncidentSearchPager's page read with a caller
// context: it stops when ctx ends and never runs past IncidentListTimeout.
type ContextIncidentSearchPager interface {
	SearchIncidentsPageContext(ctx context.Context, query, origin string, offset, limit int) ([]*IncidentRecord, error)
}

// ScopedContextIncidentSearchPager is the organization-aware
// ContextIncidentSearchPager.
type ScopedContextIncidentSearchPager interface {
	SearchIncidentsPageForScopeContext(ctx context.Context, scope tenancy.OrgScope, query, origin string, offset, limit int) ([]*IncidentRecord, error)
}

// ListIncidentsPageContext reads one incident page with the context-aware
// read when pager has it, and the plain one otherwise.
func ListIncidentsPageContext(ctx context.Context, pager IncidentPager, origin string, offset, limit int) ([]*IncidentRecord, error) {
	if cp, ok := pager.(ContextIncidentPager); ok {
		return cp.ListIncidentsPageContext(ctx, origin, offset, limit)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return pager.ListIncidentsPage(origin, offset, limit)
}

// SearchIncidentsPageContext reads one search page with the context-aware
// read when pager has it, and the plain one otherwise.
func SearchIncidentsPageContext(ctx context.Context, pager IncidentSearchPager, query, origin string, offset, limit int) ([]*IncidentRecord, error) {
	if cp, ok := pager.(ContextIncidentSearchPager); ok {
		return cp.SearchIncidentsPageContext(ctx, query, origin, offset, limit)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return pager.SearchIncidentsPage(query, origin, offset, limit)
}

// ContextIncidentWindowCounter is IncidentWindowCounter with a caller context:
// the count stops when ctx ends, and never runs past IncidentCountTimeout.
type ContextIncidentWindowCounter interface {
	CountIncidentsByStatusSinceContext(ctx context.Context, since time.Time) (IncidentStatusCounts, error)
}

// ScopedContextIncidentWindowCounter is the organization-aware form of
// ContextIncidentWindowCounter.
type ScopedContextIncidentWindowCounter interface {
	CountIncidentsByStatusSinceForScopeContext(ctx context.Context, scope tenancy.OrgScope, since time.Time) (IncidentStatusCounts, error)
}

// CountIncidentsByStatusSinceContext counts incidents created at or after
// since (zero since is unbounded) with the best capability store has: the
// context-aware count, the plain window count, or a tally over the
// provider-bounded history. Every backend therefore gives the same numbers
// through one call.
func CountIncidentsByStatusSinceContext(ctx context.Context, store Provider, since time.Time) (IncidentStatusCounts, error) {
	if store == nil {
		return IncidentStatusCounts{}, nil
	}
	if wc, ok := store.(ContextIncidentWindowCounter); ok {
		return wc.CountIncidentsByStatusSinceContext(ctx, since)
	}
	if err := ctx.Err(); err != nil {
		return IncidentStatusCounts{}, err
	}
	if wc, ok := store.(IncidentWindowCounter); ok {
		return wc.CountIncidentsByStatusSince(since)
	}
	recs, err := store.ListIncidents(0)
	if err != nil {
		return IncidentStatusCounts{}, err
	}
	return StatusCountsSince(recs, since), nil
}

// IncidentServiceCounter is an optional capability for service-scoped incident
// summaries. Backends can push org, service, and time predicates into storage
// instead of filtering a bounded whole-table page in the controller.
type IncidentServiceCounter interface {
	CountIncidentsByServiceSince(orgID, service string, since time.Time) (int, map[string]int, error)
	ListIncidentsByServiceSince(orgID, service string, since time.Time, limit int) ([]*IncidentRecord, error)
}

// ScopedIncidentServiceCounter queries one logical service across an ordered
// organization scope.
type ScopedIncidentServiceCounter interface {
	CountIncidentsByServiceSinceForScope(scope tenancy.OrgScope, service string, since time.Time) (int, map[string]int, error)
	ListIncidentsByServiceSinceForScope(scope tenancy.OrgScope, service string, since time.Time, limit int) ([]*IncidentRecord, error)
}

// ScopedIncidentServiceSummaryReader returns service counts in one bounded
// storage query. Counts include every scoped incident at or after Since and
// are keyed by the incident's durable service label.
type ScopedIncidentServiceSummaryReader interface {
	CountIncidentsByServicesSinceForScope(scope tenancy.OrgScope, services []string, since time.Time) (map[string]int, error)
}

// ScopedIncidentServiceRangeSummaryReader returns exact service counts for a
// half-open [start,end) window in one storage query. A zero end leaves the
// upper bound open.
type ScopedIncidentServiceRangeSummaryReader interface {
	CountIncidentsByServicesInRangeForScope(scope tenancy.OrgScope, services []string, start, end time.Time) (map[string]int, error)
}

// AnalysisPager is an optional capability a backend may implement on top of
// Provider to serve the analyses list without ever loading the whole table.
// It is the analyses twin of IncidentPager: it splits the two things the list
// endpoint needs — a cheap count and a bounded page — so a large backend
// (Postgres, unbounded vs_analyses) pushes both into SQL (COUNT(*) and ORDER
// BY requested_at DESC LIMIT/OFFSET). File and memory backends implement it
// over their already-capped in-memory slice (a len() count and a slice
// window). Backends that cannot (the redis/database stubs) do not implement
// it; callers type-assert and fall back to a bounded ListAnalyses, exactly
// like IncidentPager.
type AnalysisPager interface {
	// CountAnalyses returns the total number of stored analyses, computed
	// without materializing rows.
	CountAnalyses() (int, error)
	// ListAnalysesPage returns one bounded page of analyses, newest first by
	// requested_at, skipping the first offset rows and returning at most limit
	// rows. limit <= 0 uses DefaultAnalysisPageSize; a negative offset is
	// treated as 0.
	ListAnalysesPage(offset, limit int) ([]*AnalysisRecord, error)
}

// ScopedAnalysisPager is the organization-aware form of AnalysisPager.
type ScopedAnalysisPager interface {
	CountAnalysesForScope(scope tenancy.OrgScope) (int, error)
	ListAnalysesPageForScope(scope tenancy.OrgScope, offset, limit int) ([]*AnalysisRecord, error)
}

// AnalysisSearchOptions is a bounded analysis-history query. IncidentID and
// Service are exact, case-sensitive filters; Query is a case-insensitive
// full-record search. Offset and Limit page newest-first results.
type AnalysisSearchOptions struct {
	IncidentID string
	Service    string
	Query      string
	Offset     int
	Limit      int
}

// ScopedAnalysisSearchPager pushes analysis-history filters, exact counting,
// and paging into storage.
type ScopedAnalysisSearchPager interface {
	SearchAnalysesPageForScope(scope tenancy.OrgScope, opts AnalysisSearchOptions) ([]*AnalysisRecord, int, error)
}

// IncidentSearchPager is an optional capability a backend may implement on
// top of Searcher: the search-path twin of IncidentPager. It lets a backend
// count and page full-text search matches without materializing the whole
// match set, so a broad query against a large history returns the first page
// in one bounded query plus one count query. Only the Postgres backend
// implements it (it is the only unbounded Searcher); callers type-assert and
// fall back to a bounded SearchIncidents when the assertion fails.
type IncidentSearchPager interface {
	// CountIncidentsMatching returns the per-origin tally and total of
	// UNRESOLVED (open) incidents matching query, computed without
	// materializing rows. Resolved matches are excluded, mirroring
	// CountIncidents. An empty query counts every unresolved incident (same as
	// IncidentPager.CountIncidents).
	CountIncidentsMatching(query string) (IncidentCounts, error)
	// CountIncidentsMatchingByStatus returns the per-origin × per-status tally
	// of incidents matching query, computed without materializing rows — the
	// search-path twin of IncidentPager.CountIncidentsByStatus. An empty query
	// counts every incident (same as CountIncidentsByStatus), so the Incidents
	// page shows server-authoritative per-status counts over a filtered feed
	// too, never a tally of the loaded page.
	CountIncidentsMatchingByStatus(query string) (IncidentStatusCounts, error)
	// SearchIncidentsPage returns one bounded page of incidents matching
	// query, newest first, filtered to origin (empty = all origins), skipping
	// offset rows and returning at most limit rows. The page lists ALL
	// matching incidents (resolved and open alike); only the counts are
	// unresolved-only. An empty query degrades to the plain list page.
	// limit <= 0 uses DefaultIncidentPageSize.
	SearchIncidentsPage(query, origin string, offset, limit int) ([]*IncidentRecord, error)
}

// ScopedIncidentSearchPager keeps scoped search counts and pages in storage.
type ScopedIncidentSearchPager interface {
	CountIncidentsMatchingForScope(scope tenancy.OrgScope, query string) (IncidentCounts, error)
	CountIncidentsMatchingByStatusForScope(scope tenancy.OrgScope, query string) (IncidentStatusCounts, error)
	SearchIncidentsPageForScope(scope tenancy.OrgScope, query, origin string, offset, limit int) ([]*IncidentRecord, error)
}

// Searcher is an optional capability a backend may implement on top of
// Provider. It exposes full-text-style search over incidents and
// analyses. Backends that cannot search efficiently (memory, file) do
// not implement it; callers type-assert and fall back to ListIncidents
// when the assertion fails. The Postgres backend implements it.
type Searcher interface {
	// SearchIncidents returns incidents whose title, service, source,
	// or JSON body match the case-insensitive query, newest first.
	// An empty query returns the most recent incidents (same as
	// ListIncidents). limit <= 0 returns the full window.
	SearchIncidents(query string, limit int) ([]*IncidentRecord, error)
	// SearchAnalyses returns analyses whose JSON body matches the
	// case-insensitive query, newest first. limit <= 0 returns the
	// full window.
	SearchAnalyses(query string, limit int) ([]*AnalysisRecord, error)
}

// ScopedSearcher is the organization-aware form of Searcher.
type ScopedSearcher interface {
	SearchIncidentsForScope(scope tenancy.OrgScope, query string, limit int) ([]*IncidentRecord, error)
	SearchAnalysesForScope(scope tenancy.OrgScope, query string, limit int) ([]*AnalysisRecord, error)
}

// RangeLister is an optional capability a backend may implement on top of
// Provider: return only the incidents whose CreatedAt falls in a
// [start, end) window, newest first. It exists so a large backend
// (Postgres, enterprise/HA) can push the CreatedAt bound into SQL and avoid
// scanning the full history for a windowed aggregate report. OSS never
// requires it — the aggregate assembler type-asserts it (mirror of Searcher)
// and falls back to ListIncidents(0) + an in-service CreatedAt filter when a
// backend does not implement it, so file/memory backends work unchanged.
// end.IsZero() means "no upper bound" (open-ended window).
type RangeLister interface {
	// ListIncidentsInRange returns incidents with start <= CreatedAt < end,
	// newest first. limit <= 0 returns the full window. A zero end is
	// treated as an open upper bound (all incidents at or after start).
	ListIncidentsInRange(start, end time.Time, limit int) ([]*IncidentRecord, error)
}

// ScopedRangeLister is the organization-aware form of RangeLister. A
// multi-organization wrapper uses it to push both the organization membership
// and time window into the backend without scanning foreign records.
type ScopedRangeLister interface {
	ListIncidentsInRangeForScope(scope tenancy.OrgScope, start, end time.Time, limit int) ([]*IncidentRecord, error)
}

// Lifecycle is an optional capability a backend may implement on top of
// Provider. It is a mechanical, tier-neutral delete primitive: it
// carries NO org or policy concept — the caller decides what to purge and
// when. The enterprise retention policy engine consumes it; single-tenant
// OSS may call it directly. Backends that cannot delete efficiently (file,
// redis stub) do not implement it; callers type-assert and treat a failed
// assertion as "purge unsupported" rather than silently succeeding. The
// Postgres and memory backends implement it.
type Lifecycle interface {
	// PurgeOlderThan deletes every record in domain whose natural age
	// column is strictly older than cutoff, returning the number deleted.
	// The compared column is fixed per domain (see DomainIncidents /
	// DomainAnalyses / DomainBlobs). An unknown domain returns
	// ErrUnknownDomain and deletes nothing.
	PurgeOlderThan(domain string, cutoff time.Time) (int, error)
	// DeleteByID deletes one record from domain by its primary key — an
	// incident/analysis id, or a blob name. Returns ErrNotFound when the
	// id is unknown and ErrUnknownDomain for a domain outside the fixed
	// set.
	DeleteByID(domain, id string) error
}

// BlobCreator is an optional capability a backend may implement on top of
// Provider. It adds a single atomic create-if-absent blob write
// used to elect ONE writer across multiple instances that share a store —
// the substrate for generate-once secrets under HA / multi-instance, where
// every replica boots the same generate-then-persist path and exactly one
// must win. It is mechanical and tier-neutral: it carries no org or policy
// concept and never overwrites an existing blob, so it is strictly additive
// and does not weaken WriteBlob's last-write-wins semantics.
//
// Backends that cannot create atomically (the redis/database stubs) do not
// implement it; callers type-assert and treat a failed assertion as
// "unsupported", exactly like Lifecycle/Searcher. The Postgres (shared,
// multi-writer) and memory (tests) backends implement it because they are
// the HA substrate and the test path; the file backend implements it
// best-effort via O_CREATE|O_EXCL, which is coherent only on a single node —
// the only place file storage is allowed under HA (see the
// file-storage guard).
type BlobCreator interface {
	// CreateBlobIfAbsent atomically writes data under key only if key does
	// not already exist. It returns written==true when THIS call created the
	// blob, and written==false when the key already existed — because a
	// concurrent or prior writer won the race, OR because the key was set by
	// an earlier WriteBlob. On written==false the stored bytes are left
	// untouched: the caller re-reads them via ReadBlob(key) to adopt the
	// surviving value. After a nil-error return the blob is durably present,
	// so ReadBlob(key) observes the one surviving set of bytes regardless of
	// which caller won.
	CreateBlobIfAbsent(key string, data []byte) (written bool, err error)
}

// BlobCAS is an optional capability for optimistic updates to shared blobs.
// expected nil means the key must be absent; otherwise the stored bytes must
// exactly match expected. A nil replacement atomically removes a matching
// existing key; otherwise a successful swap durably stores replacement.
type BlobCAS interface {
	CompareAndSwapBlob(key string, expected, replacement []byte) (swapped bool, err error)
}

// SessionLocker is an optional capability for work that must run on one
// replica at a time when several replicas share the backend. TryLockSession
// never waits: acquired is false when another holder has the key, and unlock
// is then nil. A caller releases a held key with unlock; the key is also
// released when the holder's session ends.
//
// Only the shared Postgres backend implements it. Memory and file storage
// serve one process, so callers treat a backend without it as always
// acquired and rely on their in-process locks.
type SessionLocker interface {
	TryLockSession(ctx context.Context, key int64) (unlock func(), acquired bool, err error)
}

// SessionLockVerifier is an optional capability of a SessionLocker that can
// tell whether a key it granted is still held. A session lock has no lease:
// the server may end the holding session (a dropped connection, an
// idle-session timeout, a terminated backend) without the holder noticing.
// A holder asks before each write it makes under the lock and stops when the
// answer is false or an error, so it never writes as if it still held the
// key.
type SessionLockVerifier interface {
	SessionLockHeld(ctx context.Context, key int64) (held bool, err error)
}

// SQLAccessor is an optional capability a backend may implement on top of
// Provider. It exposes the backend's underlying *sql.DB so an
// out-of-tree consumer — the enterprise module and the OSS Postgres catalog
// store — can run its OWN table-agnostic migrations (via RunSQLMigrations)
// and typed queries on the SAME connection pool the Provider already owns,
// instead of opening a second pool.
//
// Only the Postgres backend implements it; file / memory / redis do not, so
// a type assertion `store.(storage.SQLAccessor)` IS the backend-type switch
// the boot path selects on (Postgres ⇒ typed signal tables; anything else ⇒
// the inline whole-blob path). It carries no tier or table knowledge: OSS
// exposes only the pool and never names or creates an enterprise table, so
// the one-way import stays intact — the enterprise module obtains the pool
// through this seam and manages its own schema on it.
//
// The returned *sql.DB is owned by the Provider; callers MUST NOT Close it
// (the Provider's own Close does that). It is safe for concurrent use.
type SQLAccessor interface {
	// DB returns the live *sql.DB backing this Provider. Never nil for a
	// backend that implements SQLAccessor.
	DB() *sql.DB
}

// IncidentRecord is the durable shape of an incident. It mirrors the
// runtime models.Incident plus the audit fields the UI needs (when it
// happened, who got notified, was it acked, raw payload for debugging).
type IncidentRecord struct {
	ID string `json:"id"`
	// OrgID scopes the record to one organization. Defaults to
	// storage.DefaultOrgID ("default") so single-tenant OSS users never
	// see or set it; enterprise multi-tenant routing reads it to isolate
	// orgs.
	OrgID   string `json:"org_id,omitempty"`
	TeamID  string `json:"team_id,omitempty"`
	Title   string `json:"title,omitempty"`
	Source  string `json:"source,omitempty"`  // "webhook" | "sns" | "sqs" | ...
	Service string `json:"service,omitempty"` // best-effort from payload
	// Origin is the coarse classifier for how the incident entered the
	// system: OriginAIDetect (agent detect emit) or OriginWebhook
	// (inbound alert ingestion). Stamped at creation on both paths. Legacy
	// records persisted before this field default to empty on disk;
	// EffectiveOrigin derives a value from Source so they are never
	// miscounted.
	Origin   string `json:"origin,omitempty"`
	Resolved bool   `json:"resolved"`
	// ChannelsEnabled is the set of channels the fan-out tried when the
	// alert fired. ChannelsNotified is the subset that
	// actually succeeded. The two diverge whenever a channel fails:
	// keep both so the UI can show "Slack failed" without losing the
	// fact that Slack was supposed to be tried.
	ChannelsEnabled  []string `json:"channels_enabled,omitempty"`
	ChannelsNotified []string `json:"channels_notified,omitempty"`
	OnCallTriggered  bool     `json:"oncall_triggered,omitempty"`
	OnCallError      string   `json:"oncall_error,omitempty"`
	// NotifyStatus reflects the outcome of the alert fan-out:
	// "pending" — record persisted, fan-out not yet attempted
	// "sent"    — every enabled channel returned success
	// "partial" — at least one channel succeeded, at least one failed
	// "failed"  — no channel succeeded
	// "none"    — no channel was enabled, so nothing was sent
	// "diverted" — an external interceptor completed delivery
	NotifyStatus string `json:"notify_status,omitempty"`
	NotifyError  string `json:"notify_error,omitempty"`
	// NotifyNotes says for channels that got the alert how it differs from
	// what their template makes, by channel. It is no failure.
	NotifyNotes             map[string]string      `json:"notify_notes,omitempty"`
	CreatedAt               time.Time              `json:"created_at"`
	AckedAt                 *time.Time             `json:"acked_at,omitempty"`
	ResolvedAt              *time.Time             `json:"resolved_at,omitempty"`
	DetectionFingerprint    string                 `json:"detection_fingerprint,omitempty"`
	DetectionEpisodeID      string                 `json:"detection_episode_id,omitempty"`
	OccurrenceCount         int64                  `json:"occurrence_count,omitempty"`
	DetectionFirstSeen      *time.Time             `json:"detection_first_seen,omitempty"`
	DetectionLastSeen       *time.Time             `json:"detection_last_seen,omitempty"`
	HighestObservedSeverity string                 `json:"highest_observed_severity,omitempty"`
	HighestNotifiedSeverity string                 `json:"highest_notified_severity,omitempty"`
	Content                 map[string]interface{} `json:"content,omitempty"`

	// Severity and Verdict are filled by the reads that leave Content out, so
	// their rows can still show them. They are never set on a full record;
	// SeverityLabel and VerdictLabel read either kind.
	Severity string `json:"severity,omitempty"`
	Verdict  string `json:"-"`

	// AssignedTeamID and AssignedMemberIDs record an operator's
	// assignment for this incident. Routing logic will read
	// these to pick channels per assignee; the storage layer only
	// holds the references. Empty means unassigned.
	AssignedTeamID    string   `json:"assigned_team_id,omitempty"`
	AssignedMemberIDs []string `json:"assigned_member_ids,omitempty"`
}

func CloneIncidentRecord(rec *IncidentRecord) *IncidentRecord {
	if rec == nil {
		return nil
	}
	clone := *rec
	clone.ChannelsEnabled = append([]string(nil), rec.ChannelsEnabled...)
	clone.ChannelsNotified = append([]string(nil), rec.ChannelsNotified...)
	clone.NotifyNotes = maps.Clone(rec.NotifyNotes)
	clone.AssignedMemberIDs = append([]string(nil), rec.AssignedMemberIDs...)
	clone.AckedAt = utcPtrCopy(rec.AckedAt)
	clone.ResolvedAt = utcPtrCopy(rec.ResolvedAt)
	clone.DetectionFirstSeen = utcPtrCopy(rec.DetectionFirstSeen)
	clone.DetectionLastSeen = utcPtrCopy(rec.DetectionLastSeen)
	clone.Content = cloneIncidentContent(rec.Content)
	return &clone
}

func cloneIncidentContent(content map[string]interface{}) map[string]interface{} {
	if content == nil {
		return nil
	}
	clone := make(map[string]interface{}, len(content))
	for key, value := range content {
		clone[key] = cloneIncidentValue(value)
	}
	return clone
}

func cloneIncidentValue(value interface{}) interface{} {
	switch typed := value.(type) {
	case map[string]interface{}:
		return cloneIncidentContent(typed)
	case []interface{}:
		clone := make([]interface{}, len(typed))
		for index, item := range typed {
			clone[index] = cloneIncidentValue(item)
		}
		return clone
	case []string:
		return append([]string(nil), typed...)
	default:
		return value
	}
}

// EffectiveOrigin returns the record's explicit Origin, or derives one
// from Source when Origin is empty — the case for records persisted
// before the Origin field existed. Callers that classify or count by
// origin MUST use this rather than reading Origin directly so legacy rows
// are attributed instead of dropped into an "" bucket.
func (r *IncidentRecord) EffectiveOrigin() string {
	if r.Origin != "" {
		return r.Origin
	}
	return OriginFromSource(r.Source)
}

// ServiceLabel returns the record's display service: the durable Service
// column, else a best-effort pull from the payload. Callers that list, filter
// or aggregate by service MUST use it rather than reading Service directly, so
// a row whose service lives only in content — a legacy row, or a payload shape
// the column never captured — is attributed identically everywhere.
func (r *IncidentRecord) ServiceLabel() string {
	if r == nil {
		return ""
	}
	if r.Service != "" {
		return utils.FirstBytes(utils.ValidText(r.Service), maxServiceBytes)
	}
	return utils.FirstBytes(utils.ValidText(utils.ExtractService(r.Content)), maxServiceBytes)
}

// maxServiceBytes keeps a service name small enough for the database indexes
// it is in, which refuse an entry over about 2,700 bytes.
const maxServiceBytes = 1024

func mergeDetectionIncident(existing, incoming *IncidentRecord) {
	if existing == nil || incoming == nil || incoming.DetectionEpisodeID == "" ||
		existing.DetectionEpisodeID != incoming.DetectionEpisodeID {
		return
	}
	incoming.Title = existing.Title
	incoming.Source = existing.Source
	incoming.Service = existing.Service
	incoming.Origin = existing.Origin
	incoming.ChannelsEnabled = append([]string(nil), existing.ChannelsEnabled...)
	incoming.ChannelsNotified = append([]string(nil), existing.ChannelsNotified...)
	incoming.OnCallTriggered = existing.OnCallTriggered
	incoming.OnCallError = existing.OnCallError
	incoming.NotifyStatus = existing.NotifyStatus
	incoming.NotifyError, incoming.NotifyNotes = existing.NotifyError, maps.Clone(existing.NotifyNotes)
	mergeDetectionProgress(existing, incoming)
	incoming.Content = cloneIncidentContent(existing.Content)
	if incoming.Content == nil {
		incoming.Content = make(map[string]interface{})
	}
	incoming.Content["Frequency"] = incoming.OccurrenceCount
}

func mergeDetectionProgress(existing, incoming *IncidentRecord) {
	if existing == nil || incoming == nil || incoming.DetectionEpisodeID == "" ||
		existing.DetectionEpisodeID != incoming.DetectionEpisodeID {
		return
	}
	if existing.OccurrenceCount > incoming.OccurrenceCount {
		incoming.OccurrenceCount = existing.OccurrenceCount
	}
	if incoming.DetectionFirstSeen == nil || existing.DetectionFirstSeen != nil && existing.DetectionFirstSeen.Before(*incoming.DetectionFirstSeen) {
		incoming.DetectionFirstSeen = utcPtrCopy(existing.DetectionFirstSeen)
	}
	if incoming.DetectionLastSeen == nil || existing.DetectionLastSeen != nil && existing.DetectionLastSeen.After(*incoming.DetectionLastSeen) {
		incoming.DetectionLastSeen = utcPtrCopy(existing.DetectionLastSeen)
	}
	if utils.SeverityRank(existing.HighestObservedSeverity) > utils.SeverityRank(incoming.HighestObservedSeverity) {
		incoming.HighestObservedSeverity = existing.HighestObservedSeverity
	}
	if utils.SeverityRank(existing.HighestNotifiedSeverity) > utils.SeverityRank(incoming.HighestNotifiedSeverity) {
		incoming.HighestNotifiedSeverity = existing.HighestNotifiedSeverity
	}
	if incoming.Content == nil {
		incoming.Content = make(map[string]interface{})
	}
	incoming.Content["Frequency"] = incoming.OccurrenceCount
}

func detectionIncidentUpdate(existing, incoming *IncidentRecord) *IncidentRecord {
	if existing == nil {
		return CloneIncidentRecord(incoming)
	}
	updated := CloneIncidentRecord(existing)
	updated.Title = incoming.Title
	updated.Source = incoming.Source
	updated.Service = incoming.Service
	updated.Origin = incoming.Origin
	if incoming.NotifyStatus != "" {
		updated.ChannelsEnabled = append([]string(nil), incoming.ChannelsEnabled...)
		updated.ChannelsNotified = append([]string(nil), incoming.ChannelsNotified...)
		updated.OnCallTriggered = incoming.OnCallTriggered
		updated.OnCallError = incoming.OnCallError
		updated.NotifyStatus = incoming.NotifyStatus
		updated.NotifyError, updated.NotifyNotes = incoming.NotifyError, maps.Clone(incoming.NotifyNotes)
	}
	updated.DetectionFingerprint = incoming.DetectionFingerprint
	updated.DetectionEpisodeID = incoming.DetectionEpisodeID
	updated.OccurrenceCount = incoming.OccurrenceCount
	updated.DetectionFirstSeen = utcPtrCopy(incoming.DetectionFirstSeen)
	updated.DetectionLastSeen = utcPtrCopy(incoming.DetectionLastSeen)
	updated.HighestObservedSeverity = incoming.HighestObservedSeverity
	updated.HighestNotifiedSeverity = incoming.HighestNotifiedSeverity
	if updated.Content == nil {
		updated.Content = make(map[string]interface{})
	}
	for key, value := range incoming.Content {
		updated.Content[key] = cloneIncidentValue(value)
	}
	mergeDetectionProgress(existing, updated)
	severity := canonicalDetectionIncidentSeverity(updated.HighestObservedSeverity, updated.HighestNotifiedSeverity)
	if severity != "" {
		updated.Content["Severity"] = severity
	}
	return updated
}

func utcPtrCopy(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copy := value.UTC()
	return &copy
}

// AnalysisRecord is the durable shape of one analyze-mode run. The
// admin /analyze endpoint creates one per request; the UI lists them
// per incident.
type AnalysisRecord struct {
	ID string `json:"id"`
	// OrgID scopes the analysis to one organization. Defaults to
	// storage.DefaultOrgID ("default"); see IncidentRecord.OrgID.
	OrgID       string    `json:"org_id,omitempty"`
	IncidentID  string    `json:"incident_id"`
	RequestedAt time.Time `json:"requested_at"`
	RequestedBy string    `json:"requested_by,omitempty"`
	DurationMs  int64     `json:"duration_ms,omitempty"`
	Model       string    `json:"model,omitempty"`

	// ToolCalls is the full audit trail of read-only tool invocations
	// the agent issued during the run, in execution order.
	ToolCalls []AnalysisToolCall `json:"tool_calls,omitempty"`

	// Finding is the parsed structured output from the model. Nil when
	// the run failed before the model produced JSON.
	Finding *core.AIFinding `json:"finding,omitempty"`

	// RawResponse is the model's final assistant message. Kept for
	// audit / debugging when ParseFinding fails.
	RawResponse string `json:"raw_response,omitempty"`

	// Status is one of: "ok", "error", "rate_limited".
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// AnalysisToolCall captures one tool round-trip for the audit log.
type AnalysisToolCall struct {
	Name       string          `json:"name"`
	Args       json.RawMessage `json:"args,omitempty"`
	Output     json.RawMessage `json:"output,omitempty"`
	DurationMs int64           `json:"duration_ms,omitempty"`
	Error      string          `json:"error,omitempty"`
}

// CloneAnalysisRecord returns a detached copy safe to pass across storage and
// tenancy boundaries.
func CloneAnalysisRecord(rec *AnalysisRecord) *AnalysisRecord {
	if rec == nil {
		return nil
	}
	clone := *rec
	if rec.ToolCalls != nil {
		clone.ToolCalls = make([]AnalysisToolCall, len(rec.ToolCalls))
		copy(clone.ToolCalls, rec.ToolCalls)
		for index := range clone.ToolCalls {
			clone.ToolCalls[index].Args = append(json.RawMessage(nil), rec.ToolCalls[index].Args...)
			clone.ToolCalls[index].Output = append(json.RawMessage(nil), rec.ToolCalls[index].Output...)
		}
	}
	if rec.Finding != nil {
		finding := *rec.Finding
		finding.Suggestions = append([]string(nil), rec.Finding.Suggestions...)
		finding.SampleIDs = append([]string(nil), rec.Finding.SampleIDs...)
		finding.RootCauseHypotheses = append([]core.RootCauseHypothesis(nil), rec.Finding.RootCauseHypotheses...)
		finding.Evidence = append([]core.EvidenceItem(nil), rec.Finding.Evidence...)
		finding.RelatedPatternIDs = append([]string(nil), rec.Finding.RelatedPatternIDs...)
		finding.NextSteps = append([]string(nil), rec.Finding.NextSteps...)
		clone.Finding = &finding
	}
	return &clone
}
