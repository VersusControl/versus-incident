package fakekube

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/agent"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

func TestCrashEvidenceScenarioConsumers(t *testing.T) {
	t.Parallel()
	server, err := NewServer(Config{Scenario: "crash-evidence"})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(server)
	defer upstream.Close()
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: upstream.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{OrgID: "default", ClusterID: "cluster"}, 0)
	service.SetChangeStorage(storage.NewMemory())
	warmScenarioInventory(t, service)
	page, err := service.Issues(t.Context(), kubernetes.IssueOptions{Broken: true, IncludeChanges: true})
	if err != nil || len(page.Items) != 6 {
		t.Fatalf("six fixture roots: %+v %v", page, err)
	}
	rules := map[string]string{"config": "pod.config_error", "sched": "pod.unschedulable", "evict": "pod.evicted", "batch": "pod.failed", "probe": "workload.unavailable", "nodes": "pod.crash_loop"}
	for _, issue := range page.Items {
		if issue.Root.Name == "healthy-api" || issue.Rule != rules[issue.Root.Namespace] || issue.Evidence == nil || issue.Evidence.Warnings != 4 {
			t.Fatalf("fixture issue: %+v", issue)
		}
		if issue.BrokeAtSource == "first_seen" {
			t.Fatalf("fixture lost condition time: %+v", issue)
		}
		if issue.Root.Namespace == "batch" && (len(issue.Evidence.Conditions) != 1 || issue.Evidence.Conditions[0].Reason != "BackoffLimitExceeded") {
			t.Fatal("Job condition lost behind higher-priority Pod rule")
		}
		if issue.Root.Namespace == "nodes" {
			if len(issue.Evidence.Nodes) != 1 || issue.Evidence.Nodes[0].Reason != "MemoryPressure" || issue.Evidence.Nodes[0].Count != 3 || issue.Evidence.Restarts != 17 || len(issue.Evidence.Terminations) != 2 {
				t.Fatalf("node evidence: %+v", issue.Evidence)
			}
			if issue.Evidence.Terminations[0].Reason != "OOMKilled" || issue.Evidence.Terminations[0].Count != 2 || issue.Evidence.Terminations[0].Restarts != 14 || issue.Evidence.Terminations[0].Signal != "SIGKILL" {
				t.Fatalf("running Pod evidence: %+v", issue.Evidence)
			}
		}
	}
	ordinary, err := service.Issues(t.Context(), kubernetes.IssueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for namespace, rule := range map[string]string{"config": "pod.config_error", "sched": "pod.unschedulable", "evict": "pod.evicted"} {
		found := false
		for _, issue := range ordinary.Items {
			if issue.Root.Namespace == namespace && issue.Rule == rule && issue.Broken && issue.Evidence != nil {
				found = true
			}
		}
		if !found {
			t.Fatalf("ordinary issues missing promoted rule %s", rule)
		}
	}
	diagnosis, err := service.DiagnoseWorkload(t.Context(), kubernetes.DiagnoseOptions{Namespace: "config", Kind: "Deployment", Name: "config-api"})
	if err != nil || diagnosis.Break == nil || diagnosis.Break.Evidence == nil || diagnosis.Break.Evidence.Waiting[0].Reason != "CreateContainerConfigError" {
		t.Fatalf("diagnose evidence: %+v %v", diagnosis.Break, err)
	}
	encoded, err := json.Marshal([]any{page, ordinary, diagnosis})
	if err != nil || strings.Contains(string(encoded), "CANARY_") {
		t.Fatal("fixture message leaked through shared consumer")
	}
}

// Match production startup rather than relying on consumer requests to LIST.
// warmScenarioInventory starts capture on every service before waiting for
// any of them. Background reads are rate limited per client, so clusters warm
// side by side in the time one of them takes.
func warmScenarioInventory(t *testing.T, services ...*kubernetes.Service) {
	t.Helper()
	for _, service := range services {
		service.StartCapture(t.Context())
		t.Cleanup(service.StopCapture)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for _, service := range services {
		for {
			// A cold start answers inventory not ready until its restore check
			// ends; that is the event to wait for, not a failure.
			overview, err := service.Overview(ctx)
			if err != nil && kubernetes.DiagnoseError(err).Code != "inventory_not_ready" {
				t.Fatal(err)
			}
			capture := service.CaptureStatus()
			// Warm means the full inventory: the core generation is ready first and
			// the remaining kinds fill in on the next cycle.
			if err == nil && overview.Sync.State == "ready" && overview.Sync.PendingKinds == 0 && (capture.Mode != "continuous" || capture.LastCycleAt != nil) {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("background inventory did not become ready: sync=%+v err=%v", overview.Sync, err)
			case <-ticker.C:
			}
		}
	}
}

func TestProjectedTokenControlsSignRotateAndRejectInvalidInput(t *testing.T) {
	server, err := NewServer(Config{})
	if err != nil {
		t.Fatal(err)
	}
	mint := func(body string) string {
		t.Helper()
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/_fake/projected-token", strings.NewReader(body)))
		var result struct {
			Token string `json:"token"`
		}
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.Token == "" {
			t.Fatal("token control failed")
		}
		return result.Token
	}
	first, second := mint(`{"id":"pod-a"}`), mint(`{"id":"pod-b"}`)
	if first == second {
		t.Fatal("independent Pod tokens identical")
	}
	keys := func() jose.JSONWebKeySet {
		t.Helper()
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/openid/v1/jwks", nil))
		var result jose.JSONWebKeySet
		if json.Unmarshal(response.Body.Bytes(), &result) != nil || len(result.Keys) != 1 || result.Keys[0].IsPublic() == false {
			t.Fatal("JWKS must contain only public key")
		}
		return result
	}
	verify := func(token string, public jose.JSONWebKey) error {
		parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.ES256})
		if err != nil {
			return err
		}
		var claims jwt.Claims
		return parsed.Claims(public.Key, &claims)
	}
	old := keys().Keys[0]
	longLived, err := jwt.ParseSigned(mint(`{"id":"long-lived","lifetime_seconds":31622400}`), []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	var longClaims jwt.Claims
	if err := longLived.Claims(old.Key, &longClaims); err != nil || longClaims.Expiry.Time().Before(time.Now().Add(365*24*time.Hour)) {
		t.Fatal("long-lived fixture token not signed or lifetime too short")
	}
	if verify(first, old) != nil || verify(second, old) != nil || verify(mint(`{"id":"bad","mismatch":"signature"}`), old) == nil {
		t.Fatal("signature discriminator failed")
	}
	rotated := mint(`{"id":"rotated","rotate":true}`)
	current := keys().Keys[0]
	if current.KeyID == old.KeyID || verify(rotated, current) != nil || verify(first, current) == nil {
		t.Fatal("key rotation discriminator failed")
	}
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/_fake/projected-token", strings.NewReader(`{"mismatch":"unsupported"}`)))
	if response.Code != http.StatusBadRequest {
		t.Fatal("unknown control accepted")
	}
}

func TestAuthenticationAndKindPermissionFaultControls(t *testing.T) {
	server, err := NewServer(Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		path   string
		status int
	}{
		{"/.well-known/openid-configuration", 401},
		{"/api/v1/pods", 401},
		{"/api/v1/configmaps", 403},
	} {
		control := httptest.NewRecorder()
		server.ServeHTTP(control, httptest.NewRequest(http.MethodPost, "/_fake/verification-fault", strings.NewReader(fmt.Sprintf(`{"path":%q,"status":%d,"remaining":1}`, test.path, test.status))))
		if control.Code != 200 {
			t.Fatal("fault control rejected")
		}
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
		if response.Code != test.status {
			t.Fatalf("fault status = %d, want %d", response.Code, test.status)
		}
		recovered := httptest.NewRecorder()
		server.ServeHTTP(recovered, httptest.NewRequest(http.MethodGet, test.path, nil))
		if recovered.Code != 200 {
			t.Fatal("one-shot fault did not recover")
		}
	}
}

type gatedLogWriter struct {
	*httptest.ResponseRecorder
	context context.Context
	writes  chan string
	release chan struct{}
	flushed chan struct{}
}

