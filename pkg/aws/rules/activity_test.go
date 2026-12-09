package rules

import (
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules/rulestest"
)

// ---- activity built in code ----

func change(name string, at time.Duration, actor model.ActorClass, principal string, resources ...string) model.Change {
	return model.Change{ID: name + principal + at.String(), Time: rulestest.Now.Add(-at), Account: rulestest.Account, Region: testRegion, EventName: name,
		Summary: name, Actor: model.Actor{Class: actor, PrincipalARN: principal}, Resources: resources}
}

// withChanges adds changes to view, with the change feed read in the
// account's global stream too, as the collectors read it.
func withChanges(view issues.ViewData, changes ...model.Change) issues.ViewData {
	view.Changes = append(view.Changes, changes...)
	view.ChangesComplete = true
	view.Reads[issues.ReadKey{Service: inputCloudTrail, Region: model.GlobalRegion}] = issues.ReadOK
	// The role use unit (global) reads the verdicts persistence judges.
	view.Reads[issues.ReadKey{Service: inputRoleUse, Region: model.GlobalRegion}] = issues.ReadOK
	return view
}

var (
	personARN  = "arn:aws:iam::" + rulestest.Account + ":role/AWSReservedSSO_Admin_01"
	trailARN   = arnOf("cloudtrail", "trail/audit")
	userTarget = "arn:aws:iam::" + rulestest.Account + ":user/svc-report"
)

func trailRecord(logging, seenOn string) model.Resource {
	attributes := map[string]string{model.AttrLogging: logging}
	if seenOn != "" {
		attributes[model.AttrSeenOn] = seenOn
	}
	return resource(inputTrails, model.TrailType, trailARN, "audit", "", attributes)
}

func statusRecord(service, state, seenOn string) model.Resource {
	attributes := map[string]string{model.AttrKind: findingKindStatus}
	if seenOn != "" {
		attributes[model.AttrSeenOn] = seenOn
	}
	return resource(service, model.SettingType, arnOf(service, "status"), service, state, attributes)
}

var detectionInputs = []string{inputTrails, inputGuardDuty, inputAccessAnalyzer, inputConfig}

// Detection off: only a state read off now, of a resource seen on (or
// switched off by an event), opens it, critical whoever did it, except
// AWS acting for itself; a state not read or a service never on does not.
func TestDetectionOff(t *testing.T) {
	view := func(records ...model.Resource) issues.ViewData { return viewOf(detectionInputs, records) }
	stop := change("StopLogging", 2*time.Hour, model.ActorPerson, personARN, trailARN)
	rulestest.Run(t, detectionOff{}, []rulestest.Case{
		{Name: "a trail seen logging, stopped now", View: view(trailRecord("no", "yes")),
			Want: []rulestest.Want{{Owner: trailARN, Region: testRegion, Severity: issues.SeverityCritical, TitleHas: "Logging stopped on trail audit"}}},
		{Name: "a trail never seen on, stopped by an event", View: withChanges(view(trailRecord("no", "")), stop),
			Want: []rulestest.Want{{Owner: trailARN, Region: testRegion, Severity: issues.SeverityCritical}}},
		{Name: "a pipeline stopping it is still critical", View: withChanges(view(trailRecord("no", "yes")),
			change("StopLogging", time.Hour, model.ActorPipeline, "arn:aws:iam::"+rulestest.Account+":role/terraform", trailARN)),
			Want: []rulestest.Want{{Owner: trailARN, Region: testRegion, Severity: issues.SeverityCritical}}},
		{Name: "AWS acting for itself", View: withChanges(view(trailRecord("no", "yes")),
			change("StopLogging", time.Hour, model.ActorAWSService, "config.amazonaws.com", trailARN))},
		{Name: "a trail never on, no event", View: view(trailRecord("no", ""))},
		{Name: "a trail whose status was not read", View: view(trailRecord("", "yes"))},
		{Name: "a trail logging again after a stop", View: withChanges(view(trailRecord("yes", "yes")), stop)},
		{Name: "GuardDuty seen on, off now", View: view(statusRecord(inputGuardDuty, "off", "yes")),
			Want: []rulestest.Want{{Owner: inputGuardDuty + "/" + testRegion, Region: testRegion, Severity: issues.SeverityCritical}}},
		{Name: "GuardDuty never on", View: view(statusRecord(inputGuardDuty, "off", ""))},
	})
}

func credentialRow(user, password string) model.Resource {
	return resource(inputCredentialReport, model.SettingType, user+"#credentials", user, "",
		map[string]string{model.AttrSubject: user, model.AttrPassword: password})
}

