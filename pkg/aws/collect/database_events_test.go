package collect

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// Trail answers of the change store, built in code.
var (
	settledTrail = func(from, to time.Time, actions ...model.Change) trail {
		return newTrail(snapshot.ChangesResult{Since: from, Until: to, Changes: actions, Complete: true}, nil, databaseInventory{})
	}
	gapTrail = func(from, to time.Time, reason model.GapReason) trail {
		return newTrail(snapshot.ChangesResult{Since: from, Until: to,
			Gaps: []snapshot.ChangeGap{{From: from, To: to, Reason: reason}}}, nil, databaseInventory{})
	}
)

// readInventory is a current database inventory with these maintenance
// windows and no clusters.
func readInventory(windows map[string]string) databaseInventory {
	return databaseInventory{read: true, windows: windows}
}

// databaseInventoryTrail is an all-Regions trail that is never consulted:
// none of these databases belongs to a global database.
func databaseInventoryTrail() trail {
	return newTrail(snapshot.ChangesResult{}, errNoTrail, databaseInventory{})
}

// RDS events as AWS writes them (event list in the RDS user guide), one
// database per case, judged against a CloudTrail answer.
func TestJudgeDatabaseEvents(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) // a Wednesday
	const arn = "arn:aws:rds:eu-south-2:123400000003:db:ci-db"
	type event struct {
		category, message string
		ago               time.Duration
	}
	from, to := now.Add(-27*time.Hour), now
	reboot := func(ago time.Duration) model.Change {
		return model.Change{ID: "reboot", Time: now.Add(-ago), Service: "rds", EventName: "RebootDBInstance", Resources: []string{arn}}
	}
	at := func(ago time.Duration) time.Time { return now.Add(-ago) }
	failover := []event{{"failover", "Multi-AZ instance failover started.", 3 * time.Hour},
		{"availability", "DB instance restarted.", 3*time.Hour - 4*time.Minute}}
	cases := []struct {
		name   string
		events []event
		window string
		trail  trail
		want   []model.DatabaseEventFact
	}{
		{name: "failover with the trail settled and no user action", events: failover, trail: settledTrail(from, to),
			want: []model.DatabaseEventFact{{Kind: "failover", Class: "unplanned", At: at(3 * time.Hour)}, {Kind: "restart", Class: "unplanned", At: at(3*time.Hour - 4*time.Minute)}}},
		{name: "a user's reboot with failover, trail settled", events: failover, trail: settledTrail(from, to, reboot(3*time.Hour+time.Minute))},
		{name: "a user's reboot recorded just after", events: []event{{"availability", "DB instance restarted.", 2 * time.Hour}},
			trail: settledTrail(from, to, reboot(2*time.Hour-2*time.Minute))},
		{name: "a user's reboot hours before is no cause", events: []event{{"availability", "DB instance restarted.", 2 * time.Hour}},
			trail: settledTrail(from, to, reboot(6*time.Hour)), want: []model.DatabaseEventFact{{Kind: "restart", Class: "unplanned", At: at(2 * time.Hour)}}},
		// The trail has not settled the hour before the event yet: wait,
		// at most two hours, then the cause is not proven.
		{name: "trail not settled, event an hour old", events: []event{{"availability", "DB instance restarted.", time.Hour}},
			trail: gapTrail(now.Add(-90*time.Minute), now, model.GapNotChecked)},
		{name: "trail still not settled after two hours", events: []event{{"availability", "DB instance restarted.", 2*time.Hour + time.Minute}},
			trail: gapTrail(now.Add(-4*time.Hour), now, model.GapNotChecked), want: []model.DatabaseEventFact{{Kind: "restart", Class: "unproven", At: at(2*time.Hour + time.Minute)}}},
		// A throttled or timed-out poll clears on its own: the event waits,
		// and only after two hours is its cause not proven.
		{name: "trail throttled, event an hour old", events: []event{{"availability", "DB instance restarted.", time.Hour}},
			trail: gapTrail(from, to, model.GapThrottled)},
		{name: "trail throttled for two hours", events: []event{{"availability", "DB instance restarted.", 2*time.Hour + time.Minute}},
			trail: gapTrail(from, to, model.GapThrottled), want: []model.DatabaseEventFact{{Kind: "restart", Class: "unproven", At: at(2*time.Hour + time.Minute)}}},
		{name: "trail switched off", events: []event{{"availability", "DB instance restarted.", time.Hour}},
			trail: gapTrail(from, to, model.GapNotEnabled), want: []model.DatabaseEventFact{{Kind: "restart", Class: "unproven", At: at(time.Hour)}}},
		// CloudTrail can deliver later than the poller's overlap: an event
		// under half an hour old is not judged yet, even on a settled trail.
		{name: "too new to trust the trail", events: []event{{"availability", "DB instance restarted.", 20 * time.Minute}},
			trail: settledTrail(from, to)},
		{name: "no change poll yet, event an hour old", events: []event{{"availability", "DB instance restarted.", time.Hour}},
			trail: newTrail(snapshot.ChangesResult{}, nil, databaseInventory{})},
		{name: "trail denied", events: []event{{"availability", "DB instance restarted.", 30 * time.Minute}},
			trail: gapTrail(from, to, model.GapDenied), want: []model.DatabaseEventFact{{Kind: "restart", Class: "unproven", At: at(30 * time.Minute)}}},
		{name: "trail capped", events: []event{{"failover", "Multi-AZ instance failover started.", 30 * time.Minute}},
			trail: newTrail(snapshot.ChangesResult{Complete: false, Truncated: true}, nil, databaseInventory{}), want: []model.DatabaseEventFact{{Kind: "failover", Class: "unproven", At: at(30 * time.Minute)}}},
		{name: "change store unreadable", events: []event{{"availability", "DB instance restarted.", 30 * time.Minute}},
			trail: newTrail(snapshot.ChangesResult{}, errNoTrail, databaseInventory{}), want: []model.DatabaseEventFact{{Kind: "restart", Class: "unproven", At: at(30 * time.Minute)}}},
		{name: "recovery with no planned cause", events: []event{{"recovery", "Recovery of the DB instance has started. Recovery time will vary with the amount of data to be recovered.", 5 * time.Hour}},
			trail: settledTrail(from, to), want: []model.DatabaseEventFact{{Kind: "restart", Class: "unplanned", At: at(5 * time.Hour)}}},
		// Planned in RDS's own events or window: no trail needed.
		{name: "restart after off-line patches, trail denied", trail: gapTrail(from, to, model.GapDenied), events: []event{
			{"maintenance", "Applying off-line patches to DB instance.", 5 * time.Hour},
			{"availability", "DB instance restarted.", 5*time.Hour - 10*time.Minute}}},
		{name: "failover during a conversion to Multi-AZ", trail: gapTrail(from, to, model.GapDenied), events: []event{
			{"configuration change", "Applying modification to convert to a Multi-AZ DB instance.", 4 * time.Hour},
			{"failover", "Multi-AZ instance failover started.", 3*time.Hour + 20*time.Minute}}},
		{name: "restart inside the maintenance window", window: "wed:04:30-wed:05:30", trail: gapTrail(from, to, model.GapDenied),
			events: []event{{"availability", "DB instance restarted.", 7 * time.Hour}}},
		{name: "start after seven days stopped", trail: gapTrail(from, to, model.GapDenied), events: []event{
			{"notification", "DB instance is being started due to it exceeding the maximum allowed time being stopped.", time.Hour},
			{"availability", "DB instance restarted.", 50 * time.Minute}}},
		{name: "an upgrade notice is no cause", trail: settledTrail(from, to), events: []event{
			{"maintenance", "The DB instance has a DB engine minor version upgrade available.", 3 * time.Hour},
			{"availability", "DB instance restarted.", 2*time.Hour - 50*time.Minute}},
			want: []model.DatabaseEventFact{{Kind: "restart", Class: "unplanned", At: at(2*time.Hour - 50*time.Minute)}}},
		{name: "a failover a user asked for and RDS abandoned", trail: settledTrail(from, to), events: []event{
			{"failover", "Abandoning user requested failover since a failover recently occurred on the database instance.", time.Hour}}},
		{name: "low storage, trail denied", trail: gapTrail(from, to, model.GapDenied), window: "wed:04:30-wed:05:30", events: []event{
			{"low storage", "The free storage capacity for DB instance: ci-db is low at 9% of the provisioned storage [Provisioned Storage: 100 GB, Free Storage: 9 GB].", 7 * time.Hour}},
			want: []model.DatabaseEventFact{{Kind: "low_storage", Class: "unplanned", At: at(7 * time.Hour)}}},
		{name: "a failed storage autoscaling", trail: settledTrail(from, to), events: []event{
			{"failure", "Storage autoscaling is unable to scale the storage for the reason: maximum storage threshold.", time.Hour}}},
		{name: "older than a day", trail: settledTrail(from, to), events: []event{{"failover", "Multi-AZ instance failover started.", 25 * time.Hour}}},
	}
	for _, tc := range cases {
		var events []rdstypes.Event
		for _, item := range tc.events {
			events = append(events, rdstypes.Event{SourceArn: aws.String(arn), Message: aws.String(item.message),
				EventCategories: []string{item.category}, Date: aws.Time(now.Add(-item.ago))})
		}
		got := judgeDatabaseEvents(events, readInventory(map[string]string{arn: tc.window}), tc.trail, tc.trail, now)[arn]
		if len(got) != len(tc.want) {
			t.Errorf("%s: judged %+v; want %+v", tc.name, got, tc.want)
			continue
		}
		for index := range got {
			if got[index] != tc.want[index] {
				t.Errorf("%s: judged %+v; want %+v", tc.name, got, tc.want)
			}
		}
	}
}

