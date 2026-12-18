package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// regionIssueCounts renders issue counts as "state/severity/tier/region=n"
// lines in their stored order.
func regionIssueCounts(counts []AWSIssueCount) []string {
	out := make([]string, len(counts))
	for index, count := range counts {
		out[index] = fmt.Sprintf("%s/%s/%s/%s=%d", count.State, count.Severity, count.Tier, count.Region, count.Count)
	}
	return out
}

func sameLines(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}

// Issue counts by Region answer the same on every backend: an issue with
// no Region and a global one keep their own count, the account filters
// narrow the counts, and a licensed read merges the default organization's
// issues by ID with its own first while another organization's issues are
// never counted. Without ByRegion the counts carry no Region.
func TestTablesParityAWSIssueCountsByRegion(t *testing.T) {
	runTablesParity(t, func(t *testing.T, backend tablesBackend, orgs tablesOrgs, record tablesRecorder) {
		store, ok := AWSIssuesOf(backend.provider)
		if !ok {
			t.Fatalf("%s provider has no issue store", backend.name)
		}
		ctx := context.Background()
		archive := tenancy.OrgScope{Write: orgs.def}
		licensed := tenancy.OrgScope{Write: orgs.ent, Read: []string{orgs.ent, orgs.def}}
		stranger := tenancy.OrgScope{Write: orgs.ent + "-other"}
		at := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
		const otherAccount = "123400000077"
		issue := func(account, owner, region, severity string) AWSIssueRecord {
			record := issueRecord(owner, "open", 1, at)
			record.AccountID, record.Region, record.Severity = account, region, severity
			return record
		}
		write := func(scope tenancy.OrgScope, account string, issues ...AWSIssueRecord) {
			t.Helper()
			writes := make([]AWSIssueWrite, len(issues))
			for index, issue := range issues {
				writes[index] = AWSIssueWrite{Issue: issue}
			}
			mustDo(t, store.WriteAWSIssues(ctx, scope, AWSIssueBatch{AccountID: account, Writes: writes}))
		}
		write(archive, issueAccount,
			issue(issueAccount, "arn:aws:s3:::eu-a", "eu-west-1", "high"),
			issue(issueAccount, "arn:aws:s3:::eu-b", "eu-west-1", "high"),
			issue(issueAccount, "arn:aws:iam::123400000003:root", "", "high"),
			issue(issueAccount, "arn:aws:cloudfront::123400000003:distribution/E1", "global", "high"),
			issue(issueAccount, "arn:aws:ec2:us-east-1:123400000003:instance/i-1", "us-east-1", "low"))
		write(archive, otherAccount, issue(otherAccount, "arn:aws:s3:::other-eu", "eu-west-1", "high"))
		// The licensed organization holds its own copy of eu-b, moved to
		// another Region: the merged read counts it once, there.
		moved := issue(issueAccount, "arn:aws:s3:::eu-b", "ap-south-1", "high")
		moved.Version = 2
		mustDo(t, store.WriteAWSIssues(ctx, licensed, AWSIssueBatch{AccountID: issueAccount, Writes: []AWSIssueWrite{{Issue: moved, Read: 1, ReadOrg: orgs.def}}}))
		// Another organization's issue is never in either read.
		write(stranger, issueAccount, issue(issueAccount, "arn:aws:s3:::stranger", "sa-east-1", "high"))

		counts := func(scope tenancy.OrgScope, query AWSIssueQuery) []string {
			t.Helper()
			return regionIssueCounts(must(store.AWSIssueCounts(ctx, scope, query)))
		}
		for label, step := range ordered(map[string]struct {
			scope tenancy.OrgScope
			query AWSIssueQuery
			want  []string
		}{
			"licensed by region": {licensed, AWSIssueQuery{ByRegion: true}, []string{
				"open/high/act_now/=1", "open/high/act_now/ap-south-1=1", "open/high/act_now/eu-west-1=2", "open/high/act_now/global=1",
				"open/low/act_now/us-east-1=1"}},
			"default by region": {archive, AWSIssueQuery{ByRegion: true}, []string{
				"open/high/act_now/=1", "open/high/act_now/eu-west-1=3", "open/high/act_now/global=1", "open/low/act_now/us-east-1=1"}},
			"licensed one account": {licensed, AWSIssueQuery{ByRegion: true, AccountID: issueAccount}, []string{
				"open/high/act_now/=1", "open/high/act_now/ap-south-1=1", "open/high/act_now/eu-west-1=1", "open/high/act_now/global=1",
				"open/low/act_now/us-east-1=1"}},
			"licensed account list": {licensed, AWSIssueQuery{ByRegion: true, Accounts: []string{otherAccount}}, []string{
				"open/high/act_now/eu-west-1=1"}},
			"licensed no accounts": {licensed, AWSIssueQuery{ByRegion: true, Accounts: []string{}}, []string{}},
			// A Region filter keeps the Region-less and global issues, each
			// still counted under its own Region.
			"licensed one region": {licensed, AWSIssueQuery{ByRegion: true, Region: "eu-west-1"}, []string{
				"open/high/act_now/=1", "open/high/act_now/eu-west-1=2", "open/high/act_now/global=1"}},
			"licensed without region": {licensed, AWSIssueQuery{}, []string{"open/high/act_now/=5", "open/low/act_now/=1"}},
			"other organization":      {stranger, AWSIssueQuery{ByRegion: true}, []string{"open/high/act_now/sa-east-1=1"}},
		}) {
			got := counts(step.scope, step.query)
			if !sameLines(got, step.want) {
				t.Errorf("%s = %v; want %v", label, got, step.want)
			}
			record(label, got)
		}
	})
}

