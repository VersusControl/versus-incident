package breaks

import (
	"sort"
	"strconv"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/kubernetes/kref"
)

type Termination struct {
	Reason   string    `json:"reason"`
	ExitCode int32     `json:"exit_code"`
	Signal   string    `json:"signal,omitempty"`
	ExitHint string    `json:"exit_hint,omitempty"`
	Count    int       `json:"count"`
	Restarts int       `json:"restarts,omitempty"`
	Init     bool      `json:"init,omitempty"`
	Last     time.Time `json:"last"`
}
type WaitingCount struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
	Init   bool   `json:"init,omitempty"`
}
type ReasonCount struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}
type ConditionReason struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
}
type Evidence struct {
	Terminations   []Termination     `json:"terminations,omitempty"`
	Waiting        []WaitingCount    `json:"waiting,omitempty"`
	PodReasons     []ReasonCount     `json:"pod_reasons,omitempty"`
	Nodes          []ReasonCount     `json:"nodes,omitempty"`
	Conditions     []ConditionReason `json:"conditions,omitempty"`
	WarningReasons []ReasonCount     `json:"warning_reasons,omitempty"`
	Warnings       int               `json:"warning_events"`
	Restarts       int               `json:"restarts,omitempty"`
	Partial        bool              `json:"partial,omitempty"`
	From           time.Time         `json:"from"`
	To             time.Time         `json:"to"`
}
type Break struct {
	Root      kref.Ref
	Rule      string
	Severity  string
	Count     int
	Of        int
	Examples  []kref.Ref
	BrokeAt   time.Time
	FirstSeen time.Time
	Source    string
	Evidence  Evidence
}

func Ref(record index.Record) kref.Ref {
	return kref.Ref{APIVersion: record.APIVersion, Kind: record.Kind, Namespace: record.Namespace, Name: record.Name, UID: record.UID}
}

func Root(record index.Record, byUID map[string]index.Record) kref.Ref {
	root := Ref(record)
	seen := map[string]bool{record.UID: true}
	for depth := 0; depth < 16 && len(record.Owners) > 0; depth++ {
		owner, controlled := controllingOwner(record.Owners)
		if !controlled {
			break
		}
		if owner.Namespace == "" {
			owner.Namespace = record.Namespace
		}
		if owner.Namespace != record.Namespace || owner.UID == "" || seen[owner.UID] {
			break
		}
		root = kref.Ref{APIVersion: owner.APIVersion, Kind: owner.Kind, Namespace: owner.Namespace, Name: owner.Name, UID: owner.UID}
		seen[owner.UID] = true
		next, exists := byUID[owner.UID]
		if !exists || next.Kind != owner.Kind || next.Namespace != owner.Namespace {
			break
		}
		record = next
		if root.APIVersion == "" {
			root.APIVersion = next.APIVersion
		}
	}
	return root
}

func controllingOwner(owners []index.OwnerRef) (index.OwnerRef, bool) {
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
	return index.OwnerRef{}, false
}

func Rule(record index.Record, observed time.Time) string {
	switch record.Kind {
	case "Pod":
		for _, container := range record.Containers {
			if container.WaitingReason == "CrashLoopBackOff" {
				return "pod.crash_loop"
			}
		}
		for _, container := range record.Containers {
			if IsImagePullReason(container.WaitingReason) {
				return "pod.image_pull"
			}
		}
		for _, container := range record.Containers {
			if IsConfigErrorReason(container.WaitingReason) {
				return "pod.config_error"
			}
		}
		if evicted(record) {
			return "pod.evicted"
		}
		if record.Phase == "Failed" {
			return "pod.failed"
		}
		if record.Phase == "Pending" && record.Summary["scheduled_status"] == "False" && record.Summary["scheduled_reason"] == "Unschedulable" {
			at := timestamp(record, "scheduled_transition_at")
			if !at.IsZero() && !at.After(observed.Add(-2*time.Minute)) {
				return "pod.unschedulable"
			}
		}
	case "Deployment", "StatefulSet", "DaemonSet":
		if record.ProgressingStatus == "False" && record.ProgressingReason == "ProgressDeadlineExceeded" {
			return "workload.rollout_stalled"
		}
		if record.Replicas > record.Available && availabilityKnown(record) {
			return "workload.unavailable"
		}
	case "Job":
		if record.Summary["job_failed_status"] == "True" {
			return "job.failed"
		}
		if count, _ := strconv.Atoi(record.Summary["failed"]); count > 0 {
			return "job.failed"
		}
	case "Node":
		if record.ReadyStatus != "True" {
			return "node.not_ready"
		}
	}
	return ""
}

