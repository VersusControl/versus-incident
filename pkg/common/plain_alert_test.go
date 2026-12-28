package common

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/logging"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
	"github.com/slack-go/slack"
)

const plainHost = "https://versus.example"

type notedSender interface {
	SendAlertWithNote(*m.Incident) (string, error)
}

type answer struct {
	status int
	body   string
	lost   bool // the request arrived, and its answer did not
	takes  time.Duration
}

// answeringService is a channel's service in the test's own process. It gives
// each request the next answer, then takes the rest.
type answeringService struct {
	answers  []answer
	requests []*http.Request
	bodies   []string
	answered int // the requests whose answer was read
}

func (s *answeringService) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := request.Context().Err(); err != nil {
		return nil, err // as a real connection does
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	s.requests, s.bodies = append(s.requests, request), append(s.bodies, string(body))
	next := answer{status: 200, body: `{"ok":true,"code":0,"status":0,"channel":"c","ts":"1"}`}
	if len(s.answers) > 0 {
		next, s.answers = s.answers[0], s.answers[1:]
	}
	if next.takes > 0 {
		select {
		case <-time.After(next.takes):
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
	}
	if next.lost {
		return nil, io.ErrUnexpectedEOF
	}
	s.answered++
	return &http.Response{StatusCode: next.status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(next.body)), Request: request}, nil
}

var alertChannels = []string{"slack", "telegram", "viber", "lark", "msteams", "msteams connector", "email"}

// channelWith is a channel whose service answers as given.
func channelWith(channel, template string, answers ...answer) (notedSender, *answeringService) {
	service := &answeringService{answers: answers}
	client := &http.Client{Transport: service}
	switch channel {
	case "slack":
		p := NewSlackProvider(config.SlackConfig{TemplatePath: template})
		p.client, p.publicHost = slack.New("x", slack.OptionHTTPClient(client)), plainHost
		return p, service
	case "telegram":
		p := NewTelegramProvider(config.TelegramConfig{TemplatePath: template}, config.ProxyConfig{})
		p.client, p.publicHost = client, plainHost
		return p, service
	case "viber":
		p := NewViberProvider(config.ViberConfig{TemplatePath: template}, config.ProxyConfig{})
		p.client, p.publicHost = client, plainHost
		return p, service
	case "lark":
		p := NewLarkProvider(config.LarkConfig{WebhookURL: "https://lark.example/hook", TemplatePath: template}, config.ProxyConfig{})
		p.client, p.publicHost = client, plainHost
		return p, service
	case "msteams", "msteams connector":
		address := "https://flow.example/hook"
		if channel != "msteams" {
			address = "https://team.webhook.office.com/hook"
		}
		p := NewMSTeamsProvider(config.MSTeamsConfig{PowerAutomateURL: address, TemplatePath: template})
		p.client, p.publicHost = client, plainHost
		return p, service
	}
	p := NewEmailProvider(config.EmailConfig{TemplatePath: template, To: "a@example.invalid", Username: "v@example.invalid"})
	p.publicHost = plainHost
	p.handOver = func(ctx context.Context, message []byte, _ []string) error {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://mail.example", bytes.NewReader(message))
		if err != nil {
			return err
		}
		reply, err := service.RoundTrip(request)
		if err != nil {
			return err
		}
		if reply.StatusCode != 200 {
			return &formatRefusal{"code 554", errors.New("the mail server answered with code 554")}
		}
		return nil
	}
	return p, service
}

