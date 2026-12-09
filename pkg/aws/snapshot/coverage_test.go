package snapshot

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

var coverageAccounts = []string{"123400000001", "123400000002", "123400000003", "123400000004"}

func coverageStore(t *testing.T) *Store {
	t.Helper()
	at := &clock{now: time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)}
	return New(storage.NewMemory(), tenancy.DefaultOrgScope(), WithClock(at.Now))
}

func mustCommit(t *testing.T, store *Store, unit model.Unit, gaps ...model.Gap) {
	t.Helper()
	if _, err := store.Commit(unit, Candidate{DetailGaps: gaps}); err != nil {
		t.Fatalf("commit %+v: %v", unit, err)
	}
}

func findRow(rows []CoverageRow, source, operation string) (CoverageRow, bool) {
	for _, row := range rows {
		if row.Source == source && row.Operation == operation {
			return row, true
		}
	}
	return CoverageRow{}, false
}

// The coverage read groups gaps per source and operation across accounts,
// sums the per-item counts, sorts each gap into its outcome and counts the
// answers that are not gaps.
func TestCoverageGroupsGapsAcrossAccounts(t *testing.T) {
	store := coverageStore(t)
	ctx := context.Background()
	perAccount := []model.Gap{{Seen: 7, Total: 9}, {Seen: 7, Total: 9}, {Seen: 7, Total: 9}, {Seen: 7, Total: 8}}
	for index, id := range coverageAccounts {
		gap := perAccount[index]
		gap.Reason, gap.Operation = model.GapDenied, "GetQueueAttributes"
		mustCommit(t, store, model.Unit{Account: id, Region: region, Service: "sqs"}, gap)
		if err := store.RecordFailure(model.Unit{Account: id, Region: model.GlobalRegion, Service: "iam"}, "denied"); err != nil {
			t.Fatal(err)
		}
	}
	mustCommit(t, store, model.Unit{Account: coverageAccounts[0], Region: region, Service: "elbv2"},
		model.Gap{Reason: model.GapCapped, Operation: "DescribeTargetHealth", Seen: 100, Total: 140})
	mustCommit(t, store, model.Unit{Account: coverageAccounts[1], Region: region, Service: "elbv2"},
		model.Gap{Reason: model.GapCapped, Operation: "DescribeTargetHealth", Seen: 100})
	mustCommit(t, store, model.Unit{Account: coverageAccounts[0], Region: region, Service: "vpc"},
		model.Gap{Reason: model.GapNotEnabled, Operation: "DescribeFlowLogs"})
	if err := store.RecordSuccess(model.Unit{Account: coverageAccounts[2], Region: region, Service: "appregistry"},
		[]model.Gap{{Reason: model.GapNotInRegion}}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordFailure(model.Unit{Account: coverageAccounts[3], Region: "eu-south-2", Service: "ec2"}, "region_disabled"); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordPending([]model.Unit{{Account: coverageAccounts[0], Region: region, Service: "sqs"}}); err != nil {
		t.Fatal(err)
	}
	expected := []ScopeAccount{{Account: "123400000005", NotEnabled: []string{"ap-east-1"}}}

	view, err := store.Coverage(ctx, CoverageScope{Expected: expected})
	if err != nil {
		t.Fatal(err)
	}
	want := CoverageSummary{AccountsRead: 4, AccountsTotal: 5, NotRead: 2, Capped: 1, OffInAWS: 1}
	if view.Summary != want {
		t.Fatalf("summary = %+v, want %+v", view.Summary, want)
	}

	urls, ok := findRow(view.NotRead, "sqs", "GetQueueAttributes")
	if !ok || urls.Outcome != model.OutcomeNotRead || urls.Reason != model.GapDenied || !slices.Equal(urls.Accounts, coverageAccounts) ||
		urls.Seen != 28 || urls.Total != 35 || !slices.Equal(urls.Fix, []string{"sqs:GetQueueAttributes"}) {
		t.Fatalf("queue attributes row = %+v", urls)
	}
	iam, ok := findRow(view.NotRead, "iam", "")
	if !ok || len(iam.Accounts) != 4 || !iam.LastGoodAt.IsZero() || !slices.Equal(iam.Fix, catalog.FixActionsFor("iam")) || iam.Hides == "" {
		t.Fatalf("one denial in four accounts = %+v, want one row naming four", iam)
	}
	capped, ok := findRow(view.Capped, "elbv2", "DescribeTargetHealth")
	if !ok || capped.Outcome != model.OutcomeCapped || capped.Seen != 200 || capped.Total != 0 || len(capped.Fix) != 0 || capped.Hides == "" {
		t.Fatalf("capped row = %+v, want more than 200 with no IAM fix", capped)
	}
	off, ok := findRow(view.OffInAWS, "vpc", "DescribeFlowLogs")
	if !ok || off.Outcome != model.OutcomeOffInAWS || off.CantRun == "" || off.Hides != "" {
		t.Fatalf("off in AWS row = %+v", off)
	}
	// The committed units found no setting not set: a known zero.
	if view.NotGaps.ServicesNotOffered != 1 || view.NotGaps.RegionsNotEnabled != 2 || view.NotGaps.NotSet == nil || *view.NotGaps.NotSet != 0 {
		t.Fatalf("not gaps = %+v", view.NotGaps)
	}
	if _, listed := findRow(view.NotRead, "sqs", ""); listed {
		t.Fatal("a unit on its first read is listed as not read")
	}

	warning, err := store.Warning(ctx, CoverageScope{Expected: expected})
	if err != nil || warning == nil || warning.NotRead != 2 {
		t.Fatalf("warning = %+v, %v", warning, err)
	}

	// A Region filter keeps the global units, which serve every Region.
	scoped, err := store.Coverage(ctx, CoverageScope{Region: "eu-south-2"})
	if err != nil || scoped.Summary.NotRead != 1 || scoped.NotRead[0].Source != "iam" || scoped.NotGaps.RegionsNotEnabled != 1 {
		t.Fatalf("eu-south-2 coverage = %+v, %v", scoped, err)
	}
	single, err := store.Coverage(ctx, CoverageScope{Account: coverageAccounts[1]})
	if err != nil || single.Summary.AccountsTotal != 1 || len(single.Capped) != 1 || single.Capped[0].Seen != 100 {
		t.Fatalf("one account = %+v, %v", single, err)
	}
}

// Capped and Off in AWS rows do not raise the warning line; data that read
// in full raises nothing.
func TestCoverageWarningCountsNotReadOnly(t *testing.T) {
	store := coverageStore(t)
	ctx := context.Background()
	mustCommit(t, store, model.Unit{Account: coverageAccounts[0], Region: region, Service: "elbv2"},
		model.Gap{Reason: model.GapCapped, Operation: "DescribeTargetHealth", Seen: 100, Total: 140})
	mustCommit(t, store, model.Unit{Account: coverageAccounts[0], Region: region, Service: "vpc"},
		model.Gap{Reason: model.GapNotEnabled, Operation: "DescribeFlowLogs"})
	warning, err := store.Warning(ctx, CoverageScope{})
	if err != nil || warning != nil {
		t.Fatalf("warning = %+v, %v, want none", warning, err)
	}
	view, err := store.Coverage(ctx, CoverageScope{})
	if err != nil || view.Summary != (CoverageSummary{AccountsRead: 1, AccountsTotal: 1, Capped: 1, OffInAWS: 1}) {
		t.Fatalf("coverage = %+v, %v", view, err)
	}
	if view.NotRead == nil || len(view.NotRead) != 0 {
		t.Fatalf("not read = %#v, want an empty list", view.NotRead)
	}
}

// With the configured scope known, an account removed from settings and a
// Region the account no longer selects drop out; global units stay, and
// the account total is the configured one.
func TestCoverageFollowsTheConfiguredScope(t *testing.T) {
	store := coverageStore(t)
	ctx := context.Background()
	kept, removed := coverageAccounts[0], coverageAccounts[1]
	mustCommit(t, store, model.Unit{Account: kept, Region: region, Service: "sqs"},
		model.Gap{Reason: model.GapDenied, Operation: "GetQueueAttributes", Seen: 1, Total: 2})
	mustCommit(t, store, model.Unit{Account: kept, Region: "eu-west-1", Service: "ecs"},
		model.Gap{Reason: model.GapDenied, Operation: "DescribeServices"})
	if err := store.RecordFailure(model.Unit{Account: kept, Region: model.GlobalRegion, Service: "iam"}, "denied"); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordFailure(model.Unit{Account: removed, Region: region, Service: "lambda"}, "denied"); err != nil {
		t.Fatal(err)
	}
	scope := CoverageScope{ExpectedKnown: true, Expected: []ScopeAccount{{Account: kept, Regions: []string{region}}}}
	view, err := store.Coverage(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	if view.Summary.AccountsTotal != 1 || view.Summary.AccountsRead != 1 {
		t.Fatalf("summary = %+v, want the one configured account", view.Summary)
	}
	if _, listed := findRow(view.NotRead, "lambda", ""); listed {
		t.Fatal("a removed account's old denial is still listed")
	}
	if _, listed := findRow(view.NotRead, "ecs", "DescribeServices"); listed {
		t.Fatal("a Region the account no longer selects is still listed")
	}
	if _, listed := findRow(view.NotRead, "iam", ""); !listed {
		t.Fatal("a global unit dropped out of the configured scope")
	}
	if row, _ := findRow(view.NotRead, "sqs", "GetQueueAttributes"); !slices.Equal(row.Accounts, []string{kept}) {
		t.Fatalf("configured account row = %+v", row)
	}
}

// A configured account that has nothing read, or is failing as a whole, is
// Not read: the warning line is never empty because an account is missing.
func TestCoverageCountsMissingAndFailingAccountsAsNotRead(t *testing.T) {
	store := coverageStore(t)
	ctx := context.Background()
	read, missing, pending, down := coverageAccounts[0], coverageAccounts[1], coverageAccounts[2], coverageAccounts[3]
	mustCommit(t, store, model.Unit{Account: read, Region: region, Service: "sqs"})
	mustCommit(t, store, model.Unit{Account: down, Region: region, Service: "sqs"})
	if err := store.RecordPending([]model.Unit{{Account: pending, Region: region, Service: "sqs"}}); err != nil {
		t.Fatal(err)
	}
	scope := CoverageScope{ExpectedKnown: true, Expected: []ScopeAccount{
		{Account: read}, {Account: missing}, {Account: pending},
		{Account: down, Disconnected: true, Outage: GapCredentialsInvalid},
	}}
	warning, err := store.Warning(ctx, scope)
	if err != nil || warning == nil || warning.NotRead != 2 {
		t.Fatalf("warning = %+v, %v, want two account rows", warning, err)
	}
	view, err := store.Coverage(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	if view.Summary.AccountsRead != 1 || view.Summary.AccountsTotal != 4 {
		t.Fatalf("summary = %+v, want 1 of 4 read", view.Summary)
	}
	var notYet, failing CoverageRow
	for _, row := range view.NotRead {
		switch row.Detail {
		case AccountNotReadYet:
			notYet = row
		case string(GapCredentialsInvalid):
			failing = row
		}
	}
	if notYet.Source != AccountSource || !slices.Equal(notYet.Accounts, []string{missing, pending}) || !notYet.NeverRead || notYet.Outcome != model.OutcomeNotRead {
		t.Fatalf("not read yet row = %+v", notYet)
	}
	if !slices.Equal(failing.Accounts, []string{down}) || failing.NeverRead || failing.Hides == "" {
		t.Fatalf("failing account row = %+v", failing)
	}

	// Only the missing account configured: still a warning, never nil.
	alone, err := store.Warning(ctx, CoverageScope{ExpectedKnown: true, Expected: []ScopeAccount{{Account: missing}}})
	if err != nil || alone == nil || alone.NotRead != 1 {
		t.Fatalf("missing account warning = %+v, %v", alone, err)
	}
}

// A detail gap on a unit that committed is not "never read": its last good
// detail read is unknown. A unit that never read says so, and a failed unit
// with earlier data carries that data's time.
func TestCoverageDatesDetailGapsTruthfully(t *testing.T) {
	at := &clock{now: time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)}
	store := New(storage.NewMemory(), tenancy.DefaultOrgScope(), WithClock(at.Now))
	ctx := context.Background()
	mustCommit(t, store, model.Unit{Account: coverageAccounts[0], Region: region, Service: "sqs"},
		model.Gap{Reason: model.GapDenied, Operation: "GetQueueAttributes", Seen: 1, Total: 2},
		model.Gap{Reason: model.GapCapped, Operation: "GetQueueAttributes", Seen: 200, Total: 300})
	if err := store.RecordFailure(model.Unit{Account: coverageAccounts[0], Region: model.GlobalRegion, Service: "iam"}, "denied"); err != nil {
		t.Fatal(err)
	}
	committed := at.Now()
	mustCommit(t, store, model.Unit{Account: coverageAccounts[0], Region: region, Service: "ecs"})
	at.Advance(time.Hour)
	if err := store.RecordFailure(model.Unit{Account: coverageAccounts[0], Region: region, Service: "ecs"}, "denied"); err != nil {
		t.Fatal(err)
	}
	view, err := store.Coverage(ctx, CoverageScope{})
	if err != nil {
		t.Fatal(err)
	}
	detail, _ := findRow(view.NotRead, "sqs", "GetQueueAttributes")
	capped, _ := findRow(view.Capped, "sqs", "GetQueueAttributes")
	for name, row := range map[string]CoverageRow{"detail": detail, "capped": capped} {
		if row.Source == "" || row.NeverRead || !row.LastGoodAt.IsZero() {
			t.Fatalf("%s row = %+v, want an unknown last good read, not never read", name, row)
		}
	}
	if iam, _ := findRow(view.NotRead, "iam", ""); !iam.NeverRead {
		t.Fatalf("never read unit = %+v", iam)
	}
	if ecs, _ := findRow(view.NotRead, "ecs", ""); ecs.NeverRead || !ecs.LastGoodAt.Equal(committed) {
		t.Fatalf("failed unit with earlier data = %+v, want last good at %s", ecs, committed)
	}
}

// A row that mixes counted gaps with an uncounted one drops its counts, so
// it never reads "21 of 27" for four accounts when one is in neither number.
func TestCoverageMixedCountsDropTheCount(t *testing.T) {
	store := coverageStore(t)
	for index, id := range coverageAccounts {
		gap := model.Gap{Reason: model.GapDenied, Operation: "GetQueueAttributes", Seen: 7, Total: 9}
		if index == len(coverageAccounts)-1 {
			gap.Seen, gap.Total = 0, 0
		}
		mustCommit(t, store, model.Unit{Account: id, Region: region, Service: "sqs"}, gap)
	}
	mustCommit(t, store, model.Unit{Account: coverageAccounts[0], Region: region, Service: "elbv2"},
		model.Gap{Reason: model.GapCapped, Operation: "DescribeTargetHealth", Seen: 100, Total: 140})
	mustCommit(t, store, model.Unit{Account: coverageAccounts[1], Region: region, Service: "elbv2"},
		model.Gap{Reason: model.GapCapped, Operation: "DescribeTargetHealth"})
	view, err := store.Coverage(context.Background(), CoverageScope{})
	if err != nil {
		t.Fatal(err)
	}
	if row, _ := findRow(view.NotRead, "sqs", "GetQueueAttributes"); len(row.Accounts) != 4 || row.Seen != 0 || row.Total != 0 {
		t.Fatalf("mixed denial row = %+v, want no count", row)
	}
	if row, _ := findRow(view.Capped, "elbv2", "DescribeTargetHealth"); len(row.Accounts) != 2 || row.Seen != 0 || row.Total != 0 {
		t.Fatalf("mixed capped row = %+v, want no count", row)
	}
}

// An account whose selected Regions are all off is never read, and Regions
// that are off are not gaps: it raises no account row and no warning. A
// unit stored in a Region now off stays in the configured scope.
func TestCoverageAccountWithEveryRegionOffIsNotAGap(t *testing.T) {
	store := coverageStore(t)
	ctx := context.Background()
	off, mixed := coverageAccounts[0], coverageAccounts[1]
	mustCommit(t, store, model.Unit{Account: mixed, Region: region, Service: "sqs"})
	mustCommit(t, store, model.Unit{Account: mixed, Region: "eu-south-2", Service: "ecs"},
		model.Gap{Reason: model.GapDenied, Operation: "DescribeServices"})
	scope := CoverageScope{ExpectedKnown: true, Expected: []ScopeAccount{
		{Account: off, NotEnabled: []string{"ap-east-1"}},
		{Account: mixed, Regions: []string{region}, NotEnabled: []string{"eu-south-2"}},
	}}
	view, err := store.Coverage(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range view.NotRead {
		if row.Source == AccountSource {
			t.Fatalf("an account with every Region off is a gap: %+v", row)
		}
	}
	if row, listed := findRow(view.NotRead, "ecs", "DescribeServices"); !listed || !slices.Equal(row.Accounts, []string{mixed}) {
		t.Fatalf("a unit in a Region that is off dropped out: %+v", view.NotRead)
	}
	if view.NotGaps.RegionsNotEnabled != 2 || view.Summary.AccountsTotal != 2 {
		t.Fatalf("coverage = %+v", view)
	}

	alone := CoverageScope{ExpectedKnown: true, Expected: []ScopeAccount{{Account: off, NotEnabled: []string{"ap-east-1"}}}}
	if warning, err := store.Warning(ctx, alone); err != nil || warning != nil {
		t.Fatalf("warning = %+v, %v, want none", warning, err)
	}
}

// The Regions a scope reads are its accounts' selected Regions, those AWS
// reports off included, each once, within the Region filter; the global
// Region is not one.
func TestScopeRegionsCountsEachRegionOnce(t *testing.T) {
	scope := CoverageScope{Expected: []ScopeAccount{
		{Account: "123400000001", Regions: []string{"eu-west-1", model.GlobalRegion}, NotEnabled: []string{"ap-east-1"}},
		{Account: "123400000002", Regions: []string{"eu-west-1", "us-east-1"}},
	}}
	if got := scopeRegions(scope); strings.Join(got, ",") != "ap-east-1,eu-west-1,us-east-1" {
		t.Fatalf("regions = %v", got)
	}
	scope.Account, scope.Region = "123400000002", "us-east-1"
	if got := scopeRegions(scope); strings.Join(got, ",") != "us-east-1" {
		t.Fatalf("filtered regions = %v", got)
	}
}

// A source that read but kept its last judgement, because what the
// judging rests on is not current, reads as read: a note says when the
// judgement it kept was made and why, and no warning is raised. A failed
// read of the same source is still a Not read row.
func TestKeptJudgementIsANoteNotAGap(t *testing.T) {
	store := coverageStore(t)
	ctx := context.Background()
	account := coverageAccounts[0]
	unit := model.Unit{Account: account, Region: region, Service: "rds-events"}
	judgedAt := time.Date(2026, 11, 22, 8, 0, 0, 0, time.UTC)
	fact := model.DatabaseEventFact{Kind: "failover", Class: "unplanned", At: judgedAt.Add(-time.Hour)}
	item := fact.Health(account, region, model.ARN("aws", "rds", region, account, "db:orders"), "Failed over with no planned cause")
	kept := KeepJudgement(item, unit.Service, judgedAt, KeptInventoryNotCurrent)
	if again := KeepJudgement(kept, unit.Service, judgedAt.Add(time.Hour), KeptChangesNotRead); again.Ref != kept.Ref {
		t.Fatalf("keeping a kept item again changed it: %q, was %q", again.Ref, kept.Ref)
	}
	if read, ok := model.DatabaseEventFactOf(kept); !ok || read != (model.DatabaseEventFact{Kind: fact.Kind, Class: fact.Class, At: fact.At}) {
		t.Fatalf("kept item reads as %+v, %v; want the same fact", read, ok)
	}
	if _, err := store.Commit(unit, Candidate{Health: []model.Health{kept}}); err != nil {
		t.Fatal(err)
	}

	view, err := store.Coverage(ctx, CoverageScope{Account: account})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.NotRead) != 0 || view.Summary.NotRead != 0 {
		t.Fatalf("kept judgement: not read %+v; want none", view.NotRead)
	}
	want := CoverageNote{Source: "rds-events", Accounts: []string{account}, KeptFrom: judgedAt, Because: KeptInventoryNotCurrent,
		Note: "Judgement kept from 2026-11-22 08:00 UTC: database inventory not current."}
	if len(view.Notes) != 1 || !view.Notes[0].KeptFrom.Equal(want.KeptFrom) || view.Notes[0].Note != want.Note ||
		view.Notes[0].Source != want.Source || !slices.Equal(view.Notes[0].Accounts, want.Accounts) || view.Notes[0].Because != want.Because {
		t.Fatalf("notes = %+v; want %+v", view.Notes, want)
	}
	if line, err := store.Warning(ctx, CoverageScope{Account: account}); err != nil || line != nil {
		t.Fatalf("warning = %+v, %v; want none", line, err)
	}
	if other, err := store.Coverage(ctx, CoverageScope{Account: coverageAccounts[1]}); err != nil || len(other.Notes) != 0 {
		t.Fatalf("another account's notes = %+v, %v; want none", other.Notes, err)
	}

	// The events read itself fails: that is a Not read row and a warning,
	// and no note.
	if err := store.RecordFailure(unit, "denied"); err != nil {
		t.Fatal(err)
	}
	view, err = store.Coverage(ctx, CoverageScope{Account: account})
	if err != nil {
		t.Fatal(err)
	}
	if row, ok := findRow(view.NotRead, "rds-events", ""); !ok || row.Reason != model.GapDenied || len(view.Notes) != 0 {
		t.Fatalf("failed events read: not read %+v, notes %+v; want a denied rds-events row and no note", view.NotRead, view.Notes)
	}
	if line, err := store.Warning(ctx, CoverageScope{Account: account}); err != nil || line == nil || line.NotRead != 1 {
		t.Fatalf("failed events read: warning %+v, %v; want one source not read", line, err)
	}
}

// The not-set count has three states: unknown (null) before any unit has
// read, the sum of the units' counts once they have (a known zero is 0),
// and unknown again while a unit that has read has no count recorded. A
// failed read keeps the count of the read it keeps.
func TestCoverageCountsNotSetAnswers(t *testing.T) {
	store := coverageStore(t)
	ctx := context.Background()
	notSet := func() *int {
		t.Helper()
		view, err := store.Coverage(ctx, CoverageScope{})
		if err != nil {
			t.Fatal(err)
		}
		return view.NotGaps.NotSet
	}
	if got := notSet(); got != nil {
		t.Fatalf("not set before any read = %d, want unknown", *got)
	}
	s3 := model.Unit{Account: coverageAccounts[0], Region: model.GlobalRegion, Service: "s3"}
	vpc := model.Unit{Account: coverageAccounts[0], Region: region, Service: "vpc"}
	if _, err := store.Commit(vpc, Candidate{}); err != nil {
		t.Fatal(err)
	}
	if got := notSet(); got == nil || *got != 0 {
		t.Fatalf("not set after a read that found none = %v, want 0", got)
	}
	if _, err := store.Commit(s3, Candidate{NotSet: 3}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordFailure(s3, "throttled"); err != nil {
		t.Fatal(err)
	}
	if got := notSet(); got == nil || *got != 3 {
		t.Fatalf("not set = %v, want the 3 the kept read found", got)
	}
	// A unit that has read but holds no count (written before counts were
	// kept) makes the total unknown, never a short number.
	sqs := storage.AWSUnit{Account: coverageAccounts[1], Region: region, Service: "sqs"}
	if err := store.inventory.UpdateAWSSync(ctx, store.scope, sqs, nil, func(state *storage.AWSSyncState, _ bool) bool {
		state.State, state.LastGoodAt, state.AttemptedAt = string(model.SyncOK), time.Now(), time.Now()
		state.NotSet = nil
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if got := notSet(); got != nil {
		t.Fatalf("not set with an uncounted unit = %d, want unknown", *got)
	}
}

// A detection service AWS has on in the Regions that hold the workloads
// and off in the rest is never off for the whole account: its Off in AWS
// row names the Regions where it is off and those where it read on
// ("off in 16 of 18 Regions, on in 2"), so it can't contradict an issue
// the service raised in a Region where it is on. A service off in every
// Region names no Region on. The shape is a real account's: 18 Regions,
// GuardDuty on in two, Inspector on (and capped) in one, Access Analyzer
// in none.
func TestCoverageOffInAWSNamesItsRegions(t *testing.T) {
	store := coverageStore(t)
	account := coverageAccounts[0]
	regions := []string{"ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ap-south-1", "ap-southeast-1", "ap-southeast-2", "ap-southeast-5",
		"ca-central-1", "eu-central-1", "eu-north-1", "eu-west-1", "eu-west-2", "eu-west-3", "sa-east-1", "us-east-1", "us-east-2", "us-west-1", "us-west-2"}
	guardDutyOn := map[string]bool{"ap-southeast-1": true, "ap-southeast-5": true}
	off := model.Gap{Reason: model.GapNotEnabled}
	var guardDutyOff []string
	for _, name := range regions {
		if guardDutyOn[name] {
			mustCommit(t, store, model.Unit{Account: account, Region: name, Service: "guardduty"})
		} else {
			mustCommit(t, store, model.Unit{Account: account, Region: name, Service: "guardduty"}, off)
			guardDutyOff = append(guardDutyOff, name)
		}
		if name == "ap-southeast-5" {
			mustCommit(t, store, model.Unit{Account: account, Region: name, Service: "inspector"},
				model.Gap{Reason: model.GapCapped, Operation: "ListFindings", Seen: 4900})
		} else {
			mustCommit(t, store, model.Unit{Account: account, Region: name, Service: "inspector"}, off)
		}
		mustCommit(t, store, model.Unit{Account: account, Region: name, Service: "access-analyzer"}, off)
	}
	view, err := store.Coverage(context.Background(), CoverageScope{Expected: []ScopeAccount{{Account: account, Regions: regions}}, ExpectedKnown: true})
	if err != nil {
		t.Fatal(err)
	}
	guardDuty, ok := findRow(view.OffInAWS, "guardduty", "")
	if !ok || !slices.Equal(guardDuty.OffIn, guardDutyOff) || !slices.Equal(guardDuty.OnIn, []string{"ap-southeast-1", "ap-southeast-5"}) || guardDuty.Regions != 18 {
		t.Fatalf("guardduty row = %+v; want off in 16 of 18 Regions, on in ap-southeast-1 and ap-southeast-5", guardDuty)
	}
	inspector, ok := findRow(view.OffInAWS, "inspector", "")
	if !ok || len(inspector.OffIn) != 17 || !slices.Equal(inspector.OnIn, []string{"ap-southeast-5"}) || inspector.Regions != 18 {
		t.Fatalf("inspector row = %+v; want off in 17 of 18 Regions, on in ap-southeast-5", inspector)
	}
	if capped, ok := findRow(view.Capped, "inspector", "ListFindings"); !ok || capped.Seen != 4900 {
		t.Fatalf("inspector capped row = %+v; want 4,900 read", capped)
	}
	analyzer, ok := findRow(view.OffInAWS, "access-analyzer", "")
	if !ok || len(analyzer.OffIn) != 18 || len(analyzer.OnIn) != 0 || analyzer.Regions != 18 {
		t.Fatalf("access analyzer row = %+v; want off in every one of the 18 Regions", analyzer)
	}
}

// Across accounts, an Off in AWS row counts each Region once: on where the
// service is on in any account, off only where it is off in every account
// that read it.
func TestCoverageOffInAWSRegionsAcrossAccounts(t *testing.T) {
	store := coverageStore(t)
	off := model.Gap{Reason: model.GapNotEnabled}
	first, second := coverageAccounts[0], coverageAccounts[1]
	mustCommit(t, store, model.Unit{Account: first, Region: "eu-west-1", Service: "guardduty"})
	mustCommit(t, store, model.Unit{Account: first, Region: "eu-west-2", Service: "guardduty"}, off)
	mustCommit(t, store, model.Unit{Account: second, Region: "eu-west-1", Service: "guardduty"}, off)
	mustCommit(t, store, model.Unit{Account: second, Region: "eu-west-2", Service: "guardduty"}, off)
	view, err := store.Coverage(context.Background(), CoverageScope{})
	if err != nil {
		t.Fatal(err)
	}
	row, ok := findRow(view.OffInAWS, "guardduty", "")
	if !ok || !slices.Equal(row.OnIn, []string{"eu-west-1"}) || !slices.Equal(row.OffIn, []string{"eu-west-2"}) || row.Regions != 2 ||
		!slices.Equal(row.Accounts, []string{first, second}) {
		t.Fatalf("guardduty row = %+v; want on in eu-west-1, off in eu-west-2, 2 Regions", row)
	}
}

// A capped row's budget code comes from its causes: the floors' code when
// any cause says the budget is too small for the floors, the budget's when
// one says the budget limits or holds the reads, and none for a flood.
func TestCoverageRowBudgetCodeFollowsItsCauses(t *testing.T) {
	flood := "Most changes in eu-west-1 are denied CreateLogStream calls from one role (node)"
	for _, test := range []struct {
		name   string
		causes []string
		want   string
	}{
		{"a flood alone", []string{flood}, ""},
		{"the budget limits the reads", []string{flood + "; " + BudgetLimitsCause}, CoverageBudget},
		{"the backstop holds the reads", []string{"Writes in us-west-2 fill its polls; " + BudgetReachedCause, flood}, CoverageBudget},
		{"the floors alone are over", []string{flood + "; " + BudgetLimitsCause, "Writes in us-west-2 fill its polls; " + BudgetFloorsCause}, CoverageBudgetFloors},
	} {
		if got := budgetOf(test.causes); got != test.want {
			t.Errorf("%s: budget code %q; want %q", test.name, got, test.want)
		}
	}
}
