package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// unitsFailingProvider fails every unit read, the way a dropped database
// connection does.
type unitsFailingProvider struct {
	inventoryProvider
	err error
}

func (p *unitsFailingProvider) AWSUnits(context.Context, tenancy.OrgScope, storage.AWSUnitQuery) ([]storage.AWSUnitStatus, error) {
	return nil, p.err
}

// A storage failure is an error, never an empty view that reads as every
// source read in full.
func TestCoverageStorageFailureIsAnError(t *testing.T) {
	down := errors.New("connection reset")
	provider := &unitsFailingProvider{inventoryProvider: storage.NewMemory().(inventoryProvider), err: down}
	store := New(provider, tenancy.DefaultOrgScope())
	ctx := context.Background()

	view, err := store.Coverage(ctx, CoverageScope{Expected: []ScopeAccount{{Account: coverageAccounts[0]}}})
	if !errors.Is(err, down) {
		t.Fatalf("coverage error = %v, want the storage error; view = %+v", err, view)
	}
	warning, err := store.Warning(ctx, CoverageScope{})
	if !errors.Is(err, down) || warning != nil {
		t.Fatalf("warning = %+v, %v, want the storage error and no line", warning, err)
	}

	// A provider with no inventory tables is not ready, which is an error
	// too, never "nothing missing".
	bare := New(nil, tenancy.DefaultOrgScope())
	if _, err := bare.Coverage(ctx, CoverageScope{}); !errors.Is(err, ErrNoStorage) {
		t.Fatalf("coverage without inventory = %v, want ErrNoStorage", err)
	}
	if warning, err := bare.Warning(ctx, CoverageScope{}); !errors.Is(err, ErrNoStorage) || warning != nil {
		t.Fatalf("warning without inventory = %+v, %v", warning, err)
	}
}

// legacyGapsProvider serves the coverage document a unit stored before gaps
// carried counts: one gap per failed item, repeated, with no seen or total,
// and a cap recorded as not_checked.
type legacyGapsProvider struct {
	inventoryProvider
	documents map[string]string
}

func (p *legacyGapsProvider) AWSUnits(ctx context.Context, scope tenancy.OrgScope, query storage.AWSUnitQuery) ([]storage.AWSUnitStatus, error) {
	units, err := p.inventoryProvider.AWSUnits(ctx, scope, query)
	for index := range units {
		if document, ok := p.documents[units[index].Unit.Service]; ok {
			units[index].Sync.Gaps = json.RawMessage(document)
		}
	}
	return units, err
}

// Units stored before gaps were counted still decode and aggregate: their
// repeated per-item gaps make one row per source and operation, with no
// invented counts, and the old cap reason stays a not-read row.
func TestCoverageReadsGapsStoredBeforeCounts(t *testing.T) {
	provider := &legacyGapsProvider{inventoryProvider: storage.NewMemory().(inventoryProvider), documents: map[string]string{
		"sqs": `[{"account":"a","region":"us-east-1","service":"sqs","reason":"denied","operation":"GetQueueAttributes"},
			{"account":"a","region":"us-east-1","service":"sqs","reason":"denied","operation":"GetQueueAttributes"},
			{"account":"a","region":"us-east-1","service":"sqs","reason":"denied","operation":"GetQueueAttributes","last_good_at":"2026-11-20T08:00:00Z"}]`,
		"elbv2": `[{"account":"a","region":"us-east-1","service":"elbv2","reason":"not_checked","operation":"DescribeTargetHealth"}]`,
	}}
	store := New(provider, tenancy.DefaultOrgScope())
	for _, id := range coverageAccounts {
		for _, service := range []string{"sqs", "elbv2"} {
			mustCommit(t, store, model.Unit{Account: id, Region: region, Service: service},
				model.Gap{Reason: model.GapDenied, Operation: "placeholder"})
		}
	}

	view, err := store.Coverage(context.Background(), CoverageScope{})
	if err != nil {
		t.Fatal(err)
	}
	if view.Summary.NotRead != 2 || view.Summary.Capped != 0 || len(view.NotRead) != 2 {
		t.Fatalf("legacy coverage = %+v", view)
	}
	urls, ok := findRow(view.NotRead, "sqs", "GetQueueAttributes")
	if !ok || !slices.Equal(urls.Accounts, coverageAccounts) || urls.Seen != 0 || urls.Total != 0 ||
		!urls.LastGoodAt.IsZero() || !slices.Equal(urls.Fix, []string{"sqs:GetQueueAttributes"}) {
		t.Fatalf("legacy repeated gaps = %+v, want one uncounted row naming four accounts", urls)
	}
	health, ok := findRow(view.NotRead, "elbv2", "DescribeTargetHealth")
	if !ok || health.Outcome != model.OutcomeNotRead || health.Reason != model.GapNotChecked || len(health.Fix) != 0 || len(health.Accounts) != 4 {
		t.Fatalf("legacy cap = %+v, want a not-read row with no IAM fix", health)
	}
}

