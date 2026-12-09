package collect

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// The cadence table: a healthy health unit every 10 minutes, an unhealthy
// one every 2 until it has been clear for an hour; full inventory every 6
// hours, identity hourly, trails and Regions that are off daily; the daily
// target stretches inventory and policies and never health, changes or
// identity.
func TestCadenceTable(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	unit := func(service string) model.Unit {
		region := testRegion
		for _, entry := range specs {
			if entry.service == service && entry.global {
				region = model.GlobalRegion
			}
		}
		return model.Unit{Account: productionAccount, Region: region, Service: service}
	}
	hot := &unitState{hotUntil: now.Add(time.Minute), hotSince: now.Add(-time.Hour)}
	tooLong := &unitState{hotUntil: now.Add(time.Minute), hotSince: now.Add(-MaxHot)}
	cleared := &unitState{hotUntil: now.Add(-time.Second)}
	off := &unitState{off: true}
	for name, tc := range map[string]struct {
		service string
		state   *unitState
		factor  int
		want    time.Duration
	}{
		"healthy health unit":           {service: "elbv2", want: 10 * time.Minute},
		"unhealthy health unit":         {service: "elbv2", state: hot, want: 2 * time.Minute},
		"an hour clear":                 {service: "elbv2", state: cleared, want: 10 * time.Minute},
		"six hours hot":                 {service: "elbv2", state: tooLong, want: 10 * time.Minute},
		"health is never stretched":     {service: "cloudwatch", state: hot, factor: 4, want: 2 * time.Minute},
		"full inventory":                {service: "lambda", want: 6 * time.Hour},
		"inventory stretched":           {service: "lambda", factor: 2, want: 12 * time.Hour},
		"identity":                      {service: "iam", factor: 4, want: time.Hour},
		"policies":                      {service: "kms", want: 6 * time.Hour},
		"policies stretched":            {service: "s3-policy", factor: 2, want: 12 * time.Hour},
		"trails":                        {service: TrailsService, want: 24 * time.Hour},
		"changes":                       {service: snapshot.ChangeService, factor: 8, want: 5 * time.Minute},
		"a Region that is off":          {service: "elbv2", state: off, want: 24 * time.Hour},
		"an inventory unit that is off": {service: "lambda", state: off, factor: 2, want: 24 * time.Hour},
	} {
		got := cadenceOf(unit(tc.service), tc.state, Intervals{}, tc.factor, now)
		if got.Interval != tc.want {
			t.Errorf("%s: %s, want %s", name, got.Interval, tc.want)
		}
	}
	// A user's explicit health interval wins, and the fast cadence is
	// never slower than it.
	if got := cadenceOf(unit("ecs"), hot, Intervals{Health: time.Minute}, 1, now); got.Interval != time.Minute {
		t.Errorf("explicit health of 1m, hot = %s", got.Interval)
	}
	if got := cadenceOf(unit("lambda"), nil, Intervals{Inventory: 15 * time.Minute}, 1, now); got.Interval != 15*time.Minute {
		t.Errorf("explicit inventory of 15m = %s", got.Interval)
	}
}

// A unit that reports a problem is hot from that run for an hour: it stays
// on the 2-minute cadence while unhealthy and for an hour after its last
// unhealthy run, then goes back to 10 minutes.
func TestUnhealthyUnitRunsFastUntilAnHourClear(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	clock := &fakeClock{now: time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)}
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return nil },
		func() Intervals { return Intervals{} }, nil, WithSchedulerClock(clock.Now))
	elb := model.Unit{Account: productionAccount, Region: testRegion, Service: "elbv2"}
	run := func(unhealthy bool) {
		scheduler.note(Report{Units: []UnitReport{{Unit: elb, Outcome: OutcomeCommitted, Unhealthy: unhealthy}}}, Intervals{}.Effective(), clock.Now())
	}
	run(false)
	if got := scheduler.Cadence(elb); got.Interval != 10*time.Minute || got.Hot {
		t.Fatalf("healthy = %+v", got)
	}
	run(true)
	for minute := 2; minute <= 20; minute += 2 {
		clock.Advance(2 * time.Minute)
		run(minute < 10)
	}
	// Last unhealthy at +8m; at +20m it has been clear for 12 minutes.
	if got := scheduler.Cadence(elb); got.Interval != 2*time.Minute || !got.Hot {
		t.Fatalf("12 minutes clear = %+v", got)
	}
	clock.Advance(47 * time.Minute)
	if got := scheduler.Cadence(elb); got.Interval != 2*time.Minute {
		t.Fatalf("59 minutes clear = %+v", got)
	}
	clock.Advance(2 * time.Minute)
	if got := scheduler.Cadence(elb); got.Interval != 10*time.Minute || got.Hot {
		t.Fatalf("an hour clear = %+v", got)
	}
}

