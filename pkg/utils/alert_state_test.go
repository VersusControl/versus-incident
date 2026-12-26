package utils

import (
	"encoding/json"
	"strings"
	"testing"
)

const (
	alertmanagerPayload = `{"receiver":"webhook-incident","status":"GROUP","alerts":[
		{"status":"ONE","labels":{"alertname":"PostgresqlDown","instance":"postgresql-prod-01","severity":"critical"},
		 "annotations":{"summary":"Postgresql down (instance postgresql-prod-01)","description":"Postgresql instance is down."},
		 "startsAt":"2023-10-01T12:34:56.789Z","endsAt":"2023-10-01T12:44:56.789Z","generatorURL":""},
		{"status":"TWO","labels":{"alertname":"PostgresqlDown","instance":"postgresql-prod-02"}}],
		"groupLabels":{"alertname":"PostgresqlDown"},"commonLabels":{"alertname":"PostgresqlDown","severity":"critical"},"externalURL":""}`
	grafanaPayload = `{"receiver":"versus","status":"GROUP","orgId":1,"alerts":[
		{"status":"ONE","labels":{"alertname":"High memory usage"},"dashboardURL":"https://grafana.example.com/d/1","panelURL":"","values":{"B":44.2}},
		{"status":"TWO","labels":{"alertname":"High CPU usage"}}],
		"groupLabels":{},"commonLabels":{},"commonAnnotations":{},"externalURL":"https://grafana.example.com/","version":"1","groupKey":"{}:{}",
		"truncatedAlerts":0,"title":"[X] (blue)","state":"STATE","message":"**X**"}`
	oldGrafanaPayload = `{"dashboardId":1,"evalMatches":[],"message":"Notification Message","orgId":1,"panelId":2,"ruleId":1,
		"ruleName":"Panel Title alert","ruleUrl":"http://localhost:3000/d/x","state":"STATE","tags":{},"title":"[X] Panel Title alert"}`
	cloudWatchPayload = `{"AlarmName":"RDS_CPU_High","AlarmDescription":"RDS CPU utilization over 80%","AWSAccountId":"123456789012",
		"NewStateValue":"STATE","NewStateReason":"Threshold Crossed","StateChangeTime":"2025-03-17T12:34:56.789Z","Region":"US East (N. Virginia)",
		"OldStateValue":"OK","Trigger":{"MetricName":"CPUUtilization","Namespace":"AWS/RDS","Threshold":80.0,
		"Dimensions":[{"Name":"DBInstanceIdentifier","Value":"my-rds-instance"}]}}`
	sentryPayload = `{"action":"STATE","data":{"issue":{"id":"123456","title":"Example Issue","shortId":"PROJECT-1","project":{"id":"1","slug":"example-project"},
		"status":"unresolved","level":"error","count":5}},"installation":{"uuid":"installation-uuid"},"actor":{"type":"user","id":"789","name":"John Doe"}}`
	sentryMetricPayload = `{"action":"STATE","data":{"description_text":"1000 events in the last 10 minutes","description_title":"Too many errors",
		"metric_alert":{"id":"4","status":20},"web_url":"https://sentry.io/"},"installation":{"uuid":"a"},"actor":{"type":"application"}}`
	kibanaPayload = `{"name":"High CPU Alert","message":"CPU usage exceeded 80% on server-01","status":"STATE",
		"kibanaUrl":"https://your-kibana-instance.com/app/management/insightsAndAlerting/rules/12345"}`
	fluentBitPayload = `{"date":1738999456.96342,"Logs":"[2023/01/22 09:46:49] [ ERROR ] status resolved, state ok","ServiceName":"order-service"}`
	datadogPayload   = `{"title":"[X] CPU is high","alert_transition":"STATE","alert_type":"success"}`
)

func with(payload string, oldnew ...string) string {
	return strings.NewReplacer(oldnew...).Replace(payload)
}

