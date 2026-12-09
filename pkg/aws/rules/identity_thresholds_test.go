package rules

import (
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules/rulestest"
)

// before is the time ago before the credential report was generated.
func before(ago time.Duration) time.Time { return reportAt.Add(-ago) }

const aDay = 24 * time.Hour

// keyAt is an access key created and last used the given durations before
// the report; a zero use is never used.
func keyAt(slot int, active bool, created, used time.Duration) model.AccessKey {
	out := model.AccessKey{Slot: slot, Active: active, Created: before(created)}
	if used > 0 {
		out.LastUsed = before(used)
	}
	return out
}

// Each identity window at its edge, judged on the report's generation
// time: over 365 days old, used in the last 30 days, idle for 90 days or
// more; a root key used in the last 90 days; a root sign-in in the last 30
// days; a console sign-in in the last 90 days.
func TestIdentityWindowsAtTheirEdges(t *testing.T) {
	user := func(keys ...model.AccessKey) issues.ViewData {
		return credentialView(apiUser("svc", keys...))
	}
	high := []rulestest.Want{{Owner: userARN("svc"), Severity: issues.SeverityHigh}}
	rulestest.Run(t, oldKeyInUse{}, []rulestest.Case{
		{Name: "a key exactly 365 days old is not over a year", View: user(keyAt(1, true, 365*aDay, aDay))},
		{Name: "a key 365 days and a minute old is", View: user(keyAt(1, true, 365*aDay+time.Minute, aDay)), Want: high},
		{Name: "used exactly 30 days before the report is in use", View: user(keyAt(1, true, 400*aDay, 30*aDay)), Want: high},
		{Name: "used 30 days and a minute before is not", View: user(keyAt(1, true, 400*aDay, 30*aDay+time.Minute))},
		{Name: "key 1 rotated and used, key 2 old and used", View: user(keyAt(1, true, 20*aDay, aDay), keyAt(2, true, 900*aDay, 2*aDay)), Want: high},
		{Name: "key 1 rotated, key 2 old but inactive", View: user(keyAt(1, true, 20*aDay, aDay), keyAt(2, false, 900*aDay, 2*aDay))},
	})
	evaluate := func(rule issues.Rule, data issues.ViewData) []issues.Finding {
		return rule.Evaluate(issues.NewView(data))
	}

	// Only the old key in use is the issue's material; the rotated one is not.
	if findings := evaluate(oldKeyInUse{}, user(keyAt(1, true, 20*aDay, aDay), keyAt(2, true, 900*aDay, 2*aDay))); len(findings) != 1 ||
		findings[0].Material["keys"] != "2@"+date(before(900*aDay)) {
		t.Fatalf("rotated key 1, old key 2: %+v; want one issue on key 2", findings)
	}
	// Idle is 90 days or more without use, else not counted.
	for _, tc := range []struct {
		used time.Duration
		want int
	}{{90 * aDay, 1}, {90*aDay - time.Minute, 0}, {0, 1}} {
		findings := evaluate(oldKeyInUse{}, user(keyAt(1, true, 500*aDay, aDay), keyAt(2, true, 600*aDay, tc.used)))
		if len(findings) != 1 || findings[0].HygieneCount != tc.want {
			t.Fatalf("second old key last used %s before: %+v; want hygiene count %d", tc.used, findings, tc.want)
		}
	}

	root := func(signedIn time.Duration, keys ...model.AccessKey) issues.ViewData {
		attributes := map[string]string{model.AttrMFA: "yes"}
		if signedIn > 0 {
			attributes[model.AttrPasswordUsed] = before(signedIn).Format(time.RFC3339)
		}
		return credentialView(credentialRecord(rootARN, "root", "root", attributes, keys...))
	}
	rulestest.Run(t, rootUse{}, []rulestest.Case{
		{Name: "a root key used exactly 90 days before", View: root(0, keyAt(1, true, 1000*aDay, 90*aDay)),
			Want: []rulestest.Want{{Owner: rootARN, Severity: issues.SeverityCritical}}},
		{Name: "a root key used 90 days and a minute before", View: root(0, keyAt(1, true, 1000*aDay, 90*aDay+time.Minute)),
			Want: []rulestest.Want{{Owner: rootARN, Severity: issues.SeverityHigh}}},
		{Name: "a root sign-in exactly 30 days before", View: root(30 * aDay), Want: []rulestest.Want{{Owner: rootARN, Severity: issues.SeverityMedium}}},
		{Name: "a root sign-in 30 days and a minute before", View: root(30*aDay + time.Minute)},
		{Name: "a deactivated root key used yesterday, no sign-in", View: root(0, keyAt(1, false, 1000*aDay, aDay))},
		{Name: "a deactivated root key 1 and an active, never used key 2", View: root(0, keyAt(1, false, 1000*aDay, aDay), keyAt(2, true, 10*aDay, 0)),
			Want: []rulestest.Want{{Owner: rootARN, Severity: issues.SeverityHigh}}},
		{Name: "an unused root key and a used one rank on the used one", View: root(0, keyAt(1, true, 1000*aDay, 0), keyAt(2, true, 900*aDay, 3*aDay)),
			Want: []rulestest.Want{{Owner: rootARN, Severity: issues.SeverityCritical}}},
	})

	console := func(signedIn time.Duration) issues.ViewData {
		return credentialView(credentialRecord(userARN("analyst"), "analyst", "user",
			map[string]string{model.AttrPassword: "yes", model.AttrPasswordUsed: before(signedIn).Format(time.RFC3339)}))
	}
	rulestest.Run(t, consoleWithoutMFA{}, []rulestest.Case{
		{Name: "a sign-in exactly 90 days before", View: console(90 * aDay), Want: []rulestest.Want{{Owner: userARN("analyst"), Severity: issues.SeverityHigh}}},
		{Name: "a sign-in 90 days and a minute before", View: console(90*aDay + time.Minute)},
	})
}

