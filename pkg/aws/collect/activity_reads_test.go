package collect

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/awsauth"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// A key's state and manager are read with DescribeKey; who manages a key
// never changes, so an AWS managed key read once is not described again,
// while a customer key is, for its state.
func TestKeysAreDescribedOnceWhenAWSManaged(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioEstateHubSpoke)
	unit := model.Unit{Account: fakeaws.EstateData, Region: fakeaws.EstateHomeRegion, Service: serviceKMS}
	run := func() UnitReport {
		t.Helper()
		report, err := h.collector.sync(context.Background(), target(fakeaws.EstateData, fakeaws.EstateHomeRegion), []Kind{KindPolicy},
			map[string]bool{unit.Key(): true})
		if err != nil || len(report.Units) != 1 {
			t.Fatalf("kms run = %+v, %v", report, err)
		}
		return report.Units[0]
	}
	first, second := run(), run()
	if second.Calls != first.Calls-1 {
		t.Fatalf("kms calls: first run %d, second %d; want one fewer (the AWS managed key not described again)", first.Calls, second.Calls)
	}
	pending := model.ARN("aws", "kms", fakeaws.EstateHomeRegion, fakeaws.EstateData, "key/"+fakeaws.EstatePendingKeyID)
	key := exposureResources(t, h, fakeaws.EstateData)[pending]
	if key.Attributes[model.AttrKeyManager] != "CUSTOMER" || key.Attributes[model.AttrKeyState] != "PendingDeletion" {
		t.Fatalf("pending key = %+v; want a customer key pending deletion", key.Attributes)
	}
}

// A volume names the key it is encrypted with, so a key pending deletion
// is known to be in use.
func TestVolumesNameTheirKey(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioEstateHubSpoke)
	unit := model.Unit{Account: fakeaws.EstateData, Region: fakeaws.EstateHomeRegion, Service: serviceVolumes}
	if _, err := h.collector.sync(context.Background(), target(fakeaws.EstateData, fakeaws.EstateHomeRegion), []Kind{KindInventory},
		map[string]bool{unit.Key(): true}); err != nil {
		t.Fatal(err)
	}
	volume := model.ARN("aws", "ec2", fakeaws.EstateHomeRegion, fakeaws.EstateData, "volume/"+fakeaws.EstatePendingKeyVolume) + "#available"
	want := model.ARN("aws", "kms", fakeaws.EstateHomeRegion, fakeaws.EstateData, "key/"+fakeaws.EstatePendingKeyID)
	if got := exposureResources(t, h, fakeaws.EstateData)[volume].Attributes[model.AttrKMSKey]; got != want {
		t.Fatalf("volume key = %q; want %q", got, want)
	}
}

// syncOnly runs the one unit of the production account named by service
// and region.
func syncOnly(t *testing.T, h harness, region, service string, kinds ...Kind) UnitReport {
	t.Helper()
	unit := model.Unit{Account: productionAccount, Region: region, Service: service}
	report, err := h.collector.sync(context.Background(), target(productionAccount), kinds, map[string]bool{unit.Key(): true})
	if err != nil || len(report.Units) != 1 {
		t.Fatalf("%s run = %+v, %v", unit.Key(), report, err)
	}
	return report.Units[0]
}

// After a person puts an inline policy on a user, the role use read reads
// that one policy and keeps only whether it grants everything, with the
// event it answers; a refused read is a gap naming iam:GetUserPolicy.
// Two writes of one policy on one user keep the newest event's verdict, so
// the issue names the event that last wrote it.
func TestInlinePolicyWrittenTwiceKeepsTheNewestEvent(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	syncOnly(t, h, model.GlobalRegion, serviceRoleUse, KindInventory)
	h.fake.SetInlinePolicy("ops", "break-glass", `{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"*","Resource":"*"}}`)
	for _, after := range []time.Duration{10 * time.Minute, 20 * time.Minute} {
		h.fake.AddEvent(fakeaws.Event{Account: productionAccount, Region: "us-east-1", Name: "PutUserPolicy", Source: "iam.amazonaws.com",
			At: clock.now.Add(after), Principal: "arn:aws:iam::" + productionAccount + ":role/AWSReservedSSO_Admin_01",
			RequestParameters: map[string]any{"userName": "ops", "policyName": "break-glass"}})
	}
	clock.Advance(time.Hour)
	syncOnly(t, h, testRegion, snapshot.ChangeService, KindChanges) // reads the global stream too
	syncOnly(t, h, model.GlobalRegion, serviceRoleUse, KindInventory)
	verdict := exposureResources(t, h, productionAccount)["arn:aws:iam::"+productionAccount+":user/ops#"+inlineAdminKind+"/break-glass"]
	if verdict.Attributes[model.AttrAdmin] != "yes" || verdict.Attributes[model.AttrFindingID] != "added-1-putuserpolicy" {
		t.Fatalf("verdict after two writes = %+v; want yes, answering the newer event", verdict.Attributes)
	}
}

