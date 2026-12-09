package collect

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/graph"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// exposureResources reads every stored record of the account, settings
// and policy entries included, by ARN.
func exposureResources(t *testing.T, h harness, account string) map[string]model.Resource {
	t.Helper()
	result, err := h.store.Resources(context.Background(), snapshot.Query{Account: account, PolicyEntries: true})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]model.Resource{}
	for _, resource := range result.Resources {
		out[resource.ARN] = resource
	}
	return out
}

// The exposure reads keep what the rules follow, as AWS answers it: each
// security group's inbound rules, whether a route table sends traffic to
// an internet gateway, the network ACL's entries and the subnets it
// covers, an internet-facing load balancer's listeners, the bucket blocks
// of the bucket and the account with AWS's policy verdict, an ACL read
// only where public ACLs count, the cluster endpoint's public ranges and
// an API's routes that need no authentication.
func TestExposureReadsKeepWhatTheRulesFollow(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	mustSync(t, h, target(productionAccount), KindHealth, KindInventory, KindPolicy)
	got := exposureResources(t, h, productionAccount)
	arn := func(service, resource string) string {
		return model.ARN("aws", service, testRegion, productionAccount, resource)
	}
	checks := []struct {
		arn, key, want string
	}{
		{arn("ec2", "security-group/"+fakeaws.WorldAdminGroup), model.AttrIngress, "in 0 allow tcp 22 22 0.0.0.0/0"},
		{arn("ec2", "route-table/rtb-0a1b2c3d"), model.AttrIGWRoute, "yes"},
		{arn("ec2", "route-table/rtb-0a1b2c3d"), model.AttrIGWRoute6, "no"},
		{arn("ec2", "network-acl/acl-0a1b2c3d"), model.AttrEntries,
			"in 100 allow all -1 -1 0.0.0.0/0; in 32767 deny all -1 -1 0.0.0.0/0; out 100 allow all -1 -1 0.0.0.0/0; out 32767 deny all -1 -1 0.0.0.0/0"},
		{arn("ec2", "network-acl/acl-0a1b2c3d"), model.AttrDefault, "yes"},
		{arn("elasticloadbalancing", "listener/app/versus/50dc6c495c0c9188/0a0a0a0a0a0a0a0a"), model.AttrPort, "80"},
		{model.ARN("aws", "s3", "", "", fakeaws.WorldPublicBucket), model.AttrBucketBlock, "none"},
		{model.ARN("aws", "s3", "", "", fakeaws.WorldPublicBucket), model.AttrAccountBlock, "none"},
		{model.ARN("aws", "s3", "", "", fakeaws.WorldPublicBucket), model.AttrPolicyPublic, "yes"},
		{model.ARN("aws", "s3", "", "", fakeaws.WorldPublicBucket), model.AttrPublicGrants, "none"},
		{model.ARN("aws", "s3", "", "", fakeaws.WorldPublicBucket), model.AttrWebsite, "no"},
		{model.ARN("aws", "s3", "", "", fakeaws.WorldPrivateBucket), model.AttrBucketBlock, "BlockPublicAcls,IgnorePublicAcls,BlockPublicPolicy,RestrictPublicBuckets"},
		{model.ARN("aws", "s3", "", "", fakeaws.WorldPrivateBucket), model.AttrPublicGrants, ""},
		{model.ARN("aws", "s3", "", "", fakeaws.WorldPrivateBucket), model.AttrWebsite, ""},
		{arn("eks", "cluster/versus-eks"), model.AttrEndpointPublic, "yes"},
		{arn("eks", "cluster/versus-eks"), model.AttrPublicCIDRs, "0.0.0.0/0"},
		{model.ARN("aws", "apigateway", testRegion, "", "/restapis/abc123#auth"), model.AttrAuth, "required"},
		{model.ARN("aws", "apigateway", testRegion, "", "/restapis/abc123#auth"), model.AttrOpenRouteCount, "0"},
	}
	for _, check := range checks {
		resource, ok := got[check.arn]
		if !ok {
			t.Errorf("no record %s", check.arn)
			continue
		}
		if value := resource.Attributes[check.key]; value != check.want {
			t.Errorf("%s %s = %q; want %q", check.arn, check.key, value, check.want)
		}
	}
	acl := got[arn("ec2", "network-acl/acl-0a1b2c3d")]
	if subnets := attachedTargets(acl); subnets != arn("ec2", "subnet/"+fakeaws.WorldSubnet) {
		t.Errorf("network ACL covers %q; want the world subnet", subnets)
	}
	for _, resource := range got {
		switch {
		case resource.Attributes[model.AttrKind] == firstPassKind:
			// The capped reads' first-pass records.
		case resource.Service == serviceFunctionURLs && resource.Attributes[model.AttrAuth] != "none":
			t.Errorf("function URL record %s says %q; the world's functions have no URL", resource.ARN, resource.Attributes[model.AttrAuth])
		case resource.Service == servicePublicImages || resource.Service == serviceDBSnapshots:
			t.Errorf("unexpected share record %s: the world shares nothing, and another account's public snapshot is not ours", resource.ARN)
		}
	}
	if url := got[arn("lambda", "function:"+fakeaws.WorldFunction)+"#url"]; url.Attributes[model.AttrAuth] != "none" || url.Type != model.SettingType {
		t.Errorf("the world function's URL answer = %+v; want a setting record saying it has none", url)
	}
	// The read-only listing never shows a setting record as inventory.
	plain, err := h.store.Resources(context.Background(), snapshot.Query{Account: productionAccount})
	if err != nil {
		t.Fatal(err)
	}
	for _, resource := range plain.Resources {
		if resource.Type == model.SettingType {
			t.Fatalf("the inventory lists setting record %s", resource.ARN)
		}
	}
}

