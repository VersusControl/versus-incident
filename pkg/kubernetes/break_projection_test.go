package kubernetes

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	kubebreaks "github.com/VersusControl/versus-incident/pkg/kubernetes/breaks"
	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubegraph "github.com/VersusControl/versus-incident/pkg/kubernetes/graph"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
)

func TestPodDetailsProjectOnlyValidAddressAndQoS(t *testing.T) {
	service := NewService(nil, Scope{}, 0)
	for _, test := range []struct{ ip, qos, wantIP, wantQoS string }{
		{"10.0.0.1", "Burstable", "10.0.0.1", "Burstable"},
		{"2001:db8::1", "Guaranteed", "2001:db8::1", "Guaranteed"},
		{"not-an-address-secret", "secret", "", ""},
		{"fe80::1%eth0", "BestEffort", "", "BestEffort"},
	} {
		summary := service.projectResource(ResourceDefinition{Kind: "Pod"}, map[string]any{"kind": "Pod", "metadata": map[string]any{"name": "api"}, "status": map[string]any{"podIP": test.ip, "qosClass": test.qos}}).Summary
		if summaryString(summary, "pod_ip") != test.wantIP || summaryString(summary, "qos_class") != test.wantQoS {
			t.Fatalf("unsafe Pod details: %+v", summary)
		}
	}
}

func TestRunningTimestampAndFullLogContainerCatalog(t *testing.T) {
	started := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	service := NewService(nil, Scope{}, 0)
	containers := []any{}
	statuses := []any{}
	for i := 0; i < 12; i++ {
		name := "app-" + strconv.Itoa(i)
		containers = append(containers, map[string]any{"name": name})
		statuses = append(statuses, map[string]any{"name": name, "state": map[string]any{"running": map[string]any{"startedAt": started.Format(time.RFC3339Nano)}}})
	}

	raw := map[string]any{"kind": "Pod", "metadata": map[string]any{"name": "api", "uid": "pod", "annotations": map[string]any{"kubectl.kubernetes.io/default-container": "app-10"}}, "spec": map[string]any{"containers": containers}, "status": map[string]any{"containerStatuses": statuses}}
	projected := service.projectResource(ResourceDefinition{Kind: "Pod"}, raw)
	record := indexRecord(projected)
	if len(record.Containers) != 8 || len(record.LogContainers) != 12 || record.MainContainer != "app-10" || !record.LogContainers[10].StartedAt.Equal(started) {
		t.Fatalf("log catalog or uptime lost: %+v", record)
	}
	encoded, _ := json.Marshal(projected.Summary["log_container_states"])
	var decoded any
	if json.Unmarshal(encoded, &decoded) != nil || len(indexedLogContainers(decoded)) != 12 || !indexedLogContainers(decoded)[10].StartedAt.Equal(started) {
		t.Fatal("timestamp lost in JSON round trip")
	}
}

func TestTerminatedIncarnationStartsSurviveProjectionAndPinning(t *testing.T) {
	start := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	end := start.Add(time.Second)
	for _, current := range []bool{false, true} {
		terminated := map[string]any{"startedAt": start.Format(time.RFC3339Nano), "finishedAt": end.Format(time.RFC3339Nano), "reason": "Error", "exitCode": float64(1)}
		state := map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}
		if current {
			state = map[string]any{"terminated": terminated}
		}
		items := projectCrashContainers(map[string]any{"containerStatuses": []any{map[string]any{"name": "app", "restartCount": float64(8), "state": state, "lastState": map[string]any{"terminated": terminated}}}})
		encoded, err := json.Marshal(items)
		if err != nil {
			t.Fatal(err)
		}
		var decoded any
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatal(err)
		}
		containers := indexedContainers(decoded)
		pods := verifiedBreakPods(kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{"Pod": {State: "ready"}}, Records: []kubeindex.Record{{Kind: "Pod", Namespace: "shop", Name: "api-0", UID: "pod", CreatedAt: start.Add(-time.Hour), Containers: containers}}})
		if len(pods) != 1 {
			t.Fatalf("missing pinned pod: %+v", pods)
		}
		for _, at := range []time.Time{start.Add(time.Millisecond), end.Add(500 * time.Millisecond)} {
			if _, _, ok := breaklogs.ResolveLinkedLine(pods, breaklogs.LinkedLine{At: at, Pod: "api-0", Container: "app"}); !ok {
				t.Fatalf("verified terminated incarnation rejected (current=%v) at %v: %+v", current, at, pods)
			}
		}
		for _, at := range []time.Time{start.Add(-time.Nanosecond), end.Add(time.Second)} {
			if _, _, ok := breaklogs.ResolveLinkedLine(pods, breaklogs.LinkedLine{At: at, Pod: "api-0", Container: "app"}); ok {
				t.Fatalf("unproven incarnation accepted (current=%v) at %v", current, at)
			}
		}
	}
}

