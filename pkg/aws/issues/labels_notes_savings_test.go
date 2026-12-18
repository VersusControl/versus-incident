package issues

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

const trustedAccount = "555500007777"

var trustingRole = model.Resource{ARN: "arn:aws:iam::" + testAccount + ":role/deploy", Service: "iam", Type: "role", Account: testAccount,
	Region: model.GlobalRegion, Name: "deploy", Relations: []model.Relation{{Type: model.RelationTrusts, Target: trustedAccount, Kind: model.RelationKindMayAccess}}}

// labelRule finds roles trusting an account the labels call unknown.
type labelRule struct{}

func (labelRule) ID() string        { return "label-rule" }
func (labelRule) Kind() Kind        { return KindSecurity }
func (labelRule) Inputs() []Input   { return []Input{{Service: "iam"}} }
func (labelRule) ReadsLabels() bool { return true }
func (labelRule) Evaluate(view View) []Finding {
	var out []Finding
	for _, edge := range view.Relations(model.RelationTrusts) {
		if label, ok := view.AccountLabel(edge.Relation.Target); ok && label.Label == "unknown" {
			out = append(out, Finding{Owner: edge.From, Severity: SeverityMedium, Title: "trusts an unknown account", Material: Material{"account": edge.Relation.Target}})
		}
	}
	return out
}

func roleView(labels map[string]AccountLabel) View {
	return NewView(ViewData{Account: testAccount, AsOf: start, Resources: []model.Resource{trustingRole}, Labels: labels,
		Reads: map[ReadKey]Read{{Service: "iam", Region: model.GlobalRegion}: ReadOK}})
}

// outcomeFor is one evaluation of rule over view as the evaluator builds
// it, account-wide.
func outcomeFor(rule Rule, view View) RuleOutcome {
	whole := AssessWhere(rule, view, "")
	return RuleOutcome{Rule: rule.ID(), Kind: rule.Kind(), Assessment: whole.Assessment, Missing: whole.Missing, Needs: whole.Needs, Add: whole.Add, Fix: whole.Fix,
		Findings: rule.Evaluate(view)}
}

// A rule that judges accounts by their labels is not assessed when the
// label read failed (missing "labels", nothing to add): the trust issue it
// opened stays open with its severity and material, marked only as not
// confirmable for that read, and nothing new opens. Labels that were read
// but name no account are a read: every account is unknown.
func TestLabelRuleIsNotAssessedWithoutLabels(t *testing.T) {
	read := roleView(map[string]AccountLabel{})
	if assessed := AssessWhere(labelRule{}, read, ""); assessed.Assessment != AssessComplete || len(labelRule{}.Evaluate(read)) != 1 {
		t.Fatalf("labels read, none set: %+v; want complete with the unknown trust", assessed)
	}
	failed := roleView(nil)
	assessed := AssessWhere(labelRule{}, failed, "")
	if assessed.Assessment != AssessNotAssessed || len(assessed.Missing) != 1 || assessed.Missing[0] != "labels" || len(assessed.Add) != 0 {
		t.Fatalf("label read failed: %+v; want not assessed, missing labels, nothing to add", assessed)
	}
	// Open the issue with labels, then evaluate once without them.
	opened := Advance(Cycle{Account: testAccount, Now: start, Outcomes: []RuleOutcome{outcomeFor(labelRule{}, read)}})
	if len(opened.Changes) != 1 {
		t.Fatalf("first evaluation: %d changes; want the trust issue to open", len(opened.Changes))
	}
	issue := opened.Changes[0].Issue
	issue.Version = 1
	after := Advance(Cycle{Account: testAccount, Now: start.Add(time.Hour), Issues: []Issue{issue}, Outcomes: []RuleOutcome{outcomeFor(labelRule{}, failed)}})
	if len(after.NotAssessed) != 1 || after.NotAssessed[0].Missing[0] != "the account labels" {
		t.Fatalf("not assessed = %+v; want one row missing labels", after.NotAssessed)
	}
	for _, change := range after.Changes {
		kept := change.Issue
		if change.Before == nil || kept.ID != issue.ID || kept.State != StateOpen || kept.Severity != issue.Severity || kept.Digest != issue.Digest ||
			kept.Confirm != CantConfirm {
			t.Fatalf("a failed label read changed the trust issue to %+v; want it open, unchanged, marked can't confirm", kept)
		}
	}
}

// A snapshot source whose labeler fails gives a view with no labels; one
// whose labeler works gives labels even when none names an account.
func TestSourceLabelReadFailureLeavesNoLabels(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return start }))
	if _, err := store.Commit(model.Unit{Account: testAccount, Region: model.GlobalRegion, Service: "iam"}, snapshot.Candidate{Resources: []model.Resource{trustingRole}}); err != nil {
		t.Fatal(err)
	}
	failing := func(context.Context) (func(string) AccountLabel, error) {
		return nil, errors.New("settings unavailable")
	}
	view, err := NewSnapshotSource(store, WithLabeler(failing)).View(context.Background(), testAccount)
	if err != nil {
		t.Fatal(err)
	}
	if assessed := AssessWhere(labelRule{}, view, ""); assessed.Assessment != AssessNotAssessed {
		t.Fatalf("failed label read: %s; want not assessed", assessed.Assessment)
	}
	nobody := func(context.Context) (func(string) AccountLabel, error) {
		return func(string) AccountLabel { return AccountLabel{Label: "unknown"} }, nil
	}
	view, err = NewSnapshotSource(store, WithLabeler(nobody)).View(context.Background(), testAccount)
	if err != nil {
		t.Fatal(err)
	}
	if assessed := AssessWhere(labelRule{}, view, ""); assessed.Assessment != AssessComplete {
		t.Fatalf("labels read with none set: %s; want complete", assessed.Assessment)
	}
}

