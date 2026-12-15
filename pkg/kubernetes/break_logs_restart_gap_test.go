package kubernetes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/tests/fakekube"
)

// restartGapFixture is a Pod whose container crashed once at capture, then
// twice more before the next LIST: Kubernetes keeps only the last previous
// container, so the break window holds a "restarted since" gap.
type restartGapFixture struct {
	service   *Service
	kube      *fakekube.Server
	namespace string
	pod       string
	podUID    string
	created   time.Time
	from      time.Time
	firstEnd  time.Time
	secondEnd time.Time
	linked    []breaklogs.LinkedLine
}

// newRestartGapFixture pins the restart-1 incarnation in the manifest unless
// pin returns another; the live capture path pins the latest incarnation it
// saw, which after the jump is the restart-3 one.
func newRestartGapFixture(t *testing.T, namespace string, pin ...func(*restartGapFixture) breaklogs.ManifestContainer) *restartGapFixture {
	t.Helper()
	kube, err := fakekube.NewServer(fakekube.Config{Scenario: "crash-evidence"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(kube)
	t.Cleanup(server.Close)
	service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "cluster"})
	service.SetScrubber(breakLogScrubber{})
	service.SetChangeStorage(storage.NewMemory())
	t.Cleanup(service.StopCapture)
	// The pinned captures below are the whole fixture: keep the background
	// break capture from adding its own captures, gaps or Pod history.
	service.changes.mu.Lock()
	service.changes.logActive[service.indexScope()] = true
	service.changes.mu.Unlock()
	now := time.Now().UTC().Truncate(time.Second)
	fixture := &restartGapFixture{service: service, kube: kube, namespace: namespace, pod: "api-0", podUID: namespace + "-pod", created: now.Add(-time.Hour), firstEnd: now.Add(-100 * time.Second), secondEnd: now.Add(-40 * time.Second)}
	fixture.from = fixture.firstEnd.Add(-time.Minute)
	pinned := breaklogs.ManifestPod{Namespace: namespace, RootUID: fixture.podUID, Name: fixture.pod, UID: fixture.podUID, CreatedAt: fixture.created, LastSeen: fixture.firstEnd.Add(5 * time.Second), Broken: true, Containers: []breaklogs.ManifestContainer{{Name: "app", Restarts: 1, PreviousStartedAt: fixture.firstEnd.Add(-5 * time.Minute), TerminationAt: fixture.firstEnd, TerminationReason: "OOMKilled", TerminationExitCode: 137}}}
	if len(pin) > 0 {
		pinned.Containers = []breaklogs.ManifestContainer{pin[0](fixture)}
	}
	manifest := breaklogs.Manifest{ID: "gap", OccurrenceID: "gap", Namespace: namespace, RootUID: fixture.podUID, BreakAt: fixture.firstEnd, From: fixture.from, To: fixture.secondEnd, CapturedAt: now, Pods: []breaklogs.ManifestPod{pinned}}
	capture := func(restarts int32, end time.Time, line time.Time) breaklogs.Snapshot {
		item := breaklogs.Snapshot{Cluster: "cluster", Namespace: namespace, RootUID: fixture.podUID, Pod: fixture.pod, PodUID: fixture.podUID, PodCreatedAt: fixture.created, Container: "app", Slot: "previous", Restarts: restarts, TerminationAt: end, CapturedAt: now, From: fixture.from, To: breaklogs.TerminationEnd(end), Lines: []breaklogs.Line{{At: line, Text: "INFO captured"}}}
		item.ID = breaklogs.Identity(item)
		return item
	}
	snapshots := []breaklogs.Snapshot{capture(1, fixture.firstEnd, fixture.firstEnd.Add(-10*time.Second)), capture(3, fixture.secondEnd, fixture.secondEnd.Add(-5*time.Second))}
	if err := service.changeStore().CommitBreakLogs(snapshots, nil, "", "", now, manifest); err != nil {
		t.Fatal(err)
	}
	for at := fixture.firstEnd.Add(3 * time.Second); at.Before(fixture.firstEnd.Add(20 * time.Second)); at = at.Add(3 * time.Second) {
		fixture.linked = append(fixture.linked, breaklogs.LinkedLine{At: at.Add(250 * time.Millisecond), Pod: fixture.pod, Container: "app", Text: "WARN between restarts"})
	}
	return fixture
}

