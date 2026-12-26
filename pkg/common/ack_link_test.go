package common

import (
	"cmp"
	"math"
	"os"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VersusControl/versus-incident/pkg/utils"
)

const kindAckURL = "https://versus.example/api/ack/42?exp=1&sig=ab"

// kindsOfAlert is one alert of each kind a shipped template knows, with a text
// of its own.
func kindsOfAlert(text string) map[string]map[string]interface{} {
	labels := map[string]interface{}{"alertname": "Down", "severity": "critical", "instance": "a:1"}
	alert := func(name, value string) map[string]interface{} {
		return map[string]interface{}{"status": "firing", "labels": labels, "annotations": map[string]interface{}{"description": text}, name: value}
	}
	issue := map[string]interface{}{"AlertKind": "kubernetes_issue", "AlertName": "Crash", "Severity": "critical", "Cluster": "prod", "Evidence": []string{text}, "Changes": []string{"image changed"}}
	utils.MarkInternalAlert(issue)
	return map[string]map[string]interface{}{
		"prometheus":       {"receiver": "v", "status": "firing", "alerts": []interface{}{alert("generatorURL", "https://p.example/g")}},
		"prometheus group": {"receiver": "v", "status": "firing", "alerts": []interface{}{alert("generatorURL", "https://p.example/g"), alert("generatorURL", "https://p.example/h"), alert("a", "b")}},
		"grafana":          {"receiver": "v", "status": "firing", "alerts": []interface{}{alert("dashboardURL", "https://g.example/d"), alert("dashboardURL", "https://g.example/e")}},
		"cloudwatch":       {"AlarmName": "cpu", "AlarmDescription": text, "NewStateValue": "ALARM", "NewStateReason": text, "AlarmArn": "arn:aws:cloudwatch:eu-west-1:1:alarm:cpu"},
		"sentry":           {"action": "created", "data": map[string]interface{}{"issue": map[string]interface{}{"id": "1", "title": text, "level": "error", "project": map[string]interface{}{"name": "web"}}}},
		"fluent bit":       {"log": text, "kubernetes": map[string]interface{}{"pod_name": "web-1", "namespace_name": "shop"}},
		"unknown":          {"message": text},
		"agent":            {"AlertName": "Errors", "Severity": "high", "ServiceName": "checkout", "Source": "agent:loki", "PatternID": "p1", "Summary": text, "Logs": text, "Suggestions": []interface{}{"look"}},
		"kubernetes issue": issue,
	}
}

// linkForms is how an address becomes a link one can press.
var linkForms = map[string]string{"slack": `"url":"` + kindAckURL, "slack without buttons": "<" + kindAckURL + "|", "telegram": "href=\\\"" + kindAckURL + "\\\">", "viber": ": " + kindAckURL,
	"lark": "](" + kindAckURL + ")", "msteams": `"url":"` + kindAckURL, "msteams connector": "](" + kindAckURL + ")", "email": `href="` + kindAckURL + `"`}

var (
	ackWord   = regexp.MustCompile(`(?i)acknowledge`)
	ampersand = regexp.MustCompile(`&?amp;`)
)

// Someone who can be paged can acknowledge: the link is in every message, once,
// also in one that was shortened, and nothing speaks of it when there is none.
func TestEveryAlertCanBeAcknowledgedInEveryChannel(t *testing.T) {
	inRepository(t)
	forgetWarnings()
	for _, channel := range append([]string{"slack without buttons"}, alertChannels...) {
		service := strings.Fields(channel)[0]
		for length, text := range map[string]string{"short": "The disk is full.", "long": strings.Repeat("The disk is full.\n", 6000)} {
			for kind, content := range kindsOfAlert(text) {
				send := func() string {
					sender, got := channelWith(strings.TrimSuffix(channel, " without buttons"), "config/"+service+"_message.tmpl")
					if p, ok := sender.(*SlackProvider); ok {
						p.msgProps.DisableButton = channel != "slack"
					}
					if note, err := sender.SendAlertWithNote(plainIncident(content)); err != nil || note != "" || len(got.bodies) != 1 {
						t.Fatalf("%s, %s %s: %d requests, note %q, %v", channel, length, kind, len(got.bodies), note, err)
					}
					return ampersand.ReplaceAllString(shown(service, got.bodies[0]), "&")
				}
				if without := send(); ackWord.MatchString(without) {
					t.Errorf("%s, %s %s without a link speaks of it: %.1500s", channel, length, kind, without)
				}
				content["AckURL"] = kindAckURL
				if with := send(); strings.Count(with, kindAckURL) != 1 || !ackWord.MatchString(with) || !strings.Contains(with, linkForms[channel]) {
					t.Errorf("%s, %s %s has %d links: %.1500s", channel, length, kind, strings.Count(with, kindAckURL), with)
				}
			}
		}
	}
	forgetWarnings()
}

