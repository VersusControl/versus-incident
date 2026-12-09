package rules

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/graph"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules/rulestest"
)

// ---- credentials built in code ----

// reportAt is when the views' credential report was generated: an hour
// before the kit's as-of time.
var reportAt = rulestest.Now.Add(-time.Hour)

func daysAgo(days int) time.Time { return reportAt.Add(-time.Duration(days) * 24 * time.Hour) }

func userARN(name string) string { return "arn:aws:iam::" + rulestest.Account + ":user/" + name }

const rootARN = "arn:aws:iam::" + rulestest.Account + ":root"

// identityView is a view of the kit's account whose global input services
// were read.
func identityView(services []string, resources ...model.Resource) issues.ViewData {
	reads := map[issues.ReadKey]issues.Read{}
	for _, service := range services {
		reads[issues.ReadKey{Service: service, Region: model.GlobalRegion}] = issues.ReadOK
	}
	return issues.ViewData{Account: rulestest.Account, AsOf: rulestest.Now, Resources: resources, Reads: reads}
}

// credentialRecord is one identity's row of the credential report as the
// collector stores it.
func credentialRecord(subject, name, kind string, attributes map[string]string, keys ...model.AccessKey) model.Resource {
	all := map[string]string{model.AttrSubject: subject, model.AttrKind: kind, model.AttrMFA: "no",
		model.AttrCheckedAt: reportAt.Format(time.RFC3339), model.AttrCreatedAt: daysAgo(800).Format(time.RFC3339)}
	for key, value := range attributes {
		all[key] = value
	}
	if len(keys) > 0 {
		all[model.AttrAccessKeys] = model.EncodeAccessKeys(keys)
	}
	return model.Resource{ARN: subject + "#credentials", Service: inputCredentialReport, Type: model.SettingType, Account: rulestest.Account,
		Region: model.GlobalRegion, Name: name, Attributes: all}
}

func apiUser(name string, keys ...model.AccessKey) model.Resource {
	return credentialRecord(userARN(name), name, "user", map[string]string{model.AttrPassword: "no"}, keys...)
}

func consoleUser(name string, mfa bool, signedIn int) model.Resource {
	attributes := map[string]string{model.AttrPassword: "yes", model.AttrMFA: map[bool]string{true: "yes", false: "no"}[mfa]}
	if signedIn >= 0 {
		attributes[model.AttrPasswordUsed] = daysAgo(signedIn).Format(time.RFC3339)
	}
	return credentialRecord(userARN(name), name, "user", attributes)
}

func rootUser(signedIn int, keys ...model.AccessKey) model.Resource {
	attributes := map[string]string{model.AttrMFA: "yes"}
	if signedIn >= 0 {
		attributes[model.AttrPasswordUsed] = daysAgo(signedIn).Format(time.RFC3339)
	}
	return credentialRecord(rootARN, "root", "root", attributes, keys...)
}

// key is an access key created and last used the given days before the
// report; a negative use is never used.
func key(slot int, active bool, created, used int) model.AccessKey {
	out := model.AccessKey{Slot: slot, Active: active, Created: daysAgo(created)}
	if used >= 0 {
		out.LastUsed = daysAgo(used)
	}
	return out
}

func credentialView(resources ...model.Resource) issues.ViewData {
	return identityView([]string{inputCredentialReport}, resources...)
}

// reportNotRead is a view whose credential report was not read: its
// generation was denied with no report to read.
func reportNotRead(resources ...model.Resource) issues.ViewData {
	view := credentialView(resources...)
	view.Reads[issues.ReadKey{Service: inputCredentialReport, Region: model.GlobalRegion}] = issues.ReadNotRead
	view.Gaps = []model.Gap{{Account: rulestest.Account, Region: model.GlobalRegion, Service: inputCredentialReport, Reason: model.GapDenied,
		Operation: "GenerateCredentialReport"}}
	return view
}

// surveyUsers is the real account with IAM users: 17 users, 9 active
// keys all used this week, 6 of them over a year old (one per user), and 9
// users with no credential at all. No user has a console password.
func surveyUsers() []model.Resource {
	var out []model.Resource
	for index := 0; index < 6; index++ {
		out = append(out, apiUser("svc-old-"+strconv.Itoa(index), key(1, true, 400+60*index, index%5)))
	}
	for index := 0; index < 3; index++ {
		out = append(out, apiUser("svc-new-"+strconv.Itoa(index), key(1, true, 100, 2)))
	}
	for index := 0; index < 8; index++ {
		out = append(out, apiUser("no-credential-"+strconv.Itoa(index)))
	}
	return append(out, rootUser(518))
}

// ---- access key over a year old and in use ----

