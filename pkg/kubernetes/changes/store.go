package changes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	"github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

var (
	ErrInvalidQuery = errors.New("kubernetes changes: invalid query")
	ErrStoreLimit   = errors.New("kubernetes changes: stored snapshot exceeds limit")
	ErrLeaseLost    = errors.New("kubernetes changes: capture lease lost")
	// ErrBreakLogStoreUnavailable is a break-log commit to a storage
	// provider that keeps no break-log rows: every built-in backend keeps
	// them, so it names a provider wrapper that does not pass them through.
	ErrBreakLogStoreUnavailable = errors.New("kubernetes changes: storage provider keeps no break-log rows")
)

const (
	defaultRetention    = 24 * time.Hour
	maxChanges          = 5000
	maxStoreBytes       = (4 << 20) + breaklogs.MaxBytes
	maxChangeFields     = 16
	maxLifecycleSamples = 256
)

type Gap struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

type Query struct {
	RootUID   string
	UIDs      map[string]bool
	Since     time.Time
	Until     time.Time
	Namespace string
	Kind      string
	Name      string
	Type      Type
	Limit     int
	Cursor    string
}

type Page struct {
	Items    []Change       `json:"items"`
	Next     string         `json:"next,omitempty"`
	Gaps     []Gap          `json:"gaps,omitempty"`
	Coverage map[string]Gap `json:"coverage,omitempty"`
}

// snapshot is the part of the capture-state document this package owns. The
// document also holds keys it does not own, such as the lease an older
// replica reads; every write keeps those byte for byte (snapshotKeys).
type snapshot struct {
	Changes        []Change                     `json:"changes"`
	Gaps           []Gap                        `json:"gaps,omitempty"`
	Coverage       map[string]Gap               `json:"coverage,omitempty"`
	WarningEvents  map[string]warningCheckpoint `json:"warning_events,omitempty"`
	WarningWindows map[string]warningCheckpoint `json:"warning_windows,omitempty"`
	Crashes        []CrashEvent                 `json:"crashes,omitempty"`
	CrashSequence  uint64                       `json:"crash_sequence,omitempty"`
	CrashStartedAt time.Time                    `json:"crash_started_at,omitempty"`
	CrashGaps      []Gap                        `json:"crash_gaps,omitempty"`
}

type warningCheckpoint struct {
	Count int64     `json:"count"`
	At    time.Time `json:"at"`
}

// snapshotKeys are the document keys snapshot owns.
var snapshotKeys = []string{"changes", "gaps", "coverage", "warning_events", "warning_windows", "crashes", "crash_sequence", "crash_started_at", "crash_gaps"}

type Store struct {
	mu        sync.Mutex
	provider  storage.Provider
	key       string
	retention time.Duration
	archives  []*Store
	// logs keeps the break logs of scope, fenced by the lease at leaseKey.
	// mu orders this process's commits; cache, the state last read or
	// committed, is guarded by cacheMu alone, so a read never waits for a
	// commit in progress.
	logs      storage.KubernetesBreakLogStore
	scope     storage.KubernetesBreakLogScope
	principal string
	leaseKey  string
	cacheMu   sync.Mutex
	cache     *breakLogCache
	// leaseMu orders this process's lease writes; mirrors remembers when
	// the current owner's mirror expires; skew is how far the store's clock
	// is ahead of this process's, the clock the lease record is kept in.
	leaseMu sync.Mutex
	mirrors map[string]time.Time
	// mirrorVersion is the document version the owner last wrote or read
	// its own mirror at; "" when unknown.
	mirrorVersion string
	skew          storage.StoreClockSkew
	// localClock is this process's clock as the lease reads it; nil is
	// time.Now. Tests step it to stand for a clock that jumps.
	localClock func() time.Time
	// unreadable is set once an unreadable stored row was reported.
	unreadable atomic.Bool
	// olderOwnerUntil is when the live lease an older replica holds in the
	// capture-state document expires, on this process's clock, as this
	// process's last claim found it, in Unix nanoseconds; zero when that
	// claim found none.
	olderOwnerUntil atomic.Int64
}