// harnessAt is a harness whose collector, store and fake all read one
// clock, for scheduler runs over compressed time.
func harnessAt(t *testing.T, scenario string, clock *fakeClock, options ...Option) harness {
	t.Helper()
	h := newHarness(t, scenario, append([]Option{WithClock(clock.Now)}, options...)...)
	// Compressed time: the CloudTrail lane must not pace polls in real
	// seconds. Creating it first with a high ceiling keeps it that way.
	h.limiter.Lane(limit.CloudTrailLane, 1000)
	h.fake.SetClock(clock.Now)
	h.store = snapshot.New(h.provider, h.store.Scope(), snapshot.WithClock(clock.Now))
	h.collector.store = h.store
	return h
}

// unitRuns counts how often each unit attempted a read, from the ledger
// runs. A re-read row counts as runs only its whole re-reads (each stands
// in for a cadence run); an hour of it with calls and no whole re-read
// held a re-read of named resources, counted once.
func unitRuns(t *testing.T, ledger *ledgerRecorder) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, row := range ledger.rawRows(t) {
		runs := row.Runs
		if strings.HasSuffix(row.Source, rereadSuffix) && runs == 0 && row.Calls > 0 {
			runs = 1
		}
		out[row.Region+"/"+UnitOfRow(row.Source)] += runs
	}
	return out
}

// On the scheduler: the unhealthy load balancer unit of the estate's
// workloads account runs every 2 minutes, a healthy unit every 10, and the
// full inventory once, in half an hour.
func TestSchedulerRunsUnhealthyUnitsOnTheFastCadence(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)}
	ledger := newLedgerRecorder()
	h := harnessAt(t, fakeaws.ScenarioEstateHubSpoke, clock, WithCallLedger(ledger.record))
	tgt := target(fakeaws.EstateWorkloads, fakeaws.EstateHomeRegion)
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return []Target{tgt} },
		func() Intervals { return Intervals{} }, nil, WithSchedulerClock(clock.Now))
	for minute := 0; minute < 30; minute++ {
		scheduler.RunDue(context.Background())
		clock.Advance(time.Minute)
	}
	runs := unitRuns(t, ledger)
	home := fakeaws.EstateHomeRegion + "/"
	if runs[home+"elbv2"] != 15 {
		t.Errorf("unhealthy elbv2 ran %d times in 30 minutes, want 15", runs[home+"elbv2"])
	}
	if runs[home+"ecs"] != 3 {
		t.Errorf("healthy ecs ran %d times in 30 minutes, want 3", runs[home+"ecs"])
	}
	if runs[home+"cloudwatch"] != 3 {
		t.Errorf("healthy cloudwatch ran %d times in 30 minutes, want 3", runs[home+"cloudwatch"])
	}
	if runs[home+"lambda"] != 1 || runs[home+TrailsService] != 1 {
		t.Errorf("inventory ran lambda %d, trails %d times, want once", runs[home+"lambda"], runs[home+TrailsService])
	}
}

// changeFeed serves changes the test adds, as the change feed would.
type changeFeed struct {
	mu      sync.Mutex
	changes []model.Change
}

func (feed *changeFeed) add(change model.Change) {
	feed.mu.Lock()
	feed.changes = append(feed.changes, change)
	feed.mu.Unlock()
}

