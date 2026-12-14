package kubernetes

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// saveManyChanges commits count image changes to one pod in namespace, one
// second apart and ending at last, in one batch.
func saveManyChanges(t *testing.T, store storage.EvidenceStore, scope storage.EvidenceScope, namespace string, count int, last time.Time) {
	t.Helper()
	batch := storage.EvidenceBatch{ID: "capture:many-" + namespace, At: last, Epoch: "synthetic"}
	name := namespace + "-00"
	for position := 0; position < count; position++ {
		at := last.Add(-time.Duration(count-1-position) * time.Second)
		change := kubechanges.Change{ID: fmt.Sprintf("many-%s-%04d", namespace, position), Cluster: "cluster", Kind: "Pod", Namespace: namespace, Name: name, UID: "many-" + name, RootUID: "many-" + name, Type: kubechanges.ImageChanged, At: at}
		raw, err := json.Marshal(change)
		if err != nil {
			t.Fatal(err)
		}
		batch.Records = append(batch.Records, storage.EvidenceRecord{AuthorizationKind: "Pod", ID: "change:" + change.ID, Type: "change", At: at, ObservedAt: at, Namespace: namespace, Name: name, Kind: "Pod", UID: change.UID, RootUID: change.RootUID, Rule: string(change.Type), Epoch: "synthetic", Payload: raw})
	}
	if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
		t.Fatal(err)
	}
}