func TestLinkedPinnedIncarnationFillsOnlyMatchingStatusBounds(t *testing.T) {
	start := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	end := start.Add(time.Second)
	for _, later := range []bool{false, true} {
		pinned := []breaklogs.ManifestPod{{Namespace: "shop", Name: "api-0", UID: "pod", CreatedAt: start.Add(-time.Hour), Containers: []breaklogs.ManifestContainer{{Name: "app", Restarts: 8, TerminationAt: end}}}}
		current := kubeindex.ContainerState{Name: "app", RestartCount: 8, PreviousStartedAt: start, TerminatedAt: end}
		if later {
			current.RestartCount++
			current.PreviousStartedAt = start.Add(time.Minute)
			current.TerminatedAt = end.Add(time.Minute)
		}
		pods := supplementLinkedPods(pinned, nil, []kubeindex.Record{{UID: "pod", Containers: []kubeindex.ContainerState{current}}}, nil, end.Add(time.Minute))
		_, _, ok := breaklogs.ResolveLinkedLine(pods, breaklogs.LinkedLine{At: start.Add(time.Millisecond), Pod: "api-0", Container: "app"})
		if ok == later {
			t.Fatalf("pinned incarnation enriched from wrong restart or matching bound omitted: later=%v pods=%+v", later, pods)
		}
	}
}

func TestEventSourceProjectionSafeFallbacks(t *testing.T) {
	service := NewService(nil, Scope{}, 0)
	for _, test := range []struct {
		source                                   map[string]any
		component, host, wantComponent, wantHost string
	}{
		{map[string]any{"component": "kubelet", "host": "node-1"}, "fallback", "fallback", "kubelet", "node-1"},
		{nil, "deployment-controller", "controller-1", "deployment-controller", "controller-1"},
		{nil, "kubernetes.io/kubelet", "node-1", "kubernetes.io/kubelet", "node-1"},
		{map[string]any{"component": "bad\ncomponent", "host": "bad/host"}, "ignored", "ignored", "", ""},
	} {
		summary := service.projectResource(ResourceDefinition{Kind: "Event"}, map[string]any{"kind": "Event", "metadata": map[string]any{"name": "event"}, "source": test.source, "reportingController": test.component, "reportingInstance": test.host}).Summary
		if summaryString(summary, "source_component") != test.wantComponent || summaryString(summary, "source_host") != test.wantHost {
			t.Fatalf("unsafe event source: %+v", summary)
		}
	}
}

func TestProjectedCreatedAtSurvivesSummaryLoss(t *testing.T) {
	created := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	projected := service.projectResource(ResourceDefinition{Kind: "Pod"}, map[string]any{"kind": "Pod", "metadata": map[string]any{"name": "api", "uid": "pod", "creationTimestamp": created.Format(time.RFC3339Nano)}})
	projected.Summary = nil
	encoded, err := json.Marshal(projected)
	if err != nil || json.Unmarshal(encoded, &projected) != nil {
		t.Fatal("projection round trip failed", err)
	}
	record := indexRecord(projected)
	if !record.CreatedAt.Equal(created) || !recordProjection(record).CreatedAt.Equal(created) {
		t.Fatalf("typed creation provenance lost: %+v", record)
	}
}