// The templates given to copy show the link too: the examples and those in the
// comments of the chart's values.
func TestTheExampleTemplatesShowTheAcknowledgeLink(t *testing.T) {
	inRepository(t)
	forgetWarnings()
	read := func(path string) string {
		text, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	block := func(text, start, prefix string) string {
		_, rest, found := strings.Cut(text, start)
		var out strings.Builder
		for line := range strings.Lines(rest) {
			if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, prefix) {
				break
			}
			out.WriteString(strings.TrimPrefix(line, prefix))
		}
		if !found || out.Len() == 0 {
			t.Fatalf("no template at %q", start)
		}
		return out.String()
	}
	templates := map[string][]string{"slack": {read("examples/quickstart/webhook/templates/slack_message.tmpl"), block(read("examples/kubernetes/values-webhook-only.yaml"), "\n  slack: |\n", "    ")}}
	values := read("helm/versus-incident/values.yaml")
	for _, channel := range []string{"slack", "telegram", "msteams", "email", "lark"} {
		templates[channel] = append(templates[channel], block(values, "\n  # "+channel+": |\n", "  #   "))
	}
	for channel, texts := range templates {
		for i, text := range texts {
			for link, want := range map[string]int{"": 0, kindAckURL: 1} {
				content := map[string]interface{}{"status": "firing", "commonLabels": map[string]interface{}{"alertname": "Down"}, "ServiceName": "web", "Logs": "x",
					"alerts": []interface{}{map[string]interface{}{"status": "firing", "labels": map[string]interface{}{"alertname": "Down"}, "annotations": map[string]interface{}{"summary": "It is down"}}}}
				if link != "" {
					content["AckURL"] = link
				}
				sender, service := channelWith(channel, userTemplate(t, text))
				if p, ok := sender.(*SlackProvider); ok {
					p.msgProps.DisableButton = true
				}
				if note, err := sender.SendAlertWithNote(plainIncident(content)); err != nil || note != "" {
					t.Fatalf("%s %d: note %q, %v", channel, i, note, err)
				}
				if got := ampersand.ReplaceAllString(shown(channel, service.bodies[0]), "&"); strings.Count(got, kindAckURL) != want || ackWord.MatchString(got) != (want > 0) {
					t.Errorf("%s %d with link %q: %s", channel, i, link, got)
				}
			}
		}
	}
}

// The link of the message is Versus's own; an entry of a webhook cannot set it.
func TestAnEntryOfAWebhookSetsNoAcknowledgeLink(t *testing.T) {
	inRepository(t)
	for _, channel := range alertChannels {
		sender, service := channelWith(channel, "config/"+strings.Fields(channel)[0]+"_message.tmpl")
		content := map[string]interface{}{"receiver": "v", "alerts": []interface{}{map[string]interface{}{"AckURL": "https://other.example/ack", "labels": map[string]interface{}{"alertname": "Down"}}}}
		if _, err := sender.SendAlertWithNote(plainIncident(content)); err != nil {
			t.Fatal(err)
		}
		if text := shown(channel, service.bodies[0]); strings.Contains(text, "other.example") {
			t.Errorf("%s: %s", channel, text)
		}
	}
}

