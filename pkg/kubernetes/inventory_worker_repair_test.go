package kubernetes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

func TestScopedInventoryCollectsCompleteNamespaceWithoutGlobalListPermission(t *testing.T) {
	t.Parallel()
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		if !strings.Contains(r.URL.Path, "/namespaces/shop/") {
			http.Error(w, "forbidden", 403)
			return
		}
		items := []any{}
		next := ""
		if strings.HasSuffix(r.URL.Path, "/pods") {
			offset, _ := strconv.Atoi(r.URL.Query().Get("continue"))
			for i := offset; i < offset+500 && i < 1501; i++ {
				item := map[string]any{"metadata": map[string]any{"uid": "p-" + strconv.Itoa(i), "name": "p-" + strconv.Itoa(i), "namespace": "shop"}}
				if strings.HasPrefix(r.URL.Path, "/apis/metrics.k8s.io/") {
					item["timestamp"], item["window"], item["containers"] = time.Now().UTC().Format(time.RFC3339Nano), "30s", []any{map[string]any{"name": "app", "usage": map[string]any{"cpu": "1m", "memory": "1Mi"}}}
				} else if i == 0 {
					item["status"] = map[string]any{"containerStatuses": []any{map[string]any{"name": "app", "restartCount": 1, "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}}}}
				}
				items = append(items, item)
			}
			if offset+500 < 1501 {
				next = strconv.Itoa(offset + 500)
			}
		}
		writeJSON(w, map[string]any{"items": items, "metadata": map[string]string{"continue": next}})
	}))
	defer server.Close()
	service := newTestService(t, server.URL, Scope{ClusterID: "cluster"})
	seedInventoryDiscovery(service)
	entry := service.cache[service.cacheKey()]
	entry.discovery.Resources = append(entry.discovery.Resources, ResourceDefinition{ID: "metrics.k8s.io~v1beta1~pods", Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods", Kind: "PodMetrics", Namespaced: true, Available: true})
	service.cache[service.cacheKey()] = entry
	service.client.namespace = "shop"
	service.startInventory(t.Context())
	defer service.StopCapture()
	for wait := polling(t, "scoped collection unavailable"); ; wait.next() {
		view, status, err := service.CachedNamespaceSnapshot(t.Context(), "shop", "Pod")
		if err != nil {
			t.Fatal(err)
		}
		if status.State == "ready" {
			if len(view.Records) != 1501 {
				t.Fatalf("scoped inventory cut off: %d", len(view.Records))
			}
			break
		}
	}
	namespaces, err := service.Namespaces(t.Context())
	if err != nil || len(namespaces.Items) != 1 || namespaces.Items[0] != "shop" {
		t.Fatalf("readable namespace missing: %+v %v", namespaces, err)
	}
	for wait := polling(t, "scoped usage sample did not complete"); ; wait.next() {
		usage, err := service.cachedUsage(t.Context(), "shop", true)
		if err != nil {
			t.Fatal(err)
		}
		if usage.PodMetrics.Complete && usage.PodMetrics.Total == 1501 {
			break
		}
	}
	before := reads.Load()
	workloads, err := service.Workloads(t.Context(), WorkloadListOptions{Namespace: "shop", Kind: "Pod", Limit: 200})
	if err != nil || len(workloads.Items) != 200 || workloads.Counts["Pod"] != 1501 || workloads.Truncated || workloads.Sync.Partial {
		t.Fatalf("workloads=%+v %v", workloads, err)
	}
	issues, err := service.Issues(t.Context(), IssueOptions{Namespace: "shop", Broken: true})
	if err != nil || len(issues.Items) == 0 {
		t.Fatalf("scoped issues empty: %+v %v", issues, err)
	}
	usage, err := service.cachedUsage(t.Context(), "shop", true)
	if err != nil || usage.PodMetrics.Total != 1501 {
		t.Fatalf("scoped metrics=%+v %v", usage.PodMetrics, err)
	}
	if reads.Load() > before+1 {
		t.Fatal("views refreshed objects instead of one scoped authority check")
	}
}

// inventoryStorageProbe counts full reads and publishes of the stored
// inventory and the largest lease swap, and can damage one read.
type inventoryStorageProbe struct {
	storage.Provider
	store       storage.KubernetesInventoryStore
	dataReads   atomic.Int32
	dataWrites  atomic.Int32
	casBytes    atomic.Int64
	corruptOnce atomic.Bool
}

func newInventoryStorageProbe() *inventoryStorageProbe {
	base := storage.NewMemory()
	return &inventoryStorageProbe{Provider: base, store: base.(storage.KubernetesInventoryStore)}
}

func (probe *inventoryStorageProbe) KubernetesInventoryHead(ctx context.Context, scope storage.KubernetesInventoryScope) (storage.KubernetesInventoryHead, bool, error) {
	return probe.store.KubernetesInventoryHead(ctx, scope)
}
func (probe *inventoryStorageProbe) ReadKubernetesInventory(ctx context.Context, scope storage.KubernetesInventoryScope, since int64) (storage.KubernetesInventoryRead, bool, error) {
	read, found, err := probe.store.ReadKubernetesInventory(ctx, scope, since)
	probe.dataReads.Add(1)
	if probe.corruptOnce.CompareAndSwap(true, false) {
		// A record row that no longer holds a valid record.
		for i, row := range read.Rows {
			if row.Part == inventoryPartRecord {
				read.Rows[i].Data = []byte(`{"Kind":"Pod","UID":"pod","Name":""}`)
			}
		}
	}
	return read, found, err
}
func (probe *inventoryStorageProbe) PublishKubernetesInventory(ctx context.Context, publish storage.KubernetesInventoryPublish) (int64, error) {
	probe.dataWrites.Add(1)
	return probe.store.PublishKubernetesInventory(ctx, publish)
}
func (probe *inventoryStorageProbe) CompareAndSwapBlob(key string, old, replacement []byte) (bool, error) {
	for {
		previous := probe.casBytes.Load()
		if int64(len(old)+len(replacement)) <= previous || probe.casBytes.CompareAndSwap(previous, int64(len(old)+len(replacement))) {
			break
		}
	}
	return probe.Provider.(storage.BlobCAS).CompareAndSwapBlob(key, old, replacement)
}

func TestInventoryLeaseRenewalDoesNotReadOrRewriteData(t *testing.T) {
	probe := newInventoryStorageProbe()
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	lease, owned, err := service.claimInventory(t.Context(), probe, "owner")
	if err != nil || !owned {
		t.Fatalf("claim: %v %v", owned, err)
	}
	generation := inventoryGeneration{View: kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{"Pod": {State: "ready", ObservedAt: time.Now()}}, Records: []kubeindex.Record{{Kind: "Pod", UID: "pod", Name: "pod"}}}}
	if err := lease.publish(t.Context(), service, &generation); err != nil {
		t.Fatal(err)
	}
	reads, writes := probe.dataReads.Load(), probe.dataWrites.Load()
	for i := 0; i < 3; i++ {
		if err := lease.renew(t.Context(), service); err != nil {
			t.Fatal(err)
		}
	}
	if probe.dataReads.Load() != reads || probe.dataWrites.Load() != writes || probe.casBytes.Load() > 2048 {
		t.Fatalf("lease touched payload: reads=%d writes=%d CAS=%d", probe.dataReads.Load()-reads, probe.dataWrites.Load()-writes, probe.casBytes.Load())
	}
	if _, _, err := readInventoryGeneration(probe, service.ActiveScope(), ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, _, err := readInventoryGeneration(probe, service.ActiveScope(), generation.Revision); err != nil {
			t.Fatal(err)
		}
	}
	if probe.dataReads.Load() != reads+1 {
		t.Fatalf("unchanged revision decoded %d times", probe.dataReads.Load()-reads)
	}
}

func TestInventoryHydrationFailureRetriesAndWorkerCancels(t *testing.T) {
	probe := newInventoryStorageProbe()
	service := newTestService(t, "http://127.0.0.1:1", Scope{ClusterID: "cluster"})
	service.SetChangeStorage(probe)
	lease, _, err := service.claimInventory(t.Context(), probe, "other-owner")
	if err != nil {
		t.Fatal(err)
	}
	generation := inventoryGeneration{View: kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{"Pod": {State: "ready", ObservedAt: time.Now(), Records: 1}}, Records: []kubeindex.Record{{Kind: "Pod", UID: "pod", Name: "pod"}}}}
	if err := lease.publish(t.Context(), service, &generation); err != nil {
		t.Fatal(err)
	}
	probe.corruptOnce.Store(true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	service.startInventory(ctx)
	// The worker, not a reader, takes the damaged read: the test proves the
	// worker's own retry, in every run.
	eventually(t, "the worker to read the damaged stored generation", func() bool { return !probe.corruptOnce.Load() })
	for wait := polling(t, "registered worker did not recover"); ; wait.next() {
		view, status, err := service.CachedIndexSnapshot(t.Context(), "Pod")
		if err != nil {
			t.Fatal(err)
		}
		if status.State == "ready" && len(view.Records) == 1 {
			break
		}
	}
	cancel()
	service.changes.mu.Lock()
	done := service.changes.inventories[service.indexScope()].done
	service.changes.mu.Unlock()
	waitFor(t, done, "retry worker ignored cancellation")
}

func TestInventoryPreferredVersionAndCadenceAreNotEveryPoll(t *testing.T) {
	resources := []ResourceDefinition{{ID: "example~v2~widgets", Group: "example", Version: "v2", Kind: "Widget", Resource: "widgets", Available: true}, {ID: "example~v1~widgets", Group: "example", Version: "v1", Kind: "Widget", Resource: "widgets", Available: true}, {ID: "apps~v1beta1~deployments", Group: "apps", Version: "v1beta1", Kind: "Deployment", Resource: "deployments", Available: true}}
	canonical := canonicalInventoryResources(resources)
	if len(canonical) != 1 || canonical[0].Version != "v2" {
		t.Fatalf("duplicate versions scheduled: %+v", canonical)
	}
	now := time.Now()
	for _, kind := range []string{"Pod", "Namespace", "ConfigMap", "HorizontalPodAutoscaler"} {
		if inventoryDue(kubeindex.KindStatus{State: "ready", LastAttemptAt: now}, inventoryCadence(kind), now.Add(15*time.Second)) {
			t.Fatalf("%s was scheduled every poll", kind)
		}
		if !inventoryDue(kubeindex.KindStatus{State: "ready", LastAttemptAt: now}, inventoryCadence(kind), now.Add(inventoryCadence(kind))) {
			t.Fatalf("%s missed its cadence", kind)
		}
	}
}

func TestCollectionCadenceKeepsProductionIntervalsUnlessShortened(t *testing.T) {
	service := NewService(nil, Scope{OrgID: "default", ClusterID: "cluster"}, 0)
	for kind := range indexedResourceIDs {
		if got := service.collectionCadence(inventoryCadence(kind)); got != inventoryCadence(kind) {
			t.Fatalf("%s collects every %s by default, want the production %s", kind, got, inventoryCadence(kind))
		}
	}
	if got := (*Service)(nil).collectionCadence(time.Minute); got != time.Minute {
		t.Fatalf("a missing service changed the cadence to %s", got)
	}
	service.cadenceDivisor = 10
	if got := service.collectionCadence(inventoryCadence("Pod")); got != 3*time.Second {
		t.Fatalf("shortened Pod cadence = %s, want 3s", got)
	}
	if scoped := service.Scoped(service.Scope()); scoped.collectionCadence(time.Minute) != 6*time.Second {
		t.Fatal("a scoped service lost the shortened cadence")
	}
}

func TestCollectionCadenceSurvivesCredentialReplacement(t *testing.T) {
	for _, divisor := range []int{0, 10} {
		t.Run(strconv.Itoa(divisor), func(t *testing.T) {
			var rotated atomic.Bool
			source := &credentialSource{authorization: func(context.Context) (string, error) {
				if rotated.Load() {
					return "Bearer replacement", nil
				}
				return "Bearer original", nil
			}}
			service := NewService(&Client{credentials: source}, Scope{ClusterID: "cluster"}, 0)
			service.cadenceDivisor = divisor
			registry := NewServiceRegistry(service)
			t.Cleanup(registry.Close)
			want := time.Minute
			if divisor > 1 {
				want = time.Minute / time.Duration(divisor)
			}
			first, err := registry.ResolveCluster("org", "cluster")
			if err != nil {
				t.Fatal(err)
			}
			if got := first.collectionCadence(time.Minute); got != want {
				t.Fatalf("original service collects every %s, want %s", got, want)
			}
			rotated.Store(true)
			replacement, err := registry.ResolveCluster("org", "cluster")
			if err != nil {
				t.Fatal(err)
			}
			if replacement == first || replacement.identity == first.identity {
				t.Fatal("the bearer change did not build a replacement service")
			}
			if replacement.cadenceDivisor != divisor {
				t.Fatalf("replacement divisor = %d, want %d", replacement.cadenceDivisor, divisor)
			}
			if got := replacement.collectionCadence(time.Minute); got != want {
				t.Fatalf("replacement collects every %s, want %s", got, want)
			}
		})
	}
}