func TestListHoldPreservesSnapshotAndCancellation(t *testing.T) {
	server, err := NewServer(Config{})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	post := func(path, body string) {
		t.Helper()
		response, err := http.Post(httpServer.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("control HTTP %d", response.StatusCode)
		}
	}
	post("/_fake/mutate", `{"operation":"upsert","resource":"nodes","name":"held","object":{"apiVersion":"v1","kind":"Node","metadata":{"name":"held","uid":"held","labels":{"phase":"before"}}}}`)
	waitActive := func() {
		t.Helper()
		deadline := time.NewTimer(2 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			server.mu.Lock()
			active := server.listHolds["nodes"].Active
			server.mu.Unlock()
			if active == 1 {
				return
			}
			select {
			case <-deadline.C:
				t.Fatal("held list not observed")
			case <-ticker.C:
			}
		}
	}
	post("/_fake/list-holds", `{"resource":"nodes","hold":true,"remaining":1}`)
	result := make(chan string, 1)
	go func() {
		response, err := http.Get(httpServer.URL + "/api/v1/nodes")
		if err != nil {
			result <- err.Error()
			return
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		result <- string(body)
	}()
	waitActive()
	post("/_fake/mutate", `{"operation":"upsert","resource":"nodes","name":"held","object":{"apiVersion":"v1","kind":"Node","metadata":{"name":"held","uid":"held","labels":{"phase":"after"}}}}`)
	post("/_fake/list-holds", `{"resource":"nodes","hold":false}`)
	select {
	case body := <-result:
		if !strings.Contains(body, `"phase":"before"`) || strings.Contains(body, `"phase":"after"`) {
			t.Fatal("held response did not preserve old snapshot")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("held response not released")
	}
	post("/_fake/list-holds", `{"resource":"nodes","hold":true,"remaining":1}`)
	ctx, cancel := context.WithCancel(t.Context())
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+"/api/v1/nodes", nil)
	finished := make(chan error, 1)
	go func() {
		response, err := http.DefaultClient.Do(request)
		if response != nil {
			response.Body.Close()
		}
		finished <- err
	}()
	waitActive()
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatal("held response did not honor cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("held response cancellation not bounded")
	}
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		server.mu.Lock()
		active, cancelled := server.listHolds["nodes"].Active, server.listHolds["nodes"].Cancelled
		server.mu.Unlock()
		if active == 0 && cancelled == 1 {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("cancelled hold counters did not settle")
		case <-ticker.C:
		}
	}
	post("/_fake/list-holds", `{"resource":"nodes","hold":false}`)
}

func TestVerificationFaultRecoveryAndCancellation(t *testing.T) {
	for _, statusCode := range []int{429, 500, 503} {
		t.Run(strconv.Itoa(statusCode), func(t *testing.T) {
			server, err := NewServer(Config{})
			if err != nil {
				t.Fatal(err)
			}
			control := httptest.NewRecorder()
			server.ServeHTTP(control, httptest.NewRequest(http.MethodPost, "/_fake/verification-fault", strings.NewReader(fmt.Sprintf(`{"path":"/.well-known/openid-configuration","status":%d,"remaining":1}`, statusCode))))
			if control.Code != http.StatusOK {
				t.Fatalf("control HTTP %d", control.Code)
			}
			for _, expected := range []int{statusCode, http.StatusOK} {
				response := httptest.NewRecorder()
				server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/.well-known/openid-configuration", nil))
				if response.Code != expected {
					t.Fatalf("verification HTTP %d, want %d", response.Code, expected)
				}
			}
		})
	}
	t.Run("cancel", func(t *testing.T) {
		server, err := NewServer(Config{})
		if err != nil {
			t.Fatal(err)
		}
		control := httptest.NewRecorder()
		server.ServeHTTP(control, httptest.NewRequest(http.MethodPost, "/_fake/list-holds", strings.NewReader(`{"resource":"/.well-known/openid-configuration","hold":true,"remaining":1}`)))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		server.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/.well-known/openid-configuration", nil).WithContext(ctx))
		server.mu.Lock()
		defer server.mu.Unlock()
		hold := server.listHolds["/.well-known/openid-configuration"]
		if hold.Active != 0 || hold.Cancelled != 1 || hold.Completed != 0 {
			t.Fatalf("cancellation counters: %+v", hold)
		}
	})
}

func TestFleetSummaryVersionAndIssues(t *testing.T) {
	t.Parallel()
	entries := []kubernetes.ClusterEntry{}
	services := []*kubernetes.Service{}
	for _, id := range []string{"east", "west"} {
		backend, err := NewServer(Config{Scenario: "fleet-" + id})
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(backend)
		t.Cleanup(server.Close)
		client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: server.URL, AllowLoopbackHTTP: true})
		if err != nil {
			t.Fatal(err)
		}
		service := kubernetes.NewService(client, kubernetes.Scope{OrgID: "default", ClusterID: id}, time.Minute)
		services = append(services, service)
		entries = append(entries, kubernetes.ClusterEntry{Info: kubernetes.ClusterInfo{ID: id, Provider: "generic"}, Service: service})
	}
	// Register the services before capture starts, as production does: the
	// registry hands each service its recovery state, which capture reads.
	registry := kubernetes.NewClusterRegistry(true, entries)
	warmScenarioInventory(t, services...)
	summaries := registry.Summaries(t.Context(), "default", nil)
	for index, summary := range summaries {
		if summary.Version != "v1.30.4" || summary.Issues == nil || *summary.Issues != 0 || summary.Nodes != index+1 || summary.Pods != index+2 {
			t.Fatalf("fleet summary=%+v", summary)
		}
	}
}

func (writer *gatedLogWriter) Write(body []byte) (int, error) {
	select {
	case writer.writes <- string(body):
	case <-writer.context.Done():
		return 0, writer.context.Err()
	}
	select {
	case <-writer.release:
		return writer.ResponseRecorder.Write(body)
	case <-writer.context.Done():
		return 0, writer.context.Err()
	}
}

func (writer *gatedLogWriter) Flush() {
	writer.ResponseRecorder.Flush()
	writer.flushed <- struct{}{}
}

func TestPodLogStreamSetsSafeHeadersBeforeWriting(t *testing.T) {
	for _, mode := range []struct {
		name  string
		query string
	}{{"current", "follow=true&previous=false"}, {"previous", "follow=false&previous=true"}} {
		t.Run(mode.name, func(t *testing.T) {
			server, err := NewServer(Config{Scenario: "triage"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			writer := &gatedLogWriter{ResponseRecorder: httptest.NewRecorder(), context: ctx, writes: make(chan string), release: make(chan struct{}), flushed: make(chan struct{}, 16)}
			writer.Header().Set("Content-Type", "text/html")
			request := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/payments/pods/checkout-api-0/log?container=sidecar&timestamps=true&"+mode.query, nil).WithContext(ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.streamLogs(&countingWriter{ResponseWriter: writer}, request)
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Error("header regression left a stream running")
				}
			})
			select {
			case <-writer.writes:
			case <-ctx.Done():
				t.Fatal("stream did not reach its first write")
			}
			if contentType := writer.Header().Get("Content-Type"); contentType != "text/plain; charset=utf-8" {
				t.Errorf("stream Content-Type = %q", contentType)
			}
			if nosniff := writer.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
				t.Errorf("stream X-Content-Type-Options = %q", nosniff)
			}
		})
	}
}

