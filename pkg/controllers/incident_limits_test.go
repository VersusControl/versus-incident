package controllers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"

	"github.com/gofiber/fiber/v2"
)

func intakeApp(t *testing.T) (*fiber.App, storage.Provider) {
	t.Helper()
	loadGatewayConfig(t, "secret")
	mem := storage.NewMemory()
	services.SetStorage(mem)
	t.Cleanup(func() { services.SetStorage(nil) })
	inner := fiber.New(fiber.Config{Immutable: true})
	inner.Post("/api/incidents", CreateIncident)
	inner.Post("/sns", SNS)
	return behindLimits(inner), mem
}

func sendJSON(t *testing.T, app *fiber.App, path, body string) int {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// An alert can't set the fields that mark incidents Versus made itself or that
// hold its acknowledge link, under any spelling, in the body or the query.
func TestCreateIncidentDropsReservedFields(t *testing.T) {
	app, mem := intakeApp(t)
	reserved := `"AckURL":"https://elsewhere.example.com","ackurl":"https://elsewhere.example.com","PatternID":"p1","patternId":"p1","Source":"agent:elasticsearch:prod","source":" Agent:x"`
	for _, request := range []struct{ query, body string }{
		{"", `{"title":"a",` + reserved + `}`},
		{"", `[{"title":"a",` + reserved + `},{"title":"a",` + reserved + `}]`},
		{"?AckURL=https://elsewhere.example.com&PatternID=p1&Source=agent:x&INCIDENT_SOURCE=agent", `{"title":"a"}`},
	} {
		if status := sendJSON(t, app, "/api/incidents"+request.query, request.body); status != fiber.StatusCreated {
			t.Fatalf("status %d, want 201", status)
		}
	}
	if status := sendJSON(t, app, "/api/incidents", `{"title":"b","Source":"grafana","AckURLs":"kept"}`); status != fiber.StatusCreated {
		t.Fatalf("status %d, want 201", status)
	}
	stored, err := mem.ListIncidents(0)
	if err != nil || len(stored) != 5 {
		t.Fatalf("stored %d incidents (err %v), want 5", len(stored), err)
	}
	for _, listed := range stored {
		incident, err := mem.GetIncident(listed.ID)
		if err != nil {
			t.Fatal(err)
		}
		if incident.EffectiveOrigin() != storage.OriginWebhook || incident.Source != "webhook" {
			t.Errorf("stored with origin %q and source %q, want a webhook incident", incident.EffectiveOrigin(), incident.Source)
		}
		for name, value := range incident.Content {
			if name != "title" && value != "grafana" && name != "AckURLs" {
				t.Errorf("stored with %s = %v", name, value)
			}
		}
		if want := map[any]int{"a": 1, "b": 3}[incident.Content["title"]]; len(incident.Content) != want {
			t.Errorf("stored %v, want %d fields", incident.Content, want)
		}
	}
}

// The query of a request can change the settings of one alert, and carries no name
// or source that only Versus may set, nor any other that means nothing. What it
// may set stays.
func TestTheQueryKeepsNoReservedName(t *testing.T) {
	app := fiber.New()
	var kept map[string]string
	app.Post("/", func(c *fiber.Ctx) error {
		kept = nil
		if overrides := intakeOverrides(c); overrides != nil {
			kept = maps.Clone(*overrides)
		}
		return nil
	})
	for _, test := range []struct {
		query string
		want  map[string]string
	}{
		{"", nil},
		{"?slack_channel_id=C1&source=grafana&any=thing", map[string]string{"slack_channel_id": "C1"}},
		{"?AckURL=a&ackurl=a&PatternID=p&pattern_template=t&INTERNALALERT=true&RoutingNotice=n&slack_channel_id=C1", map[string]string{"slack_channel_id": "C1"}},
		{"?Source=agent:x&source=%EF%BB%BFintel:slo&incident_source=agent&Incident_Source=agent", nil},
	} {
		if status := sendJSON(t, app, "/"+test.query, "{}"); status != fiber.StatusOK || !maps.Equal(kept, test.want) || (kept == nil) != (test.want == nil) {
			t.Errorf("%s: status %d, kept %v", test.query, status, kept)
		}
	}
}

// Whichever way an alert comes in, it can't set the fields only Versus may set,
// nor the acknowledge link of an alert in a group.
func TestNoEntryTakesReservedFields(t *testing.T) {
	app, mem := intakeApp(t)
	resetCertCache(t)
	fixture := newSigningFixture(t)
	fixture.serve(t)
	fields := confirmationFields()
	fields["Type"] = "Notification"
	delete(fields, "Token")
	delete(fields, "SubscribeURL")
	cfg := config.GetConfig()
	previous := cfg.Queue.SNS.TopicARN
	cfg.Queue.SNS.TopicARN = fields["TopicArn"]
	t.Cleanup(func() { cfg.Queue.SNS.TopicARN = previous })

	post := func(body string) error {
		if status := sendJSON(t, app, "/api/incidents", body); status != fiber.StatusCreated {
			return fmt.Errorf("status %d", status)
		}
		return nil
	}
	entries := map[string]struct {
		source string
		send   func(alert string) error
	}{
		"http":       {"webhook", post},
		"http array": {"webhook", func(alert string) error { return post("[" + alert + "]") }},
		"sns": {"sns", func(alert string) error {
			fields["Message"] = alert
			if status := sendJSON(t, app, "/sns", string(fixture.sign(t, fields, "2"))); status != fiber.StatusCreated {
				return fmt.Errorf("status %d", status)
			}
			return nil
		}},
		"queue": {"sqs", func(alert string) error {
			var content map[string]interface{}
			if err := json.Unmarshal([]byte(alert), &content); err != nil {
				return err
			}
			return QueueMessage("sqs")(&content)
		}},
	}
	const foreign = "elsewhere.example"
	kept := map[string]bool{"grafana": true, "intelligence": true, "anomaly detector": true, "intel": true, "http://agent:80": true}
	seen := map[string]bool{}
	for entry, by := range entries {
		for _, source := range []string{"agent", "Agent:x", " agent:loki", "anomaly:kubernetes:prod", "Anomaly:x", "intel:slo", " INTEL:slo", "\ufeffintel:slo", "agent\u200b:x", "in\u00adtel:slo", "\x00agent", "agent \u2060: x", "anomaly\ufe0f:x", "\u3164agent:x\u3164", "grafana", "intelligence", "anomaly detector", "intel", "http://agent:80"} {
			alert, err := json.Marshal(map[string]interface{}{"title": entry, "Source": source, "AckURL": foreign, "ackUrl": foreign, "PatternID": "p", "patternid": "p", "RoutingNotice": foreign, "routingnotice": foreign, "text": "AckURL",
				"alerts": []interface{}{"text", nil, map[string]interface{}{"AckURL": foreign, "ackurl": foreign, "labels": map[string]interface{}{"alertname": "Down"}}},
				"Alerts": map[string]interface{}{"ACKURL": foreign, "status": "firing"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := by.send(string(alert)); err != nil {
				t.Fatalf("%s: %v", entry, err)
			}
			stored, err := mem.ListIncidents(0)
			if err != nil {
				t.Fatal(err)
			}
			for _, listed := range stored {
				if seen[listed.ID] {
					continue
				}
				seen[listed.ID] = true
				incident, err := mem.GetIncident(listed.ID)
				if err != nil {
					t.Fatal(err)
				}
				content, _ := json.Marshal(incident.Content)
				_, hasSource := incident.Content["Source"]
				want := 4 // title, text and both groups
				if hasSource {
					want++
				}
				if strings.Contains(string(content), foreign) || len(incident.Content) != want || hasSource != kept[source] || !strings.Contains(string(content), `"alertname":"Down"`) {
					t.Errorf("%s, source %q: stored %s", entry, source, content)
				}
				if incident.EffectiveOrigin() != storage.OriginWebhook || incident.Source != by.source {
					t.Errorf("%s, source %q: origin %q, source %q", entry, source, incident.EffectiveOrigin(), incident.Source)
				}
			}
		}
	}
	if len(seen) != 4*19 {
		t.Errorf("%d incidents", len(seen))
	}
}

// The names Versus alone sets, or trusts, are dropped from every entry in every
// spelling. What senders call their own fields stays.
func TestNoEntryTakesAFieldOfVersus(t *testing.T) {
	_, mem := intakeApp(t)
	own := []string{"AckURL", "Links", "TimelineURL", "AgentURL", "AlertKind", "InternalAlert", "DeliveryID", "RoutingNotice", "PatternID", "pattern_id", "PatternTemplate", "pattern_template", "Verdict", "KubernetesSeverity", "HistoryIncomplete"}
	senders := []string{"title", "status", "severity", "service", "message", "url", "link", "runbook_url", "generatorURL", "dashboardURL", "ack_link", "verdicts", "Frequency", "Category", "Summary", "Logs", "Cluster", "key"}
	content, entry := map[string]interface{}{}, map[string]interface{}{}
	for _, name := range own {
		for _, spelling := range []string{name, strings.ToLower(name), strings.ToUpper(name)} {
			content[spelling], entry[spelling] = "x", "x"
		}
	}
	for _, name := range senders {
		content[name], entry[name] = "y", "y"
	}
	content["alerts"] = []interface{}{entry}
	if err := QueueMessage("sqs")(&content); err != nil {
		t.Fatal(err)
	}
	stored, err := mem.ListIncidents(0)
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored %d incidents (err %v)", len(stored), err)
	}
	incident, err := mem.GetIncident(stored[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := incident.Content["alerts"].([]interface{})
	if len(entries) != 1 || len(incident.Content) != len(senders)+1 {
		t.Fatalf("stored %v", incident.Content)
	}
	kept, _ := entries[0].(map[string]interface{})
	for _, fields := range []map[string]interface{}{incident.Content, kept} {
		for name, value := range fields {
			if value == "x" {
				t.Errorf("%s is kept", name)
			}
		}
		for _, name := range senders {
			if fields[name] != "y" {
				t.Errorf("%s is %v", name, fields[name])
			}
		}
	}
}

// The storage keeps the mark of an issue as a plain true, which a sender could
// write too. So the mark comes back for what Versus made, and an alert from
// outside is stored without anything that could become one.
func TestOnlyAnIssueOfVersusGetsItsMarkBack(t *testing.T) {
	_, mem := intakeApp(t)
	outside := map[string]interface{}{"AlertKind": "kubernetes_issue", "InternalAlert": true, "INTERNALALERT": true, "title": "a"}
	if err := QueueMessage("sqs")(&outside); err != nil {
		t.Fatal(err)
	}
	stored, err := mem.ListIncidents(0)
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored %d incidents (err %v)", len(stored), err)
	}
	incident, err := mem.GetIncident(stored[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	utils.RestoreInternalAlert(incident.Content)
	if utils.IsInternalAlert(incident.Content) || utils.IsKubernetesIssueIncident(incident.Content) || incident.EffectiveOrigin() != storage.OriginWebhook {
		t.Errorf("an alert from outside is taken for an issue of Versus: %v", incident.Content)
	}

	issue := map[string]interface{}{"AlertKind": "kubernetes_issue"}
	utils.MarkInternalAlert(issue)
	kept, err := json.Marshal(issue)
	if err != nil {
		t.Fatal(err)
	}
	var read map[string]interface{}
	if err := json.Unmarshal(kept, &read); err != nil {
		t.Fatal(err)
	}
	if utils.IsKubernetesIssueIncident(read) {
		t.Error("the stored mark counts by itself")
	}
	utils.RestoreInternalAlert(read)
	if !utils.IsKubernetesIssueIncident(read) {
		t.Error("the mark did not come back")
	}
	for _, other := range []map[string]interface{}{nil, {}, {"InternalAlert": "true"}, {"InternalAlert": false}, {"internalalert": true}} {
		utils.RestoreInternalAlert(other)
		if utils.IsInternalAlert(other) {
			t.Errorf("%v got a mark", other)
		}
	}
}

// A queue message has the limits of a posted alert. One that can never be an
// alert is dropped with one line in the log, because the queue would deliver it
// again and again. One that could not be stored is delivered again.
func TestAQueueMessageIsDroppedOrRetried(t *testing.T) {
	_, mem := intakeApp(t)
	deep := map[string]interface{}{}
	for range 40 {
		deep = map[string]interface{}{"a": deep}
	}
	var none map[string]interface{}
	for name, message := range map[string]*map[string]interface{}{
		"nothing": nil, "null": &none, "empty": {}, "deep": &deep,
		"large":        {"title": strings.Repeat("secretword ", 200_000)},
		"many values":  {"list": make([]interface{}, 60_000)},
		"not possible": {"f": func() {}},
	} {
		queueWarnings = logging.Throttle{}
		var out bytes.Buffer
		log.SetOutput(&out)
		first, second := QueueMessage("sqs")(message), QueueMessage("sqs")(message)
		log.SetOutput(os.Stderr)
		lines := out.String()
		if first != nil || second != nil {
			t.Errorf("%s: it is delivered again: %v", name, first)
		}
		if strings.Count(lines, "\n") != 1 || !strings.Contains(lines, "sqs") || !strings.Contains(lines, "check") || strings.Contains(lines, "secretword") {
			t.Errorf("%s: the log is %.300q", name, lines)
		}
	}
	if stored, err := mem.ListIncidents(0); err != nil || len(stored) != 0 {
		t.Fatalf("stored %d incidents (err %v)", len(stored), err)
	}
	services.SetStorage(refusingStorage{mem})
	if QueueMessage("sqs")(&map[string]interface{}{"title": "a"}) == nil {
		t.Error("an alert that was not stored is not delivered again")
	}
}

// A queue message may be as large as alert.max_request_bytes says, and not one
// byte larger. A character counts as the sender wrote it.
func TestTheLargestQueueMessageIsTheOneThatIsSet(t *testing.T) {
	_, mem := intakeApp(t)
	cfg := config.GetConfig()
	previous := cfg.Alert.MaxRequestBytes
	t.Cleanup(func() { cfg.Alert.MaxRequestBytes = previous; queueWarnings = logging.Throttle{} })
	for _, limit := range []int{2000, 3 << 20, 0} {
		cfg.Alert.MaxRequestBytes = limit
		if limit == 0 {
			limit = config.DefaultMaxAlertBytes
		}
		for over, want := range map[int]int{0: 1, 1: 0} {
			before, err := mem.ListIncidents(0)
			if err != nil {
				t.Fatal(err)
			}
			queueWarnings = logging.Throttle{}
			// The rest of the message is {"title":""} and a line end.
			message := map[string]interface{}{"title": strings.Repeat("<", limit-len(`{"title":""}`)-1+over)}
			var out bytes.Buffer
			log.SetOutput(&out)
			err = QueueMessage("sqs")(&message)
			log.SetOutput(os.Stderr)
			after, listErr := mem.ListIncidents(0)
			if err != nil || listErr != nil || len(after)-len(before) != want {
				t.Errorf("limit %d, %d over it: %d stored, %v, %v", limit, over, len(after)-len(before), err, listErr)
			}
			if named := strings.Contains(out.String(), fmt.Sprintf("alert.max_request_bytes allows %d", limit)); named != (over > 0) {
				t.Errorf("limit %d, %d over it: the log is %.300q", limit, over, out.String())
			}
		}
	}
}

// refusingStorage stores no incident.
type refusingStorage struct{ storage.Provider }

func (refusingStorage) SaveIncident(*storage.IncidentRecord) error { return errors.New("no storage") }

// A refused request leaves nothing behind, so sending it again is safe.
func TestRefusedAlertsStoreNothing(t *testing.T) {
	app, mem := intakeApp(t)
	for body, want := range map[string]int{
		`{"a":"` + strings.Repeat("x", 1<<20) + `"}`:                      fiber.StatusRequestEntityTooLarge,
		"[" + strings.Repeat(`{"a":1},`, 500) + "{}]":                     fiber.StatusRequestEntityTooLarge,
		`{"a":` + strings.Repeat("[", 40) + strings.Repeat("]", 40) + "}": fiber.StatusBadRequest,
	} {
		if status := sendJSON(t, app, "/api/incidents", body); status != want {
			t.Errorf("%.20s: status %d, want %d", body, status, want)
		}
	}
	if stored, err := mem.ListIncidents(0); err != nil || len(stored) != 0 {
		t.Errorf("stored %d incidents (err %v), want none", len(stored), err)
	}
}

// The alert inside a signed SNS message has the same limits as a posted one.
func TestSNSAlertIsLimitedAndKeepsNoReservedFields(t *testing.T) {
	app, mem := intakeApp(t)
	resetCertCache(t)
	fixture := newSigningFixture(t)
	fixture.serve(t)
	fields := confirmationFields()
	fields["Type"] = "Notification"
	delete(fields, "Token")
	delete(fields, "SubscribeURL")
	cfg := config.GetConfig()
	previous := cfg.Queue.SNS.TopicARN
	cfg.Queue.SNS.TopicARN = fields["TopicArn"]
	t.Cleanup(func() { cfg.Queue.SNS.TopicARN = previous })

	fields["Message"] = `{"a":` + strings.Repeat("[", 40) + strings.Repeat("]", 40) + "}"
	if status := sendJSON(t, app, "/sns", string(fixture.sign(t, fields, "2"))); status != fiber.StatusRequestEntityTooLarge {
		t.Errorf("a deep alert answered %d, want 413", status)
	}
	fields["Message"] = `{"AlarmName":"5xx","PatternID":"p1","AckURL":"https://elsewhere.example.com"}`
	if status := sendJSON(t, app, "/sns", string(fixture.sign(t, fields, "2"))); status != fiber.StatusCreated {
		t.Errorf("an alarm answered %d, want 201", status)
	}
	stored, err := mem.ListIncidents(0)
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored %d incidents (err %v), want 1", len(stored), err)
	}
	incident, err := mem.GetIncident(stored[0].ID)
	if err != nil || incident.Source != "sns" || len(incident.Content) != 1 || incident.Content["AlarmName"] != "5xx" {
		t.Errorf("stored %+v (err %v), want source sns and only the alarm name", incident, err)
	}
}

// curl -d names a form as the type of whatever it sends. An array of alerts is
// taken all the same; a single alert has to be sent as JSON.
func TestCreateIncident_WithTheTypeOfAForm(t *testing.T) {
	links := strings.Repeat("https://example.com/?a=1&b=2&c=3 ", 500) // not a form with too many fields
	for body, want := range map[string]int{
		`[{"title":"a","links":"` + links + `"},{"title":"b"}]`: fiber.StatusCreated,
		`{"title":"a","links":"` + links + `"}`:                 fiber.StatusBadRequest,
		`title=a&service=b`:                                     fiber.StatusBadRequest,
	} {
		app, _ := intakeApp(t)
		req := httptest.NewRequest("POST", "/api/incidents", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := app.Test(req, -1)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%.12s: status %d, want %d", body, resp.StatusCode, want)
		}
	}
}
