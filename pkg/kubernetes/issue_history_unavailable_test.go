package kubernetes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// stageTimeoutStore answers like a history store whose reads come back with a
// bare context.DeadlineExceeded at one stage of an occurrence lookup: the
// scope lookup, the scope record, the checkpoint read before the query, or
// the checkpoint read after it. Every other read goes to the real store.
type stageTimeoutStore struct {
	storage.Provider
	storage.EvidenceStore
	storage.KubernetesInventoryStore
	stage       string
	scopeKey    string
	hits        *atomic.Int32
	occurrences *atomic.Int32
}

func (store stageTimeoutStore) FindEvidenceScope(ctx context.Context, orgID, clusterID, binding string) (storage.EvidenceScope, error) {
	if store.stage == "scope_lookup" {
		store.hits.Add(1)
		return storage.EvidenceScope{}, context.DeadlineExceeded
	}
	return storage.EvidenceScope{}, storage.ErrUnsupported
}

func (store stageTimeoutStore) ReadBlob(name string) ([]byte, error) {
	if store.stage == "scope_record" && name == store.scopeKey {
		store.hits.Add(1)
		return nil, context.DeadlineExceeded
	}
	return store.Provider.ReadBlob(name)
}

func (store stageTimeoutStore) EvidenceCheckpoint(ctx context.Context, scope storage.EvidenceScope) (storage.EvidenceCheckpoint, error) {
	// Before any occurrence query the read is the pre-query checkpoint; once
	// one has run it is the post-query recheck.
	if store.stage == "checkpoint" && store.occurrences.Load() == 0 || store.stage == "latest_checkpoint" && store.occurrences.Load() > 0 {
		store.hits.Add(1)
		return storage.EvidenceCheckpoint{}, context.DeadlineExceeded
	}
	return store.EvidenceStore.EvidenceCheckpoint(ctx, scope)
}

func (store stageTimeoutStore) QueryEvidence(ctx context.Context, scope storage.EvidenceScope, query storage.EvidenceQuery) (storage.EvidencePage, error) {
	if query.Type == "occurrence" {
		store.occurrences.Add(1)
	}
	return store.EvidenceStore.QueryEvidence(ctx, scope, query)
}

// A deadline that the store returns unwrapped, at any stage of the occurrence
// lookup, degrades the live page instead of failing it.
func TestLiveIssuesDegradeWhenAnyHistoryReadStageTimesOut(t *testing.T) {
	for _, stage := range []string{"scope_lookup", "scope_record", "checkpoint", "latest_checkpoint"} {
		t.Run(stage, func(t *testing.T) {
			service, store, _ := reviewHistoryService(t)
			reviewHistoryCycle(t, service)
			ctx := liveBrokenPodsContext(t.Context(), "api-0", "api-1")
			hits, occurrences := &atomic.Int32{}, &atomic.Int32{}
			service.SetChangeStorage(stageTimeoutStore{Provider: service.usageProvider(), EvidenceStore: store, stage: stage, scopeKey: service.historyScopeKey(), hits: hits, occurrences: occurrences})
			// The cached capture scope would skip the scope reads; drop it so
			// those stages are reached.
			service.changes.mu.Lock()
			delete(service.changes.inventories, service.indexScope())
			service.changes.mu.Unlock()
			page, err := service.Issues(ctx, IssueOptions{})
			if hits.Load() == 0 {
				t.Fatalf("the %s stage was never read; the fixture does not reach it", stage)
			}
			if err != nil {
				t.Fatalf("a bare deadline at the %s stage failed the live page: %v", stage, err)
			}
			history := 0
			for _, failure := range page.Partial {
				if failure.Class == "historical_evidence_unavailable" {
					history++
				}
			}
			if len(page.Items) == 0 || !page.Sync.Partial || history != 1 {
				t.Fatalf("want live items, a partial page and one history failure, got items=%d partial=%t history=%d", len(page.Items), page.Sync.Partial, history)
			}
			for _, item := range page.Items {
				if item.Broken && (!item.Partial || item.OccurrenceID != "" || item.BrokeAt != nil) {
					t.Fatalf("a root kept an occurrence selector after the %s stage timed out: %+v", stage, item)
				}
			}
		})
	}
}

