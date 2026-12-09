package collect

import (
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// A trust open to every principal but narrowed by an organization
// condition is one organization link, whichever organization key or case
// the condition uses; with no narrowing it is anyone.
func TestTrustNarrowedByOrganizationCondition(t *testing.T) {
	trust := func(condition string) string {
		statement := `{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"sts:AssumeRole"`
		if condition != "" {
			statement += `,"Condition":` + condition
		}
		return url.QueryEscape(`{"Version":"2012-10-17","Statement":[` + statement + `}]}`)
	}
	org := model.OrgTarget("o-a1b2c3d4e5")
	for name, tc := range map[string]struct {
		condition string
		want      string
	}{
		"organization ID":          {`{"StringEquals":{"aws:PrincipalOrgID":"o-a1b2c3d4e5"}}`, org},
		"organization ID any case": {`{"StringEquals":{"AWS:principalorgid":["o-a1b2c3d4e5"]}}`, org},
		"organization path":        {`{"ForAnyValue:StringLike":{"aws:PrincipalOrgPaths":["o-a1b2c3d4e5/r-ab12/ou-ab12-11111111/*"]}}`, org},
		"principal account":        {`{"StringEquals":{"aws:PrincipalAccount":"123400000004"}}`, "123400000004"},
		"not narrowing":            {`{"StringEquals":{"aws:SourceAccount":"123400000004"}}`, model.AnyPrincipal},
		"no condition":             {"", model.AnyPrincipal},
	} {
		t.Run(name, func(t *testing.T) {
			grants := reducePolicy(trust(tc.condition), policyOwner, "", assumeActions)
			if len(grants) != 1 || grants[0].principal != tc.want {
				t.Fatalf("grants = %+v, want principal %q", grants, tc.want)
			}
			relations := grantRelations(model.RelationTrusts, sourceTrust, grants)
			want := model.Relation{Type: model.RelationTrusts, Target: tc.want, Kind: model.RelationKindMayAccess, Source: sourceTrust}
			if !reflect.DeepEqual(relations, []model.Relation{want}) {
				t.Fatalf("relations = %+v", relations)
			}
		})
	}
}

// IAM unique IDs of deleted users, roles and policies stay as the ID in a
// resource policy; an ID-like string that is not one is dropped.
func TestResourcePolicyKeepsUnknownPrincipalIDs(t *testing.T) {
	document := `{"Statement":[{"Effect":"Allow","Principal":{"AWS":["AIDAJQABLZS4A3QDU576Q","AROAEXAMPLEDELETED003","AIDAshort"]},` +
		`"Action":"s3:GetObject","Resource":"arn:aws:s3:::exports/*"}]}`
	got := reducePolicy(document, policyOwner, "exports", nil)
	want := []policyGrant{{principal: "AIDAJQABLZS4A3QDU576Q", access: model.AccessRead}, {principal: "AROAEXAMPLEDELETED003", access: model.AccessRead}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("grants = %+v, want %+v", got, want)
	}
}

// What is kept of a policy is the principal, the access class and the
// resource pattern. Statement IDs, actions, condition keys and values,
// ExternalIds and denied principals never reach a relation.
func TestReducedPolicyCarriesNoDocumentText(t *testing.T) {
	documents := map[string]struct {
		document, subject string
		keep              func([]string) bool
		kind              model.RelationType
	}{
		"bucket": {
			document: `{"Version":"2012-10-17","Id":"marker-policy-id","Statement":[{"Sid":"marker-sid-bucket","Effect":"Allow",` +
				`"Principal":{"AWS":"arn:aws:iam::123400000004:role/etl"},"Action":["s3:GetObject"],"Resource":"arn:aws:s3:::exports/prod-*",` +
				`"Condition":{"StringEquals":{"aws:SourceVpce":"vpce-marker0001","s3:ExistingObjectTag/marker-tag":"marker-tag-value"}}},` +
				`{"Sid":"marker-sid-deny","Effect":"Deny","NotPrincipal":{"AWS":"arn:aws:iam::123400000099:role/marker-denied"},"Action":"s3:*","Resource":"*"}]}`,
			subject: "exports", kind: model.RelationMayAccess,
		},
		"key": {
			document: `{"Statement":[{"Sid":"marker-sid-key","Effect":"Allow","Principal":{"AWS":"*"},"Action":["kms:Decrypt"],"Resource":"*",` +
				`"Condition":{"StringEquals":{"kms:CallerAccount":"123400000004","kms:ViaService":"marker-service.eu-south-2.amazonaws.com",` +
				`"kms:EncryptionContext:marker-context":"marker-context-value"}}}]}`,
			subject: "key/0d0d", kind: model.RelationMayAccess,
		},
		"trust": {
			document: url.QueryEscape(`{"Statement":[{"Sid":"marker-sid-trust","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::555500006666:root"},` +
				`"Action":"sts:AssumeRole","Condition":{"StringEquals":{"sts:ExternalId":"marker-external-id-value"}}}]}`),
			keep: assumeActions, kind: model.RelationTrusts,
		},
	}
	for name, tc := range documents {
		t.Run(name, func(t *testing.T) {
			relations := grantRelations(tc.kind, sourceBucket, reducePolicy(tc.document, policyOwner, tc.subject, tc.keep))
			if len(relations) != 1 {
				t.Fatalf("relations = %+v", relations)
			}
			stored := model.Sanitize(model.Resource{ARN: "arn:aws:s3:::exports#policy", Relations: relations,
				Attributes: map[string]string{model.AttrSubject: "arn:aws:s3:::exports", "policy": tc.document}})
			data, err := json.Marshal(stored)
			if err != nil {
				t.Fatal(err)
			}
			for _, leaked := range []string{"marker", "Statement", "Condition", "Sid", "kms:", "s3:GetObject", "sts:", "vpce-", "%7B"} {
				if strings.Contains(string(data), leaked) {
					t.Errorf("stored policy entry carries %q: %s", leaked, data)
				}
			}
		})
	}
}

// The unit report of a sync that read trust, key, bucket and repository
// policies carries no policy text or ExternalId either.
func TestEstateSyncReportCarriesNoPolicyText(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioEstateHubSpoke)
	for _, account := range []string{"123400000003", "123400000004"} {
		report := mustSync(t, h, Target{AccountID: account, Regions: []string{"eu-south-2"}, Credentials: testCredentials(account)})
		data, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data) + fmt.Sprintf("%+v", report)
		for _, leaked := range []string{fakeaws.EstateExternalIDValue, "Statement", "sts:ExternalId", "aws:SourceArn", "kms:ViaService",
			"Principal", "%22Statement"} {
			if strings.Contains(text, leaked) {
				t.Errorf("%s report carries %q", account, leaked)
			}
		}
	}
}

