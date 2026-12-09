package rules

import (
	"context"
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

// Principals the estate's change events come from.
const (
	estatePersonRole   = "AWSReservedSSO_Admin_0123456789abcdef"
	estatePipelineRole = "terraform-apply"
	estateReaderRole   = "versus-reader"
)

func estateRole(account, role string) string { return "arn:aws:iam::" + account + ":role/" + role }

// activityEvents are the estate's change events, one or more for each
// activity rule, and the negatives: a trail stopped and started again last
// week, Versus's own reader refused writes an old policy does not allow,
// and a pipeline's change.
func activityEvents() []fakeaws.Event {
	ago := func(d time.Duration) time.Time { return estateNow.Add(-d) }
	home := fakeaws.EstateHomeRegion
	// IAM is a global service: its events are in us-east-1's feed.
	global := fakeaws.EstateGlobalRegion
	data, workloads, hub := fakeaws.EstateData, fakeaws.EstateWorkloads, fakeaws.EstateHub
	trail := func(account, name string) string {
		return "arn:aws:cloudtrail:" + home + ":" + account + ":trail/" + name
	}
	events := []fakeaws.Event{
		// Rule 1: the data account's writes trail stopped by a person, and
		// its recorder stopped by a pipeline (still critical: a loss of
		// detection whoever caused it).
		{Account: data, Region: home, Name: "StopLogging", Source: "cloudtrail.amazonaws.com", At: ago(48 * time.Hour),
			Principal: estateRole(data, estatePersonRole), UserAgent: "AWS Internal", RequestParameters: map[string]any{"name": trail(data, fakeaws.EstateWritesTrail)}},
		{Account: data, Region: home, Name: "StopConfigurationRecorder", Source: "config.amazonaws.com", At: ago(24 * time.Hour),
			Principal: estateRole(data, estatePipelineRole), UserAgent: "APN/1.0 HashiCorp/1.0 Terraform/1.9.0",
			RequestParameters: map[string]any{"configurationRecorderName": "default"}},
		// The workloads audit trail was stopped and started again last
		// week: it logs now, so nothing opens.
		{Account: workloads, Region: home, Name: "StopLogging", Source: "cloudtrail.amazonaws.com", At: ago(6 * 24 * time.Hour),
			Principal: estateRole(workloads, estatePersonRole), RequestParameters: map[string]any{"name": trail(workloads, fakeaws.EstateAuditTrailName)}},
		{Account: workloads, Region: home, Name: "StartLogging", Source: "cloudtrail.amazonaws.com", At: ago(5 * 24 * time.Hour),
			Principal: estateRole(workloads, estatePersonRole), RequestParameters: map[string]any{"name": trail(workloads, fakeaws.EstateAuditTrailName)}},
		// Rule 2: a person gives another user a console password (the
		// credential report shows it is there), and administrator rights.
		{Account: data, Region: global, Name: "CreateLoginProfile", Source: "iam.amazonaws.com", At: ago(24 * time.Hour),
			Principal: estateRole(data, estatePersonRole), RequestParameters: map[string]any{"userName": "analyst"}},
		{Account: workloads, Region: global, Name: "AttachUserPolicy", Source: "iam.amazonaws.com", At: ago(20 * time.Hour),
			Principal:         estateRole(workloads, estatePersonRole),
			RequestParameters: map[string]any{"userName": "svc-legacy-sync", "policyArn": "arn:aws:iam::aws:policy/AdministratorAccess"}},
		// A pipeline doing the same is not raised.
		{Account: workloads, Region: global, Name: "CreateLoginProfile", Source: "iam.amazonaws.com", At: ago(10 * time.Hour),
			Principal: estateRole(workloads, estatePipelineRole), UserAgent: "APN/1.0 HashiCorp/1.0 Terraform/1.9.0",
			RequestParameters: map[string]any{"userName": "svc-legacy-sync"}},
		// Rule 4: the key a volume uses scheduled for deletion by a person.
		{Account: data, Region: home, Name: "ScheduleKeyDeletion", Source: "kms.amazonaws.com", At: ago(3 * 24 * time.Hour),
			Principal: estateRole(data, estatePersonRole), RequestParameters: map[string]any{"keyId": fakeaws.EstatePendingKeyID, "pendingWindowInDays": 30}},
		// Rule 3: a person opened the hub bastion's SSH group.
		{Account: hub, Region: home, Name: "AuthorizeSecurityGroupIngress", Source: "ec2.amazonaws.com", At: ago(24 * time.Hour),
			Principal: estateRole(hub, estatePersonRole), RequestParameters: map[string]any{"groupId": fakeaws.WorldAdminGroup,
				"ipPermissions": map[string]any{"items": []any{map[string]any{"ipProtocol": "tcp", "fromPort": 22, "toPort": 22,
					"ipRanges": map[string]any{"items": []any{map[string]any{"cidrIp": "0.0.0.0/0"}}}}}}}},
	}
	// Rule 5: a role of an outside account tries 25 writes across 6 APIs in
	// half an hour; Versus's own reader is refused 30 writes across 5 APIs
	// (an old policy) and is never raised.
	probe := []string{"CreateUser", "AttachUserPolicy", "PutBucketPolicy", "RunInstances", "CreateAccessKey", "PutRolePolicy"}
	for index := range 25 {
		events = append(events, fakeaws.Event{Account: workloads, Region: global, Name: probe[index%len(probe)], Source: "iam.amazonaws.com",
			At: ago(2*time.Hour - time.Duration(index)*time.Minute), Principal: estateRole(fakeaws.EstateOutside, "recon"), UserAgent: "aws-cli/2.15.0",
			ErrorCode: "AccessDenied"})
	}
	reader := []string{"GenerateCredentialReport", "PutBucketPolicy", "CreateTags", "PutEventSelectors", "UpdateTrail"}
	for index := range 30 {
		events = append(events, fakeaws.Event{Account: workloads, Region: global, Name: reader[index%len(reader)], Source: "iam.amazonaws.com",
			At: ago(3*time.Hour - time.Duration(index)*time.Minute), Principal: estateRole(workloads, estateReaderRole), ErrorCode: "AccessDenied"})
	}
	return events
}

// readEstateActivity reads the estate with the activity events in its
// feed, in the home Region (and us-east-1 for the hub, where the
// organization trail lives), with the reader role known.
func readEstateActivity(t *testing.T) *snapshot.Store {
	t.Helper()
	fake := fakeaws.New(t, fakeaws.ScenarioEstateHubSpoke)
	fake.SetClock(func() time.Time { return estateNow })
	for _, event := range activityEvents() {
		fake.AddEvent(event)
	}
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return estateNow }))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(fake.HTTPClient()), collect.WithRetries(0),
		collect.WithClock(func() time.Time { return estateNow }), collect.WithSleep(func(context.Context, time.Duration) error { return nil }),
		// The first read takes the feed's 14 days as its baseline.
		collect.WithOptions(func() collect.Options { return collect.Options{ChangeLookback: issues.ChangeWindow} }))
	for _, account := range fakeaws.EstateAccounts() {
		regions := []string{fakeaws.EstateHomeRegion}
		if account == fakeaws.EstateHub {
			regions = append(regions, fakeaws.EstateGlobalRegion)
		}
		target := collect.Target{AccountID: account, Regions: regions, ReaderRole: estateRole(account, estateReaderRole),
			Credentials: credentials.NewStaticCredentialsProvider("AKIDESTATE", "estate-secret", "session-"+account)}
		if _, err := collector.Sync(context.Background(), target); err != nil {
			t.Fatalf("sync %s: %v", account, err)
		}
	}
	return store
}

