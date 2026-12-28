package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	"github.com/VersusControl/versus-incident/pkg/middleware"

	"github.com/gofiber/fiber/v2"
)

// rebuildTestNow is the server clock of the rebuild tests.
var rebuildTestNow = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

// fakeLearningRebuilder is a learning view that can rebuild. It records each
// call and answers with job and err. When hang is set, every call waits on it
// and ignores its context, as a stuck store would.
type fakeLearningRebuilder struct {
	fakeLearningView
	mu       sync.Mutex
	job      kubernetes.RebuildJob
	err      error
	hang     chan struct{}
	entered  chan struct{}
	rebuilds []string
	request  kubernetes.RebuildRequest
	cluster  string
	id       string
	actor    string
	deadline time.Time
}

func (f *fakeLearningRebuilder) record(ctx context.Context, call, cluster string) (kubernetes.RebuildJob, error) {
	f.mu.Lock()
	f.rebuilds = append(f.rebuilds, call)
	f.cluster = cluster
	f.deadline, _ = ctx.Deadline()
	hang, entered := f.hang, f.entered
	job, err := f.job, f.err
	f.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if hang != nil {
		<-hang
	}
	return job, err
}

func (f *fakeLearningRebuilder) PreviewRebuild(ctx context.Context, cluster string, request kubernetes.RebuildRequest) (kubernetes.RebuildJob, error) {
	f.mu.Lock()
	f.request = request
	f.mu.Unlock()
	return f.record(ctx, "preview", cluster)
}

func (f *fakeLearningRebuilder) RebuildStatus(ctx context.Context, cluster, id string) (kubernetes.RebuildJob, error) {
	f.mu.Lock()
	f.id = id
	f.mu.Unlock()
	return f.record(ctx, "status", cluster)
}

func (f *fakeLearningRebuilder) ApplyRebuild(ctx context.Context, cluster, id, actor string) (kubernetes.RebuildJob, error) {
	f.mu.Lock()
	f.id, f.actor = id, actor
	f.mu.Unlock()
	return f.record(ctx, "apply", cluster)
}

func (f *fakeLearningRebuilder) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.rebuilds...)
}

// rebuildAudit collects the admin audit events of one test.
type rebuildAudit struct {
	mu     sync.Mutex
	events []middleware.AdminAuditEvent
}

func (a *rebuildAudit) take() []middleware.AdminAuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	events := a.events
	a.events = nil
	return events
}

// rebuildTestApp mounts the Kubernetes routes behind a stand-in auth layer:
// X-View "deny" refuses the read permission, X-Write "allow" grants the
// settings write, X-Clusters limits the clusters the caller may see and
// X-Actor names the caller. A nil view leaves the installed default in place.
func rebuildTestApp(t *testing.T, view kubernetes.LearningView, timeout time.Duration) (*fiber.App, *rebuildAudit) {
	t.Helper()
	gatewayAuth := middleware.GatewayAuthEnabled()
	middleware.SetGatewayAuthEnabled(false)
	t.Cleanup(func() { middleware.SetGatewayAuthEnabled(gatewayAuth) })
	audit := &rebuildAudit{}
	middleware.SetAdminAuditHook(func(_ *fiber.Ctx, event middleware.AdminAuditEvent) {
		audit.mu.Lock()
		audit.events = append(audit.events, event)
		audit.mu.Unlock()
	})
	t.Cleanup(func() { middleware.SetAdminAuditHook(nil) })
	app := fiber.New(fiber.Config{Immutable: true})
	app.Use(func(ctx *fiber.Ctx) error {
		middleware.MarkAuthorized(ctx)
		middleware.SetRequestPermission(ctx, string(core.PermissionInfrastructureView), ctx.Get("X-View") != "deny")
		if ctx.Get("X-Write") == "allow" {
			middleware.SetRequestPermission(ctx, string(core.PermissionInfrastructureSettingsWrite), true)
		}
		if actor := ctx.Get("X-Actor"); actor != "" {
			middleware.SetRequestActor(ctx, actor)
		}
		if clusters := ctx.Get("X-Clusters"); clusters != "" {
			ctx.SetUserContext(core.WithCallerAuthorization(ctx.UserContext(), core.CallerAuthorization{
				Authenticated: true,
				Permissions:   map[core.Permission]bool{core.PermissionInfrastructureView: true, core.PermissionInfrastructureSettingsWrite: true},
				Clusters:      &core.ClusterScope{IDs: strings.Split(clusters, ",")},
			}))
		}
		return ctx.Next()
	})
	controller := NewKubernetesAdminControllerWithRegistry(kubernetes.NewServiceRegistry(nil))
	if view != nil {
		controller.learning = func() kubernetes.LearningView { return view }
	}
	controller.now = func() time.Time { return rebuildTestNow }
	controller.rebuildTimeout = timeout
	controller.Register(app.Group("/api"))
	return app, audit
}