// noteRule is assessed and notes the roles it does not judge.
type noteRule struct{ *testRule }

func (noteRule) Notes(View) []string {
	return []string{"2 CI roles use an unrecognised OIDC provider and are not judged"}
}

// An assessed rule's notes reach the not-assessed answer with nothing to
// add, for an account with nothing missing too; a rule that is not
// assessed gives its missing row, not its notes.
func TestNotAssessedNowCarriesNotes(t *testing.T) {
	source := newFakeSource(testAccount)
	rules := NewRegistry()
	if err := rules.Register(noteRule{&testRule{id: "note-rule", kind: KindSecurity, inputs: []Input{{Service: "s3"}}}}); err != nil {
		t.Fatal(err)
	}
	got, err := NotAssessedNow(context.Background(), source, rules, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].NotAssessed == nil || len(got[0].NotAssessed) != 0 || len(got[0].Notes) != 1 || got[0].Notes[0].Rule != "note-rule" {
		t.Fatalf("notes = %+v; want one note and an empty not-assessed list", got)
	}
	source.read(testAccount, "s3", "eu-west-1", ReadNotRead)
	got, err = NotAssessedNow(context.Background(), source, rules, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0].Notes) != 0 || len(got[0].NotAssessed) == 0 {
		t.Fatalf("not assessed with a note: %+v; want the missing rows only", got)
	}
}

// A snapshot source reads the account's FinOps savings into the view; a
// failed read leaves every saving not known.
func TestSourceReadsSavings(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return start }))
	if _, err := store.Commit(model.Unit{Account: testAccount, Region: model.GlobalRegion, Service: "iam"}, snapshot.Candidate{Resources: []model.Resource{trustingRole}}); err != nil {
		t.Fatal(err)
	}
	savings := func(_ context.Context, account string) (map[string]int64, error) {
		if account != testAccount {
			return nil, nil
		}
		return map[string]int64{"vol-01": 8_000_000}, nil
	}
	view, err := NewSnapshotSource(store, WithSavings(savings)).View(context.Background(), testAccount)
	if err != nil {
		t.Fatal(err)
	}
	if micros, ok := view.Saving("vol-01"); !ok || micros != 8_000_000 {
		t.Fatalf("saving = %d, %v; want 8,000,000", micros, ok)
	}
	if _, ok := view.Saving("vol-02"); ok {
		t.Fatal("a volume FinOps has no saving for reads as known")
	}
	failing := func(context.Context, string) (map[string]int64, error) {
		return nil, errors.New("cost cache unavailable")
	}
	view, err = NewSnapshotSource(store, WithSavings(failing)).View(context.Background(), testAccount)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := view.Saving("vol-01"); ok {
		t.Fatal("a failed savings read gave a saving")
	}
}

// A Region where every input a rule misses is off in AWS (the service, or
// the Region itself, not turned on) has nothing to assess: it is not
// listed as not assessed. A Region never read still is, and an input off
// in every Region is still not assessed for the whole account.
func TestNotAssessedNowLeavesOutRegionsWithNothingToRead(t *testing.T) {
	rules := NewRegistry()
	if err := rules.Register(&testRule{id: "detector-findings", kind: KindSecurity, inputs: []Input{{Service: "guardduty"}}}); err != nil {
		t.Fatal(err)
	}
	where := func(got []AccountNotAssessed) map[string]bool {
		out := map[string]bool{}
		for _, account := range got {
			for _, row := range account.NotAssessed {
				out[row.Region] = true
			}
		}
		return out
	}

	source := newFakeSource(testAccount)
	source.read(testAccount, "guardduty", "eu-west-1", ReadOK)
	source.read(testAccount, "guardduty", "ap-east-1", ReadOffInAWS)
	source.read(testAccount, "guardduty", "us-west-2", ReadNotRead)
	got, err := NotAssessedNow(context.Background(), source, rules, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rows := where(got); rows["ap-east-1"] || !rows["us-west-2"] || rows["eu-west-1"] {
		t.Fatalf("not assessed in %v; want us-west-2 only, never the Region with nothing to read", rows)
	}

	off := newFakeSource(testAccount)
	off.read(testAccount, "guardduty", "eu-west-1", ReadOffInAWS)
	off.read(testAccount, "guardduty", "ap-east-1", ReadOffInAWS)
	got, err = NotAssessedNow(context.Background(), off, rules, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rows := where(got); len(rows) != 1 || !rows[""] {
		t.Fatalf("not assessed in %v; want the whole account only, off in every Region", rows)
	}
}
