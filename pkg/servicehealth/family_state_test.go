package servicehealth_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/servicehealth"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

var (
	learning = core.MeasureAvailability{State: core.HealthCollecting, ReasonCode: "insufficient_baseline"}
	ready    = core.MeasureAvailability{State: core.HealthReady}
	noValue  = core.MeasureAvailability{State: core.HealthNoData, ReasonCode: "no_observations_in_window"}
	waiting  = core.MeasureAvailability{State: core.HealthCollecting, ReasonCode: "awaiting_first_collection"}
)

type sourceRead struct {
	source string
	ago    time.Duration
	failed bool
}

func absentMeasure(family string) string {
	if family == "traces" {
		return "request_context"
	}
	return "apdex"
}

// familySnapshot collects one snapshot for a family with two sources, where
// each service's latency has the given state.
func familySnapshot(t *testing.T, family string, sources []string, reads []sourceRead, states map[string]core.MeasureAvailability) servicehealth.SnapshotEnvelope {
	t.Helper()
	now := healthTestNow()
	store := storage.NewMemory()
	manager := servicehealth.NewManager(store)
	for _, read := range reads {
		observation := core.SourceHealthObservation{OrgID: "org-a", SourceID: read.source, Family: family, AttemptedAt: now.Add(-read.ago), Succeeded: !read.failed}
		if read.failed {
			observation.ErrorClass = "connection"
		}
		if err := manager.RecordSourceHealth(context.Background(), observation); err != nil {
			t.Fatal(err)
		}
	}
	provider := providerWithEvidence()
	provider.capabilities = []core.HealthCapability{{Family: family, Measures: map[string]core.MeasureAvailability{
		"latency": learning, "throughput": learning, absentMeasure(family): {State: core.HealthUnsupported, ReasonCode: "unsupported_measure"},
	}}}
	services := []servicehealth.ServiceMetadata{{OrgID: "org-a", Name: "without-data"}}
	for name, state := range states {
		services = append(services, servicehealth.ServiceMetadata{OrgID: "org-a", Name: name})
		evidence := healthEvidence(now, family, "latency", "source", "")
		evidence.Service, evidence.Availability = name, state
		if state.State == core.HealthStale {
			evidence.ObservedAt = evidence.WindowStart.Add(-time.Minute)
		}
		provider.collection.Evidence = append(provider.collection.Evidence, evidence)
	}
	provider.collection.Usage.Rows = len(states)
	collector := servicehealth.NewCollector(servicehealth.CollectorOptions{
		Manager: manager, Store: store, Services: func() []servicehealth.ServiceMetadata { return services },
		Providers: []core.HealthProvider{provider}, FamilySourceIDs: map[string][]string{family: sources},
		Now: func() time.Time { return now },
	})
	snapshot, err := collector.Collect(context.Background(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

// What a metric or trace measure says comes from all services and from the
// reads of its sources, whichever service is processed last.
func TestMeasureStateFollowsAllServicesAndTheSource(t *testing.T) {
	for _, family := range []string{"metrics", "traces"} {
		action := "review_metric_source"
		if family == "traces" {
			action = "review_trace_source"
		}
		review := func(state core.HealthState, reason string) core.MeasureAvailability {
			return core.MeasureAvailability{State: state, ReasonCode: reason, ActionID: action}
		}
		old := review(core.HealthStale, "stale_baseline")
		partial := review(core.HealthPartial, "source_partial")
		answers := []sourceRead{{source: "a"}}
		for name, tc := range map[string]struct {
			reads  []sourceRead
			states []core.MeasureAvailability
			want   core.MeasureAvailability
		}{
			"one ready, others learning":           {answers, []core.MeasureAvailability{ready, learning, learning}, ready},
			"one ready, others old or empty":       {answers, []core.MeasureAvailability{ready, old, noValue}, ready},
			"all learning":                         {answers, []core.MeasureAvailability{learning, learning}, learning},
			"one learning, others old":             {answers, []core.MeasureAvailability{learning, old}, learning},
			"only old values, source answers":      {answers, []core.MeasureAvailability{old, old}, noValue},
			"only old values, nothing known":       {nil, []core.MeasureAvailability{old, noValue}, old},
			"empty for different reasons":          {nil, []core.MeasureAvailability{noValue, {State: core.HealthNoData, ReasonCode: "zero_traffic"}}, noValue},
			"nothing stored, source answers":       {answers, nil, noValue},
			"nothing stored, nothing read":         {nil, nil, waiting},
			"nothing stored, source fails":         {[]sourceRead{{source: "a", failed: true}}, nil, review(core.HealthError, "source_error")},
			"nothing stored, source stopped":       {[]sourceRead{{source: "a", ago: time.Hour}}, nil, review(core.HealthStale, "source_stale")},
			"ready, another source fails":          {[]sourceRead{{source: "a"}, {source: "b", failed: true}}, []core.MeasureAvailability{ready, learning}, partial},
			"ready, another source stopped":        {[]sourceRead{{source: "a"}, {source: "b", ago: time.Hour}}, []core.MeasureAvailability{ready, learning}, partial},
			"learning, another source fails":       {[]sourceRead{{source: "a"}, {source: "b", failed: true}}, []core.MeasureAvailability{learning, learning}, partial},
			"ready, one service could not be read": {answers, []core.MeasureAvailability{ready, review(core.HealthError, "timeout")}, partial},
		} {
			t.Run(family+"/"+name, func(t *testing.T) {
				names := []string{"api", "cart", "web"}
				for shift := range max(len(tc.states), 1) {
					states := map[string]core.MeasureAvailability{}
					for i, state := range tc.states {
						states[names[(i+shift)%len(tc.states)]] = state
					}
					snapshot := familySnapshot(t, family, []string{"a", "b"}, tc.reads, states)
					if got := capabilityMeasure(t, snapshot, family, "latency"); got != tc.want {
						t.Errorf("order %d: latency = %+v, want %+v", shift, got, tc.want)
					}
					if unread := strings.HasPrefix(tc.want.ReasonCode, "source_"); snapshot.Coverage.Partial != unread {
						t.Errorf("order %d: coverage partial = %t, want %t", shift, snapshot.Coverage.Partial, unread)
					}
					if got := capabilityMeasure(t, snapshot, family, absentMeasure(family)); got.State != core.HealthUnsupported {
						t.Errorf("a measure the source does not have says %+v", got)
					}
				}
			})
		}
	}
}

// A service with several operations is ready when one of them is.
func TestServiceStateFollowsAllItsOperations(t *testing.T) {
	now := healthTestNow()
	for _, readyName := range []string{"GET /a", "GET /b"} {
		var evidence []core.SignalEvidence
		for _, operation := range []string{"GET /a", "GET /b"} {
			item := healthEvidence(now, "traces", "latency", "source", operation)
			if operation != readyName {
				item.Availability = learning
			}
			evidence = append(evidence, item)
		}
		snapshot := collectHealthSnapshot(t, now, []core.HealthProvider{providerWithEvidence(evidence...)}, nil)
		if got := snapshot.Services[0].Availability["traces.latency"]; got != ready {
			t.Errorf("only %s is ready: service says %+v", readyName, got)
		}
	}
}

// Reads of metric and trace sources say nothing about logs.
func TestMetricReadsDoNotCountAsLogReads(t *testing.T) {
	snapshot := familySnapshot(t, "metrics", []string{"a"}, []sourceRead{{source: "a", failed: true}}, nil)
	if got := capabilityMeasure(t, snapshot, "logs", "activity"); got.State != core.HealthNotConfigured {
		t.Errorf("logs = %+v, want not configured", got)
	}
	if !snapshot.LatestAttempt.IsZero() {
		t.Errorf("latest log read = %v, want none", snapshot.LatestAttempt)
	}
	if got := snapshot.Services[0].Availability["logs"]; got.State != core.HealthNotConfigured {
		t.Errorf("service logs = %+v, want not configured", got)
	}
}

// Before any service is known, a licensed family shows its own state, not
// that it is restricted.
func TestFamilyStateWithoutServices(t *testing.T) {
	now := healthTestNow()
	store := storage.NewMemory()
	manager := servicehealth.NewManager(store)
	if err := manager.RecordSourceHealth(t.Context(), core.SourceHealthObservation{OrgID: "org-a", SourceID: "a", Family: "metrics", AttemptedAt: now, Succeeded: true}); err != nil {
		t.Fatal(err)
	}
	provider := providerWithEvidence()
	provider.capabilities[0].Measures["latency"] = learning
	collector := servicehealth.NewCollector(servicehealth.CollectorOptions{Manager: manager, Store: store, Providers: []core.HealthProvider{provider},
		FamilySourceIDs: map[string][]string{"metrics": {"a"}}, Now: func() time.Time { return now }})
	snapshot, err := collector.Collect(t.Context(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	if got := capabilityMeasure(t, snapshot, "metrics", "latency"); got != noValue || provider.calls != 0 {
		t.Errorf("latency = %+v after %d provider reads, want %+v and none", got, provider.calls, noValue)
	}
}

// A source is configured as "prod" but records its reads as "loki:prod". Of
// two that recorded under the name, the one still read counts.
func TestReadsAreFoundUnderTheConfiguredName(t *testing.T) {
	now := healthTestNow()
	store := storage.NewMemory()
	manager := servicehealth.NewManager(store)
	for _, read := range []core.SourceHealthObservation{
		{SourceID: "elasticsearch:prod", AttemptedAt: now.Add(-24 * time.Hour), Succeeded: true},
		{SourceID: "loki:prod", AttemptedAt: now, Succeeded: true},
		{SourceID: "cloudwatch:prod", Family: "metrics", AttemptedAt: now, ErrorClass: "connection"},
	} {
		read.OrgID = "org-a"
		if err := manager.RecordSourceHealth(t.Context(), read); err != nil {
			t.Fatal(err)
		}
	}
	provider := providerWithEvidence()
	provider.capabilities[0].Measures["latency"] = learning
	collector := servicehealth.NewCollector(servicehealth.CollectorOptions{Manager: manager, Store: store, Services: oneHealthService, SourceIDs: []string{"prod"},
		Providers: []core.HealthProvider{provider}, FamilySourceIDs: map[string][]string{"metrics": {"prod"}}, Now: func() time.Time { return now }})
	snapshot, err := collector.Collect(t.Context(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	if got := capabilityMeasure(t, snapshot, "logs", "activity"); got != noValue {
		t.Errorf("logs = %+v, want %+v", got, noValue)
	}
	if got := snapshot.Services[0].Availability["logs"]; got != noValue {
		t.Errorf("service logs = %+v, want %+v", got, noValue)
	}
	if got := capabilityMeasure(t, snapshot, "metrics", "latency"); got.State != core.HealthError {
		t.Errorf("metrics = %+v, want an error", got)
	}
}