// Persistence: a person giving another user a password the report shows,
// or administrator rights, is high; a pipeline, a user acting on itself
// and a password the report shows gone are not issues.
func TestPersistenceByPerson(t *testing.T) {
	view := func(records ...model.Resource) issues.ViewData {
		return withChanges(labelled(viewOf([]string{inputCloudTrail}, records)))
	}
	login := func(actor model.ActorClass, principal string) model.Change {
		return change("CreateLoginProfile", time.Hour, actor, principal, userTarget)
	}
	admin := change("AttachUserPolicy", time.Hour, model.ActorPerson, personARN, userTarget)
	admin.Fields = map[string]string{"policy": administratorAccess}
	rulestest.Run(t, persistenceByPerson{}, []rulestest.Case{
		{Name: "a person gives another user a password", View: withChanges(view(credentialRow(userTarget, "yes")), login(model.ActorPerson, personARN)),
			Want: []rulestest.Want{{Owner: userTarget, Region: model.GlobalRegion, Severity: issues.SeverityHigh, TitleHas: "console password"}}},
		{Name: "the password is gone in the report", View: withChanges(view(credentialRow(userTarget, "no")), login(model.ActorPerson, personARN))},
		{Name: "a pipeline", View: withChanges(view(credentialRow(userTarget, "yes")), login(model.ActorPipeline, "arn:aws:iam::"+rulestest.Account+":role/terraform"))},
		{Name: "a user on itself", View: withChanges(view(credentialRow(userTarget, "yes")), login(model.ActorPerson, userTarget))},
		{Name: "administrator rights", View: withChanges(view(), admin),
			Want: []rulestest.Want{{Owner: userTarget, Region: model.GlobalRegion, Severity: issues.SeverityHigh, TitleHas: "administrator rights"}}},
		{Name: "a failed attempt", View: withChanges(view(credentialRow(userTarget, "yes")), func() model.Change {
			failed := login(model.ActorPerson, personARN)
			failed.ErrorCode = "AccessDenied"
			return failed
		}())},
	})
}

// A password given again (the event's time moves) never reopens a
// rejected issue; administrator rights given to the same user do.
func TestPersistenceByPersonMaterialStability(t *testing.T) {
	base := withChanges(labelled(viewOf([]string{inputCloudTrail}, []model.Resource{credentialRow(userTarget, "yes")})),
		change("CreateLoginProfile", time.Hour, model.ActorPerson, personARN, userTarget))
	rulestest.MaterialStability(t, persistenceByPerson{}, rulestest.Stability{
		View: base,
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Changes[0].Time = rulestest.Now.Add(-time.Duration(cycle+1) * time.Minute)
		},
		Material: func(data *issues.ViewData) {
			admin := change("AttachUserPolicy", 0, model.ActorPerson, personARN, userTarget)
			admin.Fields = map[string]string{"policy": administratorAccess}
			data.Changes = append(data.Changes, admin)
		},
	})
}

func keyRecord(id, manager, state string) model.Resource {
	return resource(inputKMS, "key", arnOf("kms", "key/"+id), id, "", map[string]string{model.AttrKeyManager: manager, model.AttrKeyState: state})
}

// A customer key pending deletion is high, critical when something is
// encrypted with it; an AWS managed key and a cancelled deletion are not.
func TestKeyPendingDeletion(t *testing.T) {
	used := resource("ebs-volumes", model.SettingType, arnOf("ec2", "volume/vol-1"), "vol-1", "", map[string]string{model.AttrKMSKey: arnOf("kms", "key/k1")})
	view := func(records ...model.Resource) issues.ViewData { return viewOf([]string{inputKMS}, records) }
	rulestest.Run(t, keyPendingDeletion{}, []rulestest.Case{
		{Name: "pending, unused", View: view(keyRecord("k1", "CUSTOMER", "PendingDeletion")),
			Want: []rulestest.Want{{Owner: arnOf("kms", "key/k1"), Region: testRegion, Severity: issues.SeverityHigh}}},
		{Name: "pending, a volume uses it", View: view(keyRecord("k1", "CUSTOMER", "PendingDeletion"), used),
			Want: []rulestest.Want{{Owner: arnOf("kms", "key/k1"), Region: testRegion, Severity: issues.SeverityCritical}}},
		{Name: "an AWS managed key", View: view(keyRecord("k1", "AWS", "PendingDeletion"))},
		{Name: "deletion cancelled", View: view(keyRecord("k1", "CUSTOMER", "Disabled"))},
	})
	rulestest.MaterialStability(t, keyPendingDeletion{}, rulestest.Stability{
		View: view(keyRecord("k1", "CUSTOMER", "PendingDeletion")),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Changes = []model.Change{change("ScheduleKeyDeletion", time.Duration(cycle)*time.Minute, model.ActorPerson, personARN, arnOf("kms", "key/k1"))}
		},
		Material: func(data *issues.ViewData) { data.Resources = append(data.Resources, used) },
	})
}

const outsideRole = "arn:aws:iam::" + outsideAccount + ":role/recon"