// shown is all a request holds, decoded once.
func shown(channel, body string) string {
	switch channel {
	case "slack":
		form, _ := url.ParseQuery(body)
		text := form.Get("text") + form.Get("attachments")
		return html.UnescapeString(strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&", `\n`, "\n").Replace(text))
	case "email":
		head, text, _ := strings.Cut(body, "\r\n\r\n")
		if strings.Contains(head, "base64") {
			decoded, _ := base64.StdEncoding.DecodeString(strings.ReplaceAll(text, "\r\n", ""))
			text = string(decoded)
		}
		return head + "\n" + html.UnescapeString(text)
	}
	return html.UnescapeString(strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&", `\n`, "\n", `\\`, "").Replace(body))
}

func plainIncident(content map[string]interface{}) *m.Incident {
	return &m.Incident{ID: "42", Content: &content, DeliveryID: "d1"}
}

func logged(t *testing.T, run func()) string {
	t.Helper()
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	run()
	return out.String()
}

func forgetWarnings() {
	templateWarnings, failingPlaces.of = new(logging.Throttle), map[string]map[string]bool{}
}

// Whatever ends a template, the alert arrives once, with what is known of it,
// its links and a sentence that says it is short.
func TestAnAlertItsTemplateCannotShowIsSentShort(t *testing.T) {
	inRepository(t)
	const canary = "hunter2canary"
	content := map[string]interface{}{"alertname": "Checkout <is> *down*", "severity": "critical", "service": "checkout", "source": "sns", "value": canary, "AckURL": limitAckURL}
	templates := map[string]string{
		"a field of another type": userTemplate(t, "Start {{ .value.name }}"), "a value that is no list": userTemplate(t, "{{ range .value }}{{ . }}{{ end }}"),
		"a failing function": userTemplate(t, "{{ join .value .value }}"), "not valid": userTemplate(t, "{{ .value"), "missing": t.TempDir() + "/none.tmpl",
	}
	for _, channel := range alertChannels {
		for name, path := range templates {
			forgetWarnings()
			sender, service := channelWith(channel, path)
			lines := logged(t, func() {
				for range 2 {
					if note, err := sender.SendAlertWithNote(plainIncident(content)); err != nil || note != NoteShortVersion {
						t.Errorf("%s, %s: note %q, %v", channel, name, note, err)
					}
				}
			})
			if len(service.bodies) != 2 {
				t.Fatalf("%s, %s: %d requests for two alerts", channel, name, len(service.bodies))
			}
			text := shown(channel, service.bodies[0])
			for _, want := range []string{"Checkout <is>", "Status: Firing", "Severity: critical", "Service: checkout", "Source: sns", shortVersionText, plainHost + "/incidents/42", limitAckURL} {
				if !strings.Contains(text, want) {
					t.Errorf("%s, %s: %q is missing in:\n%s", channel, name, want, text)
				}
			}
			if !strings.HasPrefix(channel, "msteams") && strings.Contains(text, canary) {
				t.Errorf("%s, %s: an unknown field is shown", channel, name)
			}
			if strings.Count(lines, "\n") != 1 || !strings.Contains(lines, path) || strings.Contains(lines, canary) || strings.Contains(lines, "Checkout") {
				t.Errorf("%s, %s: the log is:\n%s", channel, name, lines)
			}
		}
		for name, incident := range map[string]*m.Incident{"no content": {ID: "42"}, "resolved": {ID: "42", Resolved: true}} {
			sender, service := channelWith(channel, templates["not valid"])
			if _, err := sender.SendAlertWithNote(incident); err != nil || len(service.bodies) != 1 {
				t.Errorf("%s, %s: %v", channel, name, err)
			}
			if incident.Resolved && !strings.Contains(shown(channel, service.bodies[0]), "Status: Resolved") {
				t.Errorf("%s: a resolved alert reads:\n%s", channel, shown(channel, service.bodies[0]))
			}
		}
	}
	forgetWarnings()
}

// The markup of an alert's own fields does not live in a short version.
func TestAShortVersionShowsUntrustedTextAsText(t *testing.T) {
	path := userTemplate(t, "{{ .title.x }}")
	title := "<!channel> [a](https://evil.example) <at id=all></at> " + strings.Repeat("**x**", 5000)
	for channel, live := range map[string][]string{"slack": {"<!channel>"}, "telegram": {"<at"}, "lark": {"](https://evil", "<at id"}, "msteams connector": {"a](https://evil"}} {
		sender, service := channelWith(channel, path)
		if _, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"title": title})); err != nil {
			t.Fatal(err)
		}
		checkLimits(t, channel, []byte(service.bodies[0]))
		body := service.bodies[0]
		if channel == "slack" {
			form, _ := url.ParseQuery(body)
			body = form.Get("attachments")
		}
		body = strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&").Replace(body)
		for _, bad := range live {
			if strings.Contains(body, bad) {
				t.Errorf("%s: %q is live in %.300s", channel, bad, body)
			}
		}
	}
	forgetWarnings()
}

// The sources Versus names for itself are left out, as in the full message.
func TestAShortVersionShowsOnlySourcesThatSaySomething(t *testing.T) {
	for source, want := range map[string]bool{"intel:slo": false, "anomaly:kubernetes:prod": false, "agent:loki-prod": true, "prometheus": true, "intel:slo-copy": true} {
		text := strings.Join(alertFacts(plainIncident(map[string]interface{}{"title": "Down", "Source": source})), "\n")
		if strings.Contains(text, "Source: "+source) != want || strings.Contains(text, "Source") != want {
			t.Errorf("%s: %q", source, text)
		}
	}
}