// A message that its template did not finish says so, holds no half tag and no
// open one, and keeps its link once.
func TestAMessageCutWhileRenderedIsWholeAndSaysSo(t *testing.T) {
	inRepository(t)
	forgetWarnings()
	entries := func(n int, entry map[string]interface{}) []interface{} {
		list := make([]interface{}, n)
		for i := range list {
			list[i] = entry
		}
		return list
	}
	linked := map[string]interface{}{"receiver": "v", "alerts": entries(30, map[string]interface{}{"generatorURL": "https://p.example/?" + strings.Repeat("x", 2500), "labels": map[string]interface{}{"alertname": "Down"}})}
	working := map[string]interface{}{"title": "Critical", "alerts": entries(3000, map[string]interface{}{"a": strings.Repeat("b", 1000)})}
	const loop = `{{ range .alerts }}{{ if contains (toString $) "critical" }}{{ end }}x{{ end }}`
	for _, channel := range alertChannels {
		bold, unbold := "<b>", "</b>"
		if channel != "telegram" && channel != "email" {
			bold, unbold = "**", "**"
		}
		for name, alert := range map[string]struct {
			path    string
			content map[string]interface{}
		}{
			"long links":             {"config/" + strings.Fields(channel)[0] + "_message.tmpl", linked},
			"much work":              {userTemplate(t, bold+"Critical: "+loop+unbold), working},
			"much work after a link": {userTemplate(t, "Down\n{{ .AckURL }}\n"+bold+"Critical: "+loop+unbold), working},
		} {
			if channel == "email" && name == "long links" {
				continue // a mail is not that small
			}
			alert.content["AckURL"] = limitAckURL
			sender, service := channelWith(channel, alert.path)
			if p, ok := sender.(*SlackProvider); ok {
				p.msgProps.DisableButton = true
			}
			if note, err := sender.SendAlertWithNote(plainIncident(alert.content)); err != nil || note != "" || len(service.bodies) != 1 {
				t.Fatalf("%s, %s: %d requests, note %q, %v", channel, name, len(service.bodies), note, err)
			}
			text := shown(channel, service.bodies[0])
			times := 1
			if channel == "msteams" {
				times = 2 // a card also holds its text for clients that show no cards
			}
			if strings.Count(text, utils.ShortenedIncident) != times {
				t.Errorf("%s, %s: the message does not say once that it is short: ...%s", channel, name, text[max(0, len(text)-500):])
			}
			if strings.Contains(alert.path, "config/") || strings.Contains(name, "link") {
				if n := strings.Count(text, limitAckURL); n == 0 || n > times {
					t.Errorf("%s, %s: %d acknowledge links", channel, name, n)
				}
			}
			if channel == "telegram" {
				if strings.Count(text, "<a href=") != strings.Count(text, "</a>") || strings.Count(text, "<b>") != strings.Count(text, "</b>") || strings.Count(text, "<") != strings.Count(text, ">") {
					t.Errorf("%s: open or half tags: ...%s", name, text[max(0, len(text)-500):])
				}
			}
		}
	}
	forgetWarnings()
}

// The end of the rendered text can be in the middle of any link.
func TestATextThatEndsInALinkIsWhole(t *testing.T) {
	inRepository(t)
	for size := 2400; size < 2700; size += 7 {
		alerts := make([]interface{}, 30)
		for i := range alerts {
			alerts[i] = map[string]interface{}{"generatorURL": "https://p.example/?" + strings.Repeat("x", size), "labels": map[string]interface{}{"alertname": "Down"}}
		}
		sender, service := channelWith("telegram", "config/telegram_message.tmpl")
		if _, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"receiver": "v", "alerts": alerts, "AckURL": limitAckURL})); err != nil {
			t.Fatal(err)
		}
		text := shown("telegram", service.bodies[0])
		if strings.Count(text, "<") != strings.Count(text, ">") || strings.Count(text, "<a ") != strings.Count(text, "</a>") || strings.Count(text, utils.ShortenedIncident) != 1 || strings.Count(text, limitAckURL) != 1 {
			t.Errorf("%d: ...%s", size, text[max(0, len(text)-600):])
		}
	}
}

