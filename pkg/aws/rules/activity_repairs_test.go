package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/graph"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules/rulestest"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	_ "github.com/VersusControl/versus-incident/pkg/storage/sqlitedriver"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// A person changing the trust of a role that trusts an unknown account is
// evidence on that trust issue and one step up; it opens no issue of its
// own, and a change to a role no trust issue holds raises nothing.
func TestTrustChangeIsEvidenceOnTheTrustIssue(t *testing.T) {
	deploy := role("deploy", nil, outsideAccount)
	update := change("UpdateAssumeRolePolicy", time.Hour, model.ActorPerson, personARN, deploy.ARN)
	view := withChanges(trustView(deploy, use("deploy", false, 200)), update)
	got := (trustChangedBy{}).Evaluate(issues.NewView(view))
	if len(got) != 1 || got[0].Severity != issues.SeverityMedium || !evidenceHas(got[0], "Trust changed by a person ("+personARN+")") {
		t.Fatalf("trust issue = %+v; want one, low raised to medium, naming the person", got)
	}
	if found := (persistenceByPerson{}).Evaluate(issues.NewView(view)); len(found) != 0 {
		t.Fatalf("persistence raised a second issue on the trust change: %+v", found)
	}
	known := role("internal", nil, siblingAccount)
	quiet := withChanges(trustView(known, use("internal", true, 1)), change("UpdateAssumeRolePolicy", time.Hour, model.ActorPerson, personARN, known.ARN))
	if found := (trustChangedBy{}).Evaluate(issues.NewView(quiet)); len(found) != 0 {
		t.Fatalf("a trust change on a role with no trust issue raised %+v", found)
	}
}

// An inline policy a person put counts as administrator rights only when
// the verdict read after that very event says so.
func TestInlinePolicyVerdictAfterTheEvent(t *testing.T) {
	put := change("PutUserPolicy", time.Hour, model.ActorPerson, personARN, userTarget)
	put.ID = "evt-inline-1"
	verdict := func(admin, event string) model.Resource {
		return resource(inputRoleUse, model.SettingType, userTarget+"#inline-admin", "svc-report", "",
			map[string]string{model.AttrKind: inlineAdminKind, model.AttrSubject: userTarget, model.AttrAdmin: admin, model.AttrFindingID: event})
	}
	view := func(records ...model.Resource) issues.ViewData {
		return withChanges(labelled(viewOf([]string{inputCloudTrail}, records)), put)
	}
	rulestest.Run(t, persistenceByPerson{}, []rulestest.Case{
		{Name: "the policy grants everything", View: view(verdict("yes", put.ID)),
			Want: []rulestest.Want{{Owner: userTarget, Region: model.GlobalRegion, Severity: issues.SeverityHigh, TitleHas: "administrator rights"}}},
		{Name: "it does not", View: view(verdict("no", put.ID))},
		{Name: "a verdict of another event", View: view(verdict("yes", "evt-older"))},
		{Name: "not read yet", View: view()},
	})
	// A later, harmless policy on the same user keeps the earlier
	// administrator verdict.
	later := change("PutUserPolicy", 30*time.Minute, model.ActorPerson, personARN, userTarget)
	later.ID = "evt-inline-2"
	second := verdict("no", later.ID)
	second.ARN = userTarget + "#inline-admin/read-logs"
	both := withChanges(view(verdict("yes", put.ID), second), later)
	if got := (persistenceByPerson{}).Evaluate(issues.NewView(both)); len(got) != 1 {
		t.Fatalf("an admin policy and a later harmless one = %+v; want the admin rights still raised", got)
	}
}

// Only an event of the resource's own Region speaks for it: a recorder of
// the same name stopped in one Region says nothing about another's.
func TestDetectionOffMatchesTheRegion(t *testing.T) {
	recorder := func(region, state, seenOn string) model.Resource {
		record := resource(inputConfig, "configuration-recorder", model.ARN("aws", "config", region, rulestest.Account, "configuration-recorder/default/x"),
			"default", state, map[string]string{model.AttrSeenOn: seenOn})
		record.Region = region
		return record
	}
	stop := change("StopConfigurationRecorder", time.Hour, model.ActorPerson, personARN)
	stop.Unresolved, stop.Fields = []string{"default"}, map[string]string{"recorder": "default"}
	view := withChanges(viewOf(detectionInputs, []model.Resource{recorder(testRegion, "stopped", ""), recorder(otherRegion, "stopped", "")}), stop)
	view.Reads[issues.ReadKey{Service: inputConfig, Region: otherRegion}] = issues.ReadOK
	got := (detectionOff{}).Evaluate(issues.NewView(view))
	if len(got) != 1 || got[0].Region != testRegion {
		t.Fatalf("detection off = %+v; want only %s, whose Region the stop event is in", got, testRegion)
	}
}

// UpdateDetector switches a detector off only when it says enable=false.
func TestUpdateDetectorCountsOnlyWhenDisabling(t *testing.T) {
	update := func(enable string) model.Change {
		item := change("UpdateDetector", time.Hour, model.ActorPerson, personARN)
		item.Fields = map[string]string{"enable": enable}
		return item
	}
	view := func(item model.Change) issues.ViewData {
		return withChanges(viewOf(detectionInputs, []model.Resource{statusRecord(inputGuardDuty, "off", "")}), item)
	}
	if got := (detectionOff{}).Evaluate(issues.NewView(view(update("true")))); len(got) != 0 {
		t.Fatalf("an UpdateDetector that enables it raised %+v", got)
	}
	if got := (detectionOff{}).Evaluate(issues.NewView(view(update("false")))); len(got) != 1 {
		t.Fatalf("an UpdateDetector that disables it raised %+v; want one", got)
	}
}

// Rule 3 credits a change only when it says it opened what the issue
// holds: a rule from the whole internet over the issue's port, or the
// bucket's block removed; a policy rewrite is never credited.
func TestOpenedByOnlyAMatchingEvent(t *testing.T) {
	group := ec2ARN("security-group", "sg-ssh")
	ingress := func(from, to, class string) model.Change {
		item := change("AuthorizeSecurityGroupIngress", time.Hour, model.ActorPerson, personARN, group)
		item.Fields = map[string]string{"from_port": from, "to_port": to, "cidr_class": class}
		return item
	}
	opened := func(item model.Change) bool {
		view := withChanges(findingsNet(), item)
		for _, finding := range (withImported{internetPath{}}).Evaluate(issues.NewView(view)) {
			if evidenceHas(finding, "Opened by") {
				return true
			}
		}
		return false
	}
	for name, tc := range map[string]struct {
		item model.Change
		want bool
	}{
		"port 22 from the internet":         {ingress("22", "22", changes.CIDRInternet), true},
		"a range over 22 from the internet": {ingress("0", "1024", changes.CIDRInternet), true},
		"port 443 from the internet":        {ingress("443", "443", changes.CIDRInternet), false},
		"port 22 from a private range":      {ingress("22", "22", changes.CIDROther), false},
	} {
		if got := opened(tc.item); got != tc.want {
			t.Errorf("%s: credited %v; want %v", name, got, tc.want)
		}
	}
	public := model.Resource{ARN: "arn:aws:s3:::scratch", Service: inputS3, Type: "bucket", Account: rulestest.Account, Region: testRegion, Name: "scratch",
		Attributes: map[string]string{model.AttrBucketBlock: "none", model.AttrAccountBlock: "none", model.AttrPolicyPublic: "yes"}}
	for name, tc := range map[string]struct {
		event string
		want  bool
	}{"the block removed": {"DeleteBucketPublicAccessBlock", true}, "a policy rewrite": {"PutBucketPolicy", false}} {
		view := withChanges(viewOf([]string{inputS3}, []model.Resource{public}), change(tc.event, time.Hour, model.ActorPerson, personARN, public.ARN))
		got := (withImported{publicBucket{}}).Evaluate(issues.NewView(view))
		if len(got) != 1 || evidenceHas(got[0], "Opened by") != tc.want {
			t.Errorf("%s: %+v; want credited %v", name, got, tc.want)
		}
	}
}

