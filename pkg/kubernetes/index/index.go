package index

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/safego"
)

var (
	ErrInvalidRecord = errors.New("kubernetes index: invalid record")
	ErrRecordLimit   = errors.New("kubernetes index: record limit exceeded")
	ErrScopeLimit    = errors.New("kubernetes index: scope limit exceeded")
	// ErrKindNotServed reports that the cluster does not serve this kind, so a
	// caller never claims a listing that did not happen. The kind is still
	// recorded as known and empty; its first real listing later is a baseline,
	// not a wave of created changes.
	ErrKindNotServed = errors.New("kubernetes index: kind not served by the cluster")
	// ErrNotAttempted reports that the loader did not read the cluster for
	// this kind this time, for example because the API version the kind is
	// listed from could not be discovered. A kind with a recorded status keeps
	// it: one missed read neither replaces a known permission gap nor fails a
	// kind that was read before. A kind with no status yet records the failure.
	ErrNotAttempted = errors.New("kubernetes index: kind not read this time")
)

const (
	defaultMaxScopes  = 8
	defaultMaxRecords = 50000
	maxScopeRecords   = 60000
	maxRecordBytes    = 4 << 10
	maxLabels         = 64
	maxSummaryFields  = 64
	maxOwners         = 8
	maxImages         = 16
	maxImageBytes     = 512
)

// The per-record bounds every projection must respect. A projection that keeps
// more than these would hand the index a record it has to reject, so the
// projection reads these instead of guessing a larger size.
const (
	MaxLabels        = maxLabels
	MaxSummaryFields = maxSummaryFields
	MaxOwners        = maxOwners
	MaxImages        = maxImages
	MaxImageBytes    = maxImageBytes
)

type Scope struct {
	OrgID        string
	ClusterID    string
	CredentialID string
}

type OwnerRef struct {
	APIVersion      string
	Controller      bool
	ControllerKnown bool
	Kind            string
	Namespace       string
	Name            string
	UID             string
}

type ContainerState struct {
	Ready              bool      `json:"ready"`
	Running            bool      `json:"running"`
	StartedAt          time.Time `json:"started_at,omitempty,omitzero"`
	PreviousStartedAt  time.Time `json:"previous_started_at,omitempty,omitzero"`
	StateKnown         bool      `json:"state_known,omitempty"`
	Name               string    `json:"name"`
	Init               bool      `json:"init,omitempty"`
	CurrentTermination bool      `json:"current_termination,omitempty"`
	WaitingReason      string    `json:"waiting_reason,omitempty"`
	TerminatedReason   string    `json:"last_terminated_reason,omitempty"`
	ExitCode           int32     `json:"last_terminated_exit_code,omitempty"`
	Signal             int32     `json:"last_terminated_signal,omitempty"`
	TerminatedAt       time.Time `json:"last_terminated_at,omitempty,omitzero"`
	RestartCount       int32     `json:"restart_count"`
}

// MaxContainerLimits bounds the per-container limits one record keeps. The
// limits sit outside the record's byte budget: that budget is filled with
// labels, summary values and references first, so limits counted against it
// would be lost on every wide Pod. This count and the bound on a container's
// name are their own bound, about 6 KiB of stored JSON for a full list and
// about 100 bytes for each container of a usual Pod.
const MaxContainerLimits = 32

// ContainerLimit is one container's own resource limits. A limit is known
// only when the container sets it to a positive value; an unset limit reads
// 0 and not known, which is not the same as a limit of zero. Sidecar marks a
// native sidecar: an init container whose restart policy is Always, so it runs
// beside the regular containers for the Pod's whole life.
type ContainerLimit struct {
	Name        string `json:"name"`
	Sidecar     bool   `json:"sidecar,omitempty"`
	CPUMilli    int64  `json:"cpu_milli,omitempty"`
	CPUKnown    bool   `json:"cpu_known,omitempty"`
	MemoryByte  int64  `json:"memory_byte,omitempty"`
	MemoryKnown bool   `json:"memory_known,omitempty"`
}

// ReferencesProjection is the version of what References reads from an
// object. Raise it whenever the projection starts or stops reading a source
// (version 1 added the ConfigMaps and Secrets of projected volumes; version 2
// added the digest of the full reference set).
const ReferencesProjection = 2

