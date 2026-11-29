package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
)

// The lease constants keep a takeover after a crash inside the stale limit:
// the newest observation of a kind read every 30 seconds or every minute is
// at most inventoryTakeoverBound old when the next owner publishes, and the
// restart grace outlasts a takeover that starts at the restart.
func TestInventoryTakeoverAfterACrashFinishesInsideTheStaleLimit(t *testing.T) {
	staleLimit := time.Duration(-1)
	for kind := range indexedResourceIDs {
		cadence := inventoryCadence(kind)
		if cadence > time.Minute {
			continue
		}
		limit := max(3*time.Minute, 2*cadence)
		if staleLimit < 0 || limit < staleLimit {
			staleLimit = limit
		}
	}
	if inventoryTakeoverBound >= staleLimit || staleLimit-inventoryTakeoverBound < 20*time.Second {
		t.Fatalf("a crash takeover can take %s, too close to the %s stale limit", inventoryTakeoverBound, staleLimit)
	}
	ttl := inventoryLeaseTTL
	renewAfter, step := inventoryLeaseRenewAfter(ttl), inventoryLeaseRetryStep(ttl)
	if renewAfter <= 0 || step <= 0 || ttl-renewAfter-ttl/2 < 2*step {
		t.Fatalf("lease %s renewed after %s, retried every %s: a renewal held up for half the lease would lose it", ttl, renewAfter, step)
	}
	if takeoverAfterRestart := ttl + time.Second + 30*time.Second; takeoverAfterRestart >= staleLimit {
		t.Fatalf("the restart grace (%s) ends before a takeover that starts at the restart (%s)", staleLimit, takeoverAfterRestart)
	}
}

// leaseFixture runs inventory workers that share one store against one
// cluster, with a short lease.
type leaseFixture struct {
	t        *testing.T
	provider storage.Provider
	endpoint string
	ttl      time.Duration
	scope    Scope
}

func newLeaseFixture(t *testing.T, ttl time.Duration) *leaseFixture {
	return &leaseFixture{t: t, provider: storage.NewMemory(), endpoint: crashLoopClusterServer(t).URL, ttl: ttl}
}

// start runs one replica's inventory worker and returns its service.
func (fixture *leaseFixture) start() *Service {
	fixture.t.Helper()
	return fixture.startWith(fixture.provider)
}

// startWith runs one replica's inventory worker on its own view of the
// shared store.
func (fixture *leaseFixture) startWith(provider storage.Provider) *Service {
	t := fixture.t
	t.Helper()
	service := newTestService(t, fixture.endpoint, Scope{OrgID: "default", ClusterID: "cluster"})
	service.leaseTTL = fixture.ttl
	seedInventoryDiscovery(service)
	service.client.indexLimiter = nil
	service.SetChangeStorage(provider)
	fixture.scope = service.scope
	service.startInventory(t.Context())
	t.Cleanup(service.StopCapture)
	return service
}

// leaseState is the cluster's lease and the revision of its stored
// generation.
type leaseState struct {
	Owner    string
	Expires  time.Time
	Revision string
}

func (fixture *leaseFixture) record() leaseState {
	lease := inventoryLeaseOf(fixture.t, fixture.provider, fixture.scope)
	head, _, err := inventoryStoreOf(fixture.provider).KubernetesInventoryHead(context.Background(), storedInventoryScope(fixture.scope))
	if err != nil {
		fixture.t.Fatal(err)
	}
	return leaseState{Owner: lease.Owner, Expires: lease.Expires, Revision: head.Revision}
}

