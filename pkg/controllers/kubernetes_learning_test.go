package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	"github.com/VersusControl/versus-incident/pkg/middleware"

	"github.com/gofiber/fiber/v2"
)

type fakeLearningView struct {
	status    kubernetes.LearningStatus
	findings  kubernetes.LearningFindingsPage
	workload  kubernetes.LearningWorkload
	err       error
	calls     int
	statusQ   kubernetes.LearningStatusQuery
	findingsQ kubernetes.LearningFindingsQuery
	workloadQ kubernetes.LearningWorkloadQuery
}

func (f *fakeLearningView) Status(_ context.Context, q kubernetes.LearningStatusQuery) (kubernetes.LearningStatus, error) {
	f.calls++
	f.statusQ = q
	return f.status, f.err
}

func (f *fakeLearningView) Findings(_ context.Context, q kubernetes.LearningFindingsQuery) (kubernetes.LearningFindingsPage, error) {
	f.calls++
	f.findingsQ = q
	return f.findings, f.err
}

func (f *fakeLearningView) Workload(_ context.Context, q kubernetes.LearningWorkloadQuery) (kubernetes.LearningWorkload, error) {
	f.calls++
	f.workloadQ = q
	return f.workload, f.err
}

// learningTestApp mounts the Kubernetes routes behind a stand-in auth layer:
// X-View "unauthenticated" skips authentication, "deny" refuses the read
// permission, X-Org sets the request org and X-Clusters limits the clusters
// the caller may see. A nil view leaves the installed default in place.
func learningTestApp(t *testing.T, view kubernetes.LearningView) *fiber.App {
	t.Helper()
	gatewayAuth := middleware.GatewayAuthEnabled()
	middleware.SetGatewayAuthEnabled(false)
	t.Cleanup(func() { middleware.SetGatewayAuthEnabled(gatewayAuth) })
	app := fiber.New(fiber.Config{Immutable: true})
	app.Use(func(ctx *fiber.Ctx) error {
		if ctx.Get("X-View") == "unauthenticated" {
			return ctx.Next()
		}
		middleware.MarkAuthorized(ctx)
		middleware.SetRequestPermission(ctx, string(core.PermissionInfrastructureView), ctx.Get("X-View") != "deny")
		if org := ctx.Get("X-Org"); org != "" {
			ctx.Locals(middleware.OrgContextKey, org)
		}
		if clusters := ctx.Get("X-Clusters"); clusters != "" {
			ctx.SetUserContext(core.WithCallerAuthorization(ctx.UserContext(), core.CallerAuthorization{
				Authenticated: true,
				Permissions:   map[core.Permission]bool{core.PermissionInfrastructureView: true},
				Clusters:      &core.ClusterScope{IDs: strings.Split(clusters, ",")},
			}))
		}
		return ctx.Next()
	})
	controller := NewKubernetesAdminControllerWithRegistry(kubernetes.NewServiceRegistry(nil))
	if view != nil {
		controller.learning = func() kubernetes.LearningView { return view }
	}
	controller.Register(app.Group("/api"))
	return app
}

func learningGet(t *testing.T, app *fiber.App, path string, headers map[string]string) (int, string) {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := app.Test(request, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(body)
}

func TestKubernetesLearningDefaultViewAnswersNeedsEnterprise(t *testing.T) {
	app := learningTestApp(t, nil)

	status, body := learningGet(t, app, "/api/admin/kubernetes/learning/status", nil)
	if status != fiber.StatusOK {
		t.Fatalf("status route answered %d: %s", status, body)
	}
	var answer map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatal(err)
	}
	if string(answer["state"]) != `"needs_enterprise"` {
		t.Fatalf("state = %s, want needs_enterprise", answer["state"])
	}
	// Nothing about the worker is known in a build without one: every value is
	// present and null, never zero or an empty list that would read as "none".
	for _, key := range []string{"workers", "clusters", "effective_settings", "observed_at"} {
		value, present := answer[key]
		if !present || string(value) != "null" {
			t.Fatalf("%s = %q, want null", key, value)
		}
	}
	// Warnings are a list the client counts for its marker: no warning is
	// an empty list, never null.
	if string(answer["warnings"]) != "[]" {
		t.Fatalf("warnings = %s, want []", answer["warnings"])
	}

	status, body = learningGet(t, app, "/api/admin/kubernetes/learning/findings", nil)
	if status != fiber.StatusOK || body != `{"items":[],"next_cursor":null}` {
		t.Fatalf("findings answered %d %s", status, body)
	}

	status, body = learningGet(t, app, "/api/admin/kubernetes/learning/workloads?cluster=prod&namespace=shop&workload=api", nil)
	if status != fiber.StatusOK || !strings.Contains(body, `"state":"needs_enterprise"`) || !strings.Contains(body, `"layer_states":[]`) || !strings.Contains(body, `"open_findings":null`) {
		t.Fatalf("workloads answered %d %s", status, body)
	}
}

