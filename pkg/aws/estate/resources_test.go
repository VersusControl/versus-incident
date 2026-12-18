package estate_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/estate"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
	_ "github.com/VersusControl/versus-incident/pkg/storage/sqlitedriver"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

const (
	listProd     = "111111111111"
	listData     = "222222222222"
	listAudit    = "333333333333"
	listWest     = "eu-west-1"
	listCentral  = "eu-central-1"
	listSecret   = "s3cr3t-cost-centre"
	listHiddenNm = "web-1"
)

var listNow = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)

func listARN(account, region, service, resource string) string {
	return "arn:aws:" + service + ":" + region + ":" + account + ":" + resource
}

var (
	listWeb      = listARN(listProd, listWest, "ec2", "instance/i-0aaa1")
	listUnnamed  = listARN(listProd, listWest, "ec2", "instance/i-0bbb2")
	listGroup    = listARN(listProd, listWest, "ec2", "security-group/sg-0ccc3")
	listBadARN   = listARN(listProd, listWest, "ec2", "instance/bad id")
	listFunction = listARN(listProd, listWest, "lambda", "function:pay-fn")
	listBucket   = "arn:aws:s3:::data-lake"
	listRole     = "arn:aws:iam::" + listData + ":role/ci-deployer"
)

// listFixture is a resource list over three connected accounts: prod and
// data read, audit never read. allow is the live tag-value allowlist.
type listFixture struct {
	service  *estate.Service
	store    *snapshot.Store
	provider storage.Provider
	allow    []string
}

func prodResources() []model.Resource {
	return []model.Resource{
		{ARN: listWeb, Service: "ec2", Type: "instance", Account: listProd, Region: listWest, Name: listHiddenNm,
			Tags:       map[string]string{model.NameTagKey: listHiddenNm, "team": "payments", "cost-centre": listSecret},
			Attributes: map[string]string{model.AttrVPC: "vpc-01"}},
		{ARN: listUnnamed, Service: "ec2", Type: "instance", Account: listProd, Region: listWest, Name: "i-0bbb2",
			Tags: map[string]string{"team": "checkout"}, Attributes: map[string]string{model.AttrVPC: "vpc-01"}},
		{ARN: listGroup, Service: "ec2", Type: "security-group", Account: listProd, Region: listWest, Name: "web-sg",
			Tags: map[string]string{"team": "payments"}, Attributes: map[string]string{model.AttrVPC: "vpc-02"}},
		{ARN: listBadARN, Service: "ec2", Type: "instance", Account: listProd, Region: listWest, Name: model.RedactedValue},
	}
}

func newListFixture(t *testing.T, provider storage.Provider) *listFixture {
	t.Helper()
	fixture := &listFixture{provider: provider, allow: []string{model.NameTagKey, "team"}}
	fixture.store = snapshot.New(provider, tenancy.DefaultOrgScope(), snapshot.WithTagAllowlist(func() []string { return fixture.allow }))
	commit := func(unit model.Unit, resources ...model.Resource) {
		t.Helper()
		if _, err := fixture.store.Commit(unit, snapshot.Candidate{Resources: resources}); err != nil {
			t.Fatal(err)
		}
	}
	commit(model.Unit{Account: listProd, Region: listWest, Service: "ec2"}, prodResources()...)
	commit(model.Unit{Account: listProd, Region: listWest, Service: "lambda"},
		model.Resource{ARN: listFunction, Service: "lambda", Type: "function", Account: listProd, Region: listWest, Name: "pay-fn",
			Tags: map[string]string{"team": "payments"}})
	commit(model.Unit{Account: listData, Region: listCentral, Service: "s3"},
		model.Resource{ARN: listBucket, Service: "s3", Type: "bucket", Account: listData, Region: listCentral, Name: "data-lake"})
	commit(model.Unit{Account: listData, Region: model.GlobalRegion, Service: "iam"},
		model.Resource{ARN: listRole, Service: "iam", Type: "role", Account: listData, Region: model.GlobalRegion, Name: "ci-deployer"})
	actions, err := issues.NewActions(provider, tenancy.DefaultOrgScope(), func() time.Time { return listNow })
	if err != nil {
		t.Fatal(err)
	}
	scope := func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		return []snapshot.ScopeAccount{
			{Account: listProd, Name: "prod", Regions: []string{listWest}},
			{Account: listData, Name: "data", Regions: []string{listCentral}},
			{Account: listAudit, Name: "audit", Regions: []string{listWest}},
		}, true, nil
	}
	fixture.service = estate.New(fixture.store, tenancy.DefaultOrgScope(), scope, estate.WithIssues(actions))
	return fixture
}

// seedListIssues opens issues of the given severities on owner.
func seedListIssues(t *testing.T, provider storage.Provider, account, owner string, severities ...issues.Severity) {
	t.Helper()
	store, ok := storage.AWSIssuesOf(provider)
	if !ok {
		t.Fatal("no issue store")
	}
	writes := make([]storage.AWSIssueWrite, 0, len(severities))
	for index, severity := range severities {
		issue := issues.Issue{ID: issues.IssueID(fmt.Sprintf("rule-%d", index), owner), Rule: fmt.Sprintf("rule-%d", index), Kind: issues.KindSecurity,
			Severity: severity, Tier: issues.TierActNow, Account: account, Region: listWest, Owner: owner, Title: "issue",
			State: issues.StateOpen, Confirm: issues.Confirmed, FirstSeen: listNow, OpenedAt: listNow, Version: 1, UpdatedAt: listNow}
		record, err := issues.Record(issue)
		if err != nil {
			t.Fatal(err)
		}
		writes = append(writes, storage.AWSIssueWrite{Issue: record,
			Events: []storage.AWSIssueEvent{{At: listNow, Kind: storage.AWSIssueEventOpened, Actor: issues.EvaluatorActor}}})
	}
	if err := store.WriteAWSIssues(context.Background(), tenancy.DefaultOrgScope(), storage.AWSIssueBatch{AccountID: account, Writes: writes}); err != nil {
		t.Fatal(err)
	}
}

func (fixture *listFixture) list(t *testing.T, ctx context.Context, query estate.ResourcesQuery) estate.ResourceList {
	t.Helper()
	list, err := fixture.service.Resources(ctx, query)
	if err != nil {
		t.Fatalf("resources %+v: %v", query, err)
	}
	return list
}

func arns(list estate.ResourceList) []string {
	out := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		out = append(out, item.ARN)
	}
	slices.Sort(out)
	return out
}

func sortedOf(values ...string) []string {
	slices.Sort(values)
	return values
}

func facetCount(t *testing.T, values []estate.FacetValue, value string) *int {
	t.Helper()
	for _, facet := range values {
		if facet.Value == value {
			return facet.Count
		}
	}
	return nil
}

func backends(t *testing.T) map[string]func() storage.Provider {
	return map[string]func() storage.Provider{
		"memory": storage.NewMemory,
		"file": func() storage.Provider {
			provider, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			return provider
		},
	}
}