// crash leaves the lease as a process killed right after renewing it would:
// held by an owner that never releases it, for a whole lease. It returns when
// the crash happened and the lease and stored revision it left. The owner keeps
// running until the test stops it and may renew or publish while crash reads
// the lease, so it retries the swap; once the swap lands the owner can publish
// no more, and callers compare later records with the returned one, not with
// one read earlier.
func (fixture *leaseFixture) crash() (time.Time, leaseState) {
	t := fixture.t
	t.Helper()
	key := inventoryLeaseKey(fixture.scope)
	for wait := polling(t, "the crashed lease written over a live owner"); ; wait.next() {
		raw, err := fixture.provider.ReadBlob(key)
		if err != nil {
			t.Fatal(err)
		}
		var record inventoryLeaseRecord
		if json.Unmarshal(raw, &record) != nil {
			t.Fatal("unreadable lease record")
		}
		crashed := time.Now()
		record.Owner, record.Expires = "crashed-process", crashed.Add(fixture.ttl)
		replacement, _ := json.Marshal(record)
		won, err := fixture.provider.(storage.BlobCAS).CompareAndSwapBlob(key, raw, replacement)
		if err != nil {
			t.Fatalf("could not leave the crashed lease: %v", err)
		}
		if won {
			return crashed, fixture.record()
		}
		// The owner renewed or published between the read and the swap.
	}
}

// published waits for the first publication and reports the worker's state
// if none comes.
func (fixture *leaseFixture) published(service *Service) {
	t := fixture.t
	t.Helper()
	for wait := polling(t, "the first inventory publication"); fixture.record().Revision == ""; wait.next() {
	}
}

func servedRevision(service *Service) string {
	service.changes.mu.Lock()
	cache := service.changes.inventories[service.indexScope()]
	service.changes.mu.Unlock()
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return cache.generation.Revision
}

// A process killed while it holds the lease leaves it unreleased. Another
// replica, and the killed one once restarted, take it over as soon as it
// runs out and publish again; until that publication the restarted replica
// keeps its restart grace, and afterwards both serve the new generation.
func TestCrashedOwnerLeaseIsTakenOverWhenItRunsOut(t *testing.T) {
	for _, replicas := range []string{"restarted and running replica", "single restarted replica"} {
		t.Run(replicas, func(t *testing.T) {
			fixture := newLeaseFixture(t, 2*time.Second)
			crashedOwner := fixture.start()
			fixture.published(crashedOwner)
			var running *Service
			if replicas == "restarted and running replica" {
				running = fixture.start()
			}
			crashed, left := fixture.crash()
			before := left.Revision
			crashedOwner.StopCapture()
			if owner := fixture.record().Owner; owner != "crashed-process" {
				t.Fatalf("stopping the crashed process changed its lease owner to %q", owner)
			}
			restarted := fixture.start()

			// Until the lease runs out nobody else may publish, and the
			// restarted replica keeps its grace.
			for time.Until(crashed.Add(fixture.ttl)) > 200*time.Millisecond {
				if record := fixture.record(); record.Revision != before || record.Owner != "crashed-process" {
					t.Fatalf("the crashed lease was taken while still live: %+v", record)
				}
				if restarted.inventoryFreshFloor().IsZero() {
					t.Fatal("the restarted replica lost its grace before anyone published")
				}
				time.Sleep(20 * time.Millisecond) // testlint:allow sampling interval for a "never" check across the lease window
			}
			eventually(t, "takeover publication", func() bool {
				record := fixture.record()
				return record.Revision != before && record.Owner != "crashed-process" && record.Owner != ""
			})
			took := time.Since(crashed)
			if limit := scaledTimeout(fixture.ttl + 5*time.Second); took > limit {
				t.Fatalf("takeover took %s after the crash, want within %s", took, limit)
			}
			published := fixture.record().Revision
			for _, service := range []*Service{running, restarted} {
				if service == nil {
					continue
				}
				eventually(t, "replica serving the new generation", func() bool {
					return servedRevision(service) != before && servedRevision(service) != ""
				})
				if service == restarted {
					// The worker ends the grace when its pass that served
					// the publication finishes.
					eventually(t, "restart grace to end after the publication", func() bool {
						return service.inventoryFreshFloor().IsZero()
					})
				}
			}
			if published == before {
				t.Fatal("no new generation was published")
			}
		})
	}
}