// A fact is one line of a bounded length, whatever the alert holds.
func TestFactsAreShortLines(t *testing.T) {
	long := strings.Repeat("a\nb ", 5000)
	for _, line := range alertFacts(plainIncident(map[string]interface{}{"title": long, "severity": long, "service": long, "source": long})) {
		if len(line) > maxFactChars+20 || strings.Contains(line, "\n") {
			t.Errorf("a line has %d bytes: %.80q", len(line), line)
		}
	}
}

// A plain message shows the acknowledge address its text already has only once.
func TestAPlainMessageShowsTheAcknowledgeAddressOnce(t *testing.T) {
	sender, service := channelWith("lark", userTemplate(t, "**Down** [Ack]({{ .AckURL }})"), formatAnswers["lark"][0])
	if _, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"AckURL": limitAckURL})); err != nil || len(service.bodies) != 2 {
		t.Fatalf("%d requests, %v", len(service.bodies), err)
	}
	if text := shown("lark", service.bodies[1]); strings.Count(text, limitAckURL) != 1 {
		t.Errorf("the message is %s", text)
	}
	forgetWarnings()
}

// A Teams workflow gets the kind of request its template makes.
func TestAShortVersionKeepsTheKindOfTeamsRequest(t *testing.T) {
	for text, card := range map[string]bool{"Down {{ .title.x }}": false, "**Down** {{ .title.x }}": true} {
		body, _ := teamsRequest(t, text, map[string]interface{}{"title": "Down", "status": "firing", "AckURL": limitAckURL})
		if _, plain := body["messageText"]; plain == card || !card && body["status"] != "firing" {
			t.Errorf("%q makes %v", text, body)
		}
	}
	forgetWarnings()
}

var formatAnswers = map[string][]answer{
	"slack": {{status: 200, body: `{"ok":false,"error":"invalid_blocks"}`}, {status: 200, body: `{"ok":false,"error":"msg_too_long"}`}, {status: 200, body: `{"ok":false,"error":"attachment_payload_limit_exceeded"}`}},
	"telegram": {{status: 400, body: `{"ok":false,"description":"Bad Request: can't parse entities: Unsupported start tag \"hunter2canary\""}`}, {status: 400, body: `{"ok":false,"description":"Bad Request: message is too long"}`}, {status: 400, body: `{"description":"Bad Request: ENTITIES_TOO_LONG"}`}, {status: 400, body: `{"description":"Bad Request: MESSAGE_TOO_LONG"}`}, {status: 400, body: `{"description":"Bad Request: MESSAGE_EMPTY"}`},
		{status: 400, body: `{"description":"Bad Request: message text is empty"}`}, {status: 400, body: `{"description":"Bad Request: text must be non-empty"}`}},
	"viber":             {{status: 200, body: `{"status":3,"status_message":"badData"}`}, {status: 413}},
	"lark":              {{status: 200, body: `{"code":230099,"msg":"Failed to create card content"}`}, {status: 413}, {status: 200, body: `{"code":9499,"msg":"Bad Request","data":{}}`}, {status: 400, body: `{"code":9499,"msg":"Bad Request"}`}, {status: 200, body: `{"code":9499,"msg":"odd"}`}},
	"msteams":           {{status: 400, body: `{"error":{"code":"TriggerInputSchemaMismatch"}}`}, {status: 413}},
	"msteams connector": {{status: 400, body: "Bad payload received by generic incoming webhook."}, {status: 200, body: "Webhook message delivery failed with error: Microsoft Teams endpoint returned HTTP error 413"}, {status: 200, body: "Webhook message delivery failed with error: returned HTTP error 400"}},
	"email":             {{status: 554}},
}

