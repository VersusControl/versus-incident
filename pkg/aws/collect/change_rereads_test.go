package collect

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// servicesOf lists the unit services a change re-reads, sorted.
func servicesOf(change model.Change) []string {
	var out []string
	for _, unit := range unitsForChange(change) {
		out = append(out, unit.Service)
	}
	sort.Strings(out)
	return out
}

// A busy account's own churn re-reads nothing: the VPC CNI's private
// addresses, the SSM agent's check-ins and the grants every encrypted
// volume makes. Each unit wakes on the events that change what it reads:
// an interface created, attached, detached, deleted, addressed or given
// other groups, a private address taken (its Elastic IP goes with it) or
// moved onto it from another interface, or an instance started, re-reads
// the network; a key policy the keys, tags only the tag read, a launch (a
// spot or fleet request's too) the instances and the network; topics and
// subscriptions the SNS read, target groups and balancers the load
// balancer read, distributions the CloudFront read.
func TestChurnReReadsNothingAndEachUnitWakesOnItsOwnEvents(t *testing.T) {
	change := func(service, name string) model.Change {
		return model.Change{Account: productionAccount, Region: testRegion, Service: service, EventSource: service + ".amazonaws.com", EventName: name}
	}
	for _, tc := range []struct {
		change model.Change
		want   []string
	}{
		{change("ec2", "CreateNetworkInterface"), []string{"vpc"}},
		{change("ec2", "DeleteNetworkInterface"), []string{"vpc"}},
		{change("ec2", "AttachNetworkInterface"), []string{"vpc"}},
		{change("ec2", "DetachNetworkInterface"), []string{"vpc"}},
		{change("ec2", "AssignIpv6Addresses"), []string{"vpc"}},
		{change("ec2", "UnassignIpv6Addresses"), []string{"vpc"}},
		{change("ec2", "DisassociateAddress"), []string{"ec2", "vpc"}},
		{change("ec2", "StartInstances"), []string{"ec2", "vpc"}},
		{change("ec2", "RequestSpotInstances"), []string{"ec2", "vpc"}},
		{change("ec2", "RequestSpotFleet"), []string{"ec2", "vpc"}},
		{change("ec2", "ModifyFleet"), []string{"ec2", "vpc"}},
		{change("ec2", "ModifySpotFleetRequest"), []string{"ec2", "vpc"}},
		{change("ec2", "AssignPrivateIpAddresses"), nil},
		{reassigned(change("ec2", "AssignPrivateIpAddresses")), []string{"vpc"}},
		{change("ec2", "UnassignPrivateIpAddresses"), []string{"vpc"}},
		{change("ssm", "UpdateInstanceInformation"), nil},
		{change("kms", "CreateGrant"), nil},
		{change("kms", "RetireGrant"), nil},
		{change("ec2", "ModifyNetworkInterfaceAttribute"), []string{"vpc"}},
		{change("ec2", "ModifyInstanceAttribute"), []string{"ec2", "vpc"}},
		{change("ec2", "AuthorizeSecurityGroupIngress"), []string{"vpc"}},
		{change("ec2", "AssociateAddress"), []string{"ec2", "vpc"}},
		{change("ec2", "CreateNetworkAcl"), []string{serviceNetworkACLs}},
		{change("ec2", "ReplaceNetworkAclEntry"), []string{serviceNetworkACLs}},
		{change("ec2", "ReplaceNetworkAclAssociation"), []string{serviceNetworkACLs}},
		{change("kms", "PutKeyPolicy"), []string{serviceKMS}},
		{change("kms", "ScheduleKeyDeletion"), []string{serviceKMS}},
		{change("kms", "DisableKey"), []string{serviceKMS}},
		{change("kms", "TagResource"), []string{snapshot.TagService}},
		{change("ec2", "CreateTags"), []string{snapshot.TagService}},
		{change("ec2", "RunInstances"), []string{"ec2", "vpc"}},
		{change("ec2", "CreateFleet"), []string{"ec2", "vpc"}},
		{change("ec2", "CreateVolume"), []string{serviceVolumes}},
		{change("sqs", "SetQueueAttributes"), []string{"sqs"}},
		{change("sns", "CreateTopic"), []string{"sns"}},
		{change("sns", "Subscribe"), []string{"sns"}},
		{change("sns", "Unsubscribe"), []string{"sns"}},
		{change("sns", "CreatePlatformEndpoint"), nil},
		{change("elasticloadbalancing", "SetSecurityGroups"), []string{"elbv2"}},
		{change("elasticloadbalancing", "SetSubnets"), []string{"elbv2"}},
		{change("elasticloadbalancing", "SetIpAddressType"), []string{"elbv2"}},
		{change("elasticloadbalancing", "ModifyTargetGroup"), []string{"elbv2"}},
		{change("elasticloadbalancing", "RegisterTargets"), []string{"elbv2"}},
		{change("elasticloadbalancing", "CreateLoadBalancer"), []string{serviceListeners, "elbv2"}},
		{change("elasticloadbalancing", "ModifyRule"), nil},
		{change("cloudfront", "UpdateDistribution"), []string{"cloudfront"}},
		{change("cloudfront", "CreateInvalidation"), nil},
		{change("s3", "PutBucketTagging"), []string{"s3", snapshot.TagService}},
		{change("backup", "AuthorizeRecoveryPointTagging"), nil},
	} {
		if got := servicesOf(tc.change); !slices.Equal(got, tc.want) {
			t.Errorf("%s %s re-reads %v; want %v", tc.change.Service, tc.change.EventName, got, tc.want)
		}
	}
}

// reassigned is an AssignPrivateIpAddresses change that may move the
// address, and its Elastic IP, from another interface.
func reassigned(change model.Change) model.Change {
	change.Fields = map[string]string{changes.FieldAllowReassignment: "true"}
	return change
}

// A re-read fetches only the resources the events named when every one is
// a kind the unit can fetch by ID in the unit's own Region and account;
// otherwise the whole unit.
func TestNamedResourcesOnlyWhenEveryOneCanBeFetchedAlone(t *testing.T) {
	vpc := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	group := "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":security-group/sg-1"
	table := "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":route-table/rtb-1"
	for _, tc := range []struct {
		name   string
		change model.Change
		ok     bool
	}{
		{"a group and a route table", model.Change{Resources: []string{group, table}}, true},
		{"an interface", model.Change{Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":network-interface/eni-1"}}, true},
		{"a launched instance", model.Change{EventName: "RunInstances", Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":instance/i-1"}}, true},
		{"a subnet moved onto a route table", model.Change{EventName: "AssociateRouteTable", Resources: []string{table}}, false},
		{"a launch with a name it could not resolve", model.Change{EventName: "RunInstances", Unresolved: []string{"key-name"},
			Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":instance/i-1"}}, true},
		{"a launch by a person whose name is masked", model.Change{EventName: "CreateFleet", MaskedKeys: []string{"key"},
			Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":instance/i-1"}}, true},
		{"a launch with the subnet and groups it used", model.Change{EventName: "RunInstances", Unresolved: []string{"key-name"},
			Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":instance/i-1", group,
				"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":subnet/subnet-1"}}, true},
		{"a fleet that launches later", model.Change{EventName: "CreateFleet",
			Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":launch-template/lt-1"}}, false},
		{"nothing named", model.Change{}, false},
		{"a subnet", model.Change{Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":subnet/subnet-1"}}, false},
		{"a name it could not resolve", model.Change{Resources: []string{group}, Unresolved: []string{"web"}}, false},
		{"another Region", model.Change{Resources: []string{"arn:aws:ec2:eu-west-1:" + productionAccount + ":security-group/sg-1"}}, false},
		{"another account", model.Change{Resources: []string{"arn:aws:ec2:" + testRegion + ":" + stagingAccount + ":security-group/sg-1"}}, false},
	} {
		if _, ok := namedFor(tc.change, vpc); ok != tc.ok {
			t.Errorf("%s: named %v; want %v", tc.name, ok, tc.ok)
		}
	}
	launch := model.Change{EventName: "RunInstances", Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":instance/i-1",
		"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":instance/i-2", group}}
	if arns, _ := namedFor(launch, vpc); !slices.Equal(arns, launch.Resources[:2]) {
		t.Errorf("a launch of two instances names %v; want both instances only", arns)
	}
	if !wholeLater(model.Change{EventName: "CreateFleet"}, vpc) || wholeLater(model.Change{EventName: "CreateSecurityGroup"}, vpc) {
		t.Error("only a launch that names no instance waits for the re-read window")
	}
	for _, name := range []string{"RequestSpotInstances", "RequestSpotFleet", "ModifyFleet", "ModifySpotFleetRequest"} {
		if _, ok := namedFor(model.Change{EventName: name}, vpc); ok || !wholeLater(model.Change{EventName: name}, vpc) {
			t.Errorf("%s names no instance: want a whole read that waits for the re-read window", name)
		}
	}

	if _, ok := namedFor(model.Change{Resources: []string{group}}, model.Unit{Account: productionAccount, Region: testRegion, Service: "sqs"}); ok {
		t.Error("a unit with no read by ID took named resources")
	}
}

// changeRuns lists each run of a unit that started in [from, to), with the
// resources it fetched alone (none for a whole read).
func changeRuns(run *shapeRun, key string, from, to time.Time) [][]string {
	run.mu.Lock()
	defer run.mu.Unlock()
	var out [][]string
	for index, at := range run.ranAt[key] {
		if !at.Before(from) && at.Before(to) && index < len(run.named[key]) {
			out = append(out, run.named[key][index])
		}
	}
	return out
}

// Two security group rules changed in one poll are re-read on the next
// pass, both groups in one run that fetches only them, with the interface
// created beside them; the CNI's private addresses re-read nothing. A rule change the feed can't pin to a group
// re-reads the whole network read, and on every poll that names it: the
// security units are never held for a merged re-read.
func TestSecurityRuleChangesReReadOnlyTheNamedGroupsOnTheNextPoll(t *testing.T) {
	shape := realAccountShapes()[0]
	const region = "ap-southeast-1"
	arn := func(resource string) string { return "arn:aws:ec2:" + region + ":" + shape.account + ":" + resource }
	var named, whole, twice time.Time
	write := func(run *shapeRun, id, name string, resources ...string) {
		run.write(region, model.Change{ID: id, Time: run.clock.Now(), Account: shape.account, Region: region, Service: "ec2",
			EventSource: "ec2.amazonaws.com", EventName: name, Resources: resources})
	}
	_, _, run := shapeMinutes(t, shape, false, 3*60, func(minute int, run *shapeRun, _ *Scheduler) {
		switch minute {
		case 120:
			named = run.clock.Now()
			write(run, "rule-b", "AuthorizeSecurityGroupIngress", arn("security-group/sg-b"))
			write(run, "rule-a", "RevokeSecurityGroupIngress", arn("security-group/sg-a"))
			write(run, "eni", "CreateNetworkInterface", arn("network-interface/eni-0fa1b2c3"))
			write(run, "agent", "AssignPrivateIpAddresses", arn("network-interface/eni-0fa1b2c3"))
		case 140:
			whole = run.clock.Now()
			write(run, "new-group", "CreateSecurityGroup")
		case 160:
			twice = run.clock.Now()
			write(run, "rule-c", "AuthorizeSecurityGroupIngress", arn("security-group/sg-c"))
		case 166:
			write(run, "rule-d", "AuthorizeSecurityGroupIngress", arn("security-group/sg-d"))
		}
	})
	vpc := model.Unit{Account: shape.account, Region: region, Service: "vpc"}.Key()
	if runs := changeRuns(run, vpc, named, named.Add(6*time.Minute)); len(runs) != 1 ||
		!slices.Equal(runs[0], []string{arn("network-interface/eni-0fa1b2c3"), arn("security-group/sg-a"), arn("security-group/sg-b")}) {
		t.Fatalf("after two rule changes and a new interface the network read ran %v; want one run of both groups and the interface within the poll", runs)
	}
	if runs := changeRuns(run, vpc, named.Add(6*time.Minute), whole); len(runs) != 0 {
		t.Fatalf("the CNI's private addresses re-read the network read %v", runs)
	}
	if runs := changeRuns(run, vpc, whole, whole.Add(6*time.Minute)); len(runs) != 1 || len(runs[0]) != 0 {
		t.Fatalf("after a change naming no group the network read ran %v; want one whole read within the poll", runs)
	}
	if runs := changeRuns(run, vpc, twice, twice.Add(12*time.Minute)); len(runs) != 2 {
		t.Fatalf("rule changes on two polls re-read the network read %d times %v; want each on its own poll", len(runs), runs)
	}
}

