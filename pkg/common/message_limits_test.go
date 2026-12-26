package common

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	mailpkg "net/mail"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
	"github.com/slack-go/slack"
)

// lastRequest answers every request in the test's own process and keeps the
// body of the last one.
type lastRequest struct{ body []byte }

func (r *lastRequest) RoundTrip(req *http.Request) (*http.Response, error) {
	var err error
	if r.body, err = io.ReadAll(req.Body); err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"ok":true,"code":0,"status":0,"channel":"c","ts":"1"}`)), Request: req}, nil
}

const limitAckURL = "https://versus.example/api/ack/42?token=a&n=1"

// userTemplate writes a template of the user's own, which escapes nothing and
// knows no limit.
func userTemplate(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "own.tmpl")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// inRepository runs the test where the shipped templates' paths start.
func inRepository(t *testing.T) { t.Helper(); t.Chdir("../..") }

func utf16Length(s string) int { return len(utf16.Encode([]rune(s))) }

// sent is one message as its channel gets it.
type sent struct {
	text    string // all the text of the message
	request []byte
	button  bool
}

// sendVia sends an alert through a channel and checks its limits.
func sendVia(t *testing.T, channel, path string, buttons bool, content map[string]interface{}) sent {
	t.Helper()
	rt := &lastRequest{}
	client := &http.Client{Transport: rt}
	var provider core.AlertProvider
	switch channel {
	case "slack":
		p := NewSlackProvider(config.SlackConfig{TemplatePath: path, MessageProperties: config.SlackMessageProperties{DisableButton: !buttons}})
		p.client = slack.New("x", slack.OptionHTTPClient(client))
		provider = p
	case "telegram":
		p := NewTelegramProvider(config.TelegramConfig{TemplatePath: path}, config.ProxyConfig{})
		p.client = client
		provider = p
	case "lark":
		p := NewLarkProvider(config.LarkConfig{WebhookURL: "https://lark.example/hook", TemplatePath: path}, config.ProxyConfig{})
		p.client = client
		provider = p
	case "msteams", "msteams connector":
		address := "https://flow.example/hook"
		if channel != "msteams" {
			address = "https://team.webhook.office.com/hook"
		}
		p := NewMSTeamsProvider(config.MSTeamsConfig{PowerAutomateURL: address, TemplatePath: path})
		p.client = client
		provider = p
	case "viber", "viber channel":
		kind := "bot"
		if channel != "viber" {
			kind = "channel"
		}
		p := NewViberProvider(config.ViberConfig{APIType: kind, TemplatePath: path}, config.ProxyConfig{})
		p.client = client
		provider = p
	}
	if err := provider.SendAlert(&m.Incident{ID: "42", Content: &content}); err != nil {
		t.Fatalf("%s: %v", channel, err)
	}
	out := checkLimits(t, channel, rt.body)
	if strings.TrimSpace(out.text) == "" {
		t.Errorf("%s: the message has no text: %s", channel, rt.body)
	}
	return out
}

func checkLimits(t *testing.T, channel string, request []byte) sent {
	t.Helper()
	out := sent{request: request}
	decode := func(raw []byte, into any) {
		t.Helper()
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatalf("%s: the request is no JSON: %v", channel, err)
		}
	}
	switch channel {
	case "slack":
		form, err := url.ParseQuery(string(request))
		if err != nil {
			t.Fatal(err)
		}
		var attachments []struct {
			Text   string
			Blocks []struct {
				Type     string
				Text     struct{ Text string }
				Elements []struct{ URL string }
			}
		}
		decode([]byte(form.Get("attachments")), &attachments)
		out.text = attachments[0].Text
		for _, block := range attachments[0].Blocks {
			if block.Type == "section" {
				if n := utf16Length(block.Text.Text); strings.TrimSpace(block.Text.Text) == "" || n > 3000 {
					t.Errorf("slack: a section of %d characters", n)
				}
				out.text += block.Text.Text + "\n"
			}
			for _, element := range block.Elements {
				out.button = out.button || element.URL == limitAckURL
			}
		}
		if n := len(attachments[0].Blocks); n > 50 || utf16Length(out.text) > 13000 {
			t.Errorf("slack: %d blocks, %d characters", n, utf16Length(out.text))
		}
	case "telegram":
		var body TelegramMessage
		decode(request, &body)
		out.text = body.Text
		seen := html.UnescapeString(regexp.MustCompile(`<[^<>]*>`).ReplaceAllString(body.Text, ""))
		if n := utf16Length(seen); n > 4096 {
			t.Errorf("telegram: %d characters", n)
		}
		if strings.Count(body.Text, "<b>") != strings.Count(body.Text, "</b>") || strings.Count(body.Text, "<pre>") != strings.Count(body.Text, "</pre>") {
			t.Errorf("telegram: a tag is left open:\n%s", body.Text)
		}
	case "lark":
		var body utils.LarkMessage
		decode(request, &body)
		out.text = body.Card.Elements[0].Content
		if len(request) > 20000 {
			t.Errorf("lark: a request of %d bytes", len(request))
		}
	case "msteams", "msteams connector":
		var body map[string]any
		decode(request, &body)
		if len(request) > 28000 {
			t.Errorf("%s: a request of %d bytes", channel, len(request))
		}
		out.text, _ = body["text"].(string)
		if message, ok := body["messageText"].(string); ok {
			out.text = message
		}
	default:
		var body struct{ Text string }
		decode(request, &body)
		out.text = body.Text
		if utf16Length(body.Text) > 7000 || len(request) > 30000 {
			t.Errorf("%s: %d characters, a request of %d bytes", channel, utf16Length(body.Text), len(request))
		}
	}
	return out
}

var limitedChannels = []string{"slack", "telegram", "lark", "msteams", "msteams connector", "viber", "viber channel"}

// However long an alert is, and whatever template writes it, each channel
// gets a message it accepts, with its start and its acknowledge link, that
// says it was shortened.
func TestEveryChannelGetsAMessageItAccepts(t *testing.T) {
	inRepository(t)
	texts := map[string]string{
		"lines":      strings.Repeat("checkout failed: upstream timed out <after> 30 s & retried 🔥\n", 2000),
		"one line":   strings.Repeat("x", 200000),
		"characters": strings.Repeat("日本語のログ", 20000),
		"markup":     strings.Repeat("<&>", 40000),
	}
	links := map[string]string{
		"slack": "\n<{{ .AckURL }}|Acknowledge>", "telegram": "\n<a href=\"{{ escapeHTML .AckURL }}\">Acknowledge</a>",
		"lark": "\n[Acknowledge]({{ .AckURL }})", "viber": "\nAcknowledge: {{ .AckURL }}",
	}
	for _, channel := range limitedChannels {
		link := links[channel]
		text := "{{ .Text }}"
		switch {
		case strings.HasPrefix(channel, "msteams"):
			link = links["lark"]
		case strings.HasPrefix(channel, "viber"):
			link = links["viber"]
		case channel == "telegram":
			text = "{{ escapeHTML .Text }}"
		}
		own := userTemplate(t, "Start of the alert\n**Log**\n"+text+link)
		for name, long := range texts {
			for _, buttons := range []bool{true, false} {
				got := sendVia(t, channel, own, buttons, map[string]interface{}{"Text": long, "AckURL": limitAckURL})
				if !strings.HasPrefix(got.text, "Start of the alert") || strings.Count(got.text, utils.ShortenedIncident) != 1 {
					t.Errorf("%s, %s: the start or the notice is missing: %.80q … %q", channel, name, got.text, got.text[max(0, len(got.text)-300):])
				}
				held := bytes.Contains(got.request, []byte("versus.example")) && (strings.Contains(html.UnescapeString(got.text), limitAckURL) || strings.HasPrefix(channel, "msteams"))
				if channel == "slack" && buttons {
					held = got.button
				}
				if !held {
					t.Errorf("%s, %s: the acknowledge link is lost: %q", channel, name, got.text[max(0, len(got.text)-300):])
				}
			}
		}
		// The shipped templates of agent and webhook alerts.
		file := strings.Fields(channel)[0]
		sendVia(t, channel, "config/"+file+"_message.tmpl", true, map[string]interface{}{"log": "error " + texts["lines"], "AckURL": limitAckURL, "kubernetes": map[string]interface{}{"pod_name": "p"}})
		agent := map[string]interface{}{"PatternID": "p1", "Source": "agent:loki", "AlertName": "Down", "Summary": texts["lines"], "Suggestions": []string{texts["lines"]}, "Logs": texts["lines"], "AckURL": limitAckURL}
		if got := sendVia(t, channel, "", true, agent); !strings.Contains(got.text, utils.ShortenedIncident) {
			t.Errorf("%s: the agent alert does not say it was shortened", channel)
		}
	}
}

// Slack takes a text of more than one section whole, with its button.
func TestSlackKeepsALongAlertWholeBesideItsButton(t *testing.T) {
	long := strings.Repeat("a line of the summary\n", 180)
	got := sendVia(t, "slack", userTemplate(t, "{{ .Text }}The end"), true, map[string]interface{}{"Text": long, "AckURL": limitAckURL})
	if strings.Count(got.text, "a line of the summary") != 180 || !strings.Contains(got.text, "The end") || !got.button {
		t.Errorf("%d of 180 lines, button %v", strings.Count(got.text, "a line of the summary"), got.button)
	}
	if strings.Contains(got.text, utils.ShortenedIncident) {
		t.Error("a whole message says it was shortened")
	}
}

// teamsRequest sends an incident to a Teams workflow through a plain-text
// template and returns the whole request.
func teamsRequest(t *testing.T, template string, content map[string]interface{}) (map[string]any, int) {
	t.Helper()
	rt := &lastRequest{}
	p := NewMSTeamsProvider(config.MSTeamsConfig{PowerAutomateURL: "https://flow.example/hook", TemplatePath: userTemplate(t, template)})
	p.client = &http.Client{Transport: rt}
	if err := p.SendAlert(&m.Incident{Content: &content}); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(rt.body, &body); err != nil {
		t.Fatal(err)
	}
	return body, len(rt.body)
}

// Whatever fields an incident of 1 MB has, the whole request to a Teams
// workflow fits, with the message, the links back to Versus and the names and
// kinds of the fields.
func TestTeamsWorkflowRequestFitsWhole(t *testing.T) {
	const mega = 1 << 20
	many := map[string]interface{}{}
	for n := range 20000 {
		many[fmt.Sprintf("field_%05d", n)] = strings.Repeat("v", 40)
	}
	var alerts []interface{}
	for range 4000 {
		alerts = append(alerts, map[string]interface{}{"status": "firing", "labels": map[string]interface{}{"alertname": "Down", "note": strings.Repeat("<&>", 40)}})
	}
	links := []map[string]string{{"id": "timeline", "label": "Open timeline", "url": "https://versus.example/agent?x=1"}}
	for name, big := range map[string]map[string]interface{}{
		"one text":     {"payload": strings.Repeat("é", mega/2)},
		"markup":       {"payload": strings.Repeat("<", mega)},
		"alert list":   {"payload": alerts},
		"nested":       {"payload": map[string]interface{}{"a": map[string]interface{}{"b": []interface{}{strings.Repeat("x", mega)}}}},
		"many fields":  many,
		"a large link": {"payload": "x", "generatorURL": "https://a.example/" + strings.Repeat("y", mega), "TimelineLikeURL": strings.Repeat("z", mega)},
	} {
		for _, text := range []string{"Checkout is down\nAcknowledge: {{ .AckURL }}", "{{ .long }}\nAcknowledge: {{ .AckURL }}", "Checkout is down: {{ .long }} Acknowledge: {{ .AckURL }}"} {
			content := map[string]interface{}{"AckURL": limitAckURL, "Links": links, "TimelineURL": "https://versus.example/timeline/1", "status": "firing", "count": 7, "long": strings.Repeat("a line. ", 5000)}
			for key, value := range big {
				content[key] = value
			}
			body, size := teamsRequest(t, text, content)
			if size > 28000 {
				t.Errorf("%s: a request of %d bytes", name, size)
			}
			message, _ := body["messageText"].(string)
			if !strings.HasSuffix(message, "Acknowledge: "+limitAckURL) || (text[0] == 'C') != strings.HasPrefix(message, "Checkout is down") {
				t.Errorf("%s: the message is %.60q … %q", name, message, message[max(0, len(message)-80):])
			}
			if strings.Contains(text, ".long") && len(message) < 15000 {
				t.Errorf("%s: only %d bytes of the message are left", name, len(message))
			}
			if body["AckURL"] != limitAckURL || body["TimelineURL"] != "https://versus.example/timeline/1" || !strings.Contains(fmt.Sprint(body["Links"]), "https://versus.example/agent?x=1") {
				t.Errorf("%s: a link to Versus is lost: %v %v %v", name, body["AckURL"], body["TimelineURL"], body["Links"])
			}
			if name == "many fields" {
				continue
			}
			if body["status"] != "firing" || body["count"] != 7.0 {
				t.Errorf("%s: a small field changed: %v %v", name, body["status"], body["count"])
			}
			if got, want := fmt.Sprintf("%T", body["payload"]), map[string]string{"one text": "string", "markup": "string", "a large link": "string", "alert list": "[]interface {}", "nested": "map[string]interface {}"}[name]; got != want {
				t.Errorf("%s: payload is %s, want %s", name, got, want)
			}
			if name == "alert list" && !strings.Contains(text, ".long") {
				first, _ := body["payload"].([]any)
				if len(first) == 0 || first[0].(map[string]any)["labels"].(map[string]any)["alertname"] != "Down" {
					t.Errorf("a workflow cannot read the first alert: %.200v", body["payload"])
				}
			}
			if link, _ := body["generatorURL"].(string); link != "" {
				t.Errorf("half an address is sent: %.40q", link)
			}
		}
	}
	if len(alerts) != 4000 {
		t.Error("the incident itself was changed")
	}
	small := map[string]interface{}{"AckURL": limitAckURL, "payload": strings.Repeat("x", 20000)}
	if body, _ := teamsRequest(t, "Down", small); body["payload"] != small["payload"] {
		t.Error("fields within the limit were changed")
	}
}

// A mail holds no line a server may refuse, and an incident too large for a
// mail server is shortened and says so.
func TestMailFitsAServer(t *testing.T) {
	inRepository(t)
	received := func(content map[string]interface{}) string {
		t.Helper()
		var mail []byte
		p := NewEmailProvider(config.EmailConfig{TemplatePath: "config/email_message.tmpl", To: "a@example.com", Username: "v@example.com"})
		body, err := p.alertBody(&m.Incident{Content: &content})
		if err != nil {
			t.Fatal(err)
		}
		mail = p.alertMessage(body)
		if len(mail) > 10_000_000 {
			t.Errorf("a mail of %d bytes", len(mail))
		}
		for line := range bytes.SplitSeq(mail, []byte("\n")) {
			if len(line) > 999 {
				t.Fatalf("a line of %d bytes", len(line))
			}
		}
		parsed, err := mailpkg.ReadMessage(bytes.NewReader(mail))
		if err != nil {
			t.Fatal(err)
		}
		reader := io.Reader(parsed.Body)
		if parsed.Header.Get("Content-Transfer-Encoding") == "base64" {
			reader = base64.NewDecoder(base64.StdEncoding, reader)
		}
		out, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if got := received(map[string]interface{}{"ServiceName": "checkout", "Logs": strings.Repeat("x", 1<<20)}); !strings.Contains(got, strings.Repeat("x", 1<<20)) || strings.Contains(got, utils.ShortenedIncident) {
		t.Error("a log line of 1 MB did not arrive whole")
	}
	got := received(map[string]interface{}{"ServiceName": "checkout", "Logs": "start " + strings.Repeat("\"", 4<<20)})
	if !strings.Contains(got, "<td>checkout</td>") || !strings.Contains(got, "start &#34;") || !strings.Contains(got, utils.ShortenedIncident+"</p></body>") {
		t.Errorf("a mail of %d bytes lacks its start or the notice", len(got))
	}
}

// A report text is no incident, so its notice names none.
func TestALongReportTextIsShortened(t *testing.T) {
	long := strings.Repeat("a report line\n", 4000)
	for _, channel := range []string{"lark", "msteams connector", "viber"} {
		rt := &lastRequest{}
		client := &http.Client{Transport: rt}
		var sender core.TextSender
		switch channel {
		case "lark":
			p := NewLarkProvider(config.LarkConfig{WebhookURL: "https://lark.example/hook"}, config.ProxyConfig{})
			p.client, sender = client, p
		case "viber":
			p := NewViberProvider(config.ViberConfig{}, config.ProxyConfig{})
			p.client, sender = client, p
		default:
			p := NewMSTeamsProvider(config.MSTeamsConfig{PowerAutomateURL: "https://team.webhook.office.com/hook"})
			p.client, sender = client, p
		}
		if err := sender.SendText(&m.Incident{}, long); err != nil {
			t.Fatal(err)
		}
		if got := checkLimits(t, channel, rt.body); !strings.Contains(got.text, utils.ShortenedText) || strings.Contains(got.text, utils.ShortenedIncident) {
			t.Errorf("%s ends %q", channel, got.text[max(0, len(got.text)-200):])
		}
	}
}

// mailOf is the page and the whole mail of an alert.
func mailOf(t *testing.T, path string, content map[string]interface{}) (string, []byte) {
	t.Helper()
	p := NewEmailProvider(config.EmailConfig{TemplatePath: path, To: "a@example.com", Username: "v@example.com"})
	body, err := p.alertBody(&m.Incident{Content: &content})
	if err != nil {
		t.Fatal(err)
	}
	return body, p.alertMessage(body)
}

// ends stops a test that hangs, long after a working one is done. It is no
// measure of speed.
func ends(t *testing.T, what string) {
	stop := time.AfterFunc(5*time.Minute, func() { panic(what + " did not end") })
	t.Cleanup(func() { stop.Stop() })
}

// Whatever 1 MB of text an alert holds, every channel gets its message, through
// the shipped templates and through a user's own, which escapes nothing.
func TestAnyTextOfAMegabyteIsSent(t *testing.T) {
	inRepository(t)
	ends(t, "a send of 1 MB")
	const mega = 1 << 20
	raw := userTemplate(t, "Down: {{ .Logs }}\nAcknowledge: {{ .AckURL }}")
	for _, unit := range []string{
		"#", ">", "*", "_", "~", "\\", "`", "[", "]", "(", ")", "<", "&", "|", "-", "+", ".", "!", "\n", " ", "\t", "h", "x",
		"[]", "](", "]:", "]: ", "![", "**", "# ", "> #", "- ", "1. ", "\\[", "\\`", "a_ ", "``` ", "```\n", "\n#", " \n", "[a](b) ", "&#", "&lt;", "&amp", "http://", "https://a ",
		"<b>", "<b", "</i>", "<a href=x>", "<at ", "<at id=1>", "<pre><code>", "\u200b", "\u200d", "\u0301", "\U0001F525", "\xff", "\xf0\x9f", "\x00",
	} {
		if testing.Short() && len(unit) > 1 {
			continue
		}
		log := strings.Repeat(unit, mega/len(unit))
		contents := map[string]map[string]interface{}{
			raw: {"Logs": log},
			"":  {"PatternID": "p", "Source": "agent:loki", "AlertName": "Down", "Summary": log, "Logs": log},
		}
		if strings.Contains("#<\n", unit) {
			contents["message"] = map[string]interface{}{"log": log}
		}
		for path, content := range contents {
			content["AckURL"] = limitAckURL
			for _, channel := range limitedChannels {
				own := path
				if path == "message" {
					own = "config/" + strings.Fields(channel)[0] + "_message.tmpl"
				}
				sendVia(t, channel, own, false, content)
			}
			if path == raw {
				mailOf(t, raw, content)
			}
		}
	}
}