func NewView(provider storage.Provider, scope index.Scope, archiveOrgs []string) (*Store, error) {
	store := NewStore(provider, scope)
	if store == nil || len(archiveOrgs) > 1 {
		return nil, ErrStoreLimit
	}
	for _, org := range archiveOrgs {
		if org == "" || org == scope.OrgID {
			return nil, ErrInvalidQuery
		}
		archiveScope := scope
		archiveScope.OrgID = org
		store.archives = append(store.archives, NewStore(provider, archiveScope))
	}
	return store, nil
}

// NewStore creates a bounded timeline store isolated by the complete scope.
func NewStore(provider storage.Provider, scope index.Scope) *Store {
	if provider == nil || scope.ClusterID == "" {
		return nil
	}
	digest := sha256.Sum256([]byte(scope.OrgID + "\x00" + scope.ClusterID + "\x00" + scope.CredentialID))
	return &Store{provider: provider, key: "kubernetes/changes/" + hex.EncodeToString(digest[:]) + ".json", retention: defaultRetention,
		logs: storage.KubernetesBreakLogStoreOf(provider), scope: storage.KubernetesBreakLogScope{OrgID: scope.OrgID, ClusterID: scope.ClusterID},
		principal: breakLogPrincipal(scope.CredentialID), leaseKey: captureLeaseKey(scope.OrgID, scope.ClusterID)}
}

// NewCaptureState keeps the capture controls apart from the old timeline
// blob. Durable evidence is owned by the provider capability. The lease and
// the break-log rows are keyed by org and cluster only; the break logs are
// shown only to the principal of scope's credential, which stays the same
// across renewals.
func NewCaptureState(provider storage.Provider, scope index.Scope) *Store {
	store := NewStore(provider, scope)
	if store == nil {
		return nil
	}
	store.key = strings.Replace(store.key, "kubernetes/changes/", "kubernetes/capture-state/", 1)
	return store
}

// markCluster names the capture-state document's org and cluster in it. The
// document's name also covers the credential, so a prune of a cluster that
// is no longer configured finds the document only by this field.
func (store *Store) markCluster(document map[string]json.RawMessage) {
	if !strings.HasPrefix(store.key, storage.KubernetesCaptureStatePrefix) {
		return
	}
	marker, err := json.Marshal(storage.KubernetesClusterDigest(store.scope.OrgID, store.scope.ClusterID))
	if err == nil {
		document[storage.KubernetesCaptureStateClusterField] = marker
	}
}

// Append adds projected changes and evicts only the oldest records as required by bounds.
func (store *Store) Append(changes []Change, now time.Time) error {
	return store.AppendContext(context.Background(), changes, now)
}

// AppendContext is Append with its store reads and writes stopping when ctx
// ends.
func (store *Store) AppendContext(ctx context.Context, changes []Change, now time.Time) error {
	return store.CommitCaptureContext(ctx, changes, nil, nil, "", now, nil, nil, false)
}

// MarkGap records a bounded interval for which the timeline cannot guarantee completeness.
func (store *Store) MarkGap(gap Gap) error {
	return store.Commit(nil, []Gap{gap}, nil, "", time.Now().UTC())
}

func (store *Store) Commit(changes []Change, gaps []Gap, coverage map[string]Gap, owner string, now time.Time) error {
	return store.CommitCapture(changes, gaps, coverage, owner, now, nil, nil, false)
}

func (store *Store) CommitCapture(changes []Change, gaps []Gap, coverage map[string]Gap, owner string, now time.Time, crashes []CrashEvent, crashGaps []Gap, podRead bool) error {
	return store.CommitCaptureContext(context.Background(), changes, gaps, coverage, owner, now, crashes, crashGaps, podRead)
}