// Tag changes feed no security rule: the first after a quiet spell is read
// at once and the next ones, inside the re-read window, together at its
// end, in one run of only the resources the events named.
func TestTagChangesReReadOnlyTheNamedResourcesMerged(t *testing.T) {
	shape := realAccountShapes()[0]
	const region = "ap-southeast-1"
	arn := func(resource string) string { return "arn:aws:ec2:" + region + ":" + shape.account + ":" + resource }
	var first time.Time
	_, _, run := shapeMinutes(t, shape, false, 3*60, func(minute int, run *shapeRun, _ *Scheduler) {
		if minute == 120 {
			first = run.clock.Now()
		}
		if minute >= 120 && minute <= 130 && minute%5 == 0 {
			eni := arn("network-interface/eni-" + string(rune('a'+(minute-120)/5)))
			run.write(region, model.Change{ID: "tags-" + eni, Time: run.clock.Now(), Account: shape.account, Region: region,
				Service: "ec2", EventSource: "ec2.amazonaws.com", EventName: "CreateTags", Resources: []string{eni}})
		}
	})
	tags := model.Unit{Account: shape.account, Region: region, Service: snapshot.TagService}.Key()
	runs := changeRuns(run, tags, first, first.Add(ChangeRereadWindow+6*time.Minute))
	want := [][]string{{arn("network-interface/eni-a")}, {arn("network-interface/eni-b"), arn("network-interface/eni-c")}}
	if len(runs) != 2 || !slices.Equal(runs[0], want[0]) || !slices.Equal(runs[1], want[1]) {
		t.Fatalf("tag re-reads %v; want %v: the first at once, the next two merged", runs, want)
	}
}

// History the change feed catches up on (an event older than the unit's
// last whole read) drives no re-read; a change after it does.
func TestChangeOlderThanTheLastWholeReadDrivesNoReRead(t *testing.T) {
	shape := realAccountShapes()[0]
	const region = "ap-southeast-1"
	group := "arn:aws:ec2:" + region + ":" + shape.account + ":security-group/sg-1"
	var old, fresh time.Time
	_, _, run := shapeMinutes(t, shape, false, 2*60, func(minute int, run *shapeRun, _ *Scheduler) {
		change := model.Change{Account: shape.account, Region: region, Service: "ec2", EventSource: "ec2.amazonaws.com",
			EventName: "AuthorizeSecurityGroupIngress", Resources: []string{group}}
		switch minute {
		case 60:
			old = run.clock.Now()
			change.ID, change.Time = "history", old.Add(-90*time.Minute)
			run.write(region, change)
		case 90:
			fresh = run.clock.Now()
			change.ID, change.Time = "fresh", fresh
			run.write(region, change)
		}
	})
	vpc := model.Unit{Account: shape.account, Region: region, Service: "vpc"}.Key()
	if runs := changeRuns(run, vpc, old, old.Add(10*time.Minute)); len(runs) != 0 {
		t.Fatalf("a change before the last whole read re-read %v", runs)
	}
	if runs := changeRuns(run, vpc, fresh, fresh.Add(6*time.Minute)); len(runs) != 1 {
		t.Fatalf("a change after the last whole read re-read %v; want one run", runs)
	}
}

// A re-read of named resources fetches only them, by ID, in one call, and
// commits the whole unit: the stored read with those records replaced.
// Without a stored read it reads the whole unit.
func TestNamedReReadMergesIntoTheStoredUnit(t *testing.T) {
	regional := func(service, resource string) string {
		return "arn:aws:" + service + ":" + testRegion + ":" + productionAccount + ":" + resource
	}
	for _, tc := range []struct {
		service string
		arn     string
		// read is the one call the re-read makes; skipped are the whole
		// read's lists it leaves alone.
		read    string
		skipped []string
	}{
		{"vpc", regional("ec2", "security-group/"+fakeaws.WorldSecurityGroup), "ec2:DescribeSecurityGroups",
			[]string{"ec2:DescribeVpcs", "ec2:DescribeSubnets", "ec2:DescribeNetworkInterfaces"}},
		{"vpc", regional("ec2", "network-interface/"+fakeaws.WorldNetworkInterface), "ec2:DescribeNetworkInterfaces",
			[]string{"ec2:DescribeVpcs", "ec2:DescribeSubnets", "ec2:DescribeSecurityGroups"}},
		{"vpc", regional("ec2", "instance/i-0123456789abcdef0"), "ec2:DescribeNetworkInterfaces",
			[]string{"ec2:DescribeVpcs", "ec2:DescribeSubnets", "ec2:DescribeSecurityGroups"}},
		{serviceNetworkACLs, regional("ec2", "network-acl/acl-0a1b2c3d"), "ec2:DescribeNetworkAcls", nil},
		{snapshot.TagService, regional("lambda", "function:"+fakeaws.WorldFunction), "tagging:GetResources", nil},
	} {
		t.Run(tc.service, func(t *testing.T) {
			h := newHarness(t, fakeaws.ScenarioBadDeploy)
			unit := model.Unit{Account: productionAccount, Region: testRegion, Service: tc.service}
			only := map[string]bool{unit.Key(): true}
			named := target(productionAccount)
			named.named = map[string][]string{unit.Key(): {tc.arn}}
			sync := func() UnitReport {
				t.Helper()
				report, err := h.collector.sync(context.Background(), named, []Kind{KindOf(tc.service)}, only)
				if err != nil || len(report.Units) != 1 || report.Units[0].Outcome != OutcomeCommitted {
					t.Fatalf("sync = %+v, %v; want one committed run", report, err)
				}
				return report.Units[0]
			}
			// Nothing stored yet: the whole unit.
			if first := sync(); first.Named != 0 {
				t.Fatalf("first read = %+v; want a whole read", first)
			}
			before, _, ok, err := h.store.Current(context.Background(), unit)
			if err != nil || !ok {
				t.Fatalf("stored read: %v %v", ok, err)
			}
			counts := map[string]int64{}
			for _, operation := range append([]string{tc.read}, tc.skipped...) {
				counts[operation] = h.fake.OperationCount(operation)
			}
			report := sync()
			if report.Named != 1 || report.Calls != 1 {
				t.Fatalf("named re-read = %+v; want one named resource read in one call", report)
			}
			if got := h.fake.OperationCount(tc.read) - counts[tc.read]; got != 1 {
				t.Errorf("the named re-read called %s %d times; want once", tc.read, got)
			}
			for _, operation := range tc.skipped {
				if got := h.fake.OperationCount(operation) - counts[operation]; got != 0 {
					t.Errorf("the named re-read called %s %d times; want only %s", operation, got, tc.read)
				}
			}
			after, _, _, err := h.store.Current(context.Background(), unit)
			if err != nil {
				t.Fatal(err)
			}
			arns := func(generation snapshot.Generation) []string {
				var out []string
				for _, resource := range generation.Resources {
					out = append(out, resource.ARN)
				}
				sort.Strings(out)
				return out
			}
			if !slices.Equal(arns(before), arns(after)) || !slices.Contains(arns(after), tc.arn) && !strings.Contains(tc.arn, ":instance/") {
				t.Fatalf("after the named re-read the unit holds %v; want the whole stored read %v", arns(after), arns(before))
			}
			if len(after.Flags) != len(before.Flags) {
				t.Fatalf("after the named re-read the unit holds %d flags; want the stored %d", len(after.Flags), len(before.Flags))
			}
		})
	}
}

// On an account's first day, the change-driven re-reads seen so far are
// scaled to a day in the projected day; once a day has been watched they
// count as they are.
func TestFirstDayReReadsAreScaledToADay(t *testing.T) {
	now := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return nil }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }))
	tags := model.Unit{Account: productionAccount, Region: testRegion, Service: snapshot.TagService}
	plan := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}
	project := func(observed time.Duration, reads int) float64 {
		scheduler.mu.Lock()
		defer scheduler.mu.Unlock()
		state := &unitState{calls: 10, measured: true, last: now}
		for index := range reads {
			state.changeReads = append(state.changeReads, changeRead{at: now.Add(-time.Duration(index) * time.Minute), calls: 3})
		}
		scheduler.units = map[string]*unitState{tags.Key(): state}
		scheduler.observedSince[productionAccount] = now.Add(-observed)
		day, _ := scheduler.projectDay(productionAccount, Intervals{}, plan, map[string]bool{}, now)
		return day
	}
	base := project(time.Hour, 0)
	if got := project(time.Hour, 4) - base; got != 4*3*24 {
		t.Errorf("four re-reads of 3 calls in the first hour projected %.0f calls a day; want %d", got, 4*3*24)
	}
	if got := project(30*time.Hour, 4) - project(30*time.Hour, 0); got != 4*3 {
		t.Errorf("four re-reads of 3 calls over a watched day projected %.0f; want %d", got, 4*3)
	}
}

