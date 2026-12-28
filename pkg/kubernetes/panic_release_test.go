package kubernetes

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// A panic in background work is caught, so whatever that work holds must be
// free for the next one. Each test makes one section panic, then runs it again.

// brokenStore panics in every store call while broken is set.
type brokenStore struct {
	storage.Provider
	broken atomic.Bool
	calls  atomic.Int32
}

func newBrokenStore() *brokenStore { return &brokenStore{Provider: storage.NewMemory()} }

func (store *brokenStore) check() {
	if store.broken.Load() {
		store.calls.Add(1)
		panic("broken store")
	}
}

func (store *brokenStore) ReadBlob(name string) ([]byte, error) {
	store.check()
	return store.Provider.ReadBlob(name)
}

func (store *brokenStore) CompareAndSwapBlob(name string, expected, replacement []byte) (bool, error) {
	store.check()
	return store.Provider.(storage.BlobCAS).CompareAndSwapBlob(name, expected, replacement)
}

// brokenCredentials panics when asked for a token while broken is set.
type brokenCredentials struct{ broken atomic.Bool }

func (source *brokenCredentials) Authorization(context.Context) (string, error) {
	if source.broken.Load() {
		panic("broken credentials")
	}
	return "Bearer token", nil
}

func (*brokenCredentials) ClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	return nil, nil
}

// brokenTransport panics in every request while broken is set.
type brokenTransport struct {
	http.RoundTripper
	broken atomic.Bool
}

func (transport *brokenTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if transport.broken.Load() {
		panic("broken transport")
	}
	return transport.RoundTripper.RoundTrip(request)
}

func emptyCluster(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api":
			writeJSON(writer, map[string]any{"versions": []string{"v1"}})
		case "/apis":
			writeJSON(writer, map[string]any{"groups": []any{}})
		case "/api/v1":
			writeJSON(writer, map[string]any{"resources": []any{map[string]any{"name": "pods", "kind": "Pod", "namespaced": true, "verbs": []string{"get", "list"}}}})
		default:
			writeJSON(writer, map[string]any{"items": []any{}})
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func requirePanic(t *testing.T, what string, work func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s did not panic", what)
		}
	}()
	work()
}

func requireUnlocked(t *testing.T, what string, mu *sync.Mutex) {
	t.Helper()
	if !mu.TryLock() {
		t.Fatalf("%s stays locked", what)
	}
	mu.Unlock()
}

func TestHistoryCaptureRunsAgainAfterAPanic(t *testing.T) {
	store := newBrokenStore()
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(store)
	failed := func() bool {
		service.changes.mu.Lock()
		defer service.changes.mu.Unlock()
		return service.changes.journalFailed[service.indexScope()]
	}
	store.broken.Store(true)
	if _, _, err := service.IndexSnapshot(t.Context(), "Pod"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the capture that panicked to be recorded as failed", failed)
	store.broken.Store(false)
	if _, _, err := service.IndexSnapshot(t.Context(), "Service"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the next capture", func() bool { return !failed() })
}

// lockWatchingCredentials calls held when it is asked for a token while mu is
// taken.
type lockWatchingCredentials struct {
	brokenCredentials
	mu   *sync.Mutex
	held func()
}

func (source *lockWatchingCredentials) Authorization(ctx context.Context) (string, error) {
	if !source.mu.TryLock() {
		source.held()
	} else {
		source.mu.Unlock()
	}
	return source.brokenCredentials.Authorization(ctx)
}

func TestCaptureLockIsFreeAfterAPanic(t *testing.T) {
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(storage.NewMemory())
	checks := make(chan struct{}, 64)
	var asked atomic.Int32
	service.client.credentials = &lockWatchingCredentials{mu: service.changes.captureLock(service.indexScope()), held: func() {
		checks <- struct{}{}
		if asked.Add(1) == 1 {
			panic("broken credentials")
		}
	}}
	for _, kind := range []string{"Pod", "Service"} {
		if _, _, err := service.IndexSnapshot(t.Context(), kind); err != nil {
			t.Fatal(err)
		}
		waitFor(t, checks, "the capture after listing "+kind)
	}
}

func TestAuthorityProbeRunsAgainAfterAPanic(t *testing.T) {
	verify := map[string]func(*inventoryAuthorityProofState, func() error) error{
		"collection": func(state *inventoryAuthorityProofState, probe func() error) error {
			return state.verify(t.Context(), "scope", "episode", probe)
		},
		"read": func(state *inventoryAuthorityProofState, probe func() error) error {
			return state.verifyCurrentRead(t.Context(), "scope", probe)
		},
	}
	for name, verify := range verify {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			state := &inventoryAuthorityProofState{clock: func() time.Time { return now }}
			var call *inventoryAuthorityCall
			requirePanic(t, "the probe", func() {
				_ = verify(state, func() error { call = state.running; panic("broken probe") })
			})
			waitFor(t, call.done, "the callers sharing the probe to be freed")
			if call.err == nil {
				t.Fatal("a probe that panicked proved the authority")
			}
			now = now.Add(2 * inventoryAuthorityProbeInterval)
			asked := false
			if err := verify(state, func() error { asked = true; return nil }); err != nil || !asked {
				t.Fatalf("the next probe: asked = %v, err = %v", asked, err)
			}
		})
	}
}

