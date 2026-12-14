package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// brokenFleet pins a ready generation of revision in which each namespace
// holds the given number of crash-looping standalone pods, each its own root.
func brokenFleet(ctx context.Context, revision string, at time.Time, namespaces map[string]int) context.Context {
	return pinInventory(ctx, brokenFleetGeneration(revision, at, namespaces))
}

func brokenFleetGeneration(revision string, at time.Time, namespaces map[string]int) inventoryGeneration {
	kinds := map[string]kubeindex.KindStatus{}
	for kind := range indexedResourceIDs {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: at, CompletedAt: at}
	}
	names := make([]string, 0, len(namespaces))
	for namespace := range namespaces {
		names = append(names, namespace)
	}
	sort.Strings(names)
	records := []kubeindex.Record{{Kind: "Namespace", Name: "kube-system", UID: "physical"}}
	for _, namespace := range names {
		for position := 0; position < namespaces[namespace]; position++ {
			name := fmt.Sprintf("%s-%02d", namespace, position)
			records = append(records, kubeindex.Record{Kind: "Pod", Namespace: namespace, Name: name, UID: revision + "-" + name, Phase: "Running", ReadyStatus: "False", ReadyTransitionAt: at.Add(-time.Duration(position+1) * time.Minute), Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", RestartCount: 2}}})
		}
	}
	return inventoryGeneration{Revision: revision, View: kubeindex.Snapshot{Kinds: kinds, Records: records}}
}

func issueIdentities(items []Issue) []string {
	identities := make([]string, len(items))
	for position, item := range items {
		identities[position] = item.Root.Namespace + "/" + item.Root.Name + "/" + item.Rule
	}
	return identities
}

// The first page of the unfiltered broken list is answered from the issue set
// of its generation: built by the first read, then kept. It carries the same
// totals, severity counts, rows and next page as a read that classifies the
// whole cluster, so the Overview and the Issues page agree.
func TestUnfilteredBrokenListAnswersFromTheKeptIssueSet(t *testing.T) {
	service, _, _ := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	ctx := brokenFleet(t.Context(), "fleet-1", time.Now().UTC(), map[string]int{"shop": 30, "store": 25})
	first, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if first.source != "issue_set_built" {
		t.Fatalf("the first read was answered by %q, want the issue set it builds", first.source)
	}
	kept, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if kept.source != "issue_set" || kept.CapturedAt == nil {
		t.Fatalf("the second read was answered by %q (captured_at %v), want the kept issue set", kept.source, kept.CapturedAt)
	}
	classified, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if classified.source != "classified" {
		t.Fatalf("a 100-row read was answered by %q, want a classification", classified.source)
	}
	if kept.Total != 55 || kept.Broken.Total != 55 || kept.Total != classified.Total || fmt.Sprint(kept.Broken.BySeverity) != fmt.Sprint(classified.Broken.BySeverity) || fmt.Sprint(kept.Totals) != fmt.Sprint(classified.Totals) {
		t.Fatalf("kept totals %d/%d %v %v differ from classified %d %v %v", kept.Total, kept.Broken.Total, kept.Broken.BySeverity, kept.Totals, classified.Total, classified.Broken.BySeverity, classified.Totals)
	}
	if want := issueIdentities(classified.Items[:5]); fmt.Sprint(issueIdentities(kept.Items)) != fmt.Sprint(want) {
		t.Fatalf("kept rows %v, want %v", issueIdentities(kept.Items), want)
	}
	if kept.Next == "" {
		t.Fatal("the kept first page has no next page over 55 issues")
	}
	second, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5, Cursor: kept.Next})
	if err != nil {
		t.Fatalf("the next page of a kept first page: %v", err)
	}
	if want := issueIdentities(classified.Items[5:10]); fmt.Sprint(issueIdentities(second.Items)) != fmt.Sprint(want) {
		t.Fatalf("second page %v, want %v", issueIdentities(second.Items), want)
	}
}

// A kept set holds every namespace; each read sees only the namespaces proved
// for it, in its rows and in its counts. A read whose namespaces the set's
// first rows do not cover is answered by classifying instead.
func TestIssueSetIsNarrowedToTheNamespacesEachReadMaySee(t *testing.T) {
	service, _, _ := reviewHistoryService(t)
	generation := brokenFleetGeneration("fleet-narrow", time.Now().UTC(), map[string]int{"shop": 60, "store": 3})
	set := service.buildIssueSet(issueSetKey(generation.Revision, generation.View.Kinds), generation.View, false, 0)
	items, bySeverity, total, ok := set.serve(map[string]bool{"shop": true}, 5)
	if !ok || total != 60 || bySeverity["warning"]+bySeverity["critical"]+bySeverity["info"] != 60 {
		t.Fatalf("shop reader: ok=%t total=%d by severity %v, want 60 shop issues", ok, total, bySeverity)
	}
	for _, item := range items {
		if item.Root.Namespace != "shop" {
			t.Fatalf("a shop-only reader was served %s/%s", item.Root.Namespace, item.Root.Name)
		}
	}
	items, _, total, ok = set.serve(map[string]bool{"store": true}, 5)
	for _, item := range items {
		if item.Root.Namespace != "store" {
			t.Fatalf("a store-only reader was served %s/%s", item.Root.Namespace, item.Root.Name)
		}
	}
	if total != 3 || ok != (len(items) >= 3) {
		t.Fatalf("store reader: ok=%t total=%d rows=%d; a set without the reader's rows must not answer", ok, total, len(items))
	}
	_, _, total, _ = set.serve(nil, 5)
	if total != 63 {
		t.Fatalf("a whole-cluster reader counted %d issues, want 63", total)
	}
}

// revocableCluster answers every request like reviewHistoryService's cluster
// until deny is set; then every read but the cluster identity is forbidden.
func revocableCluster(t *testing.T) (*Service, *atomic.Bool) {
	t.Helper()
	deny := &atomic.Bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/namespaces/kube-system" {
			writeJSON(w, map[string]any{"metadata": map[string]any{"uid": "physical"}})
			return
		}
		if deny.Load() {
			w.WriteHeader(http.StatusForbidden)
			writeJSON(w, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "Forbidden", "code": 403})
			return
		}
		writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{}})
	}))
	t.Cleanup(server.Close)
	service := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(storage.NewMemory())
	return service, deny
}

// A kept issue set never outlives the authority of the reads it answers: once
// the identity may no longer read workloads, the next read after its proof
// lapses is refused, with no row served.
func TestRevokedReaderGetsForbiddenInsteadOfTheKeptIssueSet(t *testing.T) {
	service, deny := revocableCluster(t)
	clock := &atomic.Pointer[time.Time]{}
	start := time.Now()
	clock.Store(&start)
	service.workloadAuthority.clock = func() time.Time { return *clock.Load() }
	ctx := brokenFleet(t.Context(), "fleet-revoke", time.Now().UTC(), map[string]int{"shop": 4})
	page, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5})
	if err != nil || len(page.Items) != 4 {
		t.Fatalf("before the revoke: items=%d err=%v", len(page.Items), err)
	}
	if kept, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5}); err != nil || kept.source != "issue_set" {
		t.Fatalf("the set was not kept before the revoke: source=%q err=%v", kept.source, err)
	}
	deny.Store(true)
	later := start.Add(time.Hour)
	clock.Store(&later)
	denied, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5})
	if !errors.Is(err, ErrForbidden) || len(denied.Items) != 0 || denied.Total != 0 {
		t.Fatalf("after the revoke: items=%d total=%d err=%v, want forbidden with no row", len(denied.Items), denied.Total, err)
	}
}