// A poll between sweeps reads from five minutes before the newest event and
// claims no coverage; every third poll sweeps from 35 minutes before where
// the last sweep settled, so the feed reads about the new events' pages.
func TestSteadyPollsReadFromTheNewestEventAndEveryThirdSweeps(t *testing.T) {
	start := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	options := Options{ChangeOverlap: DefaultChangeOverlap}
	checkpoint := changes.Checkpoint{Covered: []changes.Interval{{From: start.Add(-24 * time.Hour), To: start.Add(-DefaultChangeOverlap)}}}
	var sweeps []int
	for poll := 1; poll <= 6; poll++ {
		now := start.Add(time.Duration(poll) * 5 * time.Minute)
		newest := now.Add(-5*time.Minute - 3*time.Minute)
		span := planChangeSpan(checkpoint, now, DefaultChangeLookback, newest, time.Time{}, options)
		forward := span.windows[0]
		if span.sweep {
			sweeps = append(sweeps, poll)
			if want := checkpoint.CoveredUntil().Add(-(changeLateness - DefaultChangeOverlap)); !forward.From.Equal(want) {
				t.Errorf("sweep at poll %d reads from %s; want %s, 35 minutes before the last sweep stopped reading in full", poll, forward.From, want)
			}
			checkpoint.Covered = append(checkpoint.Covered, changes.Interval{From: forward.From, To: now.Add(-DefaultChangeOverlap)})
			continue
		}
		if want := newest.Add(-changeSteadyLead); !forward.From.Equal(want) {
			t.Errorf("steady poll %d reads from %s; want %s, five minutes before the newest event", poll, forward.From, want)
		}
	}
	if !slices.Equal(sweeps, []int{3, 6}) {
		t.Fatalf("sweeps at polls %v; want every third poll", sweeps)
	}
	// No coverage: a sweep.
	if span := planChangeSpan(changes.Checkpoint{}, start, DefaultChangeLookback, start, time.Time{}, options); !span.sweep {
		t.Error("a poll with no coverage was not a sweep")
	}
}

// The plan's reason says why: nothing stretched, the least stretched plan
// that fits, a stretch held until a milder plan is well under the target,
// or nothing fits.
func TestPlanReasonSaysWhyThePlan(t *testing.T) {
	for _, tc := range []struct {
		projected []float64
		level     int
		want      string
	}{
		{[]float64{15000, 14000, 13000}, 0, PlanWithinTarget},
		{[]float64{22000, 19000, 17000}, 1, PlanDailyTarget},
		{[]float64{19500, 19000, 17000}, 2, PlanHeld},
		{[]float64{26000, 24000, 22000}, 2, PlanOverTarget},
	} {
		if got := planReason(tc.projected, 20000, tc.level); got != tc.want {
			t.Errorf("projected %v at level %d: %s; want %s", tc.projected, tc.level, got, tc.want)
		}
	}
}

// A key policy change re-reads only the named keys: each one's state and
// policy, with no list of every key; a key AWS no longer knows is dropped.
func TestNamedKeyReReadReadsOnlyTheNamedKeys(t *testing.T) {
	clock := &fakeClock{now: time.Now().UTC()}
	h := harnessAt(t, fakeaws.ScenarioEstateHubSpoke, clock)
	unit := model.Unit{Account: fakeaws.EstateData, Region: fakeaws.EstateHomeRegion, Service: serviceKMS}
	key := func(id string) string {
		return "arn:aws:kms:" + fakeaws.EstateHomeRegion + ":" + fakeaws.EstateData + ":key/" + id
	}
	only := map[string]bool{unit.Key(): true}
	tgt := target(fakeaws.EstateData, fakeaws.EstateHomeRegion)
	if report, err := h.collector.sync(context.Background(), tgt, []Kind{KindPolicy}, only); err != nil || report.Failed() != 0 {
		t.Fatalf("whole read = %+v, %v", report, err)
	}
	before, _, _, err := h.store.Current(context.Background(), unit)
	if err != nil {
		t.Fatal(err)
	}
	lists, policies := h.fake.OperationCount("kms:ListKeys"), h.fake.OperationCount("kms:GetKeyPolicy")
	tgt.named = map[string][]string{unit.Key(): {key("0d0d0d0d-1111-4222-8333-444444444444"), key("0f0f0f0f-0000-4000-8000-000000000000")}}
	report, err := h.collector.sync(context.Background(), tgt, []Kind{KindPolicy}, only)
	if err != nil || len(report.Units) != 1 || report.Units[0].Outcome != OutcomeCommitted || report.Units[0].Named != 2 {
		t.Fatalf("named re-read = %+v, %v; want a committed re-read of two keys", report, err)
	}
	if got := h.fake.OperationCount("kms:ListKeys") - lists; got != 0 {
		t.Errorf("the named re-read listed every key %d times", got)
	}
	if got := h.fake.OperationCount("kms:GetKeyPolicy") - policies; got != 2 {
		t.Errorf("the named re-read read %d key policies; want the two named", got)
	}
	after, _, _, err := h.store.Current(context.Background(), unit)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Resources) != len(before.Resources) {
		t.Fatalf("after the named re-read the unit holds %d records; want the stored %d", len(after.Resources), len(before.Resources))
	}
	for _, resource := range after.Resources {
		if resource.ARN == key("0f0f0f0f-0000-4000-8000-000000000000") {
			t.Fatalf("a key AWS does not know was stored: %+v", resource)
		}
	}
}

// Key policy changes every hour re-read only the named key, and the keys
// are still read whole on the policy cadence: a named re-read never pushes
// the whole read back.
func TestNamedKeyReReadsKeepTheWholeReadOnItsCadence(t *testing.T) {
	shape := realAccountShapes()[0]
	const region = "ap-southeast-1"
	keyARN := "arn:aws:kms:" + region + ":" + shape.account + ":key/0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"
	_, _, run := shapeMinutes(t, shape, false, 13*60, func(minute int, run *shapeRun, _ *Scheduler) {
		if minute > 0 && minute%60 == 30 {
			run.write(region, model.Change{ID: "policy-" + time.Duration(minute*int(time.Minute)).String(), Time: run.clock.Now(), Account: shape.account,
				Region: region, Service: "kms", EventSource: "kms.amazonaws.com", EventName: "PutKeyPolicy", Resources: []string{keyARN}})
		}
	})
	kms := model.Unit{Account: shape.account, Region: region, Service: serviceKMS}.Key()
	start := run.clock.Now().Add(-13 * time.Hour)
	var whole, named int
	for _, fetched := range changeRuns(run, kms, start, run.clock.Now()) {
		if len(fetched) == 0 {
			whole++
			continue
		}
		named++
		if !slices.Equal(fetched, []string{keyARN}) {
			t.Errorf("a key re-read fetched %v; want only the changed key", fetched)
		}
	}
	if named < 10 || whole < 3 {
		t.Fatalf("in 13 hours of hourly key policy changes: %d named re-reads, %d whole reads; want one named re-read an hour and a whole read every %s",
			named, whole, Intervals{}.Effective().Policies)
	}
}

// A subnet moved onto another route table, or network ACL, changes two
// records: the table it leaves and the one it joins. The re-read on the
// next poll reads the whole unit, so the subnet is on the new table alone
// and a move onto a table with an internet gateway is exposed at once.
func TestSubnetMovedToAnInternetRouteTableIsSeenOnTheNextPoll(t *testing.T) {
	shape := realAccountShapes()[0]
	const region = "ap-southeast-1"
	arn := func(resource string) string { return "arn:aws:ec2:" + region + ":" + shape.account + ":" + resource }
	var moved, aclMoved time.Time
	_, _, run := shapeMinutes(t, shape, false, 3*60, func(minute int, run *shapeRun, _ *Scheduler) {
		switch minute {
		case 120:
			moved = run.clock.Now()
			run.write(region, model.Change{ID: "move", Time: moved, Account: shape.account, Region: region, Service: "ec2",
				EventSource: "ec2.amazonaws.com", EventName: "ReplaceRouteTableAssociation", Resources: []string{arn("route-table/rtb-public")}})
		case 150:
			aclMoved = run.clock.Now()
			run.write(region, model.Change{ID: "acl-move", Time: aclMoved, Account: shape.account, Region: region, Service: "ec2",
				EventSource: "ec2.amazonaws.com", EventName: "ReplaceNetworkAclAssociation", Resources: []string{arn("network-acl/acl-open")}})
		}
	})
	vpc := model.Unit{Account: shape.account, Region: region, Service: "vpc"}.Key()
	runs := changeRuns(run, vpc, moved, moved.Add(6*time.Minute))
	if len(runs) != 1 {
		t.Fatalf("after a subnet moved route tables the network read ran %v; want one re-read within the poll", runs)
	}
	acls := model.Unit{Account: shape.account, Region: region, Service: serviceNetworkACLs}.Key()
	if aclRuns := changeRuns(run, acls, aclMoved, aclMoved.Add(6*time.Minute)); len(aclRuns) != 1 || len(aclRuns[0]) != 0 {
		t.Errorf("after a subnet moved network ACLs the ACL read ran %v; want one whole re-read within the poll", aclRuns)
	}
	if vpcRuns := changeRuns(run, vpc, aclMoved, aclMoved.Add(6*time.Minute)); len(vpcRuns) != 0 {
		t.Errorf("a network ACL change re-read the network read %v, which reads no network ACL", vpcRuns)
	}

	// What the exposure rules see after that run: the stored read had the
	// subnet on a private table; AWS now has it on the one with a gateway.
	table := func(id string, gateway bool, subnets ...string) model.Resource {
		resource := model.Resource{ARN: arn("route-table/" + id), Account: shape.account, Region: region, Service: "vpc", Type: "route-table",
			Attributes: map[string]string{model.AttrID: id, model.AttrVPC: "vpc-1", model.AttrIGWRoute: "no"}}
		if gateway {
			resource.Attributes[model.AttrIGWRoute] = "yes"
		}
		for _, subnet := range subnets {
			resource.Relations = append(resource.Relations, model.Relation{Type: model.RelationAttachedTo, Target: arn("subnet/" + subnet)})
		}
		return resource
	}
	stored := snapshot.Generation{Resources: []model.Resource{table("rtb-private", false, "subnet-1"), table("rtb-public", true)}}
	inAWS := []model.Resource{table("rtb-private", false), table("rtb-public", true, "subnet-1")}
	held := inAWS
	if fetched := runs[0]; len(fetched) > 0 {
		var fresh result
		for _, resource := range inAWS {
			if slices.Contains(fetched, resource.ARN) {
				fresh.resources = append(fresh.resources, resource)
			}
		}
		held = mergeNamed(stored, fresh, askedSet(fetched)).resources
	}
	route, ok := issues.NewView(issues.ViewData{Resources: held}).RouteTableFor("vpc-1", "subnet-1")
	if !ok || !route.InternetGateway {
		t.Fatalf("after the re-read the subnet is routed by %+v; want the table with the internet gateway", route)
	}
}

// An interface's attribute change re-reads only the named interfaces, all
// of a poll's in one run.
func TestInterfaceChangesReReadOnlyTheNamedInterfacesOnTheNextPoll(t *testing.T) {
	shape := realAccountShapes()[0]
	const region = "ap-southeast-1"
	arn := func(resource string) string { return "arn:aws:ec2:" + region + ":" + shape.account + ":" + resource }
	var changed time.Time
	_, _, run := shapeMinutes(t, shape, false, 3*60, func(minute int, run *shapeRun, _ *Scheduler) {
		if minute == 120 {
			changed = run.clock.Now()
			for _, id := range []string{"eni-0000000b", "eni-0000000a"} {
				run.write(region, model.Change{ID: "attribute-" + id, Time: changed, Account: shape.account, Region: region, Service: "ec2",
					EventSource: "ec2.amazonaws.com", EventName: "ModifyNetworkInterfaceAttribute", Resources: []string{arn("network-interface/" + id)}})
			}
		}
	})
	vpc := model.Unit{Account: shape.account, Region: region, Service: "vpc"}.Key()
	want := []string{arn("network-interface/eni-0000000a"), arn("network-interface/eni-0000000b")}
	if runs := changeRuns(run, vpc, changed, changed.Add(6*time.Minute)); len(runs) != 1 || !slices.Equal(runs[0], want) {
		t.Fatalf("after two interface attribute changes the network read ran %v; want one run of both interfaces", runs)
	}
}

