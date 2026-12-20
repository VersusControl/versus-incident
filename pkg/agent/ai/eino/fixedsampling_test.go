package eino_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino/schema"

	einowrap "github.com/VersusControl/versus-incident/pkg/agent/ai/eino"
	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
)

// fixedSamplingFinding is the canned reply the egress server returns for the
// beta-limitation tests; its content is irrelevant, only the OUTBOUND request
// body is asserted.
var fixedSamplingFinding = core.AIFinding{
	Title:    "SLO burn rate exceeded",
	Summary:  "checkout error budget is burning 4x faster than target.",
	Severity: "high",
	Category: "slo",
}

// assertNoFixedSamplingFields fails if the decoded outbound body carries any of
// the parameters an OpenAI beta-limited / reasoning model rejects: temperature,
// top_p, n, presence_penalty, frequency_penalty.
func assertNoFixedSamplingFields(t *testing.T, body map[string]any) {
	t.Helper()
	for _, k := range []string{"temperature", "top_p", "n", "presence_penalty", "frequency_penalty"} {
		if _, ok := body[k]; ok {
			t.Errorf("outbound body must omit %q for a beta-limited model, got %v", k, body[k])
		}
	}
}

// runOpenAIEgress builds an OpenAI chat model (base or tool-calling) against an
// egress-capture server and returns the decoded outbound request body.
func runOpenAIEgress(t *testing.T, cfg config.AgentAIConfig, toolCalling bool) map[string]any {
	t.Helper()
	return runEgress(t, cfg, toolCalling, false)
}

// runBaseURLEgress is runOpenAIEgress with the capture server configured as
// agent.ai.base_url, the custom-endpoint path, instead of the test-only
// Options.BaseURL seam that stands in for OpenAI's own API.
func runBaseURLEgress(t *testing.T, cfg config.AgentAIConfig, toolCalling bool) map[string]any {
	t.Helper()
	return runEgress(t, cfg, toolCalling, true)
}

