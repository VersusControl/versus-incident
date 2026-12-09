package issues

import (
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// cappedRuleID is the rule of a capped, rotating per-item read in these
// tests: public database snapshots, read 100 a run.
const cappedRuleID = "public-db-snapshot"

// cappedRule raises each public snapshot a test has the capped read find,
// as the share rule does from its read's records: FirstPass on an item the
// read's first pass found, with the item's own creation time when known.
type cappedRule struct {
	mu      sync.Mutex
	found   map[string][]Finding
	started map[string]time.Time
}

func (*cappedRule) ID() string      { return cappedRuleID }
func (*cappedRule) Kind() Kind      { return KindSecurity }
func (*cappedRule) Inputs() []Input { return []Input{{Service: "s3"}} }

func (rule *cappedRule) Evaluate(view View) []Finding {
	rule.mu.Lock()
	defer rule.mu.Unlock()
	return slices.Clone(rule.found[view.Account()])
}

// find has the capped read find snapshot index of account: the first
// answer of an item its first pass (begun at the account's pass start)
// covers unless done, created at created (zero when the read cannot say).
func (rule *cappedRule) find(account string, index int, done bool, created time.Time) {
	rule.mu.Lock()
	defer rule.mu.Unlock()
	if rule.found == nil {
		rule.found = map[string][]Finding{}
	}
	name := "versus-db-manual-" + strconv.Itoa(index)
	finding := Finding{Owner: "arn:aws:rds:eu-west-1:" + account + ":snapshot:" + name,
		Region: "eu-west-1", Severity: SeverityHigh, Title: "Database snapshot " + name + " is public", Material: Material{"public": "yes"},
		SubjectAt: created}
	if !done {
		finding.FirstPass, finding.PassStartedAt = true, rule.started[account]
	}
	rule.found[account] = append(rule.found[account], finding)
}

// begin starts the account's first pass at.
func (rule *cappedRule) begin(account string, at time.Time) {
	rule.mu.Lock()
	defer rule.mu.Unlock()
	if rule.started == nil {
		rule.started = map[string]time.Time{}
	}
	rule.started[account] = at
}

// cappedRun is an estate whose public snapshots come in through a capped
// read: the first run finds one, later runs more.
func cappedRun(t *testing.T, accounts ...string) (*episodeRun, *cappedRule) {
	rule := &cappedRule{}
	run := newEpisodeRun(t, accounts...)
	run.rules = func() *Registry {
		registry := NewRegistry()
		if err := registry.Register(rule); err != nil {
			t.Fatal(err)
		}
		return registry
	}
	return run, rule
}

// partialPass stores the account's partial first-pass record of the capped
// read, as the collector does while the pass is incomplete.
func (source *collectingSource) partialPass(account string, read, total int) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.buckets[account] = append(source.buckets[account], model.Resource{
		ARN: "arn:aws:rds-snapshots:eu-west-1:" + account + ":first-pass/rds-snapshots", Service: "rds-snapshots", Type: model.SettingType,
		Account: account, Region: "eu-west-1", Name: "rds-snapshots", State: "partial",
		Attributes: map[string]string{model.AttrKind: model.FirstPassKind, model.AttrPassRead: strconv.Itoa(read), model.AttrPassTotal: strconv.Itoa(total)},
	})
}

// connectCapped connects account: its first read finds snapshot 0 among
// the first 100 of 300, and the summary goes out saying the read is
// partial.
func connectCapped(t *testing.T, run *episodeRun, rule *cappedRule, account string, summaries []map[string]int, pages int) {
	t.Helper()
	run.source.begin(account, run.now.Now())
	rule.begin(account, run.now.Now())
	run.source.readBuckets(account)
	run.source.partialPass(account, 100, 300)
	rule.find(account, 0, false, time.Time{})
	run.source.finish(account)
	run.evaluate()
	run.expect("the first read of "+account, summaries, pages, pages)
	got, _, _ := run.sent()
	last := got[len(got)-1]
	if !slices.ContainsFunc(last, func(alert Alert) bool {
		return slices.Contains(alert.Partial, "100 of 300 database snapshots read so far in eu-west-1; items that existed before are reported the same way, without paging; anything new still pages")
	}) {
		t.Fatalf("the first-read summary does not say the read is partial: %+v", last)
	}
}

