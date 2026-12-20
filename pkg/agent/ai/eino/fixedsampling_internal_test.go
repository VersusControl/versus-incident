package eino

import (
	"testing"

	"github.com/VersusControl/versus-incident/pkg/config"
)

// TestIsFixedSamplingModel is the truth table for the OpenAI beta-limited /
// reasoning family detector. It pins the matched families (o1/o3/o4 + gpt-5),
// the case/space tolerance, the separator boundary (so suffixed variants match
// but unrelated lookalikes do not), and that ordinary chat models and
// non-OpenAI ids are NOT treated as fixed-sampling.
func TestIsFixedSamplingModel(t *testing.T) {
	fixed := []string{
		"o1",
		"o1-mini",
		"o1-preview",
		"o1-2024-12-17",
		"o3",
		"o3-mini",
		"o4-mini",
		"o4-mini-2025-04-16",
		"gpt-5",
		"gpt-5-mini",
		"gpt-5.4-mini", // the default config model
		"gpt-5.4",
		// case / whitespace tolerance
		"O1-MINI",
		"  gpt-5.4-mini  ",
	}
	for _, m := range fixed {
		if !isFixedSamplingModel(m) {
			t.Errorf("isFixedSamplingModel(%q) = false, want true", m)
		}
	}

	notFixed := []string{
		"",
		"gpt-4o",
		"gpt-4o-mini",
		"gpt-4-turbo",
		"gpt-50",  // shares "gpt-5" leading chars but no separator boundary
		"o10",     // shares "o1" leading chars but no separator boundary
		"o5-mini", // not (yet) a recognised family
		"deepseek-chat",
		"qwen-plus",
		"claude-3-5-sonnet-20241022",
	}
	for _, m := range notFixed {
		if isFixedSamplingModel(m) {
			t.Errorf("isFixedSamplingModel(%q) = true, want false", m)
		}
	}
}

// TestOmitsOpenAITemperature pins when the OpenAI builder leaves temperature
// out: always for the fixed-sampling families, and for gpt-6-luna and its
// dated snapshots unless reasoning_effort is "none". Other gpt-6 models keep
// the configured temperature. The effort arrives lowercased from the config
// loader.
func TestOmitsOpenAITemperature(t *testing.T) {
	cases := []struct {
		model, effort string
		want          bool
	}{
		{"gpt-6-luna", "", true},
		{"gpt-6-luna", "medium", true},
		{"gpt-6-luna", "none", false},
		{"GPT-6-LUNA", "none", false},
		{"gpt-6-luna-2026-12-01", "", true},
		{"gpt-6-luna-2026-12-01", "none", false},
		{"gpt-6-luna-mini", "", false},
		{"gpt-6-lunar", "", false},
		{"gpt-6", "", false},
		{"gpt-6.1-terra", "", false},
		{"gpt-6.2-sol", "low", false},
		{"gpt-5.4-mini", "none", true},
		{"o3-mini", "", true},
		{"gpt-4o-mini", "", false},
		{"gpt-4o-mini", "none", false},
	}
	for _, c := range cases {
		if got := omitsOpenAITemperature(c.model, c.effort); got != c.want {
			t.Errorf("omitsOpenAITemperature(%q, %q) = %v, want %v", c.model, c.effort, got, c.want)
		}
	}
}

// TestOpenAIReasoningEffort pins the reasoning_effort the OpenAI builder
// sends: a configured value as it is, "none" for gpt-6-luna on OpenAI's own
// API when none is configured, and nothing otherwise, including for any
// base_url endpoint.
func TestOpenAIReasoningEffort(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.AgentAIConfig
		want string
	}{
		{"luna on openai", config.AgentAIConfig{Model: "gpt-6-luna"}, "none"},
		{"luna snapshot on openai", config.AgentAIConfig{Provider: "OpenAI", Model: "gpt-6-luna-2026-12-01"}, "none"},
		{"luna configured", config.AgentAIConfig{Model: "gpt-6-luna", ReasoningEffort: "high"}, "high"},
		{"luna on base_url", config.AgentAIConfig{BaseURL: "https://models.example/v1", Model: "gpt-6-luna"}, ""},
		{"base_url configured", config.AgentAIConfig{BaseURL: "https://models.example/v1", Model: "custom-model", ReasoningEffort: "low"}, "low"},
		{"other gpt-6", config.AgentAIConfig{Model: "gpt-6.1-terra"}, ""},
		{"other model", config.AgentAIConfig{Model: "gpt-4o-mini"}, ""},
		{"other provider", config.AgentAIConfig{Provider: "deepseek", Model: "gpt-6-luna"}, ""},
	}
	for _, c := range cases {
		if got := openAIReasoningEffort(c.cfg); got != c.want {
			t.Errorf("%s: openAIReasoningEffort = %q, want %q", c.name, got, c.want)
		}
	}
}
