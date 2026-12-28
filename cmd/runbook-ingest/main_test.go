package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	c "github.com/VersusControl/versus-incident/pkg/config"
)

// The command sends runbooks where the server would: to agent.ai.base_url, and
// nowhere while AI is off in the file.
func TestEmbedderFollowsTheAISettingsOfTheFile(t *testing.T) {
	var got atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		got.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","model":"m","data":[{"object":"embedding","index":0,"embedding":[0.1]}]}`)
	}))
	defer server.Close()
	cfg := c.AgentConfig{AI: c.AgentAIConfig{Provider: "openai", BaseURL: server.URL + "/v1"}}
	cfg.Tools.FindRunbook.EmbeddingModel = "m"

	if _, err := newEmbedder(cfg); err == nil || !strings.Contains(err.Error(), "agent.ai.enable") {
		t.Fatalf("with AI off: %v, want an error that names the setting", err)
	}
	cfg.AI.Enable = true
	embedder, err := newEmbedder(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := embedder.Embed(context.Background(), []string{"text"}); err != nil {
		t.Fatal(err)
	}
	if got.Load() != 1 {
		t.Fatalf("%d requests reached agent.ai.base_url, want 1", got.Load())
	}
}
