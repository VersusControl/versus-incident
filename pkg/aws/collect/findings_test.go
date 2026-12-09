package collect

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	guarddutytypes "github.com/aws/aws-sdk-go-v2/service/guardduty/types"
	inspectortypes "github.com/aws/aws-sdk-go-v2/service/inspector2/types"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// syncFindings reads one findings unit of the production account in the
// test Region and returns its report.
func syncFindings(t *testing.T, h harness, service string) UnitReport {
	t.Helper()
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: service}
	report, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, map[string]bool{unit.Key(): true})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Units) != 1 {
		t.Fatalf("report = %+v; want the one %s unit", report.Units, service)
	}
	return report.Units[0]
}

// A GuardDuty finding keeps only its allowlisted fields: the stored record
// holds no address, user name, access key or command line the finding
// carried, and nothing outside the closed attribute set.
func TestGuardDutyFindingsKeepOnlyAllowlistedFields(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy, WithOptions(func() Options { return Options{CallBudgets: DefaultCallBudgets()} }))
	h.fake.SetGuardDutyFindings(3)
	if report := syncFindings(t, h, serviceGuardDuty); report.Outcome != OutcomeCommitted {
		t.Fatalf("guardduty run = %+v", report)
	}
	kept := 0
	for _, resource := range exposureResources(t, h, productionAccount) {
		if resource.Service != serviceGuardDuty {
			continue
		}
		stored, err := json.Marshal(resource)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{fakeaws.WorldFindingRemoteIP, fakeaws.WorldFindingUserName, "hunter2", fakeaws.WorldFindingAccessKeyID, "x.sh", "10.0.1.20"} {
			if strings.Contains(string(stored), secret) {
				t.Fatalf("stored finding record holds %q: %s", secret, stored)
			}
		}
		for key := range resource.Attributes {
			if !model.AllowedAttribute(key) {
				t.Fatalf("stored finding record keeps %s", key)
			}
		}
		if resource.Attributes[model.AttrKind] == findingKindFinding {
			kept++
			if resource.Attributes[model.AttrFindingType] != fakeaws.WorldGuardDutyFindingType || resource.Attributes[model.AttrSeverity] == "" ||
				!strings.HasSuffix(resource.Attributes[model.AttrSubject], ":instance/i-0"+strings.Repeat("7", 16)) || resource.Attributes[model.AttrFirstSeen] == "" {
				t.Fatalf("finding record = %+v; want type, severity, the instance and first seen", resource)
			}
		}
	}
	if kept != 3 {
		t.Fatalf("%d finding records; want 3", kept)
	}
}

// An account with 40,000 high GuardDuty findings is read inside the
// findings budget: the read stops at it and says it is capped, never
// silent, and keeps what it read.
func TestFindingsReadStopsAtTheBudget(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy, WithOptions(func() Options { return Options{CallBudgets: DefaultCallBudgets()} }))
	h.fake.SetGuardDutyFindings(40000)
	report := syncFindings(t, h, serviceGuardDuty)
	if report.Calls > DefaultCallBudgets()[SourceFindings] {
		t.Fatalf("guardduty run made %d calls; the findings budget is %d", report.Calls, DefaultCallBudgets()[SourceFindings])
	}
	view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
	if err != nil {
		t.Fatal(err)
	}
	if read := view.ReadIn(serviceGuardDuty, testRegion); read != issues.ReadCapped {
		t.Fatalf("guardduty read %s; want capped", read)
	}
	// What the budget reached is kept, the highest severity first: every
	// finding kept is of the highest severity there is.
	highest := strconv.FormatFloat(fakeaws.WorldFindingSeverity(29), 'f', 1, 64)
	kept := 0
	for _, resource := range exposureResources(t, h, productionAccount) {
		if resource.Service == serviceGuardDuty && resource.Attributes[model.AttrKind] == findingKindFinding {
			kept++
			if resource.Attributes[model.AttrSeverity] != highest {
				t.Fatalf("a capped read kept a finding of severity %s before those of %s", resource.Attributes[model.AttrSeverity], highest)
			}
		}
	}
	if kept == 0 {
		t.Fatal("a capped read kept no finding")
	}
}

