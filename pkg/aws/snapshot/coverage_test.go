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
// unit stored in a Region now off is no gap either, and the Region is not
// one the scope reads.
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
	// A unit stored in a Region now off is no gap: the Region has nothing
	// to read, so it leaves the account read in full.
	if row, listed := findRow(view.NotRead, "ecs", "DescribeServices"); listed {
		t.Fatalf("a unit in a Region that is off is a gap: %+v", row)
	}
	if view.NotGaps.RegionsNotEnabled != 2 || view.Summary.AccountsTotal != 2 || view.Summary.NotRead != 0 {
		t.Fatalf("coverage = %+v", view)
	}
	for _, state := range view.Accounts {
		if state.Account == mixed && (state.Read != AccountRead || !state.InventoryComplete) {
			t.Fatalf("an account read in full but for a Region that is off = %+v", state)
		}
	}
	if !slices.Equal(view.Regions, []string{region}) {
		t.Fatalf("regions = %v, want only the Region turned on", view.Regions)
	}
	if warning, err := store.Warning(ctx, scope); err != nil || warning != nil {
		t.Fatalf("warning = %+v, %v, want none", warning, err)
	}

	alone := CoverageScope{ExpectedKnown: true, Expected: []ScopeAccount{{Account: off, NotEnabled: []string{"ap-east-1"}}}}
	if warning, err := store.Warning(ctx, alone); err != nil || warning != nil {
		t.Fatalf("warning = %+v, %v, want none", warning, err)
	}
}

// The Regions a scope reads are its accounts' selected Regions they have
// turned on, each once, within the Region filter. A Region off in every
// account is left out, one off in only some stays, and one never read
// stays; the global Region is not one.
func TestScopeRegionsCountsEachRegionOnce(t *testing.T) {
	scope := CoverageScope{Expected: []ScopeAccount{
		{Account: "123400000001", Regions: []string{"eu-west-1", "me-south-1", "il-central-1", model.GlobalRegion}, NotEnabled: []string{"ap-east-1"}},
		{Account: "123400000002", Regions: []string{"eu-west-1", "us-east-1", "il-central-1"}},
	}}
	// me-south-1 was refused as not enabled; il-central-1 is off in one
	// account only.
	off := map[string]map[string]bool{"123400000001": {"ap-east-1": true, "me-south-1": true, "il-central-1": true}}
	if got := scopeRegions(scope, off); strings.Join(got, ",") != "eu-west-1,il-central-1,us-east-1" {
		t.Fatalf("regions = %v", got)
	}
	if got := scopeRegions(scope, nil); strings.Join(got, ",") != "eu-west-1,il-central-1,me-south-1,us-east-1" {
		t.Fatalf("regions with nothing known off = %v", got)
	}
	scope.Account, scope.Region = "123400000002", "us-east-1"
	if got := scopeRegions(scope, off); strings.Join(got, ",") != "us-east-1" {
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

// The per-Region account states from one read of the units are the ones
// a coverage read scoped to each Region gives.
func TestRegionCoverageMatchesCoveragePerRegion(t *testing.T) {
	store := coverageStore(t)
	ctx := context.Background()
	other := "eu-central-1"
	full, partial, missing := coverageAccounts[0], coverageAccounts[1], coverageAccounts[2]
	mustCommit(t, store, model.Unit{Account: full, Region: region, Service: "sqs"})
	mustCommit(t, store, model.Unit{Account: full, Region: other, Service: "sqs"})
	mustCommit(t, store, model.Unit{Account: partial, Region: region, Service: "sqs"})
	if err := store.RecordFailure(model.Unit{Account: partial, Region: other, Service: "sqs"}, "AccessDenied"); err != nil {
		t.Fatal(err)
	}
	expected := []ScopeAccount{{Account: full, Regions: []string{region, other}}, {Account: partial, Regions: []string{region, other}},
		{Account: missing, Regions: []string{other}}}
	got, err := store.RegionCoverage(ctx, expected)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("Regions = %+v; want %s and %s", got, region, other)
	}
	for _, each := range []string{region, other} {
		var selecting []ScopeAccount
		for _, entry := range expected {
			if slices.Contains(entry.Regions, each) {
				selecting = append(selecting, entry)
			}
		}
		view, err := store.Coverage(ctx, CoverageScope{Region: each, Expected: selecting, ExpectedKnown: true})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got[each], view.Accounts) {
			t.Errorf("%s: one read = %+v; coverage read = %+v", each, got[each], view.Accounts)
		}
	}
	if states := got[other]; len(states) != 3 || states[2].Read != AccountNotRead {
		t.Errorf("%s states = %+v; want the missing account not read", other, states)
	}
}