func rebuildCall(t *testing.T, app *fiber.App, method, path, body string, headers map[string]string) (int, map[string]any) {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := app.Test(request, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("%s %s answered %d with a body that is not a JSON object: %q", method, path, response.StatusCode, raw)
	}
	return response.StatusCode, value
}

var rebuildWriter = map[string]string{"X-Write": "allow"}

const (
	rebuildPreviewPath = "/api/admin/kubernetes/learning/rebuild?cluster=prod"
	rebuildStatusPath  = "/api/admin/kubernetes/learning/rebuild/job-1?cluster=prod"
	rebuildApplyPath   = "/api/admin/kubernetes/learning/rebuild/job-1/apply?cluster=prod"
	rebuildBody        = `{"lane":"metrics","exclude_from":"2026-12-10T01:00:00Z","exclude_to":"2026-12-10T03:30:00Z"}`
)

func TestKubernetesLearningRebuildNeedsEnterpriseWithoutRebuilder(t *testing.T) {
	for name, view := range map[string]kubernetes.LearningView{"default view": nil, "view without rebuilder": &fakeLearningView{}} {
		t.Run(name, func(t *testing.T) {
			app, audit := rebuildTestApp(t, view, 0)
			for _, route := range []struct{ method, path, body string }{
				{http.MethodPost, rebuildPreviewPath, rebuildBody},
				{http.MethodGet, rebuildStatusPath, ""},
				{http.MethodPost, rebuildApplyPath, ""},
			} {
				status, value := rebuildCall(t, app, route.method, route.path, route.body, rebuildWriter)
				if status != fiber.StatusOK || value["state"] != "needs_enterprise" || value["reason"] != rebuildNeedsEnterpriseReason || value["cluster"] != "prod" {
					t.Fatalf("%s %s answered %d %v, want needs_enterprise", route.method, route.path, status, value)
				}
				// Nothing about a job is known: each value is present and null,
				// never a zero that would read as an empty history.
				for _, key := range []string{"history_from", "span_from", "span_to", "coverage", "gaps", "before", "after", "preview_expires", "exclude_from", "exclude_to"} {
					if got, present := value[key]; !present || got != nil {
						t.Fatalf("%s %s: %s = %v, want null", route.method, route.path, key, got)
					}
				}
			}
			events := audit.take()
			if len(events) != 2 || events[0].Action != auditLearningRebuildRefused || events[1].Action != auditLearningRebuildRefused ||
				!strings.Contains(events[0].Target, "step=preview") || !strings.Contains(events[1].Target, "step=apply") ||
				!strings.Contains(events[0].Target, "code=needs_enterprise") || events[0].Result != middleware.AdminAuditDenied {
				t.Fatalf("audit = %+v, want a refused preview and a refused apply", events)
			}
		})
	}
}