func TestBreakSettleSlotIsFreeAfterAPanic(t *testing.T) {
	store := newBrokenStore()
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(store)
	store.broken.Store(true)
	var running sync.WaitGroup
	for range cap(breakSettleSlots) + 1 {
		requirePanic(t, "taking a slot", func() {
			service.startBreakSettle(t.Context(), service.changeStore(), breaklogs.Manifest{ID: "id"}, "owner", time.Now(), &running)
		})
	}
	if held := len(breakSettleSlots); held != 0 {
		t.Fatalf("%d slots held, want 0", held)
	}
}

func TestDemandBreakSettlesGoOnAfterAPanic(t *testing.T) {
	store := newBrokenStore()
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetScrubber(canaryScrubber{})
	service.SetChangeStorage(store)
	store.broken.Store(true)
	ctx, cancel := context.WithCancel(t.Context())
	loop := &captureLoop{ctx: ctx, cancel: cancel, owner: "owner", done: make(chan struct{})}
	safego.Go("test of demand settles", func() { service.runDemandBreakSettles(loop) })
	eventually(t, "a second pass", func() bool { return store.calls.Load() > 1 })
	cancel()
	waitFor(t, loop.done, "the loop to end")
}

func TestCaptureGivesUpOwnershipAfterAPanic(t *testing.T) {
	store := newBrokenStore()
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(store)
	changes := service.changeStore()
	loop := &captureLoop{ctx: t.Context(), owner: "owner", gapFrom: map[string]time.Time{}}
	store.broken.Store(true)
	requirePanic(t, "the read before the capture", func() {
		service.captureOwned(loop, changes, time.Minute, time.Minute, time.Now().Add(time.Minute), nil)
	})
	requireUnlocked(t, "the capture", &loop.mu)
	if loop.owned || loop.ownedContext != nil {
		t.Fatal("the capture still counts as the owner")
	}
}

func TestDiscoveryRunsAgainAfterAPanic(t *testing.T) {
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
	transport := &brokenTransport{RoundTripper: service.client.http.Transport}
	service.client.http.Transport = transport
	key := service.cacheKey()
	call := &discoveryCall{}
	transport.broken.Store(true)
	requirePanic(t, "the discovery", func() {
		service.client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
			service.mu.Lock()
			call = service.discoveryCalls[key]
			service.mu.Unlock()
			return transport.RoundTrip(request)
		})
		_, _ = service.Discover(t.Context())
	})
	waitFor(t, call.done, "the requests sharing the discovery to be freed")
	if call.err == nil {
		t.Fatal("a discovery that panicked was shared as an empty cluster")
	}
	transport.broken.Store(false)
	if found, err := service.Discover(t.Context()); err != nil || len(found.Resources) == 0 {
		t.Fatalf("the next discovery: %+v, %v", found, err)
	}
}