// A replica that does not capture builds the set on its first read, keeps it
// for its generation, and builds a new one for a new generation or once a
// capture interval has passed.
func TestReaderBuildsItsOwnIssueSetAndKeepsItOneInterval(t *testing.T) {
	service, _, _ := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	at := time.Now().UTC()
	read := func(revision string) string {
		t.Helper()
		page, err := service.Issues(brokenFleet(t.Context(), revision, at, map[string]int{"shop": 3}), IssueOptions{Broken: true, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		return page.source
	}
	if source := read("reader-1"); source != "issue_set_built" {
		t.Fatalf("first read: %q", source)
	}
	if source := read("reader-1"); source != "issue_set" {
		t.Fatalf("second read of the same generation: %q", source)
	}
	if source := read("reader-2"); source != "issue_set_built" {
		t.Fatalf("first read of a new generation: %q", source)
	}
	set := service.changes.issueSets[service.indexScope()]
	if set.expires.IsZero() || set.expires.After(time.Now().Add(historyCaptureInterval())) {
		t.Fatalf("a read-built set expires at %v, want within one capture interval", set.expires)
	}
	service.changes.mu.Lock()
	set.expires = time.Now().Add(-time.Second)
	service.changes.mu.Unlock()
	if source := read("reader-2"); source != "issue_set_built" {
		t.Fatalf("a read after the set expired: %q", source)
	}
}

// The capture cycle keeps the issue set of the generation it prepares, so the
// first read after publication answers from it.
func TestCaptureKeepsTheIssueSetOfItsGeneration(t *testing.T) {
	service, _, _ := reviewHistoryService(t)
	generation := reviewHistoryGeneration(t, service)
	fleet := brokenFleetGeneration("captured", time.Now().UTC(), map[string]int{"shop": 3})
	generation.View.Records = append(generation.View.Records, fleet.View.Records[1:]...)
	generation.Revision = "captured"
	if err := service.prepareEvidence(t.Context(), &generation, inventoryGeneration{}); err != nil {
		t.Fatal(err)
	}
	if err := service.commitEvidence(t.Context(), generation); err != nil {
		t.Fatal(err)
	}
	page, err := service.Issues(pinInventory(t.Context(), generation), IssueOptions{Broken: true, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if page.source != "issue_set" || page.Total != 3 {
		t.Fatalf("first read after the capture: source=%q total=%d, want the captured set of 3", page.source, page.Total)
	}
}

// Keeping issue sets and history answers does not grow with uptime: 500
// cycles of new generations and new broken roots leave one set per scope, a
// bounded set, a first-seen record of the current roots only and a bounded
// answer store.
func TestOverviewStateStaysFlatAcrossCycles(t *testing.T) {
	service, _, _ := reviewHistoryService(t)
	at := time.Now().UTC()
	answers := service.historyAnswers()
	for cycle := 0; cycle < 500; cycle++ {
		generation := brokenFleetGeneration(fmt.Sprintf("cycle-%03d", cycle), at.Add(time.Duration(cycle)*time.Second), map[string]int{"shop": 60})
		service.captureIssueSet(generation)
		answers.keep(fmt.Sprintf("answer-%03d", cycle), "stamp", cycle)
	}
	service.changes.mu.Lock()
	sets, seen := len(service.changes.issueSets), len(service.changes.firstSeen[service.indexScope()])
	set := service.changes.issueSets[service.indexScope()]
	service.changes.mu.Unlock()
	if sets != 1 || len(set.items) != issueSetLimit || cap(set.items) != issueSetLimit || len(set.breaks) != issueSetLimit {
		t.Fatalf("after 500 cycles: %d sets, last holds %d items (cap %d) and %d breaks", sets, len(set.items), cap(set.items), len(set.breaks))
	}
	if seen != 60 {
		t.Fatalf("after 500 cycles the first-seen record holds %d roots, want the 60 current ones", seen)
	}
	answers.mu.Lock()
	entries, order := len(answers.entries), len(answers.order)
	answers.mu.Unlock()
	if entries > historyAnswerLimit || order > historyAnswerLimit {
		t.Fatalf("after 500 answers: %d kept, %d in order; want at most %d", entries, order, historyAnswerLimit)
	}
}

// historyReadCounter counts checkpoint reads and change reads, and can fail
// change reads of chosen namespaces.
type historyReadCounter struct {
	storage.Provider
	storage.EvidenceStore
	storage.KubernetesInventoryStore
	storage.KubernetesBreakLogStore
	storage.BlobCAS
	checkpoints, changes *atomic.Int32
	fail                 map[string]error
}

func countHistoryReads(service *Service, fail map[string]error) historyReadCounter {
	provider := service.usageProvider()
	counter := historyReadCounter{Provider: provider, EvidenceStore: provider.(storage.EvidenceStore), KubernetesInventoryStore: inventoryStoreOf(provider), KubernetesBreakLogStore: storage.KubernetesBreakLogStoreOf(provider), BlobCAS: provider.(storage.BlobCAS), checkpoints: &atomic.Int32{}, changes: &atomic.Int32{}, fail: fail}
	service.SetChangeStorage(counter)
	return counter
}

func (counter historyReadCounter) EvidenceCheckpoint(ctx context.Context, scope storage.EvidenceScope) (storage.EvidenceCheckpoint, error) {
	counter.checkpoints.Add(1)
	return counter.EvidenceStore.EvidenceCheckpoint(ctx, scope)
}

func (counter historyReadCounter) QueryEvidence(ctx context.Context, scope storage.EvidenceScope, query storage.EvidenceQuery) (storage.EvidencePage, error) {
	if query.Type == "change" {
		counter.changes.Add(1)
		if err := counter.fail[query.Namespace]; err != nil {
			return storage.EvidencePage{}, err
		}
	}
	return counter.EvidenceStore.QueryEvidence(ctx, scope, query)
}

// saveChanges commits, at the given time, one image change to the first pod
// brokenFleet puts in each namespace for revision.
func saveChanges(t *testing.T, store storage.EvidenceStore, scope storage.EvidenceScope, revision, id string, at time.Time, namespaces ...string) {
	t.Helper()
	batch := storage.EvidenceBatch{ID: "capture:" + id, At: at, Epoch: "synthetic"}
	for _, namespace := range namespaces {
		name := namespace + "-00"
		change := kubechanges.Change{ID: id + "-" + namespace, Cluster: "cluster", Kind: "Pod", Namespace: namespace, Name: name, UID: revision + "-" + name, RootUID: revision + "-" + name, Type: kubechanges.ImageChanged, At: at}
		raw, _ := json.Marshal(change)
		batch.Records = append(batch.Records, storage.EvidenceRecord{AuthorizationKind: "Pod", ID: "change:" + change.ID, Type: "change", At: at, ObservedAt: at, Namespace: namespace, Name: change.Name, Kind: change.Kind, UID: change.UID, RootUID: change.RootUID, Rule: string(change.Type), Epoch: "synthetic", Payload: raw})
	}
	if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
		t.Fatal(err)
	}
}

// The changes of an issue page are read under one checkpoint read and one
// authority recheck for every window, and the page's occurrence lookup shares
// that checkpoint read. While the history stays unchanged, the next read of
// the page costs that one checkpoint read and no change read.
func TestIssueChangesShareOneCheckpointReadAndAreKeptWhileHistoryIsUnchanged(t *testing.T) {
	service, store, scope := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	now := time.Now().UTC()
	namespaces := []string{"alpha", "bravo", "charlie", "delta", "echo"}
	saveChanges(t, store, scope, "fleet-changes", "before", now.Add(-10*time.Minute), namespaces...)
	fleet := map[string]int{}
	for _, namespace := range namespaces {
		fleet[namespace] = 1
	}
	ctx := brokenFleet(t.Context(), "fleet-changes", now, fleet)
	counter := countHistoryReads(service, nil)
	cold, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5, IncludeChanges: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(cold.Items) != 5 || cold.Revision == 0 {
		t.Fatalf("cold read: %d items at revision %d", len(cold.Items), cold.Revision)
	}
	for _, item := range cold.Items {
		if len(item.Changes) == 0 || item.ChangesPartial {
			t.Fatalf("%s/%s has %d changes (changes_partial=%t), want its namespace's change", item.Root.Namespace, item.Root.Name, len(item.Changes), item.ChangesPartial)
		}
	}
	if reads, checkpoints := counter.changes.Load(), counter.checkpoints.Load(); reads != 5 || checkpoints > 4 {
		t.Fatalf("cold read made %d change reads and %d checkpoint reads; want 5 windows under one checkpoint read and one recheck, plus the occurrence lookup's two", reads, checkpoints)
	}
	counter.changes.Store(0)
	counter.checkpoints.Store(0)
	warm, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5, IncludeChanges: true})
	if err != nil {
		t.Fatal(err)
	}
	if reads, checkpoints := counter.changes.Load(), counter.checkpoints.Load(); reads != 0 || checkpoints != 1 {
		t.Fatalf("warm read made %d change reads and %d checkpoint reads; want the one checkpoint read alone", reads, checkpoints)
	}
	for position := range warm.Items {
		if len(warm.Items[position].Changes) != len(cold.Items[position].Changes) || warm.Items[position].OccurrenceID != cold.Items[position].OccurrenceID {
			t.Fatalf("warm row %d differs from the cold one: %+v vs %+v", position, warm.Items[position], cold.Items[position])
		}
	}
}

// A change window that times out or that the history database fails keeps
// every row: only the issues that use that window are marked changes_partial.
// The answer itself stays complete, so its issue counts are known, and
// nothing is reported against the cluster or the answer.
func TestFailedChangeWindowMarksOnlyItsIssuesChangesPartial(t *testing.T) {
	for name, fault := range map[string]error{
		"timeout":     context.DeadlineExceeded,
		"store_fault": errors.New("connection refused"),
	} {
		t.Run(name, func(t *testing.T) {
			service, store, scope := reviewHistoryService(t)
			reviewHistoryCycle(t, service)
			now := time.Now().UTC()
			saveChanges(t, store, scope, "fleet-slow", "before", now.Add(-10*time.Minute), "fast", "slow")
			ctx := brokenFleet(t.Context(), "fleet-slow", now, map[string]int{"fast": 2, "slow": 2})
			countHistoryReads(service, map[string]error{"slow": fault})
			page, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5, IncludeChanges: true})
			if err != nil {
				t.Fatalf("a failed change window failed the answer: %v", err)
			}
			if len(page.Items) != 4 || page.Total != 4 {
				t.Fatalf("rows dropped: items=%d total=%d", len(page.Items), page.Total)
			}
			for _, item := range page.Items {
				slow := item.Root.Namespace == "slow"
				if item.ChangesPartial != slow {
					t.Fatalf("%s/%s changes_partial=%t", item.Root.Namespace, item.Root.Name, item.ChangesPartial)
				}
				if !slow && item.Partial {
					t.Fatalf("%s/%s beside the failed window is partial", item.Root.Namespace, item.Root.Name)
				}
			}
			if len(page.Partial) != 0 || page.Sync.Partial {
				t.Fatalf("a failed change window made the answer partial: sync.partial=%t partial_failures=%+v", page.Sync.Partial, page.Partial)
			}
		})
	}
}

// A change window is widened to whole minutes: since is floored and until is
// ceiled, never floored, so a change made a moment ago stays inside it.
func TestMinuteWindowCeilsUntilAndFloorsSince(t *testing.T) {
	base := time.Date(2026, 12, 4, 16, 17, 0, 0, time.UTC)
	since, until := minuteWindow(base.Add(-time.Hour+40*time.Second+123*time.Millisecond), base.Add(40*time.Second+5*time.Millisecond))
	if !since.Equal(base.Add(-time.Hour)) || !until.Equal(base.Add(time.Minute)) {
		t.Fatalf("window %s..%s, want %s..%s", since, until, base.Add(-time.Hour), base.Add(time.Minute))
	}
	since, until = minuteWindow(base.Add(-time.Hour), base)
	if !since.Equal(base.Add(-time.Hour)) || !until.Equal(base) {
		t.Fatalf("a whole-minute window moved to %s..%s", since, until)
	}
	if since, until = minuteWindow(time.Time{}, time.Time{}); !since.IsZero() || !until.IsZero() {
		t.Fatal("a zero bound was rounded")
	}
}