// Every filter keeps only the resources it names, on the memory and the
// file backends alike.
func TestResourcesFiltersKeepWhatTheyName(t *testing.T) {
	for name, provider := range backends(t) {
		t.Run(name, func(t *testing.T) {
			fixture := newListFixture(t, provider())
			ctx := context.Background()
			every := fixture.list(t, ctx, estate.ResourcesQuery{})
			if !every.Enabled || every.Total != 7 || len(every.Items) != 7 {
				t.Fatalf("unfiltered = enabled %v total %d items %v; want the 7 listed resources", every.Enabled, every.Total, arns(every))
			}
			cases := []struct {
				name  string
				query estate.ResourcesQuery
				want  []string
			}{
				{"account", estate.ResourcesQuery{Accounts: []string{listData}}, sortedOf(listBucket, listRole)},
				{"region", estate.ResourcesQuery{Regions: []string{listCentral}}, sortedOf(listBucket)},
				{"global region", estate.ResourcesQuery{Regions: []string{model.GlobalRegion}}, sortedOf(listRole)},
				{"type", estate.ResourcesQuery{Types: []string{"security-group", "function"}}, sortedOf(listGroup, listFunction)},
				{"vpc", estate.ResourcesQuery{VPCs: []string{"vpc-01"}}, sortedOf(listWeb, listUnnamed)},
				{"no vpc", estate.ResourcesQuery{Accounts: []string{listProd}, VPCs: []string{estate.VPCNone}}, sortedOf(listBadARN, listFunction)},
				{"tag key", estate.ResourcesQuery{Tags: []string{"team"}}, sortedOf(listWeb, listUnnamed, listGroup, listFunction)},
				{"tag value", estate.ResourcesQuery{Tags: []string{"team=payments"}}, sortedOf(listWeb, listGroup, listFunction)},
				{"tag values of one key", estate.ResourcesQuery{Tags: []string{"team=payments", "team=checkout"}},
					sortedOf(listWeb, listUnnamed, listGroup, listFunction)},
				{"search name", estate.ResourcesQuery{Text: "WEB-"}, sortedOf(listWeb, listGroup)},
				{"search id", estate.ResourcesQuery{Text: "i-0bbb"}, sortedOf(listUnnamed)},
				{"search arn", estate.ResourcesQuery{Text: "role/ci"}, sortedOf(listRole)},
				{"groups combine", estate.ResourcesQuery{Types: []string{"instance"}, Tags: []string{"team=payments"}}, sortedOf(listWeb)},
			}
			for _, c := range cases {
				got := fixture.list(t, ctx, c.query)
				if !slices.Equal(arns(got), c.want) || got.Total != len(c.want) {
					t.Errorf("%s: items %v total %d; want %v", c.name, arns(got), got.Total, c.want)
				}
			}
		})
	}
}

// A group's values are counted with every other filter applied but its
// own, so ticking one type still shows the other types' counts.
func TestResourcesFacetsCountEveryFilterButTheirOwn(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	list := fixture.list(t, context.Background(), estate.ResourcesQuery{Types: []string{"instance"}, Accounts: []string{listProd},
		Tags: []string{"team=payments"}, TagKeyValues: []string{"team"}})
	if list.Total != 1 {
		t.Fatalf("total = %d; want 1", list.Total)
	}
	want := map[string]int{"instance": 1, "security-group": 1, "function": 1}
	for key, count := range want {
		if got := facetCount(t, list.Facets.Type, key); got == nil || *got != count {
			t.Errorf("type %s = %v; want %d with its own filter left out", key, got, count)
		}
	}
	if got := facetCount(t, list.Facets.Account, listData); got == nil || *got != 0 {
		t.Errorf("account data = %v; want 0: the type and tag filters still apply", got)
	}
	if got := facetCount(t, list.Facets.Account, listAudit); got != nil {
		t.Errorf("account audit, never read = %d; want null, never 0", *got)
	}
	if got := facetCount(t, list.Facets.TagValues["team"], "checkout"); got == nil || *got != 1 {
		t.Errorf("team=checkout = %v; want 1 with the team filter left out", got)
	}
	keys := map[string]int{}
	for _, key := range list.Facets.TagKeys {
		keys[key.Key] = key.Count
	}
	if keys["team"] != 1 || len(keys) != 3 {
		t.Errorf("tag keys = %+v; want the 3 keys of the one resource kept, each 1", list.Facets.TagKeys)
	}
	if got := facetCount(t, list.Facets.Region, listWest); got == nil || *got != 1 {
		t.Errorf("region %s = %v; want 1", listWest, got)
	}
}

// A resource with no name of its own has an empty name, never its ID
// twice; one with a malformed ARN shows the ARN's last part as its ID,
// never a redaction mark.
func TestResourcesNoNameAndMalformedARN(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	list := fixture.list(t, context.Background(), estate.ResourcesQuery{Accounts: []string{listProd}, Limit: 200})
	byARN := map[string]estate.ResourceItem{}
	for _, item := range list.Items {
		byARN[item.ARN] = item
	}
	if item := byARN[listUnnamed]; item.Name != "" || item.ID != "i-0bbb2" {
		t.Errorf("unnamed = name %q id %q; want no name and id i-0bbb2", item.Name, item.ID)
	}
	if item := byARN[listBadARN]; item.ID != "bad id" || item.Name != "" {
		t.Errorf("malformed ARN = id %q name %q; want the ARN tail and no name", item.ID, item.Name)
	}
	if item := byARN[listWeb]; item.Name != listHiddenNm || item.ID != "i-0aaa1" || item.TypeLabel != "EC2 instance" || item.AccountName != "prod" ||
		item.VPC != "vpc-01" {
		t.Errorf("named = %+v", item)
	}
	for _, item := range list.Items {
		if item.ID == model.RedactedValue || item.Name == model.RedactedValue {
			t.Errorf("item %s shows the redaction mark: %+v", item.ARN, item)
		}
	}
}