// startingRollouts returns the Deployments whose missing replicas are Pods
// that are still starting for the first time, so their unavailability is
// expected and not a break yet. That is a fresh install, a restart or an
// upgrade before the new Pods pass their readiness probe.
//
// A Deployment qualifies only while the controller still reports its rollout
// as progressing within the progress deadline, and only when every Pod it owns
// is still on its first start. A Pod that has restarted, terminated, waits for
// any reason other than being created, or was ready and then lost readiness is
// a real failure, and the progress deadline alone would hide it: the
// controller extends the deadline each time a Pod becomes ready, so a
// crash-looping or flapping Deployment can stay "progressing" indefinitely.
// Once the deadline passes the rollout is reported as stalled.
func startingRollouts(records []index.Record, byUID map[string]index.Record) map[string]bool {
	starting := map[string]bool{}
	for _, record := range records {
		if rolloutInProgress(record) {
			starting[record.UID] = true
		}
	}
	if len(starting) == 0 {
		return starting
	}
	for _, record := range records {
		if record.Kind != "Pod" {
			continue
		}
		if root := Root(record, byUID); starting[root.UID] && !firstStart(record) {
			delete(starting, root.UID)
		}
	}
	return starting
}

func rolloutInProgress(record index.Record) bool {
	if record.Kind != "Deployment" || record.ProgressingStatus != "True" {
		return false
	}
	switch record.ProgressingReason {
	case "NewReplicaSetCreated", "FoundNewReplicaSet", "ReplicaSetUpdated":
		return true
	}
	return false
}

// firstStart reports whether a Pod is still on its first start: no container
// has restarted or terminated, none waits for anything but its own creation,
// and the Pod has not lost readiness after a container started. The Ready
// condition turns False when the Pod is first set up, before any container
// starts; a later transition to not-ready means the Pod was ready and dropped.
func firstStart(pod index.Record) bool {
	if pod.Phase != "" && pod.Phase != "Pending" && pod.Phase != "Running" {
		return false
	}
	for _, container := range pod.Containers {
		if container.RestartCount > 0 || container.CurrentTermination || container.TerminatedReason != "" || !container.TerminatedAt.IsZero() {
			return false
		}
		if reason := container.WaitingReason; reason != "" && reason != "ContainerCreating" && reason != "PodInitializing" {
			return false
		}
		if pod.ReadyStatus != "True" && !container.StartedAt.IsZero() && pod.ReadyTransitionAt.After(container.StartedAt) {
			return false
		}
	}
	return true
}

func availabilityKnown(record index.Record) bool {
	for _, key := range []string{"available_replicas", "ready_replicas", "number_ready"} {
		if _, exists := record.Summary[key]; exists {
			return true
		}
	}
	return false
}

func Priority(rule string) int {
	for priority, candidate := range []string{"pod.crash_loop", "pod.image_pull", "pod.config_error", "pod.evicted", "pod.failed", "pod.unschedulable", "workload.rollout_stalled", "workload.unavailable", "job.failed", "node.not_ready"} {
		if rule == candidate {
			return priority
		}
	}
	return 99
}