func (feed *changeFeed) read(_ context.Context, account string, since, until time.Time) ([]model.Change, error) {
	feed.mu.Lock()
	defer feed.mu.Unlock()
	var out []model.Change
	for _, change := range feed.changes {
		if change.Account == account && !change.Time.Before(since) && change.Time.Before(until) {
			out = append(out, change)
		}
	}
	return out, nil
}

// Between full reads the change feed re-reads only what changed: a changed
// function re-reads the function unit at the next pass and no other, a
// change to a load balancer puts its health unit on the fast cadence for
// an hour, a tag change to a bucket re-reads the bucket unit but not the
// metered policy read, and a policy change re-reads the policy unit.
func TestChangeFeedDrivesReReads(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)}
	ledger := newLedgerRecorder()
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, WithCallLedger(ledger.record))
	feed := &changeFeed{}
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return []Target{target(productionAccount)} },
		func() Intervals { return Intervals{} }, nil, WithSchedulerClock(clock.Now), WithChangeFeed(feed.read))
	scheduler.RunDue(context.Background())
	start := unitRuns(t, ledger)
	change := func(id, service, name, region string) {
		feed.add(model.Change{ID: id, Time: clock.Now().Add(-time.Minute), Account: productionAccount, Region: region, Service: service, EventName: name})
	}
	clock.Advance(5 * time.Minute)
	change("1", "lambda", "UpdateFunctionConfiguration20150331v2", testRegion)
	change("2", "s3", "PutBucketTagging", testRegion)
	change("3", "rds", "ModifyDBInstance", testRegion)
	scheduler.RunDue(context.Background())
	after := unitRuns(t, ledger)
	diff := func(key string) int64 { return after[key] - start[key] }
	if diff(testRegion+"/lambda") != 1 || diff(model.GlobalRegion+"/s3") != 1 || diff(testRegion+"/tagging") != 1 {
		t.Errorf("changed units re-read: lambda %d, s3 %d, tagging %d", diff(testRegion+"/lambda"), diff(model.GlobalRegion+"/s3"), diff(testRegion+"/tagging"))
	}
	for _, key := range []string{testRegion + "/sqs", testRegion + "/vpc", model.GlobalRegion + "/s3-policy", model.GlobalRegion + "/iam"} {
		if diff(key) != 0 {
			t.Errorf("%s ran %d times with no change", key, diff(key))
		}
	}
	rds := model.Unit{Account: productionAccount, Region: testRegion, Service: "rds"}
	if got := scheduler.Cadence(rds); !got.Hot || got.Interval != 2*time.Minute {
		t.Errorf("rds after a change = %+v", got)
	}
	// On the next poll the same change, seen again, is not acted on twice.
	// A later tag change within ChangeRereadWindow of the tag re-read
	// waits, and is read with any others at the window's end; a later
	// change to a function, which a security rule reads, is read at once.
	clock.Advance(5 * time.Minute)
	change("1b", "s3", "PutBucketTagging", testRegion)
	change("1c", "lambda", "UpdateFunctionCode20150331v2", testRegion)
	scheduler.RunDue(context.Background())
	held := unitRuns(t, ledger)
	if held[testRegion+"/tagging"] != after[testRegion+"/tagging"] {
		t.Errorf("a second tag change 5 minutes after the re-read was read at once (%d runs); want it held to the window's end", held[testRegion+"/tagging"]-after[testRegion+"/tagging"])
	}
	if held[testRegion+"/lambda"] != after[testRegion+"/lambda"]+1 {
		t.Errorf("a second function change 5 minutes after the re-read ran lambda %d more times; want it read on this poll, once", held[testRegion+"/lambda"]-after[testRegion+"/lambda"])
	}
	clock.Advance(ChangeRereadWindow - 5*time.Minute)
	scheduler.RunDue(context.Background())
	if runs := unitRuns(t, ledger)[testRegion+"/tagging"]; runs != after[testRegion+"/tagging"]+1 {
		t.Errorf("at the window's end the held change ran tagging %d more times; want one trailing re-read", runs-after[testRegion+"/tagging"])
	}
	after = unitRuns(t, ledger)
	clock.Advance(5 * time.Minute)
	change("4", "s3", "PutBucketPolicy", testRegion)
	scheduler.RunDue(context.Background())
	if got := unitRuns(t, ledger)[model.GlobalRegion+"/s3-policy"]; got != start[model.GlobalRegion+"/s3-policy"]+1 {
		t.Errorf("a bucket policy change re-read the policy unit %d times", got-start[model.GlobalRegion+"/s3-policy"])
	}
}