// A viewer cannot preview, read or apply a rebuild, a writer cannot reach a
// cluster outside its scope, and every such attempt is audited as denied
// without the rebuilder being asked.
func TestKubernetesLearningRebuildNeedsSettingsWriteAndClusterScope(t *testing.T) {
	fake := &fakeLearningRebuilder{job: kubernetes.RebuildJob{ID: "job-1", Cluster: "prod", Lane: "metrics", State: kubernetes.RebuildQueued}}
	app, audit := rebuildTestApp(t, fake, 0)
	routes := []struct{ method, path, body, step string }{
		{http.MethodPost, rebuildPreviewPath, rebuildBody, "preview"},
		{http.MethodGet, rebuildStatusPath, "", "status"},
		{http.MethodPost, rebuildApplyPath, "", "apply"},
	}
	refusals := []struct {
		name    string
		headers map[string]string
		status  int
		code    string
	}{
		{"view only", map[string]string{}, fiber.StatusForbidden, "permission_required"},
		{"settings write denied the read", map[string]string{"X-Write": "allow", "X-View": "deny"}, fiber.StatusForbidden, "permission_required"},
		{"another cluster's scope", map[string]string{"X-Write": "allow", "X-Clusters": "staging"}, fiber.StatusNotFound, "cluster_not_found"},
	}
	for _, refusal := range refusals {
		for _, route := range routes {
			status, value := rebuildCall(t, app, route.method, route.path, route.body, refusal.headers)
			if status != refusal.status || value["code"] != refusal.code {
				t.Fatalf("%s: %s %s answered %d %v, want %d %s", refusal.name, route.method, route.path, status, value, refusal.status, refusal.code)
			}
			events := audit.take()
			if len(events) != 1 || events[0].Action != auditLearningRebuildRefused || events[0].Result != middleware.AdminAuditDenied ||
				!strings.Contains(events[0].Target, "kubernetes:cluster:prod;") || !strings.Contains(events[0].Target, "step="+route.step) ||
				!strings.Contains(events[0].Target, "code="+refusal.code) {
				t.Fatalf("%s: %s %s audited %+v, want one denied refusal", refusal.name, route.method, route.path, events)
			}
		}
	}
	if status, value := rebuildCall(t, app, http.MethodPost, rebuildPreviewPath, rebuildBody, map[string]string{}); value["permission"] != string(core.PermissionInfrastructureSettingsWrite) {
		t.Fatalf("viewer refusal %d %v does not name the settings write permission", status, value)
	}
	audit.take()
	if calls := fake.calls(); len(calls) != 0 {
		t.Fatalf("rebuilder asked %v for refused callers", calls)
	}

	// The same writer, scoped to the cluster, goes through.
	scoped := map[string]string{"X-Write": "allow", "X-Clusters": "prod"}
	if status, value := rebuildCall(t, app, http.MethodPost, rebuildPreviewPath, rebuildBody, scoped); status != fiber.StatusAccepted || value["id"] != "job-1" {
		t.Fatalf("scoped writer preview answered %d %v", status, value)
	}
	if calls := fake.calls(); len(calls) != 1 || fake.cluster != "prod" {
		t.Fatalf("rebuilder calls %v for cluster %q, want one preview of prod", calls, fake.cluster)
	}

	// A rebuild names exactly one cluster.
	for _, path := range []string{"/api/admin/kubernetes/learning/rebuild", "/api/admin/kubernetes/learning/rebuild?cluster=prod&cluster=staging"} {
		if status, value := rebuildCall(t, app, http.MethodPost, path, rebuildBody, rebuildWriter); status != fiber.StatusBadRequest || value["code"] != "invalid_argument" {
			t.Fatalf("%s answered %d %v, want invalid_argument", path, status, value)
		}
	}
}

