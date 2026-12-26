package kubernetes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/tests/fakekube"
	"golang.org/x/time/rate"
)

// The objects below copy the kinds, names and labels a real install renders
// (public charts installed on a kind cluster), so detection is tested on
// what clusters carry, not on what the detection hopes to see.

func traceObject(kind, namespace, name string, labels map[string]string) kubeindex.Record {
	return kubeindex.Record{Kind: kind, Namespace: namespace, Name: name, Labels: labels}
}

// tempoCustomRelease is the Tempo chart installed with the release name
// "tracing".
func tempoCustomRelease() []kubeindex.Record {
	labels := map[string]string{"helm.sh/chart": "tempo-3.2.2", "app.kubernetes.io/name": "tempo", "app.kubernetes.io/instance": "tracing", "app.kubernetes.io/version": "3.1.2", "app.kubernetes.io/managed-by": "Helm"}
	return []kubeindex.Record{
		traceObject("Service", "observability", "tracing-tempo-headless", labels),
		traceObject("Service", "observability", "tracing-tempo", labels),
		traceObject("StatefulSet", "observability", "tracing-tempo", labels),
	}
}

// tempoNameOverride is the Tempo chart with nameOverride=traces: neither
// the object names nor the name label say tempo, only the chart label.
func tempoNameOverride() []kubeindex.Record {
	labels := map[string]string{"helm.sh/chart": "tempo-3.2.2", "app.kubernetes.io/name": "traces", "app.kubernetes.io/instance": "tracing", "app.kubernetes.io/version": "3.1.2", "app.kubernetes.io/managed-by": "Helm"}
	return []kubeindex.Record{
		traceObject("Service", "observability", "traces-headless", labels),
		traceObject("Service", "observability", "traces", labels),
		traceObject("StatefulSet", "observability", "traces", labels),
	}
}

// signozInstall is the SigNoz chart: the store and its own collector both
// carry app.kubernetes.io/name=signoz; ClickHouse is not a trace backend.
func signozInstall() []kubeindex.Record {
	signoz := func(component string) map[string]string {
		return map[string]string{"app.kubernetes.io/component": component, "app.kubernetes.io/instance": "signoz", "app.kubernetes.io/managed-by": "Helm", "app.kubernetes.io/name": "signoz", "app.kubernetes.io/version": "v0.155.0", "helm.sh/chart": "signoz-1.1.1"}
	}
	operator := map[string]string{"helm.sh/chart": "altinity-clickhouse-operator-0.27.4", "app.kubernetes.io/name": "clickhouse-operator", "app.kubernetes.io/instance": "signoz", "app.kubernetes.io/version": "0.27.4", "app.kubernetes.io/managed-by": "Helm"}
	return []kubeindex.Record{
		traceObject("Service", "trace-signoz", "signoz-clickhouse-operator-metrics", operator),
		traceObject("Service", "trace-signoz", "signoz-otel-collector", signoz("otel-collector")),
		traceObject("Service", "trace-signoz", "signoz", signoz("signoz")),
		traceObject("Deployment", "trace-signoz", "signoz-clickhouse-operator", operator),
		traceObject("Deployment", "trace-signoz", "signoz-otel-collector", signoz("otel-collector")),
		traceObject("StatefulSet", "trace-signoz", "signoz", signoz("signoz")),
	}
}

func collectorLabels(name, component string) map[string]string {
	return map[string]string{"app.kubernetes.io/name": name, "app.kubernetes.io/instance": "otel-collector", "app.kubernetes.io/part-of": "opentelemetry-collector", "app.kubernetes.io/component": component}
}

// collectorDaemonSet is the OpenTelemetry collector chart in daemonset mode
// (the usual k8sattributes agent): a DaemonSet and no Service.
func collectorDaemonSet() []kubeindex.Record {
	return []kubeindex.Record{traceObject("DaemonSet", "observability", "otel-collector-opentelemetry-collector-agent", collectorLabels("opentelemetry-collector", "agent-collector"))}
}

// collectorDeployment is the collector chart in deployment mode.
func collectorDeployment() []kubeindex.Record {
	labels := collectorLabels("opentelemetry-collector", "standalone-collector")
	return []kubeindex.Record{
		traceObject("Service", "observability", "otel-collector-opentelemetry-collector", labels),
		traceObject("Deployment", "observability", "otel-collector-opentelemetry-collector", labels),
	}
}

// collectorFullnameOverride is the collector chart with
// fullnameOverride=otel-gateway and nameOverride=gateway.
func collectorFullnameOverride() []kubeindex.Record {
	labels := collectorLabels("gateway", "standalone-collector")
	labels["app.kubernetes.io/instance"] = "otel"
	return []kubeindex.Record{
		traceObject("Service", "observability", "otel-gateway", labels),
		traceObject("Deployment", "observability", "otel-gateway", labels),
	}
}