// Two email-named users, masked alike for display, are two principals for
// probing; a password given to a masked user matches its credential row
// by key.
func TestMaskedPrincipalsStayApart(t *testing.T) {
	model.SetPrincipalKeySecret([]byte("rules-test-secret-of-32-bytes-ok"))
	t.Cleanup(func() { model.SetPrincipalKeySecret(nil) })
	burst := func(user string) []model.Change {
		calls := deniedBurst(user, 22, 6, 2*time.Hour)
		for index := range calls {
			calls[index].Actor.Key = model.PrincipalKey(user)
			calls[index].Actor.PrincipalARN = "arn:aws:iam::" + rulestest.Account + ":user/" + changes.MaskedEmail
		}
		return calls
	}
	alice := "arn:aws:iam::" + rulestest.Account + ":user/alice@example.com"
	bob := "arn:aws:iam::" + rulestest.Account + ":user/bob@example.com"
	view := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), append(burst(alice), burst(bob)...)...)
	if got := (probing{}).Evaluate(issues.NewView(view)); len(got) != 2 {
		t.Fatalf("two masked users = %d probing issues; want 2", len(got))
	}
	login := change("CreateLoginProfile", time.Hour, model.ActorPerson, personARN)
	login.Unresolved = []string{"arn:aws:iam::" + rulestest.Account + ":user/" + changes.MaskedEmail}
	login.MaskedKeys = []string{model.PrincipalKey(alice)}
	found := (persistenceByPerson{}).Evaluate(issues.NewView(withChanges(labelled(viewOf([]string{inputCloudTrail},
		[]model.Resource{credentialRow(alice, "yes")})), login)))
	if len(found) != 1 || !strings.HasPrefix(found[0].Owner, "principal-key/") || strings.Contains(found[0].Owner, "@") {
		t.Fatalf("masked user's password = %+v; want one issue owned by its key, never the email", found)
	}
	// With no secret loaded there are no keys: masked principals are
	// neither grouped nor matched, never merged into one.
	model.SetPrincipalKeySecret(nil)
	if got := (probing{}).Evaluate(issues.NewView(withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), append(burst(alice), burst(bob)...)...))); len(got) != 0 {
		t.Fatalf("masked users with no secret = %+v; want none", got)
	}
}

// A burst is judged whole: one whose calls start over a day ago but end
// within it is raised, at its peak; one that ended over a day ago resolves.
func TestProbingBurstWindow(t *testing.T) {
	view := func(calls []model.Change) issues.ViewData {
		return withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), calls...)
	}
	ending := deniedBurst(outsideRole, 25, 6, 24*time.Hour+20*time.Minute)
	if got := (probing{}).Evaluate(issues.NewView(view(ending))); len(got) != 1 || got[0].Material["band"] != "16-31" {
		t.Fatalf("a burst that ends within the day = %+v; want one, band 16-31", got)
	}
	over := deniedBurst(outsideRole, 25, 6, 25*time.Hour+30*time.Minute)
	if got := (probing{}).Evaluate(issues.NewView(view(over))); len(got) != 0 {
		t.Fatalf("a burst that ended over a day ago = %+v; want none", got)
	}
}

// A key that comes into use while pending deletion reopens a rejected
// issue (it turns critical); the time of its scheduling does not.
func TestKeyPendingDeletionReopensOnlyWhenItComesIntoUse(t *testing.T) {
	view := viewOf([]string{inputKMS}, []model.Resource{keyRecord("k1", "CUSTOMER", "PendingDeletion")})
	rulestest.MaterialStability(t, keyPendingDeletion{}, rulestest.Stability{
		View: view,
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Changes = []model.Change{change("ScheduleKeyDeletion", time.Duration(cycle)*time.Minute, model.ActorPerson, personARN, arnOf("kms", "key/k1"))}
		},
		Material: func(data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrInUseBy] = "vol-0attached"
		},
	})
}

// A change read that failed judges nothing: probing raises nothing from
// it.
func TestIncompleteChangesJudgeNothing(t *testing.T) {
	view := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), deniedBurst(outsideRole, 30, 6, 2*time.Hour)...)
	view.ChangesComplete = false
	if got := (probing{}).Evaluate(issues.NewView(view)); len(got) != 0 {
		t.Fatalf("probing from a capped read = %+v; want none", got)
	}
}

// A trail read from another Region than its home is matched to the stop
// event of its home Region, the Region in its ARN.
func TestTrailMatchedByItsHomeRegion(t *testing.T) {
	trail := trailRecord("no", "")
	trail.ARN = model.ARN("aws", "cloudtrail", otherRegion, rulestest.Account, "trail/audit")
	stop := change("StopLogging", time.Hour, model.ActorPerson, personARN, trail.ARN)
	stop.Region = otherRegion
	got := (detectionOff{}).Evaluate(issues.NewView(withChanges(viewOf(detectionInputs, []model.Resource{trail}), stop)))
	if len(got) != 1 || got[0].Region != otherRegion {
		t.Fatalf("a trail read from %s, stopped in its home %s = %+v; want one issue in %s", testRegion, otherRegion, got, otherRegion)
	}
}

// A key whose Region has more volumes than were read says its use is
// unknown past the cap, never that it is not in use.
func TestKeyUseUnknownBeyondTheVolumesRead(t *testing.T) {
	key := keyRecord("k1", "CUSTOMER", "PendingDeletion")
	key.Attributes[model.AttrNotRead] = "DescribeVolumes"
	got := (keyPendingDeletion{}).Evaluate(issues.NewView(viewOf([]string{inputKMS}, []model.Resource{key})))
	if len(got) != 1 {
		t.Fatalf("findings = %+v; want one", got)
	}
	found := false
	for _, evidence := range got[0].Evidence {
		if strings.Contains(strings.ToLower(evidence.Text), "not in use") {
			t.Fatalf("evidence %q claims the key is not in use", evidence.Text)
		}
		if evidence.Text == "In use: unknown beyond 2,000 volumes in "+testRegion && evidence.Status == issues.EvidenceNotRead {
			found = true
		}
	}
	if !found {
		t.Fatalf("evidence = %+v; want use unknown beyond 2,000 volumes", got[0].Evidence)
	}
}

// cycleSource serves the view a test sets before each evaluation.
type cycleSource struct{ view *issues.ViewData }

func (source cycleSource) Accounts(context.Context) ([]string, error) {
	return []string{source.view.Account}, nil
}

func (source cycleSource) View(context.Context, string) (issues.View, error) {
	return issues.NewView(*source.view), nil
}

// floodView is a view whose read of denied attempts was capped: it holds
// the newest RuleFailureCap of calls, as the store returns them.
func floodView(calls []model.Change, labels func(issues.ViewData) issues.ViewData) issues.ViewData {
	sorted := slices.Clone(calls)
	slices.SortFunc(sorted, func(left, right model.Change) int { return right.Time.Compare(left.Time) })
	view := withChanges(labels(viewOf([]string{inputCloudTrail}, nil)), sorted[:min(len(sorted), snapshot.RuleFailureCap)]...)
	view.FailedChangesCapped = len(sorted) > snapshot.RuleFailureCap
	return view
}

// flood is count denied write calls across six APIs from principal,
// spread evenly over the hour before ago.
func flood(principal string, count int, ago time.Duration) []model.Change {
	out := make([]model.Change, 0, count)
	step := time.Hour / time.Duration(count)
	for index := range count {
		item := change("Create"+strings.Repeat("X", index%6), ago+time.Duration(index)*step, model.ActorPerson, principal)
		item.ID = fmt.Sprintf("%s-%05d", principal, index)
		item.ErrorCode = "AccessDenied"
		out = append(out, item)
	}
	return out
}

// cappedStep is one evaluation of a capped-read scenario and what the
// stored issue must be after it.
type cappedStep struct {
	name     string
	view     issues.ViewData
	state    issues.State
	severity issues.Severity
	evidence string
}

