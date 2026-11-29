package eino

import "testing"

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
// out: always for the fixed-sampling families, and for gpt-6 models unless
// reasoning_effort is "none" (the only effort at which they accept one).
func TestOmitsOpenAITemperature(t *testing.T) {
	cases := []struct {
		model, effort string
		want          bool
	}{
		{"gpt-6-luna", "", true},
		{"gpt-6-luna", "medium", true},
		{"gpt-6-luna", "none", false},
		{"GPT-6-LUNA", " None ", false},
		{"gpt-6.1-terra", "none", false},
		{"gpt-6.1-sol", "low", true},
		{"gpt-60", "", false}, // no separator boundary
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
