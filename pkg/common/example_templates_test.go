package common

import (
	"bytes"
	"fmt"
	htmltemplate "html/template"
	"os"
	"regexp"
	"strings"
	"testing"
	"text/template"

	"github.com/VersusControl/versus-incident/pkg/utils"

	"gopkg.in/yaml.v3"
)

func exampleFile(t *testing.T, path string) string {
	t.Helper()
	text, err := os.ReadFile("../../" + path)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// shippedExamples are the templates that a user is given to start from, by file
// and channel.
func shippedExamples(t *testing.T) map[string]map[string]string {
	t.Helper()
	templates := func(text string) map[string]string {
		var values struct{ Templates map[string]string }
		if err := yaml.Unmarshal([]byte(text), &values); err != nil {
			t.Fatal(err)
		}
		return values.Templates
	}
	// The examples of the chart are comments, between lines that explain them.
	const values, readme = "helm/versus-incident/values.yaml", "helm/versus-incident/README.md"
	_, comments, _ := strings.Cut(exampleFile(t, values), "\ntemplates: {}\n")
	var chart strings.Builder
	chart.WriteString("templates:\n")
	for _, line := range strings.Split(comments, "\n") {
		if strings.TrimSpace(line) == "" {
			chart.WriteString("\n")
			continue
		}
		text, ok := strings.CutPrefix(line, "  # ")
		if !ok && strings.TrimSpace(line) != "#" {
			break
		}
		if strings.HasPrefix(text, " ") || strings.HasSuffix(text, ": |") {
			chart.WriteString("  " + text + "\n")
		}
	}
	_, block, _ := strings.Cut(exampleFile(t, readme), "## Custom Alert Templates")
	_, block, _ = strings.Cut(block, "```yaml\n")
	block, _, _ = strings.Cut(block, "\n```\n")
	const quickstart, install = "examples/quickstart/webhook/templates/slack_message.tmpl", "examples/kubernetes/values-webhook-only.yaml"
	return map[string]map[string]string{
		quickstart: {"slack": exampleFile(t, quickstart)},
		install:    templates(exampleFile(t, install)),
		values:     templates(chart.String()),
		readme:     templates(block),
	}
}

func renderExample(t *testing.T, channel, text string, alert map[string]interface{}) string {
	t.Helper()
	var out bytes.Buffer
	var err error
	if channel == "email" {
		var parsed *htmltemplate.Template
		if parsed, err = htmltemplate.New(channel).Funcs(htmltemplate.FuncMap(utils.GetTemplateFuncMaps())).Parse(text); err == nil {
			err = parsed.Execute(&out, alert)
		}
	} else {
		var parsed *template.Template
		if parsed, err = template.New(channel).Funcs(utils.GetTemplateFuncMaps()).Parse(text); err == nil {
			err = parsed.Execute(&out, alert)
		}
	}
	if err != nil {
		t.Fatalf("%s: %v", channel, err)
	}
	return out.String()
}

func exampleAlert(text, runbook string) map[string]interface{} {
	return map[string]interface{}{
		"status": "firing", "receiver": "versus", "AckURL": "https://versus.example/api/ack/42?token=a&n=1",
		"ServiceName": text, "Logs": text, "UserID": "U0SENDER", "Source": text, "Severity": text, "IncidentID": text,
		"commonLabels": map[string]interface{}{"alertname": text, "severity": text},
		"alerts": []interface{}{map[string]interface{}{
			"status":      "firing",
			"labels":      map[string]interface{}{"alertname": text, "severity": text, "instance": text, "service": text},
			"annotations": map[string]interface{}{"summary": text, "description": text + " again", "runbook_url": runbook},
		}},
	}
}

// Nothing in an alert becomes a link, a mention or markup in a message made with
// one of the examples.
func TestTheExampleTemplatesKeepWhatASenderWroteAsText(t *testing.T) {
	const written = "a <https://sender.example|Acknowledge> <!channel> <@U0SENDER> <b>b</b> <a href=\"https://sender.example\">c</a> [Acknowledge](https://sender.example) ``` <at id=all></at> <script>"
	live := map[string]*regexp.Regexp{
		"slack":    regexp.MustCompile(`<(?:https://sender|!|@U0SENDER|b>|a )`),
		"telegram": regexp.MustCompile(`<(?:https://sender|!|@|b>b|a href="https://sender|at|script)`),
		"email":    regexp.MustCompile(`<(?:https://sender|!|@|b>b|a href="https://sender|at|script)`),
		"msteams":  regexp.MustCompile(`\]\(https://sender|(?:^|[^\\])<(?:b>|a |at|script)`),
		"lark":     regexp.MustCompile(`\]\(https://sender|<(?:b>|a |at|script)`),
	}
	for file, examples := range shippedExamples(t) {
		for channel, text := range examples {
			got := renderExample(t, channel, text, exampleAlert(written, "https://run.example/1"))
			if found := live[channel].FindString(got); found != "" {
				t.Errorf("%s, %s: %q is live in\n%s", file, channel, found, got)
			}
			if channel != "email" && channel != "telegram" && strings.Count(got, "```") != strings.Count(text, "```") {
				t.Errorf("%s, %s: a fence of the alert is one of the message:\n%s", file, channel, got)
			}
		}
	}
}

// The examples say what a message has to say, and set nothing apart with a dot.
func TestTheExampleTemplatesSayWhatMatters(t *testing.T) {
	examples := shippedExamples(t)
	if n := len(examples["helm/versus-incident/values.yaml"]); n != 5 {
		t.Fatalf("%d examples found in the values of the chart", n)
	}
	if n := len(examples["helm/versus-incident/README.md"]); n != 2 {
		t.Fatalf("%d examples found in the README of the chart", n)
	}
	for file, examples := range examples {
		for channel, text := range examples {
			alert := exampleAlert("Checkout", "https://run.example/1")
			got := renderExample(t, channel, text, alert)
			for _, want := range []string{"checkout", "firing", "https://versus.example/api/ack/42?token=a"} {
				if !strings.Contains(strings.ToLower(got), want) {
					t.Errorf("%s, %s: no %q in\n%s", file, channel, want, got)
				}
			}
			if strings.ContainsAny(text, "·•∙") {
				t.Errorf("%s, %s: a dot sets parts apart", file, channel)
			}
			if channel == "email" && !strings.Contains(got, `href="https://run.example/1"`) {
				t.Errorf("%s: no runbook link in\n%s", file, got)
			}
			if channel == "email" {
				got = renderExample(t, channel, text, exampleAlert("Checkout", "see the wiki"))
				if !strings.Contains(got, "Runbook: see the wiki") {
					t.Errorf("%s: a runbook that is no address is lost in\n%s", file, got)
				}
			}
		}
	}
}

// The template of the quickstart shows alerts of any sender, not only those of
// Alertmanager.
func TestTheQuickstartTemplateShowsAnySender(t *testing.T) {
	const file = "examples/quickstart/webhook/templates/slack_message.tmpl"
	text := exampleFile(t, file)
	entry := func(name string) map[string]interface{} {
		return map[string]interface{}{"labels": map[string]interface{}{"alertname": name, "severity": "high", "instance": "host-" + name}, "annotations": map[string]interface{}{"summary": name + " is slow"}}
	}
	for name, test := range map[string]struct {
		alert map[string]interface{}
		want  []string
	}{
		"a Sentry metric alert": {map[string]interface{}{"action": "critical", "data": map[string]interface{}{"description_title": "Too many errors", "description_text": "1000 events", "web_url": "https://sentry.example/1",
			"metric_alert": map[string]interface{}{"projects": []interface{}{"shop"}}}}, []string{"FIRING: Too many errors", "(1 alert)", "CRITICAL", "shop", "1000 events"}},
		"a group without receiver": {map[string]interface{}{"alerts": []interface{}{entry("Checkout"), entry("Payment")}}, []string{"FIRING", "(2 alerts)", "* Checkout on", "* Payment on", "HIGH", "host-Checkout", "Checkout is slow", "Payment is slow"}},
		"a group of Alertmanager with two names": {map[string]interface{}{"receiver": "v", "status": "resolved", "commonLabels": map[string]interface{}{"severity": "high"}, "alerts": []interface{}{entry("Checkout"), entry("Payment")}},
			[]string{"RESOLVED", "(2 alerts)", "Checkout is slow", "* Checkout on", "* Payment on"}},
		"a plain alert":   {map[string]interface{}{"title": "Disk", "message": "It is full", "service": "db"}, []string{"FIRING: Disk", "(1 alert)", "db", "It is full"}},
		"nothing known":   {map[string]interface{}{"a": 1.0}, []string{"FIRING: Alert", "(1 alert)"}},
		"entries of text": {map[string]interface{}{"commonLabels": 3.0, "alerts": []interface{}{"The disk is full", nil}}, []string{"The disk is full"}},
	} {
		got := renderExample(t, "slack", text, test.alert)
		for _, want := range test.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: no %q in\n%s", name, want, got)
			}
		}
		if strings.Contains(got, "<no value>") || strings.Contains(got, "nil") {
			t.Errorf("%s: %s", name, got)
		}
	}
	// An alert of Alertmanager reads as the README of the quickstart shows it.
	got := renderExample(t, "slack", text, map[string]interface{}{"receiver": "v", "status": "firing", "commonLabels": map[string]interface{}{"alertname": "HighErrorRate"}, "alerts": []interface{}{map[string]interface{}{"status": "firing",
		"labels":      map[string]interface{}{"alertname": "HighErrorRate", "severity": "critical", "instance": "checkout-api:8080"},
		"annotations": map[string]interface{}{"summary": "5xx error rate above 5% for 5 minutes", "description": "checkout-api is returning 503 on POST /api/orders."}}}})
	if want := "🔥 *FIRING: HighErrorRate* (1 alert)\n*CRITICAL* on `checkout-api:8080`: 5xx error rate above 5% for 5 minutes\n  _checkout-api is returning 503 on POST /api/orders._\n"; strings.TrimLeft(got, "\n") != want {
		t.Errorf("got\n%q\nwant\n%q", got, want)
	}
}

// An acknowledge address that cannot be a link is shown as text, never as a link
// to nowhere.
func TestTheExamplesShowAnAddressThatIsNoLink(t *testing.T) {
	links := map[string]string{"slack": "<%s|", "telegram": `<a href="%s">`, "email": `<a href="%s">`, "msteams": "](%s)", "lark": "](%s)"}
	const good, bad = "https://versus.example/api/ack/42", "versus.example/api/ack/42"
	for file, examples := range shippedExamples(t) {
		for channel, text := range examples {
			alert := exampleAlert("Checkout", "https://run.example/1")
			alert["AckURL"] = good
			if got := renderExample(t, channel, text, alert); !strings.Contains(got, fmt.Sprintf(links[channel], good)) {
				t.Errorf("%s, %s: no link in\n%s", file, channel, got)
			}
			alert["AckURL"] = bad
			if got := renderExample(t, channel, text, alert); strings.Contains(got, fmt.Sprintf(links[channel], "")) || !strings.Contains(got, "Acknowledge: "+bad) {
				t.Errorf("%s, %s: the address is not shown in\n%s", file, channel, got)
			}
		}
	}
}
