package k8s

import (
	"context"
	"encoding/json"
	"errors"
	_ "github.com/VersusControl/versus-incident/pkg/storage/sqlitedriver"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	aitools "github.com/VersusControl/versus-incident/pkg/agent/ai/tools"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	kubebreaks "github.com/VersusControl/versus-incident/pkg/kubernetes/breaks"
	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubegraph "github.com/VersusControl/versus-incident/pkg/kubernetes/graph"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakekube"
)

func TestRegistryToolsFilterEnumsAndPreserveClusterScope(t *testing.T) {
	provider := storage.NewMemory()
	entries := []kubernetes.ClusterEntry{}
	now := time.Now().UTC()
	for _, id := range []string{"one", "denied"} {
		scope := kubernetes.Scope{OrgID: "licensed", ClusterID: id, CredentialID: "credential-" + id}
		service := kubernetes.NewService(nil, scope, 0)
		service.SetChangeStorage(provider)
		entries = append(entries, kubernetes.ClusterEntry{Info: kubernetes.ClusterInfo{ID: id}, Service: service})
		store := kubechanges.NewStore(provider, kubeindex.Scope{OrgID: scope.OrgID, ClusterID: scope.ClusterID, CredentialID: scope.CredentialID})
		if err := store.Append([]kubechanges.Change{{ID: "change-" + id, Cluster: id, Kind: "Deployment", Name: "workload-" + id, Namespace: "shop", Type: kubechanges.Created, At: now}}, now); err != nil {
			t.Fatal(err)
		}
	}
	registry := kubernetes.NewClusterRegistry(true, entries)
	ctx := tenancy.WithOrgScope(core.WithCallerAuthorization(context.Background(), core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}, Clusters: &core.ClusterScope{IDs: []string{"one"}}}), tenancy.NewOrgScope("licensed"))
	tools := FilterAuthorized(ctx, NewForRegistry(registry))
	for _, candidate := range tools {
		encoded, _ := json.Marshal(candidate.ArgsSchema())
		if strings.Contains(string(encoded), "denied") || !strings.Contains(string(encoded), `"enum":["one"]`) {
			t.Fatalf("unfiltered schema: %s", encoded)
		}
		if candidate.Name() != "get_k8s_changes" {
			continue
		}
		missing, err := candidate.Invoke(ctx, nil)
		if err != nil || missing.IsAvailable() {
			t.Fatalf("missing cluster available: %#v %v", missing, err)
		}
		result, err := candidate.Invoke(ctx, json.RawMessage(`{"cluster":"one"}`))
		if err != nil || !result.Found {
			t.Fatalf("result: %#v %v", result, err)
		}
		body, _ := json.Marshal(result.Data)
		if !strings.Contains(string(body), "workload-one") || !strings.Contains(string(body), "cluster=one") || strings.Contains(string(body), "denied") || strings.Contains(string(body), "licensed") {
			t.Fatalf("scoped result: %s", body)
		}
		denied, err := candidate.Invoke(ctx, json.RawMessage(`{"cluster":"denied"}`))
		if err != nil || denied.IsAvailable() {
			t.Fatal("denied invocation available")
		}
	}
	empty := core.WithCallerAuthorization(ctx, core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}, Clusters: &core.ClusterScope{}})
	if len(FilterAuthorized(empty, NewForRegistry(registry))) != 0 {
		t.Fatal("explicit empty scope exposed tools")
	}
	for _, candidate := range New(entries[0].Service) {
		if _, present := candidate.ArgsSchema()["properties"].(map[string]any)["cluster"]; present {
			t.Fatal("single schema changed")
		}
	}
}

func TestListK8sIssuesBrokenView(t *testing.T) {
	fixture, err := fakekube.NewServer(fakekube.Config{Scenario: "bad-rollout"})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(fixture)
	defer upstream.Close()
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: upstream.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{OrgID: "default", ClusterID: "cluster"}, 0)
	service.SetChangeStorage(storage.NewMemory())
	// The registry is built before capture starts, as at boot: it wires the
	// service the capture worker then reads.
	registry := kubernetes.NewServiceRegistry(service)
	warmToolInventory(t, service)
	ctx := core.WithCallerAuthorization(t.Context(), core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}})
	for _, tool := range NewForRegistry(registry) {
		if tool.Name() != "list_k8s_issues" {
			continue
		}
		result, err := tool.Invoke(ctx, json.RawMessage(`{"broken":true}`))
		if err != nil || !result.Found {
			t.Fatalf("broken tool: %+v %v", result, err)
		}
		encoded, _ := json.Marshal(result.Data)
		if len(encoded) > 6<<10 || strings.Contains(string(encoded), `"source"`) || strings.Contains(string(encoded), "CANARY") || !strings.Contains(string(encoded), `"image_changed"`) || !strings.Contains(string(encoded), `"history"`) {
			t.Fatalf("bounded broken view: %s", encoded)
		}
		return
	}
	t.Fatal("issue tool missing")
}

