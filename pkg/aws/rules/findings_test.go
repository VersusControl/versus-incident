package rules

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules/rulestest"
)

// ---- imported findings built in code ----

// importedFinding is one finding record as a findings unit stores it.
func importedFinding(service, id, findingType, subject string, attributes map[string]string) model.Resource {
	all := map[string]string{model.AttrKind: findingKindFinding, model.AttrFindingType: findingType, model.AttrFindingID: id,
		model.AttrFirstSeen: rulestest.Now.Add(-72 * time.Hour).Format(time.RFC3339), model.AttrLastSeen: "2026-11-24T00:00:00Z"}
	if subject != "" {
		all[model.AttrSubject] = subject
	}
	for key, value := range attributes {
		all[key] = value
	}
	return resource(service, model.SettingType, arnOf(service, "finding/"+id), findingType, "", all)
}

func guardDuty(id, findingType, subject, severity string) model.Resource {
	return importedFinding(inputGuardDuty, id, findingType, subject, map[string]string{model.AttrSeverity: severity})
}

func exploited(id, cve, subject, kind, severity string) model.Resource {
	return importedFinding(inputInspector, id, cve, subject, map[string]string{model.AttrSeverity: severity, model.AttrExploit: "yes",
		model.AttrResourceType: kind})
}

func analyzed(id, subject, class, account string) model.Resource {
	attributes := map[string]string{model.AttrPrincipalClass: class, model.AttrResourceType: "AWS::KMS::Key"}
	if account != "" {
		attributes[model.AttrPrincipalAccount] = account
	}
	return importedFinding(inputAccessAnalyzer, id, "ExternalAccess", subject, attributes)
}

var findingInstance = ec2ARN("instance", "i-0web")

// GuardDuty: a high finding or an attack sequence is critical, on the
// resource it names or, naming none, on the account in its Region; a
// medium one is no issue; a read that was denied leaves it not assessed.
func TestGuardDutyFinding(t *testing.T) {
	view := func(records ...model.Resource) issues.ViewData { return viewOf([]string{inputGuardDuty}, records) }
	rulestest.Run(t, guardDutyFinding{}, []rulestest.Case{
		{Name: "a high finding on an instance", View: view(guardDuty("a1", "UnauthorizedAccess:EC2/SSHBruteForce", findingInstance, "8.0")),
			Want: []rulestest.Want{{Owner: findingInstance, Severity: issues.SeverityCritical, Region: testRegion, TitleHas: "SSHBruteForce on i-0web"}}},
		{Name: "an attack sequence naming no resource", View: view(guardDuty("a2", "AttackSequence:S3/CompromisedData", "", "6.0")),
			Want: []rulestest.Want{{Region: testRegion, Owner: "guardduty/" + testRegion, Severity: issues.SeverityCritical, TitleHas: "on the account in " + testRegion}}},
		{Name: "two findings on one instance are one issue", View: view(guardDuty("a1", "UnauthorizedAccess:EC2/SSHBruteForce", findingInstance, "8.0"),
			guardDuty("a3", "Backdoor:EC2/C&CActivity.B", findingInstance, "8.0")),
			Want: []rulestest.Want{{Region: testRegion, Owner: findingInstance, Severity: issues.SeverityCritical, TitleHas: "2 threat findings"}}},
		{Name: "a medium finding is hygiene", View: view(guardDuty("a4", "Recon:EC2/Portscan", findingInstance, "5.0"))},
		{Name: "GuardDuty denied", View: denied(view(), inputGuardDuty, "ListFindings"), Assessment: issues.AssessNotAssessed},
	})
	// When the problem started is the finding's own first sighting, never
	// when it was read.
	got := (guardDutyFinding{}).Evaluate(issues.NewView(view(guardDuty("a1", "UnauthorizedAccess:EC2/SSHBruteForce", findingInstance, "8.0"))))
	if len(got) != 1 || !got[0].Since.Equal(rulestest.Now.Add(-72*time.Hour).Truncate(time.Second)) {
		t.Fatalf("since = %+v; want the finding's first-seen time", got)
	}
	requireAdd(t, guardDutyFinding{}, denied(view(), inputGuardDuty, "ListFindings"), "guardduty:ListFindings")
}