func TestStretchFactor(t *testing.T) {
	for _, tc := range []struct {
		calls  int64
		target int
		want   int
	}{{0, 20000, 1}, {20000, 20000, 1}, {20001, 20000, 2}, {30000, 20000, 2}, {30001, 20000, 4}, {60000, 20000, 4}, {60001, 20000, 8}, {50000, 0, 1}} {
		if got := StretchFactor(tc.calls, tc.target); got != tc.want {
			t.Errorf("StretchFactor(%d, %d) = %d, want %d", tc.calls, tc.target, got, tc.want)
		}
	}
}

// Over the daily call target the inventory and policy reads slow down
// first; health keeps its cadence.
func TestDailyTargetStretchesInventoryBeforeHealth(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)}
	ledger := newLedgerRecorder()
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, WithCallLedger(ledger.record))
	over := map[string]int64{productionAccount: 25000}
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return []Target{target(productionAccount)} },
		func() Intervals { return Intervals{} }, nil, WithSchedulerClock(clock.Now),
		WithCallTarget(func() int { return 20000 }, func(context.Context, time.Time) (map[string]int64, error) { return over, nil }))
	for minute := 0; minute < 13*60; minute += 10 {
		scheduler.RunDue(context.Background())
		clock.Advance(10 * time.Minute)
	}
	runs := unitRuns(t, ledger)
	if runs[testRegion+"/lambda"] != 2 {
		t.Errorf("stretched inventory ran %d times in 13 hours, want 2 (every 12h)", runs[testRegion+"/lambda"])
	}
	if runs[testRegion+"/ec2"] != 78 {
		t.Errorf("health ran %d times in 13 hours, want 78 (every 10m)", runs[testRegion+"/ec2"])
	}
	if runs[model.GlobalRegion+"/iam"] != 13 {
		t.Errorf("identity ran %d times in 13 hours, want 13", runs[model.GlobalRegion+"/iam"])
	}
	lambda := model.Unit{Account: productionAccount, Region: testRegion, Service: "lambda"}
	if got := scheduler.Cadence(lambda); !got.Stretched || got.Interval != 12*time.Hour {
		t.Errorf("lambda cadence = %+v", got)
	}
	over[productionAccount] = 100
	clock.Advance(totalsRefresh)
	if got := scheduler.Cadence(lambda); got.Stretched || got.Interval != 6*time.Hour {
		t.Errorf("under the target = %+v", got)
	}
}

