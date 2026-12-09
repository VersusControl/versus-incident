package collect

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// Edge shapes of RDS events from real estates: the exact age and wait
// lines, a maintenance window across Saturday midnight, Aurora members
// whose restart comes from their cluster, global databases with one
// Region's trail unreadable, and an event storm inside the newest hours.

func restartEvent(arn string, at time.Time) rdstypes.Event {
	return rdstypes.Event{SourceArn: aws.String(arn), Message: aws.String("DB instance restarted."), EventCategories: []string{"availability"}, Date: aws.Time(at)}
}

// The 30-minute age guard and the two-hour wait, at their lines: a restart
// exactly 30 minutes old on a settled trail is judged, one a second newer
// waits; a trail throttled for one hour waits, for three hours the cause
// is not proven.
func TestDatabaseEventAgeAndWaitLines(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	const arn = "arn:aws:rds:eu-south-2:123400000003:db:ci-db"
	from, to := now.Add(-27*time.Hour), now
	inventory := readInventory(nil)
	for name, tc := range map[string]struct {
		ago   time.Duration
		trail trail
		want  string
	}{
		"exactly 30 minutes old, trail settled":     {30 * time.Minute, settledTrail(from, to), model.DatabaseEventUnplanned},
		"a second under 30 minutes, trail settled":  {30*time.Minute - time.Second, settledTrail(from, to), ""},
		"trail throttled, event one hour old":       {time.Hour, gapTrail(from, to, model.GapThrottled), ""},
		"trail throttled, event three hours old":    {3 * time.Hour, gapTrail(from, to, model.GapThrottled), model.DatabaseEventUnproven},
		"trail throttled, event exactly two hours":  {2 * time.Hour, gapTrail(from, to, model.GapThrottled), model.DatabaseEventUnproven},
		"trail throttled, a second under two hours": {2*time.Hour - time.Second, gapTrail(from, to, model.GapThrottled), ""},
		"trail denied, exactly 30 minutes old":      {30 * time.Minute, gapTrail(from, to, model.GapDenied), model.DatabaseEventUnproven},
		"trail denied, a second under 30 minutes":   {30*time.Minute - time.Second, gapTrail(from, to, model.GapDenied), ""},
	} {
		judged := judgeDatabaseEvents([]rdstypes.Event{restartEvent(arn, now.Add(-tc.ago))}, inventory, tc.trail, tc.trail, now)[arn]
		got := ""
		if len(judged) == 1 {
			got = judged[0].Class
		}
		if len(judged) > 1 || got != tc.want {
			t.Errorf("%s: judged %+v; want class %q", name, judged, tc.want)
		}
	}
}

// A maintenance window that runs from Saturday into Sunday explains a
// restart on either side of midnight, judged on a Sunday.
func TestRestartInAWindowAcrossTheWeekIsPlanned(t *testing.T) {
	now := time.Date(2026, 11, 29, 2, 0, 0, 0, time.UTC) // a Sunday
	const arn = "arn:aws:rds:eu-south-2:123400000003:db:ci-db"
	inventory := readInventory(map[string]string{arn: "sat:23:30-sun:00:30"})
	settled := settledTrail(now.Add(-27*time.Hour), now)
	for name, at := range map[string]time.Time{
		"Saturday 23:40": time.Date(2026, 11, 28, 23, 40, 0, 0, time.UTC),
		"Sunday 00:10":   time.Date(2026, 11, 29, 0, 10, 0, 0, time.UTC),
	} {
		if judged := judgeDatabaseEvents([]rdstypes.Event{restartEvent(arn, at)}, inventory, settled, settled, now); len(judged) != 0 {
			t.Errorf("restart on %s inside sat:23:30-sun:00:30: judged %+v; want planned", name, judged)
		}
	}
	outside := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)
	if judged := judgeDatabaseEvents([]rdstypes.Event{restartEvent(arn, outside)}, inventory, settled, settled, now); len(judged[arn]) != 1 {
		t.Errorf("restart on Sunday 01:00, outside the window: judged %+v; want unplanned", judged)
	}
}

// Aurora clusters, as an inventory read stores them: a cluster with a
// writer and a reader, each with its own instance maintenance window,
// unlike the cluster's.
const (
	auroraCluster = "arn:aws:rds:eu-south-2:123400000002:cluster:payments-db"
	auroraWriter  = "arn:aws:rds:eu-south-2:123400000002:db:payments-db-1"
	auroraReader  = "arn:aws:rds:eu-south-2:123400000002:db:payments-db-2"
)

func auroraInventory() databaseInventory {
	return databaseInventory{read: true,
		windows: map[string]string{auroraCluster: "wed:08:00-wed:09:00", auroraWriter: "mon:03:00-mon:03:30", auroraReader: "fri:04:00-fri:04:30"},
		members: map[string][]string{auroraCluster: {auroraWriter, auroraReader}}}
}

