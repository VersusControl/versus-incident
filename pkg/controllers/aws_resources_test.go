package controllers

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"

	"github.com/VersusControl/versus-incident/pkg/aws/estate"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

const (
	resourcesProd   = "111100000001"
	resourcesData   = "111100000002"
	resourcesRegion = "eu-west-1"
	resourcesSecret = "cc-hidden-4471"
	resourcesFormal = "=HYPERLINK(\"http://evil.example\")"
)

// resourcesApp serves the resource list over two read accounts. scope,
// when not nil, is the caller's account scope; allow is the live
// tag-value allowlist.
func resourcesApp(t *testing.T, allow []string, scope []string, extra ...model.Resource) *fiber.App {
	t.Helper()
	provider := storage.NewMemory()
	store := snapshot.New(provider, tenancy.DefaultOrgScope(), snapshot.WithTagAllowlist(func() []string { return allow }))
	for _, account := range []string{resourcesProd, resourcesData} {
		resources := []model.Resource{{ARN: "arn:aws:ec2:" + resourcesRegion + ":" + account + ":instance/i-0" + account, Service: "ec2", Type: "instance",
			Account: account, Region: resourcesRegion, Name: "web-" + account,
			Tags: map[string]string{model.NameTagKey: "web-" + account, "team": "payments", "cost-centre": resourcesSecret}}}
		if account == resourcesProd {
			resources = append(resources, model.Resource{ARN: "arn:aws:lambda:" + resourcesRegion + ":" + account + ":function:formula", Service: "lambda",
				Type: "function", Account: account, Region: resourcesRegion, Name: resourcesFormal})
			resources = append(resources, extra...)
		}
		if _, err := store.Commit(model.Unit{Account: account, Region: resourcesRegion, Service: "ec2"}, snapshot.Candidate{Resources: resources}); err != nil {
			t.Fatal(err)
		}
	}
	service := estate.New(store, tenancy.DefaultOrgScope(), func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		return []snapshot.ScopeAccount{{Account: resourcesProd, Name: "prod", Regions: []string{resourcesRegion}},
			{Account: resourcesData, Name: "data", Regions: []string{resourcesRegion}}}, true, nil
	})
	app := fiber.New(fiber.Config{Immutable: true})
	app.Use(middleware.OrgInjector())
	app.Use(func(ctx *fiber.Ctx) error {
		middleware.MarkAuthorized(ctx)
		middleware.SetRequestActor(ctx, "alice@example.com")
		middleware.SetRequestPermission(ctx, string(core.PermissionInfrastructureView), true)
		if scope != nil {
			middleware.SetRequestAccountScope(ctx, scope)
		}
		return ctx.Next()
	})
	NewAWSEstateController(service).Register(app.Group("/api"))
	return app
}

func getResources(t *testing.T, app *fiber.App, query url.Values) (int, string) {
	t.Helper()
	response, err := app.Test(httptest.NewRequest(http.MethodGet, "/api/admin/aws/resources?"+query.Encode(), nil), -1)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(body)
}

// The route reads repeatable filters, answers one page with its facets and
// refuses values it does not know without echoing them.
func TestAWSResourcesRouteReadsFiltersAndRefusesUnknownValues(t *testing.T) {
	app := resourcesApp(t, []string{model.NameTagKey, "team"}, nil)
	status, body := getResources(t, app, url.Values{"account": {resourcesProd + "," + resourcesData}, "type": {"instance"}, "tag": {"team=payments"},
		"tag_key_values": {"team"}, "sort": {"name"}, "limit": {"1"}})
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	var list estate.ResourceList
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	if !list.Enabled || list.Total != 2 || len(list.Items) != 1 || list.NextCursor == nil || len(list.Facets.TagValues["team"]) != 1 {
		t.Fatalf("list = %s", body)
	}
	status, body = getResources(t, app, url.Values{"type": {"function"}, "tag_key_q": {"TEA"}})
	if err := json.Unmarshal([]byte(body), &list); err != nil || status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	if list.Total != 1 || list.TotalAll != 3 || list.Facets.TagKeysMatching != 0 || list.Facets.TagKeysTotal != 0 {
		t.Fatalf("function list = %s; want 1 of 3 and no tag keys on the function", body)
	}
	_, body = getResources(t, app, url.Values{"tag_key_q": {"TEA"}})
	if err := json.Unmarshal([]byte(body), &list); err != nil || list.Facets.TagKeysMatching != 1 || list.Facets.TagKeys[0].Key != "team" {
		t.Fatalf("tag key search = %s; want team alone", body)
	}
	for _, query := range []url.Values{{"tag_key_q": {strings.Repeat("k", 101)}}, {"limit": {"0"}}, {"limit": {"201"}}, {"sort": {"size"}}, {"account": {"12345"}}, {"q": {"x"}},
		{"cursor": {"<script>"}}, {"format": {"xml"}}, {"region": {"mars-1"}}} {
		status, body := getResources(t, app, query)
		if status != http.StatusBadRequest || !strings.Contains(body, `"code":"invalid_query"`) || strings.Contains(body, "script") ||
			strings.Contains(body, "mars") {
			t.Errorf("%v = %d %s; want 400 invalid_query, no echo", query, status, body)
		}
	}
}