// A message a channel will never take is followed by one plain message, with
// the same text and links and a key of its own.
func TestARefusedFormattingIsSentOnceMoreAsPlainText(t *testing.T) {
	templates := map[string]string{"slack": "*Down* {{ .log }} <https://a.example|Runbook>", "telegram": `<b>Down</b> {{ .log }} <a href="https://a.example">Runbook</a>`,
		"viber": "Down {{ .log }}", "email": "<b>Down</b> {{ .log }}"}
	content := map[string]interface{}{"title": "Checkout", "log": "x <hunter2canary> & y", "AckURL": limitAckURL}
	for _, channel := range alertChannels {
		template := templates[channel]
		if template == "" {
			template = "**Down** {{ .log }} [Runbook](https://a.example)"
		}
		for _, refusal := range formatAnswers[channel] {
			forgetWarnings()
			path := userTemplate(t, template)
			sender, service := channelWith(channel, path, refusal)
			var note string
			var err error
			lines := logged(t, func() { note, err = sender.SendAlertWithNote(plainIncident(content)) })
			if err != nil || note != NotePlainText || len(service.bodies) != 2 {
				t.Errorf("%s, %v: %d requests, note %q, %v", channel, refusal, len(service.bodies), note, err)
				continue
			}
			text := shown(channel, service.bodies[1])
			wants := []string{plainVersionText, plainHost + "/incidents/42", limitAckURL}
			if channel == "viber" || channel == "email" {
				wants = append(wants, "Checkout", "Status: Firing")
			} else {
				wants = append(wants, "Down", "hunter2canary> & y", "Runbook: https://a.example")
			}
			for _, want := range wants {
				if strings.Count(text, want) != 1 {
					t.Errorf("%s: %q is there %d times in:\n%s", channel, want, strings.Count(text, want), text)
				}
			}
			if strings.Count(lines, "\n") != 1 || !strings.Contains(lines, path) || strings.Contains(lines, "hunter2canary") {
				t.Errorf("%s: the log is:\n%s", channel, lines)
			}
			second := service.bodies[1]
			var body map[string]any
			_ = json.Unmarshal([]byte(second), &body)
			form, _ := url.ParseQuery(second)
			if plain := map[string]bool{"slack": form.Get("attachments") == "" && form.Get("blocks") == "" && form.Get("mrkdwn") == "false" && !strings.Contains(form.Get("text"), "<"),
				"telegram": body["parse_mode"] == nil && body["text"] != nil, "lark": body["msg_type"] == "text", "viber": body["text"] != nil, "msteams": body["type"] == "AdaptiveCard" && body["text"] == nil,
				"msteams connector": len(body) == 1 && body["text"] != nil, "email": strings.Contains(second, "text/plain")}[channel]; !plain {
				t.Errorf("%s: the second message is not plain: %s", channel, second)
			}
			if channel == "lark" || strings.HasPrefix(channel, "msteams") {
				if first, again := service.requests[0].Header.Get("Idempotency-Key"), service.requests[1].Header.Get("Idempotency-Key"); first != "d1" || again != "d1-plain" {
					t.Errorf("%s: the keys are %q and %q", channel, first, again)
				}
			}
		}
	}
	forgetWarnings()
}

// Only a refusal of the message is followed by a second one. After any other
// answer, and after none, the first may have arrived or is sent again later.
func TestNoSecondMessageWhenTheFirstMayHaveArrived(t *testing.T) {
	path := userTemplate(t, "**Down** {{ .log }}")
	answers := map[string][]answer{
		"slack":             {{status: 200, body: `{"ok":false,"error":"channel_not_found"}`}, {status: 200, body: `{"ok":false,"error":"internal_error"}`}},
		"telegram":          {{status: 400, body: `{"ok":false,"description":"Bad Request: chat not found"}`}},
		"viber":             {{status: 200, body: `{"status":6}`}, {status: 502, body: `{"status":3}`}, {status: 500, body: `{"status":4}`}, {status: 200, body: `{"status":12}`}},
		"lark":              {{status: 200, body: `{"code":19021,"msg":"sign match fail"}`}, {status: 200, body: `{"code":11232}`}, {status: 200, body: `{"code":19001,"msg":"incoming webhook access token invalid"}`}, {status: 502, body: `{"code":230099}`}, {status: 502, body: `{"code":9499,"msg":"Bad Request"}`}, {status: 200, body: `{"code":9499,"msg":"too many request"}`}},
		"msteams connector": {{status: 200, body: "Webhook message delivery failed with error: Microsoft Teams endpoint returned HTTP error 502"}, {status: 200, body: "returned HTTP error 429"}},
	}
	for _, channel := range alertChannels {
		common := []answer{{lost: true}}
		if channel != "email" {
			common = append(common, answer{status: 400, body: "odd answer"}, answer{status: 429}, answer{status: 500}, answer{status: 503, body: "invalid_blocks can't parse"}, answer{status: 401}, answer{status: 403}, answer{status: 404})
		}
		for _, first := range append(common, answers[channel]...) {
			sender, service := channelWith(channel, path, first)
			note, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"log": "x"}))
			if err == nil || note != "" || len(service.bodies) != 1 {
				t.Errorf("%s, %+v: %d requests, note %q, %v", channel, first, len(service.bodies), note, err)
			}
		}
		// The plain message is not repeated either, and its error is the result.
		for _, second := range []answer{{lost: true}, formatAnswers[channel][0]} {
			sender, service := channelWith(channel, path, formatAnswers[channel][0], second)
			if note, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"log": "x"})); err == nil || note != "" || len(service.bodies) != 2 {
				t.Errorf("%s: %d requests, note %q, %v", channel, len(service.bodies), note, err)
			}
		}
	}
	for channel, pause := range map[string][]answer{
		"telegram":          {formatAnswers["telegram"][0], {status: 429}},
		"msteams connector": {{status: 200, body: "Microsoft Teams endpoint returned HTTP error 429"}},
		"msteams":           {{status: 429, body: "TriggerInputSchemaMismatch"}},
		"lark":              {{status: 429, body: `{"code":9499,"msg":"Bad Request"}`}},
		"viber":             {{status: 429, body: `{"status":3}`}},
	} {
		sender, service := channelWith(channel, path, pause...)
		var limited *core.RateLimitError
		if _, err := sender.SendAlertWithNote(plainIncident(nil)); !errors.As(err, &limited) || len(service.bodies) != len(pause) {
			t.Errorf("%s: the pause it asked for is lost: %v", channel, err)
		}
	}
	forgetWarnings()
}

