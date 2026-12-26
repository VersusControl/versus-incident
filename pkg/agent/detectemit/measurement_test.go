package detectemit

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/core"
)

func measuredSample(signal, unit string) []core.Signal {
	fields := map[string]interface{}{core.FieldSignal: signal}
	if unit != "" {
		fields[core.FieldUnit] = unit
	}
	return []core.Signal{{Message: signal, Fields: fields}}
}

// A metric or trace is written in the unit Agent Learning shows, with its
// usual level and how far off it is.
func TestMeasurementText(t *testing.T) {
	for _, tc := range []struct {
		kind, signal, unit string
		value, usual       float64
		checks             int
		want               string
	}{
		{"metrics", "error_rate", "", 0.12, 0.0042, 3, "Measured error_rate at 12%, usually 0.42% (29 times as high), in 3 checks in a row."},
		{"metrics", "error_rate", "", 0.12, 0.1, 1, "Measured error_rate at 12%, usually 10% (2 percentage points higher), in the last check."},
		{"metrics", "cpu", "Percent", 5, 40, 2, "Measured cpu at 5%, usually 40% (35 percentage points lower), in 2 checks in a row."},
		{"metrics", "latency_p99", "", 0.9, 0.25, 1, "Measured latency_p99 at 900 ms, usually 250 ms (3.6 times as high), in the last check."},
		{"traces", "latency_p99", "", 1540, 141.96, 3, "Measured latency_p99 at 1,540 ms, usually 142 ms (11 times as high), in 3 checks in a row."},
		{"traces", "request_rate", "", 3, 12, 3, "Measured request_rate at 3 requests a second, usually 12 requests a second (75% lower), in 3 checks in a row."},
		{"metrics", "network_in", "Bytes/Second", 1598, 2048, 3, "Measured network_in at 1,598 Bytes/Second, usually 2,048 Bytes/Second (22% lower), in 3 checks in a row."},
		{"metrics", "saturation_cpu", "", 0.7, 0.5, 3, "Measured saturation_cpu at 0.7, usually 0.5 (40% higher), in 3 checks in a row."},
		{"metrics", "error_rate", "", 0.02, 0, 3, "Measured error_rate at 2%, usually 0%, in 3 checks in a row."},
		{"metrics", "queue_depth", "", 1.5e6, 12, 3, "Measured queue_depth at 1,500,000, usually 12 (more than 1,000 times as high), in 3 checks in a row."},
		{"metrics", "clock_offset", "", 0.5, -2, 3, "Measured clock_offset at 0.5, usually -2, in 3 checks in a row."},
		{"metrics", "temperature", "", -4, 20, 3, "Measured temperature at -4, usually 20, in 3 checks in a row."},
		{"metrics", "pressure", "", 1000.4, 1000.2, 3, "Measured pressure at 1,000.4, usually 1,000.2, in 3 checks in a row."},
		{"traces", "request_rate", "", 1, 0.4, 3, "Measured request_rate at 1 request a second, usually 0.4 requests a second (2.5 times as high), in 3 checks in a row."},
		{"metrics", "cpu", "Percent", 41, 40, 2, "Measured cpu at 41%, usually 40% (1 percentage point higher), in 2 checks in a row."},
		{"metrics", "cpu", "Percent", 40, 40, 2, "Measured cpu at 40%, usually 40%, in 2 checks in a row."},
		{"metrics", "drift", "", 1e-20, 1e-23, 3, "Measured drift at almost 0, usually almost 0 (1,000 times as high), in 3 checks in a row."},
		{"metrics", "drift", "", 5, 1e-20, 3, "Measured drift at 5, usually almost 0 (more than 1,000 times as high), in 3 checks in a row."},
		{"metrics", "error_count", "", 12, 3, 3, "Measured error_count at 12, usually 3 (4 times as high), in 3 checks in a row."},
		{"metrics", "error_count", "", 1, 0.5, 3, "Measured error_count at 1, usually 0.5 (2 times as high), in 3 checks in a row."},
		{"metrics", "http_errors_total", "", 0.5, 0, 3, "Measured http_errors_total at 0.5, usually 0, in 3 checks in a row."},
		{"metrics", "account_error_rate", "", 0.12, 0.06, 3, "Measured account_error_rate at 12%, usually 6% (2 times as high), in 3 checks in a row."},
		{"metrics", "errors_per_second", "", 0.5, 0.1, 3, "Measured errors_per_second at 0.5, usually 0.1 (5 times as high), in 3 checks in a row."},
		{"metrics", "errors_per_request", "", 0.5, 0.1, 3, "Measured errors_per_request at 50%, usually 10% (5 times as high), in 3 checks in a row."},
		{"metrics", "HTTPErrorCount", "", 0.5, 0.1, 3, "Measured HTTPErrorCount at 0.5, usually 0.1 (5 times as high), in 3 checks in a row."},
		{"metrics", "errors", "", 12, 0.5, 3, "Measured errors at 12, usually 0.5 (24 times as high), in 3 checks in a row."},
		{"metrics", "errors", "", 0.5, 12, 3, "Measured errors at 0.5, usually 12 (96% lower), in 3 checks in a row."},
		{"metrics", "error_rate", "", 1, 0.5, 3, "Measured error_rate at 100%, usually 50% (2 times as high), in 3 checks in a row."},
		{"metrics", "error_rate", "", math.NaN(), 0.5, 3, "Measured error_rate at an unknown value, usually 50%, in 3 checks in a row."},
		{"metrics", "error_rate", "", 0.5, math.NaN(), 3, "Measured error_rate at 50%, usually an unknown value, in 3 checks in a row."},
		{"traces", "latency_p99", "", math.Inf(1), 12, 3, "Measured latency_p99 at an endlessly high value, usually 12 ms, in 3 checks in a row."},
		{"metrics", "drift", "", math.Inf(-1), math.Inf(1), 3, "Measured drift at an endlessly low value, usually an endlessly high value, in 3 checks in a row."},
	} {
		got := MeasurementText(tc.kind, tc.signal, measuredSample(tc.signal, tc.unit), tc.value, tc.usual, tc.checks)
		if got != tc.want {
			t.Errorf("%s %s:\n got %q\nwant %q", tc.kind, tc.signal, got, tc.want)
		}
	}
}