// An attack sequence that names a compromised cluster is filed on the
// cluster, titled by it, and names the account owner it was filed under
// before, so an issue already open there keeps its key. One that names no
// resource stays on the account.
func TestGuardDutyAttackSequenceOnItsCluster(t *testing.T) {
	cluster := "arn:aws:eks:" + testRegion + ":" + rulestest.Account + ":cluster/shared-infra"
	view := func(records ...model.Resource) issues.View {
		return issues.NewView(viewOf([]string{inputGuardDuty}, records))
	}
	got := (guardDutyFinding{}).Evaluate(view(guardDuty("s1", "AttackSequence:EKS/CompromisedCluster", cluster, "9.0")))
	if len(got) != 1 || got[0].Owner != cluster || got[0].FormerOwner != "guardduty/"+testRegion ||
		got[0].Title != "GuardDuty: EKS cluster shared-infra may be compromised (attack sequence)" {
		t.Fatalf("attack sequence on a cluster = %+v; want it on the cluster, formerly on the account", got)
	}
	got = (guardDutyFinding{}).Evaluate(view(guardDuty("s2", "AttackSequence:S3/CompromisedData", "", "9.0")))
	if len(got) != 1 || got[0].Owner != "guardduty/"+testRegion || got[0].FormerOwner != "" {
		t.Fatalf("attack sequence naming nothing = %+v; want it on the account", got)
	}
	got = (guardDutyFinding{}).Evaluate(view(guardDuty("a1", "UnauthorizedAccess:EC2/SSHBruteForce", findingInstance, "8.0")))
	if len(got) != 1 || got[0].FormerOwner != "" {
		t.Fatalf("a finding on an instance = %+v; want no former owner", got)
	}
}

// A finding seen again every hour (its count, last-seen day and exact
// severity move within the band) never reopens a rejected issue; a new
// finding type does.
func TestGuardDutyFindingMaterialStability(t *testing.T) {
	rulestest.MaterialStability(t, guardDutyFinding{}, rulestest.Stability{
		View: viewOf([]string{inputGuardDuty}, []model.Resource{guardDuty("a1", "UnauthorizedAccess:EC2/SSHBruteForce", findingInstance, "8.0")}),
		Volatile: func(cycle int, data *issues.ViewData) {
			record := &data.Resources[0]
			record.Attributes[model.AttrLastSeen] = rulestest.Now.Add(time.Duration(cycle) * time.Hour).Truncate(24 * time.Hour).Format(time.RFC3339)
			record.Attributes[model.AttrSeverity] = strconv.FormatFloat(7.0+float64(cycle%19)/10, 'f', 1, 64)
		},
		Material: func(data *issues.ViewData) {
			data.Resources = append(data.Resources, guardDuty("a3", "Backdoor:EC2/C&CActivity.B", findingInstance, "8.0"))
		},
	})
}

// findingsNet is the public network with an instance whose interface the
// internet reaches on SSH, and one in the private subnet behind the same
// group.
func findingsNet(records ...model.Resource) issues.ViewData {
	ssh := securityGroup("sg-ssh", world("tcp", 22, 22))
	resources := []model.Resource{ssh, host("i-0web", pubSubnet, true, false, "sg-ssh"), host("i-0db", privSubnet, false, false, "sg-ssh"),
		instanceIn("i-0web", "running"), instanceIn("i-0db", "running")}
	view := pathView(append(resources, records...)...)
	view.Reads[issues.ReadKey{Service: inputInspector, Region: testRegion}] = issues.ReadOK
	return view
}

