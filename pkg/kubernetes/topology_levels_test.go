package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	kubegraph "github.com/VersusControl/versus-incident/pkg/kubernetes/graph"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// topologyShop builds the records of a small two-namespace cluster:
//
//	shop:     web (part-of storefront) with its ReplicaSet, two Pods (one
//	          crash-looping), Service and ConfigMap; api (app.kubernetes.io/name);
//	          db (app); worker (no labels); nightly CronJob with its Job and Pod;
//	          an unused ConfigMap; an Ingress, a Gateway, a route through it,
//	          and a route to a Service in payments.
//	payments: api (app.kubernetes.io/name) with its Service, an
//	          ExternalName Service pointing back at shop's web Service, and a
//	          route whose backends are shop's web Service and one shop lacks.
func topologyShop() []kubeindex.Record {
	owned := func(record kubeindex.Record, owner kubeindex.Record) kubeindex.Record {
		record.Owners = []kubeindex.OwnerRef{{Kind: owner.Kind, Namespace: owner.Namespace, Name: owner.Name, UID: owner.UID, Controller: true, ControllerKnown: true}}
		return record
	}
	resource := func(kind, namespace, name string, labels map[string]string) kubeindex.Record {
		return kubeindex.Record{UID: kind + "-" + namespace + "-" + name, Kind: kind, Namespace: namespace, Name: name, Labels: labels, Phase: "Running", ReadyStatus: "True", Replicas: 2, Ready: 2, Available: 2}
	}
	webLabels := map[string]string{"app.kubernetes.io/part-of": "storefront", "app": "web"}
	web := resource("Deployment", "shop", "web", webLabels)
	web.References = map[string][]string{"config_maps": {"web-config"}, "secrets": {"web-secret"}}
	webRS := owned(resource("ReplicaSet", "shop", "web-7d9", webLabels), web)
	webPod1 := owned(resource("Pod", "shop", "web-7d9-a", webLabels), webRS)
	webPod2 := owned(resource("Pod", "shop", "web-7d9-b", webLabels), webRS)
	webPod2.Containers = []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", RestartCount: 4}}
	webService := resource("Service", "shop", "web", nil)
	webService.Selector = map[string]string{"app": "web"}
	api := resource("Deployment", "shop", "api", map[string]string{"app.kubernetes.io/name": "api"})
	db := resource("StatefulSet", "shop", "db", map[string]string{"app": "db"})
	dbPod := owned(resource("Pod", "shop", "db-0", map[string]string{"app": "db"}), db)
	worker := resource("Deployment", "shop", "worker", nil)
	nightly := resource("CronJob", "shop", "nightly", nil)
	nightlyJob := owned(resource("Job", "shop", "nightly-1", nil), nightly)
	nightlyPod := owned(resource("Pod", "shop", "nightly-1-x", nil), nightlyJob)
	ingress := resource("Ingress", "shop", "storefront", nil)
	ingress.References = map[string][]string{"services": {"web"}}
	gateway := resource("Gateway", "shop", "edge", nil)
	route := resource("HTTPRoute", "shop", "web", nil)
	route.References = map[string][]string{"gateways": {"edge"}, "services": {"web"}}
	cross := resource("HTTPRoute", "shop", "payments", nil)
	cross.References = map[string][]string{"linked_refs": {"Service/payments/api"}}
	paymentsAPI := resource("Deployment", "payments", "api", map[string]string{"app.kubernetes.io/name": "api"})
	paymentsService := resource("Service", "payments", "api", map[string]string{"app.kubernetes.io/name": "api"})
	alias := resource("Service", "payments", "storefront", nil)
	alias.References = map[string][]string{"linked_refs": {"Service/shop/web"}}
	checkout := resource("HTTPRoute", "payments", "checkout", nil)
	checkout.References = map[string][]string{"linked_refs": {"Service/shop/api-gone", "Service/shop/web"}}
	return []kubeindex.Record{
		web, webRS, webPod1, webPod2, webService, resource("ConfigMap", "shop", "web-config", nil),
		api, db, dbPod, worker, nightly, nightlyJob, nightlyPod, resource("ConfigMap", "shop", "orphan", nil),
		ingress, gateway, route, cross, paymentsAPI, paymentsService, alias, checkout,
		{UID: "ns-shop", Kind: "Namespace", Name: "shop"}, {UID: "ns-payments", Kind: "Namespace", Name: "payments"},
	}
}

// topologyGeneration publishes records with every indexed kind read now,
// with the given kind states replacing the ready ones.
func topologyGeneration(records []kubeindex.Record, states map[string]kubeindex.KindStatus) inventoryGeneration {
	now := time.Now().UTC()
	kinds := map[string]kubeindex.KindStatus{}
	for kind := range indexedResourceIDs {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: now, CompletedAt: now}
	}
	for kind, state := range states {
		kinds[kind] = state
	}
	return inventoryGeneration{Revision: "topology", View: kubeindex.Snapshot{Records: records, Kinds: kinds}}
}

func topologyService(t *testing.T) *Service {
	t.Helper()
	return newTestService(t, inventoryProjectionEndpoint(t), Scope{OrgID: "default", ClusterID: "cluster"})
}

func cardByID(t *testing.T, topology Topology, id string) TopologyCard {
	t.Helper()
	for _, card := range topology.Cards {
		if card.ID == id {
			return card
		}
	}
	t.Fatalf("card %s is missing; cards=%v", id, topologyCardIDs(topology))
	return TopologyCard{}
}

func topologyCardIDs(topology Topology) []string {
	ids := make([]string, 0, len(topology.Cards))
	for _, card := range topology.Cards {
		ids = append(ids, card.ID)
	}
	return ids
}

func topologyEdgeIDs(topology Topology) map[string]int {
	edges := map[string]int{}
	for _, edge := range topology.Edges {
		edges[edge.ID] = edge.Count
	}
	return edges
}

func TestTopologyNamespacesLevelCountsHealthAndCrossNamespaceLines(t *testing.T) {
	service := topologyService(t)
	ctx := pinInventory(t.Context(), topologyGeneration(topologyShop(), nil))
	topology, err := service.Topology(ctx, TopologyQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(topologyCardIDs(topology), ","); got != "ns:payments,ns:shop" {
		t.Fatalf("namespace cards = %s", got)
	}
	shop := cardByID(t, topology, "ns:shop")
	if shop.Counts["Deployment"] != 3 || shop.Counts["Pod"] != 4 || shop.Counts["HTTPRoute"] != 2 || shop.Health != "warning" || shop.Broken != 1 {
		t.Fatalf("shop card = %+v", shop)
	}
	if payments := cardByID(t, topology, "ns:payments"); payments.Health != "ok" || payments.Broken != 0 || payments.Counts["Service"] != 2 || payments.Counts["HTTPRoute"] != 1 {
		t.Fatalf("payments card = %+v", payments)
	}
	edges := topologyEdgeIDs(topology)
	if len(edges) != 2 || edges["ns:shop>ns:payments:routes-to"] != 1 || edges["ns:payments>ns:shop:routes-to"] != 3 {
		t.Fatalf("namespace lines = %v", edges)
	}
	if topology.ClusterWide == nil || !*topology.ClusterWide || len(topology.NotRead) != 0 || topology.Sync.State != "ready" {
		t.Fatalf("coverage cluster_wide=%v not_read=%v sync=%+v", topology.ClusterWide, topology.NotRead, topology.Sync)
	}
	filtered, err := service.Topology(ctx, TopologyQuery{Kinds: []string{"Deployment"}})
	if err != nil {
		t.Fatal(err)
	}
	if counts := cardByID(t, filtered, "ns:shop").Counts; len(counts) != 1 || counts["Deployment"] != 3 {
		t.Fatalf("kind filter counted %v", counts)
	}
}

func TestTopologyGroupsFoldWorkloadsAndKeyAppsByLabelThenOwner(t *testing.T) {
	service := topologyService(t)
	ctx := pinInventory(t.Context(), topologyGeneration(topologyShop(), nil))
	topology, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"app:shop/api", "app:shop/db", "app:shop/nightly", "app:shop/storefront", "app:shop/worker", "app:shop/~unattached",
		"res:Gateway/shop/edge", "res:HTTPRoute/payments/checkout", "res:HTTPRoute/shop/payments", "res:HTTPRoute/shop/web", "res:Ingress/shop/storefront",
		"res:Service/payments/api", "res:Service/payments/storefront",
	}
	if got := topologyCardIDs(topology); !slices.Equal(got, want) {
		t.Fatalf("group cards\n got %v\nwant %v", got, want)
	}
	for id, source := range map[string]string{"app:shop/storefront": "part-of", "app:shop/api": "name", "app:shop/db": "app", "app:shop/worker": "owner", "app:shop/nightly": "owner", "app:shop/~unattached": "unattached"} {
		if card := cardByID(t, topology, id); card.KeySource != source {
			t.Errorf("%s key source = %q, want %q", id, card.KeySource, source)
		}
	}
	storefront := cardByID(t, topology, "app:shop/storefront")
	if fmt.Sprint(storefront.Counts) != "map[ConfigMap:1 Deployment:1 Pod:2 ReplicaSet:1 Service:1]" || storefront.Health != "warning" || storefront.Broken != 1 {
		t.Fatalf("storefront group = %+v", storefront)
	}
	if nightly := cardByID(t, topology, "app:shop/nightly"); fmt.Sprint(nightly.Counts) != "map[CronJob:1 Job:1 Pod:1]" {
		t.Fatalf("a Job and its Pod did not fold into their CronJob: %+v", nightly.Counts)
	}
	if external := cardByID(t, topology, "res:Service/payments/api"); !external.External || external.Health != "" {
		t.Fatalf("a Service in another namespace = %+v", external)
	}
	edges := topologyEdgeIDs(topology)
	for _, id := range []string{
		"res:Ingress/shop/storefront>app:shop/storefront:routes-to",
		"res:HTTPRoute/shop/web>app:shop/storefront:routes-to",
		"res:Gateway/shop/edge>res:HTTPRoute/shop/web:routes-to",
		"res:HTTPRoute/shop/payments>res:Service/payments/api:routes-to",
	} {
		if edges[id] != 1 {
			t.Errorf("line %s missing; lines=%v", id, edges)
		}
	}
	for id := range edges {
		if strings.HasPrefix(id, "app:shop/storefront>app:shop/storefront") {
			t.Fatalf("a line inside one app was drawn: %s", id)
		}
	}
}

func TestTopologyGroupKeyFallsBackAlongTheChain(t *testing.T) {
	record := func(kind, name string, labels map[string]string) kubeindex.Record {
		return kubeindex.Record{UID: kind + "-" + name, Kind: kind, Namespace: "ns", Name: name, Labels: labels}
	}
	labelled := record("Deployment", "a", map[string]string{"app.kubernetes.io/part-of": "suite", "app.kubernetes.io/name": "named", "app": "plain"})
	named := record("Deployment", "b", map[string]string{"app.kubernetes.io/name": "named", "app": "plain"})
	plain := record("Deployment", "c", map[string]string{"app": "plain"})
	bare := record("Deployment", "d", nil)
	// The Deployment carries no label, its Pods do: the folded records answer.
	podLabelled := record("Deployment", "e", nil)
	rs := record("ReplicaSet", "e-1", nil)
	rs.Owners = []kubeindex.OwnerRef{{Kind: "Deployment", Name: "e", UID: podLabelled.UID, Controller: true, ControllerKnown: true}}
	pod := record("Pod", "e-1-x", map[string]string{"app": "from-pod"})
	pod.Owners = []kubeindex.OwnerRef{{Kind: "ReplicaSet", Name: "e-1", UID: rs.UID, Controller: true, ControllerKnown: true}}
	// A ReplicaSet whose owner the inventory does not hold takes that owner's name.
	orphanRS := record("ReplicaSet", "rollout-1", nil)
	orphanRS.Owners = []kubeindex.OwnerRef{{Kind: "Rollout", Name: "rollout", UID: "missing", Controller: true, ControllerKnown: true}}
	// k8s-app places what the other labels do not.
	system := record("Deployment", "dns", map[string]string{"k8s-app": "kube-dns"})
	// A ConfigMap nothing uses gathers in the unattached group; a Service
	// nothing places keeps its own name.
	loose := record("ConfigMap", "kube-root-ca.crt", nil)
	lone := record("Service", "kubernetes", map[string]string{"component": "apiserver"})
	// An unlabelled Service takes the key of what it exposes.
	service := record("Service", "svc", nil)
	service.Selector = map[string]string{"app": "from-pod"}
	units := buildTopologyUnits([]kubeindex.Record{labelled, named, plain, bare, podLabelled, rs, pod, orphanRS, service, system, loose, lone}, "ns", nil, nil, time.Now())
	for uid, want := range map[string]string{
		labelled.UID: "suite/part-of", named.UID: "named/name", plain.UID: "plain/app", bare.UID: "d/owner",
		podLabelled.UID: "from-pod/app", orphanRS.UID: "rollout/owner", service.UID: "from-pod/related",
		system.UID: "kube-dns/k8s-app", loose.UID: "~unattached/unattached", lone.UID: "kubernetes/self",
	} {
		if got := units.keys[uid] + "/" + units.sources[uid]; got != want {
			t.Errorf("%s key = %s, want %s", uid, got, want)
		}
	}
}