func attachedTargets(resource model.Resource) string {
	var out []string
	for _, relation := range resource.Relations {
		if relation.Type == model.RelationAttachedTo {
			out = append(out, relation.Target)
		}
	}
	return strings.Join(out, ",")
}

// oldS3Policy answers the account block, ACL and website reads as AWS
// answers a reader whose policy predates them, and counts the ACL calls.
type oldS3Policy struct {
	next http.RoundTripper
	mu   sync.Mutex
	acl  int
}

func (policy *oldS3Policy) RoundTrip(request *http.Request) (*http.Response, error) {
	query := request.URL.Query()
	control := strings.Contains(request.URL.Host, "s3-control")
	if !control && !query.Has("acl") && !query.Has("website") {
		return policy.next.RoundTrip(request)
	}
	if query.Has("acl") {
		policy.mu.Lock()
		policy.acl++
		policy.mu.Unlock()
	}
	body := `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`
	if control {
		body = `<ErrorResponse><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error></ErrorResponse>`
	}
	return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Request: request,
		Header: http.Header{"Content-Type": {"application/xml"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// An install whose reader policy predates the account block, ACL and
// website reads still commits the bucket list: the S3 read carries the
// denials as gaps naming the permissions to add, the ACL is asked once a
// run and not per bucket, nothing is logged at the default level, and the
// buckets keep no public verdict.
func TestOldReaderPolicyBucketReadsAreGapsNotFailures(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	old := &oldS3Policy{next: fake.HTTPClient().Transport}
	var mu sync.Mutex
	var lines []string
	logf := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, format)
	}
	h := newHarness(t, fakeaws.ScenarioBadDeploy, WithHTTPClient(&http.Client{Transport: old}), WithLogger(logf))
	h.fake = fake
	for range 3 {
		mustSync(t, h, target(productionAccount), KindInventory)
	}
	units, err := h.store.Sync(context.Background(), snapshot.Query{Account: productionAccount, Service: "s3"})
	if err != nil {
		t.Fatal(err)
	}
	if len(units) != 1 || units[0].Sync.State != model.SyncOK {
		t.Fatalf("s3 units = %+v; want one committed read", units)
	}
	operations := map[string]model.GapReason{}
	for _, gap := range units[0].Sync.Gaps {
		operations[gap.Operation] = gap.Reason
	}
	if operations["GetAccountPublicAccessBlock"] != model.GapDenied || operations["GetBucketAcl"] != model.GapDenied {
		t.Fatalf("s3 gaps = %+v; want the account block and the ACL denied", units[0].Sync.Gaps)
	}
	if old.acl != 3 {
		t.Fatalf("three runs asked for an ACL %d times; want once a run", old.acl)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, line := range lines {
		if strings.Contains(line, "failed") {
			t.Fatalf("a denied detail read logged %q; the coverage page names it, the log does not", line)
		}
	}
	got := exposureResources(t, h, productionAccount)
	public := got[model.ARN("aws", "s3", "", "", fakeaws.WorldPublicBucket)]
	if public.Attributes[model.AttrAccountBlock] != "" || public.Attributes[model.AttrPublicGrants] != "" {
		t.Fatalf("the public bucket kept %v; an unread block or ACL must stay unread", public.Attributes)
	}
}

// The policy helpers read what a grant to anyone means: an unconditional
// pull is public, one narrowed to an organization is not, and one under a
// condition we do not judge is conditional.
func TestAnyoneMayPull(t *testing.T) {
	for name, tc := range map[string]struct{ document, want string }{
		"anyone":       {`{"Statement":[{"Effect":"Allow","Principal":"*","Action":["ecr:BatchGetImage","ecr:GetDownloadUrlForLayer"]}]}`, "yes"},
		"organization": {`{"Statement":[{"Effect":"Allow","Principal":"*","Action":"ecr:BatchGetImage","Condition":{"StringEquals":{"aws:PrincipalOrgID":"o-a1b2c3d4e5"}}}]}`, "no"},
		"endpoint":     {`{"Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"ecr:*","Condition":{"StringEquals":{"aws:SourceVpce":"vpce-0a"}}}]}`, "conditional"},
		"push only":    {`{"Statement":[{"Effect":"Allow","Principal":"*","Action":"ecr:PutImage"}]}`, "no"},
		"named":        {`{"Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::123400000004:root"},"Action":"ecr:BatchGetImage"}]}`, "no"},
		"denied":       {`{"Statement":[{"Effect":"Deny","Principal":"*","Action":"ecr:BatchGetImage"}]}`, "no"},
	} {
		if got := anyoneMay(tc.document, pullActions); got != tc.want {
			t.Errorf("%s: anyoneMay = %q; want %q", name, got, tc.want)
		}
	}
}

// A Region with more manual database snapshots than one run reads rotates
// through them: the first run names the rest as capped, never as clear;
// each run reads the next ones, inside its budget; a snapshot not read this
// run keeps its last answer; and after ceil(250 / 100) = 3 runs every
// snapshot is answered, the read is complete, and the one shared with
// everyone is kept.
//
// The run's detail budget (60 here, under the cap) does not cut the window
// short: the rotated reads are bounded by their own cap, so the budget's
// per-operation window never skips a snapshot the rotation counts as read.
func TestManySnapshotsRotateToAComplete(t *testing.T) {
	const total = 250
	h := newHarness(t, fakeaws.ScenarioBadDeploy, WithOptions(func() Options {
		return Options{CallBudgets: map[string]int{SourceInventory: 60}}
	}))
	h.fake.SetDBSnapshots(total)
	only := map[string]bool{model.Unit{Account: productionAccount, Region: testRegion, Service: serviceDBSnapshots}.Key(): true}
	answeredBy := func() int {
		count := 0
		for _, resource := range exposureResources(t, h, productionAccount) {
			if resource.Service == serviceDBSnapshots && resource.Type == model.SettingType && resource.Attributes[model.AttrPublic] != "" {
				count++
			}
		}
		return count
	}
	for run := 1; run <= 3; run++ {
		before := h.fake.TotalRequests()
		report, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, only)
		if err != nil {
			t.Fatal(err)
		}
		// Three pages of snapshots, one empty cluster page and at most
		// the cap of attribute reads.
		if sent := h.fake.TotalRequests() - before; sent != 4+maxSnapshotReads || sent > inventoryCallBudget {
			t.Fatalf("run %d sent %d requests; want %d, inside the budget of %d", run, sent, 4+maxSnapshotReads, inventoryCallBudget)
		}
		if len(report.Units) != 1 || report.Units[0].Outcome != OutcomeCommitted {
			t.Fatalf("run %d = %+v", run, report.Units)
		}
		state := syncState(t, h, productionAccount, serviceDBSnapshots)
		want := min(run*maxSnapshotReads, total)
		if got := answeredBy(); got != want {
			t.Fatalf("after run %d, %d snapshots answered; want %d", run, got, want)
		}
		capped := false
		for _, gap := range state.Gaps {
			capped = capped || gap.Reason == model.GapCapped && gap.Seen == want && gap.Total == total
		}
		if run < 3 && !capped {
			t.Fatalf("run %d gaps = %+v; want capped at %d of %d", run, state.Gaps, want, total)
		}
		if run == 3 && (len(state.Gaps) != 0 || state.State != model.SyncOK) {
			t.Fatalf("after three runs the read = %+v; want complete", state)
		}
	}
	shared := exposureResources(t, h, productionAccount)[model.ARN("aws", "rds", testRegion, productionAccount, "snapshot:"+fakeaws.WorldDBSnapshot(0))+"#share"]
	if shared.Attributes[model.AttrPublic] != "yes" {
		t.Fatalf("the snapshot shared with everyone was not kept: %+v", shared)
	}
}

// A route table reaches the internet, per family, only through its default
// route to an internet gateway while that route is active: a blackhole
// carries nothing, an egress-only gateway takes no inbound traffic, and a
// narrower route reaches only part of the internet.
func TestInternetRoutesPerFamily(t *testing.T) {
	route := func(v4, v6, gateway string, state ec2types.RouteState) ec2types.Route {
		out := ec2types.Route{State: state}
		if v4 != "" {
			out.DestinationCidrBlock = aws.String(v4)
		}
		if v6 != "" {
			out.DestinationIpv6CidrBlock = aws.String(v6)
		}
		if strings.HasPrefix(gateway, "eigw-") {
			out.EgressOnlyInternetGatewayId = aws.String(gateway)
		} else {
			out.GatewayId = aws.String(gateway)
		}
		return out
	}
	for name, tc := range map[string]struct {
		routes     []ec2types.Route
		ipv4, ipv6 string
	}{
		"both defaults":     {[]ec2types.Route{route("0.0.0.0/0", "", "igw-1", ec2types.RouteStateActive), route("", "::/0", "igw-1", ec2types.RouteStateActive)}, "yes", "yes"},
		"blackhole default": {[]ec2types.Route{route("0.0.0.0/0", "", "igw-1", ec2types.RouteStateBlackhole)}, "no", "no"},
		"narrower route":    {[]ec2types.Route{route("203.0.113.0/24", "", "igw-1", ec2types.RouteStateActive)}, "partial", "no"},
		"egress only":       {[]ec2types.Route{route("", "::/0", "eigw-1", ec2types.RouteStateActive)}, "no", "no"},
		"local and NAT":     {[]ec2types.Route{route("10.0.0.0/16", "", "local", ec2types.RouteStateActive)}, "no", "no"},
	} {
		if ipv4, ipv6 := internetRoutes(tc.routes); ipv4 != tc.ipv4 || ipv6 != tc.ipv6 {
			t.Errorf("%s: internet routes %s/%s; want %s/%s", name, ipv4, ipv6, tc.ipv4, tc.ipv6)
		}
	}
}

// A dual-stack load balancer, with or without a public IPv4 address, takes
// IPv6 clients: the read marks it so from DescribeLoadBalancers, marks the
// one without public IPv4 as having no public IPv4 address, and leaves an
// IPv4-only one unmarked.
func TestDualStackLoadBalancer(t *testing.T) {
	arn := arnOf("elasticloadbalancing", "loadbalancer/"+fakeaws.WorldLoadBalancerID)
	for addressType, want := range map[string]struct{ ipv6, publicIP string }{"ipv4": {"", ""}, "dualstack": {"yes", ""},
		"dualstack-without-public-ipv4": {"yes", "no"}} {
		h := newHarness(t, fakeaws.ScenarioBadDeploy)
		h.fake.SetWorldLoadBalancerAddressType(addressType)
		mustSync(t, h, target(productionAccount), KindHealth)
		balancer, ok := resourcesByARN(t, h, productionAccount)[arn]
		if !ok {
			t.Fatalf("%s: the load balancer was not read", addressType)
		}
		if got := balancer.Attributes[model.AttrIPv6]; got != want.ipv6 {
			t.Errorf("%s: ipv6 = %q; want %q", addressType, got, want.ipv6)
		}
		if got := balancer.Attributes[model.AttrPublicIP]; got != want.publicIP {
			t.Errorf("%s: public_ip = %q; want %q", addressType, got, want.publicIP)
		}
	}
}

// An Elastic IP on a secondary private address makes the interface public,
// as one on its primary address does.
func TestSecondaryAddressPublicIP(t *testing.T) {
	secondary := ec2types.NetworkInterface{PrivateIpAddresses: []ec2types.NetworkInterfacePrivateIpAddress{
		{PrivateIpAddress: aws.String("10.0.1.10"), Primary: aws.Bool(true)},
		{PrivateIpAddress: aws.String("10.0.1.11"), Association: &ec2types.NetworkInterfaceAssociation{PublicIp: aws.String("198.51.100.9")}},
	}}
	if !interfaceHasPublicIP(secondary) {
		t.Fatal("an Elastic IP on a secondary address was not seen")
	}
	if interfaceHasPublicIP(ec2types.NetworkInterface{PrivateIpAddresses: secondary.PrivateIpAddresses[:1]}) {
		t.Fatal("an interface with no public address read as public")
	}
}

// The actions a bucket policy lets anyone do, with no narrowing condition,
// are kept as written, lower case.
func TestAnyoneActions(t *testing.T) {
	for name, tc := range map[string]struct{ document, want string }{
		"get object": {`{"Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::site/*"}]}`, "s3:getobject"},
		"get and list": {`{"Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":["s3:GetObject","s3:ListBucket"]}]}`,
			"s3:getobject,s3:listbucket"},
		"organization only": {`{"Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Condition":{"StringEquals":{"aws:PrincipalOrgID":"o-a1b2c3d4e5"}}}]}`, ""},
		"named account":     {`{"Statement":[{"Effect":"Allow","Principal":{"AWS":"123400000004"},"Action":"s3:GetObject"}]}`, ""},
	} {
		if got := anyoneActions(tc.document); got != tc.want {
			t.Errorf("%s: anyoneActions = %q; want %q", name, got, tc.want)
		}
	}
}

// With 5,000 manual database snapshots the first run reads 100; when one
// is then made public, the stored ModifyDBSnapshotAttribute change makes
// the next run read it first and report it, and none of the 5,000 share
// records is a Topology node.
func TestSnapshotMadePublicIsReadNextRun(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetDBSnapshots(5000)
	only := map[string]bool{model.Unit{Account: productionAccount, Region: testRegion, Service: serviceDBSnapshots}.Key(): true}
	if _, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, only); err != nil {
		t.Fatal(err)
	}
	const index = 4321
	name := fakeaws.WorldDBSnapshot(index)
	arn := model.ARN("aws", "rds", testRegion, productionAccount, "snapshot:"+name)
	if record, ok := exposureResources(t, h, productionAccount)[arn+"#share"]; ok && record.Attributes[model.AttrFirstPass] != passPending {
		t.Fatalf("snapshot %d was read on the first run (%+v); pick one the first window does not reach", index, record)
	}
	clock.Advance(6 * time.Hour)
	h.fake.SetDBSnapshotPublic(index)
	change := model.Change{ID: "share-" + name, Time: clock.Now().Add(-time.Hour), Account: productionAccount, Region: testRegion, Service: "rds",
		EventName: "ModifyDBSnapshotAttribute", Resources: []string{arn}}
	if err := h.store.AppendChanges(productionAccount, testRegion, []model.Change{change},
		[]changes.Interval{{From: clock.Now().Add(-7 * time.Hour), To: clock.Now()}}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, only); err != nil {
		t.Fatal(err)
	}
	stored := exposureResources(t, h, productionAccount)
	if record := stored[arn+"#share"]; record.Attributes[model.AttrPublic] != "yes" {
		t.Fatalf("the snapshot made public reads %+v on the next run; want public", record)
	}
	records := make([]model.Resource, 0, len(stored))
	shares := 0
	for _, resource := range stored {
		records = append(records, resource)
		if resource.Service == serviceDBSnapshots && resource.Attributes[model.AttrKind] != firstPassKind &&
			resource.Attributes[model.AttrFirstPass] != passPending {
			shares++
			// A share first answered in the read's first pass says when.
			attributes := len(resource.Attributes)
			for _, key := range []string{model.AttrFirstPass, model.AttrPassStarted} {
				if resource.Attributes[key] != "" {
					attributes--
				}
			}
			if resource.Type != model.SettingType || attributes != 5 {
				t.Fatalf("share record %s = %+v; want a setting with id, kind, public, checked and subject only", resource.ARN, resource)
			}
		}
	}
	if shares != 200 {
		t.Fatalf("%d share records after two runs; want 200", shares)
	}
	for _, node := range graph.Build(records, nil, nil).Nodes {
		if strings.Contains(node.ID, ":snapshot:") {
			t.Fatalf("share record became Topology node %s", node.ID)
		}
	}
}