// An account whose every unit committed has its inventory read in full,
// even when a detail call was capped or denied: the account is partial,
// but its resource counts are not lower bounds. A unit that failed, is
// pending, or was denied whole leaves the inventory incomplete.
func TestCoverageInventoryCompleteIgnoresDetailGaps(t *testing.T) {
	store := coverageStore(t)
	ctx := context.Background()
	detail, failed, pending, whole := coverageAccounts[0], coverageAccounts[1], coverageAccounts[2], coverageAccounts[3]
	mustCommit(t, store, model.Unit{Account: detail, Region: region, Service: "sqs"},
		model.Gap{Account: detail, Region: region, Service: "sqs", Reason: model.GapCapped, Operation: "GetQueueAttributes", Seen: 50, Total: 80})
	mustCommit(t, store, model.Unit{Account: failed, Region: region, Service: "lambda"})
	if err := store.RecordFailure(model.Unit{Account: failed, Region: region, Service: "sqs"}, "Throttling"); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, store, model.Unit{Account: pending, Region: region, Service: "lambda"})
	if err := store.RecordPending([]model.Unit{{Account: pending, Region: region, Service: "sqs"}}); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, store, model.Unit{Account: whole, Region: region, Service: "lambda"},
		model.Gap{Account: whole, Region: region, Service: "lambda", Reason: model.GapDenied})
	var expected []ScopeAccount
	for _, account := range coverageAccounts {
		expected = append(expected, ScopeAccount{Account: account, Regions: []string{region}})
	}
	view, err := store.Coverage(ctx, CoverageScope{Expected: expected, ExpectedKnown: true})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{detail: true, failed: false, pending: false, whole: false}
	for _, state := range view.Accounts {
		if state.Read != AccountPartial {
			t.Errorf("%s read = %s; want partial", state.Account, state.Read)
		}
		if state.InventoryComplete != want[state.Account] {
			t.Errorf("%s inventory complete = %v; want %v", state.Account, state.InventoryComplete, want[state.Account])
		}
	}
}

// A Region where nothing has been read yet is not read for that account,
// even while its first read elsewhere is under way: a count there is not
// known, never 0. A Region a unit's read was refused in as not enabled has
// nothing to read: it is left out, never a not read Region.
func TestRegionCoverageRegionWithNothingReadIsNotRead(t *testing.T) {
	store := coverageStore(t)
	ctx := context.Background()
	optIn, unknown := "af-south-1", "me-south-1"
	account := coverageAccounts[0]
	mustCommit(t, store, model.Unit{Account: account, Region: region, Service: "sqs"})
	mustCommit(t, store, model.Unit{Account: account, Region: model.GlobalRegion, Service: "iam"})
	if err := store.RecordFailure(model.Unit{Account: account, Region: optIn, Service: "sqs"}, regionDisabledCode); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordPending([]model.Unit{{Account: account, Region: optIn, Service: "lambda"}, {Account: account, Region: unknown, Service: "lambda"}}); err != nil {
		t.Fatal(err)
	}
	// A read that only learns a service is off reads no inventory there.
	for _, at := range []string{optIn, unknown} {
		mustCommit(t, store, model.Unit{Account: account, Region: at, Service: "service-quotas"},
			model.Gap{Account: account, Region: at, Service: "service-quotas", Reason: model.GapNotEnabled, Operation: "GetServiceQuota"})
	}
	got, err := store.RegionCoverage(ctx, []ScopeAccount{{Account: account, Regions: []string{region, optIn, unknown}}})
	if err != nil {
		t.Fatal(err)
	}
	if states, listed := got[optIn]; listed {
		t.Errorf("%s = %+v; want left out, the Region is not enabled", optIn, states)
	}
	if states := got[unknown]; len(states) != 1 || states[0].Read != AccountNotRead || states[0].Reason == string(model.GapNotEnabled) {
		t.Errorf("%s = %+v; want not read: a Region never read is unknown, not off", unknown, states)
	}
	if states := got[region]; len(states) != 1 || states[0].Read == AccountNotRead {
		t.Errorf("%s = %+v; want read", region, states)
	}
}