// Read again within the hour with nothing new, the findings commit no new
// generation: a finding's read time is not a change.
func TestUnchangedFindingsCommitNoNewGeneration(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetGuardDutyFindings(3)
	syncFindings(t, h, serviceGuardDuty)
	first := syncStatus(t, h, serviceGuardDuty)
	clock.Advance(time.Hour)
	syncFindings(t, h, serviceGuardDuty)
	if second := syncStatus(t, h, serviceGuardDuty); !second.CommittedAt.Equal(first.CommittedAt) {
		t.Fatalf("the same findings committed a new generation at %s (first at %s)", second.CommittedAt, first.CommittedAt)
	}
}

// Security Hub answering that it is not turned on, during an hourly read,
// is stored as off: the next run asks it for nothing until the next day's
// status read, and reads off in AWS.
func TestSecurityHubOffIsNotAskedForFindings(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, WithOptions(func() Options { return Options{SecurityHub: true} }))
	if report := syncFindings(t, h, serviceSecurityHub); report.Calls != 2 {
		t.Fatalf("security hub first run = %+v; want the aggregator list and the findings", report)
	}
	h.fake.SetSecurityHubOff(true)
	clock.Advance(time.Hour)
	if report := syncFindings(t, h, serviceSecurityHub); report.Calls != 1 || report.Outcome != OutcomeCommitted {
		t.Fatalf("security hub turned off = %+v; want one findings call that finds it off", report)
	}
	clock.Advance(time.Hour)
	if report := syncFindings(t, h, serviceSecurityHub); report.Calls != 0 {
		t.Fatalf("security hub read off asked again: %+v", report)
	}
	view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
	if err != nil {
		t.Fatal(err)
	}
	if read := view.ReadIn(serviceSecurityHub, testRegion); read != issues.ReadOffInAWS {
		t.Fatalf("security hub read %s; want off in AWS", read)
	}
}