// The error of a message Lark refuses as malformed says so, and asks for no
// later try. When Lark does not say why, the alert is sent again later.
func TestTheReasonOfALarkRefusalIsKept(t *testing.T) {
	path := userTemplate(t, "**Down**")
	for text, later := range map[string]bool{"Bad Request": false, "param invalid": false, "odd": true, "": true} {
		refusal := answer{status: 200, body: `{"code":9499,"msg":"` + text + `"}`}
		sender, service := channelWith("lark", path, refusal, refusal)
		_, err := sender.SendAlertWithNote(plainIncident(nil))
		var limited *core.RateLimitError
		if err == nil || errors.As(err, &limited) != later || !strings.Contains(err.Error(), refusal.body) || len(service.bodies) != 2 {
			t.Errorf("%q: %d requests, %v", text, len(service.bodies), err)
		}
	}
	forgetWarnings()
}

// A workflow can answer with the text of the alert. Its status says whether it
// took the message.
func TestATeamsWorkflowThatRepeatsTheAlertTookIt(t *testing.T) {
	for _, body := range []string{"Checkout: HTTP error 400", "HTTP error 413", "HTTP error 429", "HTTP error 500", "message delivery failed"} {
		sender, service := channelWith("msteams", userTemplate(t, "**Down** {{ .log }}"), answer{status: 202, body: body})
		if note, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"log": body})); err != nil || note != "" || len(service.bodies) != 1 {
			t.Errorf("%q: %d requests, note %q, %v", body, len(service.bodies), note, err)
		}
	}
}

// A tag in an alert's text must not reach Lark as one, such as a mention of
// everybody.
func TestAPlainLarkMessageHasNoLiveTag(t *testing.T) {
	template := userTemplate(t, "**Down** {{ escapeLark .log }} {{ .log }}")
	const tag = "<at id=all></at> <at user_id=\"all\">x</at>"
	sender, service := channelWith("lark", template, formatAnswers["lark"][0])
	if _, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"title": tag, "log": tag})); err != nil || len(service.bodies) != 2 {
		t.Fatalf("%d requests, %v", len(service.bodies), err)
	}
	short, stopped := channelWith("lark", template, formatAnswers["lark"][0])
	if _, err := short.(ShortSender).SendShortVersion(plainIncident(map[string]interface{}{"title": tag})); err != nil || len(stopped.bodies) != 2 {
		t.Fatalf("%d requests, %v", len(stopped.bodies), err)
	}
	for _, body := range []string{service.bodies[1], stopped.bodies[1]} {
		var sent struct {
			Content struct{ Text string }
		}
		if err := json.Unmarshal([]byte(body), &sent); err != nil {
			t.Fatal(err)
		}
		if text := sent.Content.Text; text == "" || strings.Contains(text, "<at") || strings.Contains(text, "</at") || !strings.Contains(text, "at id=all") {
			t.Errorf("the message is %q", text)
		}
	}
	forgetWarnings()
}

