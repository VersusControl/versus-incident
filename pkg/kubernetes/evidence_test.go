package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	_ "github.com/VersusControl/versus-incident/pkg/storage/sqlitedriver"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

func TestRetainedBreakLogSelectionKeepsIndependentUserWindow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("retained logs called Kubernetes")
		http.Error(w, "offline", 503)
	}))
	defer server.Close()
	service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "window"})
	provider := storage.NewMemory()
	defer provider.Close()
	service.SetChangeStorage(provider)
	service.SetScrubber(breakLogScrubber{})
	service.changes.evidenceEnabled = true
	center := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	scope := storage.EvidenceScope{OrgID: "default", ClusterID: "window", ClusterUID: "physical"}
	issue := Issue{Root: ObjectRef{UID: "root", Kind: "Pod", Namespace: "shop", Name: "app"}, Rule: "pod.crash_loop", Severity: "warning", Broken: true, BrokeAt: &center}
	raw, _ := json.Marshal(issue)
	batch := storage.EvidenceBatch{ID: "stored", At: center, Epoch: "stable", Principal: service.historyPrincipal(), Authority: map[string]storage.EvidenceAuthority{"Pod": {State: "allowed", ProvedAt: center}},
		Issues: []storage.EvidenceIssue{{Key: "root", UID: "root", Kind: "Pod", Namespace: "shop", AuthorizationKind: "Pod", Rule: issue.Rule, Broken: true, Payload: raw}}}
	if err := provider.(storage.EvidenceStore).CommitEvidence(t.Context(), scope, batch); err != nil {
		t.Fatal(err)
	}
	if err := service.rememberHistoryScope(scope); err != nil {
		t.Fatal(err)
	}
	root, err := service.persistedRootContext(t.Context(), IssueOptions{Namespace: "shop", RootUID: "root"})
	if err != nil || root.RootContext == nil {
		t.Fatalf("missing retained occurrence: %+v %v", root, err)
	}
	id := root.RootContext.Occurrence.OccurrenceID
	for _, selector := range []struct {
		id     string
		center time.Time
	}{{id, center.Add(30 * time.Minute)}, {id, time.Time{}}, {"", center}} {
		query := breaklogs.Query{Namespace: "shop", RootUID: "root", OccurrenceID: selector.id, Center: selector.center, From: center.Add(10 * time.Minute), To: center.Add(15 * time.Minute)}
		selected, err := service.resolveBreakLogSelection(t.Context(), query, breaklogs.State{})
		if err != nil || !selected.Center.Equal(center) || !selected.From.Equal(query.From) || !selected.To.Equal(query.To) {
			t.Fatalf("selection changed window: %+v %v", selected, err)
		}
		page, err := service.BreakLogs(t.Context(), query)
		if err != nil || !page.Window.From.Equal(query.From) || !page.Window.To.Equal(query.To) {
			t.Fatalf("retained log window rejected: %+v %v", page, err)
		}
	}
}

func TestHistoryDenialsRequireCollectionAndRespectNamespace(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("denial metadata called Kubernetes")
		http.Error(w, "offline", 503)
	}))
	defer server.Close()
	service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "denials"})
	provider := storage.NewMemory()
	service.SetChangeStorage(provider)
	service.changes.evidenceEnabled = true
	scope := storage.EvidenceScope{OrgID: "default", ClusterID: "denials", ClusterUID: "physical"}
	at := time.Now().UTC().Add(-time.Minute)
	if err := provider.(storage.EvidenceStore).CommitEvidence(t.Context(), scope, storage.EvidenceBatch{ID: "proof", At: at, Epoch: "stable", Principal: service.historyPrincipal(), Authority: map[string]storage.EvidenceAuthority{"Pod": {State: "allowed", ProvedAt: at}}}); err != nil {
		t.Fatal(err)
	}
	if err := service.rememberHistoryScope(scope); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/namespaces/shop/pods/pod/log", "/api/v1/namespaces/shop/pods/pod", "/apis/unrelated/v1/pods"} {
		service.denyHistoryAuthority(t.Context(), path, false)
		if err := service.persistedPodAuthority(t.Context(), "shop"); err != nil {
			t.Fatalf("non-LIST denial revoked history: %s %v", path, err)
		}
	}
	service.denyHistoryAuthority(t.Context(), "/api/v1/namespaces/shop/pods?limit=1", false)
	if err := service.persistedPodAuthority(t.Context(), "shop"); !errors.Is(err, errHistoryAuthority) {
		t.Fatalf("namespace revoke not enforced: %v", err)
	}
	if err := service.persistedPodAuthority(t.Context(), "ops"); err != nil {
		t.Fatalf("namespace revoke became global: %v", err)
	}
	cp, err := provider.(storage.EvidenceStore).EvidenceCheckpoint(t.Context(), scope)
	if err != nil || cp.Authority["Pod"].State != "allowed" || cp.Authority["Pod@shop"].State != "denied" {
		t.Fatalf("wrong persisted namespace proof: %+v %v", cp, err)
	}
}

func TestEvidenceHeartbeatConfigurationSurvivesScopedCopies(t *testing.T) {
	service := NewService(nil, Scope{OrgID: "default", ClusterID: "heartbeat"}, 0)
	registry := NewServiceRegistry(service)
	for _, invalid := range []string{"-1s", "0", "500ms", "25h", "invalid"} {
		if err := registry.SetEvidenceHeartbeat(invalid); !errors.Is(err, ErrInvalidArguments) {
			t.Fatalf("invalid heartbeat accepted: %q %v", invalid, err)
		}
	}
	if err := registry.SetEvidenceHeartbeat("30s"); err != nil {
		t.Fatal(err)
	}
	if service.evidenceHeartbeat != 30*time.Second || service.Scoped(service.Scope()).evidenceHeartbeat != 30*time.Second {
		t.Fatal("heartbeat dropped by scoped clone")
	}
}

func TestHistoricalIssueCountersAreFirstPageAggregates(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("history called Kubernetes")
		http.Error(w, "offline", 503)
	}))
	defer server.Close()
	service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "counts"})
	provider := storage.NewMemory()
	service.SetChangeStorage(provider)
	service.changes.evidenceEnabled = true
	at := time.Now().UTC().Add(-time.Minute)
	scope := storage.EvidenceScope{OrgID: "default", ClusterID: "counts", ClusterUID: "physical"}
	batch := storage.EvidenceBatch{ID: "counts", At: at, Epoch: "stable", Principal: service.historyPrincipal(), Authority: map[string]storage.EvidenceAuthority{"Pod": {State: "allowed", ProvedAt: at}}}
	for i := 0; i < 7; i++ {
		uid := fmt.Sprintf("root-%d", i)
		issue := Issue{Root: ObjectRef{UID: uid, Kind: "Pod", Namespace: "shop"}, Rule: "pod.crash_loop", Severity: "warning", Broken: i%2 == 0}
		raw, _ := json.Marshal(issue)
		batch.Issues = append(batch.Issues, storage.EvidenceIssue{Key: uid, UID: uid, Kind: "Pod", Namespace: "shop", Rule: issue.Rule, AuthorizationKind: "Pod", Broken: issue.Broken, Payload: raw})
	}
	if err := provider.(storage.EvidenceStore).CommitEvidence(t.Context(), scope, batch); err != nil {
		t.Fatal(err)
	}
	if err := service.rememberHistoryScope(scope); err != nil {
		t.Fatal(err)
	}
	query := IssueOptions{Since: at.Add(-time.Minute), Until: time.Now().UTC(), Limit: 2}
	page, err := service.Issues(t.Context(), query)
	if err != nil || len(page.Items) != 2 || page.Totals["warning"] != 7 || page.Broken.Total != 4 || page.Next == "" {
		t.Fatalf("first-page aggregates=%+v %v", page, err)
	}
	query.Cursor = page.Next
	next, err := service.Issues(t.Context(), query)
	if err != nil || len(next.Items) != 2 || len(next.Totals) != 0 || next.Broken.Total != 0 {
		t.Fatalf("continuation re-counted=%+v %v", next, err)
	}
}