// Incomplete stored history for several roots is still one page-level
// history failure, not one per root.
func TestLiveIssuesReportIncompleteHistoryOncePerPage(t *testing.T) {
	service, store, _ := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	gap := storage.EvidencePage{Items: []storage.EvidenceRecord{{Type: "coverage_gap", Payload: json.RawMessage(`{}`)}}}
	service.SetChangeStorage(occurrenceLookupFailureStore{Provider: service.usageProvider(), EvidenceStore: store, page: gap})
	pods := []string{"api-0", "api-1", "api-2"}
	page, err := service.Issues(liveBrokenPodsContext(t.Context(), pods...), IssueOptions{})
	if err != nil {
		t.Fatalf("incomplete history failed the live page: %v", err)
	}
	history, broken := 0, 0
	for _, failure := range page.Partial {
		if failure.Class == "historical_evidence_unavailable" {
			history++
		}
	}
	for _, item := range page.Items {
		if !item.Broken {
			continue
		}
		broken++
		if !item.Partial || item.OccurrenceID != "" || item.BrokeAt != nil {
			t.Fatalf("a root with incomplete history kept an occurrence selector: %+v", item)
		}
	}
	if broken != len(pods) || !page.Sync.Partial || history != 1 {
		t.Fatalf("want %d partial roots and one history failure, got broken=%d partial=%t history=%d: %+v", len(pods), broken, page.Sync.Partial, history, page.Partial)
	}
}

// A broken root whose saved history also holds an occurrence of another rule
// that the reader may not see (its kind is outside the connector's read
// authority, as a custom resource's is) still pins the live issue to its own
// open occurrence: the answer is complete. Only when the live rule's own
// occurrence is the one that cannot be read is the answer partial, and the
// log then says why and what to check, once.
func TestLiveIssuePinsItsOccurrenceBesideAnUnreadableOneOfAnotherRule(t *testing.T) {
	for _, own := range []bool{true, false} {
		t.Run(fmt.Sprintf("own occurrence readable=%t", own), func(t *testing.T) {
			service, store, scope := reviewHistoryService(t)
			reviewHistoryCycle(t, service)
			now := time.Now().UTC()
			opened := now.Add(-2 * time.Hour)
			checkpoint, err := store.EvidenceCheckpoint(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			batch := storage.EvidenceBatch{ID: "capture:occurrences", Expected: checkpoint.ID, Generation: checkpoint.Generation, At: now.Add(-time.Minute), Epoch: "synthetic"}
			occurrence := func(rule, authorizationKind string) storage.EvidenceIssue {
				raw, _ := json.Marshal(Issue{Root: ObjectRef{Kind: "Pod", Namespace: "shop", Name: "api-0", UID: "api-0"}, Rule: rule, Severity: "critical", Broken: true, FirstSeen: opened, LastSeen: batch.At, BrokeAt: &opened})
				return storage.EvidenceIssue{AuthorizationKind: authorizationKind, Key: "api-0/" + rule, Kind: "Pod", Namespace: "shop", UID: "api-0", Rule: rule, Broken: true, FirstSeen: opened, LastSeen: batch.At, Payload: raw}
			}
			batch.Issues = append(batch.Issues, occurrence("custom.resource_failed", "FluentBit"))
			if own {
				batch.Issues = append(batch.Issues, occurrence("pod.crash_loop", "Pod"))
			}
			if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
				t.Fatal(err)
			}
			isolateProblems(t, 10*time.Minute, nil)
			setLogLevel(t, "info")
			var output bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&output)
			t.Cleanup(func() { log.SetOutput(previous) })
			page, err := service.Issues(liveBrokenPodsContext(t.Context(), "api-0"), IssueOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var live *Issue
			for position := range page.Items {
				if page.Items[position].Root.UID == "api-0" && page.Items[position].Broken {
					live = &page.Items[position]
				}
			}
			if live == nil {
				t.Fatalf("the broken Pod is not listed: %+v", page.Items)
			}
			warnings := strings.Count(output.String(), "without their saved occurrence (history not authorized)")
			if own {
				if page.Sync.Partial || len(page.Partial) != 0 || live.Partial || live.OccurrenceID == "" || live.BrokeAt == nil {
					t.Fatalf("an unreadable occurrence of another rule made the answer partial: sync=%+v partial=%+v live=%+v", page.Sync, page.Partial, *live)
				}
				if warnings != 0 {
					t.Fatalf("a complete answer logged a warning: %s", output.String())
				}
				return
			}
			if !page.Sync.Partial || !live.Partial || live.OccurrenceID != "" {
				t.Fatalf("an unreadable own occurrence was not reported partial: sync=%+v live=%+v", page.Sync, *live)
			}
			if _, err := service.Issues(liveBrokenPodsContext(t.Context(), "api-0"), IssueOptions{}); err != nil {
				t.Fatal(err)
			}
			if warnings := strings.Count(output.String(), "without their saved occurrence (history not authorized)"); warnings != 1 || !strings.Contains(output.String(), "check that the connector identity can list") {
				t.Fatalf("want one warning naming the cause and what to check across two answers, got %d: %s", warnings, output.String())
			}
		})
	}
}