func unrelatedWorkloads() []kubeindex.Record {
	return []kubeindex.Record{
		traceObject("Deployment", "shop", "api", map[string]string{"app.kubernetes.io/name": "api"}),
		traceObject("Service", "shop", "tempo-like", nil),
		traceObject("Pod", "observability", "tempo-0", map[string]string{"app.kubernetes.io/name": "tempo"}),
		traceObject("ConfigMap", "observability", "tempo", map[string]string{"app.kubernetes.io/name": "tempo"}),
	}
}

func readTraceKinds() map[string]kubeindex.KindStatus {
	kinds := map[string]kubeindex.KindStatus{}
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	for _, kind := range TraceDetectionKinds {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: at, CompletedAt: at}
	}
	return kinds
}

func traceSnapshot(groups ...[]kubeindex.Record) kubeindex.Snapshot {
	snapshot := kubeindex.Snapshot{Kinds: readTraceKinds()}
	for _, group := range groups {
		snapshot.Records = append(snapshot.Records, group...)
	}
	return snapshot
}

func matchedObjects(detection TraceDetection) []string {
	objects := []string{}
	for _, match := range detection.Matches {
		objects = append(objects, match.Kind+" "+match.ObjectKind+"/"+match.Namespace+"/"+match.Object)
	}
	return objects
}

func TestTraceDetectionFindsTempoByChartLabelAndReturnsEveryObject(t *testing.T) {
	detection := DetectTraceBackends(traceSnapshot(tempoCustomRelease(), unrelatedWorkloads()))
	want := []string{"tempo Service/observability/tracing-tempo", "tempo Service/observability/tracing-tempo-headless", "tempo StatefulSet/observability/tracing-tempo"}
	if detection.State != TraceDetectionStoreFound || !detection.TraceStoreFound || !reflect.DeepEqual(matchedObjects(detection), want) {
		t.Fatalf("detection=%+v matches=%v", detection, matchedObjects(detection))
	}
	for _, match := range detection.Matches {
		if match.MatchedOn != "label app.kubernetes.io/name" || !match.Store {
			t.Fatalf("match=%+v", match)
		}
	}
	gate := TraceToggle(detection, nil)
	if !gate.Enabled() || gate.Reason != TraceToggleStoreFound || gate.Message != "Found tempo in namespace observability." {
		t.Fatalf("gate=%+v", gate)
	}
}

func TestTraceDetectionFindsSigNozStoreAndItsCollector(t *testing.T) {
	detection := DetectTraceBackends(traceSnapshot(signozInstall()))
	want := []string{"signoz Deployment/trace-signoz/signoz-otel-collector", "signoz Service/trace-signoz/signoz", "signoz Service/trace-signoz/signoz-otel-collector", "signoz StatefulSet/trace-signoz/signoz"}
	if detection.State != TraceDetectionStoreFound || !detection.TraceStoreFound || !reflect.DeepEqual(matchedObjects(detection), want) {
		t.Fatalf("detection=%+v matches=%v", detection, matchedObjects(detection))
	}
	if gate := TraceToggle(detection, nil); !gate.Enabled() || gate.Message != "Found signoz in namespace trace-signoz." {
		t.Fatalf("gate=%+v", gate)
	}
}

func TestTraceDetectionReadsDaemonSetCollectorButKeepsToggleOff(t *testing.T) {
	detection := DetectTraceBackends(traceSnapshot(collectorDaemonSet()))
	want := []string{"otel-collector DaemonSet/observability/otel-collector-opentelemetry-collector-agent"}
	if detection.State != TraceDetectionCollectorOnly || detection.TraceStoreFound || !reflect.DeepEqual(matchedObjects(detection), want) || detection.Matches[0].Store {
		t.Fatalf("detection=%+v matches=%v", detection, matchedObjects(detection))
	}
	gate := TraceToggle(detection, nil)
	if gate.Enabled() || gate.Reason != TraceToggleCollectorOnly || gate.Message != "Traces are collected here, but not stored in this cluster. Link the place they go to as a trace data source." {
		t.Fatalf("gate=%+v", gate)
	}
}

func TestTraceDetectionFindsRenamedCharts(t *testing.T) {
	cases := []struct {
		name      string
		records   []kubeindex.Record
		state     string
		matchedOn string
		want      []string
	}{
		{"tempo name override", tempoNameOverride(), TraceDetectionStoreFound, "label helm.sh/chart", []string{"tempo Service/observability/traces", "tempo Service/observability/traces-headless", "tempo StatefulSet/observability/traces"}},
		{"collector fullname override", collectorFullnameOverride(), TraceDetectionCollectorOnly, "label app.kubernetes.io/component", []string{"otel-collector Deployment/observability/otel-gateway", "otel-collector Service/observability/otel-gateway"}},
		{"plain object names", []kubeindex.Record{traceObject("Deployment", "tracing", "jaeger", nil), traceObject("Service", "tracing", "prod-zipkin", nil)}, TraceDetectionStoreFound, "name", []string{"jaeger Deployment/tracing/jaeger", "zipkin Service/tracing/prod-zipkin"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			detection := DetectTraceBackends(traceSnapshot(test.records))
			if detection.State != test.state || !reflect.DeepEqual(matchedObjects(detection), test.want) {
				t.Fatalf("detection=%+v matches=%v", detection, matchedObjects(detection))
			}
			for _, match := range detection.Matches {
				if match.MatchedOn != test.matchedOn {
					t.Fatalf("match=%+v", match)
				}
			}
		})
	}
}

