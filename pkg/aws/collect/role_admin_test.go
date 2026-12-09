package collect

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/iam"

	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// rolePolicies answers IAM's policy reads for one role in code: the
// policies attached to it, each customer managed policy's default
// document, its inline policies, and which operations IAM refuses.
type rolePolicies struct {
	attached map[string]string // policy ARN -> document ("" for an AWS managed one)
	inline   map[string]string // policy name -> document
	refuse   map[string]bool   // operation -> refused
	calls    map[string]int
	version  string // the customer policies' default version; v3 when empty
}

func (fake *rolePolicies) defaultVersion() string {
	if fake.version == "" {
		return "v3"
	}
	return fake.version
}

func (fake *rolePolicies) Do(request *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(request.Body)
	request.Body = io.NopCloser(bytes.NewReader(body))
	form, _ := url.ParseQuery(string(body))
	action := form.Get("Action")
	fake.calls[action]++
	reply := func(status int, xml string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Content-Type": {"text/xml"}}, ContentLength: int64(len(xml)),
			Body: io.NopCloser(strings.NewReader(xml)), Request: request}, nil
	}
	result := func(inner string) (*http.Response, error) {
		return reply(http.StatusOK, "<"+action+"Response><"+action+"Result>"+inner+"</"+action+"Result><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></"+action+"Response>")
	}
	if fake.refuse[action] {
		return reply(http.StatusForbidden, `<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>not authorized</Message></Error><RequestId>r</RequestId></ErrorResponse>`)
	}
	switch action {
	case "ListAttachedRolePolicies":
		members := ""
		for arn := range fake.attached {
			members += "<member><PolicyName>" + arn[strings.LastIndex(arn, "/")+1:] + "</PolicyName><PolicyArn>" + arn + "</PolicyArn></member>"
		}
		return result("<AttachedPolicies>" + members + "</AttachedPolicies><IsTruncated>false</IsTruncated>")
	case "GetPolicy":
		return result("<Policy><Arn>" + form.Get("PolicyArn") + "</Arn><PolicyName>deploy-all</PolicyName><DefaultVersionId>" + fake.defaultVersion() + "</DefaultVersionId></Policy>")
	case "GetPolicyVersion":
		if form.Get("VersionId") != fake.defaultVersion() {
			return reply(http.StatusNotFound, `<ErrorResponse><Error><Type>Sender</Type><Code>NoSuchEntity</Code></Error><RequestId>r</RequestId></ErrorResponse>`)
		}
		return result("<PolicyVersion><Document>" + url.QueryEscape(fake.attached[form.Get("PolicyArn")]) + "</Document><VersionId>v3</VersionId><IsDefaultVersion>true</IsDefaultVersion></PolicyVersion>")
	case "ListRolePolicies":
		names := ""
		for name := range fake.inline {
			names += "<member>" + name + "</member>"
		}
		return result("<PolicyNames>" + names + "</PolicyNames><IsTruncated>false</IsTruncated>")
	case "GetRolePolicy":
		return result("<RoleName>deploy</RoleName><PolicyName>" + form.Get("PolicyName") + "</PolicyName><PolicyDocument>" +
			url.QueryEscape(fake.inline[form.Get("PolicyName")]) + "</PolicyDocument>")
	}
	return reply(http.StatusBadRequest, `<ErrorResponse><Error><Code>InvalidAction</Code></Error></ErrorResponse>`)
}

