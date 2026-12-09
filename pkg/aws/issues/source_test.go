package issues

import (
	"context"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// The snapshot source reads each unit per Region, answers a Region from a
// service's global read, and dates the view by its latest committed read.
func TestSnapshotSourceReadsPerRegionWithAsOf(t *testing.T) {
	committed := time.Date(2026, 11, 25, 8, 30, 0, 0, time.UTC)
	now := committed
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return now }))
	bucket := model.Resource{ARN: "arn:aws:s3:::docs-site", Service: "s3", Type: "bucket", Account: testAccount, Region: "eu-west-1", Name: "docs-site"}
	if _, err := store.Commit(model.Unit{Account: testAccount, Region: "eu-west-1", Service: "s3"}, snapshot.Candidate{Resources: []model.Resource{bucket}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Commit(model.Unit{Account: testAccount, Region: model.GlobalRegion, Service: "iam"}, snapshot.Candidate{}); err != nil {
		t.Fatal(err)
	}
	now = committed.Add(5 * time.Minute)
	if err := store.RecordFailure(model.Unit{Account: testAccount, Region: "us-east-1", Service: "s3"}, "denied"); err != nil {
		t.Fatal(err)
	}
	view, err := NewSnapshotSource(store).View(context.Background(), testAccount)
	if err != nil {
		t.Fatal(err)
	}
	if !view.AsOf().Equal(committed) {
		t.Fatalf("as of = %s, want the commit time %s", view.AsOf(), committed)
	}
	for _, check := range []struct {
		service, region string
		want            Read
	}{
		{"s3", "eu-west-1", ReadOK},
		{"s3", "us-east-1", ReadNotRead},
		{"s3", "", ReadNotRead},
		{"iam", "eu-west-1", ReadOK},
		{"iam", "", ReadOK},
		{"lambda", "eu-west-1", ReadNotRead},
	} {
		if got := view.ReadIn(check.service, check.region); got != check.want {
			t.Fatalf("read of %s in %q = %s, want %s", check.service, check.region, got, check.want)
		}
	}
	if regions := view.Regions(); len(regions) != 2 || regions[0] != "eu-west-1" || regions[1] != "us-east-1" {
		t.Fatalf("regions = %v", regions)
	}
}

// The source reads a bucket's resource-policy grants into the view's
// relations, keeps the policy entries out of the resources, and labels
// every account a relation names; without a labeler the view says the
// labels were not read.
func TestSnapshotSourceReadsRelationsAndLabels(t *testing.T) {
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return start }))
	role := model.Resource{ARN: "arn:aws:iam::" + testAccount + ":role/deploy", Service: "iam", Type: "role", Account: testAccount, Region: model.GlobalRegion,
		Name: "deploy", Relations: []model.Relation{{Type: model.RelationTrusts, Target: "arn:aws:iam::999900000000:root", Kind: model.RelationKindMayAccess}}}
	if _, err := store.Commit(model.Unit{Account: testAccount, Region: model.GlobalRegion, Service: "iam"}, snapshot.Candidate{Resources: []model.Resource{role}}); err != nil {
		t.Fatal(err)
	}
	bucket := model.Resource{ARN: "arn:aws:s3:::docs-site", Service: "s3", Type: "bucket", Account: testAccount, Region: "eu-west-1", Name: "docs-site"}
	grant := model.Resource{ARN: "arn:aws:s3:::docs-site/policy", Service: "s3", Type: model.ResourcePolicyType, Account: testAccount, Region: "eu-west-1",
		Name: "docs-site", Attributes: map[string]string{model.AttrSubject: bucket.ARN},
		Relations: []model.Relation{{Type: model.RelationMayAccess, Target: "888800000000", Kind: model.RelationKindMayAccess, Access: model.AccessRead}}}
	if _, err := store.Commit(model.Unit{Account: testAccount, Region: "eu-west-1", Service: "s3"}, snapshot.Candidate{Resources: []model.Resource{bucket, grant}}); err != nil {
		t.Fatal(err)
	}
	labeler := func(context.Context) (func(string) AccountLabel, error) {
		return func(account string) AccountLabel {
			if account == "999900000000" {
				return AccountLabel{Label: "known", Name: "vendor"}
			}
			return AccountLabel{Label: "unknown"}
		}, nil
	}
	view, err := NewSnapshotSource(store, WithLabeler(labeler)).View(context.Background(), testAccount)
	if err != nil {
		t.Fatal(err)
	}
	for _, resource := range view.Resources() {
		if resource.Type == model.ResourcePolicyType {
			t.Fatalf("a policy entry is listed as a resource: %+v", resource)
		}
	}
	grants := view.Relations(model.RelationMayAccess)
	if len(grants) != 1 || grants[0].From != bucket.ARN || grants[0].Relation.Target != "888800000000" {
		t.Fatalf("grants = %+v; want the bucket's grant to 888800000000", grants)
	}
	if trusts := view.Relations(model.RelationTrusts); len(trusts) != 1 || trusts[0].From != role.ARN {
		t.Fatalf("trusts = %+v", trusts)
	}
	if label, ok := view.AccountLabel("999900000000"); !ok || label.Label != "known" || label.Name != "vendor" {
		t.Fatalf("label of the trusted account = %+v, %v", label, ok)
	}
	if label, ok := view.AccountLabel("777700000000"); !ok || label.Label != "unknown" {
		t.Fatalf("an account the relations do not name = %+v, %v; want unknown", label, ok)
	}
	unlabelled, _ := NewSnapshotSource(store).View(context.Background(), testAccount)
	if _, ok := unlabelled.AccountLabel("999900000000"); ok {
		t.Fatal("a view without a labeler claims labels")
	}
}

