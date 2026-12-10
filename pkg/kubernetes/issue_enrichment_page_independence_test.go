package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// historyReadFaultStore lets a test fail the history read while the rest of the
// evidence store keeps working. Embedding the interfaces keeps the provider's
// advertised method set (Provider, EvidenceStore, BlobCAS) intact for the
// service's type assertions.
type historyReadFaultStore struct {
	storage.Provider
	storage.EvidenceStore
	storage.KubernetesInventoryStore
	storage.BlobCAS
	failReads atomic.Bool
}

func (store *historyReadFaultStore) QueryEvidence(ctx context.Context, scope storage.EvidenceScope, query storage.EvidenceQuery) (storage.EvidencePage, error) {
	if store.failReads.Load() && query.Type == "change" {
		return storage.EvidencePage{}, errors.New("synthetic history read failure")
	}
	return store.EvidenceStore.QueryEvidence(ctx, scope, query)
}

func issueHistoryService(t *testing.T, provider storage.Provider) *Service {
	t.Helper()
	service := newTestService(t, inventoryProjectionEndpoint(t), Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(provider)
	return service
}

// commitCappedChangeWindow establishes history authority and stores 501 changes in
// one break window. Every enriched issue that reads this window hits the
// 500-change page cap.
func commitCappedChangeWindow(t *testing.T, service *Service, brokeAt time.Time) {
	t.Helper()
	now := time.Now().UTC()
	commitInventoryFixtureHistory(t, service, storage.EvidenceBatch{ID: "capture:fixture-base", At: now, Epoch: "fixture"})
	scope := storage.EvidenceScope{OrgID: "org", ClusterID: "cluster", ClusterUID: "physical"}
	checkpoint, err := service.evidenceStore().EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	records := make([]storage.EvidenceRecord, 0, 501)
	for position := 0; position < 501; position++ {
		change := Change{
			ID:        fmt.Sprintf("cap-%03d", position),
			Cluster:   "cluster",
			Kind:      "Deployment",
			Namespace: "shop",
			Name:      "target",
			UID:       "target",
			RootUID:   "target",
			Type:      kubechanges.ImageChanged,
			At:        brokeAt.Add(-time.Minute),
			Source:    "reconstructed",
		}
		raw, err := json.Marshal(change)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, storage.EvidenceRecord{
			AuthorizationKind: "Deployment", ID: "change:" + change.ID, Type: "change",
			Kind: change.Kind, Name: change.Name, Namespace: change.Namespace, UID: change.UID,
			RootUID: change.RootUID, Rule: string(change.Type), At: change.At, ObservedAt: now,
			Epoch: "fixture", Payload: raw,
		})
	}
	commitInventoryFixtureHistory(t, service, storage.EvidenceBatch{ID: "capture:fixture-cap", Expected: checkpoint.ID, Generation: checkpoint.Generation, At: now, Epoch: "fixture", Records: records})
}

func brokenDeploymentRecord(uid, name string, brokeAt time.Time) kubeindex.Record {
	return kubeindex.Record{
		UID: uid, Kind: "Deployment", Namespace: "shop", Name: name,
		Replicas: 1, Available: 0,
		AvailableStatus:       "False",
		AvailableTransitionAt: brokeAt,
		Summary:               map[string]string{"desired_replicas": "1", "available_replicas": "0"},
	}
}

func issueNamed(t *testing.T, page IssuePage, name string) Issue {
	t.Helper()
	for _, issue := range page.Items {
		if issue.Root.Name == name {
			return issue
		}
	}
	t.Fatalf("issue %q absent from %d items", name, len(page.Items))
	return Issue{}
}

func requireNoPageHistoryPartial(t *testing.T, page IssuePage) {
	t.Helper()
	if page.Sync.Partial {
		t.Fatal("a bounded per-issue history read marked the page partial")
	}
	for _, partial := range page.Partial {
		if partial.ResourceID == "kubernetes.history" {
			t.Fatalf("a per-issue history cap leaked into a page-level partial: class=%s", partial.Class)
		}
	}
}

