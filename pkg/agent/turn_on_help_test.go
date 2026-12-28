package agent

import (
	"context"
	"slices"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/core"
)

type helpingAISettings struct{ help string }

func (*helpingAISettings) EffectiveKey(context.Context) (string, bool)   { return "", false }
func (*helpingAISettings) EffectiveEnabled(context.Context) (bool, bool) { return false, true }
func (h *helpingAISettings) HowToTurnOnAI() string                       { return h.help }

// An alert without AI ends with what turns AI on at that moment, not with what
// held when the worker started.
func TestAlertSaysHowToTurnOnAIHere(t *testing.T) {
	settings := &helpingAISettings{}
	SetAISettingsResolver(settings)
	t.Cleanup(func() { SetAISettingsResolver(nil) })
	var suggestions []string
	w := &Worker{emitter: func(f *core.AIFinding, _ core.AgentResult, _, _ string) error {
		suggestions = f.Suggestions
		return nil
	}}
	w.detectEmitter = w.newDetectEmitter()
	settings.help = "Ask the operator."
	w.emitDetect(context.Background(), "s", "metrics", "p", "t", "cart", 1, nil, core.VerdictSpike, 1, 1, 1, "")
	if !slices.Contains(suggestions, settings.help) {
		t.Fatalf("the alert suggests %q", suggestions)
	}
}