// A role is an administrator when AdministratorAccess is attached, or when
// a customer managed policy's default version or an inline policy allows
// every action on every resource. When a policy read is refused and no
// policy that was read proves it, the verdict is unknown with the refused
// call named, never "no".
func TestRoleAdminIsJudgedFromCustomerAndInlinePolicies(t *testing.T) {
	const everything = `{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"*","Resource":"*"}}`
	const everythingListed = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["*:*"],"Resource":["*"]}]}`
	const narrow = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*"},{"Effect":"Allow","Action":"*","Resource":"arn:aws:s3:::logs/*"}]}`
	customer := "arn:aws:iam::" + productionAccount + ":policy/deploy-all"
	cases := []struct {
		name     string
		fake     rolePolicies
		want     string
		unread   string
		denied   int
		noInline bool
	}{
		{name: "AdministratorAccess attached", fake: rolePolicies{attached: map[string]string{adminPolicy: ""}}, want: "yes", noInline: true},
		{name: "a customer policy allows everything", fake: rolePolicies{attached: map[string]string{customer: everything}}, want: "yes", noInline: true},
		{name: "an inline policy allows everything", fake: rolePolicies{attached: map[string]string{"arn:aws:iam::aws:policy/ReadOnlyAccess": ""},
			inline: map[string]string{"break-glass": everythingListed}}, want: "yes"},
		{name: "every policy read, none allows everything", fake: rolePolicies{attached: map[string]string{customer: narrow},
			inline: map[string]string{"logs": narrow}}, want: "no"},
		{name: "an inline read refused", fake: rolePolicies{attached: map[string]string{customer: narrow}, inline: map[string]string{"logs": everything},
			refuse: map[string]bool{"GetRolePolicy": true}}, want: "", unread: "GetRolePolicy", denied: 1},
		{name: "a customer policy refused but an inline one proves it", fake: rolePolicies{attached: map[string]string{customer: narrow},
			inline: map[string]string{"break-glass": everything}, refuse: map[string]bool{"GetPolicyVersion": true}}, want: "yes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := tc.fake
			fake.calls = map[string]int{}
			unit := model.Unit{Account: productionAccount, Region: model.GlobalRegion, Service: serviceRoleUse}
			c := &call{env: env{account: productionAccount, region: "us-east-1", credentials: testCredentials(productionAccount),
				httpClient: &fake, limiter: limit.NewManager(1000), sleep: noSleep},
				unit: unit, partition: "aws", endpointRegion: "us-east-1", now: time.Now()}
			api, err := iamClient(c)
			if err != nil {
				t.Fatal(err)
			}
			judged, failures, err := c.roleAdmin(context.Background(), api, "deploy", model.Resource{}, false, c.policyVerdicts(nil))
			if err != nil {
				t.Fatal(err)
			}
			admin := judged.admin
			var unread []string
			denied := 0
			for _, failure := range failures {
				unread = append(unread, failure.operation)
				if errorCode(failure.err) == CodeDenied {
					denied++
				}
			}
			if admin != tc.want || strings.Join(unread, ",") != tc.unread {
				t.Fatalf("admin = %q, unread %v; want %q, unread %q", admin, unread, tc.want, tc.unread)
			}
			if denied != tc.denied {
				t.Fatalf("denied reads = %+v, want %d", failures, tc.denied)
			}
			if tc.noInline && fake.calls["ListRolePolicies"] != 0 {
				t.Fatalf("inline policies read after an attached policy proved the role an administrator")
			}
		})
	}
}

// roleAdminCall is a role-use call over fake, at now.
func roleAdminCall(t *testing.T, fake *rolePolicies, now time.Time) (*call, *iam.Client) {
	t.Helper()
	unit := model.Unit{Account: productionAccount, Region: model.GlobalRegion, Service: serviceRoleUse}
	c := &call{env: env{account: productionAccount, region: "us-east-1", credentials: testCredentials(productionAccount),
		httpClient: fake, limiter: limit.NewManager(1000), sleep: noSleep},
		unit: unit, partition: "aws", endpointRegion: "us-east-1", now: now}
	api, err := iamClient(c)
	if err != nil {
		t.Fatal(err)
	}
	return c, api
}

