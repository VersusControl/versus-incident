package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"

	"github.com/gofiber/fiber/v2"
)

func coverageApp(t *testing.T, permissions map[string]bool, store *snapshot.Store, scope AWSCoverageScope, options ...AWSCoverageOption) *fiber.App {
	t.Helper()
	app := fiber.New(fiber.Config{Immutable: true})
	app.Use(middleware.OrgInjector())
	app.Use(func(ctx *fiber.Ctx) error {
		middleware.MarkAuthorized(ctx)
		for p, allowed := range permissions {
			middleware.SetRequestPermission(ctx, p, allowed)
		}
		return ctx.Next()
	})
	NewAWSCoverageController(store, scope, options...).Register(app.Group("/api"))
	return app
}

func TestCoverageRouteNeedsInfrastructureView(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope())
	for name, permissions := range map[string]map[string]bool{
		"no view":      {string(core.PermissionInfrastructureView): false},
		"finops only":  {string(core.PermissionFinOpsView): true},
		"none granted": {},
	} {
		app := coverageApp(t, permissions, store, nil)
		res, body := awsTestRequest(t, app, http.MethodGet, "/api/admin/aws/coverage", "")
		var refusal map[string]string
		if res.StatusCode != fiber.StatusForbidden || json.Unmarshal(body, &refusal) != nil ||
			refusal["code"] != "permission_required" || refusal["permission"] != string(core.PermissionInfrastructureView) {
			t.Fatalf("%s = %d %s", name, res.StatusCode, body)
		}
	}
}

// The route answers the summary, the three lists and the not-gap counts
// from stored unit states; it never calls AWS.
func TestCoverageRouteAnswersFromStoredStates(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope())
	accounts := []string{"123400000001", "123400000002", "123400000003", "123400000004"}
	for _, id := range accounts {
		if _, err := store.Commit(model.Unit{Account: id, Region: "eu-south-2", Service: "sqs"}, snapshot.Candidate{
			DetailGaps: []model.Gap{{Reason: model.GapDenied, Operation: "GetQueueAttributes", Seen: 7, Total: 9}}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Commit(model.Unit{Account: accounts[0], Region: "eu-south-2", Service: "elbv2"}, snapshot.Candidate{
		DetailGaps: []model.Gap{{Reason: model.GapCapped, Operation: "DescribeTargetHealth", Seen: 100, Total: 140}}}); err != nil {
		t.Fatal(err)
	}
	scope := func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		expected := make([]snapshot.ScopeAccount, 0, len(accounts))
		for _, id := range accounts {
			expected = append(expected, snapshot.ScopeAccount{Account: id, Regions: []string{"eu-south-2"}})
		}
		expected[0].NotEnabled = []string{"ap-east-1"}
		return expected, true, nil
	}
	app := coverageApp(t, map[string]bool{string(core.PermissionInfrastructureView): true}, store, scope)
	res, body := awsTestRequest(t, app, http.MethodGet, "/api/admin/aws/coverage", "")
	var answer struct {
		Enabled  bool                     `json:"enabled"`
		Summary  map[string]int           `json:"summary"`
		NotRead  []snapshot.CoverageRow   `json:"not_read"`
		Capped   []snapshot.CoverageRow   `json:"capped"`
		OffInAWS []snapshot.CoverageRow   `json:"off_in_aws"`
		NotGaps  snapshot.CoverageNotGaps `json:"not_gaps"`
	}
	if res.StatusCode != fiber.StatusOK || json.Unmarshal(body, &answer) != nil || !answer.Enabled {
		t.Fatalf("coverage = %d %s", res.StatusCode, body)
	}
	wantSummary := map[string]int{"accounts_read": 4, "accounts_total": 4, "not_read": 1, "capped": 1, "off_in_aws": 0}
	for key, want := range wantSummary {
		if got, ok := answer.Summary[key]; !ok || got != want {
			t.Fatalf("summary %s = %d (present %t), want %d: %s", key, got, ok, want, body)
		}
	}
	if len(answer.NotRead) != 1 || len(answer.NotRead[0].Accounts) != 4 || answer.NotRead[0].Seen != 28 || answer.NotRead[0].Total != 36 ||
		len(answer.NotRead[0].Fix) != 1 || answer.NotRead[0].Fix[0] != "sqs:GetQueueAttributes" {
		t.Fatalf("not read = %+v", answer.NotRead)
	}
	if len(answer.Capped) != 1 || answer.Capped[0].Seen != 100 || answer.Capped[0].Total != 140 || answer.OffInAWS == nil {
		t.Fatalf("capped = %+v, off in AWS = %#v", answer.Capped, answer.OffInAWS)
	}
	if answer.NotGaps.RegionsNotEnabled != 1 {
		t.Fatalf("not gaps = %+v", answer.NotGaps)
	}

	for _, query := range []string{"?account=12", "?region=Mars"} {
		if res, _ := awsTestRequest(t, app, http.MethodGet, "/api/admin/aws/coverage"+query, ""); res.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("%s = %d", query, res.StatusCode)
		}
	}
	off := coverageApp(t, map[string]bool{string(core.PermissionInfrastructureView): true}, store,
		func(context.Context) ([]snapshot.ScopeAccount, bool, error) { return nil, false, nil })
	if res, body := awsTestRequest(t, off, http.MethodGet, "/api/admin/aws/coverage", ""); res.StatusCode != fiber.StatusOK || string(body) != `{"enabled":false}` {
		t.Fatalf("connector off = %d %s", res.StatusCode, body)
	}
	broken := coverageApp(t, map[string]bool{string(core.PermissionInfrastructureView): true}, store,
		func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
			return nil, true, errors.New("settings down")
		})
	if res, _ := awsTestRequest(t, broken, http.MethodGet, "/api/admin/aws/coverage", ""); res.StatusCode != fiber.StatusServiceUnavailable {
		t.Fatalf("settings unreadable = %d", res.StatusCode)
	}
}