func TestLogFollowSlotIsFreeAfterAPanic(t *testing.T) {
	fixture, _ := newSystemLogFixture(t, logsOn(nil, nil), nil)
	transport := &brokenTransport{RoundTripper: fixture.service.client.streamHTTP.Transport}
	fixture.service.client.streamHTTP.Transport = transport
	transport.broken.Store(true)
	requirePanic(t, "opening the log", func() {
		_, _ = fixture.reads.FollowPodLog(t.Context(), "prod", "shop", "api-1", "app", time.Time{})
	})
	fixture.reads.mu.Lock()
	held := fixture.reads.logStreams.total
	fixture.reads.mu.Unlock()
	if held != 0 {
		t.Fatalf("%d log streams held, want 0", held)
	}
	transport.broken.Store(false)
	fixture.follow(t)
}

func TestLearningSettingsLoadAfterAPanic(t *testing.T) {
	fixture, _ := newSystemLogFixture(t, logsOn(nil, nil), nil)
	fixture.reads.mu.Lock()
	clear(fixture.reads.settings)
	fixture.reads.mu.Unlock()
	requirePanic(t, "starting the load", func() { fixture.reads.startSettingsLoad(&Service{}, "prod", time.Now()) })
	if _, err := fixture.reads.learningWithin(fixture.service, "prod", time.Minute); err != nil {
		t.Fatalf("the next load: %v", err)
	}
}

func TestNamespaceIssueReadEndsAfterAPanic(t *testing.T) {
	credentials := &brokenCredentials{}
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
	service.client.credentials = credentials
	credentials.broken.Store(true)
	requirePanic(t, "the closing credential check", func() { service.namespaceIssueSnapshot(t.Context(), "shop", []string{"Pod"}) })
	service.changes.mu.Lock()
	held := len(service.changes.fallbacks)
	service.changes.mu.Unlock()
	if held != 0 {
		t.Fatalf("%d reads in flight, want 0", held)
	}
}

func TestIndexStreamSlotIsFreeAfterAPanic(t *testing.T) {
	credentials := &brokenCredentials{}
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "panicking-stream", ClusterID: "cluster"})
	service.client.credentials = credentials
	credentials.broken.Store(true)
	requirePanic(t, "the first snapshot", func() { _, _, _, _ = service.SubscribeIndex(t.Context(), 1, "Pod") })
	indexStreamAdmissions.Lock()
	held := indexStreamAdmissions.orgs["panicking-stream"]
	indexStreamAdmissions.Unlock()
	if held != 0 {
		t.Fatalf("%d streams held, want 0", held)
	}
}

func TestHistorySaveLeavesTheLeaseUsableAfterAPanic(t *testing.T) {
	store := newBrokenStore()
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
	lease := &inventoryLease{provider: store, cas: store, scope: service.scope, ttl: time.Hour, record: inventoryLeaseRecord{Owner: "owner", Expires: time.Now().Add(time.Minute)}}
	store.broken.Store(true)
	requirePanic(t, "the renewal", func() {
		_ = lease.commitJournal(t.Context(), service, inventoryGeneration{EvidenceBatch: &storage.EvidenceBatch{}})
	})
	requireUnlocked(t, "the lease", &lease.mu)
}

// panickingProof is a renewing credential source whose certificate read, made
// under the epoch lock, panics.
type panickingProof struct{ provenCredentialSource }

func (panickingProof) ClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	panic("broken certificate")
}

func TestCredentialEpochIsFreeAfterAPanic(t *testing.T) {
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
	requirePanic(t, "the admission", func() { _, _ = service.admitProven(t.Context(), panickingProof{}, "Bearer token") })
	requireUnlocked(t, "the credential epoch", &service.identity.mu)
}

type closingCredentials struct {
	brokenCredentials
	closes int
}

func (source *closingCredentials) closeSource() {
	if source.closes++; source.closes == 1 {
		panic("broken close")
	}
}

