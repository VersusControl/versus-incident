package kubernetes

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
)

// writeStoredSettings stores a raw settings record, the way a record written
// by an earlier version sits in storage, and returns it.
func writeStoredSettings(t *testing.T, service *Service, record string) []byte {
	t.Helper()
	provider, key := service.logSettingsStore()
	if err := provider.WriteBlob(key, []byte(record)); err != nil {
		t.Fatal(err)
	}
	return []byte(record)
}

func readStoredSettings(t *testing.T, service *Service) []byte {
	t.Helper()
	provider, key := service.logSettingsStore()
	encoded, err := provider.ReadBlob(key)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// A record stored before Events had its own switch, with metrics on, in a
// cluster that no longer serves the Metrics API: the settings read Events as
// on, and turning Metrics off keeps Events on. The save reports only the
// Metrics change, because Events had that value already.
func TestOldRecordWithMetricsOnKeepsEventsWhenMetricsIsTurnedOffWithoutTheMetricsAPI(t *testing.T) {
	service, with := metricsToggleService(t)
	notServed := with(metricsNotServedDiscovery())
	writeStoredSettings(t, service, `{"settings":{"learning":{"logs":true,"metrics":true,"traces":false,"scope":{"include":[],"exclude":[]}}}}`)

	value, err := service.AgentSettings(notServed)
	if err != nil || !value.Learning.Events || !value.Learning.Metrics {
		t.Fatalf("an old record with metrics on read %+v err=%v, want events and metrics on", value.Learning, err)
	}
	// The page sends back what it showed, with Metrics turned off.
	changes, err := service.SaveAgentSettingsChanges(notServed, breaklogs.Settings{Learning: breaklogs.Learning{Logs: true, Events: true}})
	if err != nil {
		t.Fatalf("turning metrics off answered %v", err)
	}
	if !slices.Equal(changes, []string{"learning.metrics:true->false"}) {
		t.Fatalf("changes = %v, want only the metrics change: events was already on", changes)
	}
	if stored := storedLearning(t, service); !stored.Events || stored.Metrics || !stored.Logs {
		t.Fatalf("stored %+v, want events and logs on, metrics off", stored)
	}
	// Metrics cannot come back on while the API is not served; Events stays.
	if err := service.SaveAgentSettings(notServed, breaklogs.Settings{Learning: breaklogs.Learning{Logs: true, Events: true, Metrics: true}}); !errors.Is(err, ErrMetricsNotServed) {
		t.Fatalf("turning metrics back on answered %v, want ErrMetricsNotServed", err)
	}
	if stored := storedLearning(t, service); !stored.Events || stored.Metrics {
		t.Fatalf("after the refusal stored %+v, want events on and metrics off", stored)
	}
}

// The same old record kept with Metrics on through an unrelated save: the
// save is allowed, because Metrics is already on, and Events is not reported
// as changed.
func TestOldRecordWithMetricsOnSavesAnotherSettingWithoutTheMetricsAPI(t *testing.T) {
	service, with := metricsToggleService(t)
	notServed := with(metricsNotServedDiscovery())
	writeStoredSettings(t, service, `{"settings":{"learning":{"logs":false,"metrics":true,"scope":{"include":[],"exclude":[]}}}}`)
	changes, err := service.SaveAgentSettingsChanges(notServed, breaklogs.Settings{Learning: breaklogs.Learning{Logs: true, Events: true, Metrics: true}})
	if err != nil || !slices.Equal(changes, []string{"learning.logs:false->true"}) {
		t.Fatalf("an unrelated save answered changes=%v err=%v, want only the logs change", changes, err)
	}
	if stored := storedLearning(t, service); !stored.Events || !stored.Metrics || !stored.Logs {
		t.Fatalf("stored %+v, want every switch the save sent", stored)
	}
}

// A record stored before Events had its own switch, with metrics off: a save
// that would turn Metrics and Events on is refused without the Metrics API,
// and the stored record is left exactly as it was, so Events still reads as
// off.
func TestRefusedSaveLeavesAnOldRecordWithoutEventsUntouched(t *testing.T) {
	service, with := metricsToggleService(t)
	notServed := with(metricsNotServedDiscovery())
	before := writeStoredSettings(t, service, `{"settings":{"learning":{"logs":true,"metrics":false,"scope":{"include":[],"exclude":[]}}}}`)
	changes, err := service.SaveAgentSettingsChanges(notServed, breaklogs.Settings{Learning: breaklogs.Learning{Logs: true, Events: true, Metrics: true}})
	if !errors.Is(err, ErrMetricsNotServed) || len(changes) != 0 {
		t.Fatalf("turning metrics on answered changes=%v err=%v, want ErrMetricsNotServed", changes, err)
	}
	if after := readStoredSettings(t, service); !bytes.Equal(after, before) {
		t.Fatalf("a refused save rewrote the record:\n%s\nwant\n%s", after, before)
	}
	if stored := storedLearning(t, service); stored.Events || stored.Metrics {
		t.Fatalf("after the refusal the record reads %+v, want events and metrics off", stored)
	}
}

// A refused save that would also change Events leaves the stored Events
// value as it was, whichever way the save would have moved it.
func TestRefusedSaveLeavesTheEventsValueUntouched(t *testing.T) {
	for _, stored := range []bool{true, false} {
		service, with := metricsToggleService(t)
		notServed := with(metricsNotServedDiscovery())
		if err := service.SaveAgentSettings(notServed, breaklogs.Settings{Learning: breaklogs.Learning{Logs: true, Events: stored}}); err != nil {
			t.Fatal(err)
		}
		before := readStoredSettings(t, service)
		err := service.SaveAgentSettings(notServed, breaklogs.Settings{Learning: breaklogs.Learning{Events: !stored, Metrics: true}})
		if !errors.Is(err, ErrMetricsNotServed) {
			t.Fatalf("events %t: turning metrics on answered %v, want ErrMetricsNotServed", stored, err)
		}
		if got := storedLearning(t, service); got.Events != stored || got.Metrics || !got.Logs {
			t.Fatalf("events %t: after the refusal stored %+v, want the switches as they were", stored, got)
		}
		if after := readStoredSettings(t, service); !bytes.Equal(after, before) {
			t.Fatalf("events %t: a refused save rewrote the record", stored)
		}
	}
}
