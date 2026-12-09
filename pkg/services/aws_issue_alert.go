package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// awsIssueSource is the detection source of every AWS issue alert.
const awsIssueSource = "aws-issues"

// awsIssueAlertKind tells the channel templates an AWS issue alert apart.
const awsIssueAlertKind = "aws_issue"

// Bounds on what one alert carries.
const (
	awsAlertTextMax   = 512
	awsAlertLinesMax  = 5
	awsAlertDigestMax = 10
)

// CreateIncidentFromAWSIssue sends one AWS issue alert (an issue that
// opened or regressed, or a coverage notice) through the shared detection
// episode and every alert channel. The identity names the account, the
// rule and the issue; the condition key adds the transition, so a repeat
// of the same alert coalesces and the next regress is a new one. Every
// line of the message goes through the redactor.
func CreateIncidentFromAWSIssue(ctx context.Context, org string, alert issues.Alert) error {
	org = storage.NormalizeOrgID(org)
	if err := ctx.Err(); err != nil {
		return err
	}
	issue := alert.Issue
	if issue.ID == "" || issue.Account == "" || issue.Rule == "" || alert.Key == "" {
		return errors.New("invalid AWS issue alert")
	}
	switch alert.Kind {
	case issues.AlertOpened, issues.AlertRegressed, issues.AlertCoverage:
	default:
		return errors.New("invalid AWS issue alert kind")
	}
	content := awsIssueContent(alert, awsAlertPublicHost())
	severity, _ := content["Severity"].(string)
	params := map[string]string{"oncall_enable": "false"}
	if alert.Kind != issues.AlertCoverage && (severity == "critical" || severity == "high") {
		params = severeDetectionOnCallParams(ctx)
	}
	condition := issue.ID + ":" + alert.Key
	emission := &core.DetectionEmissionResult{}
	err := emitDetectionQuiet(awsIssueQuietPeriod, content, storage.DetectionIdentity{
		AgentKind: "aws", Source: awsIssueSource, Service: issue.Account, SignalKind: issue.Rule, ConditionKey: condition,
	}, severity, params, org, 1, emission, storage.DefaultDetectionNotificationLease, ctx)
	return awsDeliveryError(emission, err)
}

// awsIssueQuietPeriod keeps every attempt to send one transition in one
// detection episode, and so one incident, for as long as the alert path
// tries it: an hour past the give-up time. Each transition has its own
// condition key, so only the retries of one transition join.
var awsIssueQuietPeriod = issues.GiveUpAfter + time.Hour

// ErrAWSIssueAlertNotDelivered is a send of which nothing went out: no
// channel delivered and on-call did not page, or the outcome was never
// recorded. The alert path sends it again; every other outcome is final.
var ErrAWSIssueAlertNotDelivered = errors.New("aws issue alert not delivered")

// awsDeliveryError decides whether a send is tried again. Anything that
// went out (a channel, a partial fan-out, a diverted or grouped delivery,
// an on-call page this send started) is final, even with an error, so a
// retry never sends or pages twice. A send that joined an episode whose
// notification another attempt holds is final only once that attempt
// recorded its result: an attempt that died mid-send leaves the incident
// pending or unsaved, and its alert must be sent again.
func awsDeliveryError(emission *core.DetectionEmissionResult, err error) error {
	switch emission.NotificationOutcome {
	case "":
		if err == nil {
			return nil
		}
	case "failed":
		if emission.OnCallTriggered {
			return nil
		}
	case "not_applicable":
		if awsNotificationFinished(emission.CoalescedNotifyStatus) {
			return nil
		}
	default:
		return nil
	}
	if err == nil {
		err = ErrAWSIssueAlertNotDelivered
	}
	return fmt.Errorf("%w: %w", ErrAWSIssueAlertNotDelivered, err)
}

// awsNotificationFinished reports an incident delivery status that an
// earlier attempt recorded as its end. Empty (not saved yet), pending
// (the attempt is still sending, or died sending) and failed (nothing
// went out) are not.
func awsNotificationFinished(notifyStatus string) bool {
	switch notifyStatus {
	case "", "pending", "failed":
		return false
	default:
		return true
	}
}