func TestInlinePolicyPutByAPersonIsReadOnce(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	syncOnly(t, h, model.GlobalRegion, serviceRoleUse, KindInventory)
	h.fake.SetInlinePolicy("ops", "break-glass", `{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"*","Resource":"*"}}`)
	h.fake.AddEvent(fakeaws.Event{Account: productionAccount, Region: "us-east-1", Name: "PutUserPolicy", Source: "iam.amazonaws.com",
		At: clock.now.Add(10 * time.Minute), Principal: "arn:aws:iam::" + productionAccount + ":role/AWSReservedSSO_Admin_01",
		RequestParameters: map[string]any{"userName": "ops", "policyName": "break-glass"}})
	clock.Advance(time.Hour)
	syncOnly(t, h, testRegion, snapshot.ChangeService, KindChanges) // reads the global stream too
	syncOnly(t, h, model.GlobalRegion, serviceRoleUse, KindInventory)
	user := "arn:aws:iam::" + productionAccount + ":user/ops"
	verdict := exposureResources(t, h, productionAccount)[user+"#"+inlineAdminKind+"/break-glass"]
	if verdict.Attributes[model.AttrAdmin] != "yes" || verdict.Attributes[model.AttrFindingID] == "" {
		t.Fatalf("inline verdict = %+v; want yes, with the event's ID", verdict.Attributes)
	}
	for key := range verdict.Attributes {
		if !model.AllowedAttribute(key) {
			t.Fatalf("verdict keeps %s", key)
		}
	}
	// A later, harmless policy on the same user keeps the earlier verdict.
	h.fake.SetInlinePolicy("ops", "read-logs", `{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"logs:Get*","Resource":"*"}}`)
	h.fake.AddEvent(fakeaws.Event{Account: productionAccount, Region: "us-east-1", Name: "PutUserPolicy", Source: "iam.amazonaws.com",
		At: clock.now.Add(10 * time.Minute), Principal: "arn:aws:iam::" + productionAccount + ":role/AWSReservedSSO_Admin_01",
		RequestParameters: map[string]any{"userName": "ops", "policyName": "read-logs"}})
	clock.Advance(time.Hour)
	syncOnly(t, h, testRegion, snapshot.ChangeService, KindChanges) // reads the global stream too
	syncOnly(t, h, model.GlobalRegion, serviceRoleUse, KindInventory)
	stored := exposureResources(t, h, productionAccount)
	if stored[user+"#"+inlineAdminKind+"/break-glass"].Attributes[model.AttrAdmin] != "yes" || stored[user+"#"+inlineAdminKind+"/read-logs"].Attributes[model.AttrAdmin] != "no" {
		t.Fatalf("verdicts after a second policy: %+v and %+v; want both kept", stored[user+"#"+inlineAdminKind+"/break-glass"].Attributes,
			stored[user+"#"+inlineAdminKind+"/read-logs"].Attributes)
	}
	// A refused read is a gap that names the action to add.
	h.fake.SetInlinePolicyDenied(true)
	h.fake.AddEvent(fakeaws.Event{Account: productionAccount, Region: "us-east-1", Name: "PutUserPolicy", Source: "iam.amazonaws.com",
		At: clock.now.Add(10 * time.Minute), Principal: "arn:aws:iam::" + productionAccount + ":role/AWSReservedSSO_Admin_01",
		RequestParameters: map[string]any{"userName": "ops", "policyName": "second"}})
	clock.Advance(time.Hour)
	syncOnly(t, h, testRegion, snapshot.ChangeService, KindChanges) // reads the global stream too
	syncOnly(t, h, model.GlobalRegion, serviceRoleUse, KindInventory)
	status := syncStatus(t, h, serviceRoleUse)
	found := false
	for _, gap := range status.Sync.Gaps {
		found = found || gap.Operation == "GetUserPolicy" && gap.Reason == model.GapDenied
	}
	if !found {
		t.Fatalf("role use gaps = %+v; want GetUserPolicy denied", status.Sync.Gaps)
	}
}

