// Package httpserver builds the HTTP server every Versus binary runs, so the
// timeouts, the connection limit and the request limits are the same in all
// of them. A binary creates its app with New and serves it with Listen.
package httpserver

import (
	"fmt"
	"net"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/middleware"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/valyala/fasthttp"
)

const (
	// headerTimeout is how long a client has to send the request headers.
	headerTimeout = 10 * time.Second
	// bodyTimeout is how long it then has to send the body, so a whole request
	// arrives within 30 seconds.
	bodyTimeout = 20 * time.Second
	// signInBodyTimeout replaces bodyTimeout on the sign-in routes.
	signInBodyTimeout = 10 * time.Second
	// uploadBodyTimeout replaces bodyTimeout for signed-in uploads. The largest
	// one takes about 35 seconds at a round trip of 200 ms, because the socket
	// buffer lets only so much be on its way.
	uploadBodyTimeout = 60 * time.Second
	// idleTimeout is how long an unused connection stays open.
	idleTimeout = 75 * time.Second
	// writeTimeout is how long a client may take none of an answer. Every
	// piece written starts it again, so event streams, log streams, chat and
	// exports have no limit on their total time.
	writeTimeout = 30 * time.Second

	// minConnections are open at most in a container of 512 MiB, and
	// maxConnections with enough memory; see connectionLimit.
	minConnections = 740
	maxConnections = 2000
	maxHeaderBytes = 4 << 10
	// maxBodyBytes is the ceiling of every route.
	maxBodyBytes = 4 << 20
)

// Options are the parts of the server that differ between binaries.
type Options struct {
	ErrorHandler fiber.ErrorHandler
	// MaxAlertBytes and MaxAlerts are the configured alert intake limits. Zero
	// means the default.
	MaxAlertBytes int
	MaxAlerts     int
	// AlertTokens are the tokens that open POST /api/incidents. Empty means no
	// token is needed.
	AlertTokens []string
	// SNSPath is the SNS endpoint, empty when it is not mounted.
	SNSPath string
	// SignedIn reports whether the request carries a valid session or secret.
	// It runs before the body is read. Only signed-in requests may use the
	// larger limit of upload routes.
	SignedIn func(*fiber.Ctx) bool
	// Routes are the routes a binary adds to the shared ones. They are matched
	// first, in order.
	Routes []Route
}

// New returns the app with panic recovery, the security headers and the
// request limits mounted, in that order. Everything else is added after them,
// so no handler and no other middleware sees a body that was not checked.
func New(options Options) *fiber.App {
	return newApp(options, newBudgets())
}

func newApp(options Options, budgets *budgets) *fiber.App {
	app := fiber.New(fiber.Config{
		DisableStartupMessage: true,
		ErrorHandler:          options.ErrorHandler,
		// Fiber request strings (c.Get, c.Params, c.Query and so on) are backed
		// by a pooled request buffer. Handlers keep some of them after the
		// request, so they are copied off that buffer.
		Immutable:      true,
		ReadTimeout:    headerTimeout,
		IdleTimeout:    idleTimeout,
		ReadBufferSize: maxHeaderBytes,
		BodyLimit:      maxBodyBytes,
		// The listener counts connections. This is only a backstop, above it
		// because a closed connection leaves its worker a moment later.
		Concurrency: 4 * maxConnections,
		// Bodies are read by the limits middleware, after it has seen the
		// headers. Multipart parsing up front would read around it.
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
	})
	limits := newLimiter(options, budgets, app.Config())
	server := app.Server()
	server.HeaderReceived = func(header *fasthttp.RequestHeader) fasthttp.RequestConfig {
		refuseTooManyParts(header)
		return fasthttp.RequestConfig{
			ReadTimeout: limits.bodyTimeout(header),
			// The server reads the start of a body, up to this size, before any
			// handler runs. One byte leaves the rest to the limits middleware.
			MaxRequestBodySize: 1,
		}
	}
	server.Handler = forgetRequest(budgets.boundAnswers(closeAfterUnreadBody(server.Handler)))
	// Requests that can't be read have no handler.
	answerError := server.ErrorHandler
	server.ErrorHandler = func(ctx *fasthttp.RequestCtx, err error) {
		defer forgetParts(ctx)
		answerError(ctx, err)
	}
	server.ConnState = func(conn net.Conn, state fasthttp.ConnState) {
		if c, ok := conn.(*limitedConn); ok && state == fasthttp.StateIdle {
			c.releaseAnswer()
			c.awaitRequest()
		}
	}

	if len(options.AlertTokens) > 0 {
		logging.Infof("alert intake: a token is required (alert.tokens is set)")
	} else {
		logging.Warnf("alert intake: anyone who can reach this address can send alerts, because no token is set; set alert.tokens (ALERT_TOKENS) to require one")
	}
	app.Use(recover.New())
	app.Use(middleware.SecurityHeaders())
	app.Use(limits.handle)
	return app
}

// Listen serves an app made by New on addr until it is shut down.
func Listen(app *fiber.App, addr string) error {
	limitGoMemory()
	listener, err := net.Listen(app.Config().Network, addr)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}
	return Serve(app, listener)
}

// Serve is Listen on an open listener.
func Serve(app *fiber.App, listener net.Listener) error {
	return app.Listener(limitConnections(listener, connectionLimit(containerLimit(containerLimitFiles)), maxOverflow))
}
