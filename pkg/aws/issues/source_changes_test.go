package issues

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// A view whose change read was capped holds the newest events and reads
// capped for the rules that use the feed: they open and raise from what
// was read, and nothing they raised resolves; read in full, it is a read.
func TestCappedChangeReadIsReadInPart(t *testing.T) {
	const account, region = "123400000099", "eu-south-2"
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	view := func(count int) View {
		t.Helper()
		store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return now }))
		var found []model.Change
		for index := range count {
			found = append(found, model.Change{ID: fmt.Sprintf("login%05d", index), Time: now.Add(-time.Duration(index) * time.Second), Account: account, Region: region,
				Service: "iam", EventSource: "iam.amazonaws.com", EventName: "CreateLoginProfile", Summary: "login", Actor: model.Actor{Class: model.ActorPerson}})
		}
		if err := store.RecordChangePoll(account, region, snapshot.ChangePoll{Found: found, Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}, Read: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}, HistoryFrom: now.Add(-24 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
		// A committed read, so the view has an as-of time.
		unit := model.Unit{Account: account, Region: region, Service: "ec2"}
		if _, err := store.Writer(account).Commit(unit, snapshot.Candidate{Resources: []model.Resource{{ARN: "arn:aws:ec2:" + region + ":" + account + ":instance/i-1",
			Service: "ec2", Type: "instance", Account: account, Region: region, Name: "i-1"}}}); err != nil {
			t.Fatal(err)
		}
		built, err := NewSnapshotSource(store).View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		return built
	}
	full := view(10)
	if !full.ChangesComplete() || len(full.Changes()) != 10 {
		t.Fatalf("a full read: complete %v, %d changes; want complete, 10", full.ChangesComplete(), len(full.Changes()))
	}
	capped := view(snapshot.RuleChangeCap + 1)
	if capped.ChangesComplete() || !capped.ChangesRead() || !capped.ChangesCapped() || capped.ReadIn(snapshot.ChangeService, region) != ReadCapped {
		t.Fatalf("a capped read: complete %v, read %v, capped %v, read %s; want read in part", capped.ChangesComplete(), capped.ChangesRead(),
			capped.ChangesCapped(), capped.ReadIn(snapshot.ChangeService, region))
	}
	// The newest events are the ones read.
	changes := capped.Changes()
	if len(changes) != snapshot.RuleChangeCap || changes[len(changes)-1].ID != "login00000" || slices.ContainsFunc(changes, func(change model.Change) bool {
		return change.ID == fmt.Sprintf("login%05d", snapshot.RuleChangeCap)
	}) {
		t.Fatalf("a capped read holds %d changes, newest %s; want the newest %d", len(changes), changes[len(changes)-1].ID, snapshot.RuleChangeCap)
	}
}

// raisingRule raises each public bucket one step, to critical, while a
// complete change read shows who opened it, the way the exposure and trust
// rules raise from the change feed.
type raisingRule struct {
	testRule
	// openedAt is when the raising event happened.
	openedAt time.Time
	// patched lowers what the rule finds to medium, as a patched host
	// lowers an exposure issue.
	patched *bool
}

func (rule *raisingRule) Evaluate(view View) []Finding {
	out := rule.testRule.Evaluate(view)
	if rule.patched != nil && *rule.patched {
		for index := range out {
			out[index].Severity = SeverityMedium
		}
	}
	if !view.ChangesComplete() {
		return out
	}
	for index := range out {
		out[index].Evidence = append(out[index].Evidence, Evidence{Text: "Opened by a person", Status: EvidenceProven, Source: "cloudtrail", AsOf: rule.openedAt, Raise: true})
		out[index].Severity = out[index].Severity.OneStepUp()
	}
	return out
}

// changeSource serves the fake source's views with the change read
// complete or partial.
type changeSource struct {
	*fakeSource
	mu       sync.Mutex
	complete bool
}

func (source *changeSource) View(ctx context.Context, account string) (View, error) {
	view, err := source.fakeSource.View(ctx, account)
	source.mu.Lock()
	view.data.ChangesComplete = source.complete
	source.mu.Unlock()
	return view, err
}