// A named re-read that finds an interface deleted drops it from the stored
// unit; the IDs AWS still knows are read in the same pass.
func TestNamedReReadDropsADeletedInterface(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	only := map[string]bool{unit.Key(): true}
	eni := func(id string) string {
		return "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":network-interface/" + id
	}
	stored := func() map[string]bool {
		t.Helper()
		generation, _, ok, err := h.store.Current(context.Background(), unit)
		if err != nil || !ok {
			t.Fatalf("stored read: %v %v", ok, err)
		}
		out := map[string]bool{}
		for _, resource := range generation.Resources {
			out[resource.ARN] = true
		}
		return out
	}
	sync := func(arns ...string) {
		t.Helper()
		tgt := target(productionAccount)
		if len(arns) > 0 {
			tgt.named = map[string][]string{unit.Key(): arns}
		}
		report, err := h.collector.sync(context.Background(), tgt, []Kind{KindInventory}, only)
		if err != nil || len(report.Units) != 1 || report.Units[0].Outcome != OutcomeCommitted {
			t.Fatalf("sync = %+v, %v; want one committed run", report, err)
		}
	}
	sync()
	before := stored()
	if !before[eni(fakeaws.WorldNetworkInterface)] {
		t.Fatalf("the whole read holds %v; want the world's interface", before)
	}
	// One ID AWS never knew and one it still does: the known one stays.
	sync(eni(fakeaws.WorldNetworkInterface), eni("eni-0ffffffff"))
	if after := stored(); !maps.Equal(before, after) {
		t.Fatalf("after a re-read of a live and an unknown interface the unit holds %v; want %v", after, before)
	}
	h.fake.SetWorldNetworkInterfaceDeleted(true)
	sync(eni(fakeaws.WorldNetworkInterface))
	after := stored()
	if after[eni(fakeaws.WorldNetworkInterface)] {
		t.Fatalf("after the interface was deleted the unit still holds it: %v", after)
	}
	if len(after) != len(before)-1 {
		t.Fatalf("after the interface was deleted the unit holds %d records; want the other %d kept", len(after), len(before)-1)
	}
}

// A merge replaces each stored record the re-read answered with the fresh
// one, and its flags, whether it was asked for or came along, and drops one
// asked for and not answered: it was deleted.
func TestMergeTakesTheFreshRecordAndDropsADeletedOne(t *testing.T) {
	record := func(id, group string) model.Resource {
		return model.Resource{ARN: "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":network-interface/" + id, Type: "network-interface",
			Relations: []model.Relation{{Type: model.RelationSecurityGroup, Target: group}}}
	}
	kept, gone, other := record("eni-kept", "sg-old"), record("eni-gone", "sg-old"), record("eni-other", "sg-old")
	stored := snapshot.Generation{Resources: []model.Resource{kept, gone, other},
		Flags: []model.SecurityFlag{{Resource: gone.ARN, Kind: model.FlagAdminPortOpen}, {Resource: other.ARN, Kind: model.FlagAdminPortOpen}}}
	// eni-other was not asked for but came along with the answer.
	fresh := result{resources: []model.Resource{record("eni-kept", "sg-new"), record("eni-other", "sg-new")}}
	merged := mergeNamed(stored, fresh, askedSet([]string{kept.ARN, gone.ARN}))
	got := map[string][]model.Relation{}
	for _, resource := range merged.resources {
		if _, twice := got[resource.ARN]; twice {
			t.Fatalf("the merge holds %s twice", resource.ARN)
		}
		got[resource.ARN] = resource.Relations
	}
	if _, ok := got[gone.ARN]; ok {
		t.Errorf("the merge kept %s, asked for and not answered", gone.ARN)
	}
	if relations := got[kept.ARN]; len(relations) != 1 || relations[0].Target != "sg-new" {
		t.Errorf("the merge holds %s with %v; want the fresh record's group", kept.ARN, relations)
	}
	if relations := got[other.ARN]; len(relations) != 1 || relations[0].Target != "sg-new" {
		t.Errorf("the merge holds %s with %v; want the fresh record that came along", other.ARN, relations)
	}
	if len(merged.flags) != 0 {
		t.Errorf("the merge holds flags %+v; want none: every flagged record was answered or deleted", merged.flags)
	}
}

// commitBetween is an HTTP client that, the first time a re-read sends a
// request holding every one of match (security groups by ID unless set),
// lets another replica commit first.
type commitBetween struct {
	next  aws.HTTPClient
	once  sync.Once
	other func()
	match []string
}

func (client *commitBetween) Do(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		match := client.match
		if len(match) == 0 {
			match = []string{"Action=DescribeSecurityGroups", "Filter.1.Name=group-id"}
		}
		if text := string(body); !slices.ContainsFunc(match, func(part string) bool { return !strings.Contains(text, part) }) {
			client.once.Do(client.other)
		}
	}
	return client.next.Do(request)
}

// Two replicas on one store: while one merges a re-read security group
// into the stored network read, the other commits a whole read, started
// later, that holds a new group and the re-read group as it found it. The
// merge lands on top of the other replica's generation: the new group
// stays, its later record of the re-read group survives, and that group is
// read again on the next poll.
func TestNamedMergeNeverUndoesAnotherReplicasCommit(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	only := map[string]bool{unit.Key(): true}
	if report, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, only); err != nil || report.Failed() != 0 {
		t.Fatalf("whole read = %+v, %v", report, err)
	}
	group := "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":security-group/" + fakeaws.WorldSecurityGroup
	added := "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":security-group/sg-0another"
	other := func() {
		current, _, _, err := h.store.Current(context.Background(), unit)
		if err != nil {
			t.Error(err)
			return
		}
		// Its whole read started after the named read did: it holds a new
		// group, and the re-read group as it found it later.
		resources := slices.Clone(current.Resources)
		for index, resource := range current.Resources {
			if resource.ARN == group {
				newer := resource
				newer.Name = "web-read-later"
				resources[index] = newer
				resource.ARN = added
				resource.Attributes = maps.Clone(resource.Attributes)
				resource.Attributes[model.AttrID] = "sg-0another"
				resources = append(resources, resource)
			}
		}
		if _, err := h.store.Writer(productionAccount).Commit(unit, snapshot.Candidate{Resources: resources, Health: current.Health, Flags: current.Flags,
			DetailGaps: current.DetailGaps}); err != nil {
			t.Error(err)
		}
	}
	replica := New(h.store, h.limiter, WithHTTPClient(&commitBetween{next: h.fake.HTTPClient(), other: other}), WithSleep(noSleep), WithRetries(0))
	tgt := target(productionAccount)
	tgt.named = map[string][]string{unit.Key(): {group}}
	report, err := replica.sync(context.Background(), tgt, []Kind{KindInventory}, only)
	if err != nil || len(report.Units) != 1 || report.Units[0].Outcome != OutcomeCommitted || report.Units[0].Named != 1 {
		t.Fatalf("named re-read = %+v, %v; want a committed re-read of one group", report, err)
	}
	after, _, _, err := h.store.Current(context.Background(), unit)
	if err != nil {
		t.Fatal(err)
	}
	held := map[string]int{}
	names := map[string]string{}
	for _, resource := range after.Resources {
		held[resource.ARN]++
		names[resource.ARN] = resource.Name
	}
	if held[added] != 1 || held[group] != 1 {
		t.Fatalf("after the merge the unit holds %v; want the other replica's new group and the re-read one, once each", held)
	}
	if names[group] != "web-read-later" {
		t.Fatalf("after the merge %s is named %q; want the other replica's record, read later", group, names[group])
	}
	if !slices.Equal(report.Units[0].Held, []string{group}) {
		t.Fatalf("the merge held %v; want %s, left to read again", report.Units[0].Held, group)
	}

	// The held group is stale again: the next poll reads it.
	scheduler := NewScheduler(replica, func(context.Context) []Target { return nil }, func() Intervals { return Intervals{} }, nil)
	scheduler.note(report, Intervals{}, time.Now())
	state := scheduler.units[unit.Key()]
	if !state.changed || !slices.Equal(state.stale.targeted(), []string{group}) {
		t.Fatalf("after the merge held %s the unit is changed=%v with %v stale; want it stale for the next poll", group, state.changed, state.stale.targeted())
	}
}

// A steady poll starts five minutes before the later of the newest event
// and where the last poll's read ended. After a restart a quiet global
// stream, with no event read, does not sweep on every poll: the us-east-1
// poll that reads it from the same pages stays short between sweeps.
func TestQuietGlobalStreamKeepsTheUSEastPollShort(t *testing.T) {
	start := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	options := Options{ChangeOverlap: DefaultChangeOverlap}
	pairs := []string{"us-east-1", model.GlobalRegion}
	checkpoints, newest, ended := map[string]changes.Checkpoint{}, map[string]time.Time{}, map[string]time.Time{}
	for _, pair := range pairs {
		checkpoints[pair] = changes.Checkpoint{Covered: []changes.Interval{{From: start.Add(-24 * time.Hour), To: start.Add(-DefaultChangeOverlap)}}}
	}
	var sweeps []int
	for poll := 1; poll <= 12; poll++ {
		now := start.Add(time.Duration(poll) * 5 * time.Minute)
		var wanted []changes.Interval
		sweep := false
		for _, pair := range pairs {
			span := planChangeSpan(checkpoints[pair], now, DefaultChangeLookback, newest[pair], ended[pair], options)
			wanted = append(wanted, span.windows...)
			if span.sweep {
				sweep = true
				checkpoint := checkpoints[pair]
				checkpoint.Covered = append(checkpoint.Covered, changes.Interval{From: span.windows[0].From, To: now.Add(-DefaultChangeOverlap)})
				checkpoints[pair] = checkpoint
			}
			ended[pair] = now
		}
		// us-east-1 is busy; the global stream stays quiet.
		newest["us-east-1"] = now.Add(-3 * time.Minute)
		if sweep {
			sweeps = append(sweeps, poll)
			continue
		}
		var read time.Duration
		for _, window := range unionNewestFirst(wanted) {
			read += window.To.Sub(window.From)
		}
		if poll > 1 && read > 15*time.Minute {
			t.Errorf("steady poll %d read %s of us-east-1 and the global stream; want the stretch since the last poll", poll, read)
		}
	}
	if len(sweeps) > 4 {
		t.Fatalf("sweeps at polls %v; want about every third poll, not every poll", sweeps)
	}

	// A real poll records where its read ended for both pairs it reads.
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	mustSync(t, h, target(productionAccount, "us-east-1"), KindChanges)
	for _, pair := range pairs {
		if _, ok := h.collector.readEnds.Load(productionAccount + "/" + pair); !ok {
			t.Errorf("the us-east-1 poll recorded no read end for %s", pair)
		}
	}
}