func TestCommitNotificationsAreBoundedAndFollowDurableCommit(t *testing.T) {
	service := NewService(nil, Scope{OrgID: "default", ClusterID: "events"}, 0)
	provider := storage.NewMemory()
	service.SetChangeStorage(provider)
	service.changes.evidenceEnabled = true
	wakeup, stop, err := service.SubscribeCommitNotifications()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	scope := storage.EvidenceScope{OrgID: "default", ClusterID: "events", ClusterUID: "physical"}
	at := time.Now().UTC()
	batch := storage.EvidenceBatch{ID: "capture:committed", At: at, Epoch: "stable", Records: []storage.EvidenceRecord{{ID: "event", Type: "change", At: at, ObservedAt: at, Epoch: "stable", Payload: json.RawMessage(`{}`)}}}
	if err = service.commitEvidence(t.Context(), inventoryGeneration{EvidenceScope: scope, EvidenceBatch: &batch}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wakeup:
		cp, err := provider.(storage.EvidenceStore).EvidenceCheckpoint(t.Context(), scope)
		if err != nil || cp.ID != batch.ID || cp.CommitRevision == 0 {
			t.Fatal("notification preceded durable checkpoint")
		}
	default:
		t.Fatal("committed evidence did not wake subscribers")
	}
	batch.ID, batch.Expected, batch.Records[0].Payload = "capture:invalid", batch.ID, json.RawMessage(`invalid`)
	if err = service.commitEvidence(t.Context(), inventoryGeneration{EvidenceScope: scope, EvidenceBatch: &batch}); err == nil {
		t.Fatal("invalid commit accepted")
	}
	select {
	case <-wakeup:
		t.Fatal("failed commit notified subscribers")
	default:
	}
	cleanups := []func(){}
	for i := 1; i < 32; i++ {
		_, cleanup, err := service.SubscribeCommitNotifications()
		if err != nil {
			t.Fatal(err)
		}
		cleanups = append(cleanups, cleanup)
	}
	if _, _, err = service.SubscribeCommitNotifications(); !errors.Is(err, ErrIndexStreamBusy) {
		t.Fatalf("unbounded subscribers: %v", err)
	}
	for _, cleanup := range cleanups {
		cleanup()
	}
}

func TestPersistedHistorySurvivesAPIBlackholeAndRejectsAuthorityChanges(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "saved"})
	provider := storage.NewMemory()
	service.SetChangeStorage(provider)
	service.changes.evidenceEnabled = true
	scope := storage.EvidenceScope{OrgID: "default", ClusterID: "saved", ClusterUID: "physical"}
	at := time.Now().UTC().Add(-time.Hour)
	issue := Issue{Root: ObjectRef{UID: "root", Kind: "Deployment", Namespace: "shop", Name: "api"}, Rule: "pod.crash_loop", Severity: "warning", Broken: true, BrokeAt: &at}
	raw, _ := json.Marshal(issue)
	batch := storage.EvidenceBatch{ID: "saved", At: at, Epoch: "stable", Principal: service.historyPrincipal(), Authority: map[string]storage.EvidenceAuthority{"Pod": {State: "allowed", ProvedAt: at}}, Issues: []storage.EvidenceIssue{{Key: "root-rule", AuthorizationKind: "Pod", Kind: "Deployment", Namespace: "shop", UID: "root", Rule: issue.Rule, Broken: true, Payload: raw}}}
	store := provider.(storage.EvidenceStore)
	if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
		t.Fatal(err)
	}
	if err := service.rememberHistoryScope(scope); err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	timeline, err := service.Timeline(t.Context(), TimelineQuery{Since: at.Add(-time.Minute), Until: time.Now().UTC()})
	if err != nil || len(timeline.Items) != 1 {
		t.Fatalf("saved timeline=%+v err=%v", timeline, err)
	}
	page, err := service.Issues(t.Context(), IssueOptions{Context: "persisted", Namespace: "shop", RootUID: "root"})
	if err != nil || page.RootContext == nil {
		t.Fatalf("indexed root=%+v err=%v", page, err)
	}
	id := page.RootContext.Occurrence.OccurrenceID
	page, err = service.Issues(t.Context(), IssueOptions{Context: "persisted", Namespace: "shop", RootUID: "root", OccurrenceID: id})
	if err != nil || page.SelectionStatus != "resolved" {
		t.Fatalf("point occurrence=%+v %v", page, err)
	}
	if _, err = service.Issues(t.Context(), IssueOptions{Context: "persisted", Namespace: "shop", RootUID: "another-root", OccurrenceID: id}); !errors.Is(err, errHistoryMismatch) {
		t.Fatalf("identity mismatch accepted: %v", err)
	}
	if calls.Load() != before {
		t.Fatalf("history made %d Kubernetes requests", calls.Load()-before)
	}
	service.rememberHistoryDenials(scope, service.historyPrincipal(), map[string]storage.EvidenceAuthority{"Pod": {State: "denied", ProvedAt: time.Now().UTC()}})
	if _, err = service.Issues(t.Context(), IssueOptions{Context: "persisted", Namespace: "shop", RootUID: "root", OccurrenceID: id}); !errors.Is(err, errHistoryAuthority) {
		t.Fatalf("unpersisted positive denial replayed: %v", err)
	}
	if err := provider.(storage.EvidenceAuthorityStore).SetEvidenceAuthority(t.Context(), scope, service.historyPrincipal(), map[string]storage.EvidenceAuthority{"Pod": {State: "denied", ProvedAt: time.Now().UTC()}}); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Issues(t.Context(), IssueOptions{Context: "persisted", Namespace: "shop", RootUID: "root", OccurrenceID: id}); !errors.Is(err, errHistoryAuthority) {
		t.Fatalf("positive denial replayed: %v", err)
	}
	if calls.Load() != before {
		t.Fatal("denied history made a Kubernetes request")
	}
}

