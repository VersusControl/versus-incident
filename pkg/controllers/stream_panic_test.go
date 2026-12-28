package controllers

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
)

// A log reader that panics ends its own stream with an error event, and the
// server goes on.
func TestLogStreamReaderThatPanicsEndsTheStream(t *testing.T) {
	app := fiber.New()
	app.Get("/stream", func(c *fiber.Ctx) error {
		return serveKubernetesLogSSE(c, "", func(context.Context, func(string, any) error) error { panic("a log line") }, nil, nil)
	})
	for range 2 {
		response, err := app.Test(httptest.NewRequest("GET", "/stream", nil), -1)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if text := string(body); !strings.Contains(text, "event: error") || !strings.Contains(text, "event: end") || strings.Contains(text, "a log line") {
			t.Fatalf("stream = %q, want an error event without the panic's text", text)
		}
	}
}
