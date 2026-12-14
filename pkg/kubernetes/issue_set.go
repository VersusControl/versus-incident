package kubernetes

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	kubebreaks "github.com/VersusControl/versus-incident/pkg/kubernetes/breaks"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
)

// issueSetLimit is how many broken issues a kept issue set holds: the first
// page of an unfiltered broken-issue list of up to this many rows answers from
// the set.
const issueSetLimit = 50

// issueKinds are the inventory kinds broken issues are classified from.
var issueKinds = []string{"Pod", "ReplicaSet", "Deployment", "StatefulSet", "DaemonSet", "Job", "Node", "Event"}

// issueSet is the broken-issue answer of one inventory generation, across
// every namespace: the counts by namespace and severity of every broken issue,
// and the first issueSetLimit issues in list order. It is built once per
// generation, by the capture cycle or by the first read that needs it, and
// replaced, never appended, by the next one. A read filters it to the
// namespaces that read may see, so the set never carries the authority of the
// read that built it.
type issueSet struct {
	// key names the generation and the state of its issue kinds.
	key string
	// capturedAt is when the generation's inventory was observed, the time
	// the issues are judged at.
	capturedAt time.Time
	// expires, when set, ends a set a read built: a replica that does not
	// capture keeps its own set for one capture interval at most.
	expires time.Time
	items   []Issue
	breaks  map[string]kubebreaks.Break
	// counts holds, per namespace (empty for cluster-scoped roots), the
	// number of broken issues by severity.
	counts map[string]map[string]int
	// all holds, per namespace, the number of every current issue, broken
	// or not, by severity: the totals an unfiltered issue list reports.
	all map[string]map[string]int
	// crossNamespace is set when a record of one namespace is joined to a
	// root in another (an event whose involved object lives elsewhere, say),
	// so the evidence of a root may come from a namespace a reader cannot
	// see.
	crossNamespace bool
}

// issueSetKey names a generation and the state of the kinds its issues are
// classified from, so a generation served with failed or loading kinds is
// never answered from a set built while they were ready.
func issueSetKey(revision string, kinds map[string]kubeindex.KindStatus) string {
	if revision == "" {
		return ""
	}
	parts := []string{revision}
	for _, kind := range issueKinds {
		state := kinds[kind]
		parts = append(parts, kind+"="+state.State+"/"+state.Error+"/"+strconv.FormatBool(state.Partial)+"/"+strconv.FormatBool(state.Absent)+"/"+state.ObservedAt.UTC().Format(time.RFC3339Nano))
	}
	return strings.Join(parts, "\x00")
}

// buildIssueSet classifies the broken issues of a whole-cluster view and
// keeps them as the scope's issue set. partial says whether the view is
// incomplete, so roots it does not show are not forgotten. ttl, when set,
// bounds how long the set is served.
func (service *Service) buildIssueSet(key string, view kubeindex.Snapshot, partial bool, ttl time.Duration) *issueSet {
	if key == "" {
		return nil
	}
	records := make([]kubeindex.Record, 0, len(view.Records))
	for _, record := range issueKindRecords(view.Records) {
		if state := view.Kinds[record.Kind]; state.State == "error" && (state.Error == "forbidden" || state.Error == "unauthorized") {
			continue
		}
		records = append(records, record)
	}
	_, now, _ := issueObservationBounds(view)
	if now.IsZero() {
		now = time.Now().UTC()
	}
	broken := kubebreaks.Classify(records, now)
	service.rememberBreaks(broken, "", now, partial)
	set := &issueSet{key: key, capturedAt: now, breaks: map[string]kubebreaks.Break{}, counts: map[string]map[string]int{}, all: map[string]map[string]int{}}
	if ttl > 0 {
		set.expires = time.Now().Add(ttl)
	}
	items := make([]Issue, 0, len(broken))
	byRoot := make(map[string]kubebreaks.Break, len(broken))
	for _, item := range broken {
		items = append(items, breakIssue(item, now))
		byRoot[item.Root.UID] = item
		counts := set.counts[item.Root.Namespace]
		if counts == nil {
			counts = map[string]int{}
			set.counts[item.Root.Namespace] = counts
		}
		counts[item.Severity]++
	}
	byUID := make(map[string]kubeindex.Record, len(records))
	for _, record := range records {
		byUID[record.UID] = record
	}
	set.crossNamespace = joinsAcrossNamespaces(records, byUID)
	for _, issue := range groupIssues(records, byUID, byRoot, now) {
		counts := set.all[issue.Root.Namespace]
		if counts == nil {
			counts = map[string]int{}
			set.all[issue.Root.Namespace] = counts
		}
		counts[issue.Severity]++
	}
	sort.Slice(items, func(left, right int) bool { return issueListLess(items[left], items[right]) })
	set.items = items[:min(len(items), issueSetLimit):min(len(items), issueSetLimit)]
	for _, issue := range set.items {
		set.breaks[issue.Root.UID] = byRoot[issue.Root.UID]
	}
	service.changes.mu.Lock()
	if service.changes.issueSets == nil {
		service.changes.issueSets = map[kubeindex.Scope]*issueSet{}
	}
	service.changes.issueSets[service.indexScope()] = set
	service.changes.mu.Unlock()
	return set
}

// keptIssueSet returns the scope's issue set when it was built for key and
// has not expired.
func (service *Service) keptIssueSet(key string) *issueSet {
	if key == "" {
		return nil
	}
	service.changes.mu.Lock()
	defer service.changes.mu.Unlock()
	set := service.changes.issueSets[service.indexScope()]
	if set == nil || set.key != key || !set.expires.IsZero() && time.Now().After(set.expires) {
		return nil
	}
	return set
}

