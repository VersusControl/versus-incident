package fakekube

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type shapeObject struct {
	Metadata struct {
		Name   string `json:"name"`
		Owners []struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int `json:"replicas"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		Failed     int    `json:"failed"`
		Containers []struct {
			State map[string]json.RawMessage `json:"state"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

func listShapes(t *testing.T, store *Store, resource, namespace string) []shapeObject {
	t.Helper()
	result, err := store.List(resource, namespace, url.Values{"limit": {"5000"}})
	if err != nil {
		t.Fatalf("list %s/%s: %v", namespace, resource, err)
	}
	objects := make([]shapeObject, 0, len(result.Items))
	for _, raw := range result.Items {
		var object shapeObject
		if err := json.Unmarshal(raw, &object); err != nil {
			t.Fatal(err)
		}
		objects = append(objects, object)
	}
	return objects
}

func TestWorkloadShapesSeedTheShapesTheyName(t *testing.T) {
	store := NewStore()
	if err := seedWorkloadShapes(store, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	for _, resource := range []string{"deployments", "replicasets", "statefulsets", "jobs", "cronjobs", "services"} {
		if got := listShapes(t, store, resource, "node-agents"); len(got) != 0 {
			t.Fatalf("node-agents holds %d %s, want only a DaemonSet", len(got), resource)
		}
	}
	if got := listShapes(t, store, "pods", "node-agents"); len(got) != ShapesDaemonSetPods {
		t.Fatalf("node-agents Pods = %d", len(got))
	}

	live, older := map[string]int{}, map[string]int{}
	for _, rs := range listShapes(t, store, "replicasets", "storefront") {
		owner := rs.Metadata.Owners[0].Name
		if *rs.Spec.Replicas > 0 {
			live[owner]++
		} else {
			older[owner]++
		}
	}
	if live["web"] != 1 || older["web"] != ShapesWebOldRevisions || live["checkout"] != 2 || older["checkout"] != 3 {
		t.Fatalf("ReplicaSets live=%v older=%v", live, older)
	}
	bare, missingOwner := 0, 0
	for _, pod := range listShapes(t, store, "pods", "storefront") {
		switch {
		case len(pod.Metadata.Owners) == 0:
			bare++
		case pod.Metadata.Owners[0].Name == "legacy-runner-5f6d7":
			missingOwner++
		}
	}
	if bare != 1 || missingOwner != 1 {
		t.Fatalf("bare=%d missing-owner=%d", bare, missingOwner)
	}

	bulk := listShapes(t, store, "pods", "bulk")
	broken := 0
	for index, pod := range bulk {
		if pod.Status.Phase == "Pending" || len(pod.Status.Containers) > 0 && pod.Status.Containers[0].State["waiting"] != nil {
			broken++
			if index < ShapesBulkBrokenFirst {
				t.Fatalf("broken Pod %s sorts before the healthy ones", pod.Metadata.Name)
			}
		}
	}
	if len(bulk) != ShapesBulkPods || broken != ShapesBulkBroken {
		t.Fatalf("bulk Pods=%d broken=%d", len(bulk), broken)
	}

	jobs := listShapes(t, store, "jobs", "batch-reports")
	failed := 0
	for _, job := range jobs {
		if job.Metadata.Owners[0].Kind != "CronJob" {
			t.Fatalf("job %s owner %+v", job.Metadata.Name, job.Metadata.Owners)
		}
		failed += job.Status.Failed
	}
	if len(jobs) != ShapesCronJobJobs || failed != len(ShapesFailedJobs) || len(listShapes(t, store, "pods", "batch-reports")) != ShapesCronJobJobs {
		t.Fatalf("jobs=%d failed=%d", len(jobs), failed)
	}

	settings := 0
	for _, resource := range []string{"deployments", "statefulsets"} {
		result, _ := store.List(resource, "storefront", url.Values{})
		for _, raw := range result.Items {
			if strings.Contains(string(raw), `"name":"`+shapesSettingsConfig+`"`) {
				settings++
			}
		}
	}
	if settings != 6 {
		t.Fatalf("%s used by %d workloads, want 6", shapesSettingsConfig, settings)
	}
}

func TestShapesJoinAScenarioAndForbiddenResourcesAnswer403(t *testing.T) {
	server, err := NewServer(Config{Scenario: "scale", Shapes: true, Faults: map[string]Fault{"pods": {StatusCode: http.StatusForbidden, Remaining: -1}}})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{
		"/api/v1/pods":                                 http.StatusForbidden,
		"/api/v1/namespaces/bulk/pods":                 http.StatusForbidden,
		"/apis/apps/v1/namespaces/bulk/deployments":    http.StatusOK,
		"/apis/batch/v1/namespaces/batch-reports/jobs": http.StatusOK,
	} {
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != want {
			t.Fatalf("%s = %d, want %d", path, recorder.Code, want)
		}
	}
}