// A read of a policy, an ACL or the grants is a read of metadata, not a
// change; a wildcard that covers policy or ACL changes is admin.
func TestAccessClassReadsOfPoliciesAndWildcardWrites(t *testing.T) {
	for _, tc := range []struct {
		actions []string
		want    string
	}{
		{[]string{"s3:GetBucketPolicy"}, model.AccessRead},
		{[]string{"s3:GetBucketAcl", "s3:GetObjectAcl"}, model.AccessRead},
		{[]string{"kms:GetKeyPolicy", "kms:ListGrants"}, model.AccessRead},
		{[]string{"ecr:GetRepositoryPolicy"}, model.AccessRead},
		{[]string{"s3:Put*"}, model.AccessAdmin},
		{[]string{"ecr:Set*"}, model.AccessAdmin},
		{[]string{"s3:PutObject*"}, model.AccessAdmin},
		{[]string{"s3:PutBucket*"}, model.AccessAdmin},
		{[]string{"kms:PutKey*"}, model.AccessAdmin},
		{[]string{"ecr:SetRepository*"}, model.AccessAdmin},
		{[]string{"kms:CreateG*"}, model.AccessAdmin},
	} {
		if got := accessClass(tc.actions, nil); got != tc.want {
			t.Errorf("%v = %q, want %q", tc.actions, got, tc.want)
		}
	}
}