// A view is read-only: changing what it returned, or what it was built
// from, never changes the view.
func TestViewFieldsAreCopies(t *testing.T) {
	data := ViewData{
		Account:        testAccount,
		Resources:      []model.Resource{{ARN: "arn:aws:s3:::a", Tags: map[string]string{"k": "v"}, Relations: []model.Relation{{Type: model.RelationTrusts, Target: "1"}}}},
		Labels:         map[string]AccountLabel{"1": {Label: "known"}},
		SecurityGroups: []SecurityGroup{{ARN: "sg-1", VPC: "vpc-1", Rules: []PortRule{{Protocol: "tcp", FromPort: 22, ToPort: 22, CIDR: "0.0.0.0/0"}}}},
		NetworkACLs:    []NetworkACL{{ARN: "acl-1", VPC: "vpc-1", Subnets: []string{"subnet-1"}, Entries: []PortRule{{Protocol: "all", Deny: true}}}},
		RouteTables:    []RouteTable{{ARN: "rtb-main", VPC: "vpc-1", Main: true, InternetGateway: true}, {ARN: "rtb-private", VPC: "vpc-1", Subnets: []string{"subnet-2"}}},
	}
	view := NewView(data)
	data.Resources[0].Tags["k"] = "changed"
	data.Labels["1"] = AccountLabel{Label: "unknown"}
	data.SecurityGroups[0].Rules[0].FromPort = 0
	view.Resources()[0].Relations[0].Target = "changed"
	view.SecurityGroups()[0].Rules[0].CIDR = "changed"
	view.NetworkACLs()[0].Subnets[0] = "changed"
	view.RouteTables()[0].Main = false
	if view.Resources()[0].Tags["k"] != "v" || view.Resources()[0].Relations[0].Target != "1" {
		t.Fatalf("resources changed through a copy: %+v", view.Resources()[0])
	}
	if label, _ := view.AccountLabel("1"); label.Label != "known" {
		t.Fatalf("labels changed through the data: %+v", label)
	}
	if rule := view.SecurityGroups()[0].Rules[0]; rule.FromPort != 22 || rule.CIDR != "0.0.0.0/0" {
		t.Fatalf("security group rules changed through a copy: %+v", rule)
	}
	if view.NetworkACLs()[0].Subnets[0] != "subnet-1" {
		t.Fatal("network ACL subnets changed through a copy")
	}
	if table, ok := view.RouteTableFor("vpc-1", "subnet-9"); !ok || table.ARN != "rtb-main" || !table.InternetGateway {
		t.Fatalf("a subnet with no association = %+v, %v; want the main table", table, ok)
	}
	if table, ok := view.RouteTableFor("vpc-1", "subnet-2"); !ok || table.ARN != "rtb-private" {
		t.Fatalf("an associated subnet = %+v, %v; want its own table", table, ok)
	}
	if _, ok := view.RouteTableFor("vpc-2", "subnet-1"); ok {
		t.Fatal("a VPC with no table read answered one")
	}
}