// A short version that a channel refuses is still a short version when it is
// sent as plain text.
func TestARefusedShortVersionKeepsItsNote(t *testing.T) {
	for _, channel := range alertChannels {
		sender, service := channelWith(channel, userTemplate(t, "**{{ .title.x }}**"), formatAnswers[channel][0])
		if note, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"title": "Down"})); err != nil || note != NoteShortVersion || len(service.bodies) != 2 {
			t.Errorf("%s: %d requests, note %q, %v", channel, len(service.bodies), note, err)
		}
	}
	forgetWarnings()
}

// SendShortVersion never runs a template and shows only what is known of any
// alert.
func TestAShortVersionIsSentWithoutTheTemplate(t *testing.T) {
	inRepository(t)
	const canary = "hunter2canary"
	for _, channel := range alertChannels {
		for name, path := range map[string]string{"a template that would fail": userTemplate(t, "{{ .x.y.z }}"), "no template": "none"} {
			content := map[string]interface{}{"title": "Checkout <is> down", "severity": "high", "x": canary, "AckURL": limitAckURL}
			sender, service := channelWith(channel, path)
			lines := logged(t, func() {
				if note, err := sender.(ShortSender).SendShortVersion(plainIncident(content)); err != nil || note != NoteStopped || len(service.bodies) != 1 {
					t.Errorf("%s, %s: %d requests, note %q, %v", channel, name, len(service.bodies), note, err)
				}
			})
			if lines != "" {
				t.Errorf("%s, %s: the log is %s", channel, name, lines)
			}
			text := shown(channel, service.bodies[0])
			for _, want := range []string{"Checkout <is> down", "Status: Firing", "Severity: high", stoppedText, plainHost + "/incidents/42", limitAckURL} {
				if !strings.Contains(text, want) {
					t.Errorf("%s, %s: %q is missing in:\n%s", channel, name, want, text)
				}
			}
			if strings.Contains(text, canary) {
				t.Errorf("%s, %s: an unknown field is shown", channel, name)
			}
			if channel == "lark" || strings.HasPrefix(channel, "msteams") {
				if key := service.requests[0].Header.Get("Idempotency-Key"); key != "d1" {
					t.Errorf("%s: the key is %q", channel, key)
				}
			}
		}
		sender, service := channelWith(channel, "none", answer{lost: true})
		if note, err := sender.(ShortSender).SendShortVersion(plainIncident(nil)); err == nil || note != "" || len(service.bodies) != 1 {
			t.Errorf("%s: %d requests, note %q, %v", channel, len(service.bodies), note, err)
		}
	}
	// A workflow gets the kind of request its template makes.
	for text, card := range map[string]bool{"Down {{ .x }}": false, "**Down** {{ .x }}": true} {
		sender, service := channelWith("msteams", userTemplate(t, text))
		if _, err := sender.(ShortSender).SendShortVersion(plainIncident(nil)); err != nil || strings.Contains(service.bodies[0], "AdaptiveCard") != card {
			t.Errorf("%q: %v, %v", text, service.bodies, err)
		}
	}
	// Slack shows an issue's acknowledge address only when it leads to Versus.
	issue := map[string]interface{}{"AlertKind": "kubernetes_issue", "title": "Down", "AckURL": "https://other.example/ack"}
	utils.MarkInternalAlert(issue)
	sender, service := channelWith("slack", "none")
	if _, err := sender.(ShortSender).SendShortVersion(plainIncident(issue)); err != nil || strings.Contains(shown("slack", service.bodies[0]), "other.example") {
		t.Errorf("%v, %v", service.bodies, err)
	}
	forgetWarnings()
}

// One line for each place in a template, whatever the values that fail there.
func TestAFailingPlaceIsLoggedOnce(t *testing.T) {
	path := userTemplate(t, "{{ if .b }}{{ .b.x }}{{ end }}{{ upper .a }}")
	sender, _ := channelWith("viber", path)
	send := func(content map[string]interface{}) {
		if _, err := sender.SendAlertWithNote(plainIncident(content)); err != nil {
			t.Error(err)
		}
	}
	lines := logged(t, func() {
		for range 3 {
			for _, value := range []interface{}{7.5, true, []interface{}{1}, map[string]interface{}{}} {
				send(map[string]interface{}{"a": value})
				send(map[string]interface{}{"b": "text"})
				send(map[string]interface{}{"a": "fine"})
			}
		}
	})
	if strings.Count(lines, "WARN") != 2 || strings.Count(lines, "<.a>") != 1 || strings.Count(lines, "<.b.x>") != 1 {
		t.Errorf("the log is:\n%s", lines)
	}
	forgetWarnings()
}

