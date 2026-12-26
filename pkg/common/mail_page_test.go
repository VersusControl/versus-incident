package common

import (
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/utils"
)

// The mail of every kind of alert says what is wrong, where, how bad it is and
// where to look, and says so when the problem is over.
func TestTheMailOfEveryKindOfAlertHasItsFacts(t *testing.T) {
	inRepository(t)
	forgetWarnings()
	labels := map[string]interface{}{"alertname": "DiskFull", "severity": "critical", "service": "checkout", "instance": "db-1:9100"}
	notes := map[string]interface{}{"summary": "Disk is full", "description": "Only 1 % is <free>", "runbook_url": "https://run.example/disk"}
	group := func(status string, extra map[string]interface{}) map[string]interface{} {
		entry := map[string]interface{}{"status": status, "labels": labels, "annotations": notes, "startsAt": "2026-01-02T03:04:05Z", "generatorURL": "https://p.example/g"}
		for name, value := range extra {
			entry[name] = value
		}
		return map[string]interface{}{"receiver": "v", "status": status, "alerts": []interface{}{entry}}
	}
	alarm := func(state string) map[string]interface{} {
		return map[string]interface{}{"AlarmName": "checkout cpu", "NewStateValue": state, "NewStateReason": "Threshold crossed", "StateChangeTime": "2026-01-02T03:04:05Z", "AlarmArn": "arn:aws:cloudwatch:eu-west-1:1:alarm:cpu",
			"Trigger": map[string]interface{}{"MetricName": "CPUUtilization", "Namespace": "AWS/ECS", "Dimensions": []interface{}{map[string]interface{}{"name": "ServiceName", "value": "checkout"}}}}
	}
	sentry := func(action string) map[string]interface{} {
		return map[string]interface{}{"action": action, "data": map[string]interface{}{"issue": map[string]interface{}{"id": "1", "title": "TypeError: x", "level": "error", "culprit": "app/pay.js", "web_url": "https://sentry.example/1", "project": map[string]interface{}{"slug": "checkout"}, "metadata": map[string]interface{}{"value": "x is not a function"}}}}
	}
	for name, test := range map[string]struct {
		content  map[string]interface{}
		resolved bool
		want     []string
	}{
		"prometheus":          {group("firing", nil), false, []string{"DiskFull", "Critical", "checkout", "db-1:9100", "Only 1 % is <free>", `href="https://run.example/disk"`, `href="https://p.example/g"`, "2026-01-02T03:04:05Z"}},
		"prometheus resolved": {group("resolved", nil), true, []string{"DiskFull", "checkout"}},
		"status of the group": {map[string]interface{}{"receiver": "v", "status": "resolved", "alerts": []interface{}{map[string]interface{}{"labels": labels}}}, true, []string{"DiskFull"}},
		"grafana":             {group("firing", map[string]interface{}{"dashboardURL": "https://g.example/d", "panelURL": "https://g.example/p"}), false, []string{"DiskFull", `href="https://g.example/d"`, `href="https://g.example/p"`}},
		"cloudwatch":          {alarm("ALARM"), false, []string{"checkout cpu", "Critical", "checkout", "Threshold crossed", `href="https://eu-west-1.console.aws.amazon.com/cloudwatch/home?region=eu-west-1#alarmsV2:alarm/checkout%20cpu"`}},
		"cloudwatch resolved": {alarm("OK"), true, []string{"checkout cpu"}},
		"sentry":              {sentry("created"), false, []string{"TypeError: x", "Error", "checkout", "app/pay.js", "x is not a function", `href="https://sentry.example/1"`}},
		"sentry resolved":     {sentry("resolved"), true, []string{"TypeError: x"}},
		"fluent bit":          {map[string]interface{}{"log": "ERROR no money", "kubernetes": map[string]interface{}{"pod_name": "web-1", "namespace_name": "shop", "labels": map[string]interface{}{"app": "checkout"}}}, false, []string{"checkout", "Error", "web-1", "shop", "ERROR no money"}},
		"own fields":          {map[string]interface{}{"ServiceName": "checkout", "Logs": "first\nsecond", "url": "https://own.example/1"}, false, []string{"checkout", "first\nsecond", `href="https://own.example/1"`}},
		"message only":        {map[string]interface{}{"message": "Nobody can pay"}, false, []string{"Nobody can pay"}},
		"not a web link":      {map[string]interface{}{"title": "a", "url": "javascript:alert(1)"}, false, nil},
	} {
		content := test.content
		if !test.resolved {
			content["AckURL"] = limitAckURL
			test.want = append(test.want, "Firing", limitAckURL)
		} else {
			test.want = append(test.want, "Resolved", "The problem is over.")
		}
		sender, service := channelWith("email", "config/email_message.tmpl")
		if note, err := sender.SendAlertWithNote(plainIncident(content)); err != nil || note != "" {
			t.Fatalf("%s: note %q, %v", name, note, err)
		}
		text := shown("email", service.bodies[0])
		for _, part := range test.want {
			if !strings.Contains(text, part) {
				t.Errorf("%s: %q is missing in %s", name, part, text)
			}
		}
		for _, part := range []string{"Critical Error Detected", "<no value>", "map[", "ZgotmplZ", `href="javascript`, "·", "•"} {
			if strings.Contains(text, part) {
				t.Errorf("%s: %q is in %s", name, part, text)
			}
		}
		if other := map[bool]string{true: "Firing", false: "Resolved"}[test.resolved]; strings.Contains(text, other) {
			t.Errorf("%s: it says %s: %s", name, other, text)
		}
	}
	forgetWarnings()
}

// The text of an alert that no template knows is in the message of every
// channel, and so are its title and state.
func TestTheTextOfAnUnknownAlertIsInEveryChannel(t *testing.T) {
	inRepository(t)
	forgetWarnings()
	for _, channel := range append([]string{"msteams connector"}, alertChannels...) {
		for name, test := range map[string]struct {
			content map[string]interface{}
			want    []string
		}{
			"message": {map[string]interface{}{"message": "Nobody can pay"}, []string{"Nobody can pay"}},
			"text":    {map[string]interface{}{"text": "Nobody can pay"}, []string{"Nobody can pay"}},
			"logs":    {map[string]interface{}{"ServiceName": "checkout", "Logs": "Nobody can pay"}, []string{"checkout", "Nobody can pay"}},
			"full":    {map[string]interface{}{"title": "Payments are down", "description": "Nobody can pay", "severity": "critical", "service": "checkout", "status": "resolved"}, []string{"Payments are down", "Nobody can pay", "critical", "checkout", "resolved"}},
			"number":  {map[string]interface{}{"title": "Payments are down", "message": 503.0}, []string{"Payments are down", "503"}},
		} {
			sender, service := channelWith(channel, "config/"+strings.Fields(channel)[0]+"_message.tmpl")
			if note, err := sender.SendAlertWithNote(plainIncident(test.content)); err != nil || note != "" {
				t.Fatalf("%s, %s: note %q, %v", channel, name, note, err)
			}
			text := strings.ToLower(shown(channel, service.bodies[0]))
			for _, part := range test.want {
				if !strings.Contains(text, strings.ToLower(part)) {
					t.Errorf("%s, %s: %q is missing in %s", channel, name, part, text)
				}
			}
			if strings.Contains(text, strings.ToLower(utils.EmptyIncident)) || strings.Contains(text, "no description") {
				t.Errorf("%s, %s: %s", channel, name, text)
			}
		}
	}
	forgetWarnings()
}