// A partial count sums across accounts, a denial with a capped read of the
// same operation stays two rows, and a stored reason this build does not
// know reads as not read, never as clear.
func TestCoverageCountsAndUnknownReasons(t *testing.T) {
	store := coverageStore(t)
	mustCommit(t, store, model.Unit{Account: coverageAccounts[0], Region: region, Service: "sqs"},
		model.Gap{Reason: model.GapDenied, Operation: "GetQueueAttributes", Seen: 28, Total: 35},
		model.Gap{Reason: model.GapCapped, Operation: "GetQueueAttributes", Seen: 35, Total: 400})
	mustCommit(t, store, model.Unit{Account: coverageAccounts[1], Region: "eu-west-1", Service: "sqs"},
		model.Gap{Reason: model.GapDenied, Operation: "GetQueueAttributes", Seen: 2, Total: 5})
	mustCommit(t, store, model.Unit{Account: coverageAccounts[2], Region: region, Service: "kinesis"},
		model.Gap{Reason: "a_reason_from_a_newer_build"})

	view, err := store.Coverage(context.Background(), CoverageScope{})
	if err != nil {
		t.Fatal(err)
	}
	denied, ok := findRow(view.NotRead, "sqs", "GetQueueAttributes")
	if !ok || denied.Seen != 30 || denied.Total != 40 || len(denied.Accounts) != 2 {
		t.Fatalf("partial denial = %+v, want 30 of 40 over two accounts", denied)
	}
	capped, ok := findRow(view.Capped, "sqs", "GetQueueAttributes")
	if !ok || capped.Seen != 35 || capped.Total != 400 || len(capped.Accounts) != 1 {
		t.Fatalf("capped = %+v", capped)
	}
	unknown, ok := findRow(view.NotRead, "kinesis", "")
	if !ok || unknown.Outcome != model.OutcomeNotRead {
		t.Fatalf("unknown reason = %+v (listed %t), want not read", unknown, ok)
	}
	if view.Summary.NotRead != 2 || view.Summary.Capped != 1 {
		t.Fatalf("summary = %+v", view.Summary)
	}
	warning, err := store.Warning(context.Background(), CoverageScope{})
	if err != nil || warning == nil || warning.NotRead != 2 {
		t.Fatalf("warning = %+v, %v", warning, err)
	}

	// An account filter keeps only that account's share of the counts.
	one, err := store.Coverage(context.Background(), CoverageScope{Account: coverageAccounts[1]})
	if err != nil || len(one.NotRead) != 1 || one.NotRead[0].Seen != 2 || one.NotRead[0].Total != 5 {
		t.Fatalf("one account = %+v, %v", one, err)
	}
}

// The oldest last good read of a row wins, and one unit that never read
// clears it: a row never claims a newer read than its stalest account.
func TestCoverageLastGoodAtIsTheOldest(t *testing.T) {
	c := &clock{now: time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)}
	store := New(storage.NewMemory(), tenancy.DefaultOrgScope(), WithClock(c.Now))
	older := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	mustCommit(t, store, model.Unit{Account: coverageAccounts[0], Region: region, Service: "ecs"},
		model.Gap{Reason: model.GapDenied, Operation: "DescribeServices", LastGoodAt: newer})
	mustCommit(t, store, model.Unit{Account: coverageAccounts[1], Region: region, Service: "ecs"},
		model.Gap{Reason: model.GapDenied, Operation: "DescribeServices", LastGoodAt: older})
	view, err := store.Coverage(context.Background(), CoverageScope{})
	if err != nil {
		t.Fatal(err)
	}
	if row, ok := findRow(view.NotRead, "ecs", "DescribeServices"); !ok || !row.LastGoodAt.Equal(older) {
		t.Fatalf("row = %+v, want last good at %s", row, older)
	}
	mustCommit(t, store, model.Unit{Account: coverageAccounts[2], Region: region, Service: "ecs"},
		model.Gap{Reason: model.GapDenied, Operation: "DescribeServices"})
	view, err = store.Coverage(context.Background(), CoverageScope{})
	if err != nil {
		t.Fatal(err)
	}
	if row, ok := findRow(view.NotRead, "ecs", "DescribeServices"); !ok || !row.LastGoodAt.IsZero() || len(row.Accounts) != 3 {
		t.Fatalf("row = %+v, want no last good read", row)
	}
}