// Engine patching of an Aurora cluster runs in the cluster's window and is
// announced on the cluster; it restarts the member instances. Their
// restarts are planned, whatever each instance's own window says.
func TestClusterMaintenanceExplainsMemberRestarts(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) // a Wednesday
	inventory := auroraInventory()
	settled := settledTrail(now.Add(-27*time.Hour), now)
	patch := now.Add(-3*time.Hour - 30*time.Minute) // 08:30, inside the cluster's window
	events := []rdstypes.Event{
		{SourceArn: aws.String(auroraCluster), Message: aws.String("Database cluster is being upgraded."), EventCategories: []string{"maintenance"},
			Date: aws.Time(patch)},
		restartEvent(auroraWriter, patch.Add(6*time.Minute)),
		restartEvent(auroraReader, patch.Add(7*time.Minute)),
	}
	if judged := judgeDatabaseEvents(events, inventory, settled, settled, now); len(judged) != 0 {
		t.Errorf("member restarts during the cluster's announced maintenance: judged %+v; want planned", judged)
	}
	// Without the cluster's maintenance event, the cluster's window alone
	// explains them too.
	if judged := judgeDatabaseEvents(events[1:], inventory, settled, settled, now); len(judged) != 0 {
		t.Errorf("member restarts inside the cluster's window: judged %+v; want planned", judged)
	}
}

// Removing the writer of an Aurora cluster (DeleteDBInstance) makes RDS fail
// the cluster over to a reader. Here the deletion names no cluster and the
// inventory no longer lists the writer, so nothing ties it to this
// cluster. CTO decision (2026-11-29): the cluster is never guessed from
// the instance's name, which could hide a real failover (cluster prod and
// an unrelated prod-analytics-1); the failover is not proven either way,
// a medium "cause not proven", never planned and never an unplanned high.
// With the cluster named on the change or known from the inventory, the
// failover is planned (TestDeletionNamingItsClusterExplainsTheFailover).
func TestRemovingTheWriterExplainsTheClusterFailover(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	inventory := auroraInventory()
	// After the removal the inventory holds only the reader.
	inventory.members = map[string][]string{auroraCluster: {auroraReader}}
	// CloudTrail's response names the deleted instance's engine.
	removed := model.Change{ID: "delete-writer", Time: now.Add(-3*time.Hour - time.Minute), Service: "rds", EventName: "DeleteDBInstance",
		Resources: []string{auroraWriter}, Fields: map[string]string{"engine": "aurora-postgresql"}}
	trail := newTrail(snapshot.ChangesResult{Since: now.Add(-27 * time.Hour), Until: now, Complete: true, Changes: []model.Change{removed}}, nil, inventory)
	events := []rdstypes.Event{
		{SourceArn: aws.String(auroraCluster), Message: aws.String("Started cross AZ failover to DB instance: payments-db-2"),
			EventCategories: []string{"failover"}, Date: aws.Time(now.Add(-3 * time.Hour))},
		{SourceArn: aws.String(auroraCluster), Message: aws.String("Completed failover to DB instance: payments-db-2"),
			EventCategories: []string{"failover"}, Date: aws.Time(now.Add(-3*time.Hour + time.Minute))},
	}
	if judged := judgeDatabaseEvents(events, inventory, trail, trail, now); len(judged[auroraCluster]) != 1 || judged[auroraCluster][0].Class != model.DatabaseEventUnproven {
		t.Errorf("cluster failover after a user removed a writer of unknown cluster: judged %+v; want not proven", judged)
	}
	// An unrelated instance whose name starts with the cluster's gives no
	// planned match: the same, not proven, never planned.
	removed.Resources = []string{"arn:aws:rds:eu-south-2:123400000002:db:payments-db-analytics-1"}
	trail = newTrail(snapshot.ChangesResult{Since: now.Add(-27 * time.Hour), Until: now, Complete: true, Changes: []model.Change{removed}}, nil, inventory)
	if judged := judgeDatabaseEvents(events, inventory, trail, trail, now); len(judged[auroraCluster]) != 1 || judged[auroraCluster][0].Class != model.DatabaseEventUnproven {
		t.Errorf("cluster failover after deleting payments-db-analytics-1: judged %+v; want not proven, never planned by the name", judged)
	}
}

