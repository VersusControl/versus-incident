package changes

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

const breakSettleAdmissionKey = "kubernetes/break-settle-admission.json"

type breakSettleSlot struct {
	Token string    `json:"token"`
	Until time.Time `json:"until"`
}

func (store *Store) commitBreakSettleSlots(update func([]breakSettleSlot) ([]breakSettleSlot, error)) error {
	if store == nil {
		return ErrStoreLimit
	}
	cas, ok := store.provider.(storage.BlobCAS)
	if !ok {
		return ErrStoreLimit
	}
	for attempt := 0; attempt < 16; attempt++ {
		raw, err := store.provider.ReadBlob(breakSettleAdmissionKey)
		if errors.Is(err, storage.ErrNotFound) {
			raw, err = nil, nil
		}
		if err != nil {
			return err
		}
		slots := []breakSettleSlot{}
		if len(raw) > 4096 || len(raw) > 0 && json.Unmarshal(raw, &slots) != nil || len(slots) > 2 {
			return ErrStoreLimit
		}
		next, err := update(slots)
		if err != nil {
			return err
		}
		replacement, err := json.Marshal(next)
		if err != nil {
			return err
		}
		swapped, err := cas.CompareAndSwapBlob(breakSettleAdmissionKey, raw, replacement)
		if err != nil {
			return err
		}
		if swapped {
			return nil
		}
	}
	return ErrStoreLimit
}

// Admission is deployment-wide: all clusters and the upgrade's default/licensed
// scopes share these two CAS slots, not a per-org or per-cluster budget.
func (store *Store) AcquireBreakSettleSlot(token string, now time.Time) error {
	if token == "" || len(token) > 256 {
		return ErrStoreLimit
	}
	return store.commitBreakSettleSlots(func(slots []breakSettleSlot) ([]breakSettleSlot, error) {
		kept := []breakSettleSlot{}
		for _, slot := range slots {
			if slot.Until.After(now) {
				if slot.Token == token {
					return nil, ErrStoreLimit
				}
				kept = append(kept, slot)
			}
		}
		if len(kept) == 2 {
			return nil, ErrStoreLimit
		}
		return append(kept, breakSettleSlot{token, now.Add(30 * time.Second)}), nil
	})
}

func (store *Store) ReleaseBreakSettleSlot(token string) error {
	return store.commitBreakSettleSlots(func(slots []breakSettleSlot) ([]breakSettleSlot, error) {
		kept := []breakSettleSlot{}
		for _, slot := range slots {
			if slot.Token != token {
				kept = append(kept, slot)
			}
		}
		return kept, nil
	})
}

func (store *Store) BreakLogs(now time.Time) (breaklogs.State, error) {
	return store.breakLogsContext(context.Background(), now)
}

// BreakLogsContext is BreakLogs with its store reads stopping when ctx ends.
// A page passes a context from storage.EvidenceReadContext, so its read uses
// the history read pool. A read never waits for a commit in progress: it
// answers from the state last stored.
func (store *Store) BreakLogsContext(ctx context.Context, now time.Time) (breaklogs.State, error) {
	return store.breakLogsContext(ctx, now)
}

// loadBreakLogs returns the stored state, from the cache while the stored head
// has not moved. A cache is never changed once made, so callers share it.
func (store *Store) loadBreakLogs(ctx context.Context) (*breakLogCache, error) {
	seq, found, err := store.logs.KubernetesBreakLogHead(ctx, store.scope)
	if err != nil {
		return nil, err
	}
	if !found {
		return &breakLogCache{snapshots: map[string]rowDigest{}, records: map[storage.KubernetesBreakLogRecordKey]rowDigest{}, header: digestOf(nil)}, nil
	}
	store.cacheMu.Lock()
	cached := store.cache
	store.cacheMu.Unlock()
	if cached != nil && cached.seq == seq {
		return cached, nil
	}
	read, found, err := store.logs.ReadKubernetesBreakLogs(ctx, store.scope)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, storage.ErrKubernetesBreakLogBaseMoved
	}
	state, dropped := decodeBreakLogs(read, store.principal)
	if dropped > 0 && store.unreadable.CompareAndSwap(false, true) {
		logging.Debugf("kubernetes: %d stored break-log rows unreadable; they are left out and removed at the next commit", dropped)
	}
	logging.Debugf("kubernetes: break-log refresh full snapshots=%d records=%d seq=%d", len(read.Snapshots), len(read.Records), read.Seq)
	loaded := cacheOfRead(read, state)
	store.keepCache(loaded)
	return loaded, nil
}

// keepCache keeps cache unless a newer state is already kept.
func (store *Store) keepCache(cache *breakLogCache) {
	store.cacheMu.Lock()
	defer store.cacheMu.Unlock()
	if store.cache == nil || store.cache.seq <= cache.seq {
		store.cache = cache
	}
}

func (store *Store) dropCache() {
	store.cacheMu.Lock()
	store.cache = nil
	store.cacheMu.Unlock()
}