func TestTraceDetectionCollectorOnlyNeedsAnsweringLinkedSource(t *testing.T) {
	detection := DetectTraceBackends(traceSnapshot(collectorDeployment()))
	if detection.State != TraceDetectionCollectorOnly || detection.TraceStoreFound || len(detection.Matches) != 2 {
		t.Fatalf("detection=%+v", detection)
	}
	failed := []LinkedTraceSourceAnswer{{Source: "tempo-prod", Class: "unauthorized"}}
	if gate := TraceToggle(detection, failed); gate.Enabled() || gate.Message != "Traces are collected here, but not stored in this cluster. Link the place they go to as a trace data source." {
		t.Fatalf("failed linked source enabled the toggle: %+v", gate)
	}
	answered := append(failed, LinkedTraceSourceAnswer{Source: "tempo-shared", Answered: true})
	gate := TraceToggle(detection, answered)
	if !gate.Enabled() || gate.Reason != TraceToggleLinkedSourceAnswers || gate.Message != "The linked trace source tempo-shared is answering." {
		t.Fatalf("gate=%+v", gate)
	}
	none := DetectTraceBackends(traceSnapshot(unrelatedWorkloads()))
	if gate := TraceToggle(none, answered); !gate.Enabled() || gate.Reason != TraceToggleLinkedSourceAnswers {
		t.Fatalf("linked source without detection: %+v", gate)
	}
}

// The toggle names the first linked source that did not answer, otherwise
// the first, with the cause class and never error text; with no source it
// names none and answers null.
func TestTraceToggleNamesLinkedSource(t *testing.T) {
	detection := DetectTraceBackends(traceSnapshot(collectorDeployment()))
	for _, c := range []struct {
		name   string
		linked []LinkedTraceSourceAnswer
		want   *TraceLinkedSource
	}{
		{"none linked", nil, nil},
		{"first that failed", []LinkedTraceSourceAnswer{{Source: "tempo-a", Answered: true}, {Source: "tempo-b", Class: "timeout"}, {Source: "tempo-c", Class: "unreachable"}},
			&TraceLinkedSource{Name: "tempo-b", Class: "timeout"}},
		{"all answer", []LinkedTraceSourceAnswer{{Source: "tempo-a", Answered: true, Class: "stale"}, {Source: "tempo-b", Answered: true}},
			&TraceLinkedSource{Name: "tempo-a", Answered: true}},
		{"error text", []LinkedTraceSourceAnswer{{Source: "tempo-a", Class: "Get \"https://user:pw@tempo:3200/api\": dial tcp: refused"}},
			&TraceLinkedSource{Name: "tempo-a", Class: TraceClassOther}},
		{"short address", []LinkedTraceSourceAnswer{{Source: "tempo-a", Class: "http://t:1"}},
			&TraceLinkedSource{Name: "tempo-a", Class: TraceClassOther}},
		{"too long", []LinkedTraceSourceAnswer{{Source: "tempo-a", Class: strings.Repeat("x", 33)}},
			&TraceLinkedSource{Name: "tempo-a", Class: TraceClassOther}},
		{"spaced class", []LinkedTraceSourceAnswer{{Source: "tempo-a", Class: "credential rejected"}},
			&TraceLinkedSource{Name: "tempo-a", Class: "credential rejected"}},
	} {
		gate := TraceToggle(detection, c.linked)
		if !reflect.DeepEqual(gate.LinkedSource, c.want) {
			t.Errorf("%s: linked source %+v, want %+v", c.name, gate.LinkedSource, c.want)
		}
	}
	b, err := json.Marshal(TraceToggle(detection, nil))
	if err != nil || !strings.Contains(string(b), `"linked_source":null`) {
		t.Fatalf("toggle without a source = %s err=%v, want linked_source null", b, err)
	}
	b, err = json.Marshal(TraceToggle(detection, []LinkedTraceSourceAnswer{{Source: "tempo-prod", Class: "unauthorized"}}))
	if err != nil || !strings.Contains(string(b), `"linked_source":{"name":"tempo-prod","answered":false,"class":"unauthorized"}`) {
		t.Fatalf("toggle with a failed source = %s err=%v", b, err)
	}
}