func TestOldKeyInUse(t *testing.T) {
	survey := credentialView(surveyUsers()...)
	var surveyWants []rulestest.Want
	for index := 0; index < 6; index++ {
		surveyWants = append(surveyWants, rulestest.Want{Owner: userARN("svc-old-" + strconv.Itoa(index)), Severity: issues.SeverityHigh})
	}
	rulestest.Run(t, oldKeyInUse{}, []rulestest.Case{
		{Name: "a two-year-old key used yesterday", View: credentialView(apiUser("svc-legacy-sync", key(1, true, 760, 1))),
			Want: []rulestest.Want{{Owner: userARN("svc-legacy-sync"), Severity: issues.SeverityHigh, TitleHas: "over 2 years old"}}},
		{Name: "two old keys in use make one issue for the user",
			View: credentialView(apiUser("svc-reporting", key(1, true, 430, 0), key(2, true, 500, 10))),
			Want: []rulestest.Want{{Owner: userARN("svc-reporting"), Severity: issues.SeverityHigh, TitleHas: "2 access keys"}}},
		{Name: "the survey's 6 old keys in daily use give 6 issues, one per user", View: survey, Want: surveyWants, Assessment: issues.AssessComplete},
		{Name: "an old key unused for 90 days is only counted", View: credentialView(apiUser("svc-idle", key(1, true, 700, 120)))},
		{Name: "an old key last used 45 days ago is not in use", View: credentialView(apiUser("svc-monthly", key(1, true, 700, 45)))},
		{Name: "an inactive old key used last week", View: credentialView(apiUser("svc-s3-export", key(1, false, 380, 5), key(2, false, 360, 5)))},
		{Name: "a young key in use", View: credentialView(apiUser("svc-new", key(1, true, 300, 0)))},
		{Name: "the root user's key is the root rule's", View: credentialView(rootUser(-1, key(1, true, 900, 3)))},
		{Name: "no report to read", View: reportNotRead(apiUser("svc-legacy-sync", key(1, true, 760, 1))), Assessment: issues.AssessNotAssessed,
			Want: []rulestest.Want{{Owner: userARN("svc-legacy-sync"), Severity: issues.SeverityHigh}}},
	})
	// The idle old key of a user with another old key in use is counted on
	// its issue.
	findings := oldKeyInUse{}.Evaluate(issues.NewView(credentialView(apiUser("svc-mixed", key(1, true, 500, 2), key(2, true, 600, 200)))))
	if len(findings) != 1 || findings[0].HygieneCount != 1 || findings[0].Material["keys"] != "1@"+date(daysAgo(500))+",2@"+date(daysAgo(600)) {
		t.Fatalf("mixed keys: %+v; want one issue counting key 2 as hygiene, with both old keys as material", findings)
	}
	requireIdentityAdd(t, oldKeyInUse{}, reportNotRead(), "iam:GenerateCredentialReport")
}

// A rejected old-key issue stays rejected while the key keeps being used
// and the report is regenerated; it reopens when another old key comes
// into use.
func TestOldKeyInUseMaterialStability(t *testing.T) {
	rulestest.MaterialStability(t, oldKeyInUse{}, rulestest.Stability{
		View: credentialView(apiUser("svc-reporting", key(1, true, 430, 0), key(2, true, 30, -1))),
		Volatile: func(cycle int, data *issues.ViewData) {
			attributes := data.Resources[0].Attributes
			attributes[model.AttrAccessKeys] = model.EncodeAccessKeys([]model.AccessKey{key(1, true, 430, cycle%20), key(2, true, 30, cycle%7)})
			attributes[model.AttrCheckedAt] = reportAt.Add(time.Duration(cycle%3) * time.Hour).Format(time.RFC3339)
		},
		Material: func(data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrAccessKeys] = model.EncodeAccessKeys([]model.AccessKey{key(1, true, 430, 0), key(2, true, 600, 1)})
		},
	})
}

// requireIdentityAdd checks that an unread global input leaves the rule
// not assessed, naming the permission to add.
func requireIdentityAdd(t *testing.T, rule issues.Rule, view issues.ViewData, want string) {
	t.Helper()
	assessed := issues.AssessWhere(rule, issues.NewView(view), "")
	if assessed.Assessment != issues.AssessNotAssessed || strings.Join(assessed.Add, ",") != want {
		t.Fatalf("%s: %s, add %v; want not assessed, add %s", rule.ID(), assessed.Assessment, assessed.Add, want)
	}
}

// ---- root access key or recent root use ----

func TestRootUse(t *testing.T) {
	rulestest.Run(t, rootUse{}, []rulestest.Case{
		{Name: "an active root key used three weeks ago", View: credentialView(rootUser(518, key(1, true, 1400, 21))),
			Want: []rulestest.Want{{Owner: rootARN, Severity: issues.SeverityCritical, TitleHas: "used in the last 90 days"}}},
		{Name: "an active root key never used", View: credentialView(rootUser(518, key(1, true, 1400, -1))),
			Want: []rulestest.Want{{Owner: rootARN, Severity: issues.SeverityHigh}}},
		{Name: "an active root key last used a year ago", View: credentialView(rootUser(518, key(2, true, 1400, 365))),
			Want: []rulestest.Want{{Owner: rootARN, Severity: issues.SeverityHigh}}},
		{Name: "a root sign-in last week and no key", View: credentialView(rootUser(6)),
			Want: []rulestest.Want{{Owner: rootARN, Severity: issues.SeverityMedium, TitleHas: "signed in"}}},
		{Name: "the survey's root: MFA on, no key, last sign-in 518 days ago", View: credentialView(surveyUsers()...), Assessment: issues.AssessComplete},
		{Name: "a root sign-in 40 days ago", View: credentialView(rootUser(40))},
		{Name: "an inactive root key", View: credentialView(rootUser(518, key(1, false, 1400, 10)))},
		{Name: "no report to read", View: reportNotRead(rootUser(1, key(1, true, 1400, 1))), Assessment: issues.AssessNotAssessed,
			Want: []rulestest.Want{{Owner: rootARN, Severity: issues.SeverityCritical}}},
	})
}

