package collect

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// reportRow builds one credential report row in the given column order:
// every column N/A (false for the flags) unless cells sets it.
func reportRow(columns []string, cells map[string]string) string {
	out := make([]string, len(columns))
	for index, name := range columns {
		value, ok := cells[name]
		switch {
		case ok:
		case strings.HasSuffix(name, "_active") || strings.HasSuffix(name, "_enabled"):
			value = "false"
		default:
			value = "N/A"
		}
		out[index] = value
	}
	return strings.Join(out, ",")
}

// reportRoot is the root row as IAM writes it: password_enabled and
// password_next_rotation not_supported, the given cells over that.
func reportRoot(columns []string, cells map[string]string) string {
	all := map[string]string{"user": "<root_account>", "arn": "arn:aws:iam::111122223333:root",
		"user_creation_time": "2019-03-01T10:00:00+00:00", "password_enabled": "not_supported", "password_last_used": "no_information",
		"password_last_changed": "not_supported", "password_next_rotation": "not_supported", "mfa_active": "true"}
	for key, value := range cells {
		all[key] = value
	}
	return reportRow(columns, all)
}

func recordBySubject(records []model.Resource) map[string]model.Resource {
	out := map[string]model.Resource{}
	for _, record := range records {
		out[record.Attributes[model.AttrSubject]] = record
	}
	return out
}

// Real report cells: a time zone offset is read as the instant it names
// and kept in UTC; a user whose first key slot is empty keeps its second
// key in slot 2; a root key that was deactivated after recent use stays
// inactive with its last use; "N/A", "no_information" and "not_supported"
// are no time; a user with two keys of different ages keeps both.
func TestCredentialReportCellShapes(t *testing.T) {
	columns := fakeaws.CredentialReportColumns()
	user := "arn:aws:iam::111122223333:user/"
	content := strings.Join([]string{strings.Join(columns, ","),
		reportRoot(columns, map[string]string{"access_key_1_active": "false", "access_key_1_last_rotated": "2020-05-05T05:05:05+00:00",
			"access_key_1_last_used_date": "2026-11-24T08:00:00+00:00", "access_key_1_last_used_service": "s3"}),
		reportRow(columns, map[string]string{"user": "slot-two", "arn": user + "slot-two", "user_creation_time": "2021-01-01T00:00:00+00:00",
			"access_key_2_active": "true", "access_key_2_last_rotated": "2022-02-02T02:02:02+07:00", "access_key_2_last_used_date": "2026-11-20T23:30:00-05:00"}),
		reportRow(columns, map[string]string{"user": "two-ages", "arn": user + "two-ages", "user_creation_time": "2018-01-01T00:00:00Z",
			"password_enabled": "true", "password_last_used": "2026-11-01T12:00:00+05:30",
			"access_key_1_active": "true", "access_key_1_last_rotated": "2026-10-01T00:00:00Z", "access_key_1_last_used_date": "2026-11-24T00:00:00Z",
			"access_key_2_active": "true", "access_key_2_last_rotated": "2019-06-01T00:00:00Z", "access_key_2_last_used_date": "no_information"}),
	}, "\n")
	c := &call{unit: reportUnit, partition: "aws"}
	generated := time.Date(2026, 11, 25, 8, 0, 0, 0, time.UTC)
	records, ok := c.credentialRecords([]byte(content), generated, "")
	if !ok || len(records) != 3 {
		t.Fatalf("report read %v with %d records; want 3", ok, len(records))
	}
	bySubject := recordBySubject(records)

	root := bySubject["arn:aws:iam::111122223333:root"]
	rootKeys := model.DecodeAccessKeys(root.Attributes[model.AttrAccessKeys])
	if root.Attributes[model.AttrKind] != "root" || root.Attributes[model.AttrPasswordUsed] != "" || len(rootKeys) != 1 || rootKeys[0].Active ||
		!rootKeys[0].LastUsed.Equal(time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("root = %v, keys %+v; want one inactive key with its last use, no sign-in", root.Attributes, rootKeys)
	}
	if root.Attributes[model.AttrCheckedAt] != "2026-11-25T08:00:00Z" {
		t.Fatalf("root as of %q; want the report's generation time", root.Attributes[model.AttrCheckedAt])
	}

	slotTwo := model.DecodeAccessKeys(bySubject[user+"slot-two"].Attributes[model.AttrAccessKeys])
	if len(slotTwo) != 1 || slotTwo[0].Slot != 2 || !slotTwo[0].Active ||
		!slotTwo[0].Created.Equal(time.Date(2022, 2, 1, 19, 2, 2, 0, time.UTC)) || slotTwo[0].Created.Location() != time.UTC ||
		!slotTwo[0].LastUsed.Equal(time.Date(2026, 11, 21, 4, 30, 0, 0, time.UTC)) {
		t.Fatalf("slot-two keys = %+v; want slot 2, its offsets read as UTC instants", slotTwo)
	}

	twoAges := bySubject[user+"two-ages"]
	if got := twoAges.Attributes[model.AttrPasswordUsed]; got != "2026-11-01T06:30:00Z" {
		t.Fatalf("two-ages password used %q; want the +05:30 time in UTC", got)
	}
	keys := model.DecodeAccessKeys(twoAges.Attributes[model.AttrAccessKeys])
	if len(keys) != 2 || keys[0].Slot != 1 || keys[1].Slot != 2 || keys[0].LastUsed.IsZero() || !keys[1].LastUsed.IsZero() ||
		!keys[1].Created.Before(keys[0].Created) {
		t.Fatalf("two-ages keys = %+v; want a young used key 1 and an old never-used key 2", keys)
	}
}