// A customer managed policy many roles share is judged once: GetPolicy
// once per run for its default version, its document once across runs,
// and again only when the default version changes. Only the verdict and
// the version are stored. A role's inline policies are read again only
// when their names change or a stored change touched the role.
func TestSharedPolicyVerdictIsReadOncePerVersion(t *testing.T) {
	const narrow = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}`
	shared := "arn:aws:iam::" + productionAccount + ":policy/deploy-all"
	fake := &rolePolicies{attached: map[string]string{shared: narrow}, inline: map[string]string{"logs": narrow}, calls: map[string]int{}}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	stored := map[string]model.Resource{}
	priors := map[string]model.Resource{}
	run := func(touched bool) {
		t.Helper()
		c, api := roleAdminCall(t, fake, at)
		verdicts := c.policyVerdicts(stored)
		for _, role := range []string{"deploy-a", "deploy-b", "deploy-c", "deploy-d", "deploy-e"} {
			judged, failures, err := c.roleAdmin(context.Background(), api, role, priors[role], touched, verdicts)
			if err != nil || len(failures) != 0 || judged.admin != "no" || judged.inlineAdmin != "no" || judged.inlineNames == "" {
				t.Fatalf("%s = %+v, %+v, %v; want a full no", role, judged, failures, err)
			}
			priors[role] = model.Resource{Attributes: map[string]string{model.AttrInlinePolicies: judged.inlineNames, model.AttrInlineAdmin: judged.inlineAdmin}}
		}
		next := map[string]model.Resource{}
		for _, record := range verdicts.records(c, stored) {
			for key := range record.Attributes {
				if !model.AllowedAttribute(key) {
					t.Fatalf("verdict record keeps %s", key)
				}
			}
			if record.Attributes[model.AttrAdmin] != "no" || record.Attributes[model.AttrPolicyVersion] != fake.defaultVersion() {
				t.Fatalf("verdict record = %+v", record)
			}
			next[record.ARN] = record
		}
		stored = next
		at = at.Add(24 * time.Hour)
	}
	expect := func(when string, getPolicy, getVersion, getInline int) {
		t.Helper()
		if fake.calls["GetPolicy"] != getPolicy || fake.calls["GetPolicyVersion"] != getVersion || fake.calls["GetRolePolicy"] != getInline {
			t.Fatalf("%s: GetPolicy %d, GetPolicyVersion %d, GetRolePolicy %d; want %d, %d, %d", when, fake.calls["GetPolicy"],
				fake.calls["GetPolicyVersion"], fake.calls["GetRolePolicy"], getPolicy, getVersion, getInline)
		}
	}
	run(false)
	expect("first run of five roles", 1, 1, 5)
	run(false)
	expect("second run", 2, 1, 5)
	fake.version = "v4"
	run(false)
	expect("run after a new default version", 3, 2, 5)
	run(true)
	expect("run after a change touched the roles", 4, 2, 10)
	fake.inline["deploy-extra"] = narrow
	run(false)
	expect("run after an inline policy was added", 5, 2, 20)
}

// roleList answers ListRoles with roles another account may assume and
// GetRole with a last use, and every policy read through policies.
type roleList struct {
	roles    []string
	policies *rolePolicies
}

func (fake *roleList) Do(request *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(request.Body)
	request.Body = io.NopCloser(bytes.NewReader(body))
	form, _ := url.ParseQuery(string(body))
	action := form.Get("Action")
	result := func(inner string) (*http.Response, error) {
		xml := "<" + action + "Response><" + action + "Result>" + inner + "</" + action + "Result><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></" + action + "Response>"
		return &http.Response{StatusCode: http.StatusOK, Status: "OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Content-Type": {"text/xml"}}, ContentLength: int64(len(xml)), Body: io.NopCloser(strings.NewReader(xml)), Request: request}, nil
	}
	const trust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::999999999999:root"},"Action":"sts:AssumeRole"}]}`
	role := func(name string) string {
		return "<RoleName>" + name + "</RoleName><Path>/</Path><RoleId>AROA" + strings.ToUpper(name) + "</RoleId><Arn>" + roleARNFor(name) +
			"</Arn><CreateDate>2026-01-01T00:00:00Z</CreateDate><AssumeRolePolicyDocument>" + url.QueryEscape(trust) + "</AssumeRolePolicyDocument>"
	}
	switch action {
	case "ListRoles":
		members := ""
		for _, name := range fake.roles {
			members += "<member>" + role(name) + "</member>"
		}
		return result("<Roles>" + members + "</Roles><IsTruncated>false</IsTruncated>")
	case "GetRole":
		return result("<Role>" + role(form.Get("RoleName")) + "<RoleLastUsed><LastUsedDate>2026-11-20T00:00:00Z</LastUsedDate></RoleLastUsed></Role>")
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	return fake.policies.Do(request)
}