// Reading with the host's own credentials, the identity read names the
// reader, so its own calls are never judged as someone else's.
func TestReaderFromTheCallerIdentity(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	syncOnly(t, h, model.GlobalRegion, identityService, KindInventory)
	reader := exposureResources(t, h, productionAccount)[model.ARN("aws", "iam", "", productionAccount, "reader")]
	if reader.Attributes[model.AttrSubject] != "arn:aws:iam::"+productionAccount+":role/versus-reader" {
		t.Fatalf("reader record = %+v; want the caller identity's role", reader.Attributes)
	}
	if got := sessionRole("arn:aws:sts::" + productionAccount + ":assumed-role/team/versus-reader/session-1"); got != "arn:aws:iam::"+productionAccount+":role/team/versus-reader" {
		t.Fatalf("session role = %s", got)
	}
}

// A detector switched off is read off on the run its event triggers, not
// once the feed's stretch settles half an hour later.
func TestDetectorSwitchedOffIsReadAtOnce(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	syncOnly(t, h, testRegion, snapshot.ChangeService, KindChanges)
	syncOnly(t, h, testRegion, serviceGuardDuty, KindInventory)
	status := model.ARN("aws", serviceGuardDuty, testRegion, productionAccount, "status")
	if state := exposureResources(t, h, productionAccount)[status].State; state != findingsOn {
		t.Fatalf("detector before the switch = %q; want on", state)
	}
	h.fake.SetDetectorDisabled(true)
	h.fake.AddEvent(fakeaws.Event{Account: productionAccount, Region: testRegion, Name: "UpdateDetector", Source: "guardduty.amazonaws.com",
		At: clock.now.Add(time.Minute), Principal: "arn:aws:iam::" + productionAccount + ":role/AWSReservedSSO_Admin_01",
		RequestParameters: map[string]any{"detectorId": "d1", "enable": false}})
	clock.Advance(3 * time.Minute)
	syncOnly(t, h, testRegion, snapshot.ChangeService, KindChanges)
	syncOnly(t, h, testRegion, serviceGuardDuty, KindInventory)
	if state := exposureResources(t, h, productionAccount)[status].State; state != findingsOff {
		t.Fatalf("detector three minutes after it was switched off = %q; want off", state)
	}
}

// A GuardDuty detector that exists but is suspended is off.
func TestSuspendedDetectorIsOff(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	h.fake.SetDetectorDisabled(true)
	syncOnly(t, h, testRegion, serviceGuardDuty, KindInventory)
	view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
	if err != nil {
		t.Fatal(err)
	}
	if read := view.ReadIn(serviceGuardDuty, testRegion); read != issues.ReadOffInAWS {
		t.Fatalf("suspended detector read %s; want off in AWS", read)
	}
}

// A key pending deletion: the volumes in its Region that use it, attached
// ones too, are read and named on the key.
func TestPendingKeyNamesTheVolumesUsingIt(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioEstateHubSpoke)
	unit := model.Unit{Account: fakeaws.EstateData, Region: fakeaws.EstateHomeRegion, Service: serviceKMS}
	if _, err := h.collector.sync(context.Background(), target(fakeaws.EstateData, fakeaws.EstateHomeRegion), []Kind{KindPolicy},
		map[string]bool{unit.Key(): true}); err != nil {
		t.Fatal(err)
	}
	pending := model.ARN("aws", "kms", fakeaws.EstateHomeRegion, fakeaws.EstateData, "key/"+fakeaws.EstatePendingKeyID)
	used := exposureResources(t, h, fakeaws.EstateData)[pending].Attributes[model.AttrInUseBy]
	if !strings.Contains(used, fakeaws.EstatePendingKeyAttached) || !strings.Contains(used, fakeaws.EstatePendingKeyVolume) {
		t.Fatalf("pending key in use by %q; want the attached and the detached volume", used)
	}
}

