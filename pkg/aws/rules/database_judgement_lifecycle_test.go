package rules

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// End to end, through the collector, the snapshot store and the evaluator:
// a database's unplanned failover, judged on a settled trail and a current
// inventory, opens a high issue that a user rejects. Hours later, one rds
// read fails. The events are then over two hours old, so judging them
// again on the stale inventory would call them "not proven": the issue
// would drop to medium and reopen once the rds read succeeds again, minutes
// later, while the events unit's hourly answer stands. The events unit
// keeps its judgement instead, so the rejected issue stays rejected, at
// high, and the next complete read changes nothing either.
func TestRejectedDatabaseIssueSurvivesAStaleInventoryRead(t *testing.T) {
	ctx := context.Background()
	const account, region = "111122223333", "us-east-1"
	// AWS's clock stays put, so its events (a failover 50 minutes before
	// it) do not move; the collector's and the evaluator's clock runs on.
	awsNow := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	now := awsNow
	clock := func() time.Time { return now }
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	fake.SetClock(func() time.Time { return awsNow })
	fake.SetDBEvents(0, 0, true)
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(clock))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(fake.HTTPClient()), collect.WithRetries(0),
		collect.WithClock(clock), collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	target := collect.Target{AccountID: account, Regions: []string{region},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDLIFECYCLE", "lifecycle-secret", "session-"+account)}
	sync := func() {
		t.Helper()
		if _, err := collector.Sync(ctx, target, collect.KindHealth, collect.KindInventory); err != nil {
			t.Fatal(err)
		}
	}
	// CloudTrail around the failover is read and settled, with no user
	// action in it.
	if err := store.AppendChanges(account, region, nil, []changes.Interval{{From: awsNow.Add(-27 * time.Hour), To: awsNow.Add(-10 * time.Minute)}}, ""); err != nil {
		t.Fatal(err)
	}
	sync()
	sync()

	registry := issues.NewRegistry()
	if err := registry.Register(databaseEvent{}); err != nil {
		t.Fatal(err)
	}
	provider := storage.NewMemory()
	scope := tenancy.DefaultOrgScope()
	evaluator, err := issues.NewEvaluator(provider, scope, issues.NewSnapshotSource(store), issues.WithRules(registry), issues.WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	actions, err := issues.NewActions(provider, scope, clock)
	if err != nil {
		t.Fatal(err)
	}
	database := model.ARN("aws", "rds", region, account, "db:versus-db")
	id := issues.IssueID("rds-database-event", issues.OwnerKey(account, database))
	evaluate := func() issues.Issue {
		t.Helper()
		if _, err := evaluator.Evaluate(ctx); err != nil {
			t.Fatal(err)
		}
		issue, _, err := actions.Get(ctx, id)
		if err != nil {
			t.Fatalf("issue on %s: %v", database, err)
		}
		return issue
	}
	if issue := evaluate(); !issue.State.Active() || issue.Severity != issues.SeverityHigh {
		t.Fatalf("after the complete read: %s at %s; want open at high", issue.State, issue.Severity)
	}
	if _, err := actions.Reject(ctx, id, "ana@example.com", "failover drill we ran on purpose", ""); err != nil {
		t.Fatal(err)
	}

	// Two hours on, a complete read judges the same: still rejected.
	now = now.Add(2 * time.Hour)
	sync()
	if issue := evaluate(); issue.State != issues.StateRejected || issue.Severity != issues.SeverityHigh {
		t.Fatalf("two hours on, complete read: %s at %s; want rejected at high", issue.State, issue.Severity)
	}

	// An hour later the rds read fails once (throttled); the events unit
	// runs on that stale inventory.
	now = now.Add(time.Hour)
	if err := store.Writer(account).RecordFailure(model.Unit{Account: account, Region: region, Service: "rds"}, "throttled"); err != nil {
		t.Fatal(err)
	}
	if _, err := collector.Sync(ctx, target, collect.KindInventory); err != nil {
		t.Fatal(err)
	}
	// The rds read runs on the health cadence and succeeds again minutes
	// later; the events unit's hourly answer from the stale run stands
	// until its next run.
	now = now.Add(5 * time.Minute)
	if _, err := collector.Sync(ctx, target, collect.KindHealth); err != nil {
		t.Fatal(err)
	}
	if issue := evaluate(); issue.State != issues.StateRejected || issue.Severity != issues.SeverityHigh {
		t.Fatalf("after one stale rds read: %s at %s; want still rejected at high", issue.State, issue.Severity)
	}
	// The next complete read judges as before: nothing changes.
	now = now.Add(time.Hour)
	sync()
	if issue := evaluate(); issue.State != issues.StateRejected || issue.Severity != issues.SeverityHigh {
		t.Fatalf("after the next complete read: %s at %s; want still rejected at high", issue.State, issue.Severity)
	}
}

// A judgement that rests on the inventory: versus-db is a member of an
// Aurora cluster, and a user's cluster reboot two minutes before its
// failover explains it only through that membership. The complete read
// finds it planned, so no issue opens. A later stale rds read knows no
// membership; judging again then would call the failover unplanned and open
// a high issue. The events unit keeps its judgement, so nothing opens.
func TestStaleInventoryReadOpensNoIssueOnAPlannedClusterFailover(t *testing.T) {
	ctx := context.Background()
	const account, region = "111122223333", "us-east-1"
	awsNow := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	now := awsNow
	clock := func() time.Time { return now }
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	fake.SetClock(func() time.Time { return awsNow })
	fake.SetDBEvents(0, 0, true)
	fake.SetDBCluster("orders-aurora", "")
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(clock))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(fake.HTTPClient()), collect.WithRetries(0),
		collect.WithClock(clock), collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	target := collect.Target{AccountID: account, Regions: []string{region},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDLIFECYCLE", "lifecycle-secret", "session-"+account)}
	reboot := model.Change{ID: "cluster-reboot-1", Time: awsNow.Add(-52 * time.Minute), Account: account, Region: region, Service: "rds",
		EventSource: "rds.amazonaws.com", EventName: "RebootDBCluster", Resources: []string{model.ARN("aws", "rds", region, account, "cluster:orders-aurora")}}
	if err := store.AppendChanges(account, region, []model.Change{reboot}, []changes.Interval{{From: awsNow.Add(-27 * time.Hour), To: awsNow.Add(-10 * time.Minute)}}, ""); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := collector.Sync(ctx, target, collect.KindHealth, collect.KindInventory); err != nil {
			t.Fatal(err)
		}
	}
	registry := issues.NewRegistry()
	if err := registry.Register(databaseEvent{}); err != nil {
		t.Fatal(err)
	}
	provider := storage.NewMemory()
	scope := tenancy.DefaultOrgScope()
	evaluator, err := issues.NewEvaluator(provider, scope, issues.NewSnapshotSource(store), issues.WithRules(registry), issues.WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	actions, err := issues.NewActions(provider, scope, clock)
	if err != nil {
		t.Fatal(err)
	}
	opened := func(when string) {
		t.Helper()
		if _, err := evaluator.Evaluate(ctx); err != nil {
			t.Fatal(err)
		}
		list, err := actions.List(ctx, storage.AWSIssueQuery{})
		if err != nil {
			t.Fatal(err)
		}
		for _, issue := range list {
			if issue.State.Active() {
				t.Errorf("%s: an issue opened: %s %q at %s", when, issue.Owner, issue.Title, issue.Severity)
			}
		}
	}
	opened("after the complete read")
	now = now.Add(time.Hour)
	if err := store.Writer(account).RecordFailure(model.Unit{Account: account, Region: region, Service: "rds"}, "throttled"); err != nil {
		t.Fatal(err)
	}
	if _, err := collector.Sync(ctx, target, collect.KindInventory); err != nil {
		t.Fatal(err)
	}
	// The rds read runs on the health cadence and succeeds again minutes
	// later; the events unit's hourly answer from the stale run stands
	// until its next run.
	now = now.Add(5 * time.Minute)
	if _, err := collector.Sync(ctx, target, collect.KindHealth); err != nil {
		t.Fatal(err)
	}
	opened("after one stale rds read")
}

// One throttled rds read, read again minutes later: the database rule
// waits for the next hourly events run. That wait names no permission to
// add, and the Coverage page does not show a source as not read once the
// rds read is back: nothing is missing that a user could act on.
func TestTransientRdsGapDoesNotShowOnCoverage(t *testing.T) {
	ctx := context.Background()
	const account, region = "111122223333", "us-east-1"
	awsNow := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	now := awsNow
	clock := func() time.Time { return now }
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	fake.SetClock(func() time.Time { return awsNow })
	fake.SetDBEvents(0, 0, true)
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(clock))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(fake.HTTPClient()), collect.WithRetries(0),
		collect.WithClock(clock), collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	target := collect.Target{AccountID: account, Regions: []string{region},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDLIFECYCLE", "lifecycle-secret", "session-"+account)}
	if err := store.AppendChanges(account, region, nil, []changes.Interval{{From: awsNow.Add(-27 * time.Hour), To: awsNow.Add(-10 * time.Minute)}}, ""); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := collector.Sync(ctx, target, collect.KindHealth, collect.KindInventory); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(time.Hour)
	if err := store.Writer(account).RecordFailure(model.Unit{Account: account, Region: region, Service: "rds"}, "throttled"); err != nil {
		t.Fatal(err)
	}
	if _, err := collector.Sync(ctx, target, collect.KindInventory); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	if _, err := collector.Sync(ctx, target, collect.KindHealth); err != nil {
		t.Fatal(err)
	}
	// The judging waits on a transient read: it names no permission to
	// add, and the Coverage page shows no source as not read once the rds
	// read is back.
	view, err := issues.NewSnapshotSource(store).View(ctx, account)
	if err != nil {
		t.Fatal(err)
	}
	if assessed := issues.AssessWhere(databaseEvent{}, view, region); len(assessed.Add) != 0 {
		t.Errorf("database rule after a transient rds gap: %s, add %v; want no permission named", assessed.Assessment, assessed.Add)
	}
	coverage, err := store.Coverage(ctx, snapshot.CoverageScope{Account: account})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range coverage.NotRead {
		if len(row.Fix) > 0 || row.Source == "rds-events" || row.Source == "rds" {
			t.Errorf("Coverage after a transient rds gap, rds read again: not-read row %+v", row)
		}
	}

}