// A rejected root issue stays rejected as the key's use and the sign-ins
// move; it reopens when the class changes.
func TestRootUseMaterialStability(t *testing.T) {
	rulestest.MaterialStability(t, rootUse{}, rulestest.Stability{
		View: credentialView(rootUser(518, key(1, true, 1400, 21))),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrAccessKeys] = model.EncodeAccessKeys([]model.AccessKey{key(1, true, 1400, cycle%80)})
			data.Resources[0].Attributes[model.AttrPasswordUsed] = daysAgo(cycle % 25).Format(time.RFC3339)
		},
		Material: func(data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrAccessKeys] = model.EncodeAccessKeys([]model.AccessKey{key(1, true, 1400, 200)})
		},
	})
}

// ---- console user without MFA who signed in ----

func TestConsoleWithoutMFA(t *testing.T) {
	rulestest.Run(t, consoleWithoutMFA{}, []rulestest.Case{
		{Name: "a console user without MFA who signed in last week", View: credentialView(consoleUser("analyst", false, 6)),
			Want: []rulestest.Want{{Owner: userARN("analyst"), Severity: issues.SeverityHigh}}},
		{Name: "the survey's users have no console password", View: credentialView(surveyUsers()...), Assessment: issues.AssessComplete},
		{Name: "a password never used", View: credentialView(consoleUser("break-glass", false, -1))},
		{Name: "a sign-in 120 days ago", View: credentialView(consoleUser("former", false, 120))},
		{Name: "MFA on", View: credentialView(consoleUser("admin", true, 1))},
		{Name: "no report to read", View: reportNotRead(consoleUser("analyst", false, 6)), Assessment: issues.AssessNotAssessed,
			Want: []rulestest.Want{{Owner: userARN("analyst"), Severity: issues.SeverityHigh}}},
	})
}

// A rejected MFA issue stays rejected as the user keeps signing in; it
// reopens when the user is deleted and created again under the same name.
func TestConsoleWithoutMFAMaterialStability(t *testing.T) {
	rulestest.MaterialStability(t, consoleWithoutMFA{}, rulestest.Stability{
		View: credentialView(consoleUser("analyst", false, 6)),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrPasswordUsed] = daysAgo(cycle % 60).Format(time.RFC3339)
		},
		Material: func(data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrCreatedAt] = daysAgo(3).Format(time.RFC3339)
		},
	})
}

// ---- role that trusts an unknown account ----

const (
	managementAccount = "123400000090"
	toolingAccount    = "123400000091"
	siblingAccount    = "123400000002"
	vendorAccount     = "555500006666"
	outsideAccount    = "555500007777"
)

func roleARN(name string) string { return "arn:aws:iam::" + rulestest.Account + ":role/" + name }

// role is a role trusting the given principals, with its trust facts.
func role(name string, attributes map[string]string, trusted ...string) model.Resource {
	var relations []model.Relation
	for _, principal := range trusted {
		relations = append(relations, model.Relation{Type: model.RelationTrusts, Target: principal, Kind: model.RelationKindMayAccess})
	}
	all := map[string]string{model.AttrID: name}
	for key, value := range attributes {
		all[key] = value
	}
	return model.Resource{ARN: roleARN(name), Service: inputIAM, Type: "role", Account: rulestest.Account, Region: model.GlobalRegion,
		Name: name, Attributes: all, Relations: relations}
}

// use is a role's use record: its last use (days before the view, or
// "never" for a negative) and whether AdministratorAccess is attached.
func use(name string, admin bool, lastUsed int) model.Resource {
	last := "never"
	if lastUsed >= 0 {
		last = rulestest.Now.Add(-time.Duration(lastUsed) * 24 * time.Hour).Truncate(24 * time.Hour).Format(time.RFC3339)
	}
	return model.Resource{ARN: roleARN(name) + "#use", Service: inputRoleUse, Type: model.SettingType, Account: rulestest.Account,
		Region: model.GlobalRegion, Name: name, Attributes: map[string]string{model.AttrSubject: roleARN(name),
			model.AttrAdmin: map[bool]string{true: "yes", false: "no"}[admin], model.AttrLastUsed: last}}
}

// labelled is how the topology labels the accounts of the views: the
// connected sibling, the organization's management account, the security
// tooling account a user labelled; every other account is unknown.
func labelled(data issues.ViewData) issues.ViewData {
	data.Labels = map[string]issues.AccountLabel{
		siblingAccount:    {Label: graph.LabelConnected},
		managementAccount: {Label: graph.LabelSameOrg},
		toolingAccount:    {Label: graph.LabelKnown, Name: "security tooling"},
	}
	return data
}

func trustView(resources ...model.Resource) issues.ViewData {
	return labelled(identityView([]string{inputIAM, inputRoleUse}, resources...))
}