// A value filter on a tag key off the allowlist is refused; no hidden
// value reaches the JSON or the CSV, and the CSV escapes formulas.
func TestAWSResourcesRouteHidesValuesOffTheAllowlist(t *testing.T) {
	app := resourcesApp(t, []string{"team"}, nil)
	status, body := getResources(t, app, url.Values{"tag": {"cost-centre=" + resourcesSecret}})
	if status != http.StatusBadRequest || strings.Contains(body, resourcesSecret) {
		t.Fatalf("hidden value filter = %d %s; want 400 without the value", status, body)
	}
	status, body = getResources(t, app, url.Values{"tag_key_values": {"cost-centre", model.NameTagKey}, "limit": {"200"}})
	if status != http.StatusOK || strings.Contains(body, resourcesSecret) || strings.Contains(body, "web-"+resourcesProd) {
		t.Fatalf("list = %d %s; want no hidden tag value or name", status, body)
	}
	status, body = getResources(t, app, url.Values{"format": {"csv"}})
	if status != http.StatusOK || strings.Contains(body, resourcesSecret) || strings.Contains(body, "web-"+resourcesProd) {
		t.Fatalf("csv = %d %s; want no hidden tag value or name", status, body)
	}
	rows, err := csv.NewReader(strings.NewReader(body)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 || rows[0][0] != "name" {
		t.Fatalf("csv rows = %q; want a header and three resources", rows)
	}
	for _, row := range rows[1:] {
		if strings.HasPrefix(row[0], "=") {
			t.Errorf("csv cell %q would run as a formula", row[0])
		}
	}
}

// A caller limited to one account lists only that account, a filter on
// another keeps nothing and is not echoed, and an empty scope lists
// nothing, in JSON and CSV alike.
func TestAWSResourcesRouteFollowsTheCallerAccountScope(t *testing.T) {
	scoped := resourcesApp(t, []string{"team"}, []string{resourcesData})
	_, body := getResources(t, scoped, url.Values{})
	if strings.Contains(body, resourcesProd) || !strings.Contains(body, resourcesData) {
		t.Fatalf("scoped list = %s; want the data account only", body)
	}
	_, body = getResources(t, scoped, url.Values{"account": {resourcesProd}})
	if strings.Contains(body, resourcesProd) || !strings.Contains(body, `"total":0`) {
		t.Fatalf("filter outside the scope = %s; want nothing, not echoed", body)
	}
	_, body = getResources(t, scoped, url.Values{"format": {"csv"}})
	if strings.Contains(body, resourcesProd) {
		t.Fatalf("scoped csv = %s", body)
	}
	empty := resourcesApp(t, []string{"team"}, []string{})
	_, body = getResources(t, empty, url.Values{})
	if strings.Contains(body, resourcesProd) || strings.Contains(body, resourcesData) || !strings.Contains(body, `"total":0`) {
		t.Fatalf("empty scope = %s; want nothing", body)
	}
}

// An export past its row limit ends with a line saying how many of how
// many it holds.
func TestAWSResourcesCSVSaysWhenItHoldsOnlyTheFirstRows(t *testing.T) {
	app := fiber.New()
	app.Get("/", func(ctx *fiber.Ctx) error {
		return writeResourcesCSV(ctx, estate.ResourceList{Enabled: true, Total: 48210,
			Items: []estate.ResourceItem{{ARN: "arn:aws:s3:::a", ID: "a", TypeLabel: "S3 bucket", Account: resourcesProd, Region: "global", VPC: "none"}}})
	})
	response, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil), -1)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	reader := csv.NewReader(strings.NewReader(string(body)))
	reader.FieldsPerRecord = -1
	rows, err := reader.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if last := rows[len(rows)-1]; len(rows) != 3 || len(last) != 1 || last[0] != "first 1 of 48,210 resources" ||
		response.Header.Get(fiber.HeaderContentType) != "text/csv; charset=utf-8" {
		t.Fatalf("csv = %q, %s", rows, response.Header.Get(fiber.HeaderContentType))
	}
}