func TestTraceDetectionNoneOnlyWhenEveryKindWasRead(t *testing.T) {
	detection := DetectTraceBackends(traceSnapshot(unrelatedWorkloads()))
	if detection.State != TraceDetectionNone || detection.TraceStoreFound || len(detection.Matches) != 0 || len(detection.Unreadable) != 0 {
		t.Fatalf("detection=%+v", detection)
	}
	if !reflect.DeepEqual(detection.Checked, []string{"DaemonSet", "Deployment", "Service", "StatefulSet"}) || len(detection.SearchedFor) != 5 {
		t.Fatalf("miss does not say what was checked: %+v", detection)
	}
	gate := TraceToggle(detection, nil)
	if gate.Enabled() || gate.Reason != TraceToggleNoBackend || gate.Message != "No tracing backend was found in this cluster. Link one as a trace data source." {
		t.Fatalf("gate=%+v", gate)
	}
}

func TestTraceDetectionUnreadKindIsNeverNoneFound(t *testing.T) {
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		status *kubeindex.KindStatus
		reason string
	}{
		{"list denied", &kubeindex.KindStatus{State: "error", Error: "forbidden", Partial: true}, TraceCheckPermission},
		{"credential rejected", &kubeindex.KindStatus{State: "error", Error: "unauthorized", Partial: true}, TraceCheckPermission},
		{"read only inside some namespaces", &kubeindex.KindStatus{State: "ready", Error: "namespace_scope", ObservedAt: at}, TraceCheckPermission},
		{"namespace read failed", &kubeindex.KindStatus{State: "ready", Error: "namespace_scope", ScopeError: "timeout", ObservedAt: at}, TraceCheckUnavailable},
		{"list timed out", &kubeindex.KindStatus{State: "error", Error: "timeout", Partial: true}, TraceCheckUnavailable},
		{"partial listing", &kubeindex.KindStatus{State: "partial", Partial: true, ObservedAt: at}, TraceCheckUnavailable},
		{"never listed", nil, TraceCheckUnavailable},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			for _, records := range [][]kubeindex.Record{unrelatedWorkloads(), collectorDeployment()} {
				snapshot := traceSnapshot(records)
				if test.status == nil {
					delete(snapshot.Kinds, "DaemonSet")
				} else {
					snapshot.Kinds["DaemonSet"] = *test.status
				}
				detection := DetectTraceBackends(snapshot)
				if detection.State != TraceDetectionCannotCheck || detection.Reason != test.reason || !reflect.DeepEqual(detection.Unreadable, []string{"DaemonSet: " + test.reason}) {
					t.Fatalf("detection=%+v", detection)
				}
				gate := TraceToggle(detection, nil)
				if gate.Enabled() || gate.Reason != TraceToggleCannotCheck || gate.Message != cannotCheckMessage[test.reason] {
					t.Fatalf("gate=%+v", gate)
				}
			}
		})
	}
	snapshot := traceSnapshot(tempoCustomRelease())
	snapshot.Kinds["DaemonSet"] = kubeindex.KindStatus{State: "error", Error: "forbidden"}
	if detection := DetectTraceBackends(snapshot); detection.State != TraceDetectionStoreFound || !TraceToggle(detection, nil).Enabled() || len(detection.Unreadable) != 1 {
		t.Fatalf("a store found in readable kinds must still enable: %+v", detection)
	}
	snapshot = traceSnapshot(unrelatedWorkloads())
	snapshot.Kinds["Service"] = kubeindex.KindStatus{State: "error", Error: "forbidden"}
	snapshot.Kinds["DaemonSet"] = kubeindex.KindStatus{State: "error", Error: "timeout"}
	if detection := DetectTraceBackends(snapshot); detection.Reason != TraceCheckUnavailable {
		t.Fatalf("a failed read outranks a denied one: %+v", detection)
	}
	absent := traceSnapshot(unrelatedWorkloads())
	absent.Kinds["DaemonSet"] = kubeindex.KindStatus{Absent: true}
	if detection := DetectTraceBackends(absent); detection.State != TraceDetectionNone {
		t.Fatalf("a kind the cluster does not serve was read as a failure: %+v", detection)
	}
}

func TestTraceToggleTurnsOffWhenBackendIsRemovedOrRenamed(t *testing.T) {
	before := TraceToggle(DetectTraceBackends(traceSnapshot(tempoCustomRelease(), collectorDaemonSet())), nil)
	if !before.Enabled() {
		t.Fatalf("before=%+v", before)
	}
	removed := TraceToggle(DetectTraceBackends(traceSnapshot(collectorDaemonSet())), nil)
	if removed.Enabled() || removed.Reason != TraceToggleCollectorOnly {
		t.Fatalf("removed=%+v", removed)
	}
	renamed := []kubeindex.Record{traceObject("Service", "observability", "spans", map[string]string{"app.kubernetes.io/name": "spans"})}
	if gate := TraceToggle(DetectTraceBackends(traceSnapshot(renamed)), nil); gate.Enabled() || gate.Reason != TraceToggleNoBackend {
		t.Fatalf("renamed=%+v", gate)
	}
}

