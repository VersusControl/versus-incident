package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// inventoryLeaseTTL is how long an inventory lease outlives its last
// renewal. A process that dies without releasing its lease (a crash, an OOM
// kill) blocks every other replica until it expires, and nothing lists the
// cluster meanwhile. It is kept well below the stale limit for kinds read
// every 30 seconds or every minute (3 minutes, see syncKindStale), so a
// takeover after a crash lists the cluster again before its view can turn
// stale: the newest observation is at most one minute-cadence old at the
// crash, then the lease runs out, the next replica claims within its
// one-second poll and lists. inventoryTakeoverBound adds this up, and a test
// keeps it inside the stale limit.
const inventoryLeaseTTL = time.Minute

// inventoryLeaseRenewAfter is how much of its lease an owner uses before it
// renews: a quarter, so a renewal held up for half the lease by a slow or
// failing write (a database hiccup, a GC pause) still lands with a quarter
// of the lease, three retry steps, to spare.
func inventoryLeaseRenewAfter(ttl time.Duration) time.Duration { return ttl / 4 }

// inventoryLeaseRetryStep is how often an owner checks its lease while a
// collection cycle runs, and retries a failed renewal.
func inventoryLeaseRetryStep(ttl time.Duration) time.Duration { return ttl / 12 }

// inventoryTakeoverBound is the oldest the newest observation of a kind read
// every minute can be when a replica that took over a crashed owner's lease
// publishes again: one cadence before the crash, the whole lease, one poll,
// and a generous collection cycle.
const inventoryTakeoverBound = time.Minute + inventoryLeaseTTL + time.Second + 30*time.Second

// inventoryLeaseTTL is the lease length this service claims and renews.
func (service *Service) inventoryLeaseTTL() time.Duration {
	if service != nil && service.leaseTTL > 0 {
		return min(service.leaseTTL, storage.MaxKubernetesInventoryLeaseTerm)
	}
	return inventoryLeaseTTL
}

var errInventoryLeaseLost = errors.New("kubernetes: inventory lease lost")

// errInventoryBaseMoved is a publish diffed against a stored generation that
// another writer has since replaced. Like a lost lease it is a race, not a
// store failure: the next pass reads what changed and collects again.
var errInventoryBaseMoved = fmt.Errorf("%w: stored inventory moved during the publish", errInventoryLeaseLost)

// inventoryLeaseRecord is the cluster's inventory lease: who collects the
// cluster and until when. Its blob is also the history save's guard.
type inventoryLeaseRecord struct {
	Owner   string
	Expires time.Time
}

// inventoryLeaseKey addresses a cluster's inventory lease. Like the stored
// inventory it is keyed by org and cluster, not credential, so two credential
// epochs of one cluster never collect and publish at once.
func inventoryLeaseKey(scope Scope) string {
	return storage.KubernetesInventoryLeasePrefix + storage.KubernetesClusterDigest(scope.OrgID, scope.ClusterID)
}

// publicationKey addresses the cluster's first-publication timestamp. It is
// keyed by org and cluster, like the stored inventory; a renewed credential is
// served stored inventory only as mayRestoreStored allows.
func publicationKey(scope Scope) string {
	return storage.KubernetesFirstPublicationPrefix + storage.KubernetesClusterDigest(scope.OrgID, scope.ClusterID)
}

func readFirstPublication(provider storage.Provider, scope Scope) (time.Time, error) {
	return readFirstPublicationContext(context.Background(), provider, scope)
}

// readFirstPublicationContext is readFirstPublication that stops when ctx
// ends.
func readFirstPublicationContext(ctx context.Context, provider storage.Provider, scope Scope) (time.Time, error) {
	raw, err := storage.ReadBlobContext(ctx, provider, publicationKey(scope))
	if err != nil || len(raw) == 0 {
		return time.Time{}, err
	}
	var at time.Time
	if err := json.Unmarshal(raw, &at); err != nil {
		return time.Time{}, err
	}
	return at.UTC(), nil
}

// rememberFirstPublication only records an already committed ready generation.
// A single CAS wins across credential renewals and workers; it never overwrites
// the original timestamp with a later publication.
func rememberFirstPublication(provider storage.Provider, scope Scope, at time.Time) (time.Time, error) {
	return rememberFirstPublicationContext(context.Background(), provider, scope, at)
}

// rememberFirstPublicationContext is rememberFirstPublication that stops when
// ctx ends.
func rememberFirstPublicationContext(ctx context.Context, provider storage.Provider, scope Scope, at time.Time) (time.Time, error) {
	if at.IsZero() || provider == nil {
		return at, nil
	}
	if recorded, err := readFirstPublicationContext(ctx, provider, scope); err != nil || !recorded.IsZero() {
		return recorded, err
	}
	cas, ok := provider.(storage.BlobCAS)
	if !ok {
		return time.Time{}, errors.New("kubernetes: publication storage requires compare and swap")
	}
	raw, err := json.Marshal(at.UTC())
	if err != nil {
		return time.Time{}, err
	}
	won, err := storage.CompareAndSwapBlobContext(ctx, cas, publicationKey(scope), nil, raw)
	if err != nil {
		return time.Time{}, err
	}
	if won {
		return at.UTC(), nil
	}
	return readFirstPublicationContext(ctx, provider, scope)
}

// preserveFirstPublication migrates an existing, already recorded timestamp even
// when the credential is unavailable. Persistence failure never erases that fact.
func preserveFirstPublication(ctx context.Context, provider storage.Provider, scope Scope, at time.Time) time.Time {
	recorded, err := rememberFirstPublicationContext(ctx, provider, scope, at)
	if err != nil {
		logging.Debugf("kubernetes: first publication metadata persistence deferred")
	}
	if err == nil && !recorded.IsZero() {
		return recorded
	}
	return at.UTC()
}

// recordedFirstReadyAt is the cluster's first ready moment, read from local state
// only. Cluster-scoped publication metadata survives credential renewal; the
// in-memory generation is the fallback for an in-memory deployment, and the
// stored generation's header the fallback for a record that was never written.
//
// No credential is validated on this path and no cluster is read: the marker is
// Versus's own record of a past success, so it has to stay readable exactly when
// the credential that wrote it is dead. A cluster that was never ready, or a
// record that cannot be read right now, yields the zero time — the marker is
// never invented to fill the gap.
func (service *Service) recordedFirstReadyAt() time.Time {
	at, _ := service.recordedFirstReadyAtContext(context.Background())
	return at
}