// the same issue is enriched identically whether it lands on page 1 or
// page 2. Its >500-change window marks only that issue; the page stays clean.
func TestIssuesEnrichmentIsPageIndependent(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	brokeAt := now.Add(-6 * time.Hour)
	provider := storage.NewMemory()
	service := issueHistoryService(t, provider)
	commitCappedChangeWindow(t, service, brokeAt)

	newer := func(count int) []kubeindex.Record {
		records := make([]kubeindex.Record, 0, count+1)
		for position := 1; position <= count; position++ {
			uid := fmt.Sprintf("newer-%d", position)
			records = append(records, brokenDeploymentRecord(uid, uid, brokeAt.Add(time.Duration(position)*time.Hour)))
		}
		return append(records, brokenDeploymentRecord("target", "target", brokeAt))
	}

	// Five issues: the target is the fifth, so it is enriched from page 1.
	seedInventory(t, service, newer(4))
	page, err := service.Issues(t.Context(), IssueOptions{Namespace: "shop", Broken: true, IncludeChanges: true, Limit: 5})
	if err != nil || len(page.Items) != 5 || page.Next != "" {
		t.Fatalf("single-page issues = %+v err=%v", page, err)
	}
	requireNoPageHistoryPartial(t, page)
	first := issueNamed(t, page, "target")
	if !first.Partial || !first.HistoryTruncated {
		t.Fatalf("page-1 target did not warn about its capped window: partial=%t truncated=%t", first.Partial, first.HistoryTruncated)
	}
	// The other enriched issues read their own, disjoint windows and must not
	// inherit the target's cap.
	for _, issue := range page.Items {
		if issue.Root.Name != "target" && (issue.Partial || issue.HistoryTruncated) {
			t.Fatalf("issue %q inherited another issue's capped window: partial=%t truncated=%t", issue.Root.Name, issue.Partial, issue.HistoryTruncated)
		}
	}

	// Six issues: the same target is the oldest item, now on page 2.
	seedInventory(t, service, newer(5))
	page1, err := service.Issues(t.Context(), IssueOptions{Namespace: "shop", Broken: true, IncludeChanges: true, Limit: 5})
	if err != nil || len(page1.Items) != 5 || page1.Next == "" {
		t.Fatalf("first paged issues = %+v err=%v", page1, err)
	}
	requireNoPageHistoryPartial(t, page1)
	for _, issue := range page1.Items {
		if issue.Root.Name == "target" {
			t.Fatal("fixture did not move the target to page 2")
		}
		if issue.Partial || issue.HistoryTruncated {
			t.Fatalf("unread window %q was marked truncated", issue.Root.Name)
		}
	}
	page2, err := service.Issues(t.Context(), IssueOptions{Namespace: "shop", Broken: true, IncludeChanges: true, Limit: 5, Cursor: page1.Next})
	if err != nil || len(page2.Items) != 1 {
		t.Fatalf("second paged issues = %+v err=%v", page2, err)
	}
	requireNoPageHistoryPartial(t, page2)
	second := issueNamed(t, page2, "target")

	if first.Partial != second.Partial || first.HistoryTruncated != second.HistoryTruncated {
		t.Fatalf("partial flags changed across pages: page1 partial=%t truncated=%t page2 partial=%t truncated=%t", first.Partial, first.HistoryTruncated, second.Partial, second.HistoryTruncated)
	}
	if !reflect.DeepEqual(first.Changes, second.Changes) {
		t.Fatalf("same issue got different changes on page 1 and page 2: page1=%d page2=%d", len(first.Changes), len(second.Changes))
	}
	if len(second.Changes) == 0 {
		t.Fatal("capped window returned no linked change, so page independence was not exercised")
	}
}