// An account whose registry holds thousands of exploited images still has
// every instance finding read: instances (and functions) are read in their
// own lists, the most severe first, within the findings budget, and images
// are only counted, once a day, with what budget is left; a count the
// budget stops reads "at least". Instance findings over the budget show the
// read capped with how many were read, never a silent loss.
func TestInspectorReadsEveryInstanceFindingBeforeImages(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy, WithOptions(func() Options { return Options{CallBudgets: DefaultCallBudgets()} }))
	h.fake.SetInspectorFindings(490, 6688)
	report := syncFindings(t, h, serviceInspector)
	if report.Outcome != OutcomeCommitted || report.Calls > DefaultCallBudgets()[SourceFindings] {
		t.Fatalf("inspector run = %+v; want committed within the findings budget of %d", report, DefaultCallBudgets()[SourceFindings])
	}
	view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
	if err != nil {
		t.Fatal(err)
	}
	if read := view.ReadIn(serviceInspector, testRegion); read != issues.ReadOK {
		t.Fatalf("inspector read %s; want read in full: every instance finding fits the budget", read)
	}
	instances, images, hygiene := 0, 0, model.Resource{}
	for _, resource := range exposureResources(t, h, productionAccount) {
		if resource.Service != serviceInspector {
			continue
		}
		switch {
		case resource.Attributes[model.AttrKind] == findingKindHygiene:
			hygiene = resource
		case resource.Attributes[model.AttrResourceType] == string(inspectortypes.ResourceTypeAwsEc2Instance):
			instances++
		case resource.Attributes[model.AttrKind] == findingKindFinding:
			images++
		}
	}
	if instances != 490 || images != 0 {
		t.Fatalf("stored %d instance and %d image findings; want all 490 instance findings and no image finding", instances, images)
	}
	count, err := strconv.Atoi(hygiene.Attributes[model.AttrFindingCount])
	if err != nil || count == 0 || count >= 6688 || hygiene.Attributes[model.AttrNotRead] != "ListFindings" {
		t.Fatalf("image hygiene record = %+v; want a partial count of the 6,688 image findings", hygiene)
	}

	// Over the budget: the most severe instance findings are read, and the
	// functions keep their own share.
	over := newHarness(t, fakeaws.ScenarioBadDeploy, WithOptions(func() Options { return Options{CallBudgets: DefaultCallBudgets()} }))
	over.fake.SetInspectorFindings(6000, 100)
	over.fake.SetInspectorFunctionFindings(300)
	syncFindings(t, over, serviceInspector)
	bySeverity, functions := map[string]int{}, 0
	for _, resource := range exposureResources(t, over, productionAccount) {
		if resource.Service != serviceInspector || resource.Attributes[model.AttrKind] != findingKindFinding {
			continue
		}
		switch resource.Attributes[model.AttrResourceType] {
		case string(inspectortypes.ResourceTypeAwsEc2Instance):
			bySeverity[resource.Attributes[model.AttrSeverity]]++
		case string(inspectortypes.ResourceTypeAwsLambdaFunction):
			functions++
		}
	}
	if bySeverity["CRITICAL"] != 1500 || bySeverity["LOW"] != 0 || functions != 300 {
		t.Fatalf("over the budget kept instance findings %v and %d function findings; want all 1,500 critical, no low, and all 300 functions",
			bySeverity, functions)
	}
	statuses, err := over.store.Sync(context.Background(), snapshot.Query{Account: productionAccount, Region: testRegion})
	if err != nil {
		t.Fatal(err)
	}
	var capped *model.Gap
	for _, status := range statuses {
		for index, gap := range status.Sync.Gaps {
			if status.Unit.Service == serviceInspector && gap.Reason == model.GapCapped {
				capped = &status.Sync.Gaps[index]
			}
		}
	}
	if capped == nil || capped.Operation != "ListFindings" || capped.Seen == 0 || capped.Seen >= 6000 {
		t.Fatalf("6,000 instance findings: cap gap %+v; want ListFindings capped with how many were read", capped)
	}
}

// A daily image count the budget stops is a lower bound: it never replaces
// the last count with a smaller one, and says "at least".
func TestInspectorImageCountNeverShrinksWhenCapped(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)}
	budgets := DefaultCallBudgets()
	budgets[SourceFindings] = 1000
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, WithOptions(func() Options { return Options{CallBudgets: budgets} }))
	h.fake.SetInspectorFindings(10, 6688)
	count := func() (int, string) {
		t.Helper()
		syncFindings(t, h, serviceInspector)
		for _, resource := range exposureResources(t, h, productionAccount) {
			if resource.Service == serviceInspector && resource.Attributes[model.AttrKind] == findingKindHygiene {
				value, _ := strconv.Atoi(resource.Attributes[model.AttrFindingCount])
				return value, resource.Attributes[model.AttrNotRead]
			}
		}
		t.Fatal("no image count stored")
		return 0, ""
	}
	if got, partial := count(); got != 6688 || partial != "" {
		t.Fatalf("a full count = %d (partial %q); want 6688", got, partial)
	}
	// A day later, with the default budget, the count is cut short.
	clock.Advance(25 * time.Hour)
	budgets = DefaultCallBudgets()
	if got, partial := count(); got != 6688 || partial != "ListFindings" {
		t.Fatalf("a count cut short = %d (partial %q); want at least the last 6688", got, partial)
	}
}