func TestEvidenceAdmissionWithInFlightChangesAndUIDLessNodeWarning(t *testing.T) {
	for _, scenario := range []string{"in-flight-change", "node-warning-without-uid", "both"} {
		t.Run(scenario, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{}})
			}))
			defer server.Close()
			service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "cluster"})
			provider := storage.NewMemory()
			service.SetChangeStorage(provider)
			service.changes.evidenceEnabled = true
			started := time.Now().UTC().Add(-time.Minute)
			completed := started.Add(12 * time.Second)
			kinds := map[string]kubeindex.KindStatus{}
			for kind := range indexedResourceIDs {
				kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: started, CompletedAt: completed}
			}

			records := []kubeindex.Record{
				{Kind: "Namespace", Name: "kube-system", UID: "physical"},
				{Kind: "Deployment", Namespace: "shop", Name: "api", UID: "root", CreatedAt: started.Add(-time.Hour)},
				{Kind: "ReplicaSet", Namespace: "shop", Name: "api-revision", UID: "revision", Owners: []kubeindex.OwnerRef{{Kind: "Deployment", UID: "root", Controller: true}}},
				{Kind: "Pod", Namespace: "shop", Name: "api-0", UID: "pod", CreatedAt: started.Add(-time.Hour), Owners: []kubeindex.OwnerRef{{Kind: "ReplicaSet", UID: "revision", Controller: true}}, Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", RestartCount: 2, TerminatedAt: started.Add(-time.Second)}}},
			}
			if scenario != "node-warning-without-uid" {
				records = append(records, kubeindex.Record{Kind: "Pod", Namespace: "shop", Name: "new-pod", UID: "new-pod", CreatedAt: started.Add(8 * time.Second)})
			}
			if scenario != "in-flight-change" {
				// Kubelet Node Events can have an involvedObject name but no UID.
				records = append(records, kubeindex.Record{Kind: "Event", Namespace: "default", Name: "node-warning", UID: "event", EventType: "Warning", EventCount: 5, EventFirstAt: started.Add(-time.Second), EventLastAt: started, Target: &kubeindex.OwnerRef{Kind: "Node", Name: "worker"}, Summary: map[string]string{"type": "Warning", "count": "5"}})
			}
			generation := inventoryGeneration{View: kubeindex.Snapshot{Kinds: kinds, Records: records}}
			if err := service.prepareEvidence(t.Context(), &generation, inventoryGeneration{}); err != nil {
				t.Fatalf("unrelated observation blocked occurrence admission: %v", err)
			}
			if !generation.EvidenceBatch.At.Equal(completed) || !generation.EvidenceBatch.CoveredThrough.Equal(started) {
				t.Fatalf("completion must bound evidence without advancing coverage: %+v", generation.EvidenceBatch)
			}
			warning := false
			for _, issue := range generation.EvidenceBatch.Issues {
				if issue.Rule == "event.warning" {
					warning = true
					if issue.Kind != "Event" || issue.UID != "event" || issue.AuthorizationKind != "Event" {
						t.Fatalf("UID-less target invented an owner: %+v", issue)
					}
				}
			}
			if scenario != "in-flight-change" && !warning {
				t.Fatal("UID-less warning was discarded")
			}
			if err := service.commitEvidence(t.Context(), generation); err != nil {
				t.Fatal(err)
			}
			page, err := provider.(storage.EvidenceStore).QueryEvidence(t.Context(), generation.EvidenceScope, storage.EvidenceQuery{Since: started.Add(-time.Minute), Until: time.Now().UTC(), Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, record := range page.Items {
				if record.Type == "issue_opened" && record.RootUID == "root" && record.Rule == "pod.crash_loop" {
					var issue storage.EvidenceIssue
					if err := json.Unmarshal(record.Payload, &issue); err != nil || issue.OccurrenceID == "" {
						t.Fatalf("missing persisted occurrence: %+v %v", issue, err)
					}
					found = true
				}
			}
			if !found {
				t.Fatal("CrashLoop occurrence not persisted")
			}
		})
	}
}