func TestTraceDetectionOrderIsStableAndStoresComeFirst(t *testing.T) {
	records := append(append(collectorDaemonSet(), signozInstall()...), tempoCustomRelease()...)
	first := DetectTraceBackends(traceSnapshot(records))
	reversed := append([]kubeindex.Record(nil), records...)
	for left, right := 0, len(reversed)-1; left < right; left, right = left+1, right-1 {
		reversed[left], reversed[right] = reversed[right], reversed[left]
	}
	second := DetectTraceBackends(traceSnapshot(reversed))
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("order depends on input: %v vs %v", matchedObjects(first), matchedObjects(second))
	}
	if last := first.Matches[len(first.Matches)-1]; last.Kind != TraceKindOTelCollector || last.Store {
		t.Fatalf("collector not after stores: %v", matchedObjects(first))
	}
	legacy := DetectAgentBackends(records)
	if legacy.Traces == nil || legacy.Traces.Kind != TraceKindTempo || legacy.Traces.Namespace != "observability" {
		t.Fatalf("summary line prefers a collector over a store: %+v", legacy.Traces)
	}
}

func TestAgentSettingsReportsTraceDetectionAndToggle(t *testing.T) {
	for _, test := range []struct {
		name   string
		faults map[string]fakekube.Fault
		state  string
		reason string
	}{
		{"every kind readable", nil, TraceDetectionNone, TraceToggleNoBackend},
		{"daemonsets denied", map[string]fakekube.Fault{"daemonsets": {StatusCode: http.StatusForbidden, Remaining: -1}}, TraceDetectionCannotCheck, TraceToggleCannotCheck},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, err := fakekube.NewServer(fakekube.Config{Scenario: "crash-evidence", Faults: test.faults})
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(fixture)
			defer server.Close()
			service := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster"})
			service.SetChangeStorage(storage.NewMemory())
			service.client.indexLimiter = rate.NewLimiter(rate.Inf, 100)
			var value AgentSettings
			eventually(t, "trace detection "+test.state, func() bool {
				value, err = service.AgentSettings(t.Context())
				return err == nil && value.Detected.TraceDetection != nil && value.Detected.TraceDetection.State == test.state
			})
			if value.Detected.TraceToggle == nil || value.Detected.TraceToggle.Enabled() || value.Detected.TraceToggle.Reason != test.reason || value.Detected.Traces != nil {
				t.Fatalf("detected=%+v toggle=%+v", value.Detected.TraceDetection, value.Detected.TraceToggle)
			}
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			var decoded struct {
				Detected map[string]json.RawMessage `json:"detected"`
			}
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"metrics_server", "traces", "workloads", "namespaces", "trace_detection", "trace_toggle"} {
				if _, ok := decoded.Detected[key]; !ok {
					t.Fatalf("detected JSON lost %s: %s", key, raw)
				}
			}
			if !strings.Contains(string(decoded.Detected["traces"]), "null") {
				t.Fatalf("traces=%s", decoded.Detected["traces"])
			}
		})
	}
}

// recordedTraceView is a learning view that also hands out recorded linked
// trace source answers. When hang is set it never answers and ignores its
// context, like a stuck storage read, until the test ends.
type recordedTraceView struct {
	LearningView
	answers  []LinkedTraceSourceAnswer
	recorded bool
	hang     <-chan struct{}
	calls    chan linkedTraceCall
}

type linkedTraceCall struct {
	cluster  string
	entered  time.Time
	deadline time.Time
	bounded  bool
}

func (view recordedTraceView) LinkedTraceAnswers(ctx context.Context, cluster string) ([]LinkedTraceSourceAnswer, bool) {
	deadline, bounded := ctx.Deadline()
	view.calls <- linkedTraceCall{cluster: cluster, entered: time.Now(), deadline: deadline, bounded: bounded}
	if view.hang != nil {
		<-view.hang
	}
	return view.answers, view.recorded
}

// collectorOnlySettingsService serves a cluster whose only tracing object is
// an OpenTelemetry collector Deployment and waits until the settings API
// reports that detection with the default learning view.
func collectorOnlySettingsService(t *testing.T) *Service {
	t.Helper()
	SetLearningView(nil)
	t.Cleanup(func() { SetLearningView(nil) })
	fixture, err := fakekube.NewServer(fakekube.Config{Scenario: "crash-evidence"})
	if err != nil {
		t.Fatal(err)
	}
	collector := map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "otel-collector", "namespace": "observability", "uid": "collector-uid",
		"labels": map[string]any{"app.kubernetes.io/name": "opentelemetry-collector", "app.kubernetes.io/component": "standalone-collector"}}}
	body, _ := json.Marshal(map[string]any{"operation": "upsert", "resource": "deployments", "namespace": "observability", "name": "otel-collector", "object": collector})
	recorder := httptest.NewRecorder()
	fixture.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/_fake/mutate", strings.NewReader(string(body))))
	if recorder.Code != http.StatusOK {
		t.Fatalf("collector fixture failed: %d %s", recorder.Code, recorder.Body.String())
	}
	server := httptest.NewServer(fixture)
	t.Cleanup(server.Close)
	service := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(storage.NewMemory())
	service.client.indexLimiter = rate.NewLimiter(rate.Inf, 100)
	eventually(t, "collector-only trace detection", func() bool {
		value, err := service.AgentSettings(t.Context())
		return err == nil && value.Detected.TraceDetection != nil && value.Detected.TraceDetection.State == TraceDetectionCollectorOnly
	})
	return service
}

