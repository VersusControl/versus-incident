package httpserver

import (
	"strings"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/middleware"

	"github.com/gofiber/fiber/v2"
)

const (
	healthPath = "/healthz"
	alertPath  = "/api/incidents"
)

const (
	noBodyBytes = 1 << 10
	signInBytes = 16 << 10
	chatBytes   = 64 << 10
	adminBytes  = 256 << 10
	// snsBytes fits the largest SNS message, 256 KiB, when every character of
	// it is escaped inside the envelope, plus the envelope.
	snsBytes = 640 << 10
	// uploadBytes is the limit of signed-in uploads.
	uploadBytes = maxBodyBytes

	maxDepth       = 32
	maxAlertValues = 50_000
	maxAdminValues = 20_000
	maxFormFields  = 1000
)

// Kind is what a route accepts, which decides its limits.
type Kind int

const (
	// NoBody is a route that reads no body.
	NoBody Kind = iota
	// SignIn is a route that starts or ends a session.
	SignIn
	// Chat is a chat message.
	Chat
	// AdminJSON is any other JSON request.
	AdminJSON
	// Upload takes files or long lists, from signed-in callers only. Anyone
	// else gets the AdminJSON limit.
	Upload
	// SNS is an SNS message.
	SNS
	// AlertIntake takes one alert or an array of alerts.
	AlertIntake
)

// Route gives a path its limits. An empty Method matches every method but GET,
// HEAD and OPTIONS. Prefix matches the path and everything below it.
type Route struct {
	Method string
	Path   string
	Prefix bool
	Kind   Kind
}

var sharedRoutes = []Route{
	{Path: healthPath, Kind: NoBody},
	{Method: fiber.MethodPost, Path: alertPath, Kind: AlertIntake},
	{Path: "/api/auth/gateway-session", Kind: SignIn},
	{Path: "/api/admin/chat", Prefix: true, Kind: Chat},
	{Path: "/api/v1/agent", Prefix: true, Kind: Chat},
	{Method: fiber.MethodPost, Path: "/api/agent/runbooks", Kind: Upload},
	{Path: "/api", Prefix: true, Kind: AdminJSON},
}

// limit is what one kind of route accepts. name and setting are for the log.
type limit struct {
	kind    Kind
	name    string
	bytes   int
	json    jsonLimits
	setting string
}

type routeLimits struct {
	routes []Route
	limits map[Kind]limit
}

func newRouteLimits(options Options, app fiber.Config) *routeLimits {
	alertBytes, alerts := options.MaxAlertBytes, options.MaxAlerts
	if alertBytes <= 0 {
		alertBytes = config.DefaultMaxAlertBytes
	}
	if alerts <= 0 {
		alerts = config.DefaultMaxAlerts
	}
	admin := jsonLimits{depth: maxDepth, values: maxAdminValues}
	table := &routeLimits{limits: map[Kind]limit{
		NoBody:      {name: "a route without a body", bytes: noBodyBytes, json: admin},
		SignIn:      {name: "sign-in", bytes: signInBytes, json: jsonLimits{depth: 8, values: 100}},
		Chat:        {name: "chat", bytes: chatBytes, json: admin},
		AdminJSON:   {name: "the admin API", bytes: adminBytes, json: admin},
		Upload:      {name: "uploads", bytes: uploadBytes, json: admin},
		SNS:         {name: "the SNS endpoint", bytes: snsBytes, json: admin},
		AlertIntake: {name: "alert intake", bytes: min(alertBytes, maxBodyBytes), json: jsonLimits{depth: maxDepth, values: maxAlertValues, items: alerts}, setting: "alert.max_request_bytes"},
	}}
	for kind, limit := range table.limits {
		limit.kind = kind
		table.limits[kind] = limit
	}
	routes := append([]Route{}, options.Routes...)
	if options.SNSPath != "" {
		routes = append(routes, Route{Method: fiber.MethodPost, Path: options.SNSPath, Kind: SNS})
	}
	for _, route := range append(routes, sharedRoutes...) {
		// Fiber adds the slash when a route is registered without one.
		if !strings.HasPrefix(route.Path, "/") {
			route.Path = "/" + route.Path
		}
		route.Path = middleware.NormalizePath(route.Path, app)
		table.routes = append(table.routes, route)
	}
	return table
}

// match returns the limits for a path in the form NormalizePath gives it. A
// path no route names has the smallest limit.
func (t *routeLimits) match(method, path string) limit {
	if method == fiber.MethodGet || method == fiber.MethodHead || method == fiber.MethodOptions {
		return t.limits[NoBody]
	}
	for _, route := range t.routes {
		if route.Method != "" && route.Method != method {
			continue
		}
		if path == route.Path || route.Prefix && strings.HasPrefix(path, route.Path+"/") {
			return t.limits[route.Kind]
		}
	}
	return t.limits[NoBody]
}
