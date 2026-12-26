package agent

import (
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/core"
)

// TestDeterministicFinding_FieldPopulation asserts the builder fills every
// detect-mode field with deterministic, honest content: an "Anomaly:" title
// carrying the service, the "anomaly" category, the heuristic marker in the
// Summary, the pattern id for traceability, and at least one suggestion.
func TestDeterministicFinding_FieldPopulation(t *testing.T) {
	result := core.AgentResult{
		Verdict:   core.VerdictSpike,
		PatternID: "pid-1",
		Template:  "connection refused to <*>",
		Frequency: 12,
		Baseline:  38.4,
		SampleSignals: []core.Signal{
			{Message: "connection refused to db-01", Source: "loki:prod"},
		},
	}

	f := deterministicFinding(result, core.VerdictSpike, "checkout", 12.4, 3.1, "")
	if f == nil {
		t.Fatal("builder returned nil")
	}
	if !strings.HasPrefix(f.Title, "Spike in ") {
		t.Fatalf("title should start with Spike in, got %q", f.Title)
	}
	if !strings.Contains(f.Title, "checkout") {
		t.Fatalf("title should carry the service, got %q", f.Title)
	}
	if f.Category != "anomaly" {
		t.Fatalf("category = %q, want anomaly", f.Category)
	}
	if !strings.Contains(f.Summary, heuristicMarker) {
		t.Fatalf("summary missing heuristic marker: %q", f.Summary)
	}
	if len(f.SampleIDs) != 1 || f.SampleIDs[0] != "pid-1" {
		t.Fatalf("sample ids = %v, want [pid-1]", f.SampleIDs)
	}
	if len(f.Suggestions) == 0 {
		t.Fatal("expected at least one deterministic suggestion")
	}
}

// TestDeterministicFinding_SeverityFromSigma covers the sigma→severity mapping,
// including the baselineStd<=0 unknown-dispersion guard collapsing to medium.
// The score is already a z-score, so its magnitude is the sigma.
func TestDeterministicFinding_SeverityFromSigma(t *testing.T) {
	cases := []struct {
		name        string
		score       float64
		baselineStd float64
		want        string
	}{
		{"critical at 5 sigma", 5, 1, "critical"},
		{"critical above 5 sigma", 12, 2, "critical"}, // 6σ
		{"high at 3 sigma", 3, 1, "high"},
		{"high between 3 and 5", 4.5, 1, "high"},
		{"medium below 3 sigma", 2, 1, "medium"},
		{"unknown dispersion is medium", 100, 0, "medium"},
		{"negative dispersion is medium", 100, -1, "medium"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := deterministicFinding(core.AgentResult{}, core.VerdictSpike, "svc", tc.score, tc.baselineStd, "")
			if f.Severity != tc.want {
				t.Fatalf("severity = %q, want %q (score=%v std=%v)", f.Severity, tc.want, tc.score, tc.baselineStd)
			}
		})
	}
}

// TestDeterministicFinding_RuleSeverityFloorWins proves an operator-declared
// RuleSeverity is honoured as a floor even when the sigma-derived severity is
// lower. A weak deviation (medium) with a critical rule floor emits critical.
func TestDeterministicFinding_RuleSeverityFloorWins(t *testing.T) {
	result := core.AgentResult{RuleSeverity: "critical"}
	// score/std = 1σ → sigma severity would be medium; the floor must win.
	f := deterministicFinding(result, core.VerdictSpike, "svc", 1, 1, "")
	if f.Severity != "critical" {
		t.Fatalf("severity = %q, want critical (rule floor wins)", f.Severity)
	}
}

// TestDeterministicFinding_RedactedSamplesOnly proves the builder never leaks
// unredacted content: it reads Signal.Message (already redacted upstream) and
// never Signal.Raw. A signal whose Raw differs from Message must surface only
// the Message text in the Summary.
func TestDeterministicFinding_RedactedSamplesOnly(t *testing.T) {
	result := core.AgentResult{
		PatternID: "pid-x",
		SampleSignals: []core.Signal{
			{
				Message: "login failed for user <redacted>",
				Raw:     map[string]interface{}{"msg": "login failed for user alice@example.com"},
			},
		},
	}
	f := deterministicFinding(result, core.VerdictUnknown, "auth", 0, 0, "")

	if !strings.Contains(f.Summary, "user <redacted>") {
		t.Fatalf("summary should carry the redacted message, got %q", f.Summary)
	}
	if strings.Contains(f.Summary, "alice@example.com") {
		t.Fatalf("summary leaked raw (unredacted) content: %q", f.Summary)
	}
}

