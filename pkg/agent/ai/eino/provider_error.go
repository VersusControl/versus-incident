package eino

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/VersusControl/versus-incident/pkg/core"
)

const maxProviderIdentifierRunes = 96

// ConfigError is a trusted local validation error produced before a provider
// SDK is called. Its message contains only bounded configuration identifiers
// and fixed guidance, so boot diagnostics may log it directly.
type ConfigError struct {
	message string
}

func (err *ConfigError) Error() string {
	if err == nil {
		return "eino: invalid AI configuration"
	}
	return err.message
}

func emptyModelConfigError(embedding bool) *ConfigError {
	if embedding {
		return &ConfigError{message: "eino: embedding model is empty"}
	}
	return &ConfigError{message: "eino: model is empty"}
}

func unsupportedProviderConfigError(provider string, embedding bool, supported []string) *ConfigError {
	provider = safeProviderIdentifier(provider, "invalid value")
	if embedding {
		return &ConfigError{message: fmt.Sprintf("eino: unsupported ai provider %q for embeddings (supported: %s)", provider, strings.Join(supported, ", "))}
	}
	return &ConfigError{message: fmt.Sprintf("eino: unsupported ai provider %q (supported: %s)", provider, strings.Join(supported, ", "))}
}

// ProviderError is the safe, public representation of a model-provider
// failure. It deliberately does not retain or unwrap the raw provider cause.
type ProviderError struct {
	Provider   string
	Model      string
	Class      string
	Diagnostic string
	// Setting is the key to change, when one setting is the likely cause. It
	// is for the log: Diagnostic is what the user reads.
	Setting string
}

func (err *ProviderError) Error() string {
	if err == nil {
		return "AI provider unavailable"
	}
	return err.Diagnostic
}

// SafeProviderError classifies a raw provider failure in memory and returns a
// bounded error containing only safe identifiers and a fixed diagnostic.
func SafeProviderError(provider, model string, cause error) *ProviderError {
	provider = safeProviderIdentifier(provider, "openai")
	model = safeProviderIdentifier(model, "configured model")
	class := providerErrorClass(cause)
	rawClassText := ""
	if cause != nil {
		rawClassText = strings.ToLower(cause.Error())
	}
	label := strings.ToUpper(provider[:1]) + provider[1:]
	diagnostic := fmt.Sprintf("%s did not answer with model %q. Check the provider and the model in the AI settings, then try again.", label, model)
	setting := ""
	switch class {
	case "off":
		diagnostic = offMessage()
	case "authentication":
		diagnostic = fmt.Sprintf("%s did not accept the API key for model %q. Check the API key in the AI settings, then try again.", label, model)
		if errors.Is(cause, errNoAPIKey) {
			diagnostic = fmt.Sprintf("Versus has no API key for %s that it can use, so it sent nothing to model %q. Add the API key in the AI settings, then try again.", label, model)
		}
	case "permission":
		diagnostic = fmt.Sprintf("%s does not let this API key use model %q. Allow the model in the provider account, or choose another model.", label, model)
	case "model_not_found":
		diagnostic = fmt.Sprintf("%s model %q was not found, or this account can't use it. Choose another model.", label, model)
	case "rate_limit":
		diagnostic = fmt.Sprintf("%s reached its request limit or quota for model %q. Try again later, or check the limits of the provider account.", label, model)
	case "invalid_request":
		if strings.Contains(rawClassText, "temperature") && containsAny(rawClassText, "deprecated", "unsupported", "not support", "does not support") {
			setting = "agent.ai.temperature (AGENT_AI_TEMPERATURE=-1 leaves it out)"
			diagnostic = fmt.Sprintf("%s model %q does not accept the temperature that is set. Set the temperature to -1 to leave it out, as the AI section of the agent configuration guide explains, then restart Versus.", label, model)
		} else {
			diagnostic = fmt.Sprintf("%s refused the request for model %q as not valid. Check the model and the longest response length in the AI settings, then try again.", label, model)
		}
	case "empty_response":
		setting = "agent.ai.max_tokens"
		diagnostic = fmt.Sprintf("%s model %q returned an empty answer. Check that this account can use the model, and allow longer responses in the AI settings, then try again.", label, model)
	case "timeout":
		diagnostic = fmt.Sprintf("%s took too long to answer with model %q. Try again.", label, model)
	case "connection":
		diagnostic = fmt.Sprintf("Could not connect securely to %s for model %q. Check the network and the address of the provider.", label, model)
	case "validation":
		diagnostic = fmt.Sprintf("%s sent an answer that Versus could not read from model %q. Try again, or choose another model.", label, model)
	case "unavailable":
		diagnostic = fmt.Sprintf("%s did not answer with model %q. Check the provider and the model in the AI settings, then try again.", label, model)
	}
	return &ProviderError{Provider: provider, Model: model, Class: class, Diagnostic: diagnostic, Setting: setting}
}

func providerErrorClass(err error) string {
	if errors.Is(err, core.ErrAIOff) {
		return "off"
	}
	if errors.Is(err, errNoAPIKey) {
		return "authentication"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var networkError net.Error
	if errors.As(err, &networkError) {
		if networkError.Timeout() {
			return "timeout"
		}
		return "connection"
	}
	message := ""
	if err != nil {
		message = strings.ToLower(err.Error())
	}
	switch {
	case containsAny(message, "empty_response", "empty response", "no content"):
		return "empty_response"
	case strings.Contains(message, "temperature") && containsAny(message, "deprecated", "unsupported", "not support", "does not support"):
		return "invalid_request"
	case containsAny(message, "401", "unauthorized", "unauthenticated", "authentication", "invalid_api_key", "invalid api key"):
		return "authentication"
	case containsAny(message, "403", "forbidden", "permission denied"):
		return "permission"
	case containsAny(message, "404", "model_not_found", "model not found", "not_found_error"):
		return "model_not_found"
	case containsAny(message, "429", "rate limit", "rate_limit", "quota"):
		return "rate_limit"
	case containsAny(message, "400", "invalid_request", "bad request", "unsupported", "deprecated"):
		return "invalid_request"
	case containsAny(message, "timeout", "deadline exceeded"):
		return "timeout"
	case containsAny(message, "connection refused", "connection reset", "no such host", "tls", "dial tcp"):
		return "connection"
	case containsAny(message, "decode", "malformed", "invalid response", "validation"):
		return "validation"
	default:
		return "unavailable"
	}
}

func containsAny(value string, candidates ...string) bool {
	for _, candidate := range candidates {
		if strings.Contains(value, candidate) {
			return true
		}
	}
	return false
}

func safeProviderIdentifier(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	count := 0
	for _, r := range value {
		count++
		if count > maxProviderIdentifierRunes || !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("._:/-", r)) {
			return fallback
		}
	}
	return value
}
