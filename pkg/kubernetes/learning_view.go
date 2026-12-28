package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// LearningView answers what the Kubernetes agent tab shows about connector
// learning: whether a learning worker runs, the findings it recorded and the
// state of one workload. The open-source server has no learning worker, so its
// default answers that learning needs Enterprise; a build that runs the worker
// installs its own view with SetLearningView.
//
// Every answer keeps three states apart. A JSON null means the value is not
// known; an empty list, map or string means it is known to be empty; anything
// else is the known value. A nil slice therefore means "unknown", never
// "none": an implementation returns an empty, non-nil slice for "none". The
// lists documented as never null (status warnings, workload layer states)
// answer a nil slice as an empty list.
//
// Errors are classified by the caller with errors.Is against
// ErrLearningStorageUnavailable, ErrLearningInvalidCursor and
// ErrClusterNotFound. Their text is never shown to a client.
type LearningView interface {
	Status(ctx context.Context, query LearningStatusQuery) (LearningStatus, error)
	Findings(ctx context.Context, query LearningFindingsQuery) (LearningFindingsPage, error)
	Workload(ctx context.Context, query LearningWorkloadQuery) (LearningWorkload, error)
}

// LinkedTraceAnswerer is an optional part of a LearningView. A view whose
// learning worker test-queries the trace data sources linked to a cluster
// implements it to hand the latest answers to the settings API, which
// decides the traces toggle from them. The worker runs the queries; this
// method only reads their recorded answers and must not query a source.
// It returns false when no answer is recorded for cluster.
type LinkedTraceAnswerer interface {
	LinkedTraceAnswers(ctx context.Context, cluster string) ([]LinkedTraceSourceAnswer, bool)
}

// LearningScope is who is asking: the request's organization scope and, when
// the caller may see only some clusters, which ones. A nil Clusters means the
// caller may see every cluster of the scope.
type LearningScope struct {
	Org      tenancy.OrgScope
	Clusters []string
}

// Allows reports whether the scope may see cluster.
func (s LearningScope) Allows(cluster string) bool {
	if s.Clusters == nil {
		return true
	}
	for _, id := range s.Clusters {
		if id == cluster {
			return true
		}
	}
	return false
}

// LearningStatusQuery asks for the learning status of one cluster, or of every
// cluster the scope allows when Cluster is empty.
type LearningStatusQuery struct {
	Scope   LearningScope
	Cluster string
}

// LearningState is the overall answer of a status read.
type LearningState string

const (
	// LearningRunning means at least one cluster is learning from logs, events,
	// metrics or traces.
	LearningRunning LearningState = "running"
	// LearningNotLearning means a worker replica is live but learns nothing from
	// any of the clusters asked for.
	LearningNotLearning LearningState = "not_learning"
	// LearningNotRunning means learning is available but no worker replica is
	// live, for example when the worker is not deployed.
	LearningNotRunning LearningState = "not_running"
	// LearningNeedsEnterprise means this build has no learning worker.
	LearningNeedsEnterprise LearningState = "needs_enterprise"
	// LearningNeedsPostgres means the worker needs Postgres main storage.
	LearningNeedsPostgres LearningState = "needs_postgres"
)

// LearningStatus is the status answer.
type LearningStatus struct {
	State  LearningState `json:"state"`
	Reason string        `json:"reason"`
	// Workers counts the live worker replicas.
	Workers  *int              `json:"workers"`
	Clusters []LearningCluster `json:"clusters"`
	// Warnings are the problems the agent tab shows behind its one warning
	// marker. The list is never null on the wire: no warning is an empty
	// list.
	Warnings []LearningWarning `json:"warnings"`
	// EffectiveSettings are the learning settings in force, by key, each with
	// where it was set.
	EffectiveSettings map[string]LearningSetting `json:"effective_settings"`
	// ObservedAt is the database clock at the read.
	ObservedAt *time.Time `json:"observed_at"`
}

