package controllers

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/services"

	"github.com/gofiber/fiber/v2"
)

// The log names the failure of a request without the secret in its error, and
// the answer names neither.
func TestFailureLogHoldsNoSecret(t *testing.T) {
	const secret = "Zx9fakeSecretValue77"
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })

	for kind, text := range map[string]string{
		"storage":  "postgres://versus:" + secret + "@db:5432/versus is down",
		"redis":    "redis://:" + secret + "@cache:6379 is down",
		"http":     `Get "https://logs.example/read?token=` + secret + `": timeout`,
		"provider": "status 401: Incorrect API key provided: sk-" + secret,
	} {
		output.Reset()
		cause := errors.New(text)
		app := fiber.New()
		app.Use(middleware.Logger())
		app.Get("/api/storage", func(c *fiber.Ctx) error { return incidentStorageError(c, "test "+kind, cause) })
		app.Get("/api/failed", func(c *fiber.Ctx) error { return answerInternal.sendFailure(c, "test "+kind, cause) })
		app.Get("/api/raw", func(c *fiber.Ctx) error { return c.Status(502).SendString(text) })
		app.Get("/api/returned", func(c *fiber.Ctx) error { return cause })
		for _, path := range []string{"/api/storage", "/api/failed", "/api/raw", "/api/returned"} {
			response, err := app.Test(httptest.NewRequest("GET", path, nil), -1)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if (path == "/api/storage" || path == "/api/failed") && strings.Contains(string(body), secret) {
				t.Errorf("%s %s: the answer holds the secret: %s", kind, path, body)
			}
		}
		if text := output.String(); strings.Contains(text, secret) || !strings.Contains(text, "test "+kind) {
			t.Errorf("%s: log = %s", kind, text)
		}
	}
}

// A refused alert is answered without the secret in the error. The status, the
// field and what failed stay: senders depend on them.
func TestRefusedAlertAnswerHoldsNoSecret(t *testing.T) {
	const secret = "Zx9fakeSecretValue77"
	for kind, text := range map[string]string{
		"storage address":  "write: postgres://versus:" + secret + "@db:5432/versus is down",
		"storage settings": "write: host=db user=versus password=" + secret + " is down",
		"user info":        `write: Get "https://versus:` + secret + `@logs.example/x": is down`,
		"query":            `write: Get "https://logs.example/x?token=` + secret + `": is down`,
		"webhook":          `write: Post "https://hooks.example/services/T1/B2/` + secret + `": is down`,
		"authorization":    "write: Authorization: Bearer " + secret + " is down",
	} {
		for status, cause := range map[int]error{
			fiber.StatusInternalServerError: errors.New(text),
			fiber.StatusServiceUnavailable:  fmt.Errorf("%s: %w", text, services.ErrNoRoom),
		} {
			app := fiber.New()
			app.Post("/", func(c *fiber.Ctx) error { return refuseAlert(c, cause) })
			got, answer := postAlert(t, app, "/", "{}")
			message, _ := answer["error"].(string)
			if got != status || len(answer) != 1 || strings.Contains(message, secret) || !strings.HasPrefix(message, "write: ") || !strings.Contains(message, "is down") {
				t.Errorf("%s: answered %d %v, want %d", kind, got, answer, status)
			}
		}
	}
}

// Confirming a subscription fails with the whole address in the error, which
// holds the token of the subscription.
func TestSNSConfirmationFailureLogHoldsNoToken(t *testing.T) {
	app, _ := intakeApp(t)
	resetCertCache(t)
	fixture := newSigningFixture(t)
	fixture.serve(t)
	fields := confirmationFields()
	cfg := config.GetConfig()
	topic := cfg.Queue.SNS.TopicARN
	cfg.Queue.SNS.TopicARN = fields["TopicArn"]
	t.Cleanup(func() { cfg.Queue.SNS.TopicARN = topic })
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })

	if status := sendJSON(t, app, "/sns", string(fixture.sign(t, fields, "2"))); status != fiber.StatusBadRequest {
		t.Errorf("status %d, want 400", status)
	}
	if text := output.String(); strings.Contains(text, fields["Token"]) || !strings.Contains(text, "confirmation failed") || !strings.Contains(text, "sns.us-east-1.amazonaws.com") {
		t.Errorf("log = %s", text)
	}
}
