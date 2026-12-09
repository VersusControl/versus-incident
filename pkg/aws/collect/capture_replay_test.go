package collect

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/awscapture"
)

// replayLedger is a ledger by hour: what the stub units and the collector's
// real runs cost, the change feed's catch-up and the units' first reads
// kept apart.
type replayLedger struct {
	mu    sync.Mutex
	hours map[time.Time]map[string]int64 // hour -> "<region>/<source>" -> calls
	// runs are the runs a row counts, as the stored ledger does: the
	// whole re-reads on a re-read row.
	runs map[time.Time]map[string]int64
}

func (ledger *replayLedger) addRuns(at time.Time, key string, runs int64) {
	if runs == 0 {
		return
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	hour := at.UTC().Truncate(time.Hour)
	if ledger.runs == nil {
		ledger.runs = map[time.Time]map[string]int64{}
	}
	if ledger.runs[hour] == nil {
		ledger.runs[hour] = map[string]int64{}
	}
	ledger.runs[hour][key] += runs
}

func (ledger *replayLedger) add(at time.Time, key string, calls int64) {
	if calls == 0 {
		return
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	hour := at.UTC().Truncate(time.Hour)
	if ledger.hours[hour] == nil {
		ledger.hours[hour] = map[string]int64{}
	}
	ledger.hours[hour][key] += calls
}

// since sums the calls from since on, the one-time rows (catch-up, first
// reads) left out, by key. As the
// stored ledger's window does, the hour since falls in counts only its share
// after since.
func (ledger *replayLedger) since(since time.Time) (int64, map[string]int64) {
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	var total int64
	byKey := map[string]int64{}
	for hour, keys := range ledger.hours {
		if hour.Before(since.Truncate(time.Hour)) {
			continue
		}
		share := 1.0
		if hour.Before(since) {
			share = float64(hour.Add(time.Hour).Sub(since)) / float64(time.Hour)
		}
		for key, calls := range keys {
			if OneTimeSource(lastPart(key, "/")) {
				continue
			}
			part := int64(math.Round(float64(calls) * share))
			total += part
			byKey[key] += part
		}
	}
	return total, byKey
}

// between sums the calls of the hours in [from, to), the one-time rows
// (first reads, catch-up) left out unless all, the hour from falls in
// counting only its share after from: the ledger windows the pacing
// governor reads.
func (ledger *replayLedger) between(from, to time.Time, all bool) int64 {
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	var total int64
	for hour, keys := range ledger.hours {
		if hour.Before(from.Truncate(time.Hour)) || !hour.Before(to) {
			continue
		}
		share := 1.0
		if hour.Before(from) {
			share = float64(hour.Add(time.Hour).Sub(from)) / float64(time.Hour)
		}
		for key, calls := range keys {
			if !all && OneTimeSource(lastPart(key, "/")) {
				continue
			}
			total += int64(math.Round(float64(calls) * share))
		}
	}
	return total
}

// first is the start of the ledger's oldest hour with calls.
func (ledger *replayLedger) first() (time.Time, bool) {
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	var oldest time.Time
	for hour := range ledger.hours {
		if oldest.IsZero() || hour.Before(oldest) {
			oldest = hour
		}
	}
	return oldest, !oldest.IsZero()
}

// counted is what the cap counts of the 24 hours to end: every call, but
// the one-time calls of the account's first day on record.
func (ledger *replayLedger) counted(end time.Time) int64 {
	first, ok := ledger.first()
	if !ok {
		return 0
	}
	from := end.Add(-24 * time.Hour)
	total := ledger.between(from, end, true)
	if dayOne := first.Add(24 * time.Hour); from.Before(dayOne) {
		until := dayOne
		if end.Before(until) {
			until = end
		}
		total -= ledger.between(from, until, true) - ledger.between(from, until, false)
	}
	return total
}

// rows are the ledger's rows from since on, for account, the way the
// stored ledger's window reads them: the hour since falls in counts only
// its share after since.
func (ledger *replayLedger) rows(account string, since time.Time) []storage.AWSCallCount {
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	var out []storage.AWSCallCount
	for hour, keys := range ledger.hours {
		if hour.Before(since.Truncate(time.Hour)) {
			continue
		}
		share := 1.0
		if hour.Before(since) {
			share = float64(hour.Add(time.Hour).Sub(since)) / float64(time.Hour)
		}
		for key, calls := range keys {
			region := strings.TrimSuffix(key, "/"+lastPart(key, "/"))
			out = append(out, storage.AWSCallCount{AccountID: account, Region: region, Source: lastPart(key, "/"), Hour: hour,
				Calls: int64(math.Round(float64(calls) * share)), Runs: int64(math.Round(float64(ledger.runs[hour][key]) * share))})
		}
	}
	return out
}

// TestCapturedAccountDayReplay plays a real account's captured CloudTrail
// day, twice in a row, through the scheduler, with the change feed and the
// network read (named and whole) run by the real collector against the
// captured events and EC2 inventory, and every other unit priced by the
// account's real call ledger (its shape). The second day is measured: the
// change feed's pages, the re-reads the events drove per unit, the
// projected day and plan the cost answer would show, and which units each
// captured event name wakes.
//
// It needs a capture in testdata/aws-capture/<AWS_CAPTURE_ACCOUNT> and the
// account's shape name in AWS_CAPTURE_SHAPE (development, staging or data);
// it skips otherwise. AWS_CAPTURE_OUT names the verdict file.
func TestCapturedAccountDayReplay(t *testing.T) {
	name, shapeName := os.Getenv("AWS_CAPTURE_ACCOUNT"), os.Getenv("AWS_CAPTURE_SHAPE")
	dir := filepath.Join("..", "..", "..", "testdata", "aws-capture", name)
	if name == "" || shapeName == "" {
		t.Skip("needs AWS_CAPTURE_ACCOUNT and AWS_CAPTURE_SHAPE")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("no capture at %s", dir)
	}
	if pages, _ := filepath.Glob(filepath.Join(dir, "cloudtrail", "*", "h*.json")); len(pages) == 0 {
		t.Skipf("no CloudTrail pages in the capture at %s", dir)
	}
	var shape accountShape
	for _, candidate := range realAccountShapes() {
		if candidate.name == shapeName {
			shape = candidate
		}
	}
	if shape.name == "" {
		t.Fatalf("no account shape %q", shapeName)
	}
	// The change feed is the real one: no modelled churn or rate.
	regions := map[string]regionShape{}
	for region, item := range shape.regions {
		item.churn, item.writesPerHour = nil, 0
		regions[region] = item
	}
	shape.regions = regions
	capture, err := awscapture.Load(dir, shape.account)
	if err != nil {
		t.Fatal(err)
	}
	days := envDays()
	// AWS_CAPTURE_TARGET replaces the daily target: a target no day reaches
	// shows what the day costs unstretched.
	callTarget := 20000
	if value, err := strconv.Atoi(os.Getenv("AWS_CAPTURE_TARGET")); err == nil && value > 0 {
		callTarget = value
	}
	start := capture.Start.Truncate(time.Hour)
	clock := &fakeClock{now: start}
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(clock.Now))
	run := &shapeRun{shape: shape, clock: clock, store: store, calls: map[string]int64{}, statusRead: map[string]time.Time{},
		ranAt: map[string][]time.Time{}, writes: map[string][]model.Change{}, fullAt: map[string]time.Time{}, feedsDenied: map[string]bool{}, failing: map[string]bool{},
		named: map[string][][]string{}, newest: map[string]time.Time{}}
	ledger := &replayLedger{hours: map[time.Time]map[string]int64{}}
	replay := awscapture.Replay{Capture: capture, Days: days, Lag: feedDelay, Now: clock.Now}
	limiter := limit.NewManager(1000)
	limiter.Lane(limit.CloudTrailLane, 1000)
	var realRuns []map[string]any
	var realMu sync.Mutex
	collector := New(store, limiter, WithHTTPClient(&http.Client{Transport: awscapture.Transport{Replay: replay}}), WithClock(clock.Now),
		WithSleep(func(context.Context, time.Duration) error { return nil }),
		WithCallLedger(func(_ context.Context, counts []storage.AWSCallCount) error {
			for _, count := range counts {
				ledger.add(clock.Now(), count.Region+"/"+count.Source, count.Calls)
				if OneTimeSource(count.Source) || strings.HasSuffix(count.Source, rereadSuffix) {
					ledger.addRuns(clock.Now(), count.Region+"/"+count.Source, count.Runs)
				}
			}
			return nil
		}))
	target := Target{AccountID: shape.account, Regions: shapeRegions,
		Credentials: credentials.NewStaticCredentialsProvider("AKIDCAPTURE", "capture-secret", "session-"+shape.account)}
	scheduler := NewScheduler(collector, func(context.Context) []Target { return []Target{target} }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(clock.Now), WithCallTarget(func() int { return callTarget }, func(_ context.Context, since time.Time) (map[string]int64, error) {
			total, _ := ledger.since(since)
			return map[string]int64{shape.account: total}, nil
		}), WithCallHistory(func(_ context.Context, since time.Time) (map[string]CallHistory, error) {
			return HistoryOf(ledger.rows(shape.account, since), since), nil
		}),
		// The pacing governor reads the ledger as the mount wires it.
		WithCallWindow(func(_ context.Context, from, to time.Time) (map[string]int64, error) {
			return map[string]int64{shape.account: ledger.between(from, to, true)}, nil
		}, func(_ context.Context, account string) (time.Time, bool, error) {
			first, ok := ledger.first()
			return first, ok && account == shape.account, nil
		}),
		WithSteadyWindow(func(_ context.Context, from, to time.Time) (map[string]int64, error) {
			return map[string]int64{shape.account: ledger.between(from, to, false)}, nil
		}))
	// The change feed and the network read run for real; every other unit
	// is priced by the shape.
	realUnit := func(unit model.Unit) bool { return unit.Service == snapshot.ChangeService || unit.Service == "vpc" }
	scheduler.neverRead = func(unit model.Unit) bool {
		if realUnit(unit) {
			return !collector.hasRead(unit)
		}
		return run.neverRead(unit)
	}
	scheduler.syncUnits = func(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
		realOnly, stubOnly := map[string]bool{}, map[string]bool{}
		for _, unit := range Plan(target.AccountID, target.Regions, kinds...) {
			if only != nil && !only[unit.Key()] {
				continue
			}
			if realUnit(unit) {
				realOnly[unit.Key()] = true
			} else {
				stubOnly[unit.Key()] = true
			}
		}
		var report Report
		if len(realOnly) > 0 {
			got, err := collector.sync(ctx, target, kinds, realOnly)
			if err != nil {
				return got, err
			}
			report.Units = append(report.Units, got.Units...)
			realMu.Lock()
			for _, unit := range got.Units {
				if unit.Unit.Service == "vpc" && unit.Calls > 0 {
					realRuns = append(realRuns, map[string]any{"at": clock.Now(), "region": unit.Unit.Region, "calls": unit.Calls, "named": unit.Named,
						"outcome": unit.Outcome, "error": unit.ErrorCode})
				}
			}
			realMu.Unlock()
		}
		if len(stubOnly) > 0 {
			before := map[string]int64{}
			run.mu.Lock()
			for key, calls := range run.calls {
				before[key] = calls
			}
			run.mu.Unlock()
			got, err := run.sync(ctx, target, kinds, stubOnly)
			run.mu.Lock()
			for key, calls := range run.calls {
				ledger.add(clock.Now(), key, calls-before[key])
			}
			run.mu.Unlock()
			if err != nil {
				return got, err
			}
			for _, unit := range got.Units {
				if target.rereads[unit.Unit.Key()] && unit.Named == 0 && unit.Calls > 0 {
					// A whole re-read stands in for a cadence run.
					ledger.addRuns(clock.Now(), unit.Unit.Region+"/"+RereadSource(unit.Unit.Service), 1)
				}
			}
			report.Units = append(report.Units, got.Units...)
		}
		return report, nil
	}

	type planSample struct {
		At        string      `json:"at"`
		Plan      StretchPlan `json:"plan"`
		Projected int64       `json:"projected"`
		Reason    string      `json:"reason"`
		FirstDay  bool        `json:"first_day"`
		Steady24h int64       `json:"steady_24h"`
		Counted   int64       `json:"counted_24h"`
	}
	var samples []planSample
	// governed is set once the pacing governor stepped in: the plan then
	// takes its steps, and the replay asserts the cap instead of the plan.
	governed := false
	end := start.Add(time.Duration(days) * 24 * time.Hour)
	for clock.Now().Before(end) {
		scheduler.RunDue(context.Background())
		if clock.Now().Minute() == 0 {
			plan := scheduler.Plans()[shape.account]
			steady, _ := ledger.since(clock.Now().Add(-24 * time.Hour))
			samples = append(samples, planSample{At: clock.Now().Sub(start).String(), Plan: plan.Plan, Projected: plan.ProjectedCalls,
				Reason: plan.Reason, FirstDay: plan.FirstDay, Steady24h: steady, Counted: ledger.counted(clock.Now())})
			if view, ok := scheduler.Pacing()[shape.account]; ok && view.Step > 0 {
				governed = true
			}
		}
		clock.Advance(time.Minute)
	}
	now := clock.Now()
	measured, byKey := ledger.since(now.Add(-24 * time.Hour))
	final := scheduler.Plans()[shape.account]

	// The last day's change-driven re-reads, by unit service.
	type rereads struct {
		Reads int `json:"reads"`
		Calls int `json:"calls"`
		Whole int `json:"whole"`
	}
	byService := map[string]*rereads{}
	scheduler.mu.Lock()
	for key, state := range scheduler.units {
		reads, calls, whole := state.recentChangeReads(now)
		if reads == 0 {
			continue
		}
		service := lastPart(key, "/")
		if byService[service] == nil {
			byService[service] = &rereads{}
		}
		byService[service].Reads += reads
		byService[service].Calls += calls
		byService[service].Whole += whole
	}
	scheduler.mu.Unlock()
	var rereadCalls int
	for _, item := range byService {
		rereadCalls += item.Calls
	}

	// What each captured event name wakes, as the scheduler reads it.
	type wake struct {
		Events, Failed int
		Units          map[string]int
		Named, Whole   int
		Later          int
	}
	wakes := map[string]*wake{}
	for _, region := range capture.Regions {
		for _, event := range capture.Events(region) {
			var resources []string
			for _, resource := range event.Resources {
				resources = append(resources, resource.ResourceName)
			}
			change, ok := changes.Normalize(shape.account, region, changes.Event{ID: event.ID, Name: event.Name, Source: event.Source,
				Time: event.Time, Resources: resources, ReadOnly: "false", Raw: event.Raw})
			if !ok {
				continue
			}
			key := event.Source + " " + event.Name
			item := wakes[key]
			if item == nil {
				item = &wake{Units: map[string]int{}}
				wakes[key] = item
			}
			item.Events++
			if change.ErrorCode != "" {
				item.Failed++
			}
			for _, unit := range unitsForChange(change) {
				item.Units[unit.Service]++
				if unit.Service != "vpc" {
					continue
				}
				switch _, named := namedFor(change, unit); {
				case named:
					item.Named++
				case wholeLater(change, unit):
					item.Later++
				default:
					item.Whole++
				}
			}
		}
	}
	type wakeRow struct {
		Event  string         `json:"event"`
		Events int            `json:"events"`
		Failed int            `json:"failed"`
		Units  map[string]int `json:"units"`
		Named  int            `json:"vpc_named"`
		Whole  int            `json:"vpc_whole_next_poll"`
		Later  int            `json:"vpc_whole_in_15_min"`
	}
	var wakeRows []wakeRow
	for key, item := range wakes {
		if len(item.Units) == 0 {
			continue
		}
		wakeRows = append(wakeRows, wakeRow{Event: key, Events: item.Events, Failed: item.Failed, Units: item.Units, Named: item.Named, Whole: item.Whole, Later: item.Later})
	}
	sort.Slice(wakeRows, func(a, b int) bool { return wakeRows[a].Events > wakeRows[b].Events })

	// The change feed's pages over the last day, and the network reads.
	feed := map[string]int64{}
	var feedTotal int64
	for key, calls := range byKey {
		if lastPart(key, "/") == snapshot.ChangeService {
			feed[strings.TrimSuffix(key, "/"+snapshot.ChangeService)] = calls
			feedTotal += calls
		}
	}
	interfaceReads := capture.InterfaceReads()
	byFilter := map[string]int{}
	refused := map[string]int{}
	for _, read := range interfaceReads {
		byFilter[read.Filter]++
		if read.Error != "" {
			refused[read.Error]++
		}
	}
	realMu.Lock()
	var vpcNamed, vpcWhole, vpcNamedCalls, vpcWholeCalls int
	for _, item := range realRuns {
		if item["at"].(time.Time).Before(now.Add(-24 * time.Hour)) {
			continue
		}
		if item["named"].(int) > 0 {
			vpcNamed++
			vpcNamedCalls += item["calls"].(int)
		} else {
			vpcWhole++
			vpcWholeCalls += item["calls"].(int)
		}
	}
	realMu.Unlock()
	byServiceTotals := map[string]int64{}
	for key, calls := range byKey {
		byServiceTotals[lastPart(key, "/")] += calls
	}
	verdict := map[string]any{
		"shape": shape.name, "days": days, "target": callTarget, "start": start, "regions_with_events": len(capture.Regions),
		"measured_last_24h": measured, "measured_by_service": byServiceTotals,
		"projected_final": final, "plan_samples": samples,
		"rereads_last_24h_by_service": byService, "reread_calls_last_24h": rereadCalls,
		"feed_pages_last_24h": feedTotal, "feed_pages_by_region": feed,
		"vpc_runs_last_24h":        map[string]int{"named": vpcNamed, "named_calls": vpcNamedCalls, "whole": vpcWhole, "whole_calls": vpcWholeCalls},
		"interface_reads_all_days": map[string]any{"by_filter": byFilter, "refused": refused},
		"wakes":                    wakeRows,
	}
	if path := os.Getenv("AWS_CAPTURE_OUT"); path != "" {
		encoded, _ := json.MarshalIndent(verdict, "", " ")
		if err := os.WriteFile(path, encoded, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%s: measured %d calls in the last 24 h; projected %d at %+v (%s); feed %d pages; re-reads %d calls",
		shape.name, measured, final.ProjectedCalls, final.Plan, final.Reason, feedTotal, rereadCalls)
	// Failed calls and dry runs wake nothing; nor do the busy accounts'
	// routine writes that change nothing a unit reads. The VPC CNI's
	// addresses taken re-read only their interface, by ID.
	changesNothing := map[string]bool{"config.amazonaws.com PutEvaluations": true, "ssm.amazonaws.com UpdateInstanceInformation": true,
		"ec2.amazonaws.com AssignPrivateIpAddresses": true, "kms.amazonaws.com CreateGrant": true, "kms.amazonaws.com RetireGrant": true,
		"sns.amazonaws.com CreatePlatformEndpoint": true, "elasticloadbalancing.amazonaws.com ModifyRule": true,
		"cloudfront.amazonaws.com CreateInvalidation": true, "backup.amazonaws.com AuthorizeRecoveryPointTagging": true}
	for _, row := range wakeRows {
		for service, count := range row.Units {
			if count > row.Events-row.Failed {
				t.Errorf("%s: %d of %d events failed, yet %d woke %s", row.Event, row.Failed, row.Events, count, service)
			}
		}
		if changesNothing[row.Event] || strings.HasPrefix(row.Event, "iam.amazonaws.com ") && strings.Contains(row.Event, "InstanceProfile") {
			t.Errorf("%s wakes %v; it changes nothing they read", row.Event, row.Units)
		}
		if row.Event == "ec2.amazonaws.com UnassignPrivateIpAddresses" && (len(row.Units) != 1 || row.Units["vpc"] == 0 || row.Whole > 0) {
			t.Errorf("%s wakes %v (%d whole network reads on the next poll); want the interfaces it names, by ID", row.Event, row.Units, row.Whole)
		}
	}
	most := StretchPlan{Quiet: 4, Healthy: 2, Rotation: 1, Inventory: 1}
	if callTarget != 20000 {
		t.Logf("target %d: the 20,000 checks are left out", callTarget)
		return
	}
	// Every day, the first included, runs at {4,2,1,1} or milder with its
	// steady calls (first reads and catch-up left out) within the target,
	// and the last day ends unstretched.
	unstretched := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}
	var held []int
	for hour, sample := range samples {
		if hour >= 24 && sample.Plan != unstretched {
			held = append(held, hour)
		}
		if !governed && (sample.Plan.Quiet > most.Quiet || sample.Plan.Healthy > most.Healthy || sample.Plan.Rotation > most.Rotation || sample.Plan.Inventory > most.Inventory) {
			t.Errorf("at hour %d the plan was %+v (%s, projected %d); want {4,2,1,1} or milder", hour, sample.Plan, sample.Reason, sample.Projected)
		}
		if sample.Counted > 20000 {
			t.Errorf("at hour %d the last 24 hours made %d calls the cap counts; over the 20,000 cap", hour, sample.Counted)
		}
	}
	t.Logf("after the first day the plan was stretched at hours %v (governor stepped in: %v)", held, governed)
	if governed {
		// The governor's steps set the plan: the cap above is the check.
		return
	}
	if final.Plan != unstretched {
		t.Errorf("the last day ends at %+v (%s); want {1,1,1,1}", final.Plan, final.Reason)
	}
	if final.ProjectedCalls > 20000 {
		t.Errorf("the projected day is %d calls; over the 20,000 target", final.ProjectedCalls)
	}
	if measured > 20000 {
		t.Errorf("the measured day is %d calls; over the 20,000 target", measured)
	}
	if final.Plan.Quiet > most.Quiet || final.Plan.Healthy > most.Healthy || final.Plan.Rotation > most.Rotation || final.Plan.Inventory > most.Inventory {
		t.Errorf("the day ends at plan %+v (%s); want {4,2,1,1} or milder", final.Plan, final.Reason)
	}
}

// envDays is how many times the captured day is played (AWS_CAPTURE_DAYS,
// default 2: the first settles, the second is measured).
func envDays() int {
	switch os.Getenv("AWS_CAPTURE_DAYS") {
	case "1":
		return 1
	case "3":
		return 3
	}
	return 2
}