func TestCaptureEvidenceLifecycleSurvivesRestartAndDeletedInventory(t *testing.T) {
	var forbidden atomic.Bool
	var replaced atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if forbidden.Load() {
			http.Error(w, "forbidden", 403)
			return
		}
		if r.URL.Path == "/api/v1/namespaces/kube-system" {
			uid := "physical-cluster"
			if replaced.Load() {
				uid = "different-cluster"
			}
			writeJSON(w, map[string]any{"metadata": map[string]any{"uid": uid}})
			return
		}
		if r.URL.Path == "/api/v1/namespaces" {
			uid := "physical-cluster"
			if replaced.Load() {
				uid = "different-cluster"
			}
			writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]string{"uid": uid, "name": "kube-system"}}}})
			return
		}
		writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{}})
	}))
	defer server.Close()
	dir := t.TempDir()
	provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	service := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(provider)
	service.changes.evidenceEnabled = true
	origin := time.Now().UTC().Add(-10 * time.Minute)
	generation := func(at time.Time, broken, partial bool) inventoryGeneration {
		kinds := map[string]kubeindex.KindStatus{}
		for kind := range indexedResourceIDs {
			kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: at, CompletedAt: at}
		}
		records := []kubeindex.Record{{UID: "physical-cluster", Kind: "Namespace", Name: "kube-system"}}
		if broken {
			records = append(records, kubeindex.Record{UID: "pod-uid", Kind: "Pod", Namespace: "shop", Name: "api", Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", RestartCount: 2}}})
		}
		if partial {
			state := kinds["Pod"]
			state.State, state.Partial, state.Error = "error", true, "unavailable"
			kinds["Pod"] = state
		}
		return inventoryGeneration{Revision: at.Format(time.RFC3339Nano), View: kubeindex.Snapshot{Kinds: kinds, Records: records}}
	}
	previous := inventoryGeneration{}
	for i, sample := range []struct{ broken, partial bool }{{true, false}, {true, false}, {false, true}, {false, false}, {true, false}} {
		current := generation(origin.Add(time.Duration(i)*10*time.Second), sample.broken, sample.partial)
		if err = service.prepareEvidence(t.Context(), &current, previous); err != nil {
			t.Fatal(err)
		}
		if err = service.commitEvidence(t.Context(), current); err != nil {
			t.Fatal(err)
		}
		if err = service.commitEvidence(t.Context(), current); err != nil {
			t.Fatal(err)
		}
		previous = current
	}
	scope := storage.EvidenceScope{OrgID: "org", ClusterID: "cluster", ClusterUID: "physical-cluster"}
	journal, err := provider.(storage.EvidenceStore).QueryEvidence(t.Context(), scope, storage.EvidenceQuery{Since: origin.Add(-time.Minute), Until: time.Now().UTC(), Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	opened, resolved, knownGaps := 0, 0, 0
	occurrences := map[string]bool{}
	for _, record := range journal.Items {
		if record.Type == "coverage_gap" && record.Kind == "Pod" {
			knownGaps++
		}
		if record.Rule != "pod.crash_loop" {
			continue
		}
		switch record.Type {
		case "issue_opened":
			opened++
			var issue storage.EvidenceIssue
			if err = json.Unmarshal(record.Payload, &issue); err != nil {
				t.Fatal(err)
			}
			occurrences[issue.OccurrenceID] = true
		case "issue_resolved":
			resolved++
			if !record.At.Equal(origin.Add(30 * time.Second)) {
				t.Fatal("partial inventory falsely resolved an issue")
			}
		}
	}
	if knownGaps == 0 {
		t.Fatal("known short capture failure was silently marked complete on recovery")
	}
	if opened != 2 || resolved != 1 || len(occurrences) != 2 {
		t.Fatalf("lifecycle opened=%d resolved=%d occurrences=%d", opened, resolved, len(occurrences))
	}
	restartedProvider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	restarted := newTestService(t, server.URL, service.Scope())
	restarted.SetChangeStorage(restartedProvider)
	restarted.changes.evidenceEnabled = true
	// There is no live inventory at all in this successor. History is separately authorized.
	timeline, err := restarted.Timeline(t.Context(), TimelineQuery{Since: origin.Add(-30 * 24 * time.Hour), Until: time.Now().UTC(), Namespace: "shop", Limit: 500})
	if err != nil || len(timeline.Items) == 0 {
		t.Fatalf("history depends on live inventory: %v items=%d", err, len(timeline.Items))
	}
	issues, err := restarted.Issues(t.Context(), IssueOptions{Since: origin.Add(-time.Minute), Until: time.Now().UTC(), Namespace: "shop"})
	if err != nil || len(issues.Items) == 0 {
		t.Fatalf("issue observations unavailable after restart: %v", err)
	}
	forbidden.Store(true)
	proofCtx, proofCancel := restarted.credentialContext(t.Context())
	var deniedList struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := restarted.client.GetMetadataJSON(proofCtx, "/api/v1/pods", &deniedList); !errors.Is(err, ErrForbidden) {
		t.Fatal("collection did not witness revocation", err)
	}
	proofCancel()
	if page, err := restarted.Timeline(t.Context(), TimelineQuery{Since: origin.Add(-time.Minute), Until: time.Now().UTC(), Namespace: "shop"}); len(page.Items) != 0 || err != nil && !errors.Is(err, errHistoryAuthority) {
		t.Fatal("reduced permission exposed history")
	}
	forbidden.Store(false)
	replaced.Store(true)
	reviewHistoryCycle(t, restarted)
	if page, err := restarted.Timeline(t.Context(), TimelineQuery{Since: origin.Add(-time.Minute), Until: time.Now().UTC(), Namespace: "shop"}); err != nil || len(page.Items) != 0 {
		t.Fatal("reused configured cluster identity merged physical clusters")
	}
	// No legacy blob participates in the new read path.
	legacyChange := Change{ID: "legacy", Cluster: "cluster", Kind: "Pod", UID: "legacy-pod", Name: "old", Type: "created", At: origin}
	if err = kubechanges.NewStore(provider, service.indexScope()).Append([]Change{legacyChange}, origin); err != nil {
		t.Fatal(err)
	}
	replaced.Store(false)
	reviewHistoryCycle(t, restarted)
	afterLegacy, err := restarted.Timeline(t.Context(), TimelineQuery{Since: origin.Add(-time.Minute), Until: time.Now().UTC(), Namespace: "shop", Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range afterLegacy.Items {
		if item.ID == "change:legacy" {
			t.Fatal("legacy history was imported or dual-read")
		}
	}

}

func TestEvidenceFenceRejectsRetiredInventoryPublication(t *testing.T) {
	provider := storage.NewMemory()
	store := provider.(storage.EvidenceStore)
	scope := storage.EvidenceScope{OrgID: "org", ClusterID: "cluster", ClusterUID: "physical"}
	if err := provider.WriteBlob("kubernetes/inventory/test", []byte("successor")); err != nil {
		t.Fatal(err)
	}
	batch := storage.EvidenceBatch{ID: "stale", At: time.Now().UTC(), Epoch: "retired", GuardKey: "kubernetes/inventory/test", GuardExpected: []byte("retired")}
	if err := store.CommitEvidence(t.Context(), scope, batch); !errors.Is(err, storage.ErrEvidenceConflict) {
		t.Fatalf("stale publication committed: %v", err)
	}
	checkpoint, err := store.EvidenceCheckpoint(t.Context(), scope)
	if err != nil || checkpoint.ID != "" {
		t.Fatal("retired writer advanced checkpoint")
	}
}

func TestCandidateCloneCannotMutatePublishedRecordsOrObservationTime(t *testing.T) {
	origin := time.Now().UTC().Add(-time.Minute)
	original := inventoryGeneration{View: kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{"Pod": {State: "ready", ObservedAt: origin}}, Records: []kubeindex.Record{{UID: "pod", Kind: "Pod", Summary: map[string]string{"phase": "Running"}}}}, NamespaceProof: map[string]time.Time{"shop": origin}}
	candidate, err := cloneInventoryGeneration(original)
	if err != nil {
		t.Fatal(err)
	}
	candidate.View.Records[0].Summary["phase"] = "Failed"
	candidate.NamespaceProof["other"] = time.Now()
	if original.View.Records[0].Summary["phase"] != "Running" || len(original.NamespaceProof) != 1 || !snapshotObservedAt(original).Equal(origin) {
		t.Fatal("candidate changed committed data")
	}
	service := newTestService(t, "http://127.0.0.1:12345", Scope{ClusterID: "cluster"})
	seedInventory(t, service, original.View.Records)
	service.changes.inventories[service.indexScope()].generation = original
	first, err := service.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !first.ObservedAt.Equal(origin) || !second.ObservedAt.Equal(first.ObservedAt) {
		t.Fatal("GET advanced snapshot time")
	}
}

// crashLoopClusterServer serves a minimal cluster: kube-system, one namespace
// and one crash-looping Pod, which is enough for a capture to commit history.
func crashLoopClusterServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metadata := func(uid, name, namespace string) map[string]any {
			return map[string]any{"uid": uid, "name": name, "namespace": namespace}
		}
		if r.URL.Path == "/api/v1/namespaces/kube-system" {
			writeJSON(w, map[string]any{"metadata": metadata("physical-cluster", "kube-system", "")})
			return
		}
		items := []map[string]any{}
		switch {
		case strings.HasSuffix(r.URL.Path, "/pods"):
			items = append(items, map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": metadata("pod-uid", "api", "default"), "status": map[string]any{"phase": "Running", "containerStatuses": []any{map[string]any{"name": "app", "restartCount": 2, "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}}}}})
		case strings.HasSuffix(r.URL.Path, "/namespaces"):
			items = append(items, map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": metadata("physical-cluster", "kube-system", "")}, map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": metadata("default-uid", "default", "")})
		}
		kind, version := "List", "v1"
		if strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadataList") {
			kind, version = "PartialObjectMetadataList", "meta.k8s.io/v1"
			for i, item := range items {
				items[i] = map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadata", "metadata": item["metadata"]}
			}
		}
		writeJSON(w, map[string]any{"apiVersion": version, "kind": kind, "items": items})
	}))
	t.Cleanup(server.Close)
	return server
}

// The shipped default stores files under the relative "data" directory. A
// capture must still establish history there, not only under absolute paths.
func TestDefaultFileStorageEstablishesHistoryAfterFirstCapture(t *testing.T) {
	server := crashLoopClusterServer(t)
	t.Chdir(t.TempDir())
	provider, err := storage.New(storage.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	service := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster"})
	seedInventoryDiscovery(service)
	service.client.indexLimiter = nil
	service.SetChangeStorage(provider)
	registry := NewServiceRegistry(service)
	registry.StartCapture(t.Context())
	defer registry.Close()
	since := time.Now().UTC().Add(-time.Hour)
	var page TimelinePage
	// The wait returns as soon as the first capture's break is readable; the
	// budget only bounds a hung run on a loaded machine.
	eventually(t, "history established on default file storage", func() bool {
		page, err = service.Timeline(t.Context(), TimelineQuery{Since: since, Until: time.Now().UTC(), Namespace: "default", BreaksOnly: true})
		return err == nil && page.Total > 0
	})
	if page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("default file storage history=%+v", page)
	}
	if _, err = os.Stat(filepath.Join(storage.DefaultDataDir, "kubernetes-evidence.sqlite")); err != nil {
		t.Fatalf("history index is not in the default data directory: %v", err)
	}
}

