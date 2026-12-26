package httpserver

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
)

const (
	currentToken = "current-token-0123456789"
	nextToken    = "next-token-0123456789"
)

func tokenApp(t *testing.T, tokens ...string) (app *fiber.App, handled *int) {
	t.Helper()
	handled = new(int)
	app = newApp(Options{
		AlertTokens: tokens,
		SNSPath:     "/sns",
		Routes:      []Route{{Method: fiber.MethodPost, Path: "/extra/incidents", Kind: AlertIntake}},
	}, newBudgets())
	count := func(c *fiber.Ctx) error { *handled++; return c.SendStatus(fiber.StatusCreated) }
	app.Group("/api").Group("/incidents").Post("/", count)
	app.Post("/extra/incidents", count)
	app.Post("/sns", count)
	return app, handled
}

func TestAlertIntakeNeedsAToken(t *testing.T) {
	app, _ := tokenApp(t, currentToken, nextToken)
	for _, test := range []struct {
		name   string
		header []string
		query  string
		want   int
	}{
		{name: "none", want: 401},
		{name: "bearer", header: []string{"Authorization", "Bearer " + currentToken}, want: 201},
		{name: "bearer in lower case", header: []string{"Authorization", "bearer  " + currentToken}, want: 201},
		{name: "second token", header: []string{"Authorization", "Bearer " + nextToken}, want: 201},
		{name: "own header", header: []string{"X-Alert-Token", currentToken}, want: 201},
		{name: "second token in its own header", header: []string{"X-Alert-Token", nextToken}, want: 201},
		{name: "own header next to another login", header: []string{"Authorization", "Basic dXNlcjpwYXNz", "X-Alert-Token", currentToken}, want: 201},
		{name: "wrong", header: []string{"Authorization", "Bearer " + currentToken + "x"}, want: 401},
		{name: "start of a token", header: []string{"X-Alert-Token", currentToken[:20]}, want: 401},
		{name: "both tokens in one", header: []string{"X-Alert-Token", currentToken + "," + nextToken}, want: 401},
		{name: "empty", header: []string{"Authorization", "Bearer ", "X-Alert-Token", ""}, want: 401},
		{name: "another scheme", header: []string{"Authorization", "Basic " + currentToken}, want: 401},
		{name: "in the URL", query: "?token=" + currentToken + "&X-Alert-Token=" + currentToken + "&access_token=" + currentToken, want: 401},
	} {
		resp, answer := post(t, app, "/api/incidents"+test.query, []byte(`{"title":"a"}`), test.header...)
		if resp.StatusCode != test.want {
			t.Errorf("%s: status %d, want %d", test.name, resp.StatusCode, test.want)
		}
		if test.want == 401 && (resp.Header.Get("WWW-Authenticate") != "Bearer" || strings.Contains(answer, currentToken)) {
			t.Errorf("%s: answer %s with WWW-Authenticate %q", test.name, answer, resp.Header.Get("WWW-Authenticate"))
		}
	}
}

// However the path is written, a request that reaches the handler had a token.
func TestAlertTokenFollowsTheRouter(t *testing.T) {
	app, handled := tokenApp(t, currentToken)
	refused := 0
	for _, path := range []string{"/api/incidents", "/api/incidents/", "/api/incidents//", "/API/Incidents", "/api/INCIDENTS/", "//api/incidents", "/api//incidents", "/api/./incidents", "/x/../api/incidents", "/api/%69ncidents", "/api/incidents%2F", "/api/incidents;x", "/api/incidents?x=/"} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"title":"a"}`))
		req.RequestURI = path // sent as it is written
		resp, err := app.Test(req, -1)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		resp.Body.Close()
		if *handled != 0 {
			t.Fatalf("%s was handled without a token (status %d)", path, resp.StatusCode)
		}
		if resp.StatusCode == fiber.StatusUnauthorized {
			refused++
		}
	}
	if refused < 6 {
		t.Errorf("%d spellings reached the token check, want at least 6", refused)
	}
	for _, path := range []string{"/api/incidents/", "/API/Incidents//"} {
		if resp, _ := post(t, app, path, []byte(`{"title":"a"}`), "X-Alert-Token", currentToken); resp.StatusCode != 201 {
			t.Errorf("%s with the token answered %d, want 201", path, resp.StatusCode)
		}
	}
}

// Nothing changes without a token, and SNS and other intake routes keep their
// own checks.
func TestAlertTokenCoversOnlyThePublicIntake(t *testing.T) {
	open, _ := tokenApp(t)
	if resp, _ := post(t, open, "/api/incidents", []byte(`{}`)); resp.StatusCode != 201 {
		t.Errorf("without a token set, an alert answered %d, want 201", resp.StatusCode)
	}
	app, _ := tokenApp(t, currentToken)
	for _, path := range []string{"/sns", "/extra/incidents"} {
		if resp, _ := post(t, app, path, []byte(`{}`)); resp.StatusCode != 201 {
			t.Errorf("%s answered %d, want 201", path, resp.StatusCode)
		}
	}
}

// The answer comes from the headers alone: the body never arrives here, and it
// takes none of the memory set aside for uploads.
func TestAlertTokenIsCheckedBeforeTheBody(t *testing.T) {
	budgets := newBudgets()
	app := newApp(Options{AlertTokens: []string{currentToken}}, budgets)
	address := serve(t, app, 10, 10)
	conn := dial(t, address).send("POST /api/incidents HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 900000\r\n\r\n{")
	if status, _, _ := conn.answer(); status != 401 {
		t.Errorf("status %d, want 401", status)
	}
	// The unread rest must not be taken for another request.
	conn.closedByServer()
	expectAllFree(t, budgets)
}

func TestMissingTokenWarnsOnceWithoutIt(t *testing.T) {
	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })
	app, _ := tokenApp(t, currentToken)
	startup := out.String()
	if strings.Count(startup, "\n") != 1 || !strings.Contains(startup, "alert.tokens") {
		t.Errorf("want one startup line, got:\n%s", startup)
	}
	out.Reset()
	post(t, app, "/api/incidents", []byte(`{}`))
	post(t, app, "/api/incidents", []byte(`{}`), "Authorization", "Bearer private-guess-0123456789")
	post(t, app, "/api/incidents", []byte(`{}`), "X-Alert-Token", "private-guess-0123456789")
	text := out.String()
	if strings.Count(text, "\n") != 1 || !strings.Contains(text, "401") || !strings.Contains(text, "alert.tokens") || strings.Contains(text+startup, currentToken) || strings.Contains(text, "private") {
		t.Errorf("want one warning that names the setting and no token, got:\n%s", text)
	}
}