// A maintenance window may wrap past Saturday midnight.
func TestMaintenanceWindowWrapsTheWeek(t *testing.T) {
	saturdayNight := time.Date(2026, 11, 28, 23, 50, 0, 0, time.UTC)
	sundayEarly := time.Date(2026, 11, 29, 0, 10, 0, 0, time.UTC)
	monday := time.Date(2026, 11, 30, 0, 10, 0, 0, time.UTC)
	for at, want := range map[time.Time]bool{saturdayNight: true, sundayEarly: true, monday: false} {
		if got := inMaintenanceWindow("sat:23:30-sun:00:30", at); got != want {
			t.Errorf("%s in sat:23:30-sun:00:30 = %v; want %v", at, got, want)
		}
	}
	if inMaintenanceWindow("", saturdayNight) || inMaintenanceWindow("bad", saturdayNight) {
		t.Error("no window, or an unreadable one, holds nothing")
	}
}

// databaseFacts reads the judged events the database-events unit stored.
func databaseFacts(t *testing.T, h harness, account string) []model.DatabaseEventFact {
	t.Helper()
	result, err := h.store.Health(context.Background(), snapshot.Query{Account: account})
	if err != nil {
		t.Fatal(err)
	}
	var out []model.DatabaseEventFact
	for _, item := range result.Health {
		if fact, ok := model.DatabaseEventFactOf(item); ok {
			out = append(out, fact)
		}
	}
	return out
}