// rowCountingProvider counts the reads of whole account views (rows and
// all), on any backend.
type rowCountingProvider struct {
	inventoryProvider
	rows int
}

func (p *rowCountingProvider) AWSAccountView(ctx context.Context, scope tenancy.OrgScope, account string, asOf time.Time) (storage.AWSSnapshotView, error) {
	p.rows++
	return p.inventoryProvider.AWSAccountView(ctx, scope, account, asOf)
}

// A page that reads the store several times reads each account's rows at
// most once; a later page over unchanged generations reads none; a new
// generation is read again; and a cached view still applies the live
// allowlist, so narrowing it hides a value at once.
func TestAccountRowsReadOncePerPageAndNotWhenUnchanged(t *testing.T) {
	for name, open := range map[string]func(t *testing.T) inventoryProvider{
		"memory": func(*testing.T) inventoryProvider { return storage.NewMemory().(inventoryProvider) },
		"file": func(t *testing.T) inventoryProvider {
			provider, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			return provider.(inventoryProvider)
		},
	} {
		t.Run(name, func(t *testing.T) {
			counting := &rowCountingProvider{inventoryProvider: open(t)}
			allow := []string{"team"}
			store := New(counting, tenancy.DefaultOrgScope(), WithTagAllowlist(func() []string { return allow }))
			accounts := coverageAccounts[:2]
			for _, account := range accounts {
				arn := "arn:aws:lambda:" + region + ":" + account + ":function:fn"
				if _, err := store.Commit(model.Unit{Account: account, Region: region, Service: "lambda"}, Candidate{Resources: []model.Resource{
					{ARN: arn, Service: "lambda", Type: "function", Account: account, Region: region, Name: "fn", Tags: map[string]string{"team": "payments"}}}}); err != nil {
					t.Fatal(err)
				}
			}
			expected := []ScopeAccount{{Account: accounts[0], Regions: []string{region}}, {Account: accounts[1], Regions: []string{region}}}
			page := func() []model.Resource {
				t.Helper()
				ctx := store.ReadContext(context.Background())
				if _, err := store.Coverage(ctx, CoverageScope{Expected: expected, ExpectedKnown: true}); err != nil {
					t.Fatal(err)
				}
				if _, err := store.RegionCoverage(ctx, expected); err != nil {
					t.Fatal(err)
				}
				result, err := store.Resources(ctx, Query{PolicyEntries: true})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.Resources(ctx, Query{Account: accounts[0]}); err != nil {
					t.Fatal(err)
				}
				return result.Resources
			}
			store.mu.Lock()
			store.views, store.viewOrder = map[string]cachedView{}, nil
			store.mu.Unlock()
			counting.rows = 0
			page()
			if counting.rows != len(accounts) {
				t.Errorf("a cold page read account rows %d times; want once per account (%d)", counting.rows, len(accounts))
			}
			counting.rows = 0
			page()
			if counting.rows != 0 {
				t.Errorf("a page over unchanged generations read account rows %d times; want none", counting.rows)
			}
			arn := "arn:aws:lambda:" + region + ":" + accounts[0] + ":function:new"
			if _, err := store.Commit(model.Unit{Account: accounts[0], Region: region, Service: "lambda"}, Candidate{Resources: []model.Resource{
				{ARN: arn, Service: "lambda", Type: "function", Account: accounts[0], Region: region, Name: "new", Tags: map[string]string{"team": "payments"}}}}); err != nil {
				t.Fatal(err)
			}
			counting.rows = 0
			resources := page()
			if counting.rows != 1 || !slices.ContainsFunc(resources, func(resource model.Resource) bool { return resource.ARN == arn }) {
				t.Errorf("after a new generation: %d row reads, new resource listed %v; want 1 and listed", counting.rows,
					slices.ContainsFunc(resources, func(resource model.Resource) bool { return resource.ARN == arn }))
			}
			allow = nil
			counting.rows = 0
			for _, resource := range page() {
				if resource.Tags["team"] != model.RedactedValue {
					t.Errorf("%s team = %q after the allowlist narrowed; want it hidden", resource.ARN, resource.Tags["team"])
				}
			}
			if counting.rows != 0 {
				t.Errorf("narrowing the allowlist read account rows %d times; want the cached views redacted again", counting.rows)
			}
		})
	}
}