// The same app name in two namespaces is two apps: each namespace's groups
// carry only their own resources, under ids that differ.
func TestTopologySameAppNameInTwoNamespacesStaysApart(t *testing.T) {
	service := topologyService(t)
	ctx := pinInventory(t.Context(), topologyGeneration(topologyShop(), nil))
	shop, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	payments, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "payments"})
	if err != nil {
		t.Fatal(err)
	}
	shopAPI, paymentsAPI := cardByID(t, shop, "app:shop/api"), cardByID(t, payments, "app:payments/api")
	if fmt.Sprint(shopAPI.Counts) != "map[Deployment:1]" || fmt.Sprint(paymentsAPI.Counts) != "map[Deployment:1 Service:1]" {
		t.Fatalf("api apps merged: shop=%v payments=%v", shopAPI.Counts, paymentsAPI.Counts)
	}
	for _, card := range payments.Cards {
		if card.Namespace == "shop" && !card.External {
			t.Fatalf("a shop resource is drawn as a payments card: %+v", card)
		}
	}
}

func TestTopologyOpenAppShowsItsResourcesFoldedAndTheirNeighbours(t *testing.T) {
	service := topologyService(t)
	ctx := pinInventory(t.Context(), topologyGeneration(topologyShop(), map[string]kubeindex.KindStatus{"Secret": {State: "error", Error: "forbidden", Partial: true, ObservedAt: time.Now().UTC()}}))
	topology, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop", Group: "storefront"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"notread:shop/Secret", "res:ConfigMap/shop/web-config", "res:Deployment/shop/web", "res:HTTPRoute/payments/checkout", "res:HTTPRoute/shop/web", "res:Ingress/shop/storefront", "res:Service/payments/storefront", "res:Service/shop/web"}
	if got := topologyCardIDs(topology); !slices.Equal(got, want) {
		t.Fatalf("open app cards\n got %v\nwant %v", got, want)
	}
	web := cardByID(t, topology, "res:Deployment/shop/web")
	if web.Collapsed == nil || web.Collapsed.Count != 3 || fmt.Sprint(web.Collapsed.Kinds) != "map[Pod:2 ReplicaSet:1]" || web.Collapsed.Health != "warning" || web.Health != "warning" || web.Group != "storefront" {
		t.Fatalf("web workload = %+v collapsed=%+v", web, web.Collapsed)
	}
	if secret := cardByID(t, topology, "notread:shop/Secret"); secret.Type != TopologyCardNotRead || secret.Reason != "forbidden" {
		t.Fatalf("unreadable Secret card = %+v", secret)
	}
	edges := map[string]TopologyEdge{}
	for _, edge := range topology.Edges {
		edges[edge.ID] = edge
	}
	if edge := edges["notread:shop/Secret>res:Deployment/shop/web:configures"]; !edge.NotRead || edge.Count != 1 {
		t.Fatalf("not-read line = %+v; lines=%v", edge, topologyEdgeIDs(topology))
	}
	if edge := edges["res:Service/shop/web>res:Deployment/shop/web:exposes"]; edge.Count != 2 {
		t.Fatalf("two exposed Pods were not bundled into one line with count 2: %+v", edge)
	}
	if !slices.Contains(topology.NotRead, TopologyNotRead{Kind: "Secret", Reason: "forbidden"}) {
		t.Fatalf("not_read = %v", topology.NotRead)
	}
	if _, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop", Group: "gone"}); !errors.Is(err, ErrTopologyResourceGone) {
		t.Fatalf("an app no longer in the namespace answered %v", err)
	}
}

func TestTopologyFocusDrawsDirectLinksAndTheChain(t *testing.T) {
	service := topologyService(t)
	ctx := pinInventory(t.Context(), topologyGeneration(topologyShop(), nil))
	focus, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "Deployment/shop/web"})
	if err != nil {
		t.Fatal(err)
	}
	// One line each way: the Service and ConfigMap, never the Ingress or
	// route behind the Service; then the ReplicaSet and both Pods.
	if got := strings.Join(topologyCardIDs(focus), ","); got != "res:ConfigMap/shop/web-config,res:Deployment/shop/web,res:Pod/shop/web-7d9-a,res:Pod/shop/web-7d9-b,res:ReplicaSet/shop/web-7d9,res:Service/shop/web" {
		t.Fatalf("focus cards = %s", got)
	}
	if hop := cardByID(t, focus, "res:Deployment/shop/web").Hop; hop == nil || *hop != 0 {
		t.Fatalf("focus hop = %v", hop)
	}
	if hop := cardByID(t, focus, "res:Pod/shop/web-7d9-a").Hop; hop == nil || *hop != 1 {
		t.Fatalf("chain hop = %v", hop)
	}
	pod, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "Pod/shop/web-7d9-b"})
	if err != nil {
		t.Fatal(err)
	}
	pick := cardByID(t, pod, "res:Pod/shop/web-7d9-b")
	owner := cardByID(t, pod, "res:Deployment/shop/web")
	// The owner folds what the chain does not draw: the other Pod.
	if pick.Health != "warning" || pick.Collapsed != nil || owner.Collapsed == nil || owner.Collapsed.Count != 1 || owner.Collapsed.Kinds["Pod"] != 1 {
		t.Fatalf("pod focus = %+v owner collapsed = %+v", pick, owner.Collapsed)
	}
	edges := topologyEdgeIDs(pod)
	for _, id := range []string{"res:Deployment/shop/web>res:ReplicaSet/shop/web-7d9:owns", "res:ReplicaSet/shop/web-7d9>res:Pod/shop/web-7d9-b:owns", "res:Deployment/shop/web>res:Pod/shop/web-7d9-b:owns:via"} {
		if edges[id] != 1 {
			t.Fatalf("pod focus lacks %s: %v", id, edges)
		}
	}
	if _, drawn := edges["res:Deployment/shop/web>res:Pod/shop/web-7d9-b:manages"]; drawn {
		t.Fatalf("the ownership is drawn twice: %v", edges)
	}
}

// A focus resource deleted while the map is open is named gone, so the map
// can show its "no longer in this cluster" state.
func TestTopologyFocusOnADeletedResourceIsGone(t *testing.T) {
	service := topologyService(t)
	records := topologyShop()
	ctx := pinInventory(t.Context(), topologyGeneration(records, nil))
	if _, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "Deployment/shop/worker"}); err != nil {
		t.Fatal(err)
	}
	deleted := slices.DeleteFunc(slices.Clone(records), func(record kubeindex.Record) bool { return record.Name == "worker" })
	ctx = pinInventory(t.Context(), topologyGeneration(deleted, nil))
	if _, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "Deployment/shop/worker"}); !errors.Is(err, ErrTopologyResourceGone) {
		t.Fatalf("deleted focus answered %v", err)
	}
}

// standalonePods are Pods with no owner and no label, each its own app card.
func standalonePods(namespace string, count int) []kubeindex.Record {
	records := make([]kubeindex.Record, 0, count)
	for position := range count {
		name := fmt.Sprintf("job-%04d", position)
		records = append(records, kubeindex.Record{UID: namespace + "-" + name, Kind: "Pod", Namespace: namespace, Name: name, Phase: "Running", ReadyStatus: "True"})
	}
	return records
}

// A view of any size up to the bound is drawn whole: every card, no hint and
// no truncation.
func TestTopologyDrawsEveryCardUpToTheBound(t *testing.T) {
	service := topologyService(t)
	for _, count := range []int{301, TopologyMaxCards} {
		ctx := pinInventory(t.Context(), topologyGeneration(standalonePods("batch", count), nil))
		groups, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "batch"})
		if err != nil || len(groups.Cards) != count || groups.Truncated != nil {
			t.Fatalf("%d apps: cards=%d truncated=%+v err=%v", count, len(groups.Cards), groups.Truncated, err)
		}
		encoded, err := json.Marshal(groups)
		if err != nil || strings.Contains(string(encoded), `"too_many"`) || strings.Contains(string(encoded), `"truncated"`) {
			t.Fatalf("%d apps encode a cap: %.200s (%v)", count, encoded, err)
		}
	}
}

// Beyond the bound the answer keeps the broken cards first, then the lowest
// ids, says how many it had, and draws no line to a card it left out.
func TestTopologyBeyondTheBoundKeepsBrokenCardsFirst(t *testing.T) {
	service := topologyService(t)
	records := standalonePods("batch", TopologyMaxCards+10)
	broken := map[string]bool{}
	for _, position := range []int{TopologyMaxCards + 9, TopologyMaxCards + 3, 17} {
		records[position].Containers = []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", RestartCount: 3}}
		broken["app:batch/"+records[position].Name] = true
	}
	ctx := pinInventory(t.Context(), topologyGeneration(records, nil))
	view, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "batch"})
	if err != nil || view.Truncated == nil || *view.Truncated != (TopologyTruncated{Shown: TopologyMaxCards, Total: TopologyMaxCards + 10}) || len(view.Cards) != TopologyMaxCards {
		t.Fatalf("beyond the bound: cards=%d truncated=%+v err=%v", len(view.Cards), view.Truncated, err)
	}
	ids := map[string]bool{}
	for position, card := range view.Cards {
		ids[card.ID] = true
		if position > 0 && view.Cards[position-1].ID >= card.ID {
			t.Fatalf("cards are not sorted by id at %d", position)
		}
	}
	for id := range broken {
		if !ids[id] {
			t.Fatalf("broken card %s was left out", id)
		}
	}
	// Two broken cards sit above the lowest ids, so the 4998 lowest ids fill
	// the rest: the higher healthy ids are the ones left out.
	for _, name := range []string{fmt.Sprintf("job-%04d", TopologyMaxCards-2), fmt.Sprintf("job-%04d", TopologyMaxCards+8)} {
		if ids["app:batch/"+name] {
			t.Fatalf("healthy card %s outranked the lower ids", name)
		}
	}
	if !ids[fmt.Sprintf("app:batch/job-%04d", TopologyMaxCards-3)] {
		t.Fatal("a low healthy id was left out")
	}
	again, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "batch"})
	if err != nil || strings.Join(topologyCardIDs(again), ",") != strings.Join(topologyCardIDs(view), ",") {
		t.Fatalf("the bound keeps different cards on a second read (%v)", err)
	}
}