func TestRegistryFileCaptureCommitsIssuesWithNoBrowserAndRestoresHistory(t *testing.T) {
	server := crashLoopClusterServer(t)
	dir := t.TempDir()
	provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	service := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster"})
	seedInventoryDiscovery(service)
	service.client.indexLimiter = nil
	service.SetChangeStorage(provider)
	registry := NewServiceRegistry(service)
	registry.StartCapture(t.Context())
	defer registry.Close()
	scope := storage.EvidenceScope{OrgID: "org", ClusterID: "cluster", ClusterUID: "physical-cluster"}
	since := time.Now().UTC().Add(-time.Hour)
	eventually(t, "background-only issue journal commit", func() bool {
		page, err := provider.(storage.EvidenceStore).QueryEvidence(t.Context(), scope, storage.EvidenceQuery{Since: since, Until: time.Now().UTC(), Type: "issue_opened", Rule: "pod.crash_loop"})
		return err == nil && len(page.Items) == 1
	})
	if err = registry.CloseContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	reopened, err := storage.NewFile(storage.FileOptions{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	reader := newTestService(t, server.URL, service.Scope())
	reader.SetChangeStorage(reopened)
	reader.changes.evidenceEnabled = true
	restored, _, restoreErr := reader.CachedNamespaceSnapshot(t.Context(), "default", "Pod")
	if restoreErr != nil || len(restored.Records) != 1 || restored.Records[0].UID != "pod-uid" {
		t.Fatalf("authorized committed inventory did not restore: %v", restoreErr)
	}
	page, err := reader.Timeline(t.Context(), TimelineQuery{Since: since, Until: time.Now().UTC(), Namespace: "default", BreaksOnly: true})
	if err != nil || page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("restarted journal=%+v err=%v", page, err)
	}
}

func TestEvidenceCheckpointContentionAndDeletionResumeWithoutStaleReplay(t *testing.T) {
	provider := storage.NewMemory()
	store := provider.(storage.EvidenceStore)
	service := newTestService(t, "http://127.0.0.1:12345", Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(provider)
	service.changes.evidenceEnabled = true
	scope := storage.EvidenceScope{OrgID: "org", ClusterID: "cluster", ClusterUID: "physical"}
	now := time.Now().UTC()
	initial := storage.EvidenceBatch{ID: "initial", At: now, Epoch: service.scope.CredentialID}
	if err := store.CommitEvidence(t.Context(), scope, initial); err != nil {
		t.Fatal(err)
	}
	newer := storage.EvidenceBatch{ID: "capture:newer", Expected: "", At: now.Add(time.Second), Epoch: service.scope.CredentialID, CoveredThrough: now.Add(time.Second)}
	generation := inventoryGeneration{EvidenceScope: scope, EvidenceBatch: &newer}
	if err := service.commitEvidence(t.Context(), generation); err != nil {
		t.Fatal("newer capture could not rebase after checkpoint contention")
	}
	checkpoint, err := store.EvidenceCheckpoint(t.Context(), scope)
	if err != nil || checkpoint.ID != "capture:newer" || !checkpoint.CoveredThrough.Equal(newer.At) {
		t.Fatal("contention lost newer complete coverage")
	}
	late := storage.EvidenceBatch{ID: "capture:late", Expected: "initial", At: now, Epoch: service.scope.CredentialID, Issues: []storage.EvidenceIssue{{Key: "key", Kind: "Pod", UID: "pod", Rule: "pod.crash_loop", LastSeen: now, Payload: json.RawMessage(`{}`)}}}
	generation.EvidenceBatch = &late
	if err = service.commitEvidence(t.Context(), generation); err != nil {
		t.Fatal("safe older evidence was not recovered")
	}
	records, err := store.QueryEvidence(t.Context(), scope, storage.EvidenceQuery{Since: now.Add(-time.Minute), Until: now.Add(time.Minute), Type: "issue"})
	if err != nil || len(records.Items) != 1 {
		t.Fatal("older observation was dropped")
	}
	var issue storage.EvidenceIssue
	if err = json.Unmarshal(records.Items[0].Payload, &issue); err != nil || !issue.ObservationOnly {
		t.Fatal("older observation changed the active lifecycle")
	}
	if err = store.DeleteEvidence(t.Context(), scope); err != nil {
		t.Fatal(err)
	}
	if err = service.commitEvidence(t.Context(), generation); err != nil {
		t.Fatal(err)
	}
	checkpoint, err = store.EvidenceCheckpoint(t.Context(), scope)
	if err != nil || checkpoint.ID != "" {
		t.Fatal("queued old evidence repopulated an explicitly deleted journal")
	}
	fresh := storage.EvidenceBatch{ID: "capture:fresh", Generation: checkpoint.Generation, At: now.Add(2 * time.Second), Epoch: service.scope.CredentialID}
	generation.EvidenceBatch = &fresh
	if err = service.commitEvidence(t.Context(), generation); err != nil {
		t.Fatal("new captures could not resume after explicit deletion")
	}
	checkpoint, err = store.EvidenceCheckpoint(t.Context(), scope)
	if err != nil || checkpoint.ID != fresh.ID {
		t.Fatal("fresh capture did not publish after deletion")
	}
}

func TestColdRestoreCannotReplayInventoryThroughRejectedOrReducedStaticCredentials(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var denied atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if denied.Load() {
					http.Error(w, "synthetic denied", code)
					return
				}
				if r.URL.Path == "/api/v1/namespaces/kube-system" {
					writeJSON(w, map[string]any{"metadata": map[string]any{"uid": "physical"}})
					return
				}
				writeJSON(w, map[string]any{"kind": "PartialObjectMetadataList", "apiVersion": "meta.k8s.io/v1", "items": []any{}})
			}))
			defer server.Close()
			provider, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			construct := func() *Service {
				client, err := NewClient(Config{Endpoint: server.URL, Credentials: staticCredential(t, "synthetic-static"), AllowLoopbackHTTP: true})
				if err != nil {
					t.Fatal(err)
				}
				service := NewService(client, Scope{OrgID: "org", ClusterID: "cluster", CredentialID: "configured"}, 0)
				service.SetChangeStorage(provider)
				seedInventoryDiscovery(service)
				client.indexLimiter = nil
				return service
			}
			original := construct()
			now := time.Now().UTC()
			kinds := map[string]kubeindex.KindStatus{}
			for kind := range indexedResourceIDs {
				kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: now, CompletedAt: now}
			}
			generation := inventoryGeneration{View: kubeindex.Snapshot{Kinds: kinds, Records: []kubeindex.Record{{UID: "physical", Kind: "Namespace", Name: "kube-system"}, {UID: "old-pod", Kind: "Pod", Namespace: "private", Name: "old-authorized-data"}}}}
			lease, owned, err := original.claimInventory(t.Context(), provider, "seed-owner")
			if err != nil || !owned {
				t.Fatal("could not seed committed inventory")
			}
			if err = lease.publish(t.Context(), original, &generation); err != nil {
				t.Fatal(err)
			}
			if err = lease.release(); err != nil {
				t.Fatal(err)
			}
			denied.Store(true)
			restarted := construct()
			registry := NewServiceRegistry(restarted)
			registry.StartCapture(t.Context())
			defer registry.Close()
			for i := 0; i < 10; i++ {
				overview, err := restarted.Overview(t.Context())
				if err == nil {
					t.Fatal("rejected static credential returned a successful snapshot or false zero")
				}
				raw, _ := json.Marshal(overview)
				if strings.Contains(string(raw), "old-authorized-data") {
					t.Fatal("cold restore replayed protected data before authority was proved")
				}
			}
			if restarted.recordedFirstReadyAt().IsZero() {
				t.Fatal("failed authority proof erased first publication metadata")
			}
		})
	}
}

