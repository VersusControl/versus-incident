// Package rulestest is the test kit for AWS issue rules: a table harness
// that runs a rule over views built in code and checks what every rule
// owes the issue store and the alert path, and a material-stability check
// that drives the real issue life cycle over many evaluations.
//
// A rule's test reads:
//
//	func TestPublicBucket(t *testing.T) {
//		rulestest.Run(t, publicBucket{}, []rulestest.Case{
//			{Name: "public bucket", View: oneBucket("public"), Want: []rulestest.Want{{Owner: bucketARN, Severity: issues.SeverityHigh}}},
//			{Name: "blocked bucket", View: oneBucket("blocked")},
//			{Name: "s3 denied", View: denied("s3"), Assessment: issues.AssessNotAssessed},
//		})
//		rulestest.MaterialStability(t, publicBucket{}, rulestest.Stability{
//			View:     oneBucket("public"),
//			Volatile: func(cycle int, data *issues.ViewData) { data.Resources[0].Tags["objects"] = strconv.Itoa(cycle) },
//			Material: func(data *issues.ViewData) { data.Resources[0].Tags["principals"] = "*, arn:aws:iam::999900000000:root" },
//		})
//	}
package rulestest

import (
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// Account is the account the kit's views describe when a case names none.
const Account = "123400000099"

// Now is the as-of time of the kit's views when a case sets none.
var Now = time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)

// Want is one finding a case expects: its owner, severity and Region.
// TitleHas, when set, must appear in the title.
type Want struct {
	Owner    string
	Severity issues.Severity
	Region   string
	TitleHas string
}

// Case is one row of a rule's table: a view and what the rule must find
// in it. An empty Want expects no finding. Assessment, when set, is what
// the rule's inputs let the evaluator say about the account (or Region,
// when set); not assessed also requires that the rule opens nothing there.
type Case struct {
	Name       string
	View       issues.ViewData
	Region     string
	Want       []Want
	Assessment issues.Assessment
}

// defaultCadence is how often a unit service is read at the default
// collector intervals.
func defaultCadence(service string) time.Duration {
	return collect.CadenceOf(service, collect.Intervals{})
}

// checkConfirmInputs rejects a transient rule unless it confirms on exactly
// one input, a health read: an inventory or policy read comes hours apart,
// so it could never confirm a finding that comes and goes in minutes, and
// with two inputs a re-read of either would move the observation.
func checkConfirmInputs(t testing.TB, rule issues.Rule) {
	t.Helper()
	transient, ok := rule.(issues.Transient)
	if !ok {
		return
	}
	if count := len(transient.ConfirmInputs()); count != 1 {
		// With two, a re-read of one moves the observation time even when
		// the finding comes from the other.
		t.Errorf("rule %s names %d confirming inputs; a transient rule confirms on exactly one health read", rule.ID(), count)
	}
	for _, input := range transient.ConfirmInputs() {
		if kind := collect.KindOf(input.Service); kind != collect.KindHealth {
			t.Errorf("rule %s confirms on %s, read on the %s cadence; confirm on health reads only", rule.ID(), input.Service, kind)
		}
		if !slices.Contains(rule.Inputs(), input) {
			t.Errorf("rule %s confirms on %s, which is not one of its inputs", rule.ID(), input.Service)
		}
	}
}

// Run runs rule over each case's view and checks, besides the findings:
//   - the rule is pure: the same view gives the same findings, and the
//     view is left as it was;
//   - every finding has an owner, a valid severity, a title and material,
//     and the issue it raises is one the store accepts;
//   - every command is one issues.CommandStep could have built: shown as
//     it is, never over the byte budget, with no control character;
//   - a case expected not assessed raises nothing there through the life
//     cycle, and resolves nothing.
func Run(t testing.TB, rule issues.Rule, cases []Case) {
	t.Helper()
	checkConfirmInputs(t, rule)
	for _, tc := range cases {
		data := withDefaults(tc.View)
		view := issues.NewView(data)
		before := view.Data()
		findings := rule.Evaluate(view)
		if again := rule.Evaluate(view); !reflect.DeepEqual(findings, again) {
			t.Errorf("%s: two evaluations of one view differ; a rule is a pure function of its view", tc.Name)
		}
		if !reflect.DeepEqual(before, view.Data()) {
			t.Errorf("%s: the rule changed its view", tc.Name)
		}
		checkFindings(t, tc.Name, rule, data.Account, findings)
		checkWants(t, tc.Name, findings, tc.Want)
		if tc.Assessment != "" {
			got, missing := issues.AssessIn(rule, view, tc.Region)
			if got != tc.Assessment {
				t.Errorf("%s: assessment %s (missing %v); want %s", tc.Name, got, missing, tc.Assessment)
			}
			if got == issues.AssessNotAssessed {
				checkNotAssessedOpensNothing(t, tc.Name, rule, view, tc.Region)
			}
		}
	}
}

