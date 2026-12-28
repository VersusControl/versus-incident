package kubernetes

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	kubegraph "github.com/VersusControl/versus-incident/pkg/kubernetes/graph"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

func limitsPod(containers []any, initContainers []any) map[string]any {
	return map[string]any{
		"kind":     "Pod",
		"metadata": map[string]any{"name": "api", "namespace": "shop", "uid": "uid-api"},
		"spec":     map[string]any{"containers": containers, "initContainers": initContainers},
	}
}

func limitsContainer(name string, limits map[string]any) map[string]any {
	container := map[string]any{"name": name, "image": "registry/" + name, "resources": map[string]any{
		"requests": map[string]any{"cpu": "100m", "memory": "64Mi"},
	}}
	if limits != nil {
		container["resources"].(map[string]any)["limits"] = limits
	}
	return container
}

// A Pod's limits are summed over its regular containers and are known only
// when every regular container sets them; init containers do not count, and
// a partial set or no limits at all reads as not known, never as a number.
func TestPodRecordCarriesItsLimitsOnlyWhenEveryContainerSetsThem(t *testing.T) {
	service := NewService(nil, Scope{}, 0)
	bigInit := []any{limitsContainer("init", map[string]any{"cpu": "8", "memory": "8Gi"})}
	for _, test := range []struct {
		name                  string
		containers            []any
		cpu, memory           int64
		cpuKnown, memoryKnown bool
	}{
		{"every container sets both", []any{
			limitsContainer("app", map[string]any{"cpu": "500m", "memory": "256Mi"}),
			limitsContainer("sidecar", map[string]any{"cpu": "1.5", "memory": "1Gi"}),
		}, 2000, (256 << 20) + (1 << 30), true, true},
		{"a fraction of a millicore rounds up", []any{
			limitsContainer("app", map[string]any{"cpu": "0.0005", "memory": "1"}),
		}, 1, 1, true, true},
		{"one container without a cpu limit", []any{
			limitsContainer("app", map[string]any{"cpu": "500m", "memory": "256Mi"}),
			limitsContainer("sidecar", map[string]any{"memory": "128Mi"}),
		}, 0, (256 << 20) + (128 << 20), false, true},
		{"one container without limits", []any{
			limitsContainer("app", map[string]any{"cpu": "500m", "memory": "256Mi"}),
			limitsContainer("sidecar", nil),
		}, 0, 0, false, false},
		{"no limits", []any{limitsContainer("app", nil)}, 0, 0, false, false},
		{"a zero limit is not a limit", []any{
			limitsContainer("app", map[string]any{"cpu": "0", "memory": "0"}),
		}, 0, 0, false, false},
		{"no containers", []any{}, 0, 0, false, false},
	} {
		record := indexRecord(service.projectResource(ResourceDefinition{Kind: "Pod"}, limitsPod(test.containers, bigInit)))
		if record.LimitCPUMilli != test.cpu || record.LimitCPUKnown != test.cpuKnown ||
			record.LimitMemoryByte != test.memory || record.LimitMemoryKnown != test.memoryKnown {
			t.Errorf("%s: cpu=%d known=%t memory=%d known=%t, want cpu=%d known=%t memory=%d known=%t", test.name,
				record.LimitCPUMilli, record.LimitCPUKnown, record.LimitMemoryByte, record.LimitMemoryKnown,
				test.cpu, test.cpuKnown, test.memory, test.memoryKnown)
		}
	}
	// Limits are a Pod's: a workload's template does not fill them.
	deployment := indexRecord(service.projectResource(ResourceDefinition{Kind: "Deployment"}, map[string]any{
		"kind": "Deployment", "metadata": map[string]any{"name": "api", "namespace": "shop", "uid": "uid-d"},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{limitsContainer("app", map[string]any{"cpu": "1", "memory": "1Gi"})}}}},
	}))
	if deployment.LimitCPUKnown || deployment.LimitMemoryKnown {
		t.Fatalf("a Deployment record carries Pod limits: %+v", deployment)
	}
}

