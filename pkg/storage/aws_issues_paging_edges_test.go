package storage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// A search holding a LIKE escape character, a wildcard, a non-ASCII letter
// typed as the title holds it, or a script without case matches as typed
// on every backend; a search of 128 two-byte characters is taken and one
// of 129 is refused, since the bound counts characters, not bytes.
func TestTablesParityAWSIssueSearchHostileText(t *testing.T) {
	runTablesParity(t, func(t *testing.T, backend tablesBackend, orgs tablesOrgs, record tablesRecorder) {
		store, _ := AWSIssuesOf(backend.provider)
		ctx := context.Background()
		scope := tenancy.OrgScope{Write: orgs.ent}
		at := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
		titles := map[string]string{
			"arn:aws:s3:::backslash": `Logs under C:\logs\app are public`,
			"arn:aws:s3:::percent":   "Bucket fully public, 100% of objects",
			"arn:aws:s3:::under":     "Bucket a_b is public",
			"arn:aws:s3:::lookalike": "Bucket axb is public",
			"arn:aws:s3:::unicode":   "Bucket Café Ünïcode 日本 is public",
		}
		var writes []AWSIssueWrite
		for _, owner := range sortedKeysOf(titles) {
			issue := issueRecord(owner, "open", 1, at)
			issue.Title = titles[owner]
			writes = append(writes, AWSIssueWrite{Issue: issue})
		}
		mustDo(t, store.WriteAWSIssues(ctx, scope, AWSIssueBatch{AccountID: issueAccount, Writes: writes}))
		owners := func(search string) []string {
			var out []string
			for _, issue := range must(store.AWSIssues(ctx, scope, AWSIssueQuery{Search: search})) {
				out = append(out, strings.TrimPrefix(issue.Owner, "arn:aws:s3:::"))
			}
			slices.Sort(out)
			return out
		}
		for search, want := range ordered(map[string][]string{
			`\`:        {"backslash"},
			`C:\logs\`: {"backslash"},
			`\%`:       nil,
			`%`:        {"percent"},
			`_`:        {"under"},
			`a_b`:      {"under"},
			`日本`:       {"unicode"},
			"Café":     {"unicode"},
			"Ünïcode":  {"unicode"},
		}) {
			got := owners(search)
			if !slices.Equal(got, want) {
				t.Errorf("search %q = %v; want %v", search, got, want)
			}
			record("search "+search, got)
		}
		longest := strings.Repeat("é", MaxAWSIssueSearch)
		if _, err := store.AWSIssues(ctx, scope, AWSIssueQuery{Search: longest}); err != nil {
			t.Errorf("a search of %d two-byte characters = %v; want taken", MaxAWSIssueSearch, err)
		}
		if _, err := store.AWSIssues(ctx, scope, AWSIssueQuery{Search: longest + "é"}); !errors.Is(err, ErrInvalidAWSIssue) {
			t.Errorf("a search of %d characters = %v; want refused", MaxAWSIssueSearch+1, err)
		}
	})
}

// Keyset paging over issues that change between pages: no issue is listed
// twice, every issue that kept its place is listed once, an issue that
// opens behind the cursor (also one with the cursor's exact severity and
// opening time and a greater ID) is listed, one that opens ahead of it is
// not, and one that resolves drops out. The same on every backend.
func TestTablesParityAWSIssueCursorAcrossWrites(t *testing.T) {
	runTablesParity(t, func(t *testing.T, backend tablesBackend, orgs tablesOrgs, record tablesRecorder) {
		store, _ := AWSIssuesOf(backend.provider)
		ctx := context.Background()
		scope := tenancy.OrgScope{Write: orgs.ent}
		at := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
		// Twelve high issues, three per opening time, so equal sort keys
		// sit on both sides of every page boundary.
		var writes []AWSIssueWrite
		for index := range 12 {
			writes = append(writes, AWSIssueWrite{Issue: issueRecord(fmt.Sprintf("arn:aws:s3:::keep-%02d", index), "open", 1,
				at.Add(-time.Duration(index/3)*time.Minute))})
		}
		mustDo(t, store.WriteAWSIssues(ctx, scope, AWSIssueBatch{AccountID: issueAccount, Writes: writes}))
		before := must(store.AWSIssues(ctx, scope, AWSIssueQuery{QueueOrder: true, States: []string{"open"}}))

		query := AWSIssueQuery{QueueOrder: true, States: []string{"open"}, Limit: 4}
		first := must(store.AWSIssues(ctx, scope, query))
		last := first[len(first)-1]
		query.After = &AWSIssueCursor{Severity: last.Severity, OpenedAt: last.OpenedAt, ID: last.ID}

		// Between the pages: a critical issue opens (ahead of the cursor),
		// a high issue opens earlier than everything (behind it), two open
		// at the cursor's exact sort key, one with a smaller ID and one
		// with a greater one, and an issue on a later page resolves.
		ahead := issueRecord("arn:aws:s3:::ahead", "open", 1, at.Add(time.Hour))
		ahead.Severity = "critical"
		behind := issueRecord("arn:aws:s3:::behind", "open", 1, at.Add(-time.Hour))
		tieLow := issueRecord("arn:aws:s3:::tie-low", "open", 1, last.OpenedAt)
		tieLow.ID = strings.Repeat("0", 64)
		tieHigh := issueRecord("arn:aws:s3:::tie-high", "open", 1, last.OpenedAt)
		tieHigh.ID = strings.Repeat("f", 64)
		gone := before[len(before)-1]
		gone.State, gone.ResolvedAt, gone.Version, gone.UpdatedAt = "resolved", at.Add(time.Minute), 2, at.Add(time.Minute)
		mustDo(t, store.WriteAWSIssues(ctx, scope, AWSIssueBatch{AccountID: issueAccount, Writes: []AWSIssueWrite{
			{Issue: ahead}, {Issue: behind}, {Issue: tieLow}, {Issue: tieHigh}, {Issue: gone, Read: 1, ReadOrg: scope.Write},
		}}))

		listed := map[string]int{}
		var order []string
		for _, issue := range first {
			listed[issue.ID]++
			order = append(order, issue.Owner)
		}
		for range len(before) + 4 {
			page := must(store.AWSIssues(ctx, scope, query))
			for _, issue := range page {
				listed[issue.ID]++
				order = append(order, issue.Owner)
			}
			if len(page) < query.Limit {
				break
			}
			end := page[len(page)-1]
			query.After = &AWSIssueCursor{Severity: end.Severity, OpenedAt: end.OpenedAt, ID: end.ID}
		}
		record("order", order)
		for id, count := range listed {
			if count != 1 {
				t.Errorf("issue %s listed %d times", id, count)
			}
		}
		for _, issue := range before {
			if issue.ID != gone.ID && listed[issue.ID] != 1 {
				t.Errorf("%s kept its place but was listed %d times", issue.Owner, listed[issue.ID])
			}
		}
		for _, want := range []struct {
			issue  AWSIssueRecord
			listed int
		}{{behind, 1}, {tieHigh, 1}, {ahead, 0}, {tieLow, 0}, {gone, 0}} {
			if listed[want.issue.ID] != want.listed {
				t.Errorf("%s listed %d times; want %d", want.issue.Owner, listed[want.issue.ID], want.listed)
			}
		}
	})
}