func roleARNFor(name string) string { return "arn:aws:iam::" + productionAccount + ":role/" + name }

// A role a change touched that a run left unread is judged afresh on the
// next run, even though no new change names it: its inline policy was
// rewritten under the same name, so neither its stored verdict nor its
// cached inline verdict may stand.
func TestTouchedRoleLeftUnreadIsJudgedAfreshNextRun(t *testing.T) {
	const everything = `{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"*","Resource":"*"}}`
	names := []string{"analytics", "billing", "deploy"}
	fake := &roleList{roles: names, policies: &rolePolicies{inline: map[string]string{"logs": everything}, calls: map[string]int{}}}
	unit := model.Unit{Account: productionAccount, Region: model.GlobalRegion, Service: serviceRoleUse}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// Every role was judged before its inline policy was rewritten.
	stored := map[string]model.Resource{}
	for _, name := range names {
		record := model.Resource{ARN: roleARNFor(name) + "#use", Type: model.SettingType, Name: name, Attributes: map[string]string{
			model.AttrSubject: roleARNFor(name), model.AttrCheckedAt: start.Format(time.RFC3339), model.AttrLastUsed: "2026-11-20T00:00:00Z",
			model.AttrAdmin: "no", model.AttrInlinePolicies: inlineNamesDigest([]string{"logs"}), model.AttrInlineAdmin: "no"}}
		stored[record.ARN] = record
	}
	rewrite := model.Change{EventName: "PutRolePolicy", Time: start.Add(time.Hour), Resources: []string{roleARNFor("deploy")}}
	rotations := map[string]rotation{windowPrefix + serviceRoleUse: {since: start}}
	run := func(now time.Time, budget int) result {
		t.Helper()
		c := &call{env: env{account: productionAccount, region: "us-east-1", credentials: testCredentials(productionAccount),
			httpClient: fake, limiter: limit.NewManager(1000), sleep: noSleep, meter: newMeter(budget, rotations)},
			unit: unit, partition: "aws", endpointRegion: "us-east-1", now: now}
		c.inventory = func(context.Context, snapshot.Query) (snapshot.ResourcesResult, error) {
			out := snapshot.ResourcesResult{Units: []snapshot.UnitStatus{{Unit: unit, Sync: model.SyncState{LastGoodAt: start}}}}
			for _, record := range stored {
				out.Resources = append(out.Resources, record)
			}
			return out, nil
		}
		c.changes = func(context.Context, snapshot.Query, time.Time, time.Time) (snapshot.ChangesResult, error) {
			return snapshot.ChangesResult{Changes: []model.Change{rewrite}, Complete: true}, nil
		}
		out, err := collectRoleUse(context.Background(), c)
		if err != nil {
			t.Fatal(err)
		}
		rotations = c.env.meter.nextRotations()
		for _, record := range out.resources {
			stored[record.ARN] = record
		}
		return out
	}
	// The run that matches the change has budget only for the role list.
	run(start.Add(3*time.Hour), 1)
	if got := stored[roleARNFor("deploy")+"#use"].Attributes[model.AttrAdmin]; got != "no" {
		t.Fatalf("after a run that read no role, deploy's admin = %q; want the stored no", got)
	}
	// The next run matches no new change but reads the carried role.
	run(start.Add(4*time.Hour), 120)
	if got := stored[roleARNFor("deploy")+"#use"].Attributes[model.AttrAdmin]; got != "yes" {
		t.Fatalf("deploy's admin after its rewritten inline policy was read = %q; want yes", got)
	}
	if got := stored[roleARNFor("analytics")+"#use"].Attributes[model.AttrAdmin]; got != "no" {
		t.Fatalf("an untouched role's cached inline verdict = %q; want the cached no", got)
	}
}