func TestKubernetesLearningInstalledViewReplacesDefault(t *testing.T) {
	fake := &fakeLearningView{status: kubernetes.LearningStatus{State: kubernetes.LearningRunning, Clusters: []kubernetes.LearningCluster{}}}
	kubernetes.SetLearningView(fake)
	t.Cleanup(func() { kubernetes.SetLearningView(nil) })
	app := learningTestApp(t, nil)
	status, body := learningGet(t, app, "/api/admin/kubernetes/learning/status", nil)
	if status != fiber.StatusOK || !strings.Contains(body, `"state":"running"`) || !strings.Contains(body, `"clusters":[]`) || fake.calls != 1 {
		t.Fatalf("installed view not used: %d %s calls=%d", status, body, fake.calls)
	}
	kubernetes.SetLearningView(nil)
	if _, ok := kubernetes.CurrentLearningView().(*fakeLearningView); ok {
		t.Fatal("clearing the view did not restore the default")
	}
}

func TestKubernetesLearningViewReceivesRequestScope(t *testing.T) {
	zero := 0
	fake := &fakeLearningView{
		status: kubernetes.LearningStatus{State: kubernetes.LearningRunning, Workers: &zero, Clusters: []kubernetes.LearningCluster{
			{Cluster: "prod", Lanes: []kubernetes.LearningLane{}},
			{Cluster: "hidden"},
		}},
		findings: kubernetes.LearningFindingsPage{Items: []kubernetes.LearningFinding{{Cluster: "prod", Key: "a"}, {Cluster: "hidden", Key: "b"}}},
	}
	app := learningTestApp(t, fake)
	headers := map[string]string{"X-Org": "acme", "X-Clusters": "prod,stage"}

	status, body := learningGet(t, app, "/api/admin/kubernetes/learning/status", headers)
	if status != fiber.StatusOK {
		t.Fatalf("status answered %d %s", status, body)
	}
	if fake.statusQ.Scope.Org.Write != "acme" || strings.Join(fake.statusQ.Scope.Clusters, ",") != "prod,stage" || fake.statusQ.Cluster != "" {
		t.Fatalf("status query = %+v", fake.statusQ)
	}
	if strings.Contains(body, "hidden") || !strings.Contains(body, `"workers":0`) {
		t.Fatalf("status leaked a cluster outside the caller's scope or lost a known zero: %s", body)
	}

	status, body = learningGet(t, app, "/api/admin/kubernetes/learning/findings?cluster=prod&state=open&cursor=opaque&limit=100", headers)
	if status != fiber.StatusOK || strings.Contains(body, "hidden") {
		t.Fatalf("findings answered %d %s", status, body)
	}
	got := fake.findingsQ
	if got.Scope.Org.Write != "acme" || got.Cluster != "prod" || got.State != kubernetes.LearningFindingOpen || got.Cursor != "opaque" || got.Limit != 100 {
		t.Fatalf("findings query = %+v", got)
	}
	if _, body = learningGet(t, app, "/api/admin/kubernetes/learning/findings", headers); fake.findingsQ.Limit != kubernetes.LearningFindingsDefaultLimit {
		t.Fatalf("default limit = %d (%s)", fake.findingsQ.Limit, body)
	}

	fake.workload = kubernetes.LearningWorkload{Cluster: "prod", Namespace: "shop", Workload: "api", State: kubernetes.LearningWorkloadKnown,
		LayerStates: []kubernetes.LearningLayerState{{Layer: kubernetes.LearningLayerSibling, State: kubernetes.LearningLayerStatusTooFewReplicas}}}
	status, body = learningGet(t, app, "/api/admin/kubernetes/learning/workloads?cluster=prod&namespace=shop&workload=api", headers)
	if status != fiber.StatusOK || !strings.Contains(body, `"layer_states":[{"layer":"sibling","state":"too_few_replicas","reason":""}]`) {
		t.Fatalf("workload answered %d %s", status, body)
	}
	if q := fake.workloadQ; q.Scope.Org.Write != "acme" || q.Cluster != "prod" || q.Namespace != "shop" || q.Workload != "api" {
		t.Fatalf("workload query = %+v", q)
	}

	// A workload the view resolves to a cluster outside the caller's scope is
	// not shown.
	fake.workload.Cluster = "hidden"
	if status, body = learningGet(t, app, "/api/admin/kubernetes/learning/workloads?namespace=shop&workload=api", headers); status != fiber.StatusNotFound {
		t.Fatalf("out-of-scope workload answered %d %s", status, body)
	}
}

