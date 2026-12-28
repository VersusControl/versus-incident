package utils

import (
	"fmt"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// AlertDescription is what a message says of any alert, whoever sent it. What
// the alert does not tell is empty, except Status.
type AlertDescription struct {
	Title    string
	Status   string // Firing, Resolved or No data
	Severity string
	Service  string
	Resource string
	Time     string
	Text     string
	Logs     string // the log lines, when they are not the text
	Runbook  string
	Links    []AlertLink // without the runbook
	// Addresses are those the alert gives for a link that cannot be one. Show
	// them as text.
	Addresses []AlertLink
}

// AlertLink is an address in an alert.
type AlertLink struct{ Label, URL string }

// Link is the first address that is not the runbook, or "".
func (d AlertDescription) Link() string {
	if len(d.Links) == 0 {
		return ""
	}
	return d.Links[0].URL
}

// Address is Link, or else the first address that cannot be a link.
func (d AlertDescription) Address() string {
	if len(d.Links) == 0 && len(d.Addresses) > 0 {
		return d.Addresses[0].URL
	}
	return d.Link()
}

// DescribeAlert describes an alert as a whole.
func DescribeAlert(alert interface{}) AlertDescription {
	return describe(NewFoldedPayload(Fields(alert)), nil)
}

// DescribeAlerts describes each alert of a group, or the one alert there is.
func DescribeAlerts(alert interface{}) []AlertDescription {
	group := NewFoldedPayload(Fields(alert))
	if name, ok := group.key("alerts", isAnyValue); ok {
		if entries := AlertEntries(group.content[name]); len(entries) > 0 {
			described := make([]AlertDescription, 0, len(entries))
			status := statusOf(group) // for an entry without one; it reads the whole group
			for _, entry := range entries {
				p := NewFoldedPayload(Fields(entry))
				one := describe(p, group)
				if p.String("status") == "" {
					one.Status = status
				}
				described = append(described, one)
			}
			return described
		}
	}
	return []AlertDescription{describe(group, nil)}
}

// DescribeEach is for a message that shows one alert after the other. It is
// DescribeAlerts, where an alert that lacks something has what the group says of
// all of them. A title or text of the group that no alert has comes first, as an
// entry of its own. A payload without alerts in it is one alert.
func DescribeEach(alert interface{}) []AlertDescription {
	content := Fields(alert)
	group := NewFoldedPayload(content)
	if name, ok := group.key("alerts", isAnyValue); !ok || !holdsAlerts(content[name]) {
		return []AlertDescription{describe(group, nil)}
	}
	described := DescribeAlerts(alert)
	rest := make(map[string]interface{}, len(content))
	for name, value := range content {
		if !strings.EqualFold(name, "alerts") {
			rest[name] = value
		}
	}
	top := NewFoldedPayload(rest)
	own := describe(top, nil)
	own.Status, own.Title, own.Text = statusOf(group), top.foldedString(titleKeys...), top.scalar(textKeys...)
	title, text := own.Title == "", own.Text == ""
	for i := range described {
		one := &described[i]
		one.Title, one.Severity = firstText(one.Title, own.Title), firstText(one.Severity, own.Severity)
		one.Service, one.Resource = firstText(one.Service, own.Service), firstText(one.Resource, own.Resource)
		one.Time, one.Runbook = firstText(one.Time, own.Time), firstText(one.Runbook, own.Runbook)
		if one.Text == "" && one.Logs == "" {
			one.Text = own.Text
		}
		if len(one.Links) == 0 && len(one.Addresses) == 0 {
			one.Links, one.Addresses = own.Links, own.Addresses
		}
		title, text = title || one.Title == own.Title, text || one.Text == own.Text
	}
	if title && text {
		return described
	}
	count := fmt.Sprintf("%d alerts", len(described))
	if len(described) == 1 {
		count = "1 alert"
	}
	own.Title, own.Text = firstText(own.Title, count), firstText(own.Text, count)
	return append([]AlertDescription{own}, described...)
}

// holdsAlerts reports whether a field can hold alerts, and is not a number of
// them.
func holdsAlerts(v interface{}) bool {
	switch v := v.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(v) != ""
	}
	kind := reflect.ValueOf(v).Kind()
	return kind == reflect.Slice || kind == reflect.Array || kind == reflect.Map
}

// AlertStatus is the state of an alert, or of a whole group, for a reader.
func AlertStatus(alert interface{}) string { return statusOf(NewFoldedPayload(Fields(alert))) }

