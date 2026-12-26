package controllers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/tests/fakekube"
	"github.com/gofiber/fiber/v2"
	fiberrecover "github.com/gofiber/fiber/v2/middleware/recover"
)

// cycleGuard ends a wait for a cycle of the collector or for an answer of a
// loaded machine.
const cycleGuard = 5 * time.Minute

func TestEnrichedIssuesHTTPTruncatedHistoryRemainsPartial(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: await autonomous inventory and verify HTTP enrichment after permission changes")
	}
	gateway := middleware.GatewayAuthEnabled()
	middleware.SetGatewayAuthEnabled(false)
	t.Cleanup(func() { middleware.SetGatewayAuthEnabled(gateway) })
	fixture, err := fakekube.NewServer(fakekube.Config{Scenario: "bad-rollout"})
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(resource, namespace, name string, object map[string]any) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"operation": "upsert", "resource": resource, "namespace": namespace, "name": name, "object": object})
		recorder := httptest.NewRecorder()
		fixture.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/_fake/mutate", strings.NewReader(string(body))))
		if recorder.Code != http.StatusOK {
			t.Fatalf("synthetic fixture upsert: %d", recorder.Code)
		}
	}
	mutate("namespaces", "", "kube-system", map[string]any{"kind": "Namespace", "metadata": map[string]any{"uid": "enrichment-physical"}})
	mutate("namespaces", "", "other", map[string]any{"kind": "Namespace"})
	for i := 0; i < 12; i++ {
		ns := "payments"
		if i%2 == 0 {
			ns = "other"
		}
		mutate("pods", ns, fmt.Sprintf("synthetic-%02d", i), map[string]any{
			"kind": "Pod", "spec": map[string]any{"nodeName": "node-a", "containers": []any{map[string]any{"name": "app"}}},
			"status": map[string]any{"phase": "Running", "containerStatuses": []any{map[string]any{"name": "app", "restartCount": 3, "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}}}},
		})
	}
	var denyProof atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if denyProof.Load() && (strings.HasSuffix(r.URL.Path, "/statefulsets") || strings.HasSuffix(r.URL.Path, "/daemonsets")) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if strings.Contains(r.Header.Get("Accept"), "as=PartialObjectMetadataList") && strings.Contains(r.URL.Path, "/namespaces/payments/") && (strings.HasSuffix(r.URL.Path, "/statefulsets") || strings.HasSuffix(r.URL.Path, "/daemonsets")) {
			if denyProof.Load() {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "PartialObjectMetadataList", "apiVersion": "meta.k8s.io/v1", "metadata": map[string]any{"resourceVersion": "opaque-version"}, "items": nil})
			return
		}
		fixture.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: upstream.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{OrgID: "default", ClusterID: "cluster"}, time.Hour, kubernetes.WithCaptureCadenceDivisor(10))
	provider := storage.NewMemory()
	service.SetChangeStorage(provider)
	registry := kubernetes.NewServiceRegistry(service)
	defer registry.Close()
	registry.StartCapture(t.Context())
	eventuallyWithin(t, cycleGuard, "the first autonomous capture", func() bool {
		report, err := service.SyncHealth(t.Context())
		return err == nil && report.State == "ready" && report.PendingKinds == 0 && !report.FirstReadyAt.IsZero()
	})
	var frameMu sync.Mutex
	frames := []string{}
	app := fiber.New(fiber.Config{Immutable: true, DisableStartupMessage: true})
	app.Use(fiberrecover.New(fiberrecover.Config{EnableStackTrace: true, StackTraceHandler: func(_ *fiber.Ctx, _ interface{}) {
		pcs := make([]uintptr, 48)
		n := runtime.Callers(2, pcs)
		iterator := runtime.CallersFrames(pcs[:n])
		frameMu.Lock()
		defer frameMu.Unlock()
		for {
			frame, more := iterator.Next()
			if strings.Contains(frame.Function, "/pkg/kubernetes.") || strings.Contains(frame.Function, "/pkg/controllers.") {
				frames = append(frames, fmt.Sprintf("%s %s:%d", frame.Function, filepath.Base(frame.File), frame.Line))
			}
			if !more {
				break
			}
		}
	}}))
	app.Use(func(c *fiber.Ctx) error {
		middleware.MarkAuthorized(c)
		middleware.SetRequestPermission(c, string(core.PermissionInfrastructureView), true)
		return c.Next()
	})
	NewKubernetesAdminControllerWithRegistry(registry).Register(app.Group("/api"))
	// get returns the first answer whose history was read in time. An answer
	// waits only a moment for the history and then comes without it and says so,
	// which a busy machine makes happen at any request.
	get := func(t *testing.T, path string) (status int, body []byte) {
		t.Helper()
		eventuallyWithin(t, cycleGuard, "an answer with its history: "+path, func() bool {
			response, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil), -1)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if body, err = io.ReadAll(response.Body); err != nil {
				t.Fatal(err)
			}
			status = response.StatusCode
			var answer struct {
				Code    string                      `json:"code"`
				Missing []kubernetes.PartialFailure `json:"partial_failures"`
			}
			if json.Unmarshal(body, &answer) != nil {
				return true // the caller says what is wrong with it
			}
			late := slices.ContainsFunc(answer.Missing, func(missing kubernetes.PartialFailure) bool {
				return missing.Class == "historical_evidence_unavailable"
			})
			return !late && (status != http.StatusServiceUnavailable || answer.Code != "history_store_timeout")
		})
		return status, body
	}
	request := func(path string) (int, kubernetes.IssuePage) {
		t.Helper()
		status, body := get(t, path)
		var page kubernetes.IssuePage
		if status == http.StatusOK && json.Unmarshal(body, &page) != nil {
			t.Fatal("successful Issues response is not a JSON page")
		}
		return status, page
	}
	base := "/api/admin/kubernetes/issues?cluster=cluster&broken=true"
	status, plain := request(base + "&limit=50")
	if status != http.StatusOK || len(plain.Items) < 12 {
		t.Fatalf("large cross-namespace current Issues fixture missing: status=%d items=%d", status, len(plain.Items))
	}
	now := time.Now().UTC()
	scope := storage.EvidenceScope{OrgID: "default", ClusterID: "cluster", ClusterUID: "enrichment-physical"}
	store := provider.(storage.EvidenceStore)
	batch := storage.EvidenceBatch{ID: "capture:synthetic-enrichment-history", At: now, Epoch: "synthetic"}
	// Each enriched issue reads one history window of at most historyWindowCap
	// changes, limited to its own namespace and break time. Seeding one more
	// than the cap inside the "other" namespace, at a time every current issue's
	// window covers, overflows the window of each "other" issue, while the single
	// "payments" change keeps that namespace's windows complete.
	const historyWindowCap = 500
	const truncatedNamespace = "other"
	for i := 0; i <= historyWindowCap+1; i++ {
		namespace := truncatedNamespace
		if i == historyWindowCap+1 {
			namespace = "payments"
		}
		change := kubechanges.Change{ID: fmt.Sprintf("synthetic-change-%03d", i), Cluster: "cluster", Kind: "Pod", Namespace: namespace, Name: "synthetic", UID: fmt.Sprintf("synthetic-history-%03d", i), Type: kubechanges.ImageChanged, At: now.Add(-time.Second)}
		raw, _ := json.Marshal(change)
		batch.Records = append(batch.Records, storage.EvidenceRecord{AuthorizationKind: "Pod", ID: "change:" + change.ID, Type: "change", Kind: change.Kind, Name: change.Name, Namespace: change.Namespace, UID: change.UID, Rule: string(change.Type), At: change.At, ObservedAt: now, Epoch: "synthetic", Payload: raw})
	}
	eventuallyWithin(t, cycleGuard, "a commit between those of the collector", func() bool {
		checkpoint, err := store.EvidenceCheckpoint(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		batch.Expected, batch.Generation = checkpoint.ID, checkpoint.Generation
		batch.Principal = checkpoint.Principal
		if batch.At.Before(checkpoint.At) {
			batch.At = checkpoint.At
		}
		err = store.CommitEvidence(t.Context(), scope, batch)
		if err != nil && err != storage.ErrEvidenceConflict {
			t.Fatal(err)
		}
		return err == nil
	})
	history, err := store.QueryEvidence(t.Context(), scope, storage.EvidenceQuery{Type: "change", Namespace: truncatedNamespace, Since: now.Add(-time.Hour), Until: now.Add(time.Minute), Limit: historyWindowCap})
	if err != nil || history.Next == "" {
		t.Fatalf("one namespace's history must overflow a single window: next=%t err=%v", history.Next != "", err)
	}
	// Only the first issues of a page are enriched with history.
	const enrichedPerPage = 5
	for _, limit := range []string{"5", "50", ""} {
		t.Run("all-namespace-limit-"+limit, func(t *testing.T) {
			path := base + "&include=changes"
			if limit != "" {
				path += "&limit=" + limit
			}
			status, page := request(path)
			if status != http.StatusOK {
				frameMu.Lock()
				safeFrames := append([]string(nil), frames...)
				frameMu.Unlock()
				t.Fatalf("enriched Issues status=%d; frame-only panic evidence=%v", status, safeFrames)
			}
			// A capped read is a bounded history read, not a page
			// failure. Only the affected issues carry the warning; the page and
			// its sync state stay clean.
			if page.Sync.Partial || len(page.Items) == 0 || page.Broken.Total != plain.Broken.Total {
				t.Fatalf("bounded history changed current issues/totals or marked the page partial: items=%d total=%d partial=%t", len(page.Items), page.Broken.Total, page.Sync.Partial)
			}
			for _, partial := range page.Partial {
				if partial.ResourceID == "kubernetes.history" {
					t.Fatalf("a per-issue history cap leaked into a page-level partial: class=%s", partial.Class)
				}
			}
			truncated, complete := 0, 0
			for position, issue := range page.Items {
				switch {
				case position >= enrichedPerPage:
					if issue.HistoryTruncated {
						t.Fatalf("issue %d is past the enriched issues but warns of truncated history: namespace=%s", position, issue.Root.Namespace)
					}
				case issue.Root.Namespace == truncatedNamespace:
					if !issue.Partial || !issue.HistoryTruncated || issue.History == "complete" {
						t.Fatalf("bounded enrichment did not warn on an issue whose window overflowed: namespace=%s partial=%t truncated=%t history=%q", issue.Root.Namespace, issue.Partial, issue.HistoryTruncated, issue.History)
					}
					truncated++
				default:
					if issue.HistoryTruncated {
						t.Fatalf("another namespace's full window marked this issue truncated: namespace=%s history=%q", issue.Root.Namespace, issue.History)
					}
					complete++
				}
			}
			if truncated == 0 || complete == 0 {
				t.Fatalf("enriched issues must cover both an overflowing and a complete window: truncated=%d complete=%d", truncated, complete)
			}
			if limit == "5" && (len(page.Items) != 5 || page.Next == "") {
				t.Fatal("enrichment changed current Issues page limit/continuation")
			}
		})
	}
	status, selected := request(base + "&namespace=payments&include=changes&limit=50")
	if status != http.StatusOK || len(selected.Items) == 0 {
		t.Fatalf("selected namespace enrichment: status=%d items=%d", status, len(selected.Items))
	}
	for _, partial := range selected.Partial {
		if partial.ResourceID == "kubernetes.history" {
			t.Fatalf("complete small selected history unavailable: class=%s", partial.Class)
		}
	}
	for _, issue := range selected.Items {
		if issue.HistoryTruncated {
			t.Fatalf("selected namespace with a complete window warns of truncated history: namespace=%s", issue.Root.Namespace)
		}
	}
	rootUID := ""
	for _, issue := range plain.Items {
		if issue.Root.Namespace == "payments" {
			rootUID = issue.Root.UID
			break
		}
	}
	if rootUID == "" {
		t.Fatal("selected namespace root fixture missing")
	}
	windows := []struct {
		name, query string
		empty       bool
	}{
		{name: "default"},
		{name: "recent", query: "&since=" + now.Add(-time.Hour).Format(time.RFC3339Nano) + "&until=" + now.Add(time.Minute).Format(time.RFC3339Nano)},
		{name: "empty-authorized", query: "&since=" + now.Add(-48*time.Hour).Format(time.RFC3339Nano) + "&until=" + now.Add(-47*time.Hour).Format(time.RFC3339Nano), empty: true},
	}
	for _, namespace := range []string{"", "payments"} {
		for _, endpoint := range []string{"issues", "timeline", "changes", "crashes"} {
			for _, window := range windows {
				for _, limit := range []string{"", "1", "100"} {
					t.Run(fmt.Sprintf("root-%s/namespace-%s/%s/limit-%s", endpoint, namespace, window.name, limit), func(t *testing.T) {
						path := "/api/admin/kubernetes/" + endpoint + "?cluster=cluster&root_uid=" + rootUID + window.query
						if endpoint == "issues" {
							path += "&include=changes"
						}
						if namespace != "" {
							path += "&namespace=" + namespace
						}
						if limit != "" {
							path += "&limit=" + limit
						}
						status, body := get(t, path)
						var page struct {
							Items []json.RawMessage `json:"items"`
						}
						if status != http.StatusOK || json.Unmarshal(body, &page) != nil {
							t.Fatalf("authorized root history must be a successful JSON page: status=%d", status)
						}
						if window.empty && len(page.Items) != 0 {
							t.Fatalf("empty authorized time window returned %d records", len(page.Items))
						}
					})
				}
			}
		}
	}
	// The revocation becomes visible only after the background collector lists
	// StatefulSet and DaemonSet again and publishes the result.
	denyProof.Store(true)
	eventuallyWithin(t, cycleGuard, "the collector saving that both kinds are denied", func() bool {
		_, _, _ = service.IndexSnapshot(t.Context(), "StatefulSet", "DaemonSet")
		checkpoint, err := store.EvidenceCheckpoint(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		health, err := service.SyncHealth(t.Context())
		return checkpoint.Authority["StatefulSet"].State == "denied" && checkpoint.Authority["DaemonSet"].State == "denied" && err == nil && health.Kinds["StatefulSet"].Error == "forbidden" && health.Kinds["DaemonSet"].Error == "forbidden"
	})
	status, body := get(t, base+"&namespace=payments&include=changes&limit=50")
	var denied map[string]json.RawMessage
	if err := json.Unmarshal(body, &denied); err != nil {
		t.Fatal(err)
	}
	var code string
	if status != http.StatusForbidden {
		t.Fatalf("current Issues must fail closed on collected authority denial: status=%d", status)
	}
	if err := json.Unmarshal(denied["code"], &code); err != nil {
		t.Fatal(err)
	}
	if status != http.StatusForbidden || code != "cluster_permission_denied" {
		t.Fatalf("current Issues must fail closed on current authority denial: status=%d code=%q", status, code)
	}
	for field := range denied {
		switch field {
		case "error", "code", "action", "retryable", "partial":
		default:
			t.Fatalf("denied Issues exposed protected payload field %q", field)
		}
	}
	var partial bool
	if err := json.Unmarshal(denied["partial"], &partial); err != nil || !partial {
		t.Fatalf("denied Issues must have only a partial diagnostic flag: partial=%t err=%v", partial, err)
	}
	status, body = get(t, "/api/admin/kubernetes/timeline?cluster=cluster&namespace=payments")
	if status == http.StatusOK {
		var retained kubernetes.TimelinePage
		if err := json.Unmarshal(body, &retained); err != nil {
			t.Fatal(err)
		}
		for _, item := range retained.Items {
			if item.Change != nil && (item.Change.Kind == "StatefulSet" || item.Change.Kind == "DaemonSet") {
				t.Fatal("denied source leaked retained change")
			}
		}
	} else if status != http.StatusForbidden {
		t.Fatalf("unexpected historical denial response: %d", status)
	}
}