// landingZone is the survey's landing zone in one account: four admin
// roles trusting the management account, the security tooling account and
// a connected sibling, none used in 90 days, as in each of the four
// accounts.
func landingZone() []model.Resource {
	root := func(account string) string { return account }
	return []model.Resource{
		role("lz-admin", nil, root(managementAccount)), use("lz-admin", true, -1),
		role("lz-break-glass", nil, "arn:aws:iam::"+managementAccount+":role/OrganizationAccountAccessRole"), use("lz-break-glass", true, 200),
		role("lz-security", nil, root(toolingAccount)), use("lz-security", true, 130),
		role("lz-network", nil, "arn:aws:iam::"+siblingAccount+":role/network-pipeline"), use("lz-network", true, -1),
	}
}

func TestUnknownAccountTrust(t *testing.T) {
	var survey []model.Resource
	for range 4 {
		survey = append(survey, landingZone()...)
	}
	rulestest.Run(t, unknownAccountTrust{}, []rulestest.Case{
		{Name: "an admin trusting an unknown account, used last week", View: trustView(role("deploy", nil, outsideAccount), use("deploy", true, 7)),
			Want: []rulestest.Want{{Owner: outsideAccount, Severity: issues.SeverityHigh, TitleHas: "Role deploy trusts unknown account " + outsideAccount}}},
		{Name: "an admin trusting an unknown account, never used", View: trustView(role("old-admin", nil, outsideAccount), use("old-admin", true, -1)),
			Want: []rulestest.Want{{Owner: outsideAccount, Severity: issues.SeverityMedium}}},
		{Name: "a vendor's read-only role used today, ExternalId required",
			View: trustView(role("vendor-monitoring", map[string]string{model.AttrExternalIDFor: vendorAccount}, vendorAccount), use("vendor-monitoring", false, 0)),
			Want: []rulestest.Want{{Owner: vendorAccount, Severity: issues.SeverityMedium}}},
		{Name: "a role an outside role may assume, neither admin nor used",
			View: trustView(role("batch-export", nil, "arn:aws:iam::"+outsideAccount+":role/github-actions-runner-role"), use("batch-export", false, 200)),
			Want: []rulestest.Want{{Owner: outsideAccount, Severity: issues.SeverityLow}}},
		{Name: "a role any account may assume", View: trustView(role("open", nil, model.AnyPrincipal), use("open", true, 1)),
			Want: []rulestest.Want{{Owner: anyAccount, Severity: issues.SeverityHigh, TitleHas: "Role open trusts any AWS account"}}},
		{Name: "a role whose use was not read ranks on what was read",
			View: trustView(role("unread", nil, outsideAccount)), Want: []rulestest.Want{{Owner: outsideAccount, Severity: issues.SeverityLow}}},
		{Name: "the landing zone's 16 trusts give nothing once the management account is labelled", View: trustView(survey...),
			Assessment: issues.AssessComplete},
		{Name: "a trust on the whole organization", View: trustView(role("etl-reader", nil, model.OrgTarget("o-a1b2c3d4e5")), use("etl-reader", true, 1))},
		{Name: "service principals, identity providers, deleted principals and the account itself",
			View: trustView(role("internal", nil, rulestest.Account, "arn:aws:iam::"+rulestest.Account+":role/ci",
				"arn:aws:iam::"+rulestest.Account+":oidc-provider/token.actions.githubusercontent.com", "AROAEXAMPLEDELETED001", "accounts.google.com"),
				use("internal", true, 1))},
		{Name: "label read failed: not assessed, nothing opens or resolves",
			View: identityView([]string{inputIAM, inputRoleUse}, role("deploy", nil, outsideAccount), use("deploy", true, 7)), Assessment: issues.AssessNotAssessed},
		{Name: "labels read with none set: every other account is unknown", View: func() issues.ViewData {
			view := identityView([]string{inputIAM, inputRoleUse}, role("lz-admin", nil, managementAccount), use("lz-admin", true, -1))
			view.Labels = map[string]issues.AccountLabel{}
			return view
		}(), Assessment: issues.AssessComplete, Want: []rulestest.Want{{Owner: managementAccount, Severity: issues.SeverityMedium}}},
		{Name: "role use not read", View: func() issues.ViewData {
			view := trustView(role("deploy", nil, outsideAccount))
			view.Reads[issues.ReadKey{Service: inputRoleUse, Region: model.GlobalRegion}] = issues.ReadNotRead
			return view
		}(), Assessment: issues.AssessNotAssessed, Want: []rulestest.Want{{Owner: outsideAccount, Severity: issues.SeverityLow}}},
	})
	// Without the management account's label, the landing zone's roles
	// that trust it are unknown-account trusts: the label is what clears
	// them.
	unlabelled := trustView(landingZone()...)
	delete(unlabelled.Labels, managementAccount)
	lz := unknownAccountTrust{}.Evaluate(issues.NewView(unlabelled))
	if len(lz) != 1 || lz[0].Owner != managementAccount || lz[0].Title != "2 roles trust unknown account "+managementAccount {
		t.Fatalf("landing zone without the management label: %+v; want one issue on the management account naming its 2 roles", lz)
	}
	// A failed label read names labels as missing, with nothing to add.
	failed := issues.AssessWhere(unknownAccountTrust{}, issues.NewView(identityView([]string{inputIAM, inputRoleUse})), "")
	if len(failed.Missing) != 1 || failed.Missing[0] != "labels" || len(failed.Add) != 0 {
		t.Fatalf("label read failed: %+v; want missing labels, nothing to add", failed)
	}
	// ExternalId is said to be required, never shown.
	findings := unknownAccountTrust{}.Evaluate(issues.NewView(trustView(role("vendor-monitoring",
		map[string]string{model.AttrExternalIDFor: vendorAccount}, vendorAccount), use("vendor-monitoring", false, 0))))
	if len(findings) != 1 || !evidenceHas(findings[0], "ExternalId required for "+vendorAccount) ||
		!evidenceHas(findings[0], "No attached or inline policy allows every action on every resource") ||
		findings[0].Evidence[len(findings[0].Evidence)-2].Status != issues.EvidenceProven {
		t.Fatalf("vendor trust evidence: %+v", findings)
	}
}

