package common

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/utils"
)

// liveScript is an address that runs code, where a channel makes a link of it.
var liveScript = regexp.MustCompile(`(?i)href=\\?"\s*javascript:|<javascript:|\]\(\s*javascript:|"url":\s*"javascript:`)

// Only a web or mail address of an alert becomes a link; another one is shown as
// text, in every channel, for alerts with and without a template of their own.
func TestAnAddressThatRunsCodeIsShownAsText(t *testing.T) {
	inRepository(t)
	const script, mailbox = "javascript:alert(1)", "mailto:oncall@shop.example"
	letters := regexp.MustCompile(`[\\ ]`)
	kinds := map[string]func(address, runbook string) map[string]interface{}{
		"prometheus": func(address, runbook string) map[string]interface{} {
			return map[string]interface{}{"receiver": "v", "alerts": []interface{}{map[string]interface{}{"generatorURL": address, "labels": map[string]interface{}{"alertname": "Down"}, "annotations": map[string]interface{}{"runbook_url": runbook}}}}
		},
		"grafana": func(address, runbook string) map[string]interface{} {
			return map[string]interface{}{"receiver": "v", "alerts": []interface{}{map[string]interface{}{"dashboardURL": address, "labels": map[string]interface{}{"alertname": "Down"}, "annotations": map[string]interface{}{"runbook_url": runbook}}}}
		},
		"sentry": func(address, _ string) map[string]interface{} {
			return map[string]interface{}{"data": map[string]interface{}{"issue": map[string]interface{}{"title": "Down", "web_url": address}}}
		},
		"any": func(address, runbook string) map[string]interface{} {
			return map[string]interface{}{"title": "Down", "url": address, "runbook": runbook}
		},
		"group": func(address, runbook string) map[string]interface{} {
			return map[string]interface{}{"url": address, "runbook": runbook, "alerts": []interface{}{map[string]interface{}{"title": "Down"}}}
		},
	}
	for _, channel := range alertChannels {
		for kind, alert := range kinds {
			if kind == "group" && channel == "email" {
				continue // a mail shows the links of each alert, and none of the group
			}
			send := func(address, runbook string) string {
				sender, service := channelWith(channel, "config/"+strings.Fields(channel)[0]+"_message.tmpl")
				if note, err := sender.SendAlertWithNote(plainIncident(alert(address, runbook))); err != nil || note != "" || len(service.bodies) != 1 {
					t.Fatalf("%s, %s: %d messages, note %q, %v", channel, kind, len(service.bodies), note, err)
				}
				return shown(channel, service.bodies[0])
			}
			text := send(script, script+"//book")
			if live := liveScript.FindString(text); live != "" {
				t.Errorf("%s, %s: %q is live in %.2500s", channel, kind, live, text)
			}
			wanted := []string{"javascript:alert(1)"}
			if kind != "sentry" {
				wanted = append(wanted, "javascript:alert(1)//book")
			}
			for _, want := range wanted {
				if !strings.Contains(letters.ReplaceAllString(text, ""), want) {
					t.Errorf("%s, %s: %q is not shown in %.2500s", channel, kind, want, text)
				}
			}
			if text = send(mailbox, mailbox); !strings.Contains(text, mailbox) {
				t.Errorf("%s, %s: no mail address in %.2500s", channel, kind, text)
			}
		}
	}
}

// The links that Versus makes itself pass the same check, in the templates it
// ships and in the text around them.
func TestTheLinksOfVersusPassTheSameCheck(t *testing.T) {
	const script = "javascript:alert(1)"
	issue := map[string]interface{}{"AlertKind": "kubernetes_issue", "AlertName": "Down", "Links": []interface{}{map[string]interface{}{"label": "Open", "url": script}}}
	utils.MarkInternalAlert(issue)
	slackIssue := exampleFile(t, "config/kubernetes_issue_slack.tmpl")
	inRepository(t)
	for _, channel := range alertChannels {
		for kind, content := range map[string]map[string]interface{}{
			"any":   {"title": "Down"},
			"agent": {"PatternID": "p", "Source": "agent:logs", "AlertName": "Down"},
			"issue": issue,
		} {
			content["AckURL"] = script
			sender, service := channelWith(channel, "config/"+strings.Fields(channel)[0]+"_message.tmpl")
			if p, ok := sender.(*SlackProvider); ok {
				p.msgProps.DisableButton = true
			}
			if _, err := sender.SendAlertWithNote(plainIncident(content)); err != nil || len(service.bodies) != 1 {
				t.Fatalf("%s, %s: %d messages, %v", channel, kind, len(service.bodies), err)
			}
			text := shown(channel, service.bodies[0])
			if live := liveScript.FindString(text); live != "" {
				t.Errorf("%s, %s: %q is live", channel, kind, live)
			}
			links := 1
			if kind == "issue" {
				links = 2
			}
			if channel == "msteams" {
				links *= 2 // a card holds its text a second time, for clients that show no cards
			}
			if kind == "issue" && channel == "slack" {
				// Slack gets only issue links to Versus, before its template.
				text, links = renderExample(t, channel, slackIssue, content), 2
			}
			if n := strings.Count(strings.ReplaceAll(text, "\\", ""), script); n != links {
				t.Errorf("%s, %s: %d of %d addresses are shown in %.2000s", channel, kind, n, links, text)
			}
		}
	}
	for _, style := range []utils.MessageStyle{utils.HTMLStyle, utils.SlackStyle, utils.MarkdownStyle} {
		if link := (utils.MessageFit{Style: style, AckURL: script}).AckLink("**a**"); link != "" {
			t.Errorf("%v: %q", style, link)
		}
	}
	card := utils.ConvertMarkdownToAdaptiveCard("[Open](javascript:alert) and [Docs](https://a.example/x)")
	encoded, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(encoded); liveScript.MatchString(text) || !strings.Contains(text, "https://a.example/x") {
		t.Errorf("a card for Teams: %s", text)
	}
}