// A focus view beyond the bound keeps its nearest neighbours: a broken card
// two hops out never displaces a healthy card one hop out.
func TestTopologyBoundKeepsNearHopsBeforeBrokenFarOnes(t *testing.T) {
	hop := func(value int) *int { return &value }
	cards := []TopologyCard{
		{ID: "a-far-broken", Hop: hop(2), Broken: 3},
		{ID: "m-near", Hop: hop(1)},
		{ID: "z-focus", Hop: hop(0)},
		{ID: "n-near", Hop: hop(1)},
		{ID: "b-far", Hop: hop(2)},
	}
	kept, _, truncated := boundTopology(cards, nil, 3)
	got := []string{}
	for _, card := range kept {
		got = append(got, card.ID)
	}
	if strings.Join(got, ",") != "z-focus,m-near,n-near" || truncated == nil || truncated.Total != 5 {
		t.Fatalf("kept %v truncated %+v, want the focus and both one-hop cards", got, truncated)
	}
	kept, _, _ = boundTopology([]TopologyCard{{ID: "c", Hop: hop(2)}, {ID: "b", Hop: hop(2), Broken: 1}, {ID: "a", Hop: hop(2)}}, nil, 2)
	if kept[0].ID != "b" || kept[1].ID != "a" {
		t.Fatalf("within one hop the broken card leads, then the lowest id: %+v", kept)
	}
}

// Lines to a card the bound left out are dropped, and a focus card is never
// the one left out.
func TestTopologyBoundKeepsTheFocusAndOnlyLinesBetweenKeptCards(t *testing.T) {
	hop := func(value int) *int { return &value }
	cards := []TopologyCard{{ID: "c", Hop: hop(1)}, {ID: "a", Hop: hop(1), Broken: 1}, {ID: "z", Hop: hop(0)}, {ID: "b", Hop: hop(1)}}
	edges := []TopologyEdge{{ID: "z>a", From: "z", To: "a"}, {ID: "z>b", From: "z", To: "b"}, {ID: "z>c", From: "z", To: "c"}}
	kept, lines, truncated := boundTopology(cards, edges, 3)
	got := []string{}
	for _, card := range kept {
		got = append(got, card.ID)
	}
	if strings.Join(got, ",") != "z,a,b" || truncated == nil || *truncated != (TopologyTruncated{Shown: 3, Total: 4}) {
		t.Fatalf("kept %v truncated %+v", got, truncated)
	}
	if len(lines) != 2 || lines[0].To != "a" || lines[1].To != "b" {
		t.Fatalf("lines %+v, want only those between kept cards", lines)
	}
}

func TestTopologyWithoutGatewayAPIIsNotAnError(t *testing.T) {
	service := topologyService(t)
	records := slices.DeleteFunc(topologyShop(), func(record kubeindex.Record) bool {
		return record.Kind == "Gateway" || record.Kind == "HTTPRoute"
	})
	now := time.Now().UTC()
	absent := kubeindex.KindStatus{State: "ready", Absent: true, ObservedAt: now, CompletedAt: now}
	ctx := pinInventory(t.Context(), topologyGeneration(records, map[string]kubeindex.KindStatus{"Gateway": absent, "HTTPRoute": absent}))
	topology, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(topology.Absent, ",") != "Gateway,HTTPRoute" || len(topology.NotRead) != 0 {
		t.Fatalf("absent=%v not_read=%v", topology.Absent, topology.NotRead)
	}
	for _, card := range topology.Cards {
		if card.Type == TopologyCardNotRead || card.Kind == "Gateway" || card.Kind == "HTTPRoute" {
			t.Fatalf("an API the cluster does not serve was drawn: %+v", card)
		}
	}
	cardByID(t, topology, "res:Ingress/shop/storefront")
}

// While the first sync has published nothing, the map is not ready rather
// than an empty cluster.
func TestTopologyWhileWarmingIsNotReady(t *testing.T) {
	service := topologyService(t)
	ctx := pinInventory(t.Context(), inventoryGeneration{})
	for _, query := range []TopologyQuery{{}, {Level: TopologyLevelGroups, Namespace: "shop"}, {Level: TopologyLevelFocus, Ref: "Deployment/shop/web"}} {
		if _, err := service.Topology(ctx, query); !errors.Is(err, ErrInventoryNotReady) || DiagnoseError(err).Code != "inventory_not_ready" {
			t.Fatalf("%+v while warming answered %v", query, err)
		}
	}
	if _, err := service.SearchTopology(ctx, "web"); !errors.Is(err, ErrInventoryNotReady) {
		t.Fatalf("search while warming answered %v", err)
	}
}

// The same inventory, in any order, answers byte for byte the same map.
func TestTopologyOrderIsStableAcrossCallsAndInputOrder(t *testing.T) {
	service := topologyService(t)
	records := topologyShop()
	for position := range 40 {
		name := fmt.Sprintf("extra-%02d", position)
		records = append(records, kubeindex.Record{UID: "extra-" + name, Kind: "ConfigMap", Namespace: "shop", Name: name, Labels: map[string]string{"app": name}})
	}
	reversed := slices.Clone(records)
	slices.Reverse(reversed)
	queries := []TopologyQuery{{}, {Level: TopologyLevelGroups, Namespace: "shop"}, {Level: TopologyLevelGroups, Namespace: "shop", Group: "storefront"}, {Level: TopologyLevelFocus, Ref: "Deployment/shop/web"}}
	for _, query := range queries {
		var first []byte
		for call := range 10 {
			input := records
			if call%2 == 1 {
				input = reversed
			}
			topology, err := service.Topology(pinInventory(t.Context(), topologyGeneration(input, nil)), query)
			if err != nil {
				t.Fatal(err)
			}
			topology.Sync = SyncStatus{}
			encoded, err := json.Marshal(topology)
			if err != nil {
				t.Fatal(err)
			}
			if first == nil {
				first = encoded
			} else if string(encoded) != string(first) {
				t.Fatalf("%+v call %d differs:\n%s\n%s", query, call, first, encoded)
			}
		}
	}
}

// An identity that reads only some namespaces sees only those, proved on
// this request, and is refused the others.
// namespaceOnlyTopology serves records to an identity that may read only the
// shop namespace, every kind read inside the namespaces it may read.
func namespaceOnlyTopology(t *testing.T, records []kubeindex.Record) (*Service, context.Context) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/apis/authentication.k8s.io/v1/selfsubjectreviews":
			http.NotFound(w, r)
		case strings.Contains(r.URL.Path, "/namespaces/shop/"):
			writeJSON(w, map[string]any{"apiVersion": "v1", "kind": "List", "items": []any{}})
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			writeJSON(w, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "Forbidden", "code": 403})
		}
	}))
	t.Cleanup(server.Close)
	service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "cluster"})
	now := time.Now().UTC()
	scoped := kubeindex.KindStatus{State: "ready", Error: "namespace_scope", ObservedAt: now, CompletedAt: now}
	states := map[string]kubeindex.KindStatus{}
	for kind := range topologyCardKinds {
		states[kind] = scoped
	}
	states["Namespace"] = kubeindex.KindStatus{State: "error", Error: "forbidden", Partial: true, ObservedAt: now}
	generation := topologyGeneration(slices.DeleteFunc(records, func(record kubeindex.Record) bool { return record.Kind == "Namespace" }), states)
	ready := kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{"Pod": {State: "ready", ObservedAt: now, CompletedAt: now}}}
	generation.Namespaces = map[string]kubeindex.Snapshot{"shop": ready, "payments": ready}
	return service, pinInventory(t.Context(), generation)
}

func TestTopologyNamespaceOnlyReaderSeesOnlyItsNamespaces(t *testing.T) {
	service, ctx := namespaceOnlyTopology(t, topologyShop())
	topology, err := service.Topology(ctx, TopologyQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(topologyCardIDs(topology), ","); got != "ns:shop" || topology.ClusterWide == nil || *topology.ClusterWide || strings.Join(topology.ReadableNamespaces, ",") != "shop" {
		t.Fatalf("namespace-only reader saw %s cluster_wide=%v readable=%v", got, topology.ClusterWide, topology.ReadableNamespaces)
	}
	if len(topology.Edges) != 0 {
		t.Fatalf("a line to an unreadable namespace was drawn: %v", topologyEdgeIDs(topology))
	}
	// Links into shop from payments, which this reader cannot read, are drawn
	// to one not-read card that names nothing in payments.
	for _, query := range []TopologyQuery{{Level: TopologyLevelGroups, Namespace: "shop"}, {Level: TopologyLevelFocus, Ref: "Service/shop/web"}} {
		shop, err := service.Topology(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		other := cardByID(t, shop, "notread:shop/"+TopologyOtherNamespaces)
		if other.Type != TopologyCardNotRead || other.Reason != "namespace_not_readable" || other.Kind != "" || other.Ref != "" {
			t.Fatalf("other-namespaces card = %+v", other)
		}
		encoded, err := json.Marshal(shop)
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{"payments/storefront", "payments/checkout", "checkout"} {
			if strings.Contains(string(encoded), leak) {
				t.Fatalf("%+v names %q from an unreadable namespace: %s", query, leak, encoded)
			}
		}
		lines := 0
		for _, edge := range shop.Edges {
			if edge.From == other.ID {
				lines += edge.Count
				if !edge.NotRead {
					t.Fatalf("a line from an unreadable namespace is drawn as read: %+v", edge)
				}
			}
		}
		if lines != 2 {
			t.Fatalf("%+v drew %d links in from unreadable namespaces, want 2: %v", query, lines, topologyEdgeIDs(shop))
		}
	}
	if _, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "payments"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("groups of an unreadable namespace answered %v", err)
	}
	search, err := service.SearchTopology(ctx, "api")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range search.Items {
		if item.Namespace != "shop" {
			t.Fatalf("search returned %s from an unreadable namespace", item.Ref)
		}
	}
}

func TestTopologySearchRanksAndCapsResults(t *testing.T) {
	service := topologyService(t)
	records := topologyShop()
	for position := range 25 {
		name := fmt.Sprintf("web-extra-%02d", position)
		records = append(records, kubeindex.Record{UID: name, Kind: "ConfigMap", Namespace: "shop", Name: name})
	}
	ctx := pinInventory(t.Context(), topologyGeneration(records, nil))
	search, err := service.SearchTopology(ctx, "Web")
	if err != nil {
		t.Fatal(err)
	}
	if len(search.Items) != TopologyMaxSearch || !search.Truncated {
		t.Fatalf("search items=%d truncated=%v", len(search.Items), search.Truncated)
	}
	exact := []string{}
	for _, item := range search.Items[:3] {
		exact = append(exact, item.Ref)
	}
	if strings.Join(exact, ",") != "Deployment/shop/web,HTTPRoute/shop/web,Service/shop/web" {
		t.Fatalf("exact matches do not lead: %v", exact)
	}
	if _, err := service.SearchTopology(ctx, " "); !errors.Is(err, ErrInvalidArguments) {
		t.Fatalf("empty search answered %v", err)
	}
}

func TestTopologyQueryValidation(t *testing.T) {
	service := topologyService(t)
	ctx := pinInventory(t.Context(), topologyGeneration(topologyShop(), nil))
	for _, query := range []TopologyQuery{
		{Level: "flat"},
		{Namespace: "shop"},
		{Level: TopologyLevelGroups},
		{Level: TopologyLevelGroups, Namespace: "shop", Ref: "Deployment/shop/web"},
		{Level: TopologyLevelGroups, Namespace: "bad/name"},
		{Level: TopologyLevelFocus},
		{Level: TopologyLevelFocus, Ref: "Deployment/shop"},
		{Level: TopologyLevelFocus, Ref: "Node//node-1"},
		{Level: TopologyLevelFocus, Ref: "Deployment/shop/web", Namespace: "payments"},
		{Kinds: []string{"Widget"}},
	} {
		if _, err := service.Topology(ctx, query); !errors.Is(err, ErrInvalidArguments) {
			t.Errorf("%+v answered %v", query, err)
		}
	}
}

func TestProjectionNamesCrossNamespaceRouteAndExternalNameTargets(t *testing.T) {
	service := NewService(nil, Scope{ClusterID: "routes"}, 0)
	route := service.projectResource(ResourceDefinition{ID: "gateway.networking.k8s.io~v1~httproutes", Group: "gateway.networking.k8s.io", Version: "v1", Resource: "httproutes", Kind: "HTTPRoute", Namespaced: true},
		map[string]any{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute", "metadata": map[string]any{"name": "web", "namespace": "shop", "uid": "route"}, "spec": map[string]any{
			"parentRefs": []any{map[string]any{"name": "edge", "namespace": "infra"}, map[string]any{"name": "local"}},
			"rules":      []any{map[string]any{"backendRefs": []any{map[string]any{"name": "api", "namespace": "payments"}, map[string]any{"name": "web"}, map[string]any{"name": "same", "namespace": "shop"}}}},
		}})
	if got := strings.Join(indexRecord(route).References["linked_refs"], ","); got != "Gateway/infra/edge,Service/payments/api" {
		t.Fatalf("route linked refs = %s", got)
	}
	for host, want := range map[string]string{"web.shop.svc.cluster.local": "Service/shop/web", "web.shop.svc": "Service/shop/web", "web.shop.svc.corp.example.": "Service/shop/web", "api.example.com": ""} {
		external := service.projectResource(ResourceDefinition{ID: "core~v1~services", Version: "v1", Resource: "services", Kind: "Service", Namespaced: true},
			map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "alias", "namespace": "payments", "uid": "alias"}, "spec": map[string]any{"type": "ExternalName", "externalName": host}})
		if got := strings.Join(indexRecord(external).References["linked_refs"], ","); got != want {
			t.Errorf("externalName %s linked refs = %q, want %q", host, got, want)
		}
	}
}

