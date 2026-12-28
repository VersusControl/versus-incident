package eino_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/cloudwego/eino/schema"

	einowrap "github.com/VersusControl/versus-incident/pkg/agent/ai/eino"
	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
)

// While the switch is off no client sends anything, whatever its provider, key
// or address. The request's own context is asked.
func TestSwitchStopsEveryClient(t *testing.T) {
	type orgKey struct{}
	einowrap.SetSwitch(func(ctx context.Context) bool { return ctx.Value(orgKey{}) == "on" })
	t.Cleanup(func() { einowrap.SetSwitch(nil) })
	off, on := context.Background(), context.WithValue(context.Background(), orgKey{}, "on")

	check := func(name string, out *countSent, call func(context.Context) error) {
		t.Helper()
		err := call(off)
		if out.sent != 0 || !errors.Is(err, core.ErrAIOff) {
			t.Fatalf("%s: %d requests left while AI is off, error %v", name, out.sent, err)
		}
		if class := einowrap.SafeProviderError("openai", "m", err).Class; class != "off" {
			t.Fatalf("%s: class %q", name, class)
		}
		if _ = call(on); out.sent == 0 {
			t.Fatalf("%s: nothing left while AI is on", name)
		}
	}
	for name, ai := range map[string]config.AgentAIConfig{
		"openai":  {Provider: "openai", APIKey: "k"},
		"claude":  {Provider: "claude", APIKey: "k"},
		"gemini":  {Provider: "gemini", APIKey: "k"},
		"ollama":  {Provider: "ollama"},
		"address": {Provider: "openai", BaseURL: "http://llm.internal/v1"},
	} {
		ai.Model, ai.MaxTokens = "m", 16
		out := &countSent{}
		options := einowrap.Options{HTTPClient: &http.Client{Transport: out}}
		chat, err := einowrap.NewToolCallingChatModel(off, ai, options)
		if err != nil {
			t.Fatal(err)
		}
		check(name+" chat", out, func(ctx context.Context) error {
			_, err := chat.Generate(ctx, []*schema.Message{schema.UserMessage("u")})
			return err
		})
		if !einowrap.IsSupportedEmbedderProvider(ai.Provider) {
			continue
		}
		out = &countSent{}
		embedder, err := einowrap.NewEmbedder(off, ai, einowrap.Options{HTTPClient: &http.Client{Transport: out}})
		if err != nil {
			t.Fatal(err)
		}
		check(name+" embedding", out, func(ctx context.Context) error {
			_, err := embedder.Embed(ctx, []string{"text"})
			return err
		})
	}
}
