package issues

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// deployRule finds every public bucket like severityRule, as a transient
// rule: a target group mid-deploy looks the same to the evaluator.
type deployRule struct{ severityRule }

func (deployRule) ConfirmInputs() []Input { return []Input{{Service: "s3"}} }

func deployRules() *Registry {
	rules := NewRegistry()
	if err := rules.Register(&deployRule{severityRule{testRule{id: testRuleID, kind: KindReliability, inputs: []Input{{Service: "s3"}}}}}); err != nil {
		panic(err)
	}
	return rules
}

// deployReplica is one replica of the transient rule over provider. Each
// replica is its own evaluator, as a process is.
func deployReplica(t *testing.T, provider storage.Provider, scope tenancy.OrgScope, source Source, now *clock) *alerting {
	t.Helper()
	sink := &recordingSink{}
	alerter, err := NewAlerter(provider, scope, sink, WithAlertClock(now.Now))
	if err != nil {
		t.Fatal(err)
	}
	evaluator, err := NewEvaluator(provider, scope, source, WithRules(deployRules()), WithClock(now.Now), WithMinInterval(0),
		WithAfterEvaluate(func(ctx context.Context, report Report) { _ = alerter.Pump(ctx, report) }))
	if err != nil {
		t.Fatal(err)
	}
	return &alerting{evaluator: evaluator, alerter: alerter, sink: sink}
}

// A target group that flaps through a deploy opens nothing: 100 cycles
// that alternate found and gone, five minutes apart, raise no issue, no
// alert and nothing the queue counts, on replicas that take turns and a
// restart. An outage seen on three evaluations five minutes apart opens
// exactly one issue and sends one alert.
func TestTransientFindingsNeedTwoEvaluationsApart(t *testing.T) {
	for _, set := range replicaBackends(t) {
		t.Run(set.name, func(t *testing.T) {
			scope := tenancy.NewOrgScope(uniqueOrg("pending"))
			assessedBefore(t, set.a, scope, deployRules(), testAccount)
			source := newFakeSource(testAccount)
			now := &clock{now: start}
			// Each cycle reads AWS afresh: the view is observed now.
			source.clock = now.Now
			replicas := []*alerting{deployReplica(t, set.a, scope, source, now), deployReplica(t, set.b, scope, source, now)}
			store, _ := storage.AWSIssuesOf(set.a)
			for cycle := range 100 {
				if cycle%2 == 0 {
					source.public(testAccount, "1", "checkout-tg")
				} else {
					source.public(testAccount, "1")
				}
				if cycle == 50 {
					// A restart halfway: the pending mark is read back
					// from storage.
					replicas[0] = deployReplica(t, set.restart(t), scope, source, now)
				}
				replicas[cycle%2].evaluate(t)
				now.Add(ConfirmAfter)
			}
			records, err := store.AWSIssues(context.Background(), scope, storage.AWSIssueQuery{})
			if err != nil || len(records) != 0 {
				t.Fatalf("100 flapping cycles stored %d issues (%v); want none", len(records), err)
			}
			counts, _ := store.AWSIssueCounts(context.Background(), scope, storage.AWSIssueQuery{})
			if len(counts) != 0 {
				t.Fatalf("100 flapping cycles counted %+v; want nothing", counts)
			}
			for _, replica := range replicas {
				if sent, digests := replica.sink.alerts(); len(sent)+len(digests) != 0 {
					t.Fatalf("flapping cycles alerted: %d alerts, %d digests", len(sent), len(digests))
				}
			}

			for evaluation := range 3 {
				source.public(testAccount, "1", "checkout-tg")
				replicas[evaluation%2].evaluate(t)
				if evaluation == 0 {
					if pending, _ := store.AWSIssuePending(context.Background(), scope, testAccount); len(pending) != 1 {
						t.Fatalf("pending marks after the first sighting = %d; want one", len(pending))
					}
					if records, _ := store.AWSIssues(context.Background(), scope, storage.AWSIssueQuery{}); len(records) != 0 {
						t.Fatalf("the first sighting listed %d issues; want none", len(records))
					}
				}
				now.Add(ConfirmAfter)
			}
			records, err = store.AWSIssues(context.Background(), scope, storage.AWSIssueQuery{})
			if err != nil || len(records) != 1 || records[0].State != string(StateOpen) {
				t.Fatalf("a 3-evaluation outage stored %+v (%v); want one open issue", records, err)
			}
			if pending, _ := store.AWSIssuePending(context.Background(), scope, testAccount); len(pending) != 0 {
				t.Fatalf("the pending mark outlived the opening: %+v", pending)
			}
			alerts := 0
			for _, replica := range replicas {
				sent, _ := replica.sink.alerts()
				alerts += len(sent)
			}
			if alerts != 1 {
				t.Fatalf("a 3-evaluation outage sent %d alerts; want one", alerts)
			}
		})
	}
}

