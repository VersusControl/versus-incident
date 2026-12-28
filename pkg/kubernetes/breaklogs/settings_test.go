package breaklogs

import (
	"encoding/json"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLinkedIngestionDefaultsAndOptionalZeroOverride(t *testing.T) {
	for kind, seconds := range map[string]int{"loki": 30, "elasticsearch": 60, "signoz": 60, "graylog": 60, "splunk": 120, "cloudwatchlogs": 120} {
		if got := (CaptureSettings{}).IngestionDelay(kind); got != time.Duration(seconds)*time.Second {
			t.Fatalf("%s delay=%s", kind, got)
		}
	}
	zero := 0
	if got := (CaptureSettings{IngestDelay: &zero}).IngestionDelay("splunk"); got != 0 {
		t.Fatal("explicit zero became default", got)
	}
	delay := 90
	provider := storage.NewMemory()
	key := SettingsKey("default", "cluster")
	if err := UpdateSettings(provider, key, func(state *SettingsState) error { state.Settings.BreakLogs.IngestDelay = &delay; return nil }); err != nil {
		t.Fatal(err)
	}
	state, err := LoadSettings(provider, key)
	if err != nil || state.Settings.BreakLogs.IngestionDelay("loki") != 90*time.Second {
		t.Fatal("override lost on reload", state, err)
	}
}

func TestSettingsCASDefaultsIsolationAndContention(t *testing.T) {
	provider := storage.NewMemory()
	key := SettingsKey("org", "cluster")
	initial, err := LoadSettings(provider, key)
	if err != nil || initial.Settings.BreakLogs.LinkedSource != "" || initial.Settings.Learning.Scope.Include == nil {
		t.Fatal("defaults", err)
	}
	var workers sync.WaitGroup
	for _, name := range []string{"one", "two", "three", "four"} {
		workers.Add(1)
		go func(name string) {
			defer workers.Done()
			if err := UpdateSettings(provider, key, func(state *SettingsState) error {
				if state.Health == nil {
					state.Health = map[string]Health{}
				}
				state.Health[name] = Health{State: "healthy", At: time.Now()}
				return nil
			}); err != nil {
				t.Error(err)
			}
		}(name)
	}
	workers.Wait()
	state, err := LoadSettings(provider, key)
	if err != nil || len(state.Health) != 4 {
		t.Fatal("lost update", err)
	}
	for _, other := range []string{SettingsKey("other", "cluster"), SettingsKey("org", "other")} {
		state, err := LoadSettings(provider, other)
		if err != nil || len(state.Health) != 0 {
			t.Fatal("scope leak", err)
		}
	}
}

func TestScopeAllowsFollowsTheSettingsPageMeaning(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		scope     Scope
		namespace string
		want      bool
	}{
		{"empty include reads every namespace", Scope{}, "shop", true},
		{"empty lists from storage read every namespace", Scope{Include: []string{}, Exclude: []string{}}, "shop", true},
		{"empty include still honours exclude", Scope{Exclude: []string{"kube-system"}}, "kube-system", false},
		{"empty include lets other namespaces through exclude", Scope{Exclude: []string{"kube-system"}}, "shop", true},
		{"include names the only namespaces", Scope{Include: []string{"shop"}}, "shop", true},
		{"include leaves other namespaces out", Scope{Include: []string{"shop"}}, "billing", false},
		{"exclude wins over include", Scope{Include: []string{"shop"}, Exclude: []string{"shop"}}, "shop", false},
		{"names match exactly", Scope{Include: []string{"shop"}}, "shop-staging", false},
		{"names are case sensitive", Scope{Include: []string{"shop"}}, "Shop", false},
		{"an empty namespace is never allowed", Scope{}, "", false},
		{"an empty namespace is never allowed by include", Scope{Include: []string{""}}, "", false},
	} {
		if got := test.scope.Allows(test.namespace); got != test.want {
			t.Errorf("%s: Allows(%q) = %v, want %v", test.name, test.namespace, got, test.want)
		}
	}
}

func TestLearningEventsSwitchRoundTrips(t *testing.T) {
	for _, want := range []Learning{
		{Events: true},
		{Events: true, Metrics: true},
		{Metrics: true},
		{Logs: true, Traces: true},
	} {
		provider := storage.NewMemory()
		key := SettingsKey("org", "cluster")
		if err := UpdateSettings(provider, key, func(state *SettingsState) error {
			state.Settings.Learning.Logs, state.Settings.Learning.Events = want.Logs, want.Events
			state.Settings.Learning.Metrics, state.Settings.Learning.Traces = want.Metrics, want.Traces
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		state, err := LoadSettings(provider, key)
		got := state.Settings.Learning
		if err != nil || got.Logs != want.Logs || got.Events != want.Events || got.Metrics != want.Metrics || got.Traces != want.Traces {
			t.Fatalf("stored %+v read back %+v err=%v", want, got, err)
		}
		// A later update sees the stored switches, an events value that
		// differs from metrics included.
		if err := UpdateSettings(provider, key, func(state *SettingsState) error {
			if state.Settings.Learning.Events != want.Events || state.Settings.Learning.Metrics != want.Metrics {
				t.Errorf("update of %+v saw %+v", want, state.Settings.Learning)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStoredLearningWithoutEventsReadsItsMetricsValue(t *testing.T) {
	for record, want := range map[string]bool{
		`{"settings":{"learning":{"logs":true,"metrics":true,"traces":false,"scope":{"include":[],"exclude":[]}}}}`: true,
		`{"settings":{"learning":{"logs":true,"metrics":false,"traces":true,"scope":{"include":[],"exclude":[]}}}}`: false,
		`{"settings":{"learning":{"events":false,"metrics":true,"scope":{"include":[],"exclude":[]}}}}`:             false,
		`{"settings":{"learning":{"events":true,"metrics":false,"scope":{"include":[],"exclude":[]}}}}`:             true,
		`{"settings":{"break_logs":{"linked_source":""}}}`:                                                          false,
	} {
		provider := storage.NewMemory()
		key := SettingsKey("org", "cluster")
		if err := provider.WriteBlob(key, []byte(record)); err != nil {
			t.Fatal(err)
		}
		state, err := LoadSettings(provider, key)
		if err != nil || state.Settings.Learning.Events != want {
			t.Fatalf("record %s read events=%t err=%v, want %t", record, state.Settings.Learning.Events, err, want)
		}
		// The next save sees the same value and writes the field.
		if err := UpdateSettings(provider, key, func(state *SettingsState) error {
			if state.Settings.Learning.Events != want {
				t.Errorf("record %s: update saw events=%t, want %t", record, state.Settings.Learning.Events, want)
			}
			state.Settings.Learning.Logs = !state.Settings.Learning.Logs
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		encoded, err := provider.ReadBlob(key)
		if err != nil {
			t.Fatal(err)
		}
		var saved struct {
			Settings struct {
				Learning map[string]json.RawMessage `json:"learning"`
			} `json:"settings"`
		}
		if err := json.Unmarshal(encoded, &saved); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(saved.Settings.Learning["events"])); got != map[bool]string{true: "true", false: "false"}[want] {
			t.Fatalf("record %s: the next save wrote events=%q, want %t", record, got, want)
		}
	}
}