// MarshalJSON answers a nil Warnings as an empty list, so a client never
// has to tell "no warning" from "not known".
func (s LearningStatus) MarshalJSON() ([]byte, error) {
	type wire LearningStatus
	if s.Warnings == nil {
		s.Warnings = []LearningWarning{}
	}
	return json.Marshal(wire(s))
}

// LearningWarningLane names the learning lane a warning belongs to.
type LearningWarningLane string

const (
	LearningWarningLaneLogs    LearningWarningLane = "logs"
	LearningWarningLaneEvents  LearningWarningLane = "events"
	LearningWarningLaneMetrics LearningWarningLane = "metrics"
	LearningWarningLaneTraces  LearningWarningLane = "traces"
	// LearningWarningLaneNone is a warning that belongs to no lane, such as
	// a worker clock that differs from the database clock.
	LearningWarningLaneNone LearningWarningLane = ""
)

// LearningWarning is one warning of the status answer and the lane it
// belongs to. A client lists a warning whose lane it does not know with the
// warnings that belong to no lane, never drops it.
type LearningWarning struct {
	Lane LearningWarningLane `json:"lane"`
	Text string              `json:"text"`
	// Detail is the worker's own line, with its setting keys, for support
	// and scripts. A client never shows it as the warning.
	Detail string `json:"detail,omitempty"`
}

// LearningCluster is the learning status of one cluster.
type LearningCluster struct {
	Cluster string `json:"cluster"`
	// Owner is the worker replica that holds the cluster; empty when none does.
	Owner *string `json:"owner"`
	// Stale is decided by the server from the record's time against the
	// database clock, never by the client's clock.
	Stale     bool           `json:"stale"`
	UpdatedAt *time.Time     `json:"updated_at"`
	Lanes     []LearningLane `json:"lanes"`
	// History is the cluster's optional history store; null when not known.
	History *LearningHistory `json:"history"`
	// FirstGraceEndsAt is when the cluster's first grace ends: until then its
	// findings are recorded and not notified. A time in the past means the
	// grace has ended; with a grace of 0 it is the time detection first ran.
	// Null only when the time is not known.
	FirstGraceEndsAt *time.Time `json:"first_grace_ends_at"`
	// FindingsToday counts the findings that began since 00:00 UTC by the
	// database clock. Null when the count is not known: the read failed or
	// there were more findings than one bounded read counts. It is never a
	// partial count.
	FindingsToday *LearningFindingsCount `json:"findings_today"`
}

// LearningFindingsCount is a complete count of findings by delivery. Total
// is Shadow plus Notified; a finding whose notification is still being sent
// counts as shadow until it is sent.
type LearningFindingsCount struct {
	Total    int `json:"total"`
	Shadow   int `json:"shadow"`
	Notified int `json:"notified"`
}

// LearningHistory is the state of a cluster's optional history store: off,
// writing or degraded. Reason is the cause class while degraded (denied,
// unavailable, over quota, slow); the counts are segments since the worker
// started, and a dropped or failed segment is a gap in the history.
type LearningHistory struct {
	State       string     `json:"state"`
	Reason      string     `json:"reason"`
	Written     int64      `json:"written"`
	Dropped     int64      `json:"dropped"`
	Failed      int64      `json:"failed"`
	LastWriteAt *time.Time `json:"last_write_at"`
}

// LearningLane is the status of one learning lane (logs, events, metrics,
// traces).
type LearningLane struct {
	Lane string `json:"lane"`
	// State is a stable name a client maps to its own label.
	State string `json:"state"`
	// Reason is one or two sentences for the user; empty when there is
	// nothing to explain.
	Reason string `json:"reason"`
	// Detail is the reason in the worker's own words, with its setting keys
	// and codes, for support and scripts. A client never shows it as the
	// reason.
	Detail  string `json:"detail,omitempty"`
	Learned *int   `json:"learned"`
	Target  *int   `json:"target"`
	Paused  bool   `json:"paused"`
}