// A unit that asked AWS nothing (its optional read off) is no read of its
// Region, though it commits a record: the Region stays not read, its count
// unknown, until a unit reads AWS there. The mark is never a gap, it is kept
// beside real detail gaps, the latest generation reports it, and a commit
// that differs from the last only in the mark is a new generation. A later
// real read of the same unit reads the Region.
func TestRegionCoverageUnitThatReadNothingIsNotARead(t *testing.T) {
	eachBackend(t, func(t *testing.T) {
		at := &clock{now: time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)}
		store := New(openBackend(t), tenancy.DefaultOrgScope(), WithClock(at.Now))
		ctx := context.Background()
		optIn := "af-south-1"
		account := coverageAccounts[0]
		mustCommit(t, store, model.Unit{Account: account, Region: model.GlobalRegion, Service: "iam"})
		if err := store.RecordFailure(model.Unit{Account: account, Region: optIn, Service: "sqs"}, "Throttling"); err != nil {
			t.Fatal(err)
		}
		hub := model.Unit{Account: account, Region: optIn, Service: "security-hub"}
		record := model.Resource{ARN: "arn:aws:security-hub:" + optIn + ":" + account + ":status", Service: "security-hub", Type: model.SettingType,
			Account: account, Region: optIn, Name: "status", State: "optional_off"}
		denied := model.Gap{Account: account, Region: optIn, Service: "security-hub", Reason: model.GapDenied, Operation: "GetFindings"}
		expected := []ScopeAccount{{Account: account, Regions: []string{optIn}}}
		check := func(name string, wantGaps int) {
			t.Helper()
			got, err := store.RegionCoverage(ctx, expected)
			if err != nil {
				t.Fatal(err)
			}
			if states := got[optIn]; len(states) != 1 || states[0].Read != AccountNotRead || states[0].InventoryComplete {
				t.Errorf("%s: %s = %+v; want not read, inventory not complete", name, optIn, states)
			}
			statuses, err := store.Sync(ctx, Query{Account: account, Service: "security-hub"})
			if err != nil || len(statuses) != 1 {
				t.Fatalf("%s: statuses = %+v, %v", name, statuses, err)
			}
			status := statuses[0]
			if !status.ReadNothing || !status.HasData || len(status.Sync.Gaps) != wantGaps {
				t.Errorf("%s: security hub status = %+v; want read nothing, data held, %d gaps", name, status, wantGaps)
			}
			for _, gap := range status.Sync.Gaps {
				if gap.Reason == readNothingMark {
					t.Errorf("%s: the read-nothing mark is reported as a gap: %+v", name, status.Sync.Gaps)
				}
			}
			current, _, ok, err := store.Current(ctx, hub)
			if err != nil || !ok || !current.ReadNothing || len(current.DetailGaps) != wantGaps {
				t.Errorf("%s: current generation = %+v, %v, %v; want read nothing, %d gaps", name, current, ok, err, wantGaps)
			}
		}

		if _, err := store.Commit(hub, Candidate{Resources: []model.Resource{record}, ReadNothing: true}); err != nil {
			t.Fatal(err)
		}
		check("mark alone", 0)
		if _, err := store.Commit(hub, Candidate{Resources: []model.Resource{record}, DetailGaps: []model.Gap{denied}, ReadNothing: true}); err != nil {
			t.Fatal(err)
		}
		check("mark with a detail gap", 1)

		// The same data with only the mark dropped is a real read: a new
		// generation, and the Region is read.
		marked, err := store.Commit(hub, Candidate{Resources: []model.Resource{record}, ReadNothing: true})
		if err != nil {
			t.Fatal(err)
		}
		read, err := store.Commit(hub, Candidate{Resources: []model.Resource{record}})
		if err != nil {
			t.Fatal(err)
		}
		if read.Seq == marked.Seq || read.Digest == marked.Digest {
			t.Errorf("a commit differing only in the mark kept generation %d (digest %s); want a new one", marked.Seq, marked.Digest)
		}
		if current, _, ok, err := store.Current(ctx, hub); err != nil || !ok || current.ReadNothing || current.Seq != read.Seq {
			t.Errorf("current generation after a real read = %+v, %v, %v; want generation %d, not read nothing", current, ok, err, read.Seq)
		}
		got, err := store.RegionCoverage(ctx, expected)
		if err != nil {
			t.Fatal(err)
		}
		if states := got[optIn]; len(states) != 1 || states[0].Read == AccountNotRead {
			t.Errorf("%s after a real read = %+v; want read", optIn, states)
		}
	})
}