// A Region with more volumes than the read pages through leaves the key's
// use not read past the cap, as a cap gap, not as "not in use".
func TestPendingKeyUseNotReadPastTheVolumeCap(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioEstateHubSpoke)
	h.fake.SetVolumesEndless(true)
	unit := model.Unit{Account: fakeaws.EstateData, Region: fakeaws.EstateHomeRegion, Service: serviceKMS}
	if _, err := h.collector.sync(context.Background(), target(fakeaws.EstateData, fakeaws.EstateHomeRegion), []Kind{KindPolicy},
		map[string]bool{unit.Key(): true}); err != nil {
		t.Fatal(err)
	}
	pending := model.ARN("aws", "kms", fakeaws.EstateHomeRegion, fakeaws.EstateData, "key/"+fakeaws.EstatePendingKeyID)
	key := exposureResources(t, h, fakeaws.EstateData)[pending]
	if !slices.Contains(model.NotReadOperations(key), "DescribeVolumes") {
		t.Fatalf("key not read = %q; want DescribeVolumes", key.Attributes[model.AttrNotRead])
	}
	if !strings.Contains(key.Attributes[model.AttrInUseBy], fakeaws.EstatePendingKeyVolume) {
		t.Fatalf("key in use by %q; want the volume on the first page kept", key.Attributes[model.AttrInUseBy])
	}
	gaps := 0
	statuses, err := h.store.Sync(context.Background(), snapshot.Query{Account: fakeaws.EstateData, Service: serviceKMS})
	if err != nil || len(statuses) == 0 {
		t.Fatalf("statuses = %+v, %v", statuses, err)
	}
	for _, gap := range statuses[0].Sync.Gaps {
		if gap.Operation == "DescribeVolumes" && gap.Reason == model.GapCapped {
			gaps++
		}
	}
	if gaps != 1 {
		t.Fatalf("DescribeVolumes cap gaps = %d; want 1", gaps)
	}
}

// A trail whose home Region is not read has its status read, by its ARN,
// from the first Region that is.
func TestTrailStatusReadFromARegionThatIsRead(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	region := "eu-west-1"
	unit := model.Unit{Account: productionAccount, Region: region, Service: serviceTrails}
	if _, err := h.collector.sync(context.Background(), target(productionAccount, region), []Kind{KindInventory}, map[string]bool{unit.Key(): true}); err != nil {
		t.Fatal(err)
	}
	for _, resource := range trailResources(t, h) {
		if resource.Region == region && resource.Attributes[model.AttrLogging] != "yes" {
			t.Fatalf("trail %s read from %s: logging %q; want yes", resource.ARN, region, resource.Attributes[model.AttrLogging])
		}
	}
}

func trailResources(t *testing.T, h harness) []model.Resource {
	t.Helper()
	result, err := h.store.Resources(context.Background(), snapshot.Query{Account: productionAccount, Service: serviceTrails, Trails: true})
	if err != nil || len(result.Resources) == 0 {
		t.Fatalf("trails = %+v, %v", result.Resources, err)
	}
	return result.Resources
}

// A refused GuardDuty detector status is its own gap, naming the one
// action to add, and never reads as GuardDuty off.
func TestRefusedDetectorStatusIsItsOwnGap(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	h.fake.SetDetectorDenied(true)
	syncOnly(t, h, testRegion, serviceGuardDuty, KindInventory)
	view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
	if err != nil {
		t.Fatal(err)
	}
	if read := view.ReadIn(serviceGuardDuty, testRegion); read == issues.ReadOffInAWS || read == issues.ReadOK {
		t.Fatalf("refused detector status read %s; want not assessed", read)
	}
	var found *model.Gap
	for _, gap := range syncStatus(t, h, serviceGuardDuty).Sync.Gaps {
		if gap.Operation == "GetDetector" {
			found = &gap
		}
	}
	if found == nil || found.Reason != model.GapDenied {
		t.Fatalf("gaps = %+v; want a denied GetDetector gap", syncStatus(t, h, serviceGuardDuty).Sync.Gaps)
	}
	if fix := catalog.FixFor(serviceGuardDuty, found.Operation); len(fix) != 1 || fix[0] != "guardduty:GetDetector" {
		t.Fatalf("fix for a refused detector status = %v; want guardduty:GetDetector alone", fix)
	}
}