// A failed history read marks only the issue that uses the window: its
// changes are partial, the answer itself is not, and nothing is reported
// against the answer, so the issue counts stay known.
func TestIssuesHistoryReadErrorMarksOnlyItsIssue(t *testing.T) {
	brokeAt := time.Now().UTC().Add(-time.Hour)
	memory := storage.NewMemory()
	fault := &historyReadFaultStore{Provider: memory, EvidenceStore: memory.(storage.EvidenceStore), KubernetesInventoryStore: inventoryStoreOf(memory), BlobCAS: memory.(storage.BlobCAS)}
	service := issueHistoryService(t, fault)
	commitCappedChangeWindow(t, service, brokeAt)
	seedInventory(t, service, []kubeindex.Record{brokenDeploymentRecord("target", "target", brokeAt)})

	fault.failReads.Store(true)
	page, err := service.Issues(t.Context(), IssueOptions{Namespace: "shop", Broken: true, IncludeChanges: true})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("issues with failed history read = %+v err=%v", page, err)
	}
	if page.Sync.Partial || len(page.Partial) != 0 {
		t.Fatalf("a failed history read made the answer partial: sync.partial=%t partial_failures=%+v", page.Sync.Partial, page.Partial)
	}
	// A read error is not a cap: the issue's changes are partial, but it must
	// not claim that some changes were left unloaded.
	target := issueNamed(t, page, "target")
	if !target.ChangesPartial || !target.Partial || target.HistoryTruncated {
		t.Fatalf("read error flags on the issue: changes_partial=%t partial=%t truncated=%t", target.ChangesPartial, target.Partial, target.HistoryTruncated)
	}
}

// A history store that keeps failing the reads that attach changes to issues
// writes one warning naming the cluster and what to check, not one per page
// load; it repeats once per throttle window with a count, and the store
// answering again writes nothing at info or above.
func TestIssueChangesReadFailureWarnsOncePerWindow(t *testing.T) {
	logs := captureLogLines(t, "info")
	clock := newFakeClock()
	isolateProblems(t, 10*time.Minute, clock.Now)
	brokeAt := time.Now().UTC().Add(-time.Hour)
	memory := storage.NewMemory()
	fault := &historyReadFaultStore{Provider: memory, EvidenceStore: memory.(storage.EvidenceStore), KubernetesInventoryStore: inventoryStoreOf(memory), BlobCAS: memory.(storage.BlobCAS)}
	service := issueHistoryService(t, fault)
	commitCappedChangeWindow(t, service, brokeAt)
	seedInventory(t, service, []kubeindex.Record{brokenDeploymentRecord("target", "target", brokeAt)})
	load := func() {
		t.Helper()
		if _, err := service.Issues(t.Context(), IssueOptions{Namespace: "shop", Broken: true, IncludeChanges: true}); err != nil {
			t.Fatal(err)
		}
	}
	fault.failReads.Store(true)
	load()
	want := `WARN kubernetes: cluster "cluster" issues are shown without their recent changes: the history store failed the read (storage unavailable); check that the database, or the data directory, Versus stores history in is reachable`
	if lines := logs.all(); len(lines) != 1 || lines[0] != want {
		t.Fatalf("first failed read lines = %q\nwant %q", lines, want)
	}
	for range 5 {
		clock.advance(30 * time.Second)
		load()
	}
	if lines := logs.all(); len(lines) != 1 {
		t.Fatalf("failed reads inside the throttle window wrote more: %q", lines[1:])
	}
	clock.advance(10 * time.Minute)
	load()
	if lines := logs.all(); len(lines) != 2 || !strings.HasPrefix(lines[1], `WARN kubernetes: cluster "cluster" issues are shown without their recent changes`) || !strings.Contains(lines[1], "still failing, 7 times since") {
		t.Fatalf("a lasting failure after one window lines = %q", lines)
	}
	fault.failReads.Store(false)
	load()
	load()
	if lines := logs.all(); len(lines) != 2 {
		t.Fatalf("the store answering again, and healthy loads after it, wrote at info or above: %q", lines[2:])
	}
}