// More functions than one run reads are answered in full within
// ceil(251 / 200) = 2 runs: the first names the rest as capped, the
// second completes.
func TestFunctionURLsRotateToAComplete(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioLoad5k)
	h.fake.SetLoadSize(1250)
	only := map[string]bool{model.Unit{Account: productionAccount, Region: testRegion, Service: serviceFunctionURLs}.Key(): true}
	for run := 1; run <= 2; run++ {
		if _, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, only); err != nil {
			t.Fatal(err)
		}
		state := syncState(t, h, productionAccount, serviceFunctionURLs)
		answered := 0
		for _, resource := range exposureResources(t, h, productionAccount) {
			if resource.Service == serviceFunctionURLs && resource.Type == model.SettingType && resource.Attributes[model.AttrKind] != firstPassKind &&
				resource.Attributes[model.AttrFirstPass] != passPending {
				answered++
			}
		}
		want := min(run*maxFunctionURLReads, 251)
		if answered != want {
			t.Fatalf("after run %d, %d functions answered; want %d", run, answered, want)
		}
		if complete := len(state.Gaps) == 0 && state.State == model.SyncOK; complete != (run == 2) {
			t.Fatalf("after run %d the read = %+v; want complete only after run 2", run, state)
		}
	}
}

// snapshotRun is one read of the world's database snapshot unit at the
// harness's clock.
func snapshotRun(t *testing.T, h harness) {
	t.Helper()
	only := map[string]bool{model.Unit{Account: productionAccount, Region: testRegion, Service: serviceDBSnapshots}.Key(): true}
	if _, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, only); err != nil {
		t.Fatal(err)
	}
}

