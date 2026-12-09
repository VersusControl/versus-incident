package awsdeploy

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// quickstartPolicyFile is the IAM policy for the quickstart IAM user. The
// user signs in with an access key and reads one account directly, so this
// one document carries what the two roles grant: the versus-reader metadata
// reads and the versus-cost-reader cost reads, with the explicit denies of
// both.
const quickstartPolicyFile = "versus-quickstart-policy.json"

// inlineUserPolicyLimit is the IAM size limit for a policy put on a user with
// put-user-policy, counted without whitespace.
const inlineUserPolicyLimit = 2048

// quickstartLeftOut are reads the role templates grant that the quickstart
// policy leaves out because it is at the size limit. Each is optional where
// it is used: without the trail reads, the cost estimate shows the extra
// trail copies as not known; without the prefix list entries, a security
// group rule from a customer-managed prefix list stays "not fully proven"
// and says to add ec2:GetManagedPrefixListEntries; without the inline
// policy read, a role with inline policies and no other proof of admin
// has its admin verdict "not known", naming iam:GetRolePolicy; without the
// GuardDuty, Inspector and Access Analyzer reads, their finding checks
// read "not assessed" and name the actions to add; without the trail
// status and key reads, the trail and key checks read "not assessed" the
// same way.
var quickstartLeftOut = map[string]bool{
	"cloudtrail:DescribeTrails":        true,
	"cloudtrail:GetEventSelectors":     true,
	"ec2:GetManagedPrefixListEntries":  true,
	"iam:GetRolePolicy":                true,
	"access-analyzer:ListAnalyzers":    true,
	"access-analyzer:ListFindings":     true,
	"guardduty:GetFindings":            true,
	"guardduty:ListDetectors":          true,
	"guardduty:ListFindings":           true,
	"inspector2:BatchGetAccountStatus": true,
	"inspector2:ListFindings":          true,
	"cloudtrail:GetTrailStatus":        true,
	"kms:DescribeKey":                  true,
	"guardduty:GetDetector":            true,
	"iam:GetUserPolicy":                true,
}

// quickstartAPIGatewayDeny is the one statement the quickstart scopes to
// resources. Its allow grants apigateway:GET on every resource, because
// the four read paths do not fit the size limit; this deny keeps API keys
// and usage plan keys (whose values a GET can return) and stages (which
// hold stage variables) out of it. The policy's statements carry no Sid for the same reason.
var quickstartAPIGatewayDeny = []string{
	"arn:aws:apigateway:*::/*keys*",
	"arn:aws:apigateway:*::/*/*/stages*",
}

// quickstartScopedDeny reports the quickstart's API Gateway deny statement.
func quickstartScopedDeny(statement cliStatement) bool {
	return statement.Effect == "Deny" && slices.Equal(statement.Action, []string{"apigateway:GET"}) && sameSet(statement.Resource, quickstartAPIGatewayDeny)
}

// quickstartWildcards are the wildcards the quickstart policy writes to
// fit the size limit, each with exactly the template reads it stands for.
// s3:GetBucket* matches bucket configuration reads only; object and data
// reads are s3:GetObject*, which it can't match.
var quickstartWildcards = map[string][]string{
	"s3:GetBucket*": {"s3:GetBucketAcl", "s3:GetBucketLocation", "s3:GetBucketPolicy", "s3:GetBucketPolicyStatus",
		"s3:GetBucketPublicAccessBlock", "s3:GetBucketWebsite"},
	// iam:GetPolicy* is exactly iam:GetPolicy and iam:GetPolicyVersion in
	// AWS's Service Authorization Reference for IAM (read 2026-12-01).
	"iam:GetPolicy*": {"iam:GetPolicy", "iam:GetPolicyVersion"},
}

// iamGetPolicyActions is every IAM action iam:GetPolicy* grants, as AWS's
// Service Authorization Reference for IAM lists them
// (docs.aws.amazon.com/service-authorization/latest/reference/list_awsidentityandaccessmanagementiam.html,
// read 2026-12-01): both Reads of a managed policy and its versions.
var iamGetPolicyActions = []string{"iam:GetPolicy", "iam:GetPolicyVersion"}