// recordedFirstReadyAtContext is recordedFirstReadyAt for a request: its store
// reads stop when ctx ends, and when no moment could be found because the store
// failed, that failure is returned with the zero time, so a request is not told
// a cluster never became ready only because the store did not answer.
func (service *Service) recordedFirstReadyAtContext(ctx context.Context) (time.Time, error) {
	if service != nil {
		if at := service.recovery.firstPublication(service.scope.OrgID); !at.IsZero() {
			return at, nil
		}
	}
	if service == nil || service.changes == nil {
		return time.Time{}, nil
	}
	service.changes.mu.Lock()
	provider := service.changes.provider
	service.changes.mu.Unlock()
	// A moment found under this service's own org repairs its missing
	// publication record. One found under another org it only reads, so a
	// read never writes under an org the service does not write to.
	found := func(scope Scope, at time.Time) time.Time {
		if scope.OrgID != service.scope.OrgID {
			return at.UTC()
		}
		return preserveFirstPublication(ctx, provider, scope, at)
	}
	var storeErr error
	for _, org := range service.inventoryReadOrgs() {
		scope := service.scope
		scope.OrgID = org
		var publicationErr error
		if provider != nil {
			var at time.Time
			at, publicationErr = readFirstPublicationContext(ctx, provider, scope)
			if publicationErr == nil && !at.IsZero() {
				return at, nil
			}
			if publicationErr != nil && storeErr == nil {
				storeErr = publicationErr
			}
		}
		indexScope := service.indexScope()
		indexScope.OrgID = org
		service.changes.mu.Lock()
		cache := service.changes.inventories[indexScope]
		service.changes.mu.Unlock()
		if cache != nil {
			cache.mu.RLock()
			recorded := cache.generation.FirstReadyAt
			cache.mu.RUnlock()
			if !recorded.IsZero() {
				return found(scope, recorded), nil
			}
		}
		if provider == nil || publicationErr != nil {
			continue
		}
		// A publish commits the generation before it writes the publication
		// record, so when that write did not land the stored generation's
		// header still carries the moment. Only the header is read.
		generation, err := readInventoryHeader(storage.EvidenceReadContext(ctx), provider, scope)
		var readErr inventoryStoreReadError
		if errors.As(err, &readErr) && storeErr == nil {
			storeErr = err
		}
		if err == nil && !generation.FirstReadyAt.IsZero() {
			return found(scope, generation.FirstReadyAt), nil
		}
	}
	return time.Time{}, storeErr
}

// recordedSnapshotObservedAt is when the cluster's stored snapshot was last
// observed, read from local state only, along the same two-step path as
// recordedFirstReadyAt: the published generation in memory first, then the copy
// that survives a restart.
//
// No credential is validated and no cluster is read, so the age survives the very
// credential fault that makes a read fail. A cluster that never published a
// snapshot yields the zero time, and the caller omits the age instead of claiming
// the data is current.
func (service *Service) recordedSnapshotObservedAt(ctx context.Context) time.Time {
	if service == nil || service.changes == nil {
		return time.Time{}
	}
	service.changes.mu.Lock()
	cache := service.changes.inventories[service.indexScope()]
	provider := service.changes.provider
	service.changes.mu.Unlock()
	if cache != nil {
		cache.mu.RLock()
		generation := cache.generation
		cache.mu.RUnlock()
		if observed := snapshotObservedAt(generation); !observed.IsZero() {
			return observed
		}
	}
	if provider == nil {
		return time.Time{}
	}
	for _, org := range service.inventoryReadOrgs() {
		scope := service.scope
		scope.OrgID = org
		// Only the observation time is taken, cluster metadata like the
		// first ready moment, so no credential decides it. It is in the
		// stored generation's header; its objects are not read.
		generation, err := readInventoryHeader(storage.EvidenceReadContext(ctx), provider, scope)
		if err != nil {
			continue
		}
		if observed := snapshotObservedAt(generation); !observed.IsZero() {
			return observed
		}
	}
	return time.Time{}
}

// snapshotObservedAt is the oldest observation in a generation: the age of the
// data at its oldest, which is the age a surface can honestly show for it.
func snapshotObservedAt(generation inventoryGeneration) time.Time {
	oldest := time.Time{}
	for _, state := range generation.View.Kinds {
		if !state.ObservedAt.IsZero() && (oldest.IsZero() || state.ObservedAt.Before(oldest)) {
			oldest = state.ObservedAt
		}
	}
	if oldest.IsZero() {
		return time.Time{}
	}
	return oldest.UTC()
}

// inventoryPublisher names the credential this service collects under, as a
// digest, so a stored generation tells which credential published it.
// Recovery generations are left out, as in every stored scope: a recovered
// credential with the same principal is the same publisher.
func (service *Service) inventoryPublisher() string {
	return logIdentity("inventory-publisher\x00" + service.persistentCredentialID)
}

// mayRestoreStored reports whether a stored generation may go on to this
// credential's restore. One its own credential published may. One another
// credential published may only where a restore proof decides, which needs the
// history store; without one it is not served, and the cluster is collected
// afresh as on a first sync, so renewing a credential never widens what it
// sees.
func (service *Service) mayRestoreStored(generation inventoryGeneration) bool {
	return len(generation.View.Kinds) == 0 || generation.PublishedUnder == service.inventoryPublisher() || service.evidenceStore() != nil
}

// inventoryReadOrgs is the set of org scopes this service may read a stored
// generation from, in precedence order.
func (service *Service) inventoryReadOrgs() []string {
	if len(service.readOrgs) > 0 {
		return service.readOrgs
	}
	return []string{service.scope.OrgID}
}

type inventoryLease struct {
	mu       sync.Mutex
	provider storage.Provider
	cas      storage.BlobCAS
	store    storage.KubernetesInventoryStore
	scope    Scope
	record   inventoryLeaseRecord
	expected []byte
	ttl      time.Duration
	// clock is this process's clock (nil is the wall clock), and skew is how
	// far the store's clock is ahead of it. Expiries are written and compared
	// in store time, so replicas whose clocks disagree still agree on when a
	// lease runs out.
	clock func() time.Time
	skew  time.Duration
}

// now is the current time on the store's clock.
func (lease *inventoryLease) now() time.Time {
	local := time.Now()
	if lease.clock != nil {
		local = lease.clock()
	}
	return local.Add(lease.skew)
}

