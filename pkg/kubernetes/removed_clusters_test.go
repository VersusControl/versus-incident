package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// storeClusterRows writes one inventory generation and one break-log commit
// for org's cluster.
func storeClusterRows(t *testing.T, provider storage.Provider, org, cluster string) {
	t.Helper()
	leaseKey := "kubernetes/test-inventory-lease/" + org + "/" + cluster
	raw, err := json.Marshal(inventoryLeaseRecord{Owner: "owner", Expires: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.WriteBlob(leaseKey, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.(storage.KubernetesInventoryStore).PublishKubernetesInventory(t.Context(), storage.KubernetesInventoryPublish{
		Scope: storage.KubernetesInventoryScope{OrgID: org, ClusterID: cluster}, LeaseKey: leaseKey, Owner: "owner", Revision: "r1", Header: []byte(`{}`),
		Rows: []storage.KubernetesInventoryRow{{Part: 0, Key: "pod", Data: []byte(`{}`)}},
	}); err != nil {
		t.Fatalf("publish %s/%s: %v", org, cluster, err)
	}
	if _, err := storage.KubernetesBreakLogStoreOf(provider).CommitKubernetesBreakLogs(t.Context(), storage.KubernetesBreakLogCommit{
		Scope: storage.KubernetesBreakLogScope{OrgID: org, ClusterID: cluster}, LeaseKey: "kubernetes/test-capture-lease/" + org + "/" + cluster, Header: []byte(`{}`),
		Records: []storage.KubernetesBreakLogRecord{{Kind: 5, Key: "pod", Data: []byte(`{}`)}},
	}); err != nil {
		t.Fatalf("commit %s/%s: %v", org, cluster, err)
	}
}

// agedMemory is a memory store whose removed-cluster prune judges against
// the wall clock until age is called, and two hours on from then after.
func agedMemory(t *testing.T) (storage.Provider, func()) {
	t.Helper()
	var later time.Time
	provider := storage.NewMemoryWithKubernetesPruneClock(func() time.Time {
		if later.IsZero() {
			return time.Now()
		}
		return later
	})
	t.Cleanup(func() { _ = provider.Close() })
	return provider, func() { later = time.Now().Add(2 * time.Hour) }
}

func clusterRowsKept(t *testing.T, provider storage.Provider, org, cluster string) bool {
	t.Helper()
	_, inventory, err := provider.(storage.KubernetesInventoryStore).KubernetesInventoryHead(t.Context(), storage.KubernetesInventoryScope{OrgID: org, ClusterID: cluster})
	if err != nil {
		t.Fatal(err)
	}
	_, breakLogs, err := storage.KubernetesBreakLogStoreOf(provider).KubernetesBreakLogHead(t.Context(), storage.KubernetesBreakLogScope{OrgID: org, ClusterID: cluster})
	if err != nil {
		t.Fatal(err)
	}
	if inventory != breakLogs {
		t.Fatalf("%s/%s kept its inventory (%t) but not its break logs (%t), or the reverse", org, cluster, inventory, breakLogs)
	}
	return inventory
}

// The sweep removes the stored inventory and break logs of a cluster that is
// no longer configured, once they are older than the retention, and nothing
// else: a configured cluster keeps its rows even when it is offline (its
// service could not be built), and another org's cluster of the same name is
// never judged.
func TestRemovedClusterSweepDeletesOnlyUnconfiguredClustersOfItsOrg(t *testing.T) {
	provider, age := agedMemory(t)
	service := newTestService(t, "http://127.0.0.1:1", Scope{OrgID: "default", ClusterID: "kept", CredentialID: "credential"})
	service.SetChangeStorage(provider)
	registry := NewClusterRegistry(true, []ClusterEntry{
		{Info: ClusterInfo{ID: "kept", Provider: "generic"}, Service: service},
		{Info: ClusterInfo{ID: "offline", Provider: "generic"}, Err: errors.New("cluster unreachable")},
	})
	for _, scope := range [][2]string{{"default", "kept"}, {"default", "offline"}, {"default", "removed"}, {"other", "removed"}} {
		storeClusterRows(t, provider, scope[0], scope[1])
	}
	// Rows written within the retention stay, configured or not.
	registry.pruneRemovedClusters(t.Context(), time.Hour)
	if !clusterRowsKept(t, provider, "default", "removed") {
		t.Fatal("a removed cluster lost rows written within the retention")
	}
	age()
	registry.pruneRemovedClusters(t.Context(), time.Hour)
	if clusterRowsKept(t, provider, "default", "removed") {
		t.Fatal("a removed cluster kept its rows past the retention")
	}
	for _, scope := range [][2]string{{"default", "kept"}, {"default", "offline"}, {"other", "removed"}} {
		if !clusterRowsKept(t, provider, scope[0], scope[1]) {
			t.Fatalf("%s/%s lost its rows", scope[0], scope[1])
		}
	}
}

// pruneCall is one call a recordingPruner saw.
type pruneCall struct {
	ctx  context.Context
	org  string
	keep []string
	idle time.Duration
}

// recordingPruner is a store whose cluster pruner reports each call, and
// answers it with err.
type recordingPruner struct {
	storage.Provider
	calls chan pruneCall
	err   error
}

func (pruner recordingPruner) PruneKubernetesClusters(ctx context.Context, prune storage.KubernetesClusterPrune) (int, error) {
	pruner.calls <- pruneCall{ctx: ctx, org: prune.OrgID, keep: slices.Clone(prune.Keep), idle: prune.Idle}
	return 0, pruner.err
}

// Starting capture starts the removed-cluster sweep: it runs at once, for the
// org the registry writes, keeps every configured cluster (one whose service
// could not be built too) and judges idleness by the retention. Closing the
// registry ends the sweep.
func TestRemovedClusterSweepRunsWhenCaptureStartsAndStopsOnClose(t *testing.T) {
	memory := storage.NewMemory()
	t.Cleanup(func() { _ = memory.Close() })
	store := recordingPruner{Provider: memory, calls: make(chan pruneCall, 8)}
	service := newTestService(t, "http://127.0.0.1:1", Scope{OrgID: "default", ClusterID: "kept", CredentialID: "credential"})
	service.SetChangeStorage(store)
	registry := NewClusterRegistry(true, []ClusterEntry{
		{Info: ClusterInfo{ID: "kept", Provider: "generic"}, Service: service},
		{Info: ClusterInfo{ID: "offline", Provider: "generic"}, Err: errors.New("cluster unreachable")},
	})
	t.Cleanup(registry.Close)
	registry.StartCapture(t.Context())
	call := waitFor(t, store.calls, "the removed-cluster sweep after capture starts")
	if call.org != "default" || !slices.Equal(call.keep, []string{"kept", "offline"}) || call.idle != removedClusterRetention {
		t.Fatalf("sweep pruned org %q keeping %v idle %s, want org default keeping [kept offline] idle %s", call.org, call.keep, call.idle, removedClusterRetention)
	}
	registry.Close()
	if call.ctx.Err() == nil {
		t.Fatal("the sweep kept running after the registry closed")
	}
	select {
	case extra := <-store.calls:
		t.Fatalf("the sweep pruned again (org %q) after the registry closed", extra.org)
	default:
	}
	registry.pruneRemovedClusters(t.Context(), time.Nanosecond)
	if len(store.calls) != 0 {
		t.Fatal("a closed registry still pruned")
	}
}

// A prune the store refuses stays a store answer; a store that cannot be
// reached is named a store failure, as for every other store call.
func TestRemovedClusterPruneErrorsAreClassifiedLikeOtherStoreCalls(t *testing.T) {
	memory := storage.NewMemory()
	t.Cleanup(func() { _ = memory.Close() })
	refused := recordingPruner{Provider: memory, calls: make(chan pruneCall, 1), err: storage.ErrInvalidKubernetesClusterPrune}
	_, err := clusterPrunerOf(wrapStore(refused)).PruneKubernetesClusters(t.Context(), storage.KubernetesClusterPrune{OrgID: "default", Keep: nil, Idle: time.Hour})
	if !errors.Is(err, storage.ErrInvalidKubernetesClusterPrune) || isStoreFailure(err) {
		t.Fatalf("refused prune = %v (store failure %t), want the answer unmarked", err, isStoreFailure(err))
	}
	unreachable := recordingPruner{Provider: memory, calls: make(chan pruneCall, 1), err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}
	_, err = clusterPrunerOf(wrapStore(unreachable)).PruneKubernetesClusters(t.Context(), storage.KubernetesClusterPrune{OrgID: "default", Keep: nil, Idle: time.Hour})
	if !isStoreFailure(err) {
		t.Fatalf("unreachable store prune = %v, want a store failure", err)
	}
	if clusterPrunerOf(wrapStore(blobOnlyProvider{memory})) != nil {
		t.Fatal("a store without a pruner was given one")
	}
}

// A deployment whose only cluster was removed, so no cluster service is
// built, still prunes: the sweep takes its store from the registry. The
// removed cluster's rows go, and so do its leases, its first-publication
// time and its capture-state document, which the capture store itself wrote
// and named for the cluster.
func TestRemovedClusterSweepPrunesWhenNoClusterIsConfigured(t *testing.T) {
	provider, age := agedMemory(t)
	registry := NewClusterRegistry(false, nil)
	t.Cleanup(registry.Close)
	registry.SetChangeStorage(provider)
	storeClusterRows(t, provider, "default", "gone")
	scope := Scope{OrgID: "default", ClusterID: "gone"}
	capture := kubechanges.NewCaptureState(provider, kubeindex.Scope{OrgID: "default", ClusterID: "gone", CredentialID: "credential"})
	if err := capture.ClaimLease("owner", time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := capture.ReleaseLease("owner"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{inventoryLeaseKey(scope), publicationKey(scope)} {
		raw, err := json.Marshal(inventoryLeaseRecord{Owner: "owner", Expires: time.Now().Add(-time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if err := provider.WriteBlob(key, raw); err != nil {
			t.Fatal(err)
		}
	}
	before := clusterBlobs(t, provider)
	if len(before) != 4 {
		t.Fatalf("the cluster stored blobs %v, want both leases, the first publication and the capture state", before)
	}
	age()
	registry.pruneRemovedClusters(t.Context(), time.Hour)
	if clusterRowsKept(t, provider, "default", "gone") {
		t.Fatal("the removed cluster kept its rows with no cluster configured")
	}
	if left := clusterBlobs(t, provider); len(left) != 0 {
		t.Fatalf("the removed cluster kept blobs %v", left)
	}
}

// clusterBlobs lists the leases, first-publication times and capture-state
// documents the store holds.
func clusterBlobs(t *testing.T, provider storage.Provider) []string {
	t.Helper()
	names := []string{}
	for _, prefix := range []string{storage.KubernetesInventoryLeasePrefix, storage.KubernetesCaptureLeasePrefix, storage.KubernetesFirstPublicationPrefix, storage.KubernetesCaptureStatePrefix} {
		blobs, err := provider.ListBlobs(prefix)
		if err != nil {
			t.Fatal(err)
		}
		for _, blob := range blobs {
			names = append(names, blob.Name)
		}
	}
	return names
}

// A configured cluster without an ID would leave the keep set without it, and
// the store would read that as the cluster being removed: the sweep does not
// prune at all.
func TestRemovedClusterSweepSkipsAKeepSetMissingAConfiguredCluster(t *testing.T) {
	memory := storage.NewMemory()
	t.Cleanup(func() { _ = memory.Close() })
	store := recordingPruner{Provider: memory, calls: make(chan pruneCall, 8)}
	registry := NewClusterRegistry(true, []ClusterEntry{{Info: ClusterInfo{Provider: "generic"}, Err: errors.New("cluster unreachable")}})
	t.Cleanup(registry.Close)
	registry.SetChangeStorage(store)
	registry.pruneRemovedClusters(t.Context(), time.Nanosecond)
	if len(store.calls) != 0 {
		call := <-store.calls
		t.Fatalf("the sweep pruned org %q keeping %v though a configured cluster has no ID", call.org, call.keep)
	}
}