func TestWarmingGenerationCannotReplacePublishedValuesWithSuccessfulZeroResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("warming read started collection")
		http.Error(w, "unexpected", 500)
	}))
	defer server.Close()
	provider := storage.NewMemory()
	original := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster", CredentialID: "old"})
	original.SetChangeStorage(provider)
	published := time.Now().UTC().Add(-time.Hour)
	if _, err := rememberFirstPublication(provider, original.scope, published); err != nil {
		t.Fatal(err)
	}
	successor := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster", CredentialID: "new"})
	successor.SetChangeStorage(provider)
	successor.changes.evidenceEnabled = true
	// An empty newly scoped store is warming, not an authoritative empty LIST.
	generation, err := successor.readInventory(t.Context())
	if err != nil || len(generation.View.Kinds) != 0 {
		t.Fatal("did not reproduce the warming generation")
	}
	if _, err = successor.Overview(t.Context()); !errors.Is(err, ErrInventoryNotReady) {
		t.Fatalf("warming Overview returned false zeros: %v", err)
	}
	if _, err = successor.Issues(t.Context(), IssueOptions{Broken: true}); !errors.Is(err, ErrInventoryNotReady) {
		t.Fatalf("warming Issues returned a false empty conclusion: %v", err)
	}
	if !successor.recordedFirstReadyAt().Equal(published) {
		t.Fatal("warming replacement reopened first publication")
	}
	// A committed, complete empty observation remains a real current result.
	seedInventory(t, successor, nil)
	page, err := successor.Issues(t.Context(), IssueOptions{Broken: true})
	if err != nil || len(page.Items) != 0 || page.Broken.Total != 0 || page.Sync.Partial {
		t.Fatal("authoritative empty observation was not accepted")
	}
}

func TestColdRestoreProofCannotMixTwoUnverifiedCredentialEpochs(t *testing.T) {
	var rotated atomic.Bool
	source := &credentialSource{authorization: func(context.Context) (string, error) {
		if rotated.Load() {
			return "Bearer synthetic-b", nil
		}
		return "Bearer synthetic-a", nil
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/namespaces/kube-system" {
			writeJSON(w, map[string]any{"metadata": map[string]any{"uid": "physical"}})
			return
		}
		if r.URL.Path == "/api/v1/nodes" {
			rotated.Store(true)
		}
		writeJSON(w, map[string]any{"kind": "PartialObjectMetadataList", "apiVersion": "meta.k8s.io/v1", "items": []any{}})
	}))
	defer server.Close()
	provider := storage.NewMemory()
	construct := func() *Service {
		client, err := NewClient(Config{Endpoint: server.URL, Credentials: source, AllowLoopbackHTTP: true})
		if err != nil {
			t.Fatal(err)
		}
		service := NewService(client, Scope{OrgID: "org", ClusterID: "cluster", CredentialID: "configured"}, 0)
		service.SetChangeStorage(provider)
		return service
	}
	original := construct()
	at := time.Now().UTC()
	kinds := map[string]kubeindex.KindStatus{}
	for kind := range indexedResourceIDs {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: at, CompletedAt: at}
	}
	generation := inventoryGeneration{View: kubeindex.Snapshot{Kinds: kinds, Records: []kubeindex.Record{{Kind: "Namespace", Name: "kube-system", UID: "physical"}, {Kind: "Pod", Name: "protected", UID: "pod", Namespace: "private"}}}}
	lease, owned, err := original.claimInventory(t.Context(), provider, "seed-owner")
	if err != nil || !owned {
		t.Fatal("seed lease unavailable")
	}
	if err = lease.publish(t.Context(), original, &generation); err != nil {
		t.Fatal(err)
	}
	if err = lease.release(); err != nil {
		t.Fatal(err)
	}
	reader := construct()
	reader.changes.evidenceEnabled = true
	if snapshot, err := reader.readInventory(t.Context()); err == nil || len(snapshot.View.Records) != 0 {
		t.Fatal("mixed-epoch proof exposed old protected inventory")
	}
	if reader.identity.ctx.Err() == nil {
		t.Fatal("unverified rotation did not fence the restore")
	}
}