// runCappedSteps evaluates rule over steps, one evaluator and one store,
// and checks the issue on owner after each.
func runCappedSteps(t *testing.T, rule issues.Rule, owner string, steps []cappedStep) {
	t.Helper()
	registry := issues.NewRegistry()
	if err := registry.Register(rule); err != nil {
		t.Fatal(err)
	}
	now := rulestest.Now
	view := steps[0].view
	provider, scope := storage.NewMemory(), tenancy.DefaultOrgScope()
	evaluator, err := issues.NewEvaluator(provider, scope, cycleSource{view: &view}, issues.WithRules(registry), issues.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	actions, _ := issues.NewActions(provider, scope, func() time.Time { return now })
	id := issues.IssueID(rule.ID(), issues.OwnerKey(rulestest.Account, owner))
	for _, step := range steps {
		now = now.Add(10 * time.Minute)
		view = step.view
		if _, err := evaluator.Evaluate(context.Background()); err != nil {
			t.Fatal(err)
		}
		issue, _, err := actions.Get(context.Background(), id)
		if err != nil {
			t.Fatalf("%s: no issue on %s: %v", step.name, owner, err)
		}
		if issue.State != step.state || (step.severity != "" && issue.Severity != step.severity) {
			t.Fatalf("%s: issue is %s, %s; want %s, %s", step.name, issue.State, issue.Severity, step.state, step.severity)
		}
		if step.evidence != "" && !slices.ContainsFunc(issue.Evidence, func(evidence issues.Evidence) bool { return strings.Contains(evidence.Text, step.evidence) }) {
			t.Fatalf("%s: evidence %+v; want %q", step.name, issue.Evidence, step.evidence)
		}
	}
}

// A capped read of denied attempts holds the newest of them, so a flood
// of denials still opens the probing issue, its count read as a lower
// bound, and later capped reads never resolve or lower it: only a
// complete read does.
func TestProbingOnACappedReadOfDeniedCalls(t *testing.T) {
	burst := flood(outsideRole, 10_000, 2*time.Hour)
	// A second caller's flood, newer than the burst, that fills the cap on
	// its own: a capped read then holds none of the burst.
	scanner := flood("arn:aws:iam::"+outsideAccount+":role/scanner", snapshot.RuleFailureCap+1, 0)
	known := func(view issues.ViewData) issues.ViewData {
		view = labelled(view)
		view.Labels[outsideAccount] = issues.AccountLabel{Label: graph.LabelKnown, Name: "partner"}
		return view
	}
	complete := floodView(burst[:100], known)
	for _, tc := range []struct {
		name  string
		steps []cappedStep
	}{
		{"a flood of 10,000 denials in one hour opens and stays open", []cappedStep{
			{"the first capped read", floodView(burst, labelled), issues.StateOpen, issues.SeverityHigh, "At least 5,000 denied write calls within an hour across 6 APIs"},
			{"a later capped read", floodView(burst, labelled), issues.StateOpen, issues.SeverityHigh, "Only the newest 5,000 denied calls"},
			{"a capped read the burst is not in", floodView(append(slices.Clone(burst), scanner...), labelled), issues.StateOpen, issues.SeverityHigh, ""},
			{"a complete read without the burst", floodView(scanner[:100], labelled), issues.StateResolved, "", ""},
		}},
		{"a capped read never lowers the issue", []cappedStep{
			{"the first capped read", floodView(burst, labelled), issues.StateOpen, issues.SeverityHigh, "At least 5,000"},
			{"the account labelled, read capped", floodView(burst, known), issues.StateOpen, issues.SeverityHigh, ""},
			{"the account labelled, read in full", complete, issues.StateOpen, issues.SeverityMedium, "100 denied write calls"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { runCappedSteps(t, probing{}, outsideRole, tc.steps) })
	}
	view := floodView(burst, labelled)
	if assessment, missing := issues.Assess(probing{}, issues.NewView(view)); assessment != issues.AssessPartial || len(missing) == 0 {
		t.Fatalf("probing on capped denials is %s, missing %v; want partial, naming the cap", assessment, missing)
	}
	view.FailedChangesCapped = false
	if assessment, _ := issues.Assess(probing{}, issues.NewView(view)); assessment != issues.AssessComplete {
		t.Fatalf("probing with the denials read in full is %s; want complete", assessment)
	}
}

// A capped read of the named events holds the newest of them: a person
// giving another user a password still opens the persistence issue from
// it, and a capped read that no longer holds the event never resolves it.
func TestPersistenceOnACappedRead(t *testing.T) {
	capped := func(changes ...model.Change) issues.ViewData {
		view := withChanges(labelled(viewOf([]string{inputCloudTrail}, []model.Resource{credentialRow(userTarget, "yes")})), changes...)
		view.ChangesComplete, view.ChangesCapped = false, true
		for key := range view.Reads {
			if key.Service == inputCloudTrail {
				view.Reads[key] = issues.ReadCapped
			}
		}
		return view
	}
	login := change("CreateLoginProfile", time.Hour, model.ActorPerson, personARN, userTarget)
	// A newer event on another user: the read past the login still
	// judges the account.
	otherUser := "arn:aws:iam::" + rulestest.Account + ":user/svc-build"
	other := change("CreateLoginProfile", time.Minute, model.ActorPerson, personARN, otherUser)
	if assessment, _ := issues.Assess(persistenceByPerson{}, issues.NewView(capped(login))); assessment != issues.AssessPartial {
		t.Fatalf("persistence on a capped read is %s; want partial", assessment)
	}
	runCappedSteps(t, persistenceByPerson{}, userTarget, []cappedStep{
		{"a capped read holding the event", capped(login), issues.StateOpen, issues.SeverityHigh, "by a person"},
		{"a capped read past the event", capped(other), issues.StateOpen, issues.SeverityHigh, ""},
		{"a complete read with no event", withChanges(labelled(viewOf([]string{inputCloudTrail}, []model.Resource{credentialRow(userTarget, "yes")})), other),
			issues.StateResolved, "", ""},
	})
}

// Raise evidence carries its event's time, so a partial read can tell a
// raise still in the change window from one that left it.
func TestRaiseEvidenceCarriesItsEventTime(t *testing.T) {
	raiseAt := func(finding issues.Finding) time.Time {
		for _, evidence := range finding.Evidence {
			if evidence.Raise {
				return evidence.AsOf
			}
		}
		return time.Time{}
	}
	deploy := role("deploy", nil, outsideAccount)
	update := change("UpdateAssumeRolePolicy", time.Hour, model.ActorPerson, personARN, deploy.ARN)
	trust := (trustChangedBy{}).Evaluate(issues.NewView(withChanges(trustView(deploy, use("deploy", false, 200)), update)))
	if len(trust) != 1 || !raiseAt(trust[0]).Equal(update.Time) {
		t.Fatalf("trust raise = %+v; want the evidence at %v", trust, update.Time)
	}
	function := arnOf("lambda", "function:orders")
	url := resource(inputFunctionURLs, model.SettingType, function+"#url", "orders", "", map[string]string{model.AttrSubject: function, model.AttrAuth: "NONE"})
	opened := change("AddPermission20150331v2", 2*time.Hour, model.ActorPerson, personARN, function)
	opened.Fields = map[string]string{"principal": "*"}
	exposure := (withImported{functionURLOpen{}}).Evaluate(issues.NewView(withChanges(viewOf([]string{inputFunctionURLs}, []model.Resource{url}), opened)))
	if len(exposure) != 1 || !raiseAt(exposure[0]).Equal(opened.Time) {
		t.Fatalf("exposure raise = %+v; want the evidence at %v", exposure, opened.Time)
	}
}

// A masked actor with no key is never grouped by its masked ARN, which
// names more than one person.
func TestMaskedActorWithoutAKeyIsSkipped(t *testing.T) {
	model.SetPrincipalKeySecret([]byte("rules-test-secret-of-32-bytes-ok"))
	t.Cleanup(func() { model.SetPrincipalKeySecret(nil) })
	calls := deniedBurst("arn:aws:iam::"+rulestest.Account+":user/"+changes.MaskedEmail, 30, 6, 2*time.Hour)
	for index := range calls {
		calls[index].Actor.Key = ""
	}
	if got := (probing{}).Evaluate(issues.NewView(withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), calls...))); len(got) != 0 {
		t.Fatalf("masked actors with no key = %+v; want none", got)
	}
}

// A person sharing an image or a snapshot with everyone is credited on the
// public share issue, from the event as the feed stores it.
func TestSharingWithEveryoneIsCreditedOnTheShareIssue(t *testing.T) {
	for _, tc := range []struct{ kind, prefix, event, id, permission string }{
		{"image", "image/", "ModifyImageAttribute", "ami-0c3c3c3c3c3c3c3c3", "launchPermission"},
		{"snapshot", "snapshot/", "ModifySnapshotAttribute", "snap-0c3c3c3c3c3c3c3c3", "createVolumePermission"},
	} {
		owner := model.ARN("aws", "ec2", testRegion, "", tc.prefix+tc.id)
		parameters := map[string]any{tc.permission: map[string]any{"add": map[string]any{"items": []any{map[string]any{"group": "all"}}}}}
		if tc.kind == "image" {
			parameters["imageId"] = tc.id
		} else {
			parameters["snapshotId"] = tc.id
		}
		raw, _ := json.Marshal(map[string]any{"userIdentity": map[string]any{"type": "AssumedRole",
			"arn": "arn:aws:sts::" + rulestest.Account + ":assumed-role/AWSReservedSSO_Admin_01/jane",
			"sessionContext": map[string]any{"sessionIssuer": map[string]any{"arn": "arn:aws:iam::" + rulestest.Account +
				":role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_Admin_01", "userName": "AWSReservedSSO_Admin_01"}}},
			"requestParameters": parameters})
		shared, ok := changes.Normalize(rulestest.Account, testRegion, changes.Event{ID: "share-" + tc.kind, Name: tc.event, Source: "ec2.amazonaws.com",
			Time: rulestest.Now.Add(-time.Hour), Raw: string(raw)})
		if !ok {
			t.Fatalf("%s: the share event was dropped", tc.kind)
		}
		view := withChanges(viewOf([]string{inputPublicImages}, []model.Resource{shareRecord(inputPublicImages, tc.kind, owner, tc.id, "yes")}), shared)
		got := (withImported{publicImage{}}).Evaluate(issues.NewView(view))
		if len(got) != 1 || !evidenceHas(got[0], "Opened by") {
			t.Fatalf("%s shared by a person = %+v; want the share issue opened by them (change %+v)", tc.kind, got, shared)
		}
	}
}

// A detection service off in AWS (Access Analyzer or Config never set up,
// or GuardDuty paused) leaves the rule assessed: a stopped trail and a
// paused detector open their issues; a service read off in AWS that was
// never on raises nothing. A read refused still leaves it not assessed.
func TestDetectionOffAssessedBesideServicesOffInAWS(t *testing.T) {
	view := viewOf(detectionInputs, []model.Resource{trailRecord("no", "yes"), statusRecord(inputGuardDuty, "off", "yes"),
		statusRecord(inputAccessAnalyzer, "off", "")})
	for _, service := range []string{inputGuardDuty, inputAccessAnalyzer, inputConfig} {
		view.Reads[issues.ReadKey{Service: service, Region: testRegion}] = issues.ReadOffInAWS
	}
	rulestest.Run(t, detectionOff{}, []rulestest.Case{
		{Name: "a stopped trail and a paused detector beside services never set up", View: view, Region: testRegion,
			Assessment: issues.AssessComplete,
			Want: []rulestest.Want{{Owner: inputGuardDuty + "/" + testRegion, Region: testRegion, Severity: issues.SeverityCritical},
				{Owner: trailARN, Region: testRegion, Severity: issues.SeverityCritical}}},
		{Name: "the trail read refused", View: denied(viewOf(detectionInputs, nil), inputTrails, "GetTrailStatus"), Region: testRegion,
			Assessment: issues.AssessNotAssessed},
	})
	if issues.AssessWhere(detectionOff{}, issues.NewView(view), testRegion).WaitsOnUser {
		t.Fatal("services off in AWS leave the rule waiting on the user")
	}
}

// A probing issue and a persistence issue live in the global
// pseudo-Region. A complete read that no longer finds them resolves them,
// even when the rule finds nothing else; a capped read holds them open.
func TestFeedIssuesResolveOnACompleteReadThatFindsNothing(t *testing.T) {
	later := func(view issues.ViewData, after time.Duration) issues.ViewData {
		view.AsOf = view.AsOf.Add(after)
		return view
	}
	burst := deniedBurst(outsideRole, 30, 6, 2*time.Hour)
	probe := func() issues.ViewData { return withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), burst...) }
	cappedProbe := func(after time.Duration) issues.ViewData {
		view := later(probe(), after)
		view.FailedChangesCapped = true
		return view
	}
	t.Run("probing", func(t *testing.T) {
		runCappedSteps(t, probing{}, outsideRole, []cappedStep{
			{"the burst read in full", probe(), issues.StateOpen, issues.SeverityHigh, "30 denied write calls"},
			{"12 hours on, read in full", later(probe(), 12*time.Hour), issues.StateOpen, issues.SeverityHigh, ""},
			{"25 hours on, read capped", cappedProbe(25 * time.Hour), issues.StateOpen, issues.SeverityHigh, ""},
			{"25 hours on, read in full", later(probe(), 25*time.Hour), issues.StateResolved, "", ""},
		})
	})
	login := change("CreateLoginProfile", time.Hour, model.ActorPerson, personARN, userTarget)
	persistence := func(changes ...model.Change) issues.ViewData {
		return withChanges(labelled(viewOf([]string{inputCloudTrail}, []model.Resource{credentialRow(userTarget, "yes")})), changes...)
	}
	cappedEmpty := persistence()
	cappedEmpty.ChangesComplete, cappedEmpty.ChangesCapped = false, true
	for key := range cappedEmpty.Reads {
		if key.Service == inputCloudTrail {
			cappedEmpty.Reads[key] = issues.ReadCapped
		}
	}
	t.Run("persistence", func(t *testing.T) {
		runCappedSteps(t, persistenceByPerson{}, userTarget, []cappedStep{
			{"the event read in full", persistence(login), issues.StateOpen, issues.SeverityHigh, "by a person"},
			{"a capped read without the event", cappedEmpty, issues.StateOpen, issues.SeverityHigh, ""},
			{"the event gone, read in full", persistence(), issues.StateResolved, "", ""},
		})
	})
}