// Seen again sooner than ConfirmAfter, a transient finding stays pending;
// a complete read that misses it drops the mark; a read that is not
// complete keeps it. Found on the rule's first read, it opens as existed
// when first read, in the first-read summary.
func TestPendingMarkRules(t *testing.T) {
	outcome := func(assessment Assessment, at time.Time, findings ...Finding) []RuleOutcome {
		return []RuleOutcome{{Rule: testRuleID, Kind: KindReliability, Assessment: assessment, ObservedAt: at, Transient: true, Findings: findings}}
	}
	finding := Finding{Owner: "arn:aws:s3:::checkout-tg", Region: "eu-west-1", Severity: SeverityCritical, Title: "No healthy targets",
		Material: Material{"target_group": "checkout-tg"}}
	id := IssueID(testRuleID, finding.Owner)
	first := Advance(Cycle{Account: testAccount, Now: start, Outcomes: []RuleOutcome{{Rule: testRuleID, Kind: KindReliability,
		Assessment: AssessComplete, Baseline: true, ObservedAt: start, Transient: true, Findings: []Finding{finding}}}})
	if len(first.Changes) != 0 || len(first.Pend) != 1 || !first.Pend[0].FirstRead {
		t.Fatalf("first sighting = %+v; want one pending mark from the first read and no change", first)
	}
	pending := map[string]PendingMark{id: first.Pend[0]}
	soon := Advance(Cycle{Account: testAccount, Now: start.Add(ConfirmAfter - time.Second), Pending: pending, Outcomes: outcome(AssessComplete, start.Add(ConfirmAfter-time.Second), finding)})
	if len(soon.Changes) != 0 || len(soon.Pend) != 0 || len(soon.Unpend) != 0 {
		t.Fatalf("seen again too soon = %+v; want the mark kept and nothing opened", soon)
	}
	partial := Advance(Cycle{Account: testAccount, Now: start.Add(time.Minute), Pending: pending, Outcomes: outcome(AssessPartial, start.Add(time.Minute))})
	if len(partial.Unpend) != 0 {
		t.Fatalf("a capped read dropped the mark: %+v", partial)
	}
	gone := Advance(Cycle{Account: testAccount, Now: start.Add(time.Minute), Pending: pending, Outcomes: outcome(AssessComplete, start.Add(time.Minute))})
	if len(gone.Unpend) != 1 || gone.Unpend[0] != id || len(gone.Changes) != 0 {
		t.Fatalf("a complete read without it = %+v; want the mark dropped", gone)
	}
	confirmed := Advance(Cycle{Account: testAccount, Now: start.Add(ConfirmAfter), Pending: pending, Outcomes: outcome(AssessComplete, start.Add(ConfirmAfter), finding)})
	if len(confirmed.Changes) != 1 || len(confirmed.Unpend) != 1 {
		t.Fatalf("confirmed = %+v; want one opening and the mark dropped", confirmed)
	}
	if events := confirmed.Changes[0].Events; len(events) != 1 || events[0].Kind != EventOpened ||
		events[0].Detail != "existed when first read; confirmed by the next read" || !confirmed.LateFirstRead {
		t.Fatalf("a finding first seen on the first read opened with %+v (late first read %v); want existed when first read, confirmed later",
			events, confirmed.LateFirstRead)
	}
}