func TestListK8sIssuesCrashEvidence(t *testing.T) {
	fixture, err := fakekube.NewServer(fakekube.Config{Scenario: "crash-evidence"})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(fixture)
	defer upstream.Close()
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: upstream.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{OrgID: "default", ClusterID: "cluster"}, 0)
	service.SetChangeStorage(storage.NewMemory())
	warmToolInventory(t, service)
	ctx := core.WithCallerAuthorization(t.Context(), core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}})
	for _, tool := range New(service) {
		if tool.Name() != "list_k8s_issues" {
			continue
		}
		if !strings.Contains(tool.Description(), "lifetime") || !strings.Contains(tool.Description(), "exit_hint") || !strings.Contains(tool.Description(), "pod.unschedulable") {
			t.Fatal("tool semantics missing")
		}
		for namespace, reason := range map[string]string{"config": "CreateContainerConfigError", "sched": "Unschedulable", "evict": "Evicted", "batch": "BackoffLimitExceeded", "probe": "Unhealthy", "nodes": "MemoryPressure"} {
			args, _ := json.Marshal(map[string]any{"broken": true, "namespace": namespace})
			result, err := tool.Invoke(ctx, args)
			if err != nil || result == nil || !result.Found {
				t.Fatalf("%s tool result: %+v %v", namespace, result, err)
			}
			encoded, err := json.Marshal(result.Data)
			if err != nil || len(encoded) > 6<<10 || strings.Contains(string(encoded), "CANARY_") || !strings.Contains(string(encoded), reason) {
				t.Fatalf("%s evidence lost: %s %v", namespace, encoded, err)
			}
		}
		return
	}
	t.Fatal("issue tool missing")
}

// Warm the producer explicitly; tool invocations only consume published inventory.
func warmToolInventory(t *testing.T, service *kubernetes.Service) {
	t.Helper()
	service.StartCapture(t.Context())
	t.Cleanup(service.StopCapture)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		overview, err := service.Overview(ctx)
		if errors.Is(err, kubernetes.ErrInventoryNotReady) {
			// The warming answer while stored data waits for its check is
			// progress, not a failure: wait for the next poll.
			select {
			case <-ctx.Done():
				t.Fatalf("background inventory did not become ready: %v", err)
			case <-ticker.C:
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		capture := service.CaptureStatus()
		// Warm means the full inventory, not just the core generation.
		if overview.Sync.State == "ready" && overview.Sync.PendingKinds == 0 && (capture.Mode != "continuous" || capture.LastCycleAt != nil) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("background inventory did not become ready: %+v", overview.Sync)
		case <-ticker.C:
		}
	}
}

func TestNewReturnsSpecCatalogReadOnlyToolsAndAuthorizationFailsClosed(t *testing.T) {
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: "http://127.0.0.1", AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	tools := New(kubernetes.NewService(client, kubernetes.Scope{ClusterID: "test"}, 0))
	if len(tools) != len(toolNames) {
		t.Fatalf("tools = %d, want %d", len(tools), len(toolNames))
	}
	for index, tool := range tools {
		if tool.Name() != toolNames[index] || tool.Description() == "" || tool.ArgsSchema()["type"] != "object" {
			t.Errorf("tool %d = %s", index, tool.Name())
		}
		result, err := tool.Invoke(context.Background(), nil)
		if err != nil || result.IsAvailable() || result.Reason != "infrastructure:view permission is required" {
			t.Errorf("unauthorized %s = %#v, %v", tool.Name(), result, err)
		}
	}
}

func TestGetKubernetesChangesToolUsesSharedBoundedServicePage(t *testing.T) {
	provider := storage.NewMemory()
	scope := kubeindex.Scope{OrgID: "org-a", ClusterID: "cluster-a", CredentialID: "cred-a"}
	now := time.Now().UTC()
	store := kubechanges.NewStore(provider, scope)
	if err := store.Append([]kubechanges.Change{{ID: "change-a", Cluster: "cluster-a", Kind: "Deployment", Namespace: "shop", Name: "checkout", UID: "uid-a", Type: kubechanges.ImageChanged, At: now}}, now); err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(nil, kubernetes.Scope{OrgID: scope.OrgID, ClusterID: scope.ClusterID, CredentialID: scope.CredentialID}, 0)
	service.SetChangeStorage(provider)
	var changeTool core.Tool
	for _, candidate := range New(service) {
		if candidate.Name() == "get_k8s_changes" {
			changeTool = candidate
		}
	}
	if changeTool == nil {
		t.Fatal("get_k8s_changes is not registered")
	}
	ctx := core.WithCallerAuthorization(context.Background(), core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}})
	result, err := changeTool.Invoke(ctx, json.RawMessage(`{"since_minutes":60,"limit":10}`))
	encoded, _ := json.Marshal(result.Data)
	if err != nil || result == nil || !result.Found || len(encoded) > 6<<10 {
		t.Fatalf("change tool result=%#v bytes=%d err=%v", result, len(encoded), err)
	}
	if _, err := changeTool.Invoke(ctx, json.RawMessage(`{"since_minutes":1441}`)); err == nil {
		t.Fatal("out-of-range change window was accepted")
	}
}