// Overview polls of a 60-minute change window within one minute read no
// change page while the history is unchanged, and a change saved since the
// previous poll is on the next one.
func TestChangePollShowsAChangeSavedSinceThePreviousPoll(t *testing.T) {
	service, store, scope := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	// One fixed instant in the middle of a past minute: every poll below
	// asks for the same minute window whatever the wall clock does.
	now := time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Second)
	saveChanges(t, store, scope, "poll", "earlier", now.Add(-20*time.Minute), "shop")
	counter := countHistoryReads(service, nil)
	poll := func(offset time.Duration) ChangePage {
		t.Helper()
		at := now.Add(offset)
		page, err := service.Changes(t.Context(), ChangeQuery{Since: at.Add(-time.Hour), Until: at, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	first := poll(0)
	if first.Total != 1 || first.Limit == 0 || first.CountUnknown || first.Revision == 0 {
		t.Fatalf("first poll: total=%d limit=%d unknown=%t revision=%d", first.Total, first.Limit, first.CountUnknown, first.Revision)
	}
	counter.changes.Store(0)
	again := poll(time.Millisecond)
	if counter.changes.Load() != 0 || again.Total != 1 {
		t.Fatalf("a poll of the same minute read %d change pages (total %d), want none", counter.changes.Load(), again.Total)
	}
	saveChanges(t, store, scope, "poll", "fresh", now, "shop")
	fresh := poll(2 * time.Millisecond)
	if fresh.Total != 2 || len(fresh.Items) != 2 || fresh.Revision <= first.Revision {
		t.Fatalf("the poll after a new change: total=%d items=%d revision %d after %d, want the new change", fresh.Total, len(fresh.Items), fresh.Revision, first.Revision)
	}
}

// A change page link issued for a minute-rounded window continues the list
// when the next request repeats the client's own unrounded window, and is
// refused for any other window.
func TestChangePageLinkFollowsTheRequestedWindow(t *testing.T) {
	service, store, scope := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	now := time.Now().UTC()
	saveChanges(t, store, scope, "links", "first", now.Add(-20*time.Minute), "alpha", "bravo", "charlie")
	since, until := now.Add(-time.Hour+1234*time.Millisecond), now.Add(-567*time.Millisecond)
	first, err := service.Changes(t.Context(), ChangeQuery{Since: since, Until: until, Limit: 2})
	if err != nil || len(first.Items) != 2 || first.Next == "" {
		t.Fatalf("first page: items=%d next=%t err=%v", len(first.Items), first.Next != "", err)
	}
	next, err := service.Changes(t.Context(), ChangeQuery{Since: since, Until: until, Limit: 2, Cursor: first.Next})
	if err != nil || len(next.Items) != 1 || !next.CountUnknown {
		t.Fatalf("next page with the client's window: items=%d unknown=%t err=%v", len(next.Items), next.CountUnknown, err)
	}
	if _, err := service.Changes(t.Context(), ChangeQuery{Since: since.Add(-time.Hour), Until: until, Limit: 2, Cursor: first.Next}); !errors.Is(err, ErrInvalidArguments) {
		t.Fatalf("a link reused on another window answered %v, want invalid arguments", err)
	}
}

// Answer stage timings are taken only when the debug log is on, and name each
// stage with its time.
func TestStageTimesAreTakenOnlyForTheDebugLog(t *testing.T) {
	setLogLevel(t, "info")
	quiet := startStages()
	quiet.mark("snapshot")
	if quiet != nil || quiet.String() != "" {
		t.Fatalf("stage times were taken at info level: %q", quiet.String())
	}
	setLogLevel(t, "debug")
	times := startStages()
	times.mark("snapshot")
	times.mark("authority")
	line := times.String()
	for _, part := range []string{"total=", "snapshot=", "authority="} {
		if !strings.Contains(line, part) {
			t.Fatalf("debug stage line %q lacks %q", line, part)
		}
	}
}

// crashLoopingPod adds a standalone crash-looping pod to the cluster fixture.
func (cluster *partialRoleCluster) crashLoopingPod(namespace, name string) {
	cluster.t.Helper()
	body := `{"operation":"upsert","resource":"pods","namespace":"` + namespace + `","name":"` + name + `","object":{"apiVersion":"v1","kind":"Pod","metadata":{"name":"` + name + `","namespace":"` + namespace + `","uid":"` + name + `-uid"},"spec":{"containers":[{"name":"app","image":"x"}]},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"False","lastTransitionTime":"2026-12-04T10:00:00Z"}],"containerStatuses":[{"name":"app","ready":false,"restartCount":3,"state":{"waiting":{"reason":"CrashLoopBackOff"}}}]}}}`
	recorder := httptest.NewRecorder()
	cluster.fixture.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/_fake/mutate", strings.NewReader(body)))
	if recorder.Code != http.StatusOK {
		cluster.t.Fatalf("seed pod %s/%s: %d %s", namespace, name, recorder.Code, recorder.Body.String())
	}
}

// brokenIn counts the rows and the broken total a namespace adds to the
// unfiltered first page of broken issues.
func brokenIn(page IssuePage, namespace string) int {
	rows := 0
	for _, item := range page.Items {
		if item.Root.Namespace == namespace {
			rows++
		}
	}
	return rows
}

// An identity bound inside namespaces sees, in the broken-issue first page
// answered from the kept issue set, only the namespaces it may read now: once
// its grant in one namespace is gone, that namespace's issues leave the rows
// and the counts, while the other namespace keeps its own.
func TestNamespaceOnlyReaderSeesOnlyItsNamespacesInTheKeptIssueSet(t *testing.T) {
	t.Parallel()
	cluster := namespaceOnlyCluster(t)
	cluster.crashLoopingPod("shop", "shop-crash")
	cluster.crashLoopingPod("payments", "payments-crash")
	cluster.cycle(nil, "Pod")
	ctx := t.Context()
	var before IssuePage
	eventually(t, "both namespaces' broken pods in the kept first page", func() bool {
		page, err := cluster.service.Issues(ctx, IssueOptions{Broken: true, Limit: 50})
		before = page
		return err == nil && brokenIn(page, "shop") > 0 && brokenIn(page, "payments") > 0
	})
	if !strings.HasPrefix(before.source, "issue_set") {
		t.Fatalf("the first page was answered by %q, want the issue set", before.source)
	}
	denied := "payments"
	cluster.denyNamespace.Store(&denied)
	var after IssuePage
	eventually(t, "the payments issues to leave the first page once its grant is gone", func() bool {
		page, err := cluster.service.Issues(ctx, IssueOptions{Broken: true, Limit: 50})
		after = page
		return err == nil && brokenIn(page, "payments") == 0
	})
	if brokenIn(after, "shop") == 0 || after.Total != brokenIn(after, "shop") || after.Broken.Total != after.Total || !strings.HasPrefix(after.source, "issue_set") {
		t.Fatalf("after the payments grant was removed: source=%q shop rows=%d total=%d broken=%d", after.source, brokenIn(after, "shop"), after.Total, after.Broken.Total)
	}
}

// A broken-issue answer that asks for current totals counts every current
// issue by severity, broken or not, as the unfiltered list counts them, on the
// kept issue set and on a classified read alike, narrowed to the namespaces a
// reader may see. Without the ask its totals keep their meaning: the broken
// issues it lists, and no current totals.
func TestBrokenListCurrentTotalsCountEveryCurrentIssue(t *testing.T) {
	service, _, _ := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	generation := brokenFleetGeneration("fleet-totals", time.Now().UTC(), map[string]int{"shop": 3, "store": 2})
	for position := 0; position < 40; position++ {
		namespace := "shop"
		if position%4 == 0 {
			namespace = "store"
		}
		name := fmt.Sprintf("pending-%02d", position)
		generation.View.Records = append(generation.View.Records, kubeindex.Record{Kind: "Pod", Namespace: namespace, Name: name, UID: "fleet-totals-" + name, Phase: "Pending", Summary: map[string]string{"phase": "Pending"}, CreatedAt: time.Now().UTC().Add(-time.Minute)})
	}
	ctx := pinInventory(t.Context(), generation)
	unfiltered, err := service.Issues(ctx, IssueOptions{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if unfiltered.Totals["warning"] < 40 || unfiltered.CurrentTotals != nil {
		t.Fatalf("fixture: the unfiltered list counts %v (current %v), want the 40 pending pods among its warnings", unfiltered.Totals, unfiltered.CurrentTotals)
	}
	for _, limit := range []int{5, 5, 100} {
		plain, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		if plain.CurrentTotals != nil || fmt.Sprint(plain.Totals) != fmt.Sprint(plain.Broken.BySeverity) || plain.Totals["critical"] != 5 || len(plain.Totals) != 1 {
			t.Fatalf("broken list (%s, limit %d) without the ask: totals %v, broken %v, current %v; want the 5 broken criticals only", plain.source, limit, plain.Totals, plain.Broken.BySeverity, plain.CurrentTotals)
		}
		asked, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: limit, IncludeCurrentTotals: true})
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(asked.CurrentTotals) != fmt.Sprint(unfiltered.Totals) || fmt.Sprint(asked.Totals) != fmt.Sprint(plain.Totals) {
			t.Fatalf("broken list (%s, limit %d): current %v, want the unfiltered list's %v; totals %v", asked.source, limit, asked.CurrentTotals, unfiltered.Totals, asked.Totals)
		}
	}
	set := service.keptIssueSet(issueSetKey(generation.Revision, generation.View.Kinds))
	if set == nil {
		t.Fatal("no issue set was kept")
	}
	shop, all := set.allTotals(map[string]bool{"shop": true}), set.allTotals(nil)
	if shop["warning"]+shop["critical"]+shop["info"] >= all["warning"]+all["critical"]+all["info"] || shop["warning"] < 30 {
		t.Fatalf("a shop-only reader counted %v of the whole cluster's %v", shop, all)
	}
}

// namespaceBoundFleet pins a generation read by an identity bound inside the
// shop namespace: Pods are read only per namespace and shop is the readable
// one. It holds a not-ready Node, readable to the identity, whose warning
// event sits in the payments namespace, plus broken pods in both namespaces.
func namespaceBoundFleet(ctx context.Context, at time.Time) context.Context {
	generation := brokenFleetGeneration("fleet-bound", at, map[string]int{"shop": 2, "payments": 2})
	pods := generation.View.Kinds["Pod"]
	pods.Error = "namespace_scope"
	generation.View.Kinds["Pod"] = pods
	generation.Namespaces = map[string]kubeindex.Snapshot{"shop": {Kinds: map[string]kubeindex.KindStatus{"Pod": {State: "ready", ObservedAt: at, CompletedAt: at}}}}
	generation.View.Records = append(generation.View.Records,
		kubeindex.Record{Kind: "Node", Name: "worker-1", UID: "worker-1", ReadyStatus: "False", ReadyTransitionAt: at.Add(-10 * time.Minute)},
		kubeindex.Record{Kind: "Event", Namespace: "payments", Name: "worker-1.down", UID: "worker-1-down", EventType: "Warning", Target: &kubeindex.OwnerRef{Kind: "Node", Name: "worker-1", UID: "worker-1"}, EventLastAt: at.Add(-time.Minute), EventCount: 7, Summary: map[string]string{"reason": "NodeNotReady", "type": "Warning"}},
	)
	return pinInventory(ctx, generation)
}

// A reader limited to some namespaces that can still read Nodes gets the same
// first page from the issue set path as from classifying, and no node issue
// carries evidence drawn from a namespace it may not read.
func TestNarrowedReaderGetsNodeIssuesWithoutOtherNamespacesEvidence(t *testing.T) {
	service, _ := revocableCluster(t)
	ctx := namespaceBoundFleet(t.Context(), time.Now().UTC())
	fromSet, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5, IncludeCurrentTotals: true})
	if err != nil {
		t.Fatal(err)
	}
	classified, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 100, IncludeCurrentTotals: true})
	if err != nil {
		t.Fatal(err)
	}
	node := false
	for _, item := range classified.Items {
		if item.Root.Namespace == "payments" {
			t.Fatalf("a shop-bound reader was served %s/%s", item.Root.Namespace, item.Root.Name)
		}
		if item.Root.Kind == "Node" {
			node = true
			if item.Evidence != nil && item.Evidence.Warnings != 0 {
				t.Fatalf("the node issue carries %d warning events from a namespace the reader may not see", item.Evidence.Warnings)
			}
		}
	}
	if !node {
		t.Fatalf("fixture: no node issue among %v", issueIdentities(classified.Items))
	}
	limit := min(5, len(classified.Items))
	got, _ := json.Marshal(struct {
		Items                  []Issue
		Totals, Current, Broke map[string]int
		Total                  int
	}{fromSet.Items, fromSet.Totals, fromSet.CurrentTotals, fromSet.Broken.BySeverity, fromSet.Total})
	want, _ := json.Marshal(struct {
		Items                  []Issue
		Totals, Current, Broke map[string]int
		Total                  int
	}{classified.Items[:limit], classified.Totals, classified.CurrentTotals, classified.Broken.BySeverity, classified.Total})
	if string(got) != string(want) {
		t.Fatalf("the first page (%s) differs from the classified answer:\n got %s\nwant %s", fromSet.source, got, want)
	}
}