// An alert with very many entries costs no more than one that fills a message.
func TestAlertWithVeryManyEntriesIsSent(t *testing.T) {
	inRepository(t)
	entries := make([]interface{}, 300000)
	for i := range entries {
		entries[i] = map[string]interface{}{}
	}
	for _, channel := range limitedChannels {
		content := map[string]interface{}{"receiver": "v", "AckURL": limitAckURL, "alerts": entries}
		allocated := allocatedBy(func() { sendVia(t, channel, "config/"+strings.Fields(channel)[0]+"_message.tmpl", false, content) })
		// Regular expressions allocate more under the race detector.
		if allocated > 100<<20 && !raceEnabled {
			t.Errorf("%s allocates %d MB", channel, allocated>>20)
		}
	}
}

func allocatedBy(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// All channels together allocate a bounded amount for a large alert, freed
// memory included, so what they hold at once is less.
func TestALargeAlertTakesBoundedMemory(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector makes regular expressions allocate more; the memory limits run without it")
	}
	inRepository(t)
	for _, unit := range []string{"x", "\"", "*", "<", "\n"} {
		content := map[string]interface{}{"PatternID": "p", "Source": "agent:loki", "Logs": strings.Repeat(unit, 1<<20), "AckURL": limitAckURL}
		all := allocatedBy(func() {
			for _, channel := range limitedChannels {
				sendVia(t, channel, "", false, content)
			}
			mailOf(t, "", content)
		})
		t.Logf("%q: %d MB", unit, all>>20)
		if all > 160<<20 {
			t.Errorf("%q: all channels allocate %d MB", unit, all>>20)
		}
	}
	mail := allocatedBy(func() {
		mailOf(t, "config/email_message.tmpl", map[string]interface{}{"Logs": strings.Repeat("\"", 4<<20)})
	})
	t.Logf("mail: %d MB", mail>>20)
	if mail > 160<<20 {
		t.Errorf("a mail of a 4 MB log allocates %d MB", mail>>20)
	}
}