// The quickstart's iam:GetPolicy* grants exactly the two policy reads the
// role-use collector makes.
func TestIAMGetPolicyWildcardContract(t *testing.T) {
	for _, action := range iamGetPolicyActions {
		if !wildcardMatches("iam:GetPolicy*", action) || !isReadAction(action) {
			t.Errorf("%s is not a policy read the wildcard matches", action)
		}
	}
	if !sameSet(quickstartWildcards["iam:GetPolicy*"], iamGetPolicyActions) {
		t.Errorf("the quickstart's iam:GetPolicy* stands for %v; AWS lists %v", quickstartWildcards["iam:GetPolicy*"], iamGetPolicyActions)
	}
}

// s3GetBucketActions is every IAM action s3:GetBucket* grants, as AWS's
// Service Authorization Reference for Amazon S3 lists them
// (docs.aws.amazon.com/service-authorization/latest/reference/list_amazons3.html,
// read 2026-11-30). Every one is a Read of a bucket's configuration; none
// reads an object. This list is the contract the quickstart's wildcard is
// held to: if AWS adds an action under the prefix, it is added here only
// after checking it reads configuration, not data.
var s3GetBucketActions = []string{
	"s3:GetBucketAbac", "s3:GetBucketAcl", "s3:GetBucketCORS", "s3:GetBucketLocation", "s3:GetBucketLogging",
	"s3:GetBucketMetadataTableConfiguration", "s3:GetBucketNotification", "s3:GetBucketObjectLockConfiguration",
	"s3:GetBucketOwnershipControls", "s3:GetBucketPolicy", "s3:GetBucketPolicyStatus", "s3:GetBucketPublicAccessBlock",
	"s3:GetBucketRequestPayment", "s3:GetBucketTagging", "s3:GetBucketVersioning", "s3:GetBucketWebsite",
}

// s3ObjectReads are the object and data reads of the same reference
// (every action named s3:GetObject*), which no quickstart wildcard may
// match.
var s3ObjectReads = []string{
	"s3:GetObject", "s3:GetObjectAcl", "s3:GetObjectAnnotation", "s3:GetObjectAttributes", "s3:GetObjectLegalHold",
	"s3:GetObjectRetention", "s3:GetObjectTagging", "s3:GetObjectTorrent", "s3:GetObjectVersion", "s3:GetObjectVersionAcl",
	"s3:GetObjectVersionAnnotation", "s3:GetObjectVersionAnnotationForReplication", "s3:GetObjectVersionAttributes",
	"s3:GetObjectVersionForReplication", "s3:GetObjectVersionTagging", "s3:GetObjectVersionTorrent",
}

// The reference list of s3:GetBucket* is the contract: it is sorted and
// complete as read, every action in it is a bucket configuration read the
// wildcard matches, and the wildcard matches no object read.
func TestS3GetBucketWildcardContract(t *testing.T) {
	if len(s3GetBucketActions) != 16 || !slices.IsSorted(s3GetBucketActions) {
		t.Fatalf("the checked-in s3:GetBucket* list has %d actions or is unsorted; AWS's reference listed 16 on 2026-11-30", len(s3GetBucketActions))
	}
	for _, action := range s3GetBucketActions {
		if !wildcardMatches("s3:GetBucket*", action) || strings.HasPrefix(action, "s3:GetObject") || !isReadAction(action) {
			t.Errorf("%s is not a bucket configuration read the wildcard matches", action)
		}
	}
	for _, read := range s3ObjectReads {
		if wildcardMatches("s3:GetBucket*", read) {
			t.Errorf("s3:GetBucket* matches the object read %s", read)
		}
	}
	for _, intended := range quickstartWildcards["s3:GetBucket*"] {
		if !slices.Contains(s3GetBucketActions, intended) {
			t.Errorf("the quickstart relies on %s, which AWS's s3:GetBucket* list does not hold", intended)
		}
	}
}

// wildcardMatches reports whether an IAM action pattern with a trailing *
// matches action, as IAM compares them: case-insensitively.
func wildcardMatches(pattern, action string) bool {
	prefix, ok := strings.CutSuffix(strings.ToLower(pattern), "*")
	return ok && strings.HasPrefix(strings.ToLower(action), prefix)
}

