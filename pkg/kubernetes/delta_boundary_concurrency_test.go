package kubernetes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

func TestTimelineReservationRealCursorExpiresAndCanRestart(t *testing.T) {
	service, provider, query := timelineReservationFixture(t)
	first, err := service.reservationFixturePage(t.Context(), query)
	if err != nil || first.Next == "" {
		t.Fatalf("first=%+v %v", first, err)
	}
	var cursor timelineCursor
	raw, _ := base64.RawURLEncoding.DecodeString(first.Next)
	if err := json.Unmarshal(raw, &cursor); err != nil {
		t.Fatal(err)
	}
	service.changes.mu.Lock()
	snapshot := service.changes.timelines[cursor.ID]
	snapshot.Expires = time.Now().Add(-time.Second)
	service.changes.mu.Unlock()
	raw, _ = json.Marshal(snapshot)
	if err := provider.WriteBlob(service.timelineKey(cursor.Slot)+"/"+cursor.ID, raw); err != nil {
		t.Fatal(err)
	}
	raw, _ = provider.ReadBlob(service.timelineKey(0) + "/index")
	var manifest timelineManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Slots[cursor.Slot].Expires = snapshot.Expires
	raw, _ = json.Marshal(manifest)
	if err := provider.WriteBlob(service.timelineKey(0)+"/index", raw); err != nil {
		t.Fatal(err)
	}
	query.Cursor = first.Next
	if _, err := service.reservationFixturePage(t.Context(), query); !errors.Is(err, ErrInvalidArguments) {
		t.Fatalf("expired cursor accepted: %v", err)
	}
	query.Cursor = ""
	restarted, err := service.reservationFixturePage(t.Context(), query)
	if err != nil || restarted.Next == "" || restarted.Next == first.Next {
		t.Fatalf("restart=%+v %v", restarted, err)
	}
}

// inventoryPublishBarrier holds the first inventory publish (write) or read
// that reaches it until released.
type inventoryPublishBarrier struct {
	storage.Provider
	storage.BlobCAS
	store            storage.KubernetesInventoryStore
	write            bool
	armed            atomic.Bool
	started, release chan struct{}
}

func (barrier *inventoryPublishBarrier) wait(write bool) {
	if write == barrier.write && barrier.armed.CompareAndSwap(true, false) {
		close(barrier.started)
		<-barrier.release
	}
}
func (barrier *inventoryPublishBarrier) KubernetesInventoryHead(ctx context.Context, scope storage.KubernetesInventoryScope) (storage.KubernetesInventoryHead, bool, error) {
	return barrier.store.KubernetesInventoryHead(ctx, scope)
}
func (barrier *inventoryPublishBarrier) ReadKubernetesInventory(ctx context.Context, scope storage.KubernetesInventoryScope, since int64) (storage.KubernetesInventoryRead, bool, error) {
	barrier.wait(false)
	return barrier.store.ReadKubernetesInventory(ctx, scope, since)
}
func (barrier *inventoryPublishBarrier) PublishKubernetesInventory(ctx context.Context, publish storage.KubernetesInventoryPublish) (int64, error) {
	barrier.wait(true)
	return barrier.store.PublishKubernetesInventory(ctx, publish)
}

func boundaryGeneration(name string) inventoryGeneration {
	return inventoryGeneration{View: kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{"Pod": {State: "ready", ObservedAt: time.Now(), Records: 1}}, Records: []kubeindex.Record{{Kind: "Pod", Name: name, UID: name, Namespace: "shop"}}}}
}