// Sorting by issues puts the most severe first; each sort pages with a
// cursor that neither repeats nor skips a row, even when a new read
// commits between pages and removes the row the cursor names.
func TestResourcesSortAndCursorStayStableAcrossANewRead(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	seedListIssues(t, fixture.provider, listProd, listGroup, issues.SeverityMedium)
	seedListIssues(t, fixture.provider, listProd, listWeb, issues.SeverityCritical, issues.SeverityCritical, issues.SeverityHigh)
	ctx := context.Background()
	top := fixture.list(t, ctx, estate.ResourcesQuery{Limit: 2})
	if len(top.Items) != 2 || top.Items[0].ARN != listWeb || top.Items[1].ARN != listGroup {
		t.Fatalf("issues sort = %v; want web then the security group", arns(top))
	}
	web := top.Items[0].Issues
	if web == nil || web.Top != issues.SeverityCritical || web.Count != 3 || web.BySeverity[issues.SeverityCritical] != 2 || web.Capped {
		t.Fatalf("web issues = %+v; want 3 open, 2 critical, not capped", web)
	}
	for _, sortBy := range []string{estate.SortName, estate.SortType, estate.SortAccount, estate.SortRegion, estate.SortIssues} {
		for _, dir := range []string{estate.DirAsc, estate.DirDesc} {
			whole := fixture.list(t, ctx, estate.ResourcesQuery{Sort: sortBy, Dir: dir, Limit: 200})
			var paged []string
			cursor := ""
			for range 10 {
				page := fixture.list(t, ctx, estate.ResourcesQuery{Sort: sortBy, Dir: dir, Limit: 3, Cursor: cursor})
				for _, item := range page.Items {
					paged = append(paged, item.ARN)
				}
				if page.NextCursor == nil {
					break
				}
				cursor = *page.NextCursor
			}
			var want []string
			for _, item := range whole.Items {
				want = append(want, item.ARN)
			}
			if !slices.Equal(paged, want) {
				t.Errorf("%s %s: paged %v; want %v", sortBy, dir, paged, want)
			}
		}
	}

	first := fixture.list(t, ctx, estate.ResourcesQuery{Sort: estate.SortName, Limit: 2})
	if first.NextCursor == nil {
		t.Fatal("first page has no next cursor")
	}
	cursorRow := first.Items[1].ARN
	// A new read: the row the cursor names is gone, and a row sorting
	// before it appears.
	var kept []model.Resource
	for _, resource := range prodResources() {
		if resource.ARN != cursorRow {
			kept = append(kept, resource)
		}
	}
	kept = append(kept, model.Resource{ARN: listARN(listProd, listWest, "ec2", "instance/i-0new"), Service: "ec2", Type: "instance",
		Account: listProd, Region: listWest, Name: "aaa-new"})
	if _, err := fixture.store.Commit(model.Unit{Account: listProd, Region: listWest, Service: "ec2"}, snapshot.Candidate{Resources: kept}); err != nil {
		t.Fatal(err)
	}
	after := fixture.list(t, ctx, estate.ResourcesQuery{Sort: estate.SortName, Limit: 200})
	rest := fixture.list(t, ctx, estate.ResourcesQuery{Sort: estate.SortName, Limit: 200, Cursor: *first.NextCursor})
	var seen []string
	for _, item := range first.Items {
		seen = append(seen, item.ARN)
	}
	for _, item := range rest.Items {
		if slices.Contains(seen, item.ARN) {
			t.Errorf("row %s repeated after a new read", item.ARN)
		}
		seen = append(seen, item.ARN)
	}
	for _, item := range after.Items {
		if !slices.Contains(seen, item.ARN) && item.Name != "aaa-new" {
			t.Errorf("row %s that stayed was skipped after a new read", item.ARN)
		}
	}
}

// An account holding more open issues than one read takes marks every
// row's issues capped, even a row the read found none on.
func TestResourcesIssueChipCappedPastTheReadLimit(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	severities := make([]issues.Severity, 2001)
	for index := range severities {
		severities[index] = issues.SeverityLow
	}
	seedListIssues(t, fixture.provider, listProd, listFunction, severities...)
	list := fixture.list(t, context.Background(), estate.ResourcesQuery{Accounts: []string{listProd, listData}, Limit: 200})
	for _, item := range list.Items {
		if item.Issues == nil {
			t.Fatalf("%s has no issues read", item.ARN)
		}
		if item.Account == listProd && !item.Issues.Capped {
			t.Errorf("%s issues = %+v; want capped", item.ARN, item.Issues)
		}
		if item.Account == listData && item.Issues.Capped {
			t.Errorf("%s in an account under the limit is capped", item.ARN)
		}
	}
}

// The Overview's resource types add up to its resource count, whole and
// partial, and are null when no account was read.
func TestOverviewResourceTypesAddUpToTheResourceCount(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	ctx := context.Background()
	for _, scope := range []estate.Scope{{}, {Accounts: []string{listProd}}, {Accounts: []string{listData, listAudit}}, {Region: listCentral}} {
		overview, err := fixture.service.Overview(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		if overview.Summary.Resources == nil {
			t.Fatalf("%+v: resources null", scope)
		}
		sum := 0
		for _, entry := range overview.ResourceTypes {
			sum += entry.Count
		}
		if sum != *overview.Summary.Resources {
			t.Errorf("%+v: resource types add up to %d; summary says %d", scope, sum, *overview.Summary.Resources)
		}
		if !overview.Summary.ResourcesCapped && slices.Contains(scope.Accounts, listAudit) {
			t.Errorf("%+v: a scope with an account not read is not capped", scope)
		}
	}
	whole, _ := fixture.service.Overview(ctx, estate.Scope{})
	if len(whole.ResourceTypes) == 0 || whole.ResourceTypes[0].Type != "instance" || whole.ResourceTypes[0].Count != 3 ||
		whole.ResourceTypes[0].Label != "EC2 instance" {
		t.Errorf("resource types = %+v; want EC2 instance first with 3", whole.ResourceTypes)
	}
	unread, err := fixture.service.Overview(ctx, estate.Scope{Accounts: []string{listAudit}})
	if err != nil {
		t.Fatal(err)
	}
	if unread.Summary.Resources != nil || unread.ResourceTypes != nil {
		t.Errorf("unread account = resources %v types %+v; want both null", unread.Summary.Resources, unread.ResourceTypes)
	}
}

// No tag value the allowlist hides reaches the items, the facets or a
// search; narrowing the allowlist hides a value at once; a value filter on
// a hidden key is refused.
func TestResourcesNeverShowAHiddenValue(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	ctx := context.Background()
	hidden := func(list estate.ResourceList, values ...string) {
		t.Helper()
		data, err := json.Marshal(list)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if strings.Contains(string(data), value) {
				t.Errorf("the list shows the hidden value %q: %s", value, data)
			}
		}
	}
	list := fixture.list(t, ctx, estate.ResourcesQuery{TagKeyValues: []string{"cost-centre", "team"}, Limit: 200})
	hidden(list, listSecret)
	if _, ok := list.Facets.TagValues["cost-centre"]; ok {
		t.Error("the facets list the values of a key the allowlist hides")
	}
	if found := fixture.list(t, ctx, estate.ResourcesQuery{Text: "s3cr3t"}); found.Total != 0 {
		t.Errorf("searching a hidden value found %v", arns(found))
	}
	if _, err := fixture.service.Resources(ctx, estate.ResourcesQuery{Tags: []string{"cost-centre=" + listSecret}}); !errors.Is(err, estate.ErrTagValueHidden) {
		t.Errorf("value filter on a hidden key = %v; want refused", err)
	}
	if found := fixture.list(t, ctx, estate.ResourcesQuery{Tags: []string{"cost-centre"}}); !slices.Equal(arns(found), []string{listWeb}) {
		t.Errorf("key filter on a hidden key = %v; want the resource carrying the key", arns(found))
	}

	fixture.allow = []string{"team"}
	narrowed := fixture.list(t, ctx, estate.ResourcesQuery{TagKeyValues: []string{model.NameTagKey}, Limit: 200})
	hidden(narrowed, listSecret, listHiddenNm)
	if found := fixture.list(t, ctx, estate.ResourcesQuery{Text: listHiddenNm}); found.Total != 0 {
		t.Errorf("search by a name the allowlist now hides found %v", arns(found))
	}
	if _, err := fixture.service.Resources(ctx, estate.ResourcesQuery{Tags: []string{model.NameTagKey + "=" + listHiddenNm}}); !errors.Is(err, estate.ErrTagValueHidden) {
		t.Errorf("value filter on a key just taken off the allowlist = %v; want refused", err)
	}
	fixture.allow = []string{model.NameTagKey, "team"}
	if found := fixture.list(t, ctx, estate.ResourcesQuery{Text: listHiddenNm}); !slices.Equal(arns(found), []string{listWeb}) {
		t.Errorf("search by an allowlisted name found %v", arns(found))
	}
}

