package utils

import "testing"

func TestASourceOfVersusIsKnownInEverySpelling(t *testing.T) {
	for _, source := range []string{"agent", "Agent:x", " agent:loki", "anomaly:kubernetes:prod", "INTEL:slo", "kubernetes:prod", "\ufeffintel:slo", "intel\ufeff:slo", "agent\u200b:x", "in\u00adtel:slo", "\x00agent", "agent\x7f", "agent \u2060: x", "anomaly\ufe0f:x", "\u3164agent\u3164",
		"\u034fagent", "\u2800agent", "a\u200dgent", "\u202eagent:x", "\U000e0061agent", "\u2028agent\u2028", "\u180eintel:slo"} {
		if !IsOwnSource(source) {
			t.Errorf("%+q is taken for a sender", source)
		}
	}
	for _, source := range []string{"", "\ufeff", "grafana", "intelligence", "anomaly detector", "intel", "kubernetes", "agents", "my agent", "http://agent:80", "prod\ufeff:agent"} {
		if IsOwnSource(source) {
			t.Errorf("%+q is taken for Versus", source)
		}
	}
}
