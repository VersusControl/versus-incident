package issues

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// readCountingStore counts the issue rows each read returns.
type readCountingStore struct {
	storage.Provider
	storage.AWSIssueStore
	rows *int
}

func (store readCountingStore) AWSIssues(ctx context.Context, scope tenancy.OrgScope, query storage.AWSIssueQuery) ([]storage.AWSIssueRecord, error) {
	records, err := store.AWSIssueStore.AWSIssues(ctx, scope, query)
	*store.rows += len(records)
	return records, err
}

// seedQueue writes count issues across every state and severity, opened at
// different times, in batches of 500.
func seedQueue(t *testing.T, store storage.AWSIssueStore, scope tenancy.OrgScope, count int) {
	t.Helper()
	states := []State{StateOpen, StateOpen, StateOpen, StateAcknowledged, StateRegressed, StateRejected, StateRejected, StateResolved}
	severities := []Severity{SeverityCritical, SeverityHigh, SeverityHigh, SeverityMedium, SeverityLow}
	var writes []storage.AWSIssueWrite
	flush := func() {
		if len(writes) == 0 {
			return
		}
		if err := store.WriteAWSIssues(context.Background(), scope, storage.AWSIssueBatch{AccountID: testAccount, Writes: writes}); err != nil {
			t.Fatal(err)
		}
		writes = nil
	}
	for index := range count {
		issue := queueIssue(index, severities[index%len(severities)], states[index%len(states)])
		issue.OpenedAt = start.Add(-time.Duration(index%97) * time.Minute)
		if index%3 == 0 {
			issue.Region = "us-east-1"
		}
		if issue.State == StateResolved {
			issue.ResolvedAt = start
		}
		write, err := writeOf(Change{Issue: issue, Events: []Event{{IssueID: issue.ID, At: start, Kind: EventOpened, Actor: EvaluatorActor}}})
		if err != nil {
			t.Fatal(err)
		}
		writes = append(writes, write)
		if len(writes) == 500 {
			flush()
		}
	}
	flush()
}

func reportJSON(t *testing.T, report IssueReport) string {
	t.Helper()
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// With 2,500 issues stored, the report reads at most 1,001 of them on every
// backend, still says "more than 1,000", and holds exactly the rows, in
// the same order, as a report over every issue. The page and the report
// count in the store what a count over every issue gives.
func TestReportReadsAtMostOneRowPastTheCap(t *testing.T) {
	for _, backend := range flowBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			scope := newScope("report-cap")
			raw, ok := storage.AWSIssuesOf(backend.provider)
			if !ok {
				t.Fatalf("%s has no issue store", backend.name)
			}
			seedQueue(t, raw, scope, 2500)
			rows := 0
			actions, err := NewActions(readCountingStore{Provider: backend.provider, AWSIssueStore: raw, rows: &rows}, scope, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			coverage := CoverageRead{AccountsRead: 1, AccountsTotal: 1}
			for _, filter := range []Filter{{}, {State: "rejected"}, {State: "open"}, {State: "resolved"}, {Severity: "high"}, {Kind: "security", Account: testAccount},
				{Tier: "act_now"}, {Tier: "worth_a_look", State: "rejected"}, {Region: "us-east-1"}, {Region: "eu-west-1", Tier: "act_now"}} {
				selected, err := actions.Selected(ctx, filter)
				if err != nil {
					t.Fatal(err)
				}
				// The report has no resolved section; the list pages
				// resolved issues too.
				if ValidReportFilter(filter) == nil {
					rows = 0
					report, err := actions.Report(ctx, filter, coverage, start)
					if err != nil {
						t.Fatalf("report %+v: %v", filter, err)
					}
					if rows > MaxReportRows+1 {
						t.Fatalf("report %+v read %d rows; want at most %d", filter, rows, MaxReportRows+1)
					}
					if want := BuildReport(selected, filter, coverage, start); reportJSON(t, report) != reportJSON(t, want) {
						t.Fatalf("report %+v: rows %d included %d capped %v; a report over every issue: rows %d included %d capped %v",
							filter, report.Rows, report.Included, report.Capped, want.Rows, want.Included, want.Capped)
					}
					if filter == (Filter{}) && (!report.Capped || report.CappedText != ReportCappedText || report.Included != MaxReportRows) {
						t.Fatalf("the full report is not capped: rows %d included %d", report.Rows, report.Included)
					}
				}

				// The list pages through every issue the filter lists, in
				// queue order, each page reading at most one row past its
				// limit, with the same summary on every page.
				want := BuildPage(selected, filter, coverage)
				var listed []string
				paging := Paging{Limit: MaxPageLimit}
				for pages := 0; ; pages++ {
					if pages > len(want.Items)/MaxPageLimit+1 {
						t.Fatalf("page %+v: more pages than %d issues need", filter, len(want.Items))
					}
					rows = 0
					page, err := actions.Page(ctx, filter, coverage, paging)
					if err != nil {
						t.Fatal(err)
					}
					if rows > MaxPageLimit+1 || len(page.Items) > MaxPageLimit {
						t.Fatalf("page %+v read %d rows and listed %d; want at most %d", filter, rows, len(page.Items), MaxPageLimit)
					}
					if page.Total != len(want.Items) {
						t.Fatalf("page %+v: total %d; the filter lists %d", filter, page.Total, len(want.Items))
					}
					if page.Summary != want.Summary || page.RejectedCount != want.RejectedCount {
						t.Fatalf("page %+v: summary %+v rejected %d; over every issue %+v %d", filter, page.Summary, page.RejectedCount,
							want.Summary, want.RejectedCount)
					}
					for _, issue := range page.Items {
						listed = append(listed, issue.ID)
					}
					if page.NextCursor == nil {
						break
					}
					paging.Cursor = *page.NextCursor
				}
				if len(listed) != len(want.Items) {
					t.Fatalf("page %+v listed %d issues over its pages; want %d", filter, len(listed), len(want.Items))
				}
				for index, issue := range want.Items {
					if listed[index] != issue.ID {
						t.Fatalf("page %+v: issue %d is %s; want %s in queue order", filter, index, listed[index], issue.ID)
					}
				}
			}
		})
	}
}