// CreateIncidentFromAWSIssueDigest sends issues as one message that pages
// once: high issues when more than three opened within an hour, or the
// critical issues of one evaluation over its page cap.
func CreateIncidentFromAWSIssueDigest(ctx context.Context, org string, alerts []issues.Alert) error {
	org = storage.NormalizeOrgID(org)
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(alerts) == 0 {
		return errors.New("empty AWS issue digest")
	}
	keys := make([]string, 0, len(alerts))
	for _, alert := range alerts {
		if alert.Issue.ID == "" || alert.Key == "" {
			return errors.New("invalid AWS issue alert in a digest")
		}
		keys = append(keys, alert.Issue.ID+":"+alert.Key)
	}
	sum := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	condition := hex.EncodeToString(sum[:])
	if group := alerts[0].Group; group != "" {
		// Every attempt to send one digest carries its group key, so a
		// retry coalesces with an attempt that got through.
		condition = group
	}
	content := awsIssueDigestContent(alerts, awsAlertPublicHost())
	severity := content["Severity"].(string)
	emission := &core.DetectionEmissionResult{}
	err := emitDetectionQuiet(awsIssueQuietPeriod, content, storage.DetectionIdentity{
		AgentKind: "aws", Source: awsIssueSource, Service: "digest", SignalKind: severity + "_digest", ConditionKey: condition,
	}, severity, severeDetectionOnCallParams(ctx), org, 1, emission, storage.DefaultDetectionNotificationLease, ctx)
	return awsDeliveryError(emission, err)
}

// awsFirstReadOnCall are the on-call parameters of a first-read summary:
// it pages nobody, whatever it holds.
var awsFirstReadOnCall = map[string]string{"oncall_enable": "false"}

// CreateIncidentFromAWSIssueFirstRead sends one first-read summary for
// every account read for the first time in one evaluation: "N issues found
// on first read", the counts per account and a link to the issues. It goes
// to the channels and pages nobody; alerts and pages start with the next
// evaluation.
func CreateIncidentFromAWSIssueFirstRead(ctx context.Context, org string, alerts []issues.Alert) error {
	org = storage.NormalizeOrgID(org)
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(alerts) == 0 {
		return errors.New("empty AWS first-read summary")
	}
	keys := make([]string, 0, len(alerts))
	for _, alert := range alerts {
		if alert.Issue.ID == "" || alert.Key == "" || alert.Issue.Account == "" {
			return errors.New("invalid AWS issue in a first-read summary")
		}
		keys = append(keys, alert.Issue.ID+":"+alert.Key)
	}
	sum := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	condition := hex.EncodeToString(sum[:])
	if group := alerts[0].Group; group != "" {
		condition = group
	}
	params := make(map[string]string, len(awsFirstReadOnCall))
	for key, value := range awsFirstReadOnCall {
		params[key] = value
	}
	content := awsIssueFirstReadContent(alerts, awsAlertPublicHost())
	emission := &core.DetectionEmissionResult{}
	err := emitDetectionQuiet(awsIssueQuietPeriod, content, storage.DetectionIdentity{
		AgentKind: "aws", Source: awsIssueSource, Service: "first-read", SignalKind: "first_read", ConditionKey: condition,
	}, "medium", params, org, 1, emission, storage.DefaultDetectionNotificationLease, ctx)
	return awsDeliveryError(emission, err)
}