// Every answer the Overview reads carries the history generation the commit
// stream announces for the same commit, as the same revision and evidence
// sequence pair, and moves with it on the next commit.
func TestAnswersCarryTheCommitStreamGeneration(t *testing.T) {
	service, store, scope := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	now := time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Second)
	saveChanges(t, store, scope, "fleet-pair", "first", now.Add(-10*time.Minute), "shop")
	ctx := brokenFleet(t.Context(), "fleet-pair", now, map[string]int{"shop": 2})
	check := func(when string) {
		t.Helper()
		event, err := service.CommitStatus(ctx)
		if err != nil || event.Revision == 0 || event.EvidenceSequence == 0 {
			t.Fatalf("%s: stream event %+v %v", when, event, err)
		}
		want := fmt.Sprintf("%d:%d", event.Revision, event.EvidenceSequence)
		issues, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5, IncludeChanges: true})
		if err != nil {
			t.Fatal(err)
		}
		changes, err := service.Changes(ctx, ChangeQuery{Since: now.Add(-time.Hour), Until: now, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		overview, err := service.Overview(ctx)
		if err != nil {
			t.Fatal(err)
		}
		health, err := service.SyncHealth(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for name, got := range map[string]string{
			"issues":   fmt.Sprintf("%d:%d", issues.Revision, issues.EvidenceSequence),
			"changes":  fmt.Sprintf("%d:%d", changes.Revision, changes.EvidenceSequence),
			"overview": fmt.Sprintf("%d:%d", overview.Revision, overview.EvidenceSequence),
			"sync":     fmt.Sprintf("%d:%d", health.Revision, health.EvidenceSequence),
		} {
			if got != want {
				t.Fatalf("%s: the %s answer carries generation %s, the stream event %s", when, name, got, want)
			}
		}
	}
	check("first commit")
	saveChanges(t, store, scope, "fleet-pair", "second", now, "shop")
	check("next commit")
}

// hookedHistoryCluster is reviewHistoryService's cluster with history kept,
// running onProof once on the first workload proof request after it is armed.
func hookedHistoryCluster(t *testing.T) (*Service, storage.EvidenceStore, storage.EvidenceScope, *atomic.Pointer[func()]) {
	t.Helper()
	armed := &atomic.Pointer[func()]{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/namespaces/kube-system" {
			writeJSON(w, map[string]any{"metadata": map[string]any{"uid": "physical"}})
			return
		}
		if r.URL.Path == "/api/v1/namespaces" {
			writeJSON(w, map[string]any{"apiVersion": "v1", "kind": "NamespaceList", "items": []any{map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"uid": "physical", "name": "kube-system"}}}})
			return
		}
		if r.URL.Query().Get("limit") == "1" {
			if hook := armed.Swap(nil); hook != nil {
				(*hook)()
			}
		}
		writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{}})
	}))
	t.Cleanup(server.Close)
	provider := storage.NewMemory()
	service := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(provider)
	service.changes.evidenceEnabled = true
	store := reviewProvedHistoryStore{EvidenceStore: provider.(storage.EvidenceStore), t: t, service: service, reads: &atomic.Int32{}}
	return service, store, storage.EvidenceScope{OrgID: "org", ClusterID: "cluster", ClusterUID: "physical"}, armed
}

// An issue answer is stamped with the history generation it read, never a
// later one: a commit that lands after the answer read its inventory leaves
// the answer stamped with the generation before it, so the commit stream's
// next event still makes the client read again.
func TestIssueAnswerIsNotStampedWithACommitAfterItsInventory(t *testing.T) {
	service, store, scope, armed := hookedHistoryCluster(t)
	reviewHistoryCycle(t, service)
	at := time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Second)
	saveChanges(t, store, scope, "fleet-race", "before", at.Add(-10*time.Minute), "shop")
	ctx := brokenFleet(t.Context(), "fleet-race", at, map[string]int{"shop": 2})
	before, err := service.CommitStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	landed := false
	land := func() {
		saveChanges(t, store, scope, "fleet-race", "landed", at, "shop")
		landed = true
	}
	armed.Store(&land)
	page, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5, IncludeChanges: true})
	if err != nil {
		t.Fatal(err)
	}
	after, err := service.CommitStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !landed || after.Revision == before.Revision {
		t.Fatalf("fixture: no commit landed during the read (landed=%t, revision %d → %d)", landed, before.Revision, after.Revision)
	}
	if page.Revision != before.Revision || page.EvidenceSequence != before.EvidenceSequence {
		t.Fatalf("the answer is stamped %d:%d; the inventory was read at %d:%d and %d:%d landed after it", page.Revision, page.EvidenceSequence, before.Revision, before.EvidenceSequence, after.Revision, after.EvidenceSequence)
	}
}

// stalledHistory is a history store whose checkpoint reads hang until their
// context ends, as a database that stopped answering does. It counts them.
type stalledHistory struct {
	historyReadCounter
	// release, when set, holds each checkpoint read until it is closed,
	// whatever the read's context says.
	release chan struct{}
}

func stallHistory(service *Service) stalledHistory {
	return stalledHistory{historyReadCounter: countHistoryReads(service, nil)}
}

func (store stalledHistory) EvidenceCheckpoint(ctx context.Context, _ storage.EvidenceScope) (storage.EvidenceCheckpoint, error) {
	store.checkpoints.Add(1)
	if store.release != nil {
		<-store.release
		return storage.EvidenceCheckpoint{}, context.DeadlineExceeded
	}
	<-ctx.Done()
	return storage.EvidenceCheckpoint{}, ctx.Err()
}

// An issue answer that reads no history (the timeline's and the cluster
// summary's) never asks the history store, so a stalled store cannot hold it.
func TestIssueAnswerWithoutHistoryNeverWaitsOnAStalledStore(t *testing.T) {
	service, _, _ := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	store := stallHistory(service)
	service.SetChangeStorage(store)
	ctx := brokenFleet(t.Context(), "fleet-stall-plain", time.Now().UTC(), map[string]int{"shop": 2})
	page, err := service.issuesSnapshot(ctx, IssueOptions{Broken: true, unpaged: true})
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("items=%d err=%v", len(page.Items), err)
	}
	if reads := store.checkpoints.Load(); reads != 0 || page.Revision != 0 {
		t.Fatalf("an answer without history made %d history checkpoint reads (stamp %d)", reads, page.Revision)
	}
}