// History records only what was seen to change. The first generation a cluster
// commits is a baseline: objects that already existed are not creations, while
// an object that appears in a later generation is. A restarted process compares
// with the generation it restores from storage instead of starting over, so a
// restart neither floods history with creations nor misses one made while it
// was down. Crash evidence from the first capture is still recorded.
func TestFirstCaptureIsBaselineAndRestartComparesWithCommittedGeneration(t *testing.T) {
	type backend struct {
		name string
		open func(t *testing.T) (first, restarted storage.Provider)
	}
	backends := []backend{
		{"memory", func(t *testing.T) (storage.Provider, storage.Provider) {
			provider := storage.NewMemory()
			t.Cleanup(func() { _ = provider.Close() })
			return provider, provider
		}},
		{"file", func(t *testing.T) (storage.Provider, storage.Provider) {
			dir := t.TempDir()
			first, err := storage.NewFile(storage.FileOptions{DataDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			restarted, err := storage.NewFile(storage.FileOptions{DataDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = first.Close(); _ = restarted.Close() })
			return first, restarted
		}},
		{"postgres", func(t *testing.T) (storage.Provider, storage.Provider) {
			dsn := os.Getenv("TEST_POSTGRES_DSN")
			if dsn == "" {
				t.Skip("TEST_POSTGRES_DSN not set: Postgres proof did not run")
			}
			first, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
			if err != nil {
				t.Fatal(err)
			}
			restarted, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = first.Close(); _ = restarted.Close() })
			return first, restarted
		}},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			// A shared database keeps earlier runs, so each run owns its cluster.
			suffix := fmt.Sprintf("%s-%d", backend.name, time.Now().UnixNano())
			physical := "physical-" + suffix
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/namespaces/kube-system" {
					writeJSON(w, map[string]any{"metadata": map[string]any{"uid": physical}})
					return
				}
				writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{}})
			}))
			defer server.Close()
			first, restartedProvider := backend.open(t)
			scope := Scope{OrgID: "default", ClusterID: "baseline-" + suffix}
			evidenceScope := storage.EvidenceScope{OrgID: scope.OrgID, ClusterID: scope.ClusterID, ClusterUID: physical}
			origin := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)
			existed := origin.Add(-48 * time.Hour)
			records := []kubeindex.Record{
				{Kind: "Namespace", Name: "kube-system", UID: physical, CreatedAt: existed},
				{Kind: "Namespace", Name: "shop", UID: "ns-shop", CreatedAt: existed},
				{Kind: "Deployment", Namespace: "shop", Name: "api", UID: "deploy-api", CreatedAt: existed},
				{Kind: "ReplicaSet", Namespace: "shop", Name: "api-1", UID: "rs-api-1", Revision: "1", CreatedAt: existed, Owners: []kubeindex.OwnerRef{{Kind: "Deployment", Name: "api", UID: "deploy-api", Controller: true}}},
				{Kind: "Pod", Namespace: "shop", Name: "api-1-a", UID: "pod-a", CreatedAt: existed, Owners: []kubeindex.OwnerRef{{Kind: "ReplicaSet", Name: "api-1", UID: "rs-api-1", Controller: true}}, Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", RestartCount: 3}}},
				{Kind: "ConfigMap", Namespace: "shop", Name: "api-config", UID: "cm-api", CreatedAt: existed},
			}
			generation := func(at time.Time, records []kubeindex.Record) inventoryGeneration {
				kinds := map[string]kubeindex.KindStatus{}
				for kind := range indexedResourceIDs {
					kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: at, CompletedAt: at}
				}
				return inventoryGeneration{View: kubeindex.Snapshot{Kinds: kinds, Records: append([]kubeindex.Record(nil), records...)}}
			}
			newPod := func(name, uid string, at time.Time) kubeindex.Record {
				return kubeindex.Record{Kind: "Pod", Namespace: "shop", Name: name, UID: uid, CreatedAt: at, Owners: []kubeindex.OwnerRef{{Kind: "ReplicaSet", Name: "api-1", UID: "rs-api-1", Controller: true}}}
			}
			publish := func(service *Service, lease *inventoryLease, current *inventoryGeneration) {
				t.Helper()
				if err := lease.publish(t.Context(), service, current); err != nil {
					t.Fatal(err)
				}
				if current.EvidenceFailure != "" || current.EvidenceBatch == nil {
					t.Fatalf("capture was not prepared for history: %q", current.EvidenceFailure)
				}
				if err := lease.commitJournal(t.Context(), service, *current); err != nil {
					t.Fatal(err)
				}
				// The worker makes each published generation the one the next
				// capture compares with.
				service.changes.mu.Lock()
				cache := service.changes.inventories[service.indexScope()]
				if cache == nil {
					cache = &inventoryCache{}
					service.changes.inventories[service.indexScope()] = cache
				}
				service.changes.mu.Unlock()
				cache.mu.Lock()
				cache.generation = *current
				cache.mu.Unlock()
			}
			created := func(provider storage.Provider) []string {
				t.Helper()
				page, err := provider.(storage.EvidenceStore).QueryEvidence(t.Context(), evidenceScope, storage.EvidenceQuery{Since: existed.Add(-time.Hour), Until: time.Now().UTC(), Limit: 500})
				if err != nil {
					t.Fatal(err)
				}
				names := []string{}
				for _, record := range page.Items {
					if record.Type == "change" && record.Rule == string(kubechanges.Created) {
						names = append(names, record.Kind+"/"+record.Name)
					}
				}
				return names
			}

			gapsEndingAt := func(provider storage.Provider, at time.Time) map[string]bool {
				t.Helper()
				page, err := provider.(storage.EvidenceStore).QueryEvidence(t.Context(), evidenceScope, storage.EvidenceQuery{Since: existed.Add(-time.Hour), Until: time.Now().UTC(), Limit: 500, WithGaps: true})
				if err != nil {
					t.Fatal(err)
				}
				kinds := map[string]bool{}
				for _, record := range page.Items {
					if record.Type == "coverage_gap" && record.GapTo.Equal(at) {
						kinds[record.Kind] = true
					}
				}
				return kinds
			}

			service := newTestService(t, server.URL, scope)
			service.SetChangeStorage(first)
			service.changes.evidenceEnabled = true
			lease, owned, err := service.claimInventory(t.Context(), first, "first-process")
			if err != nil || !owned {
				t.Fatalf("claim: owned=%v err=%v", owned, err)
			}
			baseline := generation(origin, records)
			publish(service, lease, &baseline)
			if names := created(first); len(names) != 0 {
				t.Fatalf("first capture recorded %d objects that already existed as created: %v", len(names), names)
			}
			if gaps := gapsEndingAt(first, origin); len(gaps) != 0 {
				t.Fatalf("the first capture of a new cluster recorded gaps before any saved coverage: %v", gaps)
			}
			page, err := first.(storage.EvidenceStore).QueryEvidence(t.Context(), evidenceScope, storage.EvidenceQuery{Since: existed.Add(-time.Hour), Until: time.Now().UTC(), Limit: 500})
			if err != nil {
				t.Fatal(err)
			}
			opened := false
			for _, record := range page.Items {
				opened = opened || record.Type == "issue_opened" && record.Rule == "pod.crash_loop"
			}
			if !opened {
				t.Fatal("the first capture no longer records the crash it observed")
			}

			records = append(records, newPod("api-1-b", "pod-b", origin.Add(5*time.Second)))
			later := generation(origin.Add(10*time.Second), records)
			publish(service, lease, &later)
			if names := created(first); len(names) != 1 || names[0] != "Pod/api-1-b" {
				t.Fatalf("an object added after the baseline must be one creation: %v", names)
			}

			// A new process restores the committed generation through its worker
			// while the first process still holds the cluster.
			restarted := newTestService(t, server.URL, scope)
			restarted.SetChangeStorage(restartedProvider)
			restarted.changes.evidenceEnabled = true
			workerCtx, stopWorker := context.WithCancel(t.Context())
			restarted.startInventory(workerCtx)
			restarted.changes.mu.Lock()
			cache := restarted.changes.inventories[restarted.indexScope()]
			restarted.changes.mu.Unlock()
			restored := false
			eventually(t, "the restarted worker to restore the later generation", func() bool {
				cache.mu.RLock()
				defer cache.mu.RUnlock()
				restored = cache.generation.Revision == later.Revision
				return restored
			})
			stopWorker()
			waitFor(t, cache.done, "restarted worker ignored cancellation")
			if !restored {
				t.Fatal("the restarted worker did not restore the committed generation")
			}
			if err := lease.release(); err != nil {
				t.Fatal(err)
			}
			successor, owned, err := restarted.claimInventory(t.Context(), restartedProvider, "restarted-process")
			if err != nil || !owned {
				t.Fatalf("successor claim: owned=%v err=%v", owned, err)
			}
			records = append(records, newPod("api-1-c", "pod-c", origin.Add(15*time.Second)))
			afterRestart := generation(origin.Add(20*time.Second), records)
			publish(restarted, successor, &afterRestart)
			if names := created(restartedProvider); len(names) != 2 || names[0] == names[1] || names[0] != "Pod/api-1-c" && names[1] != "Pod/api-1-c" {
				t.Fatalf("a restart must record only the object added since the committed generation: %v", names)
			}
			if gaps := gapsEndingAt(restartedProvider, afterRestart.View.Kinds["Pod"].ObservedAt); len(gaps) != 0 {
				t.Fatalf("a restart that compared with its committed generation recorded gaps: %v", gaps)
			}

			// A replaced credential starts an inventory epoch with no saved
			// generation to compare with. Its first capture is a baseline over
			// saved coverage: nothing it could not compare is called created or
			// unchanged, the stretch is a recorded gap.
			// The replaced epoch gives the cluster's lease up as it stops.
			if err := successor.release(); err != nil {
				t.Fatal(err)
			}
			rotatedScope := scope
			rotatedScope.CredentialID = "rotated"
			rotated := newTestService(t, server.URL, rotatedScope)
			rotated.SetChangeStorage(restartedProvider)
			rotated.changes.evidenceEnabled = true
			rotatedLease, owned, err := rotated.claimInventory(t.Context(), restartedProvider, "rotated-process")
			if err != nil || !owned {
				t.Fatalf("rotated claim: owned=%v err=%v", owned, err)
			}
			records = append(records, newPod("api-1-d", "pod-d", origin.Add(25*time.Second)))
			afterRotation := generation(origin.Add(30*time.Second), records)
			publish(rotated, rotatedLease, &afterRotation)
			if names := created(restartedProvider); len(names) != 2 {
				t.Fatalf("a credential epoch baseline recorded creations: %v", names)
			}
			if gaps := gapsEndingAt(restartedProvider, afterRotation.View.Kinds["Pod"].ObservedAt); !gaps["Pod"] || !gaps["ConfigMap"] {
				t.Errorf("a credential epoch baseline claimed no change instead of a gap: %v", gaps)
			}

			// A kind the cluster stops serving and serves again has nothing to
			// compare with on its return: a gap, not a silent hole.
			withoutConfigMaps := []kubeindex.Record{}
			for _, record := range records {
				if record.Kind != "ConfigMap" {
					withoutConfigMaps = append(withoutConfigMaps, record)
				}
			}
			unserved := generation(origin.Add(40*time.Second), withoutConfigMaps)
			unserved.View.Kinds["ConfigMap"] = kubeindex.KindStatus{State: "ready", ObservedAt: origin.Add(40 * time.Second), Absent: true}
			publish(rotated, rotatedLease, &unserved)
			returned := generation(origin.Add(50*time.Second), append(append([]kubeindex.Record(nil), records...), kubeindex.Record{Kind: "ConfigMap", Namespace: "shop", Name: "api-flags", UID: "cm-flags", CreatedAt: origin.Add(45 * time.Second)}))
			publish(rotated, rotatedLease, &returned)
			if names := created(restartedProvider); len(names) != 2 {
				t.Fatalf("a kind served again recorded its objects as created: %v", names)
			}
			if gaps := gapsEndingAt(restartedProvider, returned.View.Kinds["ConfigMap"].ObservedAt); !gaps["ConfigMap"] || gaps["Pod"] {
				t.Fatalf("a kind served again must record a gap for itself only: %v", gaps)
			}
		})
	}
}