// Two values that never read differently still end the search for digits.
func TestNumbersEnds(t *testing.T) {
	for _, tc := range [][2]float64{{math.NaN(), math.NaN()}, {math.NaN(), 1}, {1, 1 + 1e-15}, {1e-20, 1e-21}} {
		if a, b := numbers(tc[0], tc[1]); a == "" || b == "" {
			t.Errorf("%v reads %q and %q", tc, a, b)
		}
	}
}

func TestRateTextOfOddNumbers(t *testing.T) {
	for _, tc := range []struct {
		value, usual float64
		want         string
	}{
		{math.NaN(), 1, "an unknown number of times a second"},
		{math.Inf(1), 1, "an unknown number of times a second"},
		{6, math.NaN(), "6 times a second"},
		{6, 0.4, "6 times a second, usually 0.4 times a second (15 times as often)"},
		{1, 1e-20, "once a second, usually almost 0 times a second (more than 1,000 times as often)"},
	} {
		if got := RateText(tc.value, tc.usual, "a second", "usually", ""); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

// The unit follows the signal, not the operation it was measured on.
func TestMeasurementTextNamesTheOperation(t *testing.T) {
	if got := MeasurementText("traces", "GET /total error_rate", measuredSample("error_rate", ""), 0.5, 0.1, 2); !strings.Contains(got, "at 50%, usually 10%") {
		t.Errorf("the words of an operation decide the unit: %q", got)
	}
	got := MeasurementText("traces", "GET /errors latency_p99", measuredSample("latency_p99", ""), 300, 100, 2)
	if want := "Measured GET /errors latency_p99 at 300 ms, usually 100 ms (3 times as high), in 2 checks in a row."; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Redaction runs over the sentence and must leave its numbers in place, also
// for a signal named after a secret.
func TestMeasurementTextSurvivesRedaction(t *testing.T) {
	for _, name := range []string{"token_errors", "password_resets", "api_key_rate", "secret"} {
		text := MeasurementText("metrics", name, nil, 1234567, 100, 3)
		var sent *core.AIFinding
		(&DetectEmitter{Logf: func(string, ...any) {}, Emitter: func(f *core.AIFinding, _ core.AgentResult, _, _ string) error { sent = f; return nil }}).
			Emit(context.Background(), DetectRequest{SignalKind: "metrics", ConditionKey: "k", Title: name, Service: "auth", Verdict: core.VerdictSpike, Explanation: text})
		if first, _, _ := strings.Cut(sent.Summary, "\n"); first != text {
			t.Errorf("summary starts %q, want %q", first, text)
		}
	}
}
