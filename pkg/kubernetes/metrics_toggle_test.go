package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/tests/fakekube"
)

var metricsToggleCoreResource = ResourceDefinition{ID: "core~v1~pods", Version: "v1", Resource: "pods", Kind: "Pod", Namespaced: true, Available: true}

func metricsServedDiscovery() *Discovery {
	return &Discovery{Resources: []ResourceDefinition{
		metricsToggleCoreResource,
		{ID: "metrics.k8s.io~v1beta1~pods", Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods", Kind: "PodMetrics", Namespaced: true, Available: true},
	}}
}

func metricsNotServedDiscovery() *Discovery {
	return &Discovery{Resources: []ResourceDefinition{metricsToggleCoreResource}}
}

func metricsDeniedDiscovery() *Discovery {
	return &Discovery{Resources: []ResourceDefinition{metricsToggleCoreResource}, Partial: []PartialFailure{{Class: "forbidden"}}}
}

func metricsFailedDiscovery() *Discovery {
	return &Discovery{Resources: []ResourceDefinition{metricsToggleCoreResource}, Partial: []PartialFailure{{Scope: "discovery", GroupVersion: "metrics.k8s.io~v1beta1", Class: "unavailable"}}}
}

func TestMetricsToggleServedIsEnabled(t *testing.T) {
	gate := MetricsToggle(metricsServedDiscovery())
	if gate.State != MetricsToggleEnabled || gate.Reason != MetricsToggleServed || !gate.Enabled() || gate.BlocksTurningOn() {
		t.Fatalf("a cluster that serves the Metrics API answered %+v, want enabled", gate)
	}
}

func TestMetricsToggleNotServedIsDisabledWithReason(t *testing.T) {
	gate := MetricsToggle(metricsNotServedDiscovery())
	if gate.State != MetricsToggleDisabled || gate.Reason != MetricsToggleNotServed || gate.Message != MetricsNotServedMessage || gate.Enabled() || !gate.BlocksTurningOn() {
		t.Fatalf("a cluster without the Metrics API answered %+v, want disabled with the reason", gate)
	}
	// A resource the group lists but the cluster cannot serve is not served.
	unavailable := metricsServedDiscovery()
	unavailable.Resources[1].Available = false
	if gate := MetricsToggle(unavailable); gate.Reason != MetricsToggleNotServed {
		t.Fatalf("an unavailable metrics resource answered %+v, want not served", gate)
	}
}

func TestMetricsToggleDiscoveryDeniedIsUnknown(t *testing.T) {
	for name, discovery := range map[string]*Discovery{
		"group list forbidden":      metricsDeniedDiscovery(),
		"group list unauthorized":   {Resources: []ResourceDefinition{metricsToggleCoreResource}, Partial: []PartialFailure{{Class: "unauthorized"}}},
		"metrics version forbidden": {Resources: []ResourceDefinition{metricsToggleCoreResource}, Partial: []PartialFailure{{Scope: "discovery", GroupVersion: "metrics.k8s.io~v1beta1", Class: "forbidden"}}},
	} {
		gate := MetricsToggle(discovery)
		if gate.State != MetricsToggleUnknown || gate.Reason != MetricsToggleDiscoveryDenied || gate.BlocksTurningOn() {
			t.Errorf("%s answered %+v, want unknown (discovery denied)", name, gate)
		}
	}
}

func TestMetricsToggleDiscoveryFailedIsUnknown(t *testing.T) {
	for name, discovery := range map[string]*Discovery{
		"metrics version unavailable": metricsFailedDiscovery(),
		"group list timed out":        {Resources: []ResourceDefinition{metricsToggleCoreResource}, Partial: []PartialFailure{{Class: "timeout"}}},
		"discovery walk failed":       {Resources: []ResourceDefinition{metricsToggleCoreResource}, Partial: []PartialFailure{{ResourceID: "kubernetes.discovery", Class: "unavailable"}}},
	} {
		gate := MetricsToggle(discovery)
		if gate.State != MetricsToggleUnknown || gate.Reason != MetricsToggleDiscoveryFailed || gate.BlocksTurningOn() {
			t.Errorf("%s answered %+v, want unknown (discovery failed)", name, gate)
		}
	}
	// Another group's failed version says nothing about the Metrics API.
	other := &Discovery{Resources: []ResourceDefinition{metricsToggleCoreResource}, Partial: []PartialFailure{{Scope: "discovery", GroupVersion: "example.com~v1", Class: "unavailable"}}}
	if gate := MetricsToggle(other); gate.Reason != MetricsToggleNotServed {
		t.Errorf("another group's failure answered %+v, want not served", gate)
	}
	// A metrics version that answered outweighs one that did not.
	served := metricsServedDiscovery()
	served.unlisted = []PartialFailure{{Scope: "discovery", GroupVersion: "metrics.k8s.io~v1", Class: "unavailable"}}
	if gate := MetricsToggle(served); !gate.Enabled() {
		t.Errorf("a served metrics version with a failed sibling answered %+v, want enabled", gate)
	}
}

func TestMetricsToggleNotYetReadIsUnknown(t *testing.T) {
	for name, discovery := range map[string]*Discovery{"no discovery": nil, "empty discovery": {}} {
		gate := MetricsToggle(discovery)
		if gate.State != MetricsToggleUnknown || gate.Reason != MetricsToggleNotRead || gate.BlocksTurningOn() {
			t.Errorf("%s answered %+v, want unknown (not read)", name, gate)
		}
	}
}

// metricsToggleService returns a service with settings storage, and a context
// maker that pins the inventory the gate reads to one discovery result.
func metricsToggleService(t *testing.T) (*Service, func(*Discovery) context.Context) {
	t.Helper()
	fixture, err := fakekube.NewServer(fakekube.Config{Scenario: "crash-evidence"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(fixture)
	t.Cleanup(server.Close)
	service := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetChangeStorage(storage.NewMemory())
	return service, func(discovery *Discovery) context.Context {
		generation := inventoryGeneration{Discovery: discovery, View: kubeindex.Snapshot{Kinds: map[string]kubeindex.KindStatus{"Pod": {State: "ready"}}}}
		return context.WithValue(t.Context(), inventoryReadContextKey{}, generation)
	}
}

func storedLearning(t *testing.T, service *Service) breaklogs.Learning {
	t.Helper()
	provider, key := service.logSettingsStore()
	state, err := breaklogs.LoadSettings(provider, key)
	if err != nil {
		t.Fatal(err)
	}
	return state.Settings.Learning
}

func TestSaveAgentSettingsRefusesTurningMetricsOnWhenNotServed(t *testing.T) {
	service, with := metricsToggleService(t)
	changes, err := service.SaveAgentSettingsChanges(with(metricsNotServedDiscovery()), breaklogs.Settings{Learning: breaklogs.Learning{Logs: true, Metrics: true}})
	if !errors.Is(err, ErrMetricsNotServed) || !errors.Is(err, ErrInvalidArguments) || len(changes) != 0 {
		t.Fatalf("turning metrics on without the Metrics API answered changes=%v err=%v, want ErrMetricsNotServed", changes, err)
	}
	if !strings.Contains(err.Error(), "metrics-server not found in this cluster") {
		t.Fatalf("the refusal does not name the reason: %v", err)
	}
	detail := DiagnoseError(err)
	if detail.Code != "metrics_not_served" || detail.Message != "Metrics learning needs Metrics Server, which was not found in this cluster." || detail.Retryable {
		t.Fatalf("the refusal is reported as %+v", detail)
	}
	// A refused save writes nothing, the other settings of the request included.
	if stored := storedLearning(t, service); stored.Metrics || stored.Logs {
		t.Fatalf("a refused save stored %+v", stored)
	}
}

func TestSaveAgentSettingsAllowsTurningMetricsOffWhenNotServed(t *testing.T) {
	service, with := metricsToggleService(t)
	if err := service.SaveAgentSettings(with(metricsServedDiscovery()), breaklogs.Settings{Learning: breaklogs.Learning{Metrics: true}}); err != nil {
		t.Fatalf("turning metrics on with the Metrics API served: %v", err)
	}
	if !storedLearning(t, service).Metrics {
		t.Fatal("metrics was not stored on")
	}
	changes, err := service.SaveAgentSettingsChanges(with(metricsNotServedDiscovery()), breaklogs.Settings{Learning: breaklogs.Learning{Metrics: false}})
	if err != nil || len(changes) != 1 || changes[0] != "learning.metrics:true->false" {
		t.Fatalf("turning metrics off without the Metrics API answered changes=%v err=%v", changes, err)
	}
	if storedLearning(t, service).Metrics {
		t.Fatal("metrics stayed on after it was turned off")
	}
	// With metrics off, the other settings still save.
	if err := service.SaveAgentSettings(with(metricsNotServedDiscovery()), breaklogs.Settings{Learning: breaklogs.Learning{Logs: true}}); err != nil || !storedLearning(t, service).Logs {
		t.Fatalf("saving another setting with metrics off answered %v", err)
	}
	// Off again, it cannot be turned back on while the API is not served.
	if err := service.SaveAgentSettings(with(metricsNotServedDiscovery()), breaklogs.Settings{Learning: breaklogs.Learning{Metrics: true}}); !errors.Is(err, ErrMetricsNotServed) {
		t.Fatalf("turning metrics back on answered %v, want ErrMetricsNotServed", err)
	}
}

func TestSaveAgentSettingsKeepsMetricsOnThroughUnrelatedSaveWhenNotServed(t *testing.T) {
	service, with := metricsToggleService(t)
	if err := service.SaveAgentSettings(with(metricsServedDiscovery()), breaklogs.Settings{Learning: breaklogs.Learning{Metrics: true}}); err != nil {
		t.Fatal(err)
	}
	changes, err := service.SaveAgentSettingsChanges(with(metricsNotServedDiscovery()), breaklogs.Settings{Learning: breaklogs.Learning{Logs: true, Metrics: true}})
	if err != nil || len(changes) != 1 || changes[0] != "learning.logs:false->true" {
		t.Fatalf("an unrelated save with metrics already on answered changes=%v err=%v", changes, err)
	}
	if stored := storedLearning(t, service); !stored.Metrics || !stored.Logs {
		t.Fatalf("the unrelated save stored %+v, want metrics and logs on", stored)
	}
}

func TestSaveAgentSettingsUnknownMetricsStateDoesNotDisable(t *testing.T) {
	for name, discovery := range map[string]*Discovery{
		"discovery denied": metricsDeniedDiscovery(),
		"discovery failed": metricsFailedDiscovery(),
		"not yet read":     nil,
	} {
		service, with := metricsToggleService(t)
		if err := service.SaveAgentSettings(with(discovery), breaklogs.Settings{Learning: breaklogs.Learning{Metrics: true}}); err != nil {
			t.Errorf("%s: turning metrics on answered %v, want saved", name, err)
			continue
		}
		if !storedLearning(t, service).Metrics {
			t.Errorf("%s: metrics was not stored on", name)
		}
	}
}

func TestAgentSettingsServesMetricsToggleGate(t *testing.T) {
	service, with := metricsToggleService(t)
	for want, discovery := range map[string]*Discovery{
		`{"state":"enabled","reason":"served","message":"Metrics Server was found in this cluster."}`:                                                               metricsServedDiscovery(),
		`{"state":"disabled","reason":"not_served","message":"Metrics Server was not found in this cluster. Install it, then turn Metrics on."}`:                    metricsNotServedDiscovery(),
		`{"state":"unknown","reason":"discovery_denied","message":"Versus is not allowed to look for Metrics Server. Let its Kubernetes role read API discovery."}`: metricsDeniedDiscovery(),
		`{"state":"unknown","reason":"discovery_failed","message":"Versus could not look for Metrics Server. Check the cluster connection."}`:                       metricsFailedDiscovery(),
		`{"state":"unknown","reason":"not_read","message":"Versus looks for Metrics Server the next time it reads this cluster."}`:                                  nil,
	} {
		value, err := service.AgentSettings(with(discovery))
		if err != nil {
			t.Fatalf("agent settings: %v", err)
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var answer struct {
			Detected struct {
				MetricsToggle json.RawMessage `json:"metrics_toggle"`
				TraceToggle   json.RawMessage `json:"trace_toggle"`
			} `json:"detected"`
		}
		if err := json.Unmarshal(encoded, &answer); err != nil {
			t.Fatal(err)
		}
		if string(answer.Detected.MetricsToggle) != want {
			t.Errorf("detected.metrics_toggle = %s, want %s", answer.Detected.MetricsToggle, want)
		}
		if len(answer.Detected.TraceToggle) == 0 {
			t.Error("detected.trace_toggle is missing next to the metrics gate")
		}
	}
}

func TestSaveAgentSettingsTurnsEventsOnWhenMetricsNotServed(t *testing.T) {
	service, with := metricsToggleService(t)
	notServed := with(metricsNotServedDiscovery())
	changes, err := service.SaveAgentSettingsChanges(notServed, breaklogs.Settings{Learning: breaklogs.Learning{Events: true}})
	if err != nil || len(changes) != 1 || changes[0] != "learning.events:false->true" {
		t.Fatalf("turning events on without the Metrics API answered changes=%v err=%v, want saved", changes, err)
	}
	if stored := storedLearning(t, service); !stored.Events || stored.Metrics {
		t.Fatalf("stored %+v, want events on and metrics off", stored)
	}
	value, err := service.AgentSettings(notServed)
	if err != nil || !value.Learning.Events || value.Learning.Metrics {
		t.Fatalf("settings read back %+v err=%v, want events on and metrics off", value.Learning, err)
	}
	// Metrics stays refused in the same state, and the refusal keeps events.
	if err := service.SaveAgentSettings(notServed, breaklogs.Settings{Learning: breaklogs.Learning{Events: true, Metrics: true}}); !errors.Is(err, ErrMetricsNotServed) {
		t.Fatalf("turning metrics on next to events answered %v, want ErrMetricsNotServed", err)
	}
	if stored := storedLearning(t, service); !stored.Events || stored.Metrics {
		t.Fatalf("after the refusal stored %+v, want events on and metrics off", stored)
	}
	// Events turns off again on its own.
	if err := service.SaveAgentSettings(notServed, breaklogs.Settings{Learning: breaklogs.Learning{}}); err != nil || storedLearning(t, service).Events {
		t.Fatalf("turning events off answered %v", err)
	}
}