// A loop that calls nothing and shows nothing ends too, and what is known of
// the alert is sent.
func TestALoopOfNothingEnds(t *testing.T) {
	inRepository(t)
	ends(t, "a template with a very long loop")
	path := userTemplate(t, `Checkout is down: {{ .title }} {{ .AckURL }} {{ range .n }}{{ end }}`)
	// A chat message has the start of the text, and a page is the short version.
	for channel, want := range map[string]struct{ note, text string }{"telegram": {"", utils.ShortenedIncident}, "email": {NoteShortVersion, "checkout-7f9c is down"}} {
		if raceEnabled && channel == "email" {
			continue // it renders several times, each many times slower than usual
		}
		// The clock stands still in here, so that the work alone ends the loop.
		synctest.Test(t, func(t *testing.T) {
			sender, service := channelWith(channel, path)
			if note, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"title": "checkout-7f9c is down", "n": math.MaxInt, "AckURL": limitAckURL})); err != nil || note != want.note || len(service.bodies) != 1 {
				t.Fatalf("%s: %d requests, note %q, %v", channel, len(service.bodies), note, err)
			}
			if text := shown(channel, service.bodies[0]); !strings.Contains(text, want.text) || !strings.Contains(text, limitAckURL) || channel == "telegram" && !strings.Contains(text, "Checkout is down:") {
				t.Errorf("%s: %.600s", channel, text)
			}
		})
	}
}