func TestNativeDeploymentOmittedZeroAvailability(t *testing.T) {
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	for _, test := range []struct {
		name   string
		status map[string]any
		broken bool
	}{
		{"native unavailable", map[string]any{"replicas": float64(1), "unavailableReplicas": float64(1), "conditions": []any{map[string]any{"type": "Available", "status": "False"}}}, true},
		{"absent status", nil, false},
		{"condition only", map[string]any{"conditions": []any{map[string]any{"type": "Available", "status": "False"}}}, false},
		{"counters only", map[string]any{"replicas": float64(1), "unavailableReplicas": float64(1)}, false},
		{"partial unavailable", map[string]any{"replicas": float64(2), "unavailableReplicas": float64(1), "conditions": []any{map[string]any{"type": "Available", "status": "False"}}}, false},
		{"inconsistent totals", map[string]any{"replicas": float64(1), "unavailableReplicas": float64(2), "conditions": []any{map[string]any{"type": "Available", "status": "False"}}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "api", "uid": "root"}, "spec": map[string]any{"replicas": float64(1)}, "status": test.status}
			projected := service.projectResource(ResourceDefinition{Kind: "Deployment"}, raw)
			record := indexRecord(projected)
			for _, view := range []ProjectedResource{projected, recordProjection(record)} {
				findings := classifyIssue(view)
				if (len(findings) == 1) != test.broken || test.broken && findings[0].rule != "workload.unavailable" {
					t.Fatalf("ordinary findings: %+v summary=%+v", findings, view.Summary)
				}
			}
			items := kubebreaks.Classify([]kubeindex.Record{record}, time.Now().UTC())
			if (len(items) == 1) != test.broken {
				t.Fatalf("broken roots: %+v record=%+v", items, record)
			}
			if test.broken && (items[0].Rule != "workload.unavailable" || items[0].Count != 1 || items[0].Of != 1 || record.Summary["unavailable_replicas"] != "1") {
				t.Fatalf("native availability lost: %+v record=%+v", items, record)
			}
		})
	}
}

func TestDeploymentStartingWithinProgressDeadlineIsNotBroken(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	at := func(offset time.Duration) string { return now.Add(offset).Format(time.RFC3339Nano) }
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	project := func(kind string, raw map[string]any) kubeindex.Record {
		raw["kind"] = kind
		projected := service.projectResource(ResourceDefinition{Kind: kind}, raw)
		encoded, _ := json.Marshal(projected)
		if err := json.Unmarshal(encoded, &projected); err != nil {
			t.Fatal(err)
		}
		return indexRecord(projected)
	}
	deployment := func(replicas, available float64, reason string) kubeindex.Record {
		progressing := map[string]any{"type": "Progressing", "status": "True", "reason": reason}
		if reason == "ProgressDeadlineExceeded" {
			progressing["status"] = "False"
		}
		status := map[string]any{"replicas": replicas, "updatedReplicas": replicas, "availableReplicas": available, "unavailableReplicas": replicas - available, "conditions": []any{map[string]any{"type": "Available", "status": "False", "reason": "MinimumReplicasUnavailable"}, progressing}}
		return project("Deployment", map[string]any{"apiVersion": "apps/v1", "metadata": map[string]any{"name": "app", "namespace": "ops", "uid": "root"}, "spec": map[string]any{"replicas": replicas}, "status": status})
	}
	replicaSet := project("ReplicaSet", map[string]any{"apiVersion": "apps/v1", "metadata": map[string]any{"name": "app-1", "namespace": "ops", "uid": "rs", "ownerReferences": []any{map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "app", "uid": "root", "controller": true}}}})
	pod := func(name string, ready bool, readyChangedAt time.Duration, container map[string]any) kubeindex.Record {
		readyStatus := "False"
		if ready {
			readyStatus = "True"
		}
		container["name"] = "app"
		container["ready"] = ready
		return project("Pod", map[string]any{"metadata": map[string]any{"name": name, "namespace": "ops", "uid": name, "creationTimestamp": at(-90 * time.Second), "ownerReferences": []any{map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "app-1", "uid": "rs", "controller": true}}}, "status": map[string]any{"phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": readyStatus, "lastTransitionTime": at(readyChangedAt)}}, "containerStatuses": []any{container}}})
	}
	running := func(startedAt time.Duration, restarts float64) map[string]any {
		return map[string]any{"restartCount": restarts, "state": map[string]any{"running": map[string]any{"startedAt": at(startedAt)}}}
	}
	healthy := pod("app-ok", true, -60*time.Second, running(-80*time.Second, 0))
	crashed := func(name string) kubeindex.Record {
		container := running(-10*time.Second, 4)
		container["lastState"] = map[string]any{"terminated": map[string]any{"reason": "Error", "exitCode": float64(1), "startedAt": at(-40 * time.Second), "finishedAt": at(-15 * time.Second)}}
		return pod(name, false, -15*time.Second, container)
	}
	for _, test := range []struct {
		name     string
		records  []kubeindex.Record
		wantRule string
	}{
		{"first start before readiness", []kubeindex.Record{deployment(1, 0, "NewReplicaSetCreated"), replicaSet, pod("app-new", false, -20*time.Second, running(-18*time.Second, 0))}, ""},
		{"first start creating container", []kubeindex.Record{deployment(1, 0, "ReplicaSetUpdated"), replicaSet, pod("app-new", false, -5*time.Second, map[string]any{"restartCount": float64(0), "state": map[string]any{"waiting": map[string]any{"reason": "ContainerCreating"}}})}, ""},
		{"first start without pods listed", []kubeindex.Record{deployment(1, 0, "FoundNewReplicaSet")}, ""},
		{"crash loop between restarts", []kubeindex.Record{deployment(3, 1, "ReplicaSetUpdated"), replicaSet, healthy, crashed("app-a"), crashed("app-b")}, "workload.unavailable"},
		{"readiness flap", []kubeindex.Record{deployment(1, 0, "ReplicaSetUpdated"), replicaSet, pod("app-flap", false, -10*time.Second, running(-80*time.Second, 0))}, "workload.unavailable"},
		{"rollout complete then pods lost", []kubeindex.Record{deployment(1, 0, "NewReplicaSetAvailable")}, "workload.unavailable"},
		{"progress deadline exceeded", []kubeindex.Record{deployment(1, 0, "ProgressDeadlineExceeded")}, "workload.rollout_stalled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			items := kubebreaks.Classify(test.records, now)
			if test.wantRule == "" {
				if len(items) != 0 {
					t.Fatalf("starting rollout reported broken: %+v", items)
				}
				return
			}
			if len(items) != 1 || items[0].Root.UID != "root" || items[0].Rule != test.wantRule {
				t.Fatalf("broken roots = %+v, want one %s on the Deployment", items, test.wantRule)
			}
		})
	}
}