// Only a gap on a call the catalog declares enrichment-only keeps the
// inventory complete. Route 53 zones past the cap, a record page cap, a
// failed zone list and a call nobody declared all leave resources out.
func TestCoverageInventoryFailsClosedOnUndeclaredCalls(t *testing.T) {
	for _, c := range []struct {
		name     string
		service  string
		gap      model.Gap
		complete bool
	}{
		{"zones past the cap", "route53", model.Gap{Reason: model.GapCapped, Operation: "ListResourceRecordSets", Seen: 50, Total: 80}, false},
		{"a record page cap", "route53", model.Gap{Reason: model.GapCapped, Operation: "ListResourceRecordSets", Seen: 3000}, false},
		{"a failed zone list", "route53", model.Gap{Reason: model.GapDenied, Operation: "ListHostedZones"}, false},
		{"an undeclared call", "lambda", model.Gap{Reason: model.GapCapped, Operation: "DescribeWidgets", Seen: 1, Total: 2}, false},
		{"an enrichment call capped", "s3", model.Gap{Reason: model.GapCapped, Operation: "GetPublicAccessBlock", Seen: 100, Total: 140}, true},
		{"an enrichment call denied", "acm", model.Gap{Reason: model.GapDenied, Operation: "DescribeCertificate"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := coverageStore(t)
			account := coverageAccounts[0]
			gap := c.gap
			gap.Account, gap.Region, gap.Service = account, region, c.service
			mustCommit(t, store, model.Unit{Account: account, Region: region, Service: c.service}, gap)
			view, err := store.Coverage(context.Background(), CoverageScope{Expected: []ScopeAccount{{Account: account, Regions: []string{region}}},
				ExpectedKnown: true})
			if err != nil {
				t.Fatal(err)
			}
			if len(view.Accounts) != 1 || view.Accounts[0].InventoryComplete != c.complete {
				t.Errorf("accounts = %+v; want inventory complete %v", view.Accounts, c.complete)
			}
		})
	}
}