// A global database switchover a user started in Region A, read and found
// in A's settled trail. A third Region whose trail is denied cannot hide a
// cause already found: the restart it caused in Region B is planned.
func TestFoundSwitchoverIsPlannedDespiteAnotherRegionsGap(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	const regionB = "eu-west-1"
	const account = "123400000002"
	clusterB := "arn:aws:rds:" + regionB + ":" + account + ":cluster:orders-aurora"
	memberB := "arn:aws:rds:" + regionB + ":" + account + ":db:orders-aurora-1"
	global := "arn:aws:rds::" + account + ":global-cluster:orders-global"
	inventory := databaseInventory{read: true, windows: map[string]string{},
		members: map[string][]string{clusterB: {memberB}}, globals: map[string][]string{global: {clusterB}},
		global: map[string]bool{clusterB: true, memberB: true}}
	switchover := model.Change{ID: "switchover-1", Time: now.Add(-52 * time.Minute), Region: testRegion, Service: "rds",
		EventName: "SwitchoverGlobalCluster", Resources: []string{global}}
	since := now.Add(-27 * time.Hour)
	local := newTrail(snapshot.ChangesResult{Since: since, Until: now, Complete: true}, nil, inventory)
	all := newTrail(snapshot.ChangesResult{Since: since, Until: now, Changes: []model.Change{switchover},
		Gaps: []snapshot.ChangeGap{{Account: account, Region: "ap-east-1", From: since, To: now, Reason: model.GapDenied}}}, nil, inventory)
	events := []rdstypes.Event{restartEvent(memberB, now.Add(-50*time.Minute))}
	if judged := judgeDatabaseEvents(events, inventory, local, all, now); len(judged) != 0 {
		t.Errorf("restart after a switchover found in the trail, with an unrelated Region denied: judged %+v; want planned", judged)
	}
	// The same with no switchover found stays not proven: the gap may hide
	// the cause.
	all = newTrail(snapshot.ChangesResult{Since: since, Until: now,
		Gaps: []snapshot.ChangeGap{{Account: account, Region: "ap-east-1", From: since, To: now, Reason: model.GapDenied}}}, nil, inventory)
	if judged := judgeDatabaseEvents(events, inventory, local, all, now); len(judged[memberB]) != 1 || judged[memberB][0].Class != model.DatabaseEventUnproven {
		t.Errorf("restart with no cause found and a Region denied: judged %+v; want not proven", judged)
	}
}

// An event judged unplanned on a settled trail is judged the same an hour
// later when that hour's rds read hit a transient gap: the inventory not
// being current must not turn an already settled judgement into "not
// proven", which lowers the issue's severity and changes its material.
func TestSettledJudgementSurvivesATransientInventoryGap(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	const arn = "arn:aws:rds:eu-south-2:123400000003:db:ci-db"
	settled := settledTrail(now.Add(-27*time.Hour), now)
	events := []rdstypes.Event{restartEvent(arn, now.Add(-5*time.Hour))}
	current := judgeDatabaseEvents(events, readInventory(nil), settled, settled, now)[arn]
	if len(current) != 1 || current[0].Class != model.DatabaseEventUnplanned {
		t.Fatalf("with a current inventory: judged %+v; want unplanned", current)
	}
	throttled := judgeDatabaseEvents(events, databaseInventory{}, settled, settled, now.Add(time.Hour))[arn]
	if len(throttled) != 1 || throttled[0].Class != current[0].Class {
		t.Fatalf("an hour later, rds read throttled once: judged %+v; want it still %s", throttled, current[0].Class)
	}
}

// An event storm of about 2,500 events in the newest two hours runs the
// page cap out inside the newest window: the run commits with one capped
// gap, stops there, and still keeps the failover 50 minutes ago.
func TestDatabaseEventStormInsideTheNewestHours(t *testing.T) {
	h, clock := eventsHarness(t)
	settle(t, h, clock.Now().Add(-27*time.Hour), clock.Now().Add(-10*time.Minute))
	// 500 databases at 60 changes a day each: about 2,500 events in any
	// two hours.
	h.fake.SetDBFleet(500, 60)
	mustSync(t, h, target(productionAccount), KindHealth)
	report := mustSync(t, h, target(productionAccount), KindInventory)
	for _, unit := range report.Units {
		if unit.Unit.Service == serviceDatabaseEvents && (unit.Calls != maxDatabaseEventPages || unit.Outcome != OutcomeCommitted) {
			t.Fatalf("storm run = %+v; want %d pages and a commit", unit, maxDatabaseEventPages)
		}
	}
	statuses, err := h.store.Sync(context.Background(), snapshot.Query{Account: productionAccount, Service: serviceDatabaseEvents})
	if err != nil || len(statuses) != 1 {
		t.Fatalf("statuses = %+v, %v", statuses, err)
	}
	capped := 0
	for _, gap := range statuses[0].Sync.Gaps {
		if gap.Reason == model.GapCapped && gap.Operation == "DescribeEvents" {
			capped++
		}
	}
	if capped != 1 {
		t.Fatalf("storm gaps = %+v; want exactly one DescribeEvents cap", statuses[0].Sync.Gaps)
	}
	failover := false
	for _, fact := range databaseFacts(t, h, productionAccount) {
		failover = failover || fact.Kind == DBEventFailover
	}
	if !failover {
		t.Fatalf("storm facts = %+v; want the failover 50 minutes ago kept", databaseFacts(t, h, productionAccount))
	}
	if events := h.fake.OperationCount("rds:DescribeEvents"); events != maxDatabaseEventPages {
		t.Fatalf("storm read %d event pages; want the cap, %d", events, maxDatabaseEventPages)
	}
}