// regionFeedCounts renders change Region counts as "account/region=n" lines
// in their stored order.
func regionFeedCounts(counts []AWSChangeRegionCount) []string {
	out := make([]string, len(counts))
	for index, count := range counts {
		out[index] = fmt.Sprintf("%s/%s=%d", count.Account, count.Region, count.Events)
	}
	return out
}

// The change feed's Region counts answer the same on every backend: they
// count the window's changes, failed ones included, per account and Region,
// each event once across the read organizations; none of the page's
// filters (account, Region, service, actor, text, resource) changes them,
// while the window bounds (Since inclusive, Until exclusive), the
// organizations read and the inherited-account limit do.
func TestTablesParityChangeFeedRegionCounts(t *testing.T) {
	runTablesParity(t, func(t *testing.T, backend tablesBackend, orgs tablesOrgs, record tablesRecorder) {
		ctx := context.Background()
		store := changeFeedStore(t, backend)
		def := tenancy.NewOrgScope(orgs.def)
		ent := tenancy.NewOrgScope(orgs.ent, orgs.def)
		stranger := tenancy.NewOrgScope(orgs.ent + "-other")
		const otherAccount = "444455556666"
		resource := tablesARN("i-web")
		change := func(id, account, region string, minutes int, service, class, actor, name string) AWSChange {
			return AWSChange{EventID: id, Account: account, Region: region, EventTime: tablesBase.Add(time.Duration(minutes) * time.Minute),
				Service: service, EventName: name, ActorClass: class, Actor: actor, Summary: name}
		}
		poll := func(scope tenancy.OrgScope, account, region string, changes ...AWSChange) {
			t.Helper()
			must(store.RecordAWSChangePoll(ctx, scope, AWSChangePoll{Account: account, Region: region, At: tablesBase.Add(3 * time.Hour),
				HistoryFrom: tablesBase.Add(-2 * time.Hour), Changes: changes, Covered: []AWSInterval{{tablesBase.Add(-2 * time.Hour), tablesBase.Add(3 * time.Hour)}}}, nil))
		}
		web := change("c1", tablesAccount, tablesRegion, 10, "ec2", "person", "alice", "StartInstances")
		web.Detail = json.RawMessage(`{"` + ChangeDetailResources + `":["` + resource + `"]}`)
		failed := change("c2", tablesAccount, tablesRegion, 20, "s3", "pipeline", "deploy", "PutBucketPolicy")
		failed.ErrorCode = "AccessDenied"
		before := change("c3", tablesAccount, tablesRegion, -30, "ec2", "person", "alice", "StopInstances")
		atUntil := change("c4", tablesAccount, tablesRegion, 120, "ec2", "person", "alice", "RebootInstances")
		shared := change("c5", tablesAccount, "eu-west-1", 30, "iam", "person", "bob", "CreateRole")
		poll(def, tablesAccount, tablesRegion, web, failed, before, atUntil)
		// One event both organizations read is counted once.
		poll(def, tablesAccount, "eu-west-1", shared)
		poll(ent, tablesAccount, "eu-west-1", shared, change("c7", tablesAccount, "eu-west-1", 40, "iam", "service", "lambda", "AttachRolePolicy"))
		poll(def, otherAccount, tablesRegion, change("c6", otherAccount, tablesRegion, 5, "ec2", "service", "autoscaling", "RunInstances"))
		poll(stranger, tablesAccount, "ap-south-1", change("c8", tablesAccount, "ap-south-1", 15, "ec2", "person", "eve", "RunInstances"))

		window := AWSChangeFeedQuery{Since: tablesBase, Until: tablesBase.Add(2 * time.Hour), RegionCounts: true}
		whole := []string{tablesAccount + "/eu-west-1=2", tablesAccount + "/us-east-1=2", otherAccount + "/us-east-1=1"}
		filtered := func(edit func(*AWSChangeFeedQuery)) AWSChangeFeedQuery {
			query := window
			edit(&query)
			return query
		}
		for label, step := range ordered(map[string]struct {
			scope tenancy.OrgScope
			query AWSChangeFeedQuery
			rows  string // the page's own rows, so a filter is known to apply
			want  []string
		}{
			"licensed window": {ent, window, "c7,c5,c2,c1,c6", whole},
			"account filter":  {ent, filtered(func(q *AWSChangeFeedQuery) { q.Account = otherAccount }), "c6", whole},
			"region filter":   {ent, filtered(func(q *AWSChangeFeedQuery) { q.Region = "eu-west-1" }), "c7,c5", whole},
			"service filter":  {ent, filtered(func(q *AWSChangeFeedQuery) { q.Service = "ec2" }), "c1,c6", whole},
			"services filter": {ent, filtered(func(q *AWSChangeFeedQuery) { q.Services = []string{"iam"} }), "c7,c5", whole},
			"actor filter":    {ent, filtered(func(q *AWSChangeFeedQuery) { q.ActorClass = "pipeline" }), "c2", whole},
			"text filter":     {ent, filtered(func(q *AWSChangeFeedQuery) { q.Text = "startinst" }), "c1", whole},
			"resource filter": {ent, filtered(func(q *AWSChangeFeedQuery) { q.ResourceARN = resource }), "c1", whole},
			// Since is inclusive: the failed change at exactly Since counts.
			"later since": {ent, filtered(func(q *AWSChangeFeedQuery) { q.Since = tablesBase.Add(20 * time.Minute) }), "c7,c5,c2",
				[]string{tablesAccount + "/eu-west-1=2", tablesAccount + "/us-east-1=1"}},
			// Until is exclusive: the change at exactly Until does not.
			"earlier until": {ent, filtered(func(q *AWSChangeFeedQuery) { q.Until = tablesBase.Add(20 * time.Minute) }), "c1,c6",
				[]string{tablesAccount + "/us-east-1=1", otherAccount + "/us-east-1=1"}},
			"wider until": {ent, filtered(func(q *AWSChangeFeedQuery) {
				q.Since, q.Until = tablesBase.Add(-time.Hour), tablesBase.Add(121*time.Minute)
			}),
				"c4,c7,c5,c2,c1,c6,c3", []string{tablesAccount + "/eu-west-1=2", tablesAccount + "/us-east-1=4", otherAccount + "/us-east-1=1"}},
			"default org": {def, window, "c5,c2,c1,c6",
				[]string{tablesAccount + "/eu-west-1=1", tablesAccount + "/us-east-1=2", otherAccount + "/us-east-1=1"}},
			"inherited limit": {ent, filtered(func(q *AWSChangeFeedQuery) { q.Inherited = &AWSInheritedLimit{Accounts: []string{tablesAccount}} }),
				"c7,c5,c2,c1", []string{tablesAccount + "/eu-west-1=2", tablesAccount + "/us-east-1=2"}},
			"other organization": {stranger, window, "c8", []string{tablesAccount + "/ap-south-1=1"}},
		}) {
			feed := must(store.AWSChangeFeed(ctx, step.scope, step.query))
			got := regionFeedCounts(feed.RegionCounts)
			if rows := feedEventIDs(feed.Rows); rows != step.rows {
				t.Errorf("%s rows = %s; want %s", label, rows, step.rows)
			}
			if !sameLines(got, step.want) {
				t.Errorf("%s region counts = %v; want %v", label, got, step.want)
			}
			record(label, got)
		}
		// Not asked for, the counts stay unset.
		if feed := must(store.AWSChangeFeed(ctx, ent, AWSChangeFeedQuery{Since: tablesBase, Until: tablesBase.Add(2 * time.Hour)})); feed.RegionCounts != nil {
			t.Errorf("unasked region counts = %+v; want none", feed.RegionCounts)
		}
	})
}