type Record struct {
	APIVersion      string
	UID             string
	Kind            string
	Namespace       string
	Name            string
	ResourceVersion string
	Generation      int64
	Labels          map[string]string
	Selector        map[string]string
	References      map[string][]string
	// ReferencesVersion is the ReferencesProjection that built References. A
	// record stored by an older build reads 0; its References are not
	// compared with a newer build's, since they differ by what the projection
	// reads, not by what changed in the cluster.
	ReferencesVersion int `json:",omitempty"`
	// ReferencesDigest covers every ConfigMap, Secret, claim and service
	// account the object names, before any bound trimmed References, so two
	// records compare exactly however much of References each kept. It sits
	// outside the record's byte budget.
	ReferencesDigest string `json:",omitempty"`
	// ReferenceSet is the full sorted reference list, kept only when
	// References lost a compared name; ReferenceSetPartial says even this
	// bounded list could not hold every name.
	ReferenceSet        []string `json:",omitempty"`
	ReferenceSetPartial bool     `json:",omitempty"`
	Owners              []OwnerRef
	// OwnerObservedAt is the first load completion for these owner references.
	// Re-lists preserve it; a new UID or changed owner references reset it.
	OwnerObservedAt     time.Time
	Target              *OwnerRef
	CreatedAt           time.Time
	Phase               string
	EventType           string
	NodeName            string
	NodeReady           bool
	Images              []string
	Summary             map[string]string
	Replicas            int32
	Ready               int32
	Available           int32
	ObservedGeneration  int64
	RequestedCPUMilli   int64
	RequestedMemoryByte int64
	// LimitCPUMilli and LimitMemoryByte are a Pod's resource limits summed
	// over its regular (non-init) containers. Each is known only when every
	// regular container sets that limit, which LimitCPUKnown and
	// LimitMemoryKnown say; otherwise it reads 0 and is not known, never a
	// partial sum. A record written by a build that did not read limits
	// reads not known.
	LimitCPUMilli    int64 `json:",omitempty"`
	LimitCPUKnown    bool  `json:",omitempty"`
	LimitMemoryByte  int64 `json:",omitempty"`
	LimitMemoryKnown bool  `json:",omitempty"`
	// ContainerLimits are a Pod's limits container by container: its regular
	// containers in spec order, then its native sidecars in spec order. Other
	// init containers are left out, since they have finished before the Pod
	// runs. ContainerLimitsPartial says some containers are missing, because
	// the Pod has more than MaxContainerLimits or one has no usable name. A
	// record written by a build that did not read them has none and is not
	// partial.
	ContainerLimits         []ContainerLimit `json:",omitempty"`
	ContainerLimitsPartial  bool             `json:",omitempty"`
	AllocatableCPUMilli     int64
	AllocatableMemory       int64
	Health                  string
	Containers              []ContainerState
	LogContainers           []ContainerState
	MainContainer           string
	LogContainersPartial    bool
	ReadyStatus             string
	ReadyTransitionAt       time.Time
	ProgressingStatus       string
	ProgressingReason       string
	ProgressingTransitionAt time.Time
	AvailableStatus         string
	AvailableTransitionAt   time.Time
	UpdateRevision          string
	CurrentRevision         string
	Revision                string
	Updated                 int32
	EventFirstAt            time.Time
	EventLastAt             time.Time
	EventCount              int32
}

type KindStatus struct {
	State string `json:"state"`
	// A time that was never observed is omitted rather than serialized as
	// 0001-01-01T00:00:00Z, so no client can render it as a date.
	ObservedAt time.Time `json:"observed_at,omitzero"`
	// CompletedAt bounds when records from the latest successful (possibly
	// partial) load became visible. ObservedAt is the LIST start, not its end.
	CompletedAt   time.Time `json:"completed_at,omitzero"`
	LastAttemptAt time.Time `json:"last_attempt_at,omitzero"`
	Records       int       `json:"records"`
	Partial       bool      `json:"partial"`
	Error         string    `json:"error,omitempty"`
	// FailingSince is when this failure began. It is set on the transition into
	// a failing state or class and kept until the kind recovers, so a surface can
	// say how long a kind has been failing instead of how long ago it retried.
	FailingSince time.Time `json:"failing_since,omitzero"`
	// Skipped counts records the latest listing could not keep. It is never
	// zero for an incomplete report: a dropped record is always counted, so a
	// kind that lost data says so instead of looking complete.
	Skipped int `json:"skipped,omitempty"`
	// Absent marks a kind the cluster does not serve: it was never listed, so
	// the first listing that comes back later is a baseline rather than a wave
	// of created changes.
	Absent bool `json:"absent,omitempty"`
	// CycleFailure marks a state that came from the failure of a whole inventory
	// cycle rather than from this kind's own listing. A cycle that cannot run
	// says the connector could not read anything at all, so it stays a fault even
	// when its class is a permission class: a per-kind capability gap and a dead
	// credential are different problems with different remedies.
	CycleFailure bool `json:"cycle_failure,omitempty"`
	// ScopeError and ScopeNamespace describe a kind read only inside
	// namespaces whose read failed in one of them for a reason other than a
	// denial: the class of that failure and the namespace it happened in.
	ScopeError      string `json:"scope_error,omitempty"`
	ScopeNamespace  string `json:"scope_namespace,omitempty"`
	hasCompleteSync bool
}

