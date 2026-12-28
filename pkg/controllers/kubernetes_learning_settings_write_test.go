package controllers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/tests/fakekube"
	"github.com/gofiber/fiber/v2"
)

// A viewer who may read the Kubernetes tab but not write its settings reads
// the learning status and the agent settings (marked read-only), and cannot
// turn a learning lane on or change the learning scope: the save is refused
// and the stored learning settings stay as they were. A writer's same save
// goes through, so the refusal is the permission, not a broken store.
func TestKubernetesLearningToggleNeedsSettingsWrite(t *testing.T) {
	gatewayAuth := middleware.GatewayAuthEnabled()
	middleware.SetGatewayAuthEnabled(false)
	t.Cleanup(func() { middleware.SetGatewayAuthEnabled(gatewayAuth) })
	fixture, err := fakekube.NewServer(fakekube.Config{Scenario: "crash-evidence"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(fixture)
	t.Cleanup(server.Close)
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: server.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{OrgID: "default", ClusterID: "cluster"}, 0)
	service.SetChangeStorage(storage.NewMemory())
	t.Cleanup(service.StopCapture)

	app := fiber.New(fiber.Config{Immutable: true})
	app.Use(func(ctx *fiber.Ctx) error {
		middleware.MarkAuthorized(ctx)
		middleware.SetRequestPermission(ctx, string(core.PermissionInfrastructureView), true)
		switch ctx.Get("X-Write") {
		case "allow":
			middleware.SetRequestPermission(ctx, string(core.PermissionInfrastructureSettingsWrite), true)
		case "deny":
			middleware.SetRequestPermission(ctx, string(core.PermissionInfrastructureSettingsWrite), false)
		}
		return ctx.Next()
	})
	NewKubernetesAdminController(service).Register(app.Group("/api"))
	middleware.SetAdminAuditHook(func(*fiber.Ctx, middleware.AdminAuditEvent) {})
	t.Cleanup(func() { middleware.SetAdminAuditHook(nil) })

	call := func(method, path, body, write string) (int, map[string]any) {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Write", write)
		response, err := app.Test(request, 10000)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var value map[string]any
		_ = json.NewDecoder(response.Body).Decode(&value)
		return response.StatusCode, value
	}
	const settingsPath = "/api/admin/kubernetes/agent-settings?cluster=cluster"
	learningOf := func(write string) map[string]any {
		t.Helper()
		status, value := call(http.MethodGet, settingsPath, "", write)
		if status != fiber.StatusOK {
			t.Fatalf("read settings as %q: %d %v", write, status, value)
		}
		if got, want := value["can_write"], write == "allow"; got != want {
			t.Fatalf("read settings as %q: can_write %v, want %v", write, got, want)
		}
		learning, _ := value["learning"].(map[string]any)
		if learning == nil {
			t.Fatalf("read settings as %q: no learning block in %v", write, value)
		}
		return learning
	}
	before := learningOf("deny")
	if before["metrics"] == true || before["traces"] == true {
		t.Fatalf("setup: metrics and traces must start off, got %v", before)
	}

	// The viewer still reads the learning status.
	if status, value := call(http.MethodGet, "/api/admin/kubernetes/learning/status?cluster=cluster", "", "deny"); status != fiber.StatusOK || value["state"] == nil {
		t.Fatalf("viewer learning status: %d %v", status, value)
	}

	change := `{"learning":{"logs":true,"metrics":true,"traces":true,"scope":{"include":["shop"],"exclude":[]}},"break_logs":{"linked_source":""}}`
	for _, write := range []string{"deny", ""} {
		status, value := call(http.MethodPut, settingsPath, change, write)
		if status != fiber.StatusForbidden {
			t.Fatalf("learning save with write %q answered %d %v, want 403", write, status, value)
		}
		after := learningOf("deny")
		if !jsonEqual(t, before, after) {
			t.Fatalf("learning save with write %q changed the stored settings: before %v, after %v", write, before, after)
		}
	}

	if status, value := call(http.MethodPut, settingsPath, change, "allow"); status != fiber.StatusOK {
		t.Fatalf("writer learning save answered %d %v", status, value)
	}
	saved := learningOf("allow")
	if saved["metrics"] != true || saved["traces"] != true {
		t.Fatalf("writer learning save not stored: %v", saved)
	}
}

func jsonEqual(t *testing.T, left, right any) bool {
	t.Helper()
	a, err := json.Marshal(left)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(right)
	if err != nil {
		t.Fatal(err)
	}
	return string(a) == string(b)
}