// A source that lists no resources of its own (AWS Health, the credential
// report, function URL settings) leaves the inventory complete when it is
// not read, whole or in part, in the account and in each Region. A source
// that lists resources and was not read still leaves it incomplete.
func TestCoverageInventoryCompleteWhenOnlyNonListingSourcesAreNotRead(t *testing.T) {
	for _, c := range []struct {
		name     string
		listing  func(t *testing.T, store *Store, account string)
		complete bool
	}{
		{"every listing source read", func(*testing.T, *Store, string) {}, true},
		{"a listing source denied whole", func(t *testing.T, store *Store, account string) {
			mustCommit(t, store, model.Unit{Account: account, Region: region, Service: "lambda"},
				model.Gap{Account: account, Region: region, Service: "lambda", Reason: model.GapDenied})
		}, false},
		{"a listing source failing", func(t *testing.T, store *Store, account string) {
			if err := store.RecordFailure(model.Unit{Account: account, Region: model.GlobalRegion, Service: "iam"}, "denied"); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := coverageStore(t)
			ctx := context.Background()
			account := coverageAccounts[0]
			mustCommit(t, store, model.Unit{Account: account, Region: region, Service: "lambda"})
			mustCommit(t, store, model.Unit{Account: account, Region: model.GlobalRegion, Service: "iam"})
			if err := store.RecordFailure(model.Unit{Account: account, Region: model.GlobalRegion, Service: "aws-health"}, "not_on_plan"); err != nil {
				t.Fatal(err)
			}
			mustCommit(t, store, model.Unit{Account: account, Region: model.GlobalRegion, Service: "credential-report"},
				model.Gap{Account: account, Region: model.GlobalRegion, Service: "credential-report", Reason: model.GapOptionalOff,
					Operation: "GenerateCredentialReport"})
			mustCommit(t, store, model.Unit{Account: account, Region: region, Service: "lambda-urls"},
				model.Gap{Account: account, Region: region, Service: "lambda-urls", Reason: model.GapDenied, Operation: "ListFunctionUrlConfigs"})
			c.listing(t, store, account)
			expected := []ScopeAccount{{Account: account, Regions: []string{region}}}
			view, err := store.Coverage(ctx, CoverageScope{Expected: expected, ExpectedKnown: true})
			if err != nil {
				t.Fatal(err)
			}
			if len(view.Accounts) != 1 || view.Accounts[0].InventoryComplete != c.complete {
				t.Errorf("accounts = %+v; want inventory complete %v", view.Accounts, c.complete)
			}
			perRegion, err := store.RegionCoverage(ctx, expected)
			if err != nil {
				t.Fatal(err)
			}
			if states := perRegion[region]; len(states) != 1 || states[0].InventoryComplete != c.complete {
				t.Errorf("%s = %+v; want inventory complete %v", region, states, c.complete)
			}
			// The sources not read are still named: Coverage hides nothing.
			sources := map[string]model.GapReason{}
			for _, row := range view.NotRead {
				sources[row.Source] = row.Reason
			}
			if sources["aws-health"] != model.GapNotOnPlan || sources["credential-report"] != model.GapOptionalOff ||
				sources["lambda-urls"] != model.GapDenied {
				t.Errorf("not read rows = %+v; want Health not on plan, the credential report optional data off, function URLs denied", view.NotRead)
			}
		})
	}
}