// A text cut while it is rendered keeps the acknowledge link and the kind of
// request its template makes.
func TestATextCutWhileRenderedKeepsItsLinkAndKind(t *testing.T) {
	long := strings.Repeat("a line. ", 100000)
	links := map[string]string{"slack": "<" + utils.SlackURL(limitAckURL) + "|Acknowledge>", "telegram": `<a href="` + html.EscapeString(limitAckURL) + `">Acknowledge</a>`,
		"lark": "Acknowledge: " + limitAckURL, "msteams connector": "Acknowledge: " + limitAckURL, "viber": "Acknowledge: " + limitAckURL, "viber channel": "Acknowledge: " + limitAckURL}
	own := userTemplate(t, "Down: {{ .long }} {{ .AckURL }}")
	silent := userTemplate(t, "Down: {{ .long }}")
	for channel, link := range links {
		content := map[string]interface{}{"long": long, "AckURL": limitAckURL}
		if got := sendVia(t, channel, own, false, content); !strings.HasSuffix(got.text, link) {
			t.Errorf("%s ends %q, want %q", channel, got.text[len(got.text)-120:], link)
		}
		if got := sendVia(t, channel, silent, false, content); strings.Contains(got.text, "versus.example") {
			t.Errorf("%s shows a link its template does not", channel)
		}
	}
	for text, card := range map[string]bool{"Down: {{ .long }} Acknowledge: {{ .AckURL }}": false, "Down: {{ .long }}\n[Ack]({{ .AckURL }})": true, "Down: {{ .long }}\n**End**": true} {
		body, _ := teamsRequest(t, text, map[string]interface{}{"long": long, "AckURL": limitAckURL, "status": "firing"})
		if _, plain := body["messageText"]; plain == card || card != (body["type"] == "AdaptiveCard") {
			t.Errorf("%q makes a request with %d fields, card %v", text, len(body), body["type"])
		}
	}
}