func TestAgentSettingsTraceToggleWithoutLearningViewIsDetectionOnly(t *testing.T) {
	service := collectorOnlySettingsService(t)
	if _, records := CurrentLearningView().(LinkedTraceAnswerer); records {
		t.Fatal("the open-source learning view must not claim recorded trace source answers")
	}
	value, err := service.AgentSettings(t.Context())
	if err != nil || value.Detected.TraceToggle == nil {
		t.Fatalf("settings=%+v err=%v", value.Detected, err)
	}
	if gate := *value.Detected.TraceToggle; gate.Enabled() || gate.Reason != TraceToggleCollectorOnly || gate.Message != "Traces are collected here, but not stored in this cluster. Link the place they go to as a trace data source." || gate.LinkedSource != nil {
		t.Fatalf("gate=%+v", gate)
	}
}

func TestAgentSettingsTraceToggleUsesRecordedLinkedSourceAnswers(t *testing.T) {
	service := collectorOnlySettingsService(t)
	answers := []LinkedTraceSourceAnswer{{Source: "tempo-prod", Class: "unauthorized"}, {Source: "tempo-shared", Answered: true}}
	view := recordedTraceView{LearningView: DefaultLearningView(), answers: answers, recorded: true, calls: make(chan linkedTraceCall, 1)}
	SetLearningView(view)
	value, err := service.AgentSettings(t.Context())
	if err != nil || value.Detected.TraceToggle == nil {
		t.Fatalf("settings=%+v err=%v", value.Detected, err)
	}
	if call := waitFor(t, view.calls, "linked trace answers read"); call.cluster != "cluster" || !call.bounded {
		t.Fatalf("call=%+v", call)
	}
	if gate := *value.Detected.TraceToggle; !gate.Enabled() || gate.Reason != TraceToggleLinkedSourceAnswers || gate.Message != "The linked trace source tempo-shared is answering." {
		t.Fatalf("gate=%+v", gate)
	}
	if got := value.Detected.TraceToggle.LinkedSource; got == nil || *got != (TraceLinkedSource{Name: "tempo-prod", Class: "unauthorized"}) {
		t.Fatalf("linked source %+v, want tempo-prod unauthorized", got)
	}
	if value.Detected.TraceDetection.State != TraceDetectionCollectorOnly || value.Detected.TraceDetection.TraceStoreFound {
		t.Fatalf("a linked source changed the detection: %+v", value.Detected.TraceDetection)
	}

	// A view with nothing recorded for the cluster leaves detection alone
	// to decide, even if it returns a stale list.
	view.recorded = false
	SetLearningView(view)
	value, err = service.AgentSettings(t.Context())
	if err != nil || value.Detected.TraceToggle == nil {
		t.Fatalf("settings=%+v err=%v", value.Detected, err)
	}
	waitFor(t, view.calls, "linked trace answers read")
	if gate := *value.Detected.TraceToggle; gate.Enabled() || gate.Reason != TraceToggleCollectorOnly {
		t.Fatalf("unrecorded answers enabled the toggle: %+v", gate)
	}
}

