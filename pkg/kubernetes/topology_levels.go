package kubernetes

// Topology map levels.
//
// The Topology map draws one of three levels, each answered from the same
// published inventory the graph views read (CachedNamespaceSnapshot and the
// graph builder). No level reads the cluster, except the per-request authority
// proof every workload read makes.
//
// Contract (JSON over GET /api/admin/kubernetes/topology):
//
//	query: level=namespaces|groups|focus (default namespaces)
//	       namespace=<ns>      required for groups; optional for focus (must match ref)
//	       group=<app key>     groups only: open one app inside the namespace
//	       ref=Kind/ns/name    focus only: the resource in the middle
//	       kinds=A,B,...       optional: only cards of these kinds (counts only these kinds)
//	       hops=<anything>     accepted and ignored (links saved before the focus drew
//	                           only direct relationships)
//
//	The focus level draws the resource, what it uses and what uses it (one line
//	each way), and its chain along controlling owners: upward to its workload,
//	and downward for a workload: a Deployment's live ReplicaSets (replicas > 0
//	or holding Pods, else the newest) and one older_revisions card for the rest;
//	a CronJob's Jobs; then the Pods. At most 30 Pods (and 30 Jobs) per workload,
//	broken first, then one "more" card. A chain kind the credential cannot read
//	is one not_read card. ConfigMaps and Secrets the cluster injects
//	(kube-root-ca.crt, istio-ca-root-cert, openshift-service-ca.crt), or that 5
//	or more workloads of the namespace use, are one shared_config card with a
//	line to the focus only.
//
//	200 {
//	  "level": "groups", "namespace": "shop", "group": "", "ref": "",
//	  "cards": [Card...],          // sorted by id; every card of the view, at most 5000
//	  "edges": [Edge...],          // sorted by id; only lines between cards in the answer
//	  "truncated": {"shown": 5000, "total": 6214},  // only when the view has more than 5000 cards:
//	              // the answer keeps the focus card, then its neighbours and chain (focus level),
//	              // then the most broken cards, then the lowest ids
//	  "kind_counts": {"Deployment": 40, "Pod": 380, ...},  // the resources the whole view holds, by
//	              // kind, before the kinds filter and the bound (only kinds above 0)
//	  "not_read_kinds": ["Secret"],  // sorted; kinds the credential may not read (forbidden or
//	              // unauthorized); their cards carry no names
//	  "not_read": [{"kind": "Secret", "reason": "forbidden"}],           // sorted by kind; groups and focus add
//	                                                                     // {"kind": "~other-namespaces", "reason": <error code>} when the
//	                                                                     // links in from other namespaces could not be read (sync.partial)
//	  "absent": ["Gateway", "HTTPRoute"],  // kinds the cluster does not serve (not an error)
//	  "cluster_wide": true, "readable_namespaces": ["shop"], // namespaces level only; the latter only when cluster_wide is false
//	  "sync": {"state": "ready", "age_s": 3, "partial": false, ...}
//	}
//
//	Card {
//	  "id":    "ns:<ns>" | "app:<ns>/<key>" | "res:<Kind>/<ns>/<name>" | "notread:<ns>/<Kind>" |
//	           "notread:<ns>/~other-namespaces" (links in from namespaces this reader cannot read;
//	           kind is empty, reason "namespace_not_readable", no names from there) |
//	           "shared:<ns>" | "older:<Kind>/<ns>/<name>" | "more:<Kind>/<ns>/<name>/<chain kind>"
//	           (the last two name the workload they hang under),
//	  "type":  "namespace" | "group" | "resource" | "not_read" |
//	           "shared_config" | "older_revisions" | "more" (focus level only),
//	  "kind":  resource or not-read kind ("" for namespace and group cards),
//	  "namespace", "name",
//	  "ref":   "Kind/ns/name" for resource cards (opens focus),
//	  "group": app key of a group card, or of the app a resource card belongs to,
//	  "key_source": how the app key was chosen: "part-of" | "name" | "app" | "k8s-app" | "owner" |
//	                "related" | "unattached" (key "~unattached": unused ConfigMaps, Secrets, claims) | "self",
//	  "health": "ok" | "warning" | "critical"   ("" for not_read and external cards),
//	  "broken": number of broken workloads inside the card,
//	  "counts": {"Deployment": 2, "Pod": 6, ...} for namespace and group cards,
//	  "unit_counts": {"Deployment": 2, "Pod": 1} for namespace and group cards: by kind, the
//	              cards the next level draws (counts without the ReplicaSets, Pods and Jobs folded
//	              into their workload; a Pod with no owner, or an owner the inventory lacks, counts),
//	  "collapsed": {"count": 4, "kinds": {"ReplicaSet": 1, "Pod": 3}, "health": "critical"}
//	               on a workload card that folded ReplicaSets, Pods and Jobs; at focus, never on the
//	               focus (its chain draws them), and an owner above the focus leaves out what the
//	               chain draws,
//	  "external": true for a resource in another namespace that a route or an ExternalName Service
//	              links to or from (groups and focus draw links in both directions),
//	  "reason": why a not_read card's kind was not read ("forbidden", "not_collected", ...),
//	  "hop": focus level only: 0 for the focus card, 1 for every other card,
//	  "replicas": {"ready": 2, "desired": 3} on Deployment, StatefulSet, ReplicaSet (readyReplicas/
//	              replicas), DaemonSet (numberReady/desiredNumberScheduled) and Job (succeeded/
//	              completions, plus "failed": its failed Pods) resource cards; a value the
//	              object does not report is 0,
//	  "status": a Pod's first container waiting reason, else its reason, else its phase,
//	  "restarts": a Pod's restarts (always present on a Pod card),
//	  "parent": on a chain card, the id of the card it hangs under (a Pod's ReplicaSet or Job,
//	            else the focus workload),
//	  "count": the resources an older_revisions, more or shared_config card stands for,
//	  "members": [{"kind", "name", "ref"}] on a shared_config card, sorted by ref
//	}
//
//	Edge {
//	  "id": "<from>><to>:<type>", "from", "to",
//	  "type": "routes-to" | "exposes" | "manages" | "scales" | "configures" | "uses" |
//	          "owns" (focus chain: owner to owned),
//	  "count": number of resource links bundled into this line,
//	  "not_read": true when one end is a kind that was not read,
//	  "via": on an owns line from a workload straight to a Pod (id "<from>><to>:owns:via"),
//	         the ReplicaSet or Job card it skips; a map that draws that card draws the two
//	         lines through it instead
//	}
//
//	Errors use the shared Kubernetes error body {error, code, action, retryable}:
//	  400 invalid_arguments; 403 cluster_permission_denied (namespace not readable);
//	  404 topology_resource_gone (focus resource or app no longer in the cluster);
//	  503 inventory_not_ready while the first sync runs (Retry-After set);
//	  503 history_store_unavailable / history_store_timeout for a store fault.
//
// GET /api/admin/kubernetes/topology/search?q=<text> answers
//
//	200 {"items": [{"ref", "kind", "namespace", "name"}], "truncated": bool, "sync": {...}}
//
// with at most 20 resources, exact name matches first, then prefixes, then
// substrings, each in kind, namespace and name order.

import (
	"context"
	"errors"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	kubebreaks "github.com/VersusControl/versus-incident/pkg/kubernetes/breaks"
	kubegraph "github.com/VersusControl/versus-incident/pkg/kubernetes/graph"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
)

const (
	TopologyLevelNamespaces = "namespaces"
	TopologyLevelGroups     = "groups"
	TopologyLevelFocus      = "focus"

	TopologyCardNamespace = "namespace"
	TopologyCardGroup     = "group"
	TopologyCardResource  = "resource"
	TopologyCardNotRead   = "not_read"

	// TopologyMaxCards is the most cards one answer carries. A larger view
	// keeps the most relevant cards and says how many it left out.
	TopologyMaxCards = 5000
	// TopologyMaxSearch is the most resources a search returns.
	TopologyMaxSearch = 20
	// TopologyMaxChainItems is the most Pods (or Jobs) the focus chain draws
	// under one workload; the rest is one "more" card.
	TopologyMaxChainItems = 30

	// TopologyCardSharedConfig is the one focus card that stands for the
	// configuration many workloads share; TopologyCardOlderRevisions holds a
	// Deployment's ReplicaSets scaled to zero; TopologyCardMore holds the Pods
	// or Jobs past TopologyMaxChainItems.
	TopologyCardSharedConfig   = "shared_config"
	TopologyCardOlderRevisions = "older_revisions"
	TopologyCardMore           = "more"

	// TopologyOwns links a workload to the ReplicaSets, Jobs and Pods of its
	// focus chain.
	TopologyOwns kubegraph.EdgeType = "owns"

	// topologySharedConfigUsers is how many workloads of a namespace must use
	// a ConfigMap or Secret before the focus map folds it into the shared
	// configuration card.
	topologySharedConfigUsers = 5

	topologyHealthOK       = "ok"
	topologyHealthWarning  = "warning"
	topologyHealthCritical = "critical"
)

// ErrTopologyResourceGone reports a focus resource, or an app, that is no
// longer in the cluster's inventory.
var ErrTopologyResourceGone = errors.Join(errors.New("kubernetes: the resource is no longer in this cluster"), ErrNotFound)

type TopologyQuery struct {
	Level     string
	Namespace string
	Group     string
	Ref       string
	Kinds     []string
}