// An item that existed when the account was connected but that the capped
// read's first pass only reached on a later run opens as existed when first
// read, pages nobody and goes out in a follow-up summary at its settle;
// the same after a restart in the middle of the pass, and for a second
// account joining later. An item the read finds created after the connect
// pages, and once the first pass is complete a new item pages as before.
func TestCappedFirstPassNeverPagesForWhatExisted(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run("restart "+strconv.FormatBool(restart), func(t *testing.T) {
			a, b := estateAccounts[0], estateAccounts[1]
			run, rule := cappedRun(t, a, b)
			run.connected.set(a)
			run.start(tenancy.DefaultOrgScope())
			connectCapped(t, run, rule, a, []map[string]int{{a: 1}}, 0)
			if restart {
				run.now.Add(time.Minute)
				run.start(tenancy.DefaultOrgScope())
			}

			// A later run of the pass reaches snapshot 250, shared before
			// the connect: held for the follow-up, no page.
			run.now.Add(2 * time.Minute)
			rule.find(a, 250, false, time.Time{})
			run.evaluate()
			run.expect("an existing item the pass reached later", []map[string]int{{a: 1}}, 0, 0)
			run.now.Add(FirstReadSettle)
			run.evaluate()
			run.expect("the follow-up at its settle", []map[string]int{{a: 1}, {a: 1}}, 0, 0)

			// An item created after the connect is new, even in the pass.
			run.now.Add(time.Minute)
			rule.find(a, 260, false, run.now.Now())
			run.evaluate()
			run.expect("an item created after the connect", []map[string]int{{a: 1}, {a: 1}}, 1, 1)

			// The pass complete: a new public item pages as before.
			run.now.Add(time.Minute)
			rule.find(a, 301, true, time.Time{})
			run.evaluate()
			run.expect("a new item after the pass", []map[string]int{{a: 1}, {a: 1}}, 2, 2)

			// A second account joins: the same for it.
			run.now.Add(time.Minute)
			run.connected.set(a, b)
			connectCapped(t, run, rule, b, []map[string]int{{a: 1}, {a: 1}, {b: 1}}, 2)
			run.now.Add(2 * time.Minute)
			rule.find(b, 250, false, time.Time{})
			run.evaluate()
			run.now.Add(FirstReadSettle)
			run.evaluate()
			run.expect("the second account's follow-up", []map[string]int{{a: 1}, {a: 1}, {b: 1}, {b: 1}}, 2, 2)
		})
	}
}

// openedDetail is the detail an issue opened with.
func openedDetail(t *testing.T, result Result, id string) string {
	t.Helper()
	for _, change := range result.Changes {
		if change.Issue.ID != id {
			continue
		}
		for _, event := range change.Events {
			if event.Kind == EventOpened {
				return event.Detail
			}
		}
	}
	t.Fatalf("issue %s did not open: %+v", id, result.Changes)
	return ""
}

// A first-pass item is judged against its own pass's start, not the
// account's first read: an item created after the account was connected
// but before a Region added later began its pass existed when that pass
// first read it; one created after the pass began is new. An account with
// no stored episode is judged the same way.
func TestFirstPassItemJudgedAgainstItsPassStart(t *testing.T) {
	passStart := start.Add(24 * time.Hour)
	now := passStart.Add(time.Hour)
	outcome := func(finding Finding) RuleOutcome {
		return RuleOutcome{Rule: cappedRuleID, Kind: KindSecurity, Assessment: AssessComplete, Findings: []Finding{finding},
			Regions: map[string]Assessed{"eu-west-1": {Assessment: AssessComplete}}}
	}
	item := func(name string, created time.Time) Finding {
		return Finding{Owner: "arn:aws:rds:us-east-2:" + testAccount + ":snapshot:" + name, Region: "eu-west-1", Severity: SeverityHigh,
			Title: name, Material: Material{"public": "yes"}, FirstPass: true, PassStartedAt: passStart, SubjectAt: created}
	}
	for name, tc := range map[string]struct {
		finding Finding
		want    string
	}{
		"created after the connect, before the Region's pass": {item("before-pass", start.Add(time.Hour)), "existed when first read"},
		"created after the Region's pass began":               {item("after-pass", passStart.Add(time.Minute)), "found by rule " + cappedRuleID},
	} {
		result := Advance(Cycle{Account: testAccount, Now: now, Outcomes: []RuleOutcome{outcome(tc.finding)}})
		if got := openedDetail(t, result, IssueID(cappedRuleID, tc.finding.Owner)); got != tc.want {
			t.Fatalf("%s: opened as %q; want %q", name, got, tc.want)
		}
	}
}

// A follow-up episode of a capped read's first pass does not keep the
// account from settling for other rules: a rule first assessed in the
// same evaluation still pages for what it finds new afterwards.
func TestFollowUpEpisodeLeavesTheAccountSettled(t *testing.T) {
	a := estateAccounts[0]
	rule := &cappedRule{}
	run := newEpisodeRun(t, a)
	run.rules = func() *Registry {
		registry := NewRegistry()
		if err := registry.Register(rule); err != nil {
			t.Fatal(err)
		}
		if err := registry.Register(instanceDownRule{}); err != nil {
			t.Fatal(err)
		}
		return registry
	}
	run.start(tenancy.DefaultOrgScope())
	run.source.read(a, "ec2", "eu-west-1", ReadNotRead)
	connectCapped(t, run, rule, a, []map[string]int{{a: 1}}, 0)
	// The pass reaches an item that existed, and the instances are read
	// for the first time, in the same evaluation.
	run.now.Add(2 * time.Minute)
	rule.find(a, 250, false, time.Time{})
	run.source.read(a, "ec2", "eu-west-1", ReadOK)
	run.evaluate()
	run.expect("the pass's item and the instances first read", []map[string]int{{a: 1}}, 0, 0)
	run.now.Add(time.Minute)
	run.source.instanceDown(a, "eu-west-1", "new-box")
	run.evaluate()
	run.expect("a new instance down while the follow-up waits", []map[string]int{{a: 1}}, 1, 1)
}