func (source *changeSource) setComplete(complete bool) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.complete = complete
}

// A partial change read keeps the stored issue's raise: two evaluators
// sharing one store, one of them fresh, give the issue the same severity
// and evidence, and a rejected issue never reopens when the raise is seen
// again.
func TestPartialChangeReadKeepsTheStoredRaise(t *testing.T) {
	ctx := context.Background()
	scope := tenancy.DefaultOrgScope()
	provider := storage.NewMemory()
	now := &clock{now: start}
	source := &changeSource{fakeSource: newFakeSource(testAccount), complete: true}
	source.public(testAccount, "1", "docs-site")
	rules := func() *Registry {
		registry := NewRegistry()
		if err := registry.Register(&raisingRule{testRule: testRule{id: testRuleID, kind: KindSecurity, inputs: []Input{{Service: "s3"}}}, openedAt: start}); err != nil {
			t.Fatal(err)
		}
		return registry
	}
	evaluator := func() *Evaluator {
		built, err := NewEvaluator(provider, scope, source, WithRules(rules()), WithClock(now.Now))
		if err != nil {
			t.Fatal(err)
		}
		return built
	}
	first := evaluator()
	if _, err := first.Evaluate(ctx); err != nil {
		t.Fatal(err)
	}
	actions, _ := NewActions(provider, scope, now.Now)
	id := IssueID(testRuleID, "arn:aws:s3:::docs-site")
	check := func(when string, state State) {
		t.Helper()
		issue, _, err := actions.Get(ctx, id)
		raised := slices.ContainsFunc(issue.Evidence, func(evidence Evidence) bool { return evidence.Raise && evidence.Text == "Opened by a person" })
		if err != nil || issue.Severity != SeverityCritical || !raised || issue.State != state {
			t.Fatalf("%s: issue = %+v, %v; want %s, critical, the raise kept", when, issue, err, state)
		}
	}
	check("a complete read", StateOpen)
	source.setComplete(false)
	for name, replica := range map[string]*Evaluator{"the first replica": first, "a fresh replica": evaluator()} {
		now.Add(time.Minute)
		source.public(testAccount, "2", "docs-site")
		if _, err := replica.Evaluate(ctx); err != nil {
			t.Fatal(err)
		}
		check("a partial read on "+name, StateOpen)
	}
	if _, err := actions.Reject(ctx, id, "ana@example.com", "public on purpose: docs site", ""); err != nil {
		t.Fatal(err)
	}
	for _, complete := range []bool{false, true, false} {
		source.setComplete(complete)
		now.Add(time.Minute)
		source.public(testAccount, "3", "docs-site")
		if _, err := evaluator().Evaluate(ctx); err != nil {
			t.Fatal(err)
		}
		check(fmt.Sprintf("after the rejection, a complete read %v", complete), StateRejected)
	}
}

// On a partial change read the kept raise is one step over what the rule
// finds now: a drop from anything else (a patched host) still lowers the
// issue, and a raise whose event left the change window is dropped.
func TestPartialChangeReadKeepsOnlyACurrentRaise(t *testing.T) {
	ctx := context.Background()
	scope := tenancy.DefaultOrgScope()
	provider := storage.NewMemory()
	now := &clock{now: start}
	source := &changeSource{fakeSource: newFakeSource(testAccount), complete: true}
	source.clock = now.Now
	source.public(testAccount, "1", "docs-site")
	patched := false
	registry := NewRegistry()
	if err := registry.Register(&raisingRule{testRule: testRule{id: testRuleID, kind: KindSecurity, inputs: []Input{{Service: "s3"}}},
		openedAt: start, patched: &patched}); err != nil {
		t.Fatal(err)
	}
	evaluator, err := NewEvaluator(provider, scope, source, WithRules(registry), WithClock(now.Now))
	if err != nil {
		t.Fatal(err)
	}
	actions, _ := NewActions(provider, scope, now.Now)
	id := IssueID(testRuleID, "arn:aws:s3:::docs-site")
	cycle := func(after time.Duration, complete bool) Issue {
		t.Helper()
		now.Add(after)
		source.setComplete(complete)
		source.public(testAccount, "1", "docs-site")
		if _, err := evaluator.Evaluate(ctx); err != nil {
			t.Fatal(err)
		}
		issue, _, err := actions.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return issue
	}
	raised := func(issue Issue) bool {
		return slices.ContainsFunc(issue.Evidence, func(evidence Evidence) bool { return evidence.Raise })
	}
	if issue := cycle(0, true); issue.Severity != SeverityCritical || !raised(issue) {
		t.Fatalf("a complete read = %+v; want critical, raised", issue)
	}
	patched = true
	if issue := cycle(time.Minute, false); issue.Severity != SeverityHigh || !raised(issue) {
		t.Fatalf("a patched host on a partial read = %s; want high: medium raised one step, not the stored critical", issue.Severity)
	}
	if issue := cycle(ChangeWindow, false); issue.Severity != SeverityMedium || raised(issue) {
		t.Fatalf("a raise from over 14 days ago on a partial read = %s, raised %v; want medium, the raise dropped", issue.Severity, raised(issue))
	}
}