// A takeover while the old owner's publish or a reader's read is in flight:
// the late publish is refused by the lease, and the reader sees one whole
// generation.
func TestInventoryTakeoverRefusesLateWriterAndKeepsReadersWhole(t *testing.T) {
	for _, lateWrite := range []bool{false, true} {
		t.Run(strconv.FormatBool(lateWrite), func(t *testing.T) {
			base := storage.NewMemory()
			barrier := &inventoryPublishBarrier{Provider: base, BlobCAS: base.(storage.BlobCAS), store: base.(storage.KubernetesInventoryStore), write: lateWrite, started: make(chan struct{}), release: make(chan struct{})}
			service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
			first, _, err := service.claimInventory(t.Context(), barrier, "first")
			if err != nil {
				t.Fatal(err)
			}
			old := boundaryGeneration("old")
			if err := first.publish(t.Context(), service, &old); err != nil {
				t.Fatal(err)
			}
			barrier.armed.Store(true)
			result := make(chan error, 1)
			var read inventoryGeneration
			go func() {
				if lateWrite {
					stale := boundaryGeneration("stale")
					result <- first.publish(t.Context(), service, &stale)
				} else {
					var err error
					read, _, err = readInventoryGeneration(barrier, service.ActiveScope(), "")
					result <- err
				}
			}()
			waitFor(t, barrier.started, "barrier not reached")
			expireInventoryLease(t, base, service.ActiveScope())
			replica := NewService(nil, service.ActiveScope(), 0)
			second, owned, err := replica.claimInventory(t.Context(), base, "second")
			if err != nil || !owned {
				t.Fatalf("claim=%v %v", owned, err)
			}
			fresh := boundaryGeneration("fresh")
			if err := second.publish(t.Context(), replica, &fresh); err != nil {
				t.Fatal(err)
			}
			close(barrier.release)
			err2 := waitFor(t, result, "the concurrent operation to finish")
			if lateWrite && !errors.Is(err2, errInventoryLeaseLost) {
				t.Fatalf("late stale owner published: %v", err2)
			}
			if !lateWrite && (err2 != nil || len(read.View.Records) != 1 || read.View.Records[0].UID != "fresh") {
				t.Fatalf("reader saw a partial generation: %+v %v", read, err2)
			}
			got, _, err := readInventoryGeneration(base, service.ActiveScope(), "")
			if err != nil || len(got.View.Records) != 1 || got.View.Records[0].UID != "fresh" {
				t.Fatalf("stored generation after the takeover: %+v %v", got.View.Records, err)
			}
		})
	}
}

func TestInventoryFailedSuccessorPublishRetainsLastGood(t *testing.T) {
	provider := storage.NewMemory()
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	first, _, _ := service.claimInventory(t.Context(), provider, "first")
	generation := boundaryGeneration("last-good")
	if err := first.publish(t.Context(), service, &generation); err != nil {
		t.Fatal(err)
	}
	expireInventoryLease(t, provider, service.ActiveScope())
	second, _, _ := service.claimInventory(t.Context(), provider, "second")
	// A claim that is not the lease's holder cannot publish.
	second.record.Owner = "not-the-holder"
	replacement := boundaryGeneration("replacement")
	if err := second.publish(t.Context(), service, &replacement); err == nil {
		t.Fatal("invalid fence published")
	}
	got, _, err := readInventoryGeneration(provider, service.ActiveScope(), "")
	if err != nil || len(got.View.Records) != 1 || got.View.Records[0].UID != "last-good" {
		t.Fatalf("failed publication GC discarded last-good: %+v %v", got, err)
	}
}

func TestNamespaceCandidateProofMergePreservesSemantics(t *testing.T) {
	now := time.Now().UTC()
	for _, test := range []struct {
		name, verified string
		changed        bool
	}{
		{name: "prune only"},
		{name: "overwrite", verified: "shop"},
		{name: "new proof", verified: "new", changed: true},
		{name: "expired proof reverified", verified: "expired", changed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := NewService(nil, Scope{OrgID: "default", ClusterID: "cluster"}, 0)
			service.SetChangeStorage(storage.NewMemory())
			cache := service.namespaceCache()
			verifiedAt := now.Add(-time.Minute)
			if test.verified != "" {
				if _, err := service.editNamespaceCandidates(t.Context(), cache, func(manifest *namespaceCandidateManifest) string {
					manifest.Entries[test.verified] = namespaceCandidate{
						State: "verified", Verified: verifiedAt, Expires: now.Add(time.Minute),
					}
					return ""
				}); err != nil {
					t.Fatal(err)
				}
			}
			input := map[string]time.Time{
				"shop":     now.Add(-2 * time.Minute),
				"boundary": now.Add(-namespaceObservationTTL),
				"expired":  now.Add(-namespaceObservationTTL - time.Second),
			}
			generation := inventoryGeneration{NamespaceProof: input}
			want := map[string]time.Time{"shop": input["shop"], "boundary": input["boundary"]}
			if test.verified != "" {
				want[test.verified] = verifiedAt
			}
			changed, err := service.discoverNamespaceCandidates(t.Context(), cache, &generation, now)
			if err != nil || changed != test.changed || !reflect.DeepEqual(generation.NamespaceProof, want) {
				t.Fatalf("proofs=%v changed=%v err=%v, want %v changed=%v", generation.NamespaceProof, changed, err, want, test.changed)
			}
			if len(input) != 3 || !input["shop"].Equal(now.Add(-2*time.Minute)) || !input["expired"].Equal(now.Add(-namespaceObservationTTL-time.Second)) {
				t.Fatal("proof merge mutated input map")
			}
			changed, err = service.discoverNamespaceCandidates(t.Context(), cache, &generation, now)
			if err != nil || changed || !reflect.DeepEqual(generation.NamespaceProof, want) {
				t.Fatalf("repeat merge: proofs=%v changed=%v err=%v", generation.NamespaceProof, changed, err)
			}
		})
	}
}