// An acknowledge address of the alert's own that is too long for a message is
// left out, and the alert arrives.
func TestAnAcknowledgeAddressThatCannotFitIsLeftOut(t *testing.T) {
	long := strings.Repeat("word ", 20000)
	for _, size := range []int{1500, 5000, 40000} {
		for _, unit := range []string{"a", "&"} {
			address := "https://versus.example/" + strings.Repeat(unit, size)
			for _, channel := range limitedChannels {
				for _, text := range []string{"Checkout is down\n{{ .Text }}\n{{ .AckURL }}", "Checkout is down\n**Log**\n{{ .Text }}\n[Ack]({{ .AckURL }})", "Checkout is down\n{{ .AckURL }}\n{{ .Text }}"} {
					for _, button := range []bool{true, false} {
						got := sendVia(t, channel, userTemplate(t, text), button, map[string]interface{}{"Text": long, "AckURL": address})
						if !strings.HasPrefix(got.text, "Checkout is down") || !strings.Contains(got.text, utils.ShortenedIncident) {
							t.Errorf("%s, %d of %q: the start or the notice is lost: %.60q", channel, size, unit, got.text)
						}
						if channel == "slack" && bytes.Contains(got.request, []byte("incident_actions")) && size > 3000 {
							t.Errorf("Slack refuses a button with an address of %d characters", size)
						}
					}
				}
			}
		}
	}
	for _, channel := range limitedChannels {
		got := sendVia(t, channel, userTemplate(t, "Down\n{{ .AckURL }}"), true, map[string]interface{}{"AckURL": "https://versus.example/" + strings.Repeat("a", 1<<20)})
		if !strings.HasPrefix(got.text, "Down") {
			t.Errorf("%s: the start is lost: %.60q", channel, got.text)
		}
	}
	if got := sendVia(t, "slack", userTemplate(t, "Down"), true, map[string]interface{}{"AckURL": "no address"}); bytes.Contains(got.request, []byte("incident_actions")) {
		t.Error("Slack refuses a button without a web address")
	}
}