// After an upgrade the first publish rewrites the row of each Pod that has
// limits, once: the next publish of the same inventory writes nothing. A Pod
// without limits encodes as an older build wrote it and is never rewritten.
// The rows decode through InventoryRecordRow with their limits, and a row an
// older build wrote decodes as limits not known.
func TestPodLimitsRewriteEachRowOnceAndDecode(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	older := richGeneration(now)
	before, err := encodeInventoryGeneration(&older)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, _, stored := inventoryDelta(before, nil)

	upgraded := richGeneration(now)
	limited := 0
	for i := range upgraded.View.Records {
		if record := &upgraded.View.Records[i]; record.UID == "uid-a" {
			record.LimitCPUMilli, record.LimitCPUKnown = 2000, true
			record.LimitMemoryByte, record.LimitMemoryKnown = 1<<30, true
			limited++
		}
	}
	if limited != 1 {
		t.Fatalf("fixture has %d Pods named uid-a, want 1", limited)
	}
	after, err := encodeInventoryGeneration(&upgraded)
	if err != nil {
		t.Fatal(err)
	}
	rows, written, removed, sections, hashes := inventoryDelta(after, stored)
	if written != 1 || removed != 0 || sections != 0 || len(rows) != 1 {
		t.Fatalf("first publish after the upgrade wrote %d records, %d removals, %d sections (%d rows); want the one Pod with limits", written, removed, sections, len(rows))
	}
	record, isRecord, err := InventoryRecordRow(rows[0])
	if err != nil || !isRecord || record.UID != "uid-a" || record.LimitCPUMilli != 2000 || !record.LimitCPUKnown ||
		record.LimitMemoryByte != 1<<30 || !record.LimitMemoryKnown {
		t.Fatalf("rewritten row decodes as %+v (record %t, %v)", record, isRecord, err)
	}
	if again, written, _, _, _ := inventoryDelta(after, hashes); len(again) != 0 || written != 0 {
		t.Fatalf("second publish rewrote %d rows, want none", len(again))
	}

	for id, data := range before.rows {
		// A record without known limits holds no limit key, so its row is
		// the bytes an older build wrote and is not rewritten.
		if bytes.Contains(data, []byte(`"Limit`)) {
			t.Fatalf("a row without limits holds limit keys: %s", data)
		}
		row := storage.KubernetesInventoryRow{Part: id.part, Scope: id.scope, Key: id.key, Data: data}
		old, isRecord, err := InventoryRecordRow(row)
		if err != nil {
			t.Fatal(err)
		}
		if isRecord && old.Kind == "Pod" && (old.LimitCPUKnown || old.LimitMemoryKnown || old.LimitCPUMilli != 0 || old.LimitMemoryByte != 0) {
			t.Fatalf("a row an older build wrote reads limits: %+v", old)
		}
	}
}