// eventsHarness is the bad-deploy world on a fixed clock with the
// database incident on: a planned patch restart five hours ago, and a
// failover 50 minutes ago with a restart two minutes after it.
func eventsHarness(t *testing.T, options ...Option) (harness, *fakeClock) {
	t.Helper()
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, options...)
	h.fake.SetDBEvents(0, 0, true)
	return h, clock
}

// settle records a change poll that read, and settled, [from, to).
func settle(t *testing.T, h harness, from, to time.Time, found ...model.Change) {
	t.Helper()
	if err := h.store.AppendChanges(productionAccount, testRegion, found, []changes.Interval{{From: from, To: to}}, ""); err != nil {
		t.Fatal(err)
	}
}

// With no CloudTrail settled yet, the failover 50 minutes ago waits: no
// fact, so no issue. Once the trail covering the hour before it settles,
// it is judged unplanned.
func TestDatabaseEventsWaitForTheTrail(t *testing.T) {
	h, clock := eventsHarness(t)
	mustSync(t, h, target(productionAccount), KindHealth, KindInventory)
	if facts := databaseFacts(t, h, productionAccount); len(facts) != 0 {
		t.Fatalf("with no trail settled, facts = %+v; want the events to wait", facts)
	}
	settle(t, h, clock.Now().Add(-27*time.Hour), clock.Now().Add(-10*time.Minute))
	mustSync(t, h, target(productionAccount), KindInventory)
	facts := databaseFacts(t, h, productionAccount)
	if len(facts) != 2 || facts[0].Kind != "failover" || facts[0].Class != "unplanned" || facts[1].Kind != "restart" || facts[1].Class != "unplanned" {
		t.Fatalf("with the trail settled, facts = %+v; want an unplanned failover and restart", facts)
	}
}

