package utils

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func decoded(t *testing.T, body string) map[string]interface{} {
	t.Helper()
	var alert map[string]interface{}
	if err := json.Unmarshal([]byte(body), &alert); err != nil {
		t.Fatal(err)
	}
	return alert
}

// The payloads are those of Sentry's documentation, made shorter.
func TestSentryAlertsAreDescribed(t *testing.T) {
	metric := func(action string) string {
		return `{"action":"` + action + `","actor":{"id":"sentry","name":"Sentry","type":"application"},"data":{"description_text":"1000 events in the last 10 minutes\\nFilter: level:error","description_title":"Too many errors now",
			"metric_alert":{"alert_rule":{"aggregate":"count()","name":"Too many errors","projects":["bar"],"status":0},"date_closed":null,"date_created":"2020-09-13T12:26:40.000000Z","date_started":"2020-09-13T12:26:39.000000Z","id":"4","projects":["bar","shop"],"status":2,"title":"Sacred Marmot"},
			"web_url":"https://sentry.io/organizations/baz/alerts/1/"},"installation":{"uuid":"a8e5d37a"}}`
	}
	known := AlertDescription{Title: "Too many errors now", Status: "Firing", Severity: "Critical", Service: "bar, shop", Time: "2020-09-13T12:26:39.000000Z", Text: "1000 events in the last 10 minutes\nFilter: level:error",
		Links: []AlertLink{{"Details", "https://sentry.io/organizations/baz/alerts/1/"}}}
	warning, resolved := known, known
	warning.Severity = "Warning"
	resolved.Status, resolved.Severity = "Resolved", ""
	for name, test := range map[string]struct {
		body string
		want AlertDescription
	}{
		"critical": {metric("critical"), known},
		"warning":  {metric("warning"), warning},
		"resolved": {metric("resolved"), resolved},
		"without its texts": {`{"action":"critical","data":{"metric_alert":{"title":"Sacred Marmot","projects":[7,null],"alert_rule":{"name":"Too many errors"}}}}`,
			AlertDescription{Title: "Too many errors", Status: "Firing", Severity: "Critical"}},
		"with other types": {`{"action":7,"data":{"description_title":["a"],"web_url":"no address","metric_alert":{"title":"Sacred Marmot","projects":"bar","alert_rule":[]}}}`,
			AlertDescription{Title: "Sacred Marmot", Status: "Firing"}},
		"a rule about issues": {`{"action":"triggered","data":{"triggered_rule":"Very Important Alert!","event":{"culprit":"?(<anonymous>)","datetime":"2019-08-19T21:06:17.677000Z","timestamp":1566248777.677,"level":"error","message":"","title":"ReferenceError: heck is not defined","url":"https://sentry.io/api/0/projects/x/","web_url":"https://sentry.io/organizations/test-org/issues/1/"}}}`,
			AlertDescription{Title: "ReferenceError: heck is not defined", Status: "Firing", Severity: "Error", Resource: "?(<anonymous>)", Time: "2019-08-19T21:06:17.677000Z", Text: "Alert rule: Very Important Alert!", Links: []AlertLink{{"Details", "https://sentry.io/organizations/test-org/issues/1/"}}}},
		"not of Sentry": {`{"title":"Disk","data":{"web_url":"https://a.example","description_title":"x"}}`, AlertDescription{Title: "Disk", Status: "Firing"}},
	} {
		t.Setenv("DEFAULT_RUNBOOK_URL", "")
		if got := DescribeAlert(decoded(t, test.body)); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, test.want)
		}
	}
}