// The windows are counted from the report's generation time, not from the
// time the view is read: a report generated three days before the view
// judges a key last used 29 days before the report as in use (32 days
// before the view), and a key 364 days old at the report as not yet old
// (367 days at the view).
func TestIdentityWindowsCountFromTheReport(t *testing.T) {
	late := func(resources ...model.Resource) issues.ViewData {
		view := credentialView(resources...)
		view.AsOf = reportAt.Add(3 * aDay)
		return view
	}
	rulestest.Run(t, oldKeyInUse{}, []rulestest.Case{
		{Name: "used 29 days before the report", View: late(apiUser("svc", keyAt(1, true, 400*aDay, 29*aDay))),
			Want: []rulestest.Want{{Owner: userARN("svc"), Severity: issues.SeverityHigh}}},
		{Name: "364 days old at the report", View: late(apiUser("svc", keyAt(1, true, 364*aDay, aDay)))},
	})
	rulestest.Run(t, consoleWithoutMFA{}, []rulestest.Case{
		{Name: "signed in 89 days before the report", View: late(credentialRecord(userARN("analyst"), "analyst", "user",
			map[string]string{model.AttrPassword: "yes", model.AttrPasswordUsed: before(89 * aDay).Format(time.RFC3339)})),
			Want: []rulestest.Want{{Owner: userARN("analyst"), Severity: issues.SeverityHigh}}},
	})
	rulestest.Run(t, rootUse{}, []rulestest.Case{
		{Name: "a root sign-in 29 days before the report", View: late(credentialRecord(rootARN, "root", "root",
			map[string]string{model.AttrPasswordUsed: before(29 * aDay).Format(time.RFC3339)})),
			Want: []rulestest.Want{{Owner: rootARN, Severity: issues.SeverityMedium}}},
	})
}

// A rejected old-key issue stays rejected while a second old key of the
// user is used now and then: its last use moving across 30 days is a
// last-use change, not new material. The user's daily key keeps the
// issue open throughout.
func TestOldKeyIssueStaysRejectedWhileASecondKeyComesAndGoes(t *testing.T) {
	keys := func(second time.Duration) string {
		return model.EncodeAccessKeys([]model.AccessKey{keyAt(1, true, 500*aDay, aDay), keyAt(2, true, 700*aDay, second)})
	}
	view := credentialView(apiUser("svc-reporting"))
	view.Resources[0].Attributes[model.AttrAccessKeys] = keys(10 * aDay)
	rulestest.MaterialStability(t, oldKeyInUse{}, rulestest.Stability{
		View: view,
		Volatile: func(cycle int, data *issues.ViewData) {
			// The monthly job's key: 29 days, then 31 days since its use.
			data.Resources[0].Attributes[model.AttrAccessKeys] = keys(time.Duration(29+2*(cycle%2)) * aDay)
		},
		Material: func(data *issues.ViewData) {
			// Key 1 replaced by another old key.
			data.Resources[0].Attributes[model.AttrAccessKeys] = model.EncodeAccessKeys([]model.AccessKey{keyAt(1, true, 800*aDay, aDay)})
		},
	})
}

// A role trusting an unknown account through every principal form the
// collector keeps: an account (from a root ARN), a role or an assumed-role
// session in it. A trust whose use was read exactly 90 days before the
// view still counts as used.
func TestUnknownAccountTrustPrincipalForms(t *testing.T) {
	usedAt := func(name string, admin bool, ago time.Duration) model.Resource {
		record := use(name, admin, 0)
		record.Attributes[model.AttrLastUsed] = rulestest.Now.Add(-ago).Format(time.RFC3339)
		return record
	}
	rulestest.Run(t, unknownAccountTrust{}, []rulestest.Case{
		{Name: "an unknown account and its role are one account",
			View: trustView(role("deploy", nil, outsideAccount, "arn:aws:iam::"+outsideAccount+":role/deployer"), use("deploy", false, -1)),
			Want: []rulestest.Want{{Owner: outsideAccount, Severity: issues.SeverityLow, TitleHas: "trusts unknown account " + outsideAccount}}},
		{Name: "a labelled account beside an unknown one", View: trustView(role("mixed", nil, managementAccount, vendorAccount), use("mixed", true, 1)),
			Want: []rulestest.Want{{Owner: vendorAccount, Severity: issues.SeverityHigh, TitleHas: vendorAccount}}},
		{Name: "admin used exactly 90 days before", View: trustView(role("edge", nil, outsideAccount), usedAt("edge", true, 90*aDay)),
			Want: []rulestest.Want{{Owner: outsideAccount, Severity: issues.SeverityHigh}}},
		{Name: "admin used 90 days and a minute before", View: trustView(role("edge", nil, outsideAccount), usedAt("edge", true, 90*aDay+time.Minute)),
			Want: []rulestest.Want{{Owner: outsideAccount, Severity: issues.SeverityMedium}}},
	})
	findings := unknownAccountTrust{}.Evaluate(issues.NewView(trustView(role("deploy", nil, outsideAccount,
		"arn:aws:iam::"+outsideAccount+":role/deployer"), use("deploy", false, -1))))
	if len(findings) != 1 || findings[0].Material["account"] != outsideAccount || findings[0].Material["roles"] != roleARN("deploy") {
		t.Fatalf("one account named twice: %+v; want the account once in the material", findings)
	}
}