// A local clock five minutes ahead of AWS: a change that came after the
// last whole read started, in AWS time, is re-read, not taken for history
// the read already holds.
func TestClockAheadOfAWSStillReReadsAFreshChange(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	awsNow := time.Now().UTC().Truncate(time.Second)
	h.fake.SetClock(func() time.Time { return awsNow })
	local := awsNow.Add(5 * time.Minute)
	clock := func() time.Time { return local }
	collector := New(h.store, h.limiter, WithHTTPClient(h.fake.HTTPClient()), WithSleep(noSleep), WithRetries(0), WithClock(clock))
	if _, err := collector.Sync(context.Background(), target(productionAccount), KindChanges); err != nil {
		t.Fatal(err)
	}
	if ahead := collector.clockAhead(productionAccount); ahead < 5*time.Minute {
		t.Fatalf("the poll measured the local clock %s ahead; want at least 5m", ahead)
	}
	var feed []model.Change
	scheduler := NewScheduler(collector, func(context.Context) []Target { return nil }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(clock), WithChangeFeed(func(context.Context, string, time.Time, time.Time) ([]model.Change, error) { return feed, nil }))
	scheduler.scanChanges(context.Background(), productionAccount, Intervals{}.Effective())
	vpc := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	readStart := local.Add(-2 * time.Minute)
	state := &unitState{wholeReadAt: readStart, last: readStart, committed: true}
	scheduler.mu.Lock()
	scheduler.units[vpc.Key()] = state
	scheduler.mu.Unlock()
	change := func(id string, at time.Time) model.Change {
		return model.Change{ID: id, Time: at, Account: productionAccount, Region: testRegion, Service: "ec2", EventSource: "ec2.amazonaws.com",
			EventName: "AuthorizeSecurityGroupIngress", Resources: []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":security-group/sg-1"}}
	}
	// In AWS time the read started five minutes before readStart.
	feed = []model.Change{change("before-the-read", readStart.Add(-5*time.Minute-10*time.Minute))}
	scheduler.scanChanges(context.Background(), productionAccount, Intervals{}.Effective())
	if state.changed {
		t.Fatal("a change ten minutes before the read started was re-read")
	}
	feed = []model.Change{change("after-the-read", readStart.Add(-5*time.Minute+time.Minute))}
	scheduler.scanChanges(context.Background(), productionAccount, Intervals{}.Effective())
	if !state.changed {
		t.Fatal("a change a minute after the read started, in AWS time, was taken for history the read holds")
	}
}

// Until an hour of the account's changes has been watched, a burst of
// re-reads after a start projects no more re-reads a day than the unit's
// re-read rule allows: one a re-read window for tags, not the burst's rate
// scaled from fifteen minutes.
func TestABurstAfterAStartProjectsAtMostTheModelledRate(t *testing.T) {
	now := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return nil }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }))
	tags := model.Unit{Account: productionAccount, Region: testRegion, Service: snapshot.TagService}
	plan := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}
	project := func(observed time.Duration, reads int) float64 {
		scheduler.mu.Lock()
		defer scheduler.mu.Unlock()
		state := &unitState{calls: 10, measured: true, last: now}
		for index := range reads {
			state.changeReads = append(state.changeReads, changeRead{at: now.Add(-time.Duration(index) * time.Minute), calls: 3})
		}
		scheduler.units = map[string]*unitState{tags.Key(): state}
		scheduler.observedSince[productionAccount] = now.Add(-observed)
		day, _ := scheduler.projectDay(productionAccount, Intervals{}, plan, map[string]bool{}, now)
		return day
	}
	modelled := modelledRereads(snapshot.TagService, Intervals{}) * 3
	if got := project(15*time.Minute, 12) - project(15*time.Minute, 0); got > modelled {
		t.Errorf("a burst of 12 re-reads in the first 15 minutes projected %.0f calls a day; want at most the modelled %.0f", got, modelled)
	}
	if got := project(15*time.Minute, 2) - project(15*time.Minute, 0); got != 2*3*24 {
		t.Errorf("two re-reads in the first 15 minutes projected %.0f calls a day; want them scaled from an hour, %d", got, 2*3*24)
	}
}

// A whole re-read a change drove starts the unit's cadence again, so the
// projected day counts it once: as a re-read, in place of a cadence run.
// A run the cadence made due is the cadence's, even with a change to read.
func TestAChangeDrivenWholeReadIsCountedOnce(t *testing.T) {
	now := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	var runs []Target
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return nil }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }))
	scheduler.syncUnits = func(_ context.Context, target Target, _ []Kind, only map[string]bool) (Report, error) {
		runs = append(runs, target)
		var report Report
		for key := range only {
			parts := strings.SplitN(key, "/", 3)
			report.Units = append(report.Units, UnitReport{Unit: model.Unit{Account: parts[0], Region: parts[1], Service: parts[2]}, Outcome: OutcomeCommitted,
				Calls: 10, Named: len(target.named[key])})
		}
		return report, nil
	}
	sqs := model.Unit{Account: productionAccount, Region: testRegion, Service: "sqs"}
	plan := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}
	project := func(reads ...changeRead) float64 {
		scheduler.mu.Lock()
		defer scheduler.mu.Unlock()
		scheduler.units = map[string]*unitState{sqs.Key(): {calls: 10, measured: true, last: now, changeReads: reads}}
		scheduler.observedSince[productionAccount] = now.Add(-30 * time.Hour)
		day, _ := scheduler.projectDay(productionAccount, Intervals{}, plan, map[string]bool{}, now)
		return day
	}
	cadenceRuns := project() / 10
	var whole []changeRead
	for index := range 8 {
		whole = append(whole, changeRead{at: now.Add(-time.Duration(index) * time.Hour), calls: 10, whole: true})
	}
	if got, want := project(whole...), 80+10*max(cadenceRuns-8, 0); got != want {
		t.Errorf("eight whole re-reads of 10 calls over a watched day projected %.0f with %.0f cadence runs; want %.0f, each run once", got, cadenceRuns, want)
	}
	if got, want := project(changeRead{at: now, calls: 1}, changeRead{at: now, calls: 1}), 10*cadenceRuns+2; got != want {
		t.Errorf("two named re-reads of one call projected %.0f; want the cadence's %.0f and the two calls", got, 10*cadenceRuns)
	}

	// Every unit but two just ran; sqs is due on its cadence with a change,
	// the snapshot sharing read only for a change.
	tgt := Target{AccountID: productionAccount, Regions: []string{testRegion}}
	snapshots := model.Unit{Account: productionAccount, Region: testRegion, Service: serviceDBSnapshots}
	scheduler.mu.Lock()
	scheduler.units = map[string]*unitState{}
	for _, unit := range Plan(productionAccount, tgt.Regions, KindInventory) {
		scheduler.units[unit.Key()] = &unitState{last: now, committed: true, measured: true, calls: 1}
	}
	scheduler.units[sqs.Key()] = &unitState{last: now.Add(-7 * time.Hour), changed: true, committed: true, measured: true, calls: 10}
	shared := &unitState{last: now.Add(-time.Hour), changed: true, committed: true, measured: true, calls: 10}
	shared.stale.add(nil, false)
	shared.stale.drove("share-1")
	scheduler.units[snapshots.Key()] = shared
	scheduler.mu.Unlock()
	if _, ok := scheduler.runUnitsReport(context.Background(), tgt, KindInventory, Intervals{}, plan, false); !ok {
		t.Fatal("the pass stopped")
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	if reads := scheduler.units[sqs.Key()].changeReads; len(reads) != 0 {
		t.Errorf("the cadence's run of sqs was also counted as %d change-driven re-reads", len(reads))
	}
	if reads := scheduler.units[snapshots.Key()].changeReads; len(reads) != 1 {
		t.Errorf("the snapshot sharing re-read was counted %d times; want once", len(reads))
	}
	if len(runs) != 1 || !slices.Equal(runs[0].driven[snapshots.Key()], []string{"share-1"}) {
		t.Errorf("the pass ran %+v; want the snapshot sharing read told the change that drove it", runs)
	}
}

// A change-driven run of a rotating read reads the item the change just
// touched, before the change settles past CloudTrail's late delivery.
func TestRotatingReReadReadsTheItemThatJustChanged(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetDBSnapshots(5000)
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: serviceDBSnapshots}
	only := map[string]bool{unit.Key(): true}
	if err := h.store.AppendChanges(productionAccount, testRegion, nil, []changes.Interval{{From: clock.Now().Add(-7 * time.Hour), To: clock.Now()}}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, only); err != nil {
		t.Fatal(err)
	}
	const index = 4321
	name := fakeaws.WorldDBSnapshot(index)
	arn := model.ARN("aws", "rds", testRegion, productionAccount, "snapshot:"+name)
	clock.Advance(10 * time.Minute)
	h.fake.SetDBSnapshotPublic(index)
	change := model.Change{ID: "share-" + name, Time: clock.Now().Add(-time.Minute), Account: productionAccount, Region: testRegion, Service: "rds",
		EventName: "ModifyDBSnapshotAttribute", Resources: []string{arn}}
	if err := h.store.AppendChanges(productionAccount, testRegion, []model.Change{change},
		[]changes.Interval{{From: clock.Now().Add(-time.Hour), To: clock.Now()}}, ""); err != nil {
		t.Fatal(err)
	}
	tgt := target(productionAccount)
	tgt.driven = map[string][]string{unit.Key(): {change.ID}}
	if _, err := h.collector.sync(context.Background(), tgt, []Kind{KindInventory}, only); err != nil {
		t.Fatal(err)
	}
	if record := exposureResources(t, h, productionAccount)[arn+"#share"]; record.Attributes[model.AttrPublic] != "yes" {
		t.Fatalf("the snapshot shared a minute ago reads %+v on the run its change drove; want public", record)
	}
}