// IAM may add columns or move them: the report is read by its header. CRLF
// line ends read the same.
func TestCredentialReportReadByHeader(t *testing.T) {
	columns := append([]string{"a_column_iam_added_later"}, fakeaws.CredentialReportColumns()...)
	for left, right := 0, len(columns)-1; left < right; left, right = left+1, right-1 {
		columns[left], columns[right] = columns[right], columns[left]
	}
	rows := []string{strings.Join(columns, ","), reportRoot(columns, nil),
		reportRow(columns, map[string]string{"user": "ops", "arn": "arn:aws:iam::111122223333:user/ops", "mfa_active": "true",
			"password_enabled": "true", "password_last_used": "2026-11-20T10:00:00+00:00"})}
	c := &call{unit: reportUnit, partition: "aws"}
	for name, separator := range map[string]string{"LF": "\n", "CRLF": "\r\n"} {
		records, ok := c.credentialRecords([]byte(strings.Join(rows, separator)+separator), time.Now(), "")
		if !ok || len(records) != 2 {
			t.Fatalf("%s: read %v with %d records; want 2", name, ok, len(records))
		}
		ops := recordBySubject(records)["arn:aws:iam::111122223333:user/ops"].Attributes
		if ops[model.AttrMFA] != "yes" || ops[model.AttrPassword] != "yes" || ops[model.AttrPasswordUsed] != "2026-11-20T10:00:00Z" {
			t.Fatalf("%s: ops = %v; want MFA, a password and its last use read by column name", name, ops)
		}
	}
}

// A 10,000-user report is read in full: one record per identity.
func TestCredentialReportTenThousandUsers(t *testing.T) {
	columns := fakeaws.CredentialReportColumns()
	rows := make([]string, 0, 10_002)
	rows = append(rows, strings.Join(columns, ","), reportRoot(columns, nil))
	for index := range 10_000 {
		name := "user-" + strconv.Itoa(index)
		rows = append(rows, reportRow(columns, map[string]string{"user": name, "arn": "arn:aws:iam::111122223333:user/" + name,
			"user_creation_time": "2020-01-01T00:00:00+00:00", "access_key_1_active": "true",
			"access_key_1_last_rotated": "2020-01-01T00:00:00+00:00", "access_key_1_last_used_date": "2026-11-24T00:00:00+00:00"}))
	}
	c := &call{unit: reportUnit, partition: "aws"}
	records, ok := c.credentialRecords([]byte(strings.Join(rows, "\n")), time.Now(), "")
	if !ok || len(records) != 10_001 {
		t.Fatalf("read %v with %d records; want 10,001", ok, len(records))
	}
	last := recordBySubject(records)["arn:aws:iam::111122223333:user/user-9999"]
	if keys := model.DecodeAccessKeys(last.Attributes[model.AttrAccessKeys]); len(keys) != 1 || !keys[0].Active {
		t.Fatalf("the last user's keys = %+v", keys)
	}
}