// A generation stored by a build that did not read projected volumes holds a
// Pod's References without kube-root-ca.crt. The first capture after the
// upgrade reads it, but nothing changed in the cluster: that capture is the
// baseline. A reference that changes after it is still a change.
func TestReferencesFromAnOlderProjectionAreABaselineNotAChange(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{}})
	}))
	defer server.Close()
	service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "cluster"})
	service.SetChangeStorage(storage.NewMemory())
	service.changes.evidenceEnabled = true
	pod := func(configMaps ...string) kubeindex.Record {
		volumes := []any{map[string]any{"name": "kube-api-access", "projected": map[string]any{"sources": []any{
			map[string]any{"configMap": map[string]any{"name": "kube-root-ca.crt"}},
		}}}}
		for _, name := range configMaps {
			volumes = append(volumes, map[string]any{"name": name, "configMap": map[string]any{"name": name}})
		}
		return indexRecord(service.projectResource(ResourceDefinition{ID: "core~v1~pods", Version: "v1", Resource: "pods", Kind: "Pod", Namespaced: true},
			map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "api-0", "namespace": "shop", "uid": "pod"}, "spec": map[string]any{
				"containers": []any{map[string]any{"name": "app"}}, "volumes": volumes,
			}}))
	}
	var stored kubeindex.Record
	if err := json.Unmarshal([]byte(`{"UID":"pod","Kind":"Pod","Namespace":"shop","Name":"api-0","References":{"config_maps":["api-config"]}}`), &stored); err != nil {
		t.Fatal(err)
	}
	origin := time.Now().UTC().Add(-time.Minute)
	generation := func(at time.Time, pod kubeindex.Record) inventoryGeneration {
		kinds := map[string]kubeindex.KindStatus{}
		for kind := range indexedResourceIDs {
			kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: at, CompletedAt: at}
		}
		return inventoryGeneration{View: kubeindex.Snapshot{Kinds: kinds, Records: []kubeindex.Record{{Kind: "Namespace", Name: "kube-system", UID: "physical"}, pod}}}
	}
	referenceChanges := func(current inventoryGeneration, previous inventoryGeneration) []string {
		t.Helper()
		if err := service.prepareEvidence(t.Context(), &current, previous); err != nil {
			t.Fatal(err)
		}
		var found []string
		for _, record := range current.EvidenceBatch.Records {
			if record.Type == "change" && record.Rule == string(kubechanges.ConfigRefChanged) {
				found = append(found, string(record.Payload))
			}
		}
		return found
	}
	upgraded := generation(origin.Add(10*time.Second), pod("api-config"))
	if found := referenceChanges(upgraded, generation(origin, stored)); len(found) != 0 {
		t.Fatalf("the first capture after the upgrade recorded reference changes: %v", found)
	}
	later := generation(origin.Add(20*time.Second), pod("api-config", "api-flags"))
	if found := referenceChanges(later, upgraded); len(found) != 1 || !strings.Contains(found[0], "api-flags") {
		t.Fatalf("a real reference change after the baseline = %v, want one naming api-flags", found)
	}
}

// Two restore checks fail side by side: one with a transient server error
// that answers first, one with a denial. The denial is the answer every time;
// the transient failure neither outranks it nor cancels its read.
func TestRestoreProofDenialOutranksATransientFailureReadAlongside(t *testing.T) {
	for round := 0; round < 20; round++ {
		var arrived sync.WaitGroup
		arrived.Add(2)
		var arrivedOnce [2]sync.Once
		bothArrived, transientSent := make(chan struct{}), make(chan struct{})
		var sentOnce sync.Once
		go func() { arrived.Wait(); close(bothArrived) }()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			slot := 0
			if strings.Contains(r.URL.Path, "/namespaces/denied/") {
				slot = 1
			}
			arrivedOnce[slot].Do(arrived.Done)
			select {
			case <-bothArrived:
			case <-r.Context().Done():
				return
			}
			if slot == 0 {
				http.Error(w, "unavailable", http.StatusInternalServerError)
				sentOnce.Do(func() { close(transientSent) })
				return
			}
			select {
			case <-transientSent:
			case <-r.Context().Done():
				return
			}
			http.Error(w, "forbidden", http.StatusForbidden)
		}))
		service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "cluster"})
		err := service.proveStoredKinds(t.Context(), []storedKindCheck{{namespace: "flaky", id: indexedResourceIDs["Pod"]}, {namespace: "denied", id: indexedResourceIDs["Pod"]}})
		server.Close()
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("round %d: restore proof answered %v, want the denial", round, err)
		}
	}
}

// A restore check whose context has already ended reads nothing, so it must
// not answer as a proof: the answer is the context's own error, whether the
// caller cancelled it or its deadline passed.
func TestRestoreProofWithAnEndedContextIsNotAProof(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	for _, test := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{name: "cancelled", ctx: cancelled, want: context.Canceled},
		{name: "deadline passed", ctx: expired, want: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				_, _ = w.Write([]byte(`{"kind":"PartialObjectMetadataList","apiVersion":"meta.k8s.io/v1","metadata":{"resourceVersion":"1"},"items":[]}`))
			}))
			defer server.Close()
			service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "cluster"})
			checks := []storedKindCheck{
				{namespace: "shop", id: indexedResourceIDs["Pod"]},
				{namespace: "shop", id: indexedResourceIDs["ConfigMap"]},
				{namespace: "", id: indexedResourceIDs["Node"]},
			}
			err := service.proveStoredKinds(test.ctx, checks)
			if !errors.Is(err, test.want) {
				t.Fatalf("restore proof with an ended context answered %v, want %v", err, test.want)
			}
			if got := requests.Load(); got != 0 {
				t.Fatalf("restore proof with an ended context sent %d requests, want none", got)
			}
			if err := service.proveStoredKinds(t.Context(), checks); err != nil {
				t.Fatalf("restore proof with a live context answered %v, want a proof", err)
			}
		})
	}
}
