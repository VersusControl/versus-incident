package detectemit

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/core"
)

// Without a subject or evidence the finding and its JSON are exactly what
// they were before either existed.
func TestTemplatedFindingEmptySubjectAndEvidenceChangeNothing(t *testing.T) {
	r := DetectRequest{
		Source: "loki-prod", SignalKind: "logs", ConditionKey: "cond-1", Title: "db timeout <*>",
		Service: "checkout", Frequency: 7,
		Samples:  []core.Signal{{Message: "db timeout 30s", Source: "checkout", Severity: "low"}, {Message: "db timeout 31s"}},
		Verdict:  core.VerdictSpike,
		Baseline: 2, Score: 4.5, BaselineStd: 1, Explanation: "Seen 7 times a second.",
	}
	f := TemplatedFinding(core.AgentResult{PatternID: r.ConditionKey, Template: r.Title, SampleSignals: r.Samples,
		Frequency: r.Frequency, Baseline: r.Baseline, RuleSeverity: "high"}, r.Verdict, r.Service, r.Score, r.BaselineStd, r.Explanation)
	before, _ := json.Marshal(f)
	addSubjectAndEvidence(f, core.FindingSubject{}, nil, 0, true)
	after, _ := json.Marshal(f)
	if string(before) != string(after) || strings.Contains(string(after), "subject") || strings.Contains(string(after), "evidence") {
		t.Fatalf("finding JSON changed:\n%s\n%s", before, after)
	}
}

// An ID with characters nobody can see names neither a service nor a finding.
func TestAnIDWithControlCharactersIsNotShown(t *testing.T) {
	for id, want := range map[string][2]string{"p_1": {"p_1", "p_1"}, "checkout\x1ferror_rate": {"unknown-service", "anomaly"}, "a\u0085b": {"unknown-service", "anomaly"}, "": {"unknown-service", "anomaly"}} {
		result := core.AgentResult{PatternID: id}
		if service, subject := resolveSubjectService(result, ""), titleSubject(result); service != want[0] || subject != want[1] {
			t.Errorf("%q: service %q, subject %q", id, service, subject)
		}
	}
}
