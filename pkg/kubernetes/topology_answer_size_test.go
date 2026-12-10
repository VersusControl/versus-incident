package kubernetes

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
)

// topologyApps builds count apps in one namespace, each a Deployment with its
// ReplicaSet, pods Pods, a Service in front of them and the ConfigMap the
// Deployment reads.
func topologyApps(namespace string, count, pods int) []kubeindex.Record {
	records := []kubeindex.Record{{UID: "ns-" + namespace, Kind: "Namespace", Name: namespace}}
	for position := range count {
		app := fmt.Sprintf("app-%04d", position)
		labels := map[string]string{"app": app}
		deployment := kubeindex.Record{UID: namespace + "-deploy-" + app, Kind: "Deployment", Namespace: namespace, Name: app, Labels: labels, Selector: labels, Generation: 1, ObservedGeneration: 1, Replicas: int32(pods), Ready: int32(pods), Available: int32(pods), Updated: int32(pods), References: map[string][]string{"config_maps": {app + "-settings"}}}
		replicaSet := kubeindex.Record{UID: namespace + "-rs-" + app, Kind: "ReplicaSet", Namespace: namespace, Name: app + "-7d4f9", Labels: labels, Owners: []kubeindex.OwnerRef{{Kind: "Deployment", Name: app, UID: deployment.UID, Controller: true, ControllerKnown: true}}}
		records = append(records, deployment, replicaSet,
			kubeindex.Record{UID: namespace + "-svc-" + app, Kind: "Service", Namespace: namespace, Name: app, Labels: labels, Selector: labels},
			kubeindex.Record{UID: namespace + "-cm-" + app, Kind: "ConfigMap", Namespace: namespace, Name: app + "-settings"})
		for replica := range pods {
			records = append(records, kubeindex.Record{UID: fmt.Sprintf("%s-pod-%s-%d", namespace, app, replica), Kind: "Pod", Namespace: namespace, Name: fmt.Sprintf("%s-7d4f9-%d", app, replica), Labels: labels, Phase: "Running", ReadyStatus: "True", Owners: []kubeindex.OwnerRef{{Kind: "ReplicaSet", Name: replicaSet.Name, UID: replicaSet.UID, Controller: true, ControllerKnown: true}}})
		}
	}
	return records
}

// The topology answer stays bounded in size on large views: a namespace of
// 305 apps, a cluster of 1,100 Pods at every level, and a view beyond the
// card bound. Each answer's encoded size and build time is logged for the
// record; only the size is asserted, as time depends on the machine.
func TestTopologyAnswerSizeOnLargeViews(t *testing.T) {
	service := topologyService(t)
	cluster := []kubeindex.Record{}
	for position := range 10 {
		cluster = append(cluster, topologyApps(fmt.Sprintf("team-%02d", position), 22, 5)...)
	}
	for _, test := range []struct {
		name    string
		records []kubeindex.Record
		query   TopologyQuery
	}{
		{"305 apps: namespaces", topologyApps("shop", 305, 2), TopologyQuery{Level: TopologyLevelNamespaces}},
		{"305 apps: groups", topologyApps("shop", 305, 2), TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop"}},
		{"305 apps: groups filtered", topologyApps("shop", 305, 2), TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop", Kinds: []string{"Deployment", "Service"}}},
		{"305 apps: open app", topologyApps("shop", 305, 2), TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop", Group: "app-0100"}},
		{"305 apps: focus 3 hops", topologyApps("shop", 305, 2), TopologyQuery{Level: TopologyLevelFocus, Ref: "Service/shop/app-0100", Hops: 3}},
		{"1100 pods: namespaces", cluster, TopologyQuery{Level: TopologyLevelNamespaces}},
		{"1100 pods: groups", cluster, TopologyQuery{Level: TopologyLevelGroups, Namespace: "team-03"}},
		{"1100 pods: open app", cluster, TopologyQuery{Level: TopologyLevelGroups, Namespace: "team-03", Group: "app-0010"}},
		{"1100 pods: focus 3 hops", cluster, TopologyQuery{Level: TopologyLevelFocus, Ref: "Service/team-03/app-0010", Hops: 3}},
		{"6000 standalone pods: groups", standalonePods("batch", 6000), TopologyQuery{Level: TopologyLevelGroups, Namespace: "batch"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := pinInventory(t.Context(), topologyGeneration(test.records, nil))
			var durations []time.Duration
			var encoded []byte
			var view Topology
			for range 5 {
				started := time.Now()
				var err error
				view, err = service.Topology(ctx, test.query)
				if err != nil {
					t.Fatal(err)
				}
				if encoded, err = json.Marshal(view); err != nil {
					t.Fatal(err)
				}
				durations = append(durations, time.Since(started))
			}
			slices.Sort(durations)
			if len(view.Cards) == 0 || len(view.Cards) > TopologyMaxCards {
				t.Fatalf("cards=%d", len(view.Cards))
			}
			// A card encodes in well under 400 bytes; lines and counts add little.
			if limit := 4096 + 400*len(view.Cards) + 200*len(view.Edges); len(encoded) > limit {
				t.Fatalf("answer is %d bytes for %d cards and %d lines, over %d", len(encoded), len(view.Cards), len(view.Edges), limit)
			}
			t.Logf("records=%d cards=%d edges=%d truncated=%+v bytes=%d median=%s max=%s", len(test.records), len(view.Cards), len(view.Edges), view.Truncated, len(encoded), durations[len(durations)/2], durations[len(durations)-1])
		})
	}
}