// An issue whose own correlation window is small must be enriched the same
// whether or not an older issue with a capped window is enriched beside it.
// The two windows overlap by one minute, so they are read together when both
// issues are on the page.
func TestIssuesEnrichmentIgnoresANeighboursCappedWindow(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	brokeAt := now.Add(-6 * time.Hour)
	neighbourBrokeAt := brokeAt.Add(31 * time.Minute)
	provider := storage.NewMemory()
	service := issueHistoryService(t, provider)
	commitCappedChangeWindow(t, service, brokeAt)

	scope := storage.EvidenceScope{OrgID: "org", ClusterID: "cluster", ClusterUID: "physical"}
	checkpoint, err := service.evidenceStore().EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	change := Change{
		ID: "neighbour-image", Cluster: "cluster", Kind: "Deployment", Namespace: "shop",
		Name: "neighbour", UID: "neighbour", RootUID: "neighbour",
		Type: kubechanges.ImageChanged, At: neighbourBrokeAt.Add(-time.Minute), Source: "reconstructed",
	}
	raw, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	commitInventoryFixtureHistory(t, service, storage.EvidenceBatch{
		ID: "capture:fixture-neighbour", Expected: checkpoint.ID, Generation: checkpoint.Generation, At: now, Epoch: "fixture",
		Records: []storage.EvidenceRecord{{
			AuthorizationKind: "Deployment", ID: "change:" + change.ID, Type: "change",
			Kind: change.Kind, Name: change.Name, Namespace: change.Namespace, UID: change.UID,
			RootUID: change.RootUID, Rule: string(change.Type), At: change.At, ObservedAt: now,
			Epoch: "fixture", Payload: raw,
		}},
	})
	seedInventory(t, service, []kubeindex.Record{
		brokenDeploymentRecord("target", "target", brokeAt),
		brokenDeploymentRecord("neighbour", "neighbour", neighbourBrokeAt),
	})

	// Limit 1: the newer neighbour is alone on page 1 and reads only its window.
	alonePage, err := service.Issues(t.Context(), IssueOptions{Namespace: "shop", Broken: true, IncludeChanges: true, Limit: 1})
	if err != nil || len(alonePage.Items) != 1 || alonePage.Items[0].Root.Name != "neighbour" {
		t.Fatalf("neighbour-only page = %+v err=%v", alonePage, err)
	}
	alone := alonePage.Items[0]
	if alone.HistoryTruncated || len(alone.Changes) == 0 {
		t.Fatalf("fixture: neighbour alone truncated=%t changes=%d, want an untruncated linked change", alone.HistoryTruncated, len(alone.Changes))
	}

	// Limit 5: both issues are enriched on the same page.
	sharedPage, err := service.Issues(t.Context(), IssueOptions{Namespace: "shop", Broken: true, IncludeChanges: true, Limit: 5})
	if err != nil || len(sharedPage.Items) != 2 {
		t.Fatalf("shared page = %+v err=%v", sharedPage, err)
	}
	requireNoPageHistoryPartial(t, sharedPage)
	if target := issueNamed(t, sharedPage, "target"); !target.HistoryTruncated {
		t.Fatal("fixture: target window was not capped")
	}
	shared := issueNamed(t, sharedPage, "neighbour")
	if shared.Partial != alone.Partial || shared.HistoryTruncated != alone.HistoryTruncated {
		t.Fatalf("neighbour warning depends on the page: alone partial=%t truncated=%t changes=%d, beside capped issue partial=%t truncated=%t changes=%d", alone.Partial, alone.HistoryTruncated, len(alone.Changes), shared.Partial, shared.HistoryTruncated, len(shared.Changes))
	}
	if !reflect.DeepEqual(alone.Changes, shared.Changes) {
		t.Fatalf("neighbour changes depend on the page: alone=%d beside capped issue=%d", len(alone.Changes), len(shared.Changes))
	}
}