func TestNativeFailedJobPodCurrentTerminationBeforeReady(t *testing.T) {
	now := time.Date(2026, 10, 16, 8, 3, 0, 0, time.UTC)
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	for _, current := range []bool{false, true} {
		for _, phase := range []string{"Failed", "Running"} {
			for _, finished := range []time.Time{now.Add(-43 * time.Second), {}, now.Add(time.Second), now.Add(-25 * time.Hour)} {
				state := map[string]any{"terminated": map[string]any{"reason": "Error", "exitCode": float64(1), "finishedAt": finished.Format(time.RFC3339Nano)}}
				container := map[string]any{"name": "app", "state": map[string]any{}, "lastState": state}
				if current {
					container["state"], container["lastState"] = state, map[string]any{}
				}
				raw := map[string]any{"kind": "Pod", "metadata": map[string]any{"name": "job-pod", "uid": "pod", "ownerReferences": []any{map[string]any{"kind": "Job", "name": "job", "uid": "job", "controller": true}}}, "status": map[string]any{"phase": phase, "conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "PodFailed", "lastTransitionTime": now.Add(-42 * time.Second).Format(time.RFC3339Nano)}}, "containerStatuses": []any{container}}}
				projected := service.projectResource(ResourceDefinition{Kind: "Pod"}, raw)
				encoded, _ := json.Marshal(projected)
				if err := json.Unmarshal(encoded, &projected); err != nil {
					t.Fatal(err)
				}
				record := indexRecord(projected)
				job := kubeindex.Record{Kind: "Job", UID: "job", Summary: map[string]string{"job_failed_status": "True", "job_failed_reason": "BackoffLimitExceeded"}}
				items := kubebreaks.Classify([]kubeindex.Record{job, record}, now)
				want := current && phase == "Failed" && finished.Equal(now.Add(-43*time.Second))
				if len(items) != 1 || (len(items[0].Evidence.Terminations) == 1) != want {
					t.Fatalf("current=%v phase=%s finished=%v: %+v", current, phase, finished, items)
				}
				if want && (items[0].Rule != "pod.failed" || items[0].Evidence.Terminations[0].ExitCode != 1 || !items[0].BrokeAt.Equal(finished)) {
					t.Fatalf("terminal exit lost: %+v", items[0])
				}
			}
		}
	}
}

func TestProjectPodBreakFieldsNoMessages(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	raw := map[string]any{"kind": "Pod", "metadata": map[string]any{"name": "api", "uid": "pod"}, "status": map[string]any{
		"conditions":        []any{map[string]any{"type": "Ready", "status": "False", "lastTransitionTime": at.Format(time.RFC3339), "message": "CANARY_CONDITION"}},
		"containerStatuses": []any{map[string]any{"name": "app", "restartCount": float64(2), "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff", "message": "CANARY_WAIT"}}, "lastState": map[string]any{"terminated": map[string]any{"reason": "OOMKilled", "exitCode": float64(137), "finishedAt": at.Format(time.RFC3339), "message": "CANARY_EXIT"}}}},
	}}
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	projected := service.projectResource(ResourceDefinition{Kind: "Pod"}, raw)
	record := indexRecord(projected)
	if len(record.Containers) != 1 || record.Containers[0].WaitingReason != "CrashLoopBackOff" || record.Containers[0].ExitCode != 137 || !record.ReadyTransitionAt.Equal(at) {
		t.Fatalf("evidence lost: %+v", record)
	}
	encoded, _ := json.Marshal([]any{projected, record})
	if strings.Contains(string(encoded), "CANARY") {
		t.Fatal("status message escaped projection")
	}
	if safeBreakReason("Error output") != "" || safeBreakReason("OOMKilled") != "OOMKilled" {
		t.Fatal("reason allowlist")
	}
}