func TestNamespaceCandidateFloodHasOneSharedProbeBudgetAndValidScopesSurvive(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		if r.URL.Path == "/apis/authentication.k8s.io/v1/selfsubjectreviews" {
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/shop/pods") {
			writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{map[string]any{"metadata": map[string]any{"uid": "pod", "name": "pod", "namespace": "shop"}}}})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	provider := storage.NewMemory()
	first := newTestService(t, server.URL, Scope{ClusterID: "cluster"})
	second := newTestService(t, server.URL, Scope{ClusterID: "cluster"})
	first.SetChangeStorage(provider)
	second.SetChangeStorage(provider)
	for i := 0; i < 256; i++ {
		first.queueInventoryNamespace("missing-" + strconv.Itoa(i))
		second.queueInventoryNamespace("other-" + strconv.Itoa(i))
	}
	key := namespaceCandidatesKey(first.ActiveScope())
	raw, _ := provider.ReadBlob(key)
	var manifest namespaceCandidateManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Entries) > 2 {
		t.Fatalf("viewers multiplied admission: %d", len(manifest.Entries))
	}
	now := time.Now().UTC()
	gen := inventoryGeneration{}
	if _, err := first.discoverNamespaceCandidates(t.Context(), first.namespaceCache(), &gen, now); err != nil {
		t.Fatal(err)
	}
	if _, err := second.discoverNamespaceCandidates(t.Context(), second.namespaceCache(), &gen, now); err != nil {
		t.Fatal(err)
	}
	if reads.Load() > 4 {
		t.Fatalf("viewers multiplied probes: %d", reads.Load())
	}
	raw, _ = provider.ReadBlob(key)
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	rejected := ""
	for name, candidate := range manifest.Entries {
		if candidate.State == "rejected" {
			rejected = name
		}
		candidate.Expires = now.Add(-time.Second)
		manifest.Entries[name] = candidate
	}
	if rejected == "" {
		t.Fatal("missing namespace was not rejected")
	}
	page, err := first.Namespaces(t.Context(), rejected)
	if err != nil || page.Sync.State == "syncing" {
		t.Fatalf("rejected hint remained loading: %+v %v", page, err)
	}
	manifest.AdmissionWindow, manifest.ProbeWindow = now.Add(-time.Minute), now.Add(-time.Minute)
	raw, _ = json.Marshal(manifest)
	if err := provider.WriteBlob(key, raw); err != nil {
		t.Fatal(err)
	}
	if status := first.queueInventoryNamespace("shop"); status != "namespace_hint_pending" {
		t.Fatalf("valid scope could not enter candidate queue: %s", status)
	}
	if _, err := first.discoverNamespaceCandidates(context.Background(), first.namespaceCache(), &gen, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !namespaceObserved(gen, "shop", time.Now()) {
		t.Fatal("legitimate namespace-only scope was not verified")
	}
	before := reads.Load()
	if _, err := first.discoverNamespaceCandidates(t.Context(), first.namespaceCache(), &gen, time.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != before {
		t.Fatal("expired missing names were probed perpetually")
	}
}