// One principal sends 10,000 denied calls in one hour. The feed keeps 20
// rows per API, error and hour, and counts every call per minute: probing
// counts the calls from those counts, and with no counts it says "at
// least" the rows it has. The issue opens either way.
func TestProbingCountsTheCallsTheFeedThinned(t *testing.T) {
	start := rulestest.Now.Add(-time.Hour).Truncate(time.Hour)
	var rows, all []model.Change
	kept := map[string]int{}
	for index := range 10_000 {
		at := start.Add(time.Duration(index) * 360 * time.Millisecond)
		name := "Create" + strings.Repeat("X", index%6)
		item := change(name, rulestest.Now.Sub(at), model.ActorPerson, outsideRole)
		item.ID, item.ErrorCode = fmt.Sprintf("flood-%05d", index), "AccessDenied"
		all = append(all, item)
		if kept[name] < storage.DefaultAWSChangeFailureKeep {
			kept[name]++
			rows = append(rows, item)
		}
	}
	counts, minutes := countedHours(all, 1), countedMinutes(all)
	view := func(counted bool) issues.ViewData {
		data := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), rows...)
		if counted {
			data.DeniedCounts, data.DeniedCountsComplete, data.DeniedMinutes = counts, true, minutes
		}
		return data
	}
	for _, tc := range []struct {
		name    string
		counted bool
		want    string
		band    string
	}{
		{"the feed counted every minute", true, "10,000 denied write calls within an hour across 6 APIs", "8192-16383"},
		{"no counts", false, "At least 120 denied write calls within an hour across 6 APIs", "64-127"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := (probing{}).Evaluate(issues.NewView(view(tc.counted)))
			if len(got) != 1 || got[0].Owner != outsideRole || !strings.HasPrefix(got[0].Evidence[0].Text, tc.want) || got[0].Material["band"] != tc.band {
				t.Fatalf("probing = %+v; want one issue on %s saying %q, band %s", got, outsideRole, tc.want, tc.band)
			}
			if !tc.counted && !evidenceHas(got[0], "holds no count for the rest") {
				t.Fatalf("evidence %+v; want the thinning named", got[0].Evidence)
			}
		})
	}
}

// withFeedRead is view with the change feed's read in testRegion set to
// read, as a Region whose feed was not read or was capped leaves it.
func withFeedRead(view issues.ViewData, read issues.Read) issues.ViewData {
	view.Reads[issues.ReadKey{Service: inputCloudTrail, Region: testRegion}] = read
	return view
}

// A Region's feed not read, or read capped, holds the global issues of
// the rules that judge the feed, whether or not they find something else
// that cycle: the global stream alone never resolves them.
func TestFeedIssuesHeldWhileARegionsFeedIsNotReadInFull(t *testing.T) {
	type scenario struct {
		rule   issues.Rule
		owner  string
		open   issues.ViewData
		gone   func(other bool) issues.ViewData
		target string
	}
	probe := func(changes ...model.Change) issues.ViewData {
		return withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), changes...)
	}
	persist := func(changes ...model.Change) issues.ViewData {
		return withChanges(labelled(viewOf([]string{inputCloudTrail}, []model.Resource{credentialRow(userTarget, "yes")})), changes...)
	}
	scanner := "arn:aws:iam::" + outsideAccount + ":role/scanner"
	otherUser := "arn:aws:iam::" + rulestest.Account + ":user/svc-build"
	scenarios := map[string]scenario{
		"probing": {rule: probing{}, owner: outsideRole, open: probe(deniedBurst(outsideRole, 30, 6, 2*time.Hour)...),
			gone: func(other bool) issues.ViewData {
				var changes []model.Change
				if other {
					changes = deniedBurst(scanner, 30, 6, -23*time.Hour)
				}
				view := probe(changes...)
				view.AsOf = view.AsOf.Add(25 * time.Hour)
				return view
			}},
		"persistence": {rule: persistenceByPerson{}, owner: userTarget, open: persist(change("CreateLoginProfile", time.Hour, model.ActorPerson, personARN, userTarget)),
			gone: func(other bool) issues.ViewData {
				if other {
					return persist(change("CreateLoginProfile", time.Minute, model.ActorPerson, personARN, otherUser))
				}
				return persist()
			}},
	}
	for name, tc := range scenarios {
		for _, read := range []issues.Read{issues.ReadNotRead, issues.ReadCapped} {
			for _, other := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s feed, another finding %v", name, read, other), func(t *testing.T) {
					runCappedSteps(t, tc.rule, tc.owner, []cappedStep{
						{"read in full", tc.open, issues.StateOpen, issues.SeverityHigh, ""},
						{"gone, a Region's feed " + string(read), withFeedRead(tc.gone(other), read), issues.StateOpen, issues.SeverityHigh, ""},
						{"gone, read in full", tc.gone(other), issues.StateResolved, "", ""},
					})
				})
			}
		}
	}
}

// A stretch the change feed recorded as skipped inside the window makes
// the read partial there: probing and persistence issues stay open over
// it, and close once nothing is skipped.
func TestFeedIssuesHeldOverASkippedStretch(t *testing.T) {
	probe := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), deniedBurst(outsideRole, 30, 6, 2*time.Hour)...)
	later := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)))
	later.AsOf = later.AsOf.Add(25 * time.Hour)
	skippedLater := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)))
	skippedLater.AsOf, skippedLater.FailedChangesSkipped = skippedLater.AsOf.Add(25*time.Hour), true
	t.Run("probing", func(t *testing.T) {
		runCappedSteps(t, probing{}, outsideRole, []cappedStep{
			{"read in full", probe, issues.StateOpen, issues.SeverityHigh, ""},
			{"25 hours on, a stretch skipped", skippedLater, issues.StateOpen, issues.SeverityHigh, ""},
			{"25 hours on, nothing skipped", later, issues.StateResolved, "", ""},
		})
	})
	persist := func(changes ...model.Change) issues.ViewData {
		return withChanges(labelled(viewOf([]string{inputCloudTrail}, []model.Resource{credentialRow(userTarget, "yes")})), changes...)
	}
	skipped := persist()
	skipped.ChangesSkipped = true
	t.Run("persistence", func(t *testing.T) {
		runCappedSteps(t, persistenceByPerson{}, userTarget, []cappedStep{
			{"read in full", persist(change("CreateLoginProfile", time.Hour, model.ActorPerson, personARN, userTarget)), issues.StateOpen, issues.SeverityHigh, ""},
			{"gone, a stretch skipped", skipped, issues.StateOpen, issues.SeverityHigh, ""},
			{"gone, nothing skipped", persist(), issues.StateResolved, "", ""},
		})
	})
	// A burst read over a skipped stretch is a lower bound.
	burst := probe
	burst.FailedChangesSkipped = true
	if got := (probing{}).Evaluate(issues.NewView(burst)); len(got) != 1 || !strings.HasPrefix(got[0].Evidence[0].Text, "At least 30") ||
		!evidenceHas(got[0], "skipped a stretch") {
		t.Fatalf("a burst over a skipped stretch = %+v; want at least 30, the skip named", got)
	}
}