// The map read from a stored inventory, in memory or in Postgres, is the map
// of the generation that was published.
func TestTopologyFromStoredInventoryMatchesAcrossStores(t *testing.T) {
	generation := topologyGeneration(topologyShop(), map[string]kubeindex.KindStatus{"Secret": {State: "error", Error: "forbidden", Partial: true, ObservedAt: time.Now().UTC()}})
	queries := []TopologyQuery{{}, {Level: TopologyLevelGroups, Namespace: "shop"}, {Level: TopologyLevelGroups, Namespace: "shop", Group: "storefront"}, {Level: TopologyLevelFocus, Ref: "Pod/shop/web-7d9-b"}}
	service := topologyService(t)
	answer := func(generation inventoryGeneration) []string {
		t.Helper()
		answers := []string{}
		for _, query := range queries {
			topology, err := service.Topology(pinInventory(t.Context(), generation), query)
			if err != nil {
				t.Fatal(err)
			}
			topology.Sync = SyncStatus{}
			encoded, err := json.Marshal(topology)
			if err != nil {
				t.Fatal(err)
			}
			answers = append(answers, string(encoded))
		}
		return answers
	}
	want := answer(generation)
	for _, backend := range []string{"memory", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var provider storage.Provider = storage.NewMemory()
			if backend == "postgres" {
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN not set: the Postgres store was not checked")
				}
				postgres, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = postgres.Close() })
				provider = postgres
			}
			scope := Scope{OrgID: fmt.Sprintf("topology-%s-%d", backend, time.Now().UnixNano()), ClusterID: "cluster", CredentialID: "epoch"}
			seedStoredInventory(t, provider, scope, generation)
			stored, _, err := readInventoryGeneration(provider, scope, "")
			if err != nil {
				t.Fatal(err)
			}
			for position, got := range answer(stored) {
				if got != want[position] {
					t.Fatalf("%+v from the %s store:\n got %s\nwant %s", queries[position], backend, got, want[position])
				}
			}
		})
	}
}

// An Enterprise deployment reads its licensed org's inventory first and the
// default org's after it; an org outside that list reads nothing.
func TestTopologyReadsTheLicensedOrgThenDefault(t *testing.T) {
	provider := storage.NewMemory()
	records := append(topologyShop(), kubeindex.Record{UID: "physical", Kind: "Namespace", Name: "kube-system"})
	endpoint := inventoryProjectionEndpoint(t)
	// The default org's generation was published under this same credential,
	// as an OSS deployment upgraded to Enterprise leaves it.
	seeder := newTestService(t, endpoint, Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "epoch"})
	seeder.SetChangeStorage(provider)
	lease, owned, err := seeder.claimInventory(t.Context(), provider, "seed-owner")
	if err != nil || !owned {
		t.Fatalf("seed claim: owned=%v err=%v", owned, err)
	}
	generation := topologyGeneration(records, nil)
	if err := lease.publish(t.Context(), seeder, &generation); err != nil {
		t.Fatal(err)
	}
	if err := lease.release(); err != nil {
		t.Fatal(err)
	}
	service := newTestService(t, endpoint, Scope{OrgID: "licensed", ClusterID: "cluster", CredentialID: "epoch"})
	service.SetChangeStorage(provider)
	service.readOrgs = []string{"licensed", "default"}
	topology, err := service.Topology(t.Context(), TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	cardByID(t, topology, "app:shop/storefront")
	foreign := service.Scoped(Scope{OrgID: "foreign", ClusterID: "cluster", CredentialID: "epoch"})
	if topology, err := foreign.Topology(t.Context(), TopologyQuery{}); err == nil && len(topology.Cards) > 0 {
		t.Fatalf("an org outside the read list drew %v", topologyCardIDs(topology))
	}
}

// Links into a namespace from another one are drawn on the groups and focus
// levels, with the far end as an external card.
func TestTopologyDrawsLinksComingInFromOtherNamespaces(t *testing.T) {
	service := topologyService(t)
	ctx := pinInventory(t.Context(), topologyGeneration(topologyShop(), nil))
	groups, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	edges := topologyEdgeIDs(groups)
	for _, id := range []string{"res:Service/payments/storefront>app:shop/storefront:routes-to", "res:HTTPRoute/payments/checkout>app:shop/storefront:routes-to"} {
		if edges[id] != 1 {
			t.Errorf("inbound line %s missing; lines=%v", id, edges)
		}
	}
	for _, id := range []string{"res:Service/payments/storefront", "res:HTTPRoute/payments/checkout"} {
		if card := cardByID(t, groups, id); !card.External || card.Ref != strings.TrimPrefix(id, "res:") {
			t.Fatalf("inbound far end = %+v", card)
		}
	}
	payments, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "payments"})
	if err != nil {
		t.Fatal(err)
	}
	if edges := topologyEdgeIDs(payments); edges["res:HTTPRoute/shop/payments>app:payments/api:routes-to"] != 1 {
		t.Fatalf("the shop route into payments was not drawn: %v", edges)
	}
	focus, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "Service/shop/web"})
	if err != nil {
		t.Fatal(err)
	}
	if hop := cardByID(t, focus, "res:Service/payments/storefront").Hop; hop == nil || *hop != 1 {
		t.Fatalf("inbound ExternalName one hop from the focus = %v", hop)
	}
	if edges := topologyEdgeIDs(focus); edges["res:HTTPRoute/payments/checkout>res:Service/shop/web:routes-to"] != 1 {
		t.Fatalf("focus lines = %v", edges)
	}
}

func TestTopologyInboundIndexIsSortedAndSkipsSameNamespace(t *testing.T) {
	records := []kubeindex.Record{
		{UID: "a", Kind: "Service", Namespace: "a", Name: "alias", References: map[string][]string{"linked_refs": {"Service/shop/web"}}},
		{UID: "b", Kind: "HTTPRoute", Namespace: "b", Name: "route", References: map[string][]string{"linked_refs": {"Service/shop/web", "Service/b/self"}}},
	}
	links := topologyInboundIndex(records)
	got := []string{}
	for _, link := range links["shop"] {
		got = append(got, link.source+">"+link.kind+"/"+link.name)
	}
	if strings.Join(got, ",") != "HTTPRoute/b/route>Service/web,Service/a/alias>Service/web" {
		t.Fatalf("inbound links = %v", got)
	}
	if len(links["b"]) != 0 {
		t.Fatalf("index = %+v", links)
	}
}

// A not-read card ends a path: resources that each reference an unread kind,
// or each take links in from an unreadable namespace, are not neighbours.
func TestTopologyFocusStopsAtNotReadCards(t *testing.T) {
	records := topologyShop()
	for position := range records {
		if records[position].Kind == "Deployment" && records[position].Name == "worker" {
			records[position].References = map[string][]string{"secrets": {"worker-secret"}}
		}
	}
	service := topologyService(t)
	ctx := pinInventory(t.Context(), topologyGeneration(records, map[string]kubeindex.KindStatus{"Secret": {State: "error", Error: "forbidden", Partial: true, ObservedAt: time.Now().UTC()}}))
	focus, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "Deployment/shop/web"})
	if err != nil {
		t.Fatal(err)
	}
	if hop := cardByID(t, focus, "notread:shop/Secret").Hop; hop == nil || *hop != 1 {
		t.Fatalf("not-read Secret card hop = %v", hop)
	}
	if ids := topologyCardIDs(focus); slices.Contains(ids, "res:Deployment/shop/worker") {
		t.Fatalf("worker was reached through the shared not-read Secret card: %v", ids)
	}

	// billing in shop takes a link in from payments, as web does.
	records = topologyShop()
	for position := range records {
		if records[position].Name == "checkout" {
			records[position].References = map[string][]string{"linked_refs": {"Service/shop/billing", "Service/shop/web"}}
		}
	}
	records = append(records, kubeindex.Record{UID: "Service-shop-billing", Kind: "Service", Namespace: "shop", Name: "billing"})
	service, ctx = namespaceOnlyTopology(t, records)
	focus, err = service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "Service/shop/web"})
	if err != nil {
		t.Fatal(err)
	}
	if hop := cardByID(t, focus, "notread:shop/"+TopologyOtherNamespaces).Hop; hop == nil || *hop != 1 {
		t.Fatalf("other-namespaces card hop = %v", hop)
	}
	if ids := topologyCardIDs(focus); slices.Contains(ids, "res:Service/shop/billing") {
		t.Fatalf("billing was reached through the shared other-namespaces card: %v", ids)
	}
}

// Opening an app with a kind filter answers the app, never "gone".
func TestTopologyOpenAppWithAKindFilterIsNotGone(t *testing.T) {
	service := topologyService(t)
	ctx := pinInventory(t.Context(), topologyGeneration(topologyShop(), nil))
	if _, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop", Group: "storefront", Kinds: []string{"Ingress"}}); err != nil {
		t.Fatalf("an existing app filtered to Ingress answered %v", err)
	}
	deployments, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop", Group: "storefront", Kinds: []string{"Deployment"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(topologyCardIDs(deployments), ","); got != "res:Deployment/shop/web" {
		t.Fatalf("storefront filtered to Deployments = %s", got)
	}
}