func TestProjectCrashEvidenceRoundTrip(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	summary := map[string]any{}
	conditions := []any{}
	for _, kind := range []string{"PodScheduled", "DisruptionTarget", "Failed", "Ready"} {
		conditions = append(conditions, map[string]any{"type": kind, "status": "True", "reason": "Evicted", "lastTransitionTime": at.Format(time.RFC3339), "message": "CANARY_CONDITION"})
	}
	projectBreakSummary("Pod", nil, map[string]any{"reason": "OutOfnvidia.com/gpu", "message": "CANARY_STATUS", "conditions": conditions,
		"initContainerStatuses": []any{map[string]any{"name": "init", "restartCount": float64(9), "state": map[string]any{"terminated": map[string]any{"reason": "Error", "exitCode": float64(137), "signal": float64(9), "finishedAt": at.Format(time.RFC3339), "message": "CANARY_EXIT"}}}},
	}, summary)
	encoded, _ := json.Marshal(summary)
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	record := indexRecord(ProjectedResource{Kind: "Pod", Name: "pod", UID: "pod", Summary: decoded})
	if record.Summary["pod_reason"] != "OutOfResource" || record.Summary["scheduled_reason"] != "Evicted" || record.Summary["disruption_transition_at"] != at.Format(time.RFC3339) || record.Summary["ready_reason"] != "Evicted" || record.Summary["job_failed_reason"] != "" || len(record.Containers) != 1 || !record.Containers[0].Init || record.Containers[0].Signal != 9 || record.Containers[0].RestartCount != 9 {
		t.Fatalf("round trip lost evidence: %+v", record)
	}
	if strings.Contains(string(encoded), "CANARY") {
		t.Fatal("message leaked")
	}
	job := map[string]any{}
	projectBreakSummary("Job", nil, map[string]any{"conditions": conditions}, job)
	if indexed, _ := safeIndexedSummary(job); indexed["job_failed_reason"] != "Evicted" {
		t.Fatal("job condition lost")
	}
	if podStatusReason("OutOf secret value") != "" {
		t.Fatal("unsafe admission reason")
	}
}

func TestProjectCrashJournalAllStatuses(t *testing.T) {
	statuses := []any{}
	for position := range 25 {
		statuses = append(statuses, map[string]any{"name": "app-" + strconv.Itoa(position), "restartCount": float64(position), "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff", "message": "CANARY_WAIT"}}, "lastState": map[string]any{"terminated": map[string]any{"reason": "Error", "exitCode": float64(1), "message": "CANARY_EXIT"}}})
	}
	items := projectCrashContainers(map[string]any{"containerStatuses": statuses, "initContainerStatuses": statuses})
	if len(items) != 50 || items[24].Init || !items[25].Init || items[49].RestartCount != 24 {
		t.Fatalf("statuses lost: %+v", items)
	}
	encoded, err := json.Marshal(items)
	if err != nil || strings.Contains(string(encoded), "CANARY") {
		t.Fatalf("unsafe projection: %s %v", encoded, err)
	}
}