// With the history store stalled, an answer with changes waits for one
// bounded checkpoint read only: it keeps its rows, marks their changes
// partial, carries no stamp and makes no second history read.
func TestEnrichedIssueAnswerWaitsOnAStalledStoreOnce(t *testing.T) {
	service, _, _ := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	store := stallHistory(service)
	service.SetChangeStorage(store)
	ctx := brokenFleet(t.Context(), "fleet-stall", time.Now().UTC(), map[string]int{"shop": 2})
	page, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5, IncludeChanges: true})
	if err != nil {
		t.Fatalf("a stalled history store failed the answer: %v", err)
	}
	if len(page.Items) != 2 || page.Revision != 0 || page.EvidenceSequence != 0 {
		t.Fatalf("items=%d stamp=%d:%d; want both rows and no stamp", len(page.Items), page.Revision, page.EvidenceSequence)
	}
	for _, item := range page.Items {
		if !item.ChangesPartial || item.OccurrenceID != "" {
			t.Fatalf("%s: changes_partial=%t occurrence=%q", item.Root.Name, item.ChangesPartial, item.OccurrenceID)
		}
	}
	if reads, changes := store.checkpoints.Load(), store.changes.Load(); reads != 1 || changes != 0 {
		t.Fatalf("the answer made %d checkpoint reads and %d change reads; want the one bounded read", reads, changes)
	}
}

// A history store step that does not follow its context cannot hold an issue
// answer either: the answer stops waiting for its checkpoint read after the
// bound and keeps its rows, without a stamp.
func TestIssueAnswerStopsWaitingOnAHistoryReadThatIgnoresItsContext(t *testing.T) {
	service, _, _ := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	store := stallHistory(service)
	store.release = make(chan struct{})
	t.Cleanup(func() { close(store.release) })
	service.SetChangeStorage(store)
	ctx := brokenFleet(t.Context(), "fleet-stuck", time.Now().UTC(), map[string]int{"shop": 2})
	type answer struct {
		page IssuePage
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		page, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5, IncludeChanges: true})
		done <- answer{page, err}
	}()
	result := waitFor(t, done, "an issue answer while its history read is stuck")
	if result.err != nil || len(result.page.Items) != 2 || result.page.Revision != 0 {
		t.Fatalf("items=%d stamp=%d err=%v; want both rows, no stamp", len(result.page.Items), result.page.Revision, result.err)
	}
}

// A warning event kept in a namespace the reader may not read, whose involved
// object is a pod in a namespace it may read, never reaches that reader: the
// first page from the issue set agrees with the classified answer, and the
// pod's issue carries no evidence from the event. A reader of every namespace
// still answers from the set.
func TestNarrowedReaderGetsNoEvidenceFromAnEventInAnotherNamespace(t *testing.T) {
	service, _ := revocableCluster(t)
	at := time.Now().UTC()
	generation := brokenFleetGeneration("fleet-xns", at, map[string]int{"shop": 2, "payments": 1})
	pods := generation.View.Kinds["Pod"]
	pods.Error = "namespace_scope"
	generation.View.Kinds["Pod"] = pods
	generation.Namespaces = map[string]kubeindex.Snapshot{"shop": {Kinds: map[string]kubeindex.KindStatus{"Pod": {State: "ready", ObservedAt: at, CompletedAt: at}}}}
	generation.View.Records = append(generation.View.Records,
		kubeindex.Record{Kind: "Event", Namespace: "payments", Name: "x.secret", UID: "x-secret", EventType: "Warning", Target: &kubeindex.OwnerRef{Kind: "Pod", Name: "shop-00", UID: "fleet-xns-shop-00"}, EventLastAt: at.Add(-30 * time.Second), EventFirstAt: at.Add(-30 * time.Second), EventCount: 9, Summary: map[string]string{"reason": "PaymentsSecretReason", "type": "Warning"}},
	)
	ctx := pinInventory(t.Context(), generation)
	fromSet, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5, IncludeCurrentTotals: true})
	if err != nil {
		t.Fatal(err)
	}
	classified, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 100, IncludeCurrentTotals: true})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal([]any{fromSet.Items, fromSet.Totals, fromSet.CurrentTotals, fromSet.Total})
	want, _ := json.Marshal([]any{classified.Items, classified.Totals, classified.CurrentTotals, classified.Total})
	if string(got) != string(want) {
		t.Fatalf("the first page (%s) differs from the classified answer:\n got %s\nwant %s", fromSet.source, got, want)
	}
	if strings.Contains(string(got), "PaymentsSecretReason") {
		t.Fatalf("the shop reader was shown a payments event: %s", got)
	}
	for _, item := range fromSet.Items {
		if item.Evidence != nil && item.Evidence.Warnings != 0 {
			t.Fatalf("%s/%s carries %d warning events from a namespace the reader may not see", item.Root.Namespace, item.Root.Name, item.Evidence.Warnings)
		}
	}
	set := service.keptIssueSet(issueSetKey(generation.Revision, generation.View.Kinds))
	if set == nil {
		t.Fatal("no issue set was kept")
	}
	if _, _, _, ok := set.serve(nil, 5); !ok {
		t.Fatal("a reader of every namespace no longer answers from the set")
	}
}

// revocableHistoryCluster is a cluster with saved history whose every list
// is forbidden once deny is set, as when the reader's RBAC is removed; the
// workload proof's clock is the test's.
func revocableHistoryCluster(t *testing.T) (*Service, storage.EvidenceStore, storage.EvidenceScope, *atomic.Bool, func(time.Duration)) {
	t.Helper()
	deny := &atomic.Bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/namespaces/kube-system" {
			writeJSON(w, map[string]any{"metadata": map[string]any{"uid": "physical"}})
			return
		}
		if deny.Load() {
			w.WriteHeader(http.StatusForbidden)
			writeJSON(w, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "Forbidden", "code": 403})
			return
		}
		if r.URL.Path == "/api/v1/namespaces" {
			writeJSON(w, map[string]any{"apiVersion": "v1", "kind": "NamespaceList", "items": []any{map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"uid": "physical", "name": "kube-system"}}}})
			return
		}
		writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{}})
	}))
	t.Cleanup(server.Close)
	provider := storage.NewMemory()
	service := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(provider)
	service.changes.evidenceEnabled = true
	clock := &atomic.Pointer[time.Time]{}
	start := time.Now()
	clock.Store(&start)
	service.workloadAuthority.clock = func() time.Time { return *clock.Load() }
	advance := func(by time.Duration) {
		next := clock.Load().Add(by)
		clock.Store(&next)
	}
	store := reviewProvedHistoryStore{EvidenceStore: provider.(storage.EvidenceStore), t: t, service: service, reads: &atomic.Int32{}}
	return service, store, storage.EvidenceScope{OrgID: "org", ClusterID: "cluster", ClusterUID: "physical"}, deny, advance
}

// Once the reader's access to the cluster is removed and a workload proof
// (the one every issue read makes) has seen it, every read of saved history
// or of the stored cluster summary is refused with no rows, on the replica
// that collects and on one that only reads: a fresh change page, a change
// page kept from before, and the overview alike. None of them reads the
// cluster to find out.
func TestRevokedReaderGetsNoStoredHistoryOrSummary(t *testing.T) {
	for _, replica := range []string{"collecting", "reading"} {
		t.Run(replica, func(t *testing.T) {
			service, store, scope, deny, advance := revocableHistoryCluster(t)
			reviewHistoryCycle(t, service)
			now := time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Second)
			saveChanges(t, store, scope, "fleet-revoke", "before", now.Add(-10*time.Minute), "shop")
			generation := brokenFleetGeneration("fleet-revoke", now, map[string]int{"shop": 2})
			ctx := t.Context()
			if replica == "collecting" {
				service.changes.mu.Lock()
				service.changes.inventories[service.indexScope()] = &inventoryCache{generation: generation}
				service.changes.mu.Unlock()
			} else {
				ctx = pinInventory(ctx, generation)
			}
			counter := countHistoryReads(service, nil)
			query := ChangeQuery{Since: now.Add(-time.Hour), Until: now, Limit: 5}
			if page, err := service.Changes(ctx, query); err != nil || page.Total != 1 {
				t.Fatalf("before the revoke: change page total=%d err=%v", page.Total, err)
			}
			counter.changes.Store(0)
			if page, err := service.Changes(ctx, query); err != nil || page.Total != 1 || counter.changes.Load() != 0 {
				t.Fatalf("before the revoke the page was not kept: total=%d reads=%d err=%v", page.Total, counter.changes.Load(), err)
			}
			if overview, err := service.Overview(ctx); err != nil || overview.Pods != 2 {
				t.Fatalf("before the revoke: overview pods=%d err=%v", overview.Pods, err)
			}
			deny.Store(true)
			advance(time.Hour)
			// The Overview's issue read proves the identity's workload
			// access as it always does; that proof now fails.
			if issues, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5}); !errors.Is(err, ErrForbidden) || len(issues.Items) != 0 {
				t.Fatalf("issue read after the revoke: items=%d err=%v, want forbidden", len(issues.Items), err)
			}
			kept, err := service.Changes(ctx, query)
			if !errors.Is(err, ErrForbidden) || len(kept.Items) != 0 || kept.Total != 0 {
				t.Fatalf("kept change page after the revoke: items=%d total=%d err=%v, want forbidden with no rows", len(kept.Items), kept.Total, err)
			}
			fresh, err := service.Changes(ctx, ChangeQuery{Since: now.Add(-2 * time.Hour), Until: now, Limit: 5})
			if !errors.Is(err, ErrForbidden) || len(fresh.Items) != 0 {
				t.Fatalf("fresh change page after the revoke: items=%d err=%v, want forbidden with no rows", len(fresh.Items), err)
			}
			overview, err := service.Overview(ctx)
			if !errors.Is(err, ErrForbidden) || overview.Pods != 0 {
				t.Fatalf("overview after the revoke: pods=%d err=%v, want forbidden", overview.Pods, err)
			}
			// Access granted again: once the next issue read proves it,
			// stored reads answer again.
			deny.Store(false)
			advance(time.Hour)
			if _, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5}); err != nil {
				t.Fatalf("issue read after access returned: %v", err)
			}
			if overview, err := service.Overview(ctx); err != nil || overview.Pods != 2 {
				t.Fatalf("overview after access returned: pods=%d err=%v", overview.Pods, err)
			}
		})
	}
}