// LearningSetting is one effective setting and where it was set (default,
// connector or cluster).
type LearningSetting struct {
	Value  string `json:"value"`
	Source string `json:"source"`
}

// LearningFindingState filters findings by whether their episode is over.
type LearningFindingState string

const (
	LearningFindingAny   LearningFindingState = ""
	LearningFindingOpen  LearningFindingState = "open"
	LearningFindingEnded LearningFindingState = "ended"
)

// Bounds of a findings page.
const (
	LearningFindingsDefaultLimit = 50
	LearningFindingsMaxLimit     = 100
)

// LearningFindingsQuery asks for one keyset page of findings, newest first.
// Cursor is the opaque NextCursor of the previous page; Limit is between 1 and
// LearningFindingsMaxLimit. A page is never counted.
type LearningFindingsQuery struct {
	Scope   LearningScope
	Cluster string
	State   LearningFindingState
	Cursor  string
	Limit   int
}

// LearningFindingsPage is one page of findings. NextCursor is nil on the last
// page.
type LearningFindingsPage struct {
	Items      []LearningFinding `json:"items"`
	NextCursor *string           `json:"next_cursor"`
}

// LearningFinding is one finding recorded by the learning worker.
type LearningFinding struct {
	Cluster     string               `json:"cluster"`
	Key         string               `json:"key"`
	State       LearningFindingState `json:"state"`
	Layer       string               `json:"layer"`
	SubjectKind string               `json:"subject_kind"`
	Subject     string               `json:"subject"`
	// Workload is "namespace/name" of the workload that owns the subject,
	// empty when it is not known. The UI looks a finding's workload up by
	// this field and never parses Subject.
	Workload string `json:"workload"`
	// Verdict and EndReason are written for the user. VerdictCode and
	// EndReasonCode are the stored texts behind them, which stay the same
	// when the wording changes: scripts match on these.
	Verdict       string     `json:"verdict"`
	VerdictCode   string     `json:"verdict_code,omitempty"`
	Delivery      string     `json:"delivery"`
	EndReason     string     `json:"end_reason"`
	EndReasonCode string     `json:"end_reason_code,omitempty"`
	IncidentID    string     `json:"incident_id"`
	FirstSeen     *time.Time `json:"first_seen"`
	LastSeen      *time.Time `json:"last_seen"`
	Repeats       *int64     `json:"repeats"`
	// Values are the numbers on both sides of the finding, rounded for
	// reading. The list is empty, never null, when the finding carries no
	// numbers or they could not be read.
	Values []LearningFindingValue `json:"values"`
	// Churn names what else changed in the cluster when the finding was
	// made, as it reads after "During", such as "node changes"; empty when
	// nothing did.
	Churn string `json:"churn"`
	// ShadowReason is why a shadow finding was not notified: one of the
	// LearningShadow constants. It is empty only for a notified finding.
	ShadowReason string `json:"shadow_reason"`
}

// LearningFindingValue is one measured value of a finding and what it was
// compared with. Value and Against are rounded to four significant digits
// (RoundLearningValue), Ratio to three (RoundLearningRatio). Against and
// Ratio are null when the finding has no other side;
// Ratio is Value over Against and is null when Against is not above zero.
//
// Name and AgainstWhat are written for the user; Code is the signal's stable
// name.
type LearningFindingValue struct {
	Name        string   `json:"name"`
	Code        string   `json:"code,omitempty"`
	Unit        string   `json:"unit"`
	Value       float64  `json:"value"`
	Against     *float64 `json:"against"`
	AgainstWhat string   `json:"against_what"`
	Ratio       *float64 `json:"ratio"`
}

// Names and unit of the values a rollout finding carries, so a client can
// draw one tile per new Pod without reading the verdict text. Each is a count
// of the rollout's new Pods in LearningValueUnitPods: how many are Ready, how
// many the rollout wants, and how many the scheduler has not placed. A
// rollout finding that knows a count carries it under these names; one it
// does not know is left out, never answered as zero.
const (
	LearningValueNewPodsReady        = "new_pods_ready"
	LearningValueNewPodsWanted       = "new_pods_wanted"
	LearningValueNewPodsNotScheduled = "new_pods_not_scheduled"
	LearningValueUnitPods            = "pods"
)

