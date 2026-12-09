package callcost

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

const (
	quietAccount = "123400000001"
	busyAccount  = "123400000002"
)

var costNow = time.Date(2026, 11, 23, 12, 30, 0, 0, time.UTC)

type costFixture struct {
	ledger    storage.AWSCallCountStore
	snapshots *snapshot.Store
}

func newCostFixture(t *testing.T) costFixture {
	t.Helper()
	provider := storage.NewMemory()
	ledger, ok := storage.AWSCallCountsOf(provider)
	if !ok {
		t.Fatal("memory provider has no call ledger")
	}
	return costFixture{ledger: ledger, snapshots: snapshot.New(provider, tenancy.DefaultOrgScope())}
}

func (f costFixture) add(t *testing.T, account, region, source string, hoursAgo int, calls, metered, runs int64) {
	t.Helper()
	if err := f.ledger.AddAWSCallCounts(context.Background(), tenancy.DefaultOrgScope(), []storage.AWSCallCount{{
		AccountID: account, Region: region, Source: source, Hour: costNow.Add(-time.Duration(hoursAgo) * time.Hour), Calls: calls, Metered: metered, Runs: runs,
		Peak: (calls + runs - 1) / max(runs, 1),
	}}); err != nil {
		t.Fatal(err)
	}
}

func (f costFixture) trails(t *testing.T, account, region string, readEvents ...string) {
	t.Helper()
	var resources []model.Resource
	for index, answer := range readEvents {
		arn := model.ARN("aws", "cloudtrail", region, account, "trail/t"+string(rune('a'+index)))
		resources = append(resources, model.Resource{ARN: arn, Service: collect.TrailsService, Type: collect.TrailType, Account: account, Region: region,
			Name: "t" + string(rune('a'+index)), Attributes: map[string]string{model.AttrReadEvents: answer}})
	}
	if _, err := f.snapshots.Commit(model.Unit{Account: account, Region: region, Service: collect.TrailsService}, snapshot.Candidate{Resources: resources}); err != nil {
		t.Fatal(err)
	}
}

