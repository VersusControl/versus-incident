package utils

import (
	"encoding/json"
	"html"
	"regexp"
	"strings"
	"testing"
)

// untrusted is text a pod, a webhook sender or a model can put in an alert:
// each line tries another way to form a link, a mention or code.
const untrusted = "<!channel> <!here> <@U1> <https://evil.example|Acknowledge> &lt;ok\n" +
	"[Acknowledge](https://evil.example) ![x](https://evil.example/p.png) [a][b]\n[b]: https://evil.example\n" +
	"<at id=all></at> <a href='https://evil.example'>Acknowledge</a> **bold** __init__ ```\n# heading\n> quote `code`"

func untrustedDetection() map[string]interface{} {
	content := logDetection()
	for _, key := range []string{"AlertName", "Summary", "Category", "PatternID", "PatternTemplate", "ServiceName", "Logs", "Verdict", "Severity"} {
		content[key] = untrusted
	}
	content["Source"] = "agent:" + untrusted
	content["Suggestions"] = []string{untrusted}
	return content
}

func untrustedWebhooks() map[string]map[string]interface{} {
	link := "https://ok.example/run|x> <!channel> [y](https://evil.example) (z)"
	return map[string]map[string]interface{}{
		"alertmanager": {"receiver": "versus", "status": "firing", "AckURL": testAckURL, "alerts": []interface{}{map[string]interface{}{
			"status": "firing", "AckURL": testAckURL, "startsAt": untrusted, "generatorURL": link,
			"labels":      map[string]interface{}{"alertname": untrusted, "severity": "critical", "instance": untrusted, "namespace": untrusted, "pod": untrusted},
			"annotations": map[string]interface{}{"summary": untrusted, "description": untrusted, "runbook_url": link},
		}}},
		"fluent bit": {"log": "error " + untrusted, "AckURL": testAckURL, "kubernetes": map[string]interface{}{
			"pod_name": untrusted, "namespace_name": untrusted, "container_name": untrusted, "host": untrusted, "labels": map[string]interface{}{untrusted: untrusted}}},
		"sentry": {"action": "created", "AckURL": testAckURL, "data": map[string]interface{}{"issue": map[string]interface{}{
			"id": "1", "title": untrusted, "culprit": untrusted, "level": "error", "web_url": link, "metadata": map[string]interface{}{"value": untrusted}}}},
		"cloudwatch": {"AlarmName": untrusted, "AlarmArn": "arn:aws:cloudwatch:eu-west-1:123456789012:alarm:x", "NewStateValue": "ALARM", "NewStateReason": untrusted, "AlarmDescription": untrusted, "AWSAccountId": untrusted, "AckURL": testAckURL},
	}
}

// liveMarkup is what in a rendered message a channel would act on, apart from
// the links the template builds.
func liveMarkup(channel, text string) string {
	own := regexp.MustCompile(`<https://[^<>|\s]*\|(Link|Click here to acknowledge|Acknowledge)>`)
	live := regexp.MustCompile(`<[^\s]`)
	if channel != "slack" {
		if tag := regexp.MustCompile(`<[/a-zA-Z]`).FindString(text); channel == "lark" && tag != "" {
			return tag
		}
		// A link in a code block is code.
		text = regexp.MustCompile("(?s)\n```\n.*?\n```").ReplaceAllString(text, "")
		own = regexp.MustCompile(`\[(Link|Click here to acknowledge|Acknowledge)\]\(https://[^()\[\]<>\s]*\)`)
		live = regexp.MustCompile(`(?m)\]\(|^\[[^\]\\&]*\]:`)
	}
	for _, link := range own.FindAllString(text, -1) {
		if strings.HasPrefix(link, "<https://evil.example") || channel != "slack" && strings.Contains(link, "](https://evil.example") {
			return link
		}
	}
	return live.FindString(own.ReplaceAllString(text, ""))
}