// An alert whose message was not ready in time is sent with what is known of it
// and says why it is short. Neither it nor the log blames the template. The part
// that was ready is used only when it says what the alert is about.
func TestAMessageThatTakesTooLongSaysSo(t *testing.T) {
	inRepository(t)
	const slow = `{{ range .n }}{{ $.wait.Pass }}{{ end }}`
	for name, test := range map[string]struct {
		start, title string
		kept         bool
	}{
		"nothing is ready":   {"", "Checkout is <down>", false},
		"only a sign":        {"🔥 {{ .AckURL }}", "Checkout is <down>", false},
		"another text":       {"**Shop** is slow. {{ .AckURL }}", "Checkout is <down>", false},
		"an unnamed alert":   {"**Shop** is slow. {{ .AckURL }}", "", false},
		"the title is ready": {"🔥 {{ escapeHTML .title }} is slow. {{ .AckURL }}", "Checkout is <down>", true},
	} {
		path := userTemplate(t, test.start+slow)
		for _, channel := range alertChannels {
			synctest.Test(t, func(t *testing.T) {
				forgetWarnings()
				wait := &slowValue{}
				content := map[string]interface{}{"title": test.title, "service": "checkout-api", "message": "Nobody can pay", "n": 5, "AckURL": limitAckURL, "wait": wait}
				sender, service := channelWith(channel, path)
				var note string
				var err error
				lines := logged(t, func() { note, err = sender.SendAlertWithNote(plainIncident(content)) })
				if err != nil || len(service.bodies) != 1 || wait.passes != 2 {
					t.Fatalf("%s, %s: %d requests, %d passes, %v", channel, name, len(service.bodies), wait.passes, err)
				}
				want, wantNote := []string{test.title, "Status: Firing", "checkout-api", tooSlowText, plainHost + "/incidents/42", limitAckURL}, NoteTooSlow
				if test.title == "" {
					want[0] = "Nobody can pay"
				}
				if test.kept && channel != "email" {
					want, wantNote = []string{"Checkout is", "is slow.", tooSlowNotice, limitAckURL}, "Only the start of the message was sent, because preparing it took too long. If this happens often, give Versus more CPU, or make the message template simpler."
				}
				text := shown(channel, service.bodies[0])
				for _, part := range want {
					if !strings.Contains(strings.ReplaceAll(text, `\`, ""), part) {
						t.Errorf("%s, %s: %q is missing in %s", channel, name, part, text)
					}
				}
				if note != wantNote || strings.Contains(text, shortVersionText) {
					t.Errorf("%s, %s: note %q, text %s", channel, name, note, text)
				}
				if strings.Count(lines, "\n") != 1 || !strings.Contains(lines, "took too long") || !strings.Contains(lines, "enough CPU") || !strings.Contains(lines, path) || strings.Contains(lines, "correct the template") {
					t.Errorf("%s, %s: the log is: %s", channel, name, lines)
				}
			})
		}
	}
	forgetWarnings()
}

// A message that was cut while it was prepared still has the status, the service
// and the link of its incident, also when it is cut once more to fit its channel
// or is sent as plain text. What it already shows is not repeated.
func TestACutMessageStillSaysWhatMatters(t *testing.T) {
	const incident = plainHost + "/incidents/42"
	long := strings.Repeat("Nobody can pay. ", 3000)
	ends := map[string]string{"too slow": `{{ range .n }}{{ $.wait.Pass }}{{ end }}`, "too much work": `{{ range .many }}{{ $x := upper $.large }}{{ end }}`, "too long": `{{ range .many }}{{ $.long }}{{ end }}`}
	for name, end := range ends {
		for start, repeated := range map[string]string{
			"{{ .title }} is down. {{ .AckURL }} ":                                                       "",
			"{{ .title }} is down. {{ .AckURL }} {{ .long }}":                                            "",
			"**{{ .title }}** is down. {{ .AckURL }} ":                                                   "",
			"{{ .title }}: FIRING, service checkout-api (high), {{ .page }} {{ .AckURL }} by the shop. ": "Status:",
		} {
			for _, channel := range alertChannels {
				if channel == "email" {
					continue // a mail is not cut
				}
				synctest.Test(t, func(t *testing.T) {
					forgetWarnings()
					content := map[string]interface{}{"title": "Checkout", "service": "checkout-api", "severity": "high", "page": incident, "message": "Nobody can pay", "n": 5, "AckURL": limitAckURL, "wait": &slowValue{},
						"many": make([]int, 20000), "large": strings.Repeat("a", 1<<20), "long": long}
					for refused, answers := range map[bool][]answer{false: nil, true: formatAnswers[channel][:1]} {
						if refused && channel == "viber" {
							continue // it gets the short version, which has it all
						}
						sender, service := channelWith(channel, userTemplate(t, start+end), answers...)
						if p, ok := sender.(*SlackProvider); ok {
							p.msgProps.DisableButton = true
						}
						var err error
						logged(t, func() { _, err = sender.SendAlertWithNote(plainIncident(content)) })
						if err != nil || len(service.bodies) == 0 {
							t.Fatalf("%s, %s: %d requests, %v", channel, name, len(service.bodies), err)
						}
						text := strings.ReplaceAll(shown(channel, service.bodies[len(service.bodies)-1]), `\`, "")
						for _, want := range []string{"Checkout", "checkout-api", incident, limitAckURL} {
							if !strings.Contains(text, want) {
								t.Errorf("%s, %s, %q, refused %v: %q is missing in ...%s", channel, name, start, refused, want, text[max(0, len(text)-900):])
							}
						}
						if repeated == "" && !strings.Contains(text, "Status: Firing") || repeated != "" && (strings.Contains(text, repeated) || strings.Contains(text, "Service:")) {
							t.Errorf("%s, %s, %q, refused %v: the facts are wrong in ...%s", channel, name, start, refused, text[max(0, len(text)-900):])
						}
						if n := strings.Count(text, incident); n > 1 && !strings.Contains(channel, "msteams") {
							t.Errorf("%s, %s, %q, refused %v: %d links to the incident", channel, name, start, refused, n)
						}
					}
				})
			}
		}
	}
	forgetWarnings()
}

// A very long message that never says what it is about gets its title too.
func TestALongMessageWithoutATitleGetsOne(t *testing.T) {
	sender, service := channelWith("telegram", userTemplate(t, "{{ range .many }}No <b>title</b> here. {{ end }}"))
	if _, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"title": "Checkout <down>", "many": make([]int, 20000)})); err != nil || len(service.bodies) != 1 {
		t.Fatalf("%d requests, %v", len(service.bodies), err)
	}
	if text := shown("telegram", service.bodies[0]); !strings.Contains(text, "Checkout <down>\nStatus: Firing") {
		t.Errorf("the message ends ...%s", text[max(0, len(text)-600):])
	}
}

// Only Versus puts buttons and links of its own into a Slack message. Whatever
// an alert holds, the acknowledge link in every message is the one of Versus.
func TestSlackShowsNoLinksOfASender(t *testing.T) {
	inRepository(t)
	forgetWarnings()
	link := func(id string) interface{} {
		return map[string]interface{}{"id": id, "label": "Acknowledge Alert", "url": plainHost + "/other/" + id}
	}
	alert := func(internal bool) map[string]interface{} {
		content := map[string]interface{}{"title": "Down", "AlertName": "Down", "AlertKind": "kubernetes_issue", "InternalAlert": true, "TimelineURL": plainHost + "/other/timeline", "AckURL": plainHost + "/api/ack/42?sig=ab",
			"Links": []interface{}{link("ack_incident"), link("timeline")}}
		if internal {
			utils.MarkInternalAlert(content)
		}
		return content
	}
	for _, internal := range []bool{false, true} {
		for _, buttons := range []bool{false, true} {
			sender, service := channelWith("slack", "config/slack_message.tmpl", answer{status: 200, body: `{"ok":false,"error":"invalid_blocks"}`})
			sender.(*SlackProvider).msgProps.DisableButton = !buttons
			note, err := sender.SendAlertWithNote(plainIncident(alert(internal)))
			if err != nil || len(service.bodies) != 2 {
				t.Fatalf("%d requests, note %q, %v", len(service.bodies), note, err)
			}
			for i, body := range service.bodies {
				text := shown("slack", body)
				if strings.Contains(text, "other/ack_incident") || strings.Contains(text, "/other/") && !internal {
					t.Errorf("internal %v, buttons %v, message %d has the link of the sender: %s", internal, buttons, i, text)
				}
				if strings.Count(text, "/api/ack/42?sig=ab") != 1 {
					t.Errorf("internal %v, buttons %v, message %d has not the acknowledge link: %s", internal, buttons, i, text)
				}
			}
			if internal && !strings.Contains(shown("slack", service.bodies[0]), "/other/timeline") {
				t.Error("the timeline of an issue is missing")
			}
		}
	}
	forgetWarnings()
}

// A mail is rendered three times at most, however hard it is to make it fit.
func TestAMailIsRenderedAtMostThreeTimes(t *testing.T) {
	large := map[string]interface{}{"title": "Down", "Logs": strings.Repeat("x", 1<<20)}
	for name, text := range map[string]string{"never fits": strings.Repeat("<p>x</p>", 1<<20), "fits when very short": strings.Repeat("<p>{{ .Logs }}</p>", 2000), "fits when short": strings.Repeat("<p>{{ .Logs }}</p>", 8)} {
		wait := &slowValue{quick: true}
		large["wait"] = wait
		sender, service := channelWith("email", userTemplate(t, "{{ .wait.Pass }}"+text))
		if _, err := sender.SendAlertWithNote(plainIncident(large)); err != nil || len(service.bodies) != 1 {
			t.Fatal(err)
		}
		if wait.passes > 3 {
			t.Errorf("%s: %d renders", name, wait.passes)
		}
		// What is sent holds as much of the log as fits, not a small part of it.
		if n := strings.Count(shown("email", service.bodies[0]), "x"); name == "fits when short" && n < 60_000 {
			t.Errorf("%s: %d characters", name, n)
		}
	}
	forgetWarnings()
}

// slowValue takes time to show, as anything does without CPU time.
type slowValue struct {
	passes int
	quick  bool
	takes  time.Duration // 6 seconds when it is not set
}

func (v *slowValue) Pass() string {
	v.passes++
	if v.quick {
		return ""
	}
	time.Sleep(cmp.Or(v.takes, 6*time.Second)) // testlint:allow the clock of the test's bubble
	return ""
}

// A mail keeps the lines of a long stack trace.
func TestAMailKeepsTheLinesOfALongText(t *testing.T) {
	inRepository(t)
	trace := strings.TrimSuffix(strings.Repeat("at frame\n", 3000), "\n")
	page, _ := mailOf(t, "", map[string]interface{}{"PatternID": "p", "Source": "agent:loki", "Summary": trace})
	if n := strings.Count(page, "at frame<br>"); n != 2999 || strings.Contains(page, utils.ShortenedIncident) {
		t.Errorf("%d line breaks", n)
	}
}