func statusOf(p *FoldedPayload) string {
	switch readState(p) {
	case AlertOver:
		return "Resolved"
	case AlertNoData:
		return "No data"
	}
	return "Firing"
}

var (
	textKeys     = []string{"description", "message", "text", "body", "msg", "details", "reason", "newstatereason", "summary"}
	logKeys      = []string{"logs", "log"}
	timeKeys     = []string{"startsat", "statechangetime", "firstseen", "timestamp", "time", "date"}
	resourceKeys = []string{"instance", "pod", "host", "hostname", "job"}
	runbookKeys  = []string{"runbook_url", "runbookurl", "runbook"}
	alertLinks   = []struct {
		label string
		keys  []string
	}{
		{"Dashboard", []string{"dashboardurl"}}, {"Panel", []string{"panelurl"}}, {"Query", []string{"generatorurl"}}, {"Rule", []string{"ruleurl"}},
		{"Details", []string{"web_url", "html_url", "url", "link"}},
	}
	awsRegion = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
	logLevels = regexp.MustCompile(`(?i)critical|error|warning`)
)

func describe(p, group *FoldedPayload) AlertDescription {
	labels, notes := p.at("labels"), p.at("annotations")
	commonLabels, commonNotes := group.at("commonLabels"), group.at("commonAnnotations")
	if group == nil {
		commonLabels, commonNotes = p.at("commonLabels"), p.at("commonAnnotations")
	}
	pod := p.at("kubernetes")
	event, issue := p.at("event"), p.at("data").at("issue")

	d := AlertDescription{
		Title:    firstText(p.Title(), notes.scalar("title", "summary"), commonLabels.Title(), issue.scalar("title"), event.scalar("title")),
		Status:   statusOf(p),
		Severity: firstText(p.Severity(), commonLabels.Severity(), issue.scalar("level"), event.scalar("level")),
		Service:  firstText(p.Service(), commonLabels.Service(), pod.at("labels").scalar("app", "app.kubernetes.io/name", "service"), issue.at("project").scalar("name", "slug"), p.scalar("project_slug")),
		Resource: firstText(labels.scalar(resourceKeys...), commonLabels.scalar(resourceKeys...), p.scalar(resourceKeys...), issue.scalar("culprit"), p.scalar("culprit")),
		Time:     firstText(p.scalar(timeKeys...), issue.scalar(timeKeys...), event.scalar(timeKeys...)),
		Text:     firstText(notes.scalar("description", "message", "summary"), p.scalar(textKeys...), issue.at("metadata").scalar("value"), event.at("logentry").scalar("formatted"), event.scalar("message"), commonNotes.scalar("description", "message", "summary")),
		Runbook:  firstText(notes.scalar(runbookKeys...), commonNotes.scalar(runbookKeys...), p.scalar(runbookKeys...), os.Getenv("DEFAULT_RUNBOOK_URL")),
	}
	if name := pod.scalar("pod_name"); name != "" {
		d.Resource = "Pod " + name
		if namespace := pod.scalar("namespace_name"); namespace != "" {
			d.Resource += " in namespace " + namespace
		}
	}
	if logs := p.scalar(logKeys...); d.Text == "" || d.Text == d.Title && logs != "" {
		d.Text = logs
	} else if logs != d.Text {
		d.Logs = logs
	}
	for _, from := range []*FoldedPayload{p, notes, commonNotes, issue} {
		for _, link := range alertLinks {
			d.add(link.label, from.scalar(link.keys...))
		}
	}
	if data := p.at("data"); data != nil {
		describeSentry(&d, data, p.scalar("action"))
	}
	if alarm := p.scalar("AlarmName"); alarm != "" {
		describeAlarm(&d, p, alarm)
	}
	if d.Severity == "" && len(pod.fields()) > 0 {
		d.Severity = logLevels.FindString(FirstBytes(d.Text, maxFieldText))
	}
	d.Severity = capitalized(d.Severity)
	return d
}