func TestAgentSettingsTraceToggleDoesNotWaitForHungLearningView(t *testing.T) {
	service := collectorOnlySettingsService(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	answered := []LinkedTraceSourceAnswer{{Source: "tempo-shared", Answered: true}}
	view := recordedTraceView{LearningView: DefaultLearningView(), answers: answered, recorded: true, hang: release, calls: make(chan linkedTraceCall, 1)}
	SetLearningView(view)
	type result struct {
		value AgentSettings
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := service.AgentSettings(t.Context())
		done <- result{value, err}
	}()
	call := waitFor(t, view.calls, "linked trace answers read")
	if !call.bounded || call.deadline.Sub(call.entered) > linkedTraceAnswersWait {
		t.Fatalf("the read is not bounded by the settings wait: %+v", call)
	}
	got := waitFor(t, done, "settings answer while the learning view hangs")
	if got.err != nil || got.value.Detected.TraceToggle == nil {
		t.Fatalf("settings=%+v err=%v", got.value.Detected, got.err)
	}
	if gate := *got.value.Detected.TraceToggle; gate.Enabled() || gate.Reason != TraceToggleCollectorOnly {
		t.Fatalf("a hung view decided the toggle: %+v", gate)
	}
}

// panickingTraceView is a learning view whose trace source answer read
// panics with payload after reporting the call.
type panickingTraceView struct {
	LearningView
	payload any
	calls   chan string
}

func (view panickingTraceView) LinkedTraceAnswers(_ context.Context, cluster string) ([]LinkedTraceSourceAnswer, bool) {
	view.calls <- cluster
	panic(view.payload)
}

func TestAgentSettingsTraceToggleSurvivesPanickingLearningView(t *testing.T) {
	service := collectorOnlySettingsService(t)
	logs := captureLogLines(t, "info")
	var nilMap map[string]int
	for _, tc := range []struct {
		name    string
		payload any
		want    string
	}{
		{name: "value payload", payload: "stored token tempo-shared-secret", want: "panic string)"},
		{name: "runtime error", payload: func() (err any) {
			defer func() { err = recover() }()
			nilMap["write"] = 1
			return nil
		}(), want: "assignment to entry in nil map)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(logs.all())
			view := panickingTraceView{LearningView: DefaultLearningView(), payload: tc.payload, calls: make(chan string, 1)}
			SetLearningView(view)
			value, err := service.AgentSettings(t.Context())
			if err != nil || value.Detected.TraceToggle == nil {
				t.Fatalf("settings=%+v err=%v", value.Detected, err)
			}
			if cluster := waitFor(t, view.calls, "linked trace answers read"); cluster != "cluster" {
				t.Fatalf("cluster=%q", cluster)
			}
			if gate := *value.Detected.TraceToggle; gate.Enabled() || gate.Reason != TraceToggleCollectorOnly || gate.Message != "Traces are collected here, but not stored in this cluster. Link the place they go to as a trace data source." {
				t.Fatalf("a panicking view decided the toggle: %+v", gate)
			}
			var failures []string
			for _, line := range logs.all()[before:] {
				if strings.Contains(line, "tempo-shared-secret") {
					t.Fatalf("the panic payload reached the log: %q", line)
				}
				if strings.Contains(line, `cluster "cluster" learning view failed while reading linked trace source answers`) {
					failures = append(failures, line)
				}
			}
			if len(failures) != 1 || !strings.HasPrefix(failures[0], "ERROR ") || !strings.Contains(failures[0], tc.want) {
				t.Fatalf("log lines=%q, want one error naming the failure and %q", failures, tc.want)
			}
		})
	}
}

// storedTraceRead encodes a generation the way the inventory publisher does
// and returns the read a stored-inventory reader gets: the header and, when
// full is false, none of the rows, as a read of only the changed rows can.
func storedTraceRead(t *testing.T, generation inventoryGeneration, full bool) storage.KubernetesInventoryRead {
	t.Helper()
	encoded, err := encodeInventoryGeneration(&generation)
	if err != nil {
		t.Fatal(err)
	}
	read := storage.KubernetesInventoryRead{Head: storage.KubernetesInventoryHead{Seq: 1, Header: encoded.header}, Full: full}
	if full {
		read.Rows, _, _, _, _ = inventoryDelta(encoded, nil)
	}
	return read
}

// assertTraceKindReadStates checks the states from the view and from the
// stored read of the same generation, and that detection on the stored read
// matches detection on the view.
func assertTraceKindReadStates(t *testing.T, generation inventoryGeneration, want map[string]KindReadState) {
	t.Helper()
	if got := TraceKindReadStates(generation.View); !reflect.DeepEqual(got, want) {
		t.Fatalf("view states = %+v; want %+v", got, want)
	}
	for _, full := range []bool{true, false} {
		read := storedTraceRead(t, generation, full)
		got, err := InventoryTraceKindReadStates(read)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("stored states (full=%v) = %+v, %v; want %+v", full, got, err, want)
		}
		if fromStore, fromView := DetectTraceBackendsIn(generation.View.Records, got), DetectTraceBackends(generation.View); !reflect.DeepEqual(fromStore, fromView) {
			t.Fatalf("detection on the stored read %+v differs from the view %+v", fromStore, fromView)
		}
	}
}

func TestTraceKindReadStatesClusterWideInventory(t *testing.T) {
	generation := inventoryGeneration{View: traceSnapshot(unrelatedWorkloads())}
	assertTraceKindReadStates(t, generation, map[string]KindReadState{
		"DaemonSet": {State: KindReadRead}, "Deployment": {State: KindReadRead},
		"Service": {State: KindReadRead}, "StatefulSet": {State: KindReadRead},
	})
	if detection := DetectTraceBackends(generation.View); detection.State != TraceDetectionNone {
		t.Fatalf("detection=%+v", detection)
	}
}