func TestRegistryClosesAfterAPanic(t *testing.T) {
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
	service.client.credentials = &closingCredentials{}
	registry := NewClusterRegistry(false, []ClusterEntry{{Info: ClusterInfo{ID: "cluster"}, Service: service}})
	requirePanic(t, "the first close", registry.Close)
	requireUnlocked(t, "the registry", &registry.mu)
	closed := make(chan error, 1)
	safego.Go("test of the second close", func() { closed <- registry.CloseContext(t.Context()) })
	if err := waitFor(t, closed, "the second close"); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryIsFreeWhenInstallingAServicePanics(t *testing.T) {
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
	registry := NewClusterRegistry(false, []ClusterEntry{{Info: ClusterInfo{ID: "cluster"}, Service: service}})
	requirePanic(t, "the install", func() { registry.install(t.Context(), "org", "cluster", service, nil) })
	requireUnlocked(t, "the registry", &registry.mu)
}

// uncomparableStore panics when it is compared, as SetChangeStorage does.
type uncomparableStore struct {
	storage.Provider
	_ []int
}

func TestStorageCanBeSetAfterAPanic(t *testing.T) {
	service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(uncomparableStore{Provider: storage.NewMemory()})
	requirePanic(t, "the comparison", func() { service.SetChangeStorage(uncomparableStore{Provider: storage.NewMemory()}) })
	service.SetChangeStorage(storage.NewMemory())
}

type inventoryBlobs interface {
	storage.Provider
	storage.BlobCAS
	storage.KubernetesInventoryStore
}

// brokenInventoryStore panics when a cycle asks for its lease while broken is
// set.
type brokenInventoryStore struct {
	inventoryBlobs
	lease  string
	broken atomic.Bool
}

func (store *brokenInventoryStore) ReadBlob(name string) ([]byte, error) {
	if store.broken.Load() && name == store.lease {
		panic("broken store")
	}
	return store.inventoryBlobs.ReadBlob(name)
}

// A cycle that panics is reported to readers as a failure of Versus, and the
// same worker collects again once it can.
func TestCollectionReportsAPanicAndGoesOn(t *testing.T) {
	for _, warm := range []bool{false, true} {
		name := "before the first sync"
		if warm {
			name = "after a sync"
		}
		t.Run(name, func(t *testing.T) {
			store := &brokenInventoryStore{inventoryBlobs: storage.NewMemory().(inventoryBlobs)}
			service := newTestService(t, emptyCluster(t), Scope{OrgID: "org", ClusterID: "cluster"})
			seedInventoryDiscovery(service)
			store.lease = inventoryLeaseKey(service.scope)
			service.SetChangeStorage(store)
			podState := func() (state, class string) {
				_, status, err := service.CachedIndexSnapshot(t.Context(), "Pod")
				if err != nil {
					return "", ""
				}
				return status.Kinds["Pod"].State, status.Kinds["Pod"].Error
			}
			ready := func() bool { state, _ := podState(); return state == "ready" }

			store.broken.Store(!warm)
			service.startInventory(t.Context())
			t.Cleanup(service.StopCapture)
			service.changes.mu.Lock()
			cache := service.changes.inventories[service.indexScope()]
			done := cache.done
			service.changes.mu.Unlock()
			if warm {
				eventually(t, "the first sync", ready)
				store.broken.Store(true)
			}
			eventually(t, "readers to be told", func() bool {
				state, class := podState()
				return state == "error" && class == classInternalError
			})
			store.broken.Store(false)
			eventually(t, "the next sync", ready)
			select {
			case <-done:
				t.Fatal("the panic ended the worker")
			default:
			}
		})
	}
}

func TestPanicHasItsOwnClassAndText(t *testing.T) {
	err := fmt.Errorf("cycle: %w", safego.ErrPanic)
	if class := errorClass(err); class != classInternalError {
		t.Errorf("cycle class %q", class)
	}
	if class := syncFailureClass(err); class != classInternalError {
		t.Errorf("sync class %q", class)
	}
	text := partialFailureSentence("Pods", classInternalError)
	if !strings.Contains(text, "internal error") || !strings.Contains(text, "server log") || strings.Contains(text, "_") {
		t.Errorf("text %q", text)
	}
	if _, check, ok := problemCause(classInternalError, false); !ok || strings.Contains(check, "endpoint") {
		t.Errorf("the log says to check %q", check)
	}
	// The cluster did not deny anything, so the stored inventory is kept.
	var unanswered restoreProofUnanswered
	if !errors.As(identityProofFailure(err), &unanswered) {
		t.Error("a proof that panicked discards the stored inventory")
	}
}