// A source that kept its last judgement answers one note and no Not read
// row; once its own read is denied, it answers a Not read row and no note.
func TestCoverageRouteAnswersKeptJudgementNotes(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope())
	const account, region = "123400000001", "eu-south-2"
	unit := model.Unit{Account: account, Region: region, Service: "rds-events"}
	judgedAt := time.Date(2026, 11, 22, 8, 0, 0, 0, time.UTC)
	fact := model.DatabaseEventFact{Kind: "failover", Class: "unplanned", At: judgedAt.Add(-time.Hour)}
	item := fact.Health(account, region, model.ARN("aws", "rds", region, account, "db:orders"), "Failed over with no planned cause")
	if _, err := store.Commit(unit, snapshot.Candidate{Health: []model.Health{
		snapshot.KeepJudgement(item, unit.Service, judgedAt, snapshot.KeptInventoryNotCurrent)}}); err != nil {
		t.Fatal(err)
	}
	app := coverageApp(t, map[string]bool{string(core.PermissionInfrastructureView): true}, store, nil)
	type answer struct {
		Summary map[string]int             `json:"summary"`
		NotRead []snapshot.CoverageRow     `json:"not_read"`
		Notes   []map[string]any           `json:"notes"`
		Raw     map[string]json.RawMessage `json:"-"`
	}
	read := func() (answer, string) {
		t.Helper()
		res, body := awsTestRequest(t, app, http.MethodGet, "/api/admin/aws/coverage", "")
		var got answer
		if res.StatusCode != fiber.StatusOK || json.Unmarshal(body, &got) != nil || json.Unmarshal(body, &got.Raw) != nil {
			t.Fatalf("coverage = %d %s", res.StatusCode, body)
		}
		return got, string(body)
	}

	got, body := read()
	want := map[string]any{"source": "rds-events", "accounts": []any{account}, "kept_from": "2026-11-22T08:00:00Z",
		"because": "inventory_not_current", "note": "Judgement kept from 2026-11-22 08:00 UTC: database inventory not current."}
	if len(got.NotRead) != 0 || got.Summary["not_read"] != 0 || len(got.Notes) != 1 || !reflect.DeepEqual(got.Notes[0], want) {
		t.Fatalf("kept judgement: not read %+v, notes %+v; want no row and the note %+v: %s", got.NotRead, got.Notes, want, body)
	}

	if err := store.RecordFailure(unit, "denied"); err != nil {
		t.Fatal(err)
	}
	got, body = read()
	if len(got.NotRead) != 1 || got.NotRead[0].Source != "rds-events" || got.NotRead[0].Reason != model.GapDenied || string(got.Raw["notes"]) != "[]" {
		t.Fatalf("denied read: not read %+v, notes %s; want one denied row and an empty note list: %s", got.NotRead, got.Raw["notes"], body)
	}
}

