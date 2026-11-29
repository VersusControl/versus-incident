package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

func TestFailedHistorySavesHalveTheNextSavesChangeLimit(t *testing.T) {
	service := alertTestService(t)
	cache := &inventoryCache{}
	cache.historySave.ctx = t.Context()
	if limit := historySaveChangeLimit(cache); limit != storage.DefaultEvidenceChangeLimit {
		t.Fatalf("limit %d before any failure, want the store default %d", limit, storage.DefaultEvidenceChangeLimit)
	}
	slow := errors.New("history store timed out")
	generation := inventoryGeneration{EvidenceBatch: &storage.EvidenceBatch{ID: "capture:a"}}
	want := storage.DefaultEvidenceChangeLimit
	for range 3 {
		service.finishHistorySave(cache, generation, slow)
		want /= 2
		if limit := historySaveChangeLimit(cache); limit != want {
			t.Fatalf("limit %d after %d failed saves, want %d", limit, cache.historySave.failures, want)
		}
	}
	for range 10 {
		service.finishHistorySave(cache, generation, slow)
	}
	if limit := historySaveChangeLimit(cache); limit != minHistorySaveChanges {
		t.Fatalf("limit %d after many failed saves, want the floor %d", limit, minHistorySaveChanges)
	}
	service.finishHistorySave(cache, generation, nil)
	if limit := historySaveChangeLimit(cache); limit != storage.DefaultEvidenceChangeLimit {
		t.Fatalf("limit %d after a saved capture, want the store default again", limit)
	}
}

// A root whose evidence is partial keeps only its own issues open: the
// capture still records its coverage, so every other issue can resolve.
func TestPartialRootHoldsOnlyItsOwnIssuesOpen(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{}})
	}))
	defer server.Close()
	service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "cluster"})
	service.SetChangeStorage(storage.NewMemory())
	service.changes.evidenceEnabled = true
	started := time.Now().UTC().Add(-time.Minute)
	kinds := map[string]kubeindex.KindStatus{}
	for kind := range indexedResourceIDs {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: started, CompletedAt: started.Add(time.Second)}
	}
	crashing := func(name, root string, summary map[string]string) []kubeindex.Record {
		return []kubeindex.Record{
			{Kind: "Deployment", Namespace: "shop", Name: name, UID: root, CreatedAt: started.Add(-time.Hour)},
			{Kind: "ReplicaSet", Namespace: "shop", Name: name + "-revision", UID: root + "-revision", Owners: []kubeindex.OwnerRef{{Kind: "Deployment", UID: root, Controller: true}}},
			{Kind: "Pod", Namespace: "shop", Name: name + "-0", UID: root + "-pod", CreatedAt: started.Add(-time.Hour), Summary: summary, Owners: []kubeindex.OwnerRef{{Kind: "ReplicaSet", UID: root + "-revision", Controller: true}}, Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", RestartCount: 2, TerminatedAt: started.Add(-time.Second)}}},
		}
	}
	records := []kubeindex.Record{{Kind: "Namespace", Name: "kube-system", UID: "physical"}}
	records = append(records, crashing("api", "api-root", nil)...)
	records = append(records, crashing("web", "web-root", map[string]string{"references_partial": "true"})...)
	generation := inventoryGeneration{View: kubeindex.Snapshot{Kinds: kinds, Records: records}}
	if err := service.prepareEvidence(t.Context(), &generation, inventoryGeneration{}); err != nil {
		t.Fatal(err)
	}
	batch := generation.EvidenceBatch
	if batch.CoveredThrough.IsZero() {
		t.Fatal("one partial root withheld the coverage of the whole cluster")
	}
	if !slices.Contains(batch.HoldOpen, "web-root") || slices.Contains(batch.HoldOpen, "api-root") {
		t.Fatalf("roots held open %v, want only the partial web root", batch.HoldOpen)
	}
	if batch.CaptureInterval != historyCaptureInterval() || batch.CaptureInterval <= 0 {
		t.Fatalf("capture interval %s, want the capture cadence %s", batch.CaptureInterval, historyCaptureInterval())
	}
}

