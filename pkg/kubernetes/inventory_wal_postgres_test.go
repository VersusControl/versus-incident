package kubernetes

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// walScopePods is the size of the measured scope.
const walScopePods = 2400

// walPod is a pod record about the size of a real one (about 1 KB of JSON).
func walPod(i int, version int) kubeindex.Record {
	name := fmt.Sprintf("checkout-api-7d9f8c6b5-%05d", i)
	namespace := "team-" + strconv.Itoa(i%40)
	created := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Minute)
	return kubeindex.Record{
		APIVersion: "v1", UID: fmt.Sprintf("6f1c2d3e-4a5b-4c6d-8e7f-%012d", i), Kind: "Pod", Namespace: namespace, Name: name,
		ResourceVersion: strconv.Itoa(1000000 + i*10 + version), Labels: map[string]string{
			"app.kubernetes.io/name": "checkout-api", "app.kubernetes.io/instance": "checkout-api-prod", "app.kubernetes.io/version": "1.42.0",
			"pod-template-hash": "7d9f8c6b5", "team": namespace, "tier": "backend",
		},
		Owners:    []kubeindex.OwnerRef{{Kind: "ReplicaSet", Name: "checkout-api-7d9f8c6b5", UID: fmt.Sprintf("rs-%08d", i/10)}},
		CreatedAt: created, Phase: "Running", NodeName: "ip-10-0-" + strconv.Itoa(i%250) + "-17.ec2.internal",
		Images:            []string{"123456789012.dkr.ecr.us-east-1.amazonaws.com/checkout-api:1.42.0", "public.ecr.aws/aws-observability/aws-otel-collector:v0.40.0"},
		RequestedCPUMilli: 250, RequestedMemoryByte: 512 << 20, Health: "healthy", ReadyStatus: "True", ReadyTransitionAt: created.Add(time.Minute),
		Containers: []kubeindex.ContainerState{
			{Name: "app", Ready: true, RestartCount: int32(version % 3)},
			{Name: "otel-collector", Ready: true},
		},
		MainContainer: "app",
		Summary:       map[string]string{"qos": "Burstable", "service_account": "checkout-api", "priority_class": "production"},
	}
}

func walGeneration(versions []int, usageRound int, observed time.Time) inventoryGeneration {
	records := make([]kubeindex.Record, 0, walScopePods)
	samples := make([]ResourceUsage, 0, walScopePods)
	for i := range walScopePods {
		pod := walPod(i, versions[i])
		records = append(records, pod)
		samples = append(samples, ResourceUsage{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, CPU: strconv.Itoa(100+(i+usageRound)%97) + "m", Memory: strconv.Itoa(300+(i*7+usageRound)%211) + "Mi", Window: "30s", Timestamp: observed.Truncate(30 * time.Second)})
	}
	kinds := map[string]kubeindex.KindStatus{}
	for kind := range indexedResourceIDs {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: observed, CompletedAt: observed, LastAttemptAt: observed}
	}
	kinds["Pod"] = kubeindex.KindStatus{State: "ready", ObservedAt: observed, CompletedAt: observed, LastAttemptAt: observed, Records: walScopePods}
	return inventoryGeneration{
		View:  kubeindex.Snapshot{Records: records, Kinds: kinds},
		Usage: Usage{ObservedAt: observed.Truncate(30 * time.Second), Availability: "available", Fresh: true, Pods: samples, PodMetrics: MetricsSourceStatus{Total: walScopePods, Complete: true, Fresh: true, Availability: "available"}},
	}
}