// withDefaults fills the account and as-of time a case leaves empty.
func withDefaults(data issues.ViewData) issues.ViewData {
	if data.Account == "" {
		data.Account = Account
	}
	if data.AsOf.IsZero() {
		data.AsOf = Now
	}
	return data
}

// checkFindings checks what every finding owes the store and the alerts.
func checkFindings(t testing.TB, name string, rule issues.Rule, account string, findings []issues.Finding) {
	t.Helper()
	for _, finding := range findings {
		where := name + ": finding on " + finding.Owner
		switch {
		case finding.Owner == "":
			t.Errorf("%s: a finding has no owner", name)
			continue
		case !finding.Severity.Valid():
			t.Errorf("%s: severity %q is not one of critical, high, medium, low", where, finding.Severity)
		case strings.TrimSpace(finding.Title) == "":
			t.Errorf("%s: no title", where)
		case len(finding.Material) == 0:
			t.Errorf("%s: no material; a rejection would never reopen on a change that matters", where)
		}
		for _, step := range finding.Steps {
			if step.Command != "" && !issues.CommandShowable(step.Command, issues.MaxCommandBytes) {
				t.Errorf("%s: command %q can't be shown as it is; build it with issues.CommandStep", where, step.Command)
			}
			if step.Command != "" && utils.RedactSecrets(step.Command) != step.Command {
				t.Errorf("%s: the secret redactor would change command %q, so it is dropped when stored; write it in a form the redactor leaves alone", where, step.Command)
			}
		}
		issue := issues.Issue{
			ID: issues.IssueID(rule.ID(), issues.OwnerKey(account, finding.Owner)), Rule: rule.ID(), Kind: rule.Kind(),
			Severity: finding.Severity, Tier: cmpTier(finding), Account: account, Region: finding.Region, Owner: finding.Owner,
			GroupID: finding.GroupID, Title: finding.Title, State: issues.StateOpen, Confirm: issues.Confirmed,
			FirstSeen: Now, OpenedAt: Now, Evidence: finding.Evidence, Steps: finding.Steps, HygieneCount: finding.HygieneCount,
			Digest: finding.Material.Digest(), Version: 1, UpdatedAt: Now,
		}
		record, err := issues.Record(issue)
		if err == nil {
			err = storage.CheckAWSIssueRecord(record)
		}
		if err != nil {
			t.Errorf("%s: the store would refuse its issue: %v", where, err)
		}
	}
}

func cmpTier(finding issues.Finding) issues.Tier {
	if finding.Tier != "" {
		return finding.Tier
	}
	return issues.TierFor(finding.Severity)
}

// checkWants compares the findings with the wanted ones, by owner.
func checkWants(t testing.TB, name string, findings []issues.Finding, wants []Want) {
	t.Helper()
	got := map[string]issues.Finding{}
	var owners []string
	for _, finding := range findings {
		if _, ok := got[finding.Owner]; !ok {
			owners = append(owners, finding.Owner)
		}
		if held, ok := got[finding.Owner]; !ok || finding.Severity.Rank() > held.Severity.Rank() {
			got[finding.Owner] = finding
		}
	}
	wanted := map[string]bool{}
	for _, want := range wants {
		wanted[want.Owner] = true
		finding, ok := got[want.Owner]
		if !ok {
			t.Errorf("%s: no finding on %s; want %s", name, want.Owner, want.Severity)
			continue
		}
		if finding.Severity != want.Severity || finding.Region != want.Region {
			t.Errorf("%s: finding on %s is %s in %q; want %s in %q", name, want.Owner, finding.Severity, finding.Region, want.Severity, want.Region)
		}
		if want.TitleHas != "" && !strings.Contains(finding.Title, want.TitleHas) {
			t.Errorf("%s: title %q of %s misses %q", name, finding.Title, want.Owner, want.TitleHas)
		}
	}
	sort.Strings(owners)
	for _, owner := range owners {
		if !wanted[owner] {
			t.Errorf("%s: unexpected %s finding on %s: %q", name, got[owner].Severity, owner, got[owner].Title)
		}
	}
}

