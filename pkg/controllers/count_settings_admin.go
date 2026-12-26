package controllers

import (
	"errors"
	"strings"

	"github.com/VersusControl/versus-incident/pkg/agent"
	"github.com/VersusControl/versus-incident/pkg/services"

	"github.com/gofiber/fiber/v2"
)

// CountSettingsController exposes the incident-count window as a runtime
// setting. One window bounds every count surface (header badge, Now tiles,
// Incidents tabs), so counts describe recent load instead of an all-time total
// that only ever grows. Non-secret, persisted via the storage-backed settings
// store, guarded by the same X-Gateway-Secret as the rest of the admin surface.
type CountSettingsController struct{}

// NewCountSettingsController returns a controller. No state of its own; the
// settings store is reached via the services storage seam.
func NewCountSettingsController() *CountSettingsController {
	return &CountSettingsController{}
}

// Register attaches the endpoints under /api/admin/agent.
//
//	GET /api/admin/agent/count-settings   current incident-count window
//	PUT /api/admin/agent/count-settings   update the incident-count window
func (cc *CountSettingsController) Register(router fiber.Router) {
	g := router.Group("/admin/agent", adminGatewayGuard)
	g.Get("/count-settings", cc.getSettings)
	g.Put("/count-settings", cc.putSettings)
}

// getSettings returns the current incident-count window (or the built-in
// default when none is stored).
func (cc *CountSettingsController) getSettings(c *fiber.Ctx) error {
	return c.JSON(agent.LoadCountSettings(services.Storage()))
}

// putSettings persists the incident-count window. An unknown window is
// rejected with a 400 rather than silently folded to the default, so an
// operator never believes they set something the system ignored.
func (cc *CountSettingsController) putSettings(c *fiber.Ctx) error {
	var s agent.CountSettings
	if err := c.BodyParser(&s); err != nil {
		return answerBadBody.send(c)
	}
	// Copy off the pooled request buffer before it outlives the request.
	w := strings.Clone(strings.TrimSpace(s.Window))
	if !agent.KnownCountWindow(w) {
		return refusal{fiber.StatusBadRequest, "invalid_window", "Choose to count the last 24 hours, 7 days, 30 days, 90 days, or all incidents."}.send(c)
	}
	s.Window = w
	if err := agent.SaveCountSettings(services.Storage(), s); err != nil {
		if errors.Is(err, agent.ErrCountNoStorage) {
			return answerNoStorage.send(c)
		}
		return answerInternal.sendFailure(c, "save the count settings", err)
	}
	// Counts on this process use the new window from the next request; other
	// replicas pick it up within services.CountSettingsTTL.
	services.RememberCountSettings(s)
	// Return the effective (sanitized) settings after the write.
	return c.JSON(agent.LoadCountSettings(services.Storage()))
}
