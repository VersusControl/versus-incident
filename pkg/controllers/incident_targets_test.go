package controllers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/config"

	"github.com/gofiber/fiber/v2"
)

// useLarkTargets sends to two local webhooks: the default one and "dev".
func useLarkTargets(t *testing.T) (byDefault, dev *atomic.Int32) {
	t.Helper()
	count := func() (*atomic.Int32, string) {
		received := new(atomic.Int32)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			received.Add(1)
			_, _ = w.Write([]byte(`{"code":0}`))
		}))
		t.Cleanup(server.Close)
		return received, server.URL
	}
	byDefault, defaultURL := count()
	dev, devURL := count()
	template := filepath.Join(t.TempDir(), "lark.tmpl")
	if err := os.WriteFile(template, []byte("alert"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.GetConfig()
	previous := cfg.Alert
	cfg.Alert.Lark = config.LarkConfig{Enable: true, WebhookURL: defaultURL, OtherWebhookURLs: map[string]string{"dev": devURL}, TemplatePath: template}
	t.Cleanup(func() { cfg.Alert = previous })
	return byDefault, dev
}

// An alert for a target the config does not list is stored and sent to the
// default one, and the incident says so. The answer says so only when senders
// need a token.
func TestAlertForUnlistedTargetGoesToTheDefault(t *testing.T) {
	app, mem := intakeApp(t)
	byDefault, dev := useLarkTargets(t)
	send := func(target, body string) map[string]any {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/incidents?lark_other_webhook_url="+url.QueryEscape(target), strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req, -1)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var answer map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil || resp.StatusCode != fiber.StatusCreated {
			t.Fatalf("status %d, err %v", resp.StatusCode, err)
		}
		return answer
	}

	answer := send("dev", `{"title":"a","RoutingNotice":"from the sender"}`)
	if byDefault.Load() != 0 || dev.Load() != 1 || answer["routing_notice"] != nil {
		t.Errorf("a listed target: default got %d, dev got %d, answer %v", byDefault.Load(), dev.Load(), answer)
	}
	incident, err := mem.GetIncident(answer["incident_id"].(string))
	if err != nil || incident.Content["RoutingNotice"] != nil {
		t.Errorf("a listed target left a notice: %+v (err %v)", incident, err)
	}

	const elsewhere = "https://elsewhere.example.net/hook"
	answer = send(elsewhere, `{"title":"b"}`)
	if byDefault.Load() != 1 || dev.Load() != 1 || answer["notify_status"] != "sent" {
		t.Errorf("an unlisted target: default got %d, dev got %d, answer %v", byDefault.Load(), dev.Load(), answer)
	}
	if _, told := answer["routing_notice"]; told {
		t.Errorf("no token is needed, but the answer tells the target is not configured: %v", answer)
	}
	incident, err = mem.GetIncident(answer["incident_id"].(string))
	if err != nil || incident.Content["RoutingNotice"] == nil {
		t.Errorf("stored %+v (err %v), want the notice", incident, err)
	}

	config.GetConfig().Alert.Tokens = []string{"alert-token-0123456789"}
	answer = send(elsewhere, `{"title":"c"}`)
	notice, _ := answer["routing_notice"].(string)
	if !strings.Contains(notice, "lark_other_webhook_url") || !strings.Contains(notice, "alert.lark.other_webhook_urls") || strings.Contains(notice, elsewhere) {
		t.Errorf("notice %q", notice)
	}
	incident, err = mem.GetIncident(answer["incident_id"].(string))
	if err != nil || incident.Content["RoutingNotice"] != notice {
		t.Errorf("stored %+v (err %v), want the notice", incident, err)
	}
}

// An alert is stored even when the channel it asks for has no default target.
func TestAlertForUnlistedTargetWithoutDefaultIsStored(t *testing.T) {
	app, mem := intakeApp(t)
	useLarkTargets(t)
	config.GetConfig().Alert.Lark.WebhookURL = ""
	if status := sendJSON(t, app, "/api/incidents?lark_other_webhook_url=elsewhere", `{"title":"a"}`); status != fiber.StatusCreated {
		t.Errorf("status %d, want 201", status)
	}
	if stored, err := mem.ListIncidents(0); err != nil || len(stored) != 1 {
		t.Errorf("stored %d incidents (err %v), want 1", len(stored), err)
	}
}

// The parameters on the SNS endpoint follow the same rule: the signature
// covers the message, not the URL.
func TestSNSAlertForUnlistedTargetGoesToTheDefault(t *testing.T) {
	app, mem := intakeApp(t)
	byDefault, _ := useLarkTargets(t)
	resetCertCache(t)
	fixture := newSigningFixture(t)
	fixture.serve(t)
	fields := confirmationFields()
	fields["Type"] = "Notification"
	delete(fields, "Token")
	delete(fields, "SubscribeURL")
	fields["Message"] = `{"AlarmName":"5xx"}`
	cfg := config.GetConfig()
	previous := cfg.Queue.SNS.TopicARN
	cfg.Queue.SNS.TopicARN = fields["TopicArn"]
	t.Cleanup(func() { cfg.Queue.SNS.TopicARN = previous })

	// The endpoint takes no token, so its answer never holds the notice.
	config.GetConfig().Alert.Tokens = []string{"alert-token-0123456789"}
	req := httptest.NewRequest("POST", "/sns?lark_other_webhook_url=https://elsewhere.example.net", strings.NewReader(string(fixture.sign(t, fields, "2"))))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var answer map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil || resp.StatusCode != fiber.StatusCreated || answer["routing_notice"] != nil {
		t.Fatalf("status %d, answer %v (err %v); want 201 without the notice", resp.StatusCode, answer, err)
	}
	stored, err := mem.ListIncidents(0)
	if err != nil || len(stored) != 1 || byDefault.Load() != 1 {
		t.Fatalf("stored %d (err %v), default got %d; want 1 and 1", len(stored), err, byDefault.Load())
	}
	if incident, err := mem.GetIncident(stored[0].ID); err != nil || incident.Content["RoutingNotice"] == nil {
		t.Errorf("stored %+v (err %v), want a notice", incident, err)
	}
}