// While a restarted replica's stored inventory waits for its restore check,
// the change page serves no stored row: it answers inventory not ready, and
// asks to be read again within a second, not five.
func TestChangePageWaitsForTheRestoreCheck(t *testing.T) {
	t.Parallel()
	harness := newRestartFixture(t)
	harness.storeFirstGeneration()
	held := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-harness.released:
			http.Error(w, "released", http.StatusServiceUnavailable)
		}
	}
	harness.fail.Store(&held)
	service, _ := harness.bootWith("default", nil, 0, Config{Timeout: time.Hour}, func(service *Service) {
		service.restoreProofTime, service.readerProofTime = time.Hour, 20*time.Millisecond
	})
	eventually(t, "the restore check held by the cluster", func() bool { return harness.proofs.Load() >= 1 })
	page, err := service.Changes(t.Context(), ChangeQuery{Limit: 50})
	if !isRestoreCheckPending(err) || !errors.Is(err, ErrInventoryNotReady) || len(page.Items) != 0 || page.Total != 0 {
		t.Fatalf("change page while the restore check is pending: items=%d total=%d err=%v, want inventory not ready", len(page.Items), page.Total, err)
	}
	if wait := InventoryRetryAfter(err); wait != time.Second {
		t.Fatalf("the warming answer asks to wait %s, want 1s", wait)
	}
}

// storedHistoryRoutes are the reads of every route that serves stored history
// rows: the change, timeline, crash and break-log pages and the saved-issue
// reads.
func storedHistoryRoutes(service *Service, now time.Time) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"changes": func(ctx context.Context) error {
			_, err := service.Changes(ctx, ChangeQuery{Since: now.Add(-time.Hour), Until: now, Limit: 5})
			return err
		},
		"timeline": func(ctx context.Context) error {
			_, err := service.Timeline(ctx, TimelineQuery{Since: now.Add(-time.Hour), Until: now, Limit: 5})
			return err
		},
		"crashes": func(ctx context.Context) error {
			_, err := service.Crashes(ctx, kubechanges.CrashQuery{Since: now.Add(-time.Hour), Until: now, Limit: 5})
			return err
		},
		"break-logs": func(ctx context.Context) error {
			_, err := service.BreakLogs(ctx, breaklogs.Query{Namespace: "shop", RootUID: "shop-root", From: now.Add(-30 * time.Minute), To: now})
			return err
		},
		"saved issues": func(ctx context.Context) error {
			_, err := service.Issues(ctx, IssueOptions{Since: now.Add(-time.Hour), Until: now, Limit: 5})
			return err
		},
		"saved issue context": func(ctx context.Context) error {
			_, err := service.Issues(ctx, IssueOptions{Context: "persisted", RootUID: "shop-root"})
			return err
		},
	}
}

// Every route that serves stored history follows one rule with the change
// page: refused while the identity's latest workload decision refuses it,
// answered again once a later one allows it, without reading the cluster.
func TestStoredHistoryRoutesFollowTheWorkloadDecision(t *testing.T) {
	service, store, scope, deny, advance := revocableHistoryCluster(t)
	service.SetScrubber(breakLogScrubber{})
	reviewHistoryCycle(t, service)
	now := time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Second)
	saveChanges(t, store, scope, "fleet-routes", "before", now.Add(-10*time.Minute), "shop")
	ctx := brokenFleet(t.Context(), "fleet-routes", now, map[string]int{"shop": 1})
	routes := storedHistoryRoutes(service, now)
	check := func(when string, refused bool) {
		t.Helper()
		for name, read := range routes {
			err := read(ctx)
			if got := errors.Is(err, ErrForbidden); got != refused {
				t.Errorf("%s: %s answered %v, want refused=%t", when, name, err, refused)
			}
		}
	}
	check("before the revoke", false)
	deny.Store(true)
	advance(time.Hour)
	if _, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("issue read after the revoke: %v, want forbidden", err)
	}
	check("after the revoke", true)
	deny.Store(false)
	advance(time.Hour)
	if _, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5}); err != nil {
		t.Fatalf("issue read after access returned: %v", err)
	}
	// The refused reads also recorded history denials, which the next
	// capture's proofs replace, as before this gate.
	reviewHistoryCycle(t, service)
	check("after access returned", false)
}

// While a collecting replica's stored inventory waits for its restore check,
// no route that serves stored history answers rows: each answers inventory
// not ready, to be asked again within a second.
func TestStoredHistoryRoutesWaitForTheRestoreCheck(t *testing.T) {
	t.Parallel()
	harness := newRestartFixture(t)
	harness.storeFirstGeneration()
	held := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-harness.released:
			http.Error(w, "released", http.StatusServiceUnavailable)
		}
	}
	harness.fail.Store(&held)
	service, _ := harness.bootWith("default", nil, 0, Config{Timeout: time.Hour}, func(service *Service) {
		service.restoreProofTime, service.readerProofTime = time.Hour, 20*time.Millisecond
		service.SetScrubber(breakLogScrubber{})
	})
	eventually(t, "the restore check held by the cluster", func() bool { return harness.proofs.Load() >= 1 })
	for name, read := range storedHistoryRoutes(service, time.Now().UTC()) {
		err := read(t.Context())
		if !isRestoreCheckPending(err) || !errors.Is(err, ErrInventoryNotReady) || InventoryRetryAfter(err) != time.Second {
			t.Errorf("%s while the restore check is pending: %v (retry after %s), want inventory not ready within a second", name, err, InventoryRetryAfter(err))
		}
	}
}

// The stored-history routes are served by the registry's report service, a
// fresh service for each request; the issue read runs on the resolved one.
// A refusal the issue read records reaches every report service of the same
// credential, org and cluster, clears when access returns, and does not
// survive a change of credential.
func TestStoredHistoryRoutesThroughTheRegistryFollowTheIssueReadDecision(t *testing.T) {
	base, store, scope, deny, advance := revocableHistoryCluster(t)
	base.SetScrubber(breakLogScrubber{})
	registry := NewClusterRegistryWithScope(false, []ClusterEntry{{Info: ClusterInfo{ID: "cluster"}, Service: base}}, tenancy.NewOrgScope("org", "default"))
	t.Cleanup(registry.Close)
	resolved, err := registry.ResolveCluster("org", "cluster")
	if err != nil {
		t.Fatal(err)
	}
	resolved.workloadAuthority.clock = base.workloadAuthority.clock
	reviewHistoryCycle(t, resolved)
	now := time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Second)
	saveChanges(t, store, scope, "fleet-registry", "before", now.Add(-10*time.Minute), "shop")
	ctx := brokenFleet(t.Context(), "fleet-registry", now, map[string]int{"shop": 1})
	check := func(when string, refused bool, skip ...string) {
		t.Helper()
		report, err := registry.LocalReportService("org", "cluster")
		if err != nil {
			t.Fatal(err)
		}
		report.SetScrubber(breakLogScrubber{})
		if got := report.storedReadRefusal() != nil; got != refused {
			t.Errorf("%s: the report service's recorded refusal is set=%t, want %t", when, got, refused)
		}
		for name, read := range storedHistoryRoutes(report, now) {
			if slices.Contains(skip, name) {
				continue
			}
			err := read(ctx)
			if got := errors.Is(err, ErrForbidden); got != refused {
				t.Errorf("%s: report service %s answered %v, want refused=%t", when, name, err, refused)
			}
		}
	}
	issueRead := func(when string, want error) {
		t.Helper()
		if _, err := resolved.Issues(ctx, IssueOptions{Broken: true, Limit: 5}); !errors.Is(err, want) && (want != nil || err != nil) {
			t.Fatalf("%s: issue read answered %v, want %v", when, err, want)
		}
	}
	check("before the revoke", false)
	deny.Store(true)
	advance(time.Hour)
	issueRead("after the revoke", ErrForbidden)
	check("after the revoke", true)
	// A new credential starts with no decision. The break-log page also
	// keeps the history denials the refused reads recorded, until the next
	// capture proves access again.
	resolved.identity.requestGeneration.Add(1)
	check("after a credential change", false, "break-logs")
	issueRead("revoked under the new credential", ErrForbidden)
	check("revoked under the new credential", true)
	deny.Store(false)
	advance(time.Hour)
	issueRead("after access returned", nil)
	reviewHistoryCycle(t, resolved)
	check("after access returned", false)
}

