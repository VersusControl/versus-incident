package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	kubebreaks "github.com/VersusControl/versus-incident/pkg/kubernetes/breaks"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

func (service *Service) SetBreakLogSources(resolve func(string) []breaklogs.Source) {
	if service == nil || service.changes == nil {
		return
	}
	service.changes.mu.Lock()
	service.logSources = resolve
	service.changes.mu.Unlock()
	clearLinkedCache()
}

func (service *Service) breakLogSourceResolver() func(string) []breaklogs.Source {
	if service == nil || service.changes == nil {
		return nil
	}
	service.changes.mu.Lock()
	defer service.changes.mu.Unlock()
	return service.logSources
}

func (service *Service) logSettingsStore() (storage.Provider, string) {
	service.changes.mu.Lock()
	defer service.changes.mu.Unlock()
	return service.changes.provider, breaklogs.SettingsKey(service.scope.OrgID, service.scope.ClusterID)
}

func (service *Service) configuredLogSources() []breaklogs.Source {
	resolve := service.breakLogSourceResolver()
	if resolve == nil {
		return []breaklogs.Source{}
	}
	return resolve(service.scope.OrgID)
}

// TraceBackend is the one tracing backend the settings summary line shows.
type TraceBackend struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
}
type AgentDetected struct {
	MetricsServer bool `json:"metrics_server"`
	// Traces is the preferred match of TraceDetection (a store before a
	// collector), kept for clients that show one line.
	Traces *TraceBackend `json:"traces"`
	// TraceDetection lists every matched tracing backend and whether the
	// check could run; TraceToggle is the traces toggle decision built from
	// it. Both are nil when no detection ran.
	TraceDetection *TraceDetection  `json:"trace_detection,omitempty"`
	TraceToggle    *TraceToggleGate `json:"trace_toggle,omitempty"`
	// MetricsToggle is the metrics toggle decision, built from whether the
	// cluster serves the Metrics API. Nil when no check ran.
	MetricsToggle *MetricsToggleGate `json:"metrics_toggle,omitempty"`
	Workloads     int                `json:"workloads"`
	Namespaces    int                `json:"namespaces"`
}
type AgentSettings struct {
	breaklogs.Settings
	Sources             []breaklogs.Source `json:"sources"`
	Detected            AgentDetected      `json:"detected"`
	LinkedSourceMissing bool               `json:"linked_source_missing"`
	CanWrite            bool               `json:"can_write"`
}

// DetectAgentBackends counts workloads and namespaces in records and names
// the preferred tracing backend among them. It has no read state, so it
// cannot tell "none found" from "could not read"; callers that decide the
// traces toggle use DetectTraceBackends with the snapshot's kind states.
func DetectAgentBackends(records []kubeindex.Record) AgentDetected {
	result := AgentDetected{}
	namespaces := map[string]bool{}
	for _, record := range records {
		if record.Kind == "Deployment" || record.Kind == "StatefulSet" {
			result.Workloads++
			namespaces[record.Namespace] = true
		}
		if (record.Kind == "Service" || record.Kind == "Deployment") && (record.Name == "metrics-server" || record.Labels["app.kubernetes.io/name"] == "metrics-server") {
			result.MetricsServer = true
		}
	}
	result.Namespaces = len(namespaces)
	if match := DetectTraceBackends(kubeindex.Snapshot{Records: records}).Preferred(); match != nil {
		result.Traces = &TraceBackend{Kind: match.Kind, Namespace: match.Namespace}
	}
	return result
}

