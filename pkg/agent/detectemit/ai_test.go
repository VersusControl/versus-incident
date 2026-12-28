package detectemit

import (
	"testing"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// detectOnlyConfig enables AI and, on a Kubernetes connector, actions: the
// detect-only constructor must still build nothing but the detect path.
func detectOnlyConfig(enable bool, model string) config.Config {
	var cfg config.Config
	cfg.Agent.AI.Enable = enable
	cfg.Agent.AI.APIKey = "test-key"
	cfg.Agent.AI.Model = model
	cfg.Agent.AI.Detect.MaxCallsPerHour = 1
	cfg.Connectors.Kubernetes.Actions = config.KubernetesActionsToolConfig{Enable: true, Auth: config.KubernetesAuthConfig{Mode: "token", Token: "actor"}}
	return cfg
}

func TestNewAIBuildsOnlyTheDetectPath(t *testing.T) {
	cfg := detectOnlyConfig(true, "gpt-4o-mini")
	built := NewAI(cfg.Agent, storage.NewMemory(), AIOptions{})
	if built.Detect == nil || built.Detect.Kind() != core.AITaskDetect {
		t.Fatalf("detect model = %v, want a detect-task agent", built.Detect)
	}
	if built.Cache == nil || built.Rate == nil {
		t.Fatalf("cache = %v, rate = %v; want both built", built.Cache, built.Rate)
	}
	if !built.Rate.Allow() || built.Rate.Allow() {
		t.Fatal("the hourly budget does not follow the detect config")
	}
}

func TestNewAIStaysOffUnlessAModelCanRun(t *testing.T) {
	cases := map[string]struct {
		enable   bool
		model    string
		options  AIOptions
		provider string
		want     bool
	}{
		"AI off":                             {enable: false, model: "gpt-4o-mini"},
		"AI off, runtime settings, model":    {enable: false, model: "gpt-4o-mini", options: AIOptions{RuntimeSettings: true}, want: true},
		"AI off, runtime settings, no model": {enable: false, options: AIOptions{RuntimeSettings: true}},
		"AI on, unknown provider":            {enable: true, model: "gpt-4o-mini", provider: "no-such-provider"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := detectOnlyConfig(tc.enable, tc.model)
			cfg.Agent.AI.Provider = tc.provider
			built := NewAI(cfg.Agent, nil, tc.options)
			if got := built.Detect != nil; got != tc.want {
				t.Fatalf("detect model built = %v, want %v", got, tc.want)
			}
			if !tc.want && (built.Cache != nil || built.Rate != nil) {
				t.Fatalf("an AI that is off built %+v", built)
			}
		})
	}
}