// awsIssueFirstReadContent is the first-read summary: how many issues the
// first read found, the counts of each severity per account, the most
// severe issues by title, and a link to the issues (of the one account
// when there is one).
func awsIssueFirstReadContent(alerts []issues.Alert, publicHost string) map[string]interface{} {
	sorted := append([]issues.Alert(nil), alerts...)
	sort.SliceStable(sorted, func(left, right int) bool {
		return sorted[left].Issue.Severity.Rank() > sorted[right].Issue.Severity.Rank()
	})
	type account struct {
		name   string
		counts map[issues.Severity]int
	}
	byAccount := map[string]*account{}
	var order []string
	for _, alert := range sorted {
		id := alert.Issue.Account
		if byAccount[id] == nil {
			byAccount[id] = &account{name: cmpOrString(alert.AccountName, id), counts: map[issues.Severity]int{}}
			order = append(order, id)
		}
		byAccount[id].counts[alert.Issue.Severity]++
	}
	sort.Slice(order, func(left, right int) bool { return byAccount[order[left]].name < byAccount[order[right]].name })
	lines := []string{"Nobody was paged; alerts start with the next evaluation"}
	// A capped read that has not read every item once yet says so: the
	// first read is partial, and what it finds later comes the same way.
	seen := map[string]bool{}
	for _, alert := range sorted {
		for _, line := range alert.Partial {
			if !seen[line] {
				seen[line] = true
				lines = append(lines, cmpOrString(alert.AccountName, alert.Issue.Account)+": "+line)
			}
		}
	}
	for index, id := range order {
		if index == awsAlertDigestMax {
			lines = append(lines, fmt.Sprintf("and %d more accounts", len(order)-awsAlertDigestMax))
			break
		}
		var parts []string
		for _, severity := range []issues.Severity{issues.SeverityCritical, issues.SeverityHigh, issues.SeverityMedium, issues.SeverityLow} {
			if count := byAccount[id].counts[severity]; count > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", count, severity))
			}
		}
		lines = append(lines, byAccount[id].name+": "+strings.Join(parts, ", "))
	}
	for index, alert := range sorted {
		if index == awsAlertDigestMax {
			lines = append(lines, fmt.Sprintf("and %d more issues", len(sorted)-awsAlertDigestMax))
			break
		}
		lines = append(lines, string(alert.Issue.Severity)+": "+alert.Issue.Title)
	}
	content := map[string]interface{}{
		"AlertKind": awsIssueAlertKind, "IssueAlert": string(issues.AlertFirstRead), "Severity": "medium",
		"AlertName":   awsScrub(firstReadTitle(len(sorted))),
		"ServiceName": "aws", "Service": "aws", "Source": awsIssueSource, "PatternID": "aws:first_read", "Status": "firing",
	}
	utils.MarkInternalAlert(content)
	content["Lines"] = scrubLines(lines, 2*awsAlertDigestMax+3+len(seen))
	content["Notes"] = content["Lines"]
	content["Description"] = strings.Join(content["Lines"].([]string), "\n")
	if origin := awsAlertOrigin(publicHost); origin != "" {
		link := origin + "/aws/issues"
		if len(order) == 1 {
			link += "?account=" + url.QueryEscape(order[0])
		}
		content["IssueURL"] = link
		content["Links"] = []map[string]string{{"id": "issues", "label": "Open issues", "url": link}}
	}
	return content
}

// firstReadTitle counts the issues a first read found.
func firstReadTitle(count int) string {
	if count == 1 {
		return "1 issue found on first read"
	}
	return fmt.Sprintf("%d issues found on first read", count)
}

func cmpOrString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// awsScrub redacts one line: pasted secrets and AWS keys first, then the
// report redactor's patterns. It redacts before it folds whitespace, so a
// secret wrapped over a line break, which the redactor joins, is still
// found; and it bounds the length last, on a rune boundary, so a cut never
// turns a secret the redactor knows into a fragment it does not.
func awsScrub(text string) string {
	text = strings.Join(strings.Fields(reportScrubber().Scrub(utils.RedactSecrets(text))), " ")
	return cutRunes(text, awsAlertTextMax)
}

// awsAlertStep is one step as an alert shows it: its text, and its command
// exactly as the rule built it. A command the alert can't show unchanged
// (over the line budget, with a control character, holding something the
// redactor would change, or that a channel would mark up) is dropped whole
// and the text points to the issue page; a command is never cut or
// rewritten, since a changed command runs something else. A step with no
// command names its console path.
func awsAlertStep(step issues.Step) (text, command string) {
	text, command = step.Text, step.Command
	if command == "" {
		if step.Console != "" {
			// The rule left the command out (a value it could not quote
			// safely): the console path says where to do it.
			text += " (in the console: " + step.Console + ")"
		}
		return text, ""
	}
	if !issues.CommandShowable(command, awsAlertTextMax) || !utils.CommandShownExactly(command) ||
		reportScrubber().Scrub(utils.RedactSecrets(command)) != command {
		return text + " (command on the issue page)", ""
	}
	return text, command
}

