package eino_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"

	einowrap "github.com/VersusControl/versus-incident/pkg/agent/ai/eino"
	"github.com/VersusControl/versus-incident/pkg/config"
)

// countSent counts the requests that would leave the process.
type countSent struct{ sent int }

func (c *countSent) RoundTrip(*http.Request) (*http.Response, error) {
	c.sent++
	return nil, errors.New("stop here")
}

func noKey(context.Context) (string, bool)     { return "", true }
func noOpinion(context.Context) (string, bool) { return "", false }

// No request goes to a provider without a key. A provider that needs none and
// a configured address still get theirs.
func TestNoRequestWithoutAKey(t *testing.T) {
	for name, tc := range map[string]struct {
		ai     config.AgentAIConfig
		key    func(context.Context) (string, bool)
		leaves bool
	}{
		"openai, no key in the file":      {config.AgentAIConfig{Provider: "openai"}, nil, false},
		"openai, no key anywhere":         {config.AgentAIConfig{Provider: "openai"}, noOpinion, false},
		"openai, key removed at runtime":  {config.AgentAIConfig{Provider: "openai", APIKey: "file-key"}, noKey, false},
		"claude, key removed at runtime":  {config.AgentAIConfig{Provider: "claude", APIKey: "file-key"}, noKey, false},
		"gemini, no key anywhere":         {config.AgentAIConfig{Provider: "gemini"}, noOpinion, false},
		"openai, key in the file":         {config.AgentAIConfig{Provider: "openai", APIKey: "file-key"}, noOpinion, true},
		"claude, key in the file":         {config.AgentAIConfig{Provider: "claude", APIKey: "file-key"}, noOpinion, true},
		"gemini, key in the file":         {config.AgentAIConfig{Provider: "gemini", APIKey: "file-key"}, noOpinion, true},
		"ollama needs no key":             {config.AgentAIConfig{Provider: "ollama"}, noKey, true},
		"configured address, without key": {config.AgentAIConfig{Provider: "openai", BaseURL: "http://llm.internal/v1"}, noKey, true},
	} {
		t.Run(name, func(t *testing.T) {
			tc.ai.Model, tc.ai.MaxTokens = "m", 16
			out := &countSent{}
			model, err := einowrap.NewChatModel(context.Background(), tc.ai, einowrap.Options{
				HTTPClient: &http.Client{Transport: out}, RuntimeKeyFunc: tc.key,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = model.Generate(context.Background(), []*schema.Message{schema.UserMessage("u")})
			if err == nil {
				t.Fatal("the call succeeded without a provider")
			}
			if (out.sent > 0) != tc.leaves {
				t.Fatalf("%d requests left, want one to leave: %v", out.sent, tc.leaves)
			}
			if tc.leaves {
				return
			}
			safe := einowrap.SafeProviderError(tc.ai.Provider, tc.ai.Model, err)
			if safe.Class != "authentication" || !strings.Contains(safe.Diagnostic, "Add the API key") {
				t.Fatalf("the user reads %q (%s)", safe.Diagnostic, safe.Class)
			}
		})
	}
}
