package controllers

import (
	"context"
	"errors"
	"log/slog"

	"github.com/VersusControl/versus-incident/pkg/agent"
	chatagent "github.com/VersusControl/versus-incident/pkg/agent/ai/chat"
	einowrap "github.com/VersusControl/versus-incident/pkg/agent/ai/eino"
	"github.com/VersusControl/versus-incident/pkg/agent/ai/router"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/redisconn"
	"github.com/VersusControl/versus-incident/pkg/utils"

	"github.com/gofiber/fiber/v2"
)

// refusal is an answer the user reads in the UI: what happened and what to do.
// A client decides on the code, which stays the same when the text changes.
type refusal struct {
	status int
	code   string
	text   string
}

func (r refusal) send(c *fiber.Ctx) error { return r.sendWith(c, nil) }

// sendWith adds fields to the answer.
func (r refusal) sendWith(c *fiber.Ctx, more fiber.Map) error {
	body := fiber.Map{"error": r.text, "code": r.code}
	for name, value := range more {
		body[name] = value
	}
	return c.Status(r.status).JSON(body)
}

var answerFailures logging.Throttle

// sendFailure answers a request that failed inside Versus. The error goes to
// the log, and the user gets the text of r.
func (r refusal) sendFailure(c *fiber.Ctx, operation string, err error) error {
	logFailure(operation, err)
	return r.send(c)
}

func logFailure(operation string, err error) {
	reason := utils.SafeErrorText(err)
	answerFailures.Fail(slog.LevelError, operation, reason, "api: could not %s: %s", operation, reason)
}

const internalServerErrorMessage = "Versus could not finish this. Try again, and check the server log if it continues."

var (
	answerInternal = refusal{fiber.StatusInternalServerError, "internal_error", internalServerErrorMessage}
	answerBadBody  = refusal{fiber.StatusBadRequest, "invalid_body", "Versus could not read the values that were sent. Check them and try again."}

	answerNoStorage = refusal{fiber.StatusServiceUnavailable, "storage_not_configured", "Versus has no storage to keep this in. Check the storage settings in the Versus configuration, then restart Versus."}
	answerAgentOff  = refusal{fiber.StatusServiceUnavailable, "agent_disabled", "The agent is off. Turn it on in the Versus configuration, then restart Versus."}
	answerChatOff   = refusal{fiber.StatusServiceUnavailable, "chat_disabled", "Chat is off. Turn on the agent and its AI in the Versus configuration, then restart Versus. If they are on, check the server log."}

	// Its text is agent.HowToTurnOnAI.
	answerAIOff = refusal{fiber.StatusConflict, "ai_off", ""}

	answerSignedOut   = refusal{fiber.StatusUnauthorized, "unauthorized", "You are not signed in. Sign in, then try again."}
	answerOtherOrigin = refusal{fiber.StatusForbidden, "invalid_origin", "This request came from another site. Open Versus and try again."}

	answerServiceNotFound  = refusal{fiber.StatusNotFound, "service_not_found", "This service was not found. It may have been deleted. Reload the list of services."}
	answerIncidentNotFound = refusal{fiber.StatusNotFound, "not_found", "This incident was not found. It may have been removed from the history."}
	answerAnalysisNotFound = refusal{fiber.StatusNotFound, "not_found", "This analysis was not found. It may have been deleted."}
	answerReadOnlyIncident = refusal{fiber.StatusConflict, "read_only", "This incident belongs to an earlier installation and can't be changed."}
)

// clearPatternsFailure is what the user reads when the learned patterns could
// not be cleared because the reading positions could not be reset.
func clearPatternsFailure(err error) refusal {
	if errors.Is(err, redisconn.ErrUnavailable) {
		return refusal{fiber.StatusInternalServerError, "redis_unavailable", "The patterns were not cleared, because Versus can't reach Redis. Check Redis, then try again."}
	}
	return refusal{fiber.StatusInternalServerError, "internal_error", "The patterns were not cleared, because Versus could not go back to the start of the logs. Check the server log, then try again."}
}

// overrideRefusal says why a rule that sends signals to a service was refused.
func overrideRefusal(err error) refusal {
	switch {
	case errors.Is(err, agent.ErrOverrideSource):
		return refusal{fiber.StatusBadRequest, "invalid_source", "Choose logs, metrics or traces for this rule."}
	case errors.Is(err, agent.ErrOverrideEmpty):
		return refusal{fiber.StatusBadRequest, "invalid_rule", "Enter what to match and choose a service."}
	case errors.Is(err, agent.ErrOverrideTooLong):
		return refusal{fiber.StatusBadRequest, "too_long", "The match or the service name is too long. Shorten it, then try again."}
	case errors.Is(err, agent.ErrOverrideLimit):
		return refusal{fiber.StatusBadRequest, "too_many_rules", "There are too many rules. Delete one that you no longer need, then try again."}
	}
	logFailure("save a service rule", err)
	return refusal{fiber.StatusBadRequest, "not_saved", "The rule could not be saved. Try again, and check the server log if it continues."}
}

// analysisFailure says why an analysis ended without a result. The agent's
// error for a provider fault is already a sentence without provider payload.
func analysisFailure(err error) string {
	var provider *einowrap.ProviderError
	var settings *einowrap.ConfigError
	switch {
	case errors.As(err, &provider):
		return provider.Error()
	case errors.As(err, &settings):
		return "The AI provider settings are not valid. Check the provider and the model, then try again."
	case errors.Is(err, router.ErrRateLimited):
		return chatagent.RunLimitedText
	case errors.Is(err, context.DeadlineExceeded):
		return "The analysis took too long and was stopped. Try again."
	case errors.Is(err, context.Canceled):
		return "The analysis was stopped."
	}
	return "The analysis ended without a result. Try again, and check the server log if it continues."
}