// status publishes the live Pod: restart count and the last terminated
// container, with or without the startedAt Kubernetes reported for it.
func (fixture *restartGapFixture) status(t *testing.T, restarts int, finished, started time.Time) {
	t.Helper()
	terminated := map[string]any{"reason": "OOMKilled", "exitCode": 137, "finishedAt": finished.Format(time.RFC3339)}
	if !started.IsZero() {
		terminated["startedAt"] = started.Format(time.RFC3339)
	}
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": fixture.pod, "namespace": fixture.namespace, "uid": fixture.podUID, "creationTimestamp": fixture.created.Format(time.RFC3339)},
		"spec":     map[string]any{"nodeName": "node", "containers": []any{map[string]any{"name": "app", "image": "example.invalid/app"}}},
		"status": map[string]any{"phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": "False"}},
			"containerStatuses": []any{map[string]any{"name": "app", "ready": false, "restartCount": restarts, "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}, "lastState": map[string]any{"terminated": terminated}}}}}
	body, _ := json.Marshal(map[string]any{"operation": "upsert", "resource": "pods", "namespace": fixture.namespace, "name": fixture.pod, "object": pod})
	recorder := httptest.NewRecorder()
	fixture.kube.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/_fake/mutate", strings.NewReader(string(body))))
	if recorder.Code != http.StatusOK {
		t.Fatalf("pod status fixture failed: %d %s", recorder.Code, recorder.Body.String())
	}
}

func (fixture *restartGapFixture) link(t *testing.T) {
	t.Helper()
	fixture.service.SetBreakLogSources(func(string) []breaklogs.Source {
		return []breaklogs.Source{{Name: "logs", Type: "loki", Build: func(breaklogs.Fields) (breaklogs.LinkedReader, error) {
			return acceptanceLinkedReader{read: func(_ context.Context, query breaklogs.LinkedQuery) (breaklogs.Result, error) {
				lines := []breaklogs.LinkedLine{}
				for _, line := range fixture.linked {
					if !line.At.Before(query.From) && !line.At.After(query.To) {
						lines = append(lines, line)
					}
				}
				return breaklogs.Result{Lines: lines}, nil
			}}, nil
		}}}
	})
	zero := 0
	if err := fixture.service.SaveAgentSettings(t.Context(), breaklogs.Settings{BreakLogs: breaklogs.CaptureSettings{LinkedSource: "logs", IngestDelay: &zero}}); err != nil {
		t.Fatal(err)
	}
}

func (fixture *restartGapFixture) page(t *testing.T) BreakLogPage {
	t.Helper()
	page, err := fixture.service.BreakLogs(t.Context(), breaklogs.Query{Namespace: fixture.namespace, RootUID: fixture.podUID, From: fixture.from, To: fixture.secondEnd, Container: "app"})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func linkedLines(page BreakLogPage) []BreakLogLine {
	lines := []BreakLogLine{}
	for _, line := range page.Lines {
		if line.Source == "linked" {
			lines = append(lines, line)
		}
	}
	return lines
}

func restartGap(page BreakLogPage) (breaklogs.Gap, bool) {
	for _, gap := range page.Coverage.Gaps {
		if gap.Reason == "restarted_since" {
			return gap, true
		}
	}
	return breaklogs.Gap{}, false
}

// A linked source fills a "restarted since" gap only with lines inside a
// container lifetime Kubernetes reported. Lines from a restart no LIST
// reported stay refused, and the coverage then says linking cannot fill it.
func TestLinkedSourceFillsRestartGapOnlyInsideReportedLifetime(t *testing.T) {
	t.Run("reported lifetime holds the lines", func(t *testing.T) {
		fixture := newRestartGapFixture(t, "gap-observed")
		fixture.status(t, 3, fixture.secondEnd, fixture.firstEnd.Add(2*time.Second))
		before := fixture.page(t)
		gap, found := restartGap(before)
		if !found || gap.LinkedCannotFill || before.Coverage.LinkedCannotFill {
			t.Fatalf("a gap a reported lifetime overlaps must offer linking: %+v", before.Coverage)
		}
		fixture.link(t)
		after := fixture.page(t)
		lines := linkedLines(after)
		if len(lines) != len(fixture.linked) {
			t.Fatalf("lines inside the reported lifetime were refused: %d of %d, coverage %+v", len(lines), len(fixture.linked), after.Coverage)
		}
		for _, line := range lines {
			if line.Slot != "previous" || line.PodUID != fixture.podUID {
				t.Fatalf("linked line attributed outside its reported incarnation: %+v", line)
			}
		}
		if after.Coverage.State != "complete" || after.Coverage.LinkedCannotFill {
			t.Fatalf("filled gap not complete: %+v", after.Coverage)
		}
	})
	for _, test := range []struct {
		name    string
		started func(fixture *restartGapFixture) time.Time
	}{
		{"no reported start", func(*restartGapFixture) time.Time { return time.Time{} }},
		{"lines in the unreported restart", func(fixture *restartGapFixture) time.Time { return fixture.secondEnd.Add(-30 * time.Second) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRestartGapFixture(t, "gap-"+strings.ReplaceAll(test.name, " ", "-"))
			started := test.started(fixture)
			fixture.status(t, 3, fixture.secondEnd, started)
			before := fixture.page(t)
			if _, found := restartGap(before); !found {
				t.Fatalf("fixture has no restart gap: %+v", before.Coverage)
			}
			if started.IsZero() && !before.Coverage.LinkedCannotFill {
				t.Fatalf("a gap no reported lifetime overlaps still offers linking: %+v", before.Coverage)
			}
			fixture.link(t)
			after := fixture.page(t)
			if lines := linkedLines(after); len(lines) != 0 {
				t.Fatalf("lines outside every reported lifetime accepted: %+v", lines)
			}
			gap, found := restartGap(after)
			if !found || after.Coverage.State == "complete" || after.Coverage.Reason != "restarted_since" {
				t.Fatalf("refused lines closed the restart gap: %+v", after.Coverage)
			}
			if !gap.LinkedCannotFill || !after.Coverage.LinkedCannotFill {
				t.Fatalf("unfillable restart gap still offers linking: %+v", after.Coverage)
			}
		})
	}
}

// The live capture path pins the latest incarnation it saw. After the jump
// that is the restart-3 container, whose own reported lifetime is the one that
// holds the lines: the gap must offer linking exactly when linking can fill it.
func TestRestartGapPinnedAtLatestIncarnationOffersLinkingWhereLinesResolve(t *testing.T) {
	for _, test := range []struct {
		name    string
		started func(*restartGapFixture) time.Time
		fills   bool
	}{
		{"reported lifetime holds the lines", func(fixture *restartGapFixture) time.Time { return fixture.firstEnd.Add(2 * time.Second) }, true},
		{"lines in the unreported restart", func(fixture *restartGapFixture) time.Time { return fixture.secondEnd.Add(-30 * time.Second) }, false},
		{"no reported start", func(*restartGapFixture) time.Time { return time.Time{} }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRestartGapFixture(t, "gap-latest-"+strings.ReplaceAll(test.name, " ", "-"), func(fixture *restartGapFixture) breaklogs.ManifestContainer {
				return breaklogs.ManifestContainer{Name: "app", Restarts: 3, PreviousStartedAt: test.started(fixture), TerminationAt: fixture.secondEnd, TerminationReason: "OOMKilled", TerminationExitCode: 137}
			})
			started := test.started(fixture)
			fixture.status(t, 3, fixture.secondEnd, started)
			before := fixture.page(t)
			gap, found := restartGap(before)
			if !found {
				t.Fatalf("fixture has no restart gap: %+v", before.Coverage)
			}
			if wantCannot := started.IsZero(); gap.LinkedCannotFill != wantCannot || before.Coverage.LinkedCannotFill != wantCannot {
				t.Fatalf("before linking cannot-fill=%v/%v, want %v: %+v", gap.LinkedCannotFill, before.Coverage.LinkedCannotFill, wantCannot, before.Coverage)
			}
			fixture.link(t)
			after := fixture.page(t)
			lines := linkedLines(after)
			if test.fills {
				if len(lines) != len(fixture.linked) || after.Coverage.State != "complete" || after.Coverage.LinkedCannotFill {
					t.Fatalf("lines in the pinned reported lifetime not filled: %d of %d, %+v", len(lines), len(fixture.linked), after.Coverage)
				}
				return
			}
			gap, found = restartGap(after)
			if len(lines) != 0 || !found || after.Coverage.State == "complete" || !gap.LinkedCannotFill || !after.Coverage.LinkedCannotFill {
				t.Fatalf("refused lines filled the gap or still offer linking: %d lines, %+v", len(lines), after.Coverage)
			}
		})
	}
}

// A reported lifetime that covers only part of the gap fills that part; the
// lines before it stay refused, so coverage stays partial and says linking
// cannot fill what remains.
func TestLinkedSourcePartlyFillsRestartGap(t *testing.T) {
	fixture := newRestartGapFixture(t, "gap-partial")
	started := fixture.firstEnd.Add(10 * time.Second)
	fixture.status(t, 3, fixture.secondEnd, started)
	fixture.link(t)
	page := fixture.page(t)
	want := 0
	for _, line := range fixture.linked {
		if !line.At.Before(started) {
			want++
		}
	}
	lines := linkedLines(page)
	if want == 0 || want == len(fixture.linked) || len(lines) != want {
		t.Fatalf("got %d linked lines, want the %d inside the reported lifetime of %d", len(lines), want, len(fixture.linked))
	}
	for _, line := range lines {
		if line.At.Before(started) {
			t.Fatalf("line before the reported start accepted: %+v", line)
		}
	}
	gap, found := restartGap(page)
	if !found || page.Coverage.State != "partial" || !gap.LinkedCannotFill || !page.Coverage.LinkedCannotFill {
		t.Fatalf("partly filled gap claimed complete or fillable: %+v", page.Coverage)
	}
}

// After a process restart live status can already show the next restart, so
// the lifetime that holds the lines is only in the stored Pod history.
func TestLinkedSourceFillsRestartGapFromPodHistory(t *testing.T) {
	fixture := newRestartGapFixture(t, "gap-history")
	lifetimeStart := fixture.firstEnd.Add(2 * time.Second)
	fixture.status(t, 4, fixture.secondEnd.Add(20*time.Second), fixture.secondEnd.Add(10*time.Second))
	fixture.link(t)
	if lines := linkedLines(fixture.page(t)); len(lines) != 0 {
		t.Fatalf("lines accepted with no reported lifetime for them: %+v", lines)
	}
	store := fixture.service.changeStore()
	observed := time.Now().UTC()
	if err := store.ClaimLease("owner", observed, time.Minute); err != nil {
		t.Fatal(err)
	}
	row := breaklogs.ManifestPod{Namespace: fixture.namespace, RootUID: fixture.podUID, Name: fixture.pod, UID: fixture.podUID, CreatedAt: fixture.created, Containers: []breaklogs.ManifestContainer{{Name: "app", Restarts: 3, PreviousStartedAt: lifetimeStart, TerminationAt: fixture.secondEnd}}}
	if err := store.ObserveBreakPods([]breaklogs.ManifestPod{row}, "owner", observed); err != nil {
		t.Fatal(err)
	}
	clearLinkedCache()
	page := fixture.page(t)
	if lines := linkedLines(page); len(lines) != len(fixture.linked) {
		t.Fatalf("lifetime from Pod history not used: %d of %d lines, coverage %+v", len(lines), len(fixture.linked), page.Coverage)
	}
	if page.Coverage.State != "complete" {
		t.Fatalf("history-filled gap not complete: %+v", page.Coverage)
	}
}

// A settled linked excerpt keeps the bounds of the reported incarnation its
// lines came from, not those of the incarnation pinned at capture.
func TestSettledLinkedExcerptKeepsReportedLifetimeBounds(t *testing.T) {
	fixture := newRestartGapFixture(t, "gap-settle")
	started := fixture.firstEnd.Add(2 * time.Second)
	pinned := breaklogs.ManifestContainer{Name: "app", Restarts: 1, PreviousStartedAt: fixture.firstEnd.Add(-5 * time.Minute), TerminationAt: fixture.firstEnd}
	pinned.Lifetimes = breaklogs.ReportedLifetimes(pinned, []breaklogs.ManifestContainer{{Name: "app", Restarts: 3, PreviousStartedAt: started, TerminationAt: fixture.secondEnd}})
	manifest := breaklogs.Manifest{ID: "gap", Namespace: fixture.namespace, RootUID: fixture.podUID, BreakAt: fixture.firstEnd, From: fixture.from, To: fixture.secondEnd, Pods: []breaklogs.ManifestPod{{Name: fixture.pod, UID: fixture.podUID, CreatedAt: fixture.created, Containers: []breaklogs.ManifestContainer{pinned}}}}
	line := BreakLogLine{At: fixture.linked[0].At, Pod: fixture.pod, PodUID: fixture.podUID, Container: "app", Slot: "previous", Text: "WARN between restarts", Source: "linked"}
	items := fixture.service.linkedBreakSnapshots(manifest, []BreakLogLine{line}, false)
	if len(items) != 1 || !items[0].TerminationAt.Equal(fixture.secondEnd) || items[0].Restarts != 3 || !items[0].From.Equal(started) || !items[0].To.Equal(manifest.To) {
		t.Fatalf("excerpt not bound to the reported incarnation: %+v", items)
	}
}