func evidenceHas(finding issues.Finding, text string) bool {
	for _, evidence := range finding.Evidence {
		if strings.Contains(evidence.Text, text) {
			return true
		}
	}
	return false
}

// A trust open to any principal under a principal condition not judged
// here is not fully proven; an unconditioned open trust stays proven.
func TestUnknownAccountTrustUnjudgedConditionIsNotProven(t *testing.T) {
	statusOf := func(relations ...model.Relation) issues.EvidenceStatus {
		open := role("irsa", nil)
		open.Relations = relations
		findings := unknownAccountTrust{}.Evaluate(issues.NewView(trustView(open, use("irsa", false, 200))))
		if len(findings) != 1 || findings[0].Owner != anyAccount {
			t.Fatalf("findings %+v; want one any-account issue", findings)
		}
		for _, evidence := range findings[0].Evidence {
			if strings.Contains(evidence.Text, "lets in any AWS account") {
				return evidence.Status
			}
		}
		t.Fatalf("no trust evidence in %+v", findings[0].Evidence)
		return ""
	}
	conditional := model.Relation{Type: model.RelationTrusts, Target: model.AnyPrincipal, Kind: model.RelationKindMayAccess, Access: model.AccessConditional}
	plain := model.Relation{Type: model.RelationTrusts, Target: model.AnyPrincipal, Kind: model.RelationKindMayAccess}
	if got := statusOf(conditional); got != issues.EvidenceAssumed {
		t.Fatalf("conditional open trust evidence %q; want assumed", got)
	}
	if got := statusOf(plain); got != issues.EvidenceProven {
		t.Fatalf("open trust evidence %q; want proven", got)
	}
	if got := statusOf(conditional, plain); got != issues.EvidenceProven {
		t.Fatalf("a role with an unconditioned open statement too: %q; want proven", got)
	}
}

// A role whose policies wait for a later read is ranked on its last use,
// and its evidence says the admin check is pending; a refused policy read
// says what to add.
func TestUnknownAccountTrustAdminPending(t *testing.T) {
	evidenceOf := func(record model.Resource) issues.Evidence {
		findings := unknownAccountTrust{}.Evaluate(issues.NewView(trustView(role("deploy", nil, outsideAccount), record)))
		if len(findings) != 1 || findings[0].Severity != issues.SeverityLow {
			t.Fatalf("findings %+v; want one low issue ranked on the last use", findings)
		}
		for _, evidence := range findings[0].Evidence {
			if strings.Contains(evidence.Text, "administrator") {
				return evidence
			}
		}
		t.Fatalf("no admin evidence in %+v", findings[0].Evidence)
		return issues.Evidence{}
	}
	pending := use("deploy", false, 200)
	pending.Attributes[model.AttrAdmin] = "pending"
	got := evidenceOf(pending)
	if got.Status != issues.EvidenceAssumed || !strings.Contains(got.Reason, "pending") || strings.Contains(got.Reason, "add") {
		t.Fatalf("pending admin evidence %+v; want assumed, pending, nothing to add", got)
	}
	refused := use("deploy", false, 200)
	delete(refused.Attributes, model.AttrAdmin)
	refused.Attributes[model.AttrNotRead] = "ListAttachedRolePolicies"
	got = evidenceOf(refused)
	if !strings.HasPrefix(got.Reason, "not assessed, add ") || strings.Contains(got.Reason, "pending") {
		t.Fatalf("refused admin evidence %+v; want not assessed, add the permission", got)
	}
}

// A rejected trust issue stays rejected as the role's last use moves and
// its use drops in and out of 90 days; it reopens when another role comes
// to trust the same unknown account.
func TestUnknownAccountTrustMaterialStability(t *testing.T) {
	rulestest.MaterialStability(t, unknownAccountTrust{}, rulestest.Stability{
		View: trustView(role("deploy", nil, outsideAccount), use("deploy", true, 7)),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[1].Attributes[model.AttrLastUsed] = rulestest.Now.Add(-time.Duration(cycle%120) * 24 * time.Hour).Truncate(24 * time.Hour).Format(time.RFC3339)
		},
		Material: func(data *issues.ViewData) {
			data.Resources = append(data.Resources, role("deploy-2", nil, outsideAccount))
		},
	})
}