// Issue alerts come from the live break list. Resolving issues in saved
// history, catch-up resolutions included, sends none.
func TestHistoryResolutionsSendNoIssueAlert(t *testing.T) {
	service, alerts := issueAlertCaptureService(t)
	service.changes.evidenceEnabled = true
	store := service.evidenceStore()
	if store == nil {
		t.Fatal("the test service has no evidence store")
	}
	scope := storage.EvidenceScope{OrgID: "org", ClusterID: "cluster", ClusterUID: "physical"}
	start := time.Now().UTC().Add(-time.Hour)
	issue := storage.EvidenceIssue{Key: "api", Kind: "Deployment", UID: "api-root", Rule: "pod.crashloop", Namespace: "shop", AuthorizationKind: "Pod", Broken: true, LastSeen: start, Payload: []byte(`{"severity":"critical"}`)}
	if err := store.CommitEvidence(t.Context(), scope, storage.EvidenceBatch{ID: "c0", At: start, Epoch: "e", Issues: []storage.EvidenceIssue{issue}}); err != nil {
		t.Fatal(err)
	}
	at := start.Add(30 * time.Minute)
	if err := store.CommitEvidence(t.Context(), scope, storage.EvidenceBatch{ID: "c1", Expected: "c0", At: at, Epoch: "e", CoveredThrough: at, CaptureInterval: time.Minute}); err != nil {
		t.Fatal(err)
	}
	service.notifyEvidenceCommit()
	runIssueAlertCaptureCycle(t, service, kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{}})
	select {
	case alert := <-alerts:
		t.Fatalf("a resolution in saved history sent an alert: %+v", alert)
	default:
	}
}

// The capture a cycle publishes after failed saves carries the halved limit
// into the batch the store is given.
func TestPublishedCaptureCarriesTheHalvedChangeLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{}})
	}))
	defer server.Close()
	service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "cluster"})
	provider := storage.NewMemory()
	service.SetChangeStorage(provider)
	service.changes.evidenceEnabled = true
	lease, _, err := service.claimInventory(t.Context(), provider, "owner")
	if err != nil {
		t.Fatal(err)
	}
	cache := &inventoryCache{}
	cache.historySave.failures = 2
	service.changes.mu.Lock()
	service.changes.inventories[service.indexScope()] = cache
	service.changes.mu.Unlock()
	started := time.Now().UTC().Add(-time.Minute)
	kinds := map[string]kubeindex.KindStatus{}
	for kind := range indexedResourceIDs {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: started, CompletedAt: started.Add(time.Second)}
	}
	generation := inventoryGeneration{View: kubeindex.Snapshot{Kinds: kinds, Records: []kubeindex.Record{
		{Kind: "Namespace", Name: "kube-system", UID: "physical"},
		{Kind: "Deployment", Namespace: "shop", Name: "api", UID: "api-root", CreatedAt: started.Add(-time.Hour)},
	}}}
	if err = lease.publish(t.Context(), service, &generation); err != nil {
		t.Fatal(err)
	}
	if generation.EvidenceBatch == nil {
		t.Fatal("the published cycle prepared no capture")
	}
	if want := storage.DefaultEvidenceChangeLimit / 4; generation.EvidenceBatch.ChangeLimit != want {
		t.Fatalf("the capture after 2 failed saves carries limit %d, want %d", generation.EvidenceBatch.ChangeLimit, want)
	}
}

// One failed save whose journal the store kept in parts heals with the next
// capture: it is debug and raises no problem. A second store failure in a row,
// or a single failure that kept nothing, loses history and is reported as not
// saving, once, by cluster.
func TestHistorySaveWarnsUnlessOneFailureKeptItsJournal(t *testing.T) {
	logs := captureLogLines(t, "debug")
	service := NewService(nil, Scope{OrgID: "default", ClusterID: "saves"}, 0)
	cache := historyCache(t)
	generation := inventoryGeneration{EvidenceBatch: &storage.EvidenceBatch{ID: "capture:a"}}
	slow := storageStageFailure("journal", fmt.Errorf("%w: %w", storage.ErrEvidenceSavedInParts, context.DeadlineExceeded))
	notSaving := func(cluster string) []string {
		var lines []string
		for _, line := range visible(logs.all()) {
			if strings.Contains(line, fmt.Sprintf("cluster %q history is not saving", cluster)) {
				lines = append(lines, line)
			}
		}
		return lines
	}

	for round := range 2 {
		service.finishHistorySave(cache, generation, slow)
		if shown := visible(logs.all()); len(shown) != 0 || problems().Len() != 0 {
			t.Fatalf("round %d: one failed save showed %q and raised %d problems, want debug only", round, shown, problems().Len())
		}
		if debug := logs.all(); len(debug) != 1 || !strings.Contains(debug[0], `cluster "saves" history save failed`) {
			t.Fatalf("round %d: one failed save logged %q, want one debug line", round, debug)
		}
		service.finishHistorySave(cache, generation, nil)
		if shown := visible(logs.all()); len(shown) != 0 || problems().Len() != 0 {
			t.Fatalf("round %d: a save after one failure showed %q and left %d problems", round, shown, problems().Len())
		}
		logs.reset()
	}

	service.finishHistorySave(cache, generation, slow)
	service.finishHistorySave(cache, generation, slow)
	warned := notSaving("saves")
	if len(warned) != 1 || !strings.HasPrefix(warned[0], "WARN ") || !strings.Contains(warned[0], `cluster "saves" history is not saving (storage unavailable)`) || !strings.Contains(warned[0], "check the history database") {
		t.Fatalf("two failed saves in a row logged %q, want one warning naming the cluster and what to check", warned)
	}
	service.finishHistorySave(cache, generation, slow)
	if again := notSaving("saves"); len(again) != 1 {
		t.Fatalf("a third failed save in a row warned again within the throttle: %q", again)
	}
	service.finishHistorySave(cache, generation, nil)
	if problems().Len() != 1 || len(visible(logs.all())) != 1 {
		t.Fatalf("a saved capture after the warning showed %q at default level", visible(logs.all()))
	}
	service.finishHistorySave(cache, generation, slow)
	if again := notSaving("saves"); len(again) != 1 {
		t.Fatalf("one failed save after a saved capture warned: %q", again)
	}

	lost := NewService(nil, Scope{OrgID: "default", ClusterID: "lost"}, 0)
	lost.finishHistorySave(historyCache(t), generation, storageStageFailure("journal", context.DeadlineExceeded))
	warned = notSaving("lost")
	if len(warned) != 1 || !strings.HasPrefix(warned[0], "WARN ") || !strings.Contains(warned[0], "check the history database") {
		t.Fatalf("one failed save that kept nothing logged %q, want one warning naming the cluster and what to check", warned)
	}
}