func TestKubernetesLearningRebuildValidatesRequestBeforeAsking(t *testing.T) {
	fake := &fakeLearningRebuilder{job: kubernetes.RebuildJob{ID: "job-1", Cluster: "prod", Lane: "metrics", State: kubernetes.RebuildQueued}}
	app, audit := rebuildTestApp(t, fake, 0)
	future := rebuildTestNow.Add(time.Minute).Format(time.RFC3339)
	for _, tc := range []struct{ name, body, code string }{
		{"logs lane", `{"lane":"logs"}`, "lane_not_rebuildable"},
		{"traces lane", `{"lane":"traces"}`, "lane_not_rebuildable"},
		{"no lane", `{}`, "lane_not_rebuildable"},
		{"empty body", ``, "invalid_argument"},
		{"not JSON", `lane=metrics`, "invalid_argument"},
		{"unknown field", `{"lane":"metrics","cluster":"staging"}`, "invalid_argument"},
		{"trailing data", `{"lane":"metrics"}{}`, "invalid_argument"},
		{"oversized", `{"lane":"metrics","exclude_from":"` + strings.Repeat("9", maxLearningRebuildBody) + `"}`, "invalid_argument"},
		{"half window", `{"lane":"metrics","exclude_from":"2026-12-10T01:00:00Z"}`, "invalid_window"},
		{"not a time", `{"lane":"metrics","exclude_from":"yesterday","exclude_to":"2026-12-10T03:00:00Z"}`, "invalid_window"},
		{"local time", `{"lane":"metrics","exclude_from":"2026-12-10T08:00:00+07:00","exclude_to":"2026-12-10T10:30:00+07:00"}`, "window_not_utc"},
		{"zero offset written as a number", `{"lane":"metrics","exclude_from":"2026-12-10T01:00:00+00:00","exclude_to":"2026-12-10T03:00:00Z"}`, "window_not_utc"},
		{"empty window", `{"lane":"metrics","exclude_from":"2026-12-10T01:00:00Z","exclude_to":"2026-12-10T01:00:00Z"}`, "invalid_window"},
		{"reversed window", `{"lane":"metrics","exclude_from":"2026-12-10T03:00:00Z","exclude_to":"2026-12-10T01:00:00Z"}`, "invalid_window"},
		{"window ends in the future", `{"lane":"metrics","exclude_from":"2026-12-10T01:00:00Z","exclude_to":"` + future + `"}`, "window_in_future"},
	} {
		status, value := rebuildCall(t, app, http.MethodPost, rebuildPreviewPath, tc.body, rebuildWriter)
		if status != fiber.StatusBadRequest || value["code"] != tc.code || value["error"] == "" {
			t.Fatalf("%s: answered %d %v, want 400 %s", tc.name, status, value, tc.code)
		}
		if events := audit.take(); len(events) != 1 || events[0].Action != auditLearningRebuildRefused || events[0].Result != middleware.AdminAuditDenied || !strings.Contains(events[0].Target, "code="+tc.code) {
			t.Fatalf("%s: audited %+v, want one denied refusal", tc.name, events)
		}
	}
	if want := "Choose metrics. It is the one with a history to rebuild from."; errRebuildLane.message != want {
		t.Fatalf("a request without metrics is told %q, want %q", errRebuildLane.message, want)
	}
	if calls := fake.calls(); len(calls) != 0 {
		t.Fatalf("rebuilder asked %v for invalid requests", calls)
	}
	if status, value := rebuildCall(t, app, http.MethodPost, rebuildApplyPath, `{"preview":"job-2"}`, rebuildWriter); status != fiber.StatusBadRequest || value["code"] != "invalid_argument" {
		t.Fatalf("apply with an unknown field answered %d %v", status, value)
	}
	if status, value := rebuildCall(t, app, http.MethodGet, "/api/admin/kubernetes/learning/rebuild/job%2F1?cluster=prod", "", rebuildWriter); status != fiber.StatusBadRequest || value["code"] != "invalid_argument" {
		t.Fatalf("status of a malformed ID answered %d %v", status, value)
	}
	audit.take()

	// A window ending now, and no window at all, are accepted; the window
	// reaches the rebuilder in UTC.
	now := rebuildTestNow.Format(time.RFC3339)
	if status, value := rebuildCall(t, app, http.MethodPost, rebuildPreviewPath, `{"lane":"metrics","exclude_from":"2026-12-10T01:00:00.5Z","exclude_to":"`+now+`"}`, rebuildWriter); status != fiber.StatusAccepted {
		t.Fatalf("window ending now answered %d %v", status, value)
	}
	if fake.request.Lane != "metrics" || fake.request.ExcludeFrom == nil || fake.request.ExcludeFrom.Location() != time.UTC ||
		!fake.request.ExcludeFrom.Equal(time.Date(2026, 12, 10, 1, 0, 0, 5e8, time.UTC)) || !fake.request.ExcludeTo.Equal(rebuildTestNow) {
		t.Fatalf("rebuilder got %+v", fake.request)
	}
	if status, value := rebuildCall(t, app, http.MethodPost, rebuildPreviewPath, `{"lane":"metrics","exclude_from":null,"exclude_to":null}`, rebuildWriter); status != fiber.StatusAccepted || fake.request.ExcludeFrom != nil {
		t.Fatalf("no window answered %d %v, rebuilder got %+v", status, value, fake.request)
	}
}