// Karpenter launches through instant fleets all day. A fleet or launch that
// names its instances re-reads their interfaces on the next poll; one that
// names none re-reads the whole network, merged within the re-read window,
// not on every poll.
func TestLaunchesReReadTheLaunchedInterfaces(t *testing.T) {
	shape := realAccountShapes()[0]
	const region = "ap-southeast-1"
	arn := func(resource string) string { return "arn:aws:ec2:" + region + ":" + shape.account + ":" + resource }
	var named, unnamed time.Time
	_, _, run := shapeMinutes(t, shape, false, 5*60, func(minute int, run *shapeRun, _ *Scheduler) {
		launch := func(id, name string, resources ...string) {
			run.write(region, model.Change{ID: id, Time: run.clock.Now(), Account: shape.account, Region: region, Service: "ec2",
				EventSource: "ec2.amazonaws.com", EventName: name, Resources: resources})
		}
		switch {
		case minute == 120:
			named = run.clock.Now()
			launch("fleet", "CreateFleet", arn("instance/i-b"), arn("instance/i-a"))
			launch("run", "RunInstances", arn("instance/i-c"), arn("subnet/subnet-1"), arn("security-group/sg-1"))
		case minute >= 180 && minute < 240 && minute%5 == 0:
			if unnamed.IsZero() {
				unnamed = run.clock.Now()
			}
			launch(fmt.Sprintf("later-%d", minute), "CreateFleet")
		}
	})
	vpc := model.Unit{Account: shape.account, Region: region, Service: "vpc"}.Key()
	want := []string{arn("instance/i-a"), arn("instance/i-b"), arn("instance/i-c")}
	if runs := changeRuns(run, vpc, named, named.Add(6*time.Minute)); len(runs) != 1 || !slices.Equal(runs[0], want) {
		t.Fatalf("after two launches the network read ran %v; want one run of the three launched instances", runs)
	}
	runs := changeRuns(run, vpc, unnamed, unnamed.Add(time.Hour))
	for _, fetched := range runs {
		if len(fetched) != 0 {
			t.Fatalf("a launch naming no instance re-read %v; want whole reads", fetched)
		}
	}
	if len(runs) < 3 || len(runs) > 5 {
		t.Fatalf("an hour of launches naming no instance, one every poll, re-read the network %d times; want about one a re-read window (4), not every poll (12)", len(runs))
	}
}

// Named re-reads on every poll of a busy cluster never hold back the whole
// network read a launch naming no instance asked for: it runs within the
// re-read window of the launch, plus one poll.
func TestNamedReReadsNeverHoldBackALaunchsWholeRead(t *testing.T) {
	now := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return nil }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }))
	vpc := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	var whole []time.Time
	scheduler.syncUnits = func(_ context.Context, target Target, _ []Kind, only map[string]bool) (Report, error) {
		var report Report
		for key := range only {
			parts := strings.SplitN(key, "/", 3)
			named := len(target.named[key])
			if key == vpc.Key() && named == 0 {
				whole = append(whole, now)
			}
			report.Units = append(report.Units, UnitReport{Unit: model.Unit{Account: parts[0], Region: parts[1], Service: parts[2]}, Outcome: OutcomeCommitted,
				Calls: 1, Named: named})
		}
		return report, nil
	}
	tgt := Target{AccountID: productionAccount, Regions: []string{testRegion}}
	plan := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}
	scheduler.mu.Lock()
	for _, unit := range Plan(productionAccount, tgt.Regions, KindInventory) {
		scheduler.units[unit.Key()] = &unitState{last: now, committed: true, measured: true, calls: 1}
	}
	scheduler.mu.Unlock()
	launched := now.Add(time.Hour)
	for poll := 0; poll < 36; poll++ {
		scheduler.mu.Lock()
		state := scheduler.units[vpc.Key()]
		state.changed = true
		state.stale.add([]string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":network-interface/eni-1"}, true)
		if now.Equal(launched) {
			state.stale.readLater(now)
		}
		scheduler.mu.Unlock()
		if _, ok := scheduler.runUnitsReport(context.Background(), tgt, KindInventory, Intervals{}, plan, false); !ok {
			t.Fatal("the pass stopped")
		}
		now = now.Add(5 * time.Minute)
	}
	var after []time.Time
	for _, at := range whole {
		if !at.Before(launched) {
			after = append(after, at)
		}
	}
	if len(after) == 0 || after[0].After(launched.Add(ChangeRereadWindow+5*time.Minute)) {
		t.Fatalf("with named re-reads every poll, the launch at %s was read whole at %v; want within %s and one poll", launched, after, ChangeRereadWindow)
	}
	if len(after) != 1 {
		t.Fatalf("the launch's whole read ran %d times %v; want once: a whole read clears it", len(after), after)
	}
}

// When the merge leaves records as another replica's newer generation holds
// them, every one a re-read can fetch by ID is read again on the next poll,
// not only the named ones: here the interface of a named instance.
func TestHeldInterfacesOfANamedInstanceAreReadAgain(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	only := map[string]bool{unit.Key(): true}
	if report, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, only); err != nil || report.Failed() != 0 {
		t.Fatalf("whole read = %+v, %v", report, err)
	}
	eni := "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":network-interface/" + fakeaws.WorldNetworkInterface
	instance := "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":instance/i-0123456789abcdef0"
	other := func() {
		current, _, _, err := h.store.Current(context.Background(), unit)
		if err != nil {
			t.Error(err)
			return
		}
		resources := slices.Clone(current.Resources)
		for index, resource := range resources {
			if resource.ARN == eni {
				resource.State = "read-later"
				resources[index] = resource
			}
		}
		if _, err := h.store.Writer(productionAccount).Commit(unit, snapshot.Candidate{Resources: resources, Health: current.Health, Flags: current.Flags,
			DetailGaps: current.DetailGaps}); err != nil {
			t.Error(err)
		}
	}
	client := &commitBetween{next: h.fake.HTTPClient(), other: other, match: []string{"Action=DescribeNetworkInterfaces", "attachment.instance-id"}}
	replica := New(h.store, h.limiter, WithHTTPClient(client), WithSleep(noSleep), WithRetries(0))
	tgt := target(productionAccount)
	tgt.named = map[string][]string{unit.Key(): {instance}}
	report, err := replica.sync(context.Background(), tgt, []Kind{KindInventory}, only)
	if err != nil || len(report.Units) != 1 || report.Units[0].Outcome != OutcomeCommitted {
		t.Fatalf("named re-read = %+v, %v; want a committed re-read", report, err)
	}
	if !slices.Equal(report.Units[0].Held, []string{eni}) {
		t.Fatalf("the merge held %v for the next poll; want the interface %s", report.Units[0].Held, eni)
	}
}

// A launch naming no instance on every poll, with named changes on some:
// the whole network read runs within the re-read window of the first
// launch, and again within the window of the first launch after it. Named
// runs between neither clear nor push back the wait, and a launch while one
// waits does not restart it.
func TestEveryPollLaunchesReadTheWholeNetworkEachWindow(t *testing.T) {
	start := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	now := start
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return nil }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }))
	vpc := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	var whole []time.Time
	scheduler.syncUnits = func(_ context.Context, target Target, _ []Kind, only map[string]bool) (Report, error) {
		var report Report
		for key := range only {
			parts := strings.SplitN(key, "/", 3)
			named := len(target.named[key])
			if key == vpc.Key() && named == 0 {
				whole = append(whole, now)
			}
			report.Units = append(report.Units, UnitReport{Unit: model.Unit{Account: parts[0], Region: parts[1], Service: parts[2]}, Outcome: OutcomeCommitted,
				Calls: 1, Named: named})
		}
		return report, nil
	}
	tgt := Target{AccountID: productionAccount, Regions: []string{testRegion}}
	plan := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}
	scheduler.mu.Lock()
	for _, unit := range Plan(productionAccount, tgt.Regions, KindInventory) {
		scheduler.units[unit.Key()] = &unitState{last: start, committed: true, measured: true, calls: 1}
	}
	// A change was just re-read: the next one waits for the window.
	scheduler.units[vpc.Key()].changeReadAt = start.Add(-time.Minute)
	scheduler.mu.Unlock()
	namedPolls := map[int]bool{1: true, 2: true, 5: true, 6: true}
	for poll := 0; poll < 12; poll++ {
		scheduler.mu.Lock()
		state := scheduler.units[vpc.Key()]
		state.changed = true
		state.stale.readLater(now)
		if namedPolls[poll] {
			state.stale.add([]string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":security-group/sg-1"}, true)
		}
		scheduler.mu.Unlock()
		if _, ok := scheduler.runUnitsReport(context.Background(), tgt, KindInventory, Intervals{}, plan, false); !ok {
			t.Fatal("the pass stopped")
		}
		now = now.Add(5 * time.Minute)
	}
	if len(whole) < 2 {
		t.Fatalf("launches every poll for an hour read the network whole at %v; want once a re-read window", whole)
	}
	if whole[0].After(start.Add(ChangeRereadWindow)) {
		t.Errorf("the first whole read ran at %s; want within %s of the first launch at %s", whole[0], ChangeRereadWindow, start)
	}
	next := whole[0].Add(5 * time.Minute)
	if whole[1].After(next.Add(ChangeRereadWindow)) {
		t.Errorf("the second whole read ran at %s; want within %s of the next launch at %s", whole[1], ChangeRereadWindow, next)
	}
}

// Each event that can put an interface on the internet, or take it off,
// re-reads what it names on the next poll: the interfaces (by ID), or the
// instances started or addressed (by their attached interfaces). The
// subnet, groups and Elastic IP the event names beside them changed
// nothing, and a name CloudTrail hides is not usable.
func TestEachInterfaceEventReReadsWhatItNamesOnTheNextPoll(t *testing.T) {
	shape := realAccountShapes()[0]
	const region = "ap-southeast-1"
	arn := func(resource string) string { return "arn:aws:ec2:" + region + ":" + shape.account + ":" + resource }
	eni, instance := arn("network-interface/eni-0fa1b2c3"), arn("instance/i-0fa1b2c3")
	for _, tc := range []struct {
		name, event string
		resources   []string
		want        []string
		fields      map[string]string
	}{
		{"created", "CreateNetworkInterface", []string{eni, arn("subnet/subnet-0fa1b2c3"), arn("security-group/sg-0fa1b2c3")}, []string{eni}, nil},
		{"attached", "AttachNetworkInterface", []string{eni, instance}, []string{eni}, nil},
		{"attached to an instance CloudTrail hides", "AttachNetworkInterface", []string{eni, arn("instance/HIDDEN_DUE_TO_SECURITY_REASONS")}, []string{eni}, nil},
		{"deleted", "DeleteNetworkInterface", []string{eni}, []string{eni}, nil},
		{"IPv6 address given", "AssignIpv6Addresses", []string{eni}, []string{eni}, nil},
		{"IPv6 address taken", "UnassignIpv6Addresses", []string{eni}, []string{eni}, nil},
		{"Elastic IP given to an interface", "AssociateAddress", []string{arn("elastic-ip/eipalloc-0fa1b2c3"), eni}, []string{eni}, nil},
		{"Elastic IP given to an instance", "AssociateAddress", []string{arn("elastic-ip/eipalloc-0fa1b2c3"), instance}, []string{instance}, nil},
		{"instances started", "StartInstances", []string{arn("instance/i-0fa1b2c4"), instance}, []string{instance, arn("instance/i-0fa1b2c4")}, nil},
		{"groups changed", "ModifyNetworkInterfaceAttribute", []string{eni, arn("security-group/sg-0fa1b2c3")}, []string{eni}, nil},
		{"private address taken", "UnassignPrivateIpAddresses", []string{eni}, []string{eni}, nil},
		{"private address moved here", "AssignPrivateIpAddresses", []string{eni}, []string{eni}, map[string]string{changes.FieldAllowReassignment: "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var at time.Time
			_, _, run := shapeMinutes(t, shape, false, 130, func(minute int, run *shapeRun, _ *Scheduler) {
				if minute == 120 {
					at = run.clock.Now()
					run.write(region, model.Change{ID: tc.name, Time: at, Account: shape.account, Region: region, Service: "ec2",
						EventSource: "ec2.amazonaws.com", EventName: tc.event, Resources: tc.resources, Fields: tc.fields})
				}
			})
			vpc := model.Unit{Account: shape.account, Region: region, Service: "vpc"}.Key()
			if runs := changeRuns(run, vpc, at, at.Add(6*time.Minute)); len(runs) != 1 || !slices.Equal(runs[0], tc.want) {
				t.Fatalf("after %s %v the network read ran %v within the poll; want one run of %v", tc.event, tc.resources, runs, tc.want)
			}
		})
	}
}