// cutRunes bounds text to at most limit bytes without splitting a rune.
func cutRunes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

// awsIssueContent is the alert content: the issue's title, where and since,
// its evidence, the likely cause when one was found and what to do; or,
// for a coverage notice, what can no longer be read and how to fix it.
func awsIssueContent(alert issues.Alert, publicHost string) map[string]interface{} {
	issue := alert.Issue
	severity := string(issue.Severity)
	content := map[string]interface{}{
		"AlertKind": awsIssueAlertKind, "IssueAlert": string(alert.Kind), "Severity": severity,
		"Account": issue.Account, "Region": issue.Region, "Rule": issue.Rule,
		"ServiceName": issue.Account, "Service": issue.Account, "Source": awsIssueSource,
		"PatternID": "aws:" + issue.Rule, "Status": "firing",
	}
	utils.MarkInternalAlert(content)
	var lines []string
	// commands are the lines that are a step's command: they pass as they
	// are, never folded or cut.
	commands := map[string]bool{}
	if alert.Kind == issues.AlertCoverage {
		content["Severity"] = "medium"
		title, body := coverageLines(alert)
		content["AlertName"] = title
		content["Notes"] = scrubLines(body, 2*awsAlertLinesMax+3)
		lines = body
	} else {
		title := issue.Title
		if alert.Kind == issues.AlertRegressed {
			title = "Reopened: " + title
		}
		content["AlertName"] = title
		content["Where"] = awsScrub(issues.AlertWhere(alert))
		lines = append(lines, issues.AlertWhere(alert))
		if alert.Kind == issues.AlertRegressed && alert.Detail != "" {
			content["Reopened"] = awsScrub(alert.Detail)
			lines = append(lines, "Why it reopened: "+alert.Detail)
		}
		var evidence []string
		for _, item := range issue.Evidence {
			evidence = append(evidence, issues.EvidenceWord(item.Status)+": "+item.Text)
		}
		content["Evidence"] = scrubLines(evidence, awsAlertLinesMax)
		lines = append(lines, evidence[:min(len(evidence), awsAlertLinesMax)]...)
		if issue.Cause.Found() {
			content["LikelyCause"] = awsScrub(issue.Cause.Text)
			lines = append(lines, "Likely cause: "+issue.Cause.Text)
		}
		// Each step keeps its command apart from its text, so the channel
		// templates show the command as code that copies exactly.
		var steps []string
		shown := []map[string]string{}
		for _, step := range issue.Steps {
			text, command := awsAlertStep(step)
			steps = append(steps, text)
			if command != "" {
				steps = append(steps, command)
				commands[command] = true
			}
			if len(shown) < awsAlertLinesMax {
				shown = append(shown, map[string]string{"text": awsScrub(text), "command": command})
			}
		}
		if len(shown) > 0 {
			content["Steps"] = shown
		}
		lines = append(lines, steps[:min(len(steps), awsAlertLinesMax)]...)
	}
	content["AlertName"] = awsScrub(content["AlertName"].(string))
	content["Lines"] = scrubAlertLines(lines, 2*awsAlertLinesMax+3, commands)
	content["Description"] = strings.Join(content["Lines"].([]string), "\n")
	if origin := awsAlertOrigin(publicHost); origin != "" {
		label, link := "Open issue", origin+"/aws/issues/"+url.PathEscape(issue.ID)
		if alert.Kind == issues.AlertCoverage {
			label, link = "Open coverage", origin+"/aws/coverage"
		}
		content["IssueURL"] = link
		content["Links"] = []map[string]string{{"id": "issue", "label": label, "url": link}}
	}
	return content
}