func TestProjectCrashEvidenceContainerBudget(t *testing.T) {
	statuses := []any{}
	for position := range 9 {
		statuses = append(statuses, map[string]any{"name": "app-" + strconv.Itoa(position), "state": map[string]any{"waiting": map[string]any{"reason": "ContainerCreating", "message": "CANARY_WAIT"}}})
	}
	summary := map[string]any{}
	projectBreakSummary("Pod", nil, map[string]any{"containerStatuses": statuses, "initContainerStatuses": []any{map[string]any{"name": "setup", "state": map[string]any{"waiting": map[string]any{"reason": "CreateContainerConfigError", "message": "CANARY_CONFIG"}}}}}, summary)
	record := indexRecord(ProjectedResource{Kind: "Pod", Name: "pod", UID: "pod", Summary: summary})
	if record.Summary["break_evidence_partial"] != "true" || len(record.Containers) != 8 || !record.Containers[0].Init || record.Containers[0].WaitingReason != "CreateContainerConfigError" {
		t.Fatalf("failure lost to cap: %+v", record)
	}
	for _, reason := range []string{"OutOfnvidia.com/gpu", "OutOfCustom"} {
		if podStatusReason(reason) != "OutOfResource" {
			t.Fatal("unbounded admission vocabulary")
		}
	}
}

func TestReferenceOmissionPreventsCompleteCorrelation(t *testing.T) {
	for _, count := range []int{33, 129} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			var sources []any
			for position := range count {
				sources = append(sources, map[string]any{"configMapRef": map[string]any{"name": "cfg-" + strconv.Itoa(1000+position)}})
			}
			service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
			projected := service.projectResource(ResourceDefinition{Kind: "Pod"}, map[string]any{"kind": "Pod", "metadata": map[string]any{"name": "api", "uid": "root", "namespace": "shop"}, "spec": map[string]any{"containers": []any{map[string]any{"name": "app", "envFrom": sources}}}})
			record := indexRecord(projected)
			if record.Summary["references_partial"] != "true" || len(record.References["config_maps"]) != 32 {
				t.Fatal("reference overflow silently disappeared")
			}
			now := time.Now().UTC()
			records := []kubeindex.Record{record}
			for _, name := range record.References["config_maps"] {
				records = append(records, kubeindex.Record{Kind: "ConfigMap", UID: name, Name: name, Namespace: "shop"})
			}
			history := kubechanges.Page{Coverage: map[string]kubechanges.Gap{}, Items: []kubechanges.Change{{UID: "omitted", Kind: "ConfigMap", Name: "cfg-" + strconv.Itoa(1000+count-1), Type: kubechanges.ConfigChanged, At: now.Add(-time.Minute)}}}
			for _, kind := range []string{"Pod", "Event", "ConfigMap", "HorizontalPodAutoscaler"} {
				history.Coverage[kind] = kubechanges.Gap{From: now.Add(-time.Hour), To: now.Add(time.Hour)}
			}
			graph := kubegraph.Build(kubeindex.Snapshot{Records: records}, 500)
			result := kubebreaks.Correlate(kubebreaks.Break{Root: kubebreaks.Ref(record), BrokeAt: now}, records, graph, history, false)
			if result.History == "complete" || !result.Partial || graph.Omitted["references"] == 0 {
				t.Fatal("omitted reference certified complete no-change history")
			}
		})
	}
	projected := enforceProjectionSize(ProjectedResource{Kind: "Pod", Name: "api", Summary: map[string]any{"config_maps": []string{"cfg"}, "z-large": strings.Repeat("x", maxProjectionBytes)}})
	if indexRecord(projected).Summary["references_partial"] != "true" {
		t.Fatal("byte-limit summary omission lost linkage uncertainty")
	}
}

func TestReferenceChangesCompareBeyondDisplayPrefix(t *testing.T) {
	old := kubeindex.Record{Kind: "Pod", UID: "pod", Name: "api", ReferencesVersion: kubeindex.ReferencesProjection, References: map[string][]string{"config_maps": {}}}
	for position := range 10 {
		old.References["config_maps"] = append(old.References["config_maps"], "a"+strconv.Itoa(position)+strings.Repeat("x", 120))
	}
	old.SetReferences(kubeindex.CanonicalReferenceSet(old.References))
	updated := old
	updated.References = map[string][]string{"config_maps": append(append([]string(nil), old.References["config_maps"]...), "z-new")}
	updated.SetReferences(kubeindex.CanonicalReferenceSet(updated.References))
	items := kubechanges.DetectAll("cluster", kubeindex.Delta{Old: &old, New: &updated}, time.Now().UTC())
	for _, item := range items {
		if item.Type == kubechanges.ConfigRefChanged && item.FieldsTruncated && len(item.Fields[0].From) <= 1024 && len(item.Fields[0].To) <= 1024 {
			return
		}
	}
	t.Fatal("different bounded reference sets with identical display prefix compared equal")
}

