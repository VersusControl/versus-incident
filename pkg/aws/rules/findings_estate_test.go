package rules

import (
	"context"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// estateFindingsIssues runs the findings rules and the public bucket rule
// over each estate account's view, with the organization's labels, and
// lists "account rule severity title"; notes are listed as "account rule
// note: text".
func estateFindingsIssues(t *testing.T, cycles int) []string {
	t.Helper()
	store, _ := readEstate(t, false, cycles)
	source := estateSource(store)
	var out []string
	for _, account := range fakeaws.EstateAccounts() {
		view, err := source.View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		for _, rule := range findingRules() {
			for _, finding := range rule.Evaluate(view) {
				out = append(out, account+" "+rule.ID()+" "+string(finding.Severity)+" "+finding.Title)
			}
			if noter, ok := rule.(issues.Noter); ok {
				for _, note := range noter.Notes(view) {
					out = append(out, account+" "+rule.ID()+" note: "+note)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// The estate, read through the collectors as AWS answers, raises exactly
// what its imported findings hold: the shared-services account's EKS
// attack sequence (critical, on the cluster the sequence names as its
// primary resource), the hub bastion's known-exploited OpenSSH vulnerability on a
// host the internet reaches on SSH (critical), and the data account's key
// shared with an account nobody labelled (medium), and its queue open to
// "*" from one VPC (medium, not fully proven). The negatives raise
// nothing: the archived high finding, the medium runtime finding (a
// hygiene count), the workloads' low finding, the exploited image that is
// not a running host (a hygiene count), the public bucket Access Analyzer
// also reports (the public bucket rule's issue holds it), the bucket shared
// with the organization's management account, the bucket open to "*"
// within the organization, and the role a service may assume.
func TestEstateImportedFindings(t *testing.T) {
	got := estateFindingsIssues(t, 1)
	want := []string{
		fakeaws.EstateShared + " guardduty-finding critical GuardDuty: EKS cluster " + fakeaws.EstateClusterName(fakeaws.EstateShared) +
			" may be compromised (attack sequence)",
		fakeaws.EstateShared + " guardduty-finding note: 1 medium GuardDuty findings (severity 4 to 6.9) are counted, not raised",
		fakeaws.EstateHub + " known-exploited-vulnerability critical " + fakeaws.EstateBastion + " has " + fakeaws.EstateBastionVulnerability +
			", which has a known exploit, and is reachable from the internet",
		fakeaws.EstateShared + " known-exploited-vulnerability note: 1 Inspector findings with a known exploit are on images or hosts the internet does not reach: counted, not raised",
		fakeaws.EstateData + " external-access medium " + fakeaws.EstateSharedKey + " is shared with unknown account " + fakeaws.EstateOutside,
		fakeaws.EstateData + " external-access medium " + fakeaws.EstateVpcQueue + " is shared with anyone matching a condition (not fully proven)",
	}
	// Security Hub is optional data, off by default: each account says so,
	// and nothing is raised.
	for _, account := range fakeaws.EstateAccounts() {
		want = append(want, account+" security-hub-controls note: Security Hub controls are not read: turn on optional data security hub to count them")
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("estate findings issues:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The public bucket Access Analyzer also reports is one issue, the public
// bucket rule's, carrying the analyzer's finding as evidence.
func TestEstateExternalAccessAttachesToTheExposureIssue(t *testing.T) {
	store, _ := readEstate(t, false, 1)
	view, err := estateSource(store).View(context.Background(), fakeaws.EstateData)
	if err != nil {
		t.Fatal(err)
	}
	var bucket []issues.Finding
	for _, rule := range exposureRules() {
		if rule.ID() == (publicBucket{}).ID() {
			bucket = rule.Evaluate(view)
		}
	}
	if len(bucket) != 1 || !evidenceHas(bucket[0], "IAM Access Analyzer also finds it shared with anyone (*)") {
		t.Fatalf("public bucket issue = %+v; want one, with the analyzer's finding as evidence", bucket)
	}
	for _, finding := range (externalAccess{}).Evaluate(view) {
		if finding.Owner == bucket[0].Owner {
			t.Fatalf("external access raised a second issue on %s", finding.Owner)
		}
	}
}

// With Security Hub's optional data on, its failed controls are read once,
// from the aggregation Region (the home Region reads nothing of its own),
// and a control failing on one resource under two standards counts once.
// They are a hygiene note, never an issue.
func TestEstateSecurityHubControlsAreHygieneOnly(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioEstateHubSpoke)
	fake.SetClock(func() time.Time { return estateNow })
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return estateNow }))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(fake.HTTPClient()), collect.WithRetries(0),
		collect.WithClock(func() time.Time { return estateNow }), collect.WithSleep(func(context.Context, time.Duration) error { return nil }),
		collect.WithOptions(func() collect.Options { return collect.Options{SecurityHub: true} }))
	target := collect.Target{AccountID: fakeaws.EstateWorkloads, Regions: []string{fakeaws.EstateHomeRegion, fakeaws.EstateAggregationRegion},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDESTATE", "estate-secret", "session-"+fakeaws.EstateWorkloads)}
	if _, err := collector.Sync(context.Background(), target, collect.KindInventory); err != nil {
		t.Fatal(err)
	}
	view, err := estateSource(store).View(context.Background(), fakeaws.EstateWorkloads)
	if err != nil {
		t.Fatal(err)
	}
	if findings := (securityHubControls{}).Evaluate(view); len(findings) != 0 {
		t.Fatalf("Security Hub controls raised %+v; want hygiene only", findings)
	}
	notes := (securityHubControls{}).Notes(view)
	// EC2.14 fails on one security group under two standards: one row.
	if want := "3 Security Hub controls fail on 3 resources (Config.1, EC2.14, EKS.1): counted, not raised"; len(notes) != 1 || notes[0] != want {
		t.Fatalf("notes = %v; want %q", notes, want)
	}
	perRegion := map[string]int{}
	for _, record := range view.Resources() {
		if record.Service == inputSecurityHub && record.Attributes["kind"] == findingKindFinding {
			perRegion[record.Region]++
		}
	}
	if perRegion[fakeaws.EstateHomeRegion] != 0 || perRegion[fakeaws.EstateAggregationRegion] == 0 {
		t.Fatalf("control records by Region = %v; want them only in the aggregation Region", perRegion)
	}
}

// The hub bastion's two issues stay apart and name each other: the
// internet path (owned by the security group and port: close it) carries
// the known exploit on the host behind it and ranks with it; the host's
// known-exploited vulnerability (owned by the instance: patch it) names
// the path that proves it reachable.
func TestEstateBastionPathAndExploitNameEachOther(t *testing.T) {
	store, _ := readEstate(t, false, 1)
	view, err := estateSource(store).View(context.Background(), fakeaws.EstateHub)
	if err != nil {
		t.Fatal(err)
	}
	var path issues.Finding
	for _, rule := range exposureRules() {
		if rule.ID() == (internetPath{}).ID() {
			if found := rule.Evaluate(view); len(found) == 1 {
				path = found[0]
			}
		}
	}
	if path.Severity != issues.SeverityCritical || !evidenceHas(path, "A host behind it, "+fakeaws.EstateBastion+", has a vulnerability with a known exploit") {
		t.Fatalf("internet path issue = %+v; want critical, naming the exploited host", path)
	}
	exploit := (exploitedVulnerability{}).Evaluate(view)
	if len(exploit) != 1 || exploit[0].Owner == path.Owner ||
		!evidenceHas(exploit[0], "raised as the internet path issue of "+fakeaws.WorldAdminGroup+" port 22") {
		t.Fatalf("exploit issue = %+v; want its own issue naming the path", exploit)
	}
}

// When the Security Hub aggregation Region is not one Versus reads, the
// first Region it reads reads the aggregated controls from there: never a
// silent nothing.
func TestSecurityHubAggregationRegionNotReadIsStillRead(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioEstateHubSpoke)
	fake.SetClock(func() time.Time { return estateNow })
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return estateNow }))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(fake.HTTPClient()), collect.WithRetries(0),
		collect.WithClock(func() time.Time { return estateNow }), collect.WithSleep(func(context.Context, time.Duration) error { return nil }),
		collect.WithOptions(func() collect.Options { return collect.Options{SecurityHub: true} }))
	target := collect.Target{AccountID: fakeaws.EstateWorkloads, Regions: []string{fakeaws.EstateHomeRegion},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDESTATE", "estate-secret", "session-"+fakeaws.EstateWorkloads)}
	if _, err := collector.Sync(context.Background(), target, collect.KindInventory); err != nil {
		t.Fatal(err)
	}
	view, err := estateSource(store).View(context.Background(), fakeaws.EstateWorkloads)
	if err != nil {
		t.Fatal(err)
	}
	if want := "3 Security Hub controls fail on 3 resources (Config.1, EC2.14, EKS.1): counted, not raised"; !slices.Equal((securityHubControls{}).Notes(view), []string{want}) {
		t.Fatalf("notes = %v; want %q", (securityHubControls{}).Notes(view), want)
	}
}