func runEgress(t *testing.T, cfg config.AgentAIConfig, toolCalling, viaBaseURL bool) map[string]any {
	t.Helper()
	var (
		mu       sync.Mutex
		seenAuth string
		seenBody map[string]any
	)
	srv := newOpenAICompatServer(t, fixedSamplingFinding, &seenAuth, &seenBody, &mu)
	defer srv.Close()

	opts := einowrap.Options{BaseURL: srv.URL}
	if viaBaseURL {
		cfg.BaseURL = srv.URL
		opts = einowrap.Options{}
	}
	ctx := context.Background()
	msgs := []*schema.Message{schema.SystemMessage("system"), schema.UserMessage("user")}
	if toolCalling {
		cm, err := einowrap.NewToolCallingChatModel(ctx, cfg, opts)
		if err != nil {
			t.Fatalf("NewToolCallingChatModel: %v", err)
		}
		if _, err := cm.Generate(ctx, msgs); err != nil {
			t.Fatalf("Generate: %v", err)
		}
	} else {
		cm, err := einowrap.NewChatModel(ctx, cfg, opts)
		if err != nil {
			t.Fatalf("NewChatModel: %v", err)
		}
		if _, err := cm.Generate(ctx, msgs); err != nil {
			t.Fatalf("Generate: %v", err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if seenBody == nil {
		t.Fatal("egress server never recorded a request body")
	}
	return seenBody
}

// TestChatModel_OpenAI_ReasoningModelOmitsTemperature is the regression test for
// the slo-advisor failure: an OpenAI beta-limited / reasoning model configured
// with the default temperature: 0.2 must send NO temperature (and no other
// fixed-sampling parameter) so the provider applies its server-side default
// instead of rejecting the request. It covers both the base (detect/slo-advisor)
// and tool-calling (analyze) paths since they share buildOpenAIChatModel.
func TestChatModel_OpenAI_ReasoningModelOmitsTemperature(t *testing.T) {
	models := []string{"o1-mini", "gpt-5.4-mini"}
	for _, modelID := range models {
		for _, toolCalling := range []bool{false, true} {
			name := modelID
			if toolCalling {
				name += "/tool-calling"
			}
			t.Run(name, func(t *testing.T) {
				cfg := config.AgentAIConfig{
					Provider:    "openai",
					APIKey:      "k",
					Model:       modelID,
					Temperature: 0.2,
					MaxTokens:   256,
				}
				body := runOpenAIEgress(t, cfg, toolCalling)
				assertNoFixedSamplingFields(t, body)
			})
		}
	}
}

// TestChatModel_OpenAI_NormalModelSendsTemperature proves the fix is surgical:
// a non-reasoning OpenAI model still sends the resolved temperature verbatim.
func TestChatModel_OpenAI_NormalModelSendsTemperature(t *testing.T) {
	cfg := config.AgentAIConfig{
		Provider:    "openai",
		APIKey:      "k",
		Model:       "gpt-4o-mini",
		Temperature: 0.2,
		MaxTokens:   256,
	}
	body := runOpenAIEgress(t, cfg, false)
	temp, ok := body["temperature"]
	if !ok {
		t.Fatalf("normal model must send temperature, body keys: %v", body)
	}
	if f, _ := temp.(float64); f < 0.19 || f > 0.21 {
		t.Errorf("temperature = %v, want ~0.2", temp)
	}
}

// TestChatModel_OpenAI_NegativeSentinelStillOmits proves the explicit operator
// override is preserved: temperature: -1 on a NON-reasoning model still omits
// the field (the automatic family detection did not subsume the sentinel).
func TestChatModel_OpenAI_NegativeSentinelStillOmits(t *testing.T) {
	cfg := config.AgentAIConfig{
		Provider:    "openai",
		APIKey:      "k",
		Model:       "gpt-4o-mini",
		Temperature: -1,
		MaxTokens:   256,
	}
	body := runOpenAIEgress(t, cfg, false)
	if _, ok := body["temperature"]; ok {
		t.Errorf("negative sentinel must omit temperature, got %v", body["temperature"])
	}
}

// TestChatModel_NonOpenAIProviderUnaffected proves the gate is OpenAI-only: a
// non-OpenAI provider (deepseek) still sends temperature even for a reasoning-
// shaped model id, because the beta-limitation is specific to OpenAI.
func TestChatModel_NonOpenAIProviderUnaffected(t *testing.T) {
	cfg := config.AgentAIConfig{
		Provider:    "deepseek",
		APIKey:      "k",
		Model:       "o1-mini", // reasoning-shaped id, but not OpenAI
		Temperature: 0.2,
		MaxTokens:   256,
	}
	body := runOpenAIEgress(t, cfg, false)
	if _, ok := body["temperature"]; !ok {
		t.Errorf("non-openai provider must be unaffected and still send temperature, body keys: %v", body)
	}
}

// assertTemperature fails unless the outbound body carries the chart's
// temperature (0.2).
func assertTemperature(t *testing.T, body map[string]any) {
	t.Helper()
	temp, ok := body["temperature"]
	if !ok {
		t.Fatalf("body must carry temperature, body keys: %v", body)
	}
	if f, _ := temp.(float64); f < 0.19 || f > 0.21 {
		t.Errorf("temperature = %v, want ~0.2", temp)
	}
}

// TestChatModel_OpenAI_GPT6LunaSendsNoneEffort covers the chart's default
// model: gpt-6-luna on OpenAI's API sends reasoning_effort "none" when none is
// configured (and when "none" is configured), with the configured temperature
// and no max_tokens, on the base and the tool-calling paths. The analyze and
// chat agents' tools need "none" on Chat Completions.
func TestChatModel_OpenAI_GPT6LunaSendsNoneEffort(t *testing.T) {
	for _, effort := range []string{"", "none"} {
		for _, toolCalling := range []bool{false, true} {
			cfg := config.AgentAIConfig{
				Provider:        "openai",
				APIKey:          "k",
				Model:           "gpt-6-luna",
				Temperature:     0.2,
				ReasoningEffort: effort,
				MaxTokens:       256,
			}
			body := runOpenAIEgress(t, cfg, toolCalling)
			if got := body["reasoning_effort"]; got != "none" {
				t.Errorf("effort=%q toolCalling=%v: reasoning_effort = %v, want \"none\"", effort, toolCalling, got)
			}
			assertTemperature(t, body)
			if _, ok := body["max_tokens"]; ok {
				t.Errorf("effort=%q toolCalling=%v: body must not carry max_tokens, got %v", effort, toolCalling, body["max_tokens"])
			}
		}
	}
}

// TestChatModel_OpenAI_GPT6LunaOtherEffortOmitsTemperature: on the base
// (detect) path gpt-6-luna may run at another configured effort; that effort is
// sent and temperature is left out.
func TestChatModel_OpenAI_GPT6LunaOtherEffortOmitsTemperature(t *testing.T) {
	cfg := config.AgentAIConfig{
		Provider:        "openai",
		APIKey:          "k",
		Model:           "gpt-6-luna",
		Temperature:     0.2,
		ReasoningEffort: "medium",
		MaxTokens:       256,
	}
	body := runOpenAIEgress(t, cfg, false)
	assertNoFixedSamplingFields(t, body)
	if got := body["reasoning_effort"]; got != "medium" {
		t.Errorf("reasoning_effort = %v, want \"medium\"", got)
	}
}

// TestChatModel_OpenAI_OtherGPT6Unchanged: the gpt-6-luna rules do not reach
// other gpt-6 models, which send the configured temperature and no
// reasoning_effort unless one is configured.
func TestChatModel_OpenAI_OtherGPT6Unchanged(t *testing.T) {
	for _, modelID := range []string{"gpt-6.1-terra", "gpt-6.2-sol"} {
		for _, toolCalling := range []bool{false, true} {
			cfg := config.AgentAIConfig{
				Provider:    "openai",
				APIKey:      "k",
				Model:       modelID,
				Temperature: 0.2,
				MaxTokens:   256,
			}
			body := runOpenAIEgress(t, cfg, toolCalling)
			assertTemperature(t, body)
			if _, ok := body["reasoning_effort"]; ok {
				t.Errorf("%s toolCalling=%v: no configured effort must send no reasoning_effort, got %v", modelID, toolCalling, body["reasoning_effort"])
			}
		}
	}
}

// TestToolCallingChatModel_GPT6LunaRejectsOtherEffort: gpt-6-luna takes function
// tools in Chat Completions only with reasoning_effort "none", so the
// tool-calling path fails with a config error for any other effort, on OpenAI's
// API and on a base_url endpoint, while the base (detect) path still builds.
func TestToolCallingChatModel_GPT6LunaRejectsOtherEffort(t *testing.T) {
	ctx := context.Background()
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
		for _, baseURL := range []string{"", "https://models.example/v1"} {
			cfg := config.AgentAIConfig{
				Provider:        "openai",
				BaseURL:         baseURL,
				APIKey:          "k",
				Model:           "gpt-6-luna",
				ReasoningEffort: effort,
			}
			_, err := einowrap.NewToolCallingChatModel(ctx, cfg, einowrap.Options{BaseURL: "http://unused.invalid"})
			var configErr *einowrap.ConfigError
			if !errors.As(err, &configErr) {
				t.Errorf("effort=%q base_url=%q: NewToolCallingChatModel error = %v, want a *ConfigError", effort, baseURL, err)
			} else if !strings.Contains(configErr.Error(), "reasoning_effort") {
				t.Errorf("effort=%q base_url=%q: config error %q does not name reasoning_effort", effort, baseURL, configErr.Error())
			}
			if _, err := einowrap.NewChatModel(ctx, cfg, einowrap.Options{BaseURL: "http://unused.invalid"}); err != nil {
				t.Errorf("effort=%q base_url=%q: the base path must still build, got %v", effort, baseURL, err)
			}
		}
	}
}

// TestChatModel_OpenAI_EmptyEffortSendsNoReasoningEffort keeps existing
// configs byte-for-byte: a non-reasoning model with no effort configured sends
// no reasoning_effort field.
func TestChatModel_OpenAI_EmptyEffortSendsNoReasoningEffort(t *testing.T) {
	cfg := config.AgentAIConfig{
		Provider:    "openai",
		APIKey:      "k",
		Model:       "gpt-4o-mini",
		Temperature: 0.2,
		MaxTokens:   256,
	}
	body := runOpenAIEgress(t, cfg, false)
	if _, ok := body["reasoning_effort"]; ok {
		t.Errorf("empty effort must send no reasoning_effort, got %v", body["reasoning_effort"])
	}
}

// TestChatModel_BaseURLSendsNoReasoningEffortUnlessConfigured: a base_url
// endpoint (Azure OpenAI, OpenRouter, LiteLLM, vLLM, Ollama /v1) gets no
// reasoning_effort unless one is configured, for any model id including
// gpt-6-luna, on the base and the tool-calling paths; a configured effort is
// sent as it is.
func TestChatModel_BaseURLSendsNoReasoningEffortUnlessConfigured(t *testing.T) {
	for _, modelID := range []string{"custom-model", "gpt-6-luna"} {
		for _, toolCalling := range []bool{false, true} {
			cfg := config.AgentAIConfig{
				Provider:    "openai",
				APIKey:      "k",
				Model:       modelID,
				Temperature: 0.2,
				MaxTokens:   256,
			}
			body := runBaseURLEgress(t, cfg, toolCalling)
			if _, ok := body["reasoning_effort"]; ok {
				t.Errorf("%s toolCalling=%v: base_url with no configured effort must send no reasoning_effort, got %v", modelID, toolCalling, body["reasoning_effort"])
			}
		}
	}
	for _, toolCalling := range []bool{false, true} {
		cfg := config.AgentAIConfig{
			Provider:        "openai",
			APIKey:          "k",
			Model:           "custom-model",
			Temperature:     0.2,
			ReasoningEffort: "low",
			MaxTokens:       256,
		}
		body := runBaseURLEgress(t, cfg, toolCalling)
		if got := body["reasoning_effort"]; got != "low" {
			t.Errorf("toolCalling=%v: base_url with a configured effort: reasoning_effort = %v, want \"low\"", toolCalling, got)
		}
	}
}