// checkNotAssessedOpensNothing runs one evaluation of a view the rule
// can't assess, over an open issue the view no longer shows: nothing opens,
// nothing is marked pending, and the open issue does not resolve.
func checkNotAssessedOpensNothing(t testing.TB, name string, rule issues.Rule, view issues.View, region string) {
	t.Helper()
	gone := issues.Issue{ID: issues.IssueID(rule.ID(), issues.OwnerKey(view.Account(), "not-in-the-view")), Rule: rule.ID(), Kind: rule.Kind(),
		Severity: issues.SeverityHigh, Tier: issues.TierActNow, Account: view.Account(), Region: region, Owner: "not-in-the-view", Title: "open before the read",
		State: issues.StateOpen, Confirm: issues.Confirmed, FirstSeen: Now, OpenedAt: Now, Version: 1, UpdatedAt: Now}
	outcome := outcomeOf(rule, view, false)
	cycle := issues.Cycle{Account: view.Account(), Now: Now.Add(time.Hour), Issues: []issues.Issue{gone}, Outcomes: []issues.RuleOutcome{outcome}}
	result := issues.Advance(cycle)
	if len(result.Pend) != 0 {
		t.Errorf("%s: a rule that is not assessed marked %d findings pending; want none", name, len(result.Pend))
	}
	for _, change := range result.Changes {
		switch {
		case change.Before == nil:
			t.Errorf("%s: a rule that is not assessed opened an issue on %s", name, change.Issue.Owner)
		case !change.Issue.State.Active():
			t.Errorf("%s: a rule that is not assessed resolved the issue on %s", name, change.Issue.Owner)
		}
	}
}

// outcomeOf is one evaluation of rule over view as the evaluator runs it.
func outcomeOf(rule issues.Rule, view issues.View, baseline bool) issues.RuleOutcome {
	whole := issues.AssessWhere(rule, view, "")
	outcome := issues.RuleOutcome{Rule: rule.ID(), Kind: rule.Kind(), Assessment: whole.Assessment, Missing: whole.Missing, Add: whole.Add, ObservedAt: whole.ObservedAt,
		ConfirmWindow: issues.ConfirmWindowFor(rule, defaultCadence),
		Baseline:      baseline, Regions: map[string]issues.Assessed{}, Findings: rule.Evaluate(view)}
	if transient, ok := rule.(issues.Transient); ok {
		outcome.Transient = len(transient.ConfirmInputs()) > 0
	}
	regions := view.Regions()
	for _, finding := range outcome.Findings {
		if finding.Region != "" && !slices.Contains(regions, finding.Region) {
			regions = append(regions, finding.Region)
		}
	}
	for _, region := range regions {
		assessed := issues.AssessWhere(rule, view, region)
		assessed.Baseline = baseline
		outcome.Regions[region] = assessed
	}
	return outcome
}

// Stability drives MaterialStability: a view where the rule finds at least
// one issue, a change to make on every cycle that must not reopen a
// rejected issue (a count, a size, a last-used time, a cost), and one
// change that must.
type Stability struct {
	View issues.ViewData
	// Volatile changes the view for one cycle; it gets a copy of View.
	Volatile func(cycle int, data *issues.ViewData)
	// Material changes the view in a way the user's answer depends on.
	Material func(data *issues.ViewData)
	// Cycles is how many volatile cycles run; zero runs 100.
	Cycles int
}