// The 4-hour cadence is judged on the report's own generation time: a
// report generated 3 h 59 min ago is not asked for again, one generated
// 4 h 1 min ago is, once.
func TestReportAskedForAtFourHoursOld(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, generating(true))
	h.fake.SetCredentialReport(fakeaws.CredentialReportNotPresent)
	syncReport(t, h)
	asked := h.fake.OperationCount("iam:GenerateCredentialReport")
	if asked != 1 {
		t.Fatalf("no report: IAM asked %d times; want 1", asked)
	}
	// The fake builds it a minute after the request.
	clock.Advance(time.Minute)
	generated := clock.Now()
	syncReport(t, h)
	if len(credentialRecordsOf(t, h)) != 2 {
		t.Fatal("the generated report was not read")
	}
	clock.Advance(3*time.Hour + 59*time.Minute)
	syncReport(t, h)
	if got := h.fake.OperationCount("iam:GenerateCredentialReport"); got != asked {
		t.Fatalf("report %s old: IAM asked %d times in all; want %d", clock.Now().Sub(generated), got, asked)
	}
	clock.Advance(2 * time.Minute)
	syncReport(t, h)
	if got := h.fake.OperationCount("iam:GenerateCredentialReport"); got != asked+1 {
		t.Fatalf("report %s old: IAM asked %d times in all; want %d", clock.Now().Sub(generated), got, asked+1)
	}
}

// How a trust document's principals reach the role's relations, and
// whether the role's use is read: an account root ARN is the account; a
// deleted principal's unique ID, a trust on the organization and a
// service principal are no other account; "*" narrowed by a wildcard
// organization stays anyone.
func TestTrustPrincipalForms(t *testing.T) {
	const owner = "111122223333"
	trust := func(principal, condition string) string {
		document := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":` + principal + `,"Action":"sts:AssumeRole"`
		if condition != "" {
			document += `,"Condition":` + condition
		}
		return document + `}]}`
	}
	for _, tc := range []struct {
		name     string
		document string
		targets  []string
		another  bool
	}{
		{"an account root ARN", trust(`{"AWS":"arn:aws:iam::555500007777:root"}`, ""), []string{"555500007777"}, true},
		{"a bare account ID", trust(`{"AWS":"555500007777"}`, ""), []string{"555500007777"}, true},
		{"a role in another account", trust(`{"AWS":["arn:aws:iam::555500007777:role/deployer"]}`, ""), []string{"arn:aws:iam::555500007777:role/deployer"}, true},
		{"an assumed-role session keeps the role, not the session",
			trust(`{"AWS":"arn:aws:sts::555500007777:assumed-role/deployer/jane@example.com"}`, ""), []string{"arn:aws:iam::555500007777:role/deployer"}, true},
		{"a deleted role's unique ID", trust(`{"AWS":"AROAEXAMPLEDELETED0001"}`, ""), []string{"AROAEXAMPLEDELETED0001"}, false},
		{"anyone in the organization", trust(`"*"`, `{"StringEquals":{"aws:PrincipalOrgID":"o-a1b2c3d4e5"}}`), []string{model.OrgTarget("o-a1b2c3d4e5")}, false},
		{"anyone in the organization, ForAnyValue list", trust(`{"AWS":"*"}`, `{"ForAnyValue:StringLike":{"aws:PrincipalOrgID":["o-a1b2c3d4e5"]}}`),
			[]string{model.OrgTarget("o-a1b2c3d4e5")}, false},
		{"an organization wildcard narrows nothing", trust(`"*"`, `{"StringLike":{"aws:PrincipalOrgID":"o-*"}}`), []string{model.AnyPrincipal}, true},
		{"anyone, no condition", trust(`"*"`, ""), []string{model.AnyPrincipal}, true},
		{"an AWS service", trust(`{"Service":"ec2.amazonaws.com"}`, ""), nil, false},
		{"the account itself", trust(`{"AWS":"arn:aws:iam::`+owner+`:root"}`, ""), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var targets []string
			for _, relation := range grantRelations(model.RelationTrusts, sourceTrust, reducePolicy(tc.document, owner, "", assumeActions)) {
				targets = append(targets, relation.Target)
			}
			if strings.Join(targets, " ") != strings.Join(tc.targets, " ") {
				t.Fatalf("trust targets %q; want %q", targets, tc.targets)
			}
			if got := trustsAnotherAccount(tc.document, owner); got != tc.another {
				t.Fatalf("trusts another account = %v; want %v", got, tc.another)
			}
		})
	}
}