// An acknowledge address Slack must not show for a Kubernetes issue is not in
// the plain message either.
func TestAPlainSlackMessageHasOnlyACheckedAcknowledgeLink(t *testing.T) {
	inRepository(t)
	for _, tc := range []struct {
		address string
		want    bool
	}{{plainHost + "/ack/1", true}, {"https://other.example/ack/1", false}} {
		content := map[string]interface{}{"AlertKind": "kubernetes_issue", "AlertName": "Down", "AckURL": tc.address}
		utils.MarkInternalAlert(content)
		sender, service := channelWith("slack", "none", formatAnswers["slack"][0])
		if _, err := sender.SendAlertWithNote(plainIncident(content)); err != nil || len(service.bodies) != 2 {
			t.Fatalf("%d requests, %v", len(service.bodies), err)
		}
		if got := strings.Contains(shown("slack", service.bodies[1]), tc.address); got != tc.want {
			t.Errorf("%s: shown is %v", tc.address, got)
		}
	}
	forgetWarnings()
}

// A mail refused after its text is refused as it is; one refused before it is
// not.
func TestOnlyARefusedMailTextIsSentPlain(t *testing.T) {
	for command, want := range map[string]bool{".": true, "MAIL": false, "AUTH": false} {
		for _, code := range []string{"554", "451"} {
			provider := &EmailProvider{smtpHost: "127.0.0.1", username: "u@example.invalid", password: "p"}
			err := provider.mail(smtpTo(t, func(line string) string {
				if strings.HasPrefix(line, command) {
					return code + " no"
				}
				return ""
			}), []byte("Subject: x\r\n\r\nhello\r\n"), []string{"a@example.invalid"})
			var refused *formatRefusal
			if err == nil || errors.As(err, &refused) != (want && code == "554") {
				t.Errorf("%s answered with %s: %v", command, code, err)
			}
		}
	}
	for _, key := range []string{"failed to close data connection", "failed to set sender", "failed to authenticate"} {
		mailWarnings.Forget(key)
	}
}

// replaced calls visit with a copy of value for every place in it, in which
// that place holds other.
func replaced(value, other interface{}, visit func(interface{})) {
	visit(other)
	switch v := value.(type) {
	case map[string]interface{}:
		for name, item := range v {
			replaced(item, other, func(changed interface{}) {
				copied := maps.Clone(v)
				copied[name] = changed
				visit(copied)
			})
		}
	case []interface{}:
		for i, item := range v {
			replaced(item, other, func(changed interface{}) {
				copied := slices.Clone(v)
				copied[i] = changed
				visit(copied)
			})
		}
	}
}

