package eino

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
)

type panicTool struct{}

func (panicTool) Name() string               { return "broken_tool" }
func (panicTool) Description() string        { return "" }
func (panicTool) ArgsSchema() map[string]any { return nil }
func (panicTool) Invoke(context.Context, json.RawMessage) (*core.ToolResult, error) {
	panic("stored content")
}

// The model gets an answer from a tool that panics, without the panic's text.
func TestToolThatPanicsAnswersWithAnError(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Hour} {
		adapter := &invokableTool{impl: panicTool{}, timeout: timeout}
		answer, err := adapter.InvokableRun(context.Background(), "{}")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(answer, string(core.ToolErrorBackend)) || strings.Contains(answer, "stored content") {
			t.Fatalf("timeout %s: answer = %s, want a plain backend error", timeout, answer)
		}
	}
}