type Topology struct {
	Level              string             `json:"level"`
	Namespace          string             `json:"namespace,omitempty"`
	Group              string             `json:"group,omitempty"`
	Ref                string             `json:"ref,omitempty"`
	Cards              []TopologyCard     `json:"cards"`
	Edges              []TopologyEdge     `json:"edges"`
	Truncated          *TopologyTruncated `json:"truncated,omitempty"`
	KindCounts         map[string]int     `json:"kind_counts"`
	NotReadKinds       []string           `json:"not_read_kinds"`
	NotRead            []TopologyNotRead  `json:"not_read"`
	Absent             []string           `json:"absent,omitempty"`
	ClusterWide        *bool              `json:"cluster_wide,omitempty"`
	ReadableNamespaces []string           `json:"readable_namespaces,omitempty"`
	Sync               SyncStatus         `json:"sync"`
}

type TopologyCard struct {
	ID        string         `json:"id"`
	Type      string         `json:"type"`
	Kind      string         `json:"kind,omitempty"`
	Namespace string         `json:"namespace,omitempty"`
	Name      string         `json:"name"`
	Ref       string         `json:"ref,omitempty"`
	Group     string         `json:"group,omitempty"`
	KeySource string         `json:"key_source,omitempty"`
	Health    string         `json:"health,omitempty"`
	Broken    int            `json:"broken"`
	Counts    map[string]int `json:"counts,omitempty"`
	// UnitCounts counts, by kind, the cards the next level draws from this
	// one: what Counts holds without the ReplicaSets, Pods and Jobs that fold
	// into their workload.
	UnitCounts map[string]int     `json:"unit_counts,omitempty"`
	Collapsed  *TopologyCollapsed `json:"collapsed,omitempty"`
	External   bool               `json:"external,omitempty"`
	Reason     string             `json:"reason,omitempty"`
	Hop        *int               `json:"hop,omitempty"`
	Replicas   *TopologyReplicas  `json:"replicas,omitempty"`
	Status     string             `json:"status,omitempty"`
	Restarts   *int               `json:"restarts,omitempty"`
	Parent     string             `json:"parent,omitempty"`
	Count      int                `json:"count,omitempty"`
	Members    []TopologyMember   `json:"members,omitempty"`
}

// TopologyReplicas is a workload's ready and desired count. A value the
// inventory does not hold reads 0.
type TopologyReplicas struct {
	Ready   int `json:"ready"`
	Desired int `json:"desired"`
	// Failed is a Job's failed Pods (status.failed); only Job cards carry it.
	Failed *int `json:"failed,omitempty"`
}

// TopologyMember is one resource held by a shared configuration card.
type TopologyMember struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	Ref  string `json:"ref"`
}

type TopologyCollapsed struct {
	Count  int            `json:"count"`
	Kinds  map[string]int `json:"kinds"`
	Health string         `json:"health"`
}

type TopologyEdge struct {
	ID      string             `json:"id"`
	From    string             `json:"from"`
	To      string             `json:"to"`
	Type    kubegraph.EdgeType `json:"type"`
	Count   int                `json:"count"`
	NotRead bool               `json:"not_read,omitempty"`
	Via     string             `json:"via,omitempty"`
}

// TopologyTruncated says how many cards a view had and how many the answer
// carries.
type TopologyTruncated struct {
	Shown int `json:"shown"`
	Total int `json:"total"`
}

type TopologyNotRead struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

type TopologySearch struct {
	Items     []TopologySearchItem `json:"items"`
	Truncated bool                 `json:"truncated"`
	Sync      SyncStatus           `json:"sync"`
}