func TestListRolloutsToolUsesSharedBoundedServicePage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api":
			writeToolJSON(writer, map[string]any{"versions": []string{"v1"}})
		case "/apis":
			writeToolJSON(writer, map[string]any{"groups": []any{map[string]any{"name": "argoproj.io", "versions": []any{map[string]any{"groupVersion": "argoproj.io/v1alpha1", "version": "v1alpha1"}}, "preferredVersion": map[string]any{"groupVersion": "argoproj.io/v1alpha1", "version": "v1alpha1"}}}})
		case "/api/v1":
			writeToolJSON(writer, map[string]any{"resources": []any{}})
		case "/apis/argoproj.io/v1alpha1":
			writeToolJSON(writer, map[string]any{"resources": []any{map[string]any{"name": "rollouts", "kind": "Rollout", "namespaced": true, "verbs": []string{"get", "list"}}}})
		case "/apis/argoproj.io/v1alpha1/namespaces/shop/rollouts":
			writeToolJSON(writer, map[string]any{"items": []any{map[string]any{
				"apiVersion": "argoproj.io/v1alpha1", "kind": "Rollout",
				"metadata": map[string]any{"name": "checkout", "namespace": "shop"},
				"status":   map[string]any{"phase": "Progressing", "currentStepIndex": 1},
			}}})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: server.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{ClusterID: "cluster-a"}, 0)
	var candidate core.Tool
	for _, tool := range New(service) {
		if tool.Name() == "list_rollouts" {
			candidate = tool
		}
	}
	if candidate == nil {
		t.Fatal("list_rollouts is not registered")
	}
	ctx := core.WithCallerAuthorization(context.Background(), core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}})
	result, err := candidate.Invoke(ctx, json.RawMessage(`{"namespace":"shop","limit":2}`))
	encoded, _ := json.Marshal(result.Data)
	if err != nil || result == nil || !result.Found || len(encoded) > 6<<10 || result.Data["available"] != true {
		t.Fatalf("rollout tool result=%#v bytes=%d err=%v", result, len(encoded), err)
	}
}

func TestAllToolsConsumeTheExactSharedScopedService(t *testing.T) {
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: "http://127.0.0.1", AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{OrgID: "org-a", ClusterID: "cluster-a", CredentialID: "credential-a"}, 0)
	tools := New(service)
	if len(tools) != len(toolNames) {
		t.Fatalf("tools = %d", len(tools))
	}
	for _, candidate := range tools {
		implementation, ok := candidate.(*tool)
		if !ok || implementation.service != service {
			t.Fatalf("tool %T does not consume the shared service", candidate)
		}
	}
}

func TestSpecMatchesKubernetesCatalogAndToolsetOrder(t *testing.T) {
	want := make([]string, len(specs))
	for index, spec := range specs {
		want[index] = spec.Name
	}
	var catalogNames []string
	for _, metadata := range aitools.Catalog() {
		if metadata.Group == aitools.GroupK8s && metadata.Name != "propose_action" {
			catalogNames = append(catalogNames, metadata.Name)
		}
	}
	if !equalStrings(catalogNames, want) {
		t.Fatalf("Kubernetes catalog = %v, want %v", catalogNames, want)
	}
	for _, toolset := range aitools.Toolsets() {
		if toolset.ID == "kubernetes" {
			if !equalStrings(toolset.ToolNames, want) {
				t.Fatalf("Kubernetes toolset = %v, want %v", toolset.ToolNames, want)
			}
			return
		}
	}
	t.Fatal("Kubernetes toolset is missing")
}