type Snapshot struct {
	Records []Record
	Kinds   map[string]KindStatus
}

type Delta struct {
	Kind   string  `json:"kind"`
	Op     string  `json:"op,omitempty"`
	Old    *Record `json:"old,omitempty"`
	New    *Record `json:"new,omitempty"`
	Resync bool    `json:"resync,omitempty"`
}

type Index struct {
	mu             sync.RWMutex
	records        map[string]Record
	kinds          map[string]KindStatus
	refreshes      map[string]*refreshCall
	subscribers    map[uint64]chan Delta
	nextSubscriber uint64
	maxRecords     int
}

type refreshCall struct {
	done chan struct{}
	err  error
}

type Loader func(context.Context) ([]Record, bool, error)

type Status struct {
	State      string                `json:"state"`
	AgeSeconds float64               `json:"age_s"`
	Partial    bool                  `json:"partial"`
	Kinds      map[string]KindStatus `json:"kinds"`
	Capture    *CaptureStatus        `json:"capture,omitempty"`
	Progress   *SyncProgress         `json:"progress,omitempty"`
	// Pending lists requested resource IDs not listed yet; PendingKinds counts
	// every resource type the cluster's published inventory still lacks.
	Pending      []string `json:"pending,omitempty"`
	PendingKinds int      `json:"pending_kinds,omitempty"`
}

type CaptureStatus struct {
	Mode         string                     `json:"mode"`
	Reason       string                     `json:"reason,omitempty"`
	LastCycleAt  *time.Time                 `json:"last_cycle_at,omitempty"`
	Behind       bool                       `json:"behind"`
	Verification *CaptureVerificationStatus `json:"verification,omitempty"`
}

