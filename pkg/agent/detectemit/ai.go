package detectemit

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/VersusControl/versus-incident/pkg/agent/ai"
	"github.com/VersusControl/versus-incident/pkg/agent/ai/detect"
	einowrap "github.com/VersusControl/versus-incident/pkg/agent/ai/eino"
	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// AIOptions are the optional hooks of the detect model. The zero value uses
// the configured provider and credential as they are in the file.
type AIOptions struct {
	// HTTPClient carries the model calls. nil uses a default client.
	HTTPClient *http.Client
	// RuntimeKeyFunc overrides the provider credential per request.
	RuntimeKeyFunc func(ctx context.Context) (key string, ok bool)
	// Runtime folds runtime provider, enabled and key state into the
	// model's rebuild signature.
	Runtime einowrap.RuntimeAI
	// RuntimeSettings builds the model while AI is off in the file, when a
	// detect model is configured, so a runtime switch can turn it on.
	RuntimeSettings bool
}

// NewAI builds only what the emission path needs from the agent config: the
// detect model client, its result cache and its hourly budget. It builds no
// action service, analyze or chat agent, tool or reader source, whatever the
// config enables. With AI off, or when the model cannot be built, it returns
// the zero AI and DetectEmitter sends templated findings.
func NewAI(cfg config.AgentConfig, store storage.Provider, options AIOptions) AI {
	detectCfg := cfg.AI.Resolve(cfg.AI.Detect)
	if !cfg.AI.Enable && (!options.RuntimeSettings || detectCfg.Model == "") {
		return AI{}
	}
	built, err := BuildDetectAI(detectCfg, store, options)
	if err != nil {
		logDetectConstructionFailure(detectCfg, err)
		return AI{}
	}
	return built
}

// BuildDetectAI builds the detect model client, cache and budget from a
// config already resolved for the detect task. store may be nil; the cache
// is then in memory only.
func BuildDetectAI(detectCfg config.AgentAIConfig, store storage.Provider, options AIOptions) (AI, error) {
	model, err := detect.New(context.Background(), detectCfg, detect.Options{
		HTTPClient:     options.HTTPClient,
		RuntimeKeyFunc: options.RuntimeKeyFunc,
		Runtime:        options.Runtime,
	})
	if err != nil {
		return AI{}, err
	}
	return AI{
		Detect: model,
		Cache:  ai.NewResultCache(parseDurationOr(detectCfg.CacheTTL, time.Hour), store),
		Rate:   ai.NewRateLimiter(detectCfg.MaxCallsPerHour),
	}, nil
}

// logDetectConstructionFailure names why the detect model is off without
// printing the provider's raw error, which may echo a credential.
func logDetectConstructionFailure(cfg config.AgentAIConfig, cause error) {
	var configErr *einowrap.ConfigError
	if errors.As(cause, &configErr) {
		log.Printf("agent: detect agent disabled: configuration error: %v", utils.SafeErrorText(configErr))
		return
	}
	safe := einowrap.SafeProviderError(cfg.Provider, cfg.Model, cause)
	log.Printf("agent: detect agent disabled: provider=%q model=%q class=%q", safe.Provider, safe.Model, safe.Class)
}

func parseDurationOr(s string, def time.Duration) time.Duration {
	if s == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return def
	}
	return d
}