func TestCrashEvidenceModelBudgetsKeepRoot(t *testing.T) {
	now := time.Now().UTC()
	evidence := &kubebreaks.Evidence{Warnings: 16, Restarts: 2147483647, From: now, To: now}
	for range 16 {
		evidence.Terminations = append(evidence.Terminations, kubebreaks.Termination{Reason: strings.Repeat("A", 64), ExitCode: 137, ExitHint: "SIGKILL", Restarts: 2147483647, Count: 50000, Last: now})
		evidence.Waiting = append(evidence.Waiting, kubebreaks.WaitingCount{Reason: strings.Repeat("B", 64), Count: 50000})
		evidence.PodReasons = append(evidence.PodReasons, kubebreaks.ReasonCount{Reason: strings.Repeat("C", 64), Count: 50000})
		evidence.Nodes = append(evidence.Nodes, kubebreaks.ReasonCount{Reason: "MemoryPressure", Count: 50000})
		evidence.WarningReasons = append(evidence.WarningReasons, kubebreaks.ReasonCount{Reason: "Unhealthy", Count: 1})
	}
	issue := kubernetes.Issue{Root: kubernetes.ObjectRef{Kind: "Deployment", Namespace: "shop", Name: "api", UID: "root"}, Rule: "pod.crash_loop", Broken: true, Evidence: evidence}
	views := map[string]map[string]any{
		"issues":   compactIssues(kubernetes.IssuePage{Items: []kubernetes.Issue{issue}}, kubernetes.Scope{ClusterID: "cluster"}, ""),
		"diagnose": compactDiagnosis(kubernetes.Diagnosis{Break: &issue}, kubernetes.Scope{ClusterID: "cluster"}),
	}
	for name, view := range views {
		encoded, err := json.Marshal(view)
		if err != nil || len(encoded) > 6<<10 || !strings.Contains(string(encoded), `"uid":"root"`) || !strings.Contains(string(encoded), `"partial":true`) {
			t.Fatalf("%s root dropped or oversized: %d %s %v", name, len(encoded), encoded, err)
		}
		var decoded struct {
			Items []struct {
				Evidence kubebreaks.Evidence `json:"evidence"`
			} `json:"items"`
			Break struct {
				Evidence kubebreaks.Evidence `json:"evidence"`
			} `json:"break"`
		}
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatal(err)
		}
		trimmed := decoded.Break.Evidence
		if name == "issues" {
			if len(decoded.Items) != 1 {
				t.Fatal("lost issue")
			}
			trimmed = decoded.Items[0].Evidence
		}
		total := 0
		for _, bucket := range trimmed.WarningReasons {
			total += bucket.Count
		}
		if total != trimmed.Warnings || trimmed.Restarts != evidence.Restarts {
			t.Fatal("model trim changed totals")
		}
	}
	if evidence.Partial || len(evidence.WarningReasons) != 16 || len(evidence.Nodes) != 16 || len(evidence.Terminations) != 16 {
		t.Fatal("model trim mutated shared issue")
	}
}

func TestKubernetesModelViewsStayWithinBudget(t *testing.T) {
	longName := strings.Repeat("x", 253)
	issues := make([]kubernetes.Issue, 50)
	items := make([]kubernetes.TopItem, 50)
	releases := make([]kubernetes.HelmRelease, 50)
	events := make([]kubernetes.ProjectedResource, 20)
	for index := range issues {
		issues[index] = kubernetes.Issue{Root: kubernetes.ObjectRef{Kind: "Deployment", Namespace: "checkout", Name: longName}, Rule: "workload.unavailable", Severity: "warning", Count: index + 1, Examples: []kubernetes.ObjectRef{{Kind: "Pod", Name: longName}}}
		items[index] = kubernetes.TopItem{ResourceUsage: kubernetes.ResourceUsage{Kind: "PodMetrics", Namespace: "checkout", Name: longName, CPU: "1/2", Memory: "1048576"}}
		releases[index] = kubernetes.HelmRelease{Namespace: "checkout", Name: longName, Current: kubernetes.HelmRevision{Revision: 20, Status: "failed"}, History: makeHelmHistory(), Health: "warning"}
		if index < len(events) {
			events[index] = kubernetes.ProjectedResource{Name: longName, Summary: map[string]any{"reason": "BackOff", "count": float64(index + 1)}}
		}
	}
	for name, data := range map[string]any{
		"issues": compactIssues(kubernetes.IssuePage{Items: issues, Totals: map[string]int{"warning": 50}, Truncated: true, Sync: kubernetes.SyncStatus{State: "direct", Partial: true}}, kubernetes.Scope{ClusterID: "cluster-a"}, ""),
		"graph":  compactGraph(kubegraph.Graph{Nodes: makeGraphNodes(50, longName), Edges: []kubegraph.Edge{{From: "node-0", To: "node-1", Type: kubegraph.Exposes}}, Omitted: map[string]int{"Pod": 20}, Sync: kubegraph.SyncStatus{State: "partial", Partial: true}}, kubernetes.Scope{ClusterID: "cluster-a"}),
		"top":    compactTop(kubernetes.TopPage{Items: items, Total: 50, Truncated: true, Availability: "available", Fresh: true}, kubernetes.Scope{ClusterID: "cluster-a"}),
		"gitops": compactGitOpsApps(kubernetes.GitOpsAppPage{Items: makeGitOpsApps(50, longName), Available: true}, kubernetes.Scope{ClusterID: "cluster-a"}, ""),
		"helm":   compactHelmReleases(releases, kubernetes.Scope{ClusterID: "cluster-a"}),
		"diagnosis": compactDiagnosis(kubernetes.Diagnosis{
			Workload:      kubernetes.WorkloadDetail{Kind: "Deployment", Namespace: "checkout", Name: longName, Pods: make([]kubernetes.WorkloadPod, 30)},
			WarningEvents: events, WorstPodLogs: &kubernetes.PodLogs{Pod: longName, Text: strings.Repeat("error: "+longName+"\n", 100)},
			Omitted: []string{"health_findings"}, Sync: kubernetes.SyncStatus{State: "direct", Partial: true},
		}, kubernetes.Scope{ClusterID: "cluster-a"}),
	} {
		encoded, err := json.Marshal(data)
		if err != nil || len(encoded) > 6<<10 {
			t.Errorf("%s model view has %d bytes, err=%v", name, len(encoded), err)
		}
	}
}