// A listed Pod's record carries each running container's own limits, so a
// reader can compare one container's usage with that container's limit and
// never with the Pod's sum. Regular containers come first in spec order, then
// native sidecars; a plain init container is left out; an unset limit reads
// not known, never zero, and does not hide the other containers' limits.
func TestListedPodRecordCarriesPerContainerLimits(t *testing.T) {
	sidecar := limitsContainer("istio-proxy", map[string]any{"cpu": "2", "memory": "1Gi"})
	sidecar["restartPolicy"] = "Always"
	pod := limitsPod([]any{
		limitsContainer("app", map[string]any{"cpu": "500m", "memory": "1Gi"}),
		limitsContainer("worker", map[string]any{"memory": "256Mi"}),
		limitsContainer("debug", nil),
	}, []any{
		limitsContainer("migrate", map[string]any{"cpu": "8", "memory": "8Gi"}),
		sidecar,
	})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api":
			writeJSON(writer, map[string]any{"versions": []string{"v1"}})
		case "/apis":
			writeJSON(writer, map[string]any{"groups": []any{}})
		case "/api/v1":
			writeJSON(writer, map[string]any{"resources": []any{map[string]any{"name": "pods", "kind": "Pod", "namespaced": true, "verbs": []string{"get", "list"}}}})
		case "/api/v1/pods":
			writeJSON(writer, map[string]any{"metadata": map[string]any{}, "items": []any{pod}})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	service := newTestService(t, server.URL, Scope{OrgID: "org-a", ClusterID: "cluster-a"})
	records, complete, err := service.loadIndexKind(context.Background(), "Pod")
	if err != nil || !complete || len(records) != 1 {
		t.Fatalf("records=%d complete=%t err=%v", len(records), complete, err)
	}
	record := records[0]
	want := []kubeindex.ContainerLimit{
		{Name: "app", CPUMilli: 500, CPUKnown: true, MemoryByte: 1 << 30, MemoryKnown: true},
		{Name: "worker", MemoryByte: 256 << 20, MemoryKnown: true},
		{Name: "debug"},
		{Name: "istio-proxy", Sidecar: true, CPUMilli: 2000, CPUKnown: true, MemoryByte: 1 << 30, MemoryKnown: true},
	}
	if !reflect.DeepEqual(record.ContainerLimits, want) || record.ContainerLimitsPartial {
		t.Fatalf("container limits = %+v partial=%t, want %+v", record.ContainerLimits, record.ContainerLimitsPartial, want)
	}
	// The Pod's summed limits are unchanged: regular containers only, and
	// not known while one of them sets no limit.
	if record.LimitCPUKnown || record.LimitMemoryKnown {
		t.Fatalf("summed limits known with an unlimited container: %+v", record)
	}
	if !kubeindex.RecordFits(record) {
		t.Fatal("the record with container limits does not fit the index")
	}

	// The limits survive the stored row's encoding; a record an older build
	// wrote decodes with none.
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var decoded kubeindex.Record
	if err := json.Unmarshal(encoded, &decoded); err != nil || !reflect.DeepEqual(decoded.ContainerLimits, want) {
		t.Fatalf("decoded limits = %+v (%v)", decoded.ContainerLimits, err)
	}
	var older kubeindex.Record
	if err := json.Unmarshal([]byte(`{"Kind":"Pod","UID":"u","Name":"p"}`), &older); err != nil || older.ContainerLimits != nil || older.ContainerLimitsPartial {
		t.Fatalf("an older record reads container limits: %+v (%v)", older, err)
	}
}

// A Pod with more containers than the record holds keeps the first ones in
// spec order and says the list is partial; a Pod with no running container
// limits to report carries no list at all.
func TestContainerLimitsAreBoundedAndMarkedPartial(t *testing.T) {
	containers := make([]any, 0, kubeindex.MaxContainerLimits+2)
	for index := range kubeindex.MaxContainerLimits + 2 {
		containers = append(containers, limitsContainer("c"+strconv.Itoa(index), map[string]any{"memory": "64Mi"}))
	}
	record := withContainerLimits(kubeindex.Record{Kind: "Pod", UID: "uid-api", Name: "api", Namespace: "shop"}, limitsPod(containers, nil))
	if len(record.ContainerLimits) != kubeindex.MaxContainerLimits || !record.ContainerLimitsPartial || record.ContainerLimits[0].Name != "c0" || !kubeindex.RecordFits(record) {
		t.Fatalf("kept %d limits partial=%t", len(record.ContainerLimits), record.ContainerLimitsPartial)
	}
	onlyInit := withContainerLimits(kubeindex.Record{Kind: "Pod", UID: "uid-api", Name: "api"}, limitsPod(nil, []any{limitsContainer("migrate", map[string]any{"cpu": "1"})}))
	if onlyInit.ContainerLimits != nil || onlyInit.ContainerLimitsPartial {
		t.Fatalf("a plain init container produced limits: %+v", onlyInit)
	}
	// The index refuses a limit whose known state disagrees with its value.
	bad := kubeindex.Record{Kind: "Pod", UID: "uid-api", Name: "api", ContainerLimits: []kubeindex.ContainerLimit{{Name: "app", MemoryByte: 0, MemoryKnown: true}}}
	if kubeindex.RecordFits(bad) {
		t.Fatal("a known zero limit was accepted")
	}
}

