package servicehealth_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/servicehealth"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

func TestCollectorUsesBucketsNotLifetimePatternCounts(t *testing.T) {
	store := storage.NewMemory()
	manager := servicehealth.NewManager(store)
	now := time.Date(2026, 9, 9, 12, 5, 0, 0, time.UTC)
	if err := manager.RecordLogHealth(context.Background(), core.LogHealthObservation{OrgID: "org-a", SourceID: "loki", Service: "api", PatternID: "p", ObservedAt: now.Add(-time.Minute), Frequency: 4}); err != nil {
		t.Fatal(err)
	}
	collector := servicehealth.NewCollector(servicehealth.CollectorOptions{Manager: manager, Store: store, SourceIDs: []string{"loki"}, Now: func() time.Time { return now }, Services: func() []servicehealth.ServiceMetadata {
		return []servicehealth.ServiceMetadata{{OrgID: "org-a", Name: "api"}, {OrgID: "org-b", Name: "api"}}
	}, Patterns: func() []servicehealth.PatternMetadata {
		return []servicehealth.PatternMetadata{{OrgID: "org-a", Service: "api", LastSeen: now}}
	}})
	snapshot, err := collector.Collect(context.Background(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Services) != 1 || snapshot.Services[0].Logs.MatchedLogs != 4 {
		t.Fatalf("services = %#v", snapshot.Services)
	}
	if _, exists := snapshot.Facets["regressing"]; exists {
		t.Fatal("OSS exposed learned regression facet")
	}
}

func TestCollectorEmptyInstallAndSourceFailureAreHonest(t *testing.T) {
	store := storage.NewMemory()
	manager := servicehealth.NewManager(store)
	now := time.Date(2026, 9, 9, 12, 5, 0, 0, time.UTC)
	empty := servicehealth.NewCollector(servicehealth.CollectorOptions{Manager: manager, Store: store, Now: func() time.Time { return now }})
	snapshot, err := empty.Collect(context.Background(), "org-a")
	if err != nil || len(snapshot.Services) != 0 || snapshot.Capabilities[0].Measures["activity"].State != core.HealthNotConfigured {
		t.Fatalf("empty = %#v, err %v", snapshot, err)
	}
	if err := manager.RecordSourceHealth(context.Background(), core.SourceHealthObservation{OrgID: "org-a", SourceID: "bad", AttemptedAt: now, ErrorClass: "secret backend detail"}); err != nil {
		t.Fatal(err)
	}
	failed := servicehealth.NewCollector(servicehealth.CollectorOptions{Manager: manager, Store: store, SourceIDs: []string{"bad"}, Now: func() time.Time { return now }, Services: func() []servicehealth.ServiceMetadata {
		return []servicehealth.ServiceMetadata{{OrgID: "org-a", Name: "api"}}
	}})
	snapshot, err = failed.Collect(context.Background(), "org-a")
	if err != nil || snapshot.Services[0].Availability["logs"].State != core.HealthError {
		t.Fatalf("failed = %#v, err %v", snapshot, err)
	}
	if snapshot.Services[0].Availability["logs"].ReasonCode == "secret backend detail" {
		t.Fatal("raw backend error escaped")
	}
}

func TestSourceFailurePreservesOtherSourceEvidence(t *testing.T) {
	store := storage.NewMemory()
	manager := servicehealth.NewManager(store)
	now := time.Date(2026, 9, 9, 12, 5, 0, 0, time.UTC)
	if err := manager.RecordLogHealth(context.Background(), core.LogHealthObservation{OrgID: "org-a", SourceID: "good", Service: "api", PatternID: "p", ObservedAt: now.Add(-time.Minute), Frequency: 3}); err != nil {
		t.Fatal(err)
	}
	if err := manager.RecordSourceHealth(context.Background(), core.SourceHealthObservation{OrgID: "org-a", SourceID: "good", AttemptedAt: now, Succeeded: true}); err != nil {
		t.Fatal(err)
	}
	if err := manager.RecordSourceHealth(context.Background(), core.SourceHealthObservation{OrgID: "org-a", SourceID: "bad", AttemptedAt: now, ErrorClass: "connection"}); err != nil {
		t.Fatal(err)
	}
	collector := servicehealth.NewCollector(servicehealth.CollectorOptions{Manager: manager, Store: store, SourceIDs: []string{"good", "bad"}, Now: func() time.Time { return now }})
	snapshot, err := collector.Collect(context.Background(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Services) != 1 || snapshot.Services[0].Logs.MatchedLogs != 3 || snapshot.Services[0].Availability["logs"].State != core.HealthReady || !snapshot.Coverage.Partial {
		t.Fatalf("snapshot = %#v", snapshot)
	}
}

func TestOlderRevisionCannotOverwriteNewSettings(t *testing.T) {
	store := storage.NewMemory()
	manager := servicehealth.NewManager(store)
	if _, err := manager.UpdateSettings("org-a", servicehealth.Settings{IntervalSeconds: 30, WindowSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	err := manager.SaveSnapshot("org-a", servicehealth.SnapshotEnvelope{SnapshotID: "old", SettingsRevision: 0, GeneratedAt: time.Now().UTC()})
	if err != servicehealth.ErrConflict {
		t.Fatalf("error = %v", err)
	}
}

func TestCollectorBoundsFiveHundredServicesWithoutSourceQueries(t *testing.T) {
	store := storage.NewMemory()
	manager := servicehealth.NewManager(store)
	now := time.Date(2026, 9, 9, 12, 5, 0, 0, time.UTC)
	services := make([]servicehealth.ServiceMetadata, 0, servicehealth.MaxServicesPerSnapshot+1)
	for index := 0; index <= servicehealth.MaxServicesPerSnapshot; index++ {
		services = append(services, servicehealth.ServiceMetadata{OrgID: "org-a", Name: fmt.Sprintf("service-%03d", index)})
	}
	collector := servicehealth.NewCollector(servicehealth.CollectorOptions{Manager: manager, Store: store, Now: func() time.Time { return now }, Services: func() []servicehealth.ServiceMetadata { return services }})
	snapshot, err := collector.Collect(context.Background(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Services) != servicehealth.MaxServicesPerSnapshot || !snapshot.Coverage.Partial || snapshot.Coverage.TotalServices != servicehealth.MaxServicesPerSnapshot+1 {
		t.Fatalf("coverage = %#v, services = %d", snapshot.Coverage, len(snapshot.Services))
	}
}

func TestSnapshotOrEmptyReturnsNoPreviewOrPremiumMeasurements(t *testing.T) {
	manager := servicehealth.NewManager(storage.NewMemory())
	snapshot, err := manager.SnapshotOrEmpty("org-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Services) != 0 || len(snapshot.Domains) != 0 || snapshot.SettingsRevision != 0 {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	if _, ok := snapshot.Facets["silent_regressions"]; ok {
		t.Fatal("premium counter present")
	}
}

func TestWindowChangeInvalidatesOlderSnapshot(t *testing.T) {
	manager := servicehealth.NewManager(storage.NewMemory())
	old := servicehealth.SnapshotEnvelope{SnapshotID: "old", GeneratedAt: time.Now().UTC(), SettingsRevision: 0, WindowSeconds: 300, Services: []servicehealth.ServiceSnapshot{{OrgID: "org-a", Service: "api"}}, Capabilities: []servicehealth.Capability{{Family: "logs", Measures: map[string]core.MeasureAvailability{"activity": {State: core.HealthReady}}}}}
	if err := manager.SaveSnapshot("org-a", old); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.UpdateSettings("org-a", servicehealth.Settings{IntervalSeconds: 30, WindowSeconds: 60, Revision: 0}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := manager.SnapshotOrEmpty("org-a")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.SettingsRevision != 0 || snapshot.WindowSeconds != 300 || snapshot.PendingSettings == nil || snapshot.PendingSettings.Revision != 1 || snapshot.PendingSettings.WindowSeconds != 60 || len(snapshot.Services) != 1 || snapshot.Services[0].Availability["logs"].State != core.HealthStale || snapshot.Capabilities[0].Measures["activity"].ReasonCode != "settings_changed" {
		t.Fatalf("snapshot = %#v", snapshot)
	}
}

func TestCollectorNormalizesEmptyServiceBeforeSourceCoverage(t *testing.T) {
	for _, test := range []struct {
		name       string
		source     core.SourceHealthObservation
		wantState  core.HealthState
		wantReason string
	}{
		{name: "stale", source: core.SourceHealthObservation{Succeeded: true}, wantState: core.HealthStale, wantReason: "source_stale"},
		{name: "error", source: core.SourceHealthObservation{ErrorClass: "connection"}, wantState: core.HealthPartial, wantReason: "source_partial"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := storage.NewMemory()
			manager := servicehealth.NewManager(store)
			now := time.Date(2026, 9, 9, 12, 5, 0, 0, time.UTC)
			if err := manager.RecordLogHealth(context.Background(), core.LogHealthObservation{OrgID: "org-a", SourceID: "loki", PatternID: "p", ObservedAt: now.Add(-time.Minute), Frequency: 1}); err != nil {
				t.Fatal(err)
			}
			test.source.OrgID = "org-a"
			test.source.SourceID = "loki"
			test.source.AttemptedAt = now.Add(-10 * time.Minute)
			if err := manager.RecordSourceHealth(context.Background(), test.source); err != nil {
				t.Fatal(err)
			}
			collector := servicehealth.NewCollector(servicehealth.CollectorOptions{Manager: manager, Store: store, SourceIDs: []string{"loki"}, Now: func() time.Time { return now }})
			snapshot, err := collector.Collect(context.Background(), "org-a")
			if err != nil {
				t.Fatal(err)
			}
			if len(snapshot.Services) != 1 {
				t.Fatalf("snapshot = %#v", snapshot)
			}
			availability := snapshot.Services[0].Availability["logs"]
			if snapshot.Services[0].Service != "_unknown" || availability.State != test.wantState || availability.ReasonCode != test.wantReason {
				t.Fatalf("snapshot = %#v", snapshot)
			}
		})
	}
}

func TestSnapshotOrEmptyMarksExpiredSnapshotStale(t *testing.T) {
	manager := servicehealth.NewManager(storage.NewMemory())
	old := servicehealth.SnapshotEnvelope{
		SnapshotID: "old", GeneratedAt: time.Now().UTC().Add(-time.Hour), SettingsRevision: 0,
		Services:     []servicehealth.ServiceSnapshot{{OrgID: "org-a", Service: "api", Availability: map[string]core.MeasureAvailability{"logs": {State: core.HealthReady}, "internal": {State: core.HealthReady}}}},
		Capabilities: []servicehealth.Capability{{Family: "logs", Measures: map[string]core.MeasureAvailability{"activity": {State: core.HealthReady}}}},
	}
	if err := manager.SaveSnapshot("org-a", old); err != nil {
		t.Fatal(err)
	}
	snapshot, err := manager.SnapshotOrEmpty("org-a")
	if err != nil || snapshot.Services[0].Availability["logs"].State != core.HealthStale || snapshot.Services[0].Availability["internal"].ReasonCode != "snapshot_stale" {
		t.Fatalf("snapshot = %#v, err %v", snapshot, err)
	}
}

func TestPeerCollectorsUseDeterministicSnapshotID(t *testing.T) {
	store := storage.NewMemory()
	now := time.Date(2026, 9, 9, 12, 5, 45, 0, time.UTC)
	first := servicehealth.NewCollector(servicehealth.CollectorOptions{Manager: servicehealth.NewManager(store), Store: store, Now: func() time.Time { return now }})
	second := servicehealth.NewCollector(servicehealth.CollectorOptions{Manager: servicehealth.NewManager(store), Store: store, Now: func() time.Time { return now.Add(10 * time.Second) }})
	one, err := first.Collect(context.Background(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	two, err := second.Collect(context.Background(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	if one.SnapshotID != two.SnapshotID || !one.GeneratedAt.Equal(two.GeneratedAt) {
		t.Fatalf("peer snapshots differ: %#v %#v", one, two)
	}
}

// serviceCountStore answers the per-service count itself and refuses every
// read that returns incidents.
type serviceCountStore struct {
	storage.Provider
	storage.BlobCAS
	t      *testing.T
	counts map[string]int
	more   bool
	orgs   []string
	first  []string
}

func (store *serviceCountStore) CountOpenIncidentsByServiceContext(_ context.Context, orgID string, first []string, _ int) (map[string]int, bool, error) {
	store.orgs, store.first = append(store.orgs, orgID), first
	return store.counts, store.more, nil
}

func (store *serviceCountStore) ListIncidents(int) ([]*storage.IncidentRecord, error) {
	store.t.Error("service health listed incidents to count them")
	return nil, nil
}

func (store *serviceCountStore) ListIncidentsPage(string, int, int) ([]*storage.IncidentRecord, error) {
	return store.ListIncidents(0)
}

func collectServices(t *testing.T, store storage.Provider, now time.Time, names ...string) servicehealth.SnapshotEnvelope {
	t.Helper()
	collector := servicehealth.NewCollector(servicehealth.CollectorOptions{
		Manager: servicehealth.NewManager(store), Store: store, Now: func() time.Time { return now },
		Services: func() []servicehealth.ServiceMetadata {
			var services []servicehealth.ServiceMetadata
			for _, name := range names {
				services = append(services, servicehealth.ServiceMetadata{OrgID: "org-a", Name: name})
			}
			return services
		},
	})
	snapshot, err := collector.Collect(context.Background(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func activeIncidents(snapshot servicehealth.SnapshotEnvelope) map[string]string {
	shown := map[string]string{}
	for _, service := range snapshot.Services {
		shown[service.Service] = "unknown"
		if service.ActiveIncidents != nil {
			shown[service.Service] = fmt.Sprint(*service.ActiveIncidents)
		}
	}
	return shown
}

func TestIncidentCountsComeFromTheStoreWithoutReadingIncidents(t *testing.T) {
	now := time.Now().UTC()
	for _, test := range []struct {
		name string
		more bool
		want map[string]string
	}{
		{"every service counted", false, map[string]string{"api": "3", "idle": "0", "worker": "1"}},
		{"some services left out", true, map[string]string{"api": "3", "idle": "0", "worker": "1"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			memory := storage.NewMemory()
			store := &serviceCountStore{Provider: memory, BlobCAS: memory.(storage.BlobCAS), t: t, counts: map[string]int{"api": 3, "worker": 1}, more: test.more}
			snapshot := collectServices(t, store, now, "api", "idle")
			if got := activeIncidents(snapshot); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("active incidents = %v, want %v", got, test.want)
			}
			if snapshot.Coverage.Partial != test.more {
				t.Fatalf("partial = %v, want %v", snapshot.Coverage.Partial, test.more)
			}
			if !reflect.DeepEqual(store.orgs, []string{"org-a"}) {
				t.Fatalf("counted organizations %v, want org-a once", store.orgs)
			}
			if !reflect.DeepEqual(store.first, []string{"api", "idle"}) {
				t.Fatalf("asked for %v first, want the configured services", store.first)
			}
		})
	}
}

// Services that only incidents name never take the place of one that is
// configured, learned or measured, whatever their names and counts.
func TestIncidentOnlyServicesFillTheRemainingPlaces(t *testing.T) {
	store := storage.NewMemory()
	manager := servicehealth.NewManager(store)
	now := time.Now().UTC().Truncate(time.Minute)
	save := func(id, service string) {
		t.Helper()
		if err := store.SaveIncident(&storage.IncidentRecord{ID: id, OrgID: "org-a", Service: service, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	save("known", "z-configured")
	for index := 0; index <= servicehealth.MaxServicesPerSnapshot; index++ {
		name := fmt.Sprintf("incident-%03d", index)
		save(name, name)
		save(name+"-again", name)
	}
	save("busiest", "incident-499")
	if err := manager.RecordLogHealth(t.Context(), core.LogHealthObservation{OrgID: "org-a", SourceID: "loki", Service: "z-measured", PatternID: "p", ObservedAt: now.Add(-time.Minute), Frequency: 3}); err != nil {
		t.Fatal(err)
	}
	collector := servicehealth.NewCollector(servicehealth.CollectorOptions{
		Manager: manager, Store: store, Now: func() time.Time { return now },
		Services: func() []servicehealth.ServiceMetadata {
			return []servicehealth.ServiceMetadata{{OrgID: "org-a", Name: "z-configured"}, {OrgID: "org-a", Name: "z-idle"}}
		},
		Patterns: func() []servicehealth.PatternMetadata {
			return []servicehealth.PatternMetadata{{OrgID: "org-a", Service: "z-learned"}}
		},
	})
	snapshot, err := collector.Collect(t.Context(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	shown := activeIncidents(snapshot)
	if len(shown) != servicehealth.MaxServicesPerSnapshot || !snapshot.Coverage.Partial {
		t.Fatalf("services = %d partial = %v", len(shown), snapshot.Coverage.Partial)
	}
	for service, want := range map[string]string{"z-configured": "1", "z-idle": "0", "z-learned": "unknown", "z-measured": "unknown", "incident-499": "3", "incident-000": "2"} {
		if got, ok := shown[service]; !ok || got != want {
			t.Errorf("%s shows %q (listed %v), want %q", service, got, ok, want)
		}
	}
	for index, service := range snapshot.Services {
		if index > 0 && snapshot.Services[index-1].Service >= service.Service {
			t.Fatalf("services are not in name order at %s", service.Service)
		}
		wantState, checked := map[string]core.HealthState{"z-configured": core.HealthReady, "z-idle": core.HealthNoData, "z-learned": core.HealthReady, "z-measured": core.HealthNoData}[service.Service]
		if got := service.Availability["internal"]; checked && (got.State != wantState || got.ReasonCode == "join_truncated") {
			t.Errorf("%s internal data = %+v, want %s", service.Service, got, wantState)
		}
		if service.Service == "z-configured" && service.Severity != "degraded" {
			t.Errorf("the configured service with an open incident is %s", service.Severity)
		}
	}
}

// With more known services than places, a missing count proves nothing.
func TestMissingCountIsPartialWhenKnownServicesExceedThePlaces(t *testing.T) {
	memory := storage.NewMemory()
	store := &serviceCountStore{Provider: memory, BlobCAS: memory.(storage.BlobCAS), t: t, counts: map[string]int{"service-000": 1}, more: true}
	var names []string
	for index := 0; index <= servicehealth.MaxServicesPerSnapshot; index++ {
		names = append(names, fmt.Sprintf("service-%03d", index))
	}
	snapshot := collectServices(t, store, time.Now().UTC(), names...)
	if got := snapshot.Services[1]; got.ActiveIncidents != nil || got.Availability["internal"].ReasonCode != "join_truncated" {
		t.Fatalf("uncounted service = %+v", got)
	}
}

func TestIncidentCountsStayExactOverALongHistory(t *testing.T) {
	store := storage.NewMemory()
	now := time.Now().UTC()
	for index := 0; index <= 2000; index++ {
		if err := store.SaveIncident(&storage.IncidentRecord{ID: fmt.Sprintf("incident-%04d", index), OrgID: "org-a", Service: "api", Resolved: index%2 == 1, CreatedAt: now.Add(-time.Duration(index) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := collectServices(t, store, now, "api")
	if got := activeIncidents(snapshot)["api"]; got != "1001" || snapshot.Coverage.Partial {
		t.Fatalf("active incidents = %s partial=%v, want 1001 and a full count", got, snapshot.Coverage.Partial)
	}
}

type incidentReadFailureStore struct {
	storage.Provider
	storage.BlobCAS
}

func (store incidentReadFailureStore) ListIncidents(int) ([]*storage.IncidentRecord, error) {
	return nil, errors.New("incident read failed")
}

func TestIncidentReadFailureMarksCoveragePartial(t *testing.T) {
	memory := storage.NewMemory()
	store := incidentReadFailureStore{Provider: memory, BlobCAS: memory.(storage.BlobCAS)}
	collector := servicehealth.NewCollector(servicehealth.CollectorOptions{
		Manager: servicehealth.NewManager(store), Store: store,
		Services: func() []servicehealth.ServiceMetadata {
			return []servicehealth.ServiceMetadata{{OrgID: "org-a", Name: "api"}}
		},
		Patterns: func() []servicehealth.PatternMetadata {
			return []servicehealth.PatternMetadata{{OrgID: "org-a", Service: "api", LastSeen: time.Now().UTC()}}
		},
	})
	snapshot, err := collector.Collect(context.Background(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Coverage.Partial || snapshot.Services[0].Availability["internal"].State != core.HealthError || snapshot.Services[0].Availability["internal"].ReasonCode != "internal_read_failed" || snapshot.Services[0].AssessmentBasis != "Patterns + incidents" {
		t.Fatalf("snapshot = %#v", snapshot)
	}
}

// The state of the log source as a whole follows what was read for the period:
// it does not keep saying "collecting" once there is data.
func TestLogCapabilityFollowsTheSource(t *testing.T) {
	now := time.Date(2026, 9, 9, 12, 5, 0, 0, time.UTC)
	const window = time.Hour
	type read struct {
		source string
		ago    time.Duration
		failed bool
	}
	review := func(state core.HealthState, reason string) core.MeasureAvailability {
		return core.MeasureAvailability{State: state, ReasonCode: reason, ActionID: "review_log_source"}
	}
	for name, tc := range map[string]struct {
		sources []string
		reads   []read
		logs    bool
		want    core.MeasureAvailability
	}{
		"no source":                  {want: core.MeasureAvailability{State: core.HealthNotConfigured, ReasonCode: "source_not_configured", ActionID: "connect_log_source"}},
		"nothing read so far":        {sources: []string{"loki"}, want: core.MeasureAvailability{State: core.HealthCollecting, ReasonCode: "awaiting_first_collection"}},
		"data":                       {sources: []string{"loki"}, reads: []read{{source: "loki"}}, logs: true, want: core.MeasureAvailability{State: core.HealthReady}},
		"read, but no logs":          {sources: []string{"loki"}, reads: []read{{source: "loki"}}, want: core.MeasureAvailability{State: core.HealthNoData, ReasonCode: "no_observations_in_window"}},
		"failing":                    {sources: []string{"loki"}, reads: []read{{source: "loki", failed: true}}, want: review(core.HealthError, "source_error")},
		"not read for a long time":   {sources: []string{"loki"}, reads: []read{{source: "loki", ago: 2 * window}}, want: review(core.HealthStale, "source_stale")},
		"data, then failing":         {sources: []string{"loki"}, reads: []read{{source: "loki", ago: time.Minute}, {source: "loki", failed: true}}, logs: true, want: review(core.HealthPartial, "source_partial")},
		"data, other source failing": {sources: []string{"loki", "es"}, reads: []read{{source: "loki"}, {source: "es", failed: true}}, logs: true, want: review(core.HealthPartial, "source_partial")},
		"data, other source stopped": {sources: []string{"loki", "es"}, reads: []read{{source: "loki"}, {source: "es", ago: 2 * window}}, logs: true, want: review(core.HealthPartial, "source_partial")},
	} {
		t.Run(name, func(t *testing.T) {
			store := storage.NewMemory()
			manager := servicehealth.NewManager(store)
			if _, err := manager.UpdateSettings("org-a", servicehealth.Settings{IntervalSeconds: 60, WindowSeconds: int(window.Seconds())}); err != nil {
				t.Fatal(err)
			}
			if tc.logs {
				if err := manager.RecordLogHealth(t.Context(), core.LogHealthObservation{OrgID: "org-a", SourceID: "loki", Service: "api", PatternID: "p", ObservedAt: now.Add(-time.Minute), Frequency: 3}); err != nil {
					t.Fatal(err)
				}
			}
			for _, r := range tc.reads {
				observation := core.SourceHealthObservation{OrgID: "org-a", SourceID: r.source, AttemptedAt: now.Add(-r.ago), Succeeded: !r.failed}
				if r.failed {
					observation.ErrorClass = "connection"
				}
				if err := manager.RecordSourceHealth(t.Context(), observation); err != nil {
					t.Fatal(err)
				}
			}
			collector := servicehealth.NewCollector(servicehealth.CollectorOptions{Manager: manager, Store: store, SourceIDs: tc.sources, Now: func() time.Time { return now },
				Services: func() []servicehealth.ServiceMetadata {
					return []servicehealth.ServiceMetadata{{OrgID: "org-a", Name: "quiet"}}
				}})
			snapshot, err := collector.Collect(t.Context(), "org-a")
			if err != nil {
				t.Fatal(err)
			}
			for _, capability := range snapshot.Capabilities {
				if capability.Family != "logs" {
					continue
				}
				for _, measure := range []string{"activity", "patterns", "anomalies"} {
					if got := capability.Measures[measure]; got != tc.want {
						t.Errorf("%s = %+v, want %+v", measure, got, tc.want)
					}
				}
				return
			}
			t.Fatal("the snapshot has no log state")
		})
	}
}
