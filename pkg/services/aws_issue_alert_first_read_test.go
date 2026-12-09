package services

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
)

// firstReadAlerts are the issues one account's first read found: two
// critical, one high and one medium.
func firstReadAlerts() []issues.Alert {
	var out []issues.Alert
	for index, severity := range []issues.Severity{issues.SeverityCritical, issues.SeverityHigh, issues.SeverityCritical, issues.SeverityMedium} {
		issue := awsAttackIssue()
		issue.ID = issues.IssueID("public-bucket", fmt.Sprintf("arn:aws:s3:::bucket-%d", index))
		issue.Severity, issue.Title = severity, fmt.Sprintf("Bucket %d is public", index)
		out = append(out, issues.Alert{Kind: issues.AlertFirstRead, Issue: issue, Key: fmt.Sprintf("opened:%d", index), Group: "first-read:111122223333:abc"})
	}
	return out
}

// An account's first-read summary goes to every channel as one message,
// "N issues found on first read" with a link to the account's issues, and
// pages nobody, whatever it holds.
func TestFirstReadSummaryReachesTheChannelsAndPagesNobody(t *testing.T) {
	f := newDeliveryFixture(t, 0)
	if err := CreateIncidentFromAWSIssueFirstRead(context.Background(), "", firstReadAlerts()); err != nil {
		t.Fatal(err)
	}
	if f.teams.count() != 1 || f.lark.count() != 1 {
		t.Fatalf("teams %d, lark %d; want the summary on each channel", f.teams.count(), f.lark.count())
	}
	if paged := f.onCall.paged.Load(); paged != 0 {
		t.Fatalf("the first-read summary paged on-call %d times; want 0", paged)
	}
	if list := f.incidents(t); len(list) != 1 {
		t.Fatalf("incidents = %d; want one summary", len(list))
	}
	content := awsIssueFirstReadContent(firstReadAlerts(), "https://versus.example")
	if content["AlertName"] != "4 issues found on first read" || content["IssueURL"] != "https://versus.example/aws/issues?account=111122223333" {
		t.Fatalf("summary = %v at %v", content["AlertName"], content["IssueURL"])
	}
	if lines := strings.Join(content["Lines"].([]string), "\n"); !strings.Contains(lines, "111122223333: 2 critical, 1 high, 1 medium") || !strings.Contains(lines, "Nobody was paged") {
		t.Fatalf("summary lines = %s", lines)
	}
	// Several accounts in one summary: a line each, and the link to every
	// issue.
	mixed := firstReadAlerts()
	mixed[3].Issue.Account, mixed[3].AccountName = "444455556666", "staging"
	content = awsIssueFirstReadContent(mixed, "https://versus.example")
	lines := strings.Join(content["Lines"].([]string), "\n")
	if !strings.Contains(lines, "111122223333: 2 critical, 1 high") || !strings.Contains(lines, "staging: 1 medium") || content["IssueURL"] != "https://versus.example/aws/issues" {
		t.Fatalf("a summary of two accounts = %s at %v", lines, content["IssueURL"])
	}
}

// Every channel shows the first-read summary as a first read, never as a
// high or critical incident.
func TestFirstReadSummaryRendersOnEveryChannel(t *testing.T) {
	loadAgentTestConfig(t)
	content := awsIssueFirstReadContent(firstReadAlerts(), "https://versus.example")
	for _, channel := range slices.Sorted(maps.Keys(channelTemplates)) {
		message := renderFor(t, channel, content)
		if !strings.Contains(message, "First read") || !strings.Contains(message, "4 issues found on first read") ||
			strings.Contains(message, "High") || strings.Contains(message, "<no value>") {
			t.Errorf("%s renders the summary as an incident:\n%s", channel, message)
		}
	}
}

// The critical alerts over the page cap go out as one critical digest that
// pages once.
func TestCriticalDigestPagesOnce(t *testing.T) {
	f := newDeliveryFixture(t, 0)
	var alerts []issues.Alert
	for _, alert := range firstReadAlerts() {
		alert.Kind, alert.Group = issues.AlertOpened, "critical-digest:abc"
		alert.Issue.Severity = issues.SeverityCritical
		alerts = append(alerts, alert)
	}
	if err := CreateIncidentFromAWSIssueDigest(context.Background(), "", alerts); err != nil {
		t.Fatal(err)
	}
	if f.onCall.paged.Load() != 1 || len(f.incidents(t)) != 1 {
		t.Fatalf("pages %d, incidents %d; want one each", f.onCall.paged.Load(), len(f.incidents(t)))
	}
	content := awsIssueDigestContent(alerts, "")
	if content["Severity"] != "critical" || content["AlertName"] != "4 critical issues opened" {
		t.Fatalf("critical digest = %v %v", content["Severity"], content["AlertName"])
	}
}

// A first read whose capped reads have not read every item once says so,
// once per account and read, however many issues carry the line, and
// every channel shows it; the issue titles stay in the summary.
func TestFirstReadSummarySaysTheReadIsPartial(t *testing.T) {
	loadAgentTestConfig(t)
	const line = "100 of 300 database snapshots read so far in eu-west-1; items that existed before are reported the same way, without paging; anything new still pages"
	alerts := firstReadAlerts()
	for index := range alerts {
		alerts[index].AccountName = "prod"
		alerts[index].Partial = []string{line}
	}
	content := awsIssueFirstReadContent(alerts, "https://versus.example")
	lines := content["Lines"].([]string)
	count := 0
	for _, got := range lines {
		if got == "prod: "+line {
			count++
		}
	}
	if count != 1 || !slices.Contains(lines, "critical: Bucket 0 is public") || !slices.Contains(lines, "medium: Bucket 3 is public") {
		t.Fatalf("summary lines = %q; want the partial read once and every issue title", lines)
	}
	for _, channel := range slices.Sorted(maps.Keys(channelTemplates)) {
		if message := renderFor(t, channel, content); !strings.Contains(message, "100 of 300 database snapshots read so far") {
			t.Errorf("%s does not show the partial read:\n%s", channel, message)
		}
	}
}