// A user's reboot in the settled trail, two minutes before the failover,
// makes both the failover and the restart after it planned: no fact.
func TestUserRebootWithTheTrailSettledIsPlanned(t *testing.T) {
	h, clock := eventsHarness(t)
	reboot := model.Change{ID: "reboot-1", Time: clock.Now().Add(-52 * time.Minute), Account: productionAccount, Region: testRegion, Service: "rds",
		EventSource: "rds.amazonaws.com", EventName: "RebootDBInstance", Resources: []string{arnOf("rds", "db:versus-db")}}
	settle(t, h, clock.Now().Add(-27*time.Hour), clock.Now().Add(-10*time.Minute), reboot)
	mustSync(t, h, target(productionAccount), KindHealth, KindInventory)
	if facts := databaseFacts(t, h, productionAccount); len(facts) != 0 {
		t.Fatalf("after a user's reboot, facts = %+v; want none", facts)
	}
}

// With CloudTrail denied, the failover can't be proven unplanned: it is
// kept as unproven at once, never unplanned.
func TestDatabaseEventsWithTheTrailDenied(t *testing.T) {
	h, _ := eventsHarness(t)
	if err := h.store.AppendChanges(productionAccount, testRegion, nil, nil, CodeDenied); err != nil {
		t.Fatal(err)
	}
	mustSync(t, h, target(productionAccount), KindHealth, KindInventory)
	facts := databaseFacts(t, h, productionAccount)
	if len(facts) != 2 || facts[0].Class != "unproven" || facts[1].Class != "unproven" {
		t.Fatalf("with CloudTrail denied, facts = %+v; want the failover and restart unproven", facts)
	}
}

// The events unit has its own hourly cadence and ledger row; the rds unit
// no longer reads events.
func TestDatabaseEventsAreTheirOwnHourlyUnit(t *testing.T) {
	ledger := newLedgerRecorder()
	h, _ := eventsHarness(t, WithCallLedger(ledger.record))
	mustSync(t, h, target(productionAccount), KindHealth, KindInventory)
	calls := map[string]int64{}
	for _, row := range ledger.rows(t) {
		calls[row.Source] += row.Calls
	}
	if events := h.fake.OperationCount("rds:DescribeEvents"); events != 2 || calls[serviceDatabaseEvents] != events {
		t.Fatalf("rds-events row = %d calls for %d event reads; want 2, one per window", calls[serviceDatabaseEvents], events)
	}
	if want := h.fake.OperationCount("rds:DescribeDBInstances") + h.fake.OperationCount("rds:DescribeDBClusters"); calls["rds"] != want {
		t.Fatalf("rds row = %d calls; want %d, no event read", calls["rds"], want)
	}
	if CadenceOf(serviceDatabaseEvents, Intervals{}) != time.Hour || KindOf(serviceDatabaseEvents) == KindHealth {
		t.Fatalf("database events run every %s as %s; want hourly, off the health cadence", CadenceOf(serviceDatabaseEvents, Intervals{}), KindOf(serviceDatabaseEvents))
	}
}