// cappedSidecarPod is a sidecar-injected Pod as a service mesh and a Helm
// chart leave it: long annotations, labels and registry paths, init
// containers and mounted configuration, which together fill a record to its
// size cap. resources are the limits of its regular containers, in order.
func cappedSidecarPod(containers []any) map[string]any {
	name := "payments-consent-service-application-8964dd7d8-cwg5z"
	registry := "123456789012.dkr.ecr.eu-west-1.amazonaws.com/platform/payments/"
	statuses := make([]any, 0, len(containers))
	for _, item := range containers {
		container := item.(map[string]any)
		container["image"] = registry + container["name"].(string) + ":1.42.0-20260101.abcdef0123456789"
		statuses = append(statuses, map[string]any{"name": container["name"], "ready": true, "restartCount": float64(0),
			"state": map[string]any{"running": map[string]any{"startedAt": "2026-01-02T03:04:05Z"}}})
	}
	labels := map[string]any{
		"app": "payments-consent-service-application", "version": "1.42.0", "pod-template-hash": "8964dd7d8",
		"app.kubernetes.io/name": "payments-consent-service", "app.kubernetes.io/instance": "payments-consent-service",
		"app.kubernetes.io/version": "1.42.0", "app.kubernetes.io/managed-by": "Helm", "app.kubernetes.io/part-of": "payments-platform",
		"helm.sh/chart": "payments-consent-service-3.11.0", "security.istio.io/tlsMode": "istio",
		"service.istio.io/canonical-name": "payments-consent-service", "service.istio.io/canonical-revision": "1.42.0",
		"topology.istio.io/network": "payments-network", "team.example.com/owner": "payments-consent",
	}
	conditions := []any{}
	for _, kind := range []string{"PodReadyToStartContainers", "Initialized", "Ready", "ContainersReady", "PodScheduled"} {
		conditions = append(conditions, map[string]any{"type": kind, "status": "True", "lastTransitionTime": "2026-01-02T03:04:05Z"})
	}
	volumes := []any{}
	for _, suffix := range []string{"settings", "certificates", "feature-flags", "logging"} {
		volumes = append(volumes,
			map[string]any{"name": "config-" + suffix, "configMap": map[string]any{"name": "payments-consent-service-" + suffix}},
			map[string]any{"name": "secret-" + suffix, "secret": map[string]any{"secretName": "payments-consent-service-" + suffix}})
	}
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name": name, "namespace": "payments", "uid": "3f0c8a52-6d0e-4d53-9d0b-0f6a4a1f7f10", "resourceVersion": "184467440",
			"creationTimestamp": "2026-01-02T03:04:05Z", "labels": labels,
			"annotations": map[string]any{
				"sidecar.istio.io/status":                 strings.Repeat("istio-envoy,istio-data,istio-token;", 60),
				"kubectl.kubernetes.io/default-container": "app",
				"checksum/config":                         strings.Repeat("0123456789abcdef", 4),
				"prometheus.io/path":                      "/stats/prometheus",
			},
			"ownerReferences": []any{map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "payments-consent-service-application-8964dd7d8", "uid": "91b7a5a3-0c7e-4b19-8a53-5c8b7e6f1a11", "controller": true}},
		},
		"spec": map[string]any{
			"nodeName": "ip-10-0-12-34.eu-west-1.compute.internal", "serviceAccountName": "payments-consent-service",
			"containers": containers, "volumes": volumes,
			"initContainers": []any{map[string]any{"name": "istio-init", "image": registry + "proxyv2:1.24.1"}},
		},
		"status": map[string]any{"phase": "Running", "qosClass": "Burstable", "podIP": "10.0.12.99", "conditions": conditions, "containerStatuses": statuses},
	}
}

// listedPodRecords lists one Pod through the same read the inventory sync
// uses.
func listedPodRecords(t *testing.T, pod map[string]any) []kubeindex.Record {
	t.Helper()
	return listedRecords(t, "Pod", "pods", true, pod)
}

// listedRecords lists one core object through the same read the inventory
// sync uses.
func listedRecords(t *testing.T, kind, resource string, namespaced bool, object map[string]any) []kubeindex.Record {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api":
			writeJSON(writer, map[string]any{"versions": []string{"v1"}})
		case "/apis":
			writeJSON(writer, map[string]any{"groups": []any{}})
		case "/api/v1":
			writeJSON(writer, map[string]any{"resources": []any{map[string]any{"name": resource, "kind": kind, "namespaced": namespaced, "verbs": []string{"get", "list"}}}})
		case "/api/v1/" + resource:
			writeJSON(writer, map[string]any{"metadata": map[string]any{}, "items": []any{object}})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	service := newTestService(t, server.URL, Scope{OrgID: "org-a", ClusterID: "cluster-a"})
	records, complete, err := service.loadIndexKind(context.Background(), kind)
	if err != nil || !complete || len(records) != 1 {
		t.Fatalf("records=%d complete=%t err=%v", len(records), complete, err)
	}
	return records
}