func TestKubernetesLearningRebuildAuditsEachStep(t *testing.T) {
	from := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 10, 3, 30, 0, 0, time.UTC)
	fake := &fakeLearningRebuilder{job: kubernetes.RebuildJob{ID: "job-1", Cluster: "prod", Lane: "metrics", State: kubernetes.RebuildQueued, ExcludeFrom: &from, ExcludeTo: &to}}
	app, audit := rebuildTestApp(t, fake, 0)
	const window = "window=2026-12-10T01:00:00Z/2026-12-10T03:30:00Z"
	headers := map[string]string{"X-Write": "allow", "X-Actor": "alice@example.com"}

	expect := func(what string, wantStatus int, status int, value map[string]any, action, result string, parts ...string) {
		t.Helper()
		if status != wantStatus {
			t.Fatalf("%s answered %d %v, want %d", what, status, value, wantStatus)
		}
		events := audit.take()
		if action == "" {
			if len(events) != 0 {
				t.Fatalf("%s audited %+v, want nothing", what, events)
			}
			return
		}
		if len(events) != 1 || events[0].Action != action || events[0].Result != result {
			t.Fatalf("%s audited %+v, want one %s %s", what, events, action, result)
		}
		for _, part := range append(parts, "kubernetes:cluster:prod;", "lane=metrics") {
			if !strings.Contains(events[0].Target, part) {
				t.Fatalf("%s audit target %q lacks %q", what, events[0].Target, part)
			}
		}
	}

	status, value := rebuildCall(t, app, http.MethodPost, rebuildPreviewPath, rebuildBody, headers)
	expect("preview", fiber.StatusAccepted, status, value, auditLearningRebuildPreviewRequested, middleware.AdminAuditSuccess, "step=preview", window, "id=job-1", "state=queued")

	fake.job.State = kubernetes.RebuildPreviewReady
	status, value = rebuildCall(t, app, http.MethodGet, rebuildStatusPath, "", headers)
	expect("status", fiber.StatusOK, status, value, "", "")
	if value["state"] != "preview_ready" || fake.id != "job-1" {
		t.Fatalf("status answered %v for id %q", value, fake.id)
	}

	fake.job.State = kubernetes.RebuildApplying
	status, value = rebuildCall(t, app, http.MethodPost, rebuildApplyPath, "", headers)
	expect("apply", fiber.StatusAccepted, status, value, auditLearningRebuildApplyRequested, middleware.AdminAuditSuccess, "step=apply", window, "id=job-1", "state=applying")
	if fake.actor != "alice@example.com" || fake.id != "job-1" {
		t.Fatalf("apply reached the rebuilder as actor %q for id %q", fake.actor, fake.id)
	}

	// A refusal by the worker is the user's to read, and is audited denied.
	fake.job = kubernetes.RebuildJob{ID: "job-2", Cluster: "prod", Lane: "metrics", State: kubernetes.RebuildRefused, Reason: "history covers 3 days; 7 are needed"}
	status, value = rebuildCall(t, app, http.MethodPost, rebuildPreviewPath, rebuildBody, headers)
	expect("refused preview", fiber.StatusOK, status, value, auditLearningRebuildRefused, middleware.AdminAuditDenied, "step=preview", window, "state=refused")
	if value["reason"] != "history covers 3 days; 7 are needed" {
		t.Fatalf("refused preview answered %v", value)
	}

	// A second rebuild while one runs is refused with a reason, as is an
	// apply of a preview that can no longer be applied.
	fake.job, fake.err = kubernetes.RebuildJob{}, kubernetes.ErrRebuildRunning
	status, value = rebuildCall(t, app, http.MethodPost, rebuildPreviewPath, rebuildBody, headers)
	expect("concurrent preview", fiber.StatusConflict, status, value, auditLearningRebuildRefused, middleware.AdminAuditDenied, "step=preview", window, "code=rebuild_running")
	if value["code"] != "rebuild_running" || !strings.Contains(value["error"].(string), "already running for this cluster") {
		t.Fatalf("concurrent preview answered %v", value)
	}
	fake.err = kubernetes.ErrRebuildPreviewExpired
	status, value = rebuildCall(t, app, http.MethodPost, rebuildApplyPath, "{}", headers)
	expect("expired apply", fiber.StatusGone, status, value, auditLearningRebuildRefused, middleware.AdminAuditDenied, "step=apply", "window=none", "code=preview_expired")
	if value["code"] != "preview_expired" {
		t.Fatalf("expired apply answered %v", value)
	}
	// A deadline the rebuilder reports after it was called is a timeout, not
	// a refusal: the request may already have been written.
	fake.err = context.DeadlineExceeded
	status, value = rebuildCall(t, app, http.MethodPost, rebuildApplyPath, "", headers)
	expect("apply past its deadline", fiber.StatusGatewayTimeout, status, value, auditLearningRebuildTimedOut, middleware.AdminAuditFailure, "step=apply", "code=timeout")
	// Storage that is down, or an error nobody explained, is a failure to
	// run the step, not a refusal of the user.
	fake.err = kubernetes.ErrLearningStorageUnavailable
	status, value = rebuildCall(t, app, http.MethodPost, rebuildPreviewPath, rebuildBody, headers)
	expect("preview without storage", fiber.StatusServiceUnavailable, status, value, auditLearningRebuildFailed, middleware.AdminAuditFailure, "step=preview", window, "code=storage_unavailable")
	fake.err = errors.New("driver: connection reset")
	status, value = rebuildCall(t, app, http.MethodPost, rebuildApplyPath, "", headers)
	expect("apply with an unexplained error", fiber.StatusServiceUnavailable, status, value, auditLearningRebuildFailed, middleware.AdminAuditFailure, "step=apply", "code=unavailable")
	fake.err = kubernetes.ErrRebuildNotFound
	status, value = rebuildCall(t, app, http.MethodGet, rebuildStatusPath, "", headers)
	expect("unknown job", fiber.StatusNotFound, status, value, "", "")
	if value["code"] != "rebuild_not_found" {
		t.Fatalf("unknown job answered %v", value)
	}
}