func TestPodLogFixtureFramingBackpressureAndCancellation(t *testing.T) {
	server, err := NewServer(Config{Scenario: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	writer := &gatedLogWriter{ResponseRecorder: httptest.NewRecorder(), context: ctx, writes: make(chan string), release: make(chan struct{}), flushed: make(chan struct{}, 16)}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/payments/pods/checkout-api-0/log?container=sidecar&follow=true&timestamps=true", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() { defer close(done); server.ServeHTTP(writer, request) }()
	var chunks []string
	for index := 0; index < 9; index++ {
		select {
		case chunk := <-writer.writes:
			chunks = append(chunks, chunk)
		case <-ctx.Done():
			t.Fatal("timed out waiting for fixture chunk")
		}
		if index == 0 {
			counters := server.logStreamCounters()
			if len(counters) != 1 || counters[0].Container != "sidecar" || !counters[0].Follow || counters[0].Active != 1 || counters[0].Chunks != 0 {
				t.Fatalf("blocked write advanced observer: %#v", counters)
			}
		}
		select {
		case writer.release <- struct{}{}:
		case <-ctx.Done():
			t.Fatal("timed out releasing write")
		}
		select {
		case <-writer.flushed:
		case <-ctx.Done():
			t.Fatal("timed out waiting for flush")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("fixture ignored cancellation")
	}
	lines := strings.Split(strings.TrimSuffix(writer.Body.String(), "\n"), "\n")
	if len(lines) != 6 || lines[0] != lines[1] || len(lines[4]) <= 16<<10 || !strings.Contains(lines[5], "fakekube follow line 1 container=sidecar") {
		t.Fatal("fixture lost oversized framing or following normal record")
	}
	wantOversized := "2026-01-01T00:00:00Z fakekube synthetic oversized password=synthetic-oversized-secret-value " + strings.Repeat("synthetic-record-padding ", 800) + " container=sidecar"
	if lines[4] != wantOversized || !strings.HasSuffix(chunks[6], "synthetic-oversized-sec") || !strings.HasPrefix(chunks[7], "ret-value ") || strings.Contains(chunks[6], "synthetic-oversized-secret-value") || strings.Contains(chunks[7], "synthetic-oversized-secret-value") {
		t.Fatal("oversized record is not the deterministic generic synthetic split canary")
	}
	counters := server.logStreamCounters()
	if len(counters) != 1 || counters[0].Requests != 1 || counters[0].Active != 0 || counters[0].Cancelled != 1 || counters[0].Completed != 0 || counters[0].Disconnected != 0 || counters[0].Chunks != 9 {
		t.Fatalf("framing/cancellation counters: %#v", counters)
	}
}

func TestPodLogFixtureContainersAndPreviousAvailability(t *testing.T) {
	server, err := NewServer(Config{Scenario: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/namespaces/payments/pods/checkout-api-0/log"
	for _, container := range []string{"api", "sidecar", "setup", "debug"} {
		for _, previous := range []bool{false, true} {
			for _, streaming := range []bool{false, true} {
				response := httptest.NewRecorder()
				query := "?container=" + container
				if previous {
					query += "&previous=true"
					if streaming {
						query += "&follow=false&timestamps=true"
					}
				}
				server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path+query, nil))
				unavailable := previous && (container == "setup" || container == "debug")
				if unavailable {
					var status map[string]any
					if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
						t.Fatalf("previous Status container=%s: %v", container, err)
					}
					wantMessage := `previous terminated container "` + container + `" in pod "checkout-api-0" not found`
					if response.Code != http.StatusBadRequest || response.Header().Get("Content-Type") != "application/json" || response.Header().Get("X-Content-Type-Options") != "nosniff" || response.Body.Len() > 4096 || status["kind"] != "Status" || status["apiVersion"] != "v1" || status["status"] != "Failure" || status["reason"] != "BadRequest" || status["code"] != float64(400) || status["message"] != wantMessage {
						t.Fatalf("previous availability container=%s streaming=%v status=%d body=%s", container, streaming, response.Code, response.Body.String())
					}
				} else if response.Code != http.StatusOK || container != "api" && !strings.Contains(response.Body.String(), "container="+container) || previous && (streaming || container != "api") && !strings.Contains(response.Body.String(), "fakekube previous") {
					t.Fatalf("selected log container=%s previous=%v status=%d", container, previous, response.Code)
				}
			}
		}
	}
	for _, counter := range server.logStreamCounters() {
		if counter.Active != 0 || counter.Requests != 2 || counter.Cancelled != 0 || counter.Previous && (counter.Container == "setup" || counter.Container == "debug") && counter.Unavailable != 2 || (!counter.Previous || counter.Container == "api" || counter.Container == "sidecar") && counter.Completed != 2 {
			t.Fatalf("finite observer: %#v", counter)
		}
	}
	for _, query := range []string{"?container=missing", "?container=missing&timestamps=true&follow=true"} {
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path+query, nil))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("unknown container status=%d", response.Code)
		}
	}
	if err := server.store.Upsert("pods", "payments", "metadata-only", json.RawMessage(`{"kind":"Pod"}`)); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/payments/pods/metadata-only/log", nil))
	if response.Code != http.StatusOK || !strings.HasSuffix(response.Body.String(), " fakekube log line\n") {
		t.Fatal("metadata-only finite compatibility changed")
	}
}