// The coverage answer lists the reads running slower than their normal
// cadence with their real interval, within the account and Region asked
// for: an empty list, never null, when none is.
func TestCoverageRouteListsSlowedReads(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope())
	slowed := []collect.SlowedRead{
		{Account: "123400000001", Region: "eu-west-3", IntervalSeconds: 86400, ChangesSeconds: 1200, Why: collect.SlowedQuietRegion},
		{Account: "123400000001", Service: "inventory", IntervalSeconds: 43200, Why: collect.SlowedDailyTarget},
		{Account: "123400000002", Region: "eu-west-3", IntervalSeconds: 86400, ChangesSeconds: 1200, Why: collect.SlowedQuietRegion},
	}
	view := map[string]bool{string(core.PermissionInfrastructureView): true}
	app := coverageApp(t, view, store, nil, WithSlowedReads(func(context.Context) []collect.SlowedRead { return slowed }))
	read := func(path string) []collect.SlowedRead {
		t.Helper()
		res, body := awsTestRequest(t, app, http.MethodGet, path, "")
		var answer struct {
			SlowedReads []collect.SlowedRead `json:"slowed_reads"`
		}
		if res.StatusCode != fiber.StatusOK || json.Unmarshal(body, &answer) != nil || answer.SlowedReads == nil {
			t.Fatalf("%s = %d %s", path, res.StatusCode, body)
		}
		return answer.SlowedReads
	}
	if got := read("/api/admin/aws/coverage"); !reflect.DeepEqual(got, slowed) {
		t.Fatalf("slowed reads = %+v; want %+v", got, slowed)
	}
	if got := read("/api/admin/aws/coverage?account=123400000001&region=us-east-1"); len(got) != 1 || got[0].Service != "inventory" {
		t.Fatalf("one account in another Region = %+v; want its account-wide stretch only", got)
	}
	plain := coverageApp(t, view, store, nil)
	res, body := awsTestRequest(t, plain, http.MethodGet, "/api/admin/aws/coverage", "")
	if res.StatusCode != fiber.StatusOK || !json.Valid(body) || !containsJSON(body, `"slowed_reads":[]`) {
		t.Fatalf("without a scheduler = %d %s; want an empty list", res.StatusCode, body)
	}
}

func containsJSON(body []byte, part string) bool {
	return strings.Contains(string(body), part)
}