func TestTraceKindReadStatesNamespaceScopedInventory(t *testing.T) {
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	generation := inventoryGeneration{View: traceSnapshot(unrelatedWorkloads()), Namespaces: map[string]kubeindex.Snapshot{}}
	for _, namespace := range []string{"payments", "shop"} {
		kinds := map[string]kubeindex.KindStatus{}
		for _, kind := range TraceDetectionKinds {
			kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: at, CompletedAt: at}
		}
		generation.Namespaces[namespace] = kubeindex.Snapshot{Records: []kubeindex.Record{traceObject("Service", namespace, "web", nil)}, Kinds: kinds}
	}
	// The view of an identity bound only inside namespaces: every kind is
	// read per namespace, and the DaemonSet read timed out in one of them.
	for _, kind := range TraceDetectionKinds {
		generation.View.Kinds[kind] = kubeindex.KindStatus{State: "partial", Partial: true, Error: "namespace_scope", ObservedAt: at}
	}
	generation.View.Kinds["DaemonSet"] = kubeindex.KindStatus{State: "partial", Partial: true, Error: "namespace_scope", ScopeError: "timeout", ScopeNamespace: "payments", ObservedAt: at}
	assertTraceKindReadStates(t, generation, map[string]KindReadState{
		"DaemonSet":  {State: KindReadFailed, Class: "timeout", Namespace: "payments"},
		"Deployment": {State: KindReadPartial}, "Service": {State: KindReadPartial}, "StatefulSet": {State: KindReadPartial},
	})
	if detection := DetectTraceBackends(generation.View); detection.Reason != TraceCheckUnavailable {
		t.Fatalf("a failed namespace read must outrank the partial ones: %+v", detection)
	}
	generation.View.Kinds["DaemonSet"] = kubeindex.KindStatus{State: "partial", Partial: true, Error: "namespace_scope", ObservedAt: at}
	if detection := DetectTraceBackends(generation.View); detection.State != TraceDetectionCannotCheck || detection.Reason != TraceCheckPermission || len(detection.Unreadable) != 4 {
		t.Fatalf("a namespace-scoped read is never none found: %+v", detection)
	}
}

func TestTraceKindReadStatesDeniedKinds(t *testing.T) {
	generation := inventoryGeneration{View: traceSnapshot(unrelatedWorkloads())}
	generation.View.Kinds["Service"] = kubeindex.KindStatus{State: "error", Error: "forbidden", Partial: true}
	generation.View.Kinds["DaemonSet"] = kubeindex.KindStatus{State: "error", Error: "unauthorized", Partial: true}
	assertTraceKindReadStates(t, generation, map[string]KindReadState{
		"DaemonSet": {State: KindReadDenied, Class: "unauthorized"}, "Service": {State: KindReadDenied, Class: "forbidden"},
		"Deployment": {State: KindReadRead}, "StatefulSet": {State: KindReadRead},
	})
	if detection := DetectTraceBackends(generation.View); detection.Reason != TraceCheckPermission {
		t.Fatalf("detection=%+v", detection)
	}
}

func TestTraceKindReadStatesNeverListedAndNotServed(t *testing.T) {
	generation := inventoryGeneration{View: traceSnapshot(unrelatedWorkloads())}
	delete(generation.View.Kinds, "Service")
	generation.View.Kinds["StatefulSet"] = kubeindex.KindStatus{State: "syncing"}
	generation.View.Kinds["Deployment"] = kubeindex.KindStatus{State: "partial", Partial: true, ObservedAt: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)}
	generation.View.Kinds["DaemonSet"] = kubeindex.KindStatus{Absent: true}
	assertTraceKindReadStates(t, generation, map[string]KindReadState{
		"Service": {State: KindReadFailed, Class: KindReadNotListed}, "StatefulSet": {State: KindReadFailed, Class: KindReadNotListed},
		"Deployment": {State: KindReadFailed, Class: KindReadIncomplete}, "DaemonSet": {State: KindReadNotServed},
	})
	if detection := DetectTraceBackendsIn(unrelatedWorkloads(), nil); detection.State != TraceDetectionCannotCheck || detection.Reason != TraceCheckUnavailable || len(detection.Unreadable) != 4 {
		t.Fatalf("kinds with no state must count as never listed: %+v", detection)
	}
}

func TestInventoryTraceKindReadStatesRefusesAnUndecodableHeader(t *testing.T) {
	for _, header := range [][]byte{nil, []byte("{not json")} {
		if states, err := InventoryTraceKindReadStates(storage.KubernetesInventoryRead{Head: storage.KubernetesInventoryHead{Header: header}}); err == nil || states != nil {
			t.Fatalf("header %q gave %+v, %v; want an error", header, states, err)
		}
	}
}

// cannotCheckMessage is what a locked traces switch says for each cause: a
// missing permission is fixed elsewhere than a cluster that does not answer.
var cannotCheckMessage = map[string]string{
	TraceCheckPermission:  "Versus is not allowed to look for a tracing backend. Check its Kubernetes role, or link a trace data source.",
	TraceCheckUnavailable: "Versus could not look for a tracing backend. Check the cluster connection, or link a trace data source.",
}
