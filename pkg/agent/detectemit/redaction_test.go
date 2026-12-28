package detectemit

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/core"
)

type recordedEvents struct{ events []*DetectEvent }

func (r *recordedEvents) Record(e *DetectEvent) { r.events = append(r.events, e) }

// A measured finding is redacted with or without evidence, in the alert and in
// the audit record.
func TestEmitRedactsAMeasuredFindingWithoutEvidence(t *testing.T) {
	const secret = "hunter2canary"
	for _, evidence := range [][]core.EvidenceItem{nil, {{Source: "metrics", Summary: "CPU: 900m password=" + secret}}} {
		audit := &recordedEvents{}
		var sent []any
		emitter := &DetectEmitter{Audit: audit, Logf: func(string, ...any) {},
			Emitter: func(f *core.AIFinding, r core.AgentResult, _, _ string) error {
				sent = append(sent, f, r.Template)
				return nil
			}}
		outcome := emitter.Emit(context.Background(), DetectRequest{Source: "k8s", SignalKind: "metrics", ConditionKey: "c", Service: "checkout", Measured: true,
			Title: "CPU is high password=" + secret, Explanation: "CPU is 900m. password=" + secret, Evidence: evidence, Verdict: core.VerdictSpike})
		if outcome != "emitted_basic" || len(sent) != 2 || len(audit.events) != 1 {
			t.Fatalf("outcome %q, %d values sent, %d events", outcome, len(sent), len(audit.events))
		}
		text, err := json.Marshal([]any{sent, audit.events})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(text), secret) || strings.Count(string(text), "CPU is 900m.") < 2 {
			t.Errorf("%d evidence items: the text is not redacted or lost: %s", len(evidence), text)
		}
	}
}