// The Region choices are the Regions with a resource or a gap in the
// caller's accounts: a Region read in full with nothing in it is left out,
// the account and Region asked for never narrow them, the Region asked for
// is echoed, and a gap in an account outside the caller's scope adds none.
func TestCoverageRegionChoicesHoldResourcesOrGaps(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope())
	own, other := "123400000001", "123400000002"
	west, central, south, north := "eu-west-1", "eu-central-1", "ap-south-1", "eu-north-1"
	if _, err := store.Commit(model.Unit{Account: own, Region: west, Service: "sqs"}, snapshot.Candidate{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Commit(model.Unit{Account: own, Region: central, Service: "sqs"}, snapshot.Candidate{
		DetailGaps: []model.Gap{{Reason: model.GapDenied, Operation: "GetQueueAttributes", Seen: 1, Total: 2}}}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordFailure(model.Unit{Account: other, Region: south, Service: "sqs"}, "AccessDenied"); err != nil {
		t.Fatal(err)
	}
	scope := func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		return []snapshot.ScopeAccount{{Account: own, Regions: []string{west, central}}, {Account: other, Regions: []string{south}}}, true, nil
	}
	withResources := WithRegionsWithResources(func(context.Context) ([]string, error) { return []string{north}, nil })
	choices := func(app *fiber.App, path string) []string {
		t.Helper()
		res, body := awsTestRequest(t, app, http.MethodGet, path, "")
		var answer struct {
			Regions []string `json:"regions"`
		}
		if res.StatusCode != fiber.StatusOK || json.Unmarshal(body, &answer) != nil || answer.Regions == nil {
			t.Fatalf("%s = %d %s", path, res.StatusCode, body)
		}
		return answer.Regions
	}
	view := map[string]bool{string(core.PermissionInfrastructureView): true}
	app := coverageApp(t, view, store, scope, withResources)
	every := []string{south, central, north}
	if got := choices(app, "/api/admin/aws/coverage"); !reflect.DeepEqual(got, every) {
		t.Errorf("regions = %v; want %v, never %s read in full with nothing in it", got, every, west)
	}
	if got := choices(app, "/api/admin/aws/coverage?account="+own); !reflect.DeepEqual(got, every) {
		t.Errorf("one account asked for = %v; want %v", got, every)
	}
	if got, want := choices(app, "/api/admin/aws/coverage?region="+west), []string{south, central, north, west}; !reflect.DeepEqual(got, want) {
		t.Errorf("%s asked for = %v; want %v", west, got, want)
	}

	scoped := fiber.New(fiber.Config{Immutable: true})
	scoped.Use(middleware.OrgInjector())
	scoped.Use(func(ctx *fiber.Ctx) error {
		middleware.MarkAuthorized(ctx)
		middleware.SetRequestPermission(ctx, string(core.PermissionInfrastructureView), true)
		middleware.SetRequestAccountScope(ctx, []string{own})
		return ctx.Next()
	})
	NewAWSCoverageController(store, scope, withResources).Register(scoped.Group("/api"))
	if got, want := choices(scoped, "/api/admin/aws/coverage"), []string{central, north}; !reflect.DeepEqual(got, want) {
		t.Errorf("caller limited to %s = %v; want %v, never the other account's gap", own, got, want)
	}
}

// The Coverage page refuses the global bucket as a Region, so it never
// offers it, even when the Regions with resources hold it. When the Regions with resources cannot be read, the page
// still answers, with the Regions holding a gap and the Region asked for.
func TestCoverageRegionChoicesLeaveOutGlobalAndSurviveAResourceReadError(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope())
	own := "123400000001"
	west, central, north := "eu-west-1", "eu-central-1", "eu-north-1"
	if _, err := store.Commit(model.Unit{Account: own, Region: west, Service: "sqs"}, snapshot.Candidate{}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordFailure(model.Unit{Account: own, Region: central, Service: "sqs"}, "AccessDenied"); err != nil {
		t.Fatal(err)
	}
	scope := func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		return []snapshot.ScopeAccount{{Account: own, Regions: []string{west, central}}}, true, nil
	}
	choices := func(app *fiber.App, path string) []string {
		t.Helper()
		res, body := awsTestRequest(t, app, http.MethodGet, path, "")
		var answer struct {
			Regions []string `json:"regions"`
		}
		if res.StatusCode != fiber.StatusOK || json.Unmarshal(body, &answer) != nil || answer.Regions == nil {
			t.Fatalf("%s = %d %s; want 200 with a Region list", path, res.StatusCode, body)
		}
		return answer.Regions
	}
	view := map[string]bool{string(core.PermissionInfrastructureView): true}

	withGlobal := WithRegionsWithResources(func(context.Context) ([]string, error) {
		return []string{model.GlobalRegion, north}, nil
	})
	app := coverageApp(t, view, store, scope, withGlobal)
	got := choices(app, "/api/admin/aws/coverage")
	if want := []string{central, north}; !reflect.DeepEqual(got, want) {
		t.Errorf("regions = %v; want %v, never the global bucket", got, want)
	}
	for _, region := range got {
		res, body := awsTestRequest(t, app, http.MethodGet, "/api/admin/aws/coverage?region="+region, "")
		if res.StatusCode != fiber.StatusOK {
			t.Errorf("offered Region %s = %d %s; want 200", region, res.StatusCode, body)
		}
	}

	failing := WithRegionsWithResources(func(context.Context) ([]string, error) {
		return nil, errors.New("inventory read failed")
	})
	broken := coverageApp(t, view, store, scope, failing)
	if got, want := choices(broken, "/api/admin/aws/coverage"), []string{central}; !reflect.DeepEqual(got, want) {
		t.Errorf("resource read failed: regions = %v; want the Regions with a gap, %v", got, want)
	}
	if got, want := choices(broken, "/api/admin/aws/coverage?region="+west), []string{central, west}; !reflect.DeepEqual(got, want) {
		t.Errorf("resource read failed, %s asked for: regions = %v; want %v", west, got, want)
	}
}

