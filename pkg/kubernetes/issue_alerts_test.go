package kubernetes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	kubebreaks "github.com/VersusControl/versus-incident/pkg/kubernetes/breaks"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/kubernetes/kref"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

func alertTestService(t *testing.T) *Service {
	t.Helper()
	s := newTestService(t, "http://127.0.0.1:1", Scope{OrgID: "org", ClusterID: "cluster"})
	s.SetChangeStorage(storage.NewMemory())
	s.SetScrubber(breakLogScrubber{})
	return s
}

func issueAlertCaptureService(t *testing.T) (*Service, <-chan IssueAlert) {
	t.Helper()
	s := alertTestService(t)
	t.Cleanup(s.StopCapture)
	if err := s.SaveIssueAlertSettings(t.Context(), true, "warning", "actor"); err != nil {
		t.Fatal(err)
	}
	if err := s.changeStore().ClaimLease("owner", time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	close(done) // This fixture drives cycles directly without a polling goroutine.
	s.changes.captures[s.indexScope()] = &captureLoop{
		ctx: ctx, cancel: cancel, done: done, owner: "owner", owned: true,
		status: CaptureStatus{Mode: "continuous"},
		next:   map[string]time.Time{}, success: map[string]time.Time{}, gapFrom: map[string]time.Time{},
	}
	alerts := make(chan IssueAlert, 10)
	s.SetIssueAlertSink(func(_ context.Context, alert IssueAlert) (Outcome, error) {
		alerts <- alert
		return Outcome{NotificationOutcome: "sent"}, nil
	})
	return s, alerts
}

func runIssueAlertCaptureCycle(t *testing.T, s *Service, snapshot kubeindex.Snapshot) {
	t.Helper()
	if err := s.captureCycle(s.changeStore(), nil, snapshot, nil, time.Now().UTC(), "owner"); err != nil {
		t.Fatal(err)
	}
	s.changes.mu.Lock()
	alertDone := s.changes.issueAlerts[s.indexScope()].done
	logDone := s.changes.logDone[s.indexScope()]
	s.changes.mu.Unlock()
	for _, done := range []<-chan struct{}{alertDone, logDone} {
		if done == nil {
			continue
		}
		waitFor(t, done, "capture worker did not finish")
	}
}

func TestIssueAlertsWaitForIndexedOwnerChain(t *testing.T) {
	for _, attributed := range []bool{false, true} {
		t.Run(fmt.Sprintf("attributed=%t", attributed), func(t *testing.T) {
			s, alerts := issueAlertCaptureService(t)
			snapshot := kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{
				"Pod": {State: "ready"}, "ReplicaSet": {State: "ready"}, "Deployment": {State: "ready"},
			}}
			// Establish an owned absence baseline for unattributed failures.
			runIssueAlertCaptureCycle(t, s, snapshot)
			for i := range 2 {
				container := kubeindex.ContainerState{Name: "app", WaitingReason: "CrashLoopBackOff"}
				if attributed {
					container.TerminatedAt, container.TerminatedReason, container.ExitCode = time.Now().UTC(), "Error", 1
				}
				snapshot.Records = append(snapshot.Records, kubeindex.Record{
					Kind: "Pod", UID: fmt.Sprintf("pod-%d", i), Name: fmt.Sprintf("checkout-%d", i), Namespace: "shop",
					Owners:     []kubeindex.OwnerRef{{Kind: "ReplicaSet", UID: "replica", Name: "checkout-replica", Controller: true, ControllerKnown: true}},
					Containers: []kubeindex.ContainerState{container},
				})
			}
			assertNoAlert := func() {
				t.Helper()
				runIssueAlertCaptureCycle(t, s, snapshot)
				select {
				case alert := <-alerts:
					t.Fatalf("unresolved owner chain emitted an alert: %+v", alert)
				default:
				}
			}
			childAt := time.Now().UTC().Add(-time.Minute)
			snapshot.Kinds["Pod"] = kubeindex.KindStatus{State: "ready", ObservedAt: childAt, CompletedAt: childAt.Add(time.Second)}
			for i := range snapshot.Records {
				snapshot.Records[i].OwnerObservedAt = childAt.Add(time.Second)
			}
			// A cached ready kind, including one whose LIST overlaps the Pod
			// LIST, cannot establish absence for newly observed children.
			for _, ownerAt := range []time.Time{childAt.Add(-time.Second), childAt.Add(time.Millisecond), childAt.Add(time.Second)} {
				snapshot.Kinds["ReplicaSet"] = kubeindex.KindStatus{State: "ready", ObservedAt: ownerAt}
				assertNoAlert()
			}
			for _, state := range []kubeindex.KindStatus{{}, {State: "warming"}, {State: "ready", Partial: true}, {State: "error", Error: "unavailable"}} {
				snapshot.Kinds["ReplicaSet"] = state
				assertNoAlert()
			}
			snapshot.Records = append(snapshot.Records, kubeindex.Record{
				Kind: "ReplicaSet", UID: "replica", Name: "checkout-replica", Namespace: "shop", Replicas: 4, OwnerObservedAt: childAt.Add(3 * time.Second),
				Owners: []kubeindex.OwnerRef{{Kind: "Deployment", UID: "deployment", Name: "checkout", Controller: true, ControllerKnown: true}},
			})
			snapshot.Kinds["ReplicaSet"] = kubeindex.KindStatus{State: "ready", ObservedAt: childAt.Add(2 * time.Second), CompletedAt: childAt.Add(3 * time.Second)}
			snapshot.Kinds["Deployment"] = kubeindex.KindStatus{State: "ready", ObservedAt: childAt.Add(2 * time.Second)}
			assertNoAlert() // Fresher than Pods, but older than the ReplicaSet observation.
			snapshot.Kinds["Deployment"] = kubeindex.KindStatus{State: "warming", Partial: true}
			assertNoAlert()
			snapshot.Records = append(snapshot.Records, kubeindex.Record{
				Kind: "Deployment", UID: "deployment", Name: "checkout", Namespace: "shop", Replicas: 4,
			})
			snapshot.Kinds["Deployment"] = kubeindex.KindStatus{State: "ready"}
			runIssueAlertCaptureCycle(t, s, snapshot)
			select {
			case alert := <-alerts:
				if alert.RootUID != "deployment" || alert.WorkloadKind != "Deployment" || alert.Workload != "checkout" || alert.Count != 2 || alert.Of != 4 {
					t.Fatalf("incorrect resolved alert: %+v", alert)
				}
			default:
				t.Fatal("resolved Deployment never emitted")
			}
			if len(alerts) != 0 {
				t.Fatal("unexpected additional alerts")
			}
		})
	}
}

func TestIssueAlertsPreserveLegitimateRoots(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rootKind   string
		rootStatus kubeindex.KindStatus
		indexRoot  bool
	}{
		{name: "standalone pod", rootKind: "Pod", indexRoot: true},
		{name: "standalone replicaset while warming", rootKind: "ReplicaSet", rootStatus: kubeindex.KindStatus{State: "warming", Partial: true}, indexRoot: true},
		{name: "known deployment while warming", rootKind: "Deployment", rootStatus: kubeindex.KindStatus{State: "warming", Partial: true}, indexRoot: true},
		{name: "forbidden owner", rootKind: "ReplicaSet", rootStatus: kubeindex.KindStatus{State: "error", Error: "forbidden", Partial: true}},
		{name: "authoritative missing owner", rootKind: "ReplicaSet", rootStatus: kubeindex.KindStatus{State: "ready", ObservedAt: time.Now().UTC().Add(-time.Second)}},
		{name: "unindexed owner kind", rootKind: "CustomController"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, alerts := issueAlertCaptureService(t)
			snapshot := kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{"Pod": {State: "ready", ObservedAt: time.Now().UTC().Add(-time.Minute), CompletedAt: time.Now().UTC().Add(-30 * time.Second)}}}
			runIssueAlertCaptureCycle(t, s, snapshot)
			pod := kubeindex.Record{Kind: "Pod", UID: "pod", Name: "pod", Namespace: "shop", OwnerObservedAt: time.Now().UTC().Add(-30 * time.Second), Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff"}}}
			rootUID := pod.UID
			if tc.rootKind != "Pod" {
				rootUID = "root"
				pod.Owners = []kubeindex.OwnerRef{{Kind: tc.rootKind, UID: rootUID, Name: "root", Controller: true, ControllerKnown: true}}
				snapshot.Kinds[tc.rootKind] = tc.rootStatus
				if tc.indexRoot {
					snapshot.Records = append(snapshot.Records, kubeindex.Record{Kind: tc.rootKind, UID: rootUID, Name: "root", Namespace: "shop", Replicas: 1})
				}
			}
			snapshot.Records = append(snapshot.Records, pod)
			runIssueAlertCaptureCycle(t, s, snapshot)
			select {
			case alert := <-alerts:
				if alert.RootUID != rootUID || alert.WorkloadKind != tc.rootKind || alert.Count != 1 {
					t.Fatalf("incorrect legitimate root: %+v", alert)
				}
			default:
				t.Fatal("legitimate root was suppressed")
			}
		})
	}
}

func TestIssueAlertsDeferredRootsDoNotEstablishAbsence(t *testing.T) {
	for _, state := range []kubeindex.KindStatus{{State: "warming"}, {State: "ready", ObservedAt: time.Now().UTC().Add(-time.Hour)}} {
		t.Run(state.State, func(t *testing.T) {
			s, alerts := issueAlertCaptureService(t)
			pod := kubeindex.Record{
				Kind: "Pod", UID: "pod", Name: "pod", Namespace: "shop", OwnerObservedAt: time.Now().UTC(),
				Owners:     []kubeindex.OwnerRef{{Kind: "ReplicaSet", UID: "root", Name: "root", Controller: true, ControllerKnown: true}},
				Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff"}},
			}
			snapshot := kubeindex.Snapshot{
				Records: []kubeindex.Record{pod},
				Kinds:   map[string]kubeindex.KindStatus{"Pod": {State: "ready", CompletedAt: time.Now().UTC()}, "ReplicaSet": state},
			}
			runIssueAlertCaptureCycle(t, s, snapshot)
			snapshot.Records = append(snapshot.Records, kubeindex.Record{Kind: "ReplicaSet", UID: "root", Name: "root", Namespace: "shop", Replicas: 1})
			snapshot.Kinds["ReplicaSet"] = kubeindex.KindStatus{State: "ready"}
			runIssueAlertCaptureCycle(t, s, snapshot)
			if len(alerts) != 0 {
				t.Fatal("incomplete owner chain established absence and backfilled an old failure")
			}
			// Only a complete healthy cycle can establish absence for a later break.
			snapshot.Records[0].Containers = nil
			runIssueAlertCaptureCycle(t, s, snapshot)
			snapshot.Records[0] = pod
			runIssueAlertCaptureCycle(t, s, snapshot)
			select {
			case alert := <-alerts:
				if alert.RootUID != "root" || alert.WorkloadKind != "ReplicaSet" {
					t.Fatalf("incorrect new failure alert: %+v", alert)
				}
			default:
				t.Fatal("new failure after complete healthy baseline was suppressed")
			}
		})
	}
}