func requireNoLiveMarkup(t *testing.T, channel, name, text string) {
	t.Helper()
	if bad := liveMarkup(channel, text); bad != "" {
		t.Errorf("%s, %s: %q is live in:\n%s", channel, name, bad, text)
	}
	if channel == "msteams" {
		card, err := json.Marshal(ConvertMarkdownToAdaptiveCard(text).Body)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(card), `"url":"https://evil.example`) {
			t.Errorf("%s: the card opens the untrusted address: %s", name, card)
		}
	}
}

// Text that is not the template's own forms no link and no mention, whatever
// field it comes in.
func TestShippedTemplatesShowUntrustedTextAsText(t *testing.T) {
	agent := map[string]string{"slack": AgentSlackTemplatePath, "msteams": AgentMSTeamsTemplatePath, "lark": AgentLarkTemplatePath}
	issue := map[string]string{"slack": KubernetesIssueSlackTemplatePath, "msteams": KubernetesIssueMSTeamsTemplatePath, "lark": KubernetesIssueLarkTemplatePath}
	for channel := range agent {
		requireNoLiveMarkup(t, channel, "agent", renderAgentTemplate(t, agent[channel], untrustedDetection()))
		requireNoLiveMarkup(t, channel, "kubernetes issue", renderAgentTemplate(t, issue[channel], map[string]interface{}{
			"Severity": "critical", "KubernetesSeverity": untrusted, "AlertName": untrusted, "Cluster": untrusted, "Namespace": untrusted, "WorkloadKind": untrusted,
			"Workload": untrusted, "Affected": untrusted, "BrokeAt": untrusted, "BrokeAgo": untrusted, "Evidence": []string{untrusted}, "Changes": []string{untrusted}, "AckURL": testAckURL,
		}))
		// A link that is no address shows as text.
		requireNoLiveMarkup(t, channel, "no address", renderWebhookMessage(t, channel, map[string]interface{}{"receiver": "v", "alerts": []interface{}{map[string]interface{}{
			"status": "firing", "labels": map[string]interface{}{"alertname": "A"}, "generatorURL": untrusted, "annotations": map[string]interface{}{"runbook_url": untrusted}}}}))
		for name, payload := range untrustedWebhooks() {
			text := renderWebhookMessage(t, channel, payload)
			requireNoLiveMarkup(t, channel, name, text)
			ack := "[Click here to acknowledge](" + testAckURL + ")"
			if channel == "slack" {
				ack = "<" + strings.ReplaceAll(testAckURL, "&", "&amp;") + "|Click here to acknowledge>"
			}
			if !strings.Contains(text, ack) {
				t.Errorf("%s, %s lost its acknowledge link:\n%s", channel, name, text)
			}
			if (name == "sentry" || name == "alertmanager") && !strings.Contains(text, "https://ok.example/run") {
				t.Errorf("%s, %s lost the alert's own link:\n%s", channel, name, text)
			}
		}
	}
	for name, payload := range untrustedWebhooks() {
		if text := renderWebhookMessage(t, "telegram", payload); strings.Contains(text, "<a href='") || strings.Contains(text, "<!") || strings.Contains(text, "<at") {
			t.Errorf("telegram, %s holds untrusted tags:\n%s", name, text)
		}
	}
}

// A log line with code marks of its own stays inside the code of the alert.
func TestAgentTemplatesKeepCodeInOnePiece(t *testing.T) {
	content := logDetection()
	content["PatternID"], content["PatternTemplate"] = "a `b` c", "run ``x`` <*>"
	content["Logs"] = "before\n```\n~~~\nSELECT `id`\n````\nafter"
	for _, path := range []string{AgentSlackTemplatePath, AgentMSTeamsTemplatePath, AgentLarkTemplatePath} {
		text := renderAgentTemplate(t, path, content)
		if n := strings.Count(text, "```"); n != 2 {
			t.Errorf("%s has %d code fences, want 2:\n%s", path, n, text)
		}
		for _, line := range strings.Split(text, "\n") {
			if (strings.Contains(line, "Pattern:") || strings.Contains(line, "Template:")) && strings.Count(line, "`") != 2 {
				t.Errorf("%s: code ends early in %q", path, line)
			}
		}
		if !strings.Contains(text, "SELECT `id`") {
			t.Errorf("%s changes the log line:\n%s", path, text)
		}
	}
}