// A sidecar-injected Pod whose record is already trimmed to its size cap
// keeps the limits of both containers, and gives up nothing else for them.
func TestPodRecordAtItsSizeCapKeepsEveryContainersLimits(t *testing.T) {
	pod := cappedSidecarPod([]any{
		limitsContainer("app", map[string]any{"cpu": "2", "memory": "2Gi"}),
		limitsContainer("istio-proxy", map[string]any{"cpu": "1500m", "memory": "1Gi"}),
	})
	bare := NewService(nil, Scope{}, 0).projectIndexRecord(ResourceDefinition{Kind: "Pod"}, pod)
	if bare.Summary["references_partial"] != "true" {
		t.Fatal("the fixture does not fill the record to its size cap")
	}
	record := listedPodRecords(t, pod)[0]
	want := []kubeindex.ContainerLimit{
		{Name: "app", CPUMilli: 2000, CPUKnown: true, MemoryByte: 2 << 30, MemoryKnown: true},
		{Name: "istio-proxy", CPUMilli: 1500, CPUKnown: true, MemoryByte: 1 << 30, MemoryKnown: true},
	}
	if !reflect.DeepEqual(record.ContainerLimits, want) || record.ContainerLimitsPartial {
		t.Fatalf("container limits = %+v partial=%t, want %+v", record.ContainerLimits, record.ContainerLimitsPartial, want)
	}
	if !kubeindex.RecordFits(record) {
		t.Fatal("the index refuses the record with its limits")
	}
	record.ContainerLimits = nil
	if !reflect.DeepEqual(record, bare) {
		t.Fatalf("the limits changed the rest of the record:\n%+v\nwant\n%+v", record, bare)
	}
}

// A capped Pod with more containers than a record lists keeps the first
// ones, says the list is partial, and stays bounded in its stored form even
// with the longest names and largest limits.
func TestManyContainerPodAtItsSizeCapStaysBounded(t *testing.T) {
	containers := make([]any, 0, kubeindex.MaxContainerLimits+8)
	for index := range kubeindex.MaxContainerLimits + 8 {
		name := "c" + strconv.Itoa(index) + "-"
		containers = append(containers, limitsContainer(name+strings.Repeat("n", 63-len(name)), map[string]any{"cpu": "9000000000000000", "memory": "9000000000000000000"}))
	}
	record := listedPodRecords(t, cappedSidecarPod(containers))[0]
	if len(record.ContainerLimits) != kubeindex.MaxContainerLimits || !record.ContainerLimitsPartial || !strings.HasPrefix(record.ContainerLimits[0].Name, "c0-") {
		t.Fatalf("kept %d limits partial=%t", len(record.ContainerLimits), record.ContainerLimitsPartial)
	}
	encoded, err := json.Marshal(record.ContainerLimits)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > 6<<10 || !kubeindex.RecordFits(record) {
		t.Fatalf("limits take %d stored bytes, fits=%t", len(encoded), kubeindex.RecordFits(record))
	}
	record.ContainerLimits = append(record.ContainerLimits, kubeindex.ContainerLimit{Name: "extra"})
	if kubeindex.RecordFits(record) {
		t.Fatal("the index accepted more limits than its bound")
	}
}

// A stored record that lost its limits to the size cap is written once more
// with them. Listing the unchanged Pod again writes nothing.
func TestCappedPodIsRewrittenOnceThenLeftAlone(t *testing.T) {
	pod := cappedSidecarPod([]any{
		limitsContainer("app", map[string]any{"cpu": "2", "memory": "2Gi"}),
		limitsContainer("istio-proxy", map[string]any{"cpu": "2", "memory": "1Gi"}),
	})
	sync := inventorySync(t, "Pod")
	older := listedPodRecords(t, pod)
	older[0].ContainerLimits, older[0].ContainerLimitsPartial = nil, true
	_, stored := sync(older, nil)
	written, stored := sync(listedPodRecords(t, pod), stored)
	if written != 1 {
		t.Fatalf("the first sync wrote %d records, want the one that lost its limits", written)
	}
	if written, _ = sync(listedPodRecords(t, pod), stored); written != 0 {
		t.Fatalf("an unchanged Pod was written again: %d records", written)
	}
}