// coverageLines are the notice that a source can no longer be read: its
// title, the account and last good read, the issue that can't be confirmed
// and the fix.
func coverageLines(alert issues.Alert) (string, []string) {
	issue := alert.Issue
	account := issue.Account
	if alert.AccountName != "" {
		account = alert.AccountName
	}
	title := "Versus can no longer read an input of an open issue"
	var lines []string
	if len(alert.Unread) > 0 {
		first := alert.Unread[0]
		cause, _ := issues.UnreadWords(first)
		title = "Versus can no longer read " + first.Source + ": " + cause
	}
	var fixes []string
	for _, unread := range alert.Unread {
		cause, fix := issues.UnreadWords(unread)
		if fix != "" && !slices.Contains(fixes, fix) {
			fixes = append(fixes, fix)
		}
		where := account
		if !unread.LastGoodAt.IsZero() {
			where += " · last good read " + unread.LastGoodAt.UTC().Format("2006-01-02 15:04 UTC")
		}
		source := unread.Source
		if unread.Operation != "" {
			source += " " + unread.Operation
		}
		lines = append(lines, "Not read: "+source+" ("+cause+") · "+where)
	}
	if len(alert.Unread) == 0 {
		lines = append(lines, account)
	}
	lines = append(lines, "1 open issue can't be confirmed and stays open: "+issue.Title)
	return title, append(lines, fixes...)
}

// awsIssueDigestContent lists high issues in one message.
func awsIssueDigestContent(alerts []issues.Alert, publicHost string) map[string]interface{} {
	lines := []string{}
	for index, alert := range alerts {
		if index == awsAlertDigestMax {
			lines = append(lines, fmt.Sprintf("and %d more", len(alerts)-awsAlertDigestMax))
			break
		}
		lines = append(lines, alert.Issue.Title+" · "+issues.AlertWhere(alert))
	}
	severity := issues.SeverityHigh
	for _, alert := range alerts {
		if alert.Issue.Severity == issues.SeverityCritical {
			severity = issues.SeverityCritical
		}
	}
	content := map[string]interface{}{
		"AlertKind": awsIssueAlertKind, "IssueAlert": "digest", "Severity": string(severity),
		"AlertName":   awsScrub(digestTitle(len(alerts), severity)),
		"ServiceName": "aws", "Service": "aws", "Source": awsIssueSource, "PatternID": "aws:" + string(severity) + "_digest", "Status": "firing",
	}
	utils.MarkInternalAlert(content)
	content["Lines"] = scrubLines(lines, awsAlertDigestMax+1)
	content["Notes"] = content["Lines"]
	content["Description"] = strings.Join(content["Lines"].([]string), "\n")
	if origin := awsAlertOrigin(publicHost); origin != "" {
		link := origin + "/aws/issues"
		content["IssueURL"] = link
		content["Links"] = []map[string]string{{"id": "issues", "label": "Open issues", "url": link}}
	}
	return content
}

// digestTitle counts the issues the digest holds: the ones that opened
// since the last alert, not every high issue of the hour; or the critical
// issues over the page cap.
func digestTitle(count int, severity issues.Severity) string {
	if count == 1 {
		return "1 " + string(severity) + " issue opened"
	}
	return fmt.Sprintf("%d %s issues opened", count, severity)
}

// scrubAlertLines is scrubLines that passes the given command lines as
// they are: awsAlertStep already checked them whole.
func scrubAlertLines(lines []string, limit int, commands map[string]bool) []string {
	out := []string{}
	for _, line := range lines[:min(len(lines), limit)] {
		if commands[line] {
			out = append(out, line)
			continue
		}
		out = append(out, awsScrub(line))
	}
	return out
}

func scrubLines(lines []string, limit int) []string {
	out := []string{}
	for _, line := range lines[:min(len(lines), limit)] {
		out = append(out, awsScrub(line))
	}
	return out
}

// awsAlertPublicHost is the configured public host; empty before the
// configuration is loaded, which leaves the alert without links rather
// than stopping the evaluation that sends it.
func awsAlertPublicHost() string {
	if cfg := config.GetConfigOrNil(); cfg != nil {
		return cfg.PublicHost
	}
	return ""
}

// awsAlertOrigin is the public origin links point at; empty when it is not
// a plain http(s) origin.
func awsAlertOrigin(publicHost string) string {
	u, err := url.Parse(publicHost)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}
