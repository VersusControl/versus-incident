package controllers

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/httpserver"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/storage"

	"github.com/gofiber/fiber/v2"
)

func gzipped(t *testing.T, chunk []byte, times int) []byte {
	t.Helper()
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	for range times {
		if _, err := zw.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func sendGzip(t *testing.T, app *fiber.App, method, path string, body []byte, header http.Header) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	for name, values := range header {
		req.Header[name] = values
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(answer)
}

// behindLimits serves app behind the request limits, as the server does.
func behindLimits(app *fiber.App) *fiber.App {
	outer := httpserver.New(httpserver.Options{SNSPath: "/sns", SignedIn: SignedIn})
	outer.Mount("/", app)
	return outer
}

// requestConn is a connection that brings one request and keeps the answer.
type requestConn struct {
	net.Conn // none: a call that is not below panics
	request  *bytes.Reader
	answer   bytes.Buffer
}

func (c *requestConn) Read(p []byte) (int, error)       { return c.request.Read(p) }
func (c *requestConn) Write(p []byte) (int, error)      { return c.answer.Write(p) }
func (c *requestConn) Close() error                     { return nil }
func (c *requestConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *requestConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *requestConn) SetDeadline(time.Time) error      { return nil }
func (c *requestConn) SetReadDeadline(time.Time) error  { return nil }
func (c *requestConn) SetWriteDeadline(time.Time) error { return nil }

// allocatedFor sends a gzip body and returns the answer and the memory that the
// server took for it. app.Test would add several copies of the request.
func allocatedFor(t *testing.T, app *fiber.App, method, path string, packed []byte) (int, string, uint64) {
	t.Helper()
	app.Handler() // makes the routes ready
	request := fmt.Appendf(nil, "%s %s HTTP/1.1\r\nHost: example.com\r\nContent-Type: application/json\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", method, path, len(packed))
	conn := &requestConn{request: bytes.NewReader(append(request, packed...))}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := app.Server().ServeConn(conn)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(&conn.answer), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(answer), after.TotalAlloc - before.TotalAlloc
}

func TestCompressedBombIsRefusedWithoutUnpackingIt(t *testing.T) {
	loadGatewayConfig(t, "secret")
	services.SetStorage(storage.NewMemory())
	t.Cleanup(func() { services.SetStorage(nil) })
	settings, _ := settingsAuditApp(t, NewKubernetesAdminController(newSettingsAuditService(t, "east", storage.NewMemory())), nil)
	middleware.SetGatewayAuthEnabled(true) // off in the settings app, which restores it
	other := fiber.New(fiber.Config{Immutable: true})
	RegisterGatewaySessionRoutes(other.Group("/api"))
	other.Post("/api/incidents", CreateIncident)

	oneMiB := gzipped(t, make([]byte, 1<<20), 1)
	for _, tc := range []struct {
		name, method, path string
		app                *fiber.App
		limit              int // of the body, packed or not
		unpackedMiB        int // of a body that is within the limit when packed
		mostBytes          uint64
	}{
		{"login", http.MethodPost, "/api/auth/gateway-session", other, 16 << 10, 7, 160 << 10},
		{"settings", http.MethodPut, "/api/admin/kubernetes/agent-settings?cluster=east", settings, 256 << 10, 100, 1 << 20},
		{"incidents", http.MethodPost, "/api/incidents", other, 1 << 20, 256, 3 << 20},
	} {
		for _, tooLargePacked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, refused by its packed size %t", tc.name, tooLargePacked), func(t *testing.T) {
				parts := tc.unpackedMiB
				if tooLargePacked {
					parts = tc.limit/len(oneMiB) + 1
				}
				packed := bytes.Repeat(oneMiB, parts) // a gzip file can have several parts
				if tooLarge := len(packed) > tc.limit; tooLarge != tooLargePacked {
					t.Fatalf("%d bytes packed, and the limit is %d", len(packed), tc.limit)
				}
				status, answer, allocated := allocatedFor(t, behindLimits(tc.app), tc.method, tc.path, packed)
				t.Logf("%d KiB of gzip holding %d MiB: status %d, %d KiB allocated", len(packed)>>10, parts, status, allocated>>10)
				if status != fiber.StatusRequestEntityTooLarge || !strings.HasPrefix(answer, `{"error":"`) {
					t.Errorf("status %d answer %.120q, want 413 with an error object", status, answer)
				}
				if allocated > tc.mostBytes {
					t.Errorf("allocated %d KiB, want at most %d", allocated>>10, tc.mostBytes>>10)
				}
			})
		}
	}
}