// Only the namespaces level says whether the reader reads cluster-wide; a
// namespace-scoped answer cannot know, so it does not claim it.
func TestTopologyClusterWideOnlyOnTheNamespacesLevel(t *testing.T) {
	service, ctx := namespaceOnlyTopology(t, topologyShop())
	for _, query := range []TopologyQuery{{Level: TopologyLevelGroups, Namespace: "shop"}, {Level: TopologyLevelFocus, Ref: "Service/shop/web"}} {
		topology, err := service.Topology(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(topology)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "cluster_wide") || strings.Contains(string(encoded), "readable_namespaces") {
			t.Fatalf("%+v claims a reading scope: %s", query, encoded)
		}
	}
	namespaces, err := service.Topology(ctx, TopologyQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if encoded, _ := json.Marshal(namespaces); !strings.Contains(string(encoded), `"cluster_wide":false`) {
		t.Fatalf("namespaces level = %s", encoded)
	}
}

// Search keeps only the best results while scanning, in the same order a
// sort of every match gives.
func TestTopologySearchKeepsTheBestInSortedOrder(t *testing.T) {
	records := []kubeindex.Record{}
	for position := range 300 {
		name := []string{"cart", "cart-%03d", "my-cart-%03d", "other-%03d"}[position%4]
		if strings.Contains(name, "%") {
			name = fmt.Sprintf(name, (position*37)%300)
		}
		kind := []string{"Deployment", "Service", "ConfigMap"}[position%3]
		records = append(records, kubeindex.Record{UID: fmt.Sprintf("%s-%d", kind, position), Kind: kind, Namespace: fmt.Sprintf("ns-%d", position%7), Name: name})
	}
	type ranked struct {
		rank int
		ref  string
	}
	reference := []ranked{}
	for _, record := range records {
		rank := -1
		switch name := record.Name; {
		case name == "cart":
			rank = 0
		case strings.HasPrefix(name, "cart"):
			rank = 1
		case strings.Contains(name, "cart"):
			rank = 2
		}
		if rank >= 0 {
			reference = append(reference, ranked{rank, topologyRef(record.Kind, record.Namespace, record.Name)})
		}
	}
	slices.SortFunc(reference, func(left, right ranked) int {
		if left.rank != right.rank {
			return left.rank - right.rank
		}
		return strings.Compare(left.ref, right.ref)
	})
	want := []string{}
	for _, item := range reference[:TopologyMaxSearch] {
		want = append(want, item.ref)
	}
	service := topologyService(t)
	search, err := service.SearchTopology(pinInventory(t.Context(), topologyGeneration(records, nil)), "cart")
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, item := range search.Items {
		got = append(got, item.Ref)
	}
	if !slices.Equal(got, want) || !search.Truncated {
		t.Fatalf("search\n got %v\nwant %v truncated=%v", got, want, search.Truncated)
	}
}

// When the links in from other namespaces cannot be read, the answer is
// partial and names the store, never silently missing those links.
func TestTopologyInboundReadFailureIsPartial(t *testing.T) {
	t.Parallel()
	service := topologyService(t)
	service.topologyInboundRead = func(context.Context, ...string) (kubeindex.Snapshot, kubeindex.Status, error) {
		return kubeindex.Snapshot{}, kubeindex.Status{}, &storeFailure{cause: errors.New("dial tcp 10.0.0.7:5432: connect: connection refused")}
	}
	ctx := pinInventory(t.Context(), topologyGeneration(topologyShop(), nil))
	topology, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	if !topology.Sync.Partial || !slices.Contains(topology.NotRead, TopologyNotRead{Kind: TopologyOtherNamespaces, Reason: "history_store_unavailable"}) {
		t.Fatalf("sync=%+v not_read=%v", topology.Sync, topology.NotRead)
	}
	if ids := topologyCardIDs(topology); slices.Contains(ids, "res:Service/payments/storefront") {
		t.Fatalf("an inbound link was drawn from a failed read: %v", ids)
	}
}

// When proving which namespaces this reader may read fails for a reason other
// than a denial, the inbound links are not named, and the answer says what
// failed: the cluster's error or its timeout, never a sync still loading.
func TestTopologyInboundAuthorityFailureNamesItsCause(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		fail func(http.ResponseWriter, *http.Request, <-chan struct{})
		want string
	}{
		{"server error", func(w http.ResponseWriter, _ *http.Request, _ <-chan struct{}) {
			http.Error(w, "internal error", http.StatusInternalServerError)
		}, "read_failed"},
		{"timeout", func(_ http.ResponseWriter, r *http.Request, release <-chan struct{}) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}, "operation_budget_exhausted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/apis/authentication.k8s.io/v1/selfsubjectreviews":
					http.NotFound(w, r)
				case strings.Contains(r.URL.Path, "/namespaces/"):
					writeJSON(w, map[string]any{"apiVersion": "v1", "kind": "List", "items": []any{}})
				default:
					// Only the whole-cluster proof behind the inbound links fails.
					test.fail(w, r, release)
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })
			service := newTestService(t, server.URL, Scope{OrgID: "default", ClusterID: "cluster"})
			ctx := pinInventory(t.Context(), topologyGeneration(topologyShop(), nil))
			topology, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop"})
			if err != nil {
				t.Fatal(err)
			}
			if !topology.Sync.Partial || !slices.Contains(topology.NotRead, TopologyNotRead{Kind: TopologyOtherNamespaces, Reason: test.want}) {
				t.Fatalf("sync=%+v not_read=%v, want reason %s", topology.Sync, topology.NotRead, test.want)
			}
			encoded, err := json.Marshal(topology)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "payments/storefront") || strings.Contains(string(encoded), "payments/checkout") || strings.Contains(string(encoded), "inventory_not_ready") {
				t.Fatalf("an unproved inbound link named its source, or the wrong cause: %s", encoded)
			}
		})
	}
}

func TestProjectedVolumeSourcesAreUsesOfTheirConfigMapsAndSecrets(t *testing.T) {
	service := NewService(nil, Scope{ClusterID: "projected"}, 0)
	projected := service.projectResource(ResourceDefinition{ID: "core~v1~pods", Version: "v1", Resource: "pods", Kind: "Pod", Namespaced: true},
		map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "api-1", "namespace": "shop", "uid": "pod", "labels": map[string]any{"app": "api"}}, "spec": map[string]any{
			"containers": []any{map[string]any{"name": "app"}},
			"volumes": []any{
				map[string]any{"name": "kube-api-access-x1", "projected": map[string]any{"sources": []any{
					map[string]any{"serviceAccountToken": map[string]any{"path": "token"}},
					map[string]any{"configMap": map[string]any{"name": "kube-root-ca.crt", "items": []any{map[string]any{"key": "ca.crt", "path": "ca.crt"}}}},
					map[string]any{"downwardAPI": map[string]any{"items": []any{map[string]any{"path": "namespace"}}}},
				}}},
				map[string]any{"name": "settings", "projected": map[string]any{"sources": []any{
					map[string]any{"configMap": map[string]any{"name": "api-config"}},
					map[string]any{"secret": map[string]any{"name": "api-credentials"}},
				}}},
				map[string]any{"name": "plain", "configMap": map[string]any{"name": "api-plain"}},
			},
		}})
	pod := indexRecord(projected)
	if got := strings.Join(pod.References["config_maps"], ","); got != "api-config,api-plain,kube-root-ca.crt" {
		t.Fatalf("pod config map uses = %s", got)
	}
	if got := strings.Join(pod.References["secrets"], ","); got != "api-credentials" {
		t.Fatalf("pod secret uses = %s", got)
	}
	record := func(kind, name string) kubeindex.Record {
		return kubeindex.Record{UID: kind + "-" + name, Kind: kind, Namespace: "shop", Name: name}
	}
	rootCA, config, credentials := record("ConfigMap", "kube-root-ca.crt"), record("ConfigMap", "api-config"), record("Secret", "api-credentials")
	unused := record("ConfigMap", "nothing-mounts-this")
	records := []kubeindex.Record{pod, rootCA, config, credentials, unused}
	linked := map[string]bool{}
	for _, edge := range kubegraph.Build(kubeindex.Snapshot{Records: records}, 500).Edges {
		switch pod.UID {
		case edge.From:
			linked[edge.To] = true
		case edge.To:
			linked[edge.From] = true
		}
	}
	for _, used := range []kubeindex.Record{rootCA, config, credentials} {
		if !linked[used.UID] {
			t.Errorf("no link from the Pod to %s/%s, mounted through a projected volume", used.Kind, used.Name)
		}
	}
	units := buildTopologyUnits(records, "shop", nil, nil, time.Now())
	for _, used := range []kubeindex.Record{rootCA, config, credentials} {
		if got := units.keys[used.UID] + "/" + units.sources[used.UID]; got == "~unattached/unattached" {
			t.Errorf("%s/%s, mounted through a projected volume, is unattached", used.Kind, used.Name)
		}
	}
	if got := units.keys[unused.UID] + "/" + units.sources[unused.UID]; got != "~unattached/unattached" {
		t.Errorf("a ConfigMap no Pod mounts is grouped as %s, want unattached", got)
	}
}

// Every Pod mounts kube-root-ca.crt, so it relates to every app. It stands on
// its own card on the groups map, never inside the first app, which would draw
// that app configuring every other one; a ConfigMap one app uses stays in it.
func TestConfigurationSeveralAppsUseIsNotFoldedIntoOneOfThem(t *testing.T) {
	record := func(kind, name, app string, configMaps ...string) kubeindex.Record {
		out := kubeindex.Record{UID: kind + "-" + name, Kind: kind, Namespace: "shop", Name: name}
		if app != "" {
			out.Labels = map[string]string{"app": app}
		}
		if len(configMaps) > 0 {
			out.References = map[string][]string{"config_maps": configMaps}
		}
		return out
	}
	rootCA, own := record("ConfigMap", "kube-root-ca.crt", ""), record("ConfigMap", "api-settings", "")
	records := []kubeindex.Record{rootCA, own,
		record("Pod", "api-1", "api", "api-settings", "kube-root-ca.crt"),
		record("Pod", "cart-1", "cart", "kube-root-ca.crt"),
		record("Pod", "web-1", "web", "kube-root-ca.crt"),
	}
	units := buildTopologyUnits(records, "shop", nil, nil, time.Now())
	if got := units.keys[rootCA.UID] + "/" + units.sources[rootCA.UID]; got != "kube-root-ca.crt/self" {
		t.Errorf("kube-root-ca.crt, used by three apps, is keyed %s", got)
	}
	if got := units.keys[own.UID] + "/" + units.sources[own.UID]; got != "api/related" {
		t.Errorf("a ConfigMap only api uses is keyed %s, want api/related", got)
	}
	_, edges, err := topologyGroups(kubeindex.Snapshot{Records: records}, TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop"}, nil, nil, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	apps := map[string]bool{"app:shop/api": true, "app:shop/cart": true, "app:shop/web": true}
	shared := 0
	for _, edge := range edges {
		if apps[edge.From] && apps[edge.To] {
			t.Errorf("two apps are linked through configuration they share: %s", edge.ID)
		}
		if edge.From == "app:shop/~unattached" || edge.To == "app:shop/~unattached" {
			t.Errorf("a used ConfigMap is drawn as unattached: %s", edge.ID)
		}
		if edge.From == "app:shop/kube-root-ca.crt" || edge.To == "app:shop/kube-root-ca.crt" {
			shared++
		}
	}
	if shared != 3 {
		t.Errorf("kube-root-ca.crt links to %d apps, want 3: %+v", shared, edges)
	}
}

// A ConfigMap and a Secret with the same name, each used by several apps, are
// two different things: each keeps its own card, keyed by its kind, in
// whichever order the inventory lists them.
func TestSharedConfigMapAndSecretWithOneNameKeepTheirOwnCards(t *testing.T) {
	pod := func(name, app string) kubeindex.Record {
		return kubeindex.Record{UID: "Pod-" + name, Kind: "Pod", Namespace: "shop", Name: name, Labels: map[string]string{"app": app},
			References: map[string][]string{"config_maps": {"app-settings"}, "secrets": {"app-settings"}}}
	}
	configMap := kubeindex.Record{UID: "ConfigMap-app-settings", Kind: "ConfigMap", Namespace: "shop", Name: "app-settings"}
	secret := kubeindex.Record{UID: "Secret-app-settings", Kind: "Secret", Namespace: "shop", Name: "app-settings"}
	for _, records := range [][]kubeindex.Record{
		{configMap, secret, pod("api-1", "api"), pod("cart-1", "cart")},
		{secret, configMap, pod("cart-1", "cart"), pod("api-1", "api")},
	} {
		units := buildTopologyUnits(records, "shop", nil, nil, time.Now())
		if got := units.keys[configMap.UID] + "/" + units.sources[configMap.UID]; got != "configmap-app-settings/self" {
			t.Errorf("the shared ConfigMap is keyed %s, want configmap-app-settings/self", got)
		}
		if got := units.keys[secret.UID] + "/" + units.sources[secret.UID]; got != "secret-app-settings/self" {
			t.Errorf("the shared Secret is keyed %s, want secret-app-settings/self", got)
		}
	}
}

// kind_counts covers every resource the view holds, by kind, whatever the
// kinds filter draws, on every level. No kind is listed with nothing in it.
func TestTopologyKindCountsCoverTheWholeView(t *testing.T) {
	service := topologyService(t)
	records := []kubeindex.Record{{UID: "svc", Kind: "Service", Namespace: "batch", Name: "workers", Selector: map[string]string{"app": "worker"}}}
	for position := range 304 {
		name := fmt.Sprintf("job-%03d", position)
		records = append(records, kubeindex.Record{UID: name, Kind: "Pod", Namespace: "batch", Name: name, Labels: map[string]string{"app": fmt.Sprintf("worker-%03d", position)}, Phase: "Running", ReadyStatus: "True"})
	}
	records = append(records, kubeindex.Record{UID: "cfg", Kind: "ConfigMap", Namespace: "batch", Name: "settings"})
	ctx := pinInventory(t.Context(), topologyGeneration(records, nil))
	whole := map[string]int{"Pod": 304, "Service": 1, "ConfigMap": 1}
	for _, query := range []TopologyQuery{
		{Level: TopologyLevelNamespaces},
		{Level: TopologyLevelNamespaces, Kinds: []string{"Service"}},
		{Level: TopologyLevelGroups, Namespace: "batch"},
		{Level: TopologyLevelGroups, Namespace: "batch", Kinds: []string{"Pod"}},
	} {
		view, err := service.Topology(ctx, query)
		if err != nil || !maps.Equal(view.KindCounts, whole) {
			t.Fatalf("%+v kind_counts = %v (%v), want %v", query, view.KindCounts, err, whole)
		}
	}
	filtered, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "batch", Kinds: []string{"Service"}})
	if err != nil || len(filtered.Cards) != 1 {
		t.Fatalf("the filter must still narrow the cards: %d (%v)", len(filtered.Cards), err)
	}
	// One Service in front of every Pod: its focus holds them all.
	for position := range records {
		if records[position].Kind == "Pod" {
			records[position].Labels = map[string]string{"app": "worker"}
		}
	}
	focus, err := service.Topology(pinInventory(t.Context(), topologyGeneration(records, nil)), TopologyQuery{Level: TopologyLevelFocus, Ref: "Service/batch/workers", Kinds: []string{"Service"}})
	if err != nil || !maps.Equal(focus.KindCounts, map[string]int{"Pod": 304, "Service": 1}) {
		t.Fatalf("focus kind_counts = %v (%v), want the Service and every Pod it selects", focus.KindCounts, err)
	}
	encoded, _ := json.Marshal(focus)
	if !strings.Contains(string(encoded), `"kind_counts":{`) {
		t.Fatalf("the answer encodes %.300s, want kind_counts", encoded)
	}
}