// Inspector names a function with its qualifier (:$LATEST or an alias);
// the record names the function itself, so it matches what reads it.
func TestInspectorFunctionFindingsNameTheFunction(t *testing.T) {
	c := &call{unit: model.Unit{Account: productionAccount, Region: testRegion, Service: serviceInspector}, partition: "aws", now: time.Now()}
	function := "arn:aws:lambda:" + testRegion + ":" + productionAccount + ":function:orders-export"
	for _, id := range []string{function + ":$LATEST", function + ":live", function} {
		finding := inspectortypes.Finding{FindingArn: aws.String("arn:aws:inspector2:" + testRegion + ":" + productionAccount + ":finding/0a"),
			Type: inspectortypes.FindingTypePackageVulnerability, Severity: inspectortypes.SeverityHigh, ExploitAvailable: inspectortypes.ExploitAvailableYes,
			Resources: []inspectortypes.Resource{{Id: aws.String(id), Type: inspectortypes.ResourceTypeAwsLambdaFunction}}}
		if got := c.inspectorRecord(finding).Attributes[model.AttrSubject]; got != function {
			t.Fatalf("%s names %s; want the function %s", id, got, function)
		}
	}
}

// An attack sequence has no resource details of its own: its record names
// the sequence's primary resource, the cluster before its nodes and a node
// before a bucket, and never a workload, a container or an access key.
func TestGuardDutyAttackSequenceNamesItsPrimaryResource(t *testing.T) {
	c := &call{unit: model.Unit{Account: productionAccount, Region: testRegion, Service: serviceGuardDuty}, partition: "aws", now: time.Now()}
	cluster := "arn:aws:eks:" + testRegion + ":" + productionAccount + ":cluster/shared-infra"
	resource := func(kind guarddutytypes.FindingResourceType, id string) guarddutytypes.ResourceV2 {
		return guarddutytypes.ResourceV2{ResourceType: kind, Uid: aws.String(id)}
	}
	workload := resource(guarddutytypes.FindingResourceTypeKubernetesWorkload, "workload:c4180e49")
	container := resource(guarddutytypes.FindingResourceTypeContainer, "container:eaa38845")
	// The key ID is built from two parts so the credential scan does not
	// read it as a real key.
	exampleKeyID := "AKIA" + "EXAMPLEKEY000001"
	key := resource(guarddutytypes.FindingResourceTypeAccessKey, exampleKeyID)
	node := resource(guarddutytypes.FindingResourceTypeEc2Instance, "i-0359f75a254443b3a")
	for _, tc := range []struct {
		name      string
		resources []guarddutytypes.ResourceV2
		want      string
	}{
		{"the cluster, listed first", []guarddutytypes.ResourceV2{resource(guarddutytypes.FindingResourceTypeEksCluster, cluster), node, workload, container}, cluster},
		{"the cluster, listed after its nodes", []guarddutytypes.ResourceV2{workload, node, resource(guarddutytypes.FindingResourceTypeEksCluster, cluster)}, cluster},
		{"a node", []guarddutytypes.ResourceV2{key, node}, "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":instance/i-0359f75a254443b3a"},
		{"a bucket", []guarddutytypes.ResourceV2{resource(guarddutytypes.FindingResourceTypeS3Bucket, "orders-export")}, "arn:aws:s3:::orders-export"},
		{"nothing Versus keeps", []guarddutytypes.ResourceV2{workload, container, key}, ""},
	} {
		finding := guarddutytypes.Finding{Arn: aws.String("arn:aws:guardduty:" + testRegion + ":" + productionAccount + ":detector/d/finding/s"),
			Type: aws.String("AttackSequence:EKS/CompromisedCluster"), Severity: aws.Float64(9),
			Resource: &guarddutytypes.Resource{ResourceType: aws.String("AttackSequence")},
			Service:  &guarddutytypes.Service{Detection: &guarddutytypes.Detection{Sequence: &guarddutytypes.Sequence{Resources: tc.resources}}}}
		record := c.guardDutyRecord(finding)
		if got := record.Attributes[model.AttrSubject]; got != tc.want {
			t.Errorf("%s: subject %q; want %q", tc.name, got, tc.want)
		}
		stored, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{exampleKeyID, "workload:", "container:"} {
			if strings.Contains(string(stored), secret) {
				t.Errorf("%s: the record keeps %q", tc.name, secret)
			}
		}
	}
}

// Access Analyzer's own IsPublic says "anyone"; "*" under an organization
// condition is the organization; "*" under another condition is
// conditional, not anyone.
func TestExternalAccessPrincipalClasses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		principal map[string]string
		condition map[string]string
		public    bool
		class     string
		account   string
	}{
		{"public", map[string]string{"AWS": "*"}, nil, true, "any", ""},
		{"organization condition", map[string]string{"AWS": "*"}, map[string]string{"aws:PrincipalOrgID": "o-a1b2c3d4e5"}, false, "organization", ""},
		{"organization path condition", map[string]string{"AWS": "*"}, map[string]string{"aws:PrincipalOrgPaths": "o-a1b2c3d4e5/r-ab12/*"}, false, "organization", ""},
		{"source VPC condition", map[string]string{"AWS": "*"}, map[string]string{"aws:SourceVpc": "vpc-0a1b"}, false, "conditional", ""},
		{"source address condition", map[string]string{"AWS": "*"}, map[string]string{"aws:SourceIp": "198.51.100.0/24"}, false, "conditional", ""},
		{"an account", map[string]string{"AWS": "arn:aws:iam::555500007777:root"}, nil, false, "account", "555500007777"},
		{"a service", map[string]string{"Service": "glue.amazonaws.com"}, nil, false, "service", ""},
	} {
		if class, account := principalClassOf(tc.principal, tc.condition, tc.public); class != tc.class || account != tc.account {
			t.Errorf("%s: %s %s; want %s %s", tc.name, class, account, tc.class, tc.account)
		}
	}
}

