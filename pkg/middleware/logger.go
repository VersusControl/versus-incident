package middleware

import (
	"github.com/VersusControl/versus-incident/pkg/utils"
	"log"
	"strings"

	"github.com/gofiber/fiber/v2"
)

func Logger() fiber.Handler {
	return func(c *fiber.Ctx) error {
		// Process request first so we can branch on the response status.
		err := c.Next()

		status := c.Response().StatusCode()
		path := c.Path()
		method := c.Method()

		// Always silence the health probe.
		if path == "/healthz" {
			return err
		}

		// Silence noisy polling reads from the admin UI: every successful
		// GET to /api/agent/* or /api/admin/* (the dashboard polls these
		// every few seconds). Mutations (POST/DELETE) and any non-2xx
		// response still get logged.
		// Also silence successful static asset / UI page requests.
		if status < 400 && method == fiber.MethodGet &&
			(strings.HasPrefix(path, "/api/agent/") ||
				strings.HasPrefix(path, "/api/admin/") ||
				!strings.HasPrefix(path, "/api/")) {
			return err
		}

		clientIP := c.IP()
		userAgent := c.Get("User-Agent")

		// The path, User-Agent and response body are caller-controlled, so they
		// are quoted: an embedded newline would otherwise forge a whole log line.
		if status >= 400 {
			log.Printf(
				"%s %q %d %v %q %q",
				method,
				path,
				status,
				clientIP,
				userAgent,
				utils.RedactSecrets(string(c.Response().Body())),
			)
		} else {
			log.Printf(
				"%s %q %d %v %q",
				method,
				path,
				status,
				clientIP,
				userAgent,
			)
		}

		if err != nil {
			log.Printf("Error: %v", utils.SafeErrorText(err))
		}

		return err
	}
}