// largeDeployment is a Deployment whose ConfigMap names outgrow what one index
// record holds, plus a status large enough to move where the record is cut.
func largeDeployment(configMaps []string, conditions int) map[string]any {
	var sources []any
	for _, name := range configMaps {
		sources = append(sources, map[string]any{"configMapRef": map[string]any{"name": name}})
	}
	var statusConditions []any
	for position := range conditions {
		statusConditions = append(statusConditions, map[string]any{"type": "Extra" + strconv.Itoa(position), "status": "True", "reason": strings.Repeat("r", 60)})
	}
	return map[string]any{"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "accounts", "namespace": "vault", "uid": "root", "generation": float64(7), "resourceVersion": "100"},
		"spec":     map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "app", "envFrom": sources}}}}},
		"status":   map[string]any{"conditions": statusConditions},
	}
}

func largeConfigMapNames(count, padding int) []string {
	names := make([]string, 0, count)
	for position := range count {
		names = append(names, "accounts-settings-"+strconv.Itoa(1000+position)+"-"+strings.Repeat("c", padding))
	}
	return names
}

func referenceChanges(old, updated kubeindex.Record) []kubechanges.Change {
	var found []kubechanges.Change
	for _, change := range kubechanges.DetectAll("cluster", kubeindex.Delta{Old: &old, New: &updated}, time.Now().UTC()) {
		if change.Type == kubechanges.ConfigRefChanged {
			found = append(found, change)
		}
	}
	return found
}

func changeField(change kubechanges.Change, path string) (kubechanges.FieldChange, bool) {
	for _, field := range change.Fields {
		if field.Path == path {
			return field, true
		}
	}
	return kubechanges.FieldChange{}, false
}

// A Deployment with more ConfigMaps than its index record can hold gains one
// that sorts into the middle of the list, where the trimmed record no longer
// keeps names. Exactly one reference change is recorded, naming it.
func TestAddedReferenceOnTrimmedObjectIsOneNamedChange(t *testing.T) {
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	definition := ResourceDefinition{ID: "apps~v1~deployments", Kind: "Deployment"}
	names := largeConfigMapNames(48, 16)
	before := service.projectIndexRecord(definition, largeDeployment(names, 0))
	if before.Summary["references_partial"] != "true" || len(before.References["config_maps"]) >= len(names) {
		t.Fatalf("the fixture must be trimmed to exercise the bound: kept %d of %d", len(before.References["config_maps"]), len(names))
	}
	added := "accounts-settings-1040-added"
	after := service.projectIndexRecord(definition, largeDeployment(append(append([]string(nil), names...), added), 0))
	found := referenceChanges(before, after)
	if len(found) != 1 {
		t.Fatalf("reference changes = %+v, want exactly one", found)
	}
	field, ok := changeField(found[0], "references.added")
	if !ok || field.To != "config_maps/"+added {
		t.Fatalf("added field = %+v, want config_maps/%s", found[0].Fields, added)
	}
	if _, removed := changeField(found[0], "references.removed"); removed {
		t.Fatalf("an addition also reported a removal: %+v", found[0].Fields)
	}
	if found := referenceChanges(after, before); len(found) != 1 {
		t.Fatalf("removing the reference again = %+v, want one change", found)
	} else if field, ok := changeField(found[0], "references.removed"); !ok || field.From != "config_maps/"+added {
		t.Fatalf("removed field = %+v, want config_maps/%s", found[0].Fields, added)
	}
}

// The same large Deployment listed with its ConfigMaps in another order, and
// with a status that cuts its record at a different place, is not a change.
func TestReorderedReferencesOnTrimmedObjectAreNoChange(t *testing.T) {
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	definition := ResourceDefinition{ID: "apps~v1~deployments", Kind: "Deployment"}
	names := largeConfigMapNames(48, 16)
	reversed := make([]string, 0, len(names))
	for position := len(names) - 1; position >= 0; position-- {
		reversed = append(reversed, names[position])
	}
	before := service.projectIndexRecord(definition, largeDeployment(names, 0))
	after := service.projectIndexRecord(definition, largeDeployment(reversed, 12))
	if found := referenceChanges(before, after); len(found) != 0 {
		t.Fatalf("reordered references were recorded as a change: %+v", found)
	}
}