// An interface event that names nothing the network read can fetch alone
// reads the network whole. One that can open a way in (an attach, an
// address, a start, a group change) does so on the next poll. One that can
// only close one or make an interface nobody uses yet (a detach, which
// names only its attachment, a create whose ID CloudTrail hides, as for
// Glue jobs, a delete, an address taken) waits for the re-read window:
// at worst a finding clears late.
func TestInterfaceEventsNamingNothingUsableReadTheWholeNetwork(t *testing.T) {
	vpc := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	hidden := "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":network-interface/HIDDEN_DUE_TO_SECURITY_REASONS"
	for name, later := range map[string]bool{
		"DetachNetworkInterface": true, "CreateNetworkInterface": true, "DeleteNetworkInterface": true, "DisassociateAddress": true, "UnassignIpv6Addresses": true,
		"UnassignPrivateIpAddresses": true,
		"AttachNetworkInterface":     false, "AssociateAddress": false, "AssignIpv6Addresses": false, "StartInstances": false, "ModifyNetworkInterfaceAttribute": false,
		"AssignPrivateIpAddresses": false,
	} {
		change := model.Change{EventName: name, Resources: []string{hidden}}
		if name == "AssignPrivateIpAddresses" {
			change = reassigned(model.Change{EventName: name, EventSource: "ec2.amazonaws.com", Resources: []string{hidden}})
		}
		if named, ok := namedFor(change, vpc); ok {
			t.Errorf("%s naming a hidden interface is read by ID as %v; want the whole network", name, named)
		}
		if wholeLater(change, vpc) != later {
			t.Errorf("%s naming nothing usable waits for the re-read window: %v; want %v", name, !later, later)
		}
	}
}

// Requests that start instances later, and interface churn that names
// nothing usable, arrive on every poll of a busy cluster: a spot or fleet
// request (no instance yet), a Glue job's interface whose ID CloudTrail
// hides, a detach that names only its attachment. Each queues a whole
// network read merged within the re-read window, so an hour of them re-reads
// the network about once a window, not on every poll.
func TestRequestsAndChurnNamingNothingQueueAWholeNetworkRead(t *testing.T) {
	shape := realAccountShapes()[0]
	const region = "ap-southeast-1"
	arn := func(resource string) string { return "arn:aws:ec2:" + region + ":" + shape.account + ":" + resource }
	for name, resources := range map[string][]string{
		"RequestSpotInstances":   {arn("spot-instances-request/sir-0fa1b2c3")},
		"RequestSpotFleet":       {arn("spot-fleet-request/sfr-0fa1b2c3")},
		"ModifyFleet":            nil,
		"ModifySpotFleetRequest": nil,
		"CreateNetworkInterface": {arn("network-interface/HIDDEN_DUE_TO_SECURITY_REASONS")},
		"DetachNetworkInterface": nil,
	} {
		t.Run(name, func(t *testing.T) {
			var first time.Time
			_, _, run := shapeMinutes(t, shape, false, 185, func(minute int, run *shapeRun, _ *Scheduler) {
				if minute >= 120 && minute < 180 && minute%5 == 0 {
					if first.IsZero() {
						first = run.clock.Now()
					}
					run.write(region, model.Change{ID: fmt.Sprintf("%s-%d", name, minute), Time: run.clock.Now(), Account: shape.account, Region: region,
						Service: "ec2", EventSource: "ec2.amazonaws.com", EventName: name, Resources: resources})
				}
			})
			vpc := model.Unit{Account: shape.account, Region: region, Service: "vpc"}.Key()
			runs := changeRuns(run, vpc, first, first.Add(time.Hour))
			for _, fetched := range runs {
				if len(fetched) != 0 {
					t.Fatalf("%s re-read %v; want whole reads", name, fetched)
				}
			}
			if len(runs) < 3 || len(runs) > 5 {
				t.Fatalf("an hour of %s on every poll re-read the network %d times; want about one a re-read window (4), not every poll (12)", name, len(runs))
			}
		})
	}
}

// A failed call changed nothing, and neither did a dry run, which AWS
// answers with Client.DryRunOperation when it would have worked: busy EKS
// accounts dry-run nearly every fleet and launch and some interfaces. They
// re-read nothing, in any unit. A dry run stored without its error is
// still one.
func TestFailedAndDryRunEventsReReadNothing(t *testing.T) {
	instance := "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":instance/i-0fa1b2c3"
	for _, tc := range []struct{ service, name, code string }{
		{"ec2", "CreateFleet", "Client.DryRunOperation"},
		{"ec2", "RunInstances", "Client.DryRunOperation"},
		{"ec2", "CreateNetworkInterface", "Client.DryRunOperation"},
		{"ec2", "DeleteNetworkInterface", "Client.InvalidNetworkInterfaceID.NotFound"},
		{"ec2", "AuthorizeSecurityGroupIngress", "Client.UnauthorizedOperation"},
		{"ec2", "ModifyNetworkInterfaceAttribute", "Client.InvalidNetworkInterfaceId.Malformed"},
		{"kms", "PutKeyPolicy", "AccessDeniedException"},
	} {
		change := model.Change{Account: productionAccount, Region: testRegion, Service: tc.service, EventSource: tc.service + ".amazonaws.com",
			EventName: tc.name, ErrorCode: tc.code, Resources: []string{instance}}
		if units := servicesOf(change); len(units) != 0 {
			t.Errorf("%s failed with %s re-reads %v; want nothing", tc.name, tc.code, units)
		}
	}
	event := changes.Event{ID: "dry", Name: "CreateNetworkInterface", Source: "ec2.amazonaws.com", Time: time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC),
		Raw: `{"eventVersion":"1.09","userIdentity":{"type":"AssumedRole","invokedBy":"eks.amazonaws.com"},"requestParameters":{"subnetId":"subnet-0a1b2c3d","dryRun":true}}`}
	change, ok := changes.Normalize(productionAccount, testRegion, event)
	if !ok || change.ErrorCode == "" || len(servicesOf(change)) != 0 {
		t.Fatalf("a dry run with no error stored as %+v re-reads %v; want it taken as failed, re-reading nothing", change, servicesOf(change))
	}
}

// A task ECS starts on Fargate with a public address gets an interface
// ECS creates: CloudTrail names it only in the response. The change names
// that interface, and the network read re-reads it by ID; the subnet and
// groups the request named are not read. A Glue job's interface, whose ID
// CloudTrail hides, names none.
func TestAFargateTaskInterfaceIsReadByID(t *testing.T) {
	create := func(id string) model.Change {
		t.Helper()
		event := changes.Event{ID: "create-" + id, Name: "CreateNetworkInterface", Source: "ec2.amazonaws.com", Time: time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC),
			Raw: `{"eventVersion":"1.09","userIdentity":{"type":"AWSService","invokedBy":"ecs.amazonaws.com"},` +
				`"requestParameters":{"subnetId":"subnet-0a1b2c3d","groupSet":{"items":[{"groupId":"sg-0a1b2c3d"}]}},` +
				`"responseElements":{"networkInterface":{"networkInterfaceId":"` + id + `","subnetId":"subnet-0a1b2c3d","status":"pending"}}}`}
		change, ok := changes.Normalize(productionAccount, testRegion, event)
		if !ok {
			t.Fatal("the created interface was not stored as a change")
		}
		return change
	}
	change := create("eni-0123456789abcdef0")
	if !slices.Contains(servicesOf(change), "vpc") {
		t.Fatalf("the Fargate task's interface re-reads %v; want the network read", servicesOf(change))
	}
	vpc := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	want := []string{"arn:aws:ec2:" + testRegion + ":" + productionAccount + ":network-interface/eni-0123456789abcdef0"}
	if named, ok := namedFor(change, vpc); !ok || !slices.Equal(named, want) {
		t.Fatalf("the Fargate task's interface is read as %v (by ID %v); want %v", named, ok, want)
	}
	glue := create("HIDDEN_DUE_TO_SECURITY_REASONS")
	if named, ok := namedFor(glue, vpc); ok || !wholeLater(glue, vpc) {
		t.Fatalf("a Glue job's hidden interface is read as %v (by ID %v); want a whole read within the re-read window", named, ok)
	}
}

// A start names every instance it started, in its request: each one's
// interfaces are read, since a stopped instance's stored interface has no
// public address and the started one may.
func TestStartInstancesReadsEveryStartedInstancesInterfaces(t *testing.T) {
	event := changes.Event{ID: "start", Name: "StartInstances", Source: "ec2.amazonaws.com", Time: time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC),
		Raw: `{"eventVersion":"1.09","requestParameters":{"instancesSet":{"items":[{"instanceId":"i-0aaa0aaa"},{"instanceId":"i-0bbb0bbb"}]}}}`}
	change, ok := changes.Normalize(productionAccount, testRegion, event)
	if !ok {
		t.Fatal("the start was not stored as a change")
	}
	instance := func(id string) string {
		return "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":instance/" + id
	}
	named, ok := namedFor(change, model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"})
	if !ok || !slices.Equal(named, []string{instance("i-0aaa0aaa"), instance("i-0bbb0bbb")}) {
		t.Fatalf("a start of two instances re-reads %v (by ID %v); want both instances' interfaces", named, ok)
	}
}

// interfaceAnswers answers DescribeNetworkInterfaces for interfaces the
// fake world does not hold, the way EC2 answers them: a list of IDs fails
// the whole call on the first unknown one, naming only it; a filter on
// network-interface-id leaves unknown IDs out; either fails as malformed,
// naming no ID, for an ID EC2 refuses outright. Every other request goes to
// the fake.
type interfaceAnswers struct {
	next aws.HTTPClient
	mu   sync.Mutex
	// items are the interfaces AWS holds, by ID; malformed are IDs it
	// refuses as malformed.
	items     map[string]string
	malformed map[string]bool
	asked     [][]string
}

func (answers *interfaceAnswers) set(id, item string) {
	answers.mu.Lock()
	defer answers.mu.Unlock()
	if item == "" {
		delete(answers.items, id)
		return
	}
	answers.items[id] = item
}

func (answers *interfaceAnswers) calls() int {
	answers.mu.Lock()
	defer answers.mu.Unlock()
	return len(answers.asked)
}