// A read that listed resources reads its Region even when one of its calls
// is off there; a read that listed nothing and was told only that
// something is off reads nothing.
func TestRegionCoverageCountsOnlyReadsThatListed(t *testing.T) {
	store := coverageStore(t)
	ctx := context.Background()
	account := coverageAccounts[0]
	mustCommit(t, store, model.Unit{Account: account, Region: model.GlobalRegion, Service: "iam"})
	if _, err := store.Commit(model.Unit{Account: account, Region: region, Service: "ec2"}, Candidate{
		Resources: []model.Resource{{ARN: "arn:aws:ec2:" + region + ":" + account + ":instance/i-1", Service: "ec2", Type: "instance", Account: account,
			Region: region, Name: "i-1"}},
		DetailGaps: []model.Gap{{Account: account, Region: region, Service: "ec2", Reason: model.GapNotEnabled, Operation: "DescribeInstanceStatus"}},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := store.RegionCoverage(ctx, []ScopeAccount{{Account: account, Regions: []string{region}}})
	if err != nil {
		t.Fatal(err)
	}
	if states := got[region]; len(states) != 1 || states[0].Read == AccountNotRead {
		t.Errorf("%s = %+v; want read: the unit listed an instance", region, states)
	}
}

// AWS refuses a call as needing opt-in in a Region that is on too, so one
// such refusal does not turn the Region off: a sibling denied or throttled
// keeps it on and its gaps real. Only when every unit attempted there was
// refused that way (units not attempted yet aside) is the Region off.
func TestRegionsOffNeedsEveryAttemptedUnitRefused(t *testing.T) {
	const (
		accountID = "111122223333"
		regionID  = "eu-west-1"
	)
	at := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	unit := func(service, code string) storage.AWSUnitStatus {
		return storage.AWSUnitStatus{Unit: storage.AWSUnit{Account: accountID, Region: regionID, Service: service},
			Sync: storage.AWSSyncState{State: "failed", AttemptedAt: at, ErrorCode: code}}
	}
	pending := storage.AWSUnitStatus{Unit: storage.AWSUnit{Account: accountID, Region: regionID, Service: "s3"},
		Sync: storage.AWSSyncState{State: "pending"}}
	scope := []ScopeAccount{{Account: accountID, Regions: []string{regionID}}}
	cases := []struct {
		name  string
		units []storage.AWSUnitStatus
		off   bool
	}{
		{"opt-in refusal beside denied and throttled", []storage.AWSUnitStatus{unit("ec2", "region_disabled"), unit("lambda", "denied"), unit("rds", "throttled")}, false},
		{"opt-in refusal beside denied", []storage.AWSUnitStatus{unit("ec2", "region_disabled"), unit("lambda", "denied")}, false},
		{"every attempted unit refused", []storage.AWSUnitStatus{unit("ec2", "region_disabled"), unit("lambda", "region_disabled"), unit("rds", "region_disabled"), pending}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RegionsOff(scope, tc.units)[accountID][regionID]; got != tc.off {
				t.Fatalf("off = %v, want %v", got, tc.off)
			}
		})
	}
	if !RegionsOff([]ScopeAccount{{Account: accountID, NotEnabled: []string{regionID}}}, []storage.AWSUnitStatus{unit("lambda", "denied")})[accountID][regionID] {
		t.Fatal("a Region Settings confirmed not enabled is not off")
	}
}

// A source read once per account, here AWS Health not on the support
// plan, is no gap of any one Region: it adds no Region to the Regions with
// a gap of their own, while a Region whose own unit was capped is listed.
// The per-Region read state and the Coverage rows still carry the
// account-wide gap.
func TestRegionsWithOwnGapsLeaveOutAccountWideGaps(t *testing.T) {
	store := coverageStore(t)
	ctx := context.Background()
	account := coverageAccounts[0]
	clean, capped, off := "eu-central-1", "ap-southeast-5", "me-south-1"
	mustCommit(t, store, model.Unit{Account: account, Region: region, Service: "ec2"})
	mustCommit(t, store, model.Unit{Account: account, Region: clean, Service: "ec2"})
	mustCommit(t, store, model.Unit{Account: account, Region: capped, Service: "lambda"},
		model.Gap{Reason: model.GapDenied, Operation: "ListFunctionUrlConfigs", Seen: 1, Total: 3})
	if err := store.RecordFailure(model.Unit{Account: account, Region: model.GlobalRegion, Service: "aws-health"}, "not_on_plan"); err != nil {
		t.Fatal(err)
	}
	expected := []ScopeAccount{{Account: account, Regions: []string{region, clean, capped, off}, NotEnabled: []string{off}}}

	got, err := store.RegionsWithOwnGaps(ctx, expected)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{capped}; !slices.Equal(got, want) {
		t.Errorf("Regions with a gap of their own = %v; want %v, never a Region whose only gap is the account-wide AWS Health read", got, want)
	}

	perRegion, err := store.RegionCoverage(ctx, expected)
	if err != nil {
		t.Fatal(err)
	}
	for _, each := range []string{region, clean} {
		if accounts := perRegion[each]; len(accounts) != 1 || accounts[0].Read == AccountRead {
			t.Errorf("%s read state = %+v; want the account-wide gap to keep it partial", each, accounts)
		}
	}
	view, err := store.Coverage(ctx, CoverageScope{Region: clean, Expected: expected, ExpectedKnown: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := findRow(view.NotRead, "aws-health", ""); !ok {
		t.Errorf("Coverage in %s not read = %+v; want the AWS Health row", clean, view.NotRead)
	}

	none, err := store.RegionsWithOwnGaps(ctx, nil)
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("no accounts = %v, %v; want an empty list", none, err)
	}
}