// describeSentry adds what only the alerts of Sentry about a metric, or about a
// rule for issues, have.
func describeSentry(d *AlertDescription, data *FoldedPayload, action string) {
	link := ""
	if metric := data.at("metric_alert"); metric != nil {
		d.Title = firstText(d.Title, data.scalar("description_title"), metric.at("alert_rule").scalar("name"), metric.scalar("title"))
		// Sentry writes the line breaks of this text as two characters.
		d.Text = firstText(d.Text, strings.ReplaceAll(data.scalar("description_text"), `\n`, "\n"))
		d.Time = firstText(d.Time, metric.scalar("date_started", "date_detected", "date_created"))
		if d.Severity == "" && (action == "critical" || action == "warning") {
			d.Severity = action
		}
		if d.Service == "" {
			d.Service = strings.Join(metric.texts("projects"), ", ")
		}
		link = data.scalar("web_url")
	} else if event := data.at("event"); event != nil {
		d.Title, d.Severity = firstText(d.Title, event.scalar("title")), firstText(d.Severity, event.scalar("level"))
		d.Resource, d.Time = firstText(d.Resource, event.scalar("culprit")), firstText(d.Time, event.scalar("datetime"))
		d.Text = firstText(d.Text, event.at("logentry").scalar("formatted"), event.scalar("message"))
		if rule := data.scalar("triggered_rule"); d.Text == "" && rule != "" {
			d.Text = "Alert rule: " + rule
		}
		link = event.scalar("web_url") // its url is for programs
	}
	d.add("Details", link)
}

// texts are the first texts of a list, as many as a reader takes in.
func (p *FoldedPayload) texts(key string) []string {
	var texts []string
	if name, ok := p.key(key, isAnyValue); ok {
		list, _ := p.content[name].([]interface{})
		for _, entry := range list[:min(len(list), 10)] {
			if text, ok := entry.(string); ok && strings.TrimSpace(text) != "" {
				texts = append(texts, strings.TrimSpace(text))
			}
		}
	}
	return texts
}

// describeAlarm adds what only a CloudWatch alarm has.
func describeAlarm(d *AlertDescription, p *FoldedPayload, alarm string) {
	if d.Severity == "" && d.Status == "Firing" {
		d.Severity = "critical" // the other channels say so too
	}
	trigger := p.at("Trigger")
	if metric := trigger.scalar("MetricName"); metric != "" && d.Resource == "" {
		d.Resource = strings.TrimPrefix(trigger.scalar("Namespace")+"/"+metric, "/")
	}
	region := "us-east-1"
	if arn := strings.SplitN(FirstBytes(p.scalar("AlarmArn"), 2<<10), ":", 5); len(arn) > 3 && awsRegion.MatchString(arn[3]) {
		region = arn[3]
	}
	d.Links = append(d.Links, AlertLink{"CloudWatch alarm", "https://" + region + ".console.aws.amazon.com/cloudwatch/home?region=" + region + "#alarmsV2:alarm/" + url.PathEscape(FirstBytes(alarm, 2<<10))})
}

var otherAddress = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:\S`)

// add takes in an address once: as a link, or as text when it has a scheme that
// a message must not link to. What is no address at all is left out.
func (d *AlertDescription) add(label, address string) {
	known := func(links []AlertLink) bool {
		return slices.ContainsFunc(links, func(link AlertLink) bool { return link.URL == address })
	}
	switch {
	case known(d.Links) || known(d.Addresses):
	case LinkURL(address) != "":
		d.Links = append(d.Links, AlertLink{label, address})
	case len(address) <= 2<<10 && otherAddress.MatchString(address):
		d.Addresses = append(d.Addresses, AlertLink{label, address})
	}
}

func firstText(texts ...string) string {
	for _, text := range texts {
		if text != "" {
			return text
		}
	}
	return ""
}

func capitalized(word string) string {
	if word == "" || len(word) > 40 {
		return word
	}
	word = strings.ToLower(word)
	first, size := utf8.DecodeRuneInString(word)
	return string(unicode.ToUpper(first)) + word[size:]
}

// at is the map in a field, which is empty when there is none.
func (p *FoldedPayload) at(name string) *FoldedPayload {
	child, _ := p.child(name)
	return child
}

func (p *FoldedPayload) fields() map[string]interface{} {
	if p == nil {
		return nil
	}
	return p.content
}

// scalar is the first field of keys with a text, a number or a yes or no.
func (p *FoldedPayload) scalar(keys ...string) string {
	for _, key := range keys {
		if name, ok := p.key(key, isScalar); ok {
			if text, ok := p.content[name].(string); ok {
				return strings.TrimSpace(text) // whole, since a mail shows it whole
			}
			return templateText(p.content[name])
		}
	}
	return ""
}

func isScalar(v interface{}) bool {
	switch v := v.(type) {
	case string:
		return strings.TrimSpace(v) != ""
	case bool, int, int64, float64:
		return true
	}
	return false
}