// TestInventoryPublishWALAgainstWholeGenerationWrites measures the WAL one
// steady-state publish writes for a 2,400-pod scope, and the WAL the same
// publishes cost as one whole-generation blob each plus its small head, the
// way inventory was stored before. Each publish changes three pods and the
// list times; every eighth one also carries a new usage sample set, as one
// usage read every 30 seconds does across publishes every few seconds. The
// window starts at a checkpoint and spans as many publishes as one default
// checkpoint interval holds, so full-page writes are counted at their real
// rate.
func TestInventoryPublishWALAgainstWholeGenerationWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("measures WAL on a real Postgres")
	}
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	db := provider.(storage.SQLAccessor).DB()
	lsn := func() int64 {
		var at int64
		if err := db.QueryRow(`SELECT pg_current_wal_lsn() - '0/0'::pg_lsn`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	checkpoint := func() {
		if _, err := db.Exec(`CHECKPOINT`); err != nil {
			t.Skipf("CHECKPOINT needs a privileged role: %v", err)
		}
	}
	// 300 s between checkpoints at one publish every 3.6 s.
	const window, warmup = 83, 16
	versions := make([]int, walScopePods)
	observed := time.Now().UTC()
	step := func(n int) inventoryGeneration {
		for j := range 3 {
			versions[(n*37+j*811)%walScopePods]++
		}
		observed = observed.Add(3600 * time.Millisecond)
		return walGeneration(versions, n/8, observed)
	}
	summary := func(sizes []int64) (mean, median, first int64) {
		total := int64(0)
		for _, size := range sizes {
			total += size
		}
		sorted := append([]int64(nil), sizes...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		return total / int64(len(sizes)), sorted[len(sorted)/2], sizes[0]
	}

	scope := Scope{OrgID: "default", ClusterID: "wal-" + uuid.NewString(), CredentialID: "credential"}
	service := NewService(nil, scope, 0)
	service.SetChangeStorage(provider)
	ownerCache(service)
	lease, owned, err := service.claimInventory(t.Context(), provider, "owner")
	if err != nil || !owned {
		t.Fatalf("claim: owned=%v err=%v", owned, err)
	}
	firstStart := lsn()
	generation := step(0)
	if err := lease.publish(t.Context(), service, &generation); err != nil {
		t.Fatal(err)
	}
	firstPublish := lsn() - firstStart
	raw, err := json.Marshal(generation)
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= warmup; n++ {
		generation := step(n)
		if err := lease.publish(t.Context(), service, &generation); err != nil {
			t.Fatal(err)
		}
	}
	checkpoint()
	rows := make([]int64, 0, window)
	for n := warmup + 1; n <= warmup+window; n++ {
		generation := step(n)
		before := lsn()
		if err := lease.publish(t.Context(), service, &generation); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, lsn()-before)
	}

	// The same publishes as whole-generation writes: the generation into one
	// of the owner's two slots, then the small head that points at it.
	cas := provider.(storage.BlobCAS)
	prefix := "kubernetes/wal-measure/" + uuid.NewString()
	head := []byte(nil)
	blobPublish := func(n int, generation inventoryGeneration) {
		payload, err := json.Marshal(generation)
		if err != nil {
			t.Fatal(err)
		}
		if err := provider.WriteBlob(prefix+"/data/owner/"+strconv.Itoa(n%2), payload); err != nil {
			t.Fatal(err)
		}
		next, err := json.Marshal(map[string]any{"Owner": "owner", "Expires": time.Now().Add(time.Minute), "DataOwner": "owner", "Slot": n % 2, "Revision": uuid.NewString()})
		if err != nil {
			t.Fatal(err)
		}
		if won, err := cas.CompareAndSwapBlob(prefix, head, next); err != nil || !won {
			t.Fatalf("head swap: %v %v", won, err)
		}
		head = next
	}
	for n := 1; n <= warmup; n++ {
		blobPublish(n, step(n))
	}
	checkpoint()
	blobs := make([]int64, 0, window)
	for n := warmup + 1; n <= warmup+window; n++ {
		generation := step(n)
		before := lsn()
		blobPublish(n, generation)
		blobs = append(blobs, lsn()-before)
	}

	rowMean, rowMedian, rowFirst := summary(rows)
	blobMean, blobMedian, blobFirst := summary(blobs)
	t.Logf("scope: %d pods, generation %d bytes as JSON; first publish into empty tables: %d bytes of WAL", walScopePods, len(raw), firstPublish)
	t.Logf("row store, %d publishes after a checkpoint: mean %d, median %d, first after the checkpoint %d bytes of WAL per publish", window, rowMean, rowMedian, rowFirst)
	t.Logf("whole-generation blobs, same publishes: mean %d, median %d, first after the checkpoint %d bytes of WAL per publish", blobMean, blobMedian, blobFirst)
	t.Logf("row store writes %.1f%% of the whole-generation WAL per publish (mean)", 100*float64(rowMean)/float64(blobMean))
	if rowMean*4 > blobMean {
		t.Fatalf("a steady-state publish writes %d bytes of WAL, not under a quarter of the %d a whole-generation write costs", rowMean, blobMean)
	}
}