// A finding in the global pseudo-Region (who did what, from the change
// feed) that appears after the account's first read is a new issue, not
// one that existed when first read; one there at the first read is.
func TestGlobalFindingAfterTheFirstReadIsNew(t *testing.T) {
	ctx := context.Background()
	finding := func(name string) Finding {
		return Finding{Owner: "arn:aws:iam::" + testAccount + ":user/" + name, Region: model.GlobalRegion, Severity: SeverityHigh, Title: name,
			Material: Material{"what": name}}
	}
	for _, tc := range []struct {
		name   string
		first  []Finding
		then   []Finding
		owner  string
		wanted string
	}{
		{"a finding there at the first read", []Finding{finding("early")}, []Finding{finding("early")}, finding("early").Owner, "existed when first read"},
		{"a finding after the first read", nil, []Finding{finding("later")}, finding("later").Owner, "found by rule " + testRuleID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := tenancy.DefaultOrgScope()
			provider := storage.NewMemory()
			now := &clock{now: start}
			source := newFakeSource(testAccount)
			source.clock = now.Now
			// The change feed is read account-wide, in the global
			// pseudo-Region.
			source.reads[testAccount][ReadKey{Service: "s3", Region: model.GlobalRegion}] = ReadOK
			source.public(testAccount, "1", "docs-site")
			rule := &testRule{id: testRuleID, kind: KindSecurity, inputs: []Input{{Service: "s3"}}, also: tc.first}
			registry := NewRegistry()
			if err := registry.Register(rule); err != nil {
				t.Fatal(err)
			}
			evaluator, err := NewEvaluator(provider, scope, source, WithRules(registry), WithClock(now.Now))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := evaluator.Evaluate(ctx); err != nil {
				t.Fatal(err)
			}
			rule.also = tc.then
			now.Add(time.Minute)
			source.public(testAccount, "2", "docs-site")
			if _, err := evaluator.Evaluate(ctx); err != nil {
				t.Fatal(err)
			}
			actions, _ := NewActions(provider, scope, now.Now)
			_, events, err := actions.Get(ctx, IssueID(testRuleID, tc.owner))
			if err != nil || len(events) == 0 || events[0].Detail != tc.wanted {
				t.Fatalf("opened with %+v, %v; want %q", events, err, tc.wanted)
			}
		})
	}
}