func TestEveryToolModelViewStaysWithinBudget(t *testing.T) {
	items := make([]any, 40)
	for index := range items {
		items[index] = map[string]any{
			"kind": "Pod", "namespace": "shop", "name": "checkout-" + strconv.Itoa(index),
			"summary": strings.Repeat("projected field ", 100),
		}
	}
	for _, name := range toolNames {
		view := compactModelView(map[string]any{
			"items": items, "events": items, "message": strings.Repeat("bounded detail ", 800), "continue": "page-2",
		}, arguments{Kind: "Deployment", Namespace: "shop", Name: "checkout", ResourceID: "apps~v1~deployments"}, kubernetes.Scope{ClusterID: "cluster-a"})
		encoded, err := json.Marshal(view)
		if err != nil || len(encoded) > 6<<10 {
			t.Errorf("%s model view bytes=%d err=%v", name, len(encoded), err)
		}
		if view["sync"] == nil || view["truncated"] != true || view["next"] == nil {
			t.Errorf("%s model view lacks sync/truncation metadata: %+v", name, view)
		}
	}
	view := compactModelView(map[string]any{"kind": "Deployment", "namespace": "shop", "name": "checkout"}, arguments{Kind: "Deployment", Namespace: "shop", Name: "checkout"}, kubernetes.Scope{ClusterID: "cluster-a"})
	if view["ref"] != "k8s://cluster-a/shop/Deployment/checkout" || view["links"] == nil {
		t.Fatalf("resource model view lacks citation links: %+v", view)
	}
}

func TestGetKubernetesNeighborhoodToolUsesSharedIndex(t *testing.T) {
	scope := kubernetes.Scope{OrgID: "org-a", ClusterID: "cluster-a", CredentialID: "cred-a"}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api":
			writeToolJSON(writer, map[string]any{"versions": []string{"v1"}})
		case "/apis":
			writeToolJSON(writer, map[string]any{"groups": []any{}})
		case "/api/v1":
			writeToolJSON(writer, map[string]any{"resources": []any{
				map[string]any{"name": "pods", "kind": "Pod", "namespaced": true, "verbs": []string{"get", "list"}},
				map[string]any{"name": "services", "kind": "Service", "namespaced": true, "verbs": []string{"get", "list"}},
			}})
		case "/api/v1/services":
			writeToolJSON(writer, map[string]any{"items": []any{map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"uid": "service", "namespace": "shop", "name": "checkout"}, "spec": map[string]any{"selector": map[string]any{"app": "checkout"}}}}})
		case "/api/v1/pods":
			pod := map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"uid": "pod", "namespace": "shop", "name": "checkout-1", "labels": map[string]any{"app": "checkout"}}, "status": map[string]any{"phase": "Running"}}
			writeToolJSON(writer, map[string]any{"items": []any{pod}})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: server.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, scope, time.Minute)
	if _, _, err := service.IndexSnapshot(context.Background(), "Service", "Pod"); err != nil {
		t.Fatal(err)
	}
	var candidate core.Tool
	for _, tool := range New(service) {
		if tool.Name() == "get_k8s_neighborhood" {
			candidate = tool
		}
	}
	if candidate == nil {
		t.Fatal("get_k8s_neighborhood was not registered")
	}
	ctx := core.WithCallerAuthorization(context.Background(), core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}})
	result, err := candidate.Invoke(ctx, json.RawMessage(`{"mode":"namespace","namespace":"shop","max_nodes":50,"include_traffic":true}`))
	var nodes []any
	if result != nil {
		nodes, _ = result.Data["nodes"].([]any)
	}
	if err != nil || result == nil || !result.Found || len(nodes) != 2 {
		t.Fatalf("neighborhood result=%#v err=%v", result, err)
	}
	traffic, ok := result.Data["traffic"].(map[string]any)
	if !ok || traffic["available"] != false || traffic["reason"] == "" {
		t.Fatalf("missing-source traffic view=%#v", result.Data["traffic"])
	}
	if _, err := candidate.Invoke(ctx, json.RawMessage(`{"mode":"namespace"}`)); err == nil {
		t.Fatal("namespace mode accepted a missing namespace")
	}
}

func makeGraphNodes(count int, name string) []kubegraph.Node {
	nodes := make([]kubegraph.Node, count)
	for index := range nodes {
		nodes[index] = kubegraph.Node{ID: "node-" + strconv.Itoa(index), Kind: "Pod", Namespace: "shop", Name: name, Group: "shop"}
	}
	return nodes
}

func writeToolJSON(writer http.ResponseWriter, value any) {
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(value)
}

func makeHelmHistory() []kubernetes.HelmRevision {
	history := make([]kubernetes.HelmRevision, 20)
	for index := range history {
		history[index] = kubernetes.HelmRevision{Revision: 20 - index, Status: "failed"}
	}
	return history
}