// A message with nothing to read is refused by a channel, so it says that.
func TestAnAlertWithNoTextStillArrives(t *testing.T) {
	path := userTemplate(t, "{{ .Text }}")
	for _, text := range []string{"", " ", "\n\n\t ", "\u200b", "\ufeff\u2060\n", "\u3164", strings.Repeat(" \n", 200000)} {
		for _, channel := range limitedChannels {
			for _, button := range []bool{true, false} {
				got := sendVia(t, channel, path, button, map[string]interface{}{"Text": text, "AckURL": limitAckURL})
				if strings.TrimSpace(got.text) != utils.EmptyIncident {
					t.Errorf("%s: %.20q arrives as %.80q", channel, text, got.text)
				}
			}
		}
		if !strings.ContainsAny(text, "\u200b\ufeff\u3164") {
			if body, _ := mailOf(t, path, map[string]interface{}{"Text": text}); !strings.Contains(body, utils.EmptyIncident) {
				t.Errorf("a mail with no text: %q", body)
			}
		}
	}
	for _, text := range []string{"<b></b>", "<b> \n</b>&#32;"} {
		if got := sendVia(t, "telegram", path, false, map[string]interface{}{"Text": text}); got.text != utils.EmptyIncident {
			t.Errorf("Telegram gets %q", got.text)
		}
	}
	// Space before the text, or in the middle of it, takes no text away and
	// makes no section of its own.
	for _, text := range []string{strings.Repeat("\n ", 20000) + "the pod is down", "first" + strings.Repeat("\n ", 5000) + "the pod is down"} {
		if got := sendVia(t, "slack", path, true, map[string]interface{}{"Text": text, "AckURL": limitAckURL}); !strings.Contains(got.text, "the pod is down") {
			t.Errorf("the text is lost: %.60q", got.text)
		}
	}
}

