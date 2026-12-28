package detectemit

import (
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// SampleMessages returns up to `max` non-empty Message fields from
// signals — used to attach a few representative log lines to the
// detect audit log.
func SampleMessages(signals []core.Signal, max int) []string {
	if max <= 0 {
		return nil
	}
	out := make([]string, 0, max)
	for _, s := range signals {
		if s.Message == "" {
			continue
		}
		out = append(out, s.Message)
		if len(out) == max {
			break
		}
	}
	return out
}

// StrongestSeverity returns the highest-ranked operator-declared severity
// carried by the grouped signals (the rule's `severity`), normalized to a
// canonical value. Returns "" when no signal carries a recognised declared
// severity (e.g. auto-discovered metric signals or log signals), so the
// downstream floor is simply absent and the AI decides.
func StrongestSeverity(signals []core.Signal) string {
	best := ""
	bestRank := 0
	for _, s := range signals {
		if r := utils.SeverityRank(s.Severity); r > bestRank {
			bestRank = r
			best = utils.NormalizeSeverity(s.Severity)
		}
	}
	return best
}

// clampSeverityFloor raises finding.Severity up to floor when floor is a
// recognised severity stronger than the AI's verdict. It never demotes — an
// AI escalation above the floor is preserved. A no-op when floor is empty.
func clampSeverityFloor(f *core.AIFinding, floor string) {
	if f == nil || floor == "" {
		return
	}
	if utils.SeverityRank(floor) > utils.SeverityRank(f.Severity) {
		f.Severity = utils.NormalizeSeverity(floor)
	}
}
