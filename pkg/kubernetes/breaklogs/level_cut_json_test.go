package breaklogs

import (
	"encoding/json"
	"strings"
	"testing"
)

// A JSON line cut at the line limit does not parse; its level is read from
// the pairs complete in the part that arrived.
func TestLevelReadsACutJSONLineFromItsPrefix(t *testing.T) {
	long := strings.Repeat("x", 20<<10)
	cases := []struct{ name, text, want string }{
		{"level near the start", `{"level":"error","msg":"` + long, "error"},
		{"severity", `{"ts":"2026-11-21T08:44:15Z","severity":"WARNING","message":"` + long, "warning"},
		{"mongodb s next to msg", `{"t":{"$date":"2026-11-21T08:44:15.976+00:00"},"s":"E","c":"NETWORK","msg":"socket error","attr":{"error":"` + long, "error"},
		{"pino number next to time", `{"level":50,"time":1763714660000,"msg":"` + long, "error"},
		{"escaped quote before the level", `{"msg":"say \"hi\"","level":"error","stack":"` + long, "error"},
		{"nested value before the level", `{"ctx":{"note":"} ]"},"level":"warn","msg":"` + long, "warning"},
		{"no level field", `{"msg":"` + long, "info"},
		{"invalid json with a level", `{"level":"error", oops}`, "error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Level(tc.text); got != tc.want {
				t.Errorf("Level(%.60q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

// Only a pair whose key, value and following comma all arrived is read: a
// key or value the cut split, or a value the cut ends right after, reads as
// unknown.
func TestLevelDoesNotReadAPairTheCutSplit(t *testing.T) {
	for _, text := range []string{
		`{"msg":"x","lev`,
		`{"msg":"x","level`,
		`{"msg":"x","level":`,
		`{"msg":"x","level":"err`,
		`{"msg":"x","level":"error"`,
		`{"msg":"x","level":"error" `,
		`{"level":50,"time":17637146`,
		`{"time":1,"level":5`,
	} {
		if got := Level(text); got != "info" {
			t.Errorf("Level(%q) = %q, want info", text, got)
		}
	}
}

// A level key written inside a string or a nested value is not the line's
// level.
func TestLevelDoesNotReadAKeyInsideAValueOfACutLine(t *testing.T) {
	long := strings.Repeat("x", 20<<10)
	for _, text := range []string{
		`{"msg":"quote \"level\":\"error\", end","pad":"` + long,
		`{"ctx":{"level":"error"},"pad":"` + long,
		`{"list":["level","error"],"pad":"` + long,
	} {
		if got := Level(text); got != "info" {
			t.Errorf("Level(%.60q) = %q, want info", text, got)
		}
	}
}

// The prefix of a line that does not parse is scanned up to the line limit
// only: a level after it is not read.
func TestLevelScansACutJSONLineOnlyToTheLineLimit(t *testing.T) {
	within := `{"pad":"` + strings.Repeat("p", 1<<10) + `","level":"error","x":"`
	beyond := `{"pad":"` + strings.Repeat("p", 20<<10) + `","level":"error","x":"`
	if got := Level(within); got != "error" {
		t.Fatalf("a level within the limit read as %q", got)
	}
	if got := Level(beyond); got != "info" {
		t.Fatalf("a level after the line limit read as %q", got)
	}
}

// Every JSON line that parses keeps the level it had, and the prefix reader
// agrees with the full parser on each of them once the line is cut right
// after its last pair's comma.
func TestLevelOfParsedJSONLinesIsUnchanged(t *testing.T) {
	long := strings.Repeat("x", 16*1024)
	cases := []struct{ text, want string }{
		{`{"level":"ERROR"}`, "error"},
		{`{"severity":"warn"}`, "warning"},
		{`{"level":"unknown","severity":"critical"}`, "error"},
		{`{"t":{"$date":"2026-11-21T08:44:15.976+00:00"},"s":"E","c":"NETWORK","id":1,"ctx":"conn1","msg":"socket error"}`, "error"},
		{`{"t":{"$date":"2026-11-21T08:44:15.976+00:00"},"s":"W","c":"CONTROL","id":2,"ctx":"main","msg":"no auth"}`, "warning"},
		{`{"t":{"$date":"x"},"s":"F","c":"ASSERT","id":3,"ctx":"main","msg":"abort"}`, "error"},
		{`{"t":{"$date":"x"},"s":"D2","c":"QUERY","id":4,"ctx":"conn2","msg":"plan"}`, "debug"},
		{`{"level":"warn","s":"E","msg":"x"}`, "warning"},
		{`{"severity":"ERROR","message":"x"}`, "error"},
		{`{"s":"E","value":1}`, "info"},
		{`{"s":"Q","msg":"x"}`, "info"},
		{`{"t":{"$date":"2026-11-21T08:44:15.976+00:00"},"s":"E","c":"NETWORK","id":1}`, "info"},
		{`{"s":1,"msg":"x"}`, "info"},
		{`{"level":null,"msg":"x"}`, "info"},
		{`{"s":"W","msg":"` + long + `"}`, "warning"},
		{`{"level":60,"time":1763714660000,"pid":1,"hostname":"api-0","msg":"crash"}`, "error"},
		{`{"level":50,"time":1763714660000,"pid":1,"hostname":"api-0","msg":"request failed"}`, "error"},
		{`{"level":40,"time":1763714660000,"msg":"slow"}`, "warning"},
		{`{"level":30,"time":1763714660000,"msg":"listening"}`, "info"},
		{`{"level":20,"time":1763714660000,"msg":"detail"}`, "debug"},
		{`{"level":10,"time":1763714660000,"msg":"enter"}`, "debug"},
		{`{"name":"api","hostname":"api-0","pid":1,"level":50,"msg":"boom","time":"2026-11-21T08:44:20.000Z","v":0}`, "error"},
		{`{"level":"50","msg":"request failed"}`, "error"},
		{`{"level":"40","msg":"slow"}`, "warning"},
		{`{"level":50,"time":1763714660000}`, "error"},
		{`{"level":40,"v":0}`, "warning"},
		{`{"level":60,"pid":1,"hostname":"api-0"}`, "error"},
		{`{"msg":"set level=error on sink"}`, "info"},
		{`{"msg":"error while reading","pid":1}`, "info"},
		{`{"level":30,"msg":"error count=0"}`, "info"},
		{`{"level":35,"msg":"x"}`, "info"},
		{`{"level":50}`, "info"},
		{`{"zoom":3,"level":50,"x":1,"y":2}`, "info"},
		{`{"player":"ana","level":"60"}`, "info"},
		{`{"level":3,"msg":"x"}`, "info"},
		{`{"level":"high","msg":"x"}`, "info"},
		{`{"level":"warn"}`, "warning"},
		{`{"level":50,"v":0}`, "error"},
	}
	for _, tc := range cases {
		if !json.Valid([]byte(tc.text)) {
			t.Fatalf("case %.60q is not valid JSON", tc.text)
		}
		if got := Level(tc.text); got != tc.want {
			t.Errorf("Level(%.60q) = %q, want %q", tc.text, got, tc.want)
		}
		cut := strings.TrimSuffix(tc.text, "}") + ","
		if len(cut) > jsonPrefixScanLimit {
			// A shown line is never longer than the scan limit.
			continue
		}
		var object map[string]any
		if err := json.Unmarshal([]byte(tc.text), &object); err != nil {
			t.Fatal(err)
		}
		if prefix, parsed := objectLevel(jsonPrefixPairs(cut)), objectLevel(object); prefix != parsed {
			t.Errorf("prefix of %.60q read %q, the parsed line %q", tc.text, prefix, parsed)
		}
	}
}