// A service that is off reads "off in AWS", never denied and never clear;
// within the day its status is not read again, and the day after it is.
func TestFindingsServiceOffIsOffInAWSAndReadDaily(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetFindingServicesOff(true)
	for _, service := range []string{serviceGuardDuty, serviceInspector, serviceAccessAnalyzer} {
		if report := syncFindings(t, h, service); report.Outcome != OutcomeCommitted || report.Calls != 1 {
			t.Fatalf("%s first run = %+v; want one status call, committed", service, report)
		}
		view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
		if err != nil {
			t.Fatal(err)
		}
		if read := view.ReadIn(service, testRegion); read != issues.ReadOffInAWS {
			t.Fatalf("%s read %s; want off in AWS", service, read)
		}
		clock.Advance(time.Hour)
		if report := syncFindings(t, h, service); report.Calls != 0 {
			t.Fatalf("%s re-read its status within the day: %+v", service, report)
		}
		clock.Advance(24 * time.Hour)
		if report := syncFindings(t, h, service); report.Calls != 1 {
			t.Fatalf("%s did not read its status after a day: %+v", service, report)
		}
	}
}

// Where the service is on, the findings are read every run and the status
// once a day: a run within the day makes only the findings calls.
func TestFindingsAreReadHourlyStatusDaily(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	first := syncFindings(t, h, serviceGuardDuty)
	clock.Advance(time.Hour)
	again := syncFindings(t, h, serviceGuardDuty)
	// The first run: the detectors, the detector's status, the high
	// findings and the medium count; the next: the high findings only.
	if first.Calls != 4 || again.Calls != 1 {
		t.Fatalf("guardduty calls: first run %d, an hour later %d; want 4 then 1", first.Calls, again.Calls)
	}
}

// Security Hub is optional data: with the setting off the unit makes no
// call at all.
func TestSecurityHubReadsNothingWhenOptionalDataIsOff(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	if report := syncFindings(t, h, serviceSecurityHub); report.Calls != 0 || report.Outcome != OutcomeCommitted {
		t.Fatalf("security hub with optional data off = %+v; want no call", report)
	}
}