// organizationRoles is the shape of a real member account read before any
// label: 13 roles trusting 6 accounts of its own organization (the
// landing-zone management account, the account-factory account and four
// siblings), one admin used this month, ten roles either admin or used,
// two neither.
func organizationRoles() []model.Resource {
	const (
		factoryAccount = "123400000080"
		siblingOne     = "123400000011"
		siblingTwo     = "123400000012"
		siblingThree   = "123400000013"
		siblingFour    = "123400000014"
	)
	in := func(account, name string) string { return "arn:aws:iam::" + account + ":role/" + name }
	return []model.Resource{
		role("ct-execution", nil, in(managementAccount, "AWSControlTowerAdmin")), use("ct-execution", true, 3),
		role("ct-audit", nil, managementAccount), use("ct-audit", true, -1),
		role("ct-config", nil, managementAccount), use("ct-config", false, 10),
		role("ct-logs", nil, in(managementAccount, "AWSControlTowerLogs")), use("ct-logs", true, 200),
		role("ct-stackset", nil, managementAccount), use("ct-stackset", true, -1),
		role("aft-execution", nil, in(factoryAccount, "AWSAFTAdmin")), use("aft-execution", true, -1),
		role("aft-customizations", nil, factoryAccount), use("aft-customizations", false, 5),
		role("aft-readonly", nil, factoryAccount), use("aft-readonly", false, 400),
		role("stg-deploy", nil, in(siblingOne, "deployer")), use("stg-deploy", false, 1),
		role("stg-metrics", nil, siblingOne), use("stg-metrics", false, -1),
		role("shared-dns", nil, siblingTwo), use("shared-dns", true, -1),
		role("shared-logs", nil, siblingThree), use("shared-logs", false, 2),
		role("shared-network", nil, siblingFour), use("shared-network", true, 120),
	}
}

// Roles that trust the same unknown account are one issue on that
// account, ranked by the worst of them and listing each in its evidence:
// the real member account's 13 roles over 6 accounts give 6 issues, not
// 13. Once the organization's accounts are labelled none is left, and
// labelling only the management account clears only its issue.
func TestUnknownAccountTrustGroupsRolesByAccount(t *testing.T) {
	unlabelled := func() issues.ViewData {
		view := identityView([]string{inputIAM, inputRoleUse}, organizationRoles()...)
		view.Labels = map[string]issues.AccountLabel{}
		return view
	}
	rulestest.Run(t, unknownAccountTrust{}, []rulestest.Case{
		{Name: "13 roles over 6 unlabelled accounts", View: unlabelled(), Assessment: issues.AssessComplete, Want: []rulestest.Want{
			{Owner: managementAccount, Severity: issues.SeverityHigh, TitleHas: "5 roles trust unknown account " + managementAccount},
			{Owner: "123400000080", Severity: issues.SeverityMedium, TitleHas: "3 roles trust unknown account 123400000080"},
			{Owner: "123400000011", Severity: issues.SeverityMedium, TitleHas: "2 roles trust unknown account 123400000011"},
			{Owner: "123400000012", Severity: issues.SeverityMedium, TitleHas: "Role shared-dns trusts unknown account 123400000012"},
			{Owner: "123400000013", Severity: issues.SeverityMedium},
			{Owner: "123400000014", Severity: issues.SeverityMedium},
		}},
		{Name: "the management account labelled from the organization", View: func() issues.ViewData {
			view := unlabelled()
			view.Labels[managementAccount] = issues.AccountLabel{Label: graph.LabelSameOrg}
			return view
		}(), Assessment: issues.AssessComplete, Want: []rulestest.Want{
			{Owner: "123400000080", Severity: issues.SeverityMedium}, {Owner: "123400000011", Severity: issues.SeverityMedium},
			{Owner: "123400000012", Severity: issues.SeverityMedium}, {Owner: "123400000013", Severity: issues.SeverityMedium},
			{Owner: "123400000014", Severity: issues.SeverityMedium},
		}},
		{Name: "every organization account labelled", View: func() issues.ViewData {
			view := unlabelled()
			for _, account := range []string{managementAccount, "123400000080", "123400000011", "123400000012", "123400000013", "123400000014"} {
				view.Labels[account] = issues.AccountLabel{Label: graph.LabelSameOrg}
			}
			return view
		}(), Assessment: issues.AssessComplete},
	})
	findings := unknownAccountTrust{}.Evaluate(issues.NewView(unlabelled()))
	var management issues.Finding
	for _, finding := range findings {
		if finding.Owner == managementAccount {
			management = finding
		}
	}
	roles := []string{roleARN("ct-audit"), roleARN("ct-config"), roleARN("ct-execution"), roleARN("ct-logs"), roleARN("ct-stackset")}
	if management.Material["account"] != managementAccount || management.Material["roles"] != strings.Join(roles, ",") || management.Material["admin"] != "true" {
		t.Fatalf("management account material: %v; want the account, its 5 roles and admin", management.Material)
	}
	for _, name := range []string{"ct-audit", "ct-config", "ct-execution", "ct-logs", "ct-stackset"} {
		if !evidenceHas(management, "Role "+name+" lets in ") {
			t.Errorf("evidence does not list role %s: %+v", name, management.Evidence)
		}
	}
	if !evidenceHas(management, "Role ct-execution: It is an administrator") {
		t.Errorf("evidence does not say which role is the administrator: %+v", management.Evidence)
	}
	commands := 0
	for _, step := range management.Steps {
		if step.Command != "" {
			commands++
		}
	}
	if commands != 5 {
		t.Errorf("command steps = %d; want one per role", commands)
	}
}