func (store *Store) breakLogsContext(ctx context.Context, now time.Time) (breaklogs.State, error) {
	if store == nil {
		return breaklogs.State{}, ErrStoreLimit
	}
	state := breaklogs.State{}
	if store.logs != nil {
		cache, err := store.loadBreakLogs(ctx)
		if err != nil {
			return breaklogs.State{}, err
		}
		state = cloneBreakLogState(cache.state)
	}
	if afterRead := time.Now().UTC(); afterRead.After(now) {
		now = afterRead
	}
	for _, archive := range store.archives {
		old, readErr := archive.BreakLogsContext(ctx, now)
		if readErr != nil {
			return breaklogs.State{}, readErr
		}
		known := map[string]bool{}
		for _, item := range state.Snapshots {
			known[item.ID] = true
		}
		for _, item := range old.Snapshots {
			if !known[item.ID] {
				state.Snapshots = append(state.Snapshots, item)
			}
		}
		if err := breaklogs.MergeManifests(&state, old.Manifests, now); err != nil {
			return breaklogs.State{}, err
		}
		knownPods := map[string]bool{}
		for _, pod := range state.PodHistory {
			knownPods[pod.UID] = true
		}
		for _, pod := range old.PodHistory {
			if !knownPods[pod.UID] {
				state.PodHistory = append(state.PodHistory, pod)
			}
		}
		if old.PodHistoryTruncatedAt.After(state.PodHistoryTruncatedAt) {
			state.PodHistoryTruncatedAt = old.PodHistoryTruncatedAt
		}
		state.PodHistoryGaps = append(state.PodHistoryGaps, old.PodHistoryGaps...)
		if state.Jobs == nil {
			state.Jobs = map[string]time.Time{}
		}
		for id, at := range old.Jobs {
			if _, exists := state.Jobs[id]; !exists {
				state.Jobs[id] = at
			}
		}
		state.Gaps = append(state.Gaps, old.Gaps...)
	}
	if err := breaklogs.Merge(&state, nil, nil, "", now); err != nil {
		return breaklogs.State{}, err
	}
	return state, nil
}