func TestIssueAlertsMissingRootRequiresKnownChildFreshness(t *testing.T) {
	s, alerts := issueAlertCaptureService(t)
	snapshot := kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{"Pod": {State: "ready"}, "ReplicaSet": {State: "ready", ObservedAt: time.Now().UTC()}}}
	runIssueAlertCaptureCycle(t, s, snapshot)
	snapshot.Records = []kubeindex.Record{{
		Kind: "Pod", UID: "pod", Name: "pod", Namespace: "shop",
		Owners:     []kubeindex.OwnerRef{{Kind: "ReplicaSet", UID: "root", Name: "root", Controller: true, ControllerKnown: true}},
		Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff"}},
	}}
	runIssueAlertCaptureCycle(t, s, snapshot)
	if len(alerts) != 0 {
		t.Fatal("unknown child observation treated as proof of owner absence")
	}
}

func TestIssueAlertsOverlappingRelistsEventuallyAdmitMissingOwnerAndAllowHealing(t *testing.T) {
	s, alerts := issueAlertCaptureService(t)
	runIssueAlertCaptureCycle(t, s, kubeindex.Snapshot{})
	index := kubeindex.New(10)
	missing := kubeindex.Record{
		APIVersion: "v1", Kind: "Pod", UID: "orphan", Name: "orphan", Namespace: "shop",
		Owners:     []kubeindex.OwnerRef{{Kind: "ReplicaSet", UID: "gone", Name: "gone", Controller: true, ControllerKnown: true}},
		Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff"}},
	}
	other := kubeindex.Record{APIVersion: "v1", Kind: "Pod", UID: "other", Name: "other", Namespace: "shop", Containers: missing.Containers}
	var firstMissing time.Time
	var boundary time.Time
	for cycle := range 4 {
		// Deterministically overlap the LISTs: the owner observation starts
		// before this Pod load publishes its evidence, on every cycle.
		ownerStarted := time.Now().UTC()
		if cycle == 1 {
			ownerStarted = boundary // Equal is not authoritative, even after a re-list.
		}
		if cycle > 0 {
			other.Containers = nil
		}
		if err := index.Ingest("Pod", []kubeindex.Record{missing, other}, true, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if err := index.Ingest("ReplicaSet", nil, true, ownerStarted); err != nil {
			t.Fatal(err)
		}
		snapshot := index.Snapshot()
		if cycle == 0 {
			for _, record := range snapshot.Records {
				if record.UID == "orphan" {
					boundary = record.OwnerObservedAt
				}
			}
		}
		if !snapshot.Kinds["ReplicaSet"].ObservedAt.Before(snapshot.Kinds["Pod"].CompletedAt) {
			t.Fatal("fixture did not overlap LIST observations")
		}
		runIssueAlertCaptureCycle(t, s, snapshot)
		var gotMissing, gotOther int
		for len(alerts) > 0 {
			alert := <-alerts
			switch alert.RootUID {
			case "gone":
				gotMissing++
				if firstMissing.IsZero() {
					firstMissing = alert.BrokeAt
				} else if !firstMissing.Equal(alert.BrokeAt) {
					t.Fatal("re-list created a new missing-owner occurrence")
				}
			case "other":
				gotOther++
			default:
				t.Fatalf("unexpected alert: %+v", alert)
			}
		}
		if cycle == 0 {
			if gotMissing != 0 || gotOther != 1 {
				t.Fatalf("premature fallback or suppressed standalone root: missing=%d other=%d", gotMissing, gotOther)
			}
		} else {
			wantMissing, wantSent := 1, 2
			if cycle == 1 {
				wantMissing, wantSent = 0, 1
			}
			if gotMissing != wantMissing || gotOther != 0 {
				t.Errorf("cycle %d never admitted authoritative missing owner: missing=%d other=%d", cycle, gotMissing, gotOther)
			}
			s.changes.mu.Lock()
			window := s.changes.issueAlerts[s.indexScope()]
			stillPresent := window.baseline.present["shop\x00other\x00pod.crash_loop"]
			_, stillRemembered := s.changes.firstSeen[s.indexScope()]["shop\x00other"]
			sent := window.sent
			s.changes.mu.Unlock()
			if stillPresent || stillRemembered {
				t.Errorf("cycle %d unresolved owner stalled unrelated healing", cycle)
			}
			// Re-observations refresh shared episodes, but only one admission
			// for each of the two occurrences consumes the storm budget.
			if sent != wantSent {
				t.Errorf("cycle %d admission count=%d, want %d", cycle, sent, wantSent)
			}
		}
	}
}

func TestIssueAlertsMissingOwnerFirstReleaseDoesNotBackfill(t *testing.T) {
	s, alerts := issueAlertCaptureService(t)
	index := kubeindex.New(10)
	pod := kubeindex.Record{
		APIVersion: "v1", Kind: "Pod", UID: "pod", Name: "pod", Namespace: "shop",
		Owners:     []kubeindex.OwnerRef{{Kind: "ReplicaSet", UID: "gone", Name: "gone", Controller: true, ControllerKnown: true}},
		Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff"}},
	}
	for range 3 {
		started := time.Now().UTC()
		if err := index.Ingest("Pod", []kubeindex.Record{pod}, true, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if err := index.Ingest("ReplicaSet", nil, true, started); err != nil {
			t.Fatal(err)
		}
		runIssueAlertCaptureCycle(t, s, index.Snapshot())
		if len(alerts) != 0 {
			t.Fatal("first authoritative release backfilled an existing unattributed failure")
		}
	}
	healthy := pod
	healthy.Containers = nil
	if err := index.Ingest("Pod", []kubeindex.Record{healthy}, true, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	runIssueAlertCaptureCycle(t, s, index.Snapshot())
	if err := index.Ingest("Pod", []kubeindex.Record{pod}, true, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	runIssueAlertCaptureCycle(t, s, index.Snapshot())
	if len(alerts) != 1 {
		t.Fatalf("new failure after authoritative healthy baseline emitted %d alerts, want 1", len(alerts))
	}
}

func TestIssueAlertSettingsDefaultValidationClobberAndEpoch(t *testing.T) {
	s := alertTestService(t)
	ctx := t.Context()
	got, err := s.IssueAlertSettings(ctx)
	if err != nil || got.Enabled || got.Level != "critical" || !got.Available {
		t.Fatalf("%+v %v", got, err)
	}
	if err := s.SaveIssueAlertSettings(ctx, true, "bad", "actor"); !errors.Is(err, ErrInvalidArguments) {
		t.Fatal(err)
	}
	if err := s.SaveIssueAlertSettings(ctx, true, "warning", "actor"); err != nil {
		t.Fatal(err)
	}
	first, _ := s.IssueAlertSettings(ctx)
	if first.EnabledAt.IsZero() {
		t.Fatal(first)
	}
	if err := s.SaveAgentSettings(ctx, breaklogs.Settings{Learning: breaklogs.Learning{Logs: true}, Alerts: breaklogs.Alerts{Enabled: false, Level: "critical"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveIssueAlertSettings(ctx, true, "critical", "second"); err != nil {
		t.Fatal(err)
	}
	got, err = s.IssueAlertSettings(ctx)
	if err != nil || !got.Enabled || got.Level != "critical" || !got.EnabledAt.Equal(first.EnabledAt) {
		t.Fatalf("%+v %v", got, err)
	}
	provider, key := s.logSettingsStore()
	state, _ := breaklogs.LoadSettings(provider, key)
	if !state.Settings.Learning.Logs || state.Settings.Alerts.UpdatedBy != "second" {
		t.Fatal(state)
	}
	if err := s.SetCaptureMode("demand"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.IssueAlertSettings(ctx)
	if got.Available || got.Reason != "demand_capture" {
		t.Fatal(got)
	}
	if err := s.SaveIssueAlertSettings(ctx, true, "critical", "actor"); !errors.Is(err, ErrInvalidArguments) {
		t.Fatal(err)
	}
}

func TestIssueAlertEvaluatorFiltersStormLeaseAndEvidence(t *testing.T) {
	s := alertTestService(t)
	ctx := t.Context()
	now := time.Now().UTC()
	if err := s.SaveIssueAlertSettings(ctx, true, "warning", "actor"); err != nil {
		t.Fatal(err)
	}
	settings, _ := s.IssueAlertSettings(ctx)
	now = settings.EnabledAt.Add(time.Second)
	if err := s.changeStore().ClaimLease("owner", time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	var alerts []IssueAlert
	s.SetIssueAlertSink(func(_ context.Context, a IssueAlert) (Outcome, error) {
		alerts = append(alerts, a)
		return Outcome{NotificationOutcome: "sent"}, nil
	})
	items := []kubebreaks.Break{}
	for i := range 12 {
		items = append(items, kubebreaks.Break{Root: kref.Ref{UID: fmt.Sprint(i), Name: fmt.Sprintf("api-%d", i), Kind: "Deployment", Namespace: "shop"}, Rule: "pod.crash_loop", Severity: "warning", BrokeAt: now, Count: 1, Of: 1, Evidence: kubebreaks.Evidence{Restarts: 12, Warnings: 9, Terminations: []kubebreaks.Termination{{ExitCode: 137, Reason: "OOMKilled", Count: 4}}}})
	}
	old := items[0]
	old.Root.UID = "old"
	old.BrokeAt = settings.EnabledAt.Add(-time.Second)
	items = append(items, old)
	window := &issueAlertWindow{}
	if err := s.emitIssueAlerts(ctx, items, "owner", now, window); err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 11 || alerts[10].RollupCount != 2 || len(alerts[0].Evidence) != 3 || alerts[0].OrgID != "org" {
		t.Fatalf("%+v", alerts)
	}
	alerts = nil
	if err := s.emitIssueAlerts(ctx, items, "owner", now.Add(time.Minute), window); err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 10 {
		t.Fatalf("admitted occurrences must keep episodes live; got %d", len(alerts))
	}
	alerts = nil
	if err := s.emitIssueAlerts(ctx, items, "owner", now.Add(2*time.Minute), &issueAlertWindow{}); err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 10 {
		t.Fatalf("durable storm checkpoint lost on worker replacement: %d", len(alerts))
	}
	alerts = nil
	if err := s.emitIssueAlerts(ctx, items, "not-owner", now, window); err == nil {
		t.Fatal("lost lease accepted")
	}
	if len(alerts) != 0 {
		t.Fatal(alerts)
	}
	if err := s.SaveIssueAlertSettings(ctx, false, "critical", "actor"); err != nil {
		t.Fatal(err)
	}
	if err := s.emitIssueAlerts(ctx, items, "owner", now, window); err != nil || len(alerts) != 0 {
		t.Fatalf("%v %+v", err, alerts)
	}
}

func TestIssueAlertEvidenceReasonRejectsPayloadText(t *testing.T) {
	s := alertTestService(t)
	b := kubebreaks.Break{Rule: "pod.failed", Evidence: kubebreaks.Evidence{Terminations: []kubebreaks.Termination{{Reason: "CANARY raw termination message secret=value", ExitCode: 1, Count: 2}}, Waiting: []kubebreaks.WaitingCount{{Reason: "ImagePullBackOff", Count: 3}}}}
	a := s.issueAlert(b)
	if len(a.Evidence) != 2 || a.Evidence[0] != "Exit 1 Unknown 2 times" || a.Evidence[1] != "ImagePullBackOff 3 times" {
		t.Fatal(a.Evidence)
	}

}

func TestIssueAlertSinkErrorRetryAndScopedBridge(t *testing.T) {
	s := alertTestService(t)
	if err := s.SaveIssueAlertSettings(t.Context(), true, "critical", "actor"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(time.Second)
	if err := s.changeStore().ClaimLease("owner", time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	calls := 0
	var hydrated []bool
	wantErr := errors.New("delivery failed")
	s.SetIssueAlertSink(func(ctx context.Context, a IssueAlert) (Outcome, error) {
		calls++
		hydrated = append(hydrated, a.Changes != nil)
		if calls == 1 {
			return Outcome{}, wantErr
		}
		return Outcome{NotificationOutcome: "sent"}, nil
	})
	scoped := s.Scoped(Scope{OrgID: "other", ClusterID: "cluster"})
	if scoped.issueAlertSink == nil {
		t.Fatal("scoped service lost sink")
	}
	items := []kubebreaks.Break{{Root: kref.Ref{UID: "root", Kind: "Deployment", Name: "api"}, Rule: "pod.failed", Severity: "critical", BrokeAt: now}}
	window := &issueAlertWindow{}
	if err := s.emitIssueAlerts(t.Context(), items, "owner", now, window); !errors.Is(err, wantErr) {
		t.Fatal(err)
	}
	if err := s.emitIssueAlerts(t.Context(), items, "owner", now.Add(time.Second), window); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || window.sent != 1 {
		t.Fatalf("calls %d budget %d", calls, window.sent)
	}
	if len(hydrated) != 2 || !hydrated[0] || !hydrated[1] {
		t.Fatal("failed-delivery retry lost history enrichment", hydrated)
	}
	if err := s.emitIssueAlerts(t.Context(), items, "owner", now.Add(2*time.Second), window); err != nil {
		t.Fatal(err)
	}
	if len(hydrated) != 3 || hydrated[2] {
		t.Fatal("coalesced occurrence repeated enrichment", hydrated)
	}
}

func TestIssueAlertOwnedBaselineRejectsBackfillAndPreservesNewFallbackBreaks(t *testing.T) {
	now := time.Now().UTC()
	old := kubebreaks.Break{Root: kref.Ref{Namespace: "shop", UID: "old"}, Rule: "pod.unschedulable", Source: "first_seen", Severity: "warning", BrokeAt: now.Add(-time.Hour)}
	var baseline issueAlertBaseline
	if got := baseline.observe([]kubebreaks.Break{old}, "owner-a", now, false); len(got) != 0 {
		t.Fatal("initial owned snapshot backfilled", got)
	}
	if got := baseline.observe(nil, "owner-a", now.Add(time.Second), true); len(got) != 0 {
		t.Fatal(got)
	}
	if got := baseline.observe([]kubebreaks.Break{old}, "owner-a", now.Add(2*time.Second), false); len(got) != 0 {
		t.Fatal("partial absence admitted old break", got)
	}
	for _, owner := range []string{"owner-b", "owner-a"} {
		if got := baseline.observe([]kubebreaks.Break{old}, owner, now.Add(3*time.Second), false); len(got) != 0 {
			t.Fatal("owner reacquisition backfilled", got)
		}
	}
	var restarted issueAlertBaseline
	if got := restarted.observe([]kubebreaks.Break{old}, "new-process", now.Add(4*time.Second), false); len(got) != 0 {
		t.Fatal("restart backfilled", got)
	}
	baseline.observe(nil, "owner-a", now.Add(5*time.Second), false)
	got := baseline.observe([]kubebreaks.Break{old}, "owner-a", now.Add(6*time.Second), true)
	if len(got) != 1 || !got[0].BrokeAt.Equal(now.Add(6*time.Second)) {
		t.Fatal("genuine new unattributed break lost", got)
	}
	repeated := baseline.observe([]kubebreaks.Break{old}, "owner-a", now.Add(7*time.Second), false)
	if len(repeated) != 1 || !repeated[0].BrokeAt.Equal(got[0].BrokeAt) || !old.BrokeAt.Equal(now.Add(-time.Hour)) {
		t.Fatal("fallback episode timestamp or Issues input changed")
	}
	var partialStart issueAlertBaseline
	partialStart.observe(nil, "owner", now, true)
	if got := partialStart.observe([]kubebreaks.Break{old}, "owner", now.Add(time.Second), true); len(got) != 0 {
		t.Fatal("partial initial snapshot established absence")
	}
}

func TestIssueAlertBaselineNewBeforeEnabledDoesNotBackfill(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		t.Run(fmt.Sprintf("deferred=%t", deferred), func(t *testing.T) {
			s := alertTestService(t)
			var baseline issueAlertBaseline
			before := time.Now().UTC().Add(-time.Minute)
			baseline.observe(nil, "owner", before, false)
			b := kubebreaks.Break{Root: kref.Ref{UID: "root"}, Rule: "pod.unschedulable", Source: "first_seen", Severity: "warning", BrokeAt: before}
			if deferred {
				baseline.observe(nil, "owner", before.Add(time.Second), false, b)
			} else {
				baseline.observe([]kubebreaks.Break{b}, "owner", before.Add(time.Second), false)
			}
			if err := s.SaveIssueAlertSettings(t.Context(), true, "warning", "actor"); err != nil {
				t.Fatal(err)
			}
			if err := s.changeStore().ClaimLease("owner", time.Now().UTC(), time.Minute); err != nil {
				t.Fatal(err)
			}
			calls := 0
			s.SetIssueAlertSink(func(context.Context, IssueAlert) (Outcome, error) { calls++; return Outcome{}, nil })
			filtered := baseline.observe([]kubebreaks.Break{b}, "owner", time.Now().UTC(), false)
			if err := s.emitIssueAlerts(t.Context(), filtered, "owner", time.Now().UTC(), &issueAlertWindow{}); err != nil || calls != 0 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			after := time.Now().UTC().Add(time.Second)
			baseline.observe(nil, "owner", after, false)
			filtered = baseline.observe([]kubebreaks.Break{b}, "owner", after.Add(time.Second), true)
			if err := s.emitIssueAlerts(t.Context(), filtered, "owner", after.Add(time.Second), &issueAlertWindow{}); err != nil || calls != 1 {
				t.Fatalf("genuine new fallback issue was not emitted: calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestIssueAlertStormRollupPreservesCriticalSeverityAndEscalation(t *testing.T) {
	s := alertTestService(t)
	if err := s.SaveIssueAlertSettings(t.Context(), true, "warning", "actor"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(time.Second)
	if err := s.changeStore().ClaimLease("owner", time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	items := []kubebreaks.Break{}
	for i := range 11 {
		items = append(items, kubebreaks.Break{Root: kref.Ref{UID: fmt.Sprint(i)}, Rule: "pod.failed", Severity: "warning", BrokeAt: now})
	}
	var rollups []IssueAlert
	individuals := 0
	s.SetIssueAlertSink(func(_ context.Context, a IssueAlert) (Outcome, error) {
		if a.RollupCount > 0 {
			rollups = append(rollups, a)
		} else {
			individuals++
		}
		return Outcome{NotificationOutcome: "sent"}, nil
	})
	window := &issueAlertWindow{}
	if err := s.emitIssueAlerts(t.Context(), items, "owner", now, window); err != nil {
		t.Fatal(err)
	}
	if individuals != 10 || len(rollups) != 1 || rollups[0].Severity != "warning" {
		t.Fatal(individuals, rollups)
	}
	// The already-suppressed issue escalating must elevate the same bounded rollup.
	items[10].Severity = "critical"
	if err := s.emitIssueAlerts(t.Context(), items, "owner", now.Add(time.Second), window); err != nil {
		t.Fatal(err)
	}
	if len(rollups) != 2 || rollups[1].Severity != "critical" || !rollups[0].BrokeAt.Equal(rollups[1].BrokeAt) {
		t.Fatal(rollups)
	}
	for i := 11; i < 50; i++ {
		items = append(items, kubebreaks.Break{Root: kref.Ref{UID: fmt.Sprint(i)}, Rule: "pod.failed", Severity: "critical", BrokeAt: now})
	}
	before := individuals
	if err := s.emitIssueAlerts(t.Context(), items, "owner", now.Add(2*time.Second), &issueAlertWindow{}); err != nil {
		t.Fatal(err)
	}
	if individuals-before != 10 || len(rollups) != 3 || rollups[2].Severity != "critical" {
		t.Fatal("critical issues bypassed storm bound", individuals, rollups)
	}
}

type issueAlertHistoryProvider struct {
	storage.Provider
	reads   int
	failAt  int
	failure error
}

func (p *issueAlertHistoryProvider) ReadBlob(key string) ([]byte, error) {
	if strings.HasPrefix(key, "kubernetes/changes/") {
		p.reads++
		if p.reads == p.failAt {
			return nil, p.failure
		}
	}
	return p.Provider.ReadBlob(key)
}
func (p *issueAlertHistoryProvider) CompareAndSwapBlob(key string, old, replacement []byte) (bool, error) {
	return p.Provider.(storage.BlobCAS).CompareAndSwapBlob(key, old, replacement)
}

func TestIssueAlertEnrichmentSharedOnceAndHistoryFailureDegradesOnlyOptionalContent(t *testing.T) {
	s := alertTestService(t)
	provider := &issueAlertHistoryProvider{Provider: storage.NewMemory()}
	s.SetChangeStorage(provider)
	if err := s.SaveIssueAlertSettings(t.Context(), true, "warning", "actor"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(time.Second)
	if err := s.changeStore().ClaimLease("owner", time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	items := []kubebreaks.Break{}
	for i := range 12 {
		items = append(items, kubebreaks.Break{Root: kref.Ref{UID: fmt.Sprint(i)}, Rule: "pod.failed", Severity: "warning", BrokeAt: now})
	}
	provider.reads = 0
	prepared, err := s.prepareIssueAlertEnrichment(t.Context(), items[:10], now)
	if err != nil || provider.reads != 1 {
		t.Fatalf("history reads=%d err=%v", provider.reads, err)
	}
	for _, b := range items {
		a := s.issueAlert(b)
		prepared.enrich(&a, b)
	}
	if provider.reads != 1 {
		t.Fatal("per-break history rereads", provider.reads)
	}
	provider.reads, provider.failAt, provider.failure = 0, 1, errors.New("CANARY sensitive upstream detail")
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(previous)
	setLogLevel(t, "debug")
	var alerts []IssueAlert
	s.SetIssueAlertSink(func(_ context.Context, a IssueAlert) (Outcome, error) {
		alerts = append(alerts, a)
		return Outcome{NotificationOutcome: "sent"}, nil
	})
	if err := s.emitIssueAlerts(t.Context(), items, "owner", now, &issueAlertWindow{}); err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 11 || !alerts[0].HistoryIncomplete || alerts[10].RollupCount != 2 {
		t.Fatal(alerts)
	}
	if !strings.Contains(logged.String(), "history incomplete") || strings.Contains(logged.String(), "CANARY") {
		t.Fatal(logged.String())
	}
	// Losing the lease is not an optional history failure.
	alerts = nil
	if err := s.emitIssueAlerts(t.Context(), items, "wrong-owner", now, &issueAlertWindow{}); err == nil || len(alerts) != 0 {
		t.Fatal("lease failure swallowed")
	}
}

func TestIssueAlertWorkerBoundAndCancellation(t *testing.T) {
	s := alertTestService(t)
	if err := s.SaveIssueAlertSettings(t.Context(), true, "critical", "actor"); err != nil {
		t.Fatal(err)
	}
	if err := s.changeStore().ClaimLease("owner", time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(time.Second)
	started := make(chan context.Context, 1)
	finished := make(chan struct{})
	var calls atomic.Int32
	s.SetIssueAlertSink(func(ctx context.Context, _ IssueAlert) (Outcome, error) {
		calls.Add(1)
		started <- ctx
		<-ctx.Done()
		close(finished)
		return Outcome{}, ctx.Err()
	})
	items := []kubebreaks.Break{{Root: kref.Ref{UID: "root", Kind: "Deployment", Name: "api"}, Rule: "pod.failed", Severity: "critical", BrokeAt: now}}
	s.evaluateIssueAlerts(items, "", now)
	s.evaluateIssueAlerts(items, "owner", now)
	var worker context.Context
	select {
	case worker = <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	if deadline, ok := worker.Deadline(); !ok || time.Until(deadline) > 30*time.Second {
		t.Fatal("missing bound")
	}
	for range 20 {
		s.evaluateIssueAlerts(items, "owner", now)
	}
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
	s.StopCapture()
	waitFor(t, finished, "worker leaked")
}

// crashingDeploymentSnapshot is a ready snapshot in which each named
// Deployment has one Pod in a crash loop that terminated at brokeAt.
func crashingDeploymentSnapshot(brokeAt time.Time, names ...string) kubeindex.Snapshot {
	childAt := time.Now().UTC().Add(-time.Minute)
	snapshot := kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{
		"Pod":        {State: "ready", ObservedAt: childAt, CompletedAt: childAt.Add(time.Second)},
		"ReplicaSet": {State: "ready", ObservedAt: childAt.Add(2 * time.Second), CompletedAt: childAt.Add(3 * time.Second)},
		"Deployment": {State: "ready"},
	}}
	for _, name := range names {
		snapshot.Records = append(snapshot.Records,
			kubeindex.Record{
				Kind: "Pod", UID: name + "-pod", Name: name + "-pod", Namespace: "shop", OwnerObservedAt: childAt.Add(time.Second),
				Owners:     []kubeindex.OwnerRef{{Kind: "ReplicaSet", UID: name + "-replica", Name: name + "-replica", Controller: true, ControllerKnown: true}},
				Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", TerminatedAt: brokeAt, TerminatedReason: "Error", ExitCode: 1}},
			},
			kubeindex.Record{
				Kind: "ReplicaSet", UID: name + "-replica", Name: name + "-replica", Namespace: "shop", Replicas: 1, OwnerObservedAt: childAt.Add(3 * time.Second),
				Owners: []kubeindex.OwnerRef{{Kind: "Deployment", UID: name, Name: name, Controller: true, ControllerKnown: true}},
			},
			kubeindex.Record{Kind: "Deployment", UID: name, Name: name, Namespace: "shop", Replicas: 1},
		)
	}
	return snapshot
}

// Alerts enabled by an earlier release on a cluster it captured on demand
// only were never evaluated. When the cluster turns continuous, what its first
// cycle finds was already broken: it is the baseline and sends nothing. A
// problem that starts after that alerts once. Alerts enabled on a continuous
// cluster keep alerting from their first cycle.
func TestIssueAlertsFirstContinuousCycleAfterDemandCaptureIsTheBaseline(t *testing.T) {
	brokeAt := time.Now().UTC().Add(-time.Minute)
	t.Run("enabled_before_continuous_capture", func(t *testing.T) {
		s, alerts := issueAlertCaptureService(t)
		provider, key := s.logSettingsStore()
		if err := breaklogs.UpdateSettings(provider, key, func(state *breaklogs.SettingsState) error {
			state.Settings.Alerts = breaklogs.Alerts{Enabled: true, Level: "warning", EnabledAt: time.Now().UTC().Add(-time.Hour), UpdatedBy: "actor"}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		runIssueAlertCaptureCycle(t, s, crashingDeploymentSnapshot(brokeAt, "payments-worker", "crashloop"))
		select {
		case alert := <-alerts:
			t.Fatalf("the first continuous cycle alerted on a workload that was already broken: %+v", alert)
		default:
		}
		runIssueAlertCaptureCycle(t, s, crashingDeploymentSnapshot(brokeAt, "payments-worker", "crashloop", "oomkill"))
		select {
		case alert := <-alerts:
			if alert.Workload != "oomkill" {
				t.Fatalf("alert after the baseline = %+v, want the new break only", alert)
			}
		default:
			t.Fatal("a break that started after the baseline did not alert")
		}
		select {
		case alert := <-alerts:
			t.Fatalf("a second alert after the baseline: %+v", alert)
		default:
		}
	})
	t.Run("enabled_on_a_continuous_cluster", func(t *testing.T) {
		s, alerts := issueAlertCaptureService(t)
		runIssueAlertCaptureCycle(t, s, crashingDeploymentSnapshot(time.Now().UTC(), "checkout"))
		select {
		case <-alerts:
		default:
			t.Fatal("alerts enabled on a continuous cluster missed their first break")
		}
	})
}

// The baseline of breaks that existed before alerting could see them closes
// only on a complete cycle. A first continuous cycle whose Deployments are
// still warming defers the break to its root, and one whose Pods are not
// listed yet sees no break at all: neither sends anything nor closes the
// baseline, so the break joins it on the first complete cycle instead of
// alerting then. Only that cycle records when alerts began to be evaluated.
func TestIssueAlertsBaselineClosesOnlyOnACompleteCycle(t *testing.T) {
	brokeAt := time.Now().UTC().Add(-time.Minute)
	cases := map[string]func(kubeindex.Snapshot) kubeindex.Snapshot{
		"deployments_warming": func(full kubeindex.Snapshot) kubeindex.Snapshot {
			out := kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{
				"Pod":        full.Kinds["Pod"],
				"ReplicaSet": full.Kinds["ReplicaSet"],
				"Deployment": {State: "warming", Error: "syncing"},
			}}
			for _, r := range full.Records {
				if r.Kind != "Deployment" {
					out.Records = append(out.Records, r)
				}
			}
			return out
		},
		"pods_not_listed": func(kubeindex.Snapshot) kubeindex.Snapshot {
			return kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{
				"ReplicaSet": {State: "warming", Error: "syncing"}, "Deployment": {State: "warming", Error: "syncing"},
			}}
		},
	}
	for name, first := range cases {
		t.Run(name, func(t *testing.T) {
			s, alerts := issueAlertCaptureService(t)
			provider, key := s.logSettingsStore()
			if err := breaklogs.UpdateSettings(provider, key, func(state *breaklogs.SettingsState) error {
				state.Settings.Alerts = breaklogs.Alerts{Enabled: true, Level: "warning", EnabledAt: time.Now().UTC().Add(-time.Hour), UpdatedBy: "actor"}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			evaluatedFrom := func() time.Time {
				state, err := breaklogs.LoadSettings(provider, key)
				if err != nil {
					t.Fatal(err)
				}
				return state.Settings.Alerts.EvaluatedFrom
			}
			full := crashingDeploymentSnapshot(brokeAt, "payments-worker", "crashloop")
			runIssueAlertCaptureCycle(t, s, first(full))
			if !evaluatedFrom().IsZero() {
				t.Fatal("an incomplete cycle recorded when alerts began to be evaluated")
			}
			runIssueAlertCaptureCycle(t, s, full)
			select {
			case alert := <-alerts:
				t.Fatalf("a break that existed before alerting alerted once the cycle completed: workload=%s rule=%s", alert.Workload, alert.Rule)
			default:
			}
			if evaluatedFrom().IsZero() {
				t.Fatal("the first complete cycle did not record when alerts began to be evaluated")
			}
			runIssueAlertCaptureCycle(t, s, crashingDeploymentSnapshot(brokeAt, "payments-worker", "crashloop", "oomkill"))
			select {
			case alert := <-alerts:
				if alert.Workload != "oomkill" {
					t.Fatalf("alert after the baseline = %s, want the new break only", alert.Workload)
				}
			default:
				t.Fatal("a break that started after the baseline closed did not alert")
			}
		})
	}
}

// enableAlertsBeforeContinuousCapture records alerts enabled an hour ago and
// never evaluated, so the first continuous cycles gather the baseline.
func enableAlertsBeforeContinuousCapture(t *testing.T, s *Service) func() time.Time {
	t.Helper()
	provider, key := s.logSettingsStore()
	if err := breaklogs.UpdateSettings(provider, key, func(state *breaklogs.SettingsState) error {
		state.Settings.Alerts = breaklogs.Alerts{Enabled: true, Level: "warning", EnabledAt: time.Now().UTC().Add(-time.Hour), UpdatedBy: "actor"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return func() time.Time {
		state, err := breaklogs.LoadSettings(provider, key)
		if err != nil {
			t.Fatal(err)
		}
		return state.Settings.Alerts.EvaluatedFrom
	}
}

// A captured kind the identity may not list, or lists only inside its
// namespaces, is a steady gap: waiting does not fill it. The baseline closes
// on the first cycle that is otherwise complete, so a break that starts later
// alerts, while the breaks that were already there stay quiet.
func TestIssueAlertsBaselineClosesWithASteadyListingGap(t *testing.T) {
	observed := time.Now().UTC().Add(-time.Minute)
	gaps := map[string]kubeindex.KindStatus{
		"Node":      {State: "error", Error: "forbidden", Partial: true},
		"Event":     {State: "error", Error: "forbidden", Partial: true},
		"ConfigMap": {State: "error", Error: "forbidden", Partial: true},
		"Secret":    {State: "error", Error: "forbidden", Partial: true},
		"Service":   {State: "ready", Error: "namespace_scope", Partial: true, ObservedAt: observed},
	}
	for kind, gap := range gaps {
		t.Run(kind+"/"+gap.Error, func(t *testing.T) {
			s, alerts := issueAlertCaptureService(t)
			evaluatedFrom := enableAlertsBeforeContinuousCapture(t, s)
			old := crashingDeploymentSnapshot(observed, "payments-worker")
			old.Kinds[kind] = gap
			for range 3 {
				runIssueAlertCaptureCycle(t, s, old)
			}
			select {
			case alert := <-alerts:
				t.Fatalf("a break that existed before alerting alerted: workload=%s", alert.Workload)
			default:
			}
			if evaluatedFrom().IsZero() {
				t.Fatalf("with %s steadily %s the baseline never closed", kind, gap.Error)
			}
			later := crashingDeploymentSnapshot(observed, "payments-worker")
			later.Records = append(later.Records, crashingDeploymentSnapshot(time.Now().UTC(), "checkout").Records...)
			later.Kinds[kind] = gap
			runIssueAlertCaptureCycle(t, s, later)
			select {
			case alert := <-alerts:
				if alert.Workload != "checkout" {
					t.Fatalf("alert after the baseline = %s, want the new break only", alert.Workload)
				}
			default:
				t.Fatalf("with %s steadily %s a break that started after the baseline did not alert", kind, gap.Error)
			}
		})
	}
}

// Continuous cycles that never complete close the baseline after 15 minutes
// on the breaks gathered so far, with one debug line and nothing at the
// default level; alerting never stays off for good.
func TestIssueAlertsBaselineClosesAfterItsBound(t *testing.T) {
	logs := captureLogLines(t, "debug")
	s, alerts := issueAlertCaptureService(t)
	evaluatedFrom := enableAlertsBeforeContinuousCapture(t, s)
	clock := newFakeClock()
	s.alertBaselineClock = clock.Now
	start := clock.Now()
	observed := time.Now().UTC().Add(-time.Minute)
	incomplete := func(names ...string) kubeindex.Snapshot {
		snapshot := crashingDeploymentSnapshot(observed, names...)
		// A listing that keeps stopping part way is not a steady gap.
		snapshot.Kinds["Node"] = kubeindex.KindStatus{State: "ready", Error: "incomplete_pages", Partial: true, ObservedAt: observed}
		return snapshot
	}
	for clock.Now().Sub(start) < alertBaselineBound {
		runIssueAlertCaptureCycle(t, s, incomplete("payments-worker"))
		if !evaluatedFrom().IsZero() {
			t.Fatalf("the baseline closed %s into incomplete cycles, before its bound", clock.Now().Sub(start))
		}
		clock.advance(time.Minute)
	}
	runIssueAlertCaptureCycle(t, s, incomplete("payments-worker"))
	select {
	case alert := <-alerts:
		t.Fatalf("a break gathered into the baseline alerted: workload=%s", alert.Workload)
	default:
	}
	if evaluatedFrom().IsZero() {
		t.Fatal("the baseline stayed open past its bound")
	}
	clock.advance(time.Minute)
	later := incomplete("payments-worker")
	later.Records = append(later.Records, crashingDeploymentSnapshot(time.Now().UTC(), "checkout").Records...)
	runIssueAlertCaptureCycle(t, s, later)
	select {
	case alert := <-alerts:
		if alert.Workload != "checkout" {
			t.Fatalf("alert after the bound = %s, want the new break only", alert.Workload)
		}
	default:
		t.Fatal("a break that started after the bound closed the baseline did not alert")
	}
	closed := 0
	for _, line := range logs.all() {
		if strings.Contains(line, "issue alert baseline closed") {
			closed++
		}
	}
	if closed != 1 {
		t.Fatalf("the bound wrote %d baseline lines, want one", closed)
	}
	if lines := visible(logs.all()); len(lines) != 0 {
		t.Fatalf("baselining wrote at the default level: %q", lines)
	}
}

// alertWorkload is one Deployment in alertWorkloadSnapshot: crash is a Pod in
// a crash loop that last terminated at at; unavailable is a Deployment whose
// Pod is running between restarts, not ready since at; healthy has no break.
type alertWorkload struct {
	name, state string
	at          time.Time
}

func alertWorkloadSnapshot(workloads ...alertWorkload) kubeindex.Snapshot {
	childAt := time.Now().UTC().Add(-time.Minute)
	snapshot := kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{
		"Pod":        {State: "ready", ObservedAt: childAt, CompletedAt: childAt.Add(time.Second)},
		"ReplicaSet": {State: "ready", ObservedAt: childAt.Add(2 * time.Second), CompletedAt: childAt.Add(3 * time.Second)},
		"Deployment": {State: "ready"},
	}}
	for _, w := range workloads {
		pod := kubeindex.Record{
			Kind: "Pod", UID: w.name + "-pod", Name: w.name + "-pod", Namespace: "shop", OwnerObservedAt: childAt.Add(time.Second), Phase: "Running", ReadyStatus: "True",
			Owners:     []kubeindex.OwnerRef{{Kind: "ReplicaSet", UID: w.name + "-replica", Name: w.name + "-replica", Controller: true, ControllerKnown: true}},
			Containers: []kubeindex.ContainerState{{Name: "app"}},
		}
		deployment := kubeindex.Record{Kind: "Deployment", UID: w.name, Name: w.name, Namespace: "shop", Replicas: 1, Available: 1, Summary: map[string]string{"available_replicas": "1"}}
		switch w.state {
		case "crash":
			pod.ReadyStatus = "False"
			pod.Containers = []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", TerminatedAt: w.at, TerminatedReason: "Error", ExitCode: 1, RestartCount: 3}}
			deployment.Available, deployment.Summary = 0, map[string]string{"available_replicas": "0"}
		case "unavailable":
			pod.ReadyStatus, pod.ReadyTransitionAt = "False", w.at
			pod.Containers = []kubeindex.ContainerState{{Name: "app", RestartCount: 3, StartedAt: w.at.Add(-time.Second)}}
			deployment.Available, deployment.Summary = 0, map[string]string{"available_replicas": "0"}
			deployment.AvailableStatus, deployment.AvailableTransitionAt = "False", w.at
		case "never_ready", "stalled":
			// A Pod that has never passed its readiness probe: the Deployment
			// is unavailable with no failure time until its progress deadline
			// passes at at.
			pod.ReadyStatus = "False"
			deployment.Available, deployment.Summary = 0, map[string]string{"available_replicas": "0"}
			if w.state == "stalled" {
				deployment.ProgressingStatus, deployment.ProgressingReason, deployment.ProgressingTransitionAt = "False", "ProgressDeadlineExceeded", w.at
			}
		}
		snapshot.Records = append(snapshot.Records, pod,
			kubeindex.Record{
				Kind: "ReplicaSet", UID: w.name + "-replica", Name: w.name + "-replica", Namespace: "shop", Replicas: 1, OwnerObservedAt: childAt.Add(3 * time.Second),
				Owners: []kubeindex.OwnerRef{{Kind: "Deployment", UID: w.name, Name: w.name, Controller: true, ControllerKnown: true}},
			},
			deployment,
		)
	}
	return snapshot
}

// bindAlertClusterUID gives the service the cluster UID its saved history is
// bound to, as a committed inventory generation does.
func bindAlertClusterUID(s *Service, uid string) {
	s.changes.mu.Lock()
	defer s.changes.mu.Unlock()
	s.changes.evidenceEnabled = true
	s.changes.inventories[s.indexScope()] = &inventoryCache{generation: inventoryGeneration{
		EvidenceScope: storage.EvidenceScope{OrgID: s.scope.OrgID, ClusterID: s.scope.ClusterID, ClusterUID: uid},
	}}
}

// issueAlertCaptureServiceOn is issueAlertCaptureService on a shared store,
// reading through the named credential.
func issueAlertCaptureServiceOn(t *testing.T, provider storage.Provider, credentialID string) (*Service, <-chan IssueAlert) {
	t.Helper()
	s := newTestService(t, "http://127.0.0.1:1", Scope{OrgID: "org", ClusterID: "cluster", CredentialID: credentialID})
	s.SetChangeStorage(provider)
	s.SetScrubber(breakLogScrubber{})
	t.Cleanup(s.StopCapture)
	if err := s.changeStore().ClaimLease("owner", time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	close(done)
	s.changes.captures[s.indexScope()] = &captureLoop{
		ctx: ctx, cancel: cancel, done: done, owner: "owner", owned: true,
		status: CaptureStatus{Mode: "continuous"},
		next:   map[string]time.Time{}, success: map[string]time.Time{}, gapFrom: map[string]time.Time{},
	}
	alerts := make(chan IssueAlert, 64)
	s.SetIssueAlertSink(func(_ context.Context, alert IssueAlert) (Outcome, error) {
		alerts <- alert
		return Outcome{NotificationOutcome: "sent"}, nil
	})
	return s, alerts
}

// drainAlerts returns the workloads the sink received since the last call.
func drainAlerts(alerts <-chan IssueAlert) map[string][]string {
	got := map[string][]string{}
	for {
		select {
		case alert := <-alerts:
			got[alert.Workload] = append(got[alert.Workload], alert.Rule)
		default:
			return got
		}
	}
}

// After an upgrade the earlier release's alert record, kept per configured
// cluster, does not stand in for this release's record, which is bound to the
// cluster UID: the earlier record may not cover what is broken now (its
// capture was rebuilding, or it never saw a break that started late). The
// first complete cycle is the baseline, and the earlier record stays exactly
// as it was for a replica of that release still running alongside.
func TestIssueAlertsAfterUpgradeTheFirstCompleteCycleIsTheBaseline(t *testing.T) {
	provider := storage.NewMemory()
	s, alerts := issueAlertCaptureServiceOn(t, provider, "reader")
	bindAlertClusterUID(s, "cluster-uid-1")
	enabledAt := time.Now().UTC().Add(-10 * time.Minute)
	settingsProvider, settingsKey := s.logSettingsStore()
	if err := breaklogs.UpdateSettings(settingsProvider, settingsKey, func(state *breaklogs.SettingsState) error {
		state.Settings.Alerts = breaklogs.Alerts{Enabled: true, Level: "warning", EnabledAt: enabledAt, UpdatedBy: "actor"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	earlier := fmt.Appendf(nil, `{"start":%q,"enabled_at":%q,"sent":3,"seen":{},"enriched":{},"suppressed":{},"rollup":false,"rollup_count":0,"rollup_severity":""}`,
		time.Now().UTC().Add(-2*time.Minute).Format(time.RFC3339Nano), enabledAt.Format(time.RFC3339Nano))
	if err := provider.WriteBlob(settingsKey+".alert-window", earlier); err != nil {
		t.Fatal(err)
	}
	brokeAt := time.Now().UTC().Add(-3 * time.Minute)
	runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"nodes-api", "crash", brokeAt}, alertWorkload{"crashloop", "crash", brokeAt}))
	if got := drainAlerts(alerts); len(got) != 0 {
		t.Fatalf("the first cycle after the upgrade alerted on workloads already broken: %v", got)
	}
	runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"nodes-api", "crash", brokeAt}, alertWorkload{"crashloop", "crash", time.Now().UTC()}, alertWorkload{"oomkill", "crash", time.Now().UTC()}))
	got := drainAlerts(alerts)
	if len(got) != 1 || len(got["oomkill"]) == 0 {
		t.Fatalf("alerts after the baseline = %v, want the new break only", got)
	}
	if kept, err := provider.ReadBlob(settingsKey + ".alert-window"); err != nil || !bytes.Equal(kept, earlier) {
		t.Fatalf("the earlier release's alert record changed: %s err=%v", kept, err)
	}
}

// A workload the baseline found broken stays quiet while it stays broken,
// even when it flips between issue types or its break time moves with every
// restart, or it was missing from the baseline as the type it shows later. It
// alerts again only after a complete cycle sees it healthy. A workload that
// breaks after the baseline keeps the usual rules: each issue type it shows
// reaches the sink.
func TestIssueAlertsBaselineHoldsAFlappingWorkload(t *testing.T) {
	s, alerts := issueAlertCaptureService(t)
	evaluatedFrom := enableAlertsBeforeContinuousCapture(t, s)
	at := func(ago time.Duration) time.Time { return time.Now().UTC().Add(-ago) }
	runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"crashloop", "crash", at(4 * time.Minute)}, alertWorkload{"payments-worker", "unavailable", at(4 * time.Minute)}))
	if evaluatedFrom().IsZero() {
		t.Fatal("the first complete cycle did not close the baseline")
	}
	flaps := [][]alertWorkload{
		{{"crashloop", "unavailable", at(3 * time.Minute)}, {"payments-worker", "crash", at(3 * time.Minute)}},
		{{"crashloop", "crash", at(2 * time.Minute)}, {"payments-worker", "unavailable", at(2 * time.Minute)}},
		{{"crashloop", "unavailable", at(time.Minute)}, {"payments-worker", "crash", at(time.Minute)}},
	}
	for i, cycle := range flaps {
		runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(cycle...))
		if got := drainAlerts(alerts); len(got) != 0 {
			t.Fatalf("flap %d alerted on a workload broken before the baseline: %v", i, got)
		}
	}
	runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"crashloop", "crash", at(30 * time.Second)}, alertWorkload{"payments-worker", "healthy", time.Time{}}, alertWorkload{"oomkill", "crash", at(30 * time.Second)}))
	if got := drainAlerts(alerts); len(got) != 1 || len(got["oomkill"]) == 0 {
		t.Fatalf("alerts after the flaps = %v, want the new break only", got)
	}
	runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"crashloop", "crash", at(30 * time.Second)}, alertWorkload{"payments-worker", "crash", at(10 * time.Second)}, alertWorkload{"oomkill", "unavailable", at(10 * time.Second)}))
	got := drainAlerts(alerts)
	if len(got["crashloop"]) != 0 {
		t.Fatalf("a workload still broken since before the baseline alerted: %v", got)
	}
	if len(got["payments-worker"]) == 0 {
		t.Fatalf("a workload that broke again after a healthy complete cycle did not alert: %v", got)
	}
	if rules := got["oomkill"]; len(rules) != 1 || rules[0] != "workload.unavailable" {
		t.Fatalf("a workload broken after the baseline that changed issue type reached the sink with %v, want workload.unavailable", rules)
	}
}

// The alert record is bound to the cluster UID, not to the credential that
// reads it. A record written through one principal is found after the
// principal changes on the same cluster: no new baseline, the workloads held
// stay held, and a new break alerts at once. The same configured cluster
// behind a different cluster UID has no record and starts a baseline.
func TestIssueAlertsRecordSurvivesAPrincipalChangeOnTheSameCluster(t *testing.T) {
	provider := storage.NewMemory()
	first, firstAlerts := issueAlertCaptureServiceOn(t, provider, "principal-a")
	bindAlertClusterUID(first, "cluster-uid-1")
	enableAlertsBeforeContinuousCapture(t, first)
	brokeAt := time.Now().UTC().Add(-3 * time.Minute)
	runIssueAlertCaptureCycle(t, first, alertWorkloadSnapshot(alertWorkload{"crashloop", "crash", brokeAt}))
	if got := drainAlerts(firstAlerts); len(got) != 0 {
		t.Fatalf("the baseline alerted: %v", got)
	}
	first.StopCapture()

	renewed, renewedAlerts := issueAlertCaptureServiceOn(t, provider, "principal-b")
	bindAlertClusterUID(renewed, "cluster-uid-1")
	runIssueAlertCaptureCycle(t, renewed, alertWorkloadSnapshot(alertWorkload{"crashloop", "unavailable", time.Now().UTC()}, alertWorkload{"checkout", "crash", time.Now().UTC()}))
	if got := drainAlerts(renewedAlerts); len(got) != 1 || len(got["checkout"]) == 0 {
		t.Fatalf("after the principal change alerts = %v, want the new break only", got)
	}
	renewed.StopCapture()

	other, otherAlerts := issueAlertCaptureServiceOn(t, provider, "principal-b")
	bindAlertClusterUID(other, "cluster-uid-2")
	runIssueAlertCaptureCycle(t, other, alertWorkloadSnapshot(alertWorkload{"crashloop", "crash", time.Now().UTC()}, alertWorkload{"checkout", "crash", time.Now().UTC()}))
	if got := drainAlerts(otherAlerts); len(got) != 0 {
		t.Fatalf("another cluster behind the same name alerted on its first cycle: %v", got)
	}
}

// A workload broken with no failure time yet is part of the baseline too.
// When its progress deadline passes after the baseline it shows a stalled
// rollout with a fresh time, and stays quiet: it was broken all along.
func TestIssueAlertsBaselineHoldsAWorkloadThatStallsLater(t *testing.T) {
	s, alerts := issueAlertCaptureService(t)
	enableAlertsBeforeContinuousCapture(t, s)
	runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"probe-api", "never_ready", time.Time{}}))
	runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"probe-api", "never_ready", time.Time{}}))
	runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"probe-api", "stalled", time.Now().UTC()}, alertWorkload{"oomkill", "crash", time.Now().UTC()}))
	if got := drainAlerts(alerts); len(got) != 1 || len(got["oomkill"]) == 0 {
		t.Fatalf("alerts after the progress deadline = %v, want the new break only", got)
	}
}

// keepsHistoryWithoutAClusterUID turns on saved history for a cluster that has
// not established its UID, as for an identity that cannot list Namespaces.
func keepsHistoryWithoutAClusterUID(t *testing.T, s *Service) {
	t.Helper()
	s.changes.mu.Lock()
	s.changes.evidenceEnabled = true
	s.changes.mu.Unlock()
	if s.evidenceStore() == nil {
		t.Fatal("the fixture store keeps no history")
	}
	if _, known, err := s.alertClusterUID(t.Context()); known || err != nil {
		t.Fatal("the fixture cluster already has a UID")
	}
}

// partlyListed lists Nodes only part way on every cycle, so no cycle is ever
// complete for the cluster as a whole.
func partlyListed(workloads ...alertWorkload) kubeindex.Snapshot {
	snapshot := alertWorkloadSnapshot(workloads...)
	snapshot.Kinds["Node"] = kubeindex.KindStatus{State: "ready", Error: "incomplete_pages", Partial: true, ObservedAt: time.Now().UTC()}
	return snapshot
}

// A cluster that keeps history but never establishes its UID still alerts:
// its record is the configured cluster's unscoped one.
func TestIssueAlertsWithoutAClusterUIDStillAlert(t *testing.T) {
	s, alerts := issueAlertCaptureService(t)
	keepsHistoryWithoutAClusterUID(t, s)
	for range 3 {
		runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"checkout", "crash", time.Now().UTC()}))
	}
	if got := drainAlerts(alerts); len(got["checkout"]) == 0 {
		t.Fatalf("a new break did not alert on a cluster without a UID: %v", got)
	}
	provider, settingsKey := s.logSettingsStore()
	if _, err := provider.ReadBlob(settingsKey + ".alert-window.unscoped"); err != nil {
		t.Fatalf("the unscoped alert record was not written: %v", err)
	}
}