// remaining is how long the lease has left; the caller holds lease.mu.
func (lease *inventoryLease) remaining() time.Duration {
	return lease.record.Expires.Sub(lease.now())
}

func (lease *inventoryLease) leaseTTL() time.Duration {
	if lease.ttl > 0 {
		return lease.ttl
	}
	return inventoryLeaseTTL
}

// expiresAt is when the lease runs out unless renewed, on this process's
// clock.
func (lease *inventoryLease) expiresAt() time.Time {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	return time.Now().Add(lease.remaining())
}

// inventoryStoredHead names the stored generation a read found.
type inventoryStoredHead struct {
	Seq      int64
	Revision string
}

func readInventoryGeneration(provider storage.Provider, scope Scope, revision string) (inventoryGeneration, inventoryStoredHead, error) {
	return readInventoryGenerationContext(context.Background(), provider, scope, revision)
}

// readInventoryGenerationContext reads the stored generation of scope's org
// and cluster in one consistent read, and stops when ctx ends, so a worker
// waiting on a database that does not answer can still be stopped. When the
// stored generation is revision it answers only the head: nothing new to
// read. A cluster never published answers an empty generation.
func readInventoryGenerationContext(ctx context.Context, provider storage.Provider, scope Scope, revision string) (inventoryGeneration, inventoryStoredHead, error) {
	store := inventoryStoreOf(provider)
	if store == nil {
		return inventoryGeneration{}, inventoryStoredHead{}, nil
	}
	if revision != "" {
		head, found, err := store.KubernetesInventoryHead(ctx, storedInventoryScope(scope))
		if err != nil {
			return inventoryGeneration{}, inventoryStoredHead{}, inventoryStoreReadError{err}
		}
		if !found {
			return inventoryGeneration{}, inventoryStoredHead{}, nil
		}
		if head.Revision == revision {
			return inventoryGeneration{}, inventoryStoredHead{Seq: head.Seq, Revision: head.Revision}, nil
		}
	}
	read, found, err := store.ReadKubernetesInventory(ctx, storedInventoryScope(scope), 0)
	if err != nil {
		return inventoryGeneration{}, inventoryStoredHead{}, inventoryStoreReadError{err}
	}
	if !found {
		return inventoryGeneration{}, inventoryStoredHead{}, nil
	}
	head := inventoryStoredHead{Seq: read.Head.Seq, Revision: read.Head.Revision}
	if head.Revision == revision {
		return inventoryGeneration{}, head, nil
	}
	generation, _, err := decodeInventoryRead(read)
	if err != nil {
		return inventoryGeneration{}, head, err
	}
	return generation, head, nil
}

// readInventoryHeader reads the stored generation of scope's org and cluster
// without its objects: the kinds, their observation times and the rest of the
// header. It reads the head, then only the rows changed since that head, which
// are none unless a publish lands in between. A cluster never published
// answers an empty generation.
func readInventoryHeader(ctx context.Context, provider storage.Provider, scope Scope) (inventoryGeneration, error) {
	store := inventoryStoreOf(provider)
	if store == nil {
		return inventoryGeneration{}, nil
	}
	head, found, err := store.KubernetesInventoryHead(ctx, storedInventoryScope(scope))
	if err != nil {
		return inventoryGeneration{}, inventoryStoreReadError{err}
	}
	if !found {
		return inventoryGeneration{}, nil
	}
	read, found, err := store.ReadKubernetesInventory(ctx, storedInventoryScope(scope), head.Seq)
	if err != nil {
		return inventoryGeneration{}, inventoryStoreReadError{err}
	}
	if !found {
		return inventoryGeneration{}, nil
	}
	var generation inventoryGeneration
	if err := json.Unmarshal(read.Head.Header, &generation); err != nil {
		return inventoryGeneration{}, inventoryPayloadError{err}
	}
	generation.Revision = read.Head.Revision
	return generation, nil
}

// refreshStoredInventory is the worker's read of its own scope's stored
// generation. It asks the store for the head only and, when the head moved,
// for the rows changed since the generation this replica holds, which it
// applies to that generation. It reads everything only when it holds no
// generation or the store no longer keeps the changes. Another org's
// generation, read only to seed a fresh collection, is read in full. Like
// readInventoryGeneration, it answers only the head when the stored generation
// is revision.
func (service *Service) refreshStoredInventory(ctx context.Context, cache *inventoryCache, provider storage.Provider, scope Scope, revision string) (inventoryGeneration, inventoryStoredHead, error) {
	store := inventoryStoreOf(provider)
	if store == nil || cache == nil || scope.OrgID != service.scope.OrgID || scope.ClusterID != service.scope.ClusterID {
		return readInventoryGenerationContext(ctx, provider, scope, revision)
	}
	head, found, err := store.KubernetesInventoryHead(ctx, storedInventoryScope(scope))
	if err != nil {
		return inventoryGeneration{}, inventoryStoredHead{}, inventoryStoreReadError{err}
	}
	if !found {
		return inventoryGeneration{}, inventoryStoredHead{}, nil
	}
	cache.mu.RLock()
	var held inventoryStoredState
	if cache.stored != nil && cache.stored.org == scope.OrgID {
		held = *cache.stored
		if held.generation == nil && cache.generation.Revision == held.revision {
			// A publish of this process: the generation it committed is the
			// one it serves.
			current := cache.generation
			held.generation = &current
		}
	}
	cache.mu.RUnlock()
	stored := inventoryStoredHead{Seq: head.Seq, Revision: head.Revision}
	if held.hashes != nil && held.seq == head.Seq && held.revision == head.Revision {
		if head.Revision == revision {
			return inventoryGeneration{}, stored, nil
		}
		if held.generation != nil {
			return *held.generation, stored, nil
		}
	}
	since := int64(0)
	if held.hashes != nil && held.generation != nil && held.seq < head.Seq {
		since = held.seq
	}
	read, found, err := store.ReadKubernetesInventory(ctx, storedInventoryScope(scope), since)
	if err != nil {
		return inventoryGeneration{}, inventoryStoredHead{}, inventoryStoreReadError{err}
	}
	if !found {
		return inventoryGeneration{}, inventoryStoredHead{}, nil
	}
	mode := "full"
	var generation inventoryGeneration
	var hashes map[inventoryRowID]inventoryRowHash
	if read.Full {
		generation, hashes, err = decodeInventoryRead(read)
	} else {
		mode = "delta"
		generation, hashes, err = mergeInventoryDelta(held, read)
		if errors.Is(err, errInventoryHeldMismatch) {
			mode = "full"
			read, found, err = store.ReadKubernetesInventory(ctx, storedInventoryScope(scope), 0)
			if err != nil {
				return inventoryGeneration{}, inventoryStoredHead{}, inventoryStoreReadError{err}
			}
			if !found {
				return inventoryGeneration{}, inventoryStoredHead{}, nil
			}
			generation, hashes, err = decodeInventoryRead(read)
		}
	}
	stored = inventoryStoredHead{Seq: read.Head.Seq, Revision: read.Head.Revision}
	cache.mu.Lock()
	if err != nil {
		cache.stored = nil
	} else {
		loaded := generation
		cache.stored = &inventoryStoredState{org: scope.OrgID, seq: read.Head.Seq, revision: read.Head.Revision, hashes: hashes, generation: &loaded}
	}
	cache.mu.Unlock()
	if err != nil {
		return inventoryGeneration{}, stored, err
	}
	logging.Debugf("kubernetes: inventory refresh mode=%s rows=%d", mode, len(read.Rows))
	if stored.Revision == revision {
		return inventoryGeneration{}, stored, nil
	}
	return generation, stored, nil
}