// A record stored by a build before the reference digest holds whatever part
// of its references it kept. The first record of the current build is the
// baseline, even though its references differ, and a change after it counts.
func TestReferencesStoredBeforeTheDigestAreABaseline(t *testing.T) {
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	definition := ResourceDefinition{ID: "apps~v1~deployments", Kind: "Deployment"}
	names := largeConfigMapNames(48, 16)
	var stored kubeindex.Record
	if err := json.Unmarshal([]byte(`{"UID":"root","Kind":"Deployment","Namespace":"vault","Name":"accounts","ReferencesVersion":1,"References":{"config_maps":["accounts-settings-1000"]},"Summary":{"references_partial":"true"}}`), &stored); err != nil {
		t.Fatal(err)
	}
	current := service.projectIndexRecord(definition, largeDeployment(names, 0))
	if found := referenceChanges(stored, current); len(found) != 0 {
		t.Fatalf("the first record after the upgrade recorded a reference change: %+v", found)
	}
	next := service.projectIndexRecord(definition, largeDeployment(names[1:], 0))
	if found := referenceChanges(current, next); len(found) != 1 {
		t.Fatalf("a removal after the baseline = %+v, want one change", found)
	}
}

// Every record kind is stored as its JSON encoding by the memory, file and
// Postgres inventory stores alike, so the digest and the full list must
// survive that encoding and still compare exactly.
func TestReferenceDigestSurvivesStoredEncoding(t *testing.T) {
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	definition := ResourceDefinition{ID: "apps~v1~deployments", Kind: "Deployment"}
	record := service.projectIndexRecord(definition, largeDeployment(largeConfigMapNames(48, 16), 0))
	if record.ReferencesDigest == "" || len(record.ReferenceSet) != 48 || !kubeindex.RecordFits(record) {
		t.Fatalf("trimmed record kept digest=%q set=%d fits=%v", record.ReferencesDigest, len(record.ReferenceSet), kubeindex.RecordFits(record))
	}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var decoded kubeindex.Record
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if names, complete := decoded.FullReferences(); !complete || len(names) != 48 {
		t.Fatalf("decoded full references = %d complete=%v", len(names), complete)
	}
	if found := referenceChanges(decoded, record); len(found) != 0 {
		t.Fatalf("a stored record compared with its live copy changed: %+v", found)
	}
}

// A reference list longer than a record can keep beside itself still records
// a real change, marked as not naming everything, and never a false one.
func TestReferenceListBeyondTheBoundStillRecordsOnlyRealChanges(t *testing.T) {
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	definition := ResourceDefinition{ID: "apps~v1~deployments", Kind: "Deployment"}
	names := largeConfigMapNames(128, 200)
	before := service.projectIndexRecord(definition, largeDeployment(names, 0))
	if !before.ReferenceSetPartial || !kubeindex.RecordFits(before) {
		t.Fatalf("the fixture must exceed the kept-list bound: partial=%v fits=%v", before.ReferenceSetPartial, kubeindex.RecordFits(before))
	}
	if found := referenceChanges(before, service.projectIndexRecord(definition, largeDeployment(names, 12))); len(found) != 0 {
		t.Fatalf("an unchanged list beyond the bound was recorded as a change: %+v", found)
	}
	changed := append(append([]string(nil), names[:127]...), "zz-replaced")
	found := referenceChanges(before, service.projectIndexRecord(definition, largeDeployment(changed, 0)))
	if len(found) != 1 || !found[0].FieldsTruncated {
		t.Fatalf("a change beyond the bound = %+v, want one change marked as not naming everything", found)
	}
}

// A reference name with surrounding spaces names no object, and the index
// cannot hold it. It is dropped, so the workload still enters the index
// with the names it can keep.
func TestReferenceNameWithSpacesNeverKeepsTheWorkloadOutOfTheIndex(t *testing.T) {
	service := NewService(nil, Scope{ClusterID: "cluster"}, 0)
	for _, name := range []string{" lead", "trail ", " both "} {
		raw := map[string]any{"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": map[string]any{"name": "accounts", "namespace": "vault", "uid": "root"},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "app"}},
				"volumes":    []any{map[string]any{"name": "a", "secret": map[string]any{"secretName": name}}, map[string]any{"name": "b", "secret": map[string]any{"secretName": "kept"}}},
			}}}}
		record := service.projectIndexRecord(ResourceDefinition{ID: "apps~v1~deployments", Kind: "Deployment"}, raw)
		if !kubeindex.RecordFits(record) {
			t.Fatalf("secretName %q left the workload out of the index: %+v", name, record.References)
		}
		if got := record.References["secrets"]; len(got) != 1 || got[0] != "kept" {
			t.Fatalf("secretName %q kept secrets %q, want only kept", name, got)
		}
	}
}