// An Overview change window holding more changes than the count reads says
// so on its first poll, and keeps saying so on a poll of the same minute that
// is answered without reading the page again: the card shows "1,000+", never
// an exact 1,001.
func TestOverviewChangeCountPastTheCapIsMarkedCappedOnEveryPoll(t *testing.T) {
	service, store, scope := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	// A fixed instant in the middle of a past minute, so both polls ask the
	// same minute window whatever the wall clock does.
	now := time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Second)
	saveManyChanges(t, store, scope, "shop", 1200, now.Add(-time.Minute))
	counter := countHistoryReads(service, nil)
	poll := func(offset time.Duration) ChangePage {
		t.Helper()
		at := now.Add(offset)
		page, err := service.Changes(t.Context(), ChangeQuery{Since: at.Add(-time.Hour), Until: at, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	first := poll(0)
	if !first.CountCapped || first.CountUnknown || first.Total != 1001 || first.Limit == 0 || len(first.Items) != 100 || first.Next == "" {
		t.Fatalf("first poll: total=%d capped=%t unknown=%t limit=%d items=%d next=%t; want a capped count of 1001 over 100 rows", first.Total, first.CountCapped, first.CountUnknown, first.Limit, len(first.Items), first.Next != "")
	}
	counter.changes.Store(0)
	again := poll(time.Millisecond)
	if counter.changes.Load() != 0 {
		t.Fatalf("a poll of the same minute read %d change pages, want it answered from the kept page", counter.changes.Load())
	}
	if !again.CountCapped || again.Total != 1001 || again.CountUnknown {
		t.Fatalf("the kept page lost its cap: total=%d capped=%t unknown=%t", again.Total, again.CountCapped, again.CountUnknown)
	}
}

// The exact broken-issue read the Overview sends (first page, with changes and
// current totals) from an identity that reads only inside namespaces answers
// with its rows: no history is kept for that identity by design, so the read
// neither fails nor marks its rows as missing changes (the "changes not
// loaded" note is for a history read that failed), and the change card's
// read says history is off.
func TestNamespaceOnlyOverviewIssueReadAnswersWithoutHistory(t *testing.T) {
	t.Parallel()
	cluster := namespaceOnlyCluster(t)
	cluster.crashLoopingPod("shop", "shop-crash")
	cluster.cycle(nil, "Pod")
	ctx := t.Context()
	var page IssuePage
	var readErr error
	eventually(t, "the shop crash in the Overview issue read", func() bool {
		page, readErr = cluster.service.Issues(ctx, IssueOptions{Broken: true, Limit: 5, IncludeChanges: true, IncludeCurrentTotals: true})
		return readErr == nil && brokenIn(page, "shop") > 0
	})
	for _, item := range page.Items {
		if item.Root.Namespace != "" && item.Root.Namespace != "shop" && item.Root.Namespace != "payments" {
			t.Fatalf("row %s/%s is outside the readable namespaces", item.Root.Namespace, item.Root.Name)
		}
		if item.ChangesPartial {
			t.Fatalf("row %s/%s is marked as missing changes, but history is off by design (partial failures %+v)", item.Root.Namespace, item.Root.Name, page.Partial)
		}
	}
	if page.Broken.Total < brokenIn(page, "shop") || page.CurrentTotals == nil {
		t.Fatalf("broken total %d for %d shop rows, current totals %v", page.Broken.Total, brokenIn(page, "shop"), page.CurrentTotals)
	}
	until := time.Now().UTC()
	changes, err := cluster.service.Changes(ctx, ChangeQuery{Since: until.Add(-time.Hour), Until: until, Limit: 100})
	if err != nil || changes.History != HistoryOffNamespaceAccess {
		t.Fatalf("the Overview change read answered history=%q err=%v, want history off", changes.History, err)
	}
}

// timedChange is one stored change: a capture-timed one carries a capture
// instant with nanoseconds and is observed at the next capture; an
// event-timed one carries a whole-second event time observed at once.
type timedChange struct {
	kind       string
	changeType kubechanges.Type
	at         time.Time
	observed   time.Time
}

// saveTimedChanges commits changes in one batch. The payload keeps every
// digit of the time, as the capture wrote it. With cut set, the record's time
// is kept to the microsecond, as Postgres keeps it; a Postgres store is given
// the full time and cuts it itself.
func saveTimedChanges(t *testing.T, store storage.EvidenceStore, scope storage.EvidenceScope, id string, at time.Time, changes []timedChange, cut bool) {
	t.Helper()
	batch := storage.EvidenceBatch{ID: "capture:" + id, At: at, Epoch: "synthetic"}
	for position, timed := range changes {
		name := fmt.Sprintf("%s-%02d", id, position)
		change := kubechanges.Change{ID: name, Cluster: "cluster", Kind: timed.kind, Namespace: "shop", Name: name, UID: "uid-" + name, RootUID: "uid-" + name, Type: timed.changeType, At: timed.at}
		raw, err := json.Marshal(change)
		if err != nil {
			t.Fatal(err)
		}
		stored := timed.at
		if cut {
			stored = stored.Truncate(time.Microsecond)
		}
		batch.Records = append(batch.Records, storage.EvidenceRecord{AuthorizationKind: timed.kind, ID: "change:" + change.ID, Type: "change", At: stored, ObservedAt: timed.observed, Namespace: "shop", Name: name, Kind: timed.kind, UID: change.UID, RootUID: change.RootUID, Rule: string(change.Type), Epoch: "synthetic", Payload: raw})
	}
	if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
		t.Fatal(err)
	}
}

// overviewChangeAgreement reads one closed window as the Overview card, every
// page of the Changes list and every page of the Timeline, and fails unless
// the card's count, the sum of its buckets, the list and the Timeline's
// changes are the same number, want, with no change shown as a gap.
func overviewChangeAgreement(t *testing.T, service *Service, since, until time.Time, want int) {
	t.Helper()
	card, err := service.Changes(t.Context(), ChangeQuery{Since: since, Until: until, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	buckets := 0
	for _, bucket := range card.Buckets {
		if bucket == nil {
			t.Fatalf("card buckets %v hold an unknown interval", card.Buckets)
		}
		buckets += *bucket
	}
	listed := 0
	query := ChangeQuery{Since: since, Until: until, Limit: 3}
	for page := 0; ; page++ {
		if page > want {
			t.Fatal("the change list does not end")
		}
		read, err := service.Changes(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		if len(read.Gaps) != 0 {
			t.Fatalf("change list page %d shows %d stored changes as gaps: %+v", page, len(read.Gaps), read.Gaps)
		}
		listed += len(read.Items)
		if read.Next == "" {
			break
		}
		query.Cursor = read.Next
	}
	timeline := 0
	timelineQuery := TimelineQuery{Since: since, Until: until, Limit: 3}
	for page := 0; ; page++ {
		if page > want {
			t.Fatal("the timeline does not end")
		}
		read, err := service.Timeline(t.Context(), timelineQuery)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range read.Items {
			if item.Type == "change" {
				timeline++
			}
		}
		if read.Next == "" {
			break
		}
		timelineQuery.Cursor = read.Next
	}
	if card.Total != want || buckets != want || listed != want || timeline != want || len(card.Items) != want || len(card.Gaps) != 0 {
		t.Fatalf("one window, several numbers: card total %d, buckets %d, card items %d, card gaps %d, list %d, timeline changes %d; want %d stored changes everywhere", card.Total, buckets, len(card.Items), len(card.Gaps), listed, timeline, want)
	}
}

// Changes found by comparing two captures carry the capture instant, with
// nanoseconds, and are observed at the next capture; changes from Events carry
// a whole-second time. Both kinds are listed, by the Changes list and the
// Timeline, and the Overview card counts and buckets exactly what they list.
func TestOverviewChangeCountMatchesTheListForCaptureAndEventTimedChanges(t *testing.T) {
	service, store, scope := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	until := time.Now().UTC().Truncate(time.Minute).Add(-time.Minute)
	changes := captureAndEventTimedChanges(until)
	saveTimedChanges(t, store, scope, "timed", until, changes, true)
	overviewChangeAgreement(t, service, until.Add(-time.Hour), until, len(changes))
}

// captureAndEventTimedChanges is an hour of changes ending at until: five
// found by comparing captures, four from Events.
func captureAndEventTimedChanges(until time.Time) []timedChange {
	capture := until.Add(-20*time.Minute + 258471123*time.Nanosecond)
	changes := []timedChange{
		{kind: "Deployment", changeType: kubechanges.RolloutCompleted, at: capture, observed: capture.Add(13 * time.Second)},
		{kind: "Deployment", changeType: kubechanges.ReplicasChanged, at: capture.Add(-5 * time.Minute), observed: capture.Add(-5*time.Minute + 12*time.Second)},
		{kind: "Pod", changeType: kubechanges.Created, at: capture.Add(-10 * time.Minute), observed: capture.Add(-10*time.Minute + 9*time.Second)},
		{kind: "Pod", changeType: kubechanges.Deleted, at: capture.Add(-31*time.Minute + 999*time.Nanosecond), observed: capture.Add(-31*time.Minute + 11*time.Second)},
		{kind: "ConfigMap", changeType: kubechanges.ConfigChanged, at: capture.Add(-40 * time.Minute), observed: capture.Add(-40*time.Minute + 10*time.Second)},
	}
	for position := 0; position < 4; position++ {
		at := until.Add(-time.Duration(3+position*13) * time.Minute)
		changes = append(changes, timedChange{kind: "Pod", changeType: kubechanges.ImageChanged, at: at, observed: at})
	}
	return changes
}