// countCallingStore counts the count queries the actions make.
type countCallingStore struct {
	storage.Provider
	storage.AWSIssueStore
	calls *int
}

func (store countCallingStore) AWSIssueCounts(ctx context.Context, scope tenancy.OrgScope, query storage.AWSIssueQuery) ([]storage.AWSIssueCount, error) {
	*store.calls++
	return store.AWSIssueStore.AWSIssueCounts(ctx, scope, query)
}

// seedEstate writes issues of one account in batches of 500, resolved or
// rejected as its state says. With inherited set, each write changes the
// issue that organization holds, as the evaluator does.
func seedEstate(t *testing.T, store storage.AWSIssueStore, scope tenancy.OrgScope, inherited, account string, list []Issue) {
	t.Helper()
	var writes []storage.AWSIssueWrite
	flush := func() {
		if len(writes) == 0 {
			return
		}
		if err := store.WriteAWSIssues(context.Background(), scope, storage.AWSIssueBatch{AccountID: account, Writes: writes}); err != nil {
			t.Fatal(err)
		}
		writes = nil
	}
	for _, issue := range list {
		issue.Account = account
		if issue.State == StateResolved {
			issue.ResolvedAt = start
		}
		write, err := writeOf(Change{Issue: issue, Events: []Event{{IssueID: issue.ID, At: start, Kind: EventOpened, Actor: EvaluatorActor}}})
		if err != nil {
			t.Fatal(err)
		}
		if inherited != "" {
			write.Issue.Version, write.Read, write.ReadOrg = 2, 1, inherited
		}
		writes = append(writes, write)
		if len(writes) == 500 {
			flush()
		}
	}
	flush()
}