// Inspector answering the account as failed is a gap with its cause,
// never "off".
func TestInspectorFailedAccountIsAGap(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	h.fake.SetInspectorFailed(true)
	syncOnly(t, h, testRegion, serviceInspector, KindInventory)
	view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
	if err != nil {
		t.Fatal(err)
	}
	if read := view.ReadIn(serviceInspector, testRegion); read != issues.ReadNotRead {
		t.Fatalf("inspector with a failed account read %s; want not read", read)
	}
}

// A trail read logging keeps its seen-on mark through a refused status
// read, and Security Hub keeps it when its optional data is turned off.
func TestSeenOnSurvivesUnreadStatus(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	securityHub := true
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, WithOptions(func() Options { return Options{SecurityHub: securityHub} }))
	syncOnly(t, h, "us-east-1", serviceTrails, KindInventory)
	syncOnly(t, h, testRegion, serviceSecurityHub, KindInventory)
	h.fake.SetTrailStatusDenied(true)
	securityHub = false
	clock.Advance(25 * time.Hour)
	syncOnly(t, h, "us-east-1", serviceTrails, KindInventory)
	syncOnly(t, h, testRegion, serviceSecurityHub, KindInventory)
	for _, resource := range trailResources(t, h) {
		if resource.Attributes[model.AttrOwnerAccount] == "" && resource.Attributes[model.AttrSeenOn] != "yes" {
			t.Fatalf("trail after a refused status read = %+v; want still seen on", resource.Attributes)
		}
	}
	status := exposureResources(t, h, productionAccount)[model.ARN("aws", serviceSecurityHub, testRegion, productionAccount, "status")]
	if status.State != findingsOptionalOff || status.Attributes[model.AttrSeenOn] != "yes" {
		t.Fatalf("security hub status after optional data off = %+v; want optional off, still seen on", status)
	}
}

// Security Hub with its optional data off asks AWS nothing, so its commit
// never makes its Region read: a facet count there stays unknown. Its
// status record still serves, it names no gap, and the issue rules read it
// as before. With the optional data on, the same unit reads the Region.
func TestSecurityHubOptionalOffReadsNoRegion(t *testing.T) {
	ctx := context.Background()
	expected := []snapshot.ScopeAccount{{Account: productionAccount, Regions: []string{testRegion}}}
	for _, c := range []struct {
		name     string
		optional bool
		read     bool
	}{
		{"optional data off", false, false},
		{"optional data on", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, fakeaws.ScenarioBadDeploy, WithOptions(func() Options { return Options{SecurityHub: c.optional} }))
			syncOnly(t, h, testRegion, serviceSecurityHub, KindInventory)
			status := syncStatus(t, h, serviceSecurityHub)
			if status.Sync.State != model.SyncOK || !status.HasData || len(status.Sync.Gaps) != 0 {
				t.Fatalf("security hub unit = %+v; want committed with no gap", status)
			}
			coverage, err := h.store.RegionCoverage(ctx, expected)
			if err != nil {
				t.Fatal(err)
			}
			states := coverage[testRegion]
			if len(states) != 1 || (states[0].Read != snapshot.AccountNotRead) != c.read {
				t.Fatalf("%s coverage = %+v; want read %v", testRegion, states, c.read)
			}
			if c.read {
				return
			}
			if states[0].InventoryComplete {
				t.Errorf("%s coverage = %+v; want inventory not complete", testRegion, states)
			}
			hub := exposureResources(t, h, productionAccount)[model.ARN("aws", serviceSecurityHub, testRegion, productionAccount, "status")]
			if hub.State != findingsOptionalOff {
				t.Errorf("security hub status = %+v; want optional off", hub)
			}
			view, err := issues.NewSnapshotSource(h.store).View(ctx, productionAccount)
			if err != nil {
				t.Fatal(err)
			}
			if read := view.ReadIn(serviceSecurityHub, testRegion); read != issues.ReadOK {
				t.Errorf("security hub read %s for the issue rules; want ok", read)
			}
		})
	}
}