type TopologySearchItem struct {
	Ref       string `json:"ref"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// topologyCardKinds are the kinds a card can show: the graph's kinds without
// the cluster-scoped Node and Namespace.
var topologyCardKinds = func() map[string]bool {
	kinds := map[string]bool{}
	for _, kind := range graphIndexKinds {
		if kind != "Node" && kind != "Namespace" {
			kinds[kind] = true
		}
	}
	return kinds
}()

// TopologyUnattachedGroup is the app key of the ConfigMaps, Secrets and
// claims in a namespace that no resource uses and no label places. No label
// value or object name can start with "~", so it never names a real app.
const TopologyUnattachedGroup = "~unattached"

// topologyConfigKinds gather in the unattached group when nothing places them.
var topologyConfigKinds = map[string]bool{"ConfigMap": true, "Secret": true, "PersistentVolumeClaim": true}

// topologyEntryKinds are where traffic enters a namespace; each is its own card.
var topologyEntryKinds = map[string]bool{"Ingress": true, "Gateway": true, "HTTPRoute": true}

// topologyFoldedKinds fold into the workload that owns them.
var topologyFoldedKinds = map[string]bool{"ReplicaSet": true, "Pod": true, "Job": true}

// topologyOwnedKinds take the top owner's name as their app key when they carry
// no app label.
var topologyOwnedKinds = map[string]bool{"Deployment": true, "StatefulSet": true, "DaemonSet": true, "ReplicaSet": true, "Job": true, "CronJob": true, "Pod": true}

// topologyChainKinds are, for each workload kind, the kinds its focus chain
// draws under it. A chain kind the credential cannot read is one not-read card.
var topologyChainKinds = map[string][]string{
	"Deployment": {"ReplicaSet", "Pod"}, "StatefulSet": {"Pod"}, "DaemonSet": {"Pod"},
	"ReplicaSet": {"Pod"}, "Job": {"Pod"}, "CronJob": {"Job", "Pod"},
}

// topologyInjectedConfig are the ConfigMaps the cluster puts in every
// namespace for every Pod. The focus map always folds them.
var topologyInjectedConfig = map[string]bool{"kube-root-ca.crt": true, "istio-ca-root-cert": true, "openshift-service-ca.crt": true}

// topologyReferenceKinds maps a record's reference list to the kind it names,
// the line type, and whether the line runs from the named object to the record.
var topologyReferenceKinds = []struct {
	key, kind string
	edge      kubegraph.EdgeType
	inbound   bool
}{
	{"config_maps", "ConfigMap", kubegraph.Configures, true},
	{"secrets", "Secret", kubegraph.Configures, true},
	{"persistent_volume_claims", "PersistentVolumeClaim", kubegraph.Uses, false},
	{"services", "Service", kubegraph.RoutesTo, false},
	{"gateways", "Gateway", kubegraph.RoutesTo, true},
}

// Topology answers one level of the Topology map from the published inventory.
func (service *Service) Topology(ctx context.Context, query TopologyQuery) (Topology, error) {
	query, kinds, err := normalizeTopologyQuery(query)
	if err != nil {
		return Topology{}, err
	}
	view, status, proved, err := service.topologySnapshot(ctx, query.Namespace)
	if err != nil {
		return Topology{}, err
	}
	result := Topology{Level: query.Level, Namespace: query.Namespace, Group: query.Group, Ref: query.Ref, Cards: []TopologyCard{}, Edges: []TopologyEdge{}}
	result.Sync = SyncStatus{State: status.State, AgeSeconds: status.AgeSeconds, Partial: status.Partial, Progress: status.Progress, Pending: status.Pending, PendingKinds: status.PendingKinds}
	notRead, absent, unreadable := service.topologyCoverage(status)
	result.NotRead, result.Absent = notRead, absent
	now := service.syncClock()
	var cards []TopologyCard
	var edges []TopologyEdge
	var inbound []topologyInboundLink
	if query.Level != TopologyLevelNamespaces {
		var failure string
		inbound, failure = service.topologyInbound(ctx, query.Namespace)
		if failure != "" {
			// The links in from other namespaces could not be read: the
			// answer is partial and says why, never silently short.
			result.Sync.Partial = true
			result.NotRead = append(result.NotRead, TopologyNotRead{Kind: TopologyOtherNamespaces, Reason: failure})
		}
	}
	switch query.Level {
	case TopologyLevelNamespaces:
		// Only an answer across every namespace can say which ones this
		// reader may read; a namespace-scoped read proves one namespace.
		clusterWide := proved == nil
		result.ClusterWide = &clusterWide
		for namespace := range proved {
			result.ReadableNamespaces = append(result.ReadableNamespaces, namespace)
		}
		sort.Strings(result.ReadableNamespaces)
		cards, edges = topologyNamespaces(view, proved, kinds, now)
	case TopologyLevelGroups:
		cards, edges, err = topologyGroups(view, query, kinds, unreadable, inbound, now)
	case TopologyLevelFocus:
		cards, edges, err = topologyFocus(view, query, kinds, unreadable, inbound, now)
	}
	if err != nil {
		return Topology{}, err
	}
	if kinds == nil {
		result.KindCounts = topologyKindCounts(cards)
	} else {
		// The counts cover every kind of the view, so a reader can offer the
		// kinds a filter hides. A filter changes more than which cards are
		// kept (an app card counts only the filtered kinds, and lines are
		// bundled onto the cards drawn), so the counts come from a build of
		// the level without the filter.
		var unfiltered []TopologyCard
		switch query.Level {
		case TopologyLevelNamespaces:
			unfiltered, _ = topologyNamespaces(view, proved, nil, now)
		case TopologyLevelGroups:
			unfiltered, _, err = topologyGroups(view, query, nil, unreadable, inbound, now)
		case TopologyLevelFocus:
			unfiltered, _, err = topologyFocus(view, query, nil, unreadable, inbound, now)
		}
		if err != nil {
			return Topology{}, err
		}
		result.KindCounts = topologyKindCounts(unfiltered)
	}
	result.NotReadKinds = []string{}
	for _, item := range result.NotRead {
		if item.Reason == "forbidden" || item.Reason == "unauthorized" {
			result.NotReadKinds = append(result.NotReadKinds, item.Kind)
		}
	}
	cards, edges, result.Truncated = boundTopology(cards, edges, TopologyMaxCards)
	sort.Slice(cards, func(left, right int) bool { return cards[left].ID < cards[right].ID })
	sort.Slice(edges, func(left, right int) bool { return edges[left].ID < edges[right].ID })
	result.Cards, result.Edges = cards, edges
	return result, nil
}

// SearchTopology finds at most TopologyMaxSearch resources by name to open
// the focus level.
func (service *Service) SearchTopology(ctx context.Context, text string) (TopologySearch, error) {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" || len(text) > 253 || strings.ContainsAny(text, "\x00\r\n") {
		return TopologySearch{}, ErrInvalidArguments
	}
	view, status, _, err := service.topologySnapshot(ctx, "")
	if err != nil {
		return TopologySearch{}, err
	}
	// The best TopologyMaxSearch of each rank, each kept in ref order while
	// scanning: no copy or sort of every match.
	var best [3][]TopologySearchItem
	matched := 0
	for _, record := range view.Records {
		if !topologyCardKinds[record.Kind] {
			continue
		}
		name := strings.ToLower(record.Name)
		rank := -1
		switch {
		case name == text:
			rank = 0
		case strings.HasPrefix(name, text):
			rank = 1
		case strings.Contains(name, text) || strings.Contains(strings.ToLower(record.Namespace+"/"+record.Name), text):
			rank = 2
		}
		if rank < 0 {
			continue
		}
		matched++
		ref := topologyRef(record.Kind, record.Namespace, record.Name)
		bucket := best[rank]
		position := sort.Search(len(bucket), func(index int) bool { return bucket[index].Ref >= ref })
		if position == TopologyMaxSearch {
			continue
		}
		if len(bucket) < TopologyMaxSearch {
			bucket = append(bucket, TopologySearchItem{})
		}
		copy(bucket[position+1:], bucket[position:])
		bucket[position] = TopologySearchItem{Ref: ref, Kind: record.Kind, Namespace: record.Namespace, Name: record.Name}
		best[rank] = bucket
	}
	result := TopologySearch{Items: []TopologySearchItem{}, Truncated: matched > TopologyMaxSearch, Sync: SyncStatus{State: status.State, AgeSeconds: status.AgeSeconds, Partial: status.Partial, Progress: status.Progress, Pending: status.Pending, PendingKinds: status.PendingKinds}}
	for _, bucket := range best {
		for _, item := range bucket {
			if len(result.Items) == TopologyMaxSearch {
				break
			}
			result.Items = append(result.Items, item)
		}
	}
	return result, nil
}

func normalizeTopologyQuery(query TopologyQuery) (TopologyQuery, map[string]bool, error) {
	if query.Level == "" {
		query.Level = TopologyLevelNamespaces
	}
	if query.Namespace != "" && !safeSegment(query.Namespace) || len(query.Kinds) > len(topologyCardKinds) {
		return query, nil, ErrInvalidArguments
	}
	var kinds map[string]bool
	for _, kind := range query.Kinds {
		if !topologyCardKinds[kind] {
			return query, nil, ErrInvalidArguments
		}
		if kinds == nil {
			kinds = map[string]bool{}
		}
		kinds[kind] = true
	}
	switch query.Level {
	case TopologyLevelNamespaces:
		if query.Namespace != "" || query.Group != "" || query.Ref != "" {
			return query, nil, ErrInvalidArguments
		}
	case TopologyLevelGroups:
		if query.Namespace == "" || query.Ref != "" || query.Group != "" && !safeSegment(query.Group) {
			return query, nil, ErrInvalidArguments
		}
	case TopologyLevelFocus:
		kind, namespace, name, ok := parseTopologyRef(query.Ref)
		if !ok || query.Group != "" || query.Namespace != "" && query.Namespace != namespace {
			return query, nil, ErrInvalidArguments
		}
		query.Namespace, query.Ref = namespace, topologyRef(kind, namespace, name)
	default:
		return query, nil, ErrInvalidArguments
	}
	return query, kinds, nil
}

// parseTopologyRef reads Kind/namespace/name for a kind a card can show.
func parseTopologyRef(ref string) (string, string, string, bool) {
	parts := strings.Split(ref, "/")
	if len(parts) != 3 || !topologyCardKinds[parts[0]] || !safeSegment(parts[1]) || !safeSegment(parts[2]) {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}

func topologyRef(kind, namespace, name string) string {
	return kind + "/" + namespace + "/" + name
}

func topologyResourceID(kind, namespace, name string) string {
	return "res:" + topologyRef(kind, namespace, name)
}

// topologySnapshot reads the published inventory for one namespace, or every
// namespace, narrowed to the namespaces this request may read. It is the
// workload read path: the same snapshot and the same per-request authority
// proof. proved is nil when the identity reads cluster-wide.
func (service *Service) topologySnapshot(ctx context.Context, namespace string) (kubeindex.Snapshot, kubeindex.Status, map[string]bool, error) {
	ctx, cancel := ensureOperationBudget(ctx)
	defer cancel()
	kinds := make([]string, 0, len(graphIndexKinds))
	for _, kind := range graphIndexKinds {
		// A kind the connector never lists has no listing to wait for.
		if !service.resourceExcluded(kind) {
			kinds = append(kinds, kind)
		}
	}
	view, status, indexErr := service.CachedNamespaceSnapshot(ctx, namespace, kinds...)
	requiresAuthority := indexErr != nil || status.State != "syncing" || len(view.Records) > 0
	var proved map[string]bool
	if requiresAuthority && !isRestoreCheckPending(indexErr) && (indexErr == nil || errors.Is(indexErr, ErrInventoryNotReady)) {
		scope, err := service.authorizeWorkloadScope(ctx, namespace)
		if err != nil {
			return kubeindex.Snapshot{}, kubeindex.Status{}, nil, err
		}
		proved = scope
		view.Records = keepProvedNamespaces(view.Records, proved)
	}
	if indexErr != nil {
		return kubeindex.Snapshot{}, kubeindex.Status{}, nil, indexErr
	}
	if status.State == "syncing" && len(view.Records) == 0 {
		// The first sync has not published these kinds: an empty map would
		// read as an empty cluster.
		notReady := &inventoryNotReadyError{}
		for _, kind := range kinds {
			if state, listed := status.Kinds[kind]; !listed || state.ObservedAt.IsZero() {
				notReady.Kinds = append(notReady.Kinds, inventoryKindState{Kind: kind})
			}
		}
		return kubeindex.Snapshot{}, kubeindex.Status{}, nil, notReady
	}
	if namespace != "" {
		records := view.Records[:0:0]
		for _, record := range view.Records {
			if record.Namespace == namespace {
				records = append(records, record)
			}
		}
		view.Records = records
	}
	return view, status, proved, nil
}

// topologyCoverage names the kinds this answer could not read, the kinds the
// cluster does not serve, and, by kind, the reason a reference to them is
// drawn as not read.
func (service *Service) topologyCoverage(status kubeindex.Status) ([]TopologyNotRead, []string, map[string]string) {
	notRead := []TopologyNotRead{}
	var absent []string
	unreadable := map[string]string{}
	kinds := make([]string, 0, len(topologyCardKinds))
	for kind := range topologyCardKinds {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		state, listed := status.Kinds[kind]
		reason := ""
		switch {
		case service.resourceExcluded(kind):
			reason = "not_collected"
		case state.Absent:
			absent = append(absent, kind)
		case !listed || state.State == "pending":
			reason = "loading"
		case state.Error == "namespace_scope" && state.ScopeError == "":
			// Read inside the readable namespaces: those records are here.
		case state.Error != "":
			reason = state.Error
		}
		if reason == "" {
			continue
		}
		notRead = append(notRead, TopologyNotRead{Kind: kind, Reason: reason})
		if reason == "not_collected" || reason == "forbidden" || reason == "unauthorized" {
			unreadable[kind] = reason
		}
	}
	return notRead, absent, unreadable
}

// boundTopology keeps at most limit cards: the focus card, then the cards
// nearest it (a focus card's hop), then the most broken cards, then the lowest
// ids, so the same view always keeps the same cards. Lines keep only when both
// ends are kept.
func boundTopology(cards []TopologyCard, edges []TopologyEdge, limit int) ([]TopologyCard, []TopologyEdge, *TopologyTruncated) {
	if len(cards) <= limit {
		return cards, edges, nil
	}
	hop := func(card TopologyCard) int {
		if card.Hop == nil {
			return 0
		}
		return *card.Hop
	}
	sort.Slice(cards, func(left, right int) bool {
		a, b := cards[left], cards[right]
		if hop(a) != hop(b) {
			return hop(a) < hop(b)
		}
		if a.Broken != b.Broken {
			return a.Broken > b.Broken
		}
		return a.ID < b.ID
	})
	total := len(cards)
	cards = cards[:limit]
	kept := make(map[string]bool, len(cards))
	for _, card := range cards {
		kept[card.ID] = true
	}
	filtered := make([]TopologyEdge, 0, len(edges))
	for _, edge := range edges {
		if kept[edge.From] && kept[edge.To] {
			filtered = append(filtered, edge)
		}
	}
	return cards, filtered, &TopologyTruncated{Shown: limit, Total: total}
}

// topologyKindCounts counts, by kind, the resources the cards would draw: a
// resource card's own kind and the kinds folded into it, and the kinds a
// namespace, app or shared configuration card holds, and the count of an older
// revisions or "more" card. Not-read and external cards draw no resource of
// their own.
func topologyKindCounts(cards []TopologyCard) map[string]int {
	counts := map[string]int{}
	for _, card := range cards {
		switch card.Type {
		case TopologyCardResource:
			if card.External || card.Kind == "" {
				continue
			}
			counts[card.Kind]++
			if card.Collapsed != nil {
				for kind, count := range card.Collapsed.Kinds {
					counts[kind] += count
				}
			}
		case TopologyCardGroup, TopologyCardNamespace, TopologyCardSharedConfig:
			for kind, count := range card.Counts {
				counts[kind] += count
			}
		case TopologyCardOlderRevisions, TopologyCardMore:
			counts[card.Kind] += card.Count
		}
	}
	for kind, count := range counts {
		if count <= 0 {
			delete(counts, kind)
		}
	}
	return counts
}

func worseTopologyHealth(current, next string) string {
	rank := func(value string) int {
		switch value {
		case topologyHealthCritical:
			return 3
		case topologyHealthWarning:
			return 2
		case topologyHealthOK:
			return 1
		}
		return 0
	}
	if rank(next) > rank(current) {
		return next
	}
	return current
}

// topologyLine is one line before its ends are mapped to cards. An end is a
// unit ("u:" + UID), a resource in another namespace ("x:" + ref), a kind that
// was not read ("n:" + kind), or the namespaces this reader cannot read ("o:").
type topologyLine struct {
	from, to string
	edge     kubegraph.EdgeType
	notRead  bool
}

// topologyUnits is one namespace folded into units: each workload with the
// ReplicaSets, Pods and Jobs it owns, and every other resource on its own.
type topologyUnits struct {
	namespace string
	byUID     map[string]kubeindex.Record
	byName    map[string]string
	unitOf    map[string]string
	units     []string
	members   map[string][]kubeindex.Record
	health    map[string]string
	folded    map[string]string
	broken    map[string]map[string]bool
	// severity is the health of each break, by its root's UID.
	severity map[string]string
	lines    []topologyLine
	keys     map[string]string
	sources  map[string]string
}

func buildTopologyUnits(records []kubeindex.Record, namespace string, keep map[string]bool, unreadable map[string]string, now time.Time) *topologyUnits {
	units := &topologyUnits{
		namespace: namespace, byUID: map[string]kubeindex.Record{}, byName: map[string]string{}, unitOf: map[string]string{},
		members: map[string][]kubeindex.Record{}, health: map[string]string{}, folded: map[string]string{},
		broken: map[string]map[string]bool{}, keys: map[string]string{}, sources: map[string]string{}, severity: map[string]string{},
	}
	kept := make([]kubeindex.Record, 0, len(records))
	for _, record := range records {
		if record.UID == "" || !topologyCardKinds[record.Kind] || record.Namespace != namespace {
			continue
		}
		kept = append(kept, record)
		units.byUID[record.UID] = record
		units.byName[record.Kind+"\x00"+record.Name] = record.UID
	}
	sort.Slice(kept, func(left, right int) bool { return kept[left].UID < kept[right].UID })
	for _, record := range kept {
		unit := units.fold(record, keep)
		units.unitOf[record.UID] = unit
		if unit == record.UID {
			units.units = append(units.units, unit)
			units.health[unit] = topologyHealthOK
		}
	}
	for _, record := range kept {
		if unit := units.unitOf[record.UID]; unit != record.UID {
			units.members[unit] = append(units.members[unit], record)
		}
	}
	for _, members := range units.members {
		sort.Slice(members, func(left, right int) bool {
			if members[left].Name != members[right].Name {
				return members[left].Name < members[right].Name
			}
			return members[left].UID < members[right].UID
		})
	}
	// A break whose root is not in the inventory belongs to the unit of the
	// first record, by UID, it was found on.
	rootUnits := map[string]string{}
	// A record kept out of its workload (the focus resource) shows its own
	// part of its root's break, and a workload's folded records show theirs
	// in its collapsed health.
	keptBroken := map[string][]string{}
	foldedBroken := map[string]map[string]bool{}
	for _, record := range kept {
		root := kubebreaks.Root(record, units.byUID).UID
		if rootUnits[root] == "" {
			rootUnits[root] = units.unitOf[record.UID]
		}
		if root == record.UID || kubebreaks.Rule(record, now) == "" {
			continue
		}
		if keep[record.UID] {
			keptBroken[root] = append(keptBroken[root], record.UID)
		} else if unit := units.unitOf[record.UID]; unit != record.UID {
			if foldedBroken[root] == nil {
				foldedBroken[root] = map[string]bool{}
			}
			foldedBroken[root][unit] = true
		}
	}
	for _, item := range kubebreaks.Classify(kept, now) {
		severity := topologyHealthWarning
		if item.Severity == "critical" {
			severity = topologyHealthCritical
		}
		units.severity[item.Root.UID] = worseTopologyHealth(units.severity[item.Root.UID], severity)
		unit := units.unitOf[item.Root.UID]
		if unit == "" {
			unit = rootUnits[item.Root.UID]
		}
		if unit == "" {
			continue
		}
		for _, uid := range keptBroken[item.Root.UID] {
			units.health[uid] = worseTopologyHealth(units.health[uid], severity)
		}
		units.health[unit] = worseTopologyHealth(units.health[unit], severity)
		if units.broken[unit] == nil {
			units.broken[unit] = map[string]bool{}
		}
		units.broken[unit][item.Root.UID] = true
		for folded := range foldedBroken[item.Root.UID] {
			units.folded[folded] = worseTopologyHealth(units.folded[folded], severity)
		}
	}
	for unit, members := range units.members {
		if units.folded[unit] == "" && len(members) > 0 {
			units.folded[unit] = topologyHealthOK
		}
	}
	graph, _ := kubegraph.BuildComplete(kubeindex.Snapshot{Records: kept}, 0)
	for _, edge := range graph.Edges {
		units.lines = append(units.lines, topologyLine{from: "u:" + units.unitOf[edge.From], to: "u:" + units.unitOf[edge.To], edge: edge.Type})
	}
	for _, record := range kept {
		from := "u:" + units.unitOf[record.UID]
		for _, linked := range record.References["linked_refs"] {
			kind, other, name, ok := parseTopologyRef(linked)
			if !ok {
				continue
			}
			target := "x:" + linked
			if other == namespace {
				uid := units.byName[kind+"\x00"+name]
				if uid == "" {
					continue
				}
				target = "u:" + units.unitOf[uid]
			}
			if kind == "Gateway" {
				units.lines = append(units.lines, topologyLine{from: target, to: from, edge: kubegraph.RoutesTo})
			} else {
				units.lines = append(units.lines, topologyLine{from: from, to: target, edge: kubegraph.RoutesTo})
			}
		}
		for _, reference := range topologyReferenceKinds {
			if unreadable[reference.kind] == "" || len(record.References[reference.key]) == 0 {
				continue
			}
			if reference.key == "services" && !topologyEntryKinds[record.Kind] || reference.key == "gateways" && record.Kind != "HTTPRoute" {
				continue
			}
			for range record.References[reference.key] {
				line := topologyLine{from: from, to: "n:" + reference.kind, edge: reference.edge, notRead: true}
				if reference.inbound {
					line.from, line.to = line.to, line.from
				}
				units.lines = append(units.lines, line)
			}
		}
	}
	units.assignKeys()
	return units
}

// fold walks a ReplicaSet, Pod or Job up its controlling owners to the
// workload it belongs to, stopping at an owner the inventory does not hold
// and at any record in keep.
func (units *topologyUnits) fold(record kubeindex.Record, keep map[string]bool) string {
	current := record
	for depth := 0; depth < 16; depth++ {
		if keep[current.UID] || !topologyFoldedKinds[current.Kind] {
			return current.UID
		}
		owner, ok := topologyControllingOwner(current.Owners)
		if !ok {
			return current.UID
		}
		uid := owner.UID
		if uid == "" {
			uid = units.byName[owner.Kind+"\x00"+owner.Name]
		}
		next, exists := units.byUID[uid]
		if !exists || next.UID == record.UID {
			return current.UID
		}
		current = next
	}
	return current.UID
}

// topologyIsUnit reports whether a record draws its own card on the groups
// level: the first step of fold, which stops at a kind that does not fold,
// a record with no controlling owner, or an owner the inventory lacks.
// byName is keyed by namespace, kind and name.
func topologyIsUnit(record kubeindex.Record, byUID map[string]kubeindex.Record, byName map[string]string) bool {
	if record.UID == "" || !topologyFoldedKinds[record.Kind] {
		return true
	}
	owner, ok := topologyControllingOwner(record.Owners)
	if !ok {
		return true
	}
	uid := owner.UID
	if uid == "" {
		uid = byName[record.Namespace+"\x00"+owner.Kind+"\x00"+owner.Name]
	}
	next, exists := byUID[uid]
	return !exists || next.UID == record.UID || next.Namespace != record.Namespace
}

func topologyControllingOwner(owners []kubeindex.OwnerRef) (kubeindex.OwnerRef, bool) {
	for _, owner := range owners {
		if owner.ControllerKnown && owner.Controller {
			return owner, true
		}
	}
	for _, owner := range owners {
		if !owner.ControllerKnown {
			return owner, true
		}
	}
	return kubeindex.OwnerRef{}, false
}

// assignKeys gives every unit but an entry point its app key: the first of
// app.kubernetes.io/part-of, app.kubernetes.io/name, app and k8s-app on the
// unit or, failing that, on the records it folded; then, for a workload or a
// Pod, the name of its top owner; then, for a ConfigMap, Secret or claim that
// several apps use, its own name; then the key of a related workload (the
// smallest when several); then, for a ConfigMap, Secret or claim nothing uses,
// the namespace's one unattached group; and finally the unit's own name.
func (units *topologyUnits) assignKeys() {
	for _, unit := range units.units {
		record := units.byUID[unit]
		if topologyEntryKinds[record.Kind] {
			continue
		}
		candidates := append([]kubeindex.Record{record}, units.members[unit]...)
		for _, label := range []struct{ key, source string }{{"app.kubernetes.io/part-of", "part-of"}, {"app.kubernetes.io/name", "name"}, {"app", "app"}, {"k8s-app", "k8s-app"}} {
			for _, candidate := range candidates {
				if value := candidate.Labels[label.key]; value != "" && safeSegment(value) {
					units.keys[unit], units.sources[unit] = value, label.source
					break
				}
			}
			if units.keys[unit] != "" {
				break
			}
		}
		if units.keys[unit] == "" && topologyOwnedKinds[record.Kind] {
			if owner := kubebreaks.Root(record, units.byUID).Name; safeSegment(owner) {
				units.keys[unit], units.sources[unit] = owner, "owner"
			}
		}
	}
	related := map[string]string{}
	shared := map[string]bool{}
	for _, line := range units.lines {
		if line.notRead || !strings.HasPrefix(line.from, "u:") || !strings.HasPrefix(line.to, "u:") {
			continue
		}
		from, to := strings.TrimPrefix(line.from, "u:"), strings.TrimPrefix(line.to, "u:")
		for _, pair := range [][2]string{{from, to}, {to, from}} {
			if units.keys[pair[0]] != "" || topologyEntryKinds[units.byUID[pair[0]].Kind] {
				continue
			}
			key := units.keys[pair[1]]
			if key == "" {
				continue
			}
			if related[pair[0]] != "" && related[pair[0]] != key {
				shared[pair[0]] = true
			}
			if related[pair[0]] == "" || key < related[pair[0]] {
				related[pair[0]] = key
			}
		}
	}
	taken := map[string]bool{}
	for _, unit := range units.units {
		if key := units.keys[unit]; key != "" {
			taken[key] = true
		}
	}
	for _, key := range related {
		taken[key] = true
	}
	// Shared configuration of different kinds may share a name (a ConfigMap
	// and a Secret both called app-settings). Both then carry their kind in
	// the key, so neither folds into the other's card whatever the order.
	sharedKinds := map[string]map[string]bool{}
	for _, unit := range units.units {
		record := units.byUID[unit]
		if !shared[unit] || !topologyConfigKinds[record.Kind] || topologyEntryKinds[record.Kind] || units.keys[unit] != "" {
			continue
		}
		if sharedKinds[record.Name] == nil {
			sharedKinds[record.Name] = map[string]bool{}
		}
		sharedKinds[record.Name][record.Kind] = true
	}
	for _, unit := range units.units {
		record := units.byUID[unit]
		if topologyEntryKinds[record.Kind] || units.keys[unit] != "" {
			continue
		}
		switch key := related[unit]; {
		case shared[unit] && topologyConfigKinds[record.Kind]:
			// Configuration several apps use (every Pod mounts kube-root-ca.crt)
			// stands on its own: folded into one app it would draw that app
			// configuring all the others.
			key = record.Name
			if taken[key] || len(sharedKinds[record.Name]) > 1 {
				key = strings.ToLower(record.Kind) + "-" + record.Name
			}
			taken[key] = true
			units.keys[unit], units.sources[unit] = key, "self"
		case key != "":
			units.keys[unit], units.sources[unit] = key, "related"
		case topologyConfigKinds[record.Kind]:
			units.keys[unit], units.sources[unit] = TopologyUnattachedGroup, "unattached"
		default:
			units.keys[unit], units.sources[unit] = record.Name, "self"
		}
	}
}

// resourceCard draws one unit as a resource card.
func (units *topologyUnits) resourceCard(unit string) TopologyCard {
	record := units.byUID[unit]
	card := TopologyCard{ID: topologyResourceID(record.Kind, record.Namespace, record.Name), Type: TopologyCardResource, Kind: record.Kind, Namespace: record.Namespace, Name: record.Name, Ref: topologyRef(record.Kind, record.Namespace, record.Name), Group: units.keys[unit], KeySource: units.sources[unit], Health: units.health[unit], Broken: len(units.broken[unit])}
	if members := units.members[unit]; len(members) > 0 {
		card.Collapsed = &TopologyCollapsed{Count: len(members), Kinds: map[string]int{}, Health: units.folded[unit]}
		for _, member := range members {
			card.Collapsed.Kinds[member.Kind]++
		}
	}
	topologyRecordDetails(&card, record)
	return card
}

// recordCard draws one record folded into a unit (a ReplicaSet, Job or Pod of
// a focus chain) as a resource card of its own, with its own health.
func (units *topologyUnits) recordCard(record kubeindex.Record, now time.Time) TopologyCard {
	card := TopologyCard{ID: topologyResourceID(record.Kind, record.Namespace, record.Name), Type: TopologyCardResource, Kind: record.Kind, Namespace: record.Namespace, Name: record.Name, Ref: topologyRef(record.Kind, record.Namespace, record.Name), Group: units.keys[units.unitOf[record.UID]], KeySource: units.sources[units.unitOf[record.UID]], Health: topologyHealthOK}
	if kubebreaks.Rule(record, now) != "" {
		card.Broken = 1
		card.Health = units.severity[kubebreaks.Root(record, units.byUID).UID]
		if card.Health == "" {
			card.Health = topologyHealthWarning
		}
	}
	topologyRecordDetails(&card, record)
	return card
}

// topologyRecordDetails adds what a card says about how its resource runs: a
// workload's ready and desired replicas, and a Pod's status and restarts.
func topologyRecordDetails(card *TopologyCard, record kubeindex.Record) {
	switch record.Kind {
	case "Deployment", "StatefulSet", "ReplicaSet", "DaemonSet":
		// The index holds a DaemonSet's numberReady and desiredNumberScheduled
		// in the same two fields.
		card.Replicas = &TopologyReplicas{Ready: int(record.Ready), Desired: int(record.Replicas)}
	case "Job":
		failed := topologySummaryInt(record, "failed")
		card.Replicas = &TopologyReplicas{Ready: topologySummaryInt(record, "succeeded"), Desired: topologySummaryInt(record, "completions"), Failed: &failed}
	case "Pod":
		card.Status = topologyPodStatus(record)
		restarts := 0
		if value, err := strconv.Atoi(record.Summary["restart_count"]); err == nil {
			restarts = value
		} else {
			for _, container := range record.Containers {
				restarts += int(container.RestartCount)
			}
		}
		card.Restarts = &restarts
	}
}

func topologySummaryInt(record kubeindex.Record, key string) int {
	value, _ := strconv.Atoi(record.Summary[key])
	return value
}

// topologyPodStatus names what a Pod is doing: the first container's waiting
// reason (CrashLoopBackOff, ImagePullBackOff), else the Pod's reason
// (Evicted), else its phase.
func topologyPodStatus(record kubeindex.Record) string {
	for _, container := range record.Containers {
		if container.WaitingReason != "" {
			return container.WaitingReason
		}
	}
	if reason := record.Summary["pod_reason"]; reason != "" {
		return reason
	}
	return record.Phase
}

func externalTopologyCard(ref string) TopologyCard {
	kind, namespace, name, _ := parseTopologyRef(ref)
	return TopologyCard{ID: "res:" + ref, Type: TopologyCardResource, Kind: kind, Namespace: namespace, Name: name, Ref: ref, External: true}
}

func notReadTopologyCard(namespace, kind, reason string) TopologyCard {
	return TopologyCard{ID: "notread:" + namespace + "/" + kind, Type: TopologyCardNotRead, Kind: kind, Namespace: namespace, Name: kind, Reason: reason}
}

// bundleTopologyLines maps each line's ends to cards, drops lines inside one
// card or to an end without a card, and bundles the rest by card pair and type.
func bundleTopologyLines(lines []topologyLine, card func(string) string) []TopologyEdge {
	bundled := map[string]*TopologyEdge{}
	for _, line := range lines {
		from, to := card(line.from), card(line.to)
		if from == "" || to == "" || from == to {
			continue
		}
		id := from + ">" + to + ":" + string(line.edge)
		edge := bundled[id]
		if edge == nil {
			edge = &TopologyEdge{ID: id, From: from, To: to, Type: line.edge}
			bundled[id] = edge
		}
		edge.Count++
		edge.NotRead = edge.NotRead || line.notRead
	}
	edges := make([]TopologyEdge, 0, len(bundled))
	for _, edge := range bundled {
		edges = append(edges, *edge)
	}
	return edges
}

func topologyNamespaces(view kubeindex.Snapshot, proved map[string]bool, kinds map[string]bool, now time.Time) ([]TopologyCard, []TopologyEdge) {
	cards := map[string]*TopologyCard{}
	add := func(namespace string) *TopologyCard {
		if namespace == "" || proved != nil && !proved[namespace] {
			return nil
		}
		card := cards[namespace]
		if card == nil {
			card = &TopologyCard{ID: "ns:" + namespace, Type: TopologyCardNamespace, Namespace: namespace, Name: namespace, Health: topologyHealthOK, Counts: map[string]int{}, UnitCounts: map[string]int{}}
			cards[namespace] = card
		}
		return card
	}
	for namespace := range proved {
		add(namespace)
	}
	byUID := make(map[string]kubeindex.Record, len(view.Records))
	records := make([]kubeindex.Record, 0, len(view.Records))
	for _, record := range view.Records {
		if record.Kind == "Namespace" {
			add(record.Name)
			continue
		}
		if !topologyCardKinds[record.Kind] {
			continue
		}
		card := add(record.Namespace)
		if card == nil {
			continue
		}
		records = append(records, record)
		byUID[record.UID] = record
		if kinds == nil || kinds[record.Kind] {
			card.Counts[record.Kind]++
		}
	}
	byName := make(map[string]string, len(records))
	for _, record := range records {
		byName[record.Namespace+"\x00"+record.Kind+"\x00"+record.Name] = record.UID
	}
	for _, record := range records {
		if kinds != nil && !kinds[record.Kind] || !topologyIsUnit(record, byUID, byName) {
			continue
		}
		cards[record.Namespace].UnitCounts[record.Kind]++
	}
	for _, item := range kubebreaks.Classify(records, now) {
		card := cards[item.Root.Namespace]
		if card == nil {
			continue
		}
		severity := topologyHealthWarning
		if item.Severity == "critical" {
			severity = topologyHealthCritical
		}
		card.Health = worseTopologyHealth(card.Health, severity)
		card.Broken++
	}
	lines := []topologyLine{}
	for _, record := range records {
		for _, linked := range record.References["linked_refs"] {
			kind, other, _, ok := parseTopologyRef(linked)
			if !ok || other == record.Namespace {
				continue
			}
			if kind == "Gateway" {
				lines = append(lines, topologyLine{from: other, to: record.Namespace, edge: kubegraph.RoutesTo})
			} else {
				lines = append(lines, topologyLine{from: record.Namespace, to: other, edge: kubegraph.RoutesTo})
			}
		}
	}
	edges := bundleTopologyLines(lines, func(namespace string) string {
		if cards[namespace] == nil {
			return ""
		}
		return "ns:" + namespace
	})
	result := make([]TopologyCard, 0, len(cards))
	for _, card := range cards {
		result = append(result, *card)
	}
	return result, edges
}

// topologyDisplay maps a line end to its card for the groups and focus
// levels, recording the cards it draws.
type topologyDisplay struct {
	units      *topologyUnits
	unreadable map[string]string
	cards      map[string]TopologyCard
}

func (display *topologyDisplay) notReadOrExternal(end string) string {
	switch {
	case strings.HasPrefix(end, "x:"):
		card := externalTopologyCard(strings.TrimPrefix(end, "x:"))
		display.cards[card.ID] = card
		return card.ID
	case strings.HasPrefix(end, "n:"):
		kind := strings.TrimPrefix(end, "n:")
		card := notReadTopologyCard(display.units.namespace, kind, display.unreadable[kind])
		display.cards[card.ID] = card
		return card.ID
	case end == topologyOtherNamespacesEnd:
		card := TopologyCard{ID: "notread:" + display.units.namespace + "/" + TopologyOtherNamespaces, Type: TopologyCardNotRead, Namespace: display.units.namespace, Name: "Other namespaces", Reason: "namespace_not_readable"}
		display.cards[card.ID] = card
		return card.ID
	}
	return ""
}

func topologyGroups(view kubeindex.Snapshot, query TopologyQuery, kinds map[string]bool, unreadable map[string]string, inbound []topologyInboundLink, now time.Time) ([]TopologyCard, []TopologyEdge, error) {
	units := buildTopologyUnits(view.Records, query.Namespace, nil, unreadable, now)
	units.addInbound(inbound)
	display := &topologyDisplay{units: units, unreadable: unreadable, cards: map[string]TopologyCard{}}
	groups := map[string]*TopologyCard{}
	groupCard := func(key string) string {
		return "app:" + query.Namespace + "/" + key
	}
	member := func(unit string) bool {
		return query.Group != "" && units.keys[unit] == query.Group && !topologyEntryKinds[units.byUID[unit].Kind]
	}
	// Whether the app exists does not depend on which kinds are drawn.
	found := false
	for _, unit := range units.units {
		found = found || member(unit)
	}
	if query.Group != "" && !found {
		return nil, nil, ErrTopologyResourceGone
	}
	for _, unit := range units.units {
		record := units.byUID[unit]
		if kinds != nil && !kinds[record.Kind] {
			continue
		}
		if topologyEntryKinds[record.Kind] || member(unit) {
			card := units.resourceCard(unit)
			display.cards[card.ID] = card
			continue
		}
		key := units.keys[unit]
		group := groups[key]
		if group == nil {
			name := key
			if key == TopologyUnattachedGroup {
				name = "Unattached configuration"
			}
			group = &TopologyCard{ID: groupCard(key), Type: TopologyCardGroup, Namespace: query.Namespace, Name: name, Group: key, KeySource: units.sources[unit], Health: topologyHealthOK, Counts: map[string]int{}, UnitCounts: map[string]int{}}
			groups[key] = group
		}
		if topologySourceRank(units.sources[unit]) < topologySourceRank(group.KeySource) {
			group.KeySource = units.sources[unit]
		}
		group.Health = worseTopologyHealth(group.Health, units.health[unit])
		group.Broken += len(units.broken[unit])
		group.Counts[record.Kind]++
		group.UnitCounts[record.Kind]++
		for _, folded := range units.members[unit] {
			group.Counts[folded.Kind]++
		}
	}
	for _, group := range groups {
		display.cards[group.ID] = *group
	}
	edges := bundleTopologyLines(units.lines, func(end string) string {
		if strings.HasPrefix(end, "u:") {
			unit := strings.TrimPrefix(end, "u:")
			record := units.byUID[unit]
			if kinds != nil && !kinds[record.Kind] {
				return ""
			}
			if topologyEntryKinds[record.Kind] || member(unit) {
				return topologyResourceID(record.Kind, record.Namespace, record.Name)
			}
			return groupCard(units.keys[unit])
		}
		end = display.notReadOrExternal(end)
		if end != "" && kinds != nil && display.cards[end].Kind != "" && !kinds[display.cards[end].Kind] {
			delete(display.cards, end)
			return ""
		}
		return end
	})
	if query.Group != "" {
		// One app open: its resources, and the cards one line away.
		keep := map[string]bool{}
		for id, card := range display.cards {
			if card.Type == TopologyCardResource && !card.External && card.Group == query.Group && !topologyEntryKinds[card.Kind] {
				keep[id] = true
			}
		}
		near := map[string]bool{}
		for _, edge := range edges {
			if keep[edge.From] {
				near[edge.To] = true
			}
			if keep[edge.To] {
				near[edge.From] = true
			}
		}
		for id := range near {
			keep[id] = true
		}
		filtered := edges[:0]
		for _, edge := range edges {
			if keep[edge.From] && keep[edge.To] {
				filtered = append(filtered, edge)
			}
		}
		edges = filtered
		for id := range display.cards {
			if !keep[id] {
				delete(display.cards, id)
			}
		}
	}
	cards := make([]TopologyCard, 0, len(display.cards))
	for _, card := range display.cards {
		cards = append(cards, card)
	}
	return cards, edges, nil
}

func topologySourceRank(source string) int {
	for rank, candidate := range []string{"part-of", "name", "app", "k8s-app", "owner", "related", "unattached", "self"} {
		if source == candidate {
			return rank
		}
	}
	return 99
}

// topologyFocus draws one resource, what it uses and what uses it (one line
// each way), and the chain of resources it owns or is owned by. Configuration
// the cluster injects, or that many workloads share, is one card.
func topologyFocus(view kubeindex.Snapshot, query TopologyQuery, kinds map[string]bool, unreadable map[string]string, inbound []topologyInboundLink, now time.Time) ([]TopologyCard, []TopologyEdge, error) {
	kind, namespace, name, _ := parseTopologyRef(query.Ref)
	root := ""
	for _, record := range view.Records {
		if record.Kind == kind && record.Namespace == namespace && record.Name == name && record.UID != "" {
			root = record.UID
			break
		}
	}
	if root == "" {
		return nil, nil, ErrTopologyResourceGone
	}
	units := buildTopologyUnits(view.Records, namespace, map[string]bool{root: true}, unreadable, now)
	units.addInbound(inbound)
	display := &topologyDisplay{units: units, unreadable: unreadable, cards: map[string]TopologyCard{}}
	shared := units.sharedConfig(root)
	sharedID := "shared:" + namespace
	cardOf := func(end string) string {
		if strings.HasPrefix(end, "u:") {
			unit := strings.TrimPrefix(end, "u:")
			if shared[unit] {
				return sharedID
			}
			record := units.byUID[unit]
			return topologyResourceID(record.Kind, record.Namespace, record.Name)
		}
		return display.notReadOrExternal(end)
	}
	for _, unit := range units.units {
		if !shared[unit] {
			card := units.resourceCard(unit)
			display.cards[card.ID] = card
		}
	}
	if card, ok := units.sharedConfigCard(sharedID, shared, kinds); ok {
		display.cards[sharedID] = card
	}
	all := bundleTopologyLines(units.lines, cardOf)
	start := topologyResourceID(kind, namespace, name)
	shown := map[string]bool{start: true}
	for _, edge := range all {
		other := ""
		switch start {
		case edge.From:
			other = edge.To
		case edge.To:
			other = edge.From
		default:
			continue
		}
		card, ok := display.cards[other]
		if !ok || kinds != nil && card.Kind != "" && !kinds[card.Kind] {
			continue
		}
		shown[other] = true
	}
	chain := units.focusChain(root, unreadable, now)
	for _, card := range chain.cards {
		// Cards are keyed by id, so an owner the chain shares with the direct
		// links is drawn once.
		if kinds != nil && card.Kind != "" && !kinds[card.Kind] {
			continue
		}
		display.cards[card.ID] = card
		shown[card.ID] = true
	}
	if focus, ok := display.cards[start]; ok && chain.down {
		// The chain draws every record folded into the focus.
		focus.Collapsed = nil
		display.cards[start] = focus
	}
	for id, folded := range chain.drawnFrom {
		owner, ok := display.cards[id]
		if !ok || owner.Collapsed == nil {
			continue
		}
		collapsed := *owner.Collapsed
		collapsed.Kinds = maps.Clone(collapsed.Kinds)
		for kind, count := range folded {
			collapsed.Count -= count
			if collapsed.Kinds[kind] -= count; collapsed.Kinds[kind] <= 0 {
				delete(collapsed.Kinds, kind)
			}
		}
		owner.Collapsed = &collapsed
		if collapsed.Count <= 0 {
			owner.Collapsed = nil
		}
		display.cards[id] = owner
	}
	cards := make([]TopologyCard, 0, len(shown))
	for id := range shown {
		card := display.cards[id]
		hop := 1
		if id == start {
			hop = 0
		}
		card.Hop = &hop
		cards = append(cards, card)
	}
	edges := make([]TopologyEdge, 0, len(all)+len(chain.edges))
	for _, edge := range all {
		if !shown[edge.From] || !shown[edge.To] {
			continue
		}
		if edge.Type == kubegraph.Manages && chain.ids[edge.From] && chain.ids[edge.To] {
			// The chain's owns lines draw this ownership.
			continue
		}
		if (edge.From == sharedID || edge.To == sharedID) && edge.From != start && edge.To != start {
			// Shared configuration draws no line out to other apps.
			continue
		}
		edges = append(edges, edge)
	}
	for _, edge := range chain.edges {
		if shown[edge.From] && shown[edge.To] {
			edges = append(edges, edge)
		}
	}
	return cards, edges, nil
}

// sharedConfig names the ConfigMaps and Secrets one line from the focus that
// the focus map folds into one card: those the cluster injects, and those 5 or
// more workloads of the namespace use. The focus itself never folds.
func (units *topologyUnits) sharedConfig(root string) map[string]bool {
	users := map[string]map[string]bool{}
	adjacent := map[string]bool{}
	for _, line := range units.lines {
		if line.notRead || !strings.HasPrefix(line.from, "u:") || !strings.HasPrefix(line.to, "u:") {
			continue
		}
		from, to := strings.TrimPrefix(line.from, "u:"), strings.TrimPrefix(line.to, "u:")
		for _, pair := range [][2]string{{from, to}, {to, from}} {
			config, user := pair[0], pair[1]
			kind := units.byUID[config].Kind
			if config == user || kind != "ConfigMap" && kind != "Secret" || topologyConfigKinds[units.byUID[user].Kind] {
				continue
			}
			if users[config] == nil {
				users[config] = map[string]bool{}
			}
			users[config][user] = true
			if user == root {
				adjacent[config] = true
			}
		}
	}
	shared := map[string]bool{}
	for config := range adjacent {
		if config != root && (topologyInjectedConfig[units.byUID[config].Name] || len(users[config]) >= topologySharedConfigUsers) {
			shared[config] = true
		}
	}
	return shared
}

// sharedConfigCard draws the folded configuration as one card that lists its
// members, keeping only the kinds the filter draws.
func (units *topologyUnits) sharedConfigCard(id string, shared map[string]bool, kinds map[string]bool) (TopologyCard, bool) {
	card := TopologyCard{ID: id, Type: TopologyCardSharedConfig, Namespace: units.namespace, Name: "Shared config", Health: topologyHealthOK, Counts: map[string]int{}}
	for unit := range shared {
		record := units.byUID[unit]
		if kinds != nil && !kinds[record.Kind] {
			continue
		}
		card.Members = append(card.Members, TopologyMember{Kind: record.Kind, Name: record.Name, Ref: topologyRef(record.Kind, record.Namespace, record.Name)})
		card.Counts[record.Kind]++
	}
	sort.Slice(card.Members, func(left, right int) bool { return card.Members[left].Ref < card.Members[right].Ref })
	card.Count = len(card.Members)
	return card, card.Count > 0
}

// topologyChain is the focus chain: the cards above and below the focus along
// controlling owners, and the owns lines between them.
type topologyChain struct {
	cards []TopologyCard
	edges []TopologyEdge
	// ids are every card on the chain, the focus and its top owner included.
	ids map[string]bool
	// down is set when the chain draws the records folded into the focus.
	down bool
	// drawnFrom counts, by unit card and kind, the folded records the chain
	// draws on their own cards, so that unit's collapsed count leaves them out.
	drawnFrom map[string]map[string]int
}

func (chain *topologyChain) owns(from, to, via string) {
	edge := TopologyEdge{ID: from + ">" + to + ":" + string(TopologyOwns), From: from, To: to, Type: TopologyOwns, Count: 1, Via: via}
	if via != "" {
		edge.ID += ":via"
	}
	chain.edges = append(chain.edges, edge)
}

// focusChain builds the chain of the focus record. Upward, each controlling
// owner the inventory holds, to the workload. Downward, for a workload: its
// live ReplicaSets or its Jobs, then the Pods, at most TopologyMaxChainItems
// of each with the broken first and one "more" card for the rest; a
// Deployment's ReplicaSets scaled to zero are one older revisions card; a
// chain kind the credential cannot read is one not-read card. Each Pod under
// a ReplicaSet or Job has a line from it, and a second line straight from the
// workload whose via names that ReplicaSet or Job, for a map that hides it.
func (units *topologyUnits) focusChain(root string, unreadable map[string]string, now time.Time) topologyChain {
	chain := topologyChain{ids: map[string]bool{}, drawnFrom: map[string]map[string]int{}}
	focus := units.byUID[root]
	focusID := topologyResourceID(focus.Kind, focus.Namespace, focus.Name)
	chain.ids[focusID] = true
	add := func(card TopologyCard) {
		chain.cards = append(chain.cards, card)
		chain.ids[card.ID] = true
	}
	ownerOf := func(record kubeindex.Record) (kubeindex.Record, bool) {
		owner, ok := topologyControllingOwner(record.Owners)
		if !ok {
			return kubeindex.Record{}, false
		}
		uid := owner.UID
		if uid == "" {
			uid = units.byName[owner.Kind+"\x00"+owner.Name]
		}
		next, exists := units.byUID[uid]
		return next, exists
	}

	// Upward: path[0] is the focus, each next one its owner.
	path := []kubeindex.Record{focus}
	for current := focus; len(path) < 16 && topologyFoldedKinds[current.Kind]; {
		owner, ok := ownerOf(current)
		if !ok || owner.UID == root {
			break
		}
		path = append(path, owner)
		current = owner
	}
	ids := make([]string, len(path))
	for position, record := range path {
		ids[position] = topologyResourceID(record.Kind, record.Namespace, record.Name)
		if position == 0 {
			continue
		}
		if unit := units.unitOf[record.UID]; unit == record.UID {
			add(units.resourceCard(unit))
		} else {
			add(units.recordCard(record, now))
			owner := units.byUID[unit]
			ownerID := topologyResourceID(owner.Kind, owner.Namespace, owner.Name)
			if chain.drawnFrom[ownerID] == nil {
				chain.drawnFrom[ownerID] = map[string]int{}
			}
			chain.drawnFrom[ownerID][record.Kind]++
		}
		chain.owns(ids[position], ids[position-1], "")
		if position >= 2 {
			chain.owns(ids[position], ids[position-2], ids[position-1])
		}
	}

	// Downward: the records folded into the focus, by their owner.
	members := units.members[root]
	children := map[string][]kubeindex.Record{}
	for _, member := range members {
		if owner, ok := ownerOf(member); ok {
			children[owner.UID] = append(children[owner.UID], member)
		}
	}
	chain.down = len(members) > 0
	middle, pods := []kubeindex.Record{}, []kubeindex.Record{}
	for _, child := range children[root] {
		if child.Kind == "Pod" {
			pods = append(pods, child)
		} else {
			middle = append(middle, child)
		}
	}
	parents := map[string]string{}
	hiddenPods := []kubeindex.Record{}
	if len(middle) > 0 {
		var drawn, rest []kubeindex.Record
		if focus.Kind == "Deployment" {
			// The live ReplicaSets: those that run or still hold Pods, or the
			// newest when none does. The rest are older revisions.
			for _, replicaSet := range middle {
				if replicaSet.Replicas > 0 || len(children[replicaSet.UID]) > 0 {
					drawn = append(drawn, replicaSet)
				} else {
					rest = append(rest, replicaSet)
				}
			}
			if len(drawn) == 0 {
				sortTopologyChain(rest, now, true, nil)
				drawn, rest = rest[:1], rest[1:]
			}
			sortTopologyChain(drawn, now, false, nil)
			if len(rest) > 0 {
				add(TopologyCard{ID: "older:" + focus.Kind + "/" + focus.Namespace + "/" + focus.Name, Type: TopologyCardOlderRevisions, Kind: "ReplicaSet", Namespace: focus.Namespace, Name: "older revisions", Parent: focusID, Health: topologyHealthOK, Count: len(rest)})
				chain.owns(focusID, chain.cards[len(chain.cards)-1].ID, "")
			}
		} else {
			sortTopologyChain(middle, now, true, units)
			drawn, rest = middle, nil
			if len(middle) > TopologyMaxChainItems {
				drawn, rest = middle[:TopologyMaxChainItems], middle[TopologyMaxChainItems:]
				add(units.moreCard(focus, focusID, rest, now))
				chain.owns(focusID, chain.cards[len(chain.cards)-1].ID, "")
			}
		}
		for _, record := range drawn {
			card := units.recordCard(record, now)
			card.Parent = focusID
			add(card)
			chain.owns(focusID, card.ID, "")
			for _, pod := range children[record.UID] {
				pods = append(pods, pod)
				parents[pod.UID] = card.ID
			}
		}
		for _, record := range rest {
			hiddenPods = append(hiddenPods, children[record.UID]...)
		}
	}
	sortTopologyChain(pods, now, false, units)
	if len(pods) > TopologyMaxChainItems {
		hiddenPods = append(hiddenPods, pods[TopologyMaxChainItems:]...)
		pods = pods[:TopologyMaxChainItems]
	}
	for _, pod := range pods {
		card := units.recordCard(pod, now)
		card.Parent = focusID
		if parent := parents[pod.UID]; parent != "" {
			card.Parent = parent
			chain.owns(parent, card.ID, "")
			chain.owns(focusID, card.ID, parent)
		} else {
			chain.owns(focusID, card.ID, "")
		}
		add(card)
	}
	if len(hiddenPods) > 0 {
		add(units.moreCard(focus, focusID, hiddenPods, now))
		chain.owns(focusID, chain.cards[len(chain.cards)-1].ID, "")
	}
	for _, kind := range topologyChainKinds[focus.Kind] {
		if reason := unreadable[kind]; reason != "" {
			card := notReadTopologyCard(focus.Namespace, kind, reason)
			card.Parent = focusID
			add(card)
			chain.owns(focusID, card.ID, "")
		}
	}
	return chain
}

// moreCard stands for the chain records of one kind past the bound, with the
// worst health among them.
func (units *topologyUnits) moreCard(focus kubeindex.Record, focusID string, records []kubeindex.Record, now time.Time) TopologyCard {
	kind := records[0].Kind
	card := TopologyCard{ID: "more:" + focus.Kind + "/" + focus.Namespace + "/" + focus.Name + "/" + kind, Type: TopologyCardMore, Kind: kind, Namespace: focus.Namespace, Name: "more", Parent: focusID, Health: topologyHealthOK, Count: len(records)}
	for _, record := range records {
		if hidden := units.recordCard(record, now); hidden.Broken > 0 {
			card.Broken++
			card.Health = worseTopologyHealth(card.Health, hidden.Health)
		}
	}
	return card
}

// sortTopologyChain orders chain records: broken first when units is set,
// then the newest first when newest is set, then by name.
func sortTopologyChain(records []kubeindex.Record, now time.Time, newest bool, units *topologyUnits) {
	broken := map[string]bool{}
	if units != nil {
		for _, record := range records {
			broken[record.UID] = kubebreaks.Rule(record, now) != ""
		}
	}
	sort.SliceStable(records, func(left, right int) bool {
		a, b := records[left], records[right]
		if broken[a.UID] != broken[b.UID] {
			return broken[a.UID]
		}
		if newest && !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.After(b.CreatedAt)
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.UID < b.UID
	})
}

// TopologyOtherNamespaces names the not-read card that stands for resources
// in namespaces this reader cannot read which link into the drawn namespace.
// It carries no names from those namespaces.
const TopologyOtherNamespaces = "~other-namespaces"

const topologyOtherNamespacesEnd = "o:"

// maxTopologyInbound bounds the links from other namespaces one answer draws.
const maxTopologyInbound = 200

// topologyInboundLink is one link from a resource in another namespace to a
// resource in the drawn one, as that resource's linked_refs name it.
type topologyInboundLink struct {
	source   string // Kind/ns/name of the resource in the other namespace
	kind     string // kind of the target in the drawn namespace
	name     string
	readable bool
}

// topologyInboundIndex is the reverse of every record's linked_refs: for each
// namespace, the links that come into it from another namespace, sorted by
// source and target.
func topologyInboundIndex(records []kubeindex.Record) map[string][]topologyInboundLink {
	index := map[string][]topologyInboundLink{}
	for _, record := range records {
		for _, linked := range record.References["linked_refs"] {
			kind, namespace, name, ok := parseTopologyRef(linked)
			if !ok || namespace == record.Namespace || !topologyCardKinds[record.Kind] {
				continue
			}
			index[namespace] = append(index[namespace], topologyInboundLink{source: topologyRef(record.Kind, record.Namespace, record.Name), kind: kind, name: name})
		}
	}
	for namespace, links := range index {
		sort.Slice(links, func(left, right int) bool {
			if links[left].source != links[right].source {
				return links[left].source < links[right].source
			}
			return links[left].kind+"/"+links[left].name < links[right].kind+"/"+links[right].name
		})
		index[namespace] = links
	}
	return index
}

// topologyInbound returns the links into namespace from other namespaces,
// at most maxTopologyInbound, and the error code of a read that failed. A
// source in a namespace this request may not read is marked unreadable, and
// is drawn without its name. When the readable namespaces cannot be proved,
// every source counts as unreadable, and a failure other than a denial is
// reported.
func (service *Service) topologyInbound(ctx context.Context, namespace string) ([]topologyInboundLink, string) {
	ctx, cancel := ensureOperationBudget(ctx)
	defer cancel()
	kinds := []string{}
	for _, kind := range []string{"Service", "HTTPRoute", "Gateway"} {
		if !service.resourceExcluded(kind) {
			kinds = append(kinds, kind)
		}
	}
	read := service.topologyInboundRead
	if read == nil {
		read = func(ctx context.Context, kinds ...string) (kubeindex.Snapshot, kubeindex.Status, error) {
			return service.CachedNamespaceSnapshot(ctx, "", kinds...)
		}
	}
	view, _, err := read(ctx, kinds...)
	if err != nil {
		return nil, DiagnoseError(err).Code
	}
	links := topologyInboundIndex(view.Records)[namespace]
	if len(links) == 0 {
		return nil, ""
	}
	failure := ""
	proved, err := service.authorizeWorkloadScope(ctx, "")
	if err != nil && !errors.Is(err, ErrForbidden) {
		failure = topologyAuthorityFailure(err)
	}
	if len(links) > maxTopologyInbound {
		links = links[:maxTopologyInbound]
	}
	result := make([]topologyInboundLink, len(links))
	for position, link := range links {
		_, source, _, _ := parseTopologyRef(link.source)
		link.readable = err == nil && (proved == nil || proved[source])
		result[position] = link
	}
	return result, failure
}

// topologyAuthorityFailure names why the readable namespaces could not be
// proved. An unverified proof carries the failure that stopped it (the
// cluster's answer, a timeout, the store); naming the wrapper would call
// every such failure a sync still loading.
func topologyAuthorityFailure(err error) string {
	var unverified *inventoryAuthorityUnavailable
	if errors.As(err, &unverified) {
		if unverified.cause != nil {
			if code := DiagnoseError(unverified.cause).Code; code != "" && code != "inventory_not_ready" {
				return code
			}
		}
		return "authority_unverified"
	}
	return DiagnoseError(err).Code
}

// addInbound draws the links into this namespace: the far end is an external
// card when its namespace is readable, and the other-namespaces card when not.
func (units *topologyUnits) addInbound(links []topologyInboundLink) {
	for _, link := range links {
		uid := units.byName[link.kind+"\x00"+link.name]
		if uid == "" {
			continue
		}
		target := "u:" + units.unitOf[uid]
		source := topologyOtherNamespacesEnd
		if link.readable {
			source = "x:" + link.source
		}
		line := topologyLine{from: source, to: target, edge: kubegraph.RoutesTo, notRead: !link.readable}
		if link.kind == "Gateway" {
			line.from, line.to = line.to, line.from
		}
		units.lines = append(units.lines, line)
	}
}