// A unit's last try is its latest attempt, commit or confirmation, so a
// refused read that committed nothing still has one; a unit never tried
// has none.
func TestCheckedTimesOfTakesEachUnitsLatestTry(t *testing.T) {
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	unit := func(service, region string) model.Unit {
		return model.Unit{Account: testAccount, Region: region, Service: service}
	}
	got := CheckedTimesOf([]snapshot.UnitStatus{
		{Unit: unit("s3", "eu-west-1"), Sync: model.SyncState{State: model.SyncFailed, AttemptedAt: at(7)}, CommittedAt: at(1)},
		{Unit: unit("ec2", "eu-west-1"), Sync: model.SyncState{State: model.SyncOK, AttemptedAt: at(2)}, CommittedAt: at(2), VerifiedAt: at(9)},
		{Unit: unit("iam", model.GlobalRegion), Sync: model.SyncState{State: model.SyncPending}},
	})
	want := map[ReadKey]time.Time{{Service: "s3", Region: "eu-west-1"}: at(7), {Service: "ec2", Region: "eu-west-1"}: at(9)}
	if len(got) != len(want) {
		t.Fatalf("checked times %v; want %v", got, want)
	}
	for key, at := range want {
		if !got[key].Equal(at) {
			t.Fatalf("checked time of %v = %v; want %v", key, got[key], at)
		}
	}
}

// When a refused read was last tried: its own unit, else its global one;
// with no Region, the service's latest try anywhere; a read with no time
// of its own takes the account's latest try.
func TestCheckedAtFallsBackToTheAccountsLatestTry(t *testing.T) {
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	view := NewView(ViewData{Account: testAccount, CheckedAt: map[ReadKey]time.Time{
		{Service: "s3", Region: "eu-west-1"}:         at(1),
		{Service: "s3", Region: "us-east-1"}:         at(3),
		{Service: "iam", Region: model.GlobalRegion}: at(2),
		{Service: "ec2", Region: "eu-west-1"}:        at(5),
	}})
	for name, tc := range map[string]struct {
		service, region string
		want            time.Time
	}{
		"its own unit":                  {"s3", "eu-west-1", at(1)},
		"its global unit":               {"iam", "eu-west-1", at(2)},
		"latest in any Region":          {"s3", "", at(3)},
		"no time: the account's latest": {"rds", "eu-west-1", at(5)},
		"no time anywhere for service":  {"rds", "", at(5)},
	} {
		if got := view.checkedAt(tc.service, tc.region); !got.Equal(tc.want) {
			t.Errorf("%s: checkedAt(%s, %q) = %v; want %v", name, tc.service, tc.region, got, tc.want)
		}
	}
	if got := NewView(ViewData{Account: testAccount}).checkedAt("s3", "eu-west-1"); !got.IsZero() {
		t.Errorf("a view with no tries: checkedAt = %v; want zero", got)
	}
}

// Under a licence, a read the licensed collector was refused stays a
// refusal for the rules even when the default organization holds data for
// it: the rule is not assessed there, waits on the user, and its fix asks
// for the permission.
func TestSnapshotSourceKeepsALicensedRefusalOverInheritedData(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	provider := storage.NewMemory()
	unit := model.Unit{Account: testAccount, Region: "us-east-1", Service: "ec2"}
	down := model.Resource{ARN: "arn:aws:ec2:us-east-1:" + testAccount + ":instance/i-1", Service: "ec2", Type: "instance", Account: testAccount,
		Region: "us-east-1", Name: "i-1", State: "down"}
	community := snapshot.New(provider, tenancy.DefaultOrgScope(), snapshot.WithClock(clock))
	if _, err := community.Commit(unit, snapshot.Candidate{Resources: []model.Resource{down}}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	licensed := snapshot.New(provider, tenancy.NewOrgScope("licensed-org", tenancy.DefaultOrgID), snapshot.WithClock(clock))
	if err := licensed.RecordFailure(unit, "denied"); err != nil {
		t.Fatal(err)
	}
	view, err := NewSnapshotSource(licensed).View(context.Background(), testAccount)
	if err != nil {
		t.Fatal(err)
	}
	if read := view.ReadIn("ec2", "us-east-1"); read != ReadNotRead {
		t.Fatalf("licensed read of ec2 = %s; want not read", read)
	}
	assessed := AssessWhere(instanceDownRule{}, view, "us-east-1")
	if assessed.Assessment != AssessNotAssessed || !assessed.WaitsOnUser || !assessed.WaitsSeenAt.Equal(now) {
		t.Fatalf("instance rule under the licence = %+v; want not assessed, waiting on the user since %v", assessed, now)
	}
}