// An issue an earlier build stored on a role (one issue per role) is not
// found under the per-account identity: the first complete evaluation
// resolves it as not found and opens the issue on the account, so nothing
// lingers open and no data step is needed.
func TestUnknownAccountTrustRoleIssueResolvesUnderTheAccountIdentity(t *testing.T) {
	rule := unknownAccountTrust{}
	view := issues.NewView(trustView(role("deploy", nil, outsideAccount), use("deploy", true, 7)))
	byRole := issues.Issue{ID: issues.IssueID(rule.ID(), issues.OwnerKey(rulestest.Account, roleARN("deploy"))), Rule: rule.ID(),
		Kind: rule.Kind(), Severity: issues.SeverityHigh, Tier: issues.TierFor(issues.SeverityHigh), Account: rulestest.Account,
		Owner: roleARN("deploy"), Title: "Role deploy trusts unknown account " + outsideAccount, State: issues.StateOpen, Confirm: issues.Confirmed,
		FirstSeen: rulestest.Now, OpenedAt: rulestest.Now, Version: 1, UpdatedAt: rulestest.Now}
	whole := issues.AssessWhere(rule, view, "")
	if whole.Assessment != issues.AssessComplete {
		t.Fatalf("assessment %s; want complete", whole.Assessment)
	}
	outcome := issues.RuleOutcome{Rule: rule.ID(), Kind: rule.Kind(), Assessment: whole.Assessment, ObservedAt: whole.ObservedAt,
		Regions: map[string]issues.Assessed{}, Findings: rule.Evaluate(view)}
	result := issues.Advance(issues.Cycle{Account: rulestest.Account, Now: rulestest.Now.Add(time.Hour), Issues: []issues.Issue{byRole},
		Outcomes: []issues.RuleOutcome{outcome}})
	var resolved, opened int
	for _, change := range result.Changes {
		switch {
		case change.Issue.ID == byRole.ID && change.Issue.State == issues.StateResolved:
			resolved++
		case change.Before == nil && change.Issue.Owner == outsideAccount:
			opened++
		default:
			t.Errorf("unexpected change on %s to %s", change.Issue.Owner, change.Issue.State)
		}
	}
	if resolved != 1 || opened != 1 {
		t.Fatalf("resolved %d role issues and opened %d account issues; want 1 and 1", resolved, opened)
	}
}

// Past the step limit the remaining roles are named in the evidence, with
// one step saying so, instead of a command each.
func TestUnknownAccountTrustCapsCommandSteps(t *testing.T) {
	var resources []model.Resource
	for index := range maxTrustCommandSteps + 3 {
		name := "member-" + strconv.Itoa(index)
		resources = append(resources, role(name, nil, outsideAccount), use(name, false, -1))
	}
	findings := unknownAccountTrust{}.Evaluate(issues.NewView(trustView(resources...)))
	if len(findings) != 1 {
		t.Fatalf("findings = %d; want one on the account", len(findings))
	}
	steps := findings[0].Steps
	last := steps[len(steps)-1]
	if len(steps) != maxTrustCommandSteps+2 || last.Command != "" || !strings.Contains(last.Text, "other 3 roles") {
		t.Fatalf("steps = %+v; want the label step, %d commands and one step for the other 3 roles", steps, maxTrustCommandSteps)
	}
}

// ---- CI role whose trust doesn't pin the repository ----

func ciRole(name, provider, pinning, subject string) model.Resource {
	attributes := map[string]string{model.AttrCIProvider: provider, model.AttrCIPinning: pinning}
	if subject != "" {
		attributes[model.AttrCISubject] = subject
	}
	return role(name, attributes, "arn:aws:iam::"+rulestest.Account+":oidc-provider/token.actions.githubusercontent.com")
}