// thinnedFlood is calls denied calls from principal across six APIs in
// the hour before rulestest.Now, as the feed stores them with keep: the
// first keep per API and hour as rows, every call in the counts.
func thinnedFlood(principal string, calls, keep int) ([]model.Change, []snapshot.DeniedCount, []snapshot.DeniedMinute) {
	start := rulestest.Now.Add(-time.Hour).Truncate(time.Hour)
	var rows, all []model.Change
	kept := map[string]int{}
	for index := range calls {
		at := start.Add(time.Duration(index) * time.Hour / time.Duration(calls))
		name := "Create" + strings.Repeat("X", index%6)
		item := change(name, rulestest.Now.Sub(at), model.ActorPerson, principal)
		item.ID, item.ErrorCode = fmt.Sprintf("%s-%05d", principal, index), "AccessDenied"
		all = append(all, item)
		if kept[name] < keep {
			kept[name]++
			rows = append(rows, item)
		}
	}
	return rows, countedHours(all, 1), countedMinutes(all)
}

// countedMinutes is what the feed's per-minute counts of calls read as for
// a caller that could make a burst: one per caller, API and minute.
func countedMinutes(calls []model.Change) []snapshot.DeniedMinute {
	type key struct {
		principal, callerKey, name string
		minute                     time.Time
	}
	sums := map[key]*snapshot.DeniedMinute{}
	var order []key
	for _, call := range calls {
		callerKey := ""
		if strings.Contains(call.Actor.PrincipalARN, changes.MaskedEmail) {
			callerKey = call.Actor.Key
		}
		at := key{call.Actor.PrincipalARN, callerKey, call.EventName, call.Time.UTC().Truncate(time.Minute)}
		if sums[at] == nil {
			sums[at] = &snapshot.DeniedMinute{Principal: at.principal, Key: at.callerKey, ActorClass: call.Actor.Class, EventName: at.name, Minute: at.minute}
			order = append(order, at)
		}
		sums[at].Calls++
	}
	out := make([]snapshot.DeniedMinute, 0, len(order))
	for _, at := range order {
		out = append(out, *sums[at])
	}
	return out
}

// countedHours is what the feed's counts of calls read as: one group per
// caller (its stored ARN), API, error and clock hour, each call counted
// times times.
func countedHours(calls []model.Change, times int64) []snapshot.DeniedCount {
	type key struct {
		principal, name, code string
		hour                  time.Time
	}
	groups := map[key]*snapshot.DeniedCount{}
	var order []key
	for _, call := range calls {
		at := key{call.Actor.PrincipalARN, call.EventName, call.ErrorCode, call.Time.UTC().Truncate(time.Hour)}
		minute := call.Time.UTC().Truncate(time.Minute)
		group := groups[at]
		if group == nil {
			group = &snapshot.DeniedCount{Principal: at.principal, ActorClass: call.Actor.Class, EventName: at.name, ErrorCode: at.code, Hour: at.hour, First: minute, Last: minute}
			groups[at] = group
			order = append(order, at)
		}
		group.Calls += times
		if minute.Before(group.First) {
			group.First = minute
		}
		if minute.After(group.Last) {
			group.Last = minute
		}
	}
	out := make([]snapshot.DeniedCount, 0, len(order))
	for _, at := range order {
		out = append(out, *groups[at])
	}
	return out
}

// The thinning is judged against the feed's configured keep: with a keep
// of 5, 1,000 calls leave 30 rows, which with no counts read are "at
// least 30", and the rule is assessed in part.
func TestProbingJudgesThinningAgainstTheConfiguredKeep(t *testing.T) {
	rows, counts, minutes := thinnedFlood(outsideRole, 1000, 5)
	view := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), rows...)
	view.FailureKeep = 5
	view.FailedUncounted = true
	got := (probing{}).Evaluate(issues.NewView(view))
	if len(got) != 1 || !strings.HasPrefix(got[0].Evidence[0].Text, "At least 30 denied write calls") || !evidenceHas(got[0], "keeps 5 denied calls") {
		t.Fatalf("keep 5, no counts = %+v; want at least 30, the keep of 5 named", got)
	}
	if assessment, _ := issues.Assess(probing{}, issues.NewView(view)); assessment != issues.AssessPartial {
		t.Fatalf("probing with uncounted denials is %s; want partial", assessment)
	}
	view.DeniedCounts, view.DeniedCountsComplete, view.DeniedMinutes, view.FailedUncounted = counts, true, minutes, false
	if got := (probing{}).Evaluate(issues.NewView(view)); len(got) != 1 || !strings.HasPrefix(got[0].Evidence[0].Text, "1,000 denied write calls") {
		t.Fatalf("keep 5, counted = %+v; want 1,000", got)
	}
}

// A rejected probing issue stays rejected while the read is partial: the
// lower bound it reads (a smaller band) is not changed material.
func TestRejectedProbingIssueStaysRejectedOnAPartialRead(t *testing.T) {
	rows, counts, minutes := thinnedFlood(outsideRole, 10_000, 20)
	counted := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), rows...)
	counted.DeniedCounts, counted.DeniedCountsComplete, counted.DeniedMinutes = counts, true, minutes
	uncounted := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), rows...)
	uncounted.FailedUncounted = true
	registry := issues.NewRegistry()
	if err := registry.Register(probing{}); err != nil {
		t.Fatal(err)
	}
	now := rulestest.Now
	view := counted
	provider, scope := storage.NewMemory(), tenancy.DefaultOrgScope()
	evaluator, err := issues.NewEvaluator(provider, scope, cycleSource{view: &view}, issues.WithRules(registry), issues.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	actions, _ := issues.NewActions(provider, scope, func() time.Time { return now })
	id := issues.IssueID(probing{}.ID(), issues.OwnerKey(rulestest.Account, outsideRole))
	evaluate := func(data issues.ViewData) issues.Issue {
		t.Helper()
		now, view = now.Add(10*time.Minute), data
		if _, err := evaluator.Evaluate(context.Background()); err != nil {
			t.Fatal(err)
		}
		issue, _, err := actions.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		return issue
	}
	evaluate(counted)
	if _, err := actions.Reject(context.Background(), id, "ana@example.com", "a pen test we ran", ""); err != nil {
		t.Fatal(err)
	}
	if issue := evaluate(uncounted); issue.State != issues.StateRejected {
		t.Fatalf("a partial read of the rejected issue left it %s; want rejected", issue.State)
	}
	if issue := evaluate(counted); issue.State != issues.StateRejected {
		t.Fatalf("a complete read with the same material left it %s; want rejected", issue.State)
	}
}

// Two email-named users share one masked ARN. Each has its own keep, so
// a user under it is counted exactly from its rows, and a user that
// reached it is "at least" its rows: the counts of the masked ARN are
// shared by both and never split between them, nor raise an issue of
// their own.
func TestProbingMaskedPrincipalsKeepTheirOwnRows(t *testing.T) {
	model.SetPrincipalKeySecret([]byte("rules-test-secret-of-32-bytes-ok"))
	t.Cleanup(func() { model.SetPrincipalKeySecret(nil) })
	masked := "arn:aws:iam::" + rulestest.Account + ":user/" + changes.MaskedEmail
	hour := rulestest.Now.Add(-time.Hour).Truncate(time.Hour)
	person := func(key string, calls int, from time.Time, step time.Duration) []model.Change {
		out := make([]model.Change, 0, calls)
		for index := range calls {
			item := change("Create"+strings.Repeat("X", index%6), 0, model.ActorPerson, masked)
			item.Time, item.ErrorCode = from.Add(time.Duration(index)*step), "AccessDenied"
			item.Actor.Key, item.ID = key, fmt.Sprintf("%s-%03d", key, index)
			out = append(out, item)
		}
		return out
	}
	// Both inside one clock hour: the first user stays under its keep of
	// 20 per API, the second reaches it.
	first := person("first-user-key", 24, hour.Add(30*time.Minute), 20*time.Second)
	second := person("second-user-key", 120, hour.Add(time.Minute), 10*time.Second)
	view := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), append(first, second...)...)
	view.DeniedCounts, view.DeniedCountsComplete = countedHours(view.Changes, 3), true
	got := (probing{}).Evaluate(issues.NewView(view))
	owners := map[string]issues.Finding{}
	for _, finding := range got {
		owners[finding.Owner] = finding
	}
	first24, second120 := owners["principal-key/first-user-key"], owners["principal-key/second-user-key"]
	if len(got) != 2 || len(first24.Evidence) == 0 || len(second120.Evidence) == 0 ||
		!strings.HasPrefix(first24.Evidence[0].Text, "24 denied write calls") || !strings.HasPrefix(second120.Evidence[0].Text, "At least 120 denied write calls") {
		t.Fatalf("masked users = %+v; want one issue each, the first 24, the second at least 120", got)
	}
}