// A rule whose input AWS denied is not assessed, with the permission to
// add: it raises nothing, resolves nothing, says so on every read of the
// page, and logs nothing however many evaluations run.
func TestDeniedInputIsNotAssessedWithThePermissionToAdd(t *testing.T) {
	provider := storage.NewMemory()
	scope := tenancy.DefaultOrgScope()
	source := newFakeSource(testAccount)
	source.public(testAccount, "1", "docs-site")
	now := &clock{now: start}
	lines := &logLines{}
	rules := publicBucketRules()
	evaluator, err := NewEvaluator(provider, scope, source, WithRules(rules), WithClock(now.Now), WithLogger(lines.logf))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evaluator.Evaluate(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The read role loses s3 detail reads: the old reader policy.
	denied := &deniedSource{fakeSource: source, gaps: []model.Gap{{Account: testAccount, Region: "eu-west-1", Service: "s3",
		Operation: "GetBucketPolicy", Reason: model.GapDenied}}}
	source.read(testAccount, "s3", "eu-west-1", ReadNotRead)
	evaluator, _ = NewEvaluator(provider, scope, denied, WithRules(rules), WithClock(now.Now), WithLogger(lines.logf))
	source.public(testAccount, "2", "docs-site", "new-bucket")
	for range 3 {
		now.Add(time.Minute)
		report, err := evaluator.Evaluate(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		missing := report.Accounts[0].NotAssessed
		if len(missing) == 0 || len(missing[len(missing)-1].Add) == 0 {
			t.Fatalf("not assessed = %+v; want the permission to add", missing)
		}
		for _, change := range report.Accounts[0].Changes {
			if change.Issue.State == StateResolved || change.Before == nil {
				t.Fatalf("a rule that is not assessed changed %s to %s", change.Issue.Owner, change.Issue.State)
			}
		}
	}
	store, _ := storage.AWSIssuesOf(provider)
	records, _ := store.AWSIssues(context.Background(), scope, storage.AWSIssueQuery{})
	if len(records) != 1 || records[0].State != string(StateOpen) || records[0].Confirm != string(CantConfirm) {
		t.Fatalf("issues = %+v; want the one open issue, can't confirm, and no new one", records)
	}
	page, err := NotAssessedNow(context.Background(), denied, rules, nil)
	if err != nil || len(page) != 1 || len(page[0].NotAssessed) == 0 {
		t.Fatalf("not assessed now = %+v, %v", page, err)
	}
	if add := page[0].NotAssessed[0].Add; len(add) == 0 || !strings.HasPrefix(add[0], "s3:") {
		t.Fatalf("the page names %v to add; want the s3 action", add)
	}
	if logged := lines.all(); len(logged) != 0 {
		t.Fatalf("a denied input logged %q; want nothing", logged)
	}
}

// deniedSource is fakeSource with gaps in its views.
type deniedSource struct {
	*fakeSource
	gaps []model.Gap
}

func (source *deniedSource) View(ctx context.Context, account string) (View, error) {
	view, err := source.fakeSource.View(ctx, account)
	if err != nil {
		return View{}, err
	}
	data := view.Data()
	data.Gaps = append(data.Gaps, source.gaps...)
	return NewView(data), nil
}

// One observation evaluated many times never confirms itself: the
// evaluator's clock moves on, the read does not.
func TestOneObservationNeverConfirmsItself(t *testing.T) {
	provider := storage.NewMemory()
	scope := tenancy.DefaultOrgScope()
	assessedBefore(t, provider, scope, deployRules(), testAccount)
	source := newFakeSource(testAccount)
	now := &clock{now: start}
	source.public(testAccount, "1", "checkout-tg")
	replica := deployReplica(t, provider, scope, source, now)
	for range 10 {
		replica.evaluate(t)
		now.Add(ConfirmAfter)
	}
	store, _ := storage.AWSIssuesOf(provider)
	if records, _ := store.AWSIssues(context.Background(), scope, storage.AWSIssueQuery{}); len(records) != 0 {
		t.Fatalf("one read evaluated 10 times opened %d issues; want none", len(records))
	}
	source.clock = now.Now
	source.public(testAccount, "1", "checkout-tg")
	replica.evaluate(t)
	if records, _ := store.AWSIssues(context.Background(), scope, storage.AWSIssueQuery{}); len(records) != 0 {
		t.Fatalf("a fresh read after a stale first one opened %d issues; want it to start over", len(records))
	}
	now.Add(ConfirmAfter)
	source.public(testAccount, "1", "checkout-tg")
	replica.evaluate(t)
	if records, _ := store.AWSIssues(context.Background(), scope, storage.AWSIssueQuery{}); len(records) != 1 {
		t.Fatalf("two fresh reads %s apart opened %d issues; want one", ConfirmAfter, len(records))
	}
}

// A mark kept by reads that were not complete goes stale after
// ConfirmWindow: a sighting weeks later is a new first sighting, not a
// confirmation.
func TestStaleMarkStartsOver(t *testing.T) {
	finding := Finding{Owner: "arn:aws:s3:::checkout-tg", Region: "eu-west-1", Severity: SeverityCritical, Title: "No healthy targets",
		Material: Material{"target_group": "checkout-tg"}}
	id := IssueID(testRuleID, finding.Owner)
	outcome := func(assessment Assessment, at time.Time, findings ...Finding) []RuleOutcome {
		return []RuleOutcome{{Rule: testRuleID, Kind: KindReliability, Assessment: assessment, ObservedAt: at, Transient: true, Findings: findings}}
	}
	first := Advance(Cycle{Account: testAccount, Now: start, Outcomes: outcome(AssessComplete, start, finding)})
	pending := map[string]PendingMark{id: first.Pend[0]}
	for day := 1; day <= 14; day++ {
		at := start.Add(time.Duration(day) * 24 * time.Hour)
		if capped := Advance(Cycle{Account: testAccount, Now: at, Pending: pending, Outcomes: outcome(AssessPartial, at)}); len(capped.Unpend) != 0 {
			t.Fatalf("a capped read dropped the mark: %+v", capped)
		}
	}
	later := start.Add(15 * 24 * time.Hour)
	blip := Advance(Cycle{Account: testAccount, Now: later, Pending: pending, Outcomes: outcome(AssessComplete, later, finding)})
	if len(blip.Changes) != 0 || len(blip.Unpend) != 1 || len(blip.Pend) != 1 || !blip.Pend[0].FirstAt.Equal(later) {
		t.Fatalf("a sighting after a stale mark = %+v; want the mark replaced and nothing opened", blip)
	}
	within := Advance(Cycle{Account: testAccount, Now: start.Add(MinConfirmWindow), Pending: pending, Outcomes: outcome(AssessComplete, start.Add(MinConfirmWindow), finding)})
	if len(within.Changes) != 1 {
		t.Fatalf("a sighting at the end of the window = %+v; want it confirmed", within)
	}
}

// targetGroupRule finds an unhealthy target group: it reads the target
// health (elbv2, read on the health cadence) and the VPC inventory (vpc,
// read every few hours), and confirms on the health read only.
type targetGroupRule struct{}

func (targetGroupRule) ID() string      { return "target-group-unhealthy" }
func (targetGroupRule) Kind() Kind      { return KindReliability }
func (targetGroupRule) Inputs() []Input { return []Input{{Service: "elbv2"}, {Service: "vpc"}} }
func (targetGroupRule) ConfirmInputs() []Input {
	return []Input{{Service: "elbv2"}}
}
func (targetGroupRule) Evaluate(view View) []Finding {
	return []Finding{{Owner: "arn:aws:elasticloadbalancing:eu-west-1:" + view.Account() + ":targetgroup/checkout/1", Region: "eu-west-1",
		Severity: SeverityCritical, Title: "Target group checkout has no healthy targets", Material: Material{"target_group": "checkout"}}}
}

// cadenceSource serves one account whose target group is down, with each
// input read at its own time.
type cadenceSource struct {
	mu     sync.Mutex
	readAt map[string]time.Time
	asOf   time.Time
}

func (source *cadenceSource) Accounts(context.Context) ([]string, error) {
	return []string{testAccount}, nil
}

func (source *cadenceSource) View(_ context.Context, account string) (View, error) {
	source.mu.Lock()
	defer source.mu.Unlock()
	data := ViewData{Account: account, AsOf: source.asOf, ReadAt: map[ReadKey]time.Time{},
		Reads: map[ReadKey]Read{{Service: "elbv2", Region: "eu-west-1"}: ReadOK, {Service: "vpc", Region: "eu-west-1"}: ReadOK}}
	for service, at := range source.readAt {
		data.ReadAt[ReadKey{Service: service, Region: "eu-west-1"}] = at
	}
	return NewView(data), nil
}

func (source *cadenceSource) read(service string, at time.Time) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.readAt[service], source.asOf = at, at
}

// openedIssues runs an evaluator of the target-group rule over source,
// evaluating every step while read is called for each, and counts the
// issues it opened.
func openedIssues(t *testing.T, cadence time.Duration, steps int, step time.Duration, read func(source *cadenceSource, at time.Time)) int {
	t.Helper()
	provider := storage.NewMemory()
	rules := NewRegistry()
	if err := rules.Register(targetGroupRule{}); err != nil {
		t.Fatal(err)
	}
	assessedBefore(t, provider, tenancy.DefaultOrgScope(), rules, testAccount)
	now := &clock{now: start}
	source := &cadenceSource{readAt: map[string]time.Time{}}
	evaluator, err := NewEvaluator(provider, tenancy.DefaultOrgScope(), source, WithRules(rules), WithClock(now.Now), WithMinInterval(0),
		WithCadence(func(service string) time.Duration {
			if service == "elbv2" {
				return cadence
			}
			return 6 * time.Hour
		}))
	if err != nil {
		t.Fatal(err)
	}
	for range steps {
		read(source, now.Now())
		if _, err := evaluator.Evaluate(context.Background()); err != nil {
			t.Fatal(err)
		}
		now.Add(step)
	}
	store, _ := storage.AWSIssuesOf(provider)
	records, _ := store.AWSIssues(context.Background(), tenancy.DefaultOrgScope(), storage.AWSIssueQuery{})
	return len(records)
}

// A slow input never holds confirmation back: target health read every 2
// minutes and the VPC every 6 hours, an outage the health reads see twice
// opens exactly one issue.
func TestConfirmationFollowsTheConfirmingInputOnly(t *testing.T) {
	opened := openedIssues(t, 2*time.Minute, 200, 2*time.Minute, func(source *cadenceSource, at time.Time) {
		source.read("elbv2", at)
		if at.Equal(start) {
			source.read("vpc", at)
		}
	})
	if opened != 1 {
		t.Fatalf("opened %d issues over 200 evaluations; want exactly one", opened)
	}
}

// A confirming input with no read time never confirms, however often the
// other inputs are read and the view's as-of time moves.
func TestConfirmingInputWithNoReadTimeNeverConfirms(t *testing.T) {
	opened := openedIssues(t, 2*time.Minute, 50, 2*time.Minute, func(source *cadenceSource, at time.Time) { source.read("vpc", at) })
	if opened != 0 {
		t.Fatalf("opened %d issues with no health read; want none", opened)
	}
}

// A health cadence of 30 minutes still confirms: the confirm window
// follows the cadence.
func TestSlowHealthCadenceStillConfirms(t *testing.T) {
	opened := openedIssues(t, 30*time.Minute, 4, 30*time.Minute, func(source *cadenceSource, at time.Time) { source.read("elbv2", at) })
	if opened != 1 {
		t.Fatalf("opened %d issues at a 30-minute health cadence; want one", opened)
	}
	if window := ConfirmWindowFor(targetGroupRule{}, func(string) time.Duration { return 30 * time.Minute }); window != 90*time.Minute {
		t.Fatalf("confirm window = %s; want 3 × 30m", window)
	}
}

// A transient first read confirmed after the first-read summary went out
// at medium goes out once, in a follow-up first-read summary, never as an
// alert; it alerts only when it later rises to critical.
func TestFirstReadConfirmedLaterGoesInAFollowUpSummary(t *testing.T) {
	provider := storage.NewMemory()
	scope := tenancy.DefaultOrgScope()
	source := newFakeSource(testAccount)
	now := &clock{now: start}
	source.clock = now.Now
	replica := deployReplica(t, provider, scope, source, now)
	estateBuckets(source, map[string]Severity{"checkout-tg": SeverityMedium})
	replica.evaluate(t)
	now.Add(ConfirmAfter)
	estateBuckets(source, map[string]Severity{"checkout-tg": SeverityMedium})
	replica.evaluate(t)
	summaries := replica.sink.summaries()
	if sent, digests := replica.sink.alerts(); len(sent)+len(digests) != 0 || len(summaries) != 1 || len(summaries[0]) != 1 ||
		summaries[0][0].Issue.Owner != "arn:aws:s3:::checkout-tg" {
		t.Fatalf("a confirmation after the summary sent %d alerts, %d digests and summaries %+v; want one follow-up summary with the issue",
			len(sent), len(digests), summaries)
	}
	now.Add(ConfirmAfter)
	estateBuckets(source, map[string]Severity{"checkout-tg": SeverityMedium})
	replica.evaluate(t)
	if sent, _ := replica.sink.alerts(); len(sent) != 0 || len(replica.sink.summaries()) != 1 {
		t.Fatalf("the same issue read again: %d alerts, %d summaries; want nothing more", len(sent), len(replica.sink.summaries()))
	}
	now.Add(ConfirmAfter)
	estateBuckets(source, map[string]Severity{"checkout-tg": SeverityCritical})
	replica.evaluate(t)
	if sent, _ := replica.sink.alerts(); len(sent) != 1 {
		t.Fatalf("after the rise to critical: %d alerts; want one", len(sent))
	}
	actions, _ := NewActions(provider, scope, now.Now)
	_, events, err := actions.Get(context.Background(), IssueID(testRuleID, "arn:aws:s3:::checkout-tg"))
	if err != nil {
		t.Fatal(err)
	}
	opened := 0
	for _, event := range events {
		if event.Kind == EventOpened {
			opened++
		}
	}
	if opened != 1 {
		t.Fatalf("activity = %+v; want one opening line", events)
	}
}

// splitRule judges the public buckets whose name marks them as a target
// group (confirming) or every other one (steady), so one account can hold
// issues of a rule that opens at once and of one that needs a second read.
type splitRule struct {
	severityRule
	targetGroups bool
}

func (rule *splitRule) Evaluate(view View) []Finding {
	var out []Finding
	for _, finding := range rule.severityRule.Evaluate(view) {
		if strings.HasSuffix(finding.Owner, "-tg") == rule.targetGroups {
			out = append(out, finding)
		}
	}
	return out
}

// confirmingSplitRule is the target-group half: it opens only once a
// second read confirms it.
type confirmingSplitRule struct{ splitRule }

func (confirmingSplitRule) ConfirmInputs() []Input { return []Input{{Service: "s3"}} }

// splitReplica is one process over a fresh store whose one connected
// account is read by source, with the steady and the confirming rule.
func splitReplica(t *testing.T, provider storage.Provider, scope tenancy.OrgScope, source Source, now *clock) *alerting {
	t.Helper()
	rules := NewRegistry()
	steady := &splitRule{severityRule: severityRule{testRule{id: "steady-rule", kind: KindSecurity, inputs: []Input{{Service: "s3"}}}}}
	confirming := &confirmingSplitRule{splitRule{severityRule: severityRule{testRule{id: "target-group-rule", kind: KindReliability,
		inputs: []Input{{Service: "s3"}}}}, targetGroups: true}}
	for _, rule := range []Rule{steady, confirming} {
		if err := rules.Register(rule); err != nil {
			t.Fatal(err)
		}
	}
	sink := &recordingSink{}
	alerter, err := NewAlerter(provider, scope, sink, WithAlertClock(now.Now))
	if err != nil {
		t.Fatal(err)
	}
	connected := func(context.Context) ([]ConnectedAccount, error) { return connectedOnly([]string{testAccount}), nil }
	evaluator, err := NewEvaluator(provider, scope, source, WithRules(rules), WithClock(now.Now), WithConnectedAccounts(connected),
		WithAfterEvaluate(func(ctx context.Context, report Report) { _ = alerter.Pump(ctx, report) }))
	if err != nil {
		t.Fatal(err)
	}
	return &alerting{evaluator: evaluator, alerter: alerter, sink: sink}
}

// summarized lists the owners every first-read summary held, each as often
// as it was in one.
func summarized(summaries [][]Alert) map[string]int {
	out := map[string]int{}
	for _, summary := range summaries {
		for _, alert := range summary {
			out[alert.Issue.Owner]++
		}
	}
	return out
}

// An issue the first read saw and the next read confirmed goes out in
// exactly one first-read summary and pages nobody, whether the account's
// summary was still held when it was confirmed (a slow unit kept the first
// collection open: it joins that summary) or had already gone out (it goes
// in a follow-up). Every issue that existed at first read is in exactly
// one summary, so the summaries count what the Issues page lists open. The
// times are those of the real accounts' first reads.
func TestFirstReadConfirmedLaterIsInExactlyOneSummary(t *testing.T) {
	at := func(clock string) time.Time {
		parsed, err := time.Parse(time.RFC3339, "2026-12-02T"+clock+"Z")
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	steadyNames := func(count int) []string {
		out := make([]string, 0, count)
		for index := range count {
			out = append(out, fmt.Sprintf("finding-%02d", index))
		}
		return out
	}
	cases := []struct {
		name string
		// steady and targetGroups are the account's issues; begun, read,
		// confirmed and finished are when its first collection began, its
		// first read and the confirming read happened, and when the
		// collection finished.
		steady, targetGroups             int
		begun, read, confirmed, finished string
		wantSummaries                    int
	}{
		// The summary was held by a unit's network retry: the confirmed
		// issue opened 8.5 minutes before the summary went out.
		{name: "confirmed while the summary is held", steady: 9, targetGroups: 1,
			begun: "09:39:01", read: "09:42:00", confirmed: "09:46:59", finished: "09:55:33", wantSummaries: 1},
		// The summary went out two minutes before the confirmation.
		{name: "confirmed after the summary went out", steady: 19, targetGroups: 2,
			begun: "09:38:53", read: "09:40:30", finished: "09:43:50", confirmed: "09:45:59", wantSummaries: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := newCollectingSource(testAccount)
			now := &clock{now: at(tc.begun)}
			source.clock = now.Now
			provider := storage.NewMemory()
			replica := splitReplica(t, provider, tenancy.DefaultOrgScope(), source, now)
			names := steadyNames(tc.steady)
			for index := range tc.targetGroups {
				names = append(names, fmt.Sprintf("k8s-target-%d-tg", index))
			}
			// Each step happens at its time; the account is read again at
			// every step, as its health units are.
			steps := []struct {
				at string
				do func()
			}{
				{tc.begun, func() { source.begin(testAccount, now.Now()) }},
				{tc.read, func() { source.readBuckets(testAccount, names...) }},
				{tc.confirmed, func() { source.readBuckets(testAccount, names...) }},
				{tc.finished, func() { source.readBuckets(testAccount, names...); source.finish(testAccount) }},
			}
			slices.SortStableFunc(steps, func(a, b struct {
				at string
				do func()
			}) int {
				return at(a.at).Compare(at(b.at))
			})
			for _, step := range steps {
				now.now = at(step.at)
				step.do()
				replica.evaluate(t)
			}
			// The account is read on its normal cadence for half an hour
			// more: a follow-up waits at most its settle.
			for range 6 {
				now.Add(5 * time.Minute)
				source.readBuckets(testAccount, names...)
				replica.evaluate(t)
			}
			summaries, pages := sentBy(replica)
			if pages != 0 {
				t.Fatalf("%d pages; want none: every issue existed when first read", pages)
			}
			if len(summaries) != tc.wantSummaries {
				t.Fatalf("%d first-read summaries; want %d", len(summaries), tc.wantSummaries)
			}
			in := summarized(summaries)
			for _, name := range names {
				if count := in["arn:aws:s3:::"+name]; count != 1 {
					t.Errorf("%s is in %d first-read summaries; want exactly one", name, count)
				}
			}
			store, _ := storage.AWSIssuesOf(provider)
			records, err := store.AWSIssues(context.Background(), tenancy.DefaultOrgScope(), storage.AWSIssueQuery{})
			if err != nil {
				t.Fatal(err)
			}
			if total := len(in); len(records) != len(names) || total != len(records) {
				t.Fatalf("%d issues open, %d in first-read summaries; want %d in both", len(records), total, len(names))
			}
		})
	}
}

// clockAt is a time of the real accounts' first-read day.
func clockAt(t *testing.T, clock string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, "2026-12-02T"+clock+"Z")
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// A first-read finding confirmed after the account's summary went out
// waits for the follow-up's settle: nothing goes out when it is confirmed,
// and the follow-up summary, FirstReadSettle later, holds every issue
// confirmed meanwhile in one message.
func TestFirstReadConfirmedLaterWaitsForTheFollowUpSettle(t *testing.T) {
	source := newCollectingSource(testAccount)
	now := &clock{now: clockAt(t, "09:38:53")}
	source.clock = now.Now
	replica := splitReplica(t, storage.NewMemory(), tenancy.DefaultOrgScope(), source, now)
	names := []string{"finding-00", "finding-01", "k8s-target-0-tg", "k8s-target-1-tg"}
	source.begin(testAccount, now.Now())
	replica.evaluate(t)
	now.now = clockAt(t, "09:40:30")
	source.readBuckets(testAccount, names...)
	replica.evaluate(t)
	now.now = clockAt(t, "09:43:50")
	source.readBuckets(testAccount, names...)
	source.finish(testAccount)
	replica.evaluate(t)
	if summaries, pages := sentBy(replica); len(summaries) != 1 || pages != 0 {
		t.Fatalf("at the account's settle: %d summaries, %d pages; want the first-read summary alone", len(summaries), pages)
	}
	confirmed := clockAt(t, "09:45:59")
	now.now = confirmed
	source.readBuckets(testAccount, names...)
	replica.evaluate(t)
	var followUp time.Time
	for now.Now().Before(confirmed.Add(FirstReadSettle + 5*time.Minute)) {
		if summaries, _ := sentBy(replica); len(summaries) == 2 && followUp.IsZero() {
			followUp = now.Now()
		}
		now.Add(time.Minute)
		source.readBuckets(testAccount, names...)
		replica.evaluate(t)
	}
	summaries, pages := sentBy(replica)
	if pages != 0 || len(summaries) != 2 || len(summaries[1]) != 2 {
		t.Fatalf("%d pages, summaries %+v; want one follow-up holding both confirmed issues", pages, summaries)
	}
	if followUp.Sub(confirmed) < FirstReadSettle-time.Minute {
		t.Fatalf("the follow-up went out %s after the confirmation; want it to wait for its %s settle", followUp.Sub(confirmed), FirstReadSettle)
	}
}

// Replicas sharing the store, one restarted between the first read and the
// confirmation, still put the confirmed issue in the one held summary,
// with every other issue, and page nobody.
func TestFirstReadConfirmedLaterAcrossReplicas(t *testing.T) {
	for _, set := range replicaBackends(t) {
		t.Run(set.name, func(t *testing.T) {
			scope := tenancy.NewOrgScope(uniqueOrg("confirmed-later"))
			source := newCollectingSource(testAccount)
			now := &clock{now: clockAt(t, "09:39:01")}
			source.clock = now.Now
			first := splitReplica(t, set.a, scope, source, now)
			other := splitReplica(t, set.b, scope, source, now)
			names := []string{"finding-00", "finding-01", "finding-02", "k8s-victoria-tg"}
			source.begin(testAccount, now.Now())
			first.evaluate(t)
			now.now = clockAt(t, "09:42:00")
			source.readBuckets(testAccount, names...)
			first.evaluate(t)
			restarted := splitReplica(t, set.restart(t), scope, source, now)
			now.now = clockAt(t, "09:46:59")
			source.readBuckets(testAccount, names...)
			other.evaluate(t)
			now.now = clockAt(t, "09:55:33")
			source.readBuckets(testAccount, names...)
			source.finish(testAccount)
			restarted.evaluate(t)
			for range 6 {
				now.Add(5 * time.Minute)
				source.readBuckets(testAccount, names...)
				other.evaluate(t)
			}
			summaries, pages := sentBy(first, other, restarted)
			if pages != 0 || len(summaries) != 1 {
				t.Fatalf("%d summaries, %d pages; want one summary and no page", len(summaries), pages)
			}
			in := summarized(summaries)
			for _, name := range names {
				if in["arn:aws:s3:::"+name] != 1 {
					t.Errorf("%s is in %d summaries; want one", name, in["arn:aws:s3:::"+name])
				}
			}
		})
	}
}

// An OSS install whose first read sighted a confirming finding, then
// upgraded to a licence (writing under its own organization, reading
// [org, default]), confirms it as existing when first read: it goes in a
// follow-up summary once, and pages nobody. The sighting, the baseline and
// the episode were all stored under default.
func TestFirstReadSightingSurvivesTheLicence(t *testing.T) {
	for _, set := range replicaBackends(t) {
		t.Run(set.name, func(t *testing.T) {
			org := uniqueOrg("licensed")
			community := tenancy.DefaultOrgScope()
			if set.postgres {
				// A shared database: the community org of this run.
				community = tenancy.NewOrgScope(uniqueOrg("community"))
			}
			licensed := tenancy.NewOrgScope(org, community.Write)
			source := newCollectingSource(testAccount)
			now := &clock{now: clockAt(t, "09:38:53")}
			source.clock = now.Now
			oss := splitReplica(t, set.a, community, source, now)
			names := []string{"finding-00", "finding-01", "k8s-ingest-tg"}
			source.begin(testAccount, now.Now())
			oss.evaluate(t)
			now.now = clockAt(t, "09:40:30")
			source.readBuckets(testAccount, names...)
			oss.evaluate(t)
			now.now = clockAt(t, "09:43:50")
			source.readBuckets(testAccount, names...)
			source.finish(testAccount)
			oss.evaluate(t)
			if summaries, pages := sentBy(oss); len(summaries) != 1 || len(summaries[0]) != 2 || pages != 0 {
				t.Fatalf("the community first read: summaries %+v, %d pages; want one summary of the two steady issues", summaries, pages)
			}
			// The licence is applied: a new process writes under its org.
			enterprise := splitReplica(t, set.restart(t), licensed, source, now)
			now.now = clockAt(t, "09:45:59")
			for range 5 {
				source.readBuckets(testAccount, names...)
				enterprise.evaluate(t)
				now.Add(5 * time.Minute)
			}
			summaries, pages := sentBy(enterprise)
			if pages != 0 || len(summaries) != 1 || len(summaries[0]) != 1 || summaries[0][0].Issue.Owner != "arn:aws:s3:::k8s-ingest-tg" {
				t.Fatalf("under the licence: %d pages, summaries %+v; want no page and one follow-up naming the target group", pages, summaries)
			}
		})
	}
}

// A sighting stored under default that the licensed organization drops (a
// complete read missed it, or it was confirmed) stays dropped under the
// licence: the licensed read sees a stale shadow, so the next sighting
// starts over and never confirms on its own; a new sighting replaces the
// shadow. The community organization's own read is unchanged.
func TestInheritedSightingDroppedUnderTheLicenceStaysDropped(t *testing.T) {
	for _, set := range replicaBackends(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			store, _ := storage.AWSIssuesOf(set.a)
			community := tenancy.NewOrgScope(uniqueOrg("community"))
			licensed := tenancy.NewOrgScope(uniqueOrg("licensed"), community.Write)
			id := IssueID(testRuleID, "arn:aws:s3:::checkout-tg")
			sighted := storage.AWSIssuePending{AccountID: testAccount, IssueID: id, Rule: testRuleID, Region: "eu-west-1", FirstAt: start, FirstRead: true}
			if err := store.WriteAWSIssues(ctx, community, storage.AWSIssueBatch{AccountID: testAccount, Pending: []storage.AWSIssuePending{sighted}}); err != nil {
				t.Fatal(err)
			}
			read := func(scope tenancy.OrgScope) []storage.AWSIssuePending {
				t.Helper()
				marks, err := store.AWSIssuePending(ctx, scope, testAccount)
				if err != nil {
					t.Fatal(err)
				}
				return marks
			}
			if marks := read(licensed); len(marks) != 1 || !marks[0].FirstRead || !marks[0].FirstAt.Equal(start) {
				t.Fatalf("the licensed read of a community sighting = %+v; want it", marks)
			}
			if err := store.WriteAWSIssues(ctx, licensed, storage.AWSIssueBatch{AccountID: testAccount, Unpend: []string{id}}); err != nil {
				t.Fatal(err)
			}
			marks := read(licensed)
			if len(marks) != 1 || marks[0].FirstRead || !marks[0].FirstAt.Equal(storage.PendingShadowAt) {
				t.Fatalf("after the licensed drop the licensed read = %+v; want a stale shadow", marks)
			}
			if community := read(community); len(community) != 1 || !community[0].FirstAt.Equal(start) {
				t.Fatalf("the community read after the licensed drop = %+v; want its own sighting", community)
			}
			// The licensed retention pass, which runs on every evaluation,
			// keeps the shadow while the community mark it hides is there.
			if _, err := store.PruneAWSIssues(ctx, licensed, start.Add(ConfirmAfter)); err != nil {
				t.Fatal(err)
			}
			if marks = read(licensed); len(marks) != 1 || marks[0].FirstRead || !marks[0].FirstAt.Equal(storage.PendingShadowAt) {
				t.Fatalf("after the licensed retention pass the licensed read = %+v; want the stale shadow kept", marks)
			}
			// The next sighting, a minute later, starts over.
			outcome := []RuleOutcome{{Rule: testRuleID, Kind: KindReliability, Assessment: AssessComplete, ObservedAt: start.Add(ConfirmAfter + time.Minute),
				Transient: true, Findings: []Finding{{Owner: "arn:aws:s3:::checkout-tg", Region: "eu-west-1", Severity: SeverityHigh, Title: "No healthy targets"}}}}
			pending := map[string]PendingMark{id: {IssueID: id, Rule: marks[0].Rule, Region: marks[0].Region, FirstAt: marks[0].FirstAt}}
			again := Advance(Cycle{Account: testAccount, Now: start.Add(ConfirmAfter + time.Minute), Pending: pending, Outcomes: outcome})
			if len(again.Changes) != 0 || len(again.Pend) != 1 {
				t.Fatalf("a sighting after the drop = %+v; want no issue and a new sighting", again)
			}
			next := storage.AWSIssuePending{AccountID: testAccount, IssueID: id, Rule: testRuleID, Region: "eu-west-1", FirstAt: again.Pend[0].FirstAt}
			if err := store.WriteAWSIssues(ctx, licensed, storage.AWSIssueBatch{AccountID: testAccount, Unpend: again.Unpend,
				Pending: []storage.AWSIssuePending{next}}); err != nil {
				t.Fatal(err)
			}
			if marks := read(licensed); len(marks) != 1 || !marks[0].FirstAt.Equal(next.FirstAt) {
				t.Fatalf("after a new sighting the licensed read = %+v; want it", marks)
			}
		})
	}
}