// not_read_kinds names the kinds the credential may not read, and only those;
// their cards still carry no names.
func TestTopologyNotReadKindsNameWhatTheCredentialCannotRead(t *testing.T) {
	service := topologyService(t)
	records := topologyShop()
	for position := range records {
		if records[position].Kind == "Deployment" && records[position].Name == "worker" {
			records[position].References = map[string][]string{"secrets": {"worker-secret"}}
		}
	}
	now := time.Now().UTC()
	ctx := pinInventory(t.Context(), topologyGeneration(records, map[string]kubeindex.KindStatus{
		"Secret":      {State: "error", Error: "forbidden", Partial: true, ObservedAt: now},
		"CronJob":     {State: "error", Error: "unauthorized", Partial: true, ObservedAt: now},
		"StatefulSet": {State: "pending"},
	}))
	view, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "shop", Group: "worker"})
	if err != nil || !slices.Equal(view.NotReadKinds, []string{"CronJob", "Secret"}) {
		t.Fatalf("not_read_kinds = %v (%v), want CronJob and Secret", view.NotReadKinds, err)
	}
	if card := cardByID(t, view, "notread:shop/Secret"); card.Name != "Secret" || card.Ref != "" {
		t.Fatalf("a not-read card carries a name: %+v", card)
	}
	readable, err := service.Topology(pinInventory(t.Context(), topologyGeneration(topologyShop(), nil)), TopologyQuery{})
	encoded, _ := json.Marshal(readable)
	if err != nil || !strings.Contains(string(encoded), `"not_read_kinds":[]`) {
		t.Fatalf("a fully readable view encodes %.300s (%v), want an empty not_read_kinds", encoded, err)
	}
}

// chainRecord builds a record in namespace chain, owned by owner when given.
func chainRecord(kind, name string, owner *kubeindex.Record) kubeindex.Record {
	record := kubeindex.Record{UID: kind + "-" + name, Kind: kind, Namespace: "chain", Name: name, Phase: "Running", ReadyStatus: "True"}
	if owner != nil {
		record.Owners = []kubeindex.OwnerRef{{Kind: owner.Kind, Namespace: owner.Namespace, Name: owner.Name, UID: owner.UID, Controller: true, ControllerKnown: true}}
	}
	return record
}

// crashing marks a Pod as crash-looping, which the broken marker reports.
func crashing(record kubeindex.Record) kubeindex.Record {
	record.Containers = []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", RestartCount: 7}}
	return record
}

// topologyCardsOf returns the answer's cards of one type, by id.
func topologyCardsOf(topology Topology, kind, cardType string) map[string]TopologyCard {
	cards := map[string]TopologyCard{}
	for _, card := range topology.Cards {
		if card.Kind == kind && card.Type == cardType {
			cards[card.ID] = card
		}
	}
	return cards
}

// A workload with hundreds of Pods draws at most 30 of them, every broken one
// kept, and one card that counts the rest; the view still counts every Pod.
func TestTopologyFocusChainBoundsPodsAndKeepsTheBrokenOnes(t *testing.T) {
	service := topologyService(t)
	deployment := chainRecord("Deployment", "big", nil)
	deployment.Replicas, deployment.Ready = 500, 497
	replicaSet := chainRecord("ReplicaSet", "big-5f6", &deployment)
	replicaSet.Replicas = 500
	daemonSet := chainRecord("DaemonSet", "agent", nil)
	records := []kubeindex.Record{deployment, replicaSet, daemonSet}
	broken := map[string]bool{}
	for position := range 500 {
		pod := chainRecord("Pod", fmt.Sprintf("big-5f6-%03d", position), &replicaSet)
		if position == 100 || position == 250 || position == 499 {
			pod = crashing(pod)
			broken["res:Pod/chain/"+pod.Name] = true
		}
		records = append(records, pod)
	}
	for position := range 300 {
		pod := chainRecord("Pod", fmt.Sprintf("agent-%03d", position), &daemonSet)
		if position == 299 {
			pod = crashing(pod)
			broken["res:Pod/chain/"+pod.Name] = true
		}
		records = append(records, pod)
	}
	ctx := pinInventory(t.Context(), topologyGeneration(records, nil))
	for _, test := range []struct {
		ref, more string
		hidden    int
		broken    []string
	}{
		{"Deployment/chain/big", "more:Deployment/chain/big/Pod", 470, []string{"res:Pod/chain/big-5f6-100", "res:Pod/chain/big-5f6-250", "res:Pod/chain/big-5f6-499"}},
		{"DaemonSet/chain/agent", "more:DaemonSet/chain/agent/Pod", 270, []string{"res:Pod/chain/agent-299"}},
	} {
		view, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: test.ref})
		if err != nil {
			t.Fatal(err)
		}
		pods := topologyCardsOf(view, "Pod", TopologyCardResource)
		if len(pods) != TopologyMaxChainItems {
			t.Fatalf("%s draws %d Pods, want %d", test.ref, len(pods), TopologyMaxChainItems)
		}
		for _, id := range test.broken {
			if card, ok := pods[id]; !ok || card.Broken != 1 || card.Status != "CrashLoopBackOff" || card.Restarts == nil || *card.Restarts != 7 {
				t.Fatalf("%s left out or misdrew the broken Pod %s: %+v", test.ref, id, card)
			}
		}
		more := cardByID(t, view, test.more)
		if more.Type != TopologyCardMore || more.Kind != "Pod" || more.Count != test.hidden || more.Broken != 0 || more.Parent != "res:"+test.ref {
			t.Fatalf("%s more card = %+v, want %d healthy Pods", test.ref, more, test.hidden)
		}
		if topologyEdgeIDs(view)["res:"+test.ref+">"+test.more+":owns"] != 1 {
			t.Fatalf("%s draws no line to its more card", test.ref)
		}
		if view.KindCounts["Pod"] != TopologyMaxChainItems+test.hidden {
			t.Fatalf("%s kind_counts = %v, want every Pod counted once", test.ref, view.KindCounts)
		}
	}
}

// A Deployment's chain draws its live ReplicaSets, both during a rollout, and
// folds the ones scaled to zero into one older revisions card. Each Pod names
// its ReplicaSet and has a line from it, and one from the Deployment that a
// map hiding ReplicaSets draws instead.
func TestTopologyFocusChainDrawsLiveReplicaSetsAndFoldsOlderRevisions(t *testing.T) {
	service := topologyService(t)
	build := func(live map[int]int32) []kubeindex.Record {
		deployment := chainRecord("Deployment", "web", nil)
		records := []kubeindex.Record{deployment}
		for position := range 10 {
			replicaSet := chainRecord("ReplicaSet", fmt.Sprintf("web-rs%d", position), &deployment)
			replicaSet.CreatedAt = time.Date(2026, 1, 1+position, 0, 0, 0, 0, time.UTC)
			replicaSet.Replicas = live[position]
			records = append(records, replicaSet)
			for pod := range int(live[position]) {
				records = append(records, chainRecord("Pod", fmt.Sprintf("web-rs%d-%d", position, pod), &replicaSet))
			}
		}
		return records
	}
	for _, test := range []struct {
		name  string
		live  map[int]int32
		drawn []string
		older int
	}{
		{"one live and nine old", map[int]int32{9: 2}, []string{"res:ReplicaSet/chain/web-rs9"}, 9},
		{"a rollout in progress", map[int]int32{8: 1, 9: 2}, []string{"res:ReplicaSet/chain/web-rs8", "res:ReplicaSet/chain/web-rs9"}, 8},
		{"scaled to zero: the newest", map[int]int32{}, []string{"res:ReplicaSet/chain/web-rs9"}, 9},
	} {
		t.Run(test.name, func(t *testing.T) {
			view, err := service.Topology(pinInventory(t.Context(), topologyGeneration(build(test.live), nil)), TopologyQuery{Level: TopologyLevelFocus, Ref: "Deployment/chain/web"})
			if err != nil {
				t.Fatal(err)
			}
			replicaSets := slices.Sorted(maps.Keys(topologyCardsOf(view, "ReplicaSet", TopologyCardResource)))
			if !slices.Equal(replicaSets, test.drawn) {
				t.Fatalf("ReplicaSets drawn = %v, want %v", replicaSets, test.drawn)
			}
			older := cardByID(t, view, "older:Deployment/chain/web")
			if older.Type != TopologyCardOlderRevisions || older.Kind != "ReplicaSet" || older.Count != test.older {
				t.Fatalf("older revisions = %+v, want %d", older, test.older)
			}
			edges := topologyEdgeIDs(view)
			if edges["res:Deployment/chain/web>older:Deployment/chain/web:owns"] != 1 {
				t.Fatalf("no line to the older revisions: %v", edges)
			}
			if focus := cardByID(t, view, "res:Deployment/chain/web"); focus.Collapsed != nil {
				t.Fatalf("the focus still folds what its chain draws: %+v", focus.Collapsed)
			}
			pods := topologyCardsOf(view, "Pod", TopologyCardResource)
			want := 0
			for _, count := range test.live {
				want += int(count)
			}
			if len(pods) != want {
				t.Fatalf("Pods drawn = %d, want %d", len(pods), want)
			}
			for id, pod := range pods {
				parent := "res:ReplicaSet/chain/" + strings.Join(strings.Split(pod.Name, "-")[:2], "-")
				if pod.Parent != parent || edges[parent+">"+id+":owns"] != 1 || edges["res:Deployment/chain/web>"+id+":owns:via"] != 1 {
					t.Fatalf("Pod %s parent=%s lines=%v", id, pod.Parent, edges)
				}
			}
			for _, edge := range view.Edges {
				if strings.HasSuffix(edge.ID, ":via") && edge.Via != pods[edge.To].Parent {
					t.Fatalf("line %s passes via %q, want its Pod's ReplicaSet", edge.ID, edge.Via)
				}
			}
		})
	}
}