func TestReadAlertState(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		want          AlertState
	}{
		{"alertmanager firing", with(alertmanagerPayload, "GROUP", "firing", "ONE", "firing", "TWO", "firing"), AlertFiring},
		{"alertmanager one is over", with(alertmanagerPayload, "GROUP", "firing", "ONE", "resolved", "TWO", "firing"), AlertFiring},
		{"alertmanager all over", with(alertmanagerPayload, "GROUP", "resolved", "ONE", "resolved", "TWO", "resolved"), AlertOver},
		{"alertmanager group over, one is not", with(alertmanagerPayload, "GROUP", "resolved", "ONE", "resolved", "TWO", "firing"), AlertFiring},
		{"alertmanager alerts over, the group is not", with(alertmanagerPayload, "GROUP", "firing", "ONE", "resolved", "TWO", "resolved"), AlertFiring},
		{"alerts without a status of the group, one is not over", with(alertmanagerPayload, "GROUP", "", "ONE", "resolved", "TWO", "firing"), AlertFiring},
		{"alerts without a status of the group, all over", with(alertmanagerPayload, "GROUP", "", "ONE", "resolved", "TWO", "resolved"), AlertOver},
		{"alerts without a status of the group, one does not say", with(alertmanagerPayload, "GROUP", "", "ONE", "resolved", "TWO", ""), AlertFiring},
		{"group over, alerts say nothing", with(alertmanagerPayload, "GROUP", "resolved", "ONE", "", "TWO", ""), AlertOver},
		{"an empty group that is over", `{"status":"resolved","alerts":[]}`, AlertOver},
		{"group over, alerts is a number", `{"status":"resolved","alerts":3}`, AlertOver},
		{"alerts is a text", `{"alerts":["resolved"]}`, AlertFiring},
		{"a null among the alerts", `{"alerts":[{"status":"resolved"},null]}`, AlertFiring},

		{"grafana firing", with(grafanaPayload, "GROUP", "firing", "ONE", "firing", "TWO", "resolved", "STATE", "alerting"), AlertFiring},
		{"grafana over", with(grafanaPayload, "GROUP", "resolved", "ONE", "resolved", "TWO", "resolved", "STATE", "ok"), AlertOver},
		{"grafana, its two fields disagree", with(grafanaPayload, "GROUP", "firing", "ONE", "firing", "TWO", "firing", "STATE", "ok"), AlertFiring},
		{"alerts were left out", `{"alerts":[{"status":"resolved"}],"truncatedAlerts":2}`, AlertFiring},
		{"alerts were left out of a group that is over", `{"status":"resolved","alerts":[{"status":"resolved"}],"truncatedAlerts":2}`, AlertOver},
		{"no alert was left out", `{"alerts":[{"status":"resolved"}],"truncatedAlerts":0}`, AlertOver},

		{"old grafana firing", with(oldGrafanaPayload, "STATE", "alerting"), AlertFiring},
		{"old grafana over", with(oldGrafanaPayload, "STATE", "ok"), AlertOver},
		{"old grafana without data", with(oldGrafanaPayload, "STATE", "no_data"), AlertNoData},
		{"old grafana paused", with(oldGrafanaPayload, "STATE", "paused"), AlertFiring},

		{"cloudwatch firing", with(cloudWatchPayload, "STATE", "ALARM"), AlertFiring},
		{"cloudwatch over", with(cloudWatchPayload, "STATE", "OK"), AlertOver},
		{"cloudwatch without data", with(cloudWatchPayload, "STATE", "INSUFFICIENT_DATA"), AlertNoData},

		{"sentry new issue", with(sentryPayload, "STATE", "created"), AlertFiring},
		{"sentry issue over", with(sentryPayload, "STATE", "resolved"), AlertOver},
		{"sentry issue archived", with(sentryPayload, "STATE", "archived"), AlertFiring},
		{"sentry issue is back", with(sentryPayload, "STATE", "unresolved"), AlertFiring},
		{"sentry metric firing", with(sentryMetricPayload, "STATE", "critical"), AlertFiring},
		{"sentry metric over", with(sentryMetricPayload, "STATE", "resolved"), AlertOver},

		{"kibana firing", with(kibanaPayload, "STATE", "active"), AlertFiring},
		{"kibana recovered", with(kibanaPayload, "STATE", "recovered"), AlertOver},
		{"kibana ok", with(kibanaPayload, "STATE", "OK"), AlertOver},

		{"fluent bit", fluentBitPayload, AlertFiring},
		{"datadog firing", with(datadogPayload, "STATE", "Triggered"), AlertFiring},
		{"datadog over", with(datadogPayload, "STATE", "Recovered"), AlertOver},
		{"datadog without data", with(datadogPayload, "STATE", "No Data"), AlertNoData},
		{"datadog still without data", with(datadogPayload, "STATE", "Re-No Data"), AlertNoData},
		{"datadog warns", with(datadogPayload, "STATE", "Warn"), AlertFiring},

		{"own webhook, resolved", `{"title":"x","status":" Resolved "}`, AlertOver},
		{"own webhook, resolved in state", `{"title":"x","status":"","state":"RESOLVED"}`, AlertOver},
		{"own webhook, resolved in alertState", `{"title":"x","alertState":"resolved"}`, AlertOver},
		{"own webhook, the first field decides", `{"title":"x","status":"firing","state":"resolved"}`, AlertFiring},
		{"own webhook, status ok", `{"service":"checkout","status":"ok","message":"payment failed"}`, AlertFiring},
		{"own webhook, status closed", `{"title":"x","status":"closed"}`, AlertFiring},
		{"own webhook, state ok and a rule", `{"ruleName":"nightly","state":"ok"}`, AlertFiring},
		{"own webhook, action resolved", `{"title":"x","action":"resolved"}`, AlertFiring},
		{"own webhook, action resolved and data", `{"action":"resolved","data":{"id":1}}`, AlertFiring},
		{"own webhook, a new state without an alarm", `{"title":"x","NewStateValue":"OK"}`, AlertFiring},
		{"own webhook, status is a number", `{"title":"x","status":200}`, AlertFiring},
		{"fields disagree, in another letter case", `{"state":"resolved","Status":"firing"}`, AlertFiring},
		{"fields disagree, resolved comes first", `{"status":"resolved","state":"Alerting"}`, AlertFiring},
		{"one field in two letter cases", `{"status":"resolved","STATUS":"FIRING"}`, AlertFiring},
		{"resolved, but the alarm is on", `{"status":"resolved","AlarmName":"cpu","NewStateValue":"ALARM"}`, AlertFiring},
		{"resolved, but triggered again", `{"status":"resolved","alert_transition":"Re-Triggered"}`, AlertFiring},
		{"an alert of a resolved group fires in state", `{"status":"resolved","alerts":[{"state":"firing"}]}`, AlertFiring},
		{"an alert disagrees with itself", `{"alerts":[{"status":"resolved"},{"status":"resolved","State":"firing"}]}`, AlertFiring},
		{"a list in another letter case", `{"status":"resolved","alerts":[],"Alerts":[{"status":"firing"}]}`, AlertFiring},
		{"kibana ok, one of its alerts fires", `{"status":"ok","kibanaUrl":"https://kibana.example.com","alerts":[{"status":"firing"}]}`, AlertFiring},
		{"resolved, state is a place", `{"status":"resolved","state":"CA"}`, AlertOver},
		{"resolved, was firing before", `{"status":"resolved","OldStateValue":"ALARM","message":"firing"}`, AlertOver},
		{"nothing", `{}`, AlertFiring},
		{"null", `null`, AlertFiring},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var content map[string]interface{}
			if err := json.Unmarshal([]byte(tc.payload), &content); err != nil {
				t.Fatal(err)
			}
			if got := ReadAlertState(content); got != tc.want {
				t.Errorf("state = %q, want %q", got, tc.want)
			}
		})
	}
}

// Our own code builds alerts with typed lists and maps.
func TestReadAlertStateOfTypedLists(t *testing.T) {
	alerts := []map[string]string{{"status": "resolved"}, {"status": "firing"}}
	content := map[string]interface{}{"Status": "resolved", "alerts": alerts}
	if got := ReadAlertState(content); got != AlertFiring {
		t.Errorf("state = %q with an alert that goes on", got)
	}
	alerts[1]["status"] = "resolved"
	if got := ReadAlertState(content); got != AlertOver {
		t.Errorf("state = %q with every alert over", got)
	}
}