func TestPodLogFixturePreviousUnavailableDiagnosis(t *testing.T) {
	server, err := NewServer(Config{Scenario: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: httpServer.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{ClusterID: "fakekube"}, 0)
	redactor, errs := agent.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	service.SetScrubber(redactor)
	ctx := core.WithCallerAuthorization(t.Context(), core.CallerAuthorization{Authenticated: true, Permissions: map[core.Permission]bool{core.PermissionInfrastructureView: true}})
	for _, container := range []string{"setup", "debug", "missing"} {
		events := 0
		err := service.StreamPodLogs(ctx, kubernetes.PodLogStreamOptions{Namespace: "payments", Pod: "checkout-api-0", Container: container, Previous: true}, func(kubernetes.PodLogStreamEvent) error { events++; return nil })
		detail := kubernetes.DiagnoseError(err)
		want := "previous_unavailable"
		if container == "missing" {
			want = "invalid_arguments"
		}
		if err == nil || detail.Code != want || detail.Retryable || events != 0 {
			t.Fatalf("container=%s diagnosis=%+v events=%d err=%v", container, detail, events, err)
		}
		if want == "previous_unavailable" && (detail.Message != "Previous container logs are unavailable." || detail.Action != "Select current container logs.") {
			t.Fatalf("unsafe previous diagnosis: %+v", detail)
		}
	}
}

func TestPreviousUnavailableStatusBounds(t *testing.T) {
	for _, name := range []string{"setup", strings.Repeat("a", 253), "", strings.Repeat("a", 254), "private\"\r\nprovider-detail", "private\\provider-detail"} {
		response := httptest.NewRecorder()
		writePreviousUnavailable(response, name, name)
		var status map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		wantName := "unknown"
		if name == "setup" || name == strings.Repeat("a", 253) {
			wantName = name
		}
		wantMessage := `previous terminated container "` + wantName + `" in pod "` + wantName + `" not found`
		if response.Code != http.StatusBadRequest || response.Body.Len() > 4096 || status["message"] != wantMessage {
			t.Fatalf("unbounded or unsafe Status: %s", response.Body.String())
		}
	}
}

func TestPodLogFixtureControlledDisconnectReconnectAndPrevious(t *testing.T) {
	server, err := NewServer(Config{Scenario: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	path := "/api/v1/namespaces/payments/pods/checkout-api-0/log"
	control := func(body string, code int) {
		t.Helper()
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/_fake/log-streams", strings.NewReader(body)))
		if response.Code != code {
			t.Fatalf("log control status=%d want=%d", response.Code, code)
		}
	}
	control(`{"path":"`+path+`","container":"sidecar","disconnect_after_chunks":3,"remaining":1}`, http.StatusOK)
	finite := httptest.NewRecorder()
	server.ServeHTTP(finite, httptest.NewRequest(http.MethodGet, path+"?container=sidecar", nil))
	if finite.Code != http.StatusOK {
		t.Fatal("finite read consumed follow fault")
	}
	response, err := httpServer.Client().Get(httpServer.URL + path + "?container=sidecar&follow=true&timestamps=true")
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(response.Body)
	response.Body.Close()
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("controlled disconnect did not abort transport: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+path+"?container=sidecar&follow=true&timestamps=true&sinceTime=2026-01-01T00:00:01Z", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err = httpServer.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(response.Body).ReadString('\n')
	if err != nil || !strings.Contains(line, "fakekube follow line 1 container=sidecar") {
		t.Fatalf("reconnect normal record err=%v", err)
	}
	cancel()
	response.Body.Close()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		settled := false
		for _, counter := range server.logStreamCounters() {
			if counter.Container == "sidecar" && counter.Follow {
				settled = counter.Requests == 2 && counter.Active == 0 && counter.Disconnected == 1 && counter.Cancelled == 1 && counter.Completed == 0 && counter.Chunks >= 4 && counter.SinceTime == "2026-01-01T00:00:01Z"
			}
		}
		if settled {
			break
		}
		select {
		case <-deadline.C:
			t.Fatalf("disconnect/reconnect counters: %#v", server.logStreamCounters())
		case <-ticker.C:
		}
	}
	control(`{"path":"`+path+`","container":"sidecar","previous_available":false}`, http.StatusOK)
	previous := httptest.NewRecorder()
	server.ServeHTTP(previous, httptest.NewRequest(http.MethodGet, path+"?container=sidecar&previous=true&follow=false&timestamps=true", nil))
	if previous.Code != http.StatusBadRequest {
		t.Fatalf("controlled previous status=%d", previous.Code)
	}
	control(`{"path":"`+path+`","container":"sidecar"}`, http.StatusOK)
	previous = httptest.NewRecorder()
	server.ServeHTTP(previous, httptest.NewRequest(http.MethodGet, path+"?container=sidecar&previous=true&follow=false&timestamps=true", nil))
	if previous.Code != http.StatusOK || !strings.Contains(previous.Body.String(), "fakekube previous") {
		t.Fatal("reset did not restore metadata-backed previous logs")
	}
	for _, body := range []string{`{}`, `{"path":"` + path + `","container":"missing"}`, `{"path":"` + path + `","disconnect_after_chunks":0,"remaining":1}`, `{"path":"` + path + `","disconnect_after_chunks":1025,"remaining":1}`, `{"path":"` + path + `","disconnect_after_chunks":1,"remaining":101}`, `{"path":"` + path + `","unknown":true}`, `{"path":"` + path + `"} {}`} {
		code := http.StatusBadRequest
		if body == `{}` {
			code = http.StatusNotFound
		}
		control(body, code)
	}
}

func TestConfiguredLogFixtureServesBoundedLinesStatusAndReset(t *testing.T) {
	server, err := NewServer(Config{Scenario: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/namespaces/payments/pods/checkout-api-0/log"
	base := time.Date(2026, time.October, 17, 10, 0, 0, 0, time.UTC)
	post := func(body string) int {
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/_fake/log-fixtures", strings.NewReader(body)))
		return response.Code
	}
	get := func(query string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path+"?"+query, nil))
		return response
	}
	lines := []string{}
	for offset := range 4 {
		lines = append(lines, fmt.Sprintf(`{"at":%q,"text":"line %d"}`, base.Add(time.Duration(offset)*time.Minute).Format(time.RFC3339), offset))
	}
	if code := post(`{"path":"` + path + `","container":"api","previous":true,"lines":[` + strings.Join(lines, ",") + `]}`); code != http.StatusOK {
		t.Fatalf("fixture status=%d", code)
	}
	previous := get("container=api&previous=true&timestamps=true&tailLines=500")
	if previous.Code != http.StatusOK || strings.Count(previous.Body.String(), "\n") != 4 || !strings.HasPrefix(previous.Body.String(), "2026-10-17T10:00:00Z line 0\n") {
		t.Fatalf("previous fixture status=%d body=%q", previous.Code, previous.Body.String())
	}
	if current := get("container=api&timestamps=true"); current.Code != http.StatusOK || strings.Contains(current.Body.String(), "line 0") {
		t.Fatal("previous fixture leaked into the current container")
	}
	bounded := get("container=api&previous=true&timestamps=true&sinceTime=2026-10-17T10:01:00Z&tailLines=2&limitBytes=30")
	if bounded.Body.String() != "2026-10-17T10:02:00Z line 2\n20" {
		t.Fatalf("since/tail/limit body=%q", bounded.Body.String())
	}
	if code := post(`{"path":"` + path + `","container":"sidecar","status":403}`); code != http.StatusOK {
		t.Fatalf("status fixture=%d", code)
	}
	if forbidden := get("container=sidecar&timestamps=true"); forbidden.Code != http.StatusForbidden {
		t.Fatalf("forbidden fixture status=%d", forbidden.Code)
	}
	if list := get("container=api&timestamps=true&previous=true"); list.Code != http.StatusOK {
		t.Fatal("container status fixture affected another container")
	}
	if code := post(`{"path":"` + path + `","container":"sidecar","status":429}`); code != http.StatusOK {
		t.Fatalf("throttle fixture=%d", code)
	}
	if throttled := get("container=sidecar&timestamps=true"); throttled.Code != http.StatusTooManyRequests || throttled.Header().Get("Retry-After") != "1" {
		t.Fatalf("throttle fixture status=%d retry=%q", throttled.Code, throttled.Header().Get("Retry-After"))
	}
	for _, body := range []string{`{"path":"` + path + `","container":"missing","status":403}`, `{"path":"` + path + `","status":401}`, `{"path":"` + path + `","lines":[{"text":"no time"}]}`, `{"path":"` + path + `","lines":[{"at":"2026-10-17T10:00:00Z","text":"a\nb"}]}`, `{"path":"` + path + `","unknown":1}`} {
		if code := post(body); code != http.StatusBadRequest && code != http.StatusNotFound {
			t.Fatalf("invalid fixture admitted body=%s code=%d", body, code)
		}
	}
	if code := post(`{"path":"` + path + `","container":"sidecar"}`); code != http.StatusOK {
		t.Fatal("reset failed")
	}
	if restored := get("container=sidecar"); restored.Code != http.StatusOK || !strings.Contains(restored.Body.String(), "container=sidecar") {
		t.Fatal("reset did not restore the default container log")
	}
	counted := false
	for _, counter := range server.logStreamCounters() {
		if counter.Container == "sidecar" && !counter.Previous && counter.Unavailable == 2 {
			counted = true
		}
	}
	if !counted {
		t.Fatalf("status fixture not counted: %#v", server.logStreamCounters())
	}
}

func TestTimestampedPodLogFixtureGuardsAndFiniteCompatibility(t *testing.T) {
	server, err := NewServer(Config{Scenario: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"", "previous=true", "follow=true", "timestamps=true", "timestamps=true&previous=true"} {
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/payments/pods/checkout-api-0/log?"+query, nil))
		if response.Code != http.StatusOK || response.Body.String() != "2026-01-01T00:00:00Z fakekube checkout api token=super-secret-value\n" {
			t.Fatalf("finite compatibility query=%q status=%d body=%q", query, response.Code, response.Body.String())
		}
	}
	for _, test := range []struct {
		path string
		code int
	}{
		{"/api/v1/namespaces/payments/pods/missing/log?follow=true&timestamps=true", http.StatusNotFound},
		{"/api/v1/namespaces/payments/pods/checkout-api-0/log?follow=true&timestamps=true&sinceTime=invalid", http.StatusBadRequest},
		{"/api/v1/namespaces/payments/pods/checkout-api-0/log?previous=true&follow=false&timestamps=true&sinceTime=2026-01-02T00:00:00Z", http.StatusOK},
	} {
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
		if response.Code != test.code || test.code == http.StatusOK && response.Body.Len() != 0 {
			t.Fatalf("guard path=%q status=%d body=%q", test.path, response.Code, response.Body.String())
		}
	}
}

func TestTriageFixtureSafeProjectionAndLogs(t *testing.T) {
	for _, scenario := range []string{"triage", "fault-forbidden-secret", "fault-transient-pods", "fault-partial-pods"} {
		t.Run(scenario, func(t *testing.T) {
			server, err := NewServer(Config{Scenario: scenario, Seed: 1})
			if err != nil {
				t.Fatal(err)
			}
			for resource, count := range map[string]int{"pods": 1, "nodes": 1, "secrets": 1, "configmaps": 1} {
				if got := server.store.Count(resource); got != count {
					t.Fatalf("%s count=%d, want %d", resource, got, count)
				}
			}
			for _, fixture := range []struct {
				resource string
				name     string
				canary   string
			}{
				{"pods", "checkout-api-0", "secret-token"},
				{"secrets", "api-secret", "c2VjcmV0LXRva2Vu"},
				{"configmaps", "api-config", "must-not-cross"},
			} {
				raw, exists := server.store.Get(fixture.resource, "payments", fixture.name)
				if !exists || !strings.Contains(string(raw), fixture.canary) {
					t.Fatalf("%s/%s missing raw canary", fixture.resource, fixture.name)
				}
			}
			httpServer := httptest.NewServer(server)
			defer httpServer.Close()
			client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: httpServer.URL, AllowLoopbackHTTP: true, Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			service := kubernetes.NewService(client, kubernetes.Scope{ClusterID: "fakekube"}, time.Minute)
			redactor, errs := agent.NewRedactor(false, nil)
			if len(errs) != 0 {
				t.Fatal(errs)
			}
			service.SetScrubber(redactor)
			if scenario == "fault-transient-pods" {
				transient := httptest.NewRecorder()
				server.ServeHTTP(transient, httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/payments/pods/checkout-api-0", nil))
				if transient.Code != http.StatusServiceUnavailable {
					t.Fatalf("transient pod status=%d", transient.Code)
				}
			}
			for _, fixture := range []struct {
				resource string
				name     string
				key      string
			}{
				{"pods", "checkout-api-0", "api"},
				{"secrets", "api-secret", "token"},
				{"configmaps", "api-config", "config.yaml"},
			} {
				projected, err := service.Get(context.Background(), "core~v1~"+fixture.resource, "payments", fixture.name)
				if scenario == "fault-forbidden-secret" && fixture.resource == "secrets" {
					if err != kubernetes.ErrForbidden {
						t.Fatalf("secret denial=%v", err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				encoded, err := json.Marshal(projected)
				if err != nil || len(encoded) > 4096 || !strings.Contains(string(encoded), fixture.key) {
					t.Fatalf("%s projection bytes=%d missing key=%q err=%v", fixture.resource, len(encoded), fixture.key, err)
				}
				for _, canary := range []string{"secret-token", "c2VjcmV0LXRva2Vu", "must-not-cross"} {
					if strings.Contains(string(encoded), canary) {
						t.Fatalf("%s projection leaked %q", fixture.resource, canary)
					}
				}
				if fixture.resource == "pods" {
					for _, identity := range []string{"sidecar", "setup", "debug", "regular", "init", "ephemeral"} {
						if !strings.Contains(string(encoded), identity) {
							t.Fatalf("missing safe container identity %q", identity)
						}
					}
				}
			}
			for _, container := range []string{"", "api"} {
				raw := httptest.NewRecorder()
				server.ServeHTTP(raw, httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/payments/pods/checkout-api-0/log?container="+container+"&tailLines=20", nil))
				if raw.Code != http.StatusOK || raw.Body.String() != "2026-01-01T00:00:00Z fakekube checkout api token=super-secret-value\n" {
					t.Fatalf("raw log status=%d text=%q", raw.Code, raw.Body.String())
				}
				logs, err := service.PodLogs(context.Background(), "payments", "checkout-api-0", container, false, 60, 20)
				if err != nil || logs.Truncated || logs.TailLines != 20 || len(logs.Text) > 4096 || !strings.Contains(logs.Text, "<REDACTED:password>") || strings.Contains(logs.Text, "super-secret-value") {
					t.Fatalf("projected logs=%#v err=%v", logs, err)
				}
			}
		})
	}
}

func TestServerResourcePathRouting(t *testing.T) {
	server, err := NewServer(Config{Scenario: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		path      string
		resource  string
		namespace string
		item      bool
		kind      string
	}{
		{"/api/v1/namespaces", "namespaces", "", false, "List"},
		{"/api/v1/namespaces/payments", "namespaces", "", true, "Namespace"},
		{"/api/v1/nodes/node-a", "nodes", "", true, "Node"},
		{"/api/v1/namespaces/payments/pods", "pods", "payments", false, "List"},
		{"/api/v1/namespaces/payments/pods/checkout-api-0", "pods", "payments", true, "Pod"},
		{"/apis/apps/v1/namespaces/payments/deployments", "deployments", "payments", false, "List"},
		{"/apis/apps/v1/namespaces/payments/deployments/checkout-api", "deployments", "payments", true, "Deployment"},
	} {
		t.Run(fixture.path, func(t *testing.T) {
			if resourceForPath(fixture.path) != fixture.resource || namespaceForPath(fixture.path) != fixture.namespace || isItemPath(fixture.path) != fixture.item {
				t.Errorf("routing resource=%q namespace=%q item=%t", resourceForPath(fixture.path), namespaceForPath(fixture.path), isItemPath(fixture.path))
			}
			response := httptest.NewRecorder()
			server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, fixture.path, nil))
			var body struct {
				Kind string `json:"kind"`
			}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil || body.Kind != fixture.kind {
				t.Fatalf("status=%d body=%s, want kind=%s", response.Code, response.Body.String(), fixture.kind)
			}
		})
	}
}

func TestAutoscalingDiscoveryAndBadRolloutIndex(t *testing.T) {
	t.Parallel()
	server, err := NewServer(Config{Scenario: "bad-rollout"})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(server)
	defer upstream.Close()
	get := func(t *testing.T, path string, result any) {
		t.Helper()
		response, err := upstream.Client().Get(upstream.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d", path, response.StatusCode)
		}
		if err := json.NewDecoder(response.Body).Decode(result); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("discovery", func(t *testing.T) {
		var groups struct {
			Groups []struct {
				Name             string `json:"name"`
				PreferredVersion struct {
					GroupVersion string `json:"groupVersion"`
					Version      string `json:"version"`
				} `json:"preferredVersion"`
				Versions []struct {
					GroupVersion string `json:"groupVersion"`
					Version      string `json:"version"`
				} `json:"versions"`
			} `json:"groups"`
		}
		get(t, "/apis", &groups)
		for _, group := range groups.Groups {
			if group.Name != "autoscaling" {
				continue
			}
			if group.PreferredVersion.GroupVersion != "autoscaling/v2" || group.PreferredVersion.Version != "v2" {
				t.Fatalf("preferred autoscaling version=%+v", group.PreferredVersion)
			}
			for _, version := range []string{"v2", "v1"} {
				found := false
				for _, advertised := range group.Versions {
					found = found || advertised.Version == version && advertised.GroupVersion == "autoscaling/"+version
				}
				if !found {
					t.Fatalf("autoscaling/%s not advertised", version)
				}
			}
			return
		}
		t.Fatal("autoscaling group missing")
	})
	for _, version := range []string{"v2", "v1"} {
		t.Run(version, func(t *testing.T) {
			var discovery struct {
				GroupVersion string `json:"groupVersion"`
				Resources    []struct {
					Name       string   `json:"name"`
					Kind       string   `json:"kind"`
					Namespaced bool     `json:"namespaced"`
					Verbs      []string `json:"verbs"`
				} `json:"resources"`
			}
			path := "/apis/autoscaling/" + version
			get(t, path, &discovery)
			if discovery.GroupVersion != "autoscaling/"+version || len(discovery.Resources) != 1 {
				t.Fatalf("discovery=%+v", discovery)
			}
			resource := discovery.Resources[0]
			if resource.Name != "horizontalpodautoscalers" || resource.Kind != "HorizontalPodAutoscaler" || !resource.Namespaced || strings.Join(resource.Verbs, ",") != "get,list" {
				t.Fatalf("HPA resource=%+v", resource)
			}
			var object struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
			}
			get(t, path+"/namespaces/shop/horizontalpodautoscalers/checkout", &object)
			if object.APIVersion != discovery.GroupVersion || object.Kind != resource.Kind {
				t.Fatalf("HPA object=%+v", object)
			}
			var list struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
				Items      []struct {
					APIVersion string `json:"apiVersion"`
				} `json:"items"`
			}
			get(t, path+"/namespaces/shop/horizontalpodautoscalers", &list)
			if list.APIVersion != discovery.GroupVersion || list.Kind != "HorizontalPodAutoscalerList" || len(list.Items) != 1 || list.Items[0].APIVersion != discovery.GroupVersion {
				t.Fatalf("HPA list=%+v", list)
			}
		})
	}
	t.Run("index and root query", func(t *testing.T) {
		client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: upstream.URL, AllowLoopbackHTTP: true})
		if err != nil {
			t.Fatal(err)
		}
		service := kubernetes.NewService(client, kubernetes.Scope{ClusterID: "fakekube"}, 0)
		service.SetChangeStorage(storage.NewMemory())
		snapshot, status, err := service.IndexSnapshot(t.Context(), "HorizontalPodAutoscaler")
		if err != nil || status.Partial || len(snapshot.Records) != 1 || snapshot.Records[0].UID != "checkout-hpa" || snapshot.Records[0].Kind != "HorizontalPodAutoscaler" {
			t.Fatalf("HPA snapshot=%+v status=%+v err=%v", snapshot, status, err)
		}
		warmScenarioInventory(t, service)
		root, err := service.Issues(t.Context(), kubernetes.IssueOptions{RootUID: "deployment-checkout", IncludeChanges: true, Namespace: "shop"})
		if err != nil || len(root.Items) != 1 || len(root.Partial) != 0 {
			t.Fatalf("root query=%+v err=%v", root, err)
		}
	})
}

func TestServerDiscoveryMetadataAndFaultCounters(t *testing.T) {
	server, err := NewServer(Config{Scenario: "helm", Faults: map[string]Fault{"pods": {StatusCode: http.StatusTooManyRequests, Remaining: 1, RetryAfter: 2 * time.Second}}})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	client := httpServer.Client()

	response, err := client.Get(httpServer.URL + "/api")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("discovery status=%d", response.StatusCode)
	}

	response, err = client.Get(httpServer.URL + "/api/v1/namespaces/shop/pods")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusTooManyRequests || response.Header.Get("Retry-After") != "2" {
		t.Fatalf("injected response status=%d retry-after=%q", response.StatusCode, response.Header.Get("Retry-After"))
	}

	request, err := http.NewRequest(http.MethodGet, httpServer.URL+"/api/v1/namespaces/shop/secrets?labelSelector=owner%3Dhelm", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Accept", "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1")
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || strings.Contains(string(body), "secret-canary") || strings.Contains(string(body), "release\"") {
		t.Fatalf("metadata response status=%d body=%s", response.StatusCode, body)
	}
	var list struct {
		Kind  string           `json:"kind"`
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil || list.Kind != "PartialObjectMetadataList" || len(list.Items) != 2 {
		t.Fatalf("metadata list=%#v err=%v", list, err)
	}

	response, err = client.Get(httpServer.URL + "/_fake/counters")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var counters []Counter
	if err := json.NewDecoder(response.Body).Decode(&counters); err != nil {
		t.Fatal(err)
	}
	foundMetadata := false
	for _, counter := range counters {
		if counter.Path == "/api/v1/namespaces/shop/secrets" && strings.Contains(counter.Accept, "PartialObjectMetadataList") {
			foundMetadata = counter.Requests == 1 && counter.Bytes > 0
		}
	}
	if !foundMetadata {
		t.Fatalf("metadata request missing from counters: %#v", counters)
	}
}

const (
	// The two fixture sizes this test compares, and the bounds it applies. The
	// generator is linear, so the larger fixture costs about ten times the
	// smaller one whatever else the machine is doing: that ratio is the property
	// worth guarding, while an absolute number measured the host's load instead
	// and failed whenever the suite ran on a busy machine.
	scalingGeneratePods = 5000
	fullGeneratePods    = 50000
	// maxGenerateScaling leaves more than twice the tenfold a linear generator
	// needs for garbage collection and cache noise, and a quadratic generator
	// still lands near a hundredfold.
	maxGenerateScaling = 25
	// generateScalingFloor keeps a machine that generates the small fixture in a
	// few milliseconds from setting an allowance tighter than the clock and the
	// scheduler can measure.
	generateScalingFloor = 50 * time.Millisecond
	// maxGenerateCeiling only trips on pathology: a hang, or a generator whose
	// cost per pod grew by orders of magnitude.
	maxGenerateCeiling = 60 * time.Second
)

func TestGenerateFiftyThousandPodsWithinBounds(t *testing.T) {
	// Measure the small fixture twice in the same run and keep the slower of the
	// two, so a load spike widens the allowance instead of shrinking it. A
	// quadratic generator trips the bound either way: its larger fixture costs
	// about a hundred times its own small one, not ten.
	firstScaling, scalingStore := measureGenerate(t, scalingGeneratePods)
	if count := scalingStore.Count("pods"); count != scalingGeneratePods {
		t.Fatalf("generated scaling fixture count=%d", count)
	}
	scalingStore = nil
	secondScaling, _ := measureGenerate(t, scalingGeneratePods)
	scaling := max(firstScaling, secondScaling)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	started := time.Now()
	store := NewStore()
	if err := Generate(store, fullGeneratePods, 2000, 23); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(started)
	runtime.ReadMemStats(&after)
	if count := store.Count("pods"); count != fullGeneratePods {
		t.Fatalf("generated pod count=%d", count)
	}
	allowance := time.Duration(maxGenerateScaling) * max(scaling, generateScalingFloor)
	t.Logf("fixture generation: %d pods in %s (measured %s and %s), %d pods in %s, allowance %s", fullGeneratePods, elapsed, firstScaling, secondScaling, scalingGeneratePods, scaling, allowance)
	if elapsed > allowance {
		t.Fatalf("50k pod generation took %s, %.1fx the %s and %s the %d-pod fixture took in this run; want at most %dx (a linear generator needs about 10x)", elapsed, float64(elapsed)/float64(max(scaling, generateScalingFloor)), firstScaling, secondScaling, scalingGeneratePods, maxGenerateScaling)
	}
	if elapsed >= maxGenerateCeiling {
		t.Fatalf("50k pod generation took %s, above the %s safety ceiling", elapsed, maxGenerateCeiling)
	}
	if after.HeapAlloc < before.HeapAlloc || after.HeapAlloc-before.HeapAlloc >= 500<<20 {
		t.Fatalf("50k pod fixture retained %d bytes, want less than 500 MiB", after.HeapAlloc-before.HeapAlloc)
	}
}

// measureGenerate times one fixture size from a freshly collected heap, so both
// sizes are measured under the same conditions.
func measureGenerate(t *testing.T, pods int) (time.Duration, *Store) {
	t.Helper()
	runtime.GC()
	store := NewStore()
	started := time.Now()
	if err := Generate(store, pods, 2000, 23); err != nil {
		t.Fatal(err)
	}
	return time.Since(started), store
}

func TestPopulatedScenarioTimelineMutationBoundary(t *testing.T) {
	server, err := NewServer(Config{Scenario: "populated", Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server)
	t.Cleanup(func() {
		httpServer.CloseClientConnections()
		httpServer.Close()
	})
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: httpServer.URL, AllowLoopbackHTTP: true, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{OrgID: "boundary", ClusterID: "fakekube", CredentialID: "boundary"}, time.Minute)
	service.SetChangeStorage(storage.NewMemory())
	ctx, cancel := context.WithTimeout(context.Background(), 22*time.Second)
	defer cancel()
	mutate := func(generation, replicas int, image string) string {
		t.Helper()
		body, marshalErr := json.Marshal(map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": map[string]any{"uid": "deployment-checkout-shop", "generation": generation, "labels": map[string]string{"app": "checkout"}},
			"spec":     map[string]any{"replicas": replicas, "template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "app", "image": image}}}}},
		})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if upsertErr := server.store.Upsert("deployments", "shop", "checkout", body); upsertErr != nil {
			t.Fatal(upsertErr)
		}
		raw, exists := server.store.Get("deployments", "shop", "checkout")
		if !exists {
			t.Fatal("mutated deployment missing from fake store")
		}
		var object struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
		}
		if decodeErr := json.Unmarshal(raw, &object); decodeErr != nil {
			t.Fatal(decodeErr)
		}
		t.Logf("raw deployment: %s", raw)
		return object.Metadata.ResourceVersion
	}
	oldRV := mutate(1, 1, "example.invalid/checkout:baseline")
	baseline, status, err := service.IndexSnapshot(ctx, "Deployment")
	if err != nil || status.State != "ready" || status.Partial {
		t.Fatalf("baseline status=%+v err=%v", status, err)
	}
	newRV := mutate(2, 3, "example.invalid/checkout:v2")
	if oldRV == newRV {
		t.Fatalf("fake mutation did not increment RV: %s", oldRV)
	}
	freshClient, err := kubernetes.NewClient(kubernetes.Config{Endpoint: httpServer.URL, AllowLoopbackHTTP: true, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	freshService := kubernetes.NewService(freshClient, kubernetes.Scope{ClusterID: "fresh-boundary"}, time.Minute)
	updated, refreshed, err := freshService.IndexSnapshot(ctx, "Deployment")
	if err != nil || refreshed.State != "ready" || refreshed.Partial {
		t.Fatalf("updated status=%+v err=%v", refreshed, err)
	}
	checkout := func(snapshot kubeindex.Snapshot) kubeindex.Record {
		t.Helper()
		for _, record := range snapshot.Records {
			if record.Namespace == "shop" && record.Name == "checkout" {
				return record
			}
		}
		t.Fatal("checkout missing from projected index")
		return kubeindex.Record{}
	}
	oldRecord, newRecord := checkout(baseline), checkout(updated)
	t.Logf("raw RV %s -> %s; old indexed=%+v; new indexed=%+v", oldRV, newRV, oldRecord, newRecord)
	change, detected := kubechanges.Detect("fakekube", kubeindex.Delta{Kind: "Deployment", Op: "upsert", Old: &oldRecord, New: &newRecord}, time.Now().UTC())
	t.Logf("direct detection: detected=%v change=%+v", detected, change)
	if len(oldRecord.Images) != 1 || len(newRecord.Images) != 1 || oldRecord.Replicas != 1 || newRecord.Replicas != 3 || !detected || change.Type != kubechanges.ImageChanged || len(change.Fields) != 2 {
		t.Fatal("raw mutation reached index but image/replica detection contract failed; see boundary evidence")
	}
}

func fixtureDeploymentRecords(t *testing.T, server *Server) []kubeindex.Record {
	t.Helper()
	page, err := server.store.List("deployments", "shop", nil)
	if err != nil {
		t.Fatal(err)
	}
	records := make([]kubeindex.Record, 0, len(page.Items))
	for _, raw := range page.Items {
		var deployment struct {
			Metadata struct {
				UID             string            `json:"uid"`
				Name            string            `json:"name"`
				Namespace       string            `json:"namespace"`
				ResourceVersion string            `json:"resourceVersion"`
				Generation      int64             `json:"generation"`
				Labels          map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				Replicas int32 `json:"replicas"`
				Template struct {
					Spec struct {
						Containers []struct {
							Image string `json:"image"`
						} `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(raw, &deployment); err != nil {
			t.Fatal(err)
		}
		record := kubeindex.Record{UID: deployment.Metadata.UID, Kind: "Deployment", Namespace: deployment.Metadata.Namespace, Name: deployment.Metadata.Name, ResourceVersion: deployment.Metadata.ResourceVersion, Generation: deployment.Metadata.Generation, Labels: deployment.Metadata.Labels, Replicas: deployment.Spec.Replicas}
		for _, container := range deployment.Spec.Template.Spec.Containers {
			record.Images = append(record.Images, container.Image)
		}
		records = append(records, record)
	}
	return records
}

func ingestFixtureChanges(t *testing.T, server *Server, index *kubeindex.Index, history *kubechanges.Store, observedAt time.Time) {
	t.Helper()
	deltas, unsubscribe := index.Subscribe(16)
	defer unsubscribe()
	if err := index.Ingest("Deployment", fixtureDeploymentRecords(t, server), true, observedAt); err != nil {
		t.Fatal(err)
	}
	var changes []kubechanges.Change
	for {
		select {
		case delta := <-deltas:
			if delta.Resync {
				t.Fatal("fixture unexpectedly exceeded its delta buffer")
			}
			if change, detected := kubechanges.Detect("fakekube", delta, observedAt); detected {
				changes = append(changes, change)
			}
		default:
			if err := history.Append(changes, observedAt); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
}

func TestPopulatedScenarioTimelineSeed(t *testing.T) {
	t.Parallel()
	server, err := NewServer(Config{Scenario: "populated", Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	index := kubeindex.New(100)
	history := kubechanges.NewStore(storage.NewMemory(), kubeindex.Scope{OrgID: "harness", ClusterID: "fakekube", CredentialID: "harness-fakekube"})
	observedAt := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	query := kubechanges.Query{Namespace: "shop", Kind: "Deployment", Name: "checkout"}
	ingestFixtureChanges(t, server, index, history, observedAt)
	baseline, err := history.Query(query, observedAt)
	if err != nil || len(baseline.Items) != 0 {
		t.Fatalf("timeline baseline=%+v err=%v", baseline, err)
	}
	wanted := []string{"created", "image_changed", "replicas_changed"}
	for revisionIndex, image := range []string{"example.invalid/checkout:v1", "example.invalid/checkout:v2", "example.invalid/checkout:v2"} {
		revision, err := json.Marshal(map[string]any{
			"operation": "upsert", "resource": "deployments", "namespace": "shop", "name": "checkout",
			"object": map[string]any{
				"apiVersion": "apps/v1", "kind": "Deployment",
				"metadata": map[string]any{"uid": "deployment-checkout-shop", "generation": revisionIndex + 1, "labels": map[string]string{"app": "checkout", "app.kubernetes.io/name": "checkout"}},
				"spec":     map[string]any{"replicas": revisionIndex + 2, "selector": map[string]any{"matchLabels": map[string]string{"app": "checkout"}}, "template": map[string]any{"metadata": map[string]any{"labels": map[string]string{"app": "checkout"}}, "spec": map[string]any{"containers": []any{map[string]any{"name": "app", "image": image}}}}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/_fake/mutate", strings.NewReader(string(revision))))
		if response.Code != http.StatusOK {
			t.Fatalf("revision %d mutation status=%d", revisionIndex, response.Code)
		}
		observedAt = observedAt.Add(time.Second)
		ingestFixtureChanges(t, server, index, history, observedAt)
		page, err := history.Query(query, observedAt)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != revisionIndex+1 {
			t.Fatalf("revision %d history=%+v", revisionIndex, page.Items)
		}
		found := false
		for _, change := range page.Items {
			if string(change.Type) != wanted[revisionIndex] {
				continue
			}
			if change.Service != "checkout" || !change.At.Equal(observedAt) || change.UID != "deployment-checkout-shop" {
				t.Fatalf("timeline service/freshness mismatch: %+v", change)
			}
			if revisionIndex == 1 && (len(change.Fields) != 2 || change.Fields[0].Path != "containers.images" || change.Fields[0].From != "example.invalid/checkout:v1" || change.Fields[0].To != "example.invalid/checkout:v2" || change.Fields[1].Path != "spec.replicas" || change.Fields[1].From != "2" || change.Fields[1].To != "3") {
				t.Fatalf("image and replica fields missing: %+v", change)
			}
			if revisionIndex == 2 && (len(change.Fields) != 1 || change.Fields[0].Path != "spec.replicas" || change.Fields[0].From != "3" || change.Fields[0].To != "4") {
				t.Fatalf("replica fields missing: %+v", change)
			}
			found = true
		}
		if !found {
			t.Fatalf("revision %d missing %s: %+v", revisionIndex, wanted[revisionIndex], page.Items)
		}
	}
}

func TestPopulatedScenarioTimelineDistinctCreates(t *testing.T) {
	t.Parallel()
	server, err := NewServer(Config{Scenario: "populated", Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	index := kubeindex.New(100)
	history := kubechanges.NewStore(storage.NewMemory(), kubeindex.Scope{OrgID: "harness", ClusterID: "fakekube", CredentialID: "distinct-creates"})
	observedAt := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	query := kubechanges.Query{Namespace: "shop", Kind: "Deployment"}
	ingestFixtureChanges(t, server, index, history, observedAt)
	baseline, err := history.Query(query, observedAt)
	if err != nil || len(baseline.Items) != 0 {
		t.Fatalf("create baseline=%+v err=%v", baseline, err)
	}
	names := []string{"checkout-api", "checkout-web", "checkout-worker"}
	for _, name := range names {
		if _, exists := server.store.Get("deployments", "shop", name); exists {
			t.Fatalf("%s already exists at baseline", name)
		}
	}
	started := observedAt
	for fixtureIndex, name := range names {
		observedAt = observedAt.Add(time.Second)
		replicas := fixtureIndex + 2
		labels := map[string]string{"app": name, "app.kubernetes.io/name": name}
		mutation, err := json.Marshal(map[string]any{
			"operation": "upsert", "resource": "deployments", "namespace": "shop", "name": name,
			"object": map[string]any{
				"apiVersion": "apps/v1", "kind": "Deployment",
				"metadata": map[string]any{"name": name, "namespace": "shop", "uid": "deployment-" + name + "-shop", "generation": 1, "creationTimestamp": observedAt.Format(time.RFC3339), "labels": labels},
				"spec":     map[string]any{"replicas": replicas, "selector": map[string]any{"matchLabels": map[string]string{"app": name}}, "template": map[string]any{"metadata": map[string]any{"labels": map[string]string{"app": name}}, "spec": map[string]any{"containers": []any{map[string]any{"name": "app", "image": "example.invalid/" + name + ":v1"}}}}},
				"status":   map[string]any{"replicas": replicas, "updatedReplicas": replicas, "readyReplicas": replicas, "availableReplicas": replicas, "observedGeneration": 1},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/_fake/mutate", strings.NewReader(string(mutation))))
		if response.Code != http.StatusOK {
			t.Fatalf("create %s status=%d", name, response.Code)
		}
		ingestFixtureChanges(t, server, index, history, observedAt)
		page, err := history.Query(query, observedAt)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != fixtureIndex+1 {
			t.Fatalf("create %s history=%+v", name, page.Items)
		}
		visible := make(map[string]bool)
		for _, change := range page.Items {
			if change.Type == kubechanges.Created && change.Namespace == "shop" && change.Kind == "Deployment" {
				if change.Service != change.Name || change.UID != "deployment-"+change.Name+"-shop" || !change.At.After(started) || change.At.After(observedAt) {
					t.Fatalf("create identity/freshness mismatch: %+v", change)
				}
				visible[change.Name] = true
			}
		}
		for _, prior := range names[:fixtureIndex+1] {
			if !visible[prior] {
				t.Fatalf("create %s missing: %+v", prior, page.Items)
			}
		}
	}
}

func TestPopulatedScenarioTrafficMetricEndpoint(t *testing.T) {
	for _, scenario := range []string{"populated", "triage"} {
		server, err := NewServer(Config{Scenario: scenario})
		if err != nil {
			t.Fatal(err)
		}
		server.startedAt = time.Now().Add(-30 * time.Second)
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/_fake/traffic-metrics", nil))
		if scenario == "triage" {
			if response.Code != http.StatusNotFound {
				t.Fatal("traffic generator exposed outside populated scenario")
			}
			continue
		}
		if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "text/plain; version=0.0.4" || !strings.Contains(response.Body.String(), "istio_requests_total{") || !strings.Contains(response.Body.String(), "istio_request_duration_milliseconds_bucket{") {
			t.Fatal("traffic fixture endpoint did not expose Prometheus counters")
		}
	}
}

func TestPopulatedScenarioServiceInventories(t *testing.T) {
	server, err := NewServer(Config{Scenario: "populated", Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: httpServer.URL, AllowLoopbackHTTP: true, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{ClusterID: "fakekube"}, time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	releases, err := service.Releases(ctx, kubernetes.HelmReleaseOptions{})
	if err != nil || len(releases.Items) != 1 || releases.Items[0].Current.Revision != 2 || releases.Items[0].Current.Status != "deployed" || len(releases.Items[0].History) != 2 {
		t.Fatalf("releases=%+v err=%v", releases, err)
	}
	history, err := service.Release(ctx, "shop", "checkout")
	if err != nil || len(history.History) != 2 {
		t.Fatalf("history=%+v err=%v", history, err)
	}
	apps, err := service.GitOpsApps(ctx, kubernetes.GitOpsAppOptions{})
	if err != nil || !apps.Available || len(apps.Items) != 2 {
		t.Fatalf("apps=%+v err=%v", apps, err)
	}
	for _, app := range apps.Items {
		if app.Health == "" || app.Sync == "" || app.Revision == "" {
			t.Fatalf("GitOps status not projected: %+v", app)
		}
	}
	rollouts, err := service.Rollouts(ctx, kubernetes.RolloutListOptions{})
	if err != nil || !rollouts.Available || len(rollouts.Items) != 1 {
		t.Fatalf("rollouts=%+v err=%v", rollouts, err)
	}
	rollout := rollouts.Items[0]
	if rollout.Strategy != "canary" || rollout.Step != 1 || rollout.TotalSteps != 2 || rollout.Weight != 50 || rollout.Phase != "Progressing" || rollout.StableRS != "checkout-stable" || rollout.CanaryRS != "checkout-canary" {
		t.Fatalf("rollout progress not projected: %+v", rollout)
	}
}

func TestDiscoveryOnlyAdvertisesSeededGitOpsResources(t *testing.T) {
	for _, test := range []struct {
		scenario string
		wantCRD  bool
	}{{"triage", false}, {"gitops", true}, {"populated", true}} {
		server, err := NewServer(Config{Scenario: test.scenario})
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/apis", nil))
		containsCRD := strings.Contains(response.Body.String(), "argoproj.io")
		if containsCRD != test.wantCRD {
			t.Errorf("scenario %q CRD discovery=%v, want %v", test.scenario, containsCRD, test.wantCRD)
		}
		if test.wantCRD {
			response = httptest.NewRecorder()
			server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/apis/argoproj.io/v1alpha1", nil))
			if !strings.Contains(response.Body.String(), `"name":"applications"`) || !strings.Contains(response.Body.String(), `"name":"rollouts"`) {
				t.Fatalf("GitOps discovery response=%s", response.Body.String())
			}
		}
	}
}

func TestStaleContinuationReturnsGone(t *testing.T) {
	server, err := NewServer(Config{Scenario: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.store.Upsert("pods", "payments", "checkout-api-1", json.RawMessage(`{"kind":"Pod"}`)); err != nil {
		t.Fatal(err)
	}
	first := httptest.NewRecorder()
	server.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/payments/pods?limit=1", nil))
	var page struct {
		Metadata struct {
			Continue string `json:"continue"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &page); err != nil || page.Metadata.Continue == "" {
		t.Fatalf("first list=%s err=%v", first.Body.String(), err)
	}
	if err := server.store.Upsert("pods", "payments", "checkout-api-2", json.RawMessage(`{"kind":"Pod"}`)); err != nil {
		t.Fatal(err)
	}
	continued := httptest.NewRecorder()
	server.ServeHTTP(continued, httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/payments/pods?limit=1&continue="+page.Metadata.Continue, nil))
	if continued.Code != http.StatusGone {
		t.Fatalf("stale continuation status=%d body=%s", continued.Code, continued.Body.String())
	}
}

func TestWatchBookmarkExpiredVersionAndLimitedRBAC(t *testing.T) {
	server, err := NewServer(Config{Scenario: "limited-rbac"})
	if err != nil {
		t.Fatal(err)
	}
	bookmark := httptest.NewRecorder()
	server.ServeHTTP(bookmark, httptest.NewRequest(http.MethodGet, "/api/v1/pods?watch=1&allowWatchBookmarks=true", nil))
	var event struct {
		Type string `json:"type"`
	}
	if bookmark.Code != http.StatusOK || json.Unmarshal(bookmark.Body.Bytes(), &event) != nil || event.Type != "BOOKMARK" {
		t.Fatalf("bookmark status=%d body=%s", bookmark.Code, bookmark.Body.String())
	}
	expired := httptest.NewRecorder()
	server.ServeHTTP(expired, httptest.NewRequest(http.MethodGet, "/api/v1/pods?watch=1&resourceVersion=expired", nil))
	if expired.Code != http.StatusGone {
		t.Fatalf("expired watch status=%d", expired.Code)
	}
	for _, path := range []string{"/api/v1/nodes", "/api/v1/namespaces/shop/secrets"} {
		denied := httptest.NewRecorder()
		server.ServeHTTP(denied, httptest.NewRequest(http.MethodGet, path, nil))
		if denied.Code != http.StatusForbidden {
			t.Errorf("limited-RBAC path %s status=%d", path, denied.Code)
		}
	}
}

func TestScaleAndFaultScenariosAreDeterministic(t *testing.T) {
	scale, err := NewServer(Config{Scenario: "scale", Pods: 501, Namespaces: 2, Seed: 23})
	if err != nil || scale.store.Count("pods") != 501 || scale.store.Count("namespaces") != 2 {
		t.Fatalf("scale fixture pods=%d namespaces=%d err=%v", scale.store.Count("pods"), scale.store.Count("namespaces"), err)
	}

	partial, err := NewServer(Config{Scenario: "fault-partial-pods", Pods: 501, Namespaces: 1, Seed: 23})
	if err != nil {
		t.Fatal(err)
	}
	first := httptest.NewRecorder()
	partial.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/load-0000/pods?limit=500", nil))
	var page struct {
		Metadata struct {
			Continue string `json:"continue"`
		} `json:"metadata"`
	}
	if first.Code != http.StatusOK || json.Unmarshal(first.Body.Bytes(), &page) != nil || page.Metadata.Continue == "" {
		t.Fatalf("first scale page status=%d body=%s", first.Code, first.Body.String())
	}
	continued := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/load-0000/pods?limit=500&continue="+page.Metadata.Continue, nil)
	partial.ServeHTTP(continued, request)
	if continued.Code != http.StatusServiceUnavailable {
		t.Fatalf("partial-page fault status=%d body=%s", continued.Code, continued.Body.String())
	}

	forbidden, err := NewServer(Config{Scenario: "fault-forbidden-secret"})
	if err != nil {
		t.Fatal(err)
	}
	secretRequest := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/payments/secrets", nil)
	secretRequest.Header.Set("Accept", "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1")
	secretResponse := httptest.NewRecorder()
	forbidden.ServeHTTP(secretResponse, secretRequest)
	if secretResponse.Code != http.StatusForbidden {
		t.Fatalf("forbidden metadata scenario status=%d", secretResponse.Code)
	}
}

func TestTableAcceptReturnsKubernetesTable(t *testing.T) {
	server, err := NewServer(Config{Scenario: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/payments/pods", nil)
	request.Header.Set("Accept", "application/json;as=Table;g=meta.k8s.io;v=v1")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"kind":"Table"`) {
		t.Fatalf("table response status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestQuiesceBarrierAttributesArrivalsAndDefaultsOff(t *testing.T) {
	server, err := NewServer(Config{Scenario: "triage"})
	if err != nil {
		t.Fatal(err)
	}
	// Off by default: a normal read is not held.
	open := httptest.NewRecorder()
	server.ServeHTTP(open, httptest.NewRequest(http.MethodGet, "/api", nil))
	if open.Code != http.StatusOK {
		t.Fatalf("default read status=%d", open.Code)
	}
	hold := httptest.NewRecorder()
	server.ServeHTTP(hold, httptest.NewRequest(http.MethodPost, "/_fake/quiesce", strings.NewReader(`{"hold":true}`)))
	if hold.Code != http.StatusOK {
		t.Fatalf("quiesce on status=%d body=%s", hold.Code, hold.Body.String())
	}
	done := make(chan int, 1)
	go func() {
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/payments/pods", nil))
		done <- response.Code
	}()
	deadline := time.Now().Add(2 * time.Second)
	var status QuiesceStatus
	for time.Now().Before(deadline) {
		probe := httptest.NewRecorder()
		server.ServeHTTP(probe, httptest.NewRequest(http.MethodGet, "/_fake/quiesce", nil))
		if json.Unmarshal(probe.Body.Bytes(), &status) == nil && status.Arrivals == 1 && status.Blocked == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if status.Arrivals != 1 || status.Blocked != 1 || !status.Active {
		t.Fatalf("barrier did not hold the request: %+v", status)
	}
	release := httptest.NewRecorder()
	server.ServeHTTP(release, httptest.NewRequest(http.MethodPost, "/_fake/quiesce", strings.NewReader(`{"hold":false}`)))
	if release.Code != http.StatusOK {
		t.Fatalf("quiesce off status=%d", release.Code)
	}
	if code := <-done; code != http.StatusOK {
		t.Fatalf("released request status=%d", code)
	}
	final := httptest.NewRecorder()
	server.ServeHTTP(final, httptest.NewRequest(http.MethodGet, "/_fake/quiesce", nil))
	if json.Unmarshal(final.Body.Bytes(), &status) != nil || status.Active || status.Arrivals != 1 || status.Blocked != 0 {
		t.Fatalf("final barrier status=%s", final.Body.String())
	}
}

// TestResponsesCarryNonHTMLContentTypeAndNoSniff checks that a body written
// without a content type is labelled plain text, that every response turns
// off content sniffing, and that a handler's own JSON type is kept.
func TestResponsesCarryNonHTMLContentTypeAndNoSniff(t *testing.T) {
	t.Parallel()
	recorder := httptest.NewRecorder()
	untyped := &countingWriter{ResponseWriter: recorder}
	if _, err := untyped.Write([]byte("<script>alert(1)</script>")); err != nil {
		t.Fatal(err)
	}
	if got := recorder.Result().Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("untyped body Content-Type = %q, want plain text", got)
	}
	if got := recorder.Result().Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("untyped body X-Content-Type-Options = %q, want nosniff", got)
	}

	server, err := NewServer(Config{Scenario: "crash-evidence"})
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		path, contentType string
		status            int
	}{
		{"/version", "application/json", http.StatusOK},
		{"/not-a-kubernetes-path/%3Cscript%3E", "text/plain; charset=utf-8", http.StatusNotFound},
	} {
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, check.path, nil))
		response := recorder.Result()
		if response.StatusCode != check.status {
			t.Errorf("%s status = %d, want %d", check.path, response.StatusCode, check.status)
		}
		if got := response.Header.Get("Content-Type"); got != check.contentType {
			t.Errorf("%s Content-Type = %q, want %q", check.path, got, check.contentType)
		}
		if got := response.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s X-Content-Type-Options = %q, want nosniff", check.path, got)
		}
	}
}