// liveCustomOwnedJobContext pins an inventory in which a failed Job is owned
// by a custom resource the connector does not read, beside the given broken
// Pods.
func liveCustomOwnedJobContext(ctx context.Context, pods ...string) context.Context {
	at := time.Now().UTC()
	kinds := map[string]kubeindex.KindStatus{}
	for kind := range indexedResourceIDs {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: at, CompletedAt: at}
	}
	records := []kubeindex.Record{
		{Kind: "Namespace", Name: "kube-system", UID: "physical"},
		{Kind: "Job", Namespace: "vault", Name: "upgrade-path-1", UID: "job-1", Summary: map[string]string{"failed": "1"}, Owners: []kubeindex.OwnerRef{{APIVersion: "example.com/v1", Kind: "Crown", Namespace: "vault", Name: "upgrade-path", UID: "crown-1", Controller: true, ControllerKnown: true}}},
	}
	for _, pod := range pods {
		records = append(records, kubeindex.Record{Kind: "Pod", Namespace: "shop", Name: pod, UID: pod, Phase: "Running", ReadyStatus: "False", ReadyTransitionAt: at.Add(-time.Minute), Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", RestartCount: 2}}})
	}
	return pinInventory(ctx, inventoryGeneration{View: kubeindex.Snapshot{Kinds: kinds, Records: records}})
}

// A broken issue whose root is a custom resource the connector never reads
// has its saved occurrence under that kind, which no credential can prove
// readable. The row is listed without it, marked partial and naming the kind
// it cannot track, while the answer and its counts stay complete and the
// default log stays quiet. A readable kind's occurrence that cannot be read
// beside it still makes the answer partial.
func TestLiveIssueOfAnUnreadOwnerKindKeepsTheAnswerComplete(t *testing.T) {
	for _, readableGap := range []bool{false, true} {
		t.Run(fmt.Sprintf("readable kind also unreadable=%t", readableGap), func(t *testing.T) {
			service, store, scope := reviewHistoryService(t)
			reviewHistoryCycle(t, service)
			now := time.Now().UTC()
			opened := now.Add(-2 * time.Hour)
			checkpoint, err := store.EvidenceCheckpoint(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			batch := storage.EvidenceBatch{ID: "capture:occurrences", Expected: checkpoint.ID, Generation: checkpoint.Generation, At: now.Add(-time.Minute), Epoch: "synthetic"}
			occurrence := func(root ObjectRef, rule, authorizationKind string) storage.EvidenceIssue {
				raw, _ := json.Marshal(Issue{Root: root, Rule: rule, Severity: "critical", Broken: true, FirstSeen: opened, LastSeen: batch.At, BrokeAt: &opened})
				return storage.EvidenceIssue{AuthorizationKind: authorizationKind, Key: root.UID + "/" + rule, Kind: root.Kind, Namespace: root.Namespace, UID: root.UID, Rule: rule, Broken: true, FirstSeen: opened, LastSeen: batch.At, Payload: raw}
			}
			crown := ObjectRef{Kind: "Crown", Namespace: "vault", Name: "upgrade-path", UID: "crown-1"}
			batch.Issues = append(batch.Issues, occurrence(crown, "job.failed", issueAuthorizationKind(Issue{Root: crown, Rule: "job.failed"})))
			pods := []string{}
			if readableGap {
				// The Pod's saved record is of another rule under a kind
				// outside the read authority, so its own occurrence is not
				// found in an incomplete page.
				pod := ObjectRef{Kind: "Pod", Namespace: "shop", Name: "api-0", UID: "api-0"}
				batch.Issues = append(batch.Issues, occurrence(pod, "custom.resource_failed", "FluentBit"))
				pods = append(pods, "api-0")
			}
			if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
				t.Fatal(err)
			}
			isolateProblems(t, 10*time.Minute, nil)
			setLogLevel(t, "info")
			var output bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&output)
			t.Cleanup(func() { log.SetOutput(previous) })
			for range 2 {
				page, err := service.Issues(liveCustomOwnedJobContext(t.Context(), pods...), IssueOptions{Broken: true})
				if err != nil {
					t.Fatal(err)
				}
				var row *Issue
				for position := range page.Items {
					if page.Items[position].Root.UID == "crown-1" {
						row = &page.Items[position]
					}
				}
				if row == nil || row.Rule != "job.failed" || !row.Broken {
					t.Fatalf("the fixture lists no broken issue rooted at the custom resource: %+v", page.Items)
				}
				if !row.Partial || row.OccurrenceID != "" || row.BrokeAt != nil || !containsString(row.Untracked, "Crown") {
					t.Fatalf("the row of an unread owner kind does not carry its marker: %+v", *row)
				}
				if page.CountUnknown || page.Broken.Total != len(pods)+1 {
					t.Fatalf("the broken count is not known: count_unknown=%t broken=%+v", page.CountUnknown, page.Broken)
				}
				if readableGap {
					if !page.Sync.Partial || len(page.Partial) != 1 || page.Partial[0].Class != "historical_evidence_unavailable" {
						t.Fatalf("a readable kind's unreadable occurrence beside an unread owner kind did not make the answer partial: sync=%+v partial=%+v", page.Sync, page.Partial)
					}
					continue
				}
				if page.Sync.Partial || len(page.Partial) != 0 {
					t.Fatalf("an issue of an unread owner kind made the answer partial: sync=%+v partial=%+v", page.Sync, page.Partial)
				}
			}
			if readableGap {
				if warnings := strings.Count(output.String(), "(history not authorized)"); warnings != 1 {
					t.Fatalf("want one throttled warning for the readable kind across two answers, got %d: %s", warnings, output.String())
				}
				return
			}
			if output.Len() != 0 {
				t.Fatalf("an unread owner kind logged at the default level: %s", output.String())
			}
		})
	}
}

