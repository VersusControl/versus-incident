package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
)

// The reason of a log spike says how often it was seen, how often is usual and
// for how long, in words.
func TestSpikeReason(t *testing.T) {
	poll := spikeParams{PollSeconds: 30, AbsCeiling: 100}
	for _, tc := range []struct {
		name   string
		res    spikeResult
		mean   float64
		times  int
		params spikeParams
		label  string
		checks int
		want   string
	}{
		{"several checks", spikeResult{Rate: 6}, 0.4, 180, poll, "", 3, "Seen 6 times a second, usually 0.4 times a second (15 times as often), in 3 checks in a row."},
		{"one check", spikeResult{Rate: 6}, 1.5, 180, poll, "", 1, "Seen 6 times a second, usually 1.5 times a second (4 times as often), in the last check."},
		{"less than twice", spikeResult{Rate: 60}, 40, 1800, poll, "", 1, "Seen 60 times a second, usually 40 times a second (50% more often), in the last check."},
		{"rare message", spikeResult{Rate: 2}, 1.0 / 60, 60, poll, "", 1, "Seen 120 times a minute, usually once a minute (120 times as often), in the last check."},
		{"very rare message", spikeResult{Rate: 1.0 / 60}, 2.0 / 3600, 1, poll, "", 1, "Seen 60 times an hour, usually 2 times an hour (30 times as often), in the last check."},
		{"average", spikeResult{Rate: 6}, 2, 180, poll, usualOnAverage, 1, "Seen 6 times a second, on average 2 times a second (3 times as often), in the last check."},
		{"time of day", spikeResult{Rate: 6}, 2, 180, poll, "between 23:00 and 00:00 UTC", 2, "Seen 6 times a second, usually 2 times a second between 23:00 and 00:00 UTC (3 times as often), in 2 checks in a row."},
		{"counts per check", spikeResult{Rate: 12}, 2, 12, spikeParams{}, "", 1, "Seen 12 times a check, usually 2 times a check (6 times as often), in the last check."},
		{"never seen before", spikeResult{Rate: 6}, 0, 180, poll, "", 1, "Seen 6 times a second, usually not at all, in the last check."},
		{"limit while learning", spikeResult{Rate: 6, Ceiling: true}, 0.4, 180, poll, "", 0, "Seen 180 times in the last check, at or above your limit of 100 times in one check."},
		{"limit of one", spikeResult{Rate: 1, Ceiling: true}, 0, 1, spikeParams{AbsCeiling: 1}, "", 0, "Seen once in the last check, at or above your limit of once in one check."},
		{"limit after learning", spikeResult{Rate: 6, Ceiling: true, Confident: true}, 0.4, 180, poll, "", 0,
			"Seen 180 times in the last check, at or above your limit of 100 times in one check. That is 6 times a second, usually 0.4 times a second (15 times as often)."},
	} {
		if got := spikeReason(tc.res, tc.mean, tc.times, tc.params, tc.label, tc.checks); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

// The detector passes the checks it counted and its own baseline to the
// reason, and leaves score and baseline as numbers.
func TestLogBrainReasonCountsChecksInARow(t *testing.T) {
	b, c := newLogBrainForTest(t, config.AgentCatalogConfig{SpikeSustainTicks: 2, SpikeAbsCeiling: 100000})
	c.Upsert("k", "tmpl", "src", 500000, 0.2, "default", "")
	known := "known"
	c.Label("k", &known, nil)
	burst := func(times int) core.TypedVerdict {
		return b.Classify(core.Observation{Key: "k", Signal: "tmpl", Frequency: times, Timestamp: time.Unix(0, 0)}, 0.4, 0.1, true)
	}
	if v := burst(180); v.Class != core.VerdictKnownPattern {
		t.Fatalf("first check: %+v", v)
	}
	for _, checks := range []string{"2", "3"} {
		v := burst(180)
		if v.Class != core.VerdictSpike || v.Baseline != 0.4 || v.Score < 5 || !strings.HasSuffix(v.Reason, "(15 times as often), in "+checks+" checks in a row.") {
			t.Fatalf("check %s: %+v", checks, v)
		}
	}
	if v := burst(100000); !strings.HasPrefix(v.Reason, "Seen 100,000 times in the last check, at or above your limit of 100,000 times in one check. That is ") {
		t.Fatalf("at the limit: %+v", v)
	}
}