// CommitCaptureContext is CommitCapture with its store reads and writes
// stopping when ctx ends.
func (store *Store) CommitCaptureContext(ctx context.Context, changes []Change, gaps []Gap, coverage map[string]Gap, owner string, now time.Time, crashes []CrashEvent, crashGaps []Gap, podRead bool) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	for _, change := range changes {
		if !validChange(change) {
			return ErrInvalidQuery
		}
	}
	for _, gap := range gaps {
		if gap.From.IsZero() || gap.To.Before(gap.From) {
			return ErrInvalidQuery
		}
	}
	for kind, interval := range coverage {
		if !safeFilter(kind) || interval.From.IsZero() || interval.To.Before(interval.From) {
			return ErrInvalidQuery
		}
	}
	for _, event := range crashes {
		if !validCrash(event) || event.ObservedAt.After(now) {
			return ErrInvalidQuery
		}
	}
	for _, gap := range crashGaps {
		if gap.From.IsZero() || gap.To.Before(gap.From) {
			return ErrInvalidQuery
		}
	}
	if store == nil {
		return ErrStoreLimit
	}
	return store.commitSnapshotContext(ctx, func(current *snapshot) error {
		// Checked again on every attempt: a claim always rewrites the
		// document (its mirror), so a takeover between this check and the
		// swap fails the swap and is seen here on the retry.
		lease, _, err := store.readLease(ctx)
		if err != nil {
			return err
		}
		if err := leaseAdmits(lease, owner, store.storeTime(time.Now().UTC())); err != nil {
			return err
		}
		if err := mergeCrashes(current, crashes, crashGaps, podRead, now, store.retention); err != nil {
			return err
		}
		cutoff := now.Add(-store.retention)
		pruneWarningCheckpoints(current, now)
		kept := []Change{}
		seen := map[string]int{}
		for _, change := range current.Changes {
			if !change.At.Before(cutoff) {
				seen[change.ID] = len(kept)
				kept = append(kept, change)
			}
		}
		for _, change := range changes {
			if change.At.Before(cutoff) {
				continue
			}
			if change.warning != nil {
				var emit bool
				change, emit = accumulateWarning(current, change, now)
				if !emit {
					continue
				}
			}
			if position, exists := seen[change.ID]; exists {
				if change.Type == WarningBurst {
					previous := kept[position]
					updated := cloneChange(change)
					if previous.At.After(updated.At) {
						updated.At = previous.At
					}
					if previous.Source == "observed" {
						updated.Source = "observed"
					}
					if warningCount(previous) > warningCount(updated) {
						updated.Fields = append([]FieldChange(nil), previous.Fields...)
					}
					kept[position] = updated
				} else if change.Source == "observed" && kept[position].Source == "reconstructed" {
					kept[position] = cloneChange(change)
				}
				continue
			}
			seen[change.ID] = len(kept)
			kept = append(kept, cloneChange(change))
		}
		sort.Slice(kept, func(left, right int) bool {
			if kept[left].At.Equal(kept[right].At) {
				return kept[left].ID < kept[right].ID
			}
			return kept[left].At.Before(kept[right].At)
		})
		current.Changes = kept
		samples := 0
		for _, change := range kept {
			if change.Coalesced {
				samples++
			}
		}
		if samples > maxLifecycleSamples {
			bounded := make([]Change, 0, len(kept))
			for _, change := range kept {
				if change.Coalesced && samples > maxLifecycleSamples {
					samples--
					continue
				}
				bounded = append(bounded, change)
			}
			current.Changes = bounded
		}
		for _, gap := range gaps {
			current.Gaps = append(current.Gaps, gap)
		}
		if current.Coverage == nil && len(coverage) > 0 {
			current.Coverage = map[string]Gap{}
		}
		for kind, interval := range coverage {
			old, exists := current.Coverage[kind]
			if exists && !interval.From.After(old.To) {
				if interval.From.Before(old.From) {
					old.From = interval.From
				}
				if interval.To.After(old.To) {
					old.To = interval.To
				}
				interval = old
			}
			current.Coverage[kind] = interval
		}
		for kind, interval := range current.Coverage {
			if interval.To.Before(cutoff) {
				delete(current.Coverage, kind)
			} else if interval.From.Before(cutoff) {
				interval.From = cutoff
				current.Coverage[kind] = interval
			}
		}
		compactGaps(current)
		for size := historySize(*current); size > 4<<20 && len(current.Crashes) > 0; size = historySize(*current) {
			removed := 0
			for removed < size-(4<<20) && len(current.Crashes) > 0 {
				encoded, _ := json.Marshal(current.Crashes[0])
				removed += len(encoded) + 1
				dropCrash(current)
			}
		}
		for len(current.Changes) > maxChanges || historySize(*current) > 4<<20 {
			if len(current.Changes) == 0 {
				return ErrStoreLimit
			}
			position := 0
			for candidate, change := range current.Changes {
				if change.Coalesced {
					position = candidate
					break
				}
			}
			dropped := current.Changes[position]
			current.Changes = append(current.Changes[:position], current.Changes[position+1:]...)
			if !dropped.Coalesced {
				current.Gaps = append(current.Gaps, Gap{From: dropped.At, To: dropped.At})
			}
			compactGaps(current)
		}
		return nil
	})
}