func (service *Service) AgentSettings(ctx context.Context) (AgentSettings, error) {
	if err := service.validateCredential(ctx); err != nil {
		return AgentSettings{}, err
	}
	provider, key := service.logSettingsStore()
	state, err := breaklogs.LoadSettings(provider, key)
	if err != nil {
		return AgentSettings{}, err
	}
	snapshot, _, err := service.IndexSnapshot(ctx, TraceDetectionKinds...)
	if err != nil {
		return AgentSettings{}, err
	}
	detection := DetectTraceBackends(snapshot)
	toggle := TraceToggle(detection, linkedTraceAnswers(ctx, CurrentLearningView(), service.Scope().ClusterID))
	result := AgentSettings{Settings: state.Settings, Sources: service.configuredLogSources(), Detected: DetectAgentBackends(snapshot.Records), LinkedSourceMissing: state.Settings.BreakLogs.LinkedSource != ""}
	result.Detected.TraceDetection, result.Detected.TraceToggle = &detection, &toggle
	metrics := service.metricsToggle(ctx)
	result.Detected.MetricsToggle = &metrics
	if result.BreakLogs.Fields == nil {
		result.BreakLogs.Fields = map[string]breaklogs.Fields{}
	}
	for _, kind := range []string{"loki", "elasticsearch", "cloudwatchlogs", "graylog", "splunk", "signoz"} {
		fields, normalizeErr := breaklogs.NormalizeFields(kind, result.BreakLogs.Fields[kind])
		if normalizeErr != nil {
			return AgentSettings{}, ErrInvalidArguments
		}
		result.BreakLogs.Fields[kind] = fields
	}
	usage, usageErr := service.Usage(ctx, "", 1)
	result.Detected.MetricsServer = usageErr == nil && (usage.Availability == "available" || usage.Availability == "stale" || usage.Availability == "partial")
	for position := range result.Sources {
		source := &result.Sources[position]
		source.Health = "not_checked"
		if health, ok := state.Health[source.Name]; ok {
			source.Health = health.State
			at := health.At
			source.CheckedAt = &at
		}
		if source.Name == result.BreakLogs.LinkedSource {
			result.LinkedSourceMissing = false
		}
	}
	return result, service.validateCredential(ctx)
}

func (service *Service) SaveAgentSettings(ctx context.Context, settings breaklogs.Settings) error {
	_, err := service.SaveAgentSettingsChanges(ctx, settings)
	return err
}

// AgentSettingsUpdate is one save of a cluster's agent settings. Each view
// sends only the section it edits; a nil section keeps its stored value, so
// the learning switches and the log capture settings can be saved apart
// without one reverting the other.
type AgentSettingsUpdate struct {
	Learning  *breaklogs.Learning
	BreakLogs *breaklogs.CaptureSettings
}

// SaveAgentSettingsChanges saves both sections of the settings and returns
// the names of the settings that changed (see SaveAgentSettingsUpdate).
func (service *Service) SaveAgentSettingsChanges(ctx context.Context, settings breaklogs.Settings) ([]string, error) {
	return service.SaveAgentSettingsUpdate(ctx, AgentSettingsUpdate{Learning: &settings.Learning, BreakLogs: &settings.BreakLogs})
}