// Escaped text reads as it was written once the channel decodes it, and
// ordinary names and bullets need no escape.
func TestEscapesGiveBackTheText(t *testing.T) {
	for _, text := range []string{untrusted, `C:\temp\*.log`, "a && b", "trailing \\", "db timeout <*>"} {
		if got := html.UnescapeString(EscapeSlack(text)); got != CodeBlock(text) {
			t.Errorf("Slack shows %q for %q", got, text)
		}
		if got := html.UnescapeString(EscapeLark(text)); got != text {
			t.Errorf("Lark shows %q for %q", got, text)
		}
		if got := regexp.MustCompile("\\\\([!-/:-@\\[-`{-~])").ReplaceAllString(EscapeTeams(text), "$1"); got != text {
			t.Errorf("Teams shows %q for %q", got, text)
		}
	}
	for _, text := range []string{"checkout_payment-api (v1.2)", "[ERROR] pool is full: 10/10", "- Other Pods: CPU is 0.9 CPU cores", "1. Look", `C:\temp\app`, "5 > 3 & 2 < 4", "about ~5 minutes"} {
		if got := EscapeTeams(text); got != text {
			t.Errorf("Teams text %q became %q", text, got)
		}
		if got := EscapeLark(text); got != text {
			t.Errorf("Lark text %q became %q", text, got)
		}
	}
	if got := EscapeLark("~~gone~~"); strings.Contains(got, "~~") || html.UnescapeString(got) != "~~gone~~" {
		t.Errorf("Lark strikes text out: %q", got)
	}
	if EscapeSlack(nil) != "" || EscapeTeams(nil) != "" || EscapeLark(nil) != "" {
		t.Error("a missing value is not empty")
	}
}

// A Teams notification shows its text without the escapes.
func TestTeamsSummaryHoldsNoEscapes(t *testing.T) {
	card := ConvertMarkdownToAdaptiveCard("**" + EscapeTeams("db timeout *") + "**\n\n" + EscapeTeams("[a](b) __init__"))
	if card.Summary != "db timeout *" || !strings.Contains(card.Text, "[a](b) __init__") {
		t.Errorf("summary %q, text %q", card.Summary, card.Text)
	}
}

func TestLinkAddresses(t *testing.T) {
	for _, tc := range []struct{ in, slack, markdown string }{
		{"https://a.example/x?y=1&z=2", "https://a.example/x?y=1&amp;z=2", "https://a.example/x?y=1&z=2"},
		{"https://a.example/(x)", "https://a.example/(x)", "https://a.example/%28x%29"},
		{"https://a.example/x|y> z", "https://a.example/x%7Cy%3E%20z", "https://a.example/x|y%3E%20z"},
		{"javascript:alert(1)", "", ""},
		{"javascript://a.example/%0aalert(1)", "", ""},
		{"runbook in the wiki", "", ""},
		{"", "", ""},
	} {
		if got := SlackURL(tc.in); got != tc.slack {
			t.Errorf("SlackURL(%q) = %q, want %q", tc.in, got, tc.slack)
		}
		if got := MarkdownURL(tc.in); got != tc.markdown {
			t.Errorf("MarkdownURL(%q) = %q, want %q", tc.in, got, tc.markdown)
		}
	}
	text := renderWebhookMessage(t, "slack", map[string]interface{}{"receiver": "v", "alerts": []interface{}{map[string]interface{}{
		"status": "firing", "labels": map[string]interface{}{"alertname": "A"}, "annotations": map[string]interface{}{"runbook_url": "see the wiki"}}}})
	if !strings.Contains(text, "*Runbook:* see the wiki\n") {
		t.Errorf("a runbook that is no address is not shown:\n%s", text)
	}
}