func makeGitOpsApps(count int, name string) []kubernetes.GitOpsApp {
	apps := make([]kubernetes.GitOpsApp, count)
	for index := range apps {
		apps[index] = kubernetes.GitOpsApp{Tool: "argocd", Kind: "Application", Namespace: "checkout", Name: name, Sync: "OutOfSync", Health: "Degraded", Message: name, Source: "https://example.test/" + name}
	}
	return apps
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func TestAuthorizedContextCarriesInfrastructureView(t *testing.T) {
	ctx := core.WithCallerAuthorization(context.Background(), core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}})
	if !core.CallerAuthorized(ctx, core.PermissionInfrastructureView) {
		t.Fatal("permission missing")
	}
}

func TestFilterAuthorizedOmitsKubernetesForBackgroundCaller(t *testing.T) {
	client, _ := kubernetes.NewClient(kubernetes.Config{Endpoint: "http://127.0.0.1", AllowLoopbackHTTP: true})
	tools := New(kubernetes.NewService(client, kubernetes.Scope{ClusterID: "test"}, 0))
	if got := FilterAuthorized(context.Background(), tools); len(got) != 0 {
		t.Fatalf("background tools = %d", len(got))
	}
	ctx := core.WithCallerAuthorization(context.Background(), core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}})
	if got := FilterAuthorized(ctx, tools); len(got) != len(toolNames) {
		t.Fatalf("authorized tools = %d, want %d", len(got), len(toolNames))
	}
}

func TestDirectToolOutcomesDistinguishForbiddenUnavailableEmptyAndBackendError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api":
			_ = json.NewEncoder(writer).Encode(map[string]any{"versions": []string{"v1"}})
		case "/apis":
			_ = json.NewEncoder(writer).Encode(map[string]any{"groups": []any{}})
		case "/api/v1":
			_ = json.NewEncoder(writer).Encode(map[string]any{"resources": []any{map[string]any{"name": "pods", "kind": "Pod", "namespaced": true, "verbs": []string{"get", "list"}}}})
		case "/api/v1/namespaces/default/pods/denied":
			http.Error(writer, "hidden status", http.StatusForbidden)
		case "/api/v1/namespaces/default/pods/missing":
			http.NotFound(writer, request)
		case "/api/v1/namespaces/default/pods/broken":
			http.Error(writer, "backend", http.StatusInternalServerError)
		case "/api/v1/namespaces/default/pods":
			_ = json.NewEncoder(writer).Encode(map[string]any{"items": []any{}})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: server.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	tools := New(kubernetes.NewService(client, kubernetes.Scope{ClusterID: "test"}, 0))
	authorized := core.WithCallerAuthorization(context.Background(), core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}})
	resourceTool := tools[3]
	for _, test := range []struct {
		name   string
		status string
	}{
		{"denied", "forbidden"}, {"missing", "unavailable"},
	} {
		result, invokeErr := resourceTool.Invoke(authorized, json.RawMessage(`{"resource_id":"core~v1~pods","namespace":"default","name":"`+test.name+`"}`))
		if invokeErr != nil || result == nil || !result.IsAvailable() || result.Found || result.Data["status"] != test.status {
			t.Errorf("%s result=%#v err=%v", test.name, result, invokeErr)
		}
	}
	empty, err := tools[2].Invoke(authorized, json.RawMessage(`{"resource_id":"core~v1~pods","namespace":"default"}`))
	if err != nil || empty == nil || empty.Found || empty.Data["status"] != nil {
		t.Fatalf("empty result=%#v err=%v", empty, err)
	}
	if result, err := resourceTool.Invoke(authorized, json.RawMessage(`{"resource_id":"core~v1~pods","namespace":"default","name":"broken"}`)); err == nil || result != nil {
		t.Fatalf("backend result=%#v err=%v", result, err)
	}
}

func TestNamespacedReadSchemaAndRuntimeReturnInvalidArguments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api":
			_ = json.NewEncoder(writer).Encode(map[string]any{"versions": []string{"v1"}})
		case "/apis":
			_ = json.NewEncoder(writer).Encode(map[string]any{"groups": []any{}})
		case "/api/v1":
			_ = json.NewEncoder(writer).Encode(map[string]any{"resources": []any{map[string]any{"name": "pods", "kind": "Pod", "namespaced": true, "verbs": []string{"get", "list"}}}})
		default:
			t.Fatalf("missing namespace reached cluster path %s", request.URL.Path)
		}
	}))
	defer server.Close()
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: server.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	tools := New(kubernetes.NewService(client, kubernetes.Scope{ClusterID: "test"}, 0))
	authorized := core.WithCallerAuthorization(context.Background(), core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}})
	for _, index := range []int{3, 5} {
		result, invokeErr := tools[index].Invoke(authorized, json.RawMessage(`{"resource_id":"core~v1~pods","kind":"Pod","name":"api"}`))
		var toolErr *core.ToolError
		if result != nil || !errors.As(invokeErr, &toolErr) || toolErr.Code != core.ToolErrorInvalidArguments || toolErr.Message != "invalid Kubernetes tool arguments" {
			t.Errorf("%s result=%#v error=%#v", tools[index].Name(), result, invokeErr)
		}
	}
	workloadRequired, _ := tools[5].ArgsSchema()["required"].([]string)
	if !contains(workloadRequired, "namespace") {
		t.Fatalf("get_workload required = %v", workloadRequired)
	}
	properties := tools[3].ArgsSchema()["properties"].(map[string]any)
	namespace := properties["namespace"].(map[string]any)
	if namespace["description"] != "Required when the discovered resource is namespaced." {
		t.Fatalf("namespace schema = %#v", namespace)
	}
}