// snapshotWindow is where the snapshot rotation starts next run.
func snapshotWindow(h harness) int {
	h.collector.rotationMu.Lock()
	defer h.collector.rotationMu.Unlock()
	key := model.Unit{Account: productionAccount, Region: testRegion, Service: serviceDBSnapshots}.Key()
	return h.collector.rotations[key][windowPrefix+serviceDBSnapshots].start
}

// sortedSnapshotNames are the world's snapshot names in the order the
// rotation reads them (by ARN, so lexical).
func sortedSnapshotNames(count int) []string {
	names := make([]string, count)
	for index := range names {
		names[index] = fakeaws.WorldDBSnapshot(index)
	}
	slices.Sort(names)
	return names
}

func snapshotIndex(t *testing.T, name string) int {
	t.Helper()
	index, err := strconv.Atoi(strings.TrimPrefix(name, fakeaws.WorldDBSnapshot(0)[:len(fakeaws.WorldDBSnapshot(0))-1]))
	if err != nil {
		t.Fatal(err)
	}
	return index
}

func publicSnapshots(t *testing.T, h harness) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, resource := range exposureResources(t, h, productionAccount) {
		if resource.Service == serviceDBSnapshots && resource.Attributes[model.AttrPublic] == "yes" {
			out[resource.Attributes[model.AttrID]] = true
		}
	}
	return out
}