// Reasons a finding stayed shadow instead of being notified.
const (
	// LearningShadowAgentMode means the agent runs in shadow mode.
	LearningShadowAgentMode = "agent_mode"
	// LearningShadowLayer means the finding's layer is still in shadow.
	LearningShadowLayer = "layer_in_shadow"
	// LearningShadowFirstGrace means the cluster is in its first grace
	// period.
	LearningShadowFirstGrace = "first_grace"
	// LearningShadowCovered means a data source already covers the subject.
	LearningShadowCovered = "covered_by_data_source"
	// LearningShadowNotifyPending means the finding passed every check and
	// its notification is being sent or waits for a retry.
	LearningShadowNotifyPending = "notify_pending"
	// LearningShadowOther means the stored reason is one this build does
	// not know, for example one written by a newer worker.
	LearningShadowOther = "other"
)

// RoundLearningValue rounds a measured value to four significant digits, so
// float noise such as 217.10000000000002 reads as 217.1.
func RoundLearningValue(v float64) float64 { return roundSignificant(v, 4) }

// RoundLearningRatio rounds a ratio of two values to three significant
// digits, so 19.917431192660553 reads as 19.9.
func RoundLearningRatio(v float64) float64 { return roundSignificant(v, 3) }

func roundSignificant(v float64, digits int) float64 {
	if v == 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return v
	}
	r, err := strconv.ParseFloat(strconv.FormatFloat(v, 'g', digits, 64), 64)
	if err != nil {
		return v
	}
	return r
}

// LearningWorkloadQuery asks for the learning state of one workload.
type LearningWorkloadQuery struct {
	Scope     LearningScope
	Cluster   string
	Namespace string
	Workload  string
}

// LearningWorkloadState says whether the workload's state is known.
type LearningWorkloadState string

const (
	// LearningWorkloadKnown means the cluster's per-workload record is current
	// and LayerStates holds the state of each layer for the workload.
	LearningWorkloadKnown LearningWorkloadState = "known"
	// LearningWorkloadUnknown means there is no current record, or the record
	// was cut short before this workload.
	LearningWorkloadUnknown LearningWorkloadState = "unknown"
	// LearningWorkloadNeedsEnterprise means this build has no learning worker.
	LearningWorkloadNeedsEnterprise LearningWorkloadState = "needs_enterprise"
)

// LearningWorkload is the learned state of one workload: one entry per
// layer, and how many of its findings are open.
type LearningWorkload struct {
	Cluster   string                `json:"cluster"`
	Namespace string                `json:"namespace"`
	Workload  string                `json:"workload"`
	State     LearningWorkloadState `json:"state"`
	// LayerStates holds at most one entry per layer, in the order baseline,
	// sibling, version. It is never null on the wire: when the workload's
	// state is not known it is an empty list.
	LayerStates []LearningLayerState `json:"layer_states"`
	// OpenFindings counts the workload's open findings. Null when the count
	// is not known, never zero for "not known".
	OpenFindings *int       `json:"open_findings"`
	UpdatedAt    *time.Time `json:"updated_at"`
}

// MarshalJSON answers a nil LayerStates as an empty list.
func (w LearningWorkload) MarshalJSON() ([]byte, error) {
	type wire LearningWorkload
	if w.LayerStates == nil {
		w.LayerStates = []LearningLayerState{}
	}
	return json.Marshal(wire(w))
}

// LearningLayer names a layer that compares a workload.
type LearningLayer string

const (
	// LearningLayerBaseline compares a workload with its own learned past.
	LearningLayerBaseline LearningLayer = "baseline"
	// LearningLayerSibling compares the Pods of a workload with each other.
	LearningLayerSibling LearningLayer = "sibling"
	// LearningLayerVersion compares the new version of a workload with the
	// old one during a rollout.
	LearningLayerVersion LearningLayer = "version"
)

