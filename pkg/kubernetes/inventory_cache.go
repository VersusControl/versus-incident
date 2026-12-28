package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// inventoryGeneration is one published inventory, named by its revision. It is
// stored as rows (inventory_rows.go) and read back whole; readers retain this
// immutable generation until a newer revision is available.
type inventoryGeneration struct {
	liveAuthorityOnly bool
	Discovery         *Discovery
	EvidenceScope     storage.EvidenceScope
	EvidenceBatch     *storage.EvidenceBatch
	EvidenceFailure   string
	View              kubeindex.Snapshot
	Usage             Usage
	Resources         map[string][]ProjectedResource
	ResourceStatus    map[string]kubeindex.KindStatus
	Revision          string
	Namespaces        map[string]kubeindex.Snapshot
	Crashes           []kubechanges.CrashEvent
	PodSampledAt      time.Time
	DiscoveryPartial  []PartialFailure
	NamespaceProof    map[string]time.Time
	// Pending lists indexed resource IDs this generation has not listed yet,
	// and PendingDiscovery marks that the cluster's other API groups have not
	// been discovered yet. Both clear once the full set is published.
	Pending          []string `json:",omitempty"`
	PendingDiscovery bool     `json:",omitempty"`
	// FirstReadyAt is when this cluster first published a generation its health
	// report called ready. The cluster's inventory metadata is the authority; this
	// is the copy the report reads, carried forward on every publish and seeded
	// back after a restart, so a later syncing report is never mistaken for a
	// first boot.
	FirstReadyAt time.Time `json:",omitempty"`
	// PublishedUnder names, as a one-way digest, the credential whose
	// collection published this generation. The store is keyed by org and
	// cluster, so a generation another credential published is served only
	// after this credential's own restore proof (mayRestoreStored).
	PublishedUnder string `json:",omitempty"`
	// CaptureID names the newest capture prepared for saving to history, up
	// to this generation. The capture itself lives only in memory until its
	// save ends and is never stored with the generation; this small marker is.
	// A process that starts from a stored generation compares it with the
	// capture the history store saved last: when they differ, a prepared
	// capture never saved, and the next capture records the stretch as a gap.
	CaptureID string `json:",omitempty"`
	// CaptureRevision is the revision of the generation CaptureID was
	// prepared from. A generation published while that capture's save ran
	// holds changes no capture covers; a process that starts from such a
	// generation records that stretch as a gap even when the capture saved.
	CaptureRevision string `json:",omitempty"`
}

func cloneInventoryGeneration(generation inventoryGeneration) (inventoryGeneration, error) {
	raw, err := json.Marshal(generation)
	if err != nil {
		return inventoryGeneration{}, err
	}
	var copy inventoryGeneration
	err = json.Unmarshal(raw, &copy)
	copy.liveAuthorityOnly = generation.liveAuthorityOnly
	if generation.Discovery != nil {
		discovery := cloneDiscovery(*generation.Discovery)
		copy.Discovery = &discovery
	}
	return copy, err
}

type inventoryCache struct {
	mu               sync.RWMutex
	generation       inventoryGeneration
	cancel           context.CancelFunc
	done             chan struct{}
	failed           bool
	failedClass      string
	authorityFailure error
	// authorityBinding is the binding the committed generation was collected
	// or restored under; it decides whether that generation is the baseline
	// for telling a new denial from a steady capability gap.
	authorityBinding string
	// authorityQuestioned holds the kinds whose new denial waits for the
	// authority proof. Readers keep the committed generation with only these
	// kinds withheld; the next publication clears it.
	authorityQuestioned inventoryQuestionedKinds
	// keptStoredLogged is when the worker last logged keeping the stored
	// generation because the cluster could not answer its restore proof.
	keptStoredLogged time.Time
	authorityProof   inventoryAuthorityProofState
	// authorityChecks counts the authority checks collection has run, so a
	// steady permission gap can be shown never to trigger one.
	authorityChecks atomic.Int64
	// startedAt is when this process started collecting the scope, and
	// publishedSinceStart is set once a generation published after that
	// start is served, whoever published it. Until then a kind's
	// pre-restart observation time does not make the view stale; see
	// inventoryFreshFloor.
	startedAt           time.Time
	publishedSinceStart bool
	// proofStreaks counts, per kind, the reads in a row that ran the
	// authority proof, for the warning about a kind whose access keeps
	// changing.
	proofStreaks authorityProofStreaks
	started      bool
	namespaces   map[string]bool
	// namespacesSeeded is set once this process has probed the namespaces it
	// remembers, after the identity was found unable to list namespaces.
	namespacesSeeded bool
	// relist holds denied discovered APIs a live list has since read in full,
	// so the next cycle lists them again instead of waiting out their retry.
	relist map[string]bool
	// rechecked holds, per kind, the credential generation under which a
	// cluster-wide denial was asked again after a namespace read succeeded,
	// so a stable role is asked once rather than on every cycle.
	rechecked map[string]uint64
	// exclusionsChecked is set once configured exclusions were compared with
	// what the cluster serves.
	exclusionsChecked bool
	wake              chan struct{}
	scopePending      bool
	candidates        namespaceCandidateManifest
	progress          inventoryProgress
	// abandonedSave is the published capture whose history save the store
	// rejected for good. It is not retried; the next capture records the gap.
	abandonedSave string
	// historySave is the one capture whose history save failed and waits for
	// its retry. Collection never waits on it.
	historySave pendingHistorySave
	// refusal is the last capture refusal logged for this scope, so a lasting
	// condition is logged once rather than on every publish.
	refusal struct {
		mu     sync.Mutex
		logged string
	}
	// stored is what this replica knows of the stored copy of the scope: the
	// publish a new one is diffed against, and the generation a follower
	// applies the next changes to. Nil when nothing is known, as after a
	// publish that failed.
	stored *inventoryStoredState
}

