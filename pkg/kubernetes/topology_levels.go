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
//	       hops=1..3           focus only (default 1)
//	       kinds=A,B,...       optional: only cards of these kinds (counts only these kinds)
//
//	200 {
//	  "level": "groups", "namespace": "shop", "group": "", "ref": "", "hops": 0,
//	  "cards": [Card...],          // sorted by id; every card of the view, at most 5000
//	  "edges": [Edge...],          // sorted by id; only lines between cards in the answer
//	  "truncated": {"shown": 5000, "total": 6214},  // only when the view has more than 5000 cards:
//	              // the answer keeps the focus card, then the nearest hops (focus level),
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
//	           kind is empty, reason "namespace_not_readable", no names from there),
//	  "type":  "namespace" | "group" | "resource" | "not_read",
//	  "kind":  resource or not-read kind ("" for namespace and group cards),
//	  "namespace", "name",
//	  "ref":   "Kind/ns/name" for resource cards (opens focus),
//	  "group": app key of a group card, or of the app a resource card belongs to,
//	  "key_source": how the app key was chosen: "part-of" | "name" | "app" | "k8s-app" | "owner" |
//	                "related" | "unattached" (key "~unattached": unused ConfigMaps, Secrets, claims) | "self",
//	  "health": "ok" | "warning" | "critical"   ("" for not_read and external cards),
//	  "broken": number of broken workloads inside the card,
//	  "counts": {"Deployment": 2, "Pod": 6, ...} for namespace and group cards,
//	  "collapsed": {"count": 4, "kinds": {"ReplicaSet": 1, "Pod": 3}, "health": "critical"}
//	               on a workload card that folded ReplicaSets, Pods and Jobs,
//	  "external": true for a resource in another namespace that a route or an ExternalName Service
//	              links to or from (groups and focus draw links in both directions),
//	  "reason": why a not_read card's kind was not read ("forbidden", "not_collected", ...),
//	  "hop": distance from the focus resource (focus level only; 0 for the focus card)
//	}
//
//	Edge {
//	  "id": "<from>><to>:<type>", "from", "to",
//	  "type": "routes-to" | "exposes" | "manages" | "scales" | "configures" | "uses",
//	  "count": number of resource links bundled into this line,
//	  "not_read": true when one end is a kind that was not read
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
	"sort"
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
	// TopologyMaxHops is the farthest a focus view reaches.
	TopologyMaxHops = 3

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
	Hops      int
	Kinds     []string
}

type Topology struct {
	Level              string             `json:"level"`
	Namespace          string             `json:"namespace,omitempty"`
	Group              string             `json:"group,omitempty"`
	Ref                string             `json:"ref,omitempty"`
	Hops               int                `json:"hops,omitempty"`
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
	ID        string             `json:"id"`
	Type      string             `json:"type"`
	Kind      string             `json:"kind,omitempty"`
	Namespace string             `json:"namespace,omitempty"`
	Name      string             `json:"name"`
	Ref       string             `json:"ref,omitempty"`
	Group     string             `json:"group,omitempty"`
	KeySource string             `json:"key_source,omitempty"`
	Health    string             `json:"health,omitempty"`
	Broken    int                `json:"broken"`
	Counts    map[string]int     `json:"counts,omitempty"`
	Collapsed *TopologyCollapsed `json:"collapsed,omitempty"`
	External  bool               `json:"external,omitempty"`
	Reason    string             `json:"reason,omitempty"`
	Hop       *int               `json:"hop,omitempty"`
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
	result := Topology{Level: query.Level, Namespace: query.Namespace, Group: query.Group, Ref: query.Ref, Hops: query.Hops, Cards: []TopologyCard{}, Edges: []TopologyEdge{}}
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
		if query.Namespace != "" || query.Group != "" || query.Ref != "" || query.Hops != 0 {
			return query, nil, ErrInvalidArguments
		}
	case TopologyLevelGroups:
		if query.Namespace == "" || query.Ref != "" || query.Hops != 0 || query.Group != "" && !safeSegment(query.Group) {
			return query, nil, ErrInvalidArguments
		}
	case TopologyLevelFocus:
		kind, namespace, name, ok := parseTopologyRef(query.Ref)
		if !ok || query.Group != "" || query.Namespace != "" && query.Namespace != namespace || query.Hops < 0 || query.Hops > TopologyMaxHops {
			return query, nil, ErrInvalidArguments
		}
		query.Namespace, query.Ref = namespace, topologyRef(kind, namespace, name)
		if query.Hops == 0 {
			query.Hops = 1
		}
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

// boundTopology keeps at most limit cards: the focus card, then the nearest
// hops of a focus view, then the most broken cards, then the lowest ids, so
// the same view always keeps the same cards. Lines keep only when both ends
// are kept.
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
// namespace or app card holds. Not-read and external cards draw no resource of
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
		case TopologyCardGroup, TopologyCardNamespace:
			for kind, count := range card.Counts {
				counts[kind] += count
			}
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
	lines     []topologyLine
	keys      map[string]string
	sources   map[string]string
}