// A vulnerability with a known exploit counts on a host the internet
// reaches: critical when Inspector rates it critical, high otherwise. An
// unreachable host and an image are hygiene only; a function whose URL
// anyone can call keeps the function URL issue, with the vulnerability as
// its evidence.
func TestExploitedVulnerability(t *testing.T) {
	image := arnOf("ecr", "repository/app/sha256:00")
	rulestest.Run(t, exploitedVulnerability{}, []rulestest.Case{
		{Name: "critical on a reachable instance", View: findingsNet(exploited("v1", "CVE-2024-6387", findingInstance, "AWS_EC2_INSTANCE", "CRITICAL")),
			Want: []rulestest.Want{{Region: testRegion, Owner: findingInstance, Severity: issues.SeverityCritical, TitleHas: "CVE-2024-6387"}}},
		{Name: "high on a reachable instance", View: findingsNet(exploited("v1", "CVE-2023-0001", findingInstance, "AWS_EC2_INSTANCE", "HIGH")),
			Want: []rulestest.Want{{Region: testRegion, Owner: findingInstance, Severity: issues.SeverityHigh}}},
		{Name: "an instance the internet does not reach", View: findingsNet(exploited("v2", "CVE-2024-6387", ec2ARN("instance", "i-0db"), "AWS_EC2_INSTANCE", "CRITICAL"))},
		{Name: "an image", View: findingsNet(exploited("v3", "CVE-2024-6387", image, "AWS_ECR_CONTAINER_IMAGE", "CRITICAL"))},
		{Name: "Inspector denied", View: denied(findingsNet(), inputInspector, "ListFindings"), Assessment: issues.AssessNotAssessed},
	})
	notes := (exploitedVulnerability{}).Notes(issues.NewView(findingsNet(exploited("v2", "CVE-2024-6387", ec2ARN("instance", "i-0db"), "AWS_EC2_INSTANCE", "CRITICAL"),
		exploited("v3", "CVE-2024-6387", image, "AWS_ECR_CONTAINER_IMAGE", "CRITICAL"))))
	if len(notes) != 1 || !strings.HasPrefix(notes[0], "2 Inspector findings") {
		t.Fatalf("notes = %v; want the unreachable host and the image counted as hygiene", notes)
	}
	// A function URL anyone can call: one issue, the function URL rule's.
	function := arnOf("lambda", "function:orders")
	url := resource(inputFunctionURLs, model.SettingType, function+"#url", "orders", "", map[string]string{model.AttrSubject: function, model.AttrAuth: "NONE"})
	view := findingsNet(url, exploited("v4", "CVE-2024-0001", function, "AWS_LAMBDA_FUNCTION", "CRITICAL"))
	view.Reads[issues.ReadKey{Service: inputFunctionURLs, Region: testRegion}] = issues.ReadOK
	if got := (exploitedVulnerability{}).Evaluate(issues.NewView(view)); len(got) != 0 {
		t.Fatalf("a second issue on the function: %+v", got)
	}
	held := (withImported{functionURLOpen{}}).Evaluate(issues.NewView(view))
	if len(held) != 1 || !evidenceHas(held[0], "Inspector also finds CVE-2024-0001 with a known exploit") {
		t.Fatalf("function URL issue = %+v; want it to carry the vulnerability", held)
	}
	// The issue takes the higher severity: the function URL rule's medium
	// rises to the known exploit's critical; a high one, to high.
	if held[0].Severity != issues.SeverityCritical {
		t.Fatalf("function URL issue with a critical known exploit is %s; want critical", held[0].Severity)
	}
	view.Resources[len(view.Resources)-1].Attributes[model.AttrSeverity] = "HIGH"
	if held := (withImported{functionURLOpen{}}).Evaluate(issues.NewView(view)); len(held) != 1 || held[0].Severity != issues.SeverityHigh {
		t.Fatalf("function URL issue with a high known exploit = %+v; want high", held)
	}
	// With no imported finding the wave-one severity stands.
	plain := findingsNet(url)
	plain.Reads[issues.ReadKey{Service: inputFunctionURLs, Region: testRegion}] = issues.ReadOK
	if held := (withImported{functionURLOpen{}}).Evaluate(issues.NewView(plain)); len(held) != 1 || held[0].Severity != issues.SeverityMedium {
		t.Fatalf("function URL issue alone = %+v; want medium", held)
	}
}