// A second read with the same answers stores the same records, checked
// times included, so it commits nothing new: the unit's generation stays.
func TestUnchangedAnswersWriteNoGeneration(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetDBSnapshots(50)
	snapshotRun(t, h)
	first := syncStatus(t, h, serviceDBSnapshots)
	clock.Advance(6 * time.Hour)
	snapshotRun(t, h)
	second := syncStatus(t, h, serviceDBSnapshots)
	if !second.CommittedAt.Equal(first.CommittedAt) {
		t.Fatalf("the same answers committed a new generation at %s (first at %s)", second.CommittedAt, first.CommittedAt)
	}
}

func syncStatus(t *testing.T, h harness, service string) snapshot.UnitStatus {
	t.Helper()
	statuses, err := h.store.Sync(context.Background(), snapshot.Query{Account: productionAccount, Service: service})
	if err != nil || len(statuses) != 1 {
		t.Fatalf("statuses = %+v, %v", statuses, err)
	}
	return statuses[0]
}

// New snapshots arriving faster than the cap never starve the stored
// answers: with 300 new snapshots each run for 5 runs, a quarter of the
// cap still goes to the rotation window, which moves on every run.
func TestNewSnapshotsDoNotStarveTheWindow(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	h.fake.SetDBSnapshots(100)
	snapshotRun(t, h)
	for run := 1; run <= 5; run++ {
		before := snapshotWindow(h)
		h.fake.SetDBSnapshots(100 + 300*run)
		snapshotRun(t, h)
		if after := snapshotWindow(h); after == before {
			t.Fatalf("run %d: the window stayed at %d while new snapshots filled the cap", run, after)
		}
	}
}