// When the cluster UID arrives later, its record starts from the unscoped
// one: workloads held by the baseline stay held, breaks already alerted do
// not alert again, no new baseline swallows a new break, and the record is
// saved under the UID from then on.
func TestIssueAlertsCarryTheUnscopedRecordOverWhenTheClusterUIDArrives(t *testing.T) {
	s, alerts := issueAlertCaptureService(t)
	keepsHistoryWithoutAClusterUID(t, s)
	enableAlertsBeforeContinuousCapture(t, s)
	old := time.Now().UTC().Add(-time.Hour)
	runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"payments", "crash", old}))
	if got := drainAlerts(alerts); len(got) != 0 {
		t.Fatalf("the baseline alerted: %v", got)
	}
	checkoutAt := time.Now().UTC()
	runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"payments", "crash", old}, alertWorkload{"checkout", "crash", checkoutAt}))
	if got := drainAlerts(alerts); len(got) != 1 || len(got["checkout"]) == 0 {
		t.Fatalf("alerts without a UID = %v, want the new break only", got)
	}

	bindAlertClusterUID(s, "cluster-uid-1")
	runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"payments", "crash", time.Now().UTC()}, alertWorkload{"checkout", "crash", checkoutAt}, alertWorkload{"oomkill", "crash", time.Now().UTC()}))
	got := drainAlerts(alerts)
	if len(got["oomkill"]) == 0 {
		t.Fatalf("a new break once the UID arrived did not alert: %v", got)
	}
	if len(got["payments"]) != 0 {
		t.Fatalf("a workload held by the baseline alerted once the UID arrived: %v", got)
	}
	// The sink sees an open break on every cycle and folds it into its
	// episode; a break admitted before the UID arrived is not admitted again.
	provider, settingsKey := s.logSettingsStore()
	encoded, err := provider.ReadBlob(alertCheckpointKey(settingsKey, "cluster-uid-1"))
	if err != nil {
		t.Fatalf("the record was not saved under the cluster UID: %v", err)
	}
	var record issueAlertCheckpoint
	if err := json.Unmarshal(encoded, &record); err != nil {
		t.Fatal(err)
	}
	if record.Sent != 2 || len(record.Seen) != 2 || record.BaselineRoots["payments"] != "Deployment" {
		t.Fatalf("record under the UID sent=%d seen=%d held=%v, want the unscoped record carried over with one new admission", record.Sent, len(record.Seen), record.BaselineRoots)
	}
}