// A save that failed after the store kept the capture's journal in parts
// loses nothing: the next capture's save adopts the parts, so that capture
// records no coverage gap. A save that failed with nothing kept, or after a
// failure that kept nothing, leaves the gap for the next capture.
func TestNextCaptureRecordsAGapOnlyWhenTheDroppedJournalWasNotKept(t *testing.T) {
	isolateProblems(t, 0, nil)
	timeout := storageStageFailure("journal", context.DeadlineExceeded)
	keptInParts := storageStageFailure("journal", fmt.Errorf("%w: %w", storage.ErrEvidenceSavedInParts, context.DeadlineExceeded))
	for _, test := range []struct {
		name     string
		failures []error
		gap      bool
	}{
		{name: "journal kept in parts", failures: []error{keptInParts}},
		{name: "journal kept in parts twice", failures: []error{keptInParts, keptInParts}},
		{name: "nothing kept", failures: []error{timeout}, gap: true},
		{name: "nothing kept, then kept in parts", failures: []error{timeout, keptInParts}, gap: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := newTestService(t, "http://127.0.0.1:1", Scope{OrgID: "default", ClusterID: "gap", CredentialID: "unchanged"})
			service.SetChangeStorage(storage.NewMemory())
			service.changes.evidenceEnabled = true
			started := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
			cycle := func(at time.Time) inventoryGeneration {
				kinds := map[string]kubeindex.KindStatus{}
				for kind := range indexedResourceIDs {
					kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: at, CompletedAt: at.Add(time.Second)}
				}
				return inventoryGeneration{Revision: at.Format(time.RFC3339), View: kubeindex.Snapshot{Kinds: kinds, Records: []kubeindex.Record{
					{Kind: "Namespace", Name: "kube-system", UID: "physical"},
					{Kind: "Deployment", Namespace: "shop", Name: "api", UID: "api-root", CreatedAt: started.Add(-time.Hour)},
				}}}
			}
			saved := cycle(started)
			if err := service.prepareEvidence(t.Context(), &saved, inventoryGeneration{}); err != nil {
				t.Fatal(err)
			}
			if err := service.commitEvidence(t.Context(), saved); err != nil {
				t.Fatal(err)
			}
			cache := historyCache(t)
			service.finishHistorySave(cache, saved, nil)
			for i, failure := range test.failures {
				dropped := cycle(started.Add(time.Duration(i+1) * 10 * time.Second))
				dropped.EvidenceBatch = &storage.EvidenceBatch{ID: fmt.Sprintf("capture:dropped-%d", i)}
				service.finishHistorySave(cache, dropped, failure)
			}

			next := cycle(started.Add(time.Minute))
			if err := service.prepareEvidence(t.Context(), &next, previousCapture(cache)); err != nil {
				t.Fatal(err)
			}
			gaps := 0
			for _, record := range next.EvidenceBatch.Records {
				if record.Type == "coverage_gap" {
					gaps++
				}
			}
			if test.gap && gaps == 0 {
				t.Fatal("the capture after a dropped one whose journal was not kept recorded no coverage gap")
			}
			if !test.gap && gaps != 0 {
				t.Fatalf("the capture that adopts the dropped capture's journal parts recorded %d coverage gaps", gaps)
			}
		})
	}
}