// capped is view with its change read capped to the newest events.
func capped(view issues.ViewData) issues.ViewData {
	view.ChangesComplete, view.ChangesCapped = false, true
	for key := range view.Reads {
		if key.Service == inputCloudTrail {
			view.Reads[key] = issues.ReadCapped
		}
	}
	return view
}

// A capped change read still raises from the newest events it holds: a
// person's trust change raises the trust issue, and a person opening a
// function to everyone raises its exposure issue.
func TestCappedReadRaisesFromTheEventsItHolds(t *testing.T) {
	deploy := role("deploy", nil, outsideAccount)
	update := change("UpdateAssumeRolePolicy", time.Hour, model.ActorPerson, personARN, deploy.ARN)
	trust := (trustChangedBy{}).Evaluate(issues.NewView(capped(withChanges(trustView(deploy, use("deploy", false, 200)), update))))
	if len(trust) != 1 || trust[0].Severity != issues.SeverityMedium || !evidenceHas(trust[0], "Trust changed by a person") {
		t.Fatalf("trust issue on a capped read = %+v; want low raised to medium by the change", trust)
	}
	function := arnOf("lambda", "function:orders")
	url := resource(inputFunctionURLs, model.SettingType, function+"#url", "orders", "", map[string]string{model.AttrSubject: function, model.AttrAuth: "NONE"})
	opened := change("AddPermission20150331v2", 2*time.Hour, model.ActorPerson, personARN, function)
	opened.Fields = map[string]string{"principal": "*"}
	exposure := (withImported{functionURLOpen{}}).Evaluate(issues.NewView(capped(withChanges(viewOf([]string{inputFunctionURLs}, []model.Resource{url}), opened))))
	if len(exposure) != 1 || !evidenceHas(exposure[0], "Opened by a person") {
		t.Fatalf("exposure issue on a capped read = %+v; want the opening credited", exposure)
	}
}

// rejectThenEvaluate runs rule over first, rejects the issue on owner,
// then evaluates then and returns the issue's state.
func rejectThenEvaluate(t *testing.T, rule issues.Rule, owner string, first, then issues.ViewData) issues.State {
	t.Helper()
	registry := issues.NewRegistry()
	if err := registry.Register(rule); err != nil {
		t.Fatal(err)
	}
	now := rulestest.Now
	view := first
	provider, scope := storage.NewMemory(), tenancy.DefaultOrgScope()
	evaluator, err := issues.NewEvaluator(provider, scope, cycleSource{view: &view}, issues.WithRules(registry), issues.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	actions, _ := issues.NewActions(provider, scope, func() time.Time { return now })
	id := issues.IssueID(rule.ID(), issues.OwnerKey(rulestest.Account, owner))
	if _, err := evaluator.Evaluate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := actions.Reject(context.Background(), id, "ana@example.com", "known", ""); err != nil {
		t.Fatal(err)
	}
	now, view = now.Add(10*time.Minute), then
	if _, err := evaluator.Evaluate(context.Background()); err != nil {
		t.Fatal(err)
	}
	issue, _, err := actions.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return issue.State
}

// A rejected persistence issue reopens when the same user is then given
// administrator rights, whether the named events were capped or only the
// denied attempts were read in part: rule 2's action is never held.
func TestRejectedPersistenceReopensOnNewMaterialOverAPartialRead(t *testing.T) {
	persist := func(changes ...model.Change) issues.ViewData {
		return withChanges(labelled(viewOf([]string{inputCloudTrail}, []model.Resource{credentialRow(userTarget, "yes")})), changes...)
	}
	login := change("CreateLoginProfile", 2*time.Hour, model.ActorPerson, personARN, userTarget)
	admin := change("AttachUserPolicy", time.Hour, model.ActorPerson, personARN, userTarget)
	admin.Fields = map[string]string{"policy": administratorAccess}
	uncounted := persist(login, admin)
	uncounted.FailedUncounted = true
	if assessment, _ := issues.Assess(persistenceByPerson{}, issues.NewView(uncounted)); assessment != issues.AssessComplete {
		t.Fatalf("persistence with only the denied attempts uncounted is %s; want complete", assessment)
	}
	for name, then := range map[string]issues.ViewData{
		"the named events capped":            capped(persist(login, admin)),
		"only the denied attempts uncounted": uncounted,
	} {
		t.Run(name, func(t *testing.T) {
			if state := rejectThenEvaluate(t, persistenceByPerson{}, userTarget, persist(login), then); state != issues.StateRegressed {
				t.Fatalf("a rejected password issue given administrator rights is %s; want reopened", state)
			}
		})
	}
}

// On a partial read of denied attempts a higher probing band is new
// material: a rejected issue reopens. A lower one is held (see
// TestRejectedProbingIssueStaysRejectedOnAPartialRead).
func TestRejectedProbingReopensOnAHigherBandOverAPartialRead(t *testing.T) {
	probe := func(calls int) issues.ViewData {
		return withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), deniedBurst(outsideRole, calls, 6, 2*time.Hour+time.Duration(calls)*time.Second)...)
	}
	small := probe(30)
	larger := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)))
	for index := range 100 {
		item := change("Create"+strings.Repeat("X", index%6), 2*time.Hour-time.Duration(index)*30*time.Second, model.ActorPerson, outsideRole)
		item.ErrorCode, item.ID = "AccessDenied", fmt.Sprintf("larger-%03d", index)
		larger.Changes = append(larger.Changes, item)
	}
	larger.FailedUncounted = true
	if state := rejectThenEvaluate(t, probing{}, outsideRole, small, larger); state != issues.StateRegressed {
		t.Fatalf("a rejected probing issue whose band rose on a partial read is %s; want reopened", state)
	}
}

// A cap or skip on the named events only says nothing about the denied
// attempts: with those read in full, probing lowers its severity and band
// as on any complete read.
func TestProbingNotHeldByANamedEventCap(t *testing.T) {
	known := func(view issues.ViewData) issues.ViewData {
		view = labelled(view)
		view.Labels[outsideAccount] = issues.AccountLabel{Label: graph.LabelKnown, Name: "partner"}
		return view
	}
	many := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), deniedBurst(outsideRole, 40, 6, 2*time.Hour)...)
	for name, set := range map[string]func(*issues.ViewData){
		"named events capped":  func(view *issues.ViewData) { view.ChangesCapped = true },
		"named events skipped": func(view *issues.ViewData) { view.ChangesSkipped = true },
		"both":                 func(view *issues.ViewData) { view.ChangesCapped, view.ChangesSkipped = true, true },
	} {
		t.Run(name, func(t *testing.T) {
			fewer := withChanges(known(viewOf([]string{inputCloudTrail}, nil)), deniedBurst(outsideRole, 20, 6, 2*time.Hour)...)
			set(&fewer)
			runCappedSteps(t, probing{}, outsideRole, []cappedStep{
				{"40 calls from an unknown account", many, issues.StateOpen, issues.SeverityHigh, "40 denied write calls"},
				{"20 calls, the account labelled, the named events partial", fewer, issues.StateOpen, issues.SeverityMedium, "20 denied write calls"},
			})
		})
	}
}

// probeStore records calls through the change feed with what its counts
// would hold, one count per caller, API and minute, and returns the view
// a rule reads from it.
func probeStore(t *testing.T, now time.Time, calls []model.Change) issues.ViewData {
	t.Helper()
	return probeStoreOn(t, storage.NewMemory(), now, calls)
}

// probeStoreOn is probeStore over provider. A masked caller is counted
// under its keyed hash, as the collector counts it.
func probeStoreOn(t *testing.T, provider storage.Provider, now time.Time, calls []model.Change) issues.ViewData {
	t.Helper()
	return probeStoreWith(t, provider, now, calls, nil)
}

