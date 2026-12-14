package kubernetes

import (
	"fmt"
	"testing"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
)

// An app opened by its name, a resource focused by its reference and a search
// by name each keep one namespace's "api" apart from the other's: the shop
// app holds only shop resources, the payments app only payments resources,
// and the focus on each names its own namespace's Deployment.
func TestTopologySameAppNameStaysApartWhenOpenedFocusedAndSearched(t *testing.T) {
	service := topologyService(t)
	ctx := pinInventory(t.Context(), topologyGeneration(topologyShop(), nil))
	for namespace, want := range map[string]map[string]bool{
		"shop":     {"res:Deployment/shop/api": true},
		"payments": {"res:Deployment/payments/api": true, "res:Service/payments/api": true},
	} {
		app, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: namespace, Group: "api"})
		if err != nil {
			t.Fatalf("open %s/api: %v", namespace, err)
		}
		seen := map[string]bool{}
		for _, card := range app.Cards {
			if card.External {
				continue
			}
			if card.Namespace != namespace {
				t.Fatalf("the %s app draws %s from another namespace as its own", namespace, card.ID)
			}
			if card.Group == "api" && card.Type == TopologyCardResource {
				seen[card.ID] = true
			}
		}
		if fmt.Sprint(seen) != fmt.Sprint(want) {
			t.Fatalf("the %s api app holds %v, want %v", namespace, seen, want)
		}
		focus, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "Deployment/" + namespace + "/api"})
		if err != nil {
			t.Fatalf("focus %s/api: %v", namespace, err)
		}
		root := cardByID(t, focus, "res:Deployment/"+namespace+"/api")
		if root.External || root.Namespace != namespace {
			t.Fatalf("focus on %s/api drew %+v", namespace, root)
		}
		for _, card := range focus.Cards {
			if !card.External && card.Type == TopologyCardResource && card.Namespace != namespace {
				t.Fatalf("focus on %s/api draws %s as its own", namespace, card.ID)
			}
		}
	}
	found, err := service.SearchTopology(ctx, "api")
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]bool{}
	for _, item := range found.Items {
		refs[item.Ref] = true
	}
	for _, ref := range []string{"Deployment/shop/api", "Deployment/payments/api", "Service/payments/api"} {
		if !refs[ref] {
			t.Fatalf("search for api lacks %s: %v", ref, refs)
		}
	}
}

// Every level draws a view larger than any former cap whole: the namespaces
// level, an open app, and a focus with many direct neighbours.
func TestTopologyDrawsLargeViewsOnEveryLevel(t *testing.T) {
	service := topologyService(t)
	const count = 301
	namespaces := make([]kubeindex.Record, 0, count*2)
	for position := range count {
		name := fmt.Sprintf("team-%03d", position)
		namespaces = append(namespaces, kubeindex.Record{UID: "ns-" + name, Kind: "Namespace", Name: name}, kubeindex.Record{UID: "cm-" + name, Kind: "ConfigMap", Namespace: name, Name: "settings"})
	}
	all, err := service.Topology(pinInventory(t.Context(), topologyGeneration(namespaces, nil)), TopologyQuery{})
	if err != nil || all.Truncated != nil || len(all.Cards) < count {
		t.Fatalf("namespaces: cards=%d truncated=%+v err=%v", len(all.Cards), all.Truncated, err)
	}
	// One app of many Services, each selecting the app's one Pod.
	big := []kubeindex.Record{{UID: "ns-big", Kind: "Namespace", Name: "big"}}
	for position := range count {
		name := fmt.Sprintf("svc-%03d", position)
		big = append(big, kubeindex.Record{UID: "svc-" + name, Kind: "Service", Namespace: "big", Name: name, Labels: map[string]string{"app": "big"}, Selector: map[string]string{"app": "big"}})
	}
	big = append(big, kubeindex.Record{UID: "pod-big", Kind: "Pod", Namespace: "big", Name: "big-0", Labels: map[string]string{"app": "big"}, Phase: "Running", ReadyStatus: "True"})
	ctx := pinInventory(t.Context(), topologyGeneration(big, nil))
	app, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "big", Group: "big"})
	if err != nil || app.Truncated != nil || len(app.Cards) != count+1 {
		t.Fatalf("an open app: cards=%d truncated=%+v err=%v", len(app.Cards), app.Truncated, err)
	}
	focus, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "Pod/big/big-0"})
	if err != nil || focus.Truncated != nil || len(focus.Cards) != count+1 {
		t.Fatalf("a focus with %d neighbours: cards=%d truncated=%+v err=%v", count, len(focus.Cards), focus.Truncated, err)
	}
}
