package controllers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/httpserver"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/utils"

	"github.com/gofiber/fiber/v2"
)

func CreateIncident(c *fiber.Ctx) error {
	cfg := config.GetConfig()
	raw := c.Body()

	if cfg.Alert.DebugBody {
		// Log the raw request body for debugging purposes, quoted: the body is
		// caller-controlled, so an embedded newline would forge a log line.
		fmt.Printf("Raw Request Body: %q\n", raw)
	}

	// Detect if payload is an array; otherwise treat as single JSON object
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Empty body"})
	}

	if trimmed[0] == '[' {
		return createIncidents(c, raw)
	}

	body := map[string]interface{}{}
	if err := c.BodyParser(&body); err != nil || body == nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid input"})
	}

	httpserver.ReleaseBody(c)
	overwrite := intakeOverrides(c)

	// Once the alert is stored the answer is 201 even when a channel or on-call
	// failed: the failure is recorded on the incident and returned
	// here, and a sender that retries on 5xx would otherwise send the alert out
	// again with every try.
	outcome := ingest(c, senderOf(c), []map[string]interface{}{body}, overwrite)[0]
	if outcome.Err != nil {
		return refuseAlert(c, outcome.Err)
	}

	response := intakeOutcomeBody(outcome)
	response["status"] = "Incident created"
	return c.Status(fiber.StatusCreated).JSON(response)
}

// createIncidents takes an array of alerts and answers with a result for each,
// in the same order. One that can't be used does not keep the others out.
func createIncidents(c *fiber.Ctx, raw []byte) error {
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid JSON array input"})
	}
	if len(entries) == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "No incidents found in array"})
	}
	results := make([]fiber.Map, len(entries))
	alerts := make([]map[string]interface{}, 0, len(entries))
	places := make([]int, 0, len(entries))
	for i, entry := range entries {
		var alert map[string]interface{}
		if err := json.Unmarshal(entry, &alert); err != nil || alert == nil {
			results[i] = fiber.Map{"error": "This entry was not used, because it is not a JSON object"}
			continue
		}
		alerts, places = append(alerts, alert), append(places, i)
	}
	clear(entries)
	if len(alerts) == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "No entry of the array is a JSON object"})
	}

	httpserver.ReleaseBody(c)
	accepted := 0
	var refused error
	for i, outcome := range ingest(c, senderOf(c), alerts, intakeOverrides(c)) {
		if outcome.Err != nil {
			results[places[i]] = fiber.Map{"error": utils.SafeErrorText(outcome.Err)}
			if refused == nil || errors.Is(refused, services.ErrNoRoom) {
				refused = outcome.Err
			}
			continue
		}
		accepted++
		results[places[i]] = intakeOutcomeBody(outcome)
	}
	if refused != nil {
		return refuseAlert(c, refused, results...)
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{
		"status":    "Incidents created",
		"count":     accepted,
		"incidents": results,
	})
}

// refuseAlert asks the sender to send the alerts again. results has one for each
// alert of an array: some of them may be stored.
func refuseAlert(c *fiber.Ctx, err error, results ...fiber.Map) error {
	body := fiber.Map{"error": utils.SafeErrorText(err)}
	if len(results) > 0 {
		body["incidents"] = results
	}
	if errors.Is(err, services.ErrNoRoom) {
		c.Set(fiber.HeaderRetryAfter, "10")
		return c.Status(fiber.StatusServiceUnavailable).JSON(body)
	}
	return c.Status(fiber.StatusInternalServerError).JSON(body)
}

// senderOf is the address the request came from. The network part stands for
// an IPv6 sender: one site commonly has a /48, and all addresses in it. No
// header is trusted for it.
func senderOf(c *fiber.Ctx) string {
	return networkOf(c.IP())
}

func networkOf(ip string) string {
	address, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	address = address.Unmap()
	if address.Is6() {
		if network, err := address.Prefix(48); err == nil {
			return network.String()
		}
	}
	return address.String()
}

// intakeOutcomeBody reports the stored incident and its delivery result.
func intakeOutcomeBody(outcome services.IntakeOutcome) fiber.Map {
	body := fiber.Map{}
	switch {
	case outcome.IncidentID == "":
	case outcome.Stored:
		body["incident_id"] = outcome.IncidentID
	default:
		body["stored"] = false
	}
	if outcome.NotifyStatus != "" {
		body["notify_status"] = outcome.NotifyStatus
	}
	if outcome.NotifyError != "" {
		body["notify_error"] = utils.RedactSecrets(outcome.NotifyError)
	}
	// Without a token anyone can ask, so the answer doesn't tell which targets
	// are configured. The incident and the log always hold the notice.
	if outcome.RoutingNotice != "" && len(config.GetConfig().Alert.Tokens) > 0 {
		body["routing_notice"] = outcome.RoutingNotice
	}
	if outcome.OnCallError != "" {
		body["oncall_error"] = utils.RedactSecrets(outcome.OnCallError)
	}
	return body
}