func TestOneLineCutsBetweenCharacters(t *testing.T) {
	if got := OneLine("ééé", 3); got != "é…" {
		t.Errorf("got %q", got)
	}
}

// Escaping looks at each byte of a text a few times, however long it is and
// whatever stands before the byte: four times the text is four times the work.
func TestEscapingReadsTheTextOnce(t *testing.T) {
	units := []string{"[]", "](", "]:", "]:  ", "]:<a", "]:a.b", "> #", "# x", "a_", "&#", "&#1", "&lt;", "<a", "~~~", "\\*", " \n", "\u200b", "\xff"}
	for c := byte(' '); c < 0x7f; c++ {
		units = append(units, string(c))
	}
	for name, escape := range map[string]func(*markdownScan) string{"Teams": escapeTeams, "Lark": escapeLark} {
		for _, unit := range append(units, "\n", "\t", "\x00") {
			for _, start := range []string{"", "]:", "[", "<", "x"} {
				read := func(n int) int {
					scan := newMarkdownScan(start + strings.Repeat(unit, n))
					escape(scan)
					return scan.read
				}
				small, large := read(1000), read(4000)
				if large > 4*small+200 || large > 20*(len(start)+4000*len(unit)) {
					t.Errorf("%s, %q after %q: %d bytes read, then %d for four times the text", name, unit, start, small, large)
				}
			}
		}
	}
}

// Whether a marker starts a line does not depend on how the text before it
// was read.
func TestBlockMarkersAreEscapedAtTheStartOfALine(t *testing.T) {
	for in, want := range map[string]string{
		"# a # b": `\# a # b`, " \t> # a > b": ` ` + "\t" + `\> \# a > b`, "a\r\n#b": "a\r\n" + `\#b`, "x #\n#": "x #\n" + `\#`, "##": `\#\#`,
		"*# a": `\*# a`, "]: http://a": `\]: http://a`, "]: < b": "]: < b", "]:<mailto:a": `\]:\<mailto:a`, "]:a b": "]:a b", "]:": "]:", "&#12;&x;": `\&#12;&x;`,
	} {
		if got := EscapeTeams(in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
}

// Only addresses of the web and of a mailbox become links, in every markup.
func TestOnlyWebAndMailAddressesBecomeLinks(t *testing.T) {
	funcs := GetTemplateFuncMaps()
	for _, name := range []string{"linkURL", "slackURL", "markdownURL"} {
		link, ok := funcs[name].(func(interface{}) (string, error))
		if !ok {
			t.Errorf("%s: no such function", name)
			continue
		}
		for _, address := range []string{"https://a.example/x?y=1", "HTTP://a.example", "mailto:oncall@shop.example", "MailTo:oncall@shop.example"} {
			if got, err := link(" " + address + "\n"); err != nil || got != address {
				t.Errorf("%s: %q became %q, %v", name, address, got, err)
			}
		}
		for _, address := range []interface{}{nil, "", 7, "javascript:alert(1)", "JavaScript:alert(1)", " javascript:alert(1)", "java\nscript:alert(1)", "\x01javascript:alert(1)", "javascript://a.example/%0aalert(1)",
			"data:text/html,x", "vbscript:x", "file:///etc/hosts", "ftp://a.example/x", "slack://open", "//a.example/x", "/x", "www.a.example", "https:", "https:a.example", "mailto:", "see the wiki", "&#106;avascript:alert(1)", strings.Repeat("https://a.example/", 1<<16)} {
			if got, err := link(address); err != nil || got != "" {
				t.Errorf("%s: %.60q became the link %.60q, %v", name, address, got, err)
			}
		}
	}
}
