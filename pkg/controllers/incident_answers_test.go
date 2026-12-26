package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/storage"

	"github.com/gofiber/fiber/v2"
)

// brokenStore refuses every new incident with an error nobody outside may see.
type brokenStore struct {
	storage.Provider
	storage.PendingDeliveryStore
}

var errBroken = errors.New(`write /secret/data: disk full`)

func (brokenStore) SaveIncident(*storage.IncidentRecord) error { return errBroken }

func (brokenStore) AddIncidents(context.Context, []*storage.IncidentRecord, []*storage.PendingDelivery, storage.DeliveryHold) error {
	return errBroken
}

func (brokenStore) RecordDelivery(context.Context, storage.DeliveryRef, storage.IncidentDelivery, *storage.PendingDelivery, storage.DeliveryHold) error {
	return errBroken
}

// pickyStore takes only some alerts.
type pickyStore struct {
	storage.Provider
	storage.PendingDeliveryStore
}

func (s pickyStore) AddIncidents(ctx context.Context, recs []*storage.IncidentRecord, pending []*storage.PendingDelivery, hold storage.DeliveryHold) error {
	for _, rec := range recs {
		if rec.Title != "taken" {
			return errBroken
		}
	}
	return s.PendingDeliveryStore.AddIncidents(ctx, recs, pending, hold)
}

func postAlert(t *testing.T, app *fiber.App, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer := map[string]any{}
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, answer
}

// One entry that is no alert gets its own error, in its place, and the others
// are taken.
func TestCreateIncident_BadEntryFailsAlone(t *testing.T) {
	app, mem := intakeApp(t)
	status, answer := postAlert(t, app, "/api/incidents", `[{"title":"a"}, 7, {"title":"b"}, null, "x"]`)
	entries, _ := answer["incidents"].([]any)
	if status != fiber.StatusCreated || answer["count"] != 2.0 || len(entries) != 5 {
		t.Fatalf("answered %d %v", status, answer)
	}
	for i, wantsError := range []bool{false, true, false, true, true} {
		entry := entries[i].(map[string]any)
		if (entry["error"] != nil) != wantsError || (entry["incident_id"] != nil) == wantsError {
			t.Errorf("entry %d = %v", i, entry)
		}
	}
	if stored, err := mem.ListIncidents(0); err != nil || len(stored) != 2 {
		t.Fatalf("stored %d (%v), want 2", len(stored), err)
	}
	for _, body := range []string{`[1, 2]`, `null`, `[]`, `7`} {
		if status, answer := postAlert(t, app, "/api/incidents", body); status != fiber.StatusBadRequest {
			t.Errorf("%s answered %d %v, want 400", body, status, answer)
		}
	}
}

// An alert that reached a channel is accepted although it could not be stored,
// so the sender does not send it five times. One that reached nothing is an
// error. No answer shows what the storage said.
func TestCreateIncident_AnswersForAStorageThatFails(t *testing.T) {
	app, mem := intakeApp(t)
	services.SetStorage(brokenStore{mem, mem.(storage.PendingDeliveryStore)})
	for _, body := range []string{`{"title":"a"}`, `[{"title":"a"},{"title":"b"}]`} {
		status, answer := postAlert(t, app, "/api/incidents", body)
		if text, _ := answer["error"].(string); status != fiber.StatusInternalServerError || !strings.Contains(text, "Send it again") || strings.Contains(text, "secret") {
			t.Errorf("nothing sent: answered %d %v", status, answer)
		}
	}

	received := chatServer(t)
	status, answer := postAlert(t, app, "/api/incidents", `{"title":"a"}`)
	if status != fiber.StatusCreated || answer["stored"] != false || answer["incident_id"] != nil || answer["notify_status"] != "sent" {
		t.Errorf("sent: answered %d %v, want 201 and not stored", status, answer)
	}
	status, answer = postAlert(t, app, "/api/incidents", `[{"title":"a"},{"title":"b"}]`)
	if entries, _ := answer["incidents"].([]any); status != fiber.StatusCreated || len(entries) != 2 || entries[1].(map[string]any)["stored"] != false {
		t.Errorf("sent: answered %d %v, want 201 and not stored", status, answer)
	}
	if got := received.Load(); got != 3 {
		t.Errorf("the channel got %d alerts, want 3", got)
	}

	// One that is not accepted fails the request, which says how each went.
	services.SetStorage(pickyStore{mem, mem.(storage.PendingDeliveryStore)})
	config.GetConfig().Alert.Lark.Enable = false
	status, answer = postAlert(t, app, "/api/incidents", `[{"title":"taken"},{"title":"refused"}]`)
	entries, _ := answer["incidents"].([]any)
	if status != fiber.StatusInternalServerError || len(entries) != 2 || entries[0].(map[string]any)["incident_id"] == nil || entries[1].(map[string]any)["error"] == nil {
		t.Errorf("one refused: answered %d %v, want 500 and a result for each", status, answer)
	}
}

// The network of an IPv6 sender counts as one, and a header changes nothing.
func TestSenderOf(t *testing.T) {
	app := fiber.New()
	var got string
	app.Get("/", func(c *fiber.Ctx) error { got = senderOf(c); return nil })
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	if _, err := app.Test(req); err != nil {
		t.Fatal(err)
	}
	if got != "0.0.0.0" {
		t.Errorf("sender = %q, want the address of the connection", got)
	}
	for ip, want := range map[string]string{
		"192.0.2.7": "192.0.2.7", "::ffff:192.0.2.7": "192.0.2.7",
		"2001:db8:1:2::3": "2001:db8:1::/48", "2001:db8:1:ffff::4": "2001:db8:1::/48", "2001:db8:2::3": "2001:db8:2::/48",
	} {
		if got := networkOf(ip); got != want {
			t.Errorf("the sender of %s is %q, want %q", ip, got, want)
		}
	}
}

func chatConfig(t *testing.T, url, template string) {
	t.Helper()
	cfg := config.GetConfig()
	previous := cfg.Alert
	t.Cleanup(func() { cfg.Alert = previous })
	cfg.Alert.Lark = config.LarkConfig{Enable: true, WebhookURL: url, TemplatePath: template}
}

// chatServer turns on one channel and counts what it gets.
func chatServer(t *testing.T) *atomic.Int32 {
	t.Helper()
	template := filepath.Join(t.TempDir(), "alert.tmpl")
	if err := os.WriteFile(template, []byte(`{{.title}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	received := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { received.Add(1) }))
	t.Cleanup(server.Close)
	chatConfig(t, server.URL, template)
	return received
}