func Classify(records []index.Record, observed time.Time) []Break {
	byUID := make(map[string]index.Record, len(records))
	nodes := map[string]index.Record{}
	for _, record := range records {
		byUID[record.UID] = record
		if record.Kind == "Node" {
			nodes[record.Name] = record
		}
	}
	groups := map[string]*Break{}
	pods := map[string]map[string]bool{}
	acc := map[string]*accumulator{}
	starting := startingRollouts(records, byUID)
	for _, record := range records {
		rule := Rule(record, observed)
		if rule == "" || rule == "workload.unavailable" && starting[record.UID] {
			continue
		}
		if (rule == "pod.failed" || rule == "pod.evicted") && healthyAncestor(record, byUID) {
			continue
		}
		root := Root(record, byUID)
		item := groups[root.UID]
		if item == nil {
			item = &Break{Root: root, Rule: rule, Severity: "warning", BrokeAt: observed, FirstSeen: observed, Source: "first_seen", Evidence: Evidence{From: observed, To: observed}}
			groups[root.UID] = item
			pods[root.UID] = map[string]bool{}
			acc[root.UID] = &accumulator{}
		}
		if Priority(rule) < Priority(item.Rule) {
			item.Rule = rule
		}
		rootRecord := byUID[root.UID]
		item.Of = int(rootRecord.Replicas)
		if availabilityKnown(rootRecord) && rootRecord.Replicas > 0 {
			unavailable := int(rootRecord.Replicas - rootRecord.Available)
			if unavailable > item.Count {
				item.Count = unavailable
			}
			if rootRecord.Available == 0 || unavailable > int(rootRecord.Replicas)/2 {
				item.Severity = "critical"
			}
		}
		if record.Kind == "Pod" {
			pods[root.UID][record.UID] = true
			if len(item.Examples) < 5 {
				item.Examples = append(item.Examples, Ref(record))
			}
		}
		if rule == "job.failed" || rule == "node.not_ready" || root.Kind == "Pod" {
			item.Severity = "critical"
		}
		at, source := failureTime(record, rule, observed)
		if !at.IsZero() && !at.After(observed) && (item.Source == "first_seen" || at.Before(item.BrokeAt)) {
			item.BrokeAt, item.Source = at, source
		}
	}
	for _, record := range records {
		if record.Kind == "Pod" {
			if evidence := acc[Root(record, byUID).UID]; evidence != nil {
				evidence.addPod(record, nodes, observed)
			}
		}
	}
	// counted is the number of Pods each root has in this inventory.
	counted := map[string]int{}
	for _, record := range records {
		if record.Kind == "Pod" {
			counted[Root(record, byUID).UID]++
		}
	}
	result := []Break{}
	for _, record := range records {
		if record.Kind != "Event" || record.EventType != "Warning" || record.Target == nil {
			continue
		}
		uid := record.Target.UID
		target := byUID[uid]
		if target, exists := byUID[uid]; exists {
			uid = Root(target, byUID).UID
		}
		if item := groups[uid]; item != nil && !record.EventLastAt.IsZero() && !record.EventLastAt.Before(item.BrokeAt.Add(-30*time.Minute)) && !record.EventLastAt.After(observed) {
			acc[uid].warning(record.Summary["reason"], max(1, int(record.EventCount)))
			if Rule(target, observed) != "" && failureWarning(item.Rule, record.Summary["reason"]) {
				fence := target.ReadyTransitionAt
				if target.AvailableTransitionAt.After(fence) {
					fence = target.AvailableTransitionAt
				}
				for _, key := range []string{"scheduled_transition_at", "disruption_transition_at", "job_failed_transition_at"} {
					if next := timestamp(target, key); next.After(fence) {
						fence = next
					}
				}
				at := record.EventFirstAt
				if !fence.IsZero() && !at.IsZero() && !at.Before(fence) && !at.After(observed) && !at.Before(observed.Add(-30*time.Minute)) && (item.Source == "first_seen" || at.Before(item.BrokeAt)) {
					item.BrokeAt, item.Source = at, "event"
				}
			}
		}
	}
	for uid, item := range groups {
		if len(pods[uid]) > item.Count {
			item.Count = len(pods[uid])
		}
		if item.Count == 0 {
			item.Count = 1
		}
		if item.Of > 0 && item.Count > item.Of/2 {
			item.Severity = "critical"
		}
		// Of is the desired replicas, raised to the Pods counted for the
		// root: mid-rollout a workload runs more Pods than it wants, and a
		// row must never say more Pods are broken than it has.
		if item.Of > 0 {
			item.Of = max(item.Of, counted[uid], item.Count)
		}
		acc[uid].conditions(byUID[uid])
		item.Evidence = acc[uid].evidence(item.BrokeAt, observed)
		if item.Evidence.From.After(item.BrokeAt) {
			item.Evidence.From = item.BrokeAt
		}
		sort.Slice(item.Examples, func(left, right int) bool { return item.Examples[left].Name < item.Examples[right].Name })
		result = append(result, *item)
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Root.UID < result[right].Root.UID })
	return result
}