// SaveAgentSettingsUpdate saves the sections the update carries and returns
// the names of the settings that changed, compared between the stored state
// the save replaced and the state it wrote (breaklogs.SettingsChanges). A
// section left out keeps its stored value and so adds no change. An empty
// list means the save changed nothing. An update with neither section is
// refused with ErrInvalidArguments.
//
// The linked log source must exist only when the log capture section is
// sent, so a learning save still works after the linked source was removed.
//
// Turning metrics learning on is refused with ErrMetricsNotServed when the
// cluster is known not to serve the Metrics API. Turning it off, and saving
// other settings while it is already on, are always allowed.
func (service *Service) SaveAgentSettingsUpdate(ctx context.Context, update AgentSettingsUpdate) ([]string, error) {
	if update.Learning == nil && update.BreakLogs == nil {
		return nil, ErrInvalidArguments
	}
	if err := service.validateCredential(ctx); err != nil {
		return nil, err
	}
	var learning *breaklogs.Learning
	if update.Learning != nil {
		value, err := validLearning(*update.Learning)
		if err != nil {
			return nil, err
		}
		learning = &value
	}
	var capture *breaklogs.CaptureSettings
	if update.BreakLogs != nil {
		value, err := service.validCapture(*update.BreakLogs)
		if err != nil {
			return nil, err
		}
		capture = &value
	}
	// Read before the commit, and only when the request asks for metrics: the
	// stored value decides inside the update whether this is turning it on.
	metricsBlocked := learning != nil && learning.Metrics && service.metricsToggle(ctx).BlocksTurningOn()
	provider, key := service.logSettingsStore()
	clearLinkedCache()
	var changes []string
	err := service.commitCredential(ctx, func(ctx context.Context) error {
		return breaklogs.UpdateSettingsContext(ctx, provider, key, func(state *breaklogs.SettingsState) error {
			if metricsBlocked && !state.Settings.Learning.Metrics {
				return ErrMetricsNotServed
			}
			settings := state.Settings
			if learning != nil {
				settings.Learning = *learning
			}
			if capture != nil {
				settings.BreakLogs = *capture
			}
			changes = breaklogs.SettingsChanges(state.Settings, settings)
			state.Settings = settings
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return changes, nil
}

func validLearning(learning breaklogs.Learning) (breaklogs.Learning, error) {
	if len(learning.Scope.Include) > 100 || len(learning.Scope.Exclude) > 100 {
		return learning, ErrInvalidArguments
	}
	for _, namespace := range append(append([]string(nil), learning.Scope.Include...), learning.Scope.Exclude...) {
		if !validPodLogName(namespace, 63, false) {
			return learning, ErrInvalidArguments
		}
	}
	if learning.Scope.Include == nil {
		learning.Scope.Include = []string{}
	}
	if learning.Scope.Exclude == nil {
		learning.Scope.Exclude = []string{}
	}
	return learning, nil
}

func (service *Service) validCapture(capture breaklogs.CaptureSettings) (breaklogs.CaptureSettings, error) {
	if len(capture.Fields) > 6 || len(capture.LinkedSource) > 128 {
		return capture, ErrInvalidArguments
	}
	if capture.IngestDelay != nil && (*capture.IngestDelay < 0 || *capture.IngestDelay > 3600) {
		return capture, ErrInvalidArguments
	}
	fields := map[string]breaklogs.Fields{}
	for kind, value := range capture.Fields {
		normalized, err := breaklogs.NormalizeFields(kind, value)
		if err != nil {
			return capture, ErrInvalidArguments
		}
		fields[kind] = normalized
	}
	capture.Fields = fields
	if capture.LinkedSource != "" {
		found := false
		for _, source := range service.configuredLogSources() {
			if source.Name == capture.LinkedSource {
				found = true
				normalized, err := breaklogs.NormalizeFields(source.Type, capture.Fields[source.Type])
				if err != nil {
					return capture, ErrInvalidArguments
				}
				if _, err := source.Build(normalized); err != nil {
					return capture, ErrInvalidArguments
				}
				capture.Fields[source.Type] = normalized
			}
		}
		if !found {
			return capture, ErrInvalidArguments
		}
	}
	return capture, nil
}

type TestLinkRequest struct {
	Source string           `json:"source"`
	Fields breaklogs.Fields `json:"fields"`
}
type TestLinkResult struct {
	Lines      int    `json:"lines"`
	Namespace  string `json:"namespace"`
	Workload   string `json:"workload"`
	DurationMS int64  `json:"duration_ms"`
	Preview    string `json:"preview"`
	Truncated  bool   `json:"truncated"`
}

func (service *Service) TestLogLink(ctx context.Context, request TestLinkRequest) (TestLinkResult, error) {
	if err := service.validateCredential(ctx); err != nil {
		return TestLinkResult{}, err
	}
	var selected *breaklogs.Source
	for _, source := range service.configuredLogSources() {
		if source.Name == request.Source {
			copy := source
			selected = &copy
			break
		}
	}
	if selected == nil {
		return TestLinkResult{}, errors.New("not_found")
	}
	fields, err := breaklogs.NormalizeFields(selected.Type, request.Fields)
	if err != nil {
		return TestLinkResult{}, errors.New("invalid_mapping")
	}
	reader, err := selected.Build(fields)
	if err != nil {
		return TestLinkResult{}, errors.New("invalid_mapping")
	}
	snapshot, _, err := service.IndexSnapshot(ctx, "Pod", "Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Job", "CronJob")
	if err != nil {
		return TestLinkResult{}, err
	}
	now := time.Now().UTC()
	roots := kubebreaks.Classify(snapshot.Records, now)
	var root kubeindex.Record
	if len(roots) > 0 {
		root = kubeindex.Record{Name: roots[0].Root.Name, UID: roots[0].Root.UID, Namespace: roots[0].Root.Namespace}
	} else {
		for _, record := range snapshot.Records {
			if record.Kind == "Deployment" || record.Kind == "StatefulSet" {
				if root.UID == "" || record.Replicas > root.Replicas || record.Replicas == root.Replicas && record.UID < root.UID {
					root = record
				}
			}
		}
	}
	if root.UID == "" {
		return TestLinkResult{}, errors.New("not_found")
	}
	pods := breakLogPods(snapshot.Records, root.Namespace, root.UID)
	query := breaklogs.LinkedQuery{Namespace: root.Namespace, PodPrefix: root.Name, From: now.Add(-15 * time.Minute), To: now, Limit: 500}
	for _, pod := range pods {
		if len(query.Pods) == 5 {
			break
		}
		query.Pods = append(query.Pods, pod.Name)
	}
	started := time.Now()
	readContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := reader.Read(readContext, query)
	elapsed := time.Since(started)
	if healthErr := service.recordLogHealth(ctx, selected.Name, started, err); healthErr != nil {
		return TestLinkResult{}, healthErr
	}
	if err != nil {
		return TestLinkResult{}, err
	}
	preview := reader.Preview(query)
	if service.scrubber != nil {
		preview = service.scrubber.Scrub(preview)
	}
	return TestLinkResult{Lines: len(result.Lines), Namespace: root.Namespace, Workload: root.Name, DurationMS: elapsed.Milliseconds(), Preview: preview, Truncated: result.Truncated}, service.validateCredential(ctx)
}

func (service *Service) recordLogHealth(ctx context.Context, name string, started time.Time, readErr error) error {
	health := "healthy"
	if time.Since(started) > 3*time.Second {
		health = "slow"
	}
	if readErr != nil {
		health = "failing"
	}
	provider, key := service.logSettingsStore()
	return service.commitCredential(ctx, func(ctx context.Context) error {
		return breaklogs.UpdateSettingsContext(ctx, provider, key, func(state *breaklogs.SettingsState) error {
			now := time.Now().UTC()
			if previous, ok := state.Health[name]; ok && previous.State == health && now.Sub(previous.At) < time.Minute {
				return nil
			}
			if state.Health == nil {
				state.Health = map[string]breaklogs.Health{}
			}
			configured := map[string]bool{}
			for _, source := range service.configuredLogSources() {
				configured[source.Name] = true
			}
			for source := range state.Health {
				if !configured[source] {
					delete(state.Health, source)
				}
			}
			state.Health[strings.Clone(name)] = breaklogs.Health{State: health, At: now}
			return nil
		})
	})
}

// linkedTraceAnswersWait bounds how long the settings API waits for the
// learning view's recorded trace source answers, so a slow view never holds
// up the settings request.
const linkedTraceAnswersWait = 200 * time.Millisecond

// linkedTraceAnswers returns the recorded answers of the trace data sources
// linked to cluster, or nil (not tested) when the view does not record them,
// has none, or does not answer within linkedTraceAnswersWait. A view that
// ignores its context is left to finish on its own; its late answer is
// dropped.
func linkedTraceAnswers(ctx context.Context, view LearningView, cluster string) []LinkedTraceSourceAnswer {
	answerer, ok := view.(LinkedTraceAnswerer)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, linkedTraceAnswersWait)
	defer cancel()
	type reply struct {
		answers []LinkedTraceSourceAnswer
		ok      bool
	}
	done := make(chan reply, 1)
	safego.Go("learning view trace answers", func() {
		// A panic in the view counts as no answer, like a timeout, so the
		// toggle keeps its detection result and the process keeps running.
		defer func() {
			if recovered := recover(); recovered != nil {
				logging.Errorf("kubernetes: cluster %q learning view failed while reading linked trace source answers (panic %s); the trace toggle uses detection only, check the learning view's trace source records", cluster, panicSummary(recovered))
				done <- reply{}
			}
		}()
		answers, ok := answerer.LinkedTraceAnswers(ctx, cluster)
		done <- reply{answers, ok}
	})
	select {
	case got := <-done:
		if !got.ok {
			return nil
		}
		return got.answers
	case <-ctx.Done():
		return nil
	}
}

// panicSummary names a recovered panic by its type, adding the message only
// for runtime errors (nil dereference, index out of range), whose text holds
// no caller data. Any other payload may carry stored values, so it is left out.
func panicSummary(recovered any) string {
	if runtimeErr, ok := recovered.(runtime.Error); ok {
		return fmt.Sprintf("%T: %s", recovered, runtimeErr.Error())
	}
	return fmt.Sprintf("%T", recovered)
}