// probeStoreWith is probeStoreOn with counted calls whose rows the feed
// did not keep.
func probeStoreWith(t *testing.T, provider storage.Provider, now time.Time, calls, countedOnly []model.Change) issues.ViewData {
	t.Helper()
	type cell struct {
		name, actor, key string
		minute           time.Time
	}
	sums := map[cell]int64{}
	for _, call := range append(slices.Clone(calls), countedOnly...) {
		key := ""
		if strings.Contains(call.Actor.PrincipalARN, changes.MaskedEmail) {
			key = call.Actor.Key
		}
		sums[cell{call.EventName, call.Actor.PrincipalARN, key, call.Time.Truncate(time.Minute)}]++
	}
	counts := make([]storage.AWSChangeCount, 0, len(sums))
	for at, events := range sums {
		counts = append(counts, storage.AWSChangeCount{Kind: storage.AWSChangeCountFailure, EventName: at.name, Actor: at.actor, ActorKey: at.key, ErrorCode: "AccessDenied",
			Minute: at.minute, Service: "iam", EventSource: "iam.amazonaws.com", ActorClass: string(model.ActorPipeline), Events: events})
	}
	store := snapshot.New(provider, tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return now }))
	if err := store.RecordChangePoll(rulestest.Account, testRegion, snapshot.ChangePoll{Found: calls, Counts: counts,
		Covered: []changes.Interval{{From: now.Add(-24 * time.Hour), To: now}}}); err != nil {
		t.Fatal(err)
	}
	read, err := store.RuleChangesRead(context.Background(), rulestest.Account, issues.ActivityEvents, now.Add(-14*24*time.Hour), now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	view := labelled(viewOf([]string{inputCloudTrail}, nil))
	view.AsOf, view.Changes, view.ChangesComplete, view.ChangesCapped = now, read.Changes, read.Complete, read.Capped
	view.FailedChangesCapped, view.DeniedCounts, view.DeniedCountsComplete, view.FailureKeep = read.FailedCapped, read.DeniedCounts, read.DeniedCountsComplete, read.FailureKeep
	view.ChangesSkipped, view.FailedChangesSkipped, view.FailedUncounted = read.Skipped, read.FailedSkipped, read.FailedUncounted
	view.DeniedMinutes, view.FailedCallersCapped, view.DeniedMinutesCapped = read.DeniedMinutes, read.FailedCallersCapped, read.DeniedMinutesCapped
	return view
}

// deniedFrom is calls denied calls from principal across apis, step apart
// from from.
func deniedFrom(id, principal string, apis []string, calls int, from time.Time, step time.Duration) []model.Change {
	out := make([]model.Change, 0, calls)
	for index := range calls {
		item := change(apis[index%len(apis)], 0, model.ActorPipeline, principal)
		item.ID, item.Time, item.ErrorCode = fmt.Sprintf("%s-%06d", id, index), from.Add(time.Duration(index)*step), "AccessDenied"
		out = append(out, item)
	}
	return out
}

// A role's 60 denied calls across 6 APIs are reported even when another
// role's 24,000 denied calls across 300 APIs are stored after them: the
// counts are read per caller, API and hour, so the flood takes 600 groups
// and never pushes the small caller out of the read.
func TestProbingBurstBehindAnotherCallersFlood(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	quiet := "arn:aws:iam::" + outsideAccount + ":role/stolen"
	loud := "arn:aws:iam::" + rulestest.Account + ":role/throwaway"
	start := now.Add(-3 * time.Hour)
	six := []string{"CreateUser", "CreateRole", "PutRolePolicy", "AttachRolePolicy", "CreateAccessKey", "DeleteTrail"}
	calls := deniedFrom("quiet", quiet, six, 60, start, 2*time.Second)
	names := make([]string, 300)
	for index := range names {
		names[index] = fmt.Sprintf("Create%03d", index)
	}
	for minute := range 80 {
		calls = append(calls, deniedFrom(fmt.Sprintf("loud-%02d", minute), loud, names, 300, start.Add(5*time.Minute+time.Duration(minute)*time.Minute), 100*time.Millisecond)...)
	}
	view := probeStore(t, now, calls)
	if !view.FailedChangesCapped {
		t.Fatal("the flood did not cap the denied rows; the test needs it to")
	}
	for _, finding := range (probing{}).Evaluate(issues.NewView(view)) {
		if finding.Owner == quiet {
			if !strings.HasPrefix(finding.Evidence[0].Text, "At least 60 denied write calls within an hour across 6 APIs") {
				t.Fatalf("the quiet role's issue says %q; want at least 60 across 6 APIs", finding.Evidence[0].Text)
			}
			return
		}
	}
	t.Fatal("the quiet role's 60 denied calls behind the flood opened nothing")
}

// A burst is never counted over more than one hour. A steady 300 denied
// calls a minute, counted per minute, read 18,000 within an hour, not
// 18,300: the counted hour is a clock hour, never two edge minutes wide.
// Rows one a minute on the minute read 60, not 61: the row window is
// half-open.
func TestProbingCountsNoMoreThanOneHour(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	six := []string{"CreateUser", "CreateRole", "PutRolePolicy", "AttachRolePolicy", "CreateAccessKey", "DeleteTrail"}
	steady := deniedFrom("steady", outsideRole, six, 300*150, now.Add(-150*time.Minute), 200*time.Millisecond)
	got := (probing{}).Evaluate(issues.NewView(probeStore(t, now, steady)))
	if len(got) != 1 || !strings.Contains(got[0].Evidence[0].Text, "18,000 denied write calls within an hour") {
		t.Fatalf("a steady 300 calls a minute = %+v; want 18,000 within an hour", got)
	}
	view := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), deniedFrom("minutely", outsideRole, six, 120, rulestest.Now.Add(-120*time.Minute), time.Minute)...)
	view.FailureKeep = 1000
	got = (probing{}).Evaluate(issues.NewView(view))
	if len(got) != 1 || !strings.HasPrefix(got[0].Evidence[0].Text, "60 denied write calls within an hour") {
		t.Fatalf("one call a minute on the minute = %+v; want 60 within an hour", got)
	}
}

// An email-named caller's 400 denied calls across 8 APIs open an issue,
// counted in full, even when two other email-named callers were denied
// first in the same hour: each caller keeps its own rows and counts.
func TestProbingMaskedCallerBehindTwoQuietOnes(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	masked := "arn:aws:iam::" + rulestest.Account + ":user/" + changes.MaskedEmail
	eight := []string{"CreateUser", "CreateRole", "PutRolePolicy", "AttachRolePolicy", "CreateAccessKey", "DeleteTrail", "PutUserPolicy", "UpdateLoginProfile"}
	caller := func(id, key string, apis []string, calls int, from time.Time, step time.Duration) []model.Change {
		out := deniedFrom(id, masked, apis, calls, from, step)
		for index := range out {
			out[index].Actor.Key, out[index].Actor.Class = key, model.ActorPerson
		}
		return out
	}
	hour := now.Add(-2 * time.Hour)
	calls := append(append(caller("a1", "key-a1", eight[:4], 80, hour.Add(time.Minute), time.Second),
		caller("a2", "key-a2", eight[4:], 80, hour.Add(3*time.Minute), time.Second)...),
		caller("b", "key-b", eight, 400, hour.Add(10*time.Minute), 5*time.Second)...)
	got := (probing{}).Evaluate(issues.NewView(probeStore(t, now, calls)))
	if len(got) != 1 || got[0].Owner != "principal-key/key-b" || !strings.HasPrefix(got[0].Evidence[0].Text, "400 denied write calls within an hour across 8 APIs") {
		t.Fatalf("the third email-named caller = %+v; want one issue, its own 400 across 8 APIs", got)
	}
}

// An email-named caller's 1,000 denied calls in one hour, 996 of them to
// one API, are counted as 1,000 from its own counts, not as the 24 rows the
// feed keeps, and open an issue, on the memory and the SQLite store.
func TestProbingCountsAMaskedCallersOwnCalls(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	masked := "arn:aws:iam::" + rulestest.Account + ":user/" + changes.MaskedEmail
	five := []string{"PutRolePolicy", "CreateUser", "CreateRole", "AttachRolePolicy", "CreateAccessKey"}
	calls := deniedFrom("one-api", masked, five[:1], 996, now.Add(-2*time.Hour), 3*time.Second)
	calls = append(calls, deniedFrom("others", masked, five[1:], 4, now.Add(-70*time.Minute), time.Second)...)
	// The same caller's flood leaves another email-named caller's count
	// its own.
	other := deniedFrom("other", masked, five, 50, now.Add(-65*time.Minute), time.Second)
	for index := range calls {
		calls[index].Actor.Key, calls[index].Actor.Class = "caller-key", model.ActorPerson
	}
	for index := range other {
		other[index].Actor.Key, other[index].Actor.Class = "other-key", model.ActorPerson
	}
	for name, open := range map[string]func(t *testing.T) storage.Provider{
		"memory": func(*testing.T) storage.Provider { return storage.NewMemory() },
		"sqlite": func(t *testing.T) storage.Provider {
			provider, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = provider.Close() })
			return provider
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := (probing{}).Evaluate(issues.NewView(probeStoreOn(t, open(t), now, append(slices.Clone(calls), other...))))
			owners := map[string]issues.Finding{}
			for _, finding := range got {
				owners[finding.Owner] = finding
			}
			caller, second := owners["principal-key/caller-key"], owners["principal-key/other-key"]
			if len(caller.Evidence) == 0 || !strings.HasPrefix(caller.Evidence[0].Text, "1,000 denied write calls within an hour across 5 APIs") {
				t.Fatalf("the email-named caller = %+v; want 1,000 within an hour across 5 APIs", caller)
			}
			if len(second.Evidence) == 0 || !strings.HasPrefix(second.Evidence[0].Text, "50 denied write calls") {
				t.Fatalf("the other email-named caller = %+v; want its own 50", second)
			}
		})
	}
}