type CaptureVerificationStatus struct {
	Stage      string `json:"stage"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

type Registry struct {
	mu         sync.Mutex
	indexes    map[Scope]*Index
	maxScopes  int
	maxRecords int
}

func New(maxRecords int) *Index {
	if maxRecords <= 0 || maxRecords > maxScopeRecords {
		maxRecords = defaultMaxRecords
	}

	return &Index{records: make(map[string]Record), kinds: make(map[string]KindStatus), refreshes: make(map[string]*refreshCall), subscribers: make(map[uint64]chan Delta), maxRecords: maxRecords}
}

// NewUnbounded retains the per-record validation budget without limiting the
// number of safe projections in a complete background inventory.
func NewUnbounded() *Index {
	index := New(1)
	index.maxRecords = 0
	return index
}

// NewUnboundedRegistry scopes inventories without limiting their record count.
func NewUnboundedRegistry(maxScopes int) *Registry {
	registry := NewRegistry(maxScopes, 1)
	registry.maxRecords = 0
	return registry
}

// Restore validates a persisted projected generation without turning a failed
// refresh into a successful observation or resetting owner evidence timestamps.
func Restore(snapshot Snapshot) (*Index, error) {
	index := NewUnbounded()
	byKind := make(map[string][]Record, len(snapshot.Kinds))
	seen := make(map[string]bool, len(snapshot.Records))
	for _, record := range snapshot.Records {
		if seen[record.UID] {
			return nil, ErrInvalidRecord
		}
		seen[record.UID] = true
		if _, exists := snapshot.Kinds[record.Kind]; !exists {
			return nil, ErrInvalidRecord
		}
		// A stored generation is integrity-checked, not repaired: a record that
		// no longer validates means the payload is corrupt, so the whole
		// snapshot is refused instead of silently losing part of it.
		if !validRecord(record) {
			return nil, ErrInvalidRecord
		}
		byKind[record.Kind] = append(byKind[record.Kind], record)
	}
	for kind, state := range snapshot.Kinds {
		if !validText(kind, 128) || !validOptionalText(state.Error, 128) {
			return nil, ErrInvalidRecord
		}
		switch state.State {
		case "ready", "partial", "error", "stale", "warming":
		default:
			return nil, ErrInvalidRecord
		}
		if err := index.Ingest(kind, byKind[kind], true, state.ObservedAt); err != nil {
			return nil, err
		}
		state.Records = len(byKind[kind])
		state.hasCompleteSync = !state.ObservedAt.IsZero()
		index.kinds[kind] = state
	}
	for _, record := range snapshot.Records {
		stored := index.records[record.UID]
		stored.OwnerObservedAt = record.OwnerObservedAt
		index.records[record.UID] = stored
	}
	return index, nil
}

func NewRegistry(maxScopes, maxRecords int) *Registry {
	if maxScopes <= 0 || maxScopes > defaultMaxScopes {
		maxScopes = defaultMaxScopes
	}
	if maxRecords <= 0 || maxRecords > maxScopeRecords {
		maxRecords = defaultMaxRecords
	}
	return &Registry{indexes: make(map[Scope]*Index), maxScopes: maxScopes, maxRecords: maxRecords}
}

func (registry *Registry) ForScope(scope Scope) (*Index, error) {
	if registry == nil || scope.ClusterID == "" || len(scope.OrgID) > 256 || len(scope.ClusterID) > 256 || len(scope.CredentialID) > 256 {
		return nil, ErrInvalidRecord
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if existing := registry.indexes[scope]; existing != nil {
		return existing, nil
	}
	if len(registry.indexes) >= registry.maxScopes {
		return nil, ErrScopeLimit
	}
	created := New(registry.maxRecords)
	if registry.maxRecords == 0 {
		created = NewUnbounded()
	}
	registry.indexes[scope] = created
	return created, nil
}

func (index *Index) Ingest(kind string, records []Record, complete bool, observedAt time.Time) error {
	return index.ingest(kind, records, complete, observedAt, false)
}

// ingest commits one listing of a kind the cluster serves, or — with absent —
// records that the cluster does not serve this kind at all. An absent kind stays
// known and empty for readers, and any listing that does come back from the
// cluster clears the mark, so the kind's first real listing is a baseline
// instead of a wave of created changes.
//
// A single record the index cannot hold never fails the whole kind: the record
// is skipped, every other record is kept, and the kind reports the count. A
// record we already know keeps its last good copy, because a listing we could
// not read is not evidence that the object was deleted.
func (index *Index) ingest(kind string, records []Record, complete bool, observedAt time.Time, absent bool) error {
	if index == nil || !validText(kind, 128) {
		return ErrInvalidRecord
	}
	if index.maxRecords > 0 && len(records) > index.maxRecords {
		return ErrRecordLimit
	}
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	prepared := make(map[string]Record, len(records))
	// skipped names the records this listing could not read, so a complete
	// listing keeps their last good copy instead of reporting them as deleted.
	skipped := make(map[string]bool)
	rejected := 0
	for _, record := range records {
		if record.Kind != kind || !validRecord(record) {
			rejected++
			if record.UID != "" {
				skipped[record.UID] = true
			}
			continue
		}
		if _, duplicate := prepared[record.UID]; duplicate {
			rejected++
			skipped[record.UID] = true
			continue
		}
		prepared[record.UID] = cloneRecord(record)
	}
	index.mu.Lock()
	defer index.mu.Unlock()
	kindCount := 0
	for _, current := range index.records {
		if current.Kind == kind {
			kindCount++
		}
	}
	newCount := len(index.records) - kindCount + len(prepared)
	if !complete {
		for uid := range prepared {
			if existing, ok := index.records[uid]; ok && existing.Kind != kind {
				return ErrInvalidRecord
			}
		}
		newCount = len(index.records)
		for uid := range prepared {
			if _, exists := index.records[uid]; !exists {
				newCount++
			}
		}
	}
	if index.maxRecords > 0 && newCount > index.maxRecords {
		return ErrRecordLimit
	}
	// A kind the cluster did not serve has no history to compare against, so its
	// first listing is a baseline. This reads the state before the new listing:
	// a served kind that stops being served still reports what it dropped.
	emitDeltas := index.kinds[kind].hasCompleteSync && !index.kinds[kind].Absent
	deltas := make([]Delta, 0, len(prepared))
	if complete {
		for uid, current := range index.records {
			if current.Kind != kind {
				continue
			}
			if _, seen := prepared[uid]; seen {
				continue
			}
			// A record this listing could not read keeps its last good copy: the
			// kind reports the skip, so a rejected record never turns into a
			// silent deletion.
			if skipped[uid] {
				continue
			}
			delete(index.records, uid)
			if emitDeltas {
				previous := cloneRecord(current)
				deltas = append(deltas, Delta{Kind: kind, Op: "delete", Old: &previous})
			}
		}
	}
	completedAt := time.Now().UTC()
	for uid, record := range prepared {
		current, exists := index.records[uid]
		record.OwnerObservedAt = time.Time{}
		if len(record.Owners) > 0 {
			record.OwnerObservedAt = completedAt
			if exists && !current.OwnerObservedAt.IsZero() && reflect.DeepEqual(current.Owners, record.Owners) {
				record.OwnerObservedAt = current.OwnerObservedAt
			}
		}
		index.records[uid] = record
		if emitDeltas && (!exists || !reflect.DeepEqual(current, record)) {
			var previous *Record
			if exists {
				copy := cloneRecord(current)
				previous = &copy
			}
			updated := cloneRecord(record)
			deltas = append(deltas, Delta{Kind: kind, Op: "upsert", Old: previous, New: &updated})
		}
	}
	status := index.kinds[kind]
	// The failure start is carried forward so a retry of the same failure keeps
	// the time an operator cares about: when it began, not when it retried last.
	previousSince, previousClass := status.FailingSince, status.Error
	status.State = map[bool]string{true: "ready", false: "partial"}[complete]
	status.LastAttemptAt = observedAt.UTC()
	status.CompletedAt = completedAt
	if complete || status.ObservedAt.IsZero() {
		status.ObservedAt = observedAt.UTC()
	}
	status.Records = kindRecordCount(index.records, kind)
	status.Partial = !complete
	status.Error = ""
	status.Skipped = rejected
	// A clean listing ends any failure; a new failure class starts its clock now.
	status.FailingSince = time.Time{}
	if rejected > 0 {
		// The listing finished but kept less than the cluster served. The kind
		// stays readable and says how much it lost.
		status.State = "partial"
		status.Partial = true
		status.Error = "record_rejected"
		status.FailingSince = completedAt
		if previousClass == "record_rejected" && !previousSince.IsZero() {
			// The same failure continuing is not a new one.
			status.FailingSince = previousSince
		}
	}
	status.hasCompleteSync = status.hasCompleteSync || complete
	// The mark survives only a listing that reports the kind as not served; a
	// listing that came back from the cluster — even an empty one — clears it.
	status.Absent = absent
	index.kinds[kind] = status
	for _, delta := range deltas {
		index.publishLocked(delta)
	}
	return nil
}

// Subscribe returns a bounded stream of index deltas and an idempotent cancel function.
func (index *Index) Subscribe(buffer int) (<-chan Delta, func()) {
	if buffer <= 0 || buffer > 1024 {
		buffer = 64
	}
	if index == nil {
		closed := make(chan Delta)
		close(closed)
		return closed, func() {}
	}
	index.mu.Lock()
	index.nextSubscriber++
	id := index.nextSubscriber
	channel := make(chan Delta, buffer)
	index.subscribers[id] = channel
	index.mu.Unlock()
	var once sync.Once
	return channel, func() {
		once.Do(func() {
			index.mu.Lock()
			if subscribed, exists := index.subscribers[id]; exists {
				delete(index.subscribers, id)
				close(subscribed)
			}
			index.mu.Unlock()
		})
	}
}

func (index *Index) publishLocked(delta Delta) {
	for _, subscriber := range index.subscribers {
		select {
		case subscriber <- delta:
		default:
			for len(subscriber) > 0 {
				<-subscriber
			}
			subscriber <- Delta{Kind: delta.Kind, Resync: true}
		}
	}
}

// Refresh loads one kind at most once per interval. Concurrent readers wait
// for the same bounded load instead of issuing duplicate cluster requests.
func (index *Index) Refresh(ctx context.Context, kind string, interval time.Duration, now time.Time, load Loader) error {
	return index.RefreshGuarded(ctx, kind, interval, now, load, nil)
}

func (index *Index) RefreshGuarded(ctx context.Context, kind string, interval time.Duration, now time.Time, load Loader, guard func(func() error) error) error {
	if index == nil || !validText(kind, 128) || interval < 0 || load == nil {
		return ErrInvalidRecord
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	index.mu.Lock()
	status := index.kinds[kind]
	if interval > 0 && !status.LastAttemptAt.IsZero() && now.Sub(status.LastAttemptAt) < interval {
		index.mu.Unlock()
		return nil
	}
	if running := index.refreshes[kind]; running != nil {
		index.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-running.done:
			if errors.Is(running.err, context.Canceled) && ctx.Err() == nil {
				return index.RefreshGuarded(ctx, kind, interval, now, load, guard)
			}
			return running.err
		}
	}
	call := &refreshCall{done: make(chan struct{})}
	index.refreshes[kind] = call
	index.mu.Unlock()

	// A load that panics is a failed load: the callers waiting on this refresh
	// get an answer and the next one starts afresh.
	var records []Record
	var complete bool
	err := safego.Call("kubernetes inventory read", func() (err error) {
		records, complete, err = load(ctx)
		return err
	})
	// A kind the cluster does not serve is recorded as known and empty, and
	// marked so its first real listing later is a baseline instead of a wave of
	// created changes.
	absent := errors.Is(err, ErrKindNotServed)
	if absent {
		records, complete, err = nil, true, nil
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil {
		commit := func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return index.ingest(kind, records, complete, now, absent)
		}
		err = safego.Call("kubernetes inventory update", func() error {
			if guard == nil {
				return commit()
			}
			return guard(commit)
		})
	}
	index.finishRefresh(kind, call, now, err)
	return err
}

// finishRefresh records how a refresh ended and frees the callers waiting for
// it.
func (index *Index) finishRefresh(kind string, call *refreshCall, now time.Time, err error) {
	index.mu.Lock()
	defer index.mu.Unlock()
	defer func() {
		call.err = err
		delete(index.refreshes, kind)
		close(call.done)
	}()
	_, known := index.kinds[kind]
	if err != nil && !errors.Is(err, context.Canceled) && !(known && errors.Is(err, ErrNotAttempted)) {
		status := index.kinds[kind]
		status.State = "error"
		status.LastAttemptAt = now.UTC()
		status.Partial = true
		// Every failure names its own class, so an operator reading the status
		// or the log can tell a permission problem from a timeout, a size limit,
		// a record the index refused, or a listing it could not page through.
		class := inventoryFailureClass(err)
		if status.Error != class || status.FailingSince.IsZero() {
			status.FailingSince = now.UTC()
		}
		status.Error = class
		status.Records = kindRecordCount(index.records, kind)
		index.kinds[kind] = status
	}
}

// inventoryFailureClass names why a kind's listing failed. A loader may supply
// its own class; anything else falls back to the classes the index can prove
// from the error itself.
func inventoryFailureClass(err error) string {
	var classified interface{ Class() string }
	if errors.As(err, &classified) {
		if value := classified.Class(); validText(value, 64) {
			return value
		}
	}
	switch {
	case errors.Is(err, safego.ErrPanic):
		return "internal_error"
	case errors.Is(err, ErrRecordLimit), errors.Is(err, ErrScopeLimit):
		return "record_limit"
	case errors.Is(err, ErrInvalidRecord):
		return "record_rejected"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return "unavailable"
}

// Status returns bounded freshness information for the current indexed view.
func (index *Index) Status(now time.Time) Status {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	snapshot := index.Snapshot()
	result := Status{State: "warming", Kinds: snapshot.Kinds}
	oldest := time.Time{}
	for _, kind := range snapshot.Kinds {
		if kind.Partial {
			result.Partial = true
		}
		if kind.State == "error" {
			result.State = "error"
		} else if kind.Partial && result.State != "error" {
			result.State = "partial"
		} else if kind.State == "ready" && result.State == "warming" {
			result.State = "ready"
		}
		if !kind.ObservedAt.IsZero() && (oldest.IsZero() || kind.ObservedAt.Before(oldest)) {
			oldest = kind.ObservedAt
		}
	}
	if !oldest.IsZero() {
		result.AgeSeconds = now.Sub(oldest).Seconds()
		if result.AgeSeconds < 0 {
			result.AgeSeconds = 0
		}
	}
	return result
}

func (index *Index) Snapshot() Snapshot {
	if index == nil {
		return Snapshot{Records: []Record{}, Kinds: map[string]KindStatus{}}
	}
	index.mu.RLock()
	defer index.mu.RUnlock()
	records := make([]Record, 0, len(index.records))
	for _, record := range index.records {
		records = append(records, cloneRecord(record))
	}
	sort.Slice(records, func(left, right int) bool {
		if records[left].Kind != records[right].Kind {
			return records[left].Kind < records[right].Kind
		}
		if records[left].Namespace != records[right].Namespace {
			return records[left].Namespace < records[right].Namespace
		}
		return records[left].Name < records[right].Name
	})
	kinds := make(map[string]KindStatus, len(index.kinds))
	for kind, status := range index.kinds {
		kinds[kind] = status
	}
	return Snapshot{Records: records, Kinds: kinds}
}

func (index *Index) KindStatus(kind string) (KindStatus, bool) {
	if index == nil {
		return KindStatus{}, false
	}
	index.mu.RLock()
	defer index.mu.RUnlock()
	status, exists := index.kinds[kind]
	return status, exists
}

// RecordFits reports whether the index can hold this record, so a caller can
// check one record without ingesting it and without asking the index to reject a
// whole listing.
func RecordFits(record Record) bool {
	return validRecord(record)
}

func validRecord(record Record) bool {
	if !validOptionalText(record.APIVersion, 256) {
		return false
	}
	if !validText(record.UID, 256) || !validText(record.Kind, 128) || !validText(record.Name, 253) || !validOptionalText(record.Namespace, 253) || !validOptionalText(record.ResourceVersion, 256) || !validOptionalText(record.Phase, 128) || !validOptionalText(record.EventType, 128) || !validOptionalText(record.NodeName, 253) || !validOptionalText(record.Health, 128) {
		return false
	}
	if len(record.Labels) > maxLabels || len(record.Selector) > maxLabels || len(record.References) > 8 || len(record.Summary) > maxSummaryFields || len(record.Owners) > maxOwners || len(record.Images) > maxImages {
		return false
	}
	if len(record.Containers) > 8 || len(record.LogContainers) > 64 || !validOptionalText(record.MainContainer, 63) {
		return false
	}
	if len(record.ContainerLimits) > MaxContainerLimits {
		return false
	}
	for _, limit := range record.ContainerLimits {
		if !validText(limit.Name, 63) || limit.CPUMilli < 0 || limit.MemoryByte < 0 || limit.CPUKnown != (limit.CPUMilli > 0) || limit.MemoryKnown != (limit.MemoryByte > 0) {
			return false
		}
	}
	for _, containers := range [][]ContainerState{record.Containers, record.LogContainers} {
		for _, container := range containers {
			if !validText(container.Name, 63) || !validOptionalText(container.WaitingReason, 64) || !validOptionalText(container.TerminatedReason, 64) || container.RestartCount < 0 || container.Signal < 0 || container.Signal > 64 {
				return false
			}
		}
	}
	for _, value := range []string{record.ReadyStatus, record.ProgressingStatus, record.ProgressingReason, record.AvailableStatus, record.UpdateRevision, record.CurrentRevision, record.Revision} {
		if !validOptionalText(value, 253) {
			return false
		}
	}
	for key, value := range record.Labels {
		if !validText(key, 253) || len(value) > 256 {
			return false
		}
	}
	for key, value := range record.Selector {
		if !validText(key, 253) || len(value) > 256 {
			return false
		}
	}
	for key, names := range record.References {
		if !validText(key, 128) || len(names) > 32 {
			return false
		}
		for _, name := range names {
			if !validText(name, 253) {
				return false
			}
		}
	}
	if !validReferenceSet(record) {
		return false
	}
	for key, value := range record.Summary {
		if !validText(key, 128) || len(value) > 512 || strings.ContainsAny(value, "\x00\r\n") {
			return false
		}
	}
	for _, owner := range record.Owners {
		if !validOptionalText(owner.APIVersion, 256) {
			return false
		}
		if !validText(owner.Kind, 128) || !validOptionalText(owner.Namespace, 253) || !validText(owner.Name, 253) || !validOptionalText(owner.UID, 256) {
			return false
		}
	}
	if target := record.Target; target != nil && (!validText(target.Kind, 128) || !validOptionalText(target.Namespace, 253) || !validText(target.Name, 253) || !validOptionalText(target.UID, 256)) {
		return false
	}
	for _, image := range record.Images {
		if len(image) > maxImageBytes {
			return false
		}
	}
	return RecordWithinBudget(record)
}

// RecordWithinBudget reports whether a record fits the per-record byte budget,
// including the allowance for container log metadata. The fields with a bound
// of their own (ContainerLimits, ReferenceSet) are not counted. A projection
// uses it to bound itself, because a record the index refuses costs the whole
// kind.
func RecordWithinBudget(record Record) bool {
	limit := maxRecordBytes
	if len(record.LogContainers) > 0 {
		base := record
		base.LogContainers = nil
		if estimatedRecordBytes(base) > maxRecordBytes {
			return false
		}
		limit += 16 << 10
	}
	return estimatedRecordBytes(record) <= limit
}

func estimatedRecordBytes(record Record) int {
	size := len(record.APIVersion) + len(record.UID) + len(record.Kind) + len(record.Namespace) + len(record.Name) + len(record.ResourceVersion) + len(record.Phase) + len(record.EventType) + len(record.NodeName) + len(record.Health) + 128
	size += len(record.UpdateRevision) + len(record.CurrentRevision) + len(record.Revision) + len(record.ProgressingReason) + 128
	size += len(record.MainContainer)
	for _, container := range record.Containers {
		size += len(container.Name) + len(container.WaitingReason) + len(container.TerminatedReason) + 72
	}
	for _, container := range record.LogContainers {
		size += len(container.Name) + len(container.WaitingReason) + len(container.TerminatedReason) + 160
	}
	for key, value := range record.Labels {
		size += len(key) + len(value) + 64
	}
	for key, value := range record.Selector {
		size += len(key) + len(value) + 64
	}
	for key, value := range record.Summary {
		size += len(key) + len(value) + 64
	}
	for key, names := range record.References {
		size += len(key) + 64
		for _, name := range names {
			size += len(name) + 32
		}
	}
	for _, owner := range record.Owners {
		size += len(owner.APIVersion) + len(owner.Kind) + len(owner.Namespace) + len(owner.Name) + len(owner.UID) + 64
	}
	for _, image := range record.Images {
		size += len(image) + 32
	}
	if record.Target != nil {
		size += len(record.Target.Kind) + len(record.Target.Namespace) + len(record.Target.Name) + len(record.Target.UID) + 64
	}
	return size
}

func kindRecordCount(records map[string]Record, kind string) int {
	count := 0
	for _, record := range records {
		if record.Kind == kind {
			count++
		}
	}
	return count
}

func cloneRecord(record Record) Record {
	record.Containers = append([]ContainerState(nil), record.Containers...)
	record.LogContainers = append([]ContainerState(nil), record.LogContainers...)
	if record.ContainerLimits != nil {
		record.ContainerLimits = append([]ContainerLimit(nil), record.ContainerLimits...)
	}
	if record.Labels != nil {
		labels := make(map[string]string, len(record.Labels))
		for key, value := range record.Labels {
			labels[key] = value
		}
		record.Labels = labels
	}
	if record.Summary != nil {
		summary := make(map[string]string, len(record.Summary))
		for key, value := range record.Summary {
			summary[key] = value
		}
		record.Summary = summary
	}
	if record.Selector != nil {
		selector := make(map[string]string, len(record.Selector))
		for key, value := range record.Selector {
			selector[key] = value
		}
		record.Selector = selector
	}
	if record.References != nil {
		references := make(map[string][]string, len(record.References))
		for key, names := range record.References {
			references[key] = append([]string(nil), names...)
		}
		record.References = references
	}
	if record.ReferenceSet != nil {
		record.ReferenceSet = append([]string(nil), record.ReferenceSet...)
	}
	record.Owners = append([]OwnerRef(nil), record.Owners...)
	record.Images = append([]string(nil), record.Images...)
	if record.Target != nil {
		target := *record.Target
		record.Target = &target
	}
	return record
}

func validText(value string, maxBytes int) bool {
	return value != "" && len(value) <= maxBytes && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\x00\r\n")
}

func validOptionalText(value string, maxBytes int) bool {
	return value == "" || validText(value, maxBytes)
}