// A rebuilder that answers with another cluster's job is not believed: the
// job is never shown and the step is refused.
func TestKubernetesLearningRebuildHidesAnotherClustersJob(t *testing.T) {
	fake := &fakeLearningRebuilder{job: kubernetes.RebuildJob{ID: "job-1", Cluster: "staging", Lane: "metrics", State: kubernetes.RebuildPreviewReady}}
	app, audit := rebuildTestApp(t, fake, 0)
	for _, route := range []struct{ method, path string }{{http.MethodGet, rebuildStatusPath}, {http.MethodPost, rebuildApplyPath}} {
		status, value := rebuildCall(t, app, route.method, route.path, "", rebuildWriter)
		if status != fiber.StatusNotFound || value["code"] != "rebuild_not_found" || value["cluster"] != nil {
			t.Fatalf("%s %s answered %d %v, want rebuild_not_found", route.method, route.path, status, value)
		}
	}
	if events := audit.take(); len(events) != 1 || events[0].Action != auditLearningRebuildRefused || !strings.Contains(events[0].Target, "code=rebuild_not_found") {
		t.Fatalf("audited %+v, want the apply refused", events)
	}
}

// A rebuilder that hangs and ignores its context still lets the request answer
// a timeout at the deadline. The request may already have been written, so the
// step is audited as timed out, never as refused.
func TestKubernetesLearningRebuildHungRebuilderAnswersAtDeadline(t *testing.T) {
	for _, route := range []struct{ step, path, body string }{
		{"preview", rebuildPreviewPath, rebuildBody},
		{"apply", rebuildApplyPath, ""},
	} {
		t.Run(route.step, func(t *testing.T) {
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			entered := make(chan struct{})
			fake := &fakeLearningRebuilder{hang: release, entered: entered}
			app, audit := rebuildTestApp(t, fake, time.Millisecond)

			type answer struct {
				status int
				value  map[string]any
			}
			done := make(chan answer, 1)
			go func() {
				request := httptest.NewRequest(http.MethodPost, route.path, strings.NewReader(route.body))
				request.Header.Set("X-Write", "allow")
				response, err := app.Test(request, -1)
				if err != nil {
					done <- answer{}
					return
				}
				defer response.Body.Close()
				var value map[string]any
				_ = json.NewDecoder(response.Body).Decode(&value)
				done <- answer{response.StatusCode, value}
			}()
			select {
			case got := <-done:
				if got.status != fiber.StatusGatewayTimeout || got.value["code"] != "timeout" {
					t.Fatalf("hung %s answered %d %v, want 504 timeout", route.step, got.status, got.value)
				}
			case <-time.After(time.Minute):
				t.Fatalf("hung %s held the request past its deadline", route.step)
			}
			<-entered
			events := audit.take()
			if len(events) != 1 || events[0].Action != auditLearningRebuildTimedOut || events[0].Result != middleware.AdminAuditFailure ||
				!strings.Contains(events[0].Target, "step="+route.step) || !strings.Contains(events[0].Target, "code=timeout") {
				t.Fatalf("audited %+v, want one %s timed out", events, route.step)
			}
		})
	}
}

