package kubernetes

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	"github.com/VersusControl/versus-incident/pkg/safego"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"golang.org/x/time/rate"
)

const (
	defaultPageSize    = 100
	maxPageSize        = 500
	minimumPageSize    = 10
	discoveryRequests  = 512
	maxStringBytes     = 2048
	maxPodLogBytes     = 128 << 10
	maxProjectionItems = 128
	maxProjectionBytes = 64 << 10
	maxResultBytes     = 1 << 20
)

var eventSourcePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,252}$`)

func validEventSource(value string, qualified bool) bool {
	if len(value) > 253 {
		return false
	}
	parts := strings.Split(value, "/")
	if len(parts) > 1 && (!qualified || len(parts) != 2) {
		return false
	}
	for _, part := range parts {
		if !eventSourcePattern.MatchString(part) {
			return false
		}
	}
	return true
}

// Scope isolates cached discovery and reads by organization, cluster, and credential.
type Scope struct {
	OrgID        string `json:"org_id,omitempty"`
	ClusterID    string `json:"cluster_id"`
	CredentialID string `json:"-"`
}

// ResourceDefinition is a server-owned canonical mapping to one API resource.
type ResourceDefinition struct {
	ID         string   `json:"resource_id"`
	Group      string   `json:"group,omitempty"`
	Version    string   `json:"version"`
	Resource   string   `json:"resource"`
	Kind       string   `json:"kind"`
	Namespaced bool     `json:"namespaced"`
	Aliases    []string `json:"aliases,omitempty"`
	Verbs      []string `json:"verbs,omitempty"`
	Available  bool     `json:"available"`
	Reason     string   `json:"reason,omitempty"`
}

// Discovery is a bounded cluster-driven API registry.
type Discovery struct {
	ObservedAt time.Time            `json:"observed_at"`
	Resources  []ResourceDefinition `json:"resources"`
	Partial    []PartialFailure     `json:"partial_failures,omitempty"`
	// unlisted keeps the failures of API versions that could not be read even
	// though another version of the same group answered. They stay out of
	// Partial because the group is served, but a resource pinned to such a
	// version must be reported as a failure instead of as one the cluster does
	// not serve. It never leaves the discovery call.
	unlisted []PartialFailure
}

// PartialFailure is a bounded failure class with no raw Kubernetes Status text.
type PartialFailure struct {
	ResourceID   string `json:"resource_id,omitempty"`
	Scope        string `json:"scope,omitempty"`
	GroupVersion string `json:"group_version,omitempty"`
	Class        string `json:"class"`
	Kind         string `json:"kind,omitempty"`
	Message      string `json:"message,omitempty"`
}

// ProjectedResource is a bounded safe view, never an arbitrary raw object.
type ProjectedResource struct {
	ResourceID          string            `json:"resource_id"`
	APIVersion          string            `json:"api_version"`
	Kind                string            `json:"kind"`
	Namespace           string            `json:"namespace,omitempty"`
	Name                string            `json:"name"`
	UID                 string            `json:"uid,omitempty"`
	CreatedAt           time.Time         `json:"created_at,omitempty,omitzero"`
	Labels              map[string]string `json:"labels,omitempty"`
	Owners              []ObjectRef       `json:"owners,omitempty"`
	Summary             map[string]any    `json:"summary,omitempty"`
	Conditions          []Condition       `json:"conditions,omitempty"`
	ProjectionTruncated []string          `json:"projection_truncated,omitempty"`
	metricsValid        bool
}

type ObjectRef struct {
	APIVersion      string `json:"api_version,omitempty"`
	Kind            string `json:"kind"`
	Namespace       string `json:"namespace,omitempty"`
	Name            string `json:"name"`
	UID             string `json:"uid,omitempty"`
	controller      bool
	controllerKnown bool
}

type Condition struct {
	Type         string    `json:"type"`
	Status       string    `json:"status"`
	Reason       string    `json:"reason,omitempty"`
	TransitionAt time.Time `json:"last_transition_at,omitempty,omitzero"`
}

type ListOptions struct {
	ResourceID string
	Namespace  string
	Labels     string
	Fields     string
	Continue   string
	Limit      int
}

type ResourcePage struct {
	Sync             SyncStatus          `json:"sync"`
	Items            []ProjectedResource `json:"items"`
	Continue         string              `json:"continue,omitempty"`
	Truncated        bool                `json:"truncated"`
	EncodedTruncated bool                `json:"encoded_truncated"`
	Omitted          []string            `json:"omitted_categories,omitempty"`
	Partial          []PartialFailure    `json:"partial_failures,omitempty"`
	// Total and Limit size the pager: Total counts every item the filters
	// match, and a non-zero Limit marks Total as present.
	Total int `json:"total,omitempty"`
	Limit int `json:"limit,omitempty"`
}

type Overview struct {
	Connector         string           `json:"connector"`
	ClusterID         string           `json:"cluster_id"`
	ObservedAt        time.Time        `json:"observed_at"`
	Nodes             int              `json:"nodes"`
	ReadyNodes        int              `json:"ready_nodes"`
	Pods              int              `json:"pods"`
	RunningPods       int              `json:"running_pods"`
	Namespaces        int              `json:"namespaces"`
	ActiveNamespaces  int              `json:"active_namespaces"`
	Workloads         int              `json:"workloads"`
	Warnings          int              `json:"warnings"`
	RequestedCPU      string           `json:"requested_cpu,omitempty"`
	LimitedCPU        string           `json:"limited_cpu,omitempty"`
	AllocatableCPU    string           `json:"allocatable_cpu,omitempty"`
	RequestedMemory   string           `json:"requested_memory,omitempty"`
	LimitedMemory     string           `json:"limited_memory,omitempty"`
	AllocatableMemory string           `json:"allocatable_memory,omitempty"`
	UsageCPU          string           `json:"usage_cpu,omitempty"`
	UsageMemory       string           `json:"usage_memory,omitempty"`
	UsageSource       string           `json:"usage_source"`
	MetricsStatus     string           `json:"metrics_status"`
	MetricsObservedAt *time.Time       `json:"metrics_observed_at,omitempty"`
	MetricsFresh      bool             `json:"metrics_fresh"`
	Truncated         bool             `json:"truncated"`
	Omitted           []string         `json:"omitted_categories,omitempty"`
	Partial           []PartialFailure `json:"partial_failures,omitempty"`
	Sync              SyncStatus       `json:"sync"`
	// ClusterWide is false when the connector identity reads workloads only
	// inside some namespaces; ReadableNamespaces then lists them, sorted.
	ClusterWide        bool     `json:"cluster_wide"`
	ReadableNamespaces []string `json:"readable_namespaces,omitempty"`
	// Revision and EvidenceSequence are the history generation committed
	// when this answer was built: the pair the commit stream's committed
	// event carries. Both are absent when no history is kept or its
	// checkpoint could not be read in time.
	Revision         uint64 `json:"revision,omitempty"`
	EvidenceSequence uint64 `json:"evidence_sequence,omitempty"`
}

// ResourceUsage is one bounded exact pod or node Metrics API sample.
type ResourceUsage struct {
	Kind      string    `json:"kind"`
	Namespace string    `json:"namespace,omitempty"`
	Name      string    `json:"name"`
	Timestamp time.Time `json:"timestamp,omitempty"`
	Window    string    `json:"window,omitempty"`
	CPU       string    `json:"cpu,omitempty"`
	Memory    string    `json:"memory,omitempty"`
}

// MetricsSourceStatus summarizes one Metrics API source before display caps.
type MetricsSourceStatus struct {
	Availability string     `json:"availability"`
	Fresh        bool       `json:"fresh"`
	Complete     bool       `json:"complete"`
	Total        int        `json:"total"`
	CPU          string     `json:"cpu,omitempty"`
	Memory       string     `json:"memory,omitempty"`
	ObservedAt   *time.Time `json:"observed_at,omitempty"`
}

// Usage reports Metrics API availability separately from an empty metric set.
type Usage struct {
	Next         string              `json:"next,omitempty"`
	ObservedAt   time.Time           `json:"observed_at"`
	Availability string              `json:"availability"`
	Fresh        bool                `json:"fresh"`
	PodMetrics   MetricsSourceStatus `json:"pod_metrics"`
	NodeMetrics  MetricsSourceStatus `json:"node_metrics"`
	Pods         []ResourceUsage     `json:"pods,omitempty"`
	Nodes        []ResourceUsage     `json:"nodes,omitempty"`
	Truncated    bool                `json:"truncated"`
	Omitted      []string            `json:"omitted_categories,omitempty"`
	Partial      []PartialFailure    `json:"partial_failures,omitempty"`
	// Metrics says why usage is or is not shown, from discovery and the last
	// reads: "available", "syncing", "not_installed" (the cluster does not
	// serve metrics.k8s.io), "forbidden" (served, but this identity may not
	// read it) or "unavailable" (served and readable, but the last read
	// failed; it is retried).
	Metrics string `json:"metrics"`
}

type PodLogs struct {
	ClusterID    string `json:"cluster_id"`
	Namespace    string `json:"namespace"`
	Pod          string `json:"pod"`
	Container    string `json:"container"`
	Previous     bool   `json:"previous"`
	SinceSeconds int    `json:"since_seconds"`
	TailLines    int    `json:"tail_lines"`
	Text         string `json:"text"`
	Truncated    bool   `json:"truncated"`
}

type discoveryCacheEntry struct {
	discovery Discovery
	expires   time.Time
}

type discoveryCall struct {
	done   chan struct{}
	result Discovery
	err    error
}

type discoveryContextKey struct{}

const partialDiscoveryTTL = 5 * time.Second

// Scrubber removes sensitive substrings before text leaves the service.
type Scrubber interface{ Scrub(string) string }

// Service owns all Kubernetes path construction, decoding, projection, and relationships.
type Service struct {
	evidenceHeartbeat time.Duration
	historySaveGrace  time.Duration
	cadenceDivisor    int
	// leaseTTL replaces inventoryLeaseTTL when set; tests shorten it to
	// exercise a takeover without waiting a production lease out.
	leaseTTL time.Duration
	// leaseClock is this process's clock for inventory lease decisions; nil
	// is the wall clock. Expiry itself is judged on the store's clock where
	// the store has one.
	leaseClock func() time.Time
	// leaseSkew is the last measure of how far the store's clock is ahead of
	// leaseClock.
	leaseSkew storage.StoreClockSkew
	// optionalStartWindow bounds how long a cycle starts optional kind reads;
	// zero means the default window.
	optionalStartWindow time.Duration
	// logWindow bounds a log stream by its longest duration; nil is
	// context.WithTimeout. Tests end the window on an event.
	logWindow func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	// restoreProofTime replaces the time a stored generation's restore proof
	// may take, and readerProofTime the time a read waits for that proof,
	// when set; tests use them to hold a proof open until an event.
	restoreProofTime  time.Duration
	readerProofTime   time.Duration
	workloadAuthority inventoryAuthorityProofState
	// namespaceReads holds one workload-read proof per namespace, for answers
	// across all namespaces by an identity bound only inside namespaces.
	namespaceReads *namespaceReadProofs
	// registered marks a service a cluster registry serves. A registry starts
	// capture before any reader can reach it, and until then its services serve
	// no stored records they have not proved.
	registered bool
	// excluded holds the resources, by plural API name, configured never to
	// be listed, and namespaces the namespaces configured to be read when the
	// identity may read only inside some.
	excluded         map[string]bool
	namespaces       []string
	observationClock func() time.Time
	// alertBaselineClock times how long the issue alert baseline has stayed
	// open; nil reads the wall clock. Tests inject it.
	alertBaselineClock     func() time.Time
	inventoryRestore       *inventoryRestoreAuthority
	recovery               *clusterRecovery
	issueAlertSink         func(context.Context, IssueAlert) (Outcome, error)
	client                 *Client
	scope                  Scope
	readOrgs               []string
	ttl                    time.Duration
	mu                     *sync.Mutex
	cache                  map[string]discoveryCacheEntry
	discoveryCalls         map[string]*discoveryCall
	scrubber               Scrubber
	indexes                *kubeindex.Registry
	inventoryLog           *inventoryKindLog
	changes                *changeStoreState
	traffic                *trafficProviderState
	logStreamContext       context.Context
	captureMode            string
	identity               *credentialEpoch
	configuredCredentialID string
	persistentCredentialID string
	logSources             func(string) []breaklogs.Source
	usageHistory           *usageHistoryState
	// topologyInboundRead replaces the read of the kinds that link namespaces,
	// for the Topology map; nil reads the published inventory.
	topologyInboundRead func(ctx context.Context, kinds ...string) (kubeindex.Snapshot, kubeindex.Status, error)
}

func (service *Service) SetLogStreamContext(ctx context.Context) {
	service.logStreamContext = ctx
}

// SetScrubber installs the shared model/API text redactor.
func (service *Service) SetScrubber(scrubber Scrubber) {
	if service != nil {
		service.scrubber = scrubber
	}
}

// NewService constructs a scoped read-only Kubernetes application service.
func NewService(client *Client, scope Scope, discoveryTTL time.Duration, options ...ServiceOption) *Service {
	service := newService(context.Background(), client, scope, discoveryTTL)
	for _, option := range options {
		if option != nil {
			option(service)
		}
	}
	return service
}

// ServiceOption adjusts a service at construction. Options exist for test
// fixtures only; no configuration file, environment variable or route sets
// one.
type ServiceOption func(*Service)

// WithCaptureCadenceDivisor runs background inventory and capture collection
// divisor times faster than production, so a fixture cluster can show several
// autonomous cycles in seconds: collection cadences are divided, and the
// client's list rate is multiplied so a cycle's reads keep up. Staleness and
// gap thresholds keep the production cadence. A divisor of one or less keeps
// the production pace, which is also what a service built without this
// option uses.
func WithCaptureCadenceDivisor(divisor int) ServiceOption {
	return func(service *Service) {
		if divisor <= 1 {
			return
		}
		service.cadenceDivisor = divisor
		if service.client != nil {
			service.client.indexLimiter = rate.NewLimiter(rate.Limit(productionIndexRate*float64(divisor)), productionIndexBurst)
		}
	}
}

// NewServiceWithObservationClock injects evidence-read time for deterministic
// replay. It does not replace real worker scheduling, transport deadlines,
// lease clocks, or held-response synchronization.
func NewServiceWithObservationClock(client *Client, scope Scope, discoveryTTL time.Duration, clock func() time.Time) *Service {
	service := NewService(client, scope, discoveryTTL)
	service.observationClock = clock
	return service
}

func (service *Service) observationNow() time.Time {
	if service.observationClock != nil {
		return service.observationClock().UTC()
	}
	return time.Now().UTC()
}

func newService(parent context.Context, client *Client, scope Scope, discoveryTTL time.Duration) *Service {
	if discoveryTTL <= 0 || discoveryTTL > time.Hour {
		discoveryTTL = 5 * time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	if client != nil {
		cancel()
		ctx, cancel = client.credentialEpochContext()
	}
	configured := scope.CredentialID
	service := &Service{inventoryRestore: &inventoryRestoreAuthority{}, namespaceReads: &namespaceReadProofs{}, client: client, scope: scope, configuredCredentialID: configured, identity: &credentialEpoch{ctx: ctx, cancel: cancel}, ttl: discoveryTTL, mu: &sync.Mutex{}, cache: make(map[string]discoveryCacheEntry), discoveryCalls: map[string]*discoveryCall{}, indexes: kubeindex.NewUnboundedRegistry(16), inventoryLog: newInventoryKindLog(), changes: newChangeStoreState(), traffic: &trafficProviderState{}}
	service.usageHistory = newUsageHistoryState()
	if client != nil && client.credentials != nil {
		initialization, stop := context.WithTimeout(parent, 10*time.Second)
		if err := service.validateCredential(initialization); err == nil {
			service.scope.CredentialID = service.captureCredentialID()
		} else {
			service.identity.mu.Lock()
			service.identity.unreachable = errors.Is(err, ErrTokenEndpointUnavailable)
			service.identity.retired = true
			service.identity.cancel()
			service.identity.mu.Unlock()
		}
		stop()
	} else if client != nil {
		service.scope.CredentialID = service.captureCredentialID()
	}
	service.persistentCredentialID = service.scope.CredentialID
	if client != nil {
		service.persistentCredentialID = service.captureCredentialIDAtGeneration(0)
	}
	return service
}

// Scoped returns a service for another org/cluster/credential that shares the
// transport and keyed discovery cache with the original service.
func (service *Service) Scoped(scope Scope) *Service {
	if service == nil {
		return nil
	}
	readOrgs := []string{scope.OrgID}
	if scope.OrgID == service.scope.OrgID {
		readOrgs = append([]string(nil), service.readOrgs...)
	}
	configured := scope.CredentialID
	if configured == service.configuredCredentialID || configured == service.scope.CredentialID {
		configured = service.configuredCredentialID
		scope.CredentialID = service.scope.CredentialID
	}
	scoped := &Service{client: service.client, scope: scope, identity: service.identity, namespaceReads: service.namespaceReads, registered: service.registered, excluded: service.excluded, namespaces: service.namespaces, configuredCredentialID: configured, readOrgs: readOrgs, ttl: service.ttl, mu: service.mu, cache: service.cache, discoveryCalls: service.discoveryCalls, scrubber: service.scrubber, indexes: service.indexes, inventoryLog: service.inventoryLog, changes: service.changes, traffic: service.traffic, logStreamContext: service.logStreamContext, captureMode: service.captureMode, logSources: service.breakLogSourceResolver()}
	scoped.inventoryRestore = service.inventoryRestore
	scoped.persistentCredentialID = service.persistentCredentialID
	scoped.observationClock = service.observationClock
	scoped.alertBaselineClock = service.alertBaselineClock
	scoped.recovery = service.recovery
	scoped.issueAlertSink = service.issueAlertSink
	scoped.usageHistory = service.usageHistory
	scoped.evidenceHeartbeat = service.evidenceHeartbeat
	scoped.historySaveGrace = service.historySaveGrace
	scoped.cadenceDivisor = service.cadenceDivisor
	scoped.optionalStartWindow = service.optionalStartWindow
	if configured != service.configuredCredentialID && service.client != nil {
		scoped.scope.CredentialID = scoped.captureCredentialID()
		scoped.persistentCredentialID = scoped.captureCredentialIDAtGeneration(0)
	}
	return scoped
}

// Scope returns the immutable cache and request identity of this service.
func (service *Service) Scope() Scope {
	if service == nil {
		return Scope{}
	}
	scope := service.scope
	scope.CredentialID = service.configuredCredentialID
	return scope
}

func (service *Service) ActiveScope() Scope {
	if service == nil {
		return Scope{}
	}
	return service.scope
}

// ServiceRegistry resolves one shared service instance per org, cluster, and credential.
type ServiceRegistry struct {
	bootScope      tenancy.OrgScope
	mu             sync.Mutex
	base           *Service
	services       map[string]*Service
	multiple       bool
	entries        []ClusterEntry
	summaries      map[string]clusterSummaryCache
	summarySlots   chan struct{}
	summaryTimeout time.Duration
	captureContext context.Context
	closed         bool
	closeDone      chan struct{}
	resolveLocks   sync.Map
	usageHistory   *usageHistoryState
	recoveries     map[string]*clusterRecovery
	// lifetime bounds the resolves requests start in the background; Close
	// cancels it, so no rebuild keeps dialing after the registry closed.
	lifetime     context.Context
	stopLifetime context.CancelFunc
	// stopSweep ends the removed-cluster sweep; removedSweepFailing is,
	// per org, whether its last sweep failed.
	stopSweep           context.CancelFunc
	removedSweepFailing map[string]bool
	// provider is the store SetChangeStorage installed; the removed-cluster
	// sweep uses it even when no cluster service is built.
	provider storage.Provider
}

func (registry *ServiceRegistry) isClosed() bool {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return registry.closed
}

// resolveContext is the context a background resolve runs under: the
// registry's lifetime, bounded by the resolve timeout.
func (registry *ServiceRegistry) resolveContext() (context.Context, context.CancelFunc) {
	if registry == nil {
		return context.WithTimeout(context.Background(), 10*time.Second)
	}
	return context.WithTimeout(registry.lifetimeContext(), 10*time.Second)
}

func (registry *ServiceRegistry) lifetimeContext() context.Context {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.lifetime == nil {
		registry.lifetime, registry.stopLifetime = context.WithCancel(context.Background())
		if registry.closed {
			registry.stopLifetime()
		}
	}
	return registry.lifetime
}

func NewServiceRegistry(base *Service) *ServiceRegistry {
	if base == nil {
		return NewClusterRegistry(false, nil)
	}
	return NewClusterRegistry(false, []ClusterEntry{{Info: ClusterInfo{ID: base.Scope().ClusterID, Provider: "generic"}, Service: base}})
}

type ClusterInfo struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
	Provider    string `json:"provider"`
}

type ClusterEntry struct {
	Info    ClusterInfo
	Service *Service
	Err     error
}

func NewClusterRegistry(multiple bool, entries []ClusterEntry) *ServiceRegistry {
	return NewClusterRegistryWithScope(multiple, entries, tenancy.DefaultOrgScope())
}

func NewClusterRegistryWithScope(multiple bool, entries []ClusterEntry, scope tenancy.OrgScope) *ServiceRegistry {
	registry := &ServiceRegistry{multiple: multiple, entries: append([]ClusterEntry(nil), entries...), services: make(map[string]*Service), summaries: make(map[string]clusterSummaryCache), summarySlots: make(chan struct{}, 4), summaryTimeout: 5 * time.Second}
	registry.bootScope = scope.Normalized()
	registry.recoveries = make(map[string]*clusterRecovery)
	registry.usageHistory = newUsageHistoryState()
	for _, entry := range registry.entries {
		if entry.Service != nil && entry.Service.usageHistory != nil {
			registry.usageHistory = entry.Service.usageHistory
			break
		}
	}
	for index, entry := range registry.entries {
		if entry.Info.ID == "" && entry.Service != nil {
			registry.entries[index].Info.ID = entry.Service.Scope().ClusterID
		}
		if index == 0 {
			registry.base = entry.Service
		}
		if entry.Service != nil {
			r := registry.recoveries[entry.Info.ID]
			if r == nil {
				r = &clusterRecovery{cluster: entry.Info.ID}
				registry.recoveries[entry.Info.ID] = r
			}
			entry.Service.recovery = r
			entry.Service.registered = true
			entry.Service.usageHistory = registry.usageHistory
			entry.Service.readOrgs = tenancy.TrustedOrgScope(registry.bootScope, entry.Service.scope.OrgID).OrgIDs()
			registry.services[entry.Service.cacheKey()] = entry.Service
		}
	}
	return registry
}

func (registry *ServiceRegistry) Multiple() bool { return registry != nil && registry.multiple }

func (registry *ServiceRegistry) Clusters() []ClusterInfo {
	result := []ClusterInfo{}
	if registry != nil {
		registry.mu.Lock()
		defer registry.mu.Unlock()
		for _, entry := range registry.entries {
			result = append(result, entry.Info)
		}
	}
	return result
}

func (registry *ServiceRegistry) Each(visit func(*Service)) {
	if registry != nil && visit != nil {
		registry.mu.Lock()
		entries := append([]ClusterEntry(nil), registry.entries...)
		registry.mu.Unlock()
		for _, entry := range entries {
			if entry.Service != nil {
				visit(entry.Service)
			}
		}
	}
}

// LocalReportService resolves only local report scope, without validating a
// credential or starting capture. Read orgs use the same trusted deployment
// policy as normal resolution; this does not authorize inventory reads.
func (registry *ServiceRegistry) LocalReportService(orgID, clusterID string) (*Service, error) {
	if registry == nil {
		return nil, ErrClusterNotFound
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.closed {
		return nil, ErrClusterUnavailable
	}
	if clusterID == "" {
		if registry.multiple {
			return nil, ErrClusterRequired
		}
		if len(registry.entries) == 0 {
			return nil, ErrClusterNotFound
		}
		clusterID = registry.entries[0].Info.ID
	}
	for _, entry := range registry.entries {
		if entry.Info.ID != clusterID {
			continue
		}
		if entry.Err != nil {
			return nil, connectorBuildFailure(entry.Err)
		}
		if entry.Service == nil {
			return nil, ErrClusterUnavailable
		}
		scope := entry.Service.scope
		scope.OrgID = orgID
		service := entry.Service.Scoped(scope)
		service.readOrgs = tenancy.TrustedOrgScope(registry.bootScope, orgID).OrgIDs()
		return service, nil
	}
	return nil, ErrClusterNotFound
}

// heldAttemptGrace is how long a request that starts a credential rebuild
// waits for it before it is given the held answer. The rebuild carries on
// under its own bound and installs its result for later requests.
const heldAttemptGrace = time.Second

func (registry *ServiceRegistry) ResolveCluster(orgID, clusterID string) (*Service, error) {
	type resolved struct {
		service *Service
		err     error
	}
	held := make(chan error, 1)
	done := make(chan resolved, 1)
	ctx, cancel := registry.resolveContext()
	safego.Go("kubernetes cluster connection", func() {
		defer cancel()
		var service *Service
		err := safego.Call("kubernetes cluster connection", func() (err error) {
			service, err = registry.resolveCluster(ctx, orgID, clusterID, held)
			return err
		})
		if err != nil && errors.Is(err, context.Canceled) && registry.isClosed() {
			// Close cancelled the resolve: the cluster is no longer served.
			err = ErrClusterUnavailable
		}
		done <- resolved{service, err}
	})
	select {
	case result := <-done:
		return result.service, result.err
	case answer := <-held:
		// This request started a credential rebuild. A quick one still
		// serves it; one that waits on a host that does not answer leaves
		// this request with the held answer instead.
		timer := time.NewTimer(heldAttemptGrace)
		defer timer.Stop()
		select {
		case result := <-done:
			return result.service, result.err
		case <-timer.C:
			return nil, answer
		}
	}
}

// resolveCluster returns the cluster's service for orgID, rebuilding its
// credential epoch when the current one was retired. held is set for a user
// request: such a request never queues behind a rebuild in flight or a
// closed gate; it gets the held answer at once, and when it starts a rebuild
// itself the held answer is sent on held. The supervisor passes nil and
// waits for the outcome.
func (registry *ServiceRegistry) resolveCluster(ctx context.Context, orgID, clusterID string, held chan<- error) (*Service, error) {
	if registry == nil {
		return nil, ErrClusterNotFound
	}
	registry.mu.Lock()
	if registry.closed {
		registry.mu.Unlock()
		return nil, ErrClusterUnavailable
	}
	if len(registry.entries) == 0 {
		registry.mu.Unlock()
		return nil, ErrClusterNotFound
	}
	if clusterID == "" {
		if registry.multiple {
			registry.mu.Unlock()
			return nil, ErrClusterRequired
		}
		clusterID = registry.entries[0].Info.ID
	}
	found := false
	var recovery *clusterRecovery
	for _, entry := range registry.entries {
		if entry.Info.ID == clusterID {
			found = true
			if entry.Service != nil {
				recovery = entry.Service.recovery
			}
			break
		}
	}
	if !found {
		registry.mu.Unlock()
		return nil, ErrClusterNotFound
	}
	registry.mu.Unlock()
	value, _ := registry.resolveLocks.LoadOrStore(clusterID, make(chan struct{}, 1))
	gate := value.(chan struct{})
	if held == nil {
		select {
		case gate <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else if err := acquireForRequest(ctx, gate, recovery, orgID); err != nil {
		return nil, err
	}
	defer func() { <-gate }()
	registry.mu.Lock()
	var previous *Service
	var buildErr error
	for _, entry := range registry.entries {
		if entry.Info.ID != clusterID {
			continue
		}
		if entry.Err != nil {
			buildErr = connectorBuildFailure(entry.Err)
			continue
		}
		previous = entry.Service
		break
	}
	closed := registry.closed
	registry.mu.Unlock()
	if !closed && previous == nil && buildErr != nil {
		return nil, buildErr
	}
	if closed || previous == nil {
		return nil, ErrClusterUnavailable
	}
	// An active provider-failure cooldown gates request traffic for this cluster
	// whether or not the accepted credential epoch was retired. Accepted credential
	// material deliberately survives a transient provider failure, so a request must
	// not become the probe that discovers recovery: only the supervised retry after
	// the cooldown expires, or a committed publication, may clear it.
	if gated := previous.recovery.requestGateError(orgID); gated != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, gated
	}
	// With no token to send, validating may wait on the token host. The
	// validation is marked as an attempt in flight first, so user requests
	// that arrive meanwhile get the held answer at once instead of queueing
	// on the resolve lock behind it.
	if previous.client != nil {
		if pending, ok := previous.client.credentials.(interface{ pendingError() error }); ok {
			if err := pending.pendingError(); err != nil {
				previous.recovery.beginAttempt(orgID, err)
				defer previous.recovery.endAttempt()
			}
		}
	}
	fresh := previous
	validate := ctx
	if held != nil {
		// A user request does not wait out a token refresh in flight.
		validate = withTokenWait(ctx, heldAttemptGrace)
	}
	err := previous.validateCredential(validate)
	if err == nil && previous.endIfUpgradeReady() {
		// The token was proven after start: this request runs on the
		// successor epoch, under the proven identity's keys.
		err = commitConflictError{cause: errEpochUpgraded}
	}
	if err != nil {
		if abandonedAttempt(ctx, err) {
			return nil, ctx.Err()
		}
		previous.identity.mu.Lock()
		retired := previous.identity.retired
		renewal := previous.identity.renewal
		upgraded := previous.identity.upgraded
		previous.identity.mu.Unlock()
		if !retired {
			return nil, err
		}
		if upgraded {
			// The same token was proven: the successor needs no backoff and
			// no probe of a token the cluster already accepted.
			renewal = true
		} else {
			if time.Now().Before(previous.recovery.deadline()) && !(held != nil && previous.replacedCredentialOffered(validate)) {
				return nil, previous.recovery.gatedError(orgID)
			}
			previous.recovery.reserveReplacement(renewal)
		}
		previous.recovery.noteRebuild(renewal)
		previous.recovery.beginAttempt(orgID, err)
		defer previous.recovery.endAttempt()
		if held != nil {
			held <- previous.recovery.gatedError(orgID)
		}
		scope := previous.Scope()
		// Replacements fence delayed responses even when a provider returns the same bearer.
		previous.client.authGeneration.Add(1)
		fresh = newService(ctx, previous.client, scope, previous.ttl)
		fresh.observationClock = previous.observationClock
		fresh.alertBaselineClock = previous.alertBaselineClock
		fresh.evidenceHeartbeat = previous.evidenceHeartbeat
		fresh.historySaveGrace = previous.historySaveGrace
		fresh.cadenceDivisor = previous.cadenceDivisor
		fresh.optionalStartWindow = previous.optionalStartWindow
		fresh.recovery = previous.recovery
		// The successor keeps the inventory logger, so a failure that lasts
		// across a credential rotation is not warned about again.
		fresh.inventoryLog = previous.inventoryLog
		if err := fresh.validateCredential(ctx); err != nil {
			fresh.identity.cancel()
			// A caller that stopped waiting is no evidence about the
			// credential: the gate state is left alone, and the supervisor
			// records its own attempt's failure.
			if abandonedAttempt(ctx, err) {
				return nil, ctx.Err()
			}
			failure := err
			fresh.identity.mu.Lock()
			refused := fresh.identity.refused
			fresh.identity.mu.Unlock()
			if refused && !errors.Is(err, ErrUnauthorized) {
				// The fresh epoch is thrown away, so the refusal its token
				// got is kept in the recovery state the cluster list reads.
				failure = fmt.Errorf("%w: %w", err, ErrUnauthorized)
			}
			previous.recovery.failed(failure, previous.client, orgID)
			return nil, err
		}
		if fresh.client.http != nil && !renewal {
			// Local token availability is not proof that Kubernetes accepted it.
			probeCtx, cancelProbe := fresh.credentialContext(ctx)
			var probe struct {
				Items []json.RawMessage `json:"items"`
			}
			namespace := fresh.client.namespace
			if namespace == "" {
				namespace = "default"
			}
			probeErr := fresh.client.GetMetadataJSON(probeCtx, "/api/v1/namespaces/"+url.PathEscape(namespace)+"/pods?limit=1", &probe)
			cancelProbe()
			if probeErr != nil {
				fresh.identity.cancel()
				if abandonedAttempt(ctx, probeErr) {
					return nil, ctx.Err()
				}
				previous.recovery.failed(probeErr, previous.client, orgID)
				return nil, probeErr
			}
		}
		// The fresh credential passed its check: collection starts now, not
		// after the backoff the rejected one earned.
		previous.recovery.credentialAccepted()
		fresh.scrubber, fresh.captureMode, fresh.logStreamContext = previous.scrubber, previous.captureMode, previous.logStreamContext
		fresh.issueAlertSink = previous.issueAlertSink
		fresh.SetBreakLogSources(previous.breakLogSourceResolver())
		fresh.usageHistory = previous.usageHistory
		previous.changes.mu.Lock()
		provider := previous.changes.provider
		previous.changes.mu.Unlock()
		fresh.SetChangeStorage(provider)
		previous.changes.mu.Lock()
		fresh.changes.evidenceEnabled = previous.changes.evidenceEnabled
		fresh.registered = previous.registered
		fresh.excluded, fresh.namespaces = previous.excluded, previous.namespaces
		previous.changes.mu.Unlock()
		registry.mu.Lock()
		oldServices := []*Service{}
		for _, old := range registry.services {
			if old.identity == previous.identity {
				oldServices = append(oldServices, old)
			}
		}
		registry.mu.Unlock()
		drained := make(chan struct{})
		safego.Go("kubernetes collection stop", func() {
			var workers sync.WaitGroup
			for _, old := range oldServices {
				workers.Add(1)
				safego.Go("kubernetes collection stop", func() { defer workers.Done(); old.StopCapture() })
			}
			workers.Wait()
			close(drained)
		})
		select {
		case <-drained:
		case <-ctx.Done():
			fresh.identity.cancel()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				// The collection being replaced did not stop in time, which
				// says nothing about the credential. It is named for what it
				// waited on, so the answer never sends anyone to rotate it.
				// Only the supervisor records it: a caller whose own wait ran
				// out leaves no trace in the recovery state.
				return nil, previous.rebuildStalled(oldServices)
			}
			return nil, ctx.Err()
		}
		if upgraded && fresh.inheritsInventoryFrom(previous) {
			// The same token, now proven, or a renewed token proven for the
			// same principal: once the old workers stopped, the successor
			// takes the inventory they collected, so it shows it at once
			// rather than starting a first sync.
			fresh.inheritInventory(previous)
		}
		previous.client.metadataMu.Lock()
		clear(previous.client.metadataDenied)
		previous.client.metadataMu.Unlock()
	}
	service, captureContext := registry.install(ctx, orgID, clusterID, previous, fresh)
	if service == nil {
		if fresh != previous {
			fresh.identity.cancel()
		}
		return nil, ErrClusterUnavailable
	}
	if captureContext != nil {
		service.StartCapture(captureContext)
	}
	return service, nil
}

// install puts fresh in the place of previous, unless it is the same, and
// returns the cluster's service for orgID and the context to collect under, if
// collection has started. The service is nil when previous is no longer the
// cluster's or ctx has ended.
func (registry *ServiceRegistry) install(ctx context.Context, orgID, clusterID string, previous, fresh *Service) (*Service, context.Context) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	current := false
	for _, entry := range registry.entries {
		if entry.Info.ID == clusterID && entry.Service == previous {
			current = true
			break
		}
	}
	if registry.closed || !current || ctx.Err() != nil {
		return nil, nil
	}
	if fresh != previous {
		for key, old := range registry.services {
			if old.identity == previous.identity {
				delete(registry.services, key)
			}
		}
		for position := range registry.entries {
			old := registry.entries[position].Service
			if old != nil && old.identity == previous.identity {
				registry.entries[position].Service = fresh.Scoped(old.Scope())
			}
		}
		clear(registry.summaries)
		if registry.base != nil && registry.base.identity == previous.identity {
			registry.base = fresh
		}
	}
	scope := fresh.scope
	scope.OrgID = orgID
	key := scope.OrgID + "\x00" + scope.ClusterID + "\x00" + scope.CredentialID
	service := registry.services[key]
	if service == nil {
		service = fresh.Scoped(scope)
		service.readOrgs = tenancy.TrustedOrgScope(registry.bootScope, orgID).OrgIDs()
		registry.services[key] = service
	}
	return service, registry.captureContext
}

// replacedCredentialOffered reports whether a user request may start a
// rebuild before the backoff ends: the credential source now offers a
// credential other than the one this retired epoch held and not yet tried
// early. Early rebuilds are spaced by a step that starts at the backoff's
// first step and doubles with each one, and none starts while the cluster
// asked Versus to back off.
func (service *Service) replacedCredentialOffered(ctx context.Context) bool {
	if service.client == nil || service.client.credentials == nil {
		return false
	}
	now := service.recovery.now()
	service.client.backoffMu.Lock()
	throttled := time.Now().Before(service.client.backoffUntil)
	service.client.backoffMu.Unlock()
	if throttled || !service.recovery.earlyCheckDue(now) {
		return false
	}
	header, err := service.client.credentials.Authorization(ctx)
	if err != nil || header == "" {
		return false
	}
	certificate, err := service.client.credentials.ClientCertificate(&tls.CertificateRequestInfo{})
	if err != nil {
		return false
	}
	service.identity.mu.Lock()
	held := service.identity.fingerprint
	service.identity.mu.Unlock()
	return service.recovery.takeEarlyAttempt(now, credentialFingerprint(header, certificate), held)
}

// acquireForRequest takes the cluster's resolve lock for a user request.
// While the gate is closed or a credential rebuild is in flight, the request
// gets the held answer at once instead of queueing behind the rebuild.
func acquireForRequest(ctx context.Context, gate chan struct{}, recovery *clusterRecovery, orgID string) error {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if gated := recovery.requestGateError(orgID); gated != nil {
			return gated
		}
		select {
		case gate <- struct{}{}:
			return nil
		default:
		}
		if recovery.attemptInFlight() {
			return recovery.gatedError(orgID)
		}
		select {
		case gate <- struct{}{}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (registry *ServiceRegistry) Resolve(scope Scope) *Service {
	service, _ := registry.ResolveCluster(scope.OrgID, scope.ClusterID)
	return service
}

// ResolveOrg inherits the configured cluster and credential while changing org scope.
func (registry *ServiceRegistry) ResolveOrg(orgID string) *Service {
	if registry == nil {
		return nil
	}
	registry.mu.Lock()
	clusterID := ""
	hasEntry := len(registry.entries) > 0
	if hasEntry {
		clusterID = registry.entries[0].Info.ID
	}
	registry.mu.Unlock()
	if !hasEntry {
		return nil
	}
	service, _ := registry.ResolveCluster(orgID, clusterID)
	return service
}

// InvalidateDiscovery expires only this service's scoped discovery generation.
func (service *Service) InvalidateDiscovery() {
	service.mu.Lock()
	delete(service.cache, service.cacheKey())
	service.mu.Unlock()
}

// Discover builds a preferred-version resource registry with partial failures.
func (service *Service) Discover(ctx context.Context) (result Discovery, resultErr error) {
	if err := service.validateCredential(ctx); err != nil {
		return Discovery{}, err
	}
	ctx, cancelIdentity := service.credentialContext(ctx)
	defer cancelIdentity()
	credentialCtx := ctx
	// roundTripTimeout keeps a group-list failure whose deadline fired inside
	// the Kubernetes round trip. The discovery records it as partial and goes
	// on; when the closing check then meets the same spent deadline, the
	// answer still names the API server, not Versus.
	var roundTripTimeout error
	// closeDiscovery is the last word on a discovery: a failed one returns no
	// resources, and the credential is checked once more. A discovery that
	// already failed because its request's deadline passed keeps that
	// failure; the check would only repeat the deadline. A retired credential
	// cancels credentialCtx instead, and the check still names it.
	closed := false
	closeDiscovery := func(result Discovery, resultErr error) (Discovery, error) {
		closed = true
		if resultErr != nil {
			result = Discovery{}
		}
		if resultErr != nil && errors.Is(credentialCtx.Err(), context.DeadlineExceeded) {
			return result, resultErr
		}
		if err := service.validateCredential(credentialCtx); err != nil {
			if roundTripTimeout != nil && errors.Is(err, context.DeadlineExceeded) && errors.Is(credentialCtx.Err(), context.DeadlineExceeded) {
				return Discovery{}, roundTripTimeout
			}
			return Discovery{}, err
		}
		return result, resultErr
	}
	defer func() {
		if !closed {
			result, resultErr = closeDiscovery(result, resultErr)
		}
	}()
	ctx, cancel := withOperationBudget(discoveryRead(ctx), defaultOperationTimeout, discoveryRequests, defaultOperationBytes, defaultOperationItems)
	defer cancel()
	key := service.cacheKey()
	service.mu.Lock()
	if cached, ok := service.cache[key]; ok && time.Now().Before(cached.expires) {
		service.mu.Unlock()
		return cloneDiscovery(cached.discovery), nil
	}
	if running := service.discoveryCalls[key]; running != nil {
		service.mu.Unlock()
		select {
		case <-ctx.Done():
			return Discovery{}, ctx.Err()
		case <-running.done:
			return cloneDiscovery(running.result), running.err
		}
	}
	if service.discoveryCalls == nil {
		service.discoveryCalls = map[string]*discoveryCall{}
	}
	call := &discoveryCall{done: make(chan struct{})}
	service.discoveryCalls[key] = call
	service.mu.Unlock()
	finished := false
	defer func() {
		// Requests sharing this discovery get exactly what it returns, after
		// its closing check, and an error when it panicked.
		shared, sharedErr := Discovery{}, safego.ErrPanic
		defer func() {
			service.mu.Lock()
			defer service.mu.Unlock()
			call.result, call.err = cloneDiscovery(shared), sharedErr
			delete(service.discoveryCalls, key)
			close(call.done)
		}()
		if finished {
			result, resultErr = closeDiscovery(result, resultErr)
			shared, sharedErr = result, resultErr
		}
	}()
	discovery := Discovery{ObservedAt: time.Now().UTC()}
	type apiVersions struct {
		Versions []string `json:"versions"`
	}
	var core apiVersions
	if err := service.client.GetJSON(ctx, "/api", &core); err != nil {
		finished = true
		return Discovery{}, err
	}
	if containsString(core.Versions, "v1") {
		service.discoverVersion(ctx, "", "v1", "/api/v1", &discovery)
	}
	type groupVersion struct {
		GroupVersion string `json:"groupVersion"`
		Version      string `json:"version"`
	}
	type apiGroup struct {
		Name             string         `json:"name"`
		PreferredVersion groupVersion   `json:"preferredVersion"`
		Versions         []groupVersion `json:"versions"`
	}
	var groups struct {
		Groups []apiGroup `json:"groups"`
	}
	if err := service.client.GetJSON(ctx, "/apis", &groups); err != nil {
		if isKubernetesTimeout(err) {
			roundTripTimeout = err
		}
		discovery.Partial = append(discovery.Partial, PartialFailure{Class: errorClass(err)})
	} else {
		for _, group := range groups.Groups {
			versions := append([]groupVersion{group.PreferredVersion}, group.Versions...)
			seen := make(map[string]bool)
			groupPartialBefore := len(discovery.Partial)
			for _, version := range versions {
				if version.Version == "" || seen[version.Version] {
					continue
				}
				seen[version.Version] = true
				before := len(discovery.Resources)
				service.discoverVersion(ctx, group.Name, version.Version, "/apis/"+url.PathEscape(group.Name)+"/"+url.PathEscape(version.Version), &discovery)
				if len(discovery.Resources) > before {
					retainUnreadableVersions(&discovery, groupPartialBefore)
					break
				}
			}
		}
	}
	sort.SliceStable(discovery.Resources, func(i, j int) bool { return discovery.Resources[i].ID < discovery.Resources[j].ID })
	cacheTTL := service.ttl
	if len(discovery.Partial) > 0 && cacheTTL > partialDiscoveryTTL {
		cacheTTL = partialDiscoveryTTL
	}
	service.mu.Lock()
	service.cache[key] = discoveryCacheEntry{discovery: cloneDiscovery(discovery), expires: time.Now().Add(cacheTTL)}
	service.mu.Unlock()
	finished = true
	return discovery, nil
}

func (service *Service) discoverVersion(ctx context.Context, group, version, apiPath string, output *Discovery) {
	var list struct {
		Resources []struct {
			Name       string   `json:"name"`
			Kind       string   `json:"kind"`
			Namespaced bool     `json:"namespaced"`
			ShortNames []string `json:"shortNames"`
			Verbs      []string `json:"verbs"`
		} `json:"resources"`
	}
	if err := service.client.GetJSON(ctx, apiPath, &list); err != nil {
		output.Partial = append(output.Partial, PartialFailure{Scope: "discovery", GroupVersion: resourceID(group, version, ""), Class: errorClass(err)})
		return
	}
	for _, item := range list.Resources {
		if strings.Contains(item.Name, "/") || !containsString(item.Verbs, "get") || !containsString(item.Verbs, "list") {
			continue
		}
		output.Resources = append(output.Resources, ResourceDefinition{ID: resourceID(group, version, item.Name), Group: group, Version: version, Resource: item.Name, Kind: item.Kind, Namespaced: item.Namespaced, Aliases: append([]string(nil), item.ShortNames...), Verbs: append([]string(nil), item.Verbs...), Available: true})
	}
}

// optionalKindQueued reports whether discovery serves a listable type that the
// paced optional reads have not reached yet.
func (service *Service) optionalKindQueued(generation inventoryGeneration, id string) bool {
	if generation.Discovery == nil || service.resourceExcluded(id) {
		return false
	}
	for _, definition := range canonicalInventoryResources(generation.Discovery.Resources) {
		if definition.ID == id {
			return true
		}
	}
	return false
}

// CachedResources serves display pages over the complete projected inventory.
func (service *Service) CachedResources(ctx context.Context, options ListOptions) (ResourcePage, error) {
	if options.ResourceID == "" || len(options.Continue) > 4096 || options.Namespace != "" && !safeSegment(options.Namespace) || !safeSelector(options.Labels) || !safeSelector(options.Fields) {
		return ResourcePage{}, ErrInvalidArguments
	}
	var page ResourcePage
	var err error
	if indexedKind(options.ResourceID) != "" {
		page, err = service.cachedList(ctx, options)
	} else {
		generation, readErr := service.readInventory(ctx)
		if readErr != nil {
			return page, readErr
		}
		page = ResourcePage{Items: []ProjectedResource{}, Sync: service.withSyncProgress(SyncStatus{State: "syncing"})}
		_, listed := generation.ResourceStatus[options.ResourceID]
		queued := !listed && len(generation.View.Kinds) > 0 && (generation.PendingDiscovery || service.optionalKindQueued(generation, options.ResourceID))
		if queued {
			// The core generation is published but this type is not listed
			// yet, either because other API groups are not discovered or
			// because its read is paced to a later cycle: it is loading, not
			// empty.
			page.Sync = SyncStatus{State: "partial", Partial: true, Pending: []string{options.ResourceID}, PendingKinds: generation.pendingKinds()}
		}
		if state, exists := generation.ResourceStatus[options.ResourceID]; exists {
			page.Sync = SyncStatus{State: state.State, Partial: state.Partial}
			if !state.ObservedAt.IsZero() {
				page.Sync.AgeSeconds = max(0, time.Since(state.ObservedAt).Seconds())
			}
			if page.Sync.State == "ready" && !state.ObservedAt.IsZero() && time.Since(restartAge(state.ObservedAt, service.inventoryFreshFloor(), 10*time.Minute)) > 10*time.Minute {
				page.Sync.State, page.Sync.Partial = "stale", true
			}
			if state.Error != "" {
				page.Partial = append(page.Partial, PartialFailure{ResourceID: options.ResourceID, Class: state.Error})
			}
			if state.Error != "forbidden" && state.Error != "unauthorized" {
				page.Items = append(page.Items, generation.Resources[options.ResourceID]...)
			}
		} else if len(generation.View.Kinds) > 0 && !queued {
			return page, ErrNotFound
		}
	}
	if err != nil {
		return page, err
	}
	filtered := make([]ProjectedResource, 0, len(page.Items))
	for _, item := range page.Items {
		matches, matchErr := cachedSelectorMatches(item, options.Labels, options.Fields)
		if matchErr != nil {
			return ResourcePage{}, matchErr
		}
		if matches && (options.Namespace == "" || item.Namespace == options.Namespace) {
			filtered = append(filtered, item)
		}
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Namespace != filtered[j].Namespace {
			return filtered[i].Namespace < filtered[j].Namespace
		}
		if filtered[i].Name != filtered[j].Name {
			return filtered[i].Name < filtered[j].Name
		}
		return filtered[i].UID < filtered[j].UID
	})
	limit := options.Limit
	if limit <= 0 || limit > maxPageSize {
		limit = defaultPageSize
	}
	rows := make([]string, len(filtered))
	for position, item := range filtered {
		rows[position] = projectedResourceIdentity(item)
	}
	filters := struct{ ResourceID, Namespace, Labels, Fields string }{options.ResourceID, options.Namespace, options.Labels, options.Fields}
	cursor, err := bindSnapshotCursor("resources", service.indexScope(), filters, rows)
	if err != nil {
		return ResourcePage{}, err
	}
	start, end, next, err := cursor.window(options.Continue, limit, len(filtered))
	if err != nil {
		return ResourcePage{}, err
	}
	page.Items, page.Continue = filtered[start:end], next
	page.Total, page.Limit = len(filtered), limit
	return page, nil
}

// List reads one discovered resource page and safely projects every item.
func (service *Service) List(ctx context.Context, options ListOptions) (ResourcePage, error) {
	page, _, err := service.listPage(ctx, options)
	return page, err
}

func (service *Service) listPage(ctx context.Context, options ListOptions) (ResourcePage, int, error) {
	if err := service.validateCredential(ctx); err != nil {
		return ResourcePage{}, 0, err
	}
	ctx, cancelIdentity := service.credentialContext(ctx)
	defer cancelIdentity()
	ctx, cancel := ensureOperationBudget(ctx)
	defer cancel()
	if len(options.Continue) > 4096 {
		return ResourcePage{}, 0, ErrInvalidArguments
	}
	definition, err := service.resolve(ctx, options.ResourceID)
	if err != nil {
		return ResourcePage{}, 0, err
	}
	apiPath, err := resourcePath(definition, options.Namespace, "")
	if err != nil {
		return ResourcePage{}, 0, err
	}
	limit := options.Limit
	if limit <= 0 {
		limit = defaultPageSize
	}
	if limit > maxPageSize {
		limit = maxPageSize
	}
	query := url.Values{}
	if options.Labels != "" {
		if !safeSelector(options.Labels) {
			return ResourcePage{}, 0, ErrInvalidArguments
		}
		query.Set("labelSelector", options.Labels)
	}
	if options.Fields != "" {
		if !safeSelector(options.Fields) {
			return ResourcePage{}, 0, ErrInvalidArguments
		}
		query.Set("fieldSelector", options.Fields)
	}
	if options.Continue != "" {
		query.Set("continue", options.Continue)
	}
	for {
		query.Set("limit", strconv.Itoa(limit))
		var raw struct {
			Items    []map[string]any `json:"items"`
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
		}
		if err := service.client.GetJSON(ctx, apiPath+"?"+query.Encode(), &raw); err != nil {
			if errors.Is(err, ErrResponseTooLarge) && limit > minimumPageSize {
				limit = max(minimumPageSize, limit/2)
				continue
			}
			return ResourcePage{}, limit, err
		}
		result := ResourcePage{Truncated: raw.Metadata.Continue != ""}
		if len(raw.Metadata.Continue) <= 4096 {
			result.Continue = raw.Metadata.Continue
		} else {
			result.Partial = append(result.Partial, PartialFailure{ResourceID: definition.ID, Scope: "pagination", Class: "cursor_limit"})
		}
		itemLimit := operationBudgetFrom(ctx).takeItems(len(raw.Items))
		if itemLimit < len(raw.Items) {
			raw.Items = raw.Items[:itemLimit]
			result.Truncated = true
			result.Continue = ""
			result.Omitted = append(result.Omitted, definition.ID, "budget_exhausted")
			result.Partial = append(result.Partial, PartialFailure{ResourceID: definition.ID, Scope: "operation", Class: "budget_exhausted"})
		}
		encodedBytes := 0
		for index, item := range raw.Items {
			if index >= limit {
				result.Truncated = true
				result.Continue = ""
				result.Omitted = appendUnique(result.Omitted, "item_limit")
				result.Partial = append(result.Partial, PartialFailure{ResourceID: definition.ID, Scope: "projection", Class: "item_limit"})
				break
			}
			projected := service.projectResource(definition, item)
			encoded, _ := json.Marshal(projected)
			if encodedBytes+len(encoded) > maxResultBytes {
				result.Truncated = true
				result.EncodedTruncated = true
				result.Continue = ""
				result.Omitted = appendUnique(result.Omitted, definition.ID)
				result.Omitted = appendUnique(result.Omitted, "encoded_result_size")
				result.Partial = append(result.Partial, PartialFailure{ResourceID: definition.ID, Scope: "projection", Class: "encoded_result_size"})
				break
			}
			encodedBytes += len(encoded)
			result.Items = append(result.Items, projected)
		}
		return result, limit, nil
	}
}

func (service *Service) Overview(ctx context.Context) (Overview, error) {
	// The generation is read first, so the answer is never stamped newer
	// than the inventory it shows.
	revision, sequence := service.historyGeneration(ctx)
	answer, err := service.overview(ctx)
	if err == nil {
		answer.Revision, answer.EvidenceSequence = revision, sequence
	}
	return answer, err
}

func (service *Service) overview(ctx context.Context) (Overview, error) {
	generationPinned, pinErr := service.readInventory(ctx)
	if pinErr != nil {
		return Overview{}, pinErr
	}
	if len(generationPinned.View.Records) > 0 {
		// The summary is drawn from stored rows, on a replica that does not
		// collect as much as on the one that does: it is served only while
		// the identity may still read the cluster's workloads.
		if err := service.authorizeStoredRead(pinInventory(ctx, generationPinned)); err != nil {
			return Overview{}, err
		}
	}
	ctx = pinInventory(ctx, generationPinned)
	ctx, cancel := ensureOperationBudgetRequests(ctx, overviewOperationRequests)
	defer cancel()
	result := Overview{Connector: "kubernetes", ClusterID: service.scope.ClusterID, ObservedAt: time.Now().UTC(), UsageSource: "unavailable", MetricsStatus: "unavailable", Sync: SyncStatus{State: "direct"}}
	view, status, err := service.CachedIndexSnapshot(ctx, "Node", "Pod", "Namespace", "Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob")
	if err != nil {
		return result, err
	}
	result.Sync = SyncStatus{State: status.State, AgeSeconds: status.AgeSeconds, Partial: status.Partial, Progress: status.Progress, Pending: status.Pending, PendingKinds: status.PendingKinds}
	generation, generationErr := service.readInventory(ctx)
	if generationErr != nil {
		return result, generationErr
	}
	result.ObservedAt = snapshotObservedAt(generation)
	result.Partial = append(result.Partial, generation.DiscoveryPartial...)
	usage, usageErr := service.cachedUsage(ctx, "", false)
	if usageErr != nil {
		result.Partial = append(result.Partial, PartialFailure{ResourceID: "metrics.k8s.io", Class: errorClass(usageErr)})
	} else {
		result.Partial = append(result.Partial, usage.Partial...)
		result.Truncated = result.Truncated || usage.Truncated
		for _, omitted := range usage.Omitted {
			result.Omitted = appendUnique(result.Omitted, omitted)
		}
		selected := usage.NodeMetrics
		if selected.Total > 0 && selected.Complete {
			result.UsageSource = "node_metrics"
		} else if usage.PodMetrics.Total > 0 && usage.PodMetrics.Complete {
			selected = usage.PodMetrics
			result.UsageSource = "pod_metrics"
		} else if usage.NodeMetrics.Total > 0 {
			result.UsageSource = "node_metrics"
		} else if usage.PodMetrics.Total > 0 {
			selected = usage.PodMetrics
			result.UsageSource = "pod_metrics"
		}
		if selected.Total > 0 {
			if selected.Complete {
				result.MetricsStatus = selected.Availability
				result.MetricsFresh = selected.Fresh
				result.UsageCPU = selected.CPU
				result.UsageMemory = selected.Memory
				result.MetricsObservedAt = selected.ObservedAt
			} else {
				result.MetricsStatus = "partial"
			}
		}
	}
	requestedCPU, limitedCPU := new(big.Rat), new(big.Rat)
	requestedMemory, limitedMemory := new(big.Rat), new(big.Rat)
	allocatableCPU, allocatableMemory := new(big.Rat), new(big.Rat)
	apply := map[string]func(ProjectedResource){
		"Node": func(item ProjectedResource) {
			result.Nodes++
			if conditionTrue(item.Conditions, "Ready") {
				result.ReadyNodes++
			}
			addSummaryQuantity(allocatableCPU, item.Summary, "allocatable_cpu")
			addSummaryQuantity(allocatableMemory, item.Summary, "allocatable_memory")
		},
		"Pod": func(item ProjectedResource) {
			result.Pods++
			if item.Summary["phase"] == "Running" {
				result.RunningPods++
			}
			if item.Summary["phase"] == "Succeeded" || item.Summary["phase"] == "Failed" {
				return
			}
			addSummaryQuantity(requestedCPU, item.Summary, "requested_cpu")
			addSummaryQuantity(limitedCPU, item.Summary, "limited_cpu")
			addSummaryQuantity(requestedMemory, item.Summary, "requested_memory")
			addSummaryQuantity(limitedMemory, item.Summary, "limited_memory")
		},
		"Namespace": func(item ProjectedResource) {
			result.Namespaces++
			if phase := summaryString(item.Summary, "phase"); phase == "" || phase == "Active" {
				result.ActiveNamespaces++
			}
		},
		"Deployment":  func(ProjectedResource) { result.Workloads++ },
		"StatefulSet": func(ProjectedResource) { result.Workloads++ },
		"DaemonSet":   func(ProjectedResource) { result.Workloads++ },
		"Job":         func(ProjectedResource) { result.Workloads++ },
		"CronJob":     func(ProjectedResource) { result.Workloads++ },
	}
	for _, record := range view.Records {
		if consume := apply[record.Kind]; consume != nil {
			consume(projectedIndexRecord(record))
		}
	}
	for kind, state := range status.Kinds {
		if state.Error != "" {
			result.Partial = append(result.Partial, PartialFailure{ResourceID: indexedResourceIDs[kind], Class: state.Error})
		}
	}
	result.RequestedCPU, result.LimitedCPU, result.AllocatableCPU = rationalString(requestedCPU), rationalString(limitedCPU), rationalString(allocatableCPU)
	result.RequestedMemory, result.LimitedMemory, result.AllocatableMemory = rationalString(requestedMemory), rationalString(limitedMemory), rationalString(allocatableMemory)
	result.Partial = presentPartialFailures(result.Partial)
	result.Sync.Partial = result.Sync.Partial || result.Truncated || len(result.Partial) > 0
	clusterWide, readable := readableNamespaceScope(generation)
	result.ClusterWide, result.ReadableNamespaces = clusterWide, readable
	return result, nil
}

// Get reads and safely projects one discovered Kubernetes resource.
func (service *Service) Get(ctx context.Context, resourceID, namespace, name string) (ProjectedResource, error) {
	ctx, cancel := ensureOperationBudget(ctx)
	defer cancel()
	if !safeSegment(name) || namespace != "" && !safeSegment(namespace) {
		return ProjectedResource{}, ErrInvalidArguments
	}
	ctx, _, err := service.withDiscovery(ctx)
	if err != nil {
		return ProjectedResource{}, err
	}
	definition, err := service.resolve(ctx, resourceID)
	if err != nil {
		return ProjectedResource{}, err
	}
	apiPath, err := resourcePath(definition, namespace, name)
	if err != nil {
		return ProjectedResource{}, err
	}
	var raw map[string]any
	if err := service.client.GetJSON(ctx, apiPath, &raw); err != nil {
		return ProjectedResource{}, err
	}
	return service.projectResource(definition, raw), nil
}

func projectedIndexRecord(record kubeindex.Record) ProjectedResource {
	summary := make(map[string]any, len(record.Summary))
	for key, value := range record.Summary {
		summary[key] = value
	}
	conditions := []Condition{}
	if record.Kind == "Node" {
		status := "False"
		if record.NodeReady {
			status = "True"
		}
		conditions = append(conditions, Condition{Type: "Ready", Status: status})
	}
	result := ProjectedResource{Kind: record.Kind, Summary: summary, Conditions: conditions}
	if record.Summary["labels_partial"] == "true" {
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "labels")
	}
	if record.Summary["references_partial"] == "true" {
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "references")
	}
	return result
}

func projectedWorkloadIndexRecord(record kubeindex.Record) ProjectedResource {
	projected := projectedIndexRecord(record)
	projected.ResourceID = indexedResourceIDs[record.Kind]
	projected.APIVersion, projected.CreatedAt = record.APIVersion, record.CreatedAt
	projected.Kind, projected.Namespace, projected.Name, projected.UID = record.Kind, record.Namespace, record.Name, record.UID
	if record.NodeName != "" {
		projected.Summary["node"] = record.NodeName
	}
	projected.Labels = record.Labels
	for _, owner := range record.Owners {
		projected.Owners = append(projected.Owners, ObjectRef{Kind: owner.Kind, Namespace: owner.Namespace, Name: owner.Name, UID: owner.UID})
	}
	return projected
}

// Usage returns bounded pod and node Metrics API samples with freshness metadata.
func (service *Service) Usage(ctx context.Context, namespace string, limit int) (Usage, error) {
	result, err := service.UsagePage(ctx, namespace, limit, "")
	result.Truncated = result.Next != ""
	return result, err
}

// UsagePage applies display paging without changing complete cached totals.
func (service *Service) UsagePage(ctx context.Context, namespace string, limit int, cursor string) (Usage, error) {
	result, err := service.cachedUsage(ctx, namespace, true)
	if err != nil {
		return result, err
	}
	if limit <= 0 || limit > maxPageSize {
		limit = maxPageSize
	}
	var continuation struct {
		ObservedAt time.Time
		Namespace  string
		Offset     int
	}
	offset := ""
	if cursor != "" {
		if len(cursor) > 4096 {
			return Usage{}, ErrInvalidArguments
		}
		raw, decodeErr := base64.RawURLEncoding.DecodeString(cursor)
		if decodeErr != nil || json.Unmarshal(raw, &continuation) != nil || continuation.Namespace != namespace || !continuation.ObservedAt.Equal(result.ObservedAt) || continuation.Offset < 0 {
			return Usage{}, ErrInvalidArguments
		}
		offset = strconv.Itoa(continuation.Offset)
	}
	start, end, next, err := pageWindow(offset, limit, max(len(result.Pods), len(result.Nodes)))
	if err != nil {
		return Usage{}, err
	}
	result.Pods = result.Pods[min(start, len(result.Pods)):min(end, len(result.Pods))]
	result.Nodes = result.Nodes[min(start, len(result.Nodes)):min(end, len(result.Nodes))]
	if next != "" {
		continuation.ObservedAt, continuation.Namespace, continuation.Offset = result.ObservedAt, namespace, end
		raw, _ := json.Marshal(continuation)
		result.Next = base64.RawURLEncoding.EncodeToString(raw)
	}
	return result, nil
}

func (service *Service) cachedUsage(ctx context.Context, namespace string, includeSamples bool) (Usage, error) {
	if namespace != "" && !safeSegment(namespace) {
		return Usage{}, ErrInvalidArguments
	}
	generation, err := service.readInventory(ctx)
	if err != nil {
		return Usage{}, err
	}
	result := generation.Usage
	if result.Availability == "" {
		result.Availability = "syncing"
	}
	if includeSamples {
		result.Pods = append([]ResourceUsage(nil), result.Pods...)
		result.Nodes = append([]ResourceUsage(nil), result.Nodes...)
	} else {
		result.Pods, result.Nodes = nil, nil
	}
	if namespace != "" && (generation.Usage.PodMetrics.Total > 0 || generation.Usage.PodMetrics.Complete) {
		filtered := result.Pods[:0]
		for _, sample := range result.Pods {
			if sample.Namespace == namespace {
				filtered = append(filtered, sample)
			}
		}
		result.Pods = filtered
		result.PodMetrics = summarizeMetricsSource(filtered, time.Now().UTC())
		result.PodMetrics.Complete = generation.Usage.PodMetrics.Complete
		if !result.PodMetrics.Complete {
			result.PodMetrics.Availability, result.PodMetrics.Fresh = "partial", false
		}
	}
	result.PodMetrics.Fresh = result.PodMetrics.Fresh && (result.PodMetrics.ObservedAt == nil || time.Since(*result.PodMetrics.ObservedAt) < 5*time.Minute)
	result.NodeMetrics.Fresh = result.NodeMetrics.Fresh && (result.NodeMetrics.ObservedAt == nil || time.Since(*result.NodeMetrics.ObservedAt) < 5*time.Minute)
	result.Fresh = result.Fresh && (result.PodMetrics.Total == 0 || result.PodMetrics.Fresh) && (result.NodeMetrics.Total == 0 || result.NodeMetrics.Fresh)
	result.Metrics = metricsAPIState(generation.Usage, result.Availability)
	return result, nil
}

// metricsAPIState names, in one word, why usage is or is not shown.
func metricsAPIState(usage Usage, availability string) string {
	if containsString(usage.Omitted, "metrics.k8s.io~v1beta1~pods") && containsString(usage.Omitted, "metrics.k8s.io~v1beta1~nodes") {
		return "not_installed"
	}
	if availability == "syncing" {
		return "syncing"
	}
	if usage.PodMetrics.Total > 0 || usage.NodeMetrics.Total > 0 {
		return "available"
	}
	denied, failed := 0, 0
	for _, failure := range usage.Partial {
		if !strings.HasPrefix(failure.ResourceID, "metrics.k8s.io") {
			continue
		}
		failed++
		if failure.Class == "forbidden" {
			denied++
		}
	}
	switch {
	case failed > 0 && denied == failed:
		return "forbidden"
	case failed > 0 || availability == "unavailable":
		return "unavailable"
	}
	return "available"
}

func summarizeMetricsSource(metrics []ResourceUsage, observedAt time.Time) MetricsSourceStatus {
	status := MetricsSourceStatus{Availability: "available", Fresh: true, Total: len(metrics)}
	cpu, memory := new(big.Rat), new(big.Rat)
	cutoff := observedAt.Add(-5 * time.Minute)
	for _, metric := range metrics {
		if metric.Timestamp.IsZero() || metric.Timestamp.Before(cutoff) {
			status.Availability = "stale"
			status.Fresh = false
		}
		if parsed, ok := new(big.Rat).SetString(metric.CPU); ok {
			cpu.Add(cpu, parsed)
		}
		if parsed, ok := new(big.Rat).SetString(metric.Memory); ok {
			memory.Add(memory, parsed)
		}
		if !metric.Timestamp.IsZero() && (status.ObservedAt == nil || metric.Timestamp.After(*status.ObservedAt)) {
			timestamp := metric.Timestamp
			status.ObservedAt = &timestamp
		}
	}
	status.CPU = rationalString(cpu)
	status.Memory = rationalString(memory)
	return status
}

// PodLogs reads one bounded pod log stream, optionally selecting a container.
func (service *Service) PodLogs(ctx context.Context, namespace, pod, container string, previous bool, sinceSeconds, tailLines int) (PodLogs, error) {
	return service.podLogs(ctx, namespace, pod, container, previous, sinceSeconds, tailLines, false)
}

type podLogBounds struct {
	SinceTime  time.Time
	LimitBytes int
}

// MaxLogClockSkew bounds how far ahead of this server a log timestamp may be
// before it is refused. A container's clock runs a little ahead of the server's
// often enough that a resume a few seconds in the future is a clock difference,
// not a request for logs that cannot exist yet; anything further ahead is.
const MaxLogClockSkew = 2 * time.Minute

// logReadWindow is how far back this connector reads logs. Every resume point,
// whichever shape it arrives in, is measured against this floor before it is
// used, so a caller can neither ask for logs older than the window nor widen it
// by handing back an edited resume state.
const logReadWindow = 24 * time.Hour

// logReadFloor is the oldest time a read may start from. A resume state that
// carries line positions can lag the watermark it is anchored to by the resume
// overlap, so the floor allows that overlap before a start is clamped.
func logReadFloor(now time.Time) time.Time {
	return now.Add(-logReadWindow - logResumeOverlap)
}

// clampCursorStart pulls a resume point a cursor asks its read to start from
// back inside the read window. A Pod that has been quiet for longer than the
// window still issued the cursor its viewer holds, so the resume is served
// rather than refused; the read itself starts no earlier than the floor, which
// is what the window bounds. The second result reports that the clamp dropped
// part of the span the cursor asked for, so the stream can say the replay may
// have a gap. A resume timestamp the viewer sent directly is not clamped here
// and is still refused when it falls outside the window.
func clampCursorStart(start time.Time, now time.Time) (time.Time, bool) {
	if floor := logReadFloor(now); start.Before(floor) {
		return floor, true
	}
	return start, false
}

// boundedSinceTime clamps a caller-supplied resume timestamp into the window
// this connector serves. A timestamp inside the window is used as given, one a
// little ahead of the server is clamped to now so the read still resumes, and a
// timestamp further ahead than the tolerated skew or older than the window is
// refused. Clamping never widens the window: the result is never after now and
// never more than a day before it.
func boundedSinceTime(value time.Time, now time.Time) (time.Time, bool) {
	if value.IsZero() || now.Sub(value) > logReadWindow {
		return time.Time{}, false
	}
	if value.After(now) {
		if value.Sub(now) > MaxLogClockSkew {
			return time.Time{}, false
		}
		return now, true
	}
	return value, true
}

// clampDerivedSinceTime pulls a start this connector derived itself back inside
// the read window. A workload source starts just before the viewer's watermark
// so a line written across the reconnect boundary is replayed instead of lost;
// a viewer resuming at the very edge of the window therefore derives a start a
// little before the floor. That start is clamped to the floor, and the read
// serves the whole window, instead of failing a request validation already
// accepted. The floor does not move: the result is never older than a day, and a
// timestamp the viewer sent directly is still held to the window as it was.
func clampDerivedSinceTime(value time.Time, now time.Time) time.Time {
	if floor := now.Add(-logReadWindow); value.Before(floor) {
		return floor
	}
	return value
}

func (service *Service) podLogs(ctx context.Context, namespace, pod, container string, previous bool, sinceSeconds, tailLines int, timestamps bool, bounds ...podLogBounds) (PodLogs, error) {
	if err := service.validateCredential(ctx); err != nil {
		return PodLogs{}, err
	}
	ctx, cancelIdentity := service.credentialContext(ctx)
	defer cancelIdentity()
	ctx, cancel := ensureOperationBudget(ctx)
	defer cancel()
	options := podLogBounds{}
	if len(bounds) > 1 {
		return PodLogs{}, ErrInvalidArguments
	}
	if len(bounds) == 1 {
		options = bounds[0]
	}
	if options.LimitBytes < 0 || options.LimitBytes > maxPodLogBytes {
		return PodLogs{}, ErrInvalidArguments
	}
	if !options.SinceTime.IsZero() {
		if sinceSeconds != 0 {
			return PodLogs{}, ErrInvalidArguments
		}
		// A resume timestamp a little ahead of this server is a container clock
		// difference, so it is clamped rather than refused; the query carries the
		// clamped value, never the future one.
		clamped, ok := boundedSinceTime(options.SinceTime, time.Now())
		if !ok {
			return PodLogs{}, ErrInvalidArguments
		}
		options.SinceTime = clamped
	}
	for _, value := range []string{namespace, pod} {
		if !safeSegment(value) {
			return PodLogs{}, ErrInvalidEndpoint
		}
	}
	if container != "" && !safeSegment(container) {
		return PodLogs{}, ErrInvalidEndpoint
	}
	if sinceSeconds < 0 || sinceSeconds > 86400 {
		return PodLogs{}, ErrInvalidArguments
	}
	if sinceSeconds == 0 {
		sinceSeconds = 3600
	}
	if tailLines < 0 || tailLines > 5000 {
		return PodLogs{}, ErrInvalidArguments
	}
	if tailLines == 0 {
		tailLines = 500
	}
	query := url.Values{"previous": {strconv.FormatBool(previous)}, "sinceSeconds": {strconv.Itoa(sinceSeconds)}, "tailLines": {strconv.Itoa(tailLines)}}
	if previous && len(bounds) == 1 {
		query.Del("sinceSeconds")
	}
	if !options.SinceTime.IsZero() {
		query.Del("sinceSeconds")
		query.Set("sinceTime", options.SinceTime.UTC().Format(time.RFC3339Nano))
	}
	byteLimit := maxPodLogBytes
	if options.LimitBytes > 0 {
		byteLimit = options.LimitBytes
		query.Set("limitBytes", strconv.Itoa(byteLimit))
	}
	if timestamps {
		query.Set("timestamps", "true")
	}
	if container != "" {
		query.Set("container", container)
	}
	release, err := acquireLogRead()
	if err != nil {
		return PodLogs{}, err
	}
	defer release()
	logPath := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/pods/" + url.PathEscape(pod) + "/log?"
	payload, truncated, err := service.client.getBounded(ctx, logPath+query.Encode(), "*/*", int64(byteLimit))
	if err != nil && container == "" && errors.Is(err, ErrInvalidArguments) {
		// Kubernetes refuses a container-less read of a Pod with several
		// containers. The read is retried once against the container kubectl
		// logs would choose; when none can be chosen the refusal stands.
		if resolved := service.resolveLogContainer(ctx, namespace, pod); resolved != "" {
			container = resolved
			query.Set("container", container)
			payload, truncated, err = service.client.getBounded(ctx, logPath+query.Encode(), "*/*", int64(byteLimit))
		}
	}
	if err != nil {
		return PodLogs{}, err
	}
	// Kubelet may honor limitBytes exactly, without an extra byte for the
	// client-side truncation detector. An exhausted cap is not full coverage.
	truncated = truncated || len(payload) >= byteLimit
	text := strings.ToValidUTF8(string(payload), "")
	if service.scrubber != nil {
		text = service.scrubber.Scrub(text)
	}
	return PodLogs{ClusterID: service.scope.ClusterID, Namespace: namespace, Pod: pod, Container: container, Previous: previous, SinceSeconds: sinceSeconds, TailLines: tailLines, Text: text, Truncated: truncated}, nil
}

// ParseQuantity converts a Kubernetes quantity to an exact rational value.
func ParseQuantity(value string) (*big.Rat, error) {
	value = strings.TrimSpace(value)
	match := quantityPattern.FindStringSubmatch(value)
	if match == nil {
		return nil, errors.New("kubernetes: invalid quantity")
	}
	suffixes := []struct {
		suffix     string
		multiplier *big.Rat
	}{
		{"Ki", binaryMultiplier(10)}, {"Mi", binaryMultiplier(20)}, {"Gi", binaryMultiplier(30)},
		{"Ti", binaryMultiplier(40)}, {"Pi", binaryMultiplier(50)}, {"Ei", binaryMultiplier(60)},
		{"m", decimalMultiplier(-3)}, {"u", decimalMultiplier(-6)}, {"n", decimalMultiplier(-9)},
		{"k", decimalMultiplier(3)}, {"K", decimalMultiplier(3)}, {"M", decimalMultiplier(6)},
		{"G", decimalMultiplier(9)}, {"T", decimalMultiplier(12)}, {"P", decimalMultiplier(15)}, {"E", decimalMultiplier(18)},
	}
	multiplier := big.NewRat(1, 1)
	for _, candidate := range suffixes {
		if match[3] == candidate.suffix {
			multiplier = candidate.multiplier
			break
		}
	}
	if match[3] != "" && multiplier.Cmp(big.NewRat(1, 1)) == 0 {
		return nil, errors.New("kubernetes: invalid quantity")
	}
	number, ok := new(big.Rat).SetString(match[1])
	if !ok {
		return nil, errors.New("kubernetes: invalid quantity")
	}
	if match[2] != "" {
		exponent, err := strconv.Atoi(match[2][1:])
		if err != nil || exponent < -100 || exponent > 100 {
			return nil, errors.New("kubernetes: invalid quantity")
		}
		number.Mul(number, decimalMultiplier(exponent))
	}
	return number.Mul(number, multiplier), nil
}

var quantityPattern = regexp.MustCompile(`^([+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+))([eE][+-]?[0-9]+)?([a-zA-Z]*)$`)

func binaryMultiplier(shift uint) *big.Rat {
	return new(big.Rat).SetInt(new(big.Int).Lsh(big.NewInt(1), shift))
}

func decimalMultiplier(exponent int) *big.Rat {
	power := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(abs(exponent))), nil)
	if exponent < 0 {
		return new(big.Rat).SetFrac(big.NewInt(1), power)
	}
	return new(big.Rat).SetInt(power)
}

func abs(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

func (service *Service) resolve(ctx context.Context, id string) (ResourceDefinition, error) {
	definition, _, err := service.resolveWithDiscovery(ctx, id)
	return definition, err
}

// resolveWithDiscovery also returns the discovery it resolved against, so a
// caller can tell a resource discovery could not read from one the cluster does
// not serve. Failures for a version that could not be read are kept out of the
// discovery's partial failures when another version of the group answered, and
// they only travel with the discovery value itself.
func (service *Service) resolveWithDiscovery(ctx context.Context, id string) (ResourceDefinition, Discovery, error) {
	discovery, ok := ctx.Value(discoveryContextKey{}).(Discovery)
	if !ok {
		var err error
		discovery, err = service.Discover(ctx)
		if err != nil {
			return ResourceDefinition{}, Discovery{}, err
		}
	}
	if service.resourceExcluded(id) {
		return ResourceDefinition{}, discovery, errResourceExcluded
	}
	for _, resource := range discovery.Resources {
		if resource.ID == id {
			return resource, discovery, nil
		}
	}
	return ResourceDefinition{}, discovery, ErrNotFound
}

func (service *Service) withDiscovery(ctx context.Context) (context.Context, Discovery, error) {
	if err := service.validateCredential(ctx); err != nil {
		return ctx, Discovery{}, err
	}
	ctx = context.WithValue(ctx, credentialEpochContextKey{}, service)
	if discovery, ok := ctx.Value(discoveryContextKey{}).(Discovery); ok {
		return ctx, discovery, nil
	}
	discovery, err := service.Discover(ctx)
	if err != nil {
		return ctx, Discovery{}, err
	}
	return context.WithValue(ctx, discoveryContextKey{}, discovery), discovery, nil
}

func resourcePath(definition ResourceDefinition, namespace, name string) (string, error) {
	if definition.Namespaced && name != "" && !safeSegment(namespace) {
		return "", ErrInvalidArguments
	}
	if namespace != "" && !safeSegment(namespace) {
		return "", ErrInvalidEndpoint
	}
	if name != "" && !safeSegment(name) {
		return "", ErrInvalidEndpoint
	}
	base := "/api/" + url.PathEscape(definition.Version)
	if definition.Group != "" {
		base = "/apis/" + url.PathEscape(definition.Group) + "/" + url.PathEscape(definition.Version)
	}
	if definition.Namespaced && namespace != "" {
		base += "/namespaces/" + url.PathEscape(namespace)
	}
	base += "/" + url.PathEscape(definition.Resource)
	if name != "" {
		base += "/" + url.PathEscape(name)
	}
	return base, nil
}

func (service *Service) projectResource(definition ResourceDefinition, raw map[string]any) ProjectedResource {
	metadata, _ := raw["metadata"].(map[string]any)
	labels, labelsTruncated := boundedLabels(definition.Kind, metadata["labels"])
	result := ProjectedResource{ResourceID: definition.ID, APIVersion: boundString(stringValue(raw["apiVersion"])), Kind: boundString(stringValue(raw["kind"])), Namespace: boundString(stringValue(metadata["namespace"])), Name: boundString(stringValue(metadata["name"])), UID: boundString(stringValue(metadata["uid"])), Labels: labels}
	result.CreatedAt, _ = time.Parse(time.RFC3339Nano, stringValue(metadata["creationTimestamp"]))
	if definition.Kind == "PodMetrics" || definition.Kind == "NodeMetrics" {
		result.metricsValid = validMetricsSample(definition.Kind, raw)
	}
	if labelsTruncated {
		result.ProjectionTruncated = append(result.ProjectionTruncated, "labels")
	}
	owners := mapSlice(metadata["ownerReferences"])
	if len(owners) > kubeindex.MaxOwners {
		owners = owners[:kubeindex.MaxOwners]
		result.ProjectionTruncated = append(result.ProjectionTruncated, "owners")
	}
	for _, owner := range owners {
		controller, known := owner["controller"].(bool)
		result.Owners = append(result.Owners, ObjectRef{APIVersion: boundString(stringValue(owner["apiVersion"])), Kind: boundString(stringValue(owner["kind"])), Name: boundString(stringValue(owner["name"])), UID: boundString(stringValue(owner["uid"])), controller: controller, controllerKnown: known})
	}
	status, _ := raw["status"].(map[string]any)
	conditions := mapSlice(status["conditions"])
	if len(conditions) > maxProjectionItems {
		conditions = conditions[:maxProjectionItems]
		result.ProjectionTruncated = append(result.ProjectionTruncated, "conditions")
	}
	for _, condition := range conditions {
		result.Conditions = append(result.Conditions, Condition{Type: boundString(stringValue(condition["type"])), Status: boundString(stringValue(condition["status"])), Reason: safeBreakReason(stringValue(condition["reason"])), TransitionAt: breakTimestamp(condition["lastTransitionTime"])})
	}
	result.Summary = safeSummary(definition.Kind, raw, service.scrubber)
	if result.Summary["references_partial"] == true {
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "references")
	}
	if definition.Kind == "Secret" && mapLength(raw["data"]) > maxProjectionItems {
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "data_keys")
	}
	if definition.Kind == "ConfigMap" && mapLength(raw["data"])+mapLength(raw["binaryData"]) > maxProjectionItems {
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "data_keys")
	}
	spec, _ := raw["spec"].(map[string]any)
	podSpec := spec
	if template, ok := spec["template"].(map[string]any); ok {
		if nested, ok := template["spec"].(map[string]any); ok {
			podSpec = nested
		}
	}
	if len(mapSlice(podSpec["containers"])) > maxProjectionItems {
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "containers")
	}
	if len(mapSlice(podSpec["containers"])) > kubeindex.MaxImages {
		// The index keeps fewer container images than the projection does, so
		// the image list is reported as partial rather than silently shortened.
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "images")
	}
	if len(mapSlice(spec["rules"])) > maxProjectionItems {
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "rbac_rules")
	}
	if len(mapSlice(raw["subjects"])) > maxProjectionItems {
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "rbac_subjects")
	}
	if result.Kind == "" {
		result.Kind = definition.Kind
	}
	return enforceProjectionSize(result)
}

// projectIndexRecord projects one object for the index. It applies the index's
// per-record bounds on top of the response bounds, so the record the index
// receives is always one the index can hold.
func (service *Service) projectIndexRecord(definition ResourceDefinition, raw map[string]any) kubeindex.Record {
	record := indexRecord(enforceIndexedRecordBudget(service.projectResource(definition, raw)))
	record.SetReferences(fullReferenceSet(raw))
	return record
}

// enforceProjectionSize keeps one projected resource inside the response size
// bounds used by list, search, and detail reads.
func enforceProjectionSize(result ProjectedResource) ProjectedResource {
	encodedSize := func() int { encoded, _ := json.Marshal(result); return len(encoded) }
	if encodedSize() <= maxProjectionBytes {
		return result
	}
	keys := make([]string, 0, len(result.Summary))
	for key := range result.Summary {
		keys = append(keys, key)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))
	for _, key := range keys {
		delete(result.Summary, key)
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "summary")
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "references")
		if encodedSize() <= maxProjectionBytes {
			return result
		}
	}
	labelKeys := make([]string, 0, len(result.Labels))
	for key := range result.Labels {
		labelKeys = append(labelKeys, key)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(labelKeys)))
	for _, key := range labelKeys {
		delete(result.Labels, key)
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "labels")
		if encodedSize() <= maxProjectionBytes {
			return result
		}
	}
	for len(result.Conditions) > 0 && encodedSize() > maxProjectionBytes {
		result.Conditions = result.Conditions[:len(result.Conditions)-1]
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "conditions")
	}
	for len(result.Owners) > 0 && encodedSize() > maxProjectionBytes {
		result.Owners = result.Owners[:len(result.Owners)-1]
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "owners")
	}
	return result
}

// enforceIndexedRecordBudget keeps the projected resource inside the index's
// per-record byte budget. It is a contract, not a best effort: the index refusing
// a record marks its whole kind partial, which under the blocking rule takes the
// cluster down for every view and for live logs, so a projection must always hand
// over a record the index can hold.
//
// Fields give way in one fixed order, from the least load-bearing to the most:
// informational summary values, reference names, labels, non-controller owners,
// container images, selector keys, the remaining summary values, container
// states, and finally container log states. Content that other features
// correlate on is protected while the record can still fit; it is trimmed only
// when nothing else is left, and every field that loses content is marked
// truncated so the loss is visible instead of silent. A Pod's version labels
// and a Node's zone are the exception: they never give way (protectedLabels),
// and are small enough that the fields after them always make the room.
func enforceIndexedRecordBudget(result ProjectedResource) ProjectedResource {
	if len(result.Labels) > kubeindex.MaxLabels {
		result = dropLabelsToBound(result)
	}
	if len(result.Owners) > kubeindex.MaxOwners {
		result.Owners = result.Owners[:kubeindex.MaxOwners]
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "owners")
	}
	if kubeindex.RecordWithinBudget(indexRecord(result)) {
		return result
	}
	// Content that other features correlate on gives way last: a pod's node, a
	// workload's selector, its controller, and its images all drive topology,
	// ownership, and log membership, so the budget is paid first by labels and
	// informational summary fields instead.
	for _, drop := range []func(*ProjectedResource) bool{
		dropInformationalSummaryField,
		dropLastReferenceName,
		dropLastLabel,
		dropNonControllerOwner,
		dropLastImageContainer,
		dropLastSelectorKey,
		dropLastProtectedSummaryField,
		dropLastContainerState,
		dropLastLogContainerState,
	} {
		for drop(&result) {
			if kubeindex.RecordWithinBudget(indexRecord(result)) {
				return result
			}
		}
	}
	return result
}

// protectedLabels are the labels a record of a kind never gives up, because
// nothing else in the record holds what they say and a reader goes wrong
// without them.
//
// A Pod's say which version of its workload it runs: without pod-template-hash
// a Pod whose ReplicaSet is not in the inventory cannot be traced to its
// Deployment, and without controller-revision-hash a StatefulSet's or
// DaemonSet's Pod has no version at all. A Node's says which zone it is in:
// without it a zone fault is not seen as one.
var protectedLabels = map[string][]string{
	"Pod":  {"controller-revision-hash", "pod-template-hash"},
	"Node": {"topology.kubernetes.io/zone"},
}

// podIdentityLabels name the app a Pod belongs to, the most needed first. The
// topology groups, recorded changes and app keys read them by name, and they
// are what a Service usually selects Pods by, so a Pod gives them up only
// after its other labels. They may still go: a Service can select on any
// label, and an owned Pod falls back to its owner's name.
var podIdentityLabels = []string{"app.kubernetes.io/name", "app.kubernetes.io/instance", "app", "app.kubernetes.io/component", "k8s-app", "app.kubernetes.io/part-of"}

// maxLabelValueBytes is the longest label value Kubernetes accepts.
const maxLabelValueBytes = 63

// protectedLabel reports whether a record of this kind must keep the label. A
// value no cluster accepts is not protected, so what is protected stays under
// 300 bytes of the record's budget.
func protectedLabel(kind, key, value string) bool {
	return len(value) <= maxLabelValueBytes && containsString(protectedLabels[kind], key)
}

// labelsInTrimOrder lists label keys from the last to give way to the first:
// protected labels, a Pod's identity labels, then the others in sorted order.
// The order depends only on the labels, so the retained set is the same on
// every cycle.
func labelsInTrimOrder(kind string, labels map[string]string) (keys []string, protected int) {
	keys = make([]string, 0, len(labels))
	ranks := make(map[string]int, len(labels))
	for key, value := range labels {
		keys = append(keys, key)
		ranks[key] = len(podIdentityLabels) + 1
		if protectedLabel(kind, key, value) {
			ranks[key] = 0
			protected++
		} else if position := slices.Index(podIdentityLabels, key); kind == "Pod" && position >= 0 {
			ranks[key] = position + 1
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if left, right := ranks[keys[i]], ranks[keys[j]]; left != right {
			return left < right
		}
		return keys[i] < keys[j]
	})
	return keys, protected
}

// boundedLabels projects an object's labels up to the index bound. An
// object with more labels than that keeps its protected labels, and a Pod its
// identity labels, in place of the highest-sorting others.
func boundedLabels(kind string, raw any) (map[string]string, bool) {
	labels, truncated := boundedStringMap(raw, kubeindex.MaxLabels)
	if !truncated {
		return labels, false
	}
	values, _ := raw.(map[string]any)
	wanted := protectedLabels[kind]
	if kind == "Pod" {
		wanted = slices.Concat(wanted, podIdentityLabels)
	}
	for _, key := range wanted {
		if value, ok := values[key].(string); ok {
			if labels == nil {
				labels = make(map[string]string)
			}
			labels[key] = boundString(value)
		}
	}
	return keepLabels(kind, labels, kubeindex.MaxLabels), true
}

// keepLabels returns the labels that give way last, up to limit.
func keepLabels(kind string, labels map[string]string, limit int) map[string]string {
	if len(labels) <= limit {
		return labels
	}
	keys, _ := labelsInTrimOrder(kind, labels)
	kept := make(map[string]string, limit)
	for _, key := range keys[:limit] {
		kept[key] = labels[key]
	}
	return kept
}

// dropLabelsToBound keeps the labels that give way last, up to the index bound.
func dropLabelsToBound(result ProjectedResource) ProjectedResource {
	result.Labels = keepLabels(result.Kind, result.Labels, kubeindex.MaxLabels)
	result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "labels")
	return result
}

// dropLastLabel removes the label first to give way, never a protected one, and
// marks the label list as partial. Once only protected labels are left, the
// next field in the order pays instead.
func dropLastLabel(result *ProjectedResource) bool {
	keys, protected := labelsInTrimOrder(result.Kind, result.Labels)
	if len(keys) == protected {
		return false
	}
	delete(result.Labels, keys[len(keys)-1])
	result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "labels")
	return true
}

// dropNonControllerOwner removes an owner that does not establish control. The
// controller reference is what ownership chains are built from, so it is never
// dropped for size: a record without it would lose its place in the topology and
// in workload log membership.
func dropNonControllerOwner(result *ProjectedResource) bool {
	for index := len(result.Owners) - 1; index >= 0; index-- {
		owner := result.Owners[index]
		if owner.controller && owner.controllerKnown {
			continue
		}
		result.Owners = append(result.Owners[:index], result.Owners[index+1:]...)
		result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "owners")
		return true
	}
	return false
}

// droppableSummaryFields are the summary values that inform a display without
// being read back into a record field or a correlation. Everything else in the
// summary is protected, including capacity quantities used in overview totals.
// Unknown keys are kept, so a field added later cannot be lost by a bound nobody
// re-checked.
var droppableSummaryFields = map[string]bool{
	"reason": true, "restart_count": true,
	"pod_reason": true, "scheduled_status": true, "scheduled_reason": true, "scheduled_transition_at": true,
	"disruption_status": true, "disruption_reason": true, "disruption_transition_at": true,
	"job_failed_status": true, "job_failed_reason": true, "job_failed_transition_at": true,
	"node_pressure": true, "failed": true,
}

// dropInformationalSummaryField removes the highest-sorting summary value that
// nothing correlates on. It runs before labels and owners so a wide record keeps
// the fields the rest of the product reads.
func dropInformationalSummaryField(result *ProjectedResource) bool {
	keys := make([]string, 0, len(result.Summary))
	for key := range result.Summary {
		if droppableSummaryFields[key] {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return false
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))
	delete(result.Summary, keys[0])
	result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "summary")
	return true
}

func dropLastImageContainer(result *ProjectedResource) bool {
	containers, ok := result.Summary["containers"].([]map[string]any)
	if !ok || len(containers) == 0 {
		return false
	}
	result.Summary["containers"] = containers[:len(containers)-1]
	result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "containers")
	result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "images")
	return true
}

// referenceSummaryFields are the summary keys that hold object references. They
// are the largest repeatable contributor to a record: eight categories of up to
// thirty-two names each, so they give way before labels do.
var referenceSummaryFields = []string{"services", "gateways", "config_maps", "secrets", "persistent_volume_claims", "pods", "service_accounts", "linked_refs"}

// dropLastReferenceName removes one name from the reference category that holds
// the most, and marks the reference list as partial.
func dropLastReferenceName(result *ProjectedResource) bool {
	largestKey, largest := "", 0
	for _, key := range referenceSummaryFields {
		if names := referenceNames(result.Summary[key]); len(names) > largest {
			largestKey, largest = key, len(names)
		}
	}
	if largestKey == "" {
		return false
	}
	names := referenceNames(result.Summary[largestKey])
	names = names[:len(names)-1]
	if len(names) == 0 {
		delete(result.Summary, largestKey)
	} else if _, typed := result.Summary[largestKey].([]string); typed {
		result.Summary[largestKey] = names
	} else {
		values := make([]any, 0, len(names))
		for _, name := range names {
			values = append(values, name)
		}
		result.Summary[largestKey] = values
	}
	result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "references")
	return true
}

func referenceNames(value any) []string {
	switch names := value.(type) {
	case []string:
		return names
	case []any:
		result := make([]string, 0, len(names))
		for _, name := range names {
			if text, ok := name.(string); ok {
				result = append(result, text)
			}
		}
		return result
	}
	return nil
}

// dropLastSelectorKey removes the highest-sorting selector key. A selector is
// correlation data, so it is only trimmed once labels, owners, and images are
// gone and the record still does not fit.
func dropLastSelectorKey(result *ProjectedResource) bool {
	selector, ok := result.Summary["selector"].(map[string]string)
	if !ok || len(selector) == 0 {
		return false
	}
	keys := make([]string, 0, len(selector))
	for key := range selector {
		keys = append(keys, key)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))
	delete(selector, keys[0])
	if len(selector) == 0 {
		delete(result.Summary, "selector")
	} else {
		result.Summary["selector"] = selector
	}
	result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "selector")
	return true
}

// protectedSummaryFields keep their own rung, so the general summary rung never
// hides which category actually lost content.
var protectedSummaryFields = map[string]bool{
	"selector": true, "containers": true, "container_states": true, "log_container_states": true,
	"references_partial": true, "break_evidence_partial": true, "log_container_states_partial": true,
}

// dropLastProtectedSummaryField removes the highest-sorting summary value that
// no other rung owns. It runs only when the record cannot fit any other way.
func dropLastProtectedSummaryField(result *ProjectedResource) bool {
	owned := map[string]bool{}
	for _, key := range referenceSummaryFields {
		owned[key] = true
	}
	keys := make([]string, 0, len(result.Summary))
	for key := range result.Summary {
		if protectedSummaryFields[key] || owned[key] {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return false
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))
	delete(result.Summary, keys[0])
	result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, "summary")
	return true
}

// dropLastContainerState removes one container state, the last resort before the
// log container states. Both are marked with their own category.
func dropLastContainerState(result *ProjectedResource) bool {
	return dropLastContainerEntry(result, "container_states", "containers")
}

func dropLastLogContainerState(result *ProjectedResource) bool {
	if !dropLastContainerEntry(result, "log_container_states", "logs") {
		return false
	}
	result.Summary["log_container_states_partial"] = true
	return true
}

func dropLastContainerEntry(result *ProjectedResource, key, category string) bool {
	switch containers := result.Summary[key].(type) {
	case []kubeindex.ContainerState:
		if len(containers) == 0 {
			return false
		}
		if len(containers) == 1 {
			delete(result.Summary, key)
		} else {
			result.Summary[key] = containers[:len(containers)-1]
		}
	case []map[string]any:
		if len(containers) == 0 {
			return false
		}
		if len(containers) == 1 {
			delete(result.Summary, key)
		} else {
			result.Summary[key] = containers[:len(containers)-1]
		}
	default:
		return false
	}
	result.ProjectionTruncated = appendUnique(result.ProjectionTruncated, category)
	return true
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func safeSummary(kind string, raw map[string]any, scrubber Scrubber) map[string]any {
	summary := make(map[string]any)
	metadata, _ := raw["metadata"].(map[string]any)
	summary["resource_version"] = boundString(stringValue(metadata["resourceVersion"]))
	if kind == "Secret" {
		summary["type"] = boundString(stringValue(raw["type"]))
		summary["keys"] = sortedKeys(raw["data"])
		return summary
	}
	if kind == "ConfigMap" {
		summary["keys"] = append(sortedKeys(raw["data"]), sortedKeys(raw["binaryData"])...)
		sort.Strings(summary["keys"].([]string))
		return summary
	}
	status, _ := raw["status"].(map[string]any)
	spec, _ := raw["spec"].(map[string]any)
	projectBreakSummary(kind, metadata, status, summary)
	if kind == "HorizontalPodAutoscaler" {
		if value, exists := status["desiredReplicas"]; exists {
			summary["desired_replicas"] = safeScalar(value)
		}
	}
	if generation, ok := metadata["generation"]; ok {
		summary["generation"] = safeScalar(generation)
	}
	if observedGeneration, ok := status["observedGeneration"]; ok {
		summary["observed_generation"] = safeScalar(observedGeneration)
	}
	if kind == "Event" {
		source, _ := raw["source"].(map[string]any)
		for _, field := range []struct{ key, legacy, current string }{
			{"source_component", "component", "reportingController"},
			{"source_host", "host", "reportingInstance"},
		} {
			value := stringValue(source[field.legacy])
			qualified := false
			if value == "" {
				value = stringValue(raw[field.current])
				qualified = field.key == "source_component"
			}
			if validEventSource(value, qualified) {
				summary[field.key] = value
			}
		}
		if at := stringValue(raw["eventTime"]); at != "" {
			summary["firstTimestamp"] = boundString(at)
			summary["lastTimestamp"] = boundString(at)
		}
		if series, ok := raw["series"].(map[string]any); ok {
			if at := stringValue(series["lastObservedTime"]); at != "" {
				summary["lastTimestamp"] = boundString(at)
			}
			if count, exists := series["count"]; exists {
				summary["count"] = safeScalar(count)
			}
		}
		for _, key := range []string{"type", "reason", "action", "count", "firstTimestamp", "lastTimestamp"} {
			if value, ok := raw[key]; ok {
				summary[key] = safeScalar(value)
			}
		}
		if message := boundString(stringValue(raw["message"])); message != "" {
			if scrubber != nil {
				message = scrubber.Scrub(message)
			}
			summary["message"] = boundString(message)
		}
		if involved, ok := raw["involvedObject"].(map[string]any); ok {
			summary["involved_object"] = ObjectRef{APIVersion: boundString(stringValue(involved["apiVersion"])), Kind: boundString(stringValue(involved["kind"])), Namespace: boundString(stringValue(involved["namespace"])), Name: boundString(stringValue(involved["name"])), UID: boundString(stringValue(involved["uid"]))}
		}
	}
	for _, key := range []string{"phase", "replicas", "readyReplicas", "availableReplicas", "unavailableReplicas", "updatedReplicas", "currentReplicas", "desiredNumberScheduled", "numberReady", "succeeded", "failed", "active"} {
		if value, ok := status[key]; ok {
			summary[key] = safeScalar(value)
		}
	}
	if node := stringValue(spec["nodeName"]); node != "" {
		summary["node"] = boundString(node)
	}
	if kind == "Pod" {
		projectLogContainerSummary(metadata, spec, status, summary)
		if address, err := netip.ParseAddr(stringValue(status["podIP"])); err == nil && address.Zone() == "" {
			summary["pod_ip"] = address.String()
		}
		switch qos := stringValue(status["qosClass"]); qos {
		case "Guaranteed", "Burstable", "BestEffort":
			summary["qos_class"] = qos
		}
		resourceSummary(summary, mapSlice(spec["containers"]))
		logContainers := make([]map[string]string, 0)
		for _, group := range []struct{ field, kind string }{{"containers", "regular"}, {"initContainers", "init"}, {"ephemeralContainers", "ephemeral"}} {
			for _, container := range mapSlice(spec[group.field]) {
				name := stringValue(container["name"])
				if !validPodLogName(name, 63, false) {
					continue
				}
				if len(logContainers) >= maxProjectionItems {
					summary["log_containers_truncated"] = true
					break
				}
				logContainers = append(logContainers, map[string]string{"name": name, "type": group.kind})
			}
		}
		summary["log_containers"] = logContainers
		var restarts int64
		for _, container := range mapSlice(status["containerStatuses"]) {
			if value, ok := container["restartCount"].(float64); ok {
				restarts += int64(value)
			}
		}
		summary["restart_count"] = float64(restarts)
	}
	if isWorkloadKind(kind) {
		projectWorkloadSummary(summary, spec, status)
	}
	if kind == "Node" {
		if allocatable, ok := status["allocatable"].(map[string]any); ok {
			copyQuantity(summary, "allocatable_cpu", allocatable["cpu"])
			copyQuantity(summary, "allocatable_memory", allocatable["memory"])
		}
	}
	if kind == "PodMetrics" {
		metricsSummary(summary, mapSlice(raw["containers"]))
	}
	if kind == "PodMetrics" || kind == "NodeMetrics" {
		for _, key := range []string{"timestamp", "window"} {
			if value := boundString(stringValue(raw[key])); value != "" {
				summary[key] = value
			}
		}
	}
	if kind == "Role" || kind == "ClusterRole" {
		rules := mapSlice(raw["rules"])
		projected := make([]map[string]any, 0, min(len(rules), maxProjectionItems))
		for _, rule := range rules[:min(len(rules), maxProjectionItems)] {
			projected = append(projected, map[string]any{
				"api_groups": boundedStrings(rule["apiGroups"]), "resources": boundedStrings(rule["resources"]),
				"resource_names": boundedStrings(rule["resourceNames"]), "verbs": boundedStrings(rule["verbs"]),
			})
		}
		if len(projected) > 0 {
			summary["rules"] = projected
		}
	}
	if kind == "RoleBinding" || kind == "ClusterRoleBinding" {
		subjects := mapSlice(raw["subjects"])
		projected := make([]ObjectRef, 0, min(len(subjects), maxProjectionItems))
		for _, subject := range subjects[:min(len(subjects), maxProjectionItems)] {
			projected = append(projected, ObjectRef{Kind: boundString(stringValue(subject["kind"])), Namespace: boundString(stringValue(subject["namespace"])), Name: boundString(stringValue(subject["name"]))})
		}
		if len(projected) > 0 {
			summary["subjects"] = projected
		}
		if roleRef, ok := raw["roleRef"].(map[string]any); ok {
			summary["role_ref"] = ObjectRef{Kind: boundString(stringValue(roleRef["kind"])), Name: boundString(stringValue(roleRef["name"]))}
		}
	}
	if kind == "NodeMetrics" {
		if usage, ok := raw["usage"].(map[string]any); ok {
			copyQuantity(summary, "usage_cpu", usage["cpu"])
			copyQuantity(summary, "usage_memory", usage["memory"])
		}
	}
	if selector, ok := spec["selector"].(map[string]any); ok {
		if matchLabels, nested := selector["matchLabels"].(map[string]any); nested {
			summary["selector"] = stringMap(matchLabels)
		} else {
			summary["selector"] = stringMap(selector)
		}
	}
	projectGitOpsSummary(kind, raw, summary, scrubber)
	projectResourceReferences(kind, metadata, spec, summary)
	if created := stringValue(metadata["creationTimestamp"]); created != "" {
		summary["created_at"] = boundString(created)
	}
	return summary
}

func isWorkloadKind(kind string) bool {
	switch kind {
	case "Pod", "Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Job", "CronJob":
		return true
	}
	return false
}

func projectWorkloadSummary(summary, spec, status map[string]any) {
	for _, key := range []string{"replicas", "parallelism", "completions", "minReadySeconds", "progressDeadlineSeconds", "terminationGracePeriodSeconds"} {
		if value, ok := spec[key]; ok {
			summary[camelToSnake(key)] = safeScalar(value)
			if key == "replicas" {
				summary["desired_replicas"] = safeScalar(value)
			}
		}
	}
	for _, key := range []string{"replicas", "readyReplicas", "currentReplicas", "updatedReplicas", "availableReplicas", "unavailableReplicas", "desiredNumberScheduled", "currentNumberScheduled", "numberReady", "succeeded", "failed", "active"} {
		if value, ok := status[key]; ok {
			summary[camelToSnake(key)] = safeScalar(value)
		}
	}
	if strategy, ok := spec["strategy"].(map[string]any); ok {
		summary["rollout_strategy"] = boundString(stringValue(strategy["type"]))
	}
	if strategy, ok := spec["updateStrategy"].(map[string]any); ok {
		summary["update_strategy"] = boundString(stringValue(strategy["type"]))
	}
	podSpec := spec
	if template, ok := spec["template"].(map[string]any); ok {
		if nested, ok := template["spec"].(map[string]any); ok {
			podSpec = nested
		}
	}
	if grace, ok := podSpec["terminationGracePeriodSeconds"]; ok {
		summary["termination_grace_seconds"] = safeScalar(grace)
	}
	containers := mapSlice(podSpec["containers"])
	projected := make([]map[string]any, 0, min(len(containers), maxProjectionItems))
	for _, container := range containers {
		if len(projected) == maxProjectionItems {
			break
		}
		item := map[string]any{"name": boundString(stringValue(container["name"])), "image": boundString(stringValue(container["image"]))}
		var probes []string
		for _, probe := range []string{"livenessProbe", "readinessProbe", "startupProbe"} {
			if value, ok := container[probe].(map[string]any); ok {
				probes = append(probes, probeType(value))
			}
		}
		if len(probes) > 0 {
			item["probes"] = probes
		}
		if resources, ok := container["resources"].(map[string]any); ok {
			for _, key := range []string{"requests", "limits"} {
				if values, ok := resources[key].(map[string]any); ok {
					safe, _ := boundedStringMap(values, maxProjectionItems)
					if len(safe) > 0 {
						item[key] = safe
					}
				}
			}
		}
		projected = append(projected, item)
	}
	if len(projected) > 0 {
		summary["containers"] = projected
	}
	if selector, ok := podSpec["nodeSelector"].(map[string]any); ok {
		summary["node_selector"] = stringMap(selector)
	}
	if affinity, ok := podSpec["affinity"].(map[string]any); ok {
		var kinds []string
		for _, key := range []string{"nodeAffinity", "podAffinity", "podAntiAffinity"} {
			if value, present := affinity[key].(map[string]any); present && len(value) > 0 {
				kinds = append(kinds, camelToSnake(key))
			}
		}
		if len(kinds) > 0 {
			summary["affinity"] = kinds
		}
	}
	if spreads := mapSlice(podSpec["topologySpreadConstraints"]); len(spreads) > 0 {
		var projected []string
		for _, spread := range spreads[:min(len(spreads), maxProjectionItems)] {
			projected = append(projected, boundString(stringValue(spread["topologyKey"]))+":"+boundString(stringValue(spread["whenUnsatisfiable"])))
		}
		summary["topology_spread"] = projected
	}
	if selector, ok := spec["selector"].(map[string]any); ok {
		if matchLabels, ok := selector["matchLabels"].(map[string]any); ok {
			summary["selector"] = stringMap(matchLabels)
		}
	}
}

func probeType(probe map[string]any) string {
	for _, kind := range []string{"httpGet", "tcpSocket", "grpc", "exec"} {
		if _, ok := probe[kind]; ok {
			return strings.TrimSuffix(kind, "Get")
		}
	}
	return "configured"
}

func camelToSnake(value string) string {
	var result strings.Builder
	for index, r := range value {
		if index > 0 && r >= 'A' && r <= 'Z' {
			result.WriteByte('_')
		}
		result.WriteRune([]rune(strings.ToLower(string(r)))[0])
	}
	return result.String()
}

func resourceSummary(summary map[string]any, containers []map[string]any) {
	totals := map[string]*big.Rat{"requested_cpu": new(big.Rat), "requested_memory": new(big.Rat), "limited_cpu": new(big.Rat), "limited_memory": new(big.Rat)}
	// limited counts the containers that set each limit to a positive value.
	limited := map[string]int{}
	for _, container := range containers {
		resources, _ := container["resources"].(map[string]any)
		for source, prefix := range map[string]string{"requests": "requested_", "limits": "limited_"} {
			values, _ := resources[source].(map[string]any)
			for _, name := range []string{"cpu", "memory"} {
				if quantity, err := ParseQuantity(stringValue(values[name])); err == nil {
					totals[prefix+name].Add(totals[prefix+name], quantity)
					if source == "limits" && quantity.Sign() > 0 {
						limited[name]++
					}
				}
			}
		}
	}
	for key, value := range totals {
		if value.Sign() != 0 {
			summary[key] = value.RatString()
		}
	}
	// The sum of the limits is the Pod's limit only when every container
	// sets one; a partial sum is marked as such by the missing key.
	for _, name := range []string{"cpu", "memory"} {
		if len(containers) > 0 && limited[name] == len(containers) {
			summary["limited_"+name+"_complete"] = true
		}
	}
}

func metricsSummary(summary map[string]any, containers []map[string]any) {
	cpu, memory := new(big.Rat), new(big.Rat)
	for _, container := range containers {
		usage, _ := container["usage"].(map[string]any)
		if value, err := ParseQuantity(stringValue(usage["cpu"])); err == nil {
			cpu.Add(cpu, value)
		}
		if value, err := ParseQuantity(stringValue(usage["memory"])); err == nil {
			memory.Add(memory, value)
		}
	}
	if cpu.Sign() != 0 {
		summary["usage_cpu"] = cpu.RatString()
	}
	if memory.Sign() != 0 {
		summary["usage_memory"] = memory.RatString()
	}
}

func validMetricsSample(kind string, raw map[string]any) bool {
	var usages []map[string]any
	switch kind {
	case "PodMetrics":
		for _, container := range mapSlice(raw["containers"]) {
			usage, ok := container["usage"].(map[string]any)
			if !ok {
				return false
			}
			usages = append(usages, usage)
		}
	case "NodeMetrics":
		usage, ok := raw["usage"].(map[string]any)
		if !ok {
			return false
		}
		usages = append(usages, usage)
	default:
		return false
	}
	if len(usages) == 0 {
		return false
	}
	for _, usage := range usages {
		for _, name := range []string{"cpu", "memory"} {
			if _, err := ParseQuantity(stringValue(usage[name])); err != nil {
				return false
			}
		}
	}
	return true
}

func copyQuantity(summary map[string]any, key string, raw any) {
	if quantity, err := ParseQuantity(stringValue(raw)); err == nil {
		summary[key] = quantity.RatString()
	}
}

func addSummaryQuantity(total *big.Rat, summary map[string]any, key string) {
	if value, ok := summary[key].(string); ok {
		if quantity, parsed := new(big.Rat).SetString(value); parsed {
			total.Add(total, quantity)
		}
	}
}

func rationalString(value *big.Rat) string {
	if value.Sign() == 0 {
		return ""
	}
	return value.RatString()
}

func resourceID(group, version, resource string) string {
	if group == "" {
		group = "core"
	}
	if resource == "" {
		return group + "~" + version
	}
	return group + "~" + version + "~" + resource
}
func (service *Service) cacheKey() string {
	return service.scope.OrgID + "\x00" + service.scope.ClusterID + "\x00" + service.scope.CredentialID
}
func cloneDiscovery(value Discovery) Discovery {
	value.Resources = append([]ResourceDefinition(nil), value.Resources...)
	value.Partial = append([]PartialFailure(nil), value.Partial...)
	value.unlisted = append([]PartialFailure(nil), value.unlisted...)
	return value
}

// retainUnreadableVersions keeps the discovery failures recorded for one group
// out of Partial while another version of that group answered, so the group is
// still reported as discovered. A resource pinned to a version that failed is
// then visibly unreadable rather than silently missing.
func retainUnreadableVersions(discovery *Discovery, from int) {
	discovery.unlisted = append(discovery.unlisted, discovery.Partial[from:]...)
	discovery.Partial = discovery.Partial[:from]
}

// discoveryVersionFailed reports whether discovery could not read the API
// version the given resource ID is pinned to. A failure for that exact
// group-version, or for /apis itself, leaves the group-version's contents
// unknown, so a caller must report an error instead of an absent resource.
func discoveryVersionFailed(discovery Discovery, resourceID string) bool {
	_, failed := discoveryVersionFailure(discovery, resourceID)
	return failed
}

// discoveryVersionFailure reports whether discovery could not read the API
// version resourceID is pinned to, and the class of that failure. A failure
// that names no group-version (the group list itself) covers only groups
// discovery returned nothing for: a group it did return was read, so that
// failure cannot leave its contents unknown.
func discoveryVersionFailure(discovery Discovery, resourceID string) (string, bool) {
	pinned := pinnedGroupVersion(resourceID)
	group, _, _ := strings.Cut(pinned, "~")
	if group == "core" {
		group = ""
	}
	returned := false
	for _, resource := range discovery.Resources {
		returned = returned || resource.Group == group
	}
	for _, failures := range [][]PartialFailure{discovery.Partial, discovery.unlisted} {
		for _, failure := range failures {
			if failure.GroupVersion == pinned || failure.GroupVersion == "" && !returned {
				return failure.Class, true
			}
		}
	}
	return "", false
}

// transientInventoryClass reports a failure that says nothing about what the
// credential may read: the cluster did not answer in time or at all.
func transientInventoryClass(class string) bool {
	switch class {
	case "timeout", "unavailable", "throttled", "budget_exhausted", classInternalError:
		return true
	}
	return false
}

func pinnedGroupVersion(resourceID string) string {
	parts := strings.SplitN(resourceID, "~", 3)
	if len(parts) < 3 {
		return ""
	}
	return parts[0] + "~" + parts[1]
}

// classInternalError is the class of work that panicked: neither the cluster
// nor its settings are at fault.
const classInternalError = "internal_error"

func errorClass(err error) string {
	if errors.Is(err, safego.ErrPanic) {
		return classInternalError
	}
	var evidence *evidenceReadError
	if errors.As(err, &evidence) {
		return errorClass(evidence.cause)
	}
	var throttled *ErrThrottled
	if errors.As(err, &throttled) {
		return "throttled"
	}
	var saveFailure *captureStorageError
	if errors.As(err, &saveFailure) && saveFailure.rejected {
		return "storage_rejected"
	}
	if errors.As(err, &saveFailure) {
		return "storage_unavailable"
	}
	var conflict commitConflictError
	var indexed indexReadError
	var proofFailure *proofError
	switch {
	case errors.As(err, &proofFailure):
		return proofFailure.syncClass()
	case errors.As(err, &conflict):
		return "commit_conflict"
	case errors.Is(err, ErrOperationBudget):
		return "budget_exhausted"
	case errors.Is(err, errPreviousUnavailable):
		return "previous_unavailable"
	case errors.Is(err, ErrForbidden):
		return "forbidden"
	case errors.Is(err, ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, ErrNotFound):
		return "unsupported"
	case errors.Is(err, ErrIncompleteInventory):
		return "incomplete_pages"
	case errors.Is(err, kubeindex.ErrRecordLimit):
		return "record_limit"
	case errors.Is(err, kubeindex.ErrInvalidRecord):
		return "record_rejected"
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "deadline"):
		return "timeout"
	case errors.As(err, &indexed):
		return inventoryCycleClass(indexed.class)
	default:
		return "unavailable"
	}
}
func safeSegment(value string) bool {
	return value != "" && len(value) <= 253 && !strings.ContainsAny(value, "/\\\r\n?#") && value != "." && value != ".."
}
func safeSelector(value string) bool {
	return len(value) <= 1024 && !strings.ContainsAny(value, "\x00\r\n")
}

// boundString makes value valid UTF-8 and cuts it to maxStringBytes. A cut
// value is copied: a substring would keep the whole decoded text alive, so
// one huge field in a response could hold megabytes for every value kept.
func boundString(value string) string {
	value = strings.ToValidUTF8(value, "")
	if len(value) > maxStringBytes {
		return strings.Clone(value[:maxStringBytes])
	}
	return value
}
func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
func stringValue(value any) string { result, _ := value.(string); return result }
func mapSlice(value any) []map[string]any {
	raw, _ := value.([]any)
	result := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if mapped, ok := item.(map[string]any); ok {
			result = append(result, mapped)
		}
	}
	return result
}
func stringMap(value any) map[string]string {
	result, _ := boundedStringMap(value, maxProjectionItems)
	return result
}
func boundedStringMap(value any, limit int) (map[string]string, bool) {
	raw, _ := value.(map[string]any)
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	truncated := len(keys) > limit
	if truncated {
		keys = keys[:limit]
	}
	result := make(map[string]string)
	for _, key := range keys {
		item := raw[key]
		if text, ok := item.(string); ok {
			result[boundString(key)] = boundString(text)
		}
	}
	if len(result) == 0 {
		return nil, truncated
	}
	return result, truncated
}
func sortedKeys(value any) []string {
	raw, _ := value.(map[string]any)
	result := make([]string, 0, len(raw))
	for key := range raw {
		result = append(result, boundString(key))
	}
	sort.Strings(result)
	if len(result) > maxProjectionItems {
		result = result[:maxProjectionItems]
	}
	return result
}
func mapLength(value any) int {
	raw, _ := value.(map[string]any)
	return len(raw)
}
func boundedStrings(value any) []string {
	raw, _ := value.([]any)
	result := make([]string, 0, min(len(raw), maxProjectionItems))
	for _, item := range raw[:min(len(raw), maxProjectionItems)] {
		if text, ok := item.(string); ok {
			result = append(result, boundString(text))
		}
	}
	sort.Strings(result)
	return result
}
func safeScalar(value any) any {
	switch typed := value.(type) {
	case string:
		return boundString(typed)
	case float64, bool, nil:
		return typed
	default:
		return nil
	}
}
func conditionTrue(conditions []Condition, kind string) bool {
	for _, condition := range conditions {
		if condition.Type == kind && condition.Status == "True" {
			return true
		}
	}
	return false
}

// inheritsInventoryFrom reports whether the successor of a late-proven epoch
// reads as the identity that collected the predecessor's inventory: it serves
// the same token bytes, or it is proven for the principal the predecessor's
// token was proven for. A successor on other bytes that is unproven or proven
// for another principal starts its own inventory.
func (service *Service) inheritsInventoryFrom(previous *Service) bool {
	if service == nil || previous == nil || service.identity == nil || previous.identity == nil {
		return false
	}
	previous.identity.mu.Lock()
	fingerprint, principal := previous.identity.fingerprint, previous.identity.upgradePrincipal
	if previous.identity.known {
		principal = previous.identity.principal
	}
	upgraded := previous.identity.upgraded
	previous.identity.mu.Unlock()
	service.identity.mu.Lock()
	defer service.identity.mu.Unlock()
	if !upgraded || !service.identity.initialized {
		return false
	}
	if subtle.ConstantTimeCompare(service.identity.fingerprint[:], fingerprint[:]) == 1 {
		return true
	}
	return service.identity.known && subtle.ConstantTimeCompare(service.identity.principal[:], principal[:]) == 1
}