// wideSidecarPod is a Pod of seven containers with long image names and
// sixteen labels, wide enough that its record gives up labels too. version is
// the label its owner put on it.
func wideSidecarPod(ownerKind, version, value string) map[string]any {
	containers := make([]any, 0, 7)
	for index := range 7 {
		containers = append(containers, limitsContainer("payments-worker-"+strconv.Itoa(index), map[string]any{"cpu": "1", "memory": "1Gi"}))
	}
	pod := cappedSidecarPod(containers)
	for _, item := range containers {
		container := item.(map[string]any)
		container["image"] = container["image"].(string) + "@sha256:" + strings.Repeat("0123456789abcdef", 4)
	}
	metadata := pod["metadata"].(map[string]any)
	labels := metadata["labels"].(map[string]any)
	delete(labels, "pod-template-hash")
	labels[version] = value
	labels["team.example.com/cost-center"], labels["zone.example.com/tier"] = "payments-platform-emea", "critical"
	metadata["ownerReferences"].([]any)[0].(map[string]any)["kind"] = ownerKind
	return pod
}

// A Pod record trimmed past its references gives up other labels, and never
// the one that says which version of its workload the Pod runs.
func TestWidePodRecordKeepsItsVersionLabel(t *testing.T) {
	for _, test := range []struct{ owner, label, value string }{
		{"ReplicaSet", "pod-template-hash", "8964dd7d8"},
		{"StatefulSet", "controller-revision-hash", "payments-consent-service-application-6f7c9d8b5"},
		{"DaemonSet", "controller-revision-hash", "6f7c9d8b5"},
	} {
		t.Run(test.owner, func(t *testing.T) {
			pod := wideSidecarPod(test.owner, test.label, test.value)
			if total := len(pod["metadata"].(map[string]any)["labels"].(map[string]any)); total != 16 {
				t.Fatalf("the fixture has %d labels, want 16", total)
			}
			record := listedPodRecords(t, pod)[0]
			if len(record.Labels) >= 16 || record.Summary["labels_partial"] != "true" {
				t.Fatalf("the fixture does not make the record trim labels: kept %d", len(record.Labels))
			}
			if record.Labels[test.label] != test.value {
				t.Fatalf("the record lost %s: %v", test.label, record.Labels)
			}
			// The Service that selects the Pod the way Helm charts do still
			// finds it.
			service := kubeindex.Record{Kind: "Service", UID: "uid-service", Name: "payments", Namespace: record.Namespace, Selector: map[string]string{
				"app.kubernetes.io/name": "payments-consent-service", "app.kubernetes.io/instance": "payments-consent-service"}}
			if edges := kubegraph.Build(kubeindex.Snapshot{Records: []kubeindex.Record{record, service}}, 10).Edges; len(edges) != 1 || edges[0].To != record.UID {
				t.Fatalf("the Service lost its Pod: edges %+v, labels %v", edges, record.Labels)
			}
			if !kubeindex.RecordFits(record) || len(record.ContainerLimits) != 7 || len(record.Owners) != 1 || record.NodeName == "" {
				t.Fatalf("fits=%t limits=%d owners=%d node=%q", kubeindex.RecordFits(record), len(record.ContainerLimits), len(record.Owners), record.NodeName)
			}
		})
	}
}

