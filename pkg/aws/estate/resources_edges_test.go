package estate_test

import (
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/estate"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// pagedARNs reads every page of a query one row at a time and returns the
// rows in order with each page's decoded cursor.
func pagedARNs(t *testing.T, fixture *listFixture, query estate.ResourcesQuery) ([]string, []string) {
	t.Helper()
	var rows, cursors []string
	query.Limit, query.Cursor = 1, ""
	for range 20 {
		page := fixture.list(t, context.Background(), query)
		for _, item := range page.Items {
			rows = append(rows, item.ARN)
		}
		if page.NextCursor == nil {
			return rows, cursors
		}
		decoded, err := base64.RawURLEncoding.DecodeString(*page.NextCursor)
		if err != nil {
			t.Fatalf("cursor %q: %v", *page.NextCursor, err)
		}
		cursors = append(cursors, string(decoded))
		query.Cursor = *page.NextCursor
	}
	t.Fatal("paging did not end")
	return nil, nil
}

// Sorted by name, the named rows come first in name order and the rows
// with no name to show follow by ID. A Name the allowlist hides places
// its row by the ID, never by the hidden name, and no cursor carries it.
// A search for the redaction mark finds nothing.
func TestResourcesNameSortNeverUsesAHiddenName(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	shown, _ := pagedARNs(t, fixture, estate.ResourcesQuery{Sort: estate.SortName})
	// Only web-1 and web-sg are names of their own; the role, bucket and
	// function names equal their IDs, so they sort with the unnamed by ID.
	want := []string{listWeb, listGroup, listBadARN, listRole, listBucket, listUnnamed, listFunction}
	if !slices.Equal(shown, want) {
		t.Errorf("name order = %v; want %v: named first by name, then the unnamed by ID", shown, want)
	}

	fixture.allow = []string{"team"}
	hidden, cursors := pagedARNs(t, fixture, estate.ResourcesQuery{Sort: estate.SortName})
	want = []string{listGroup, listBadARN, listRole, listBucket, listWeb, listUnnamed, listFunction}
	if !slices.Equal(hidden, want) {
		t.Errorf("name order with the Name tag hidden = %v; want %v: the hidden-name row placed by its ID", hidden, want)
	}
	for _, cursor := range cursors {
		if strings.Contains(cursor, listHiddenNm) {
			t.Errorf("a cursor carries the hidden name: %s", cursor)
		}
	}

	for _, allow := range [][]string{{model.NameTagKey, "team"}, {"team"}} {
		fixture.allow = allow
		if found := fixture.list(t, context.Background(), estate.ResourcesQuery{Text: "redacted"}); found.Total != 0 {
			t.Errorf("allowlist %v: a search for the redaction mark found %v", allow, arns(found))
		}
	}
}

// An account holding exactly as many open issues as one read takes is read
// in full: its chips are exact. One more issue caps them.
func TestResourcesIssueChipExactAtTheReadLimit(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	severities := make([]issues.Severity, 2000)
	for index := range severities {
		severities[index] = issues.SeverityLow
	}
	seedListIssues(t, fixture.provider, listProd, listFunction, severities...)
	chip := func() *estate.ResourceIssues {
		t.Helper()
		list := fixture.list(t, context.Background(), estate.ResourcesQuery{Types: []string{"function"}})
		if len(list.Items) != 1 || list.Items[0].Issues == nil {
			t.Fatalf("function rows = %+v", list.Items)
		}
		return list.Items[0].Issues
	}
	if got := chip(); got.Capped || got.Count != 2000 || got.Top != issues.SeverityLow {
		t.Errorf("at the read limit chip = count %d capped %v top %s; want 2000 exact", got.Count, got.Capped, got.Top)
	}
	seedListIssues(t, fixture.provider, listProd, listWeb, issues.SeverityHigh)
	if got := chip(); !got.Capped {
		t.Errorf("one past the read limit chip = %+v; want capped", got)
	}
}

// A caller limited to one account sees only that account's Regions in the
// Region facet and the coverage, and its totals are capped by its own
// accounts' reads, never by an account outside its scope. The Overview
// asked for an account outside the scope counts no resources from it.
func TestResourcesScopedCallerSeesOnlyItsRegionsAndReads(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	every := fixture.list(t, context.Background(), estate.ResourcesQuery{})
	var dataRead string
	for _, state := range every.Coverage.Accounts {
		if state.Account == listData {
			dataRead = state.Read
		}
	}
	if dataRead != estate.ReadFull {
		t.Fatalf("fixture: data account read %q; the test needs it read in full", dataRead)
	}
	if facetCount(t, every.Facets.Region, listWest) == nil {
		t.Fatalf("fixture: unscoped Region facet %+v lacks %s", every.Facets.Region, listWest)
	}

	data := fixture.list(t, scopedTo(listData), estate.ResourcesQuery{})
	for _, facet := range data.Facets.Region {
		if facet.Value == listWest {
			t.Errorf("Region facet lists %s, read only by accounts outside the scope: %+v", listWest, facet)
		}
	}
	for _, state := range data.Coverage.Regions {
		if state.Region == listWest {
			t.Errorf("coverage lists %s, read only by accounts outside the scope: %+v", listWest, state)
		}
	}
	if data.TotalCapped || data.TotalAllCapped {
		t.Errorf("data-only caller total capped %v all capped %v; want exact: the unread audit account is outside the scope",
			data.TotalCapped, data.TotalAllCapped)
	}

	overview, err := fixture.service.Overview(scopedTo(listData), estate.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	if overview.Summary.ResourcesCapped {
		t.Error("data-only Overview resources capped by an account outside the scope")
	}
	outside, err := fixture.service.Overview(scopedTo(listData), estate.Scope{Accounts: []string{listProd}})
	if err != nil {
		t.Fatal(err)
	}
	if outside.Summary.Resources != nil || outside.ResourceTypes != nil {
		t.Errorf("Overview of an account outside the scope = resources %v types %+v; want null", outside.Summary.Resources, outside.ResourceTypes)
	}
}