// Without the evidence store, Issues reads the local change store. A
// cluster-scoped root still reads its own window there and sees only changes
// of its own kind; a namespaced root keeps its own changes and its Pods' Node
// changes exactly once.
func TestIssueChangesFromTheLocalChangeStoreIncludeClusterScopedRoots(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	brokeAt := now.Add(-10 * time.Minute)
	service := newTestService(t, inventoryProjectionEndpoint(t), Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(storage.NewMemory())
	if service.evidenceStore() != nil || service.changeStore() == nil {
		t.Fatal("the fixture must read the local change store")
	}
	node := kubeindex.Record{UID: "node-a", Kind: "Node", Name: "node-a", ReadyStatus: "False", ReadyTransitionAt: brokeAt}
	deployment := brokenDeploymentRecord("deploy-web", "web", brokeAt)
	pod := kubeindex.Record{UID: "web-pod", Kind: "Pod", Namespace: "shop", Name: "web-pod", NodeName: "node-a", Phase: "Running",
		Owners: []kubeindex.OwnerRef{{UID: "deploy-web", Kind: "Deployment", Name: "web", Namespace: "shop"}}}
	seedInventory(t, service, []kubeindex.Record{node, deployment, pod})
	coverage := map[string]kubechanges.Gap{}
	for kind := range captureCadences {
		coverage[kind] = kubechanges.Gap{From: now.Add(-2 * time.Hour), To: now.Add(time.Hour)}
	}
	changed := brokeAt.Add(-5 * time.Minute)
	changes := []Change{
		{ID: "node-change", Cluster: "cluster", Kind: "Node", Name: "node-a", UID: "node-a", RootUID: "node-a", Type: kubechanges.SpecChanged, At: changed, Source: "observed"},
		{ID: "deploy-change", Cluster: "cluster", Kind: "Deployment", Namespace: "shop", Name: "web", UID: "deploy-web", RootUID: "deploy-web", Type: kubechanges.ImageChanged, At: changed, Source: "observed"},
	}
	if err := service.changeStore().Commit(changes, nil, coverage, "", now); err != nil {
		t.Fatal(err)
	}
	linked := func(issue Issue) map[string]int {
		ids := map[string]int{}
		for _, change := range issue.Changes {
			ids[change.Change.ID]++
		}
		return ids
	}
	for _, read := range []struct {
		root, want, absent string
	}{
		{root: "node-a", want: "node-change", absent: "deploy-change"},
		{root: "deploy-web", want: "deploy-change"},
	} {
		page, err := service.Issues(t.Context(), IssueOptions{Broken: true, IncludeChanges: true, RootUID: read.root})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("%s: items=%d err=%v", read.root, len(page.Items), err)
		}
		ids := linked(page.Items[0])
		if ids[read.want] != 1 {
			t.Fatalf("%s: linked changes %v, want %s once", read.root, ids, read.want)
		}
		if read.absent != "" && ids[read.absent] != 0 {
			t.Fatalf("%s: linked changes %v include %s from outside its own window", read.root, ids, read.absent)
		}
	}
	page, err := service.Issues(t.Context(), IssueOptions{Broken: true, IncludeChanges: true, Limit: 10})
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("both roots: items=%d err=%v", len(page.Items), err)
	}
	for _, issue := range page.Items {
		for id, count := range linked(issue) {
			if count != 1 {
				t.Fatalf("%s linked %s %d times", issue.Root.Name, id, count)
			}
		}
		if issue.Root.Kind == "Node" && linked(issue)["node-change"] != 1 {
			t.Fatalf("the Node issue lost its change when listed beside a namespaced issue: %v", linked(issue))
		}
	}
}

// Before the first collection is saved, history is simply not established
// yet. The issue read still lists the live issue, unpinned and with its
// changes marked missing, and writes nothing at info or above: the database
// is not at fault, so nothing sends the operator to check it.
func TestIssuesBeforeHistoryIsEstablishedListLiveIssuesWithoutBlamingTheStore(t *testing.T) {
	logs := captureLogLines(t, "info")
	isolateProblems(t, 10*time.Minute, newFakeClock().Now)
	service := issueHistoryService(t, storage.NewMemory())
	service.changes.evidenceEnabled = true
	seedInventory(t, service, []kubeindex.Record{brokenDeploymentRecord("target", "target", time.Now().UTC().Add(-time.Hour))})

	for range 2 {
		page, err := service.Issues(t.Context(), IssueOptions{Broken: true, IncludeChanges: true, Limit: 5})
		if err != nil {
			t.Fatalf("issue read before history is established failed: %v", err)
		}
		target := issueNamed(t, page, "target")
		if target.OccurrenceID != "" || target.BrokeAt != nil {
			t.Fatalf("a live condition time was offered as a saved occurrence: occurrence=%q broke_at=%v", target.OccurrenceID, target.BrokeAt)
		}
		if !target.ChangesPartial {
			t.Fatal("the issue claims complete recent changes before any history was saved")
		}
		if page.Sync.Partial || len(page.Partial) != 0 {
			t.Fatalf("an unestablished history was reported against the whole answer: sync.partial=%t partial=%+v", page.Sync.Partial, page.Partial)
		}
	}
	if lines := logs.all(); len(lines) != 0 {
		t.Fatalf("issue reads before history is established wrote at info or above: %q", lines)
	}
}

