package controllers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/httpserver"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/utils"

	"github.com/gofiber/fiber/v2"
)

// Every alert that comes from outside, over HTTP, SNS or a queue, enters
// through acceptAlerts. Nothing else hands one to the services package.

// acceptAlerts stores and sends alerts from outside, without the fields that
// only Versus sets on the incidents it makes itself. source names the sender.
func acceptAlerts(source string, alerts []map[string]interface{}, overwrite *map[string]string, stored func()) []services.IntakeOutcome {
	for _, alert := range alerts {
		dropReservedFields(alert)
	}
	return services.IngestIncidentsFrom(source, "", alerts, overwrite, stored)
}

// ingest stores and sends the alerts of one request. It answers in time also
// when a channel does not: those alerts are reported as pending.
func ingest(c *fiber.Ctx, source string, alerts []map[string]interface{}, overwrite *map[string]string) []services.IntakeOutcome {
	return acceptAlerts(source, alerts, overwrite, func() { httpserver.ReleaseAlert(c) })
}

var queueWarnings logging.Throttle

// QueueMessage returns the handler for the alerts of a queue. transport is what
// their incidents show as the way they came in. The error is set only when
// an alert was not stored, so that the queue delivers it again. A message that
// can never become an alert is dropped, because it would come back for ever.
func QueueMessage(transport string) func(content *map[string]interface{}) error {
	return func(content *map[string]interface{}) error {
		if err := checkQueueMessage(content); err != nil {
			queueWarnings.Fail(slog.LevelWarn, transport, "dropped", "%s: a message was dropped, because it is not a usable alert (%s); check what sends to the queue", transport, utils.SafeErrorText(err))
			return nil
		}
		overwrite := map[string]string{"incident_source": transport}
		return acceptAlerts("", []map[string]interface{}{*content}, &overwrite, nil)[0].Err
	}
}

// checkQueueMessage applies the limits of a posted alert.
func checkQueueMessage(content *map[string]interface{}) error {
	if content == nil || len(*content) == 0 {
		return errors.New("it is empty")
	}
	var alert bytes.Buffer
	encoder := json.NewEncoder(&alert)
	encoder.SetEscapeHTML(false) // as senders write it
	if encoder.Encode(*content) != nil {
		return errors.New("it holds something other than JSON")
	}
	limit := config.DefaultMaxAlertBytes
	if cfg := config.GetConfig(); cfg != nil && cfg.Alert.MaxRequestBytes > 0 {
		limit = cfg.Alert.MaxRequestBytes
	}
	if alert.Len() > limit {
		return fmt.Errorf("it has %d bytes, and alert.max_request_bytes allows %d", alert.Len(), limit)
	}
	return httpserver.CheckAlert(alert.Bytes())
}

// intakeOverrides returns the per-incident settings in the query. Everything else
// in it is dropped, also what only Versus itself may set.
func intakeOverrides(c *fiber.Ctx) *map[string]string {
	known := config.KnownParams(c.Queries())
	if known == nil {
		return nil
	}
	return &known
}

// dropReservedFields removes from an inbound alert the fields Versus sets on
// the incidents it makes itself. Kept, they would show the alert as an AI
// detection, or put the sender's own link behind the acknowledge button.
func dropReservedFields(content map[string]interface{}) {
	for name, value := range content {
		if reservedAlertField(name, value) {
			delete(content, name)
		} else if strings.EqualFold(name, "alerts") {
			dropEntryFields(value)
		}
	}
}

// dropEntryFields does the same for the alerts of a group. A template can show
// their fields too.
func dropEntryFields(entries interface{}) {
	switch entries := entries.(type) {
	case []interface{}:
		for _, entry := range entries {
			if fields, ok := entry.(map[string]interface{}); ok {
				dropEntryFields(fields)
			}
		}
	case map[string]interface{}:
		for name := range entries {
			if utils.IsOwnField(name) {
				delete(entries, name)
			}
		}
	}
}

func reservedAlertField(name string, value any) bool {
	source, _ := value.(string)
	return utils.IsOwnField(name) || strings.EqualFold(name, "source") && utils.IsOwnSource(source)
}
