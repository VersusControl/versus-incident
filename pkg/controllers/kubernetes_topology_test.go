package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/tests/fakekube"

	"github.com/gofiber/fiber/v2"
)

// topologyApp serves the admin routes from the registry that owns the
// service, as both composition roots do: a running service never joins a
// second registry.
func topologyApp(t *testing.T, registry *kubernetes.ServiceRegistry, allowed bool) *fiber.App {
	t.Helper()
	app := fiber.New(fiber.Config{Immutable: true})
	app.Use(func(ctx *fiber.Ctx) error {
		middleware.MarkAuthorized(ctx)
		middleware.SetRequestPermission(ctx, string(core.PermissionInfrastructureView), allowed)
		return ctx.Next()
	})
	NewKubernetesAdminControllerWithRegistry(registry).Register(app.Group("/api"))
	return app
}

func getTopology(t *testing.T, app *fiber.App, path string) (int, []byte, http.Header) {
	t.Helper()
	response, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil), -1)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, body, response.Header
}

// The Topology map over a synced fake cluster: every level answers from the
// inventory, a deleted focus resource is named gone, and the routes refuse
// what they do not understand.
func TestKubernetesTopologyRoutesOverASyncedCluster(t *testing.T) {
	fixture, err := fakekube.NewServer(fakekube.Config{Scenario: "bad-rollout"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(fixture)
	t.Cleanup(server.Close)
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: server.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{OrgID: "default", ClusterID: "cluster-a"}, time.Hour)
	registry := kubernetes.NewServiceRegistry(service)
	t.Cleanup(registry.Close)
	registry.StartCapture(t.Context())
	app := topologyApp(t, registry, true)

	var namespaces kubernetes.Topology
	eventually(t, "the topology answers from a synced inventory", func() bool {
		status, body, _ := getTopology(t, app, "/api/admin/kubernetes/topology")
		return status == fiber.StatusOK && json.Unmarshal(body, &namespaces) == nil && len(namespaces.Cards) > 0 && namespaces.Sync.State == "ready"
	})
	ids := make([]string, 0, len(namespaces.Cards))
	for _, card := range namespaces.Cards {
		if card.Type != kubernetes.TopologyCardNamespace {
			t.Fatalf("namespaces level drew %+v", card)
		}
		ids = append(ids, card.ID)
	}
	if !sort.StringsAreSorted(ids) {
		t.Fatalf("namespace cards are not in id order: %v", ids)
	}
	namespace := ""
	for _, card := range namespaces.Cards {
		if card.Counts["Deployment"] > 0 {
			namespace = card.Namespace
			break
		}
	}
	if namespace == "" {
		t.Fatalf("no namespace holds a Deployment: %s", ids)
	}
	// The Workloads list narrows to one workload's ReplicaSets and Pods.
	status, body, _ := getTopology(t, app, "/api/admin/kubernetes/workloads?kind=Deployment&namespace="+namespace)
	var deployments kubernetes.WorkloadPage
	if status != fiber.StatusOK || json.Unmarshal(body, &deployments) != nil || len(deployments.Items) == 0 {
		t.Fatalf("deployments status=%d body=%.300s", status, body)
	}
	owner := deployments.Items[0].Name
	status, body, _ = getTopology(t, app, "/api/admin/kubernetes/workloads?namespace="+namespace+"&owner=Deployment/"+owner)
	var owned kubernetes.WorkloadPage
	if status != fiber.StatusOK || json.Unmarshal(body, &owned) != nil || len(owned.Items) == 0 {
		t.Fatalf("owned workloads status=%d body=%.300s", status, body)
	}
	for _, item := range owned.Items {
		if item.Kind != "ReplicaSet" && item.Kind != "Pod" || !strings.HasPrefix(item.Name, owner+"-") {
			t.Fatalf("Deployment/%s lists %s/%s", owner, item.Kind, item.Name)
		}
	}
	if status, body, _ := getTopology(t, app, "/api/admin/kubernetes/workloads?owner=Deployment/"+owner); status != fiber.StatusBadRequest {
		t.Fatalf("an owner without a namespace status=%d body=%.200s", status, body)
	}
	status, body, _ = getTopology(t, app, "/api/admin/kubernetes/topology?level=groups&namespace="+namespace)
	var groups kubernetes.Topology
	if status != fiber.StatusOK || json.Unmarshal(body, &groups) != nil || len(groups.Cards) == 0 {
		t.Fatalf("groups status=%d body=%s", status, body)
	}
	status, body, _ = getTopology(t, app, "/api/admin/kubernetes/topology/search?q=a")
	var search kubernetes.TopologySearch
	if status != fiber.StatusOK || json.Unmarshal(body, &search) != nil || len(search.Items) == 0 || len(search.Items) > kubernetes.TopologyMaxSearch {
		t.Fatalf("search status=%d body=%s", status, body)
	}
	focus := search.Items[0].Ref
	status, direct, _ := getTopology(t, app, "/api/admin/kubernetes/topology?level=focus&ref="+focus)
	if status != fiber.StatusOK || !strings.Contains(string(direct), `"hop":0`) || strings.Contains(string(direct), `"hops"`) {
		t.Fatalf("focus on %s status=%d body=%s", focus, status, direct)
	}
	// A link saved while the focus level had hops still opens the direct view.
	var want kubernetes.Topology
	if err := json.Unmarshal(direct, &want); err != nil {
		t.Fatal(err)
	}
	for _, hops := range []string{"0", "1", "2", "3", "4", "two"} {
		status, body, _ = getTopology(t, app, "/api/admin/kubernetes/topology?level=focus&hops="+hops+"&ref="+focus)
		var got kubernetes.Topology
		if status != fiber.StatusOK || json.Unmarshal(body, &got) != nil || !slices.Equal(topologyIDs(got), topologyIDs(want)) {
			t.Fatalf("focus with hops=%s status=%d body=%.300s", hops, status, body)
		}
	}
	status, body, _ = getTopology(t, app, "/api/admin/kubernetes/topology?level=focus&ref=Deployment/"+namespace+"/no-longer-here")
	var gone struct {
		Code      string `json:"code"`
		Retryable bool   `json:"retryable"`
	}
	if status != fiber.StatusNotFound || json.Unmarshal(body, &gone) != nil || gone.Code != "topology_resource_gone" || gone.Retryable {
		t.Fatalf("deleted focus status=%d body=%s", status, body)
	}
	for _, query := range []string{
		"level=flat", "level=focus&ref=" + focus + "&hops=2&hops=3", "level=groups", "level=groups&namespace=" + namespace + "&namespace=other",
		"unknown=1", "kinds=Widget",
	} {
		if status, body, _ := getTopology(t, app, "/api/admin/kubernetes/topology?"+query); status != fiber.StatusBadRequest {
			t.Errorf("topology?%s status=%d body=%s", query, status, body)
		}
	}
	for _, query := range []string{"", "q=", "q=a&q=b", "q=a&limit=5"} {
		if status, body, _ := getTopology(t, app, "/api/admin/kubernetes/topology/search?"+query); status != fiber.StatusBadRequest {
			t.Errorf("search?%s status=%d body=%s", query, status, body)
		}
	}
}

func TestKubernetesTopologyRoutesRequirePermissionAndAreReadOnly(t *testing.T) {
	app := topologyApp(t, kubernetes.NewServiceRegistry(kubernetes.NewService(nil, kubernetes.Scope{ClusterID: "test"}, 0)), false)
	for _, path := range []string{"/api/admin/kubernetes/topology", "/api/admin/kubernetes/topology/search?q=a"} {
		if status, body, _ := getTopology(t, app, path); status != fiber.StatusForbidden {
			t.Errorf("%s without permission status=%d body=%s", path, status, body)
		}
	}
	for _, routes := range app.Stack() {
		for _, route := range routes {
			if strings.HasPrefix(route.Path, "/api/admin/kubernetes/topology") && route.Method != http.MethodGet && route.Method != http.MethodHead {
				t.Fatalf("topology route %s %s is not a read", route.Method, route.Path)
			}
		}
	}
}

// A topology read that waits on a stored inventory the database does not
// answer names the history database, not the cluster.
func TestKubernetesTopologyNamesAStalledStore(t *testing.T) {
	for _, test := range []struct {
		name, code string
		fault      error
	}{
		{"store deadline", "history_store_timeout", fmt.Errorf("read blob on 10.0.0.7: %w", context.DeadlineExceeded)},
		{"store unreachable", "history_store_unavailable", errors.New("dial tcp 10.0.0.7:5432: connection refused")},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: "http://127.0.0.1:1", AllowLoopbackHTTP: true})
			if err != nil {
				t.Fatal(err)
			}
			memory := storage.NewMemory()
			t.Cleanup(func() { _ = memory.Close() })
			service := kubernetes.NewService(client, kubernetes.Scope{OrgID: "default", ClusterID: "stalled"}, 0)
			service.SetChangeStorage(stalledInventoryStore{Provider: memory, BlobCAS: memory.(storage.BlobCAS), inventory: memory.(storage.KubernetesInventoryStore), fault: test.fault})
			app := topologyApp(t, kubernetes.NewServiceRegistry(service), true)
			for _, path := range []string{"/api/admin/kubernetes/topology", "/api/admin/kubernetes/topology?level=groups&namespace=shop", "/api/admin/kubernetes/topology/search?q=web"} {
				status, body, header := getTopology(t, app, path)
				var answer struct {
					Code   string `json:"code"`
					Action string `json:"action"`
				}
				if err := json.Unmarshal(body, &answer); err != nil {
					t.Fatalf("%s: %v", path, err)
				}
				if status != fiber.StatusServiceUnavailable || answer.Code != test.code || header.Get("Retry-After") == "" || strings.Contains(answer.Action, "connectors.kubernetes") {
					t.Fatalf("%s: status=%d body=%s, want 503 %s naming the store", path, status, body, test.code)
				}
			}
		})
	}
}

// topologyIDs lists an answer's card ids, in answer order.
func topologyIDs(topology kubernetes.Topology) []string {
	ids := make([]string, 0, len(topology.Cards))
	for _, card := range topology.Cards {
		ids = append(ids, card.ID)
	}
	return ids
}