// expandQuickstartWildcards replaces each quickstart wildcard by the
// template reads it stands for, after checking it stands for exactly them
// among the templates' reads and matches none of the reads the templates
// deny (object bodies, secrets, parameters, decrypted data).
func expandQuickstartWildcards(t *testing.T, allow, templateAllow, deny map[string]bool) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for action := range allow {
		intended, wildcard := quickstartWildcards[action]
		if !wildcard {
			out[action] = true
			continue
		}
		matched := map[string]bool{}
		for read := range templateAllow {
			if wildcardMatches(action, read) {
				matched[read] = true
			}
		}
		if missing, extra := diffSets(toSet(intended), matched); len(missing)+len(extra) > 0 {
			t.Errorf("%s stands for %v; the templates' reads it matches differ: missing %v, extra %v", action, intended, missing, extra)
		}
		for denied := range deny {
			if wildcardMatches(action, denied) {
				t.Errorf("%s matches %s, which every role denies", action, denied)
			}
		}
		for _, data := range s3ObjectReads {
			if wildcardMatches(action, data) {
				t.Errorf("%s matches the object read %s", action, data)
			}
		}
		for _, read := range intended {
			out[read] = true
		}
	}
	return out
}

func readQuickstartPolicy(t *testing.T) (cliPolicyDocument, string) {
	t.Helper()

	body := readArtifact(t, quickstartPolicyFile)
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.DisallowUnknownFields()
	var policy cliPolicyDocument
	if err := decoder.Decode(&policy); err != nil {
		t.Fatalf("parse %s: %v", quickstartPolicyFile, err)
	}
	return policy, body
}

// The quickstart policy allows exactly the reads the two role templates
// allow unconditionally (versus-reader's metadata reads plus
// versus-cost-reader's cost reads) and denies exactly what they deny by
// name. The opt-in posture reads of versus-reader are not part of it, and
// the cost reader's deny-everything-else statement is left out because it
// would deny the metadata reads.
func TestQuickstartPolicyMatchesReaderTemplates(t *testing.T) {
	reader := parseRoleTemplate(t, readerArtifact)
	costReader := parseRoleTemplate(t, costReaderArtifact)
	wantAllow := map[string]bool{}
	wantDeny := map[string]bool{}
	for _, set := range []map[string]bool{reader.allow, costReader.allow} {
		for action := range set {
			if !quickstartLeftOut[action] {
				wantAllow[action] = true
			}
		}
	}
	for _, set := range []map[string]bool{reader.deny, costReader.deny} {
		for action := range set {
			wantDeny[action] = true
		}
	}

	policy, _ := readQuickstartPolicy(t)
	gotAllow := map[string]bool{}
	gotDeny := map[string]bool{}
	for _, statement := range policy.Statement {
		if quickstartScopedDeny(statement) {
			// Checked on its own in TestQuickstartPolicyDeniesAPIKeysAndStages.
			continue
		}
		for _, action := range statement.Action {
			switch statement.Effect {
			case "Allow":
				if gotAllow[action] {
					t.Errorf("%s allows %q twice", quickstartPolicyFile, action)
				}
				gotAllow[action] = true
			case "Deny":
				if gotDeny[action] {
					t.Errorf("%s denies %q twice", quickstartPolicyFile, action)
				}
				gotDeny[action] = true
			}
		}
	}
	templateAllow := map[string]bool{}
	for _, set := range []map[string]bool{reader.allow, costReader.allow} {
		for action := range set {
			templateAllow[action] = true
		}
	}
	gotAllow = expandQuickstartWildcards(t, gotAllow, templateAllow, wantDeny)
	if missing, extra := diffSets(wantAllow, gotAllow); len(missing)+len(extra) > 0 {
		t.Errorf("%s allow list differs from the templates: missing %v, extra %v", quickstartPolicyFile, missing, extra)
	}
	if missing, extra := diffSets(wantDeny, gotDeny); len(missing)+len(extra) > 0 {
		t.Errorf("%s deny list differs from the templates: missing %v, extra %v", quickstartPolicyFile, missing, extra)
	}
	for _, action := range []string{"s3:GetObject", "secretsmanager:GetSecretValue", "ssm:GetParameter*", "kms:Decrypt", "logs:GetLogEvents"} {
		if !gotDeny[action] {
			t.Errorf("%s does not deny %q", quickstartPolicyFile, action)
		}
	}
	for action := range reader.conditionalAll() {
		if gotAllow[action] && !costReader.allow[action] {
			t.Errorf("%s allows the opt-in read %q, which the quickstart does not use", quickstartPolicyFile, action)
		}
	}
}

