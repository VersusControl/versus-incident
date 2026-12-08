package kubernetes

import (
	"context"
	"sync"
	"time"

	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

type Change = kubechanges.Change
type ChangeFieldChange = kubechanges.FieldChange
type ChangeType = kubechanges.Type
type ChangeQuery = kubechanges.Query

type ChangePage struct {
	Authority string `json:"authority,omitempty"`
	// History is "off_namespace_access" when the connector identity reads only
	// inside namespaces: no history is kept for it, so the page is empty by
	// design and retrying cannot fill it.
	History     string            `json:"history,omitempty"`
	CountCapped bool              `json:"count_capped,omitempty"`
	Items       []Change          `json:"items"`
	Next        string            `json:"next,omitempty"`
	Truncated   bool              `json:"truncated"`
	Partial     []PartialFailure  `json:"partial_failures,omitempty"`
	Gaps        []kubechanges.Gap `json:"gaps"`
	Sync        SyncStatus        `json:"sync"`
	Capture     *CaptureStatus    `json:"capture,omitempty"`
	// Total is the first page's bounded count; CountCapped marks it as a lower
	// bound. A non-zero Limit marks Total as present, except on a page with
	// CountUnknown: a cursor page is not recounted, so it carries no Total and
	// the client keeps the first page's.
	Total        int  `json:"total,omitempty"`
	Limit        int  `json:"limit,omitempty"`
	CountUnknown bool `json:"count_unknown,omitempty"`
	// Buckets counts the window's changes in changeBuckets equal intervals,
	// oldest first, on a first page read from saved history: entry i covers
	// [BucketsSince + i*BucketSeconds, BucketsSince + (i+1)*BucketSeconds).
	// They come from the same capped count as Total. A null entry was not
	// counted in full (it lies beyond the count's cap) and is never a zero;
	// BucketsCapped is set when any entry is null.
	Buckets       []*int     `json:"buckets,omitempty"`
	BucketsSince  *time.Time `json:"buckets_since,omitempty"`
	BucketSeconds int        `json:"bucket_seconds,omitempty"`
	BucketsCapped bool       `json:"buckets_capped,omitempty"`
	// Revision and EvidenceSequence are the history generation the page was
	// read at: the pair the commit stream's committed event carries. Zero
	// when unknown.
	Revision         uint64 `json:"revision,omitempty"`
	EvidenceSequence uint64 `json:"evidence_sequence,omitempty"`
	// resume holds, per item, the cursor that continues the list after it.
	resume []string
}

// clone copies the page's lists, so a kept page is never changed through
// the copy a caller holds.
func (page ChangePage) clone() ChangePage {
	page.Items = append([]Change{}, page.Items...)
	page.Buckets = append([]*int(nil), page.Buckets...)
	page.Gaps = append([]kubechanges.Gap{}, page.Gaps...)
	page.Partial = append([]PartialFailure(nil), page.Partial...)
	page.resume = append([]string(nil), page.resume...)
	return page
}

// ResumeAfter returns the cursor that continues this list after the first
// shown items of this page, for a caller that showed fewer items than the page
// holds. It is the page's own next cursor when every item was shown, and empty
// when the list cannot be resumed mid-page.
func (page ChangePage) ResumeAfter(shown int) string {
	switch {
	case shown == len(page.Items):
		return page.Next
	case shown < 1 || shown > len(page.resume):
		return ""
	default:
		return page.resume[shown-1]
	}
}

type changeStoreState struct {
	historyDenials    map[string]map[string]storage.EvidenceAuthority
	commitSubscribers map[string]map[chan struct{}]struct{}
	timelines         map[string]*timelineSnapshot
	timelineManifests map[string]timelineManifest
	inventories       map[kubeindex.Scope]*inventoryCache
	issueAlerts       map[kubeindex.Scope]*issueAlertWindow
	mu                sync.Mutex
	provider          storage.Provider
	evidenceEnabled   bool
	stores            map[kubeindex.Scope]*kubechanges.Store
	captureLocks      map[kubeindex.Scope]*sync.Mutex
	refreshes         map[indexRefreshKey]*indexRefreshCall
	fallbacks         map[kubeindex.Scope]map[*indexRefreshCall]struct{}
	stopped           map[kubeindex.Scope]bool
	captures          map[kubeindex.Scope]*captureLoop
	lifecycle         context.Context
	firstSeen         map[kubeindex.Scope]map[string]time.Time
	// settledBreaks holds, per scope, the broken roots whose break logs are
	// captured, so an unchanged break is not resolved again every cycle.
	settledBreaks map[kubeindex.Scope]map[string]settledBreak
	journalFailed map[kubeindex.Scope]bool
	logActive     map[kubeindex.Scope]bool
	logDone       map[kubeindex.Scope]chan struct{}
	logCancel     map[kubeindex.Scope]context.CancelFunc
	// answers keeps recent history answers, each served again only while
	// the history it was read from is unchanged.
	answers *historyAnswers
	// issueSets holds, per scope, the broken-issue set of the newest
	// inventory generation: one set per scope, replaced, never appended.
	issueSets map[kubeindex.Scope]*issueSet
}

type indexRefreshKey struct {
	scope      kubeindex.Scope
	background bool
	cached     bool
}

type indexRefreshCall struct {
	done      chan struct{}
	requested map[string]struct{}
	ctx       context.Context
	cancel    context.CancelFunc
}

func newChangeStoreState() *changeStoreState {
	return &changeStoreState{
		timelines:         make(map[string]*timelineSnapshot),
		timelineManifests: make(map[string]timelineManifest),
		inventories:       make(map[kubeindex.Scope]*inventoryCache),
		stores:            make(map[kubeindex.Scope]*kubechanges.Store),
		captureLocks:      make(map[kubeindex.Scope]*sync.Mutex),
		refreshes:         make(map[indexRefreshKey]*indexRefreshCall),
		fallbacks:         make(map[kubeindex.Scope]map[*indexRefreshCall]struct{}),
		stopped:           make(map[kubeindex.Scope]bool),
		captures:          make(map[kubeindex.Scope]*captureLoop),
		firstSeen:         map[kubeindex.Scope]map[string]time.Time{},
		settledBreaks:     map[kubeindex.Scope]map[string]settledBreak{},
		journalFailed:     map[kubeindex.Scope]bool{},
		logActive:         map[kubeindex.Scope]bool{},
		logDone:           map[kubeindex.Scope]chan struct{}{},
		logCancel:         map[kubeindex.Scope]context.CancelFunc{},
		answers:           &historyAnswers{},
		issueSets:         map[kubeindex.Scope]*issueSet{},
	}
}

// SetChangeStorage installs the shared persistence provider for scoped timelines.
// The provider is installed behind the store boundary, so every store call this
// package makes has its failures named for the store.
func (service *Service) SetChangeStorage(provider storage.Provider) {
	if service == nil || service.changes == nil {
		return
	}
	service.changes.mu.Lock()
	if service.changes.provider == provider || unwrapStore(service.changes.provider) == provider && provider != nil {
		service.changes.mu.Unlock()
		return
	}
	service.changes.provider = wrapStore(provider)
	service.inventoryRestore.reset()
	service.changes.stores = make(map[kubeindex.Scope]*kubechanges.Store)
	service.changes.captureLocks = make(map[kubeindex.Scope]*sync.Mutex)
	service.changes.journalFailed = make(map[kubeindex.Scope]bool)
	// Answers read from the previous store are never served from the new one.
	service.changes.answers = &historyAnswers{}
	service.changes.mu.Unlock()
}

func (state *changeStoreState) captureLock(scope kubeindex.Scope) *sync.Mutex {
	state.mu.Lock()
	defer state.mu.Unlock()
	lock := state.captureLocks[scope]
	if lock == nil {
		lock = &sync.Mutex{}
		state.captureLocks[scope] = lock
	}
	return lock
}

// authorizeStoredRead holds a read of stored cluster data (saved history, or
// the stored summary a replica serves) to the authority live reads establish,
// without reading the cluster itself: stored reads stay answerable from the
// store alone. On a replica that collects the cluster nothing is served
// while its collection holds no checked generation, and nothing once the
// latest whole-cluster workload authority
// decision, the one every issue read makes at most a proof interval apart,
// refused the identity: a revoked identity is refused at its next read,
// whatever stored, kept or counted answer exists.
func (service *Service) authorizeStoredRead(ctx context.Context) error {
	if service == nil || service.client == nil {
		return nil
	}
	service.changes.mu.Lock()
	cache := service.changes.inventories[service.indexScope()]
	collecting := cache != nil && cache.started && !service.changes.stopped[service.indexScope()]
	service.changes.mu.Unlock()
	if collecting {
		// Only the collection's own state is consulted: the stored inventory
		// is never loaded for a history read, so reads polled while the
		// collection restores or recovers add no load to the store it
		// restores from.
		cache.mu.RLock()
		failure, held := cache.authorityFailure, len(cache.generation.View.Kinds) > 0
		cache.mu.RUnlock()
		if failure != nil {
			return failure
		}
		if !held {
			// The collection holds no generation yet. When a stored one
			// waits for its restore check, nothing stored is served; the
			// stored head alone says so, never the stored objects.
			if pending, err := service.storedInventoryUnchecked(ctx); err != nil || pending {
				if err != nil {
					return err
				}
				return restoreCheckPending{restoreProofUnanswered{ErrInventoryNotReady}}
			}
		}
	}
	return service.storedReadRefusal()
}

// storedInventoryUnchecked reports whether the store holds a published
// inventory generation whose restore check under the serving credential has
// not passed. It reads stored heads only, of every org the service reads, in
// the order a restore reads them (the licensed org, then the default one):
// the first org that holds a head decides, as it decides which generation a
// restore proves.
func (service *Service) storedInventoryUnchecked(ctx context.Context) (bool, error) {
	service.changes.mu.Lock()
	provider := service.changes.provider
	service.changes.mu.Unlock()
	store := inventoryStoreOf(provider)
	if store == nil {
		return false, nil
	}
	orgs := service.readOrgs
	if len(orgs) == 0 {
		orgs = []string{service.scope.OrgID}
	}
	for _, org := range orgs {
		scope := service.scope
		scope.OrgID = org
		head, found, err := store.KubernetesInventoryHead(storage.EvidenceReadContext(ctx), storedInventoryScope(scope))
		if err != nil {
			return false, inventoryReadAnswer(inventoryStoreReadError{err})
		}
		if !found || head.Revision == "" {
			continue
		}
		return service.inventoryRestore == nil || !service.inventoryRestore.covers(head.Revision), nil
	}
	return false, nil
}

func (service *Service) changeStore() *kubechanges.Store {
	if service == nil || service.changes == nil {
		return nil
	}
	scope := kubeindex.Scope{OrgID: service.scope.OrgID, ClusterID: service.scope.ClusterID, CredentialID: service.scope.CredentialID}
	service.changes.mu.Lock()
	defer service.changes.mu.Unlock()
	if existing := service.changes.stores[scope]; existing != nil {
		return existing
	}
	created := kubechanges.NewStore(service.changes.provider, scope)
	if service.changes.evidenceEnabled {
		if provider, ok := service.changes.provider.(storage.EvidenceStore); ok && provider.EvidencePolicy().Mode != "unsupported" {
			// A restarted process must find the same retained excerpts after
			// same-principal recovery. Live indexes and cancellation still
			// use the runtime epoch; storage retains full credential binding.
			persistentScope := scope
			if service.client != nil {
				persistentScope.CredentialID = service.persistentCredentialID
			}
			created = kubechanges.NewCaptureState(service.changes.provider, persistentScope)
		}
	}
	if created != nil {
		service.changes.stores[scope] = created
	}
	return created
}

// Changes returns the bounded timeline for the service's org/cluster scope.
func (service *Service) Changes(ctx context.Context, query ChangeQuery) (ChangePage, error) {
	if err := service.authorizeStoredRead(ctx); err != nil {
		return ChangePage{}, err
	}
	if service.evidenceStore() != nil {
		page, err := service.evidenceChanges(ctx, query)
		if err != nil && service.historyOffForNamespaceAccess(ctx, err) {
			return ChangePage{Items: []Change{}, Gaps: []kubechanges.Gap{}, History: HistoryOffNamespaceAccess, Sync: SyncStatus{State: "partial", Partial: true}}, nil
		}
		return page, err
	}
	if err := service.validateCredential(ctx); err != nil {
		return ChangePage{}, err
	}
	if service == nil {
		return ChangePage{}, ErrInvalidArguments
	}
	ctx, cancel := ensureOperationBudget(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return ChangePage{}, err
	}
	query.Limit = normalizePageLimit(query.Limit)
	if query.RootUID != "" {
		if !safeSegment(query.RootUID) || len(query.RootUID) > 256 {
			return ChangePage{}, ErrInvalidArguments
		}
		snapshot, _, err := service.CachedIndexSnapshot(ctx, graphIndexKinds...)
		if err != nil {
			return ChangePage{}, err
		}
		query.UIDs = map[string]bool{query.RootUID: true}
		for _, record := range snapshot.Records {
			if record.UID == query.RootUID {
				related := directedRelated(snapshot, record.Kind, record.Namespace, record.Name)
				for _, node := range related.Nodes {
					query.UIDs[node.ID] = true
				}
				break
			}
		}
	}
	store := service.changeStore()
	if store == nil {
		return ChangePage{Items: []Change{}, Gaps: []kubechanges.Gap{}, Sync: service.withSyncProgress(SyncStatus{State: "syncing"})}, nil
	}
	if len(service.readOrgs) > 1 {
		var err error
		service.changes.mu.Lock()
		provider := service.changes.provider
		service.changes.mu.Unlock()
		store, err = kubechanges.NewView(provider, kubeindex.Scope{OrgID: service.scope.OrgID, ClusterID: service.scope.ClusterID, CredentialID: service.scope.CredentialID}, service.readOrgs[1:])
		if err != nil {
			return ChangePage{}, err
		}
	}
	var refreshed kubeindex.Status
	var refreshErr error
	if service.client == nil {
		refreshed = kubeindex.Status{State: "unavailable", Partial: true}
	} else {
		_, refreshed, refreshErr = service.CachedIndexSnapshot(ctx, "Pod", "Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob")
	}
	query.Since, query.Until = minuteWindow(query.Since, query.Until)
	page, err := store.QueryContext(ctx, query, time.Now().UTC())
	if err != nil {
		return ChangePage{}, err
	}
	if err := service.validateCredential(ctx); err != nil {
		return ChangePage{}, err
	}
	if refreshed.State == "" {
		refreshed.State = "unavailable"
		refreshed.Partial = true
	}
	if page.Items == nil {
		page.Items = []Change{}
	}
	if page.Gaps == nil {
		page.Gaps = []kubechanges.Gap{}
	}
	result := ChangePage{Items: page.Items, Next: page.Next, Gaps: page.Gaps, Sync: service.withSyncProgress(SyncStatus{State: refreshed.State, AgeSeconds: refreshed.AgeSeconds, Partial: refreshed.Partial || refreshErr != nil, Pending: refreshed.Pending, PendingKinds: refreshed.PendingKinds})}
	if refreshErr != nil {
		result.Partial = append(result.Partial, PartialFailure{ResourceID: "kubernetes.index", Class: errorClass(refreshErr)})
	}
	return result, nil
}