func TestPodLogsSchemaAllowsDefaultContainer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Query().Get("container") == "" {
			http.Error(writer, "a container name must be specified", http.StatusBadRequest)
			return
		}
		_, _ = writer.Write([]byte("sidecar log"))
	}))
	defer server.Close()
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: server.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	logTool := New(kubernetes.NewService(client, kubernetes.Scope{ClusterID: "test"}, 0))[7]
	required, _ := logTool.ArgsSchema()["required"].([]string)
	if contains(required, "container") || !contains(required, "namespace") || !contains(required, "name") {
		t.Fatalf("get_pod_logs required = %v", required)
	}
	properties := logTool.ArgsSchema()["properties"].(map[string]any)
	container := properties["container"].(map[string]any)
	if container["description"] != "Optional for single-container pods; required for multi-container pods." {
		t.Fatalf("container schema = %#v", container)
	}
	authorized := core.WithCallerAuthorization(context.Background(), core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}})
	result, invokeErr := logTool.Invoke(authorized, json.RawMessage(`{"namespace":"default","name":"multi"}`))
	var toolErr *core.ToolError
	if result != nil || !errors.As(invokeErr, &toolErr) || toolErr.Code != core.ToolErrorInvalidArguments {
		t.Fatalf("multi-container result=%#v error=%#v", result, invokeErr)
	}
	result, invokeErr = logTool.Invoke(authorized, json.RawMessage(`{"namespace":"default","name":"multi","container":"sidecar"}`))
	if invokeErr != nil || result == nil || !result.Found {
		t.Fatalf("explicit container result=%#v error=%#v", result, invokeErr)
	}
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// The assistant's Changes view shows at most a dozen changes of a page. When it
// shows fewer than the page holds, its next cursor must be one saved history
// accepts: the page's own continuation after the last shown change, never a
// bare number, which history refuses.
func TestChangesModelViewNeverInventsAnOffsetCursor(t *testing.T) {
	items := make([]kubernetes.Change, 20)
	for index := range items {
		items[index] = kubernetes.Change{ID: "change-" + strconv.Itoa(index), Kind: "Deployment", Namespace: "shop", Name: "checkout", At: time.Now().UTC()}
	}
	for _, cursor := range []string{"", "opaque-cursor"} {
		view := compactChanges(kubernetes.ChangePage{Items: items, Next: "page-next"}, kubernetes.Scope{ClusterID: "cluster-a"}, cursor)
		next, _ := view["next"].(string)
		if _, err := strconv.Atoi(next); err == nil {
			t.Fatalf("a trimmed Changes view invented the offset cursor %q", next)
		}
		if next == "page-next" {
			t.Fatal("a trimmed Changes view resumed after the whole page and skipped the changes it did not show")
		}
		if view["truncated"] != true {
			t.Fatal("a trimmed Changes view did not say it was truncated")
		}
	}
	whole := compactChanges(kubernetes.ChangePage{Items: items[:3], Next: "page-next"}, kubernetes.Scope{ClusterID: "cluster-a"}, "")
	if whole["next"] != "page-next" {
		t.Fatalf("a Changes view that showed the whole page gave next=%v, want the page's own cursor", whole["next"])
	}
}

