package kubernetes

import (
	"maps"
	"strings"
	"testing"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
)

// The owner filter matches the owner's kind as well as its name, walks a
// CronJob's Jobs down to their Pods, and pages and counts only the rows it
// keeps. Three workloads of different kinds share one name here, as they can
// in one namespace.
func TestWorkloadsOwnerFilterMatchesKindAndWalksEveryLevel(t *testing.T) {
	service := topologyService(t)
	cronJob := chainRecord("CronJob", "report", nil)
	firstJob := chainRecord("Job", "report-1", &cronJob)
	secondJob := chainRecord("Job", "report-2", &cronJob)
	deployment := chainRecord("Deployment", "report", nil)
	replicaSet := chainRecord("ReplicaSet", "report-5f", &deployment)
	statefulSet := chainRecord("StatefulSet", "report", nil)
	records := []kubeindex.Record{
		cronJob, firstJob, secondJob, deployment, replicaSet, statefulSet,
		chainRecord("Pod", "report-1-x", &firstJob),
		chainRecord("Pod", "report-2-x", &secondJob),
		chainRecord("Pod", "report-5f-a", &replicaSet),
		chainRecord("Pod", "report-0", &statefulSet),
	}
	ctx := pinInventory(t.Context(), topologyGeneration(records, nil))
	names := func(page WorkloadPage) string {
		out := []string{}
		for _, item := range page.Items {
			out = append(out, item.Kind+"/"+item.Name)
		}
		return strings.Join(out, ",")
	}
	for _, test := range []struct {
		owner, kind, want string
		counts            map[string]int
	}{
		// The "+N more Pods" link of a CronJob in focus.
		{"CronJob/report", "Pod", "Pod/report-1-x,Pod/report-2-x", map[string]int{"Job": 2, "Pod": 2}},
		{"CronJob/report", "", "Job/report-1,Job/report-2,Pod/report-1-x,Pod/report-2-x", map[string]int{"Job": 2, "Pod": 2}},
		{"Job/report-1", "", "Pod/report-1-x", map[string]int{"Pod": 1}},
		{"Deployment/report", "", "Pod/report-5f-a", map[string]int{"Pod": 1}},
		{"StatefulSet/report", "", "Pod/report-0", map[string]int{"Pod": 1}},
		{"DaemonSet/report", "", "", map[string]int{}},
	} {
		page, err := service.Workloads(ctx, WorkloadListOptions{Namespace: "chain", Owner: test.owner, Kind: test.kind})
		if err != nil {
			t.Fatalf("owner %s kind %q: %v", test.owner, test.kind, err)
		}
		counts := maps.Clone(page.Counts)
		maps.DeleteFunc(counts, func(_ string, count int) bool { return count == 0 })
		if names(page) != test.want || page.Total != len(page.Items) || !maps.Equal(counts, test.counts) {
			t.Errorf("owner %s kind %q lists %s (total %d, counts %v), want %s and counts %v", test.owner, test.kind, names(page), page.Total, counts, test.want, test.counts)
		}
	}
	// Pages of one row walk the same narrowed rows.
	walked := []string{}
	cursor := ""
	for range 10 {
		page, err := service.Workloads(ctx, WorkloadListOptions{Namespace: "chain", Owner: "CronJob/report", Limit: 1, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != 4 {
			t.Fatalf("page total = %d, want 4", page.Total)
		}
		walked = append(walked, names(page))
		if cursor = page.Next; cursor == "" {
			break
		}
	}
	if got := strings.Join(walked, ","); got != "Job/report-1,Job/report-2,Pod/report-1-x,Pod/report-2-x" {
		t.Fatalf("paged rows = %s", got)
	}
}