// Changed snapshots the cap can't read in one run are carried over and
// read first the next run, after the change matching has moved on.
func TestChangedSnapshotsPastTheCapLeadTheNextRun(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	const total = 1000
	h.fake.SetDBSnapshots(total)
	start := clock.Now()
	for range total / maxSnapshotReads {
		snapshotRun(t, h)
		clock.Advance(6 * time.Hour)
	}
	names := sortedSnapshotNames(total)
	var touched []model.Change
	want := map[string]bool{}
	for position := 3; position < total; position += 8 {
		if len(touched) == 120 {
			break
		}
		name := names[position]
		h.fake.SetDBSnapshotPublic(snapshotIndex(t, name))
		want[name] = true
		touched = append(touched, model.Change{ID: "share-" + name, Time: clock.Now().Add(-time.Hour), Account: productionAccount, Region: testRegion,
			Service: "rds", EventName: "ModifyDBSnapshotAttribute", Fields: map[string]string{"dBSnapshotIdentifier": name}})
	}
	// The change poller has read the whole stretch since the first run.
	if err := h.store.AppendChanges(productionAccount, testRegion, touched,
		[]changes.Interval{{From: start.Add(-7 * time.Hour), To: clock.Now()}}, ""); err != nil {
		t.Fatal(err)
	}
	snapshotRun(t, h)
	clock.Advance(6 * time.Hour)
	if err := h.store.AppendChanges(productionAccount, testRegion, nil,
		[]changes.Interval{{From: clock.Now().Add(-6 * time.Hour), To: clock.Now()}}, ""); err != nil {
		t.Fatal(err)
	}
	snapshotRun(t, h)
	public := publicSnapshots(t, h)
	for name := range want {
		if !public[name] {
			t.Fatalf("changed snapshot %s was not read within two runs; %d of %d read", name, len(public)-1, len(want))
		}
	}
}

