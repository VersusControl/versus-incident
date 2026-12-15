package kubernetes

import (
	"errors"
	"testing"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
)

// ReplicaSets lie only on a Deployment's chain to its Pods. When they cannot
// be read, the owner filter of any other workload still walks a complete
// chain, so its Pod count stays known; only a Deployment's becomes unknown.
func TestOwnerFilterKeepsThePodCountWhenReplicaSetsAreNotOnTheChain(t *testing.T) {
	service := newTestService(t, inventoryProjectionEndpoint(t), Scope{OrgID: "default", ClusterID: "cluster"})
	controlledBy := func(kind, name, uid string) []kubeindex.OwnerRef {
		return []kubeindex.OwnerRef{{Kind: kind, Name: name, UID: uid, Namespace: "shop", Controller: true, ControllerKnown: true}}
	}
	seedInventory(t, service, []kubeindex.Record{
		{UID: "deploy", Kind: "Deployment", Namespace: "shop", Name: "api"},
		{UID: "rs", Kind: "ReplicaSet", Namespace: "shop", Name: "api-1", Owners: controlledBy("Deployment", "api", "deploy")},
		{UID: "api-pod", Kind: "Pod", Namespace: "shop", Name: "api-1-x", Owners: controlledBy("ReplicaSet", "api-1", "rs")},
		{UID: "sts", Kind: "StatefulSet", Namespace: "shop", Name: "db"},
		{UID: "db-pod", Kind: "Pod", Namespace: "shop", Name: "db-0", Owners: controlledBy("StatefulSet", "db", "sts")},
		{UID: "cron", Kind: "CronJob", Namespace: "shop", Name: "report"},
		{UID: "job", Kind: "Job", Namespace: "shop", Name: "report-1", Owners: controlledBy("CronJob", "report", "cron")},
		{UID: "job-pod", Kind: "Pod", Namespace: "shop", Name: "report-1-x", Owners: controlledBy("Job", "report-1", "job")},
	})
	cache := service.changes.inventories[service.indexScope()]
	state := cache.generation.View.Kinds["ReplicaSet"]
	state.Error = "forbidden"
	cache.generation.View.Kinds["ReplicaSet"] = state
	for _, test := range []struct {
		owner   string
		counted bool
	}{
		{"Deployment/api", false},
		{"StatefulSet/db", true},
		{"CronJob/report", true},
		{"Job/report-1", true},
	} {
		page, err := service.Workloads(t.Context(), WorkloadListOptions{Namespace: "shop", Owner: test.owner})
		if err != nil {
			t.Fatalf("owner %s: %v", test.owner, err)
		}
		count, counted := page.Counts["Pod"]
		if counted != test.counted || counted && count != 1 {
			t.Errorf("owner %s: Pod count %d counted=%v, want counted=%v (one Pod); partial %+v", test.owner, count, counted, test.counted, page.Partial)
		}
	}
}

// An owner is Kind/name of a workload kind inside a namespace; anything else
// is refused rather than read as a workload that owns nothing.
func TestOwnerFilterRefusesMalformedOwners(t *testing.T) {
	service := ownerChainService(t)
	for _, test := range []struct{ namespace, owner string }{
		{"shop", "Deployment"},
		{"shop", "Deployment/"},
		{"shop", "/api"},
		{"shop", "Secret/api"},
		{"shop", "deployment/api"},
		{"shop", "Deployment/api/extra"},
		{"shop", "Deployment/.."},
		{"", "Deployment/api"},
	} {
		if _, err := service.Workloads(t.Context(), WorkloadListOptions{Namespace: test.namespace, Owner: test.owner}); !errors.Is(err, ErrInvalidArguments) {
			t.Errorf("owner %q in namespace %q: err %v, want invalid arguments", test.owner, test.namespace, err)
		}
	}
}