// A recorded denial, a mismatch or a refused credential outranks "not yet
// established", so none is ever read as the first-start state.
func TestHistoryNotYetEstablishedExcludesDenials(t *testing.T) {
	if !historyNotYetEstablished(evidenceReadFailure(evidenceStoreQuery, errHistoryNotEstablished)) {
		t.Fatal("a wrapped unestablished history was not recognised")
	}
	for _, err := range []error{errHistoryAuthority, errors.Join(errHistoryNotEstablished, errHistoryAuthority), errors.Join(errHistoryNotEstablished, errHistoryMismatch), errors.Join(errHistoryNotEstablished, ErrForbidden), errors.Join(errHistoryNotEstablished, ErrUnauthorized), errHistoryUnavailable} {
		if historyNotYetEstablished(err) {
			t.Fatalf("%v was read as an unestablished history", err)
		}
	}
}

// namespacedHistoryStore narrows the saved authority, once asked, to one
// namespace: history exists for "shop" while no collection has been saved for
// any other namespace yet. With deny set, the saved authority instead records
// that "elsewhere" was denied.
type namespacedHistoryStore struct {
	*historyReadFaultStore
	narrow atomic.Bool
	deny   atomic.Bool
}

func (store *namespacedHistoryStore) EvidenceCheckpoint(ctx context.Context, scope storage.EvidenceScope) (storage.EvidenceCheckpoint, error) {
	checkpoint, err := store.historyReadFaultStore.EvidenceCheckpoint(ctx, scope)
	if err != nil || !store.narrow.Load() {
		return checkpoint, err
	}
	narrowed := map[string]storage.EvidenceAuthority{}
	for key, proof := range checkpoint.Authority {
		if strings.Contains(key, "@") {
			continue
		}
		proof.Namespace = "shop"
		narrowed[key+"@shop"] = proof
	}
	if store.deny.Load() {
		narrowed["Deployment@elsewhere"] = storage.EvidenceAuthority{Namespace: "elsewhere", State: "denied", ProvedAt: time.Now().UTC()}
	}
	checkpoint.Authority = narrowed
	return checkpoint, nil
}

// namespacedHistoryService has history saved for "shop" only, and one broken
// issue in "shop" and one in "elsewhere".
func namespacedHistoryService(t *testing.T) (*Service, *namespacedHistoryStore) {
	t.Helper()
	brokeAt := time.Now().UTC().Add(-time.Hour)
	memory := storage.NewMemory()
	store := &namespacedHistoryStore{historyReadFaultStore: &historyReadFaultStore{Provider: memory, EvidenceStore: memory.(storage.EvidenceStore), KubernetesInventoryStore: inventoryStoreOf(memory), BlobCAS: memory.(storage.BlobCAS)}}
	service := issueHistoryService(t, store)
	commitCappedChangeWindow(t, service, brokeAt)
	other := brokenDeploymentRecord("other", "other", brokeAt.Add(time.Minute))
	other.Namespace = "elsewhere"
	seedInventory(t, service, []kubeindex.Record{brokenDeploymentRecord("target", "target", brokeAt), other})
	store.narrow.Store(true)
	return service, store
}

// Where history is saved for some namespaces but not yet for the issue's own,
// the issue stands unpinned and the answer says saved history is missing, so
// it does not read as complete.
func TestIssuesWithoutHistoryForOneNamespaceMarkTheAnswerPartial(t *testing.T) {
	service, _ := namespacedHistoryService(t)
	page, err := service.Issues(t.Context(), IssueOptions{Broken: true, Limit: 5})
	if err != nil {
		t.Fatalf("issue read with history for one namespace only failed: %v", err)
	}
	other := issueNamed(t, page, "other")
	if other.OccurrenceID != "" || other.BrokeAt != nil || !other.Partial {
		t.Fatalf("issue without saved history: occurrence=%q broke_at=%v partial=%t, want unpinned and partial", other.OccurrenceID, other.BrokeAt, other.Partial)
	}
	marked := false
	for _, failure := range page.Partial {
		marked = marked || failure.Class == "historical_evidence_unavailable"
	}
	if !page.Sync.Partial || !marked {
		t.Fatalf("answer missing saved history reads as complete: sync.partial=%t partial=%+v", page.Sync.Partial, page.Partial)
	}
}