// A fleet of 500 databases with two storage changes a day each: one hourly
// run reads every page of the last 25 hours within the page cap, and a day
// of runs stays far under the per-run and daily budgets. A storm of forty
// changes a day each runs past the cap and commits a capped gap, so the
// rule can't confirm; the newest two hours, read first, still hold the
// failover 50 minutes ago.
func TestDatabaseEventsAtFleetScale(t *testing.T) {
	h, clock := eventsHarness(t)
	settle(t, h, clock.Now().Add(-27*time.Hour), clock.Now().Add(-10*time.Minute))
	h.fake.SetDBFleet(500, 2)
	// The rds read first: events are judged against a current inventory.
	mustSync(t, h, target(productionAccount), KindHealth)
	report := mustSync(t, h, target(productionAccount), KindInventory)
	var run UnitReport
	for _, unit := range report.Units {
		if unit.Unit.Service == serviceDatabaseEvents {
			run = unit
		}
	}
	if run.Outcome != OutcomeCommitted || run.ErrorCode != "" || run.Calls == 0 || run.Calls >= maxDatabaseEventPages {
		t.Fatalf("fleet run = %+v; want it committed, uncapped, under %d pages", run, maxDatabaseEventPages)
	}
	if day := run.Calls * 24; day > DefaultCallBudgets()[SourceInventory] {
		t.Fatalf("a day of hourly runs is %d calls; want it under one inventory run's budget (%d)", day, DefaultCallBudgets()[SourceInventory])
	}
	t.Logf("500 databases: %d pages a run, %d a day", run.Calls, run.Calls*24)

	h.fake.SetDBFleet(500, 40)
	report = mustSync(t, h, target(productionAccount), KindInventory)
	for _, unit := range report.Units {
		if unit.Unit.Service == serviceDatabaseEvents && (unit.Calls != maxDatabaseEventPages || unit.Outcome != OutcomeCommitted) {
			t.Fatalf("storm run = %+v; want %d pages and a commit", unit, maxDatabaseEventPages)
		}
	}
	statuses, err := h.store.Sync(context.Background(), snapshot.Query{Account: productionAccount, Service: serviceDatabaseEvents})
	if err != nil || len(statuses) != 1 {
		t.Fatalf("statuses = %+v, %v", statuses, err)
	}
	capped := false
	for _, gap := range statuses[0].Sync.Gaps {
		capped = capped || gap.Reason == model.GapCapped && gap.Operation == "DescribeEvents"
	}
	if !capped {
		t.Fatalf("storm gaps = %+v; want DescribeEvents capped", statuses[0].Sync.Gaps)
	}
	facts := databaseFacts(t, h, productionAccount)
	if len(facts) != 2 || !strings.Contains(facts[0].Kind+facts[1].Kind, "failover") {
		t.Fatalf("storm facts = %+v; want the newest failover and restart kept", facts)
	}
}

// A user's reboot or failover of an Aurora cluster explains the restart of
// each member instance: the instance's own events name the instance, the
// action names the cluster.
func TestClusterActionExplainsMemberRestarts(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	const cluster = "arn:aws:rds:eu-south-2:123400000002:cluster:payments-db"
	const writer, reader = "arn:aws:rds:eu-south-2:123400000002:db:payments-db-1", "arn:aws:rds:eu-south-2:123400000002:db:payments-db-2"
	inventory := databaseInventory{read: true, members: map[string][]string{cluster: {writer, reader}}}
	events := []rdstypes.Event{
		{SourceArn: aws.String(writer), Message: aws.String("DB instance restarted."), EventCategories: []string{"availability"}, Date: aws.Time(now.Add(-2 * time.Hour))},
		{SourceArn: aws.String(reader), Message: aws.String("DB instance restarted."), EventCategories: []string{"availability"}, Date: aws.Time(now.Add(-2 * time.Hour))},
		{SourceArn: aws.String(cluster), Message: aws.String("Completed failover to DB instance: payments-db-2"), EventCategories: []string{"failover"},
			Date: aws.Time(now.Add(-2 * time.Hour))},
	}
	for _, action := range []string{"RebootDBCluster", "FailoverDBCluster"} {
		change := model.Change{ID: action, Time: now.Add(-2*time.Hour - time.Minute), Service: "rds", EventName: action, Resources: []string{cluster}}
		result := snapshot.ChangesResult{Complete: true, Changes: []model.Change{change}}
		if judged := judgeDatabaseEvents(events, inventory, newTrail(result, nil, inventory), databaseInventoryTrail(), now); len(judged) != 0 {
			t.Errorf("after %s, judged %+v; want every member's restart planned", action, judged)
		}
		if judged := judgeDatabaseEvents(events, readInventory(nil), newTrail(result, nil, readInventory(nil)), databaseInventoryTrail(), now); len(judged[writer]) == 0 {
			t.Errorf("after %s with no membership known, the writer's restart was planned; the test does not reach member matching", action)
		}
	}
}