// Workload cards carry their ready and desired replicas, from the projected
// object through the index, on an open app and at focus. A value the object
// does not report reads 0. Pod cards carry their status and restarts.
func TestTopologyCardsCarryReplicaCountsFromTheIndex(t *testing.T) {
	service := topologyService(t)
	project := func(kind, resource string, spec, status map[string]any) kubeindex.Record {
		return indexRecord(service.projectResource(ResourceDefinition{ID: "apps~v1~" + resource, Group: "apps", Version: "v1", Resource: resource, Kind: kind, Namespaced: true},
			map[string]any{"apiVersion": "apps/v1", "kind": kind, "metadata": map[string]any{"name": "app-" + resource, "namespace": "chain", "uid": kind, "labels": map[string]any{"app": "app"}}, "spec": spec, "status": status}))
	}
	records := []kubeindex.Record{
		project("Deployment", "deployments", map[string]any{"replicas": float64(3)}, map[string]any{"readyReplicas": float64(2)}),
		project("StatefulSet", "statefulsets", map[string]any{"replicas": float64(2)}, map[string]any{"readyReplicas": float64(2)}),
		project("DaemonSet", "daemonsets", map[string]any{}, map[string]any{"desiredNumberScheduled": float64(5), "numberReady": float64(4)}),
		project("Job", "jobs", map[string]any{"completions": float64(3)}, map[string]any{"succeeded": float64(1), "failed": float64(2)}),
		project("ReplicaSet", "replicasets", map[string]any{}, map[string]any{}),
	}
	want := map[string]TopologyReplicas{
		"res:Deployment/chain/app-deployments": {Ready: 2, Desired: 3}, "res:StatefulSet/chain/app-statefulsets": {Ready: 2, Desired: 2},
		"res:DaemonSet/chain/app-daemonsets": {Ready: 4, Desired: 5}, "res:Job/chain/app-jobs": {Ready: 1, Desired: 3},
		"res:ReplicaSet/chain/app-replicasets": {Ready: 0, Desired: 0},
	}
	ctx := pinInventory(t.Context(), topologyGeneration(records, nil))
	app, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: "chain", Group: "app"})
	if err != nil {
		t.Fatal(err)
	}
	same := func(got *TopologyReplicas, want TopologyReplicas) bool {
		if got == nil || got.Ready != want.Ready || got.Desired != want.Desired || (got.Failed == nil) != (want.Failed == nil) {
			return false
		}
		return got.Failed == nil || *got.Failed == *want.Failed
	}
	failed := 2
	job := want["res:Job/chain/app-jobs"]
	job.Failed = &failed
	want["res:Job/chain/app-jobs"] = job
	for id, replicas := range want {
		if card := cardByID(t, app, id); !same(card.Replicas, replicas) {
			t.Errorf("open app %s replicas = %+v, want %+v", id, card.Replicas, replicas)
		}
		focus, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: strings.TrimPrefix(id, "res:")})
		if err != nil {
			t.Fatal(err)
		}
		if card := cardByID(t, focus, id); !same(card.Replicas, replicas) {
			t.Errorf("focus %s replicas = %+v, want %+v", id, card.Replicas, replicas)
		}
	}
	// A Job that reports no failed Pods still says 0, so the map can tell it
	// from a kind that has no failed count.
	quiet, err := service.Topology(pinInventory(t.Context(), topologyGeneration(topologyShop(), nil)), TopologyQuery{Level: TopologyLevelFocus, Ref: "Job/shop/nightly-1"})
	if err != nil {
		t.Fatal(err)
	}
	if encoded, _ := json.Marshal(cardByID(t, quiet, "res:Job/shop/nightly-1")); !strings.Contains(string(encoded), `"replicas":{"ready":0,"desired":0,"failed":0}`) {
		t.Fatalf("a Job with no failed count encodes %s", encoded)
	}
	encoded, _ := json.Marshal(cardByID(t, app, "res:ReplicaSet/chain/app-replicasets"))
	if !strings.Contains(string(encoded), `"replicas":{"ready":0,"desired":0}`) {
		t.Fatalf("a missing count is not encoded as 0: %s", encoded)
	}
	shop, err := service.Topology(pinInventory(t.Context(), topologyGeneration(topologyShop(), nil)), TopologyQuery{Level: TopologyLevelFocus, Ref: "Deployment/shop/web"})
	if err != nil {
		t.Fatal(err)
	}
	if pod := cardByID(t, shop, "res:Pod/shop/web-7d9-b"); pod.Status != "CrashLoopBackOff" || pod.Restarts == nil || *pod.Restarts != 4 || pod.Health != "warning" {
		t.Fatalf("crash-looping Pod card = %+v", pod)
	}
	if pod := cardByID(t, shop, "res:Pod/shop/web-7d9-a"); pod.Status != "Running" || pod.Restarts == nil || *pod.Restarts != 0 || pod.Health != "ok" {
		t.Fatalf("running Pod card = %+v", pod)
	}
}

// A chain kind the credential cannot read is one not-read card under the
// workload, never a workload with no Pods.
func TestTopologyFocusChainNamesKindsTheCredentialCannotRead(t *testing.T) {
	service := topologyService(t)
	records := slices.DeleteFunc(topologyShop(), func(record kubeindex.Record) bool { return record.Kind == "Pod" || record.Kind == "ReplicaSet" })
	now := time.Now().UTC()
	ctx := pinInventory(t.Context(), topologyGeneration(records, map[string]kubeindex.KindStatus{
		"Pod":        {State: "error", Error: "forbidden", Partial: true, ObservedAt: now},
		"ReplicaSet": {State: "error", Error: "unauthorized", Partial: true, ObservedAt: now},
	}))
	for ref, want := range map[string][]string{
		"Deployment/shop/web": {"ReplicaSet", "Pod"}, "StatefulSet/shop/db": {"Pod"}, "CronJob/shop/nightly": {"Pod"},
	} {
		view, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: ref})
		if err != nil {
			t.Fatal(err)
		}
		edges := topologyEdgeIDs(view)
		for _, kind := range want {
			card := cardByID(t, view, "notread:shop/"+kind)
			if card.Type != TopologyCardNotRead || card.Reason == "" || card.Ref != "" || edges["res:"+ref+">notread:shop/"+kind+":owns"] != 1 {
				t.Fatalf("%s: not-read %s card = %+v lines=%v", ref, kind, card, edges)
			}
		}
		if pods := topologyCardsOf(view, "Pod", TopologyCardResource); len(pods) != 0 {
			t.Fatalf("%s drew Pods it cannot read: %v", ref, pods)
		}
	}
}

// Each owner shape draws its chain: a CronJob its Jobs then their Pods; a Job
// its CronJob above and its Pods below; a StatefulSet its Pods; a Pod with no
// owner, or an owner the inventory lacks, no chain at all.
func TestTopologyFocusChainForEachOwnerShape(t *testing.T) {
	service := topologyService(t)
	records := append(topologyShop(),
		kubeindex.Record{UID: "Pod-shop-bare", Kind: "Pod", Namespace: "shop", Name: "bare", Phase: "Pending"},
		kubeindex.Record{UID: "Pod-shop-lost", Kind: "Pod", Namespace: "shop", Name: "lost-abc", Phase: "Running",
			Owners: []kubeindex.OwnerRef{{Kind: "ReplicaSet", Name: "lost", UID: "ReplicaSet-shop-lost", Controller: true, ControllerKnown: true}}},
	)
	ctx := pinInventory(t.Context(), topologyGeneration(records, nil))
	for _, test := range []struct {
		ref   string
		lines []string
	}{
		{"CronJob/shop/nightly", []string{"res:CronJob/shop/nightly>res:Job/shop/nightly-1:owns", "res:Job/shop/nightly-1>res:Pod/shop/nightly-1-x:owns", "res:CronJob/shop/nightly>res:Pod/shop/nightly-1-x:owns:via"}},
		{"Job/shop/nightly-1", []string{"res:CronJob/shop/nightly>res:Job/shop/nightly-1:owns", "res:Job/shop/nightly-1>res:Pod/shop/nightly-1-x:owns"}},
		{"Pod/shop/nightly-1-x", []string{"res:CronJob/shop/nightly>res:Job/shop/nightly-1:owns", "res:Job/shop/nightly-1>res:Pod/shop/nightly-1-x:owns", "res:CronJob/shop/nightly>res:Pod/shop/nightly-1-x:owns:via"}},
		{"StatefulSet/shop/db", []string{"res:StatefulSet/shop/db>res:Pod/shop/db-0:owns"}},
		{"Pod/shop/bare", nil},
		{"Pod/shop/lost-abc", nil},
	} {
		view, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: test.ref})
		if err != nil {
			t.Fatal(err)
		}
		owns := []string{}
		for _, edge := range view.Edges {
			if edge.Type == TopologyOwns {
				owns = append(owns, edge.ID)
			}
		}
		slices.Sort(owns)
		want := slices.Sorted(slices.Values(test.lines))
		if !slices.Equal(owns, want) {
			t.Errorf("%s owns lines = %v, want %v", test.ref, owns, want)
		}
	}
	via := cardByID(t, func() Topology {
		view, _ := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "CronJob/shop/nightly"})
		return view
	}(), "res:Pod/shop/nightly-1-x")
	if via.Parent != "res:Job/shop/nightly-1" {
		t.Fatalf("a CronJob's Pod names its parent %q, want its Job", via.Parent)
	}
}

// One resource is one card: a focused Pod or ReplicaSet draws its owners
// above it once, the Pods its owner folds stay folded, and the focus keeps
// its own card.
func TestTopologyFocusChainDrawsEachResourceOnce(t *testing.T) {
	service := topologyService(t)
	ctx := pinInventory(t.Context(), topologyGeneration(topologyShop(), nil))
	for ref, want := range map[string]string{
		"Pod/shop/web-7d9-b":      "res:Deployment/shop/web,res:Pod/shop/web-7d9-b,res:ReplicaSet/shop/web-7d9",
		"ReplicaSet/shop/web-7d9": "res:Deployment/shop/web,res:Pod/shop/web-7d9-a,res:Pod/shop/web-7d9-b,res:ReplicaSet/shop/web-7d9",
	} {
		view, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: ref})
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(view)
		var decoded struct {
			Cards []struct {
				ID  string `json:"id"`
				Hop *int   `json:"hop"`
			} `json:"cards"`
		}
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatal(err)
		}
		seen := map[string]int{}
		chain := []string{}
		for _, card := range decoded.Cards {
			seen[card.ID]++
			if seen[card.ID] > 1 {
				t.Fatalf("%s draws %s twice", ref, card.ID)
			}
			if strings.HasPrefix(card.ID, "res:Pod/") || strings.HasPrefix(card.ID, "res:ReplicaSet/") || strings.HasPrefix(card.ID, "res:Deployment/") {
				chain = append(chain, card.ID)
			}
			if card.ID == "res:"+ref && (card.Hop == nil || *card.Hop != 0) {
				t.Fatalf("%s focus card hop = %v", ref, card.Hop)
			}
		}
		if got := strings.Join(chain, ","); got != want {
			t.Errorf("%s chain = %s, want %s", ref, got, want)
		}
	}
}