func compactGaps(current *snapshot) {
	sort.Slice(current.Gaps, func(left, right int) bool { return current.Gaps[left].From.Before(current.Gaps[right].From) })
	combined := []Gap{}
	for _, gap := range current.Gaps {
		appendGap(&combined, gap)
	}
	for len(combined) > 16 {
		combined[1].From = combined[0].From
		combined = combined[1:]
	}
	current.Gaps = combined
}

func warningCount(change Change) int {
	for _, field := range change.Fields {
		if field.Path == "events.warning_count" {
			count, _ := strconv.Atoi(field.To)
			return count
		}
	}
	return 0
}

func pruneWarningCheckpoints(current *snapshot, now time.Time) {
	for _, checkpoints := range []map[string]warningCheckpoint{current.WarningEvents, current.WarningWindows} {
		for key, checkpoint := range checkpoints {
			if checkpoint.At.Before(now.Add(-10 * time.Minute)) {
				delete(checkpoints, key)
			}
		}
	}
}

func accumulateWarning(current *snapshot, change Change, now time.Time) (Change, bool) {
	observation := change.warning
	if change.At.After(now) || change.At.Before(now.Add(-5*time.Minute)) {
		return change, false
	}
	if current.WarningEvents == nil {
		current.WarningEvents = map[string]warningCheckpoint{}
	}
	if current.WarningWindows == nil {
		current.WarningWindows = map[string]warningCheckpoint{}
	}
	digest := sha256.Sum256([]byte(observation.UID))
	eventKey := hex.EncodeToString(digest[:])
	previous, exists := current.WarningEvents[eventKey]
	if exists && (observation.Count <= previous.Count || change.At.Before(previous.At)) {
		return change, false
	}
	baseline := observation.Count
	baselineAt := change.At
	if exists {
		baseline, baselineAt = previous.Count, previous.At
	} else if observation.HasPrevious {
		baseline, baselineAt = observation.Previous, observation.PreviousAt
	} else if observation.First.UTC().Truncate(5 * time.Minute).Equal(change.At.UTC().Truncate(5 * time.Minute)) {
		baseline, baselineAt = 0, observation.First
	}
	if !exists && len(current.WarningEvents) >= maxChanges {
		return change, false
	}
	current.WarningEvents[eventKey] = warningCheckpoint{Count: observation.Count, At: change.At}
	delta := observation.Count - baseline
	if delta <= 0 || change.At.Sub(baselineAt) > 5*time.Minute || baselineAt.After(change.At) {
		return change, false
	}
	window, exists := current.WarningWindows[change.ID]
	if !exists && len(current.WarningWindows) >= maxChanges {
		return change, false
	}
	window.Count += delta
	if change.At.After(window.At) {
		window.At = change.At
	}
	current.WarningWindows[change.ID] = window
	change.warning = nil
	change.Fields = []FieldChange{{Path: "events.warning_count", To: strconv.FormatInt(window.Count, 10)}}
	return change, window.Count >= 5
}

func historySize(current snapshot) int {
	return encodedSize(current)
}