// A change re-reads the units its API answers for, and only for events
// that can change them: an instance stopping does not re-read the network,
// a launch does (its interfaces are what the exposure rules judge).
func TestUnitsForChange(t *testing.T) {
	services := func(service, name string) map[string]bool {
		out := map[string]bool{}
		for _, unit := range unitsForChange(model.Change{Account: productionAccount, Region: testRegion, Service: service, EventName: name}) {
			out[unit.Region+"/"+unit.Service] = true
		}
		return out
	}
	if got := services("ec2", "StopInstances"); len(got) != 1 || !got[testRegion+"/ec2"] {
		t.Errorf("StopInstances = %v", got)
	}
	if got := services("ec2", "RunInstances"); len(got) != 2 || !got[testRegion+"/ec2"] || !got[testRegion+"/vpc"] {
		t.Errorf("RunInstances = %v", got)
	}
	if got := services("ec2", "AuthorizeSecurityGroupIngress"); !got[testRegion+"/vpc"] || got[testRegion+"/transit-gateway"] {
		t.Errorf("security group change = %v", got)
	}
	if got := services("ec2", "CreateTransitGatewayVpcAttachment"); !got[testRegion+"/transit-gateway"] || !got[testRegion+"/vpc"] {
		t.Errorf("attachment = %v", got)
	}
	if got := services("s3", "PutBucketTagging"); !got[model.GlobalRegion+"/s3"] || got[model.GlobalRegion+"/s3-policy"] || !got[testRegion+"/tagging"] {
		t.Errorf("bucket tags = %v", got)
	}
	if got := services("kms", "PutKeyPolicy"); !got[testRegion+"/kms"] {
		t.Errorf("key policy = %v", got)
	}
	if got := services("kms", "Encrypt"); len(got) != 0 {
		t.Errorf("a key use re-read %v", got)
	}
	// A service the change list names after its API reaches the unit
	// that reads it.
	if got := services("servicecatalog", "AssociateResource"); !got[testRegion+"/appregistry"] {
		t.Errorf("an application change = %v", got)
	}
	if got := services("cloudtrail", "PutEventSelectors"); !got[testRegion+"/"+TrailsService] {
		t.Errorf("a trail change = %v", got)
	}
	if got := services("ssm", "PutParameter"); len(got) != 0 {
		t.Errorf("a service Versus does not read re-read %v", got)
	}
}

// What makes a Region hold a workload: anything someone put there or
// turned on, never what AWS gives every Region (the default VPC and its
// pieces, an AWS managed key), a copy of the organization trail, a tag
// record, a setting, or a detection service that is off.
func TestWorkloadIsWhatSomeoneAddedToTheRegion(t *testing.T) {
	resource := func(kind, state string, attributes map[string]string) model.Resource {
		return model.Resource{Type: kind, State: state, Attributes: attributes}
	}
	status := func(state string) model.Resource {
		return resource(model.SettingType, state, map[string]string{model.AttrKind: findingKindStatus})
	}
	for _, tc := range []struct {
		name     string
		service  string
		resource model.Resource
		want     bool
	}{
		{"an instance", "ec2", resource("instance", "running", nil), true},
		{"a customer key", serviceKMS, resource("key", "", map[string]string{model.AttrKeyManager: "CUSTOMER"}), true},
		{"a certificate", serviceCertificates, resource("certificate", "ISSUED", nil), true},
		{"GuardDuty on", serviceGuardDuty, status(findingsOn), true},
		{"a recording Config recorder", serviceConfig, resource("configuration-recorder", recorderRecording, nil), true},
		{"the default VPC", "vpc", resource("vpc", "available", nil), false},
		{"the default network ACL", serviceNetworkACLs, resource("network-acl", "", nil), false},
		{"a tag record", snapshot.TagService, resource("tags", "", nil), false},
		{"an AWS managed key", serviceKMS, resource("key", "", map[string]string{model.AttrKeyManager: "AWS"}), false},
		{"the organization trail's copy", serviceTrails, resource(model.TrailType, "", nil), false},
		{"GuardDuty off", serviceGuardDuty, status(findingsOff), false},
		{"Security Hub with its optional data off", serviceSecurityHub, status(findingsOptionalOff), false},
		{"a function URL setting", serviceFunctionURLs, resource(model.SettingType, "", nil), false},
		{"a stopped Config recorder", serviceConfig, resource("configuration-recorder", recorderStopped, nil), false},
	} {
		if got := workload(tc.service, tc.resource); got != tc.want {
			t.Errorf("%s: workload = %v; want %v", tc.name, got, tc.want)
		}
	}
}