// A change CloudTrail delivered late, after the run that covered its time,
// is still matched on the next run: matching resumes where the last run's
// settled horizon stopped, not at a fixed allowance before the last read.
func TestLateChangeIsMatchedNextRun(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetDBSnapshots(1000)
	start := clock.Now()
	if err := h.store.AppendChanges(productionAccount, testRegion, nil, []changes.Interval{{From: start.Add(-7 * time.Hour), To: start}}, ""); err != nil {
		t.Fatal(err)
	}
	snapshotRun(t, h)
	// Read on the first run, and in no window of the second.
	name := sortedSnapshotNames(1000)[5]
	clock.Advance(6 * time.Hour)
	h.fake.SetDBSnapshotPublic(snapshotIndex(t, name))
	late := model.Change{ID: "late-" + name, Time: start.Add(-20 * time.Minute), Account: productionAccount, Region: testRegion, Service: "rds",
		EventName: "ModifyDBSnapshotAttribute", Fields: map[string]string{"dBSnapshotIdentifier": name}}
	if err := h.store.AppendChanges(productionAccount, testRegion, []model.Change{late}, []changes.Interval{{From: start.Add(-time.Hour), To: clock.Now()}}, ""); err != nil {
		t.Fatal(err)
	}
	snapshotRun(t, h)
	if !publicSnapshots(t, h)[name] {
		t.Fatalf("the late change to %s was not matched on the next run", name)
	}
}