type inventoryPayloadError struct{ error }

func (err inventoryPayloadError) Unwrap() error { return err.error }

// inventoryStoreReadError is a published generation the store did not hand
// over: it timed out, was unreachable or failed the read. The stored data
// itself was never seen, so nothing is known about the cluster.
type inventoryStoreReadError struct{ error }

func (err inventoryStoreReadError) Unwrap() error { return err.error }

// inventoryReadAnswer names a reader's failed read of the published generation
// for the store when the store failed it, with the same classes a saved
// history read uses, so a database that stalls is never reported as a
// Kubernetes timeout. Any other failure is returned unchanged.
func inventoryReadAnswer(err error) error {
	var store inventoryStoreReadError
	if errors.As(err, &store) {
		return historyReadError(store.error)
	}
	return err
}

func (service *Service) claimInventory(ctx context.Context, provider storage.Provider, owner string) (*inventoryLease, bool, error) {
	if provider == nil {
		return &inventoryLease{record: inventoryLeaseRecord{Owner: owner}}, true, nil
	}
	cas, ok := provider.(storage.BlobCAS)
	store := inventoryStoreOf(provider)
	if !ok || store == nil {
		return nil, false, errors.New("kubernetes: atomic inventory storage unavailable")
	}
	raw, err := storage.ReadBlobContext(ctx, provider, inventoryLeaseKey(service.scope))
	if err != nil {
		return nil, false, storageStageFailure("lease", err)
	}
	var record inventoryLeaseRecord
	if len(raw) > 0 && json.Unmarshal(raw, &record) != nil {
		return nil, false, storageStageFailure("lease", ErrInvalidArguments)
	}
	// Expiry is judged on the store's clock where the store has one, the
	// clock the store's own fences use, so a replica whose clock runs ahead
	// cannot take a live lease and one running behind does not wait past
	// its expiry.
	lease := &inventoryLease{provider: provider, cas: cas, store: store, scope: service.scope, ttl: service.inventoryLeaseTTL(), clock: service.leaseClock}
	now := time.Time{}
	if clock := storeClockOf(provider); clock != nil {
		storeNow, err := service.leaseSkew.Sample(ctx, clock, lease.now)
		switch {
		case errors.Is(err, storage.ErrUnsupported):
			// A wrapper whose store keeps no clock: the local clock, as for
			// memory and file stores.
		case err != nil:
			return nil, false, storageStageFailure("lease", err)
		default:
			// The decision uses the store's answer itself, so time spent
			// waiting for it never makes a live lease look expired.
			now = storeNow
			lease.skew = service.leaseSkew.Skew()
		}
	}
	if now.IsZero() {
		now = lease.now()
	}
	// An expiry further ahead than an inventory lease can run is held by no
	// one, as the store's publish fence judges it: the claim takes it over.
	honored := storage.KubernetesLeaseExpiryHonored(record.Expires, now, storage.MaxKubernetesInventoryLeaseTerm)
	if record.Owner != owner && record.Expires.After(now) && honored {
		return nil, false, nil
	}
	ttl := lease.ttl
	if record.Owner == owner && honored && record.Expires.After(now.Add(ttl-inventoryLeaseRenewAfter(ttl))) {
		lease.record, lease.expected = record, raw
		return lease, true, nil
	}
	record.Owner, record.Expires = owner, now.Add(ttl)
	replacement, err := json.Marshal(record)
	if err != nil {
		return nil, false, err
	}
	var won bool
	err = service.commitStorage(ctx, "lease", func(ctx context.Context) error {
		var err error
		won, err = storage.CompareAndSwapBlobContext(ctx, cas, inventoryLeaseKey(service.scope), raw, replacement)
		return err
	})
	lease.record, lease.expected = record, replacement
	return lease, won, err
}

func (lease *inventoryLease) renew(ctx context.Context, service *Service) error {
	if lease.cas == nil {
		return ctx.Err()
	}

	lease.mu.Lock()
	defer lease.mu.Unlock()
	return lease.renewHeld(ctx, service)
}

// renewHeld renews the lease under the credential epoch fence; the caller
// holds lease.mu.
func (lease *inventoryLease) renewHeld(ctx context.Context, service *Service) error {
	if lease.remaining() <= 0 {
		return errInventoryLeaseLost
	}
	return service.commitStorage(ctx, "lease", func(ctx context.Context) error { return lease.renewFenced(ctx) })
}

// renewFenced renews the lease; the caller holds lease.mu and is already inside
// the credential epoch fence, as a history save is.
func (lease *inventoryLease) renewFenced(ctx context.Context) error {
	if lease.remaining() <= 0 {
		return errInventoryLeaseLost
	}
	record := lease.record
	record.Expires = lease.now().Add(lease.leaseTTL())
	replacement, err := json.Marshal(record)
	if err != nil {
		return err
	}
	won, err := storage.CompareAndSwapBlobContext(ctx, lease.cas, inventoryLeaseKey(lease.scope), lease.expected, replacement)
	if err == nil && !won {
		return errInventoryLeaseLost
	}
	if err == nil {
		lease.record, lease.expected = record, replacement
	}
	return err
}