func scopedTo(ids ...string) context.Context {
	authorization := core.CallerAuthorization{Authenticated: true}
	if ids != nil {
		authorization.Accounts = &core.AccountScope{IDs: ids}
	}
	return core.WithCallerAuthorization(context.Background(), authorization)
}

// A caller limited to some accounts lists, counts and filters only those:
// a filter on another account keeps nothing and is not echoed, an empty
// scope lists nothing, and no scope lists every account.
func TestResourcesFollowTheCallerAccountScope(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	every := fixture.list(t, scopedTo(), estate.ResourcesQuery{})
	if every.Total != 7 {
		t.Errorf("no scope total = %d; want 7", every.Total)
	}
	none := fixture.list(t, scopedTo([]string{}...), estate.ResourcesQuery{})
	if none.Total != 0 || len(none.Items) != 0 || len(none.Facets.Account) != 0 || len(none.Coverage.Accounts) != 0 || len(none.Facets.Type) != 0 {
		t.Errorf("empty scope = %+v; want nothing", none)
	}
	data := fixture.list(t, scopedTo(listData), estate.ResourcesQuery{})
	if !slices.Equal(arns(data), sortedOf(listBucket, listRole)) {
		t.Errorf("data-only caller = %v", arns(data))
	}
	for _, facet := range data.Facets.Account {
		if facet.Value != listData {
			t.Errorf("account facet lists %s outside the caller's scope", facet.Value)
		}
	}
	for _, state := range data.Coverage.Accounts {
		if state.Account != listData {
			t.Errorf("coverage lists %s outside the caller's scope", state.Account)
		}
	}
	outside := fixture.list(t, scopedTo(listData), estate.ResourcesQuery{Accounts: []string{listProd}})
	encoded, _ := json.Marshal(outside)
	if outside.Total != 0 || strings.Contains(string(encoded), listProd) {
		t.Errorf("filter on an account outside the scope = %s; want nothing and no echo", encoded)
	}
	overview, err := fixture.service.Overview(scopedTo(listData), estate.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	sum := 0
	for _, entry := range overview.ResourceTypes {
		sum += entry.Count
	}
	if overview.Summary.Resources == nil || *overview.Summary.Resources != 2 || sum != 2 {
		t.Errorf("data-only overview = resources %v types %+v; want 2", overview.Summary.Resources, overview.ResourceTypes)
	}
	empty, err := fixture.service.Overview(scopedTo([]string{}...), estate.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	if empty.Summary.Resources != nil || empty.ResourceTypes != nil {
		t.Errorf("empty-scope overview = resources %v types %+v; want null", empty.Summary.Resources, empty.ResourceTypes)
	}
}

// Each account and Region in the list says how far it was read; one never
// read is not_read with its reason, and the total is a lower bound.
func TestResourcesCoverageNamesWhatWasNotRead(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	list := fixture.list(t, context.Background(), estate.ResourcesQuery{})
	states := map[string]estate.CoverageState{}
	for _, state := range list.Coverage.Accounts {
		states[state.Account] = state
	}
	if audit := states[listAudit]; audit.Read != estate.ReadNone || audit.Reason == "" {
		t.Errorf("audit coverage = %+v; want not read with a reason", audit)
	}
	if states[listProd].Read == estate.ReadNone || states[listData].Read == estate.ReadNone {
		t.Errorf("read accounts = %+v", states)
	}
	if !list.TotalCapped {
		t.Error("a list with an account not read is not capped")
	}
	if len(list.Coverage.Regions) == 0 {
		t.Error("no Region coverage")
	}
	onlyData := fixture.list(t, context.Background(), estate.ResourcesQuery{Accounts: []string{listData}})
	if onlyData.TotalCapped != (states[listData].Read != estate.ReadFull) {
		t.Errorf("data-only capped = %v with data read %s", onlyData.TotalCapped, states[listData].Read)
	}
}

// A query value the list does not know is refused.
func TestResourcesRefuseUnknownValues(t *testing.T) {
	for _, query := range []estate.ResourcesQuery{
		{Accounts: []string{"12345"}}, {Regions: []string{"mars-1"}}, {Sort: "size"}, {Dir: "up"}, {Limit: 201}, {Limit: -1},
		{Text: "a"}, {Text: strings.Repeat("a", 201)}, {Cursor: "not-a-cursor"}, {Tags: []string{"=x"}}, {Tags: []string{"team="}},
	} {
		if err := query.Valid(); !errors.Is(err, estate.ErrInvalidQuery) {
			t.Errorf("%+v = %v; want refused", query, err)
		}
	}
	if err := (estate.ResourcesQuery{Limit: estate.MaxResourcesExport, Export: true}).Valid(); err != nil {
		t.Errorf("export of %d rows = %v", estate.MaxResourcesExport, err)
	}
}

// Topology counts a resource's open issues, names its top issue and marks
// the counts capped past the read limit from the same tally the list
// reads, so the two pages agree.
func TestTopologyAndListCountIssuesAlike(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	seedListIssues(t, fixture.provider, listProd, listWeb, issues.SeverityCritical, issues.SeverityHigh, issues.SeverityHigh)
	ctx := context.Background()
	focus := func(ref string) estate.TopologyNode {
		t.Helper()
		view, err := fixture.service.Topology(ctx, estate.TopologyQuery{Level: estate.LevelFocus, Ref: ref})
		if err != nil {
			t.Fatal(err)
		}
		for _, node := range view.Nodes {
			if node.ID == ref {
				return node
			}
		}
		t.Fatalf("focus on %s has no node for it", ref)
		return estate.TopologyNode{}
	}
	web := focus(listWeb)
	if web.OpenIssues == nil || *web.OpenIssues != 3 || web.OpenIssuesCapped || web.TopIssue == nil {
		t.Fatalf("web node = open %v capped %v top %+v; want 3, not capped, a top issue", web.OpenIssues, web.OpenIssuesCapped, web.TopIssue)
	}
	list := fixture.list(t, ctx, estate.ResourcesQuery{Limit: 1})
	if list.Items[0].ARN != listWeb || list.Items[0].Issues.Count != *web.OpenIssues {
		t.Fatalf("list row = %+v; want the same 3 issues as the topology", list.Items[0])
	}

	severities := make([]issues.Severity, 2001)
	for index := range severities {
		severities[index] = issues.SeverityLow
	}
	seedListIssues(t, fixture.provider, listProd, listFunction, severities...)
	if function := focus(listFunction); function.OpenIssues == nil || !function.OpenIssuesCapped {
		t.Fatalf("function node = open %v capped %v; want capped past the read limit", function.OpenIssues, function.OpenIssuesCapped)
	}
}

// The total before the type, VPC, tag and search filters counts the
// caller's accounts in the account and Region filters only.
func TestResourcesTotalAllIgnoresTheNarrowingFilters(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	narrowed := fixture.list(t, context.Background(), estate.ResourcesQuery{Types: []string{"instance"}, VPCs: []string{"vpc-01"},
		Tags: []string{"team=payments"}, Text: "web"})
	if narrowed.Total != 1 || narrowed.TotalAll != 7 || !narrowed.TotalAllCapped {
		t.Errorf("narrowed = total %d all %d capped %v; want 1 of 7, capped by the audit account", narrowed.Total, narrowed.TotalAll, narrowed.TotalAllCapped)
	}
	byAccount := fixture.list(t, context.Background(), estate.ResourcesQuery{Accounts: []string{listProd}, Types: []string{"function"}})
	if byAccount.Total != 1 || byAccount.TotalAll != 5 {
		t.Errorf("prod functions = total %d all %d; want 1 of 5", byAccount.Total, byAccount.TotalAll)
	}
	byRegion := fixture.list(t, context.Background(), estate.ResourcesQuery{Regions: []string{listCentral}, Text: "nothing-matches"})
	if byRegion.Total != 0 || byRegion.TotalAll != 1 {
		t.Errorf("central search = total %d all %d; want 0 of 1", byRegion.Total, byRegion.TotalAll)
	}
	scoped := fixture.list(t, scopedTo(listData), estate.ResourcesQuery{Types: []string{"bucket"}})
	if scoped.Total != 1 || scoped.TotalAll != 2 {
		t.Errorf("data-only caller = total %d all %d; want 1 of 2", scoped.Total, scoped.TotalAll)
	}
	if empty := fixture.list(t, scopedTo([]string{}...), estate.ResourcesQuery{}); empty.TotalAll != 0 || empty.TotalAllCapped {
		t.Errorf("empty scope = all %d capped %v; want 0, exact", empty.TotalAll, empty.TotalAllCapped)
	}
}

// A tag key search finds keys past the listed cap, counts every key that
// matches, and searches keys only, never values.
func TestResourcesTagKeySearchFindsKeysPastTheCap(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	tags := map[string]string{"zz-billing-owner": listSecret}
	for index := range estate.MaxFacetValues + 40 {
		tags[fmt.Sprintf("key-%03d", index)] = "v"
	}
	resource := model.Resource{ARN: listARN(listProd, listWest, "lambda", "function:many-tags"), Service: "lambda", Type: "function",
		Account: listProd, Region: listWest, Name: "many-tags", Tags: tags}
	if _, err := fixture.store.Commit(model.Unit{Account: listProd, Region: listWest, Service: "lambda"}, snapshot.Candidate{Resources: []model.Resource{resource}}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	every := fixture.list(t, ctx, estate.ResourcesQuery{})
	if every.Facets.TagKeysTotal <= estate.MaxFacetValues || every.Facets.TagKeysMatching != every.Facets.TagKeysTotal ||
		len(every.Facets.TagKeys) != estate.MaxFacetValues {
		t.Fatalf("unsearched keys = %d listed, %d matching of %d", len(every.Facets.TagKeys), every.Facets.TagKeysMatching, every.Facets.TagKeysTotal)
	}
	found := fixture.list(t, ctx, estate.ResourcesQuery{TagKeyText: "BILLING"})
	if len(found.Facets.TagKeys) != 1 || found.Facets.TagKeys[0].Key != "zz-billing-owner" || found.Facets.TagKeysMatching != 1 ||
		found.Facets.TagKeysTotal != every.Facets.TagKeysTotal {
		t.Fatalf("key search = %+v, %d matching of %d", found.Facets.TagKeys, found.Facets.TagKeysMatching, found.Facets.TagKeysTotal)
	}
	if byValue := fixture.list(t, ctx, estate.ResourcesQuery{TagKeyText: "s3cr3t"}); byValue.Facets.TagKeysMatching != 0 || len(byValue.Facets.TagKeys) != 0 {
		t.Errorf("key search by a hidden value found %+v", byValue.Facets.TagKeys)
	}
	data, _ := json.Marshal(found)
	if strings.Contains(string(data), listSecret) {
		t.Errorf("a key search shows a hidden value: %s", data)
	}
	for _, text := range []string{"", strings.Repeat("k", 101)} {
		query := estate.ResourcesQuery{TagKeyText: text}
		if err := query.Valid(); text != "" && !errors.Is(err, estate.ErrInvalidQuery) {
			t.Errorf("key search of %d characters = %v; want refused", len(text), err)
		}
	}
}

// The issue chip of a resource counts the same issues the issue list
// shows for its exact owner: its own, an EKS insight on it, never those
// of a resource whose ARN only starts with it.
func TestResourcesIssueChipMatchesTheOwnerList(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	seedListIssues(t, fixture.provider, listProd, listFunction, issues.SeverityHigh)
	seedListIssues(t, fixture.provider, listProd, listFunction+"/insight/0a0a0a0a-0000-4000-8000-0000000000b1", issues.SeverityMedium)
	seedListIssues(t, fixture.provider, listProd, listFunction+"-v2", issues.SeverityCritical, issues.SeverityLow)
	actions, err := issues.NewActions(fixture.provider, tenancy.DefaultOrgScope(), func() time.Time { return listNow })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	page, err := actions.Page(ctx, issues.Filter{Account: listProd, Owner: listFunction}, issues.CoverageRead{}, issues.Paging{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	list := fixture.list(t, ctx, estate.ResourcesQuery{Types: []string{"function"}})
	if len(list.Items) != 1 || list.Items[0].Issues == nil {
		t.Fatalf("function rows = %+v", list.Items)
	}
	chip := list.Items[0].Issues
	if page.Total != 2 || chip.Count != page.Total || chip.Top != issues.SeverityHigh {
		t.Errorf("chip = %+v; owner list total %d; want both 2, high on top", chip, page.Total)
	}
}

func facetOf(values []estate.FacetValue, value string) (estate.FacetValue, bool) {
	for _, facet := range values {
		if facet.Value == value {
			return facet, true
		}
	}
	return estate.FacetValue{}, false
}

// Every value a request filters on is listed in its group with its label
// and marked selected: past the listed cap, and with no row now (0 when
// read, null when its account is not read). An account outside the
// caller's scope is never listed.
func TestResourcesFacetsListEverySelectedValue(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	var many []model.Resource
	for index := range estate.MaxFacetValues + 5 {
		many = append(many, model.Resource{ARN: listARN(listProd, listWest, "lambda", fmt.Sprintf("function:fn-%03d", index)), Service: "lambda",
			Type: fmt.Sprintf("kind-%03d", index), Account: listProd, Region: listWest, Name: fmt.Sprintf("fn-%03d", index),
			Tags: map[string]string{"team": fmt.Sprintf("t-%03d", index)}})
	}
	if _, err := fixture.store.Commit(model.Unit{Account: listProd, Region: listWest, Service: "lambda"}, snapshot.Candidate{Resources: many}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	everything := fixture.list(t, ctx, estate.ResourcesQuery{TagKeyValues: []string{"team"}})
	last := fmt.Sprintf("kind-%03d", estate.MaxFacetValues+4)
	if _, listed := facetOf(everything.Facets.Type, last); listed || everything.Facets.More["type"] == 0 {
		t.Fatalf("the fixture does not put %s past the cap: more %v", last, everything.Facets.More)
	}
	list := fixture.list(t, ctx, estate.ResourcesQuery{Types: []string{last, "db-instance"}, Accounts: []string{listProd, listAudit},
		Regions: []string{"us-east-1"}, VPCs: []string{"vpc-gone"}, Tags: []string{"team=nobody"}, TagKeyValues: []string{"team"}})
	for _, c := range []struct {
		group  string
		values []estate.FacetValue
		value  string
		label  string
		count  *int
	}{
		{"type past the cap", list.Facets.Type, last, "Kind " + last[len("kind-"):], new(int)},
		{"type with no rows", list.Facets.Type, "db-instance", "RDS instance", new(int)},
		{"account not read", list.Facets.Account, listAudit, "audit", nil},
		{"region with no rows", list.Facets.Region, "us-east-1", "us-east-1", new(int)},
		{"vpc with no rows", list.Facets.VPC, "vpc-gone", "vpc-gone", new(int)},
		{"tag value with no rows", list.Facets.TagValues["team"], "nobody", "nobody", new(int)},
	} {
		facet, ok := facetOf(c.values, c.value)
		switch {
		case !ok:
			t.Errorf("%s: %s not listed", c.group, c.value)
		case !facet.Selected || facet.Label != c.label:
			t.Errorf("%s: %+v; want selected with label %q", c.group, facet, c.label)
		case c.count == nil && facet.Count != nil:
			t.Errorf("%s: count %d; want null", c.group, *facet.Count)
		case c.count != nil && (facet.Count == nil || *facet.Count != 0):
			t.Errorf("%s: count %v; want 0", c.group, facet.Count)
		}
	}
	past := fixture.list(t, ctx, estate.ResourcesQuery{Types: []string{last}})
	if facet, ok := facetOf(past.Facets.Type, last); !ok || !facet.Selected || facet.Count == nil || *facet.Count != 1 ||
		len(past.Facets.Type) != estate.MaxFacetValues+1 || past.Facets.More["type"] != everything.Facets.More["type"]-1 {
		t.Errorf("ticked type past the cap = %+v listed %v, %d values, more %d; want it listed with its count after the first %d",
			facet, ok, len(past.Facets.Type), past.Facets.More["type"], estate.MaxFacetValues)
	}
	if facet, _ := facetOf(list.Facets.Type, "instance"); facet.Selected {
		t.Errorf("an unticked type is marked selected: %+v", facet)
	}

	scoped := fixture.list(t, scopedTo(listData), estate.ResourcesQuery{Accounts: []string{listProd}})
	data, _ := json.Marshal(scoped)
	if strings.Contains(string(data), listProd) {
		t.Errorf("a ticked account outside the scope is listed: %s", data)
	}
}

// A capped or denied enrichment call leaves every resource listed: the
// counts are exact, not lower bounds, though the account reads partial. A
// cap on a call that lists resources, or a source missed whole, caps them. A Region where nothing was read yet has a
// null count, even while the account's global reads are done.
func TestResourceTotalsCappedOnlyByMissingInventory(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope())
	account, optIn := "444400000001", "af-south-1"
	function := listARN(account, listWest, "lambda", "function:fn")
	if _, err := store.Commit(model.Unit{Account: account, Region: listWest, Service: "lambda"}, snapshot.Candidate{
		Resources:  []model.Resource{{ARN: function, Service: "lambda", Type: "function", Account: account, Region: listWest, Name: "fn"}},
		DetailGaps: []model.Gap{{Account: account, Region: listWest, Service: "lambda", Reason: model.GapCapped, Operation: "GetQueueAttributes", Seen: 1, Total: 3}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Commit(model.Unit{Account: account, Region: model.GlobalRegion, Service: "iam"}, snapshot.Candidate{}); err != nil {
		t.Fatal(err)
	}
	regions := []string{listWest}
	scope := func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		return []snapshot.ScopeAccount{{Account: account, Name: "big", Regions: regions}}, true, nil
	}
	service := estate.New(store, tenancy.DefaultOrgScope(), scope)
	ctx := context.Background()
	check := func(name string, wantCapped bool) {
		t.Helper()
		overview, err := service.Overview(ctx, estate.Scope{})
		if err != nil {
			t.Fatal(err)
		}
		list := fixtureList(t, service, estate.ResourcesQuery{})
		for _, query := range []estate.TopologyQuery{{Level: estate.LevelAccounts}, {Level: estate.LevelGroups, Account: account}} {
			view, err := service.Topology(ctx, query)
			if err != nil {
				t.Fatal(err)
			}
			for _, node := range view.Nodes {
				if (node.Kind == estate.NodeKindGroup || node.Kind == estate.NodeKindAccount && node.Read != "") && node.ResourcesCapped != wantCapped {
					t.Errorf("%s: topology %s node %s resources capped %v; want %v", name, query.Level, node.ID, node.ResourcesCapped, wantCapped)
				}
			}
		}
		if overview.Summary.Resources == nil || overview.Summary.ResourcesCapped != wantCapped || overview.Accounts[0].ResourcesCapped != wantCapped ||
			list.TotalCapped != wantCapped || list.TotalAllCapped != wantCapped {
			t.Errorf("%s: overview capped %v, account row capped %v, list capped %v/%v; want %v (account read %s)", name,
				overview.Summary.ResourcesCapped, overview.Accounts[0].ResourcesCapped, list.TotalCapped, list.TotalAllCapped, wantCapped,
				overview.Accounts[0].Read)
		}
	}
	check("a capped enrichment call", false)

	zones := model.Unit{Account: account, Region: model.GlobalRegion, Service: "route53"}
	if _, err := store.Commit(zones, snapshot.Candidate{DetailGaps: []model.Gap{{Account: account, Region: model.GlobalRegion, Service: "route53",
		Reason: model.GapCapped, Operation: "ListResourceRecordSets", Seen: 3000}}}); err != nil {
		t.Fatal(err)
	}
	check("a record page cap", true)
	if _, err := store.Commit(zones, snapshot.Candidate{}); err != nil {
		t.Fatal(err)
	}
	check("the records read in full again", false)

	regions = []string{listWest, optIn}
	if err := store.RecordFailure(model.Unit{Account: account, Region: optIn, Service: "lambda"}, "UnrecognizedClientException"); err != nil {
		t.Fatal(err)
	}
	list := fixtureList(t, service, estate.ResourcesQuery{Regions: []string{optIn}})
	if facet, ok := facetOf(list.Facets.Region, optIn); !ok || facet.Count != nil {
		t.Errorf("%s with nothing read = %+v listed %v; want a null count", optIn, facet, ok)
	}
	check("a Region whose read failed", true)
}

// An account read the way a real one reads: every source that lists
// resources read, while three sources that list none did not: AWS Health
// (not on the support plan), the IAM credential report (optional data
// off) and function URL settings (ListFunctionUrlConfigs denied). Its
// counts are exact on Resources and Overview, issues included, and the
// list has no partial warning to give. A source that lists resources
// denied whole still caps them.
func TestResourceTotalsExactWhenOnlyNonListingSourcesAreNotRead(t *testing.T) {
	memory := storage.NewMemory()
	store := snapshot.New(memory, tenancy.DefaultOrgScope())
	account := "444400000002"
	commit := func(unit model.Unit, candidate snapshot.Candidate) {
		t.Helper()
		if _, err := store.Commit(unit, candidate); err != nil {
			t.Fatal(err)
		}
	}
	function := listARN(account, listWest, "lambda", "function:fn")
	commit(model.Unit{Account: account, Region: listWest, Service: "lambda"}, snapshot.Candidate{
		Resources: []model.Resource{{ARN: function, Service: "lambda", Type: "function", Account: account, Region: listWest, Name: "fn"}}})
	role := "arn:aws:iam::" + account + ":role/app"
	commit(model.Unit{Account: account, Region: model.GlobalRegion, Service: "iam"}, snapshot.Candidate{
		Resources: []model.Resource{{ARN: role, Service: "iam", Type: "role", Account: account, Region: model.GlobalRegion, Name: "app"}}})
	if err := store.RecordFailure(model.Unit{Account: account, Region: model.GlobalRegion, Service: "aws-health"}, "not_on_plan"); err != nil {
		t.Fatal(err)
	}
	commit(model.Unit{Account: account, Region: model.GlobalRegion, Service: "credential-report"}, snapshot.Candidate{
		DetailGaps: []model.Gap{{Account: account, Region: model.GlobalRegion, Service: "credential-report", Reason: model.GapOptionalOff,
			Operation: "GenerateCredentialReport"}}})
	commit(model.Unit{Account: account, Region: listWest, Service: "lambda-urls"}, snapshot.Candidate{
		DetailGaps: []model.Gap{{Account: account, Region: listWest, Service: "lambda-urls", Reason: model.GapDenied,
			Operation: "ListFunctionUrlConfigs", Seen: 0, Total: 1}}})
	scope := func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		return []snapshot.ScopeAccount{{Account: account, Name: "mobile-dev", Regions: []string{listWest}}}, true, nil
	}
	actions, err := issues.NewActions(memory, tenancy.DefaultOrgScope(), func() time.Time { return listNow })
	if err != nil {
		t.Fatal(err)
	}
	service := estate.New(store, tenancy.DefaultOrgScope(), scope, estate.WithIssues(actions))
	check := func(name string, wantCapped bool) {
		t.Helper()
		overview, err := service.Overview(context.Background(), estate.Scope{})
		if err != nil {
			t.Fatal(err)
		}
		list := fixtureList(t, service, estate.ResourcesQuery{})
		summary := overview.Summary
		if summary.Resources == nil || summary.ActNow == nil || summary.WorthALook == nil {
			t.Fatalf("%s: overview figures not read: %+v", name, summary)
		}
		if summary.ResourcesCapped != wantCapped || overview.Accounts[0].ResourcesCapped != wantCapped ||
			summary.ActNowCapped != wantCapped || summary.WorthALookCapped != wantCapped ||
			list.TotalCapped != wantCapped || list.TotalAllCapped != wantCapped {
			t.Errorf("%s: overview resources %v, account row %v, act now %v, worth a look %v, list %v/%v; want all %v (account read %s)",
				name, summary.ResourcesCapped, overview.Accounts[0].ResourcesCapped, summary.ActNowCapped, summary.WorthALookCapped,
				list.TotalCapped, list.TotalAllCapped, wantCapped, overview.Accounts[0].Read)
		}
		if !wantCapped && list.Total != 2 {
			t.Errorf("%s: total %d; want the function and the role", name, list.Total)
		}
		// The account's own issue counts, on its Overview row and its
		// Topology card, are capped by the same rule as the summary.
		row := overview.Accounts[0]
		if row.OpenIssues == nil || row.OpenIssuesCapped != wantCapped {
			t.Errorf("%s: account row open issues %v capped %v; want read, capped %v", name, row.OpenIssues, row.OpenIssuesCapped, wantCapped)
		}
		topology, err := service.Topology(context.Background(), estate.TopologyQuery{Level: estate.LevelAccounts})
		if err != nil {
			t.Fatal(err)
		}
		cards := 0
		for _, node := range topology.Nodes {
			if node.Kind != estate.NodeKindAccount || node.Account != account {
				continue
			}
			cards++
			if node.OpenIssues == nil || node.ActNow == nil || node.WorthALook == nil {
				t.Fatalf("%s: account card issues not read: %+v", name, node)
			}
			if node.OpenIssuesCapped != wantCapped || node.ActNowCapped != wantCapped || node.WorthALookCapped != wantCapped {
				t.Errorf("%s: account card open %v, act now %v, worth a look %v; want all %v",
					name, node.OpenIssuesCapped, node.ActNowCapped, node.WorthALookCapped, wantCapped)
			}
		}
		if cards != 1 {
			t.Errorf("%s: %d account cards for %s; want 1", name, cards, account)
		}
	}
	check("only sources that list no resources not read", false)

	commit(model.Unit{Account: account, Region: listWest, Service: "lambda"}, snapshot.Candidate{
		DetailGaps: []model.Gap{{Account: account, Region: listWest, Service: "lambda", Reason: model.GapDenied}}})
	check("the function list denied", true)
}

func fixtureList(t *testing.T, service *estate.Service, query estate.ResourcesQuery) estate.ResourceList {
	t.Helper()
	list, err := service.Resources(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// The Region facet lists a Region only when the filters keep a resource
// in it: a Region read with nothing in it is left out, and does not count
// in the "more" figure either. A Region not read yet stays listed with an
// unknown count, and a ticked Region with nothing in it stays listed so it
// can be unticked.
func TestResourcesRegionFacetLeavesOutRegionsWithNoResources(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope())
	account, optIn := "444400000003", "af-south-1"
	commit := func(region string, resources ...model.Resource) {
		t.Helper()
		if _, err := store.Commit(model.Unit{Account: account, Region: region, Service: "lambda"}, snapshot.Candidate{Resources: resources}); err != nil {
			t.Fatal(err)
		}
	}
	commit(listWest, model.Resource{ARN: listARN(account, listWest, "lambda", "function:fn"), Service: "lambda", Type: "function",
		Account: account, Region: listWest, Name: "fn"})
	regions := []string{listWest, listCentral, optIn}
	commit(listCentral)
	// More empty Regions than one group lists, so a zero row counted in
	// the "more" figure would show.
	for index := range estate.MaxFacetValues + 10 {
		region := fmt.Sprintf("q%c-empty-%d", rune('a'+index/10), index%10)
		regions = append(regions, region)
		commit(region)
	}
	if err := store.RecordFailure(model.Unit{Account: account, Region: optIn, Service: "lambda"}, "UnrecognizedClientException"); err != nil {
		t.Fatal(err)
	}
	scope := func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		return []snapshot.ScopeAccount{{Account: account, Name: "big", Regions: regions}}, true, nil
	}
	service := estate.New(store, tenancy.DefaultOrgScope(), scope)

	list := fixtureList(t, service, estate.ResourcesQuery{})
	states := map[string]string{}
	for _, state := range list.Coverage.Regions {
		states[state.Region] = state.Read
	}
	if states[listCentral] != estate.ReadFull || states[optIn] != estate.ReadNone {
		t.Fatalf("fixture: %s read %q, %s read %q; want read in full and not read", listCentral, states[listCentral], optIn, states[optIn])
	}
	if len(list.Facets.Region) != 2 || list.Facets.More["region"] != 0 {
		t.Errorf("Region facet = %+v more %d; want only %s and %s, nothing more", list.Facets.Region, list.Facets.More["region"], listWest, optIn)
	}
	if got := facetCount(t, list.Facets.Region, listWest); got == nil || *got != 1 {
		t.Errorf("%s = %v; want 1", listWest, got)
	}
	if facet, ok := facetOf(list.Facets.Region, optIn); !ok || facet.Count != nil {
		t.Errorf("%s not read = %+v listed %v; want listed with a null count", optIn, facet, ok)
	}
	if facet, ok := facetOf(list.Facets.Region, listCentral); ok {
		t.Errorf("%s with no resources is listed: %+v", listCentral, facet)
	}
	if !slices.Equal(list.Regions, []string{listWest}) {
		t.Errorf("regions = %v; want only %s, the one holding resources", list.Regions, listWest)
	}

	ticked := fixtureList(t, service, estate.ResourcesQuery{Regions: []string{listCentral}})
	if facet, ok := facetOf(ticked.Facets.Region, listCentral); !ok || !facet.Selected || facet.Count == nil || *facet.Count != 0 {
		t.Errorf("ticked %s = %+v listed %v; want listed, selected, count 0", listCentral, facet, ok)
	}
	if !slices.Equal(ticked.Regions, []string{listCentral, listWest}) {
		t.Errorf("regions with %s ticked = %v; want it echoed beside %s", listCentral, ticked.Regions, listWest)
	}
}

// The regions list holds every Region with a resource in the caller's
// accounts whatever the filters, so the Region picker does not shrink
// while the list is filtered, and the Regions the query selects; an
// account outside the caller's scope adds none. The facet, which counts under the filters, drops a Region the
// account filter empties.
func TestResourcesRegionsIgnoreFiltersButKeepTheCallerScope(t *testing.T) {
	fixture := newListFixture(t, storage.NewMemory())
	every := []string{listCentral, listWest, model.GlobalRegion}
	slices.Sort(every)
	filtered := fixture.list(t, context.Background(), estate.ResourcesQuery{Accounts: []string{listData}, Regions: []string{listWest},
		Types: []string{"bucket"}, VPCs: []string{estate.VPCNone}, Tags: []string{"team"}, Text: "nothing-matches"})
	if filtered.Total != 0 {
		t.Fatalf("fixture: filtered total %d; want 0", filtered.Total)
	}
	if !slices.Equal(filtered.Regions, every) {
		t.Errorf("filtered regions = %v; want %v", filtered.Regions, every)
	}
	if !slices.Equal(fixture.list(t, context.Background(), estate.ResourcesQuery{}).Regions, every) {
		t.Errorf("unfiltered regions differ from %v", every)
	}

	byAccount := fixture.list(t, context.Background(), estate.ResourcesQuery{Accounts: []string{listData}})
	if facet, ok := facetOf(byAccount.Facets.Region, listWest); ok {
		t.Errorf("Region facet with only the data account ticked lists %s, which it holds nothing in: %+v", listWest, facet)
	}

	want := []string{listCentral, model.GlobalRegion}
	slices.Sort(want)
	if got := fixture.list(t, scopedTo(listData), estate.ResourcesQuery{Accounts: []string{listProd}}).Regions; !slices.Equal(got, want) {
		t.Errorf("data-only caller regions = %v; want %v, never the prod account's", got, want)
	}
	empty := fixture.list(t, scopedTo([]string{}...), estate.ResourcesQuery{})
	if empty.Regions == nil || len(empty.Regions) != 0 {
		t.Errorf("caller with no accounts regions = %#v; want an empty list, never null", empty.Regions)
	}
}

// Overview and Topology offer, as Region choices, the named Regions
// holding a resource in the caller's accounts: a Region read with nothing
// in it is left out, the global bucket is left out (both pages refuse it
// as a Region), the page's own account and Region filters never shrink
// the list, a selected Region is echoed, and an account outside the
// caller's scope adds none. The Coverage page's list of Regions with
// resources leaves the global bucket out too; the resource list, which
// filters by it, keeps it.
func TestOverviewAndTopologyRegionChoicesHoldResources(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope())
	own, other, south := "444400000004", "444400000005", "ap-south-1"
	commit := func(account, region string, resources ...model.Resource) {
		t.Helper()
		if _, err := store.Commit(model.Unit{Account: account, Region: region, Service: "lambda"}, snapshot.Candidate{Resources: resources}); err != nil {
			t.Fatal(err)
		}
	}
	function := func(account, region string) model.Resource {
		return model.Resource{ARN: listARN(account, region, "lambda", "function:fn"), Service: "lambda", Type: "function",
			Account: account, Region: region, Name: "fn"}
	}
	commit(own, listWest, function(own, listWest))
	commit(own, listCentral)
	commit(other, south, function(other, south))
	if _, err := store.Commit(model.Unit{Account: own, Region: model.GlobalRegion, Service: "iam"}, snapshot.Candidate{Resources: []model.Resource{{
		ARN: "arn:aws:iam::" + own + ":role/deploy", Service: "iam", Type: "role", Account: own, Region: model.GlobalRegion, Name: "deploy"}}}); err != nil {
		t.Fatal(err)
	}
	scope := func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		return []snapshot.ScopeAccount{{Account: own, Name: "own", Regions: []string{listWest, listCentral}},
			{Account: other, Name: "other", Regions: []string{south}}}, true, nil
	}
	service := estate.New(store, tenancy.DefaultOrgScope(), scope)
	both := []string{south, listWest}
	if list := fixtureList(t, service, estate.ResourcesQuery{}); !slices.Contains(list.Regions, model.GlobalRegion) {
		t.Fatalf("resource list regions = %v; want the global bucket, which holds an IAM role", list.Regions)
	}
	if got, err := service.RegionsWithResources(context.Background()); err != nil || !slices.Equal(got, both) {
		t.Errorf("coverage Regions with resources = %v, %v; want %v, never the global bucket", got, err, both)
	}
	for _, c := range []struct {
		name  string
		ctx   context.Context
		scope estate.Scope
		want  []string
	}{
		{"every account", context.Background(), estate.Scope{}, both},
		{"one account named", context.Background(), estate.Scope{Accounts: []string{own}}, both},
		{"an empty Region selected", context.Background(), estate.Scope{Region: listCentral}, []string{south, listCentral, listWest}},
		{"a caller limited to one account", scopedTo(own), estate.Scope{}, []string{listWest}},
	} {
		overview, err := service.Overview(c.ctx, c.scope)
		if err != nil {
			t.Fatalf("%s: overview: %v", c.name, err)
		}
		if !slices.Equal(overview.Regions, c.want) {
			t.Errorf("%s: overview regions = %v; want %v", c.name, overview.Regions, c.want)
		}
		view, err := service.Topology(c.ctx, estate.TopologyQuery{Accounts: c.scope.Accounts, Region: c.scope.Region})
		if err != nil {
			t.Fatalf("%s: topology: %v", c.name, err)
		}
		if !slices.Equal(view.Regions, c.want) {
			t.Errorf("%s: topology regions = %v; want %v", c.name, view.Regions, c.want)
		}
		for _, region := range overview.Regions {
			if _, err := service.Overview(c.ctx, estate.Scope{Region: region}); err != nil {
				t.Errorf("%s: overview of offered Region %q: %v", c.name, region, err)
			}
			if _, err := service.Topology(c.ctx, estate.TopologyQuery{Region: region}); err != nil {
				t.Errorf("%s: topology of offered Region %q: %v", c.name, region, err)
			}
		}
	}
}