// Subject forms beyond the main table: a single-character wildcard in the
// repository, a nested GitLab group, a Terraform workspace prefix, and a
// subject keyed on another provider than the statement trusts.
func TestCITrustSubjectEdges(t *testing.T) {
	const gh = "token.actions.githubusercontent.com"
	federated := func(host, condition string) string {
		return `{"Statement":[{"Effect":"Allow","Principal":{"Federated":"arn:aws:iam::111122223333:oidc-provider/` + host +
			`"},"Action":"sts:AssumeRoleWithWebIdentity","Condition":{` + condition + `}}]}`
	}
	for _, tc := range []struct {
		name, document, provider, pinning string
	}{
		{"one character wildcard in the repository name", federated(gh, `"StringLike":{"`+gh+`:sub":"repo:acme/ap?:ref:refs/heads/main"}`),
			ProviderGitHub, PinningWildcard},
		{"an exact subject under StringLike", federated(gh, `"StringLike":{"`+gh+`:sub":"repo:acme/app:environment:production"}`),
			ProviderGitHub, PinningPinned},
		{"every repository of an owner, owner spelled with a wildcard", federated(gh, `"StringLike":{"`+gh+`:sub":"repo:acme*/app:*"}`),
			ProviderGitHub, PinningWildcard},
		{"a GitLab subgroup's projects", federated("gitlab.com", `"StringLike":{"gitlab.com:sub":"project_path:platform/infra/*:ref_type:branch:ref:main"}`),
			ProviderGitLab, PinningWildcard},
		{"a GitLab project in a subgroup", federated("gitlab.com", `"StringLike":{"gitlab.com:sub":"project_path:platform/infra/deploy:ref_type:branch:ref:*"}`),
			ProviderGitLab, PinningPinned},
		{"a Terraform workspace prefix", federated("app.terraform.io",
			`"StringLike":{"app.terraform.io:sub":"organization:acme:project:Default:workspace:prod-*:run_phase:apply"}`), ProviderTerraform, PinningWildcard},
		{"a subject keyed on another provider pins nothing", federated(gh, `"StringEquals":{"gitlab.com:sub":"project_path:platform/deploy:ref_type:branch:ref:main"}`),
			ProviderGitHub, PinningNoSubject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ciTrustOf(tc.document)
			if !ok || got.Provider != tc.provider || got.Pinning != tc.pinning {
				t.Fatalf("ciTrustOf = %+v, %v; want %s %s", got, ok, tc.provider, tc.pinning)
			}
		})
	}
}

// A detached volume's creator from its tag keys: a cluster that owns it
// before one that shares it, the EBS CSI driver's tag with no cluster
// named, and nothing for any other tag.
func TestVolumeCreatorTags(t *testing.T) {
	for _, tc := range []struct {
		name string
		tags map[string]string
		want string
	}{
		{"a Kubernetes cluster tag", map[string]string{"kubernetes.io/cluster/prod-eks": "owned", "kubernetes.io/created-for/pvc/name": "data-0"}, "cluster:prod-eks"},
		{"the owning cluster before a sharing one", map[string]string{"kubernetes.io/cluster/a-shared": "shared", "kubernetes.io/cluster/z-owner": "owned"}, "cluster:z-owner"},
		{"the EBS CSI driver's tag alone", map[string]string{"ebs.csi.aws.com/cluster": "true", "CSIVolumeName": "pvc-1234"}, "kubernetes"},
		{"the CSI tag beside a cluster tag names the cluster", map[string]string{"ebs.csi.aws.com/cluster": "true", "kubernetes.io/cluster/prod-eks": "owned"}, "cluster:prod-eks"},
		{"no tags", map[string]string{}, ""},
		{"other tags only", map[string]string{"Name": "scratch", "team": "data"}, ""},
	} {
		if got := volumeCreator(tc.tags); got != tc.want {
			t.Errorf("%s: creator %q; want %q", tc.name, got, tc.want)
		}
	}
}