// The focus folds the configuration the cluster injects, and any ConfigMap or
// Secret five or more workloads use, into one card with no line out to other
// apps. A ConfigMap two apps share stays its own card.
func TestTopologyFocusFoldsSharedConfigOnly(t *testing.T) {
	service := topologyService(t)
	deployment := func(name string, configMaps []string, secrets []string) []kubeindex.Record {
		workload := chainRecord("Deployment", name, nil)
		replicaSet := chainRecord("ReplicaSet", name+"-1", &workload)
		replicaSet.Replicas = 1
		records := []kubeindex.Record{workload, replicaSet}
		for _, suffix := range []string{"a", "b"} {
			pod := chainRecord("Pod", name+"-1-"+suffix, &replicaSet)
			pod.References = map[string][]string{"config_maps": configMaps}
			if len(secrets) > 0 {
				pod.References["secrets"] = secrets
			}
			records = append(records, pod)
		}
		return records
	}
	records := []kubeindex.Record{
		chainRecord("ConfigMap", "kube-root-ca.crt", nil), chainRecord("ConfigMap", "istio-ca-root-cert", nil),
		chainRecord("ConfigMap", "pair-settings", nil), chainRecord("Secret", "common", nil),
	}
	records = append(records, deployment("web", []string{"kube-root-ca.crt", "istio-ca-root-cert", "pair-settings"}, []string{"common"})...)
	records = append(records, deployment("api", []string{"kube-root-ca.crt", "pair-settings"}, []string{"common"})...)
	for _, name := range []string{"cart", "mail", "search", "stock"} {
		records = append(records, deployment(name, []string{"kube-root-ca.crt"}, []string{"common"})...)
	}
	ctx := pinInventory(t.Context(), topologyGeneration(records, nil))
	view, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "Deployment/chain/web"})
	if err != nil {
		t.Fatal(err)
	}
	shared := cardByID(t, view, "shared:chain")
	members := []string{}
	for _, member := range shared.Members {
		members = append(members, member.Ref)
	}
	if shared.Type != TopologyCardSharedConfig || shared.Count != 3 || strings.Join(members, ",") != "ConfigMap/chain/istio-ca-root-cert,ConfigMap/chain/kube-root-ca.crt,Secret/chain/common" {
		t.Fatalf("shared config card = %+v", shared)
	}
	edges := topologyEdgeIDs(view)
	if edges["shared:chain>res:Deployment/chain/web:configures"] == 0 || edges["res:ConfigMap/chain/pair-settings>res:Deployment/chain/web:configures"] == 0 {
		t.Fatalf("focus lines = %v", edges)
	}
	for _, id := range topologyCardIDs(view) {
		if strings.Contains(id, "kube-root-ca.crt") || strings.Contains(id, "Secret/chain/common") || id == "res:Deployment/chain/api" {
			t.Fatalf("the focus drew %s, which shared config reaches: %v", id, topologyCardIDs(view))
		}
	}
	if view.KindCounts["ConfigMap"] != 3 || view.KindCounts["Secret"] != 1 {
		t.Fatalf("kind_counts = %v, want the folded members counted", view.KindCounts)
	}
	// From a Pod, the Deployment above it is drawn too; shared config still
	// draws a line to the focus only.
	pod, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "Pod/chain/web-1-a"})
	if err != nil {
		t.Fatal(err)
	}
	cardByID(t, pod, "res:Deployment/chain/web")
	for _, edge := range pod.Edges {
		if (edge.From == "shared:chain" || edge.To == "shared:chain") && edge.To != "res:Pod/chain/web-1-a" {
			t.Fatalf("shared config draws a line out to %s", edge.ID)
		}
	}
	if topologyEdgeIDs(pod)["shared:chain>res:Pod/chain/web-1-a:configures"] == 0 {
		t.Fatalf("shared config draws no line to the focus Pod: %v", topologyEdgeIDs(pod))
	}
	// The shared Secret itself, in focus, shows every workload that uses it.
	common, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelFocus, Ref: "Secret/chain/common"})
	if err != nil {
		t.Fatal(err)
	}
	if deployments := topologyCardsOf(common, "Deployment", TopologyCardResource); len(deployments) != 6 {
		t.Fatalf("the shared Secret in focus shows %d workloads, want 6", len(deployments))
	}
}

// A CronJob with more Jobs than the chain draws keeps the newest Jobs, one
// card for the rest, and counts the Pods of those Jobs in the Pod "more" card.
func TestTopologyFocusChainBoundsJobsAndCountsTheirPods(t *testing.T) {
	service := topologyService(t)
	cronJob := chainRecord("CronJob", "report", nil)
	records := []kubeindex.Record{cronJob}
	total := TopologyMaxChainItems + 5
	for position := range total {
		job := chainRecord("Job", fmt.Sprintf("report-%03d", position), &cronJob)
		job.CreatedAt = time.Date(2026, 1, 1, position, 0, 0, 0, time.UTC)
		records = append(records, job, chainRecord("Pod", fmt.Sprintf("report-%03d-x", position), &job))
	}
	view, err := service.Topology(pinInventory(t.Context(), topologyGeneration(records, nil)), TopologyQuery{Level: TopologyLevelFocus, Ref: "CronJob/chain/report"})
	if err != nil {
		t.Fatal(err)
	}
	jobs := topologyCardsOf(view, "Job", TopologyCardResource)
	if len(jobs) != TopologyMaxChainItems {
		t.Fatalf("Jobs drawn = %d, want %d", len(jobs), TopologyMaxChainItems)
	}
	for position := range 5 {
		if _, drawn := jobs[fmt.Sprintf("res:Job/chain/report-%03d", position)]; drawn {
			t.Fatalf("an old Job report-%03d is drawn before a newer one", position)
		}
	}
	if more := cardByID(t, view, "more:CronJob/chain/report/Job"); more.Type != TopologyCardMore || more.Count != 5 {
		t.Fatalf("Job more card = %+v, want 5", more)
	}
	pods := topologyCardsOf(view, "Pod", TopologyCardResource)
	for id, pod := range pods {
		if _, drawn := jobs[pod.Parent]; !drawn {
			t.Fatalf("Pod %s hangs under %s, which is not drawn", id, pod.Parent)
		}
	}
	if more := cardByID(t, view, "more:CronJob/chain/report/Pod"); len(pods) != TopologyMaxChainItems || more.Count != 5 {
		t.Fatalf("Pods drawn = %d, Pod more card = %+v; want 30 and 5", len(pods), more)
	}
	if view.KindCounts["Job"] != total || view.KindCounts["Pod"] != total {
		t.Fatalf("kind_counts = %v, want %d Jobs and Pods", view.KindCounts, total)
	}
}

// Namespace and app cards count, by kind, the cards the next level draws: a
// Pod with no owner, or with an owner the inventory lacks, is its own card;
// a Pod its DaemonSet holds is not.
func TestTopologyUnitCountsNameWhatTheNextLevelDraws(t *testing.T) {
	service := topologyService(t)
	labelled := func(record kubeindex.Record, namespace, app string) kubeindex.Record {
		record.UID = namespace + "-" + record.UID
		record.Namespace, record.Labels = namespace, map[string]string{"app": app}
		record.Owners = slices.Clone(record.Owners)
		for position := range record.Owners {
			record.Owners[position].Namespace = namespace
			if record.Owners[position].UID != "missing" {
				record.Owners[position].UID = namespace + "-" + record.Owners[position].UID
			}
		}
		return record
	}
	agent := chainRecord("DaemonSet", "agent", nil)
	records := []kubeindex.Record{labelled(agent, "mix", "agent"), labelled(agent, "solo", "agent")}
	for position := range 33 {
		pod := chainRecord("Pod", fmt.Sprintf("agent-%02d", position), &agent)
		records = append(records, labelled(pod, "mix", "agent"), labelled(pod, "solo", "agent"))
	}
	lost := chainRecord("Pod", "spark-driver", nil)
	lost.Owners = []kubeindex.OwnerRef{{Kind: "ReplicaSet", Name: "gone", UID: "missing", Controller: true, ControllerKnown: true}}
	records = append(records, labelled(chainRecord("Pod", "debug", nil), "mix", "agent"), labelled(lost, "mix", "agent"))
	ctx := pinInventory(t.Context(), topologyGeneration(records, nil))
	for _, test := range []struct {
		namespace string
		counts    map[string]int
		units     map[string]int
	}{
		{"mix", map[string]int{"DaemonSet": 1, "Pod": 35}, map[string]int{"DaemonSet": 1, "Pod": 2}},
		{"solo", map[string]int{"DaemonSet": 1, "Pod": 33}, map[string]int{"DaemonSet": 1}},
	} {
		groups, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: test.namespace})
		if err != nil {
			t.Fatal(err)
		}
		app := cardByID(t, groups, "app:"+test.namespace+"/agent")
		if !maps.Equal(app.Counts, test.counts) || !maps.Equal(app.UnitCounts, test.units) {
			t.Fatalf("%s app counts=%v unit_counts=%v, want %v and %v", test.namespace, app.Counts, app.UnitCounts, test.counts, test.units)
		}
		namespaces, err := service.Topology(ctx, TopologyQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if card := cardByID(t, namespaces, "ns:"+test.namespace); !maps.Equal(card.UnitCounts, test.units) {
			t.Fatalf("namespace %s unit_counts=%v, want %v", test.namespace, card.UnitCounts, test.units)
		}
		// The open app with only Pods shown draws exactly the Pod units.
		open, err := service.Topology(ctx, TopologyQuery{Level: TopologyLevelGroups, Namespace: test.namespace, Group: "agent", Kinds: []string{"Pod"}})
		if err != nil {
			t.Fatal(err)
		}
		if pods := topologyCardsOf(open, "Pod", TopologyCardResource); len(pods) != test.units["Pod"] {
			t.Fatalf("%s open app draws %d Pod cards, unit_counts says %d", test.namespace, len(pods), test.units["Pod"])
		}
	}
}

// The Workloads list narrows to the resources a workload owns, through its
// ReplicaSets, matching the owner's whole name only.
func TestWorkloadsListFiltersByOwner(t *testing.T) {
	service := topologyService(t)
	records := []kubeindex.Record{}
	for _, name := range []string{"web", "api", "api-gateway"} {
		deployment := chainRecord("Deployment", name, nil)
		replicaSet := chainRecord("ReplicaSet", name+"-1", &deployment)
		records = append(records, deployment, replicaSet, chainRecord("Pod", name+"-1-a", &replicaSet), chainRecord("Pod", name+"-1-b", &replicaSet))
	}
	records = append(records, chainRecord("Pod", "web-debug", nil))
	for position := range records {
		records[position].Namespace = "web"
		for owner := range records[position].Owners {
			records[position].Owners[owner].Namespace = "web"
		}
	}
	ctx := pinInventory(t.Context(), topologyGeneration(records, nil))
	names := func(page WorkloadPage) string {
		out := []string{}
		for _, item := range page.Items {
			out = append(out, item.Kind+"/"+item.Name)
		}
		return strings.Join(out, ",")
	}
	for owner, want := range map[string]string{
		"Deployment/web":  "Pod/web-1-a,Pod/web-1-b",
		"Deployment/api":  "Pod/api-1-a,Pod/api-1-b",
		"Deployment/gone": "",
	} {
		page, err := service.Workloads(ctx, WorkloadListOptions{Namespace: "web", Owner: owner})
		if err != nil || names(page) != want || page.Total != len(page.Items) {
			t.Fatalf("owner %s lists %s (total %d, %v), want %s", owner, names(page), page.Total, err, want)
		}
	}
	all, err := service.Workloads(ctx, WorkloadListOptions{Namespace: "web"})
	if err != nil || !strings.Contains(names(all), "Deployment/web") || !strings.Contains(names(all), "Pod/web-debug") || strings.Contains(names(all), "ReplicaSet/") {
		t.Fatalf("with no owner the list = %s (%v)", names(all), err)
	}
	for _, options := range []WorkloadListOptions{
		{Owner: "Deployment/web"}, {Namespace: "web", Owner: "Deployment"}, {Namespace: "web", Owner: "Widget/web"},
		{Namespace: "web", Owner: "Deployment/"}, {Namespace: "web", Owner: "Deployment/web/x"},
	} {
		if _, err := service.Workloads(ctx, options); !errors.Is(err, ErrInvalidArguments) {
			t.Errorf("%+v answered %v, want invalid arguments", options, err)
		}
	}
}