func TestCompressedRequestsStillWork(t *testing.T) {
	loadGatewayConfig(t, "secret")
	// The process loads its config once, so an earlier test may own the secret.
	cfg := config.GetConfig()
	previous := cfg.GatewaySecret
	cfg.GatewaySecret = "secret"
	t.Cleanup(func() { cfg.GatewaySecret = previous })
	mem := storage.NewMemory()
	services.SetStorage(mem)
	t.Cleanup(func() { services.SetStorage(nil) })
	settings, _ := settingsAuditApp(t, NewKubernetesAdminController(newSettingsAuditService(t, "east", storage.NewMemory())), nil)
	middleware.SetGatewayAuthEnabled(true) // off in the settings app, which restores it
	other := fiber.New(fiber.Config{Immutable: true})
	RegisterGatewaySessionRoutes(other.Group("/api"))
	other.Post("/api/incidents", CreateIncident)

	for _, tc := range []struct {
		name, method, path, body string
		app                      *fiber.App
		status                   int
	}{
		{"login", http.MethodPost, "/api/auth/gateway-session", `{}`, other, fiber.StatusNoContent},
		{"settings", http.MethodPut, "/api/admin/kubernetes/agent-settings?cluster=east", `{"learning":{"logs":true}}`, settings, fiber.StatusOK},
		{"one incident", http.MethodPost, "/api/incidents", `{"Logs":"[ERROR] boom","ServiceName":"checkout"}`, other, fiber.StatusCreated},
		{"two incidents", http.MethodPost, "/api/incidents", `[{"Logs":"a"},{"Logs":"b"}]`, other, fiber.StatusCreated},
	} {
		status, answer := sendGzip(t, behindLimits(tc.app), tc.method, tc.path, gzipped(t, []byte(tc.body), 1), http.Header{"X-Gateway-Secret": {"secret"}})
		if status != tc.status {
			t.Errorf("%s: status %d %s, want %d", tc.name, status, answer, tc.status)
		}
	}
	if stored, err := mem.ListIncidents(0); err != nil || len(stored) != 3 {
		t.Fatalf("stored %d incidents (err %v), want 3", len(stored), err)
	}
}

// Amazon signs fields of the JSON document, so a signed message verifies
// whether it arrives plain or as gzip, and a changed one never does.
func TestSignedSNSMessageVerifiesBehindTheLimits(t *testing.T) {
	loadGatewayConfig(t, "secret")
	resetCertCache(t)
	fixture := newSigningFixture(t)
	fixture.serve(t)
	fields := confirmationFields()
	fields["Type"] = "Notification"
	fields["Message"] = `{"Logs":"[ERROR] boom","ServiceName":"checkout"}`
	delete(fields, "Token")
	delete(fields, "SubscribeURL")
	cfg := config.GetConfig()
	previous := cfg.Queue.SNS.TopicARN
	cfg.Queue.SNS.TopicARN = fields["TopicArn"]
	t.Cleanup(func() { cfg.Queue.SNS.TopicARN = previous })
	mem := storage.NewMemory()
	services.SetStorage(mem)
	t.Cleanup(func() { services.SetStorage(nil) })
	sns := fiber.New(fiber.Config{Immutable: true})
	sns.Post("/sns", SNS)
	app := behindLimits(sns)

	signed := fixture.sign(t, fields, "2")
	changed := bytes.Replace(signed, []byte("boom"), []byte("doom"), 1)
	if bytes.Equal(signed, changed) {
		t.Fatal("the changed message equals the signed one")
	}
	for _, tc := range []struct {
		name   string
		body   []byte
		status int
	}{{"signed", signed, fiber.StatusCreated}, {"changed", changed, fiber.StatusBadRequest}} {
		if status, answer := sendGzip(t, app, http.MethodPost, "/sns", gzipped(t, tc.body, 1), nil); status != tc.status {
			t.Errorf("%s gzip message: %d %s, want %d", tc.name, status, answer, tc.status)
		}
		resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/sns", bytes.NewReader(tc.body)), -1)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Errorf("%s plain message: %d, want %d", tc.name, resp.StatusCode, tc.status)
		}
	}
	if stored, err := mem.ListIncidents(0); err != nil || len(stored) != 2 {
		t.Fatalf("stored %d incidents (err %v), want 2", len(stored), err)
	}
}