// End to end: versus-db is a member of an Aurora cluster, and a user's
// cluster reboot two minutes before its failover, in a settled trail,
// makes both the failover and the restart planned.
func TestClusterRebootFromStoredChangesIsPlannedForMembers(t *testing.T) {
	h, clock := eventsHarness(t)
	h.fake.SetDBCluster("orders-aurora", "")
	reboot := model.Change{ID: "cluster-reboot-1", Time: clock.Now().Add(-52 * time.Minute), Account: productionAccount, Region: testRegion, Service: "rds",
		EventSource: "rds.amazonaws.com", EventName: "RebootDBCluster", Resources: []string{arnOf("rds", "cluster:orders-aurora")}}
	settle(t, h, clock.Now().Add(-27*time.Hour), clock.Now().Add(-10*time.Minute), reboot)
	mustSync(t, h, target(productionAccount), KindHealth, KindInventory)
	if facts := databaseFacts(t, h, productionAccount); len(facts) != 0 {
		t.Fatalf("after the cluster reboot, facts = %+v; want none", facts)
	}
}

// A global database switchover a user started in Region A, recorded only
// in A's trail. Each Region's cluster belongs to the global database, so
// the restarts it caused, on the new primary in A and on the demoted
// primary in B, are planned in both Regions: no fact.
func TestGlobalSwitchoverIsPlannedInEveryRegion(t *testing.T) {
	const regionA, regionB = testRegion, "eu-west-1"
	run := func(t *testing.T, switched bool) []model.DatabaseEventFact {
		h, clock := eventsHarness(t)
		h.fake.SetDBCluster("orders-aurora", "orders-global")
		now := clock.Now()
		var found []model.Change
		if switched {
			found = append(found, model.Change{ID: "switchover-1", Time: now.Add(-52 * time.Minute), Account: productionAccount, Region: regionA,
				Service: "rds", EventSource: "rds.amazonaws.com", EventName: "SwitchoverGlobalCluster",
				Resources: []string{"arn:aws:rds::" + productionAccount + ":global-cluster:orders-global", arnOf("rds", "cluster:orders-aurora")}})
		}
		settle(t, h, now.Add(-27*time.Hour), now.Add(-10*time.Minute), found...)
		if err := h.store.AppendChanges(productionAccount, regionB, nil, []changes.Interval{{From: now.Add(-27 * time.Hour), To: now.Add(-10 * time.Minute)}}, ""); err != nil {
			t.Fatal(err)
		}
		mustSync(t, h, target(productionAccount, regionA, regionB), KindHealth, KindInventory)
		return databaseFacts(t, h, productionAccount)
	}
	// Without the switchover, both Regions' failover and restart are
	// unplanned: the trails are settled and the test reaches the judging.
	if facts := run(t, false); len(facts) != 4 {
		t.Fatalf("with no switchover, facts = %+v; want the failover and restart unplanned in both Regions", facts)
	}
	if facts := run(t, true); len(facts) != 0 {
		t.Fatalf("after the switchover, facts = %+v; want none in either Region", facts)
	}
}