// Nobody rated a text written without AI, so it has no confidence, however far
// the value is from its baseline.
func TestDeterministicFinding_HasNoConfidence(t *testing.T) {
	for _, tc := range []struct{ score, baselineStd float64 }{{0, 0}, {5, 0}, {2, 1}, {1000, 1}} {
		if f := deterministicFinding(core.AgentResult{}, core.VerdictSpike, "svc", tc.score, tc.baselineStd, ""); f.Confidence != 0 {
			t.Errorf("score %v, spread %v: confidence %v, want none", tc.score, tc.baselineStd, f.Confidence)
		}
	}
}

// The title says what happened, where and to what, in words: a learned spread
// does not put its numbers there, and a long message is cut after a word.
func TestDeterministicFinding_TitleForms(t *testing.T) {
	metric := func(name string) []core.Signal {
		return []core.Signal{{Message: name, Fields: map[string]interface{}{core.FieldSignal: name}}}
	}
	words := strings.Repeat("payment processor did not answer ", 8)
	for _, tc := range []struct {
		name       string
		result     core.AgentResult
		verdict    core.AgentVerdict
		score, std float64
		want       string
	}{
		{"known log", core.AgentResult{SignalKind: "logs", Template: "refused by  <*>\n", Frequency: 7, Baseline: 2}, core.VerdictSpike, 15, 0.3, "Spike in checkout: refused by <*>"},
		{"known log without a spread", core.AgentResult{Template: "refused", Frequency: 7}, core.VerdictSpike, 15, 0, "Spike in checkout: refused"},
		{"new log", core.AgentResult{SignalKind: "logs", Template: "refused", Frequency: 7}, core.VerdictUnknown, 0, 0, "New log message in checkout: refused"},
		{"new log with a spread", core.AgentResult{Template: "refused", Frequency: 7}, core.VerdictUnknown, 0, 0.3, "New log message in checkout: refused"},
		{"new metric", core.AgentResult{SignalKind: "metrics", SampleSignals: metric("queue_depth")}, core.VerdictUnknown, 0, 0, "New signal in checkout: queue_depth"},
		{"metric above", core.AgentResult{SignalKind: "metrics", Baseline: 0.004, SampleSignals: metric("error_rate")}, core.VerdictSpike, 354, 0.001, "Spike in checkout: error_rate"},
		{"metric below", core.AgentResult{SignalKind: "metrics", Baseline: 2048, SampleSignals: metric("network_in")}, core.VerdictSpike, -4.5, 100, "Drop in checkout: network_in"},
		{"trace", core.AgentResult{SignalKind: "traces", Baseline: 142, SampleSignals: metric("latency_p99")}, core.VerdictSpike, 82, 6, "Spike in checkout: latency_p99"},
		{"long message", core.AgentResult{Template: words}, core.VerdictSpike, 5, 1,
			"Spike in checkout: payment processor did not answer payment processor did not answer payment processor did not answer payment processor did…"},
		{"cut right after a word", core.AgentResult{Template: strings.Repeat("a", 59) + " " + strings.Repeat("b", 60) + " c"}, core.VerdictSpike, 5, 1,
			"Spike in checkout: " + strings.Repeat("a", 59) + " " + strings.Repeat("b", 60) + "…"},
		{"long word", core.AgentResult{Template: "x " + strings.Repeat("é", 100)}, core.VerdictSpike, 5, 1, "Spike in checkout: x " + strings.Repeat("é", 59) + "…"},
	} {
		if f := deterministicFinding(tc.result, tc.verdict, "checkout", tc.score, tc.std, ""); f.Title != tc.want {
			t.Errorf("%s: title %q, want %q", tc.name, f.Title, tc.want)
		}
	}
}

// TestDeterministicFinding_ServiceFallback proves an empty service falls back to
// the sample signal's Source, then the pattern id.
func TestDeterministicFinding_ServiceFallback(t *testing.T) {
	fromSource := deterministicFinding(
		core.AgentResult{SampleSignals: []core.Signal{{Source: "loki:prod", Message: "x"}}},
		core.VerdictUnknown, "", 0, 0, "",
	)
	if !strings.Contains(fromSource.Title, "loki:prod") {
		t.Fatalf("title should fall back to source, got %q", fromSource.Title)
	}

	fromPattern := deterministicFinding(
		core.AgentResult{PatternID: "pid-only"},
		core.VerdictUnknown, "", 0, 0, "",
	)
	if !strings.Contains(fromPattern.Title, "pid-only") {
		t.Fatalf("title should fall back to pattern id, got %q", fromPattern.Title)
	}
}