// MaterialStability rejects every issue the rule raises on the view, runs
// the volatile cycles through the real life cycle and requires no reopen,
// then applies the material change once and requires exactly one reopen
// per rejected issue it touches, and at least one. Evaluations are
// issues.ConfirmAfter apart, each a fresh read, so a transient rule is
// confirmed as it would be in production.
func MaterialStability(t testing.TB, rule issues.Rule, stability Stability) {
	t.Helper()
	cycles := stability.Cycles
	if cycles <= 0 {
		cycles = 100
	}
	base := withDefaults(stability.View)
	state := &lifecycle{rule: rule, account: base.Account, now: base.AsOf, pending: map[string]issues.PendingMark{}}
	state.run(t, base, true)
	state.run(t, base, false)
	open := 0
	for id, issue := range state.issues {
		if issue.State.Active() {
			rejected, _, err := issues.Reject(issue, "rule-author", "rejected by the material stability check", "", state.now)
			if err != nil {
				t.Fatalf("material stability: reject %s: %v", issue.Owner, err)
			}
			rejected.Version++
			state.issues[id] = rejected
			open++
		}
	}
	if open == 0 {
		t.Fatalf("material stability: the rule raised no issue on the view; give it a view it finds something in")
	}
	reopens := 0
	for cycle := range cycles {
		data := withDefaults(issues.NewView(base).Data())
		if stability.Volatile != nil {
			stability.Volatile(cycle, &data)
		}
		reopens += state.run(t, data, false)
	}
	if reopens != 0 {
		t.Errorf("material stability: %d volatile cycles reopened rejected issues %d times; want 0 (a volatile fact is in Material)", cycles, reopens)
	}
	data := withDefaults(issues.NewView(base).Data())
	if stability.Material == nil {
		t.Fatalf("material stability: no material change given")
	}
	stability.Material(&data)
	reopened := state.run(t, data, false)
	if reopened < 1 || reopened > open {
		t.Errorf("material stability: one material change reopened %d rejected issues; want at least 1 and at most %d, once each", reopened, open)
	}
	if again := state.run(t, data, false); again != 0 {
		t.Errorf("material stability: the same material evidence reopened %d issues again; want 0", again)
	}
}

// Opens runs rule over views through the real life cycle, one evaluation
// per view, issues.ConfirmAfter apart and each a fresh read of every
// input, starting after a baseline evaluation of an empty account. It
// returns how many times an issue opened: a first open, or a reopen of a
// resolved issue. A pending mark that never confirms is not an open. Use
// it for flap tests: a deploy's passing states over many cycles must open
// nothing, a real outage exactly once.
func Opens(t testing.TB, rule issues.Rule, views []issues.ViewData) int {
	t.Helper()
	if len(views) == 0 {
		return 0
	}
	first := withDefaults(views[0])
	state := &lifecycle{rule: rule, account: first.Account, now: first.AsOf, pending: map[string]issues.PendingMark{}}
	empty := issues.NewView(first).Data()
	empty.Resources, empty.Health = nil, nil
	state.run(t, empty, true)
	opens := 0
	for _, data := range views {
		state.onOpen = func() { opens++ }
		state.run(t, withDefaults(data), false)
	}
	return opens
}

// lifecycle is the stored state the life cycle runs over, in memory.
type lifecycle struct {
	rule    issues.Rule
	account string
	now     time.Time
	issues  map[string]issues.Issue
	pending map[string]issues.PendingMark
	// onOpen, when set, is called for every issue that opens or reopens
	// from resolved.
	onOpen func()
}

// run evaluates once, issues.ConfirmAfter after the last, applies the changes and
// counts the rejected issues that reopened.
func (state *lifecycle) run(t testing.TB, data issues.ViewData, baseline bool) int {
	t.Helper()
	if state.issues == nil {
		state.issues = map[string]issues.Issue{}
	}
	state.now = state.now.Add(issues.ConfirmAfter)
	data.AsOf = state.now
	// Each cycle is a fresh read of every input.
	data.ReadAt = map[issues.ReadKey]time.Time{}
	for key := range data.Reads {
		data.ReadAt[key] = state.now
	}
	view := issues.NewView(data)
	stored := make([]issues.Issue, 0, len(state.issues))
	for _, issue := range state.issues {
		stored = append(stored, issue)
	}
	sort.Slice(stored, func(left, right int) bool { return stored[left].ID < stored[right].ID })
	result := issues.Advance(issues.Cycle{Account: state.account, Now: state.now, Issues: stored, Outcomes: []issues.RuleOutcome{outcomeOf(state.rule, view, baseline)},
		Pending: state.pending})
	for _, mark := range result.Pend {
		state.pending[mark.IssueID] = mark
	}
	for _, id := range result.Unpend {
		delete(state.pending, id)
	}
	reopened := 0
	for _, change := range result.Changes {
		// A rejection reopens from rejected, and from resolved when the
		// issue kept its rejection while it was not found.
		if change.Before != nil && change.Before.Rejection != nil && change.Issue.State == issues.StateRegressed {
			reopened++
		}
		if state.onOpen != nil && change.Issue.State.Active() && (change.Before == nil || change.Before.State == issues.StateResolved) {
			state.onOpen()
		}
		state.issues[change.Issue.ID] = change.Issue
	}
	return reopened
}