// However many and however long its labels, a Pod's record stays inside the
// index's bounds and still holds its version labels, also when the fields that
// identify the object take most of the record.
func TestPodWithExtremeLabelsStaysBoundedAndKeepsItsVersion(t *testing.T) {
	longest := strings.Repeat("v", maxLabelValueBytes)
	pod := wideSidecarPod("ReplicaSet", "pod-template-hash", longest)
	metadata := pod["metadata"].(map[string]any)
	labels := metadata["labels"].(map[string]any)
	labels["controller-revision-hash"] = longest
	for index := range 200 {
		prefix := "a" + strconv.Itoa(index) + "."
		labels[prefix+strings.Repeat("e", 253-len(prefix)-64)+"/"+strings.Repeat("k", 63)] = longest
	}
	check := func(what string) kubeindex.Record {
		t.Helper()
		record := listedPodRecords(t, pod)[0]
		if !kubeindex.RecordFits(record) || record.Summary["labels_partial"] != "true" {
			t.Fatalf("%s: fits=%t labels_partial=%q", what, kubeindex.RecordFits(record), record.Summary["labels_partial"])
		}
		if record.Labels["pod-template-hash"] != longest || record.Labels["controller-revision-hash"] != longest {
			t.Fatalf("%s: the record lost a version label", what)
		}
		return record
	}
	check("many long labels")

	metadata["name"] = strings.Repeat("n", 253)
	metadata["namespace"] = strings.Repeat("s", 63)
	owner := metadata["ownerReferences"].([]any)[0].(map[string]any)
	owner["name"], owner["apiVersion"] = strings.Repeat("o", 253), strings.Repeat("g", 253)
	pod["spec"].(map[string]any)["nodeName"] = strings.Repeat("d", 253)
	record := check("the longest identity")
	if len(record.Owners) != 1 || record.NodeName == "" {
		t.Fatalf("the record lost its owner or node: owners=%d node=%q", len(record.Owners), record.NodeName)
	}

	// A value no cluster accepts is not protected, so it cannot push the
	// record past its bounds.
	labels["pod-template-hash"] = strings.Repeat("v", 4096)
	if record := listedPodRecords(t, pod)[0]; !kubeindex.RecordFits(record) || record.Labels["pod-template-hash"] != "" {
		t.Fatalf("an oversized value: fits=%t kept=%d bytes", kubeindex.RecordFits(record), len(record.Labels["pod-template-hash"]))
	}
}

// A record an older build cut short gets its version label back on the next
// sync, and the trimmed result is the same every time, so syncing the
// unchanged Pod again writes nothing.
func TestWidePodIsRewrittenOnceThenLeftAlone(t *testing.T) {
	pod := wideSidecarPod("ReplicaSet", "pod-template-hash", "8964dd7d8")
	sync := inventorySync(t, "Pod")
	older := listedPodRecords(t, pod)
	delete(older[0].Labels, "pod-template-hash")
	_, stored := sync(older, nil)
	written, stored := sync(listedPodRecords(t, pod), stored)
	if written != 1 {
		t.Fatalf("the first sync wrote %d records, want the one that lost its label", written)
	}
	for range 20 {
		if written, stored = sync(listedPodRecords(t, pod), stored); written != 0 {
			t.Fatalf("an unchanged Pod was written again: %d records", written)
		}
	}
}

// inventorySync returns a sync of one kind's listed objects into one index: it reports
// how many records a publish would write over base, and the new row hashes.
func inventorySync(t *testing.T, kind string) func([]kubeindex.Record, map[inventoryRowID]inventoryRowHash) (int, map[inventoryRowID]inventoryRowHash) {
	at := time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)
	index := kubeindex.NewUnbounded()
	return func(records []kubeindex.Record, base map[inventoryRowID]inventoryRowHash) (int, map[inventoryRowID]inventoryRowHash) {
		t.Helper()
		at = at.Add(time.Minute)
		if err := index.Ingest(kind, records, true, at); err != nil {
			t.Fatal(err)
		}
		encoded, err := encodeInventoryGeneration(&inventoryGeneration{View: index.Snapshot()})
		if err != nil {
			t.Fatal(err)
		}
		_, written, removed, _, hashes := inventoryDelta(encoded, base)
		if removed != 0 {
			t.Fatalf("removed %d rows", removed)
		}
		return written, hashes
	}
}