// Every statement is a plain unconditional allow or deny over every
// resource, the allow list holds reads only, and the document fits the IAM
// size limit for a user's inline policy.
func TestQuickstartPolicyAllowsOnlyReads(t *testing.T) {
	policy, body := readQuickstartPolicy(t)
	if policy.Version != "2012-10-17" {
		t.Errorf("Version = %q, want 2012-10-17", policy.Version)
	}
	if len(policy.Statement) == 0 {
		t.Fatalf("%s has no statements", quickstartPolicyFile)
	}
	sids := map[string]bool{}
	for _, statement := range policy.Statement {
		if statement.Sid != "" && sids[statement.Sid] {
			t.Errorf("statement Sid %q is repeated", statement.Sid)
		}
		sids[statement.Sid] = true
		if statement.Effect != "Allow" && statement.Effect != "Deny" {
			t.Errorf("statement %q Effect = %q, want Allow or Deny", statement.Sid, statement.Effect)
		}
		if !everyResource(statement.Resource) && !quickstartScopedDeny(statement) {
			t.Errorf("statement %q Resource = %v, want *; only the API Gateway deny names resources", statement.Sid, statement.Resource)
		}
		if statement.Principal != nil || statement.Condition != nil {
			t.Errorf("statement %q sets a Principal or Condition; an identity policy needs neither", statement.Sid)
		}
		if len(statement.Action) == 0 {
			t.Errorf("statement %q names no action", statement.Sid)
		}
		if statement.Effect != "Allow" {
			continue
		}
		for _, action := range statement.Action {
			if !isReadAction(action) {
				t.Errorf("%s allows %q, which is not a read", quickstartPolicyFile, action)
			}
			if scopedReadResources[action] != nil && action != "apigateway:GET" {
				t.Errorf("%s allows %s on every resource; grant it only on %v", quickstartPolicyFile, action, scopedReadResources[action])
			}
		}
	}
	if size := len(strings.Join(strings.Fields(body), "")); size > inlineUserPolicyLimit {
		t.Errorf("%s is %d characters without whitespace; put-user-policy accepts at most %d", quickstartPolicyFile, size, inlineUserPolicyLimit)
	}
}

// The quickstart grants apigateway:GET on every resource, so it must deny
// the API key, usage plan key and stage paths in one statement: every form
// of those paths is denied, and the four paths the collectors read stay
// allowed.
func TestQuickstartPolicyDeniesAPIKeysAndStages(t *testing.T) {
	policy, _ := readQuickstartPolicy(t)
	allowed, denies := false, 0
	for _, statement := range policy.Statement {
		if statement.Effect == "Allow" && everyResource(statement.Resource) && slices.Contains(statement.Action, "apigateway:GET") {
			allowed = true
		}
		if quickstartScopedDeny(statement) {
			denies++
		}
	}
	if !allowed {
		t.Fatalf("%s no longer allows apigateway:GET; the deny is then not needed, update this test", quickstartPolicyFile)
	}
	if denies != 1 {
		t.Fatalf("%s has %d API Gateway deny statements on %v, want exactly 1", quickstartPolicyFile, denies, quickstartAPIGatewayDeny)
	}
	covered := func(path string) bool {
		for _, pattern := range quickstartAPIGatewayDeny {
			if arnMatch(pattern, "arn:aws:apigateway:eu-west-1::"+path) {
				return true
			}
		}
		return false
	}
	for _, path := range []string{"/apikeys", "/apikeys/k1", "/usageplans/u1/keys", "/usageplans/u1/keys/k1",
		"/restapis/a1/stages", "/restapis/a1/stages/prod", "/apis/a1/stages", "/apis/a1/stages/prod"} {
		if !covered(path) {
			t.Errorf("%s does not deny %s", quickstartPolicyFile, path)
		}
	}
	if len(apiGatewayReadPaths) != 4 {
		t.Fatalf("the collectors read %d API Gateway paths; check each against the deny", len(apiGatewayReadPaths))
	}
	for operation, path := range apiGatewayReadPaths {
		if path = strings.ReplaceAll(path, "{id}", "a1b2c3d4e5"); covered(path) {
			t.Errorf("%s denies %s, which %s reads", quickstartPolicyFile, path, operation)
		}
	}
}