// When the Helm metadata read stops early the page is marked truncated, but
// the last page of the list offers no cursor: a cursor there would point at
// the end of the list and lead the assistant back to the same empty page.
func TestHelmReleasesViewEndsOnTheLastPageWhenMetadataIsIncomplete(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api":
			writeToolJSON(writer, map[string]any{"versions": []string{"v1"}})
		case "/apis":
			writeToolJSON(writer, map[string]any{"groups": []any{}})
		case "/api/v1":
			writeToolJSON(writer, map[string]any{"resources": []any{map[string]any{"name": "secrets", "kind": "Secret", "namespaced": true, "verbs": []string{"get", "list"}}}})
		case "/api/v1/namespaces/ops/secrets":
			// The same continue token on every page stops the read early.
			writeToolJSON(writer, map[string]any{"metadata": map[string]any{"continue": "same-token"}, "items": []any{
				map[string]any{"metadata": map[string]any{"name": "sh.helm.release.v1.checkout.v1", "namespace": "ops", "labels": map[string]string{"owner": "helm", "name": "checkout", "version": "1", "status": "deployed"}}},
				map[string]any{"metadata": map[string]any{"name": "sh.helm.release.v1.api.v1", "namespace": "ops", "labels": map[string]string{"owner": "helm", "name": "api", "version": "1", "status": "deployed"}}},
			}})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: server.URL, AllowLoopbackHTTP: true, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{ClusterID: "cluster-a"}, time.Minute)
	scope := kubernetes.Scope{ClusterID: "cluster-a"}
	whole, err := service.Releases(context.Background(), kubernetes.HelmReleaseOptions{Namespace: "ops", Limit: 10})
	if err != nil || len(whole.Items) != 2 || whole.Next != "" || !whole.Truncated {
		t.Fatalf("incomplete release list: items=%d next=%q truncated=%v err=%v", len(whole.Items), whole.Next, whole.Truncated, err)
	}
	view := compactHelmReleasePage(whole, scope, "")
	if next, exists := view["next"]; exists {
		t.Fatalf("the last page offered next=%v", next)
	}
	if view["truncated"] != true {
		t.Fatal("an incomplete release list was not reported as truncated")
	}
	first, err := service.Releases(context.Background(), kubernetes.HelmReleaseOptions{Namespace: "ops", Limit: 1})
	if err != nil || first.Next == "" {
		t.Fatalf("release page 1: next=%q err=%v", first.Next, err)
	}
	cursor, _ := compactHelmReleasePage(first, scope, "")["next"].(string)
	if cursor == "" {
		t.Fatal("page 1 of 2 offered no cursor")
	}
	last, err := service.Releases(context.Background(), kubernetes.HelmReleaseOptions{Namespace: "ops", Limit: 1, Cursor: cursor})
	if err != nil || len(last.Items) != 1 || last.Items[0].Name == first.Items[0].Name {
		t.Fatalf("release page 2: items=%v err=%v", last.Items, err)
	}
	if next, exists := compactHelmReleasePage(last, scope, cursor)["next"]; exists {
		t.Fatalf("the last page offered next=%v", next)
	}
}

func TestListK8sIssuesCursorPageWithoutCountsOmitsTotals(t *testing.T) {
	issue := kubernetes.Issue{Root: kubernetes.ObjectRef{Kind: "Deployment", Namespace: "shop", Name: "checkout"}, Rule: "workload.unavailable", Severity: "critical", Count: 1}
	for name, page := range map[string]kubernetes.IssuePage{
		"marked by the service":     {Items: []kubernetes.Issue{issue}, CountUnknown: true, Next: "page-3"},
		"empty totals from history": {Items: []kubernetes.Issue{issue}, Totals: map[string]int{}, Next: "page-3"},
	} {
		t.Run(name, func(t *testing.T) {
			data := compactIssues(page, kubernetes.Scope{ClusterID: "cluster-a"}, "page-2")
			if _, ok := data["totals"]; ok {
				t.Errorf("cursor page without counts sends totals: %+v", data["totals"])
			}
			if _, ok := data["broken"]; ok {
				t.Errorf("cursor page without counts sends broken: %+v", data["broken"])
			}
			if data["count_unknown"] != true {
				t.Errorf("count_unknown = %v, want true", data["count_unknown"])
			}
			if note, _ := data["count_note"].(string); !strings.Contains(note, "does not count issues") {
				t.Errorf("count_note = %q, want a line saying the page does not count issues", note)
			}
			view := compactModelView(data, arguments{}, kubernetes.Scope{ClusterID: "cluster-a"})
			if view["count_unknown"] != true || view["count_note"] == nil {
				t.Errorf("model view dropped the uncounted marker: %+v", view)
			}
		})
	}
}

func TestListK8sIssuesFirstPageKeepsCounts(t *testing.T) {
	issue := kubernetes.Issue{Root: kubernetes.ObjectRef{Kind: "Deployment", Namespace: "shop", Name: "checkout"}, Rule: "workload.unavailable", Severity: "critical", Count: 1, Broken: true}
	page := kubernetes.IssuePage{Items: []kubernetes.Issue{issue}, Totals: map[string]int{"critical": 4}, Broken: kubernetes.BrokenTotals{Total: 2}, Next: "page-2"}
	data := compactIssues(page, kubernetes.Scope{ClusterID: "cluster-a"}, "")
	totals, ok := data["totals"].(map[string]int)
	if !ok || totals["critical"] != 4 {
		t.Errorf("first page totals = %+v, want critical=4", data["totals"])
	}
	if broken, ok := data["broken"].(kubernetes.BrokenTotals); !ok || broken.Total != 2 {
		t.Errorf("first page broken = %+v, want 2 workloads", data["broken"])
	}
	if _, ok := data["count_unknown"]; ok {
		t.Errorf("first page marked uncounted: %+v", data)
	}
	if _, ok := data["count_note"]; ok {
		t.Errorf("first page carries an uncounted note: %+v", data["count_note"])
	}
}