// The audit actions are a contract with whoever reads the audit log: the
// routes record what the user asked for, and the final outcome is recorded
// elsewhere once the job settles.
func TestKubernetesLearningRebuildAuditActionNames(t *testing.T) {
	for _, action := range []struct{ got, want string }{
		{auditLearningRebuildPreviewRequested, "kubernetes.learning.rebuild.preview_requested"},
		{auditLearningRebuildApplyRequested, "kubernetes.learning.rebuild.apply_requested"},
		{auditLearningRebuildRefused, "kubernetes.learning.rebuild.refused"},
		{auditLearningRebuildTimedOut, "kubernetes.learning.rebuild.timed_out"},
		{auditLearningRebuildFailed, "kubernetes.learning.rebuild.failed"},
	} {
		if action.got != action.want {
			t.Fatalf("audit action %q, want %q", action.got, action.want)
		}
	}
}

// Without an override every call into the rebuilder carries the request
// deadline.
func TestKubernetesLearningRebuildCallCarriesRequestDeadline(t *testing.T) {
	fake := &fakeLearningRebuilder{job: kubernetes.RebuildJob{ID: "job-1", Cluster: "prod", Lane: "metrics", State: kubernetes.RebuildQueued}}
	app, _ := rebuildTestApp(t, fake, 0)
	for _, route := range []struct{ method, path, body string }{
		{http.MethodPost, rebuildPreviewPath, rebuildBody},
		{http.MethodGet, rebuildStatusPath, ""},
		{http.MethodPost, rebuildApplyPath, ""},
	} {
		before := time.Now()
		if status, value := rebuildCall(t, app, route.method, route.path, route.body, rebuildWriter); status >= fiber.StatusBadRequest {
			t.Fatalf("%s %s answered %d %v", route.method, route.path, status, value)
		}
		after := time.Now()
		if fake.deadline.IsZero() || fake.deadline.Sub(before) < learningRebuildTimeout || fake.deadline.Sub(after) > learningRebuildTimeout {
			t.Fatalf("%s %s: rebuilder deadline %v, want %v after the call", route.method, route.path, fake.deadline, learningRebuildTimeout)
		}
		fake.deadline = time.Time{}
	}
}