func TestCITrustUnpinned(t *testing.T) {
	iamView := func(resources ...model.Resource) issues.ViewData {
		return identityView([]string{inputIAM}, resources...)
	}
	rulestest.Run(t, ciTrustUnpinned{}, []rulestest.Case{
		{Name: "GitHub, any repository of the organization", View: iamView(ciRole("ci-runner", "github", "repository wildcard", "repo:example-org/*")),
			Want: []rulestest.Want{{Owner: roleARN("ci-runner"), Severity: issues.SeverityHigh, TitleHas: "repo:example-org/*"}}},
		{Name: "GitHub, an audience condition only", View: iamView(ciRole("gha-aud", "github", "no subject condition", "")),
			Want: []rulestest.Want{{Owner: roleARN("gha-aud"), Severity: issues.SeverityHigh, TitleHas: "any GitHub repository"}}},
		{Name: "GitLab, every project of a group", View: iamView(ciRole("gitlab-deploy", "gitlab", "repository wildcard", "project_path:platform/*")),
			Want: []rulestest.Want{{Owner: roleARN("gitlab-deploy"), Severity: issues.SeverityHigh}}},
		{Name: "Terraform Cloud, every workspace", View: iamView(ciRole("tfc", "terraform", "repository wildcard", "organization:acme:project:*:workspace:*:run_phase:*")),
			Want: []rulestest.Want{{Owner: roleARN("tfc"), Severity: issues.SeverityHigh}}},
		{Name: "the survey's pinned GitHub roles", View: iamView(ciRole("gha-payments-deploy", "github", "pinned", ""), ciRole("gha-etl-deploy", "github", "pinned", ""))},
		{Name: "another OIDC provider is not judged", View: iamView(ciRole("buildkite", "other", "no subject condition", ""))},
		{Name: "GitHub, a subject no token can match", View: iamView(ciRole("gh-action-airflow-role", "github", "never matches", "repo:example-org/airflow-pipelines/*"))},
		{Name: "a role with no web identity trust", View: iamView(role("plain", nil, outsideAccount))},
		{Name: "roles not read", View: func() issues.ViewData {
			view := iamView(ciRole("ci-runner", "github", "repository wildcard", "repo:example-org/*"))
			view.Reads[issues.ReadKey{Service: inputIAM, Region: model.GlobalRegion}] = issues.ReadNotRead
			return view
		}(), Assessment: issues.AssessNotAssessed, Want: []rulestest.Want{{Owner: roleARN("ci-runner"), Severity: issues.SeverityHigh}}},
	})
}

// Roles trusting an OIDC provider the rule does not recognise are counted
// in a note, never judged.
func TestCITrustUnpinnedNotesUnknownProviders(t *testing.T) {
	mixed := ciRole("gha-and-buildkite", "github", "pinned", "")
	mixed.Attributes[model.AttrCIUnrecognised] = "yes"
	view := issues.NewView(identityView([]string{inputIAM}, ciRole("buildkite", "other", "no subject condition", ""),
		ciRole("circle", "other", "pinned", ""), ciRole("ci-runner", "github", "repository wildcard", "repo:example-org/*"), mixed))
	notes := ciTrustUnpinned{}.Notes(view)
	if len(notes) != 1 || notes[0] != "3 CI roles use an unrecognised OIDC provider and are not judged" {
		t.Fatalf("notes = %q", notes)
	}
	if notes := (ciTrustUnpinned{}).Notes(issues.NewView(identityView([]string{inputIAM}, ciRole("ci-runner", "github", "pinned", "")))); len(notes) != 0 {
		t.Fatalf("notes with only known providers = %q; want none", notes)
	}
	never := issues.NewView(identityView([]string{inputIAM}, ciRole("gh-action-airflow-role", "github", "never matches", "repo:example-org/airflow-pipelines/*")))
	if notes := (ciTrustUnpinned{}).Notes(never); len(notes) != 1 || notes[0] != "1 CI role trusts a subject no token can match, so no repository can assume it" {
		t.Fatalf("notes for a trust no token can match = %q", notes)
	}
}

// A rejected CI issue stays rejected while the wildcard pattern changes;
// it reopens when the subject condition is dropped altogether.
func TestCITrustUnpinnedMaterialStability(t *testing.T) {
	rulestest.MaterialStability(t, ciTrustUnpinned{}, rulestest.Stability{
		View: identityView([]string{inputIAM}, ciRole("ci-runner", "github", "repository wildcard", "repo:example-org/*")),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrCISubject] = "repo:example-org-" + strconv.Itoa(cycle%4) + "/*"
		},
		Material: func(data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrCIPinning] = "no subject condition"
			delete(data.Resources[0].Attributes, model.AttrCISubject)
		},
	})
}

// A role whose policies could not all be read has no admin verdict: the
// severity rests on what is known (used last week: medium, not high), and
// the evidence says the admin question is not assessed and which
// permissions to add, never that the role is not an administrator.
func TestUnknownAccountTrustWithAnUnreadAdminVerdict(t *testing.T) {
	record := use("deploy", false, 7)
	delete(record.Attributes, model.AttrAdmin)
	record.Attributes[model.AttrNotRead] = "GetPolicyVersion,GetRolePolicy"
	findings := unknownAccountTrust{}.Evaluate(issues.NewView(trustView(role("deploy", nil, outsideAccount), record)))
	if len(findings) != 1 || findings[0].Severity != issues.SeverityMedium || findings[0].Material["admin"] != "false" {
		t.Fatalf("findings = %+v; want one medium finding, admin not counted", findings)
	}
	var said issues.Evidence
	for _, evidence := range findings[0].Evidence {
		if strings.Contains(evidence.Text, "administrator") {
			said = evidence
		}
	}
	if said.Text != "Role deploy: Whether it is an administrator is not known" || said.Status != issues.EvidenceAssumed ||
		said.Reason != "not assessed, add iam:GetPolicyVersion, iam:GetRolePolicy" {
		t.Fatalf("admin evidence = %+v; want not known, not assessed, naming both permissions", said)
	}
}
