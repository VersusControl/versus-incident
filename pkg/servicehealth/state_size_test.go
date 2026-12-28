package servicehealth_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/servicehealth"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// sizingStore keeps the size of the largest state write.
type sizingStore struct {
	storage.Provider
	largest, last, writes int
}

func (store *sizingStore) CompareAndSwapBlob(key string, expected, replacement []byte) (bool, error) {
	if strings.Contains(key, "/state/") {
		store.last, store.writes = len(replacement), store.writes+1
		store.largest = max(store.largest, store.last)
	}
	return store.Provider.(storage.BlobCAS).CompareAndSwapBlob(key, expected, replacement)
}

// busyMinute records one minute of logs: every service sees the same number of
// patterns, each three times, and one of them spikes.
func busyMinute(t testing.TB, manager *servicehealth.Manager, services, patterns int, minute time.Time) {
	t.Helper()
	for service := range services {
		for pattern := range patterns {
			class := "known"
			if pattern == 0 {
				class = "spike"
			}
			if err := manager.RecordLogHealth(t.Context(), core.LogHealthObservation{
				OrgID: "org-a", SourceID: "loki:prod", Service: fmt.Sprintf("service-%04d", service), PatternID: fmt.Sprintf("%d/%d", service, pattern),
				ObservedAt: minute.Add(30 * time.Second), Frequency: 3, StrongestSeverity: "info", LifecycleClassified: true, LifecycleClass: class,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := manager.RecordSourceHealth(t.Context(), core.SourceHealthObservation{OrgID: "org-a", SourceID: "loki:prod", AttemptedAt: minute.Add(30 * time.Second), Succeeded: true}); err != nil {
		t.Fatal(err)
	}
}

// A busy installation fills the stored state. Old minutes nobody looks at go
// first, so the period shown stays whole, and no collection fails.
func TestBusyStateKeepsThePeriodShownWhole(t *testing.T) {
	const services, patterns, window = 1000, 5, 5
	store := &sizingStore{Provider: storage.NewMemory()}
	manager := servicehealth.NewManager(store)
	start := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	for minute := range 30 {
		at := start.Add(time.Duration(minute) * time.Minute)
		busyMinute(t, manager, services, patterns, at)
		rows, _, err := manager.QueryWindow("org-a", at.Add(time.Minute), window*time.Minute)
		if err != nil {
			t.Fatalf("minute %d: %v", minute, err)
		}
		if len(rows) != services {
			t.Fatalf("minute %d: %d services", minute, len(rows))
		}
		for _, row := range rows {
			if want := int64(min(minute+1, window) * patterns * 3); row.MatchedLogs != want || row.UniquePatterns != patterns || row.SpikingPatterns != 1 || row.Truncated {
				t.Fatalf("minute %d: %+v, want %d logs of %d patterns, whole", minute, row, want, patterns)
			}
		}
	}
	if store.largest > servicehealth.MaxStateBytes || store.largest < servicehealth.MaxStateBytes/2 {
		t.Errorf("largest state is %d bytes, want it near the limit of %d and not over it", store.largest, servicehealth.MaxStateBytes)
	}
	// The minutes that went are missed when the period is made longer.
	end := start.Add(30 * time.Minute)
	rows, _, err := manager.QueryWindow("org-a", end, 30*time.Minute)
	if err != nil || len(rows) != services {
		t.Fatalf("longer period: %d services, %v", len(rows), err)
	}
	for _, row := range rows {
		if !row.Truncated || row.PartialReason != "older_logs_dropped" || row.MatchedLogs < window*patterns*3 || row.MatchedLogs >= 30*patterns*3 {
			t.Fatalf("longer period: %+v, want it marked as partial", row)
		}
	}
}

// When the period shown does not fit by itself, the names of old patterns go
// before the counts, then the oldest minutes, always marked as partial.
func TestStateOfALongPeriodIsTrimmedAndMarked(t *testing.T) {
	const services, minutes = 400, 60
	for _, tc := range []struct {
		name     string
		patterns int
	}{{"many patterns", 40}, {"some patterns", 4}} {
		t.Run(tc.name, func(t *testing.T) {
			store := &sizingStore{Provider: storage.NewMemory()}
			manager := servicehealth.NewManager(store)
			start := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
			var rows []servicehealth.WindowAggregate
			for minute := range minutes {
				at := start.Add(time.Duration(minute) * time.Minute)
				busyMinute(t, manager, services, tc.patterns, at)
				if minute%10 != 9 {
					continue
				}
				var err error
				if rows, _, err = manager.QueryWindow("org-a", at.Add(time.Minute), time.Hour); err != nil {
					t.Fatalf("minute %d: %v", minute, err)
				}
				if store.last > servicehealth.MaxStateBytes {
					t.Fatalf("minute %d: %d bytes", minute, store.last)
				}
			}
			if len(rows) != services {
				t.Fatalf("%d services, want %d", len(rows), services)
			}
			for _, row := range rows {
				if !row.Truncated || row.SpikingPatterns != 1 || row.MatchedLogs < int64(10*tc.patterns*3) || row.LatestObservation.Before(start.Add((minutes-1)*time.Minute)) {
					t.Fatalf("%+v, want recent logs, the spike, and a mark", row)
				}
			}
		})
	}
}

// A service whose logs were dropped is not shown as one that was quiet.
func TestServiceWithDroppedLogsIsNotCalledQuiet(t *testing.T) {
	store := storage.NewMemory()
	manager := servicehealth.NewManager(store)
	now := time.Date(2026, 9, 9, 13, 0, 0, 0, time.UTC)
	if _, err := manager.UpdateSettings("org-a", servicehealth.Settings{IntervalSeconds: 60, WindowSeconds: 3600}); err != nil {
		t.Fatal(err)
	}
	if err := manager.RecordLogHealth(t.Context(), core.LogHealthObservation{OrgID: "org-a", SourceID: "loki:prod", Service: "early", PatternID: "p", ObservedAt: now.Add(-59 * time.Minute), Frequency: 3}); err != nil {
		t.Fatal(err)
	}
	for minute := range 58 {
		busyMinute(t, manager, 400, 4, now.Add(time.Duration(minute-58)*time.Minute))
	}
	collector := servicehealth.NewCollector(servicehealth.CollectorOptions{Manager: manager, Store: store, SourceIDs: []string{"loki:prod"}, Now: func() time.Time { return now },
		Services: func() []servicehealth.ServiceMetadata {
			return []servicehealth.ServiceMetadata{{OrgID: "org-a", Name: "early"}}
		}})
	snapshot, err := collector.Collect(t.Context(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, service := range snapshot.Services {
		if service.Service == "early" {
			if got := service.Availability["logs"]; got.State != core.HealthPartial || got.ReasonCode != "older_logs_dropped" {
				t.Errorf("logs = %+v, want partial", got)
			}
		}
	}
	if !snapshot.Coverage.Partial {
		t.Error("the snapshot does not say that it is partial")
	}
}

// One minute that is too large by itself still does not stop the collection.
func TestOneMinuteTooLargeForTheState(t *testing.T) {
	const services = 30000
	manager := servicehealth.NewManager(storage.NewMemory())
	start := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	for service := range services {
		if err := manager.RecordLogHealth(t.Context(), core.LogHealthObservation{OrgID: "org-a", SourceID: "loki:prod", Service: fmt.Sprintf("service-%04d", service), PatternID: "p", ObservedAt: start, Frequency: 3}); err != nil {
			t.Fatal(err)
		}
	}
	// The one with the most logs and one with few logs, but with errors.
	for _, important := range []core.LogHealthObservation{
		{Service: "service-0000", Frequency: 1000},
		{Service: "a-failing", Frequency: 1, StrongestSeverity: "error"},
	} {
		important.OrgID, important.SourceID, important.PatternID, important.ObservedAt = "org-a", "loki:prod", "p", start
		if err := manager.RecordLogHealth(t.Context(), important); err != nil {
			t.Fatal(err)
		}
	}
	rows, _, err := manager.QueryWindow("org-a", start.Add(time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	important := 0
	for _, row := range rows {
		if row.Service == "service-0000" || row.Service == "a-failing" {
			important++
		}
		if !row.Truncated {
			t.Fatalf("%+v is not marked as partial", row)
		}
	}
	if len(rows) < services/5 || len(rows) >= services || important != 2 {
		t.Errorf("%d services kept, %d of the 2 important ones", len(rows), important)
	}
}

// A failure does not erase when the source was last read, whether it comes
// before or after a collection, or while the storage was away.
func TestLastSuccessSurvivesAFailure(t *testing.T) {
	now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	for _, name := range []string{"before a collection", "after a collection", "storage away"} {
		t.Run(name, func(t *testing.T) {
			store := &failOnceCASStore{Provider: storage.NewMemory()}
			manager := servicehealth.NewManager(store)
			read := func(at time.Time, class string) {
				t.Helper()
				if err := manager.RecordSourceHealth(t.Context(), core.SourceHealthObservation{OrgID: "org-a", SourceID: "loki", AttemptedAt: at, Succeeded: class == "", ErrorClass: class}); err != nil {
					t.Fatal(err)
				}
			}
			read(now, "")
			switch name {
			case "after a collection":
				if _, _, err := manager.QueryWindow("org-a", now.Add(time.Minute), 5*time.Minute); err != nil {
					t.Fatal(err)
				}
			case "storage away":
				store.fail = true
				store.beforeFail = func() { read(now.Add(time.Minute), "timeout") }
				if _, _, err := manager.QueryWindow("org-a", now.Add(time.Minute), 5*time.Minute); err == nil {
					t.Fatal("the write did not fail")
				}
			}
			if name != "storage away" {
				read(now.Add(time.Minute), "timeout")
			}
			_, sources, err := manager.QueryWindow("org-a", now.Add(2*time.Minute), 5*time.Minute)
			if err != nil || len(sources) != 1 {
				t.Fatalf("sources %+v, err %v", sources, err)
			}
			if got := sources[0]; !got.LatestSuccess.Equal(now) || !got.LatestAttempt.Equal(now.Add(time.Minute)) || got.ErrorClass != "timeout" {
				t.Errorf("source = %+v, want the success of %v and the later failure", got, now)
			}
		})
	}
}
