package controllers

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/storage"

	"github.com/gofiber/fiber/v2"
)

const (
	bombUnpackedMiB = 256
	// Room for the unpacked copy at the 4 MiB body limit, its growth and the
	// test's own request; far below what unpacking the whole body takes.
	bombAllocMiB = 24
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

// behindUnpackBody serves app behind the middleware, in the order the server
// mounts them.
func behindUnpackBody(app *fiber.App) *fiber.App {
	outer := fiber.New(fiber.Config{Immutable: true})
	outer.Use(middleware.UnpackBody())
	outer.Mount("/", app)
	return outer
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

	bomb := gzipped(t, make([]byte, 1<<20), bombUnpackedMiB)
	for _, tc := range []struct {
		name, method, path string
		app                *fiber.App
	}{
		{"login", http.MethodPost, "/api/auth/gateway-session", other},
		{"settings", http.MethodPut, "/api/admin/kubernetes/agent-settings?cluster=east", settings},
		{"incidents", http.MethodPost, "/api/incidents", other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := behindUnpackBody(tc.app)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			status, answer := sendGzip(t, app, tc.method, tc.path, bomb, nil)
			runtime.ReadMemStats(&after)
			allocated := (after.TotalAlloc - before.TotalAlloc) >> 20
			t.Logf("%d KiB of gzip holding %d MiB: status %d, %d MiB allocated", len(bomb)>>10, bombUnpackedMiB, status, allocated)
			if status != fiber.StatusRequestEntityTooLarge || !strings.HasPrefix(answer, `{"error":"`) {
				t.Errorf("status %d answer %.120q, want 413 with an error object", status, answer)
			}
			if allocated > bombAllocMiB {
				t.Errorf("allocated %d MiB, want at most %d", allocated, bombAllocMiB)
			}
		})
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
		status, answer := sendGzip(t, behindUnpackBody(tc.app), tc.method, tc.path, gzipped(t, []byte(tc.body), 1), http.Header{"X-Gateway-Secret": {"secret"}})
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
func TestSignedSNSMessageVerifiesBehindUnpackBody(t *testing.T) {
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
	app := behindUnpackBody(sns)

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