// A clean stop releases the lease, and the running replica takes over at
// once, whatever the lease length.
func TestReleasedLeaseIsTakenOverWithinSeconds(t *testing.T) {
	fixture := newLeaseFixture(t, 0)
	owner := fixture.start()
	fixture.published(owner)
	running := fixture.start()
	before := fixture.record()
	stopped := time.Now()
	owner.StopCapture()
	eventually(t, "takeover after a clean stop", func() bool {
		record := fixture.record()
		return record.Owner != "" && record.Owner != before.Owner && record.Revision != before.Revision
	})
	if took := time.Since(stopped); took > scaledTimeout(3*time.Second) {
		t.Fatalf("takeover after a clean stop took %s", took)
	}
	eventually(t, "running replica serving the new generation", func() bool {
		return servedRevision(running) != before.Revision
	})
}

// slowCAS holds up or fails lease writes until a set time, as a database
// hiccup does.
type slowCAS struct {
	storage.BlobCAS
	until atomic.Int64
	fail  bool
}

func (cas *slowCAS) CompareAndSwapBlob(name string, expected, replacement []byte) (bool, error) {
	until := time.Unix(0, cas.until.Load())
	if wait := time.Until(until); wait > 0 {
		if cas.fail {
			return false, errors.New("database unavailable")
		}
		time.Sleep(wait) // testlint:allow simulates a slow lease write
	}
	return cas.BlobCAS.CompareAndSwapBlob(name, expected, replacement)
}

// A renewal held up for half the lease, by a write that fails or one that
// is slow, still lands before the lease runs out: the owner keeps it and
// nobody else may claim it meanwhile.
func TestDelayedLeaseRenewalKeepsOwnership(t *testing.T) {
	for _, fail := range []bool{true, false} {
		name := "slow write"
		if fail {
			name = "failing write"
		}
		t.Run(name, func(t *testing.T) {
			ttl := 2400 * time.Millisecond
			provider := storage.NewMemory()
			service := newTestService(t, "http://127.0.0.1:1", Scope{OrgID: "default", ClusterID: "cluster"})
			service.leaseTTL = ttl
			lease, owned, err := service.claimInventory(t.Context(), provider, "owner")
			if err != nil || !owned {
				t.Fatalf("claim: owned=%t %v", owned, err)
			}
			cas := &slowCAS{BlobCAS: lease.cas, fail: fail}
			claimed := time.Now()
			cas.until.Store(claimed.Add(inventoryLeaseRenewAfter(ttl) + ttl/2).UnixNano())
			lease.cas = cas
			ctx, cancel := context.WithCancel(t.Context())
			result := make(chan error, 1)
			go func() { result <- service.keepInventoryLease(ctx, lease) }()

			other := newTestService(t, "http://127.0.0.1:1", Scope{OrgID: "default", ClusterID: "cluster"})
			other.leaseTTL = ttl
			for time.Since(claimed) < ttl+ttl/4 {
				select {
				case err := <-result:
					t.Fatalf("the owner gave up its lease after %s: %v", time.Since(claimed), err)
				default:
				}
				if _, stolen, err := other.claimInventory(t.Context(), provider, "other"); err == nil && stolen {
					t.Fatalf("another replica claimed the lease %s after a delayed renewal began", time.Since(claimed))
				}
				time.Sleep(50 * time.Millisecond) // testlint:allow sampling interval for a "never" check during the delayed renewal
			}
			cancel()
			if err := <-result; err != nil {
				t.Fatalf("lease keeper ended with %v", err)
			}
			if !lease.expiresAt().After(time.Now()) {
				t.Fatal("the delayed renewal did not extend the lease")
			}
		})
	}
}