func TestKubernetesLearningRejectsBadQueriesBeforeReading(t *testing.T) {
	fake := &fakeLearningView{}
	app := learningTestApp(t, fake)
	for _, path := range []string{
		"/api/admin/kubernetes/learning/findings?limit=101",
		"/api/admin/kubernetes/learning/findings?limit=0",
		"/api/admin/kubernetes/learning/findings?limit=ten",
		"/api/admin/kubernetes/learning/findings?state=closed",
		"/api/admin/kubernetes/learning/findings?limit=5&limit=6",
		"/api/admin/kubernetes/learning/findings?cursor=" + strings.Repeat("c", maxLearningCursor+1),
		"/api/admin/kubernetes/learning/workloads?cluster=prod&namespace=shop",
		"/api/admin/kubernetes/learning/workloads?cluster=prod&workload=api",
		"/api/admin/kubernetes/learning/status?cluster=" + strings.Repeat("c", maxLearningQueryValue+1),
	} {
		status, body := learningGet(t, app, path, nil)
		if status != fiber.StatusBadRequest {
			t.Fatalf("%s answered %d %s", path, status, body)
		}
	}
	if fake.calls != 0 {
		t.Fatalf("view read %d times for rejected queries", fake.calls)
	}
}

func TestKubernetesLearningRefusesCallersWithoutReadPermission(t *testing.T) {
	fake := &fakeLearningView{}
	app := learningTestApp(t, fake)
	routes := []string{
		"/api/admin/kubernetes/learning/status",
		"/api/admin/kubernetes/learning/findings",
		"/api/admin/kubernetes/learning/workloads?namespace=shop&workload=api",
	}
	for _, path := range routes {
		if status, body := learningGet(t, app, path, map[string]string{"X-View": "unauthenticated"}); status != fiber.StatusUnauthorized {
			t.Fatalf("unauthenticated %s answered %d %s", path, status, body)
		}
		status, body := learningGet(t, app, path, map[string]string{"X-View": "deny"})
		if status != fiber.StatusForbidden || !strings.Contains(body, `"code":"permission_required"`) {
			t.Fatalf("forbidden %s answered %d %s", path, status, body)
		}
		status, body = learningGet(t, app, path+map[bool]string{true: "&", false: "?"}[strings.Contains(path, "?")]+"cluster=other", map[string]string{"X-Clusters": "prod"})
		if status != fiber.StatusNotFound {
			t.Fatalf("out-of-scope cluster on %s answered %d %s", path, status, body)
		}
	}
	if fake.calls != 0 {
		t.Fatalf("view read %d times for refused callers", fake.calls)
	}
}

func TestKubernetesLearningErrorsAnswerCauseClassOnly(t *testing.T) {
	const driverText = `pq: password authentication failed for user "versus" at 10.0.0.5:5432`
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{err: errors.Join(kubernetes.ErrLearningStorageUnavailable, errors.New(driverText)), status: fiber.StatusServiceUnavailable, code: "storage_unavailable"},
		{err: errors.Join(kubernetes.ErrLearningInvalidCursor, errors.New(driverText)), status: fiber.StatusBadRequest, code: "invalid_cursor"},
		{err: errors.Join(context.DeadlineExceeded, errors.New(driverText)), status: fiber.StatusGatewayTimeout, code: "timeout"},
		{err: errors.New(driverText), status: fiber.StatusServiceUnavailable, code: "unavailable"},
	}
	for _, test := range cases {
		fake := &fakeLearningView{err: test.err}
		app := learningTestApp(t, fake)
		for _, path := range []string{
			"/api/admin/kubernetes/learning/status",
			"/api/admin/kubernetes/learning/findings",
			"/api/admin/kubernetes/learning/workloads?namespace=shop&workload=api",
		} {
			status, body := learningGet(t, app, path, nil)
			if status != test.status || !strings.Contains(body, `"code":"`+test.code+`"`) {
				t.Fatalf("%s with %q answered %d %s", path, test.code, status, body)
			}
			for _, leaked := range []string{"pq:", "password", "10.0.0.5", "versus\\\""} {
				if strings.Contains(body, leaked) {
					t.Fatalf("%s leaked %q: %s", path, leaked, body)
				}
			}
		}
	}
}