// wideNode is a cloud Node as managed node groups and an autoscaler label it:
// thirty-six labels, more than its record has room for.
func wideNode() map[string]any {
	labels := map[string]any{"topology.kubernetes.io/zone": "eu-west-1a", "topology.kubernetes.io/region": "eu-west-1"}
	for _, key := range []string{
		"alpha.eksctl.io/cluster-name", "alpha.eksctl.io/nodegroup-name", "beta.kubernetes.io/arch", "beta.kubernetes.io/instance-type",
		"beta.kubernetes.io/os", "eks.amazonaws.com/capacityType", "eks.amazonaws.com/nodegroup", "eks.amazonaws.com/nodegroup-image",
		"eks.amazonaws.com/sourceLaunchTemplateId", "eks.amazonaws.com/sourceLaunchTemplateVersion",
		"failure-domain.beta.kubernetes.io/region", "failure-domain.beta.kubernetes.io/zone", "k8s.io/cloud-provider-aws",
		"karpenter.sh/capacity-type", "karpenter.sh/nodepool", "karpenter.sh/initialized", "karpenter.sh/registered",
		"karpenter.k8s.aws/ec2nodeclass", "karpenter.k8s.aws/instance-category", "karpenter.k8s.aws/instance-cpu",
		"karpenter.k8s.aws/instance-cpu-manufacturer", "karpenter.k8s.aws/instance-ebs-bandwidth", "karpenter.k8s.aws/instance-family",
		"karpenter.k8s.aws/instance-generation", "karpenter.k8s.aws/instance-hypervisor", "karpenter.k8s.aws/instance-memory",
		"karpenter.k8s.aws/instance-network-bandwidth", "karpenter.k8s.aws/instance-size", "kubernetes.io/arch", "kubernetes.io/hostname",
		"kubernetes.io/os", "node.kubernetes.io/instance-type", "topology.ebs.csi.aws.com/zone", "topology.k8s.aws/zone-id",
	} {
		labels[key] = "eu-west-1a"
	}
	return map[string]any{
		"apiVersion": "v1", "kind": "Node",
		"metadata": map[string]any{"name": "ip-10-0-12-34.eu-west-1.compute.internal", "uid": "5a1d4c1e-0c55-4f3e-9d53-2f0f4f6f7a01", "resourceVersion": "184467441",
			"creationTimestamp": "2026-01-02T03:04:05Z", "labels": labels},
		"status": map[string]any{"allocatable": map[string]any{"cpu": "15890m", "memory": "62914560Ki"},
			"conditions": []any{map[string]any{"type": "Ready", "status": "True", "reason": "KubeletReady", "lastTransitionTime": "2026-01-02T03:05:05Z"}}},
	}
}

// A Node's record trimmed to its size cap still says which zone the Node is
// in, and stays bounded however many labels the Node has.
func TestWideNodeRecordKeepsItsZone(t *testing.T) {
	node := wideNode()
	labels := node["metadata"].(map[string]any)["labels"].(map[string]any)
	if len(labels) != 36 {
		t.Fatalf("the fixture has %d labels, want 36", len(labels))
	}
	check := func(what string) {
		t.Helper()
		record := listedRecords(t, "Node", "nodes", false, node)[0]
		if len(record.Labels) >= len(labels) || record.Summary["labels_partial"] != "true" {
			t.Fatalf("%s: the fixture does not make the record trim labels: kept %d", what, len(record.Labels))
		}
		if record.Labels["topology.kubernetes.io/zone"] != "eu-west-1a" {
			t.Fatalf("%s: the record lost its zone: %v", what, record.Labels)
		}
		if !kubeindex.RecordFits(record) || !record.NodeReady || record.Summary["allocatable_cpu"] == "" || record.Summary["allocatable_memory"] == "" {
			t.Fatalf("%s: fits=%t ready=%t summary=%v", what, kubeindex.RecordFits(record), record.NodeReady, record.Summary)
		}
	}
	check("a managed node")
	for index := range 200 {
		prefix := "a" + strconv.Itoa(index) + "."
		labels[prefix+strings.Repeat("e", 189-len(prefix))+"/"+strings.Repeat("k", 63)] = strings.Repeat("v", maxLabelValueBytes)
	}
	check("many long labels")
}

// A Node record an older build cut short gets its zone back on the next sync,
// and syncing the unchanged Node again writes nothing.
func TestWideNodeIsRewrittenOnceThenLeftAlone(t *testing.T) {
	node := wideNode()
	sync := inventorySync(t, "Node")
	older := listedRecords(t, "Node", "nodes", false, node)
	delete(older[0].Labels, "topology.kubernetes.io/zone")
	_, stored := sync(older, nil)
	written, stored := sync(listedRecords(t, "Node", "nodes", false, node), stored)
	if written != 1 {
		t.Fatalf("the first sync wrote %d records, want the one that lost its zone", written)
	}
	for range 20 {
		if written, stored = sync(listedRecords(t, "Node", "nodes", false, node), stored); written != 0 {
			t.Fatalf("an unchanged Node was written again: %d records", written)
		}
	}
}