// LearningLayerStatus is the state of one layer for one workload. The set is
// closed: a view maps every state its records carry to one of these, and
// anything it cannot map to LearningLayerStatusUnknown.
type LearningLayerStatus string

const (
	// LearningLayerStatusLearning means the layer has not seen enough data
	// yet to judge the workload.
	LearningLayerStatusLearning LearningLayerStatus = "learning"
	// LearningLayerStatusLearned means the layer judges the workload.
	LearningLayerStatusLearned LearningLayerStatus = "learned"
	// LearningLayerStatusTooFewReplicas means the workload has too few Pods
	// for the Pods to be compared with each other.
	LearningLayerStatusTooFewReplicas LearningLayerStatus = "too_few_replicas"
	// LearningLayerStatusNotComparable means the layer does not compare the
	// workload, for example its CPU is idle or its Pods differ by design.
	LearningLayerStatusNotComparable LearningLayerStatus = "not_comparable"
	// LearningLayerStatusWatchingRollout means a rollout is in progress and
	// the layer compares its new Pods with the old ones.
	LearningLayerStatusWatchingRollout LearningLayerStatus = "watching_rollout"
	// LearningLayerStatusNoRollout means no rollout is in progress, so there
	// is no new version to compare.
	LearningLayerStatusNoRollout LearningLayerStatus = "no_rollout"
	// LearningLayerStatusUnknown means the layer's state is not known.
	LearningLayerStatusUnknown LearningLayerStatus = "unknown"
)

// LearningLayerState is the state of one layer for a workload. Reason is
// plain text that explains the state, empty when there is nothing to add.
type LearningLayerState struct {
	Layer  LearningLayer       `json:"layer"`
	State  LearningLayerStatus `json:"state"`
	Reason string              `json:"reason"`
	// Detail is the worker's own notes behind the reason, for support and
	// scripts.
	Detail string `json:"detail,omitempty"`
}

var (
	// ErrLearningStorageUnavailable means the learning records could not be
	// read.
	ErrLearningStorageUnavailable = errors.New("kubernetes: learning storage unavailable")
	// ErrLearningInvalidCursor means a findings cursor could not be decoded.
	ErrLearningInvalidCursor = errors.New("kubernetes: invalid learning cursor")
)

// learningNeedsEnterprise is the view of a build without a learning worker.
type learningNeedsEnterprise struct{}

func (learningNeedsEnterprise) Status(context.Context, LearningStatusQuery) (LearningStatus, error) {
	return LearningStatus{State: LearningNeedsEnterprise, Reason: "Learning needs Versus Enterprise.", Warnings: []LearningWarning{}}, nil
}

func (learningNeedsEnterprise) Findings(context.Context, LearningFindingsQuery) (LearningFindingsPage, error) {
	return LearningFindingsPage{Items: []LearningFinding{}}, nil
}

func (learningNeedsEnterprise) Workload(_ context.Context, query LearningWorkloadQuery) (LearningWorkload, error) {
	return LearningWorkload{Cluster: query.Cluster, Namespace: query.Namespace, Workload: query.Workload, State: LearningWorkloadNeedsEnterprise, LayerStates: []LearningLayerState{}}, nil
}

// DefaultLearningView answers that learning needs Enterprise.
func DefaultLearningView() LearningView { return learningNeedsEnterprise{} }

var (
	learningViewMu sync.RWMutex
	learningView   LearningView
)

// SetLearningView installs the learning view the server answers from. It is
// called once by a composition root; nil restores the default.
func SetLearningView(view LearningView) {
	learningViewMu.Lock()
	learningView = view
	learningViewMu.Unlock()
}

// CurrentLearningView returns the installed view, or the default when none is.
func CurrentLearningView() LearningView {
	learningViewMu.RLock()
	defer learningViewMu.RUnlock()
	if learningView == nil {
		return DefaultLearningView()
	}
	return learningView
}