// captureIssueSet keeps the issue set of a generation the capture cycle has
// just prepared, so the first read after it answers without classifying.
func (service *Service) captureIssueSet(generation inventoryGeneration) {
	partial := len(generation.Pending) > 0 || generation.EvidenceFailure != ""
	for _, kind := range issueKinds {
		state := generation.View.Kinds[kind]
		if state.State != "ready" || state.Partial {
			partial = true
		}
	}
	service.buildIssueSet(issueSetKey(generation.Revision, generation.View.Kinds), generation.View, partial, 0)
}

// serve returns the set's issues and counts that a read limited to proved
// namespaces (nil for every namespace) may see. ok is false when the set
// holds fewer of those issues than the first page of limit rows shows, or
// holds cluster-scoped issues and the read is limited to some namespaces;
// such a read is answered by classifying instead.
func (set *issueSet) serve(proved map[string]bool, limit int) (items []Issue, bySeverity map[string]int, total int, ok bool) {
	if proved != nil && (len(set.counts[""]) > 0 || len(set.all[""]) > 0 || set.crossNamespace) {
		// A cluster-scoped root (a Node) is judged from records of every
		// namespace, its events among them, and so is a root that a record
		// of another namespace is joined to. A reader limited to some
		// namespaces must not see what the others hold, so its answer is
		// classified from its own records instead.
		return nil, nil, 0, false
	}
	visible := func(namespace string) bool { return proved == nil || namespace == "" || proved[namespace] }
	items = make([]Issue, 0, len(set.items))
	for _, issue := range set.items {
		if visible(issue.Root.Namespace) {
			items = append(items, issue)
		}
	}
	bySeverity = map[string]int{}
	for namespace, counts := range set.counts {
		if !visible(namespace) {
			continue
		}
		for severity, count := range counts {
			bySeverity[severity] += count
			total += count
		}
	}
	return items, bySeverity, total, len(items) >= min(limit, total)
}

// allTotals returns the number of every current issue by severity in the
// namespaces a read limited to proved (nil for every namespace) may see.
func (set *issueSet) allTotals(proved map[string]bool) map[string]int {
	totals := map[string]int{}
	for namespace, counts := range set.all {
		if proved != nil && namespace != "" && !proved[namespace] {
			continue
		}
		for severity, count := range counts {
			totals[severity] += count
		}
	}
	return totals
}

// joinsAcrossNamespaces reports whether any namespaced record is joined to a
// root in another namespace: through its owners, or, for an event, through
// the object it involves.
func joinsAcrossNamespaces(records []kubeindex.Record, byUID map[string]kubeindex.Record) bool {
	// Roots by UID, including owners the inventory does not hold: an event
	// joins a root by the UID it involves.
	rootNamespace := map[string]string{}
	for _, record := range records {
		if record.Kind == "Event" {
			continue
		}
		root := kubebreaks.Root(record, byUID)
		rootNamespace[root.UID] = root.Namespace
		if record.Namespace != "" && root.Namespace != record.Namespace {
			return true
		}
	}
	for _, record := range records {
		if record.Kind != "Event" || record.Namespace == "" || record.Target == nil {
			continue
		}
		uid := record.Target.UID
		if target, exists := byUID[uid]; exists {
			uid = kubebreaks.Root(target, byUID).UID
		}
		if namespace, joined := rootNamespace[uid]; joined && namespace != record.Namespace {
			return true
		}
	}
	return false
}

// issueKindRecords keeps the records of the kinds issues are found in.
func issueKindRecords(records []kubeindex.Record) []kubeindex.Record {
	kept := make([]kubeindex.Record, 0, len(records))
	for _, record := range records {
		if slices.Contains(issueKinds, record.Kind) {
			kept = append(kept, record)
		}
	}
	return kept
}

// issueSetRead reports whether a live issue read is the first page of the
// unfiltered broken-issue list that a kept issue set answers.
func issueSetRead(options IssueOptions) bool {
	return options.Broken && !options.unpaged && !options.captureOnly && options.Cursor == "" && options.Namespace == "" && options.Severity == "" && options.Kind == "" && options.RootUID == "" && options.targetObject == nil && normalizePageLimit(options.Limit) <= issueSetLimit
}

// issueListLess orders issues as every issue list shows them: by severity,
// broken first, newest break first, then by count and identity.
func issueListLess(first, second Issue) bool {
	if severityRank(first.Severity) != severityRank(second.Severity) {
		return severityRank(first.Severity) < severityRank(second.Severity)
	}
	if first.Broken != second.Broken {
		return first.Broken
	}
	// Newest break first within a severity; issues without a break time
	// follow those with one.
	if (first.BrokeAt == nil) != (second.BrokeAt == nil) {
		return first.BrokeAt != nil
	}
	if first.BrokeAt != nil && second.BrokeAt != nil && !first.BrokeAt.Equal(*second.BrokeAt) {
		return first.BrokeAt.After(*second.BrokeAt)
	}
	if first.Count != second.Count {
		return first.Count > second.Count
	}
	// The rest is a total order over issue identity, so issues that tie on
	// everything above (a Deployment and a StatefulSet both named "web")
	// keep one order on every read and offset pages never overlap.
	if first.Root.Kind != second.Root.Kind {
		return first.Root.Kind < second.Root.Kind
	}
	if first.Root.Namespace != second.Root.Namespace {
		return first.Root.Namespace < second.Root.Namespace
	}
	if first.Root.Name != second.Root.Name {
		return first.Root.Name < second.Root.Name
	}
	if first.Root.UID != second.Root.UID {
		return first.Root.UID < second.Root.UID
	}
	return first.Rule < second.Rule
}