// On a cluster where some other kind never lists in full, a held workload is
// released once a cycle lists Pods and its own kind in full and sees it
// healthy, so a later break on it alerts. A held workload that no longer
// exists is dropped on the same terms, and one whose kind was listed only in
// part stays held.
func TestIssueAlertsHeldWorkloadReleasedWhenItsOwnKindIsListedInFull(t *testing.T) {
	s, alerts := issueAlertCaptureService(t)
	enableAlertsBeforeContinuousCapture(t, s)
	clock := newFakeClock()
	s.alertBaselineClock = clock.Now
	old := time.Now().UTC().Add(-time.Hour)
	for range 20 {
		runIssueAlertCaptureCycle(t, s, partlyListed(alertWorkload{"payments", "crash", old}, alertWorkload{"retired", "crash", old}, alertWorkload{"ledger", "crash", old}))
		clock.advance(time.Minute)
	}
	if got := drainAlerts(alerts); len(got) != 0 {
		t.Fatalf("the baseline alerted: %v", got)
	}
	held := func() map[string]string {
		s.changes.mu.Lock()
		defer s.changes.mu.Unlock()
		return maps.Clone(s.changes.issueAlerts[s.indexScope()].baselineRoots)
	}
	if roots := held(); len(roots) != 3 {
		t.Fatalf("held workloads after the baseline = %v, want three", roots)
	}

	// Deployments listed only in part: ledger is not seen and stays held.
	deploymentsPartial := partlyListed(alertWorkload{"payments", "healthy", time.Time{}})
	deploymentsPartial.Kinds["Deployment"] = kubeindex.KindStatus{State: "ready", Error: "incomplete_pages", Partial: true, ObservedAt: time.Now().UTC()}
	runIssueAlertCaptureCycle(t, s, deploymentsPartial)
	if roots := held(); roots["ledger"] == "" || roots["retired"] == "" {
		t.Fatalf("a cycle that listed Deployments in part released workloads: %v", roots)
	}

	runIssueAlertCaptureCycle(t, s, partlyListed(alertWorkload{"payments", "healthy", time.Time{}}, alertWorkload{"ledger", "crash", old}))
	roots := held()
	if _, ok := roots["payments"]; ok {
		t.Fatalf("a healthy workload stayed held: %v", roots)
	}
	if _, ok := roots["retired"]; ok {
		t.Fatalf("a workload that no longer exists stayed held: %v", roots)
	}
	if roots["ledger"] != "Deployment" {
		t.Fatalf("a workload still broken was released: %v", roots)
	}

	runIssueAlertCaptureCycle(t, s, partlyListed(alertWorkload{"payments", "crash", time.Now().UTC()}, alertWorkload{"ledger", "crash", time.Now().UTC()}))
	got := drainAlerts(alerts)
	if len(got["payments"]) == 0 {
		t.Fatalf("a workload that recovered and broke again did not alert: %v", got)
	}
	if len(got["ledger"]) != 0 {
		t.Fatalf("a workload broken all along alerted: %v", got)
	}
}

