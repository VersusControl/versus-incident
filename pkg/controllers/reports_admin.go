package controllers

import (
	"errors"
	"strings"

	"github.com/VersusControl/versus-incident/pkg/services"

	"github.com/gofiber/fiber/v2"
)

// ReportsAdminController exposes the incidents-analytics report: render an
// aggregate dashboard PNG over a time window and deliver it to a channel,
// preview it, and read/update the runtime report settings. Window-scoped, not
// per-incident. Same X-Gateway-Secret guard as the rest of the admin surface.
type ReportsAdminController struct{}

// NewReportsAdminController returns a controller. No state of its own; storage
// + renderer are read via the services seams.
func NewReportsAdminController() *ReportsAdminController {
	return &ReportsAdminController{}
}

// Register attaches the endpoints under /api/admin/reports.
//
//	POST /api/admin/reports/incidents            render aggregate + send to a channel (?window=)
//	GET  /api/admin/reports/incidents/report.png render + return the PNG (?window=)
//	GET  /api/admin/reports/settings             current runtime report settings
//	PUT  /api/admin/reports/settings             update runtime report settings
func (rc *ReportsAdminController) Register(router fiber.Router) {
	g := router.Group("/admin/reports", adminGatewayGuard)
	// The literal /incidents/report.png MUST be registered before
	// /incidents so the more specific path wins.
	g.Get("/incidents/report.png", rc.reportPNG)
	g.Post("/incidents", rc.send)
	g.Get("/settings", rc.getSettings)
	g.Put("/settings", rc.putSettings)
}

// reportSendRequest is the optional body for POST /incidents. Channel is
// optional: empty falls through the resolution precedence (runtime
// default_channel → error).
type reportSendRequest struct {
	Channel     string `json:"channel"`
	RequestedBy string `json:"requested_by"`
}

// send renders the aggregate report for the requested window and delivers it
// to the resolved channel(s). Returns the per-channel outcome; 502 when at
// least one channel send failed (the PNG is still downloadable).
func (rc *ReportsAdminController) send(c *fiber.Ctx) error {
	window, ok := validReportWindow(c.Query("window"))
	if !ok {
		return answerReportWindow.send(c)
	}
	var body reportSendRequest
	_ = c.BodyParser(&body)

	out, err := services.SendIncidentsReport(c.UserContext(), services.ReportSendOptions{
		Window:      window,
		Channel:     strings.Clone(strings.TrimSpace(body.Channel)),
		RequestedBy: strings.Clone(strings.TrimSpace(body.RequestedBy)),
	})
	if err != nil {
		return reportError(c, err)
	}
	status := fiber.StatusOK
	if len(out.Failed) > 0 {
		// Partial (or total) channel failure — the image is still
		// retrievable, so surface 502 with the full outcome.
		status = fiber.StatusBadGateway
	}
	return c.Status(status).JSON(out)
}

// reportPNG renders the aggregate dashboard for the requested window and
// returns it as image/png for preview / download.
func (rc *ReportsAdminController) reportPNG(c *fiber.Ctx) error {
	window, ok := validReportWindow(c.Query("window"))
	if !ok {
		return answerReportWindow.send(c)
	}
	img, err := services.RenderIncidentsReport(c.UserContext(), window)
	if err != nil {
		return reportError(c, err)
	}
	c.Set(fiber.HeaderContentType, img.MIME)
	c.Set(fiber.HeaderContentDisposition, "inline; filename=\""+img.Filename+"\"")
	return c.Status(fiber.StatusOK).Send(img.Data)
}

var answerReportWindow = refusal{fiber.StatusBadRequest, "invalid_window", "Choose today, the last 24 hours or the last 7 days for this report."}

// validReportWindow enforces the window contract at the HTTP boundary: an
// absent/empty window is allowed (the service defaults it to today), a
// recognized window passes through (cloned off the pooled buffer), and a
// present-but-unrecognized window is rejected with ok=false so the handler
// returns 400.
func validReportWindow(raw string) (string, bool) {
	w := strings.TrimSpace(raw)
	switch w {
	case "":
		return "", true
	case "today", "24h", "7d":
		return strings.Clone(w), true
	default:
		return "", false
	}
}

// getSettings returns the current runtime report settings (or the built-in
// defaults when none are stored).
func (rc *ReportsAdminController) getSettings(c *fiber.Ctx) error {
	return c.JSON(services.LoadReportSettings(services.Storage()))
}

// putSettings persists updated runtime report settings. The whole settings
// object is replaced (idempotent); values are sanitized in the store.
func (rc *ReportsAdminController) putSettings(c *fiber.Ctx) error {
	var s services.ReportSettings
	if err := c.BodyParser(&s); err != nil {
		return answerBadBody.send(c)
	}
	// Copy the strings off the pooled request buffer before they outlive the
	// request.
	s.DefaultChannel = strings.Clone(strings.TrimSpace(s.DefaultChannel))
	s.DefaultWindow = strings.Clone(strings.TrimSpace(s.DefaultWindow))
	s.SendTime = strings.Clone(strings.TrimSpace(s.SendTime))
	s.Timezone = strings.Clone(strings.TrimSpace(s.Timezone))
	// Validate the scheduler fields at the HTTP boundary. Empty is allowed —
	// the store sanitizes it back to the built-in default (09:00 / UTC) — but
	// a non-empty value must be well-formed: send_time must be "HH:MM" 24h and
	// timezone must be "UTC" or a loadable IANA name.
	if s.SendTime != "" && !services.ValidSendTime(s.SendTime) {
		return refusal{fiber.StatusBadRequest, "invalid_send_time", "Enter the send time as hours and minutes, such as 09:00 or 17:30."}.send(c)
	}
	if s.Timezone != "" && !services.ValidTimezone(s.Timezone) {
		return refusal{fiber.StatusBadRequest, "invalid_timezone", "This time zone is not known. Enter UTC or a name such as Europe/Paris."}.send(c)
	}
	if err := services.SaveReportSettings(services.Storage(), s); err != nil {
		if errors.Is(err, services.ErrReportNoStorage) {
			return answerNoStorage.send(c)
		}
		return answerInternal.sendFailure(c, "save the report settings", err)
	}
	// Return the effective (sanitized) settings after the write.
	return c.JSON(services.LoadReportSettings(services.Storage()))
}

// reportError maps the service-layer sentinels to HTTP statuses. A bad window
// is rejected upstream by normalizing to today, so the only "bad request"
// here is a missing channel; disabled → 501, rate-limited → 429, no storage →
// 503.
func reportError(c *fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, services.ErrReportDisabled):
		return refusal{fiber.StatusNotImplemented, "reports_disabled", "Reports are off. Turn on the report action in the report settings, then try again."}.send(c)
	case errors.Is(err, services.ErrReportRateLimited):
		return refusal{fiber.StatusTooManyRequests, "rate_limited", "Too many reports were made in a short time. Wait a minute, then try again."}.send(c)
	case errors.Is(err, services.ErrReportNoStorage):
		return answerNoStorage.send(c)
	case errors.Is(err, services.ErrReportNoRenderer):
		return refusal{fiber.StatusInternalServerError, "renderer_unavailable", "Versus could not prepare the report image when it started. Check the server log for the cause, then restart Versus."}.send(c)
	case errors.Is(err, services.ErrReportNoChannel):
		return refusal{fiber.StatusBadRequest, "no_channel", "The channel for this report is not turned on. Choose another channel, or turn this one on."}.send(c)
	default:
		return answerInternal.sendFailure(c, "make the report", err)
	}
}