// The estate's activity, read through the collectors and the feed as AWS
// answers them, raises exactly: the data account's writes trail stopped by
// a person and its recorder stopped by a pipeline (both critical); its key
// scheduled for deletion while a volume uses it (critical); a console
// password a person gave the data account's analyst and administrator
// rights a person gave a workloads user (high); the outside role's burst of denied writes (high: an unknown
// account). The negatives raise nothing: the workloads trail stopped and
// started again, the organization trail whose status a member may not
// read, the AWS managed key, the pipeline's change, and Versus's own
// reader refused its writes.
func TestEstateActivityFindings(t *testing.T) {
	store := readEstateActivity(t)
	source := estateSource(store)
	var got []string
	for _, account := range fakeaws.EstateAccounts() {
		view, err := source.View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		for _, rule := range activityRules() {
			for _, finding := range rule.Evaluate(view) {
				got = append(got, account+" "+rule.ID()+" "+string(finding.Severity)+" "+finding.Title)
			}
		}
	}
	sort.Strings(got)
	person := "a person (" + estateRole(fakeaws.EstateWorkloads, estatePersonRole) + ")"
	want := []string{
		fakeaws.EstateData + " detection-off critical AWS Config recorder default stopped",
		fakeaws.EstateData + " detection-off critical Logging stopped on trail " + fakeaws.EstateWritesTrail,
		fakeaws.EstateData + " kms-key-pending-deletion critical KMS key " + fakeaws.EstatePendingKeyID + " is scheduled for deletion",
		fakeaws.EstateWorkloads + " persistence-by-person high svc-legacy-sync was given administrator rights by " + person,
		fakeaws.EstateData + " persistence-by-person high analyst was given a console password by a person (" + estateRole(fakeaws.EstateData, estatePersonRole) + ")",
		fakeaws.EstateWorkloads + " probing high recon made a burst of denied calls",
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("estate activity issues:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The detection-off issue says who switched the trail off, and when, from
// the feed; a pipeline's recorder stop names the pipeline.
func TestEstateDetectionOffNamesWhoAndWhen(t *testing.T) {
	store := readEstateActivity(t)
	view, err := estateSource(store).View(context.Background(), fakeaws.EstateData)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range (detectionOff{}).Evaluate(view) {
		var role string
		switch {
		case strings.Contains(finding.Title, "trail"):
			role = estatePersonRole
		case strings.Contains(finding.Title, "recorder"):
			role = estatePipelineRole
		}
		if !evidenceHas(finding, "Switched off by ") || !evidenceHas(finding, estateRole(fakeaws.EstateData, role)) || finding.Since.IsZero() {
			t.Fatalf("%s: evidence %+v, since %v; want who and when from the feed", finding.Title, finding.Evidence, finding.Since)
		}
	}
}

// A person opened the hub bastion's SSH group: the internet path issue
// says so; it is still one issue.
func TestEstateOpenedByAPersonIsEvidence(t *testing.T) {
	store := readEstateActivity(t)
	view, err := estateSource(store).View(context.Background(), fakeaws.EstateHub)
	if err != nil {
		t.Fatal(err)
	}
	var paths []issues.Finding
	for _, rule := range exposureRules() {
		if rule.ID() != (internetPath{}).ID() {
			continue
		}
		for _, finding := range rule.Evaluate(view) {
			if finding.Region == fakeaws.EstateHomeRegion {
				paths = append(paths, finding)
			}
		}
	}
	if len(paths) != 1 || !evidenceHas(paths[0], "Opened by a person ("+estateRole(fakeaws.EstateHub, estatePersonRole)+")") {
		t.Fatalf("internet path issues = %+v; want one, naming the person who opened it", paths)
	}
}