// The start of an open baseline is part of the alert record: after a restart
// the 15-minute bound counts from the first incomplete cycle, not from the
// first cycle of the new process.
func TestIssueAlertsBaselineBoundSurvivesARestart(t *testing.T) {
	provider := storage.NewMemory()
	clock := newFakeClock()
	first, firstAlerts := issueAlertCaptureServiceOn(t, provider, "reader")
	first.alertBaselineClock = clock.Now
	evaluatedFrom := enableAlertsBeforeContinuousCapture(t, first)
	old := time.Now().UTC().Add(-time.Hour)
	for range 10 {
		runIssueAlertCaptureCycle(t, first, partlyListed(alertWorkload{"payments", "crash", old}))
		clock.advance(time.Minute)
	}
	first.StopCapture()
	if got := drainAlerts(firstAlerts); len(got) != 0 || !evaluatedFrom().IsZero() {
		t.Fatalf("the baseline closed or alerted early: %v", got)
	}

	restarted, alerts := issueAlertCaptureServiceOn(t, provider, "reader")
	restarted.alertBaselineClock = clock.Now
	for range 6 {
		runIssueAlertCaptureCycle(t, restarted, partlyListed(alertWorkload{"payments", "crash", old}))
		clock.advance(time.Minute)
	}
	if evaluatedFrom().IsZero() {
		t.Fatal("after a restart the baseline bound started over")
	}
	runIssueAlertCaptureCycle(t, restarted, partlyListed(alertWorkload{"payments", "crash", old}, alertWorkload{"checkout", "crash", time.Now().UTC()}))
	if got := drainAlerts(alerts); len(got) != 1 || len(got["checkout"]) == 0 {
		t.Fatalf("alerts after the bound = %v, want the new break only", got)
	}
}