func (answers *interfaceAnswers) Do(request *http.Request) (*http.Response, error) {
	if request.Body == nil {
		return answers.next.Do(request)
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	values, err := url.ParseQuery(string(body))
	if err != nil || values.Get("Action") != "DescribeNetworkInterfaces" {
		return answers.next.Do(request)
	}
	byFilter := values.Get("Filter.1.Name") == "network-interface-id"
	key := "NetworkInterfaceId.%d"
	if byFilter {
		key = "Filter.1.Value.%d"
	}
	var ids []string
	for index := 1; values.Get(fmt.Sprintf(key, index)) != ""; index++ {
		ids = append(ids, values.Get(fmt.Sprintf(key, index)))
	}
	if len(ids) == 0 {
		return answers.next.Do(request)
	}
	answers.mu.Lock()
	defer answers.mu.Unlock()
	answers.asked = append(answers.asked, ids)
	refuse := func(code, message string) (*http.Response, error) {
		answer := `<Response><Errors><Error><Code>` + code + `</Code><Message>` + message + `</Message></Error></Errors><RequestID>test</RequestID></Response>`
		return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Header: http.Header{"Content-Type": {"text/xml"}},
			Body: io.NopCloser(strings.NewReader(answer)), Request: request}, nil
	}
	items := ""
	for _, id := range ids {
		switch {
		case answers.malformed[id]:
			// EC2 spells this code with "Id", and NotFound with "ID".
			return refuse("InvalidNetworkInterfaceID.Malformed", "Invalid id (expecting \"eni-...\")")
		case answers.items[id] == "" && !byFilter:
			return refuse("InvalidNetworkInterfaceID.NotFound", "The networkInterface ID '"+id+"' does not exist")
		case answers.items[id] != "":
			items += "<item><networkInterfaceId>" + id + "</networkInterfaceId>" + answers.items[id] + "</item>"
		}
	}
	answer := `<DescribeNetworkInterfacesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>test</requestId><networkInterfaceSet>` +
		items + `</networkInterfaceSet></DescribeNetworkInterfacesResponse>`
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": {"text/xml"}},
		Body: io.NopCloser(strings.NewReader(answer)), Request: request}, nil
}

// namedVPCRun runs the network read of the production account once: whole
// with no ARNs, else a re-read of the named ones.
func namedVPCRun(t *testing.T, collector *Collector, arns ...string) UnitReport {
	t.Helper()
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	tgt := target(productionAccount)
	if len(arns) > 0 {
		tgt.named = map[string][]string{unit.Key(): arns}
	}
	report, err := collector.sync(context.Background(), tgt, []Kind{KindInventory}, map[string]bool{unit.Key(): true})
	if err != nil || len(report.Units) != 1 {
		t.Fatalf("sync = %+v, %v; want one run", report, err)
	}
	return report.Units[0]
}

// storedVPC is the production account's stored network read, by ARN.
func storedVPC(t *testing.T, store *snapshot.Store) map[string]model.Resource {
	t.Helper()
	generation, _, ok, err := store.Current(context.Background(), model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"})
	if err != nil || !ok {
		t.Fatalf("stored read: %v %v", ok, err)
	}
	return recordsByARN(generation.Resources)
}

// Glue and the VPC CNI create interfaces that live about four minutes: by
// the next poll most are gone. A poll's interfaces are read in one call
// filtered by their IDs, and the ones not in the answer are dropped from
// the stored unit. A list of IDs would fail once for each one gone, since
// EC2 names only the first unknown ID.
func TestAPollsInterfacesAreOneFilteredCallAndTheGoneOnesDropped(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	answers := &interfaceAnswers{next: h.fake.HTTPClient(), items: map[string]string{}}
	collector := New(h.store, h.limiter, WithHTTPClient(answers), WithSleep(noSleep), WithRetries(0),
		WithOptions(func() Options { return Options{TagAllowlist: []string{"Name"}} }))
	eni := func(id string) string {
		return "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":network-interface/" + id
	}
	short := []string{"eni-0a000001", "eni-0a000002", "eni-0a000003"}
	const kept = "eni-0b000001"
	for _, id := range append([]string{kept}, short...) {
		answers.set(id, "<subnetId>"+fakeaws.WorldSubnet+"</subnetId><status>in-use</status>")
	}
	if report := namedVPCRun(t, collector); report.Outcome != OutcomeCommitted {
		t.Fatalf("whole read = %+v", report)
	}
	if report := namedVPCRun(t, collector, eni(kept), eni(short[0]), eni(short[1]), eni(short[2])); report.Outcome != OutcomeCommitted {
		t.Fatalf("read of four live interfaces = %+v", report)
	}
	for _, id := range short {
		answers.set(id, "")
	}
	before := answers.calls()
	report := namedVPCRun(t, collector, eni(kept), eni(short[0]), eni(short[1]), eni(short[2]))
	if report.Outcome != OutcomeCommitted || report.ErrorCode != "" {
		t.Fatalf("a read of one live and three gone interfaces = %+v; want it committed", report)
	}
	if calls := answers.calls() - before; calls != 1 {
		t.Fatalf("a poll's four interfaces, three gone, took %d interface calls; want one", calls)
	}
	stored := storedVPC(t, h.store)
	if _, ok := stored[eni(kept)]; !ok {
		t.Errorf("the live interface was dropped")
	}
	for _, id := range short {
		if _, ok := stored[eni(id)]; ok {
			t.Errorf("the gone interface %s is still stored", id)
		}
	}
}

// EC2 can still refuse a read of interfaces as malformed (it does for some
// well-formed IDs it does not know), whatever the case of its code. The
// re-read then asks each interface alone and leaves the refused one out,
// so the security group and the real interface named in the same poll are
// stored on that poll; the unit neither fails nor waits for a retry. An ID
// not of the shape EC2 issues is never asked at all.
func TestAMalformedInterfaceIDDoesNotHoldBackTheOtherNamedItems(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	const refused, real = "eni-0bad0bad", "eni-0fa1b2c3"
	answers := &interfaceAnswers{next: h.fake.HTTPClient(), items: map[string]string{}, malformed: map[string]bool{refused: true}}
	collector := New(h.store, h.limiter, WithHTTPClient(answers), WithSleep(noSleep), WithRetries(0),
		WithOptions(func() Options { return Options{TagAllowlist: []string{"Name"}} }))
	arn := func(resource string) string {
		return "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":" + resource
	}
	if report := namedVPCRun(t, collector); report.Outcome != OutcomeCommitted {
		t.Fatalf("whole read = %+v", report)
	}
	answers.set(real, "<subnetId>"+fakeaws.WorldSubnet+"</subnetId><status>available</status>")
	report := namedVPCRun(t, collector, arn("security-group/"+fakeaws.WorldAdminGroup), arn("network-interface/"+refused),
		arn("network-interface/"+real), arn("network-interface/eni-zzz"), arn("network-interface/HIDDEN_DUE_TO_SECURITY_REASONS"))
	if report.Outcome != OutcomeCommitted || report.ErrorCode != "" {
		t.Fatalf("a re-read naming a refused interface ID beside a group and an interface = %+v; want it committed", report)
	}
	stored := storedVPC(t, h.store)
	if _, ok := stored[arn("network-interface/"+real)]; !ok {
		t.Errorf("the real interface named beside the refused ID was not stored")
	}
	if _, ok := stored[arn("security-group/"+fakeaws.WorldAdminGroup)]; !ok {
		t.Errorf("the security group named beside the refused ID was not stored")
	}
	for _, ids := range answers.asked {
		for _, id := range ids {
			if id == "eni-zzz" || id == "HIDDEN_DUE_TO_SECURITY_REASONS" {
				t.Errorf("EC2 was asked for %q, which is not an interface ID", id)
			}
		}
	}
	// And the change feed never names one: a malformed ID stays
	// unresolved.
	event := changes.Event{ID: "forged", Name: "ModifyNetworkInterfaceAttribute", Source: "ec2.amazonaws.com", Time: time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC),
		Resources: []string{"eni-zzz"}, Raw: `{"eventVersion":"1.09","requestParameters":{"networkInterfaceId":"eni-zzz"}}`}
	change, ok := changes.Normalize(productionAccount, testRegion, event)
	if !ok || len(change.Resources) != 0 {
		t.Fatalf("the forged event names %v; want no resource", change.Resources)
	}
	if named, byID := namedFor(change, model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}); byID {
		t.Errorf("the forged event is read by ID as %v; want a whole read", named)
	}
}

// refusedTagARN answers a tag read by ARN that holds one ARN the way the
// tagging API answers an ARN it does not accept: the whole call fails. The
// code is in another case than the API documents: matches ignore case.
// Every other request goes to the fake.
type refusedTagARN struct {
	next aws.HTTPClient
	arn  string
}

func (refused refusedTagARN) Do(request *http.Request) (*http.Response, error) {
	if request.Body != nil && strings.Contains(request.Header.Get("X-Amz-Target"), "GetResources") {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(refused.arn)) {
			return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Request: request,
				Header: http.Header{"Content-Type": {"application/x-amz-json-1.1"}, "X-Amzn-Errortype": {"invalidParameterException"}},
				Body:   io.NopCloser(strings.NewReader(`{"__type":"invalidParameterException","Message":"Invalid ResourceARN"}`))}, nil
		}
	}
	return refused.next.Do(request)
}

// A tag read by ARN that holds one ARN the tagging API refuses asks each
// ARN alone, leaves the refused one out, and stores the others' tags on
// that poll.
func TestARefusedTagARNDoesNotHoldBackTheOtherNamedTags(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	forged := "arn:aws:ec2:" + testRegion + ":" + productionAccount + ":network-interface/eni-zzz"
	collector := New(h.store, h.limiter, WithHTTPClient(refusedTagARN{next: h.fake.HTTPClient(), arn: forged}), WithSleep(noSleep), WithRetries(0),
		WithOptions(func() Options { return Options{TagAllowlist: []string{"app"}} }))
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: snapshot.TagService}
	function := "arn:aws:lambda:" + testRegion + ":" + productionAccount + ":function:" + fakeaws.WorldFunction
	tgt := target(productionAccount)
	if report, err := collector.sync(context.Background(), tgt, []Kind{KindOf(unit.Service)}, map[string]bool{unit.Key(): true}); err != nil ||
		len(report.Units) != 1 || report.Units[0].Outcome != OutcomeCommitted {
		t.Fatalf("whole tag read = %+v, %v", report, err)
	}
	tgt.named = map[string][]string{unit.Key(): {function, forged}}
	report, err := collector.sync(context.Background(), tgt, []Kind{KindOf(unit.Service)}, map[string]bool{unit.Key(): true})
	if err != nil || len(report.Units) != 1 || report.Units[0].Outcome != OutcomeCommitted {
		t.Fatalf("a tag read naming a refused ARN beside a function = %+v, %v; want it committed", report, err)
	}
	if report.Units[0].Named == 0 {
		t.Fatalf("the tag read ran whole: %+v; want a read of the named ARNs", report.Units[0])
	}
	generation, _, ok, err := h.store.Current(context.Background(), unit)
	if err != nil || !ok {
		t.Fatalf("stored tag read: %v %v", ok, err)
	}
	stored := recordsByARN(generation.Resources)
	if stored[function].Tags["app"] != "worker" {
		t.Errorf("the function named beside the refused ARN is stored as %+v; want its tags", stored[function])
	}
	if _, ok := stored[forged]; ok {
		t.Error("the refused ARN was stored")
	}
}