func (service *Service) startInventory(parent context.Context) {
	if service == nil || service.client == nil || service.changes == nil {
		return
	}
	service.changes.mu.Lock()
	scope := service.indexScope()
	if service.changes.stopped[scope] {
		service.changes.mu.Unlock()
		return
	}
	cache := service.changes.inventories[scope]
	if cache != nil && cache.started {
		service.changes.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(service.identity.ctx, cancel)
	if cache == nil {
		cache = &inventoryCache{}
	}
	cache.done, cache.cancel, cache.started = make(chan struct{}), func() { stop(); cancel() }, true
	cache.mu.Lock()
	cache.startedAt, cache.publishedSinceStart = time.Now().UTC(), false
	cache.mu.Unlock()
	if cache.namespaces == nil {
		cache.namespaces = make(map[string]bool)
	}
	if cache.wake == nil {
		cache.wake = make(chan struct{}, 1)
	}
	namespace := service.client.namespace
	if namespace == "" {
		namespace = "default"
	}
	cache.namespaces[namespace] = true
	// Configured namespaces are read from the first sync on, so an identity
	// that may read only inside them never waits for a view to ask.
	for _, configured := range service.namespaces {
		cache.namespaces[configured] = true
	}
	service.changes.inventories[scope] = cache
	service.changes.mu.Unlock()
	safego.Go("kubernetes inventory", func() { service.runInventory(ctx, cache) })
}

// inheritInventory hands a successor epoch the committed inventory of the
// epoch it replaces; the caller checks first that the successor reads as the
// same identity (inheritsInventoryFrom). The successor shows what its
// predecessor showed at once and goes on collecting from it, instead of
// reporting a first sync. A history save the predecessor still
// had pending belongs to that epoch's writer and is not carried.
func (service *Service) inheritInventory(previous *Service) {
	if service == nil || previous == nil || service.changes == nil || previous.changes == nil {
		return
	}
	previous.changes.mu.Lock()
	caches := map[kubeindex.Scope]*inventoryCache{}
	for scope, cache := range previous.changes.inventories {
		if cache != nil && scope.ClusterID == previous.scope.ClusterID && scope.CredentialID == previous.scope.CredentialID {
			caches[scope] = cache
		}
	}
	previous.changes.mu.Unlock()
	for scope, cache := range caches {
		cache.mu.RLock()
		generation, failed := cache.generation, cache.failed
		authorityFailure, questioned := cache.authorityFailure, cache.authorityQuestioned
		cache.mu.RUnlock()
		// Only a generation the predecessor would serve as healthy is handed
		// over. A failed cycle, an unverified inventory authority or kinds
		// held back for an authority proof stay with that epoch; the
		// successor collects its own inventory instead of serving rows its
		// predecessor withheld.
		if len(generation.View.Kinds) == 0 || failed || authorityFailure != nil || !questioned.empty() {
			continue
		}
		generation.EvidenceBatch, generation.EvidenceScope, generation.EvidenceFailure = nil, storage.EvidenceScope{}, ""
		scope.CredentialID = service.scope.CredentialID
		service.changes.mu.Lock()
		if service.changes.inventories[scope] == nil {
			service.changes.inventories[scope] = &inventoryCache{generation: generation}
		}
		service.changes.mu.Unlock()
	}
}

func (service *Service) readInventory(ctx context.Context) (inventoryGeneration, error) {
	if pinned, ok := ctx.Value(inventoryReadContextKey{}).(inventoryGeneration); ok {
		if err := service.validateCredential(ctx); err != nil {
			return inventoryGeneration{}, err
		}
		return pinned, nil
	}
	if err := service.validateCredential(ctx); err != nil {
		return inventoryGeneration{}, err
	}
	service.changes.mu.Lock()
	cache := service.changes.inventories[service.indexScope()]
	provider := service.changes.provider
	// A scope whose worker runs is restored by that worker alone.
	caller := restoreByReader
	if cache != nil && cache.started {
		caller = restoreByCoveredOnly
	}
	service.changes.mu.Unlock()
	// fromCache answers from the worker's own generation when it holds one.
	fromCache := func() (inventoryGeneration, bool, error) {
		if cache == nil {
			return inventoryGeneration{}, false, nil
		}
		cache.mu.RLock()
		generation, failed, failedClass, authorityFailure := cache.generation, cache.failed, cache.failedClass, cache.authorityFailure
		questioned := cache.authorityQuestioned
		cache.mu.RUnlock()
		if authorityFailure != nil {
			return inventoryGeneration{}, true, authorityFailure
		}
		generation = questionInventoryKinds(generation, questioned)
		if len(generation.View.Kinds) > 0 {
			if failed {
				generation.View.Kinds = failedInventoryKinds(generation.View.Kinds, failedClass)
				generation.ResourceStatus = failedInventoryKinds(generation.ResourceStatus, failedClass)
				scopes := make(map[string]kubeindex.Snapshot, len(generation.Namespaces))
				for namespace, snapshot := range generation.Namespaces {
					snapshot.Kinds = failedInventoryKinds(snapshot.Kinds, failedClass)
					scopes[namespace] = snapshot
				}
				generation.Namespaces = scopes
				generation.Usage.Fresh, generation.Usage.Availability = false, "stale"
				generation.Usage.Partial = append(append([]PartialFailure(nil), generation.Usage.Partial...), PartialFailure{ResourceID: "kubernetes.inventory", Class: inventoryCycleClass(failedClass)})
			}
			return generation, true, nil
		}
		if failed {
			generation.View.Kinds = cycleFailureKinds(inventoryCycleClass(failedClass))
			return generation, true, nil
		}
		return inventoryGeneration{}, false, nil
	}
	if generation, answered, err := fromCache(); answered {
		return generation, err
	}
	if provider != nil {
		// Upgrade precedence is explicit; never combine generations from different
		// orgs or credential epochs.
		orgs := service.readOrgs
		if len(orgs) == 0 {
			orgs = []string{service.scope.OrgID}
		}
		for _, org := range orgs {
			scope := service.scope
			scope.OrgID = org
			// A page's read uses the store's history read pool, never the
			// connections saves and publications use, and overlapping page
			// reads of one cluster share one read.
			generation, _, err := readInventoryGenerationContext(storage.EvidenceReadContext(ctx), provider, scope, "")
			if err != nil {
				// The worker may have loaded its generation while the store
				// held this read; that one answers without the store.
				if current, answered, cacheErr := fromCache(); answered {
					return current, cacheErr
				}
				return inventoryGeneration{}, inventoryReadAnswer(err)
			}
			if !service.mayRestoreStored(generation) {
				continue
			}
			if len(generation.View.Kinds) > 0 {
				if err := service.validateCredential(ctx); err != nil {
					return inventoryGeneration{}, err
				}
				proofCtx, cancel := context.WithTimeout(ctx, service.readerProofWait())
				var err error
				if caller == restoreByCoveredOnly && service.inventoryRestore != nil && service.evidenceStore() != nil {
					err = service.inventoryRestore.awaitWorkerProof(proofCtx, generation.Revision, func() bool {
						cache.mu.RLock()
						defer cache.mu.RUnlock()
						return len(cache.generation.View.Kinds) > 0
					})
				} else {
					err = service.authorizeRestore(proofCtx, generation, caller)
				}
				cancel()
				if errors.Is(err, errWorkerPublished) {
					if current, answered, err := fromCache(); answered {
						return current, err
					}
					return inventoryGeneration{}, restoreCheckPending{restoreProofUnanswered{ErrInventoryNotReady}}
				}
				if err != nil && caller == restoreByCoveredOnly && storedGenerationSuperseded(err) {
					// The stored generation is never served to this identity,
					// and the worker is collecting the cluster afresh: until
					// its first cycle ends the answer is the cache's own,
					// which says syncing, not a refusal of data nobody asked
					// to serve.
					break
				}
				if restoreCheckUnfinished(err) {
					return inventoryGeneration{}, restoreCheckPending{err}
				}
				if restoreCheckOutOfTime(err) {
					// The check spent its time or budget before the cluster
					// answered it: a cluster fault, answered as the cluster not
					// responding, never as this read's own budget.
					return inventoryGeneration{}, restoreCheckTimedOut{err}
				}
				if err != nil {
					return inventoryGeneration{}, err
				}
				// The worker may have published its own generation while this
				// proof ran; that one is current, so it is the answer.
				if current, answered, err := fromCache(); answered {
					return current, err
				}
				return generation, nil
			}
		}
	}
	if publishedOnly, _ := ctx.Value(cachedCaptureContextKey{}).(bool); publishedOnly {
		if cache == nil {
			return inventoryGeneration{}, nil
		}
		cache.mu.RLock()
		generation := cache.generation
		cache.mu.RUnlock()
		return generation, nil
	}
	return service.collectingGeneration(cache), nil
}

// collectingGeneration is the generation this process is collecting: the
// worker's own, or the index's while the worker holds no kinds yet.
func (service *Service) collectingGeneration(cache *inventoryCache) inventoryGeneration {
	if cache == nil {
		if service.indexes != nil {
			index, err := service.indexes.ForScope(service.indexScope())
			if err == nil {
				return inventoryGeneration{View: index.Snapshot()}
			}
		}
		return inventoryGeneration{}
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	generation := cache.generation
	if len(generation.View.Kinds) == 0 && service.indexes != nil {
		index, err := service.indexes.ForScope(service.indexScope())
		if err == nil {
			generation.View = index.Snapshot()
		}
	}
	return generation
}

// storedGenerationSuperseded reports a stored generation the worker refused
// to restore for a reason that makes it collect the cluster again: the current
// identity may not read the cluster's identity, or the generation carries no
// cluster identity to prove at all.
func storedGenerationSuperseded(err error) bool {
	var payload inventoryPayloadError
	return errors.As(err, &payload) && (errors.Is(err, ErrForbidden) || errors.Is(err, errStoredGenerationUnbound))
}

// readerProofWait bounds a read's own proof of a stored generation, which runs
// only for a scope without a worker, so a cluster that does not answer fails
// the read within seconds instead of holding it for a whole proof budget.
const readerProofWait = 3 * time.Second

func (service *Service) readerProofWait() time.Duration {
	if service.readerProofTime > 0 {
		return service.readerProofTime
	}
	return readerProofWait
}

// failedInventoryKinds reports that a cycle failed before these kinds could be
// relisted. The class comes from the cycle's own failure, so the answer is as
// specific as the reason we have. The cycle mark keeps a whole-cluster failure a
// fault: a connector that could not read anything has no per-kind capability gap
// to report, and calling it one would leave a dead credential looking healthy.
func failedInventoryKinds(kinds map[string]kubeindex.KindStatus, class string) map[string]kubeindex.KindStatus {
	result := make(map[string]kubeindex.KindStatus, len(kinds))
	for kind, state := range kinds {
		state.State, state.Partial, state.CycleFailure = "error", true, true
		if state.Error == "" || class == "forbidden" || class == "unauthorized" {
			state.Error = inventoryCycleClass(class)
		}
		result[kind] = state
	}
	return result
}

// cycleFailureKinds marks every known kind as belonging to a cycle that failed as
// a whole. A connector that read nothing has no per-kind capability gap to
// report, so the cycle mark keeps each kind a fault rather than a permission
// limit, and the class comes from the failure that stopped the cycle.
func cycleFailureKinds(class string) map[string]kubeindex.KindStatus {
	kinds := make(map[string]kubeindex.KindStatus, len(indexedResourceIDs))
	for kind := range indexedResourceIDs {
		kinds[kind] = kubeindex.KindStatus{State: "error", Partial: true, Error: class, CycleFailure: true}
	}
	return kinds
}

// inventoryCycleClass keeps a cycle failure inside the known failure classes.
func inventoryCycleClass(class string) string {
	switch class {
	case "":
		return "unavailable"
	case "record_rejected", "record_limit", "incomplete_pages", "commit_conflict", "forbidden", "unauthorized", "timeout", "throttled", "unavailable", classInternalError, "budget_exhausted", "unsupported", "syncing", "namespace_scope", "proof_unreachable", "proof_unavailable", "proof_host_not_allowed", "token_endpoint_unreachable",
		// A cycle that read the cluster but could not save or load its
		// snapshot names the store, never a failed cluster read.
		"storage_unavailable", "storage_rejected":
		return class
	default:
		return "unavailable"
	}
}

// CachedIndexSnapshot reads a generation only. Collection is never charged to, or
// awaited by, the UI request.
func (service *Service) CachedIndexSnapshot(ctx context.Context, kinds ...string) (kubeindex.Snapshot, kubeindex.Status, error) {
	return service.CachedNamespaceSnapshot(ctx, "", kinds...)
}

func (service *Service) CachedNamespaceSnapshot(ctx context.Context, namespace string, kinds ...string) (kubeindex.Snapshot, kubeindex.Status, error) {
	if namespace != "" {
		service.queueInventoryNamespaceContext(ctx, namespace)
	}
	for _, kind := range kinds {
		if indexedResourceIDs[kind] == "" {
			return kubeindex.Snapshot{}, kubeindex.Status{}, ErrInvalidArguments
		}
	}
	generation, err := service.readInventory(ctx)
	if err != nil {
		return kubeindex.Snapshot{}, kubeindex.Status{}, err
	}
	if scoped, exists := generation.Namespaces[namespace]; namespace != "" && exists {
		states := make(map[string]kubeindex.KindStatus, len(generation.View.Kinds))
		scopedKinds := make(map[string]bool, len(scoped.Kinds))
		for kind, state := range generation.View.Kinds {
			states[kind] = state
		}
		for kind, state := range scoped.Kinds {
			global := states[kind]
			// Namespace authority can replace a global permission limitation,
			// not a newer transient observation or a whole-cycle auth failure.
			// A newer scoped failure is authoritative too; never hide a denial.
			authFailure := global.CycleFailure && (global.Error == "forbidden" || global.Error == "unauthorized")
			if !authFailure && (global.Error == "forbidden" || global.Error == "namespace_scope" || inventoryObservationAt(state).After(inventoryObservationAt(global))) {
				states[kind] = state
				scopedKinds[kind] = true
			}
		}
		records := make([]kubeindex.Record, 0)
		for _, record := range generation.View.Records {
			if record.Namespace == "" || record.Namespace == namespace && !scopedKinds[record.Kind] {
				records = append(records, record)
			}
		}
		byUID := make(map[string]bool, len(records))
		for _, record := range records {
			byUID[record.UID] = true
		}
		for _, record := range scoped.Records {
			if !scopedKinds[record.Kind] || record.Namespace != namespace {
				// Choose one committed source per kind, never their union. A
				// complete replacement (global or scoped) includes real deletions;
				// records from an older fallback must not resurrect removed rows.
				continue
			}
			if !byUID[record.UID] {
				records = append(records, record)
			}
		}
		generation.View = kubeindex.Snapshot{Records: records, Kinds: states}
	}
	observed, forbidden, unauthorized := false, false, false
	cycleForbidden, cycleUnauthorized := false, false
	for _, state := range generation.View.Kinds {
		observed = observed || !state.ObservedAt.IsZero()
	}
	for _, kind := range kinds {
		state := generation.View.Kinds[kind]
		observed = observed || !state.ObservedAt.IsZero()
		forbidden = forbidden || state.Error == "forbidden"
		unauthorized = unauthorized || state.Error == "unauthorized"
		cycleForbidden = cycleForbidden || state.CycleFailure && state.Error == "forbidden"
		cycleUnauthorized = cycleUnauthorized || state.CycleFailure && state.Error == "unauthorized"
	}
	if cycleUnauthorized {
		return kubeindex.Snapshot{}, kubeindex.Status{}, ErrUnauthorized
	}
	if cycleForbidden {
		return kubeindex.Snapshot{}, kubeindex.Status{}, ErrForbidden
	}
	firstReady, firstReadyErr := time.Time{}, error(nil)
	if !observed {
		firstReady, firstReadyErr = service.recordedFirstReadyAtContext(ctx)
	}
	if firstReadyErr != nil {
		// Whether this cluster was ever ready decides the answer below, and
		// the store did not say: the read fails for the store.
		return kubeindex.Snapshot{}, kubeindex.Status{}, firstReadyErr
	}
	if !observed && !firstReady.IsZero() {
		if unauthorized {
			return kubeindex.Snapshot{}, kubeindex.Status{}, ErrUnauthorized
		}
		if forbidden {
			return kubeindex.Snapshot{}, kubeindex.Status{}, ErrForbidden
		}
		return kubeindex.Snapshot{}, kubeindex.Status{}, ErrInventoryNotReady
	}
	pending := generation.pendingResources(kinds)
	if len(pending) > 0 {
		// A kind the published generation has not listed yet is loading, never
		// empty: report it as pending so views neither show zero nor complete.
		states := make(map[string]kubeindex.KindStatus)
		for kind, state := range generation.View.Kinds {
			states[kind] = state
		}
		for _, kind := range kinds {
			if _, listed := states[kind]; !listed && containsString(pending, indexedResourceIDs[kind]) {
				// A loading kind carries no partial flag: the state already says it
				// is not complete, and a consumer that checks partial first would
				// read "failed" where the truth is "loading".
				states[kind] = kubeindex.KindStatus{State: "pending"}
			}
		}
		generation.View.Kinds = states
	}
	status := scopedIndexStatus(kubeindex.Status{Kinds: generation.View.Kinds}, kinds)
	status.Pending, status.PendingKinds = pending, generation.pendingKinds()
	// Kinds still loading do not hide the age of the listed ones: when the only
	// non-ready kinds are pending, an aged listed kind still makes the view
	// stale, reported together with sync.pending.
	onlyPending := true
	for _, state := range status.Kinds {
		if state.State != "pending" && (state.State != "ready" || state.Partial) {
			onlyPending = false
		}
	}
	if status.State == "ready" || status.State == "partial" && onlyPending {
		floor := service.inventoryFreshFloor()
		for kind, state := range status.Kinds {
			if state.State == "ready" && !state.ObservedAt.IsZero() && syncKindStale(kind, state, floor) {
				status.State, status.Partial = "stale", true
			}
		}
	}
	if status.State == "warming" {
		status.State, status.Partial = "syncing", false
		status.Progress = service.coldSyncProgress()
	}
	requested := make(map[string]bool, len(kinds))
	for _, kind := range kinds {
		requested[kind] = true
	}
	records := make([]kubeindex.Record, 0)
	for _, record := range generation.View.Records {
		state := generation.View.Kinds[record.Kind]
		if requested[record.Kind] && state.Error != "forbidden" && state.Error != "unauthorized" {
			records = append(records, record)
		}
	}
	generation.View.Records = records
	return generation.View, status, nil
}

// inventoryObservationAt orders authority observations, including failed LISTs
// that retain the last successful ObservedAt and its committed records.
func inventoryObservationAt(state kubeindex.KindStatus) time.Time {
	at := state.ObservedAt
	if state.LastAttemptAt.After(at) {
		at = state.LastAttemptAt
	}
	if state.FailingSince.After(at) {
		at = state.FailingSince
	}
	return at
}

// pendingKinds counts the resource types a published generation still lacks.
func (generation inventoryGeneration) pendingKinds() int {
	if len(generation.View.Kinds) == 0 {
		return 0
	}
	return len(generation.Pending)
}

// pendingResources returns the requested kinds' resource IDs that a published
// generation has not listed yet.
func (generation inventoryGeneration) pendingResources(kinds []string) []string {
	if generation.pendingKinds() == 0 {
		return nil
	}
	var pending []string
	for _, kind := range kinds {
		id := indexedResourceIDs[kind]
		if _, listed := generation.View.Kinds[kind]; !listed && containsString(generation.Pending, id) && !containsString(pending, id) {
			pending = append(pending, id)
		}
	}
	return pending
}

// inventoryFreshFloor is the earliest observation time the stale rule uses
// for this scope. After a restart the served generation is the stored one,
// whose observation times predate the restart. Until a generation published
// after this process started is served (its own, or the lease holder's),
// ages are counted from when it started, so a restart alone, or waiting out
// a crashed process's lease, does not read as stale. An observation already
// stale when the process started is not covered (see restartAge). A failing cycle is
// reported as a failure meanwhile. The grace is bounded: the start time ages
// like any observation, and the stale limit is longer than the worst-case
// lease takeover (inventoryTakeoverBound). It is zero once a new generation
// is served, and for a scope this process does not collect.
func (service *Service) inventoryFreshFloor() time.Time {
	if service == nil || service.changes == nil {
		return time.Time{}
	}
	service.changes.mu.Lock()
	cache := service.changes.inventories[service.indexScope()]
	service.changes.mu.Unlock()
	if cache == nil {
		return time.Time{}
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if cache.publishedSinceStart {
		return time.Time{}
	}
	return cache.startedAt
}

func (service *Service) runInventory(ctx context.Context, cache *inventoryCache) {
	defer close(cache.done)
	defer cache.cancel()
	service.inventoryWorker(ctx, cache)
}

func (service *Service) collectInventoryUsage(ctx context.Context, previous Usage) Usage {
	result := previous
	result.Partial = nil
	result.Omitted = nil
	result.ObservedAt = time.Now().UTC()
	discovery, discovered := ctx.Value(inventoryDiscoveryContextKey{}).(Discovery)
	available := map[string]bool{}
	for _, definition := range discovery.Resources {
		available[definition.ID] = definition.Available
	}
	for _, source := range []struct{ resource, kind string }{{"nodes", "Node"}, {"pods", "Pod"}} {
		id := "metrics.k8s.io~v1beta1~" + source.resource
		if discovered && !available[id] {
			result.Omitted = appendUnique(result.Omitted, id)
			if source.kind == "Pod" {
				result.PodMetrics.Availability, result.PodMetrics.Fresh, result.PodMetrics.Complete = "unavailable", false, false
			} else {
				result.NodeMetrics.Availability, result.NodeMetrics.Fresh, result.NodeMetrics.Complete = "unavailable", false, false
			}
			continue
		}
		var samples []ResourceUsage
		seenSamples := map[string]bool{}
		token := ""
		pageLimit := kubernetesIndexPageSize
		seen := map[string]bool{}
		var loadErr error
		for {
			query := url.Values{"limit": {strconv.Itoa(pageLimit)}}
			if token != "" {
				query.Set("continue", token)
			}
			var page struct {
				Items    []map[string]any `json:"items"`
				Metadata struct {
					Continue string `json:"continue"`
				} `json:"metadata"`
			}
			pageCtx := context.WithValue(ctx, operationBudgetKey{}, (*operationBudget)(nil))
			loadErr = service.inventoryListRead(pageCtx, "/apis/metrics.k8s.io/v1beta1/"+source.resource+"?"+query.Encode(), &page, false)
			if source.kind == "Pod" && errors.Is(loadErr, ErrForbidden) {
				namespaces, _ := ctx.Value(inventoryNamespacesContextKey{}).([]string)
				readable := false
				for _, ns := range namespaces {
					items, err := service.loadAdditionalInventory(ctx, ResourceDefinition{ID: "metrics.k8s.io~v1beta1~pods", Kind: "PodMetrics", Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods", Namespaced: true}, ns)
					if err != nil {
						continue
					}
					readable = true
					for _, item := range items {
						if !item.metricsValid {
							loadErr = ErrInvalidArguments
							readable = false
							break
						}
						sample := ResourceUsage{Kind: "Pod", Namespace: item.Namespace, Name: item.Name, CPU: summaryString(item.Summary, "usage_cpu"), Memory: summaryString(item.Summary, "usage_memory"), Window: summaryString(item.Summary, "window")}
						sample.Timestamp, _ = time.Parse(time.RFC3339Nano, summaryString(item.Summary, "timestamp"))
						samples = append(samples, sample)
					}
				}
				if readable {
					loadErr = nil
					result.Partial = append(result.Partial, PartialFailure{ResourceID: "metrics.k8s.io~v1beta1~pods", Class: "namespace_scope"})
				}
			}
			if loadErr != nil {
				if errors.Is(loadErr, ErrResponseTooLarge) && pageLimit > minimumPageSize {
					pageLimit = max(minimumPageSize, pageLimit/2)
					continue
				}
				break
			}
			for _, raw := range page.Items {
				resource := service.projectResource(ResourceDefinition{ID: "metrics.k8s.io~v1beta1~" + source.resource, Kind: source.kind + "Metrics", Group: "metrics.k8s.io", Version: "v1beta1"}, raw)
				sample := ResourceUsage{Kind: source.kind, Namespace: resource.Namespace, Name: resource.Name, CPU: summaryString(resource.Summary, "usage_cpu"), Memory: summaryString(resource.Summary, "usage_memory"), Window: summaryString(resource.Summary, "window")}
				sample.Timestamp, _ = time.Parse(time.RFC3339Nano, summaryString(resource.Summary, "timestamp"))
				key := sample.Namespace + "\x00" + sample.Name
				if seenSamples[key] {
					loadErr = ErrIncompleteInventory
					break
				}
				seenSamples[key] = true
				samples = append(samples, sample)
				if !resource.metricsValid {
					loadErr = ErrInvalidArguments
					break
				}
			}
			if loadErr != nil || page.Metadata.Continue == "" {
				break
			}
			token = page.Metadata.Continue
			if len(token) > 4096 || seen[token] {
				loadErr = ErrInvalidArguments
				break
			}
			seen[token] = true
		}
		if loadErr != nil {
			result.Partial = append(result.Partial, PartialFailure{ResourceID: "metrics.k8s.io~v1beta1~" + source.resource, Class: errorClass(loadErr)})
			if source.kind == "Pod" {
				if !previous.PodMetrics.Complete && previous.PodMetrics.Total == 0 && len(samples) > 0 {
					result.Pods = samples
					result.PodMetrics = summarizeMetricsSource(samples, result.ObservedAt)
				}
				result.PodMetrics.Fresh, result.PodMetrics.Complete = false, false
				result.PodMetrics.Availability = "partial"
			} else {
				if !previous.NodeMetrics.Complete && previous.NodeMetrics.Total == 0 && len(samples) > 0 {
					result.Nodes = samples
					result.NodeMetrics = summarizeMetricsSource(samples, result.ObservedAt)
				}
				result.NodeMetrics.Fresh, result.NodeMetrics.Complete = false, false
				result.NodeMetrics.Availability = "partial"
			}
			continue
		}
		status := summarizeMetricsSource(samples, result.ObservedAt)
		status.Complete = true
		if source.kind == "Pod" {
			result.Pods, result.PodMetrics = samples, status
		} else {
			result.Nodes, result.NodeMetrics = samples, status
		}
	}
	result.Availability, result.Fresh = "available", true
	if len(result.Partial) > 0 {
		result.Availability, result.Fresh = "partial", false
	} else if result.PodMetrics.Total > 0 && !result.PodMetrics.Fresh || result.NodeMetrics.Total > 0 && !result.NodeMetrics.Fresh {
		result.Availability, result.Fresh = "stale", false
	}
	if len(result.Pods)+len(result.Nodes) == 0 {
		result.Availability, result.Fresh = "unavailable", false
	}
	return result
}

func (service *Service) inventoryRead(ctx context.Context, path string, value any, metadata bool) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		pageContext := context.WithValue(ctx, operationBudgetKey{}, (*operationBudget)(nil))
		if metadata {
			err = service.client.GetMetadataJSON(pageContext, path, value)
		} else {
			err = service.client.GetJSON(pageContext, path, value)
		}
		var invalid *inventoryListValidationError
		if errors.As(err, &invalid) {
			return err
		}
		if err == nil || !DiagnoseError(err).Retryable || errors.Is(err, ErrResponseTooLarge) || attempt == 2 {
			return err
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			// This pause is Versus's own retry pacing, not a wait the API
			// server asked for: a deadline here is not a Kubernetes timeout,
			// unless the attempt before it already was one.
			if isKubernetesTimeout(err) {
				return err
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
	return err
}

type NamespacePage struct {
	Items   []string         `json:"items"`
	Sync    SyncStatus       `json:"sync"`
	Partial []PartialFailure `json:"partial_failures,omitempty"`
}

func (service *Service) Namespaces(ctx context.Context, hints ...string) (NamespacePage, error) {
	hintStates := make(map[string]string)
	for _, hint := range hints {
		if hint == "" {
			continue
		}
		if !safeSegment(hint) || len(hint) > 63 {
			return NamespacePage{}, ErrInvalidArguments
		}
		hintStates[hint] = service.queueInventoryNamespaceContext(ctx, hint)
	}
	view, status, err := service.CachedIndexSnapshot(ctx, "Namespace")
	result := NamespacePage{Items: []string{}, Sync: SyncStatus{State: status.State, Partial: status.Partial, AgeSeconds: status.AgeSeconds, Progress: status.Progress, Pending: status.Pending, PendingKinds: status.PendingKinds}}
	if err != nil {
		return result, err
	}
	state := view.Kinds["Namespace"]
	if state.Error != "" {
		result.Partial = append(result.Partial, PartialFailure{ResourceID: indexedResourceIDs["Namespace"], Class: state.Error})
	}
	if state.Error != "forbidden" && state.Error != "unauthorized" {
		for _, record := range view.Records {
			if record.Kind == "Namespace" {
				result.Items = append(result.Items, record.Name)
			}
		}
	}
	generation, readErr := service.readInventory(ctx)
	if readErr != nil {
		return result, readErr
	}
	for _, hint := range hints {
		if hint != "" {
			if class := hintStates[hint]; class != "" && class != "namespace_hint_pending" {
				result.Sync.State, result.Sync.Partial = "partial", true
				result.Partial = append(result.Partial, PartialFailure{ResourceID: indexedResourceIDs["Namespace"], Scope: hint, Class: class})
			} else if _, observed := generation.Namespaces[hint]; !observed && hintStates[hint] == "namespace_hint_pending" {
				result.Sync.State, result.Sync.Partial = "syncing", false
			}
		}
	}
	seen := map[string]bool{}
	for _, ns := range result.Items {
		seen[ns] = true
	}
	for ns, at := range generation.NamespaceProof {
		if time.Since(at) <= namespaceObservationTTL && !seen[ns] {
			result.Items = append(result.Items, ns)
			seen[ns] = true
		}
	}
	for ns, scoped := range generation.Namespaces {
		for _, state := range scoped.Kinds {
			if !state.ObservedAt.IsZero() && state.Error != "forbidden" && state.Error != "unauthorized" && !seen[ns] {
				result.Items, seen[ns] = append(result.Items, ns), true
				break
			}
		}
	}
	sort.Strings(result.Items)
	return result, nil
}

func indexedKind(resourceID string) string {
	for kind, id := range indexedResourceIDs {
		if id == resourceID {
			return kind
		}
	}
	return ""
}

func (service *Service) cachedList(ctx context.Context, options ListOptions) (ResourcePage, error) {
	kind := indexedKind(options.ResourceID)
	if kind == "" || options.Namespace != "" && !safeSegment(options.Namespace) {
		return ResourcePage{}, ErrInvalidArguments
	}
	view, status, err := service.CachedNamespaceSnapshot(ctx, options.Namespace, kind)
	result := ResourcePage{Items: []ProjectedResource{}, Sync: SyncStatus{State: status.State, Partial: status.Partial, AgeSeconds: status.AgeSeconds, Progress: status.Progress, Pending: status.Pending, PendingKinds: status.PendingKinds}}
	if err != nil {
		return result, err
	}
	state := status.Kinds[kind]
	if state.Error != "" {
		result.Partial = append(result.Partial, PartialFailure{ResourceID: options.ResourceID, Class: state.Error})
	}
	if state.Error == "forbidden" || state.Error == "unauthorized" {
		return result, nil
	}
	for _, record := range view.Records {
		if record.Kind == kind && (options.Namespace == "" || record.Namespace == options.Namespace) {
			result.Items = append(result.Items, projectedWorkloadIndexRecord(record))
		}
	}
	sort.Slice(result.Items, func(i, j int) bool {
		if result.Items[i].Namespace != result.Items[j].Namespace {
			return result.Items[i].Namespace < result.Items[j].Namespace
		}
		return result.Items[i].Name < result.Items[j].Name
	})
	return result, nil
}

// relistRequested reports whether a live list asked for id to be listed again.
func (cache *inventoryCache) relistRequested(id string) bool {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return cache.relist[id]
}

// takeRelist reports and clears a live list's request to list id again.
func (cache *inventoryCache) takeRelist(id string) bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	requested := cache.relist[id]
	delete(cache.relist, id)
	return requested
}

// noteLiveListRead records that a cluster-wide live list of a discovered API
// succeeded. When the published inventory still calls that API denied, the
// grant has changed: the worker is woken to list it again now rather than
// after its retry, so the coverage report agrees with the page that listed it.
func (service *Service) noteLiveListRead(id string) {
	if service == nil || service.changes == nil || indexedKind(id) != "" {
		return
	}
	service.changes.mu.Lock()
	cache := service.changes.inventories[service.indexScope()]
	service.changes.mu.Unlock()
	if cache == nil {
		return
	}
	cache.mu.Lock()
	state, known := cache.generation.ResourceStatus[id]
	denied := known && state.Error == "forbidden"
	if denied && len(cache.relist) < 256 {
		if cache.relist == nil {
			cache.relist = map[string]bool{}
		}
		cache.relist[id] = true
	}
	cache.mu.Unlock()
	if denied {
		select {
		case cache.wake <- struct{}{}:
		default:
		}
	}
}