// The shipped templates show an alert with a value of a wrong type at any
// place, and need no short version.
func TestShippedTemplatesTakeAnyType(t *testing.T) {
	inRepository(t)
	alert := map[string]interface{}{"status": "firing", "startsAt": "x", "generatorURL": "https://a.example", "AckURL": limitAckURL,
		"labels": map[string]interface{}{"alertname": "A", "severity": "warning", "pod": "p"}, "annotations": map[string]interface{}{"description": "d", "runbook_url": "https://r.example"}}
	payloads := []map[string]interface{}{
		{"receiver": "v", "commonAnnotations": map[string]interface{}{"dashboardURL": "g"}, "alerts": []interface{}{alert}},
		{"receiver": "v", "alerts": []interface{}{alert}},
		{"log": "error", "level": "warn", "date": 1.5, "time": "t", "kubernetes": map[string]interface{}{"pod_name": "p", "namespace_name": "n", "container_name": "c", "host": "h", "labels": map[string]interface{}{"app": "x"}}},
		{"AlarmName": "a", "AlarmArn": "arn:aws:cloudwatch:eu-west-1:1:alarm:x", "NewStateValue": "ALARM", "NewStateReason": "r", "AlarmDescription": "d", "AWSAccountId": "1", "StateChangeTime": "t", "Trigger": map[string]interface{}{"MetricName": "CPU", "Namespace": "N", "Dimensions": []interface{}{map[string]interface{}{"name": "n", "value": "v"}}}},
		{"action": "created", "project_slug": "s", "message": "m", "url": "u", "data": map[string]interface{}{"issue": map[string]interface{}{"id": "1", "title": "t", "culprit": "c", "level": "error", "web_url": "w", "project": map[string]interface{}{"slug": "s"}, "metadata": map[string]interface{}{"value": "v"}}}, "event": map[string]interface{}{"event_id": "1", "title": "t", "level": "error", "logentry": map[string]interface{}{"formatted": "f"}}},
		{"PatternID": "p1", "Source": "agent:loki", "AlertName": "Down", "Summary": "s", "Severity": "high", "Verdict": "spike", "Category": "c", "ServiceName": "s", "Confidence": 0.8, "Frequency": 3, "Baseline": 0.5, "PatternTemplate": "t", "Suggestions": []interface{}{"a"}, "Logs": "l", "AckURL": limitAckURL},
	}
	issue := map[string]interface{}{"AlertKind": "kubernetes_issue", "AlertName": "Down", "Severity": "critical", "KubernetesSeverity": "critical", "Cluster": "c", "Namespace": "n", "WorkloadKind": "Deployment", "Workload": "w",
		"Affected": "a", "BrokeAt": "b", "BrokeAgo": "c", "Evidence": []interface{}{"e"}, "Changes": []interface{}{"c"}, "HistoryIncomplete": true, "AckURL": limitAckURL,
		"Links": []interface{}{map[string]interface{}{"id": "a", "label": "Open", "url": plainHost + "/x"}}}
	utils.MarkInternalAlert(issue)
	payloads = append(payloads, issue)
	for _, channel := range []string{"slack", "telegram", "viber", "lark", "msteams", "email"} {
		sender, _ := channelWith(channel, "config/"+channel+"_message.tmpl")
		for _, payload := range payloads {
			for _, other := range []interface{}{nil, "text", "", 7.5, 7, true, false, []interface{}{}, []interface{}{"a", nil, 1.0}, map[string]interface{}{}, map[string]interface{}{"a": 1.0}, json.Number("3")} {
				replaced(payload, other, func(changed interface{}) {
					content, ok := changed.(map[string]interface{})
					if !ok {
						return
					}
					lines := ""
					var note string
					var err error
					forgetWarnings()
					lines = logged(t, func() { note, err = sender.SendAlertWithNote(plainIncident(content)) })
					if err != nil || note != "" {
						t.Errorf("%s, %v: note %q, %v\n%s", channel, changed, note, err, lines)
					}
				})
			}
		}
	}
	// A webhook whose alerts are only texts still shows them.
	sender, service := channelWith("slack", "config/slack_message.tmpl")
	if _, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"receiver": "v", "alerts": []interface{}{"the disk is full"}})); err != nil || !strings.Contains(shown("slack", service.bodies[0]), "the disk is full") {
		t.Errorf("%v: %v", err, service.bodies)
	}
}

// The error of a template says where and why, and never what the alert holds.
func TestTemplateErrorsHoldNoAlertText(t *testing.T) {
	const canary = "hunter2canary"
	for text, want := range map[string]string{
		"{{ .v.name }}": "can't evaluate field name in type", "{{ range .v }}{{ end }}": "range can't iterate over", "{{ split .n \"\" }}": "wrong type for value; expected string",
		"{{ dict .v }}": "error calling dict", "{{ template \"none\" }}": "", "{{ if .v }}{{ .n.x.y }}{{ end }}": "can't evaluate field x",
	} {
		tmpl, err := parseAlertTemplate(userTemplate(t, text))
		if err != nil {
			t.Fatal(err)
		}
		_, err = executeAlertTemplate(tmpl, map[string]interface{}{"v": canary, "n": 7.5})
		if err == nil {
			t.Fatalf("%s does not fail", text)
		}
		if got := templateErrorText(err); strings.Contains(got, canary) || !strings.Contains(got, want) || !strings.Contains(got, "own.tmpl:1") && want != "" {
			t.Errorf("%s: %q, want %q", text, got, want)
		}
	}
	if err := withoutPanic(func() error { panic(canary) }); err == nil || strings.Contains(templateErrorText(err), canary) {
		t.Errorf("a panic gives %v", err)
	}
	for _, text := range []string{"odd: ", `template: own.tmpl:1:3: executing "own.tmpl" at <.v>: odd: `} {
		if got := templateErrorText(errors.New(text + canary)); strings.Contains(got, canary) {
			t.Error(got)
		}
	}
}