// Replicas racing to claim an expired lease never both win, and none takes
// a live lease from its owner.
func TestOnlyOneReplicaClaimsTheInventoryLease(t *testing.T) {
	provider := storage.NewMemory()
	services := make([]*Service, 4)
	for i := range services {
		services[i] = newTestService(t, "http://127.0.0.1:1", Scope{OrgID: "default", ClusterID: "cluster"})
		services[i].leaseTTL = 500 * time.Millisecond
	}
	for round := range 12 {
		// Let the previous round's lease run out.
		time.Sleep(520 * time.Millisecond) // testlint:allow lets the shortened test lease expire between rounds
		var winners atomic.Int32
		var group sync.WaitGroup
		for i, service := range services {
			group.Add(1)
			go func() {
				defer group.Done()
				if _, owned, err := service.claimInventory(context.Background(), provider, "replica-"+string(rune('a'+i))); err == nil && owned {
					winners.Add(1)
				}
			}()
		}
		group.Wait()
		if got := winners.Load(); got != 1 {
			t.Fatalf("round %d: %d replicas own the lease", round, got)
		}
		for i, service := range services {
			owner := "late-" + string(rune('a'+i))
			if _, owned, err := service.claimInventory(context.Background(), provider, owner); err == nil && owned {
				t.Fatalf("round %d: %s took a live lease", round, owner)
			}
		}
	}
}

// failingFirstReads is a view of the shared store whose first reads of the
// stored inventory's head fail, as a database that is not reachable yet at
// start.
type failingFirstReads struct {
	storage.Provider
	storage.KubernetesInventoryStore
	fails atomic.Int32
	reads atomic.Int32
}

func (provider *failingFirstReads) KubernetesInventoryHead(ctx context.Context, scope storage.KubernetesInventoryScope) (storage.KubernetesInventoryHead, bool, error) {
	provider.reads.Add(1)
	if provider.fails.Add(-1) >= 0 {
		return storage.KubernetesInventoryHead{}, false, errors.New("database unavailable")
	}
	return provider.KubernetesInventoryStore.KubernetesInventoryHead(ctx, scope)
}

func (provider *failingFirstReads) CompareAndSwapBlob(name string, expected, replacement []byte) (bool, error) {
	return provider.Provider.(storage.BlobCAS).CompareAndSwapBlob(name, expected, replacement)
}

// A restarted replica whose first restore fails still keeps its grace when a
// later pass reads the generation saved before the restart: that generation
// is the one it started with, not a new publication.
func TestRestartGraceSurvivesAFailedFirstRestore(t *testing.T) {
	fixture := newLeaseFixture(t, time.Minute)
	crashedOwner := fixture.start()
	fixture.published(crashedOwner)
	_, left := fixture.crash()
	saved := left.Revision
	crashedOwner.StopCapture()
	view := &failingFirstReads{Provider: fixture.provider, KubernetesInventoryStore: fixture.provider.(storage.KubernetesInventoryStore)}
	view.fails.Store(2)
	restarted := fixture.startWith(view)
	eventually(t, "the saved generation to be served after the failed restore", func() bool {
		// Several passes after the failed ones, each reading the head.
		return servedRevision(restarted) == saved && view.reads.Load() >= 10
	})
	if view.fails.Load() >= 0 {
		t.Fatal("the first restore did not fail")
	}
	if restarted.inventoryFreshFloor().IsZero() {
		t.Fatal("a failed first restore ended the restart grace when the saved generation was read")
	}
	if record := fixture.record(); record.Owner != "crashed-process" || record.Revision != saved {
		t.Fatalf("the crashed lease changed hands during the test: %+v", record)
	}
}