// Two plans either side of the target, the less stretched one wobbling
// just over and just under it pass after pass, never take turns: once
// stretched, the account is released only to a plan that projects well
// under the target.
func TestStretchDoesNotFlapAtTheTarget(t *testing.T) {
	level, held := 0, false
	changes := 0
	for pass := range 200 {
		unstretched := 19900.0
		if pass%2 == 0 {
			unstretched = 20100
		}
		// The stretched plan sits under 80% of the target.
		projected := []float64{unstretched, 15900, 15000}
		next := chooseLevel(projected, 20000, level, held)
		if held && next != level {
			changes++
		}
		level, held = next, true
	}
	if changes > 1 {
		t.Fatalf("the plan changed %d times over 200 passes; want it to settle", changes)
	}
	// Well under the target, the stretch is released.
	if got := chooseLevel([]float64{17000, 15900, 15000}, 20000, 1, true); got != 0 {
		t.Fatalf("an unstretched plan at 85%% of the target: level %d; want released to 0", got)
	}
}

// A replica's own reading of when it may claim a unit while a retry is
// pending, after two or more failures in a row: the replica whose attempt
// failed last asks at the retry time, any other a yield after the failure
// (the store grants it then only if its last pass did not fail), and any
// replica with a change asks at once (the store knows whether a running
// replica is not sick, and whether this one is).
func TestSharedFailureClaimAtAfterTwoFailures(t *testing.T) {
	failedAt := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	retryAt := failedAt.Add(4 * time.Minute)
	const yield = 20 * time.Second
	before, after := failedAt.Add(-time.Minute), failedAt.Add(time.Minute)
	for _, check := range []struct {
		name    string
		mine    bool
		changed time.Time
		want    time.Time
	}{
		{"failed last, no change", true, time.Time{}, retryAt},
		{"failed last, a change before the last failure", true, before, time.Time{}},
		{"failed last, a change after the last failure", true, after, time.Time{}},
		{"another, no change", false, time.Time{}, failedAt.Add(yield)},
		{"another, a change before the last failure", false, before, time.Time{}},
		{"another, a change after the last failure", false, after, time.Time{}},
	} {
		failure := sharedFailure{streak: 2, mine: check.mine, failedAt: failedAt, retryAt: retryAt}
		if got := failure.claimAt(check.changed, yield); !got.Equal(check.want) {
			t.Errorf("%s: claim at %s; want %s", check.name, got, check.want)
		}
	}
}

// Effective returns filled intervals as they are, and still fills any one
// field left zero, and a fast health cadence slower than the normal one,
// among otherwise filled intervals: no field can skip its default.
func TestEffectiveFillsEveryFieldOfFilledIntervals(t *testing.T) {
	full := Intervals{}.Effective()
	if again := full.Effective(); again != full {
		t.Fatalf("filled intervals came back as %+v; want %+v", again, full)
	}
	fields := reflect.TypeOf(full).NumField()
	for index := range fields {
		partial := full
		field := reflect.ValueOf(&partial).Elem().Field(index)
		field.SetInt(0)
		if got := partial.Effective(); got != full {
			t.Errorf("with %s zero, Effective = %+v; want %+v", reflect.TypeOf(full).Field(index).Name, got, full)
		}
	}
	slowHot := full
	slowHot.HealthHot = 2 * full.Health
	if got := slowHot.Effective(); got.HealthHot != full.Health {
		t.Errorf("a fast health cadence of %s over a %s health cadence came back as %s; want it capped at %s", slowHot.HealthHot, full.Health, got.HealthHot, full.Health)
	}
}

// The units a quiet Region's floor checks are the units Plan lists for the
// Region, bar its change feed, and an invalid Region name lists none.
func TestQuietFloorChecksTheUnitsPlanListsForARegion(t *testing.T) {
	var planned []string
	for _, unit := range Plan(productionAccount, []string{"eu-west-3"}) {
		if unit.Region == "eu-west-3" && unit.Service != snapshot.ChangeService {
			planned = append(planned, unit.Service)
		}
	}
	if strings.Join(planned, ",") != strings.Join(regionalServices, ",") {
		t.Fatalf("Plan lists %v for a Region; the quiet floor checks %v", planned, regionalServices)
	}
	for _, region := range []string{" eu-west-3", "not a region"} {
		for _, unit := range Plan(productionAccount, []string{region}) {
			if unit.Region == region {
				t.Fatalf("Plan lists %s for the invalid Region %q; the quiet floor checks none", unit.Key(), region)
			}
		}
	}
}