// A source read once per account (AWS Health not on the support plan) is
// no gap of any one Region, so it adds no Region choice; a Region holding
// only AWS defaults joins for a gap of its own. The Coverage rows still
// show the account-wide gap, in every Region.
func TestCoverageRegionChoicesLeaveOutAccountWideGaps(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope())
	own := "123400000001"
	withData, defaultsOnly, denied := "ap-southeast-1", "eu-central-1", "ap-southeast-5"
	for _, region := range []string{withData, defaultsOnly} {
		if _, err := store.Commit(model.Unit{Account: own, Region: region, Service: "ec2"}, snapshot.Candidate{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Commit(model.Unit{Account: own, Region: denied, Service: "lambda"}, snapshot.Candidate{
		DetailGaps: []model.Gap{{Reason: model.GapDenied, Operation: "ListFunctionUrlConfigs", Seen: 1, Total: 2}}}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordFailure(model.Unit{Account: own, Region: model.GlobalRegion, Service: "aws-health"}, "not_on_plan"); err != nil {
		t.Fatal(err)
	}
	scope := func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		return []snapshot.ScopeAccount{{Account: own, Regions: []string{withData, defaultsOnly, denied}}}, true, nil
	}
	withResources := WithRegionsWithResources(func(context.Context) ([]string, error) { return []string{withData}, nil })
	app := coverageApp(t, map[string]bool{string(core.PermissionInfrastructureView): true}, store, scope, withResources)
	answer := func(path string) (regions []string, notRead []snapshot.CoverageRow) {
		t.Helper()
		res, body := awsTestRequest(t, app, http.MethodGet, path, "")
		var view struct {
			Regions []string               `json:"regions"`
			NotRead []snapshot.CoverageRow `json:"not_read"`
		}
		if res.StatusCode != fiber.StatusOK || json.Unmarshal(body, &view) != nil {
			t.Fatalf("%s = %d %s", path, res.StatusCode, body)
		}
		return view.Regions, view.NotRead
	}
	regions, notRead := answer("/api/admin/aws/coverage")
	if want := []string{withData, denied}; !reflect.DeepEqual(regions, want) {
		t.Errorf("regions = %v; want %v, never %s whose only gap is the account-wide AWS Health read", regions, want, defaultsOnly)
	}
	hasHealth := func(rows []snapshot.CoverageRow) bool {
		for _, row := range rows {
			if row.Source == "aws-health" {
				return true
			}
		}
		return false
	}
	if !hasHealth(notRead) {
		t.Errorf("not read = %+v; want the AWS Health row", notRead)
	}
	regions, notRead = answer("/api/admin/aws/coverage?region=" + defaultsOnly)
	if want := []string{withData, denied, defaultsOnly}; !reflect.DeepEqual(regions, want) {
		t.Errorf("%s asked for: regions = %v; want %v, the Region asked for echoed", defaultsOnly, regions, want)
	}
	if !hasHealth(notRead) {
		t.Errorf("%s asked for: not read = %+v; want the AWS Health row", defaultsOnly, notRead)
	}
}