// A whole-cluster workload proof that is still running when the credential
// changes belongs to the old credential: whether it comes back refused or
// allowed, it neither refuses the new credential's stored reads nor clears a
// refusal the new credential recorded meanwhile.
func TestWorkloadDecisionFromBeforeACredentialChangeIsDropped(t *testing.T) {
	deny := &atomic.Bool{}
	duringProof := &atomic.Pointer[func()]{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/namespaces/kube-system" {
			writeJSON(w, map[string]any{"metadata": map[string]any{"uid": "physical"}})
			return
		}
		if r.URL.Query().Get("limit") == "1" {
			if hook := duringProof.Swap(nil); hook != nil {
				(*hook)()
			}
		}
		if deny.Load() {
			w.WriteHeader(http.StatusForbidden)
			writeJSON(w, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "Forbidden", "code": 403})
			return
		}
		writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{}})
	}))
	t.Cleanup(server.Close)
	service := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(storage.NewMemory())
	clock := &atomic.Pointer[time.Time]{}
	start := time.Now()
	clock.Store(&start)
	service.workloadAuthority.clock = func() time.Time { return *clock.Load() }
	advance := func() {
		next := clock.Load().Add(time.Hour)
		clock.Store(&next)
	}
	ctx := brokenFleet(t.Context(), "fleet-race", time.Now().UTC(), map[string]int{"shop": 1})
	changeCredential := func() { service.identity.requestGeneration.Add(1) }
	proofs := 0
	prove := func(hook func()) {
		t.Helper()
		proofs++
		duringProof.Store(&hook)
		_, _ = service.Issues(ctx, IssueOptions{Broken: true, Limit: 5})
		if duringProof.Load() != nil {
			t.Fatalf("proof %d never reached the cluster", proofs)
		}
	}

	// Refused by the old credential: the new one records nothing.
	deny.Store(true)
	advance()
	prove(changeCredential)
	if err := service.storedReadRefusal(); err != nil {
		t.Fatalf("a refusal from before the credential change applies to the new credential: %v", err)
	}

	// The new credential is refused; an allow from a proof that began
	// under the credential before it does not clear that refusal.
	advance()
	prove(func() {})
	if err := service.storedReadRefusal(); !errors.Is(err, ErrForbidden) {
		t.Fatalf("the new credential's own refusal was not recorded: %v", err)
	}
	deny.Store(false)
	advance()
	prove(func() {
		changeCredential()
		service.recordWorkloadDecision(service.decisionGeneration(), ErrForbidden)
	})
	if err := service.storedReadRefusal(); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an allow from before the credential change cleared the new credential's refusal: %v", err)
	}
}

// storedHeadInventory reports a published stored inventory head, and records
// every read of the stored objects.
type storedHeadInventory struct {
	*recordedInventoryStore
	revision string
}

func (store storedHeadInventory) KubernetesInventoryHead(context.Context, storage.KubernetesInventoryScope) (storage.KubernetesInventoryHead, bool, error) {
	if store.revision == "" {
		return storage.KubernetesInventoryHead{}, false, nil
	}
	return storage.KubernetesInventoryHead{Seq: 1, Revision: store.revision}, true, nil
}

// A stored-history read on the collecting replica decides from its
// collection's own state and the stored head, and never loads the stored
// inventory: while a stored generation waits for its restore check it
// answers inventory not ready, while the collection's authority failed it
// answers that failure, and once the check passed, or when nothing was ever
// stored, or once the collection holds a generation, it answers. Reads polled
// during a restore or a recovery then add no object reads to the store the
// collection restores from.
func TestStoredReadGateNeverLoadsTheStoredInventory(t *testing.T) {
	service, _ := revocableCluster(t)
	memory := storage.NewMemory()
	t.Cleanup(func() { _ = memory.Close() })
	recorded := &recordedInventoryStore{Provider: memory, inventory: inventoryStoreOf(memory)}
	head := &storedHeadInventory{recordedInventoryStore: recorded, revision: "stored-1"}
	service.SetChangeStorage(head)
	cache := &inventoryCache{started: true}
	service.changes.mu.Lock()
	service.changes.inventories[service.indexScope()] = cache
	service.changes.mu.Unlock()

	err := service.authorizeStoredRead(t.Context())
	if !isRestoreCheckPending(err) || !errors.Is(err, ErrInventoryNotReady) {
		t.Fatalf("a stored generation waiting for its check: %v, want inventory not ready", err)
	}
	service.inventoryRestore.prove("stored-1")
	if err := service.authorizeStoredRead(t.Context()); err != nil {
		t.Fatalf("a stored generation whose check passed: %v", err)
	}
	head.revision = ""
	if err := service.authorizeStoredRead(t.Context()); err != nil {
		t.Fatalf("nothing stored yet: %v", err)
	}
	cache.mu.Lock()
	cache.authorityFailure = ErrForbidden
	cache.mu.Unlock()
	if err := service.authorizeStoredRead(t.Context()); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a collection whose authority failed: %v, want forbidden", err)
	}
	cache.mu.Lock()
	cache.authorityFailure = nil
	cache.generation = brokenFleetGeneration("fleet-gate", time.Now().UTC(), map[string]int{"shop": 1})
	cache.mu.Unlock()
	if err := service.authorizeStoredRead(t.Context()); err != nil {
		t.Fatalf("a collection holding its generation: %v", err)
	}
	if reads := recorded.taken(); len(reads) != 0 {
		t.Fatalf("the gate loaded the stored inventory %d times", len(reads))
	}
}

// Access is revoked and then returns. From the first issue read that proves
// access again, every stored-history route answers, and none is refused
// again, even when a refusal that was already being decided when access
// returned is recorded after that allow.
func TestStoredRoutesStayAnsweredAfterAccessReturns(t *testing.T) {
	service, store, scope, deny, advance := revocableHistoryCluster(t)
	service.SetScrubber(breakLogScrubber{})
	reviewHistoryCycle(t, service)
	now := time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Second)
	saveChanges(t, store, scope, "fleet-return", "before", now.Add(-10*time.Minute), "shop")
	ctx := brokenFleet(t.Context(), "fleet-return", now, map[string]int{"shop": 1})
	deny.Store(true)
	advance(time.Hour)
	if _, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("issue read under the revoke: %v", err)
	}
	// A refusal decided while access was still revoked, recorded only after
	// access returned and was proved.
	inFlight := service.decisionGeneration()
	deny.Store(false)
	advance(time.Hour)
	if _, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: 5}); err != nil {
		t.Fatalf("first issue read after access returned: %v", err)
	}
	reviewHistoryCycle(t, service)
	service.recordWorkloadDecision(inFlight, ErrForbidden)
	for round := range 3 {
		for name, read := range storedHistoryRoutes(service, now) {
			if err := read(ctx); errors.Is(err, ErrForbidden) {
				t.Fatalf("round %d after access returned: %s refused again: %v", round, name, err)
			}
		}
	}
}

// On a deployment that reads its licensed org and then the default one, and
// whose only stored inventory is the default org's (the first boot after an
// upgrade), a stored-history read waits for the restore check of that
// generation, as the inventory read does.
func TestStoredReadGateWaitsForTheFallbackOrgRestoreCheck(t *testing.T) {
	t.Parallel()
	harness := newRestartFixture(t)
	harness.storeFirstGeneration()
	held := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-harness.released:
			http.Error(w, "released", http.StatusServiceUnavailable)
		}
	}
	harness.fail.Store(&held)
	_, registry := harness.bootWith("licensed", []string{"default"}, 0, Config{Timeout: time.Hour}, func(service *Service) {
		service.restoreProofTime, service.readerProofTime = time.Hour, 20*time.Millisecond
	})
	eventually(t, "the restore check held by the cluster", func() bool { return harness.proofs.Load() >= 1 })
	report, err := registry.LocalReportService("licensed", "restarted")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := report.readInventory(t.Context()); !errors.Is(err, ErrInventoryNotReady) {
		t.Fatalf("fixture: the inventory read is not waiting for the restore check: %v", err)
	}
	if err := report.authorizeStoredRead(t.Context()); !isRestoreCheckPending(err) || !errors.Is(err, ErrInventoryNotReady) {
		t.Fatalf("the stored-read gate answered %v while the default org's generation waits for its restore check", err)
	}
	page, err := report.Changes(t.Context(), ChangeQuery{Limit: 50})
	if !errors.Is(err, ErrInventoryNotReady) || len(page.Items) != 0 {
		t.Fatalf("change page during the check: items=%d err=%v, want inventory not ready", len(page.Items), err)
	}
}