// Security Hub gathering its findings in another Region reads its status
// once a day. Within the day the unit commits its stored status and asks AWS
// nothing, so that commit is no read of its Region: a Region read before and
// since turned off is off, not read through the stored status.
func TestSecurityHubStoredStatusReadsNoRegion(t *testing.T) {
	ctx := context.Background()
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioEstateHubSpoke, clock, WithOptions(func() Options { return Options{SecurityHub: true} }))
	account, home := fakeaws.EstateData, fakeaws.EstateHomeRegion
	hub := model.Unit{Account: account, Region: home, Service: serviceSecurityHub}
	run := func() UnitReport {
		t.Helper()
		report, err := h.collector.sync(ctx, target(account, home, fakeaws.EstateAggregationRegion), []Kind{KindInventory},
			map[string]bool{hub.Key(): true})
		if err != nil || len(report.Units) != 1 {
			t.Fatalf("security hub run = %+v, %v", report, err)
		}
		return report.Units[0]
	}
	expected := []snapshot.ScopeAccount{{Account: account, Regions: []string{home}}}
	if report := run(); report.Calls != 1 || report.Outcome != OutcomeCommitted {
		t.Fatalf("security hub first run = %+v; want the aggregator list only", report)
	}
	coverage, err := h.store.RegionCoverage(ctx, expected)
	if err != nil {
		t.Fatal(err)
	}
	if states := coverage[home]; len(states) != 1 || states[0].Read == snapshot.AccountNotRead {
		t.Fatalf("%s after the status read = %+v; want read", home, states)
	}

	// The Region is turned off; the hub's status is still fresh.
	if err := h.store.RecordFailure(model.Unit{Account: account, Region: home, Service: serviceKMS}, awsauth.ErrRegionDisabled.Error()); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Hour)
	if report := run(); report.Calls != 0 || report.Outcome != OutcomeCommitted {
		t.Fatalf("security hub within the day = %+v; want the stored status committed, no call", report)
	}
	if coverage, err = h.store.RegionCoverage(ctx, expected); err != nil {
		t.Fatal(err)
	}
	// The stored status is no read of the Region, so the Region is off:
	// it has nothing to read and is left out, never a not read Region.
	if states, listed := coverage[home]; listed {
		t.Fatalf("%s after the stored status = %+v; want left out, the Region is off", home, states)
	}
}

// A budget that stops GuardDuty's medium count reads capped, and the last
// count stands rather than a smaller one.
func TestStoppedMediumCountIsCapped(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, WithOptions(func() Options { return Options{CallBudgets: DefaultCallBudgets()} }))
	syncOnly(t, h, testRegion, serviceGuardDuty, KindInventory)
	hygiene := model.ARN("aws", serviceGuardDuty, testRegion, productionAccount, "hygiene")
	before := exposureResources(t, h, productionAccount)[hygiene]
	h.fake.SetGuardDutyFindings(40000)
	clock.Advance(25 * time.Hour)
	syncOnly(t, h, testRegion, serviceGuardDuty, KindInventory)
	after, ok := exposureResources(t, h, productionAccount)[hygiene]
	if !ok || after.Attributes[model.AttrFindingCount] != before.Attributes[model.AttrFindingCount] {
		t.Fatalf("hygiene count after a stopped read = %+v; want the last count %+v kept", after.Attributes, before.Attributes)
	}
	capped := false
	for _, gap := range syncStatus(t, h, serviceGuardDuty).Sync.Gaps {
		capped = capped || gap.Reason == model.GapCapped && gap.Operation == "ListFindings"
	}
	if !capped {
		t.Fatal("a stopped medium count is not capped")
	}
}

// The principal class is the same on every read of a finding whose
// principal names both an account and a provider.
func TestPrincipalClassIsStable(t *testing.T) {
	principal := map[string]string{"Federated": "accounts.google.com", "AWS": "arn:aws:iam::555500007777:root", "Service": "glue.amazonaws.com"}
	for range 50 {
		if class, account := principalClassOf(principal, nil, false); class != "account" || account != "555500007777" {
			t.Fatalf("class %s %s; want the account", class, account)
		}
	}
}