// probeProviders are the stores a rule-level probe runs on.
var probeProviders = map[string]func(t *testing.T) storage.Provider{
	"memory": func(*testing.T) storage.Provider { return storage.NewMemory() },
	"sqlite": func(t *testing.T) storage.Provider {
		provider, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		return provider
	},
}

// manyAPIs is count API names, Create000 on.
func manyAPIs(count int) []string {
	out := make([]string, count)
	for index := range out {
		out[index] = fmt.Sprintf("Create%03d", index)
	}
	return out
}

// A burst is judged from its caller's own busiest hour, read per caller:
// 36 calls straddling a clock hour behind one caller's 6,000, and 60 calls
// behind 70 callers making 300 each, are both reported.
func TestProbingReadsEachCallersBusiestHour(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	six := []string{"CreateUser", "CreateRole", "PutRolePolicy", "AttachRolePolicy", "CreateAccessKey", "DeleteTrail"}
	quiet := "arn:aws:iam::" + outsideAccount + ":role/stolen"
	edge := now.Add(-3 * time.Hour).Truncate(time.Hour)
	straddle := append(deniedFrom("p1a", quiet, six, 18, edge.Add(-2*time.Minute), 5*time.Second),
		deniedFrom("p1b", quiet, six, 18, edge.Add(10*time.Second), 5*time.Second)...)
	straddle = append(straddle, deniedFrom("p2", "arn:aws:iam::"+rulestest.Account+":role/throwaway", manyAPIs(300), 6000, edge.Add(5*time.Minute), 100*time.Millisecond)...)
	start := now.Add(-3 * time.Hour)
	many := deniedFrom("p1", quiet, six, 60, start, 2*time.Second)
	for caller := range 70 {
		many = append(many, deniedFrom(fmt.Sprintf("m%02d", caller), fmt.Sprintf("arn:aws:iam::%s:role/a-%02d", rulestest.Account, caller), manyAPIs(300), 300,
			start.Add(5*time.Minute+time.Duration(caller)*10*time.Second), 20*time.Millisecond)...)
	}
	for _, tc := range []struct {
		name  string
		calls []model.Change
		want  string
	}{
		{"a burst straddling the hour behind one flood", straddle, "36 denied write calls within an hour across 6 APIs"},
		{"a burst behind 70 callers", many, "60 denied write calls within an hour across 6 APIs"},
	} {
		for name, open := range probeProviders {
			t.Run(tc.name+", "+name, func(t *testing.T) {
				for _, finding := range (probing{}).Evaluate(issues.NewView(probeStoreOn(t, open(t), now, tc.calls))) {
					if finding.Owner == quiet {
						if !strings.Contains(finding.Evidence[0].Text, tc.want) {
							t.Fatalf("the quiet role's issue says %q; want %q", finding.Evidence[0].Text, tc.want)
						}
						return
					}
				}
				t.Fatal("the quiet role's burst opened nothing")
			})
		}
	}
}

// A capped caller read, or a caller whose counted minutes were capped,
// leaves probing assessed in part, its counts "at least", the cap named.
func TestProbingOnACappedCallerRead(t *testing.T) {
	burst := withChanges(labelled(viewOf([]string{inputCloudTrail}, nil)), deniedBurst(outsideRole, 30, 6, 2*time.Hour)...)
	for _, tc := range []struct {
		name string
		set  func(*issues.ViewData)
		note string
	}{
		{"the callers capped", func(view *issues.ViewData) { view.FailedCallersCapped = true }, "Not every caller's denied calls were read"},
		{"the caller's minutes capped", func(view *issues.ViewData) {
			view.DeniedMinutes = countedMinutes(view.Changes)
			view.DeniedMinutesCapped = map[snapshot.DeniedCallerID]bool{{Principal: outsideRole}: true}
		}, "counted minutes per API were read"},
		{"the caller capped with none of its minutes read", func(view *issues.ViewData) {
			view.DeniedMinutesCapped = map[snapshot.DeniedCallerID]bool{{Principal: outsideRole}: true}
		}, "counted minutes per API were read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := burst
			view.Changes = slices.Clone(burst.Changes)
			tc.set(&view)
			if assessment, _ := issues.Assess(probing{}, issues.NewView(view)); assessment != issues.AssessPartial {
				t.Fatalf("probing is %s; want partial", assessment)
			}
			got := (probing{}).Evaluate(issues.NewView(view))
			if len(got) != 1 || !strings.HasPrefix(got[0].Evidence[0].Text, "At least 30") || !evidenceHas(got[0], tc.note) {
				t.Fatalf("probing = %+v; want at least 30, %q", got, tc.note)
			}
		})
	}
}

// A one-API hour never hides a qualifying window: 30 calls across 6 APIs,
// with 40 calls to one API four hours earlier, report the 30.
func TestProbingAOneAPIHourNeverHidesABurst(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	six := []string{"CreateUser", "CreateRole", "PutRolePolicy", "AttachRolePolicy", "CreateAccessKey", "DeleteTrail"}
	calls := append(deniedFrom("one-api", outsideRole, six[:1], 40, now.Add(-6*time.Hour), 30*time.Second),
		deniedFrom("burst", outsideRole, six, 30, now.Add(-2*time.Hour), time.Minute)...)
	for name, open := range probeProviders {
		t.Run(name, func(t *testing.T) {
			view := probeStoreOn(t, open(t), now, calls)
			got := (probing{}).Evaluate(issues.NewView(view))
			if len(got) != 1 || !strings.HasPrefix(got[0].Evidence[0].Text, "30 denied write calls within an hour across 6 APIs") {
				t.Fatalf("probing = %+v; want one issue of 30 across 6 APIs", got)
			}
		})
	}
}

// Windows from different times are never added together: one session's
// calls to three APIs six hours ago and another session's calls to three
// other APIs two hours ago are two hours of three APIs each, no burst.
func TestProbingNeverAddsWindowsTogether(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	six := []string{"CreateUser", "CreateRole", "PutRolePolicy", "AttachRolePolicy", "CreateAccessKey", "DeleteTrail"}
	cli := deniedFrom("cli", outsideRole, six[:3], 25, now.Add(-6*time.Hour), time.Minute)
	sdk := deniedFrom("sdk", outsideRole, six[3:], 25, now.Add(-2*time.Hour), time.Minute)
	for index := range cli {
		cli[index].Actor.Class, cli[index].Actor.SessionClass = model.ActorPerson, "console"
	}
	for _, name := range []string{"memory", "sqlite"} {
		t.Run(name, func(t *testing.T) {
			view := probeStoreOn(t, probeProviders[name](t), now, append(slices.Clone(cli), sdk...))
			if got := (probing{}).Evaluate(issues.NewView(view)); len(got) != 0 {
				t.Fatalf("probing = %+v; want none", got)
			}
		})
	}
}

// The window is [t, t+1h): 19 calls across 5 APIs and one more exactly an
// hour after the first are no burst; one more a minute earlier is.
func TestProbingWindowEndsBeforeTheHour(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	five := []string{"CreateUser", "CreateRole", "PutRolePolicy", "AttachRolePolicy", "CreateAccessKey"}
	start := now.Add(-3 * time.Hour)
	first := deniedFrom("first", outsideRole, five, 19, start, time.Second)
	for name, open := range probeProviders {
		for _, tc := range []struct {
			after time.Duration
			burst bool
		}{{time.Hour, false}, {59 * time.Minute, true}} {
			t.Run(fmt.Sprintf("%s, the 20th call %v later", name, tc.after), func(t *testing.T) {
				calls := append(slices.Clone(first), deniedFrom("last", outsideRole, five, 1, start.Add(tc.after), time.Second)...)
				got := (probing{}).Evaluate(issues.NewView(probeStoreOn(t, open(t), now, calls)))
				if (len(got) == 1) != tc.burst {
					t.Fatalf("probing = %+v; want a burst %v", got, tc.burst)
				}
			})
		}
	}
}

// An older, bigger burst never hides a recent one: 30 calls across 6 APIs
// an hour ago open an issue even with 100 calls across 6 APIs 24.5 hours
// ago, whose window ends before the last day.
func TestProbingOlderBurstNeverHidesARecentOne(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	six := []string{"CreateUser", "CreateRole", "PutRolePolicy", "AttachRolePolicy", "CreateAccessKey", "DeleteTrail"}
	calls := append(deniedFrom("old", outsideRole, six, 100, now.Add(-24*time.Hour-30*time.Minute), 6*time.Second),
		deniedFrom("recent", outsideRole, six, 30, now.Add(-time.Hour), 20*time.Second)...)
	for name, open := range probeProviders {
		t.Run(name, func(t *testing.T) {
			got := (probing{}).Evaluate(issues.NewView(probeStoreOn(t, open(t), now, calls)))
			if len(got) != 1 || !strings.HasPrefix(got[0].Evidence[0].Text, "30 denied write calls within an hour across 6 APIs") {
				t.Fatalf("probing = %+v; want one issue of 30 across 6 APIs", got)
			}
		})
	}
}