// The Overview's change page carries twelve five-minute counts of its hour,
// oldest first, from the same count as its total: counted intervals as
// numbers, real zeros included, and intervals beyond the count's cap as null,
// never as zero.
func TestChangePageCarriesIntervalCountsOfTheWholeWindow(t *testing.T) {
	service, store, scope := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	now := time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Second)
	// The window is widened to whole minutes (61 here); its twelve
	// five-minute intervals end at its end.
	until := now.Truncate(time.Minute).Add(time.Minute)
	since := until.Add(-time.Hour)
	saveChanges(t, store, scope, "buckets", "early", since.Add(7*time.Minute), "alpha", "bravo")
	saveChanges(t, store, scope, "buckets", "late", since.Add(56*time.Minute), "charlie")
	page, err := service.Changes(t.Context(), ChangeQuery{Since: now.Add(-time.Hour), Until: now, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Buckets) != 12 || page.BucketSeconds != 300 || page.BucketsSince == nil || !page.BucketsSince.Equal(since) || page.BucketsCapped {
		t.Fatalf("buckets=%d seconds=%d since=%v capped=%t, want 12 five-minute intervals from %s", len(page.Buckets), page.BucketSeconds, page.BucketsSince, page.BucketsCapped, since)
	}
	want := []int{0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	for i, count := range page.Buckets {
		if count == nil || *count != want[i] {
			t.Fatalf("interval %d = %v, want %d", i, count, want[i])
		}
	}

	capped := ChangePage{}
	capped.setBuckets(storage.EvidencePage{Buckets: []int{0, 0, 0, 5, 90, 80, 85, 90, 88, 92, 91, 89}, BucketsCounted: 8}, storage.EvidenceQuery{Since: since, Until: until, Buckets: 12, BucketWidth: 5 * time.Minute})
	if !capped.BucketsCapped {
		t.Fatal("a capped count is not marked")
	}
	for i, count := range capped.Buckets {
		if (count == nil) != (i < 4) {
			t.Fatalf("capped interval %d = %v; the 4 oldest must be null and the rest counted", i, count)
		}
	}
}

// The live broken-issue answer the Overview reads never carries a history
// authority or an unknown count: a client must not read it as unavailable.
func TestLiveIssueAnswerCarriesNoUnknownMarkers(t *testing.T) {
	service, _, _ := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	ctx := brokenFleet(t.Context(), "fleet-markers", time.Now().UTC(), map[string]int{"shop": 3})
	for _, limit := range []int{5, 100} {
		page, err := service.Issues(ctx, IssueOptions{Broken: true, Limit: limit, IncludeChanges: true, IncludeCurrentTotals: true})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(page)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		for _, marker := range []string{"authority", "count_unknown"} {
			if _, present := body[marker]; present {
				t.Fatalf("limit %d: the live issue answer carries %q: %s", limit, marker, raw)
			}
		}
		if broken, _ := body["broken"].(map[string]any); broken == nil || broken["total"] != float64(3) {
			t.Fatalf("limit %d: broken totals %v", limit, body["broken"])
		}
	}
}

// A restore check that spends its own time or request budget before the
// cluster answers is a cluster fault: reads that wait on it answer that the
// cluster did not respond, to be asked again within a second, never that the
// read itself reached its budget; the sync report names the fault.
func TestRestoreCheckOutOfBudgetAnswersClusterUnreachable(t *testing.T) {
	t.Parallel()
	harness := newRestartFixture(t)
	harness.storeFirstGeneration()
	held := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-harness.released:
			http.Error(w, "released", http.StatusServiceUnavailable)
		}
	}
	harness.fail.Store(&held)
	service, _ := harness.bootWith("default", nil, 0, Config{Timeout: time.Hour}, func(service *Service) {
		// The collection's check runs out of its budget while the cluster
		// holds it; a read waits long enough to see that outcome.
		service.restoreProofTime, service.readerProofTime = 50*time.Millisecond, 2*time.Second
	})
	eventually(t, "the restore check to run out of its budget", func() bool {
		authority := service.inventoryRestore
		authority.mu.Lock()
		defer authority.mu.Unlock()
		return authority.outcome.err != nil && restoreCheckOutOfTime(authority.outcome.err)
	})
	reads := map[string]func() error{
		"issues": func() error {
			_, err := service.Issues(t.Context(), IssueOptions{Broken: true, Limit: 5})
			return err
		},
		"overview": func() error {
			_, err := service.Overview(t.Context())
			return err
		},
	}
	for name, read := range reads {
		err := read()
		if detail := DiagnoseError(err); detail.Code != "connector_unreachable" || !detail.Retryable || strings.Contains(detail.Action, "Narrow") || strings.Contains(detail.Action, "connector configuration") || RestoreCheckRetryAfter(err) != time.Second || errors.Is(err, ErrOperationBudget) || errors.Is(err, ErrInventoryNotReady) {
			t.Errorf("%s while the restore check ran out of its budget: %v (code %s, retry after %s), want the cluster not responding, asked again within a second", name, err, detail.Code, RestoreCheckRetryAfter(err))
		}
	}
	health, err := service.SyncHealth(t.Context())
	if report, failed := SyncHealthReport(err); failed {
		health = report
	}
	if health.Class != "budget_exhausted" && health.Class != "timeout" && health.Class != "unavailable" {
		t.Fatalf("sync report after the check ran out of its budget: state %q class %q (err %v), want the cluster fault", health.State, health.Class, err)
	}
}

// A stored generation from a cluster with many optional APIs (custom
// resources) holds far more kinds than a fixed request budget covers. Its
// restore check proves each of them once, under a budget sized to what it
// holds, and proves them side by side rather than one after another, so a
// cluster that answers each read in tens of milliseconds is proved within a
// second instead of failing the check, or taking one round trip per kind.
func TestRestoreCheckProvesEveryStoredKindSideBySide(t *testing.T) {
	t.Parallel()
	const optional, together = 120, 4
	var mu sync.Mutex
	inFlight, seen := 0, map[string]int{}
	reached := make(chan struct{})
	var reachedOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/namespaces/kube-system":
			writeJSON(w, map[string]any{"metadata": map[string]any{"uid": "physical"}})
			return
		case !strings.HasPrefix(r.URL.Path, "/apis/example.com/"):
			writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{}})
			return
		}
		mu.Lock()
		inFlight++
		seen[r.URL.Path]++
		if inFlight >= together {
			reachedOnce.Do(func() { close(reached) })
		}
		mu.Unlock()
		// Each optional kind answers only once several are being proved at
		// the same time: a check that proves one kind after another never
		// gets an answer.
		select {
		case <-reached:
		case <-r.Context().Done():
		}
		mu.Lock()
		inFlight--
		mu.Unlock()
		writeJSON(w, map[string]any{"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadataList", "items": []any{}})
	}))
	t.Cleanup(server.Close)
	// Hang guards only: the check passes on the answers, never on time.
	client, err := NewClient(Config{Endpoint: server.URL, AllowLoopbackHTTP: true, Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(client, Scope{OrgID: "default", ClusterID: "many-apis"}, time.Minute)
	service.restoreProofTime = time.Minute
	generation := brokenFleetGeneration("many-apis", time.Now().UTC(), map[string]int{"shop": 1})
	generation.EvidenceScope = storage.EvidenceScope{OrgID: "default", ClusterID: "many-apis", ClusterUID: "physical"}
	generation.Resources = map[string][]ProjectedResource{}
	for position := 0; position < optional; position++ {
		generation.Resources[fmt.Sprintf("example.com~v1~widgets%03d", position)] = []ProjectedResource{}
	}
	if err := service.proveStoredGeneration(t.Context(), generation); err != nil {
		t.Fatalf("restore check of a generation with %d optional kinds: %v (code %s)", optional, err, DiagnoseError(err).Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != optional {
		t.Fatalf("the check proved %d of %d optional kinds", len(seen), optional)
	}
	for path, count := range seen {
		if count != 1 {
			t.Fatalf("%s proved %d times, want once", path, count)
		}
	}
}

// restoreBaseProofPaths are the reads of a restore check's base proof, which
// runs one read after another before the stored kinds are proved.
var restoreBaseProofPaths = map[string]bool{
	"/api/v1/pods": true, "/apis/apps/v1/replicasets": true, "/apis/apps/v1/deployments": true, "/apis/apps/v1/statefulsets": true,
	"/apis/apps/v1/daemonsets": true, "/apis/batch/v1/jobs": true, "/api/v1/events": true, "/api/v1/nodes": true,
}

// After a restart, the Overview and issue reads serve the stored inventory as
// soon as its restore check has proved it, while the first relist of the
// cluster is still running: the check never waits for the relist. Until the
// check ends the reads answer inventory not ready, to be asked again within a
// second, never that the cluster did not respond.
func TestRestartedOverviewServesStoredInventoryWhileTheRelistRuns(t *testing.T) {
	t.Parallel()
	harness := newRestartFixture(t)
	harness.storeFirstGeneration()
	const together = 4
	var mu sync.Mutex
	inFlight := 0
	reached, opened := make(chan struct{}), make(chan struct{})
	var reachedOnce sync.Once
	slow := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("limit") != "1" || r.URL.Path == "/api/v1/namespaces/kube-system" {
			if r.URL.Path != "/api/v1/namespaces/kube-system" {
				// The relist: held for the whole test.
				select {
				case <-r.Context().Done():
				case <-harness.released:
				}
				http.Error(w, "released", http.StatusServiceUnavailable)
				return
			}
			harness.fixture.ServeHTTP(w, r)
			return
		}
		if !restoreBaseProofPaths[r.URL.Path] {
			// A stored kind's proof answers once the test opens the cluster
			// and several kinds are being proved at the same time.
			mu.Lock()
			inFlight++
			if inFlight >= together {
				reachedOnce.Do(func() { close(reached) })
			}
			mu.Unlock()
			for _, gate := range []chan struct{}{opened, reached} {
				select {
				case <-gate:
				case <-r.Context().Done():
				case <-harness.released:
				}
			}
			mu.Lock()
			inFlight--
			mu.Unlock()
		}
		harness.fixture.ServeHTTP(w, r)
	}
	harness.fail.Store(&slow)
	// The divisor makes the restarted process relist at once after its
	// restore, as a real cluster's stored kinds are due again after a restart.
	service, _ := harness.bootWith("default", nil, 1000, Config{Timeout: time.Hour}, func(service *Service) {
		// Hang guards only: reads return while the check is pending, and the
		// check passes on the cluster's answers.
		service.restoreProofTime, service.readerProofTime = time.Hour, 20*time.Millisecond
	})
	unreachable := func(name string, err error) {
		t.Helper()
		if DiagnoseError(err).Code == "connector_unreachable" {
			t.Fatalf("%s answered that the cluster did not respond while it answers: %v", name, err)
		}
	}
	eventually(t, "the restore check to prove the stored kinds", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return inFlight > 0
	})
	for name, read := range map[string]func() error{
		"overview": func() error { _, err := service.Overview(t.Context()); return err },
		"issues": func() error {
			_, err := service.Issues(t.Context(), IssueOptions{Broken: true, Limit: 5})
			return err
		},
	} {
		err := read()
		unreachable(name, err)
		if !errors.Is(err, ErrInventoryNotReady) || InventoryRetryAfter(err) != time.Second {
			t.Fatalf("%s while the restore check runs: %v (code %s, retry after %s), want inventory not ready within a second", name, err, DiagnoseError(err).Code, InventoryRetryAfter(err))
		}
	}
	close(opened)
	var overview Overview
	eventually(t, "the Overview from the stored inventory", func() bool {
		var err error
		overview, err = service.Overview(t.Context())
		unreachable("overview", err)
		return err == nil
	})
	if overview.Pods == 0 {
		t.Fatal("the Overview from the stored inventory shows no pods")
	}
	eventually(t, "the relist to start", func() bool { return harness.lists.Load() > 0 })
	overview, err := service.Overview(t.Context())
	unreachable("overview", err)
	if err != nil || overview.Pods == 0 {
		t.Fatalf("overview while the relist runs: %d pods, err %v", overview.Pods, err)
	}
	issues, err := service.Issues(t.Context(), IssueOptions{Broken: true, Limit: 5})
	unreachable("issues", err)
	if err != nil || len(issues.Items) == 0 {
		t.Fatalf("issues while the relist runs: %d rows, err %v", len(issues.Items), err)
	}
	select {
	case <-harness.released:
		t.Fatal("the relist was released before the stored inventory was served")
	default:
	}
}