// A trust open to every principal but pinned by aws:PrincipalArn or
// aws:PrincipalAccount lets in only the accounts those values name: the
// role's own account is no trust at all (the self-assume statement EKS
// service account roles carry), another account is that account, and a
// wildcard over the account part stays any account. A principal condition
// in a form not judged here keeps the open trust, marked as conditional.
func TestTrustPinnedByPrincipalCondition(t *testing.T) {
	const self = "arn:aws:iam::" + policyOwner + ":role/karpenter-controller"
	const other = "arn:aws:iam::123400000009:role/deployer"
	trust := func(condition string) string {
		return `{"Version":"2012-10-17","Statement":[{"Sid":"ExplicitSelfRoleAssumption","Effect":"Allow","Principal":{"AWS":"*"},` +
			`"Action":"sts:AssumeRole","Condition":` + condition + `},{"Effect":"Allow","Principal":{"Federated":"arn:aws:iam::` + policyOwner +
			`:oidc-provider/oidc.eks.ap-southeast-1.amazonaws.com/id/EXAMPLE"},"Action":"sts:AssumeRoleWithWebIdentity","Condition":` +
			`{"StringEquals":{"oidc.eks.ap-southeast-1.amazonaws.com/id/EXAMPLE:sub":"system:serviceaccount:kube-system:karpenter"}}}]}`
	}
	conditional := model.Relation{Type: model.RelationTrusts, Target: model.AnyPrincipal, Kind: model.RelationKindMayAccess, Source: sourceTrust,
		Access: model.AccessConditional}
	open := model.Relation{Type: model.RelationTrusts, Target: model.AnyPrincipal, Kind: model.RelationKindMayAccess, Source: sourceTrust}
	account := func(id string) model.Relation {
		return model.Relation{Type: model.RelationTrusts, Target: id, Kind: model.RelationKindMayAccess, Source: sourceTrust}
	}
	for name, tc := range map[string]struct {
		condition string
		want      []model.Relation
		another   bool
	}{
		"the role itself, ArnLike":         {`{"ArnLike":{"aws:PrincipalArn":"` + self + `"}}`, nil, false},
		"the role itself, ArnEquals array": {`{"ArnEquals":{"aws:PrincipalArn":["` + self + `"]}}`, nil, false},
		"own account by StringEquals":      {`{"StringEquals":{"aws:PrincipalArn":"arn:aws:iam::` + policyOwner + `:role/*"}}`, nil, false},
		"another account's role":           {`{"ArnLike":{"aws:PrincipalArn":"` + other + `"}}`, []model.Relation{account("123400000009")}, true},
		"account only":                     {`{"StringEquals":{"aws:PrincipalAccount":"123400000009"}}`, []model.Relation{account("123400000009")}, true},
		"own and another account":          {`{"ArnLike":{"aws:PrincipalArn":["` + self + `","` + other + `"]}}`, []model.Relation{account("123400000009")}, true},
		"wildcard account part":            {`{"ArnLike":{"aws:PrincipalArn":"arn:aws:iam::*:role/karpenter-controller"}}`, []model.Relation{open}, true},
		"exact and wildcard account":       {`{"ArnLike":{"aws:PrincipalArn":["` + self + `","arn:aws:iam::*:role/x"]}}`, []model.Relation{open}, true},
		"negated, not judged":              {`{"ArnNotEquals":{"aws:PrincipalArn":"` + self + `"}}`, []model.Relation{conditional}, true},
		"for all values, not judged":       {`{"ForAllValues:ArnLike":{"aws:PrincipalArn":["` + self + `"]}}`, []model.Relation{conditional}, true},
		"if exists, not judged":            {`{"StringEqualsIfExists":{"aws:PrincipalAccount":"123400000009"}}`, []model.Relation{conditional}, true},
		"null test narrows nothing":        {`{"Null":{"aws:PrincipalArn":"false"}}`, []model.Relation{open}, true},
		"bool test narrows nothing":        {`{"Bool":{"aws:PrincipalIsAWSService":"false","aws:PrincipalArn":"true"}}`, []model.Relation{open}, true},
	} {
		t.Run(name, func(t *testing.T) {
			document := trust(tc.condition)
			var got []model.Relation
			for _, relation := range grantRelations(model.RelationTrusts, sourceTrust, reducePolicy(document, policyOwner, "", assumeActions)) {
				if relation.Target != "arn:aws:iam::"+policyOwner+":oidc-provider/oidc.eks.ap-southeast-1.amazonaws.com/id/EXAMPLE" {
					got = append(got, relation)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("trust relations = %+v, want %+v", got, tc.want)
			}
			if trustsAnotherAccount(document, policyOwner) != tc.another {
				t.Fatalf("trusts another account = %v, want %v", !tc.another, tc.another)
			}
		})
	}
}