// A template that shows a large field many times still makes a mail servers
// take, with as much of the field as fits.
func TestMailOfARepeatedFieldFitsAServer(t *testing.T) {
	path := userTemplate(t, "<html><body>Start {{ .ServiceName }}"+strings.Repeat("<p>{{ .Logs }}</p>", 200)+"</body></html>")
	for _, unit := range []string{"x", "\"", "\n"} {
		body, mail := mailOf(t, path, map[string]interface{}{"ServiceName": "checkout", "Logs": strings.Repeat(unit, 1<<20)})
		if len(body) > maxMailBytes+200 || len(mail) > 10_000_000 {
			t.Errorf("%q: a mail of %d bytes", unit, len(mail))
		}
		if !strings.HasPrefix(body, "<html><body>Start checkout") || !strings.HasSuffix(body, "<p>"+utils.ShortenedIncident+"</p></body></html>") || len(body) < 100000 {
			t.Errorf("%q: the page has %d bytes: %.80q", unit, len(body), body)
		}
	}
	// A template that is too long without any field gives way to the facts.
	forgetWarnings()
	sender, service := channelWith("email", userTemplate(t, strings.Repeat("<p>x</p>", 1<<20)))
	note, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"title": "Checkout is down", "AckURL": limitAckURL}))
	if err != nil || note != NoteShortVersion || len(service.bodies) != 1 {
		t.Fatalf("%d mails, note %q, %v", len(service.bodies), note, err)
	}
	if text := shown("email", service.bodies[0]); len(text) > 2000 || !strings.Contains(text, "Checkout is down") || !strings.Contains(text, shortVersionText) || !strings.Contains(text, limitAckURL) {
		t.Errorf("the mail is: %.1500s", text)
	}
	forgetWarnings()
}