// commitStorage runs one storage write under the credential epoch fence. Only
// the store's own answer is a storage failure: a credential that cannot be
// resolved or accepted before the write keeps its meaning, so it still reaches
// the credential recovery gate.
func (service *Service) commitStorage(ctx context.Context, stage string, commit func(context.Context) error) error {
	return service.commitCredential(ctx, func(ctx context.Context) error { return storageStageFailure(stage, commit(ctx)) })
}

// commitAdmitted runs one storage write that the credential epoch fence
// admits, without holding the fence while the store works. It is for a write
// whose context already ends with the epoch, such as a history save: the
// fence answers the same credential and lease questions as commitStorage, and
// an epoch that ends during the write cancels it and is reported as the
// commit conflict a held fence would have reported.
func (service *Service) commitAdmitted(ctx context.Context, stage string, commit func() error) error {
	if err := service.commitCredential(ctx, func(ctx context.Context) error { return nil }); err != nil {
		return err
	}
	err := storageStageFailure(stage, commit())
	if epoch := service.identity; epoch != nil && epoch.ctx.Err() != nil {
		epoch.mu.Lock()
		cause := retiredEpochCauseLocked(epoch)
		epoch.mu.Unlock()
		return commitConflictError{cause: cause}
	}
	return err
}

func (lease *inventoryLease) release() error {
	if lease.cas == nil {
		return nil
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	raw, err := lease.provider.ReadBlob(inventoryLeaseKey(lease.scope))
	if err != nil {
		return err
	}
	var record inventoryLeaseRecord
	if json.Unmarshal(raw, &record) != nil {
		return ErrInvalidArguments
	}
	if record.Owner != lease.record.Owner {
		return nil
	}
	record.Owner, record.Expires = "", time.Time{}
	replacement, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = lease.cas.CompareAndSwapBlob(inventoryLeaseKey(lease.scope), raw, replacement)
	return err
}

func (lease *inventoryLease) publish(ctx context.Context, service *Service, generation *inventoryGeneration) error {
	generation.Revision = uuid.NewString()
	// The first ready moment is stamped on the generation being published, so it
	// holds for an in-memory cluster too; with a store the publication record
	// written after the commit makes it the cluster's durable copy.
	if lease.provider != nil {
		at, err := readFirstPublicationContext(ctx, lease.provider, lease.scope)
		if err != nil {
			return err
		}
		if !at.IsZero() {
			generation.FirstReadyAt = at
		}
	}
	if generation.FirstReadyAt.IsZero() {
		generation.FirstReadyAt = service.recovery.firstPublication(service.scope.OrgID)
	}
	generation.markFirstReady(time.Now())
	generation.PublishedUnder = service.inventoryPublisher()
	if lease.store == nil {
		return ctx.Err()
	}
	lease.mu.Lock()
	owner := lease.record.Owner
	if lease.remaining() <= 0 {
		lease.mu.Unlock()
		return errInventoryLeaseLost
	}
	lease.mu.Unlock()

	service.changes.mu.Lock()
	cache := service.changes.inventories[service.indexScope()]
	service.changes.mu.Unlock()
	generation.EvidenceBatch = nil
	generation.EvidenceFailure = ""
	// No capture is prepared while a save runs or the store's backoff waits:
	// the checkpoint is not read, and the first capture after it covers every
	// change since the last saved one.
	if service.historyCaptureDue(cache) {
		previous := previousCapture(cache)
		refusal := ""
		if evidenceErr := service.prepareEvidence(ctx, generation, previous); evidenceErr != nil {
			generation.EvidenceFailure = errorClass(evidenceErr)
			refusal = "reason=" + captureRefusalReason(evidenceErr) + " class=" + generation.EvidenceFailure
		} else if generation.EvidenceBatch != nil {
			generation.EvidenceBatch.ChangeLimit = historySaveChangeLimit(cache)
			generation.CaptureID, generation.CaptureRevision = generation.EvidenceBatch.ID, generation.Revision
		}
		noteCaptureRefusal(service.scope, cache, refusal)
	}
	encoded, err := encodeInventoryGeneration(generation)
	if err != nil {
		return err
	}
	base, err := lease.publishBase(ctx, cache)
	if err != nil {
		return storageStageFailure("read", err)
	}
	rows, written, removed, sections, hashes := inventoryDelta(encoded, base.hashes)
	var seq int64
	started := time.Now()
	// One transaction writes the changed rows and moves the head. It is fenced
	// by the lease, and the commit is the only publication point.
	err = service.commitStorage(ctx, "payload", func(ctx context.Context) error {
		var err error
		seq, err = lease.store.PublishKubernetesInventory(ctx, storage.KubernetesInventoryPublish{
			Scope: storedInventoryScope(lease.scope), LeaseKey: inventoryLeaseKey(lease.scope), Owner: owner,
			BaseSeq: base.seq, Revision: generation.Revision, Header: encoded.header, Rows: rows,
			TombstoneAge: storage.DefaultKubernetesInventoryTombstoneAge,
		})
		switch {
		case errors.Is(err, storage.ErrKubernetesInventoryLeaseLost):
			return errInventoryLeaseLost
		case errors.Is(err, storage.ErrKubernetesInventoryBaseMoved):
			return errInventoryBaseMoved
		}
		return err
	})
	service.recovery.stage("payload", started, err)
	if cache != nil {
		cache.mu.Lock()
		if err != nil {
			// Whether a failed commit landed is not known: the next publish
			// reads the stored rows again rather than diff against a guess.
			cache.stored = nil
		} else {
			cache.stored = &inventoryStoredState{org: lease.scope.OrgID, seq: seq, revision: generation.Revision, hashes: hashes}
		}
		cache.mu.Unlock()
	}
	if err != nil {
		return err
	}
	logging.Debugf("kubernetes: inventory publish rows=%d removed=%d sections=%d seq=%d", written, removed, sections, seq)
	if _, markerErr := rememberFirstPublication(lease.provider, lease.scope, generation.FirstReadyAt); markerErr != nil {
		return markerErr
	}
	return nil
}

// publishBase is the stored publish a new one is diffed against: the one this
// process last read or wrote, or, when it knows of none, the store's current
// rows, read now.
func (lease *inventoryLease) publishBase(ctx context.Context, cache *inventoryCache) (inventoryStoredState, error) {
	if cache != nil {
		cache.mu.RLock()
		held := cache.stored
		cache.mu.RUnlock()
		if held != nil && held.org == lease.scope.OrgID && held.hashes != nil {
			return *held, nil
		}
	}
	read, found, err := lease.store.ReadKubernetesInventory(ctx, storedInventoryScope(lease.scope), 0)
	if err != nil || !found {
		return inventoryStoredState{org: lease.scope.OrgID, hashes: map[inventoryRowID]inventoryRowHash{}}, err
	}
	hashes := make(map[inventoryRowID]inventoryRowHash, len(read.Rows))
	for _, row := range read.Rows {
		hashes[inventoryRowID{row.Part, row.Scope, row.Key}] = hashInventoryRow(row.Data)
	}
	return inventoryStoredState{org: lease.scope.OrgID, seq: read.Head.Seq, revision: read.Head.Revision, hashes: hashes}, nil
}

func hydrateInventory(view kubeindex.Snapshot) (*kubeindex.Index, error) {
	return kubeindex.Restore(view)
}

func (lease *inventoryLease) commitJournal(parent context.Context, service *Service, generation inventoryGeneration) error {
	if generation.EvidenceBatch == nil {
		return nil
	}
	// The lease lock is held only to read and renew the lease, never while
	// the store works: a cycle publishing live data takes the same lock.
	short := func() bool { return lease.cas != nil && lease.remaining() < lease.leaseTTL()/2 }
	var left time.Duration
	var expected []byte
	var owner string
	if err := func() error {
		lease.mu.Lock()
		defer lease.mu.Unlock()
		if lease.remaining() <= 0 {
			return kubechanges.ErrLeaseLost
		}
		// A large capture is saved in several transactions. Start it with at
		// least half a lease ahead, and confirm the lease before each
		// transaction, so every part is fenced by a lease that is still held.
		if short() {
			if err := lease.renewHeld(parent, service); err != nil {
				return err
			}
		}
		left, expected, owner = lease.remaining(), append([]byte(nil), lease.expected...), lease.record.Owner
		return nil
	}(); err != nil {
		return err
	}
	// The save stops when the lease runs out; each renewal between its
	// transactions moves that point, so a long save that keeps its lease is
	// not cut at the expiry it started with.
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	expiry := time.AfterFunc(left, cancel)
	defer expiry.Stop()
	batch := *generation.EvidenceBatch
	// The save is fenced by who holds the lease, not by its bytes: this
	// process's own publications and renewals rewrite the lease while the
	// save runs and must never conflict with it.
	batch.GuardKey, batch.GuardExpected, batch.GuardOwner = inventoryLeaseKey(lease.scope), expected, owner
	// Called by the store inside the save, between its transactions.
	batch.KeepLease = func(keepCtx context.Context) ([]byte, error) {
		// Each transaction is admitted only while the proof that fenced the
		// capture still stands: a save never lands after it failed.
		if cache := service.inventoryCache(); cache != nil {
			cache.mu.RLock()
			_, refused := service.historySaveAuthorityLocked(cache)
			cache.mu.RUnlock()
			if refused {
				return nil, errHistorySaveRefused
			}
		}
		lease.mu.Lock()
		defer lease.mu.Unlock()
		if lease.remaining() <= 0 {
			return nil, kubechanges.ErrLeaseLost
		}
		if short() {
			if err := lease.renewFenced(keepCtx); err != nil {
				return nil, storageStageFailure("lease", err)
			}
			expiry.Reset(lease.remaining())
		}
		return append([]byte(nil), lease.expected...), nil
	}
	generation.EvidenceBatch = &batch
	started := time.Now()
	err := service.commitEvidence(ctx, generation)
	service.recovery.stage("journal", started, err)
	service.changes.mu.Lock()
	cache := service.changes.inventories[service.indexScope()]
	service.changes.mu.Unlock()
	return service.abandonRejectedHistorySave(cache, batch.ID, err)
}

// abandonRejectedHistorySave stops a capture the history store rejected for good
// from blocking collection. Retrying the same capture cannot succeed, so it is
// dropped: the stored rejection note keeps the outage visible, and the next
// capture is prepared against the unchanged checkpoint as a known failure, so
// it records the uncovered interval as a coverage gap. Every other failure is
// returned unchanged and keeps its retry.
func (service *Service) abandonRejectedHistorySave(cache *inventoryCache, batchID string, err error) error {
	key := problemKey(service.scope.OrgID, service.scope.ClusterID, "history_save")
	if err == nil {
		problems().Clear(key, "kubernetes: cluster %q history saves again", service.scope.ClusterID)
	}
	var saveFailure *captureStorageError
	if !errors.As(err, &saveFailure) || !saveFailure.rejected || cache == nil {
		return err
	}
	cache.mu.Lock()
	cache.abandonedSave = batchID
	cache.mu.Unlock()
	reason := captureRefusalReason(err)
	problems().Fail(slog.LevelWarn, key, reason, "kubernetes: cluster %q history store rejected a capture; collection continues and the next capture records the gap reason=%s (storage rejected); restarting does not help, so if it repeats on every capture report it with this line", service.scope.ClusterID, reason)
	return nil
}

// noteCaptureRefusal logs a capture refused before saving when the reason
// differs from the last one logged for the cache's scope, and logs once when
// captures are prepared for saving again. refusal is empty for a capture that
// was prepared. A scope without a cache yet logs every refusal.
//
// A refusal that can never succeed warns through the shared throttle, keyed
// by org and cluster, so a successor service after a credential rotation
// does not warn again; the line that ends it is shown at info. A refusal the
// next capture usually clears (permissions not confirmed yet, an incomplete
// listing, a storage timeout) is debug, since a lasting cause of those is
// warned about by the inventory cycle.
func noteCaptureRefusal(scope Scope, cache *inventoryCache, refusal string) {
	key := problemKey(scope.OrgID, scope.ClusterID, "capture_refusal")
	if refusal == "" && problems().Clear(key, "kubernetes: cluster %q lasting capture refusal cleared", scope.ClusterID) {
		logging.Infof("kubernetes: cluster %q history captures are prepared for saving again", scope.ClusterID)
	}
	if cache != nil {
		cache.refusal.mu.Lock()
		previous := cache.refusal.logged
		cache.refusal.logged = refusal
		cache.refusal.mu.Unlock()
		if refusal == previous {
			return
		}
		if refusal == "" {
			if !captureRefusalLasting(previous) {
				logging.Debugf("kubernetes: history captures are prepared for saving again")
			}
			return
		}
	}
	switch {
	case refusal == "":
	case captureRefusalLasting(refusal):
		problems().Fail(slog.LevelWarn, key, refusal, "kubernetes: cluster %q history capture refused before saving %s (capture cannot be saved); restarting does not help, so if it repeats on every capture report it with this line", scope.ClusterID, refusal)
	default:
		logging.Debugf("kubernetes: history capture refused before saving %s", refusal)
	}
}

// captureRefusalLasting reports a refusal that retrying the same capture
// cannot fix. refusal has the form "reason=<reason> class=<class>".
func captureRefusalLasting(refusal string) bool {
	reason, _, _ := strings.Cut(strings.TrimPrefix(refusal, "reason="), " ")
	switch reason {
	case "over_save_limit", "unstorable_text", "invalid_capture", "store_unsupported":
		return true
	}
	return false
}

func (service *Service) historySaveAbandoned(cache *inventoryCache, batchID string) bool {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return batchID != "" && cache.abandonedSave == batchID
}

// historySaveRetryCeiling bounds the wait between saves after the store
// failed one.
const historySaveRetryCeiling = 5 * time.Minute

// pendingHistorySave is the history save state of one inventory scope.
//
// At most one save runs at a time, off the collection path, under the
// worker's context. While it runs, cycles publish live inventory but prepare
// no capture, and after the store failed a save they prepare none until the
// backoff has passed. A capture is a diff from base, the generation whose
// capture was last saved, against the checkpoint it reads when it is
// prepared, so a capture prepared after a pause covers every change since:
// nothing is lost while a save runs, and no gap is recorded for it. Only a
// capture the store failed to save is dropped; the next capture records the
// stretch it covered as a gap. The inventory cache's lock guards every field
// but the wait group.
type pendingHistorySave struct {
	// queued is a capture waiting to start: the generation restored at start,
	// or a capture held while its cycle's authority proof is pending.
	queued   *inventoryGeneration
	inFlight string
	// ended is the last capture whose save ended without saving it, so a
	// generation still carrying it never queues it again.
	ended    string
	base     *inventoryGeneration
	failures int
	next     time.Time
	dropped  int
	// lost is set when a capture was dropped because the store failed it, so
	// the next capture records the stretch as a gap. A capture whose journal
	// the store kept in parts is not lost: the next save adopts the parts.
	lost bool
	// failing is set from a store failure until the next save succeeds.
	failing bool
	ctx     context.Context
	running *sync.WaitGroup
	// clock tells the backoff time; nil is the wall clock.
	clock func() time.Time
}

func (pending *pendingHistorySave) now() time.Time {
	if pending.clock != nil {
		return pending.clock()
	}
	return time.Now()
}

// followOwner forgets this replica's own save history once another replica
// collects the scope: its captures now cover the cluster, so the next capture
// this replica prepares, should it own the scope again, is diffed from that
// owner's published generation, not from this replica's last saved one,
// whose capture the newer checkpoint has moved past. The caller holds the
// inventory cache's lock.
func (pending *pendingHistorySave) followOwner() {
	pending.base, pending.lost = nil, false
}

// captureDue reports whether a cycle publishing now prepares a capture: no
// save runs or waits to start, and no store-failure backoff is pending.
func (pending *pendingHistorySave) captureDue() bool {
	return pending.inFlight == "" && pending.queued == nil && (!pending.failing || !pending.now().Before(pending.next))
}

// known reports whether batch is already saved, being saved or waiting, or
// is the last one whose save ended without saving it.
func (pending *pendingHistorySave) known(batch string) bool {
	for _, generation := range []*inventoryGeneration{pending.queued, pending.base} {
		if generation != nil && generation.EvidenceBatch != nil && generation.EvidenceBatch.ID == batch {
			return true
		}
	}
	return pending.inFlight == batch || pending.ended == batch
}

// historySaveStoreFailure reports a save that failed in the store: slow,
// unavailable or refusing. Only that sets the backoff, is reported as history
// not saving and records a gap; a lost lease, a moved checkpoint or a
// credential answer drops the capture, and the next one, prepared from the
// fresh checkpoint, covers it.
func historySaveStoreFailure(err error) bool {
	return !errors.Is(err, errInventoryLeaseLost) && !errors.Is(err, kubechanges.ErrLeaseLost) && !errors.Is(err, storage.ErrEvidenceConflict) &&
		!countsAgainstCredential(err) && !errors.Is(err, errHistorySaveRefused)
}

// historySaveAuthorityLocked tells whether a capture may be saved now: held
// while the cycle's authority proof is pending, refused once the proof failed
// or the credential epoch ended, and allowed otherwise. The caller holds the
// inventory cache's lock.
func (service *Service) historySaveAuthorityLocked(cache *inventoryCache) (allowed, refused bool) {
	if service.identity != nil && service.identity.ctx.Err() != nil {
		return false, true
	}
	if cache.authorityFailure != nil || cache.failed && (cache.failedClass == "forbidden" || cache.failedClass == "unauthorized") {
		return false, true
	}
	if !cache.authorityQuestioned.empty() {
		return false, false
	}
	return true, false
}

// errHistorySaveRefused stops a save whose cycle's authority proof failed or
// whose credential epoch ended after the capture was published.
var errHistorySaveRefused = errors.New("kubernetes: history save refused after the authority proof failed")

// startHistorySaver binds a scope's history saves to its worker's context.
// The returned stop refuses every later save, then waits until the one
// running, if any, has ended.
func (service *Service) startHistorySaver(ctx context.Context, cache *inventoryCache) func() {
	running := &sync.WaitGroup{}
	cache.mu.Lock()
	cache.historySave.ctx, cache.historySave.running = ctx, running
	cache.mu.Unlock()
	return func() {
		cache.mu.Lock()
		if cache.historySave.running == running {
			cache.historySave.running = nil
		}
		cache.mu.Unlock()
		running.Wait()
	}
}

// historyCaptureDue reports whether a cycle publishing now prepares a capture.
func (service *Service) historyCaptureDue(cache *inventoryCache) bool {
	if cache == nil {
		return true
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return cache.historySave.captureDue()
}

// queueHistorySave starts the save of a published capture. It never waits for
// the store: the capture is already live, and only saved history lags while
// the store is slow.
func (service *Service) queueHistorySave(lease *inventoryLease, cache *inventoryCache, generation inventoryGeneration) {
	if cache == nil || generation.EvidenceBatch == nil {
		return
	}
	cache.mu.Lock()
	if cache.historySave.known(generation.EvidenceBatch.ID) {
		cache.mu.Unlock()
		return
	}
	if cache.historySave.queued != nil {
		cache.historySave.dropped++
	}
	cache.historySave.queued = &generation
	cache.mu.Unlock()
	service.startHistorySave(lease, cache)
}

// startHistorySave starts the waiting capture's save when its cycle's
// authority stands and no other save runs.
func (service *Service) startHistorySave(lease *inventoryLease, cache *inventoryCache) {
	if cache == nil || lease == nil {
		return
	}
	olderOwner := service.changeStore().OlderReplicaHoldsLease(time.Now())
	cache.mu.Lock()
	pending := &cache.historySave
	allowed, refused := service.historySaveAuthorityLocked(cache)
	if refused && pending.queued != nil {
		// A capture is never saved once the proof that fenced it failed.
		pending.queued = nil
		pending.dropped++
	}
	if olderOwner && pending.queued != nil && pending.inFlight == "" {
		// A replica of the previous release owns the cluster's capture and
		// saves its history; two writers would each find the other's
		// capture saved last and record every interval as a gap. The
		// capture is not saved, as one dropped for a lost lease: the first
		// capture saved after that replica lets go covers the stretch.
		logging.Debugf("kubernetes: cluster %q history save skipped while a replica of the previous release owns its capture", service.scope.ClusterID)
		pending.ended, pending.queued = pending.queued.EvidenceBatch.ID, nil
	}
	if !allowed || pending.queued == nil || pending.inFlight != "" || pending.ctx == nil || pending.running == nil || pending.ctx.Err() != nil {
		cache.mu.Unlock()
		return
	}
	generation := *pending.queued
	pending.queued, pending.inFlight = nil, generation.EvidenceBatch.ID
	ctx, running := pending.ctx, pending.running
	running.Add(1)
	cache.mu.Unlock()
	safego.Go("kubernetes history save", func() {
		defer running.Done()
		err := safego.Call("kubernetes history save", func() error { return lease.commitJournal(ctx, service, generation) })
		service.finishHistorySave(cache, generation, err)
	})
}

// finishHistorySave records how a save ended. A saved capture becomes the
// base of the next. A store failure drops the capture and sets the backoff;
// the next capture records the gap unless the store kept the dropped
// capture's journal in parts, which that capture's save adopts. A first
// failed save whose journal the store kept in parts heals with the next
// capture and is debug; any other store failure loses history and is reported
// as not saving.
func (service *Service) finishHistorySave(cache *inventoryCache, generation inventoryGeneration, err error) {
	cache.mu.Lock()
	pending := &cache.historySave
	pending.inFlight = ""
	if err != nil && generation.EvidenceBatch != nil {
		pending.ended = generation.EvidenceBatch.ID
	}
	switch {
	case err == nil:
		pending.base = &generation
		pending.failing, pending.failures, pending.next, pending.lost = false, 0, time.Time{}, false
		cache.mu.Unlock()
		return
	case pending.ctx.Err() != nil:
		// The worker is stopping; its successor saves what it publishes.
		cache.mu.Unlock()
		return
	case !historySaveStoreFailure(err):
		// The next capture, prepared from the fresh checkpoint against the
		// same base, covers this one.
		pending.dropped++
		cache.mu.Unlock()
		return
	}
	pending.dropped++
	keptInParts := errors.Is(err, storage.ErrEvidenceSavedInParts)
	pending.lost = pending.lost || !keptInParts
	pending.failing = true
	pending.failures++
	pending.next = pending.now().Add(min(time.Second<<min(pending.failures-1, 9), historySaveRetryCeiling))
	dropped, failures := pending.dropped, pending.failures
	cache.mu.Unlock()
	if failures == 1 && keptInParts {
		logging.Debugf("kubernetes: cluster %q history save failed (storage unavailable); the next capture is saved after a backoff, %d captures dropped", service.scope.ClusterID, dropped)
		return
	}
	problems().Fail(slog.LevelWarn, problemKey(service.scope.OrgID, service.scope.ClusterID, "history_save"), "storage_unavailable",
		"kubernetes: cluster %q history is not saving (storage unavailable); live views stay current and the next capture is saved after a backoff, %d captures dropped; check the history database is reachable and answering quickly", service.scope.ClusterID, dropped)
}

// minHistorySaveChanges is the fewest issue changes a save is limited to
// after failed saves.
const minHistorySaveChanges = 100

// historySaveChangeLimit is how many issue changes the next save may apply:
// the store's default, halved for each save the store failed in a row, so a
// slow store is offered smaller saves and never a larger one.
func historySaveChangeLimit(cache *inventoryCache) int {
	failures := 0
	if cache != nil {
		cache.mu.RLock()
		failures = cache.historySave.failures
		cache.mu.RUnlock()
	}
	return max(storage.DefaultEvidenceChangeLimit>>min(failures, 10), minHistorySaveChanges)
}

// previousCapture is the generation a new capture is diffed from: the one
// whose capture was last saved, or the published one before any save. A
// capture the store rejected, or dropped because the store failed it, left
// saved history short, so the new capture records that stretch as a gap.
func previousCapture(cache *inventoryCache) inventoryGeneration {
	if cache == nil {
		return inventoryGeneration{}
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	previous := cache.generation
	if cache.historySave.base != nil {
		previous = *cache.historySave.base
	}
	if previous.EvidenceBatch != nil && previous.EvidenceBatch.ID == cache.abandonedSave {
		previous.EvidenceFailure = "storage_rejected"
	}
	if cache.historySave.lost {
		previous.EvidenceFailure = "storage_unavailable"
	}
	return previous
}

// adopt folds a fresh claim of the same lease into the lease already held, so
// a history save running on it and the next cycle share one lease and its
// renewals. The claim's state is taken only when it is the newer write.
func (lease *inventoryLease) adopt(claimed *inventoryLease) *inventoryLease {
	if lease == nil || claimed == nil || lease == claimed {
		return claimed
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.record.Owner != claimed.record.Owner || lease.scope != claimed.scope {
		return claimed
	}
	if claimed.record.Expires.After(lease.record.Expires) {
		lease.record, lease.expected = claimed.record, claimed.expected
	}
	lease.provider, lease.cas, lease.store, lease.ttl = claimed.provider, claimed.cas, claimed.store, claimed.ttl
	lease.clock, lease.skew = claimed.clock, claimed.skew
	return lease
}

// inventoryCache is this scope's inventory cache, or nil before the worker
// starts.
func (service *Service) inventoryCache() *inventoryCache {
	service.changes.mu.Lock()
	defer service.changes.mu.Unlock()
	return service.changes.inventories[service.indexScope()]
}