// A change read that fails in the store is warned about even when an earlier
// window on the page only has no saved history yet.
func TestIssueChangesStoreFailureWarnsBehindAnUnsavedNamespace(t *testing.T) {
	logs := captureLogLines(t, "info")
	isolateProblems(t, 10*time.Minute, newFakeClock().Now)
	service, store := namespacedHistoryService(t)
	store.failReads.Store(true)
	page, err := service.Issues(t.Context(), IssueOptions{Broken: true, IncludeChanges: true, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 || page.Items[0].Root.Name != "other" {
		t.Fatalf("fixture did not put the unsaved namespace's window first: %+v", page.Items)
	}
	want := `WARN kubernetes: cluster "cluster" issues are shown without their recent changes: the history store failed the read (storage unavailable); check that the database, or the data directory, Versus stores history in is reachable`
	warned := []string{}
	for _, line := range logs.all() {
		if strings.Contains(line, "recent changes") {
			warned = append(warned, line)
		}
	}
	if len(warned) != 1 || warned[0] != want {
		t.Fatalf("change read warnings = %q\nwant %q", warned, want)
	}
}

// A change read refused because the connector is not authorized for that
// history is named as such, once per throttle window, and points at the
// connector's access, never at the database.
func TestIssueChangesHistoryDenialWarnsAboutAccessNotTheStore(t *testing.T) {
	logs := captureLogLines(t, "info")
	clock := newFakeClock()
	isolateProblems(t, 10*time.Minute, clock.Now)
	service, store := namespacedHistoryService(t)
	store.deny.Store(true)
	for range 2 {
		// The saved-occurrence lookup refuses the denied namespace too, so the
		// answer itself may fail; only the change read's warning is checked.
		_, _ = service.Issues(t.Context(), IssueOptions{Broken: true, IncludeChanges: true, Limit: 5})
		clock.advance(30 * time.Second)
	}
	want := `WARN kubernetes: cluster "cluster": the recent changes of these issues could not be read: the saved history of these resources is not authorized for the connector (history not authorized); check that the connector identity can still list the kinds and namespaces these issues are about`
	warned := []string{}
	for _, line := range logs.all() {
		if strings.Contains(line, "recent changes") {
			warned = append(warned, line)
		}
	}
	if len(warned) != 1 || warned[0] != want {
		t.Fatalf("change read warnings = %q\nwant %q", warned, want)
	}
}

// An error that carries both a denial and an unestablished history is
// answered as the denial: not retryable, never "wait and retry".
func TestDiagnoseErrorPrefersADenialOverAnUnestablishedHistory(t *testing.T) {
	for _, err := range []error{
		errors.Join(errHistoryNotEstablished, errHistoryAuthority),
		evidenceReadFailure(evidenceStoreQuery, errors.Join(errHistoryNotEstablished, errHistoryAuthority)),
		errors.Join(errHistoryNotEstablished, errHistoryMismatch),
		errors.Join(errHistoryNotEstablished, ErrForbidden),
		errors.Join(errHistoryNotEstablished, ErrUnauthorized),
	} {
		if detail := DiagnoseError(err); detail.Code == "history_not_established" || detail.Retryable {
			t.Fatalf("%v answered %+v, want the denial", err, detail)
		}
	}
	if detail := DiagnoseError(errors.Join(errHistoryNotEstablished, errHistoryAuthority)); detail.Code != "history_authority_denied" {
		t.Fatalf("joined denial answered %q, want history_authority_denied", detail.Code)
	}
	if detail := DiagnoseError(evidenceReadFailure(evidenceStoreQuery, errHistoryNotEstablished)); detail.Code != "history_not_established" || !detail.Retryable {
		t.Fatalf("unestablished history answered %+v, want retryable history_not_established", detail)
	}
}
