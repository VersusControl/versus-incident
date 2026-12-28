package kubernetes

import (
	"context"
	"errors"
	"time"
)

// LearningRebuilder is an optional part of a LearningView. A view whose
// learning worker can rebuild a cluster's workload baseline from the stored
// history implements it; a view without it answers that rebuilding needs
// Enterprise.
//
// A rebuild runs in two steps. PreviewRebuild asks the worker that owns the
// cluster to replay the history into a scratch baseline and report how it
// differs from the live one; ApplyRebuild asks it to replay again and swap the
// result in. Both only record the request and return the job as it stands:
// they never wait for the replay, which the owning worker runs on its own.
// RebuildStatus reads a job back.
//
// Errors are classified by the caller with errors.Is against ErrRebuildRunning,
// ErrRebuildNotFound, ErrRebuildPreviewExpired, ErrClusterNotFound and
// ErrLearningStorageUnavailable. Their text is never shown to a client; a
// refusal the user should read is a job in the RebuildRefused state with its
// Reason.
type LearningRebuilder interface {
	PreviewRebuild(ctx context.Context, cluster string, request RebuildRequest) (RebuildJob, error)
	RebuildStatus(ctx context.Context, cluster, id string) (RebuildJob, error)
	ApplyRebuild(ctx context.Context, cluster, id, actor string) (RebuildJob, error)
}

// RebuildLaneMetrics is the one lane a rebuild covers: the workload baseline
// of CPU, memory and events. Logs and traces have no history to rebuild from.
const RebuildLaneMetrics = "metrics"

// RebuildRequest asks for a preview. ExcludeFrom and ExcludeTo, both in UTC,
// name a window of history the replay leaves out, such as an incident that
// should not be learned as normal; both nil means nothing is left out.
type RebuildRequest struct {
	Lane        string     `json:"lane"`
	ExcludeFrom *time.Time `json:"exclude_from"`
	ExcludeTo   *time.Time `json:"exclude_to"`
}

// RebuildState is where a rebuild job stands.
type RebuildState string

const (
	RebuildQueued       RebuildState = "queued"
	RebuildRunning      RebuildState = "running"
	RebuildPreviewReady RebuildState = "preview_ready"
	RebuildApplying     RebuildState = "applying"
	RebuildApplied      RebuildState = "applied"
	RebuildFailed       RebuildState = "failed"
	// RebuildRefused means the worker would not run the job; Reason says why.
	RebuildRefused RebuildState = "refused"
	// RebuildNeedsEnterprise means this build cannot rebuild a baseline.
	RebuildNeedsEnterprise RebuildState = "needs_enterprise"
)

// RebuildJob is one rebuild as the worker last recorded it. As in every
// learning answer, a JSON null means not known yet.
type RebuildJob struct {
	ID      string       `json:"id"`
	Cluster string       `json:"cluster"`
	Lane    string       `json:"lane"`
	State   RebuildState `json:"state"`
	Reason  string       `json:"reason"`
	// ExcludeFrom and ExcludeTo are the excluded window the job was asked for.
	ExcludeFrom *time.Time `json:"exclude_from"`
	ExcludeTo   *time.Time `json:"exclude_to"`
	// HistoryFrom is where this deployment's history for the cluster starts.
	HistoryFrom *time.Time `json:"history_from"`
	// SpanFrom and SpanTo bound the history the replay read.
	SpanFrom *time.Time `json:"span_from"`
	SpanTo   *time.Time `json:"span_to"`
	// Coverage is the fraction of the span with history, from 0 to 1; Gaps counts
	// the missing or unreadable stretches in it.
	Coverage *float64        `json:"coverage"`
	Gaps     *int            `json:"gaps"`
	Before   *RebuildSummary `json:"before"`
	After    *RebuildSummary `json:"after"`
	// PreviewExpires is when the preview can no longer be applied.
	PreviewExpires *time.Time `json:"preview_expires"`
}

// RebuildSummary describes one baseline: how many workloads it holds, how many
// are ready to judge, how many changed against the other side, and the largest
// shift of the expected value per signal. LargestShift is keyed by the
// RebuildSignal* names, in raw units: millicores for CPU, bytes for memory and
// events per Pod per 5 minutes; the UI formats them.
type RebuildSummary struct {
	Workloads    int                `json:"workloads"`
	Ready        int                `json:"ready"`
	Changed      int                `json:"changed"`
	LargestShift map[string]float64 `json:"largest_shift"`
}

// Keys of RebuildSummary.LargestShift.
const (
	RebuildSignalCPUMedian    = "cpu_median"
	RebuildSignalCPUP90       = "cpu_p90"
	RebuildSignalMemoryMedian = "memory_median"
	RebuildSignalMemoryP90    = "memory_p90"
	RebuildSignalEvents       = "events"
)

var (
	// ErrRebuildRunning means another rebuild of the cluster is in progress.
	ErrRebuildRunning = errors.New("kubernetes: a rebuild is running")
	// ErrRebuildNotFound means no rebuild job has the ID for the cluster.
	ErrRebuildNotFound = errors.New("kubernetes: rebuild not found")
	// ErrRebuildPreviewExpired means the preview is too old, is for another
	// cluster or window, or is not a finished preview, so it cannot be applied.
	ErrRebuildPreviewExpired = errors.New("kubernetes: rebuild preview expired")
)