// Tag filters and facet keys are read exactly as sent: a value with a
// trailing space matches, a key holding "=" filters by presence and by
// value through tag_key and tag_value, the old tag form keeps working,
// an empty value is refused, and a value filter still needs the key on
// the allowlist.
func TestAWSResourcesRouteReadsTagFiltersExactly(t *testing.T) {
	spaced := "arn:aws:s3:::spaced"
	app := resourcesApp(t, []string{"team", "a=b"}, nil,
		model.Resource{ARN: spaced, Service: "s3", Type: "bucket", Account: resourcesProd, Region: resourcesRegion, Name: "spaced",
			Tags: map[string]string{"team": "payments ", "a=b": "c=d", "x=y": resourcesSecret}})
	items := func(query url.Values) (int, []string, estate.ResourceList) {
		t.Helper()
		status, body := getResources(t, app, query)
		var list estate.ResourceList
		if status == http.StatusOK {
			if err := json.Unmarshal([]byte(body), &list); err != nil {
				t.Fatal(err)
			}
		}
		var out []string
		for _, item := range list.Items {
			out = append(out, item.ARN)
		}
		return status, out, list
	}
	for _, c := range []struct {
		name  string
		query url.Values
	}{
		{"trailing space, old form", url.Values{"tag": {"team=payments "}}},
		{"trailing space, exact form", url.Values{"tag_value": {"team\tpayments "}}},
		{"key with =, by presence", url.Values{"tag_key": {"a=b"}}},
		{"key with =, by value", url.Values{"tag_value": {"a=b\tc=d"}}},
		{"hidden key with =, by presence", url.Values{"tag_key": {"x=y"}}},
	} {
		if status, got, _ := items(c.query); status != http.StatusOK || len(got) != 1 || got[0] != spaced {
			t.Errorf("%s: %d %v; want the spaced bucket alone", c.name, status, got)
		}
	}
	if _, got, _ := items(url.Values{"tag": {"team=payments"}}); len(got) != 2 {
		t.Errorf("value without the space = %v; want the two instances, not the spaced bucket", got)
	}
	if _, _, list := items(url.Values{"tag_key_values": {"a=b", "team"}}); len(list.Facets.TagValues["a=b"]) != 1 ||
		list.Facets.TagValues["a=b"][0].Value != "c=d" || len(list.Facets.TagValues["team"]) != 2 {
		t.Errorf("tag values = %+v; want the exact keys and values", list.Facets.TagValues)
	}
	for _, query := range []url.Values{{"tag": {""}}, {"tag_key": {""}}, {"tag_value": {"team"}}, {"tag_value": {"\tpayments"}},
		{"tag_key_values": {""}}} {
		if status, _, _ := items(query); status != http.StatusBadRequest {
			t.Errorf("%v = %d; want 400", query, status)
		}
	}
	status, body := getResources(t, app, url.Values{"tag_value": {"x=y\t" + resourcesSecret}})
	if status != http.StatusBadRequest || strings.Contains(body, resourcesSecret) {
		t.Errorf("value filter on a hidden key with = = %d %s; want 400 without the value", status, body)
	}
}

// Every text cell a spreadsheet would run as a formula is escaped in the
// export: a name, ID, account name, Region, VPC, top severity or ARN
// starting with =, +, - or @.
func TestAWSResourcesCSVEscapesFormulas(t *testing.T) {
	app := fiber.New()
	cells := []string{"=HYPERLINK(\"http://evil.example\")", "+1+1", "-2+3", "@SUM(A1)"}
	app.Get("/", func(ctx *fiber.Ctx) error {
		var list estate.ResourceList
		for _, cell := range cells {
			list.Items = append(list.Items, estate.ResourceItem{Name: cell, ID: cell, TypeLabel: cell, Account: cell, AccountName: cell, Region: cell,
				VPC: cell, ARN: cell, Issues: &estate.ResourceIssues{Top: issues.Severity(cell), Count: 1}})
		}
		list.Enabled, list.Total = true, len(list.Items)
		return writeResourcesCSV(ctx, list)
	})
	response, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil), -1)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	rows, err := csv.NewReader(response.Body).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(cells)+1 {
		t.Fatalf("rows = %q", rows)
	}
	for index, row := range rows[1:] {
		for column, cell := range row {
			if cell == "" || rows[0][column] == "issues_open" || rows[0][column] == "issues_capped" {
				continue
			}
			if cell != "'"+cells[index] {
				t.Errorf("row %d column %s = %q; want %q escaped", index, rows[0][column], cell, cells[index])
			}
		}
	}
}

// AWS allows an empty tag value: tag_value with the tab and nothing after
// it keeps the resources whose key holds "", and still needs the key on
// the allowlist.
func TestAWSResourcesRouteFiltersAnEmptyTagValue(t *testing.T) {
	empty := "arn:aws:s3:::empty-team"
	app := resourcesApp(t, []string{"team"}, nil,
		model.Resource{ARN: empty, Service: "s3", Type: "bucket", Account: resourcesProd, Region: resourcesRegion, Name: "empty-team",
			Tags: map[string]string{"team": "", "cost-centre": ""}})
	status, body := getResources(t, app, url.Values{"tag_value": {"team\t"}, "tag_key_values": {"team"}})
	var list estate.ResourceList
	if err := json.Unmarshal([]byte(body), &list); err != nil || status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	if len(list.Items) != 1 || list.Items[0].ARN != empty {
		t.Errorf("empty team value = %s; want the bucket alone", body)
	}
	found := false
	for _, value := range list.Facets.TagValues["team"] {
		found = found || value.Value == ""
	}
	if !found {
		t.Errorf("team values = %+v; want the empty value listed", list.Facets.TagValues["team"])
	}
	if status, _ := getResources(t, app, url.Values{"tag_value": {"cost-centre\t"}}); status != http.StatusBadRequest {
		t.Errorf("empty value on a hidden key = %d; want 400", status)
	}
}