func (store *Store) commitSnapshot(update func(*snapshot) error) error {
	return store.commitSnapshotContext(context.Background(), update)
}

// commitSnapshotContext applies update in a compare-and-swap loop, with each
// store read and write stopping when ctx ends.
func (store *Store) commitSnapshotContext(ctx context.Context, update func(*snapshot) error) error {
	if store == nil || store.provider == nil {
		return ErrStoreLimit
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for attempt := 0; attempt < 64; attempt++ {
		expected, document, err := store.readDocument(ctx)
		if err != nil {
			return err
		}
		current, err := decodeSnapshot(expected)
		if err != nil {
			return err
		}
		before, err := json.Marshal(current)
		if err != nil {
			return ErrStoreLimit
		}
		if err := update(&current); err != nil {
			return err
		}
		owned, err := json.Marshal(current)
		if err != nil {
			return ErrStoreLimit
		}
		if bytes.Equal(before, owned) {
			return nil
		}
		fields := map[string]json.RawMessage{}
		if err := json.Unmarshal(owned, &fields); err != nil {
			return ErrStoreLimit
		}
		for _, key := range snapshotKeys {
			delete(document, key)
		}
		for key, value := range fields {
			document[key] = value
		}
		store.markCluster(document)
		replacement, err := json.Marshal(document)
		if err != nil || len(replacement) > maxStoreBytes {
			return ErrStoreLimit
		}
		if bytes.Equal(expected, replacement) {
			return nil
		}
		if cas, ok := store.provider.(storage.BlobCAS); ok {
			swapped, err := storage.CompareAndSwapBlobContext(ctx, cas, store.key, expected, replacement)
			if err != nil {
				return err
			}
			if swapped {
				return nil
			}
			continue
		}
		return storage.WriteBlobContext(ctx, store.provider, store.key, replacement)
	}
	return ErrStoreLimit
}

type changeCursor struct {
	Binding string
	Since   time.Time
	Until   time.Time
	LastAt  time.Time
	LastID  string
}

// Query returns a stable keyset page over the retained journal.
func (store *Store) Query(query Query, now time.Time) (Page, error) {
	return store.QueryContext(context.Background(), query, now)
}

// QueryContext is Query with its store reads stopping when ctx ends, so a
// request's read of the journal ends at the request's deadline.
func (store *Store) QueryContext(ctx context.Context, query Query, now time.Time) (Page, error) {
	if store == nil || store.provider == nil {
		return Page{}, ErrStoreLimit
	}
	if len(query.Cursor) > 4096 || query.Namespace != "" && !safeFilter(query.Namespace) || query.Kind != "" && !safeFilter(query.Kind) || query.Name != "" && !safeFilter(query.Name) || query.RootUID != "" && !safeFilter(query.RootUID) || query.Type != "" && !validType(query.Type) {
		return Page{}, ErrInvalidQuery
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	requestedSince, requestedUntil := query.Since, query.Until
	bindingBytes, _ := json.Marshal([]string{store.key, query.Namespace, query.Kind, query.Name, string(query.Type), query.RootUID})
	bindingDigest := sha256.Sum256(bindingBytes)
	binding := hex.EncodeToString(bindingDigest[:])
	cursor := changeCursor{Binding: binding}
	offset := 0
	if query.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(query.Cursor)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Binding != binding || cursor.Since.IsZero() || cursor.Until.Before(cursor.Since) || cursor.LastAt.IsZero() || cursor.LastID == "" {
			return Page{}, ErrInvalidQuery
		}
		if !requestedSince.IsZero() && !requestedSince.Equal(cursor.Since) || !requestedUntil.IsZero() && !requestedUntil.Equal(cursor.Until) {
			return Page{}, ErrInvalidQuery
		}
		query.Since, query.Until = cursor.Since, cursor.Until
	}
	if query.Until.IsZero() {
		query.Until = now
	}
	if query.Since.IsZero() || query.Until.Sub(query.Since) > store.retention || query.Since.After(query.Until) {
		query.Since = query.Until.Add(-store.retention)
	}
	if query.Limit <= 0 || query.Limit > 500 {
		query.Limit = 100
	}
	cursor.Since, cursor.Until = query.Since, query.Until
	store.mu.Lock()
	defer store.mu.Unlock()
	current, err := store.readContext(ctx)
	if err != nil {
		return Page{}, err
	}
	seen := make(map[string]bool, len(current.Changes))
	merged := make([]Change, 0, len(current.Changes))
	for _, source := range append([]*Store{store}, store.archives...) {
		part := current
		if source != store {
			part, err = source.readContext(ctx)
			if err != nil {
				return Page{}, err
			}
			current.Gaps = append(current.Gaps, part.Gaps...)
		}
		for _, change := range part.Changes {
			if !seen[change.ID] {
				seen[change.ID] = true
				merged = append(merged, cloneChange(change))
			}
		}
	}
	current.Changes = merged
	sort.Slice(current.Gaps, func(left, right int) bool { return current.Gaps[left].From.Before(current.Gaps[right].From) })
	combinedGaps := []Gap{}
	for _, gap := range current.Gaps {
		appendGap(&combinedGaps, gap)
	}
	current.Gaps = combinedGaps
	filtered := make([]Change, 0, len(current.Changes))
	for _, change := range current.Changes {
		if change.At.Before(query.Since) || change.At.After(query.Until) || query.Namespace != "" && change.Namespace != query.Namespace || query.Kind != "" && change.Kind != query.Kind || query.Name != "" && change.Name != query.Name || query.Type != "" && change.Type != query.Type {
			continue
		}
		if query.RootUID != "" && change.UID != query.RootUID && change.RootUID != query.RootUID && !query.UIDs[change.UID] {
			continue
		}
		if query.Cursor != "" && (change.At.After(cursor.LastAt) || change.At.Equal(cursor.LastAt) && change.ID >= cursor.LastID) {
			continue
		}
		filtered = append(filtered, change)
	}
	sort.Slice(filtered, func(left, right int) bool {
		if filtered[left].At.Equal(filtered[right].At) {
			return filtered[left].ID > filtered[right].ID
		}
		return filtered[left].At.After(filtered[right].At)
	})
	if offset > len(filtered) {
		return Page{}, ErrInvalidQuery
	}
	end := min(offset+query.Limit, len(filtered))
	page := Page{Items: append([]Change(nil), filtered[offset:end]...), Gaps: gapsInWindow(current.Gaps, query.Since, query.Until), Coverage: current.Coverage}
	if end < len(filtered) {
		cursor.LastAt, cursor.LastID = filtered[end-1].At, filtered[end-1].ID
		raw, _ := json.Marshal(cursor)
		page.Next = base64.RawURLEncoding.EncodeToString(raw)
	}
	return page, nil
}

func (store *Store) read() (snapshot, error) {
	return store.readContext(context.Background())
}

func (store *Store) readContext(ctx context.Context) (snapshot, error) {
	encoded, err := storage.ReadBlobContext(ctx, store.provider, store.key)
	if err != nil {
		return snapshot{}, err
	}
	return decodeSnapshot(encoded)
}

func (store *Store) ReadWindow(from, to, now time.Time) (Page, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	current, err := store.read()
	if err != nil {
		return Page{}, err
	}
	page := Page{Items: []Change{}, Coverage: current.Coverage, Gaps: gapsInWindow(current.Gaps, from, to)}
	for _, change := range current.Changes {
		if !change.At.Before(from) && !change.At.After(to) && !change.At.Before(now.Add(-store.retention)) {
			page.Items = append(page.Items, cloneChange(change))
		}
	}
	return page, nil
}

func decodeSnapshot(encoded []byte) (snapshot, error) {
	if len(encoded) == 0 {
		return snapshot{Changes: []Change{}, Gaps: []Gap{}}, nil
	}
	if len(encoded) > maxStoreBytes {
		return snapshot{}, ErrStoreLimit
	}
	var current snapshot
	if err := json.Unmarshal(encoded, &current); err != nil || len(current.Changes) > maxChanges || len(current.Gaps) > 16 || len(current.WarningEvents) > maxChanges || len(current.WarningWindows) > maxChanges {
		return snapshot{}, ErrStoreLimit
	}
	if len(current.Crashes) > maxCrashEvents || len(current.CrashGaps) > 16 {
		return snapshot{}, ErrStoreLimit
	}
	for _, event := range current.Crashes {
		if !validCrash(event) || event.Sequence == 0 || event.Sequence > current.CrashSequence {
			return snapshot{}, ErrStoreLimit
		}
	}
	for _, gap := range current.CrashGaps {
		if gap.From.IsZero() || gap.To.Before(gap.From) {
			return snapshot{}, ErrStoreLimit
		}
	}
	for _, checkpoints := range []map[string]warningCheckpoint{current.WarningEvents, current.WarningWindows} {
		for key, checkpoint := range checkpoints {
			if len(key) > 128 || key == "" || checkpoint.Count < 0 || checkpoint.At.IsZero() {
				return snapshot{}, ErrStoreLimit
			}
		}
	}
	for _, change := range current.Changes {
		if !validChange(change) {
			return snapshot{}, ErrStoreLimit
		}
	}
	for _, gap := range current.Gaps {
		if gap.From.IsZero() || gap.To.Before(gap.From) {
			return snapshot{}, ErrStoreLimit
		}
	}
	if len(current.Coverage) > 32 {
		return snapshot{}, ErrStoreLimit
	}
	for kind, interval := range current.Coverage {
		if !safeFilter(kind) || interval.From.IsZero() || interval.To.Before(interval.From) {
			return snapshot{}, ErrStoreLimit
		}
	}
	return current, nil
}

func validChange(change Change) bool {
	if change.Coalesced && (change.Kind != "Pod" || change.Type != Created && change.Type != Deleted) {
		return false
	}
	if change.Source != "" && change.Source != "observed" && change.Source != "reconstructed" || len(change.Revision) > 256 || len(change.RootUID) > 256 || strings.ContainsAny(change.RootUID, "\x00\r\n") {
		return false
	}
	if change.ID == "" || len(change.ID) > 128 || change.Cluster == "" || len(change.Cluster) > 256 || change.Kind == "" || len(change.Kind) > 128 || change.Name == "" || len(change.Name) > 253 || len(change.Namespace) > 253 || len(change.UID) > 256 || change.At.IsZero() || !validType(change.Type) || len(change.Fields) > maxChangeFields || len(change.Service) > 253 {
		return false
	}
	for _, field := range change.Fields {
		if field.Path == "" || len(field.Path) > 256 || len(field.From) > 1024 || len(field.To) > 1024 || strings.ContainsAny(field.Path+field.From+field.To, "\x00\r\n") {
			return false
		}
	}
	return true
}

func validType(value Type) bool {
	switch value {
	case Created, Deleted, ImageChanged, ReplicasChanged, SpecChanged, RolloutStarted, RolloutCompleted, RolloutStalled, ConfigRefChanged, ConfigChanged, WarningBurst:
		return true
	default:
		return false
	}
}

func safeFilter(value string) bool {
	return len(value) <= 253 && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\x00\r\n")
}

func encodedSize(value snapshot) int {
	encoded, _ := json.Marshal(value)
	return len(encoded)
}

func cloneChange(value Change) Change {
	value.Fields = append([]FieldChange(nil), value.Fields...)
	return value
}

func appendGap(gaps *[]Gap, next Gap) {
	if count := len(*gaps); count > 0 && !next.From.After((*gaps)[count-1].To.Add(time.Second)) {
		if next.To.After((*gaps)[count-1].To) {
			(*gaps)[count-1].To = next.To
		}
		return
	}
	*gaps = append(*gaps, next)
}

func gapsInWindow(gaps []Gap, since, until time.Time) []Gap {
	result := make([]Gap, 0, len(gaps))
	for _, gap := range gaps {
		if !gap.To.Before(since) && !gap.From.After(until) {
			result = append(result, gap)
		}
	}
	return result
}