func deniedBurst(principal string, calls, names int, ago time.Duration) []model.Change {
	var out []model.Change
	for index := range calls {
		item := change("Create"+strings.Repeat("X", index%names), ago-time.Duration(index)*time.Minute, model.ActorPerson, principal)
		item.ErrorCode = "AccessDenied"
		out = append(out, item)
	}
	return out
}

// Probing: 20 denied writes across 5 APIs within an hour from one
// principal is medium, high from an account nobody labelled; Versus's own
// reader role, a smaller burst, fewer APIs and a burst over a day old are
// not issues.
func TestProbing(t *testing.T) {
	reader := "arn:aws:iam::" + rulestest.Account + ":role/versus-reader"
	readerRecord := resource("iam", model.SettingType, arnOf("iam", "reader"), "reader", "",
		map[string]string{model.AttrKind: readerKind, model.AttrSubject: reader})
	view := func(changes ...model.Change) issues.ViewData {
		return withChanges(labelled(viewOf([]string{inputCloudTrail}, []model.Resource{readerRecord})), changes...)
	}
	sameAccount := "arn:aws:iam::" + rulestest.Account + ":user/jane"
	rulestest.Run(t, probing{}, []rulestest.Case{
		{Name: "an outside role", View: view(deniedBurst(outsideRole, 25, 6, 2*time.Hour)...),
			Want: []rulestest.Want{{Owner: outsideRole, Region: model.GlobalRegion, Severity: issues.SeverityHigh}}},
		{Name: "a user of the account", View: view(deniedBurst(sameAccount, 20, 5, 2*time.Hour)...),
			Want: []rulestest.Want{{Owner: sameAccount, Region: model.GlobalRegion, Severity: issues.SeverityMedium}}},
		{Name: "Versus's own reader", View: view(deniedBurst(reader, 40, 6, 2*time.Hour)...)},
		// The trail names a host role with its path; the identity Versus
		// reads with names it without.
		{Name: "Versus's own reader under a path", View: view(deniedBurst("arn:aws:iam::"+rulestest.Account+":role/service/versus/versus-reader", 40, 6, 2*time.Hour)...)},
		{Name: "a same-named role in another account", View: view(deniedBurst("arn:aws:iam::"+outsideAccount+":role/versus-reader", 25, 6, 2*time.Hour)...),
			Want: []rulestest.Want{{Owner: "arn:aws:iam::" + outsideAccount + ":role/versus-reader", Region: model.GlobalRegion, Severity: issues.SeverityHigh}}},
		{Name: "19 calls", View: view(deniedBurst(outsideRole, 19, 6, 2*time.Hour)...)},
		{Name: "4 APIs", View: view(deniedBurst(outsideRole, 30, 4, 2*time.Hour)...)},
		{Name: "over a day ago", View: view(deniedBurst(outsideRole, 30, 6, 30*time.Hour)...)},
	})
	rulestest.MaterialStability(t, probing{}, rulestest.Stability{
		View: view(deniedBurst(outsideRole, 20, 6, 2*time.Hour)...),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Changes = deniedBurst(outsideRole, 20+cycle%12, 6, 2*time.Hour)
		},
		Material: func(data *issues.ViewData) { data.Changes = deniedBurst(outsideRole, 40, 6, 2*time.Hour) },
	})
}

// A person opening a resource a wave-one rule raises is evidence on that
// issue and one step up; a pipeline's change is neither.
func TestOpenedByAPersonRaisesTheExposureIssue(t *testing.T) {
	function := arnOf("lambda", "function:orders")
	url := resource(inputFunctionURLs, model.SettingType, function+"#url", "orders", "", map[string]string{model.AttrSubject: function, model.AttrAuth: "NONE"})
	view := viewOf([]string{inputFunctionURLs}, []model.Resource{url})
	opened := change("AddPermission20150331v2", time.Hour, model.ActorPerson, personARN, function)
	opened.Fields = map[string]string{"principal": "*"}
	got := (withImported{functionURLOpen{}}).Evaluate(issues.NewView(withChanges(view, opened)))
	if len(got) != 1 || got[0].Severity != issues.SeverityHigh || !evidenceHas(got[0], "Opened by a person ("+personARN+")") {
		t.Fatalf("function URL issue opened by a person = %+v; want high, naming the person", got)
	}
	pipeline := change("AddPermission20150331v2", time.Hour, model.ActorPipeline, "arn:aws:iam::"+rulestest.Account+":role/terraform", function)
	pipeline.Fields = map[string]string{"principal": "*"}
	if got := (withImported{functionURLOpen{}}).Evaluate(issues.NewView(withChanges(view, pipeline))); len(got) != 1 || got[0].Severity != issues.SeverityMedium {
		t.Fatalf("function URL issue opened by a pipeline = %+v; want medium", got)
	}
}