// During a first collection the account-wide change stream may be read
// while a Region still pends: a global finding from the feed's history then
// existed when first read (it joins the first-read summary, no page), and
// once the Region is read a later global finding is still new.
func TestGlobalFindingWhileARegionPendsIsFirstRead(t *testing.T) {
	ctx := context.Background()
	scope := tenancy.DefaultOrgScope()
	provider := storage.NewMemory()
	now := &clock{now: start}
	source := newFakeSource(testAccount)
	source.clock = now.Now
	source.reads[testAccount][ReadKey{Service: "s3", Region: model.GlobalRegion}] = ReadOK
	source.reads[testAccount][ReadKey{Service: "s3", Region: "eu-west-1"}] = ReadNotRead
	finding := func(name string) Finding {
		return Finding{Owner: "arn:aws:iam::" + testAccount + ":user/" + name, Region: model.GlobalRegion, Severity: SeverityHigh, Title: name,
			Material: Material{"what": name}}
	}
	rule := &testRule{id: testRuleID, kind: KindSecurity, inputs: []Input{{Service: "s3"}}, also: []Finding{finding("history")}}
	registry := NewRegistry()
	if err := registry.Register(rule); err != nil {
		t.Fatal(err)
	}
	evaluator, err := NewEvaluator(provider, scope, source, WithRules(registry), WithClock(now.Now))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evaluator.Evaluate(ctx); err != nil {
		t.Fatal(err)
	}
	actions, _ := NewActions(provider, scope, now.Now)
	detail := func(name string) string {
		t.Helper()
		_, events, err := actions.Get(ctx, IssueID(testRuleID, finding(name).Owner))
		if err != nil || len(events) == 0 {
			t.Fatalf("%s: events %+v, %v", name, events, err)
		}
		return events[0].Detail
	}
	if got := detail("history"); got != "existed when first read" {
		t.Fatalf("a global finding while a Region pends opened as %q; want existed when first read", got)
	}
	now.Add(time.Minute)
	source.read(testAccount, "s3", "eu-west-1", ReadOK)
	source.public(testAccount, "2", "docs-site")
	rule.also = []Finding{finding("history"), finding("later")}
	if _, err := evaluator.Evaluate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := detail("later"); got != "found by rule "+testRuleID {
		t.Fatalf("a global finding after the first read opened as %q; want a new issue", got)
	}
}

// A rule that judges the change feed is assessed in the global
// pseudo-Region no more strongly than over the whole account: with a
// Region's feed not read it is not assessed there, and adds no global
// entry of its own when it found nothing; read capped, it is partial.
func TestFeedRuleGlobalAssessmentFollowsTheAccount(t *testing.T) {
	feedRule := func(found bool) *testRule {
		rule := &testRule{id: testRuleID, kind: KindSecurity, inputs: []Input{{Service: snapshot.ChangeService}}}
		if found {
			rule.also = []Finding{{Owner: "arn:aws:iam::" + testAccount + ":role/scanner", Region: model.GlobalRegion, Severity: SeverityMedium, Title: "scanner"}}
		}
		return rule
	}
	view := func(region Read) View {
		return NewView(ViewData{Account: testAccount, AsOf: start, ChangesComplete: region == ReadOK, ChangesCapped: region == ReadCapped, Reads: map[ReadKey]Read{
			{Service: snapshot.ChangeService, Region: "eu-south-2"}:       region,
			{Service: snapshot.ChangeService, Region: model.GlobalRegion}: ReadOK,
		}})
	}
	for _, tc := range []struct {
		name   string
		region Read
		found  bool
		want   Assessment
		absent bool
	}{
		{"a Region not read, nothing found", ReadNotRead, false, "", true},
		{"a Region not read, a finding", ReadNotRead, true, AssessNotAssessed, false},
		{"a Region capped, nothing found", ReadCapped, false, AssessPartial, false},
		{"a Region capped, a finding", ReadCapped, true, AssessPartial, false},
		{"read in full, nothing found", ReadOK, false, AssessComplete, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := NewRegistry()
			if err := registry.Register(feedRule(tc.found)); err != nil {
				t.Fatal(err)
			}
			evaluator, err := NewEvaluator(storage.NewMemory(), tenancy.DefaultOrgScope(), newFakeSource(testAccount), WithRules(registry))
			if err != nil {
				t.Fatal(err)
			}
			outcomes, _ := evaluator.outcomes(view(tc.region), nil, nil, start)
			global, ok := outcomes[0].Regions[model.GlobalRegion]
			if tc.absent {
				if ok {
					t.Fatalf("global assessed %s while the account is not assessed and nothing was found; want no global entry", global.Assessment)
				}
				return
			}
			if !ok || global.Assessment != tc.want {
				t.Fatalf("global = %+v (present %v); want %s", global, ok, tc.want)
			}
		})
	}
}
