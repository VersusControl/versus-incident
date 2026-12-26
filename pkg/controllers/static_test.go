package controllers

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/VersusControl/versus-incident/pkg/httpserver"
	"github.com/VersusControl/versus-incident/ui"
	"github.com/gofiber/fiber/v2"
)

func TestExcludeFromSPAFallback(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{path: "/api", want: true},
		{path: "/api/admin/config/agent", want: true},
		{path: "/enterprise/api", want: true},
		{path: "/enterprise/api/sso/deployment", want: true},
		{path: "/healthz", want: true},
		{path: "/apix/settings", want: false},
		{path: "/enterprise/apix/settings", want: false},
		{path: "/healthz-check", want: false},
		{path: "/healthz/ready", want: false},
		{path: "/agent/chat", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			if got := excludeFromSPAFallback(tt.path); got != tt.want {
				t.Fatalf("excludeFromSPAFallback(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

func TestMountStaticUI_EnterpriseAPIMissReturnsNotFound(t *testing.T) {
	if !uiBuilt(ui.Dist()) {
		t.Skip("UI build is not embedded")
	}

	app := fiber.New()
	MountStaticUI(app)

	request := httptest.NewRequest(http.MethodGet, "/enterprise/api/sso/deployment", nil)
	response, err := app.Test(request, -1)
	if err != nil {
		t.Fatalf("request enterprise SSO deployment: %v", err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusNotFound)
	}
}

// Only reads fall back to the UI page. Anything else on a path no route has is
// refused, so a sender with a mistyped URL learns that its alert was not taken.
func TestOnlyReadsFallBackToTheUIPage(t *testing.T) {
	const page = "<html>ui page</html>"
	app := httpserver.New(httpserver.Options{})
	taken := 0
	app.Group("/api").Group("/incidents").Post("/", func(c *fiber.Ctx) error {
		taken++
		return c.SendStatus(fiber.StatusCreated)
	})
	MountUI(app, fstest.MapFS{"index.html": {Data: []byte(page)}, "app.js": {Data: []byte("js")}})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- httpserver.Serve(app, listener) }()
	t.Cleanup(func() {
		if err := app.Shutdown(); err != nil {
			t.Error(err)
		}
		if err := <-served; err != nil {
			t.Error(err)
		}
	})

	const refused = `{"code":"not_found","error":"Nothing is at this address. Check the address and the request method."}`
	for _, test := range []struct {
		method, path string
		status       int
		body         string
	}{
		{"POST", "/api/incidents", 201, "Created"},
		{"POST", "/API/Incidents/", 201, "Created"},
		{"POST", "//api/incidents", 404, refused},
		{"POST", "/api/incident", 404, refused},
		{"POST", "/unknown", 404, refused},
		{"POST", "/", 404, refused},
		{"POST", "/app.js", 404, refused},
		{"PUT", "/unknown", 404, refused},
		{"PATCH", "/unknown", 404, refused},
		{"DELETE", "/api/incidents", 404, refused},
		{"OPTIONS", "/unknown", 404, refused},
		{"GET", "/", 200, page},
		{"GET", "/incidents/some-id", 200, page},
		{"HEAD", "/incidents/some-id", 200, ""},
		{"GET", "/app.js", 200, "js"},
		{"GET", "/api/incident", 404, "Not Found"},
	} {
		// Written by hand: an HTTP client would tidy the path.
		conn, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}", test.method, test.path)
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: test.method})
		if err != nil {
			t.Fatalf("%s %s: %v", test.method, test.path, err)
		}
		body, err := io.ReadAll(resp.Body)
		conn.Close()
		if err != nil || resp.StatusCode != test.status || string(body) != test.body {
			t.Errorf("%s %s answered %d %q (err %v), want %d %q", test.method, test.path, resp.StatusCode, body, err, test.status, test.body)
		}
	}
	if taken != 2 {
		t.Errorf("%d alerts reached the intake route, want 2", taken)
	}
}