// When the rds read failed or is not current, a database's maintenance
// window and membership are not known, so the inventory reads as not
// current, and the events unit does not judge again: it commits the last
// judgement again as its current facts, marked with when it was judged.
// The events read itself worked, so the unit names no gap, and Coverage
// shows it as read with a note. A complete read judges again.
func TestUnreadInventoryKeepsTheLastJudgement(t *testing.T) {
	const arn = "arn:aws:rds:eu-south-2:123400000003:db:ci-db"
	window := model.Resource{ARN: arn, Service: "rds", Type: "db-instance", Region: "eu-south-2",
		Attributes: map[string]string{model.AttrMaintenanceWindow: "wed:08:30-wed:09:30"}}
	for name, answer := range map[string]func() (snapshot.ResourcesResult, error){
		"read failed": func() (snapshot.ResourcesResult, error) { return snapshot.ResourcesResult{}, errNoTrail },
		"last read failed": func() (snapshot.ResourcesResult, error) {
			return snapshot.ResourcesResult{Resources: []model.Resource{window}, Units: []snapshot.UnitStatus{{
				Unit: model.Unit{Account: "123400000003", Region: "eu-south-2", Service: "rds"},
				Sync: model.SyncState{State: model.SyncFailed, ErrorCode: "throttled"}}}}, nil
		},
		"clusters not read": func() (snapshot.ResourcesResult, error) {
			return snapshot.ResourcesResult{Resources: []model.Resource{window}, Units: []snapshot.UnitStatus{{
				Unit: model.Unit{Account: "123400000003", Region: "eu-south-2", Service: "rds"}, Sync: model.SyncState{State: model.SyncOK}}},
				Gaps: []model.Gap{{Region: "eu-south-2", Service: "rds", Reason: model.GapDenied, Operation: "DescribeDBClusters"}}}, nil
		},
	} {
		c := &call{unit: model.Unit{Account: "123400000003", Region: "eu-south-2", Service: serviceDatabaseEvents},
			inventory: func(context.Context, snapshot.Query) (snapshot.ResourcesResult, error) { return answer() }}
		if c.databaseInventory(context.Background()).read {
			t.Errorf("%s: inventory read as current", name)
		}
	}

	h, clock := eventsHarness(t)
	settle(t, h, clock.Now().Add(-27*time.Hour), clock.Now().Add(-10*time.Minute))
	mustSync(t, h, target(productionAccount), KindHealth, KindInventory)
	before := databaseFacts(t, h, productionAccount)
	if len(before) != 2 {
		t.Fatalf("complete read: facts = %+v; want the failover and restart judged", before)
	}
	rdsUnit := model.Unit{Account: productionAccount, Region: testRegion, Service: "rds"}
	if err := h.store.Writer(productionAccount).RecordFailure(rdsUnit, "throttled"); err != nil {
		t.Fatal(err)
	}
	judgedAt := syncState(t, h, productionAccount, serviceDatabaseEvents).LastGoodAt
	clock.Advance(5 * time.Minute)
	mustSync(t, h, target(productionAccount), KindInventory)
	state := syncState(t, h, productionAccount, serviceDatabaseEvents)
	if state.State != model.SyncOK || len(state.Gaps) != 0 {
		t.Fatalf("run on a stale inventory: %s, gaps %+v; want read with no gap", state.State, state.Gaps)
	}
	if after := databaseFacts(t, h, productionAccount); len(after) != len(before) || after[0] != before[0] || after[1] != before[1] {
		t.Fatalf("after a stale inventory, facts = %+v; want %+v kept", after, before)
	}
	keptFrom := func() []time.Time {
		t.Helper()
		result, err := h.store.Health(context.Background(), snapshot.Query{Account: productionAccount})
		if err != nil {
			t.Fatal(err)
		}
		var out []time.Time
		for _, item := range result.Health {
			if _, ok := model.DatabaseEventFactOf(item); ok {
				if from, kept := snapshot.KeptFrom(item); kept {
					out = append(out, from)
				}
			}
		}
		return out
	}
	if kept := keptFrom(); len(kept) != 2 || !kept[0].Equal(judgedAt) || !kept[1].Equal(judgedAt) {
		t.Fatalf("kept facts judged at %v; want both at %s", kept, judgedAt)
	}
	coverage, err := h.store.Coverage(context.Background(), snapshot.CoverageScope{Account: productionAccount})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range coverage.NotRead {
		if row.Source == serviceDatabaseEvents {
			t.Errorf("kept judgement shows as not read: %+v", row)
		}
	}
	want := "Judgement kept from " + judgedAt.UTC().Format("2006-01-02 15:04 UTC") + ": database inventory not current."
	if len(coverage.Notes) != 1 || coverage.Notes[0].Source != serviceDatabaseEvents || coverage.Notes[0].Note != want {
		t.Fatalf("coverage notes = %+v; want one %s note %q", coverage.Notes, serviceDatabaseEvents, want)
	}

	// A second stale run keeps the first judgement's time.
	clock.Advance(5 * time.Minute)
	mustSync(t, h, target(productionAccount), KindInventory)
	if kept := keptFrom(); len(kept) != 2 || !kept[0].Equal(judgedAt) {
		t.Fatalf("second stale run: kept facts judged at %v; want %s", kept, judgedAt)
	}

	// A complete read judges again: nothing reads as kept.
	clock.Advance(5 * time.Minute)
	mustSync(t, h, target(productionAccount), KindHealth, KindInventory)
	if kept := keptFrom(); len(kept) != 0 || len(databaseFacts(t, h, productionAccount)) != len(before) {
		t.Fatalf("complete read: facts %+v, still kept from %v; want %d judged again", databaseFacts(t, h, productionAccount), kept, len(before))
	}
	if coverage, err = h.store.Coverage(context.Background(), snapshot.CoverageScope{Account: productionAccount}); err != nil || len(coverage.Notes) != 0 {
		t.Fatalf("complete read: coverage notes %+v, %v; want none", coverage.Notes, err)
	}
}