func (f costFixture) read(t *testing.T, accounts []string, guardDuty GuardDutyStatus) View {
	t.Helper()
	view, err := Read(context.Background(), Inputs{Ledger: f.ledger, Scope: tenancy.DefaultOrgScope(), Snapshots: f.snapshots, Accounts: accounts,
		Budgets: collect.DefaultCallBudgets(), CallsPerDay: 20000, GuardDuty: guardDuty, Now: costNow})
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func near(got, want float64) bool { return math.Abs(got-want) < 0.005 }

// The month's estimate: metered requests at the S3 and KMS prices, extra
// trail copies at $2 per 100,000 events for each copy after the first,
// and the event volume a CloudTrail Lake store or a log pipeline takes in.
// GuardDuty counts only accounts whose GuardDuty is known.
func TestEstimateFromTheLedgerAndTrails(t *testing.T) {
	f := newCostFixture(t)
	f.add(t, quietAccount, "eu-south-2", "elbv2", 1, 1000, 0, 50)
	f.add(t, quietAccount, "eu-south-2", "kms", 2, 10000, 10000, 4)
	f.add(t, quietAccount, model.GlobalRegion, "s3-policy", 3, 100000, 100000, 4)
	// Older than the last 24 hours: left out.
	f.add(t, quietAccount, "eu-south-2", "lambda", 30, 7777, 0, 1)
	f.trails(t, quietAccount, "eu-south-2", collect.ReadEventsYes, collect.ReadEventsYes, collect.ReadEventsNo)
	f.trails(t, quietAccount, "us-east-1", collect.ReadEventsYes)

	view := f.read(t, []string{quietAccount}, nil)
	if view.Calls24h != 111000 || view.Events24h != 111000 || view.Metered24h != 110000 {
		t.Fatalf("24 h = %d calls, %d events, %d metered", view.Calls24h, view.Events24h, view.Metered24h)
	}
	estimate := view.EstimateMonth
	// S3: 100,000 × $0.0004/1,000 × 30 = $1.20; KMS: 10,000 × $0.03/10,000 × 30 = $0.90.
	if !near(estimate.DirectUSD, 2.10) {
		t.Errorf("direct = %v, want 2.10", estimate.DirectUSD)
	}
	// eu-south-2 keeps one extra copy: 11,000 × 30 × $2/100,000 = $6.60;
	// global calls land in us-east-1, where one trail is the free copy.
	if estimate.ExtraTrailCopiesUSD == nil || !near(*estimate.ExtraTrailCopiesUSD, 6.60) || *estimate.ExtraTrailCopies != 1 {
		t.Errorf("extra trail copies = %v / %v, want 6.60 / 1", estimate.ExtraTrailCopiesUSD, estimate.ExtraTrailCopies)
	}
	// 3,330,000 events a month × 1.5 KB.
	if !near(estimate.LakeGB, 5.0) || !near(estimate.SIEMGB, 5.0) {
		t.Errorf("volume = %v / %v GB, want 5", estimate.LakeGB, estimate.SIEMGB)
	}
	// No GuardDuty status is read: the amount is what it costs if it is
	// on, marked not known.
	if estimate.GuardDutyUSD == nil || !near(*estimate.GuardDutyUSD, 13.32) || estimate.GuardDutyKnown {
		t.Errorf("GuardDuty with no status read = %v (known %t), want 13.32 if on, not known", estimate.GuardDutyUSD, estimate.GuardDutyKnown)
	}
	on := f.read(t, []string{quietAccount}, func(string) (bool, bool) { return true, true })
	// 3,330,000 events × $4 per million.
	if on.EstimateMonth.GuardDutyUSD == nil || !near(*on.EstimateMonth.GuardDutyUSD, 13.32) || !on.EstimateMonth.GuardDutyKnown {
		t.Errorf("GuardDuty on = %v, want 13.32", on.EstimateMonth.GuardDutyUSD)
	}
	off := f.read(t, []string{quietAccount}, func(string) (bool, bool) { return false, true })
	if off.EstimateMonth.GuardDutyUSD == nil || *off.EstimateMonth.GuardDutyUSD != 0 {
		t.Errorf("GuardDuty off = %v, want 0", off.EstimateMonth.GuardDutyUSD)
	}
	// Keys and bucket policies are both policy reads.
	if len(view.ByAccountSource) != 2 || view.ByAccountSource[0].Source != collect.SourceHealth || view.ByAccountSource[1].Source != collect.SourcePolicies ||
		view.ByAccountSource[1].Calls != 110000 || view.ByAccountSource[1].Metered != 110000 {
		t.Errorf("by account and source = %+v", view.ByAccountSource)
	}
	budgets := map[string]Budget{}
	for _, budget := range view.Budgets {
		budgets[budget.Source] = budget
	}
	if budgets["calls_per_day"].Limit != 20000 || budgets["calls_per_day"].Used != 111000 ||
		budgets[collect.SourceHealth].Limit != 200 || budgets[collect.SourceHealth].Used != 20 ||
		budgets[collect.SourcePolicies].Used != 25000 || budgets[collect.SourceFindings].Unit != "pages" || len(view.Budgets) != 8 {
		t.Errorf("budgets = %+v", view.Budgets)
	}
}

// A trail whose selectors could not be read leaves the extra copies of its
// account unknown when it might be a copy beyond the free one: the line is
// the known lower bound with the account named. An unreadable trail that
// can only be the free copy (an organization trail alone) is a known zero.
// A GuardDuty status one account lacks counts that account as if GuardDuty
// were on, marked not known. With no trail read anywhere the line is null,
// never zero.
func TestUnknownMultipliersAreBoundsOrNull(t *testing.T) {
	f := newCostFixture(t)
	f.add(t, quietAccount, "eu-south-2", "elbv2", 1, 1000, 0, 50)
	f.add(t, busyAccount, "eu-west-1", "ec2", 1, 500, 0, 25)
	f.trails(t, quietAccount, "eu-south-2", collect.ReadEventsUnknown)
	f.trails(t, busyAccount, "eu-west-1", collect.ReadEventsUnknown, collect.ReadEventsYes, collect.ReadEventsYes)
	view := f.read(t, []string{quietAccount, busyAccount}, func(account string) (bool, bool) { return true, account == quietAccount })
	estimate := view.EstimateMonth
	// The busy account keeps at least one extra copy: 500 × 30 × $2/100,000.
	if estimate.ExtraTrailCopiesUSD == nil || !near(*estimate.ExtraTrailCopiesUSD, 0.30) || *estimate.ExtraTrailCopies != 1 ||
		len(estimate.UnknownAccounts) != 1 || estimate.UnknownAccounts[0] != busyAccount {
		t.Fatalf("lower bound = %v / %v, unknown %v", estimate.ExtraTrailCopiesUSD, estimate.ExtraTrailCopies, estimate.UnknownAccounts)
	}
	// 1,500 events a day × 30 × $4 per million, as if on everywhere.
	if estimate.GuardDutyUSD == nil || !near(*estimate.GuardDutyUSD, 0.18) || estimate.GuardDutyKnown {
		t.Fatalf("GuardDuty = %v (known %t)", estimate.GuardDutyUSD, estimate.GuardDutyKnown)
	}

	// An organization trail a member cannot read, and nothing else: the
	// free copy, so a known zero.
	org := newCostFixture(t)
	org.add(t, quietAccount, "eu-south-2", "elbv2", 1, 1000, 0, 50)
	org.add(t, quietAccount, model.GlobalRegion, "iam", 1, 24, 0, 24)
	org.trails(t, quietAccount, "eu-south-2", collect.ReadEventsUnknown)
	only := org.read(t, []string{quietAccount}, nil).EstimateMonth
	if only.ExtraTrailCopiesUSD == nil || *only.ExtraTrailCopiesUSD != 0 || len(only.UnknownAccounts) != 0 {
		t.Fatalf("organization trail only = %v, unknown %v; want a known $0", only.ExtraTrailCopiesUSD, only.UnknownAccounts)
	}

	// No trail read anywhere: null.
	g := newCostFixture(t)
	g.add(t, quietAccount, "eu-south-2", "elbv2", 1, 1000, 0, 50)
	none := g.read(t, []string{quietAccount}, nil).EstimateMonth
	encoded, err := json.Marshal(none)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if value, present := fields["extra_trail_copies_usd"]; !present || value != nil || len(none.UnknownAccounts) != 1 {
		t.Fatalf("no trail read = %s", encoded)
	}
}

// The last 24 hours are a true 24 hours: the hour the window starts in
// counts only for its part inside the window. The stretch is the
// scheduler's, and a failed ledger write marks the answer incomplete.
func TestWindowStretchAndIncompleteLedger(t *testing.T) {
	f := newCostFixture(t)
	// costNow is 12:30, so the window starts at 12:30 yesterday: the 12:00
	// hour of yesterday counts for half.
	if err := f.ledger.AddAWSCallCounts(context.Background(), tenancy.DefaultOrgScope(), []storage.AWSCallCount{
		{AccountID: quietAccount, Region: "eu-south-2", Source: "elbv2", Hour: costNow.Add(-24 * time.Hour).Truncate(time.Hour), Calls: 100, Runs: 1, Peak: 100},
		{AccountID: quietAccount, Region: "eu-south-2", Source: "elbv2", Hour: costNow.Add(-25 * time.Hour), Calls: 1000, Runs: 1, Peak: 1000},
		{AccountID: quietAccount, Region: "eu-south-2", Source: "elbv2", Hour: costNow, Calls: 10, Runs: 1, Peak: 10},
	}); err != nil {
		t.Fatal(err)
	}
	view, err := Read(context.Background(), Inputs{Ledger: f.ledger, Scope: tenancy.DefaultOrgScope(), Snapshots: f.snapshots, Accounts: []string{quietAccount},
		Budgets: collect.DefaultCallBudgets(), CallsPerDay: 20000, Now: costNow,
		Stretched:         func() map[string]int { return map[string]int{quietAccount: 2} },
		LedgerFailedSince: func(since time.Time) bool { return since.Equal(costNow.Add(-24 * time.Hour)) }})
	if err != nil {
		t.Fatal(err)
	}
	if view.Calls24h != 60 {
		t.Fatalf("calls in the last 24 hours = %d, want 60 (half of 100, plus 10)", view.Calls24h)
	}
	// Under the target, but the scheduler still holds the stretch until
	// the account falls below 80% of it: the card says what runs.
	if len(view.Stretched) != 2 || view.Stretched[0].Factor != 2 {
		t.Fatalf("stretched = %+v", view.Stretched)
	}
	if !view.LedgerIncomplete {
		t.Fatal("a failed ledger write in the window did not mark the answer incomplete")
	}
	totals, err := Totals(context.Background(), f.ledger, tenancy.DefaultOrgScope(), costNow)
	if err != nil || totals[quietAccount] != 60 {
		t.Fatalf("totals = %v, %v", totals, err)
	}
}

// Over the daily target the account's inventory and policy reads are
// reported as stretched; a capped read and an optional feature that is
// off show from the stored reads.
func TestStretchedCappedAndOptionalOff(t *testing.T) {
	f := newCostFixture(t)
	f.add(t, quietAccount, "eu-south-2", "elbv2", 1, 1000, 0, 50)
	f.add(t, busyAccount, "eu-south-2", "lambda", 1, 25000, 0, 100)
	if _, err := f.snapshots.Commit(model.Unit{Account: busyAccount, Region: "eu-south-2", Service: "lambda"}, snapshot.Candidate{
		DetailGaps: []model.Gap{{Reason: model.GapCapped, Operation: "ListFunctions", Seen: 400}}}); err != nil {
		t.Fatal(err)
	}
	if err := f.snapshots.RecordFailure(model.Unit{Account: quietAccount, Region: model.GlobalRegion, Service: "aws-health"}, "not_on_plan"); err != nil {
		t.Fatal(err)
	}
	view := f.read(t, []string{quietAccount, busyAccount}, nil)
	if len(view.Stretched) != 2 || view.Stretched[0].Account != busyAccount || view.Stretched[0].Source != collect.SourceInventory ||
		view.Stretched[1].Source != collect.SourcePolicies || view.Stretched[0].Factor != 2 {
		t.Fatalf("stretched = %+v", view.Stretched)
	}
	if view.SourcesCapped != 1 {
		t.Fatalf("sources capped = %d", view.SourcesCapped)
	}
	found := false
	for _, optional := range view.OptionalOff {
		if optional.ID == "aws-health" {
			found = optional.Known && len(optional.AccountsOff) == 1 && optional.AccountsOff[0] == quietAccount
		}
		if optional.Price == "" || optional.Name == "" {
			t.Errorf("optional without AWS's price words: %+v", optional)
		}
	}
	if !found || len(view.OptionalOff) < 5 {
		t.Fatalf("optional off = %+v", view.OptionalOff)
	}
	// The stretched accounts are counted once each, whatever the sources
	// stretched; the inventory budget that capped the lambda read is
	// reached and names its coverage source, so its coverage row matches.
	if view.StretchedAccounts != 1 {
		t.Fatalf("stretched accounts = %d; want 1", view.StretchedAccounts)
	}
	for _, budget := range view.Budgets {
		switch budget.Source {
		case collect.SourceInventory:
			if !budget.Reached || len(budget.CoverageSources) != 1 || budget.CoverageSources[0] != "lambda" {
				t.Fatalf("inventory budget = %+v; want reached, naming lambda", budget)
			}
		case collect.SourcePolicies:
			if budget.CoverageSources == nil || len(budget.CoverageSources) != 0 {
				t.Fatalf("policies budget = %+v; want no coverage source, as an empty list", budget)
			}
		}
	}
	// An account no longer connected is left out.
	if only := f.read(t, []string{quietAccount}, nil); only.Calls24h != 1000 || len(only.Stretched) != 0 || only.SourcesCapped != 0 ||
		only.StretchedAccounts != 0 {
		t.Fatalf("one account = %+v", only)
	}
}

// A budget's use is the largest single run, not the hour's average: ten
// runs of 100 calls where one made 40 use 40 of the budget.
func TestBudgetUseIsTheLargestRun(t *testing.T) {
	f := newCostFixture(t)
	if err := f.ledger.AddAWSCallCounts(context.Background(), tenancy.DefaultOrgScope(), []storage.AWSCallCount{
		{AccountID: quietAccount, Region: "eu-south-2", Source: "elbv2", Hour: costNow, Calls: 100, Runs: 10, Peak: 40},
		{AccountID: quietAccount, Region: "eu-west-1", Source: "rds", Hour: costNow, Calls: 30, Runs: 10, Peak: 3},
	}); err != nil {
		t.Fatal(err)
	}
	for _, budget := range f.read(t, []string{quietAccount}, nil).Budgets {
		if budget.Source == collect.SourceHealth && budget.Used != 40 {
			t.Fatalf("health budget used %d, want 40", budget.Used)
		}
	}
}

// The reliability checks, the RDS event read among them, are named lines
// of their own beside the inventory budget their calls count under. A
// read that made no call has no line.
func TestNamedReadsAreTheirOwnLines(t *testing.T) {
	f := newCostFixture(t)
	f.add(t, "111122223333", "us-east-1", "acm", 1, 24, 0, 24)
	f.add(t, "111122223333", "us-east-1", "eks-insights", 1, 48, 0, 24)
	f.add(t, "111122223333", "us-east-1", "service-quotas", 1, 72, 0, 24)
	f.add(t, "111122223333", "us-east-1", "support-dates", 2, 2, 0, 1)
	f.add(t, "111122223333", "us-east-1", "rds-events", 1, 144, 0, 144)
	f.add(t, "111122223333", "us-east-1", "rds", 1, 288, 0, 144)
	f.add(t, "444455556666", "us-east-1", "acm", 1, 24, 0, 24)
	view := f.read(t, []string{"111122223333", "444455556666"}, nil)
	want := []AccountRead{
		{Account: "111122223333", Read: "certificates", Source: "inventory", Calls: 24},
		{Account: "111122223333", Read: "eks_insights", Source: "inventory", Calls: 48},
		{Account: "111122223333", Read: "service_quotas", Source: "inventory", Calls: 72},
		{Account: "111122223333", Read: "support_dates", Source: "inventory", Calls: 2},
		{Account: "111122223333", Read: "rds_events", Source: "inventory", Calls: 144},
		{Account: "444455556666", Read: "certificates", Source: "inventory", Calls: 24},
	}
	if !reflect.DeepEqual(view.Reads, want) {
		t.Fatalf("named reads = %+v\nwant %+v", view.Reads, want)
	}
	for _, entry := range view.ByAccountSource {
		if entry.Account == "111122223333" && entry.Source == "health" && entry.Calls != 288 {
			t.Fatalf("health calls = %d; want the rds unit's only", entry.Calls)
		}
	}
}

// The daily target's floor reads the stored ledger without the change
// polls' catch-up row, whichever replica wrote it and across a restart:
// a day-one back-fill from two replicas, 17,000 calls on top of 15,000
// steady ones, stretches nothing, while every call still counts in the
// account's total.
func TestSteadyTotalsLeaveCatchUpOut(t *testing.T) {
	f := newCostFixture(t)
	// Two replicas each polled part of the day and caught up part of it.
	f.add(t, busyAccount, "ap-southeast-5", "elbv2", 3, 9000, 0, 144)
	f.add(t, busyAccount, "ap-southeast-5", "cloudtrail", 3, 6000, 0, 288)
	f.add(t, busyAccount, "ap-southeast-5", collect.CatchUpSource, 3, 9000, 0, 0)
	f.add(t, busyAccount, "ap-southeast-5", collect.CatchUpSource, 2, 8000, 0, 0)
	steady, err := SteadyTotals(context.Background(), f.ledger, tenancy.DefaultOrgScope(), costNow)
	if err != nil {
		t.Fatal(err)
	}
	all, err := Totals(context.Background(), f.ledger, tenancy.DefaultOrgScope(), costNow)
	if err != nil {
		t.Fatal(err)
	}
	if steady[busyAccount] != 15000 || all[busyAccount] != 32000 {
		t.Fatalf("steady %d of %d calls; want 15,000 of 32,000", steady[busyAccount], all[busyAccount])
	}
	if factor := collect.StretchFactor(steady[busyAccount], 20000); factor != 1 {
		t.Fatalf("the floor from the steady calls stretches by %d; want nothing", factor)
	}
	if got := collect.SourceOf(collect.CatchUpSource); got != collect.SourceChanges {
		t.Fatalf("catch-up calls count under %s; want the change source", got)
	}
}

// Each unit's first read after its account is connected (every unit at
// once, every item of a rotating read) is one-time work like the catch-up:
// the daily target's floor leaves it out, while the account's total and its
// source's calls still count it.
func TestSteadyTotalsLeaveFirstReadsOut(t *testing.T) {
	f := newCostFixture(t)
	f.add(t, busyAccount, "ap-southeast-5", "elbv2", 3, 15000, 0, 144)
	f.add(t, busyAccount, "ap-southeast-5", collect.FirstReadSource("elbv2"), 20, 1200, 0, 1)
	f.add(t, busyAccount, "global", collect.FirstReadSource("role-use"), 20, 4000, 0, 1)
	steady, err := SteadyTotals(context.Background(), f.ledger, tenancy.DefaultOrgScope(), costNow)
	if err != nil {
		t.Fatal(err)
	}
	all, err := Totals(context.Background(), f.ledger, tenancy.DefaultOrgScope(), costNow)
	if err != nil {
		t.Fatal(err)
	}
	if steady[busyAccount] != 15000 || all[busyAccount] != 20200 {
		t.Fatalf("steady %d of %d calls; want 15,000 of 20,200", steady[busyAccount], all[busyAccount])
	}
	if got := collect.SourceOf(collect.FirstReadSource("elbv2")); got != collect.SourceHealth {
		t.Fatalf("a first read of the load balancer health counts under %s; want health", got)
	}
	if got := collect.SourceOf(collect.FirstReadSource("role-use")); got != collect.SourceIdentity {
		t.Fatalf("a first read of role use counts under %s; want identity", got)
	}
}

// What the ledger holds of an account's last 24 hours: where its record
// starts (the start of its oldest hour with calls, or the window's start
// when the account was read before it) and its re-reads of named
// resources by unit, every replica's. A restarted process, or another
// replica, prices the account's re-reads by them.
func TestHistoryIsTheLedgersRecordOfTheWindow(t *testing.T) {
	f := newCostFixture(t)
	f.add(t, busyAccount, "ap-southeast-5", "elbv2", 24, 900, 0, 6)
	f.add(t, busyAccount, "ap-southeast-5", "vpc", 3, 900, 0, 6)
	// Two replicas' re-reads of the same unit, in two hours.
	f.add(t, busyAccount, "ap-southeast-5", collect.RereadSource("vpc"), 3, 40, 0, 20)
	f.add(t, busyAccount, "ap-southeast-5", collect.RereadSource("vpc"), 2, 60, 0, 30)
	f.add(t, quietAccount, "eu-south-2", collect.FirstReadSource("lambda"), 5, 40, 0, 1)
	f.add(t, quietAccount, "eu-south-2", "lambda", 2, 40, 0, 1)
	history, err := History(context.Background(), f.ledger, tenancy.DefaultOrgScope(), costNow)
	if err != nil {
		t.Fatal(err)
	}
	if want := WindowStart(costNow); !history[busyAccount].Since.Equal(want) {
		t.Errorf("an account read for 24 hours and more starts at %s; want the window's start %s", history[busyAccount].Since, want)
	}
	if want := (collect.RereadCount{Calls: 100, Runs: 50}); history[busyAccount].Rereads["ap-southeast-5/vpc"] != want {
		t.Errorf("re-reads %+v; want %+v", history[busyAccount].Rereads, want)
	}

	if want := costNow.Add(-5 * time.Hour).Truncate(time.Hour); !history[quietAccount].Since.Equal(want) {
		t.Errorf("an account connected 5 hours ago starts at %s; want %s", history[quietAccount].Since, want)
	}
	steady, err := SteadyTotals(context.Background(), f.ledger, tenancy.DefaultOrgScope(), costNow)
	if err != nil {
		t.Fatal(err)
	}
	// Half the elbv2 hour that straddles the window's start, the vpc
	// read and its re-reads.
	if steady[busyAccount] != 450+900+100 {
		t.Errorf("steady calls %d; want 1,450, the re-reads counted", steady[busyAccount])
	}
}

// A unit's first-read and re-read rows are priced and shown as the unit's
// own: the month's direct cost is what the same calls on the unit's row
// cost, and the unit's named read line holds them all.
func TestFirstReadAndRereadRowsArePricedAsTheirUnit(t *testing.T) {
	split, whole := newCostFixture(t), newCostFixture(t)
	// Key reads are metered; role use has its own named read line.
	for _, service := range []string{"kms", "role-use"} {
		split.add(t, busyAccount, "eu-south-2", collect.FirstReadSource(service), 5, 400, 400, 1)
		split.add(t, busyAccount, "eu-south-2", collect.RereadSource(service), 4, 100, 100, 5)
		split.add(t, busyAccount, "eu-south-2", service, 3, 500, 500, 2)
		whole.add(t, busyAccount, "eu-south-2", service, 3, 1000, 1000, 8)
	}
	read := func(f costFixture) View {
		view, err := Read(context.Background(), Inputs{Ledger: f.ledger, Snapshots: f.snapshots, Scope: tenancy.DefaultOrgScope(), Now: costNow,
			Accounts: []string{busyAccount}})
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	got, want := read(split), read(whole)
	if got.EstimateMonth.DirectUSD != want.EstimateMonth.DirectUSD || want.EstimateMonth.DirectUSD == 0 {
		t.Errorf("direct cost %.2f USD split across the rows; want %.2f, as on the unit's row", got.EstimateMonth.DirectUSD, want.EstimateMonth.DirectUSD)
	}
	if !reflect.DeepEqual(got.Reads, want.Reads) || len(got.Reads) == 0 {
		t.Errorf("named read lines %+v; want %+v", got.Reads, want.Reads)
	}
}

// The answer lists, for each connected account and in account order, the
// plan the scheduler holds with the projected day it chose it from and
// why; an account no longer connected is left out.
func TestPlansAreTheConnectedAccountsProjectedDays(t *testing.T) {
	f := newCostFixture(t)
	f.add(t, busyAccount, "eu-south-2", "lambda", 1, 2600, 0, 100)
	held := map[string]collect.PlanView{
		busyAccount:    {Account: busyAccount, Plan: collect.StretchPlan{Quiet: 4, Healthy: 2, Rotation: 1, Inventory: 1}, ProjectedCalls: 19400, Target: 20000, Reason: collect.PlanDailyTarget, FirstDay: true},
		quietAccount:   {Account: quietAccount, Plan: collect.StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}, ProjectedCalls: 3100, Target: 20000, Reason: collect.PlanWithinTarget},
		"999999999999": {Account: "999999999999", Reason: collect.PlanMeasuring},
	}
	view, err := Read(context.Background(), Inputs{Ledger: f.ledger, Scope: tenancy.DefaultOrgScope(), Snapshots: f.snapshots,
		Accounts: []string{quietAccount, busyAccount}, CallsPerDay: 20000, Now: costNow, Plans: func() map[string]collect.PlanView { return held }})
	if err != nil {
		t.Fatal(err)
	}
	want := []collect.PlanView{held[busyAccount], held[quietAccount]}
	if busyAccount > quietAccount {
		want = []collect.PlanView{held[quietAccount], held[busyAccount]}
	}
	if !reflect.DeepEqual(view.Plans, want) {
		t.Fatalf("plans = %+v; want %+v", view.Plans, want)
	}
	if none, err := Read(context.Background(), Inputs{Ledger: f.ledger, Scope: tenancy.DefaultOrgScope(), Accounts: []string{busyAccount}, Now: costNow}); err != nil || none.Plans == nil || len(none.Plans) != 0 {
		t.Fatalf("without a scheduler plans = %+v, %v; want an empty list", none.Plans, err)
	}
}

// A window that ends in the past leaves out the hours recorded after it,
// so two windows an hour apart differ by that hour's calls: the scheduler
// reads an account's last whole hour so on its first day.
func TestSteadyTotalsEndWhereTheWindowEnds(t *testing.T) {
	f := newCostFixture(t)
	f.add(t, busyAccount, "ap-southeast-5", "elbv2", 0, 100, 0, 1)
	f.add(t, busyAccount, "ap-southeast-5", "elbv2", 1, 200, 0, 1)
	f.add(t, busyAccount, "ap-southeast-5", "elbv2", 2, 400, 0, 1)
	hour := costNow.Truncate(time.Hour)
	for _, tc := range []struct {
		end  time.Time
		want int64
	}{{costNow, 700}, {hour, 600}, {hour.Add(-time.Hour), 400}} {
		steady, err := SteadyTotals(context.Background(), f.ledger, tenancy.DefaultOrgScope(), tc.end)
		if err != nil {
			t.Fatal(err)
		}
		if steady[busyAccount] != tc.want {
			t.Errorf("the 24 hours to %s hold %d steady calls; want %d", tc.end.Format("15:04"), steady[busyAccount], tc.want)
		}
	}
}

// The steady calls of a window shorter than a day: the hour it starts in
// counts for its part inside it, the hours after its end not at all, and
// first reads and catch-up are left out.
func TestSteadyBetweenReadsItsWindow(t *testing.T) {
	f := newCostFixture(t)
	hour := costNow.Truncate(time.Hour)
	add := func(at time.Time, source string, calls int64) {
		t.Helper()
		if err := f.ledger.AddAWSCallCounts(context.Background(), tenancy.DefaultOrgScope(), []storage.AWSCallCount{{
			AccountID: busyAccount, Region: "ap-southeast-5", Source: source, Hour: at, Calls: calls, Runs: 1, Peak: calls}}); err != nil {
			t.Fatal(err)
		}
	}
	add(hour.Add(-3*time.Hour), "elbv2", 800)
	add(hour.Add(-2*time.Hour), "elbv2", 400)
	add(hour.Add(-2*time.Hour), collect.CatchUpSource, 900)
	add(hour.Add(-time.Hour), "elbv2", 200)
	add(hour, "elbv2", 100)
	got, err := SteadyBetween(context.Background(), f.ledger, tenancy.DefaultOrgScope(), hour.Add(-150*time.Minute), hour)
	if err != nil {
		t.Fatal(err)
	}
	// The window starts half way into the hour three hours back: half of
	// its 800, the next two hours' 400 and 200 (not the catch-up), and
	// nothing of the current hour.
	if got[busyAccount] != 1000 {
		t.Fatalf("steady calls between %s and %s = %d; want 1,000", hour.Add(-150*time.Minute).Format("15:04"), hour.Format("15:04"), got[busyAccount])
	}
}

// The first record is the account's connect time however old, read from
// the ledger, not the oldest row of a recent window: catch-up after an
// outage, and a Region added, on a later day are not mistaken for the
// first day's. An account whose first rows aged out of the ledger is long
// past its first day.
func TestFirstRecordIsTheConnectTime(t *testing.T) {
	f := newCostFixture(t)
	connected := costNow.Truncate(time.Hour).Add(-40 * time.Hour)
	for hour := range 40 {
		calls := int64(600)
		source := "elbv2"
		switch hour {
		case 0:
			source = collect.FirstReadSource("elbv2")
		case 30:
			source = collect.CatchUpSource
		case 32:
			source = collect.FirstReadSource("lambda")
		}
		if err := f.ledger.AddAWSCallCounts(context.Background(), tenancy.DefaultOrgScope(), []storage.AWSCallCount{{
			AccountID: busyAccount, Region: "ap-southeast-5", Source: source, Hour: connected.Add(time.Duration(hour) * time.Hour), Calls: calls, Runs: 1, Peak: calls}}); err != nil {
			t.Fatal(err)
		}
	}
	first, found, err := FirstRecord(context.Background(), f.ledger, tenancy.DefaultOrgScope(), busyAccount, costNow)
	if err != nil {
		t.Fatal(err)
	}
	if !found || !first.Equal(connected) {
		t.Errorf("the first record is %s (found %v); want the connect time %s", first, found, connected)
	}
	if _, found, _ := FirstRecord(context.Background(), f.ledger, tenancy.DefaultOrgScope(), "999999999999", costNow); found {
		t.Error("an account with no row has a first record")
	}
	// Thirteen and a half days on, the connect hour is within a day of the
	// retention edge: the account reads as long past its first day.
	later := connected.Add(storage.DefaultAWSCallCountRetention - 12*time.Hour)
	first, _, _ = FirstRecord(context.Background(), f.ledger, tenancy.DefaultOrgScope(), busyAccount, later)
	if edge := later.Add(-storage.DefaultAWSCallCountRetention); !first.Before(edge) {
		t.Errorf("near the retention edge the first record is %s; want it before the edge %s", first, edge)
	}
}

// The daily call budget is per account: each connected account is shown
// against its own target, with the calls the cap counts (the scheduler's
// own count, which leaves the first read and the first day's catch-up
// out) and those first-read calls apart as not counted. reached follows
// the backstop's hold on each account, never the sum of the accounts.
func TestDailyBudgetIsEachAccountAgainstItsOwnTarget(t *testing.T) {
	f := newCostFixture(t)
	// The busy account's first read and its catch-up, then 177 calls of
	// steady reading; the quiet account reads 111 calls.
	f.add(t, busyAccount, "eu-south-2", "elbv2-first-read", 3, 1300, 0, 1)
	f.add(t, busyAccount, "eu-south-2", collect.CatchUpSource, 3, 61, 0, 1)
	f.add(t, busyAccount, "eu-south-2", "elbv2", 1, 177, 0, 10)
	f.add(t, quietAccount, "eu-south-2", "elbv2", 1, 111, 0, 10)
	scope := tenancy.DefaultOrgScope()
	scheduler := collect.NewScheduler(nil, func(context.Context) []collect.Target { return nil }, func() collect.Intervals { return collect.Intervals{} }, nil,
		collect.WithCallTarget(func() int { return 1000 }, nil),
		collect.WithCallWindow(func(ctx context.Context, from, to time.Time) (map[string]int64, error) {
			return CallsBetween(ctx, f.ledger, scope, from, to)
		}, func(ctx context.Context, account string) (time.Time, bool, error) {
			return FirstRecord(ctx, f.ledger, scope, account, costNow)
		}),
		collect.WithSteadyWindow(func(ctx context.Context, from, to time.Time) (map[string]int64, error) {
			return SteadyBetween(ctx, f.ledger, scope, from, to)
		}))
	var stretched []Stretched
	read := func(budgets func(context.Context, []string, time.Time) (map[string]collect.DailyBudget, bool, error)) Budget {
		t.Helper()
		view, err := Read(context.Background(), Inputs{Ledger: f.ledger, Scope: scope, Snapshots: f.snapshots, Accounts: []string{quietAccount, busyAccount},
			Budgets: collect.DefaultCallBudgets(), CallsPerDay: 1000, Now: costNow, DailyBudgets: budgets,
			Stretched: func() map[string]int { return map[string]int{busyAccount: 2} }})
		if err != nil {
			t.Fatal(err)
		}
		stretched = view.Stretched
		for _, budget := range view.Budgets {
			if budget.Source == callsPerDaySource {
				return budget
			}
		}
		t.Fatalf("no daily call budget row in %+v", view.Budgets)
		return Budget{}
	}

	row := read(scheduler.DailyBudgets)
	counted, ok, err := scheduler.DailyBudgets(context.Background(), []string{busyAccount}, costNow)
	if err != nil || !ok {
		t.Fatalf("the cap's count: ok %t, %v", ok, err)
	}
	want := []DailyAccount{
		{Account: quietAccount, Limit: 1000, Used: 111},
		{Account: busyAccount, Limit: 1000, Used: 177, NotCounted: 1361},
	}
	if !reflect.DeepEqual(row.Accounts, want) {
		t.Errorf("accounts %+v; want %+v", row.Accounts, want)
	}
	if row.Accounts[1].Used != counted[busyAccount].Counted {
		t.Errorf("the row counts %d of the busy account's calls, the cap %d", row.Accounts[1].Used, counted[busyAccount].Counted)
	}
	if row.Limit != 1000 || row.Used != 177 || row.Reached || row.NotCounted == nil || *row.NotCounted != 1361 {
		t.Errorf("row limit %d, used %d, reached %t, not counted %v; want 1000, 177, not reached, 1361", row.Limit, row.Used, row.Reached, row.NotCounted)
	}
	// A stretched account's calls are weighed against the target as the
	// cap counts them, not with its first read.
	if len(stretched) == 0 {
		t.Fatal("the busy account is held stretched, yet no stretched source is listed")
	}
	for _, entry := range stretched {
		if entry.Account != busyAccount || entry.Calls24h != 177 || entry.Target != 1000 {
			t.Errorf("stretched %+v; want the busy account's 177 counted calls against 1000", entry)
		}
	}

	// The backstop holds the quiet account alone: the row says reached,
	// with that account's figures, and the Coverage code it holds with.
	held := read(func(context.Context, []string, time.Time) (map[string]collect.DailyBudget, bool, error) {
		return map[string]collect.DailyBudget{
			quietAccount: {Counted: 111, Budget: snapshot.CoverageBudgetFloors},
			busyAccount:  {Counted: 177},
		}, true, nil
	})
	if !held.Reached || held.Used != 111 || !held.Accounts[0].Reached || held.Accounts[0].Budget != snapshot.CoverageBudgetFloors || held.Accounts[1].Reached {
		t.Errorf("with the quiet account held: %+v; want reached on it alone, with %q", held, snapshot.CoverageBudgetFloors)
	}

	// The governor slows the busy account's reads, the backstop holds
	// none: the row is that account's, limited and not reached, though the
	// quiet account counts more.
	limited := read(func(context.Context, []string, time.Time) (map[string]collect.DailyBudget, bool, error) {
		return map[string]collect.DailyBudget{
			quietAccount: {Counted: 500},
			busyAccount:  {Counted: 177, Limits: true},
		}, true, nil
	})
	if limited.Reached || limited.Used != 177 || limited.Limits == nil || !*limited.Limits || limited.Accounts[0].Limits || !limited.Accounts[1].Limits ||
		limited.Accounts[1].Reached || limited.Accounts[1].Budget != "" {
		t.Errorf("with the busy account slowed by the budget: %+v; want it limited, not reached, as the row's account", limited)
	}
	if row.Limits == nil || *row.Limits {
		t.Errorf("with nothing slowed the row says limits %v; want false", row.Limits)
	}

	// Without the scheduler's count the row counts the repeating calls and
	// holds no account.
	alone := read(nil)
	if !reflect.DeepEqual(alone.Accounts, want) || alone.Reached {
		t.Errorf("without the scheduler: %+v; want %+v, not reached", alone, want)
	}
}