// A history read the cluster denies still fails the answer when an issue of an
// unread owner kind is open: that row's limit never stands in for a denial.
func TestLiveIssueOfAnUnreadOwnerKindDoesNotHideADeniedHistoryRead(t *testing.T) {
	for _, cause := range []error{ErrForbidden, ErrUnauthorized} {
		t.Run(errorClass(cause), func(t *testing.T) {
			service, store, _ := reviewHistoryService(t)
			reviewHistoryCycle(t, service)
			service.SetChangeStorage(occurrenceLookupFailureStore{Provider: service.usageProvider(), EvidenceStore: store, cause: cause})
			page, err := service.Issues(liveCustomOwnedJobContext(t.Context()), IssueOptions{Broken: true})
			if !errors.Is(err, cause) || len(page.Items) != 0 {
				t.Fatalf("a denied history read was not reported: items=%d err=%v", len(page.Items), err)
			}
		})
	}
}

// A pod rule's occurrence is saved under Pod, a kind the connector reads, even
// when the Pod's root is a custom resource it never reads. When that Pod
// occurrence cannot be found in an incomplete saved page, the answer is
// partial as for any readable kind; the root's unread kind never excuses it.
func TestLivePodIssueUnderAnUnreadOwnerKindStaysFailClosed(t *testing.T) {
	service, store, scope := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	now := time.Now().UTC()
	opened := now.Add(-2 * time.Hour)
	checkpoint, err := store.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	batch := storage.EvidenceBatch{ID: "capture:occurrences", Expected: checkpoint.ID, Generation: checkpoint.Generation, At: now.Add(-time.Minute), Epoch: "synthetic"}
	crown := ObjectRef{Kind: "Crown", Namespace: "vault", Name: "upgrade-path", UID: "crown-1"}
	// Only the root's job rule is saved, under the unread kind, so the saved
	// page is incomplete and holds no Pod occurrence.
	raw, _ := json.Marshal(Issue{Root: crown, Rule: "job.failed", Severity: "critical", Broken: true, FirstSeen: opened, LastSeen: batch.At, BrokeAt: &opened})
	batch.Issues = append(batch.Issues, storage.EvidenceIssue{AuthorizationKind: "Crown", Key: "crown-1/job.failed", Kind: "Crown", Namespace: "vault", UID: "crown-1", Rule: "job.failed", Broken: true, FirstSeen: opened, LastSeen: batch.At, Payload: raw})
	if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
		t.Fatal(err)
	}
	isolateProblems(t, 10*time.Minute, nil)
	at := time.Now().UTC()
	kinds := map[string]kubeindex.KindStatus{}
	for kind := range indexedResourceIDs {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: at, CompletedAt: at}
	}
	records := []kubeindex.Record{
		{Kind: "Namespace", Name: "kube-system", UID: "physical"},
		{Kind: "Job", Namespace: "vault", Name: "upgrade-path-1", UID: "job-1", Owners: []kubeindex.OwnerRef{{APIVersion: "example.com/v1", Kind: "Crown", Namespace: "vault", Name: "upgrade-path", UID: "crown-1", Controller: true, ControllerKnown: true}}},
		{Kind: "Pod", Namespace: "vault", Name: "upgrade-path-1-x", UID: "pod-1", Phase: "Running", ReadyStatus: "False", ReadyTransitionAt: at.Add(-time.Minute), Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", RestartCount: 2}}, Owners: []kubeindex.OwnerRef{{APIVersion: "batch/v1", Kind: "Job", Namespace: "vault", Name: "upgrade-path-1", UID: "job-1", Controller: true, ControllerKnown: true}}},
	}
	ctx := pinInventory(t.Context(), inventoryGeneration{View: kubeindex.Snapshot{Kinds: kinds, Records: records}})
	page, err := service.Issues(ctx, IssueOptions{Broken: true})
	if err != nil {
		t.Fatal(err)
	}
	var row *Issue
	for position := range page.Items {
		if page.Items[position].Root.UID == "crown-1" && strings.HasPrefix(page.Items[position].Rule, "pod.") {
			row = &page.Items[position]
		}
	}
	if row == nil || !row.Broken {
		t.Fatalf("the fixture lists no broken pod issue rooted at the custom resource: %+v", page.Items)
	}
	if !page.Sync.Partial || len(page.Partial) != 1 || page.Partial[0].Class != "historical_evidence_unavailable" {
		t.Fatalf("a Pod occurrence that could not be read under an unread owner kind did not make the answer partial: sync=%+v partial=%+v", page.Sync, page.Partial)
	}
	if !row.Partial || row.OccurrenceID != "" || row.BrokeAt != nil || containsString(row.Untracked, "Crown") {
		t.Fatalf("the pod row was treated as an untracked kind instead of an unreadable occurrence: %+v", *row)
	}
}

// An owner kind is written by whoever creates the owned Job, so a kind that
// carries a line break is quoted and the note stays one line.
func TestUnreadOwnerKindNoteStaysOneLine(t *testing.T) {
	service, _, _ := reviewHistoryService(t)
	isolateProblems(t, 10*time.Minute, nil)
	setLogLevel(t, "debug")
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	service.logOccurrencesOfUnreadKinds(map[string]int{"Crown\nkubernetes: forged line": 1})
	written := strings.TrimRight(output.String(), "\n")
	if written == "" || strings.Count(written, "\n") != 0 {
		t.Fatalf("want exactly one log line, got %q", output.String())
	}
	if !strings.Contains(written, `"Crown\nkubernetes: forged line"`) {
		t.Fatalf("the kind is not quoted: %q", written)
	}
}