// Every alert of a group is described, and nothing the group says itself is
// lost.
func TestEachAlertOfAGroupIsDescribed(t *testing.T) {
	const a, b = `{"labels":{"alertname":"A","service":"s1"},"annotations":{"description":"first"}}`, `{"status":"resolved","labels":{"alertname":"B"},"annotations":{"description":"second"},"generatorURL":"https://b.example"}`
	for name, test := range map[string]struct {
		body string
		want []string // title, status, service, severity, text, link
	}{
		"one alert":             {`{"alerts":[` + a + `]}`, []string{"A|Firing|s1||first|"}},
		"several alerts":        {`{"alerts":[` + a + `,` + b + `,null,"third"]}`, []string{"A|Firing|s1||first|", "B|Resolved|||second|https://b.example", "|Firing|||third|"}},
		"what the group shares": {`{"title":"Shop","severity":"high","service":"web","url":"https://g.example","alerts":[` + a + `,"third"]}`, []string{"A|Firing|s1|High|first|https://g.example", "Shop|Firing|web|High|third|https://g.example"}},
		"a text of the group":   {`{"title":"Shop","message":"Look here","Alerts":[` + a + `,` + b + `]}`, []string{"Shop|Firing|||Look here|", "A|Firing|s1||first|", "B|Resolved|||second|https://b.example"}},
		"a text without title":  {`{"status":"resolved","message":"Look here","alerts":[` + b + `,` + b + `]}`, []string{"2 alerts|Resolved|||Look here|", "B|Resolved|||second|https://b.example", "B|Resolved|||second|https://b.example"}},
		"the text of an alert":  {`{"title":"Shop","message":"first","alerts":[` + a + `]}`, []string{"Shop|Firing|||first|", "A|Firing|s1||first|"}},
		"a title of the group":  {`{"title":"Shop","alerts":[` + a + `,` + b + `]}`, []string{"Shop|Firing|||2 alerts|", "A|Firing|s1||first|", "B|Resolved|||second|https://b.example"}},
		"the same title":        {`{"title":"A","message":"first","alerts":[` + a + `]}`, []string{"A|Firing|s1||first|"}},
		"an alert without text": {`{"title":"A","message":"Look here","alerts":[{"labels":{"alertname":"A"}}]}`, []string{"A|Firing|||Look here|"}},
		"no alerts":             {`{"title":"Shop","message":"m","alerts":[]}`, []string{"Shop|Firing|||m|"}},
		"an empty alert":        {`{"title":"Shop","message":"m","alerts":{}}`, []string{"Shop|Firing|||m|"}},
		"a number of alerts":    {`{"title":"Shop","message":"m","alerts":3}`, []string{"Shop|Firing|||m|"}},
		"yes":                   {`{"title":"Shop","alerts":true}`, []string{"Shop|Firing||||"}},
		"one alert, no list":    {`{"alerts":` + a + `}`, []string{"A|Firing|s1||first|"}},
		"only a text":           {`{"title":"Shop","alerts":"the disk is full"}`, []string{"Shop|Firing|||the disk is full|"}},
		"not a group":           {a, []string{"A|Firing|s1||first|"}},
	} {
		var got []string
		for _, d := range DescribeEach(decoded(t, test.body)) {
			got = append(got, strings.Join([]string{d.Title, d.Status, d.Service, d.Severity, d.Text, d.Link()}, "|"))
		}
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, test.want)
		}
	}
}

func TestASeverityStartsWithAWholeLetter(t *testing.T) {
	for severity, want := range map[string]string{"\u00e9lev\u00e9": "\u00c9lev\u00e9", "\u4e25\u91cd": "\u4e25\u91cd", "HIGH": "High", "\u00c9LEV\u00c9": "\u00c9lev\u00e9", "1": "1"} {
		if got := DescribeAlert(map[string]interface{}{"title": "a", "severity": severity}).Severity; got != want {
			t.Errorf("%q became %q, want %q", severity, got, want)
		}
	}
}

// An address that cannot be a link is kept apart, for a message to show as text.
func TestAnAddressThatIsNoLinkIsKeptApart(t *testing.T) {
	d := DescribeAlert(map[string]interface{}{"title": "a", "url": "javascript:alert(1)", "dashboardURL": "https://a.example", "generatorURL": "mailto:a@b.example", "panelURL": "/d/1", "ruleUrl": "https://a.example"})
	if want := []AlertLink{{"Dashboard", "https://a.example"}, {"Query", "mailto:a@b.example"}}; !reflect.DeepEqual(d.Links, want) {
		t.Errorf("links %v", d.Links)
	}
	if want := []AlertLink{{"Details", "javascript:alert(1)"}}; !reflect.DeepEqual(d.Addresses, want) {
		t.Errorf("addresses %v", d.Addresses)
	}
	if d.Address() != "https://a.example" || (AlertDescription{Addresses: d.Addresses}).Address() != "javascript:alert(1)" || (AlertDescription{}).Address() != "" {
		t.Error("the address to show is another one")
	}
}