// The list's total is the number of issues its pages list, with every
// filter applied (tab, severity, state, account, Region, search) and
// whatever the cursor, on every backend. The estate has more than 1,000
// issues read under an organization that also reads a base organization:
// an issue both hold is the organization's own, listed and counted once,
// and an account no longer connected is listed and counted nowhere. The
// total costs one count query besides the summary's, only when a search
// is set, and the Region choices one more, however many issues the page
// holds.
func TestPageTotalIsWhatItsPagesList(t *testing.T) {
	const other, gone = "123400000005", "123400000006"
	for _, backend := range flowBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			raw, ok := storage.AWSIssuesOf(backend.provider)
			if !ok {
				t.Fatalf("%s has no issue store", backend.name)
			}
			base := newScope("total-base")
			org := tenancy.NewOrgScope(uniqueOrg("total-org"), base.Write)
			states := []State{StateOpen, StateOpen, StateAcknowledged, StateRegressed, StateRejected, StateResolved}
			severities := []Severity{SeverityCritical, SeverityHigh, SeverityMedium, SeverityLow, SeverityHigh}
			estate := func(from, count int, shift int) map[string][]Issue {
				byAccount := map[string][]Issue{}
				for index := from; index < from+count; index++ {
					issue := queueIssue(index, severities[(index+shift)%len(severities)], states[(index+shift)%len(states)])
					issue.OpenedAt = start.Add(-time.Duration(index%89) * time.Minute)
					if index%3 == 0 {
						issue.Region = "us-east-1"
					}
					if index%4 == 0 {
						issue.Region = "global"
					}
					if index%7 == 0 {
						issue.Title = fmt.Sprintf("Payments bucket %d is public", index)
					}
					account := []string{testAccount, testAccount, other, gone}[index%4]
					byAccount[account] = append(byAccount[account], issue)
				}
				return byAccount
			}
			for account, list := range estate(0, 1200, 0) {
				seedEstate(t, raw, base, "", account, list)
			}
			// The organization holds every fifth base issue in another state
			// and severity, and issues of its own.
			for account, list := range estate(0, 1200, 1) {
				var held []Issue
				for _, issue := range list {
					if index := issueIndex(t, issue); index%5 == 0 {
						held = append(held, issue)
					}
				}
				seedEstate(t, raw, org, base.Write, account, held)
			}
			for account, list := range estate(5000, 80, 2) {
				seedEstate(t, raw, org, "", account, list)
			}

			calls := 0
			connected := func(context.Context) (map[string]bool, bool) {
				return map[string]bool{testAccount: true, other: true, gone: false}, true
			}
			names := func(context.Context) map[string]string { return map[string]string{other: "Payments production"} }
			actions, err := NewActions(countCallingStore{Provider: backend.provider, AWSIssueStore: raw, calls: &calls}, org, nil,
				WithConnectedSet(connected), WithSearchNames(names))
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			for _, filter := range []Filter{{}, {State: "open"}, {State: "acknowledged"}, {State: "regressed"}, {State: "rejected"}, {State: "resolved"},
				{Kind: "security"}, {Severity: "high"}, {Tier: "act_now"}, {Tier: "worth_a_look", State: "rejected"}, {Account: other},
				{Account: gone}, {Region: "us-east-1"}, {Region: "eu-west-1", Severity: "critical"}, {Query: "payments"},
				{Query: "PAYMENTS", State: "resolved"}, {Query: "bucket 11", Tier: "worth_a_look", Region: "us-east-1", Account: testAccount},
				{Query: "no issue holds this"}} {
				var listed []string
				seen := map[string]bool{}
				total := -1
				paging := Paging{Limit: 50}
				for pages := 0; ; pages++ {
					if pages > 1300/paging.Limit+1 {
						t.Fatalf("page %+v: more pages than the estate needs", filter)
					}
					calls = 0
					page, err := actions.Page(ctx, filter, CoverageRead{}, paging)
					if err != nil {
						t.Fatalf("page %+v: %v", filter, err)
					}
					// One count for the summary and total, one for the
					// Region choices, and one more for a search.
					want := 2
					if filter.Query != "" {
						want = 3
					}
					if calls != want {
						t.Fatalf("page %+v made %d count queries; want %d", filter, calls, want)
					}
					if total == -1 {
						total = page.Total
					} else if page.Total != total {
						t.Fatalf("page %+v: total %d after a cursor; %d on the first page", filter, page.Total, total)
					}
					for _, issue := range page.Items {
						if seen[issue.ID] {
							t.Fatalf("page %+v listed %s twice", filter, issue.ID)
						}
						if issue.Account == gone {
							t.Fatalf("page %+v listed %s of an account no longer connected", filter, issue.ID)
						}
						seen[issue.ID] = true
						listed = append(listed, issue.ID)
					}
					if page.NextCursor == nil {
						break
					}
					paging.Cursor = *page.NextCursor
				}
				if len(listed) != total {
					t.Fatalf("page %+v: total %d; its pages listed %d", filter, total, len(listed))
				}
				selected, err := actions.Selected(ctx, filter)
				if err != nil {
					t.Fatal(err)
				}
				if want := len(Listed(selected, filter.State)); total != want {
					t.Fatalf("page %+v: total %d; the issues the filter lists %d", filter, total, want)
				}
			}
		})
	}
}

// issueIndex reads the index queueIssue numbered an issue with.
func issueIndex(t *testing.T, issue Issue) int {
	t.Helper()
	var index int
	if _, err := fmt.Sscanf(issue.Owner, "arn:aws:s3:::bucket-%d", &index); err != nil {
		t.Fatal(err)
	}
	return index
}