// A vulnerability seen again (its last-seen day moves) never reopens a
// rejected issue; vulnerabilities crossing into the next count band do.
func TestExploitedVulnerabilityMaterialStability(t *testing.T) {
	rulestest.MaterialStability(t, exploitedVulnerability{}, rulestest.Stability{
		View: findingsNet(exploited("v1", "CVE-2023-0001", findingInstance, "AWS_EC2_INSTANCE", "HIGH")),
		Volatile: func(cycle int, data *issues.ViewData) {
			for index := range data.Resources {
				if data.Resources[index].Service == inputInspector {
					data.Resources[index].Attributes[model.AttrLastSeen] = rulestest.Now.Add(time.Duration(cycle) * 24 * time.Hour).Format(time.RFC3339)
				}
			}
		},
		Material: func(data *issues.ViewData) {
			data.Resources = append(data.Resources, exploited("v2", "CVE-2023-0002", findingInstance, "AWS_EC2_INSTANCE", "HIGH"))
		},
	})
}

// External access: anyone is high, an account nobody labelled medium; the
// account itself, a labelled account, a service and an organization are
// not issues; a resource a wave-one rule owns keeps that one issue.
func TestExternalAccess(t *testing.T) {
	key := arnOf("kms", "key/0d0d")
	view := func(records ...model.Resource) issues.ViewData {
		return labelled(viewOf([]string{inputAccessAnalyzer}, records))
	}
	rulestest.Run(t, externalAccess{}, []rulestest.Case{
		{Name: "shared with anyone", View: view(analyzed("x1", key, "any", "")),
			Want: []rulestest.Want{{Region: testRegion, Owner: key, Severity: issues.SeverityHigh, TitleHas: "shared with anyone (*)"}}},
		{Name: "shared with an unknown account", View: view(analyzed("x2", key, "account", outsideAccount)),
			Want: []rulestest.Want{{Region: testRegion, Owner: key, Severity: issues.SeverityMedium, TitleHas: "unknown account " + outsideAccount}}},
		{Name: "shared with a connected account", View: view(analyzed("x3", key, "account", siblingAccount))},
		{Name: "shared with the management account", View: view(analyzed("x4", key, "account", managementAccount))},
		{Name: "the account itself", View: view(analyzed("x5", key, "account", rulestest.Account))},
		{Name: "a service or the organization", View: view(analyzed("x6", key, "service", ""), analyzed("x7", key, "organization", ""))},
		{Name: "labels not read", View: viewOf([]string{inputAccessAnalyzer}, []model.Resource{analyzed("x2", key, "account", outsideAccount)}),
			Assessment: issues.AssessNotAssessed},
	})
}

// A finding re-analysed every hour (its times move) never reopens a
// rejected issue; the resource becoming shared with anyone does.
func TestExternalAccessMaterialStability(t *testing.T) {
	key := arnOf("kms", "key/0d0d")
	rulestest.MaterialStability(t, externalAccess{}, rulestest.Stability{
		View: labelled(viewOf([]string{inputAccessAnalyzer}, []model.Resource{analyzed("x2", key, "account", outsideAccount)})),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources[0].Attributes[model.AttrLastSeen] = rulestest.Now.Add(time.Duration(cycle) * time.Hour).Format(time.RFC3339)
		},
		Material: func(data *issues.ViewData) { data.Resources = append(data.Resources, analyzed("x1", key, "any", "")) },
	})
}

// Security Hub's failed controls are never an issue, at any count.
func TestSecurityHubControlsNeverRaise(t *testing.T) {
	var records []model.Resource
	for index := range 500 {
		records = append(records, importedFinding(inputSecurityHub, "c"+strconv.Itoa(index), "S3."+strconv.Itoa(index%20), arnOf("s3", "b"+strconv.Itoa(index)), nil))
	}
	view := issues.NewView(viewOf([]string{inputSecurityHub}, records))
	if got := (securityHubControls{}).Evaluate(view); len(got) != 0 {
		t.Fatalf("Security Hub controls raised %d issues", len(got))
	}
	notes := (securityHubControls{}).Notes(view)
	if len(notes) != 1 || !strings.HasPrefix(notes[0], "20 Security Hub controls fail on 500 resources") || !strings.Contains(notes[0], "and 10 more") {
		t.Fatalf("notes = %v", notes)
	}
}