func buildTopologyUnits(records []kubeindex.Record, namespace string, keep map[string]bool, unreadable map[string]string, now time.Time) *topologyUnits {
	units := &topologyUnits{
		namespace: namespace, byUID: map[string]kubeindex.Record{}, byName: map[string]string{}, unitOf: map[string]string{},
		members: map[string][]kubeindex.Record{}, health: map[string]string{}, folded: map[string]string{},
		broken: map[string]map[string]bool{}, keys: map[string]string{}, sources: map[string]string{},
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
	return card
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
			card = &TopologyCard{ID: "ns:" + namespace, Type: TopologyCardNamespace, Namespace: namespace, Name: namespace, Health: topologyHealthOK, Counts: map[string]int{}}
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
			group = &TopologyCard{ID: groupCard(key), Type: TopologyCardGroup, Namespace: query.Namespace, Name: name, Group: key, KeySource: units.sources[unit], Health: topologyHealthOK, Counts: map[string]int{}}
			groups[key] = group
		}
		if topologySourceRank(units.sources[unit]) < topologySourceRank(group.KeySource) {
			group.KeySource = units.sources[unit]
		}
		group.Health = worseTopologyHealth(group.Health, units.health[unit])
		group.Broken += len(units.broken[unit])
		group.Counts[record.Kind]++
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
	cardOf := func(end string) string {
		if strings.HasPrefix(end, "u:") {
			record := units.byUID[strings.TrimPrefix(end, "u:")]
			return topologyResourceID(record.Kind, record.Namespace, record.Name)
		}
		return display.notReadOrExternal(end)
	}
	for _, unit := range units.units {
		card := units.resourceCard(unit)
		display.cards[card.ID] = card
	}
	all := bundleTopologyLines(units.lines, cardOf)
	adjacent := map[string][]string{}
	for _, edge := range all {
		adjacent[edge.From] = append(adjacent[edge.From], edge.To)
		adjacent[edge.To] = append(adjacent[edge.To], edge.From)
	}
	for _, next := range adjacent {
		sort.Strings(next)
	}
	start := topologyResourceID(kind, namespace, name)
	distance := map[string]int{start: 0}
	queue := []string{start}
	for cursor := 0; cursor < len(queue); cursor++ {
		current := queue[cursor]
		if distance[current] >= query.Hops {
			continue
		}
		for _, next := range adjacent[current] {
			if _, seen := distance[next]; seen {
				continue
			}
			if kinds != nil && display.cards[next].Kind != "" && !kinds[display.cards[next].Kind] {
				continue
			}
			distance[next] = distance[current] + 1
			if display.cards[next].Type == TopologyCardNotRead {
				// A not-read card stands for every unread resource of a kind
				// (or every unreadable namespace): it ends a path, or it
				// would join resources that share nothing.
				continue
			}
			queue = append(queue, next)
		}
	}
	cards := make([]TopologyCard, 0, len(distance))
	for id, hop := range distance {
		card := display.cards[id]
		card.Hop = &hop
		cards = append(cards, card)
	}
	edges := make([]TopologyEdge, 0, len(all))
	for _, edge := range all {
		_, from := distance[edge.From]
		_, to := distance[edge.To]
		if from && to {
			edges = append(edges, edge)
		}
	}
	return cards, edges, nil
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
