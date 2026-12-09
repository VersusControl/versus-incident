package collect

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// sizingDay is the day of the sizing account (1,250 resources, 19 target
// groups, 3 Regions with resources, 15 Regions off) as the cost plan
// records it, measured on the default cadences: about 15,900 calls. The
// plan's first estimate was 14,000; health came in at about 7,200 against
// 5,000, because each health unit lists what it watches on every run. The
// reliability checks (certificates, cluster insights and quotas hourly,
// support dates daily) add about 600; RDS events read hourly in two
// windows add 159 and take the 432 event reads off the health cadence.
// Measured with a day of database events: 15,876. The RDS event read is
// never slowed by the daily target: over the target that keeps 24 to 42
// calls a day per Region with resources (72 to 126 here) that a stretch
// of 2 to 8 times would have saved. The exposure reads (network ACLs,
// listeners, public snapshots and images, database snapshots every six
// hours; function URLs and API authorization daily; the account's bucket
// block with every bucket read) add about 400: 16,274 measured. The
// identity and leftover reads (the credential report every four hours,
// the roles other accounts may assume daily, detached volumes every six
// hours in each Region) add about 35: 16,308 measured. The imported
// findings (GuardDuty, Inspector, Access Analyzer and, as optional data
// on here, Security Hub: each service's status daily, its findings hourly
// where it is on, in the 3 Regions with resources) add 303, and their
// status reads in the Regions that are off 15 more: 16,672 measured.
// The activity reads add 259, measured 16,931: DescribeKey on the 20
// customer keys of each of the 3 Regions on the four policy runs a day
// (20 x 3 x 4 = 240), the Config recorders read daily in the 3 Regions and
// the trail's status once, in its home Region (3 + 1 = 4), and the Config
// read in the 15 Regions that are off (15). GetDetector on each status read
// in the 3 Regions where GuardDuty is on adds 3: 16,934. With no reader
// role set, the IAM read names the reader with GetCallerIdentity on each
// of its 24 runs a day (identity 25 -> 49): 16,958 measured. The volumes
// of a key pending deletion are read only when one is.
const sizingDay = 16958

// A compressed day of the sizing account on the default cadences: the day
// lands within 20% of the recorded sizing and under the account's daily
// target, and no run of any source goes past its per-run budget.
func TestLargeAccountDayMatchesTheSizingTable(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	start := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: start}
	ledger := newLedgerRecorder()
	h := harnessAt(t, fakeaws.ScenarioSizingLarge, clock, WithCallLedger(ledger.record),
		WithOptions(func() Options { return Options{CallBudgets: DefaultCallBudgets(), SecurityHub: true} }))
	// A day of a busy database's events: a backup every half hour, which
	// RDS keeps out of the filtered read, and a storage autoscaling change.
	h.fake.SetDBEvents(48, 1, false)
	regions := append(fakeaws.SizingRegions(), fakeaws.SizingOffRegions()...)
	tgt := target(productionAccount, regions...)
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return []Target{tgt} },
		func() Intervals { return Intervals{} }, nil, WithSchedulerClock(clock.Now))
	for minute := 0; minute < 24*60; minute++ {
		scheduler.RunDue(context.Background())
		clock.Advance(time.Minute)
	}

	off := map[string]bool{}
	for _, region := range fakeaws.SizingOffRegions() {
		off[region] = true
	}
	bySource := map[string]int64{}
	peak := map[string]int64{}
	var day int64
	for _, row := range ledger.rows(t) {
		if row.Hour.Before(start) || !row.Hour.Before(start.Add(24*time.Hour)) {
			continue
		}
		source := SourceOf(row.Source)
		peak[source] = max(peak[source], row.Peak)
		if off[row.Region] {
			source = "regions_off"
		}
		bySource[source] += row.Calls
		day += row.Calls
	}
	t.Logf("sizing account day: %d calls, by source %v, largest run by source %v", day, bySource, peak)
	if math.Abs(float64(day-sizingDay)) > 0.2*sizingDay {
		t.Errorf("the day's %d calls are more than 20%% from the recorded %d", day, sizingDay)
	}
	if day > 20000 {
		t.Errorf("%d calls a day, over the 20,000 daily target", day)
	}
	for source, budget := range DefaultCallBudgets() {
		if peak[source] > int64(budget) {
			t.Errorf("a %s run made %d calls, over its budget of %d", source, peak[source], budget)
		}
	}
	// Every Region with resources read cleanly; only AWS Health is off the
	// support plan.
	statuses, err := h.store.Sync(context.Background(), snapshot.Query{Account: productionAccount})
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range statuses {
		if status.Sync.ErrorCode != "" && !off[status.Unit.Region] && status.Unit.Service != "aws-health" {
			t.Errorf("%s failed: %s", status.Unit.Key(), status.Sync.ErrorCode)
		}
	}
}
