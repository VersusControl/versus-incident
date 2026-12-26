package common

import (
	"maps"
	"strings"
	"testing"
)

// A pattern ID that holds characters no reader can see is for Versus alone. An
// SLO incident has such an ID, and no frequency that means anything.
func TestAMessageShowsOnlyAPatternIDThatCanBeRead(t *testing.T) {
	inRepository(t)
	base := map[string]interface{}{"AlertName": "Checkout burns its error budget", "Summary": "Errors are high.", "Severity": "high", "ServiceName": "checkout", "Verdict": "spike", "Baseline": 0.0, "AckURL": limitAckURL}
	for name, tc := range map[string]struct {
		source, id         string
		pattern, frequency bool
	}{
		"an SLO":                  {"intel:slo", "checkout\x1ferror_rate", false, false},
		"an SLO with a plain ID":  {"intel:slo", "checkout-error_rate", false, false},
		"a workload":              {"anomaly:kubernetes:prod", "sibling|checkout", false, false},
		"a metric":                {"prometheus-prod", "checkout\x1ferror_rate", false, true},
		"a trace":                 {"tempo-prod", "checkout\x1fGET /\x1flatency_p99", false, true},
		"an ID with a line break": {"agent:loki", "a\nb", false, true},
		"an ID with a C1 control": {"agent:loki", "a\u0085b", false, true},
		"a log":                   {"agent:loki", "p_abc123", true, true},
		"a source named alike":    {"intel:slo-copy", "p_abc123", true, true},
	} {
		content := maps.Clone(base)
		content["Source"], content["PatternID"], content["Frequency"] = tc.source, tc.id, 7
		for _, channel := range alertChannels {
			sender, service := channelWith(channel, "none")
			if note, err := sender.SendAlertWithNote(plainIncident(content)); err != nil || note != "" {
				t.Fatalf("%s, %s: note %q, %v", name, channel, note, err)
			}
			if _, err := sender.(ShortSender).SendShortVersion(plainIncident(content)); err != nil {
				t.Fatalf("%s, %s: %v", name, channel, err)
			}
			full, short := shown(channel, service.bodies[0]), shown(channel, service.bodies[1])
			if strings.Contains(full, "Pattern") != tc.pattern || strings.Contains(full, tc.id) != tc.pattern || strings.Contains(full, "Frequency") != tc.frequency || !strings.Contains(full, "Errors are high.") {
				t.Errorf("%s, %s shows:\n%s", name, channel, full)
			}
			if strings.Contains(short, "Pattern") || strings.Contains(short, tc.id) || strings.Contains(short, "Frequency") {
				t.Errorf("%s, %s, the short version shows:\n%s", name, channel, short)
			}
			for _, control := range []string{"\x1f", `\u001f`, "\u0085"} {
				if strings.Contains(full+short, control) {
					t.Errorf("%s, %s: the message holds %q", name, channel, control)
				}
			}
		}
	}
	forgetWarnings()
}