// heldSaveStore lets the first history save land and holds the next one in
// the store, as a commit already sent to the database is, until the test
// lets it go.
type heldSaveStore struct {
	storage.Provider
	storage.BlobCAS
	storage.EvidenceStore
	storage.KubernetesInventoryStore
	mu      sync.Mutex
	saved   bool
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (store *heldSaveStore) CommitEvidence(ctx context.Context, scope storage.EvidenceScope, batch storage.EvidenceBatch) error {
	store.mu.Lock()
	first := !store.saved
	store.mu.Unlock()
	if first {
		err := store.EvidenceStore.CommitEvidence(ctx, scope, batch)
		store.mu.Lock()
		store.saved = store.saved || err == nil
		store.mu.Unlock()
		return err
	}
	held := false
	store.once.Do(func() { held = true; close(store.entered) })
	if !held {
		<-ctx.Done()
		return ctx.Err()
	}
	<-store.release
	return store.EvidenceStore.CommitEvidence(context.WithoutCancel(ctx), scope, batch)
}

// A stopping worker refuses new history saves, waits for the one in flight
// and gives up its lease only after that: a save never lands after another
// replica could have claimed the lease that fenced it.
func TestStoppingWorkerKeepsItsLeaseUntilItsSaveEnds(t *testing.T) {
	endpoint := saveDelayCluster(t)
	base := storage.NewMemory()
	t.Cleanup(func() { _ = base.Close() })
	store := &heldSaveStore{Provider: base, BlobCAS: base.(storage.BlobCAS), EvidenceStore: base.(storage.EvidenceStore), KubernetesInventoryStore: base.(storage.KubernetesInventoryStore),
		entered: make(chan struct{}), release: make(chan struct{})}
	var letGo sync.Once
	free := func() { letGo.Do(func() { close(store.release) }) }
	service := saveDelayReplica(t, endpoint, store, "release-order", fixturePace)
	// Registered after the replica, so it runs first and a failed check never
	// leaves the worker stop waiting on the held save.
	t.Cleanup(free)
	eventually(t, "a history save held in flight", func() bool {
		select {
		case <-store.entered:
			return true
		default:
			return false
		}
	})
	owner := func() string {
		raw, err := base.ReadBlob(inventoryLeaseKey(service.scope))
		var record inventoryLeaseRecord
		if err != nil || json.Unmarshal(raw, &record) != nil {
			t.Fatalf("lease record unreadable: %v", err)
		}
		return record.Owner
	}
	if owner() == "" {
		t.Fatal("no lease holder while a save is in flight")
	}
	cache := service.inventoryCache()
	savesClosed := func() bool {
		cache.mu.RLock()
		defer cache.mu.RUnlock()
		return cache.historySave.running == nil
	}
	stopped := make(chan struct{})
	go func() { defer close(stopped); service.StopCapture() }()
	// The held save ends only when the test lets it go, so the worker is
	// now either waiting for it or has already given the lease up.
	eventually(t, "the worker closed its saves or released its lease", func() bool { return savesClosed() || owner() == "" })
	if owner() == "" {
		t.Fatal("the lease was released while the save started under it was still in flight")
	}
	free()
	<-stopped
	if owner() != "" {
		t.Fatal("the lease was not released once the worker stopped")
	}
}

// An inventory lease record expiring further ahead than an inventory lease
// can run is held by no one: another replica's claim takes it over, and its
// own owner's claim rewrites it to a lease the publish fence honors, so the
// record cannot keep the cluster from being published until someone edits it.
func TestInventoryClaimTakesOverALeaseExpiringTooFarAhead(t *testing.T) {
	if inventoryLeaseTTL > storage.MaxKubernetesInventoryLeaseTerm {
		t.Fatalf("inventory lease %s is longer than the store honors (%s)", inventoryLeaseTTL, storage.MaxKubernetesInventoryLeaseTerm)
	}
	for _, holder := range []string{"stuck", "owner"} {
		t.Run(holder, func(t *testing.T) {
			provider := storage.NewMemory()
			t.Cleanup(func() { _ = provider.Close() })
			service := newTestService(t, "http://127.0.0.1:1", Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
			raw, err := json.Marshal(inventoryLeaseRecord{Owner: holder, Expires: time.Now().Add(24 * time.Hour)})
			if err != nil {
				t.Fatal(err)
			}
			if err := provider.WriteBlob(inventoryLeaseKey(service.scope), raw); err != nil {
				t.Fatal(err)
			}
			lease, owned, err := service.claimInventory(t.Context(), provider, "owner")
			if err != nil || !owned {
				t.Fatalf("claim over a lease expiring a day ahead: owned %t, %v", owned, err)
			}
			if limit := time.Now().Add(storage.MaxKubernetesInventoryLeaseTerm + storage.KubernetesLeaseSkewLeeway); lease.record.Owner != "owner" || lease.record.Expires.After(limit) {
				t.Fatalf("claimed record %+v, want owner expiring by %s", lease.record, limit)
			}
		})
	}
}