// unitCountingProvider counts the account row reads and the unit status
// reads.
type unitCountingProvider struct {
	rowCountingProvider
	units   int
	unitsOf map[string]int
}

func (p *unitCountingProvider) AWSUnits(ctx context.Context, scope tenancy.OrgScope, query storage.AWSUnitQuery) ([]storage.AWSUnitStatus, error) {
	p.units++
	if p.unitsOf != nil {
		p.unitsOf[query.Account]++
	}
	return p.inventoryProvider.AWSUnits(ctx, scope, query)
}

// Past eight accounts the cache still keeps every account's view: a page
// over twelve unchanged accounts reads no rows, and checks each account's
// unit statuses at most once for its key.
func TestViewCacheKeepsEveryAccountWarm(t *testing.T) {
	counting := &unitCountingProvider{rowCountingProvider: rowCountingProvider{inventoryProvider: storage.NewMemory().(inventoryProvider)}}
	store := New(counting, tenancy.DefaultOrgScope())
	var accounts []string
	for index := range 12 {
		account := "1234000001" + string(rune('0'+index/10)) + string(rune('0'+index%10))
		accounts = append(accounts, account)
		arn := "arn:aws:lambda:" + region + ":" + account + ":function:fn"
		if _, err := store.Commit(model.Unit{Account: account, Region: region, Service: "lambda"}, Candidate{Resources: []model.Resource{
			{ARN: arn, Service: "lambda", Type: "function", Account: account, Region: region, Name: "fn"}}}); err != nil {
			t.Fatal(err)
		}
	}
	page := func() {
		t.Helper()
		if _, err := store.Resources(store.ReadContext(context.Background()), Query{}); err != nil {
			t.Fatal(err)
		}
	}
	page()
	counting.rows, counting.units = 0, 0
	page()
	if counting.rows != 0 {
		t.Errorf("a warm page over %d unchanged accounts read rows %d times; want none", len(accounts), counting.rows)
	}
	// The page lists the accounts once, then checks each account's key.
	if counting.units > len(accounts)+1 {
		t.Errorf("a warm page read unit statuses %d times; want at most one per account and the account list (%d)", counting.units, len(accounts)+1)
	}
	// A new generation drops the account's view: its rows are read once,
	// with no key check first.
	changed := accounts[0]
	if _, err := store.Commit(model.Unit{Account: changed, Region: region, Service: "lambda"}, Candidate{Resources: []model.Resource{
		{ARN: "arn:aws:lambda:" + region + ":" + changed + ":function:other", Service: "lambda", Type: "function", Account: changed, Region: region,
			Name: "other"}}}); err != nil {
		t.Fatal(err)
	}
	counting.rows, counting.unitsOf = 0, map[string]int{}
	page()
	if counting.rows != 1 || counting.unitsOf[changed] != 0 {
		t.Errorf("after a new generation: %d row reads, %d key checks of the changed account; want 1 and none", counting.rows, counting.unitsOf[changed])
	}
}

// The cache holds at most maxCachedResources resources: the least
// recently used views go first, never the one just added.
func TestViewCacheBoundsTheResourcesItHolds(t *testing.T) {
	store := New(storage.NewMemory(), tenancy.DefaultOrgScope())
	big := accountView{resources: make([]model.Resource, maxCachedResources*3/10)}
	store.mu.Lock()
	defer store.mu.Unlock()
	for index := range 5 {
		account := "12340000020" + string(rune('0'+index))
		store.addViewLocked(account+"|k", account, true, big)
	}
	if store.cachedResources > maxCachedResources || len(store.views) != 3 || store.views["123400000204|k"].view.resources == nil {
		t.Fatalf("cache holds %d views and %d resources; want 3 and at most %d, the newest kept", len(store.views), store.cachedResources, maxCachedResources)
	}
	huge := accountView{resources: make([]model.Resource, maxCachedResources+1)}
	store.addViewLocked("123400000299|k", "123400000299", true, huge)
	if len(store.views) != 1 || store.views["123400000299|k"].view.resources == nil || len(store.latestViews) != 1 {
		t.Fatalf("one view past the bound = %d views, %d latest; want it alone", len(store.views), len(store.latestViews))
	}
}