func failureTime(record index.Record, rule string, observed time.Time) (time.Time, string) {
	if rule == "pod.unschedulable" {
		at := timestamp(record, "scheduled_transition_at")
		if !at.IsZero() && !at.After(observed) {
			return at, "pod_condition"
		}
		return time.Time{}, ""
	}
	if rule == "pod.evicted" && record.Summary["disruption_status"] == "True" && isEvictionDisruption(record.Summary["disruption_reason"]) {
		at := timestamp(record, "disruption_transition_at")
		if !at.IsZero() && !at.After(observed) {
			return at, "pod_condition"
		}
	}
	var at time.Time
	var source string
	consider := func(next time.Time, kind string) {
		if !next.IsZero() && !next.After(observed) && (at.IsZero() || next.Before(at)) {
			at, source = next, kind
		}
	}
	if record.Kind == "Pod" {
		if record.ReadyStatus == "False" {
			consider(record.ReadyTransitionAt, "pod_condition")
		}
		for _, container := range record.Containers {
			if countableTermination(container, record, observed) {
				consider(container.TerminatedAt, "container_state")
			}
		}
	}
	if rule == "workload.rollout_stalled" {
		consider(record.ProgressingTransitionAt, "workload_condition")
	}
	if rule == "workload.unavailable" && record.AvailableStatus == "False" {
		consider(record.AvailableTransitionAt, "workload_condition")
	}
	if rule == "node.not_ready" && record.ReadyStatus != "True" {
		consider(record.ReadyTransitionAt, "workload_condition")
	}
	switch rule {
	case "job.failed":
		if record.Summary["job_failed_status"] == "True" {
			consider(timestamp(record, "job_failed_transition_at"), "workload_condition")
		}
	}
	return at, source
}

func failureWarning(rule, reason string) bool {
	switch rule {
	case "pod.crash_loop":
		return reason == "BackOff"
	case "pod.image_pull":
		return reason == "Failed" || reason == "ErrImagePull" || reason == "ImagePullBackOff" || reason == "ErrImageNeverPull" || reason == "InspectFailed"
	case "pod.config_error":
		return reason == "Failed" || reason == "FailedPostStartHook" || reason == "FailedPreStopHook"
	case "pod.evicted":
		return reason == "Evicted" || reason == "Preempting"
	case "pod.unschedulable":
		return reason == "FailedScheduling"
	case "job.failed":
		return reason == "BackoffLimitExceeded" || reason == "DeadlineExceeded"
	case "pod.failed", "workload.unavailable":
		return reason == "Failed" || reason == "Unhealthy" || reason == "FailedCreate" || reason == "FailedMount" || reason == "FailedAttachVolume" || reason == "FailedCreatePodSandBox"
	case "workload.rollout_stalled":
		return reason == "ProgressDeadlineExceeded"
	case "node.not_ready":
		return reason == "NodeNotReady" || reason == "NotReady"
	default:
		return false
	}
}
