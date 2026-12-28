package controllers

import (
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
	"github.com/gofiber/fiber/v2"
)

func HandleAck(c *fiber.Ctx) error {
	incidentID := c.Params("incidentID")

	// The ack link must carry a signed.
	exp, _ := strconv.ParseInt(c.Query("exp"), 10, 64)
	if err := services.VerifyAckToken(services.AckSigningKey(), incidentID, exp, c.Query("sig"), time.Now()); err != nil {
		if errors.Is(err, services.ErrAckTokenExpired) {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "ack link expired"})
		}
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "invalid ack link"})
	}

	// On-call is disabled by default. Skip the singleton entirely when it
	// isn't initialized so an unauthenticated request can't panic (and take
	// down) the process.
	if !core.IsOnCallWorkflowInitialized() {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "on-call is not enabled"})
	}

	// The acknowledgement is stored, and stored first: on-call looks there right
	// before it pages, from the moment the incident exists.
	store := services.Storage()
	if store == nil {
		return ackNotStored(c, errors.New("no storage is configured"))
	}
	if err := store.UpdateIncidentAck(incidentID, time.Now().UTC()); err != nil {
		return ackNotStored(c, err)
	}
	services.MarkIncidentCountsStale()
	core.GetOnCallWorkflow().ClearWaiting(incidentID)

	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"status": "success"})
}

var ackWarnings logging.Throttle

func ackNotStored(c *fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "This incident is not in the history, so it can't be acknowledged"})
	case errors.Is(err, storage.ErrReadOnlyIncident):
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "This incident belongs to an earlier installation and can't be changed, so on-call may still be paged for it. To stop that, acknowledge it in your on-call service"})
	}
	ackWarnings.Fail(slog.LevelError, "ack", "storage", "ack: an acknowledgement could not be stored, so on-call is still paged; check the storage: %s", utils.SafeErrorText(err))
	return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "The acknowledgement could not be stored, so on-call will still be paged. Open the link again in a moment"})
}