// Turning alerts off and on while a baseline is still open ends that
// baseline: alerts enabled anew start from their own time, so a break after
// that alerts at once.
func TestIssueAlertsReenableDuringABaselineEndsIt(t *testing.T) {
	s, alerts := issueAlertCaptureService(t)
	enableAlertsBeforeContinuousCapture(t, s)
	old := time.Now().UTC().Add(-time.Hour)
	runIssueAlertCaptureCycle(t, s, partlyListed(alertWorkload{"payments", "crash", old}))
	for _, enabled := range []bool{false, true} {
		time.Sleep(2 * time.Millisecond)
		if err := s.SaveIssueAlertSettings(t.Context(), enabled, "warning", "actor"); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(2 * time.Millisecond)
	runIssueAlertCaptureCycle(t, s, partlyListed(alertWorkload{"payments", "crash", old}, alertWorkload{"checkout", "crash", time.Now().UTC()}))
	got := drainAlerts(alerts)
	if len(got["checkout"]) == 0 {
		t.Fatalf("a break after alerts were enabled again went into the earlier baseline: %v", got)
	}
	if len(got["payments"]) != 0 {
		t.Fatalf("a break older than the new setting alerted: %v", got)
	}
}

// The cluster UID is text the API server reports. On file storage a UID that
// holds path separators must not steer where the alert record is written: the
// record stays inside the data directory under a digest of the UID, and no
// other blob (another cluster's settings) is touched.
func TestIssueAlertRecordForACraftedClusterUIDStaysInsideTheDataDirectory(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "data")
	provider, err := storage.NewFile(storage.FileOptions{DataDir: directory})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := issueAlertCaptureServiceOn(t, provider, "reader")
	settingsProvider, settingsKey := s.logSettingsStore()
	if err := breaklogs.UpdateSettings(settingsProvider, settingsKey, func(state *breaklogs.SettingsState) error {
		state.Settings.Alerts = breaklogs.Alerts{Enabled: true, Level: "warning", EnabledAt: time.Now().UTC().Add(-time.Hour), UpdatedBy: "actor"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	settingsBefore, err := provider.ReadBlob(settingsKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, uid := range []string{"x/../../../../ESCAPED/planted", "x/../" + settingsKey} {
		bindAlertClusterUID(s, uid)
		runIssueAlertCaptureCycle(t, s, alertWorkloadSnapshot(alertWorkload{"checkout", "crash", time.Now().UTC()}))
		key := alertCheckpointKey(settingsKey, uid)
		if strings.ContainsAny(strings.TrimPrefix(key, settingsKey), `/\`) || strings.Contains(key, "..") {
			t.Fatalf("alert record key %q carries the UID's path text", key)
		}
		if record, err := provider.ReadBlob(key); err != nil || len(record) == 0 {
			t.Fatalf("alert record for UID %q not found under its digest key: %v", uid, err)
		}
	}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && !strings.HasPrefix(path, directory+string(filepath.Separator)) {
			t.Errorf("the alert cycle wrote %s outside the data directory", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The cycle itself updates the settings (when alerts were evaluated
	// from), but the settings blob must never be replaced by an alert record.
	after, err := provider.ReadBlob(settingsKey)
	if err != nil {
		t.Fatal(err)
	}
	var shape map[string]json.RawMessage
	if err := json.Unmarshal(after, &shape); err != nil || shape["settings"] == nil || shape["sent"] != nil || shape["seen"] != nil {
		t.Fatalf("the settings blob was overwritten by an alert record: %s (before %s)", after, settingsBefore)
	}
}

// scopeReadFailingStore serves a committed history scope for the cluster and,
// while fail is set, answers every scope read with a store error, as a
// database that is briefly unreachable does.
type scopeReadFailingStore struct {
	storage.Provider
	storage.BlobCAS
	storage.EvidenceStore
	storage.KubernetesInventoryStore
	uid  string
	fail atomic.Bool
}

func (store *scopeReadFailingStore) FindEvidenceScope(_ context.Context, orgID, clusterID, _ string) (storage.EvidenceScope, error) {
	if store.fail.Load() {
		return storage.EvidenceScope{}, errors.New("dial tcp 127.0.0.1:5432: connection refused")
	}
	return storage.EvidenceScope{OrgID: orgID, ClusterID: clusterID, ClusterUID: store.uid}, nil
}

// A restart whose first cycles cannot read the history scope skips those
// cycles instead of running on the cluster's unscoped record: that record
// would admit again a break the UID record already admitted. The skipped
// cycles warn once, and the break admitted before the restart stays quiet
// once the store answers again, while a new break alerts.
func TestIssueAlertsSkipACycleWhoseHistoryScopeCannotBeRead(t *testing.T) {
	memory := storage.NewMemory()
	provider := &scopeReadFailingStore{Provider: memory, BlobCAS: memory.(storage.BlobCAS), EvidenceStore: memory.(storage.EvidenceStore), KubernetesInventoryStore: inventoryStoreOf(memory), uid: "uid-1"}
	keepHistory := func(s *Service) {
		s.changes.mu.Lock()
		s.changes.evidenceEnabled = true
		s.changes.mu.Unlock()
	}
	first, firstAlerts := issueAlertCaptureServiceOn(t, provider, "reader")
	keepHistory(first)
	if err := first.SaveIssueAlertSettings(t.Context(), true, "warning", "actor"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	at := time.Now().UTC()
	runIssueAlertCaptureCycle(t, first, alertWorkloadSnapshot(alertWorkload{"checkout", "crash", at}))
	if got := drainAlerts(firstAlerts); len(got) != 1 || len(got["checkout"]) == 0 {
		t.Fatalf("first process alerts = %v, want checkout", got)
	}
	first.StopCapture()

	lines := captureLogLines(t, "info")
	restarted, alerts := issueAlertCaptureServiceOn(t, provider, "reader")
	keepHistory(restarted)
	provider.fail.Store(true)
	ordersAt := time.Now().UTC()
	for range 2 {
		runIssueAlertCaptureCycle(t, restarted, alertWorkloadSnapshot(alertWorkload{"checkout", "crash", at}, alertWorkload{"orders", "crash", ordersAt}))
	}
	if got := drainAlerts(alerts); len(got) != 0 {
		t.Fatalf("a cycle with an unreadable history scope alerted: %v", got)
	}
	_, settingsKey := restarted.logSettingsStore()
	if raw, err := memory.ReadBlob(alertCheckpointKey(settingsKey, "")); err != nil || len(raw) != 0 {
		t.Fatalf("a cycle with an unreadable history scope wrote the unscoped record: %q %v", raw, err)
	}
	warnings := 0
	for _, line := range lines.all() {
		if strings.Contains(line, `cluster "cluster" issue alerts paused (storage unavailable)`) && strings.Contains(line, "check that the storage backend is reachable") {
			warnings++
		} else if strings.Contains(line, "issue alert") {
			t.Errorf("unexpected default-level line: %s", line)
		}
	}
	if warnings != 1 {
		t.Fatalf("store outage warnings = %d over two skipped cycles, want 1: %v", warnings, lines.all())
	}

	provider.fail.Store(false)
	runIssueAlertCaptureCycle(t, restarted, alertWorkloadSnapshot(alertWorkload{"checkout", "crash", at}, alertWorkload{"orders", "crash", ordersAt}))
	if got := drainAlerts(alerts); len(got["orders"]) == 0 {
		t.Fatalf("alerts once the store answers = %v, want the new break", got)
	}
	// Both breaks are admitted once, under the UID record: the break admitted
	// before the restart was not admitted again, and no unscoped record split
	// the storm budget.
	raw, err := memory.ReadBlob(alertCheckpointKey(settingsKey, "uid-1"))
	var record issueAlertCheckpoint
	if err != nil || json.Unmarshal(raw, &record) != nil || record.Sent != 2 || len(record.Seen) != 2 {
		t.Fatalf("UID record after recovery sent=%d seen=%d err=%v, want two admissions", record.Sent, len(record.Seen), err)
	}
	if raw, err := memory.ReadBlob(alertCheckpointKey(settingsKey, "")); err != nil || len(raw) != 0 {
		t.Fatalf("the unscoped record was written: %q %v", raw, err)
	}
}

// alertHistoryService is a service with saved history and issue alerts
// enabled an hour ago, whose alerts land in the returned slice.
func alertHistoryService(t *testing.T) (*Service, storage.EvidenceStore, storage.EvidenceScope, *[]IssueAlert) {
	t.Helper()
	s, store, scope := reviewHistoryService(t)
	ctx := t.Context()
	if err := s.SaveIssueAlertSettings(ctx, true, "warning", "actor"); err != nil {
		t.Fatal(err)
	}
	provider, key := s.logSettingsStore()
	enabledAt := time.Now().UTC().Add(-time.Hour)
	if err := breaklogs.UpdateSettingsContext(ctx, provider, key, func(state *breaklogs.SettingsState) error {
		state.Settings.Alerts.EnabledAt, state.Settings.Alerts.EvaluatedFrom = enabledAt, enabledAt
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.changeStore().ClaimLease("owner", time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	alerts := &[]IssueAlert{}
	s.SetIssueAlertSink(func(_ context.Context, a IssueAlert) (Outcome, error) {
		*alerts = append(*alerts, a)
		return Outcome{NotificationOutcome: "sent"}, nil
	})
	return s, store, scope, alerts
}

// saveBrokenIssues saves one capture holding a broken issue per rule on each
// root, all broken at at, after the capture expected (empty for the first).
func saveBrokenIssues(t *testing.T, store storage.EvidenceStore, scope storage.EvidenceScope, id, expected string, at time.Time, roots []ObjectRef, rules ...string) {
	t.Helper()
	batch := storage.EvidenceBatch{ID: id, Expected: expected, At: at, Epoch: "synthetic"}
	for _, root := range roots {
		for _, rule := range rules {
			raw, _ := json.Marshal(Issue{Root: root, Rule: rule, Broken: true, BrokeAt: &at, Severity: "warning"})
			batch.Issues = append(batch.Issues, storage.EvidenceIssue{AuthorizationKind: "Pod", Key: root.UID + "/" + rule, Namespace: root.Namespace, Kind: root.Kind, UID: root.UID, Rule: rule, LastSeen: at, Broken: true, Payload: raw})
		}
	}
	if err := store.CommitEvidence(t.Context(), scope, batch); err != nil {
		t.Fatal(err)
	}
}

func alertBreak(root ObjectRef, rule string, at time.Time) kubebreaks.Break {
	return kubebreaks.Break{Root: kref.Ref{Kind: root.Kind, Namespace: root.Namespace, Name: root.Name, UID: root.UID}, Rule: rule, Severity: "warning", BrokeAt: at, Count: 1, Of: 2}
}

func savedOccurrences(t *testing.T, s *Service, root ObjectRef, since time.Time) []Issue {
	t.Helper()
	saved, err := s.historicalIssues(t.Context(), IssueOptions{RootUID: root.UID, Namespace: root.Namespace, Since: since, Until: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return saved.Items
}

// alertLookupCountingStore counts the workloads whose saved occurrences are read.
type alertLookupCountingStore struct {
	storage.Provider
	storage.BlobCAS
	storage.EvidenceStore
	roots *atomic.Int32
}

// alertStoreWithCAS keeps the alert record's compare-and-swap on a wrapped
// history store.
type alertStoreWithCAS struct {
	storage.Provider
	storage.BlobCAS
	storage.EvidenceStore
}

func (store alertLookupCountingStore) QueryEvidence(ctx context.Context, scope storage.EvidenceScope, query storage.EvidenceQuery) (storage.EvidencePage, error) {
	if query.Type == "occurrence" && query.RootUID != "" {
		store.roots.Add(1)
	}
	return store.EvidenceStore.QueryEvidence(ctx, scope, query)
}

// A crash-looping Pod and its unavailable Deployment often break in the same
// second. The break time then matches two saved occurrences, so each alert
// must carry its own occurrence for the timeline to select it.
func TestIssueAlertsCarryTheAlertedOccurrenceWhenTwoIssuesBreakInTheSameSecond(t *testing.T) {
	s, store, scope, alerts := alertHistoryService(t)
	ctx := t.Context()
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	root := ObjectRef{Kind: "Deployment", Namespace: "shop", Name: "checkout", UID: "checkout-root"}
	rules := []string{"pod.crash_loop", "workload.unavailable"}
	saveBrokenIssues(t, store, scope, "capture:same-second", "", at, []ObjectRef{root}, rules...)
	saved := savedOccurrences(t, s, root, at.Add(-time.Minute))
	if len(saved) != 2 {
		t.Fatalf("saved occurrences=%d want 2", len(saved))
	}
	want := map[string]string{}
	for _, issue := range saved {
		want[issue.Rule] = issue.OccurrenceID
	}
	items := []kubebreaks.Break{}
	for _, rule := range rules {
		items = append(items, alertBreak(root, rule, at))
	}
	if err := s.emitIssueAlerts(ctx, items, "owner", time.Now().UTC(), &issueAlertWindow{}); err != nil {
		t.Fatal(err)
	}
	if len(*alerts) != 2 {
		t.Fatalf("alerts=%d want 2", len(*alerts))
	}
	byCenter, err := s.Issues(ctx, IssueOptions{Context: "persisted", RootUID: root.UID, Namespace: root.Namespace, Center: at})
	if err != nil || byCenter.SelectionStatus != "ambiguous" {
		t.Fatalf("the break time alone should match both issues: %v %q", err, byCenter.SelectionStatus)
	}
	for _, alert := range *alerts {
		if alert.OccurrenceID == "" || alert.OccurrenceID != want[alert.Rule] {
			t.Fatalf("alert %s carries occurrence %q, want %q", alert.Rule, alert.OccurrenceID, want[alert.Rule])
		}
		page, err := s.Issues(ctx, IssueOptions{Context: "persisted", RootUID: root.UID, Namespace: root.Namespace, Center: at, OccurrenceID: alert.OccurrenceID})
		if err != nil || page.SelectionStatus != "resolved" || page.SelectedOccurrence == nil || page.SelectedOccurrence.Rule != alert.Rule {
			t.Fatalf("alert %s link did not select its occurrence: %v %q", alert.Rule, err, page.SelectionStatus)
		}
	}
}

// Saved occurrences that cannot be read never hold an alert back: it is
// delivered with a link by break time alone.
func TestIssueAlertsLinkByBreakTimeWhenSavedOccurrencesCannotBeRead(t *testing.T) {
	for _, test := range []struct {
		name  string
		store func(storage.Provider, storage.EvidenceStore, *atomic.Int32) storage.Provider
	}{
		{name: "store-fails", store: func(p storage.Provider, e storage.EvidenceStore, reads *atomic.Int32) storage.Provider {
			return alertStoreWithCAS{p, p.(storage.BlobCAS), slowOccurrenceStore{Provider: p, EvidenceStore: e, cause: storage.ErrEvidenceNotReady, reads: reads}}
		}},
		{name: "store-too-slow", store: func(p storage.Provider, e storage.EvidenceStore, reads *atomic.Int32) storage.Provider {
			return alertStoreWithCAS{p, p.(storage.BlobCAS), waitingOccurrenceStore{Provider: p, EvidenceStore: e, reads: reads}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			previous := openOccurrenceLookupTimeout
			openOccurrenceLookupTimeout = 50 * time.Millisecond // testlint:allow the lookup's own bound is the behaviour under test; the store waits for it
			t.Cleanup(func() { openOccurrenceLookupTimeout = previous })
			s, store, scope, alerts := alertHistoryService(t)
			at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
			root := ObjectRef{Kind: "Deployment", Namespace: "shop", Name: "checkout", UID: "checkout-root"}
			saveBrokenIssues(t, store, scope, "capture:first", "", at, []ObjectRef{root}, "pod.crash_loop")
			reads := &atomic.Int32{}
			s.SetChangeStorage(test.store(s.usageProvider(), store, reads))
			if err := s.emitIssueAlerts(t.Context(), []kubebreaks.Break{alertBreak(root, "pod.crash_loop", at)}, "owner", time.Now().UTC(), &issueAlertWindow{}); err != nil {
				t.Fatalf("an unreadable history failed the alert run: %v", err)
			}
			if reads.Load() == 0 {
				t.Fatal("the lookup never reached the store")
			}
			if len(*alerts) != 1 || (*alerts)[0].OccurrenceID != "" {
				t.Fatalf("want one alert linked by break time, got %+v", *alerts)
			}
		})
	}
}

// A resolved occurrence is never the one an alert links to: a workload that
// breaks again links to its new open occurrence once it is saved.
func TestIssueAlertsLinkOnlyAnOpenOccurrence(t *testing.T) {
	s, store, scope, alerts := alertHistoryService(t)
	ctx := t.Context()
	first := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Second)
	root := ObjectRef{Kind: "Deployment", Namespace: "shop", Name: "checkout", UID: "checkout-root"}
	saveBrokenIssues(t, store, scope, "capture:first", "", first, []ObjectRef{root}, "pod.crash_loop")
	checkpoint, _ := store.EvidenceCheckpoint(ctx, scope)
	healed := first.Add(10 * time.Minute)
	if err := store.CommitEvidence(ctx, scope, storage.EvidenceBatch{ID: "capture:healed", Expected: checkpoint.ID, Generation: checkpoint.Generation, At: healed, CoveredThrough: healed, Epoch: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	saved := savedOccurrences(t, s, root, first.Add(-time.Minute))
	if len(saved) != 1 || saved[0].ClosedAt == nil {
		t.Fatalf("the first occurrence is not resolved: %+v", saved)
	}
	old := saved[0].OccurrenceID
	again := first.Add(20 * time.Minute)
	window := &issueAlertWindow{}
	if err := s.emitIssueAlerts(ctx, []kubebreaks.Break{alertBreak(root, "pod.crash_loop", again)}, "owner", time.Now().UTC(), window); err != nil {
		t.Fatal(err)
	}
	if len(*alerts) != 1 || (*alerts)[0].OccurrenceID != "" {
		t.Fatalf("an alert linked the resolved occurrence %s: %+v", old, *alerts)
	}
	checkpoint, _ = store.EvidenceCheckpoint(ctx, scope)
	saveBrokenIssues(t, store, scope, "capture:again", checkpoint.ID, again, []ObjectRef{root}, "pod.crash_loop")
	current := ""
	for _, issue := range savedOccurrences(t, s, root, first.Add(-time.Minute)) {
		if issue.ClosedAt == nil {
			current = issue.OccurrenceID
		}
	}
	if current == "" || current == old {
		t.Fatalf("the second break was not saved as a new occurrence: %q", current)
	}
	*alerts = nil
	if err := s.emitIssueAlerts(ctx, []kubebreaks.Break{alertBreak(root, "pod.crash_loop", again)}, "owner", time.Now().UTC(), window); err != nil {
		t.Fatal(err)
	}
	if len(*alerts) != 1 || (*alerts)[0].OccurrenceID != current {
		t.Fatalf("the repeated alert links %+v, want the new occurrence %s", *alerts, current)
	}
}

// The occurrence lookup reads only the workloads whose breaks can still go
// out as their own alert, and reads each found occurrence once: a storm of
// breaks costs at most one read per alert sent.
func TestIssueAlertOccurrenceLookupScalesWithAlertsSent(t *testing.T) {
	s, store, scope, alerts := alertHistoryService(t)
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	roots := []ObjectRef{}
	items := []kubebreaks.Break{}
	for i := range 14 {
		root := ObjectRef{Kind: "Deployment", Namespace: "shop", Name: fmt.Sprintf("api-%d", i), UID: fmt.Sprintf("api-%d-root", i)}
		roots = append(roots, root)
		items = append(items, alertBreak(root, "pod.crash_loop", at))
	}
	saveBrokenIssues(t, store, scope, "capture:storm", "", at, roots, "pod.crash_loop")
	read := &atomic.Int32{}
	s.SetChangeStorage(alertLookupCountingStore{Provider: s.usageProvider(), BlobCAS: s.usageProvider().(storage.BlobCAS), EvidenceStore: store, roots: read})
	window := &issueAlertWindow{}
	if err := s.emitIssueAlerts(t.Context(), items, "owner", time.Now().UTC(), window); err != nil {
		t.Fatal(err)
	}
	linked := 0
	for _, alert := range *alerts {
		if alert.RollupCount == 0 && alert.OccurrenceID != "" {
			linked++
		}
	}
	if linked != 10 || read.Load() != 10 {
		t.Fatalf("first cycle linked %d alerts after reading %d workloads; want 10 and 10", linked, read.Load())
	}
	read.Store(0)
	*alerts = nil
	if err := s.emitIssueAlerts(t.Context(), items, "owner", time.Now().UTC(), window); err != nil {
		t.Fatal(err)
	}
	if read.Load() != 0 {
		t.Fatalf("a repeated cycle read %d workloads again", read.Load())
	}
	for _, alert := range *alerts {
		if alert.RollupCount == 0 && alert.OccurrenceID == "" {
			t.Fatalf("a repeated alert lost its occurrence: %+v", alert)
		}
	}
}