// commitBreakLogs applies update to the stored state and commits the rows
// that changed. The commit is fenced by the capture lease: owner must hold it
// (and keep the epoch read here), or, for an empty owner, no lease may be
// held. A commit from a stale base is computed again from the stored state.
func (store *Store) commitBreakLogs(ctx context.Context, owner string, update func(state *breaklogs.State, lease captureLease) error) error {
	if store == nil {
		return ErrStoreLimit
	}
	if store.logs == nil {
		return ErrBreakLogStoreUnavailable
	}
	if _, ok := store.leaseCAS(); !ok {
		return ErrStoreLimit
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for attempt := 0; attempt < 64; attempt++ {
		base, err := store.loadBreakLogs(ctx)
		if errors.Is(err, storage.ErrKubernetesBreakLogBaseMoved) {
			continue
		}
		if err != nil {
			return err
		}
		lease, _, err := store.readLease(ctx)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if err := leaseAdmits(lease, owner, store.storeTime(now)); err != nil {
			return err
		}
		state := cloneBreakLogState(base.state)
		if err := update(&state, lease); err != nil {
			return err
		}
		rows, err := encodeBreakLogs(state, store.principal)
		if err != nil {
			return ErrStoreLimit
		}
		commit := storage.KubernetesBreakLogCommit{Scope: store.scope, LeaseKey: store.leaseKey, Owner: owner, BaseSeq: base.seq,
			SnapshotsBefore: now.Add(-breaklogs.Retention - time.Hour), RecordsExpiredBefore: now.Add(-time.Hour)}
		if owner != "" {
			commit.Epoch = lease.Epoch
		}
		if !base.diff(rows, &commit) {
			return nil
		}
		seq, err := store.logs.CommitKubernetesBreakLogs(ctx, commit)
		switch {
		case errors.Is(err, storage.ErrKubernetesBreakLogBaseMoved):
			store.dropCache()
			continue
		case errors.Is(err, storage.ErrKubernetesBreakLogLeaseLost):
			return ErrLeaseLost
		case err != nil:
			// The commit may or may not have landed: read again next time.
			store.dropCache()
			return err
		}
		logging.Debugf("kubernetes: break-log commit snapshots=%d records=%d removed=%d seq=%d", len(commit.Snapshots), len(commit.Records), len(commit.RemovedSnapshots)+len(commit.RemovedRecords), seq)
		store.keepCache(cacheOfRows(seq, state, rows))
		return nil
	}
	return ErrStoreLimit
}

func (store *Store) CommitBreakLogs(items []breaklogs.Snapshot, gaps []breaklogs.Gap, job, owner string, now time.Time, manifests ...breaklogs.Manifest) error {
	return store.CommitBreakLogsContext(context.Background(), items, gaps, job, owner, now, manifests...)
}

// CommitBreakLogsContext is CommitBreakLogs with its store reads and writes stopping when ctx ends.
func (store *Store) CommitBreakLogsContext(ctx context.Context, items []breaklogs.Snapshot, gaps []breaklogs.Gap, job, owner string, now time.Time, manifests ...breaklogs.Manifest) error {
	return store.commitBreakLogs(ctx, owner, func(state *breaklogs.State, _ captureLease) error {
		if err := breaklogs.MergeManifests(state, manifests, now); err != nil {
			return err
		}
		return breaklogs.Merge(state, items, gaps, job, now)
	})
}

func (store *Store) ObserveBreakPods(pods []breaklogs.ManifestPod, owner string, now time.Time) error {
	return store.ObserveBreakPodsContext(context.Background(), pods, owner, now)
}

// ObserveBreakPodsContext is ObserveBreakPods with its store reads and writes
// stopping when ctx ends.
func (store *Store) ObserveBreakPodsContext(ctx context.Context, pods []breaklogs.ManifestPod, owner string, now time.Time) error {
	if store == nil {
		return ErrStoreLimit
	}
	view, err := store.breakLogsContext(ctx, time.Now().UTC())
	if err != nil {
		return err
	}
	return store.commitBreakLogs(ctx, owner, func(state *breaklogs.State, _ captureLease) error {
		known := map[string]bool{}
		for _, pod := range state.PodHistory {
			known[pod.UID] = true
		}
		for _, pod := range view.PodHistory {
			if !known[pod.UID] {
				state.PodHistory = append(state.PodHistory, pod)
			}
		}
		breaklogs.ObservePods(state, pods, now)
		return breaklogs.Merge(state, nil, nil, "", time.Now().UTC())
	})
}

// ClaimBreakSettle persists an attempt before any network request. Lost queries
// consume that attempt; failover cannot issue an unbounded replay.
func (store *Store) ClaimBreakSettle(id, owner string, now time.Time) (breaklogs.Manifest, error) {
	return store.ClaimBreakSettleContext(context.Background(), id, owner, now)
}

// ClaimBreakSettleContext is ClaimBreakSettle with its store reads and writes
// stopping when ctx ends.
func (store *Store) ClaimBreakSettleContext(ctx context.Context, id, owner string, now time.Time) (breaklogs.Manifest, error) {
	if store == nil || owner == "" {
		return breaklogs.Manifest{}, ErrLeaseLost
	}
	view, err := store.breakLogsContext(ctx, now)
	if err != nil {
		return breaklogs.Manifest{}, err
	}
	var claimed breaklogs.Manifest
	err = store.commitBreakLogs(ctx, owner, func(state *breaklogs.State, lease captureLease) error {
		if err := breaklogs.MergeManifests(state, view.Manifests, now); err != nil {
			return err
		}
		running := 0
		for _, item := range state.Manifests {
			if item.SettlingUntil.After(now) {
				running++
			}
		}
		if running >= 2 {
			return ErrStoreLimit
		}
		for i := range state.Manifests {
			item := &state.Manifests[i]
			if item.ID != id {
				continue
			}
			if item.Done || item.Attempts >= 2 || item.SettleAt.IsZero() || item.SettleAt.After(now) || item.SettlingUntil.After(now) {
				return ErrStoreLimit
			}
			item.Attempts++
			item.SettleEpoch = lease.Epoch
			item.SettlingUntil = now.Add(30 * time.Second)
			item.SettleAt = item.BreakAt.Add(10 * time.Minute)
			if item.SettleAt.Before(item.SettlingUntil) {
				item.SettleAt = item.SettlingUntil
			}
			claimed = *item
			return nil
		}
		return ErrStoreLimit
	})
	return claimed, err
}

func (store *Store) CommitBreakSettle(claim breaklogs.Manifest, items []breaklogs.Snapshot, retry bool, owner string, now time.Time) error {
	return store.CommitBreakSettleContext(context.Background(), claim, items, retry, owner, now)
}

// CommitBreakSettleContext is CommitBreakSettle with its store reads and writes stopping when ctx ends.
func (store *Store) CommitBreakSettleContext(ctx context.Context, claim breaklogs.Manifest, items []breaklogs.Snapshot, retry bool, owner string, now time.Time) error {
	if store == nil || owner == "" {
		return ErrLeaseLost
	}
	return store.commitBreakLogs(ctx, owner, func(state *breaklogs.State, lease captureLease) error {
		for i := range state.Manifests {
			item := &state.Manifests[i]
			if item.ID != claim.ID {
				continue
			}
			if item.Attempts != claim.Attempts || !item.SettlingUntil.Equal(claim.SettlingUntil) || !item.SettlingUntil.After(now) || !item.SettlingUntil.After(time.Now().UTC()) || !item.SettleEpoch.Equal(claim.SettleEpoch) || !claim.SettleEpoch.Equal(lease.Epoch) {
				return ErrLeaseLost
			}
			item.SettlingUntil = time.Time{}
			item.Done = !retry || item.Attempts == 2
			return breaklogs.Merge(state, items, nil, "", now)
		}
		return ErrLeaseLost
	})
}
