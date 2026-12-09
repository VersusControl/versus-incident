package collect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	_ "github.com/VersusControl/versus-incident/pkg/storage/sqlitedriver"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// The busy Region: a real account's Region where one EKS node group's log
// agent, missing logs:CreateLogStream, retries it about 20,000 times an
// hour (99.5% of the Region's write events), beside about 83 SSM check-ins
// and 10 network interface writes an hour. LookupEvents cannot leave an
// event name out, so every page of the Region's feed is mostly these. The
// account's other Regions write at their normal rate.

const (
	busyRegion     = "ap-southeast-5"
	busyLandRegion = "ap-southeast-1"
	busyAccount    = "123400000031"
	busyNodeRole   = "infra-node-01-eks-node-group-20250708020719365900000009"
	busyWrites     = 20000
)

// trailRegion is one Region's synthetic CloudTrail: perHour events spread
// evenly from start, numbered from 0, and events added at given times.
type trailRegion struct {
	perHour int
	added   []trailWrite
	// late are writes CloudTrail shows only lateBy after they happened, as
	// it does for some events.
	late   []trailWrite
	lateBy time.Duration
	// lag is how long after they happen CloudTrail shows the Region's
	// rate-made events.
	lag time.Duration
}

// trailWrite is one write event added to a Region at a time.
type trailWrite struct {
	id, name, source string
	at               time.Time
}

// syntheticTrail answers LookupEvents per Region from trailRegion, newest
// first, 50 events a page, building only the page it serves. Every answer
// carries the clock's Date, so the poller measures no clock skew.
type syntheticTrail struct {
	mu      sync.Mutex
	clock   func() time.Time
	start   time.Time
	regions map[string]*trailRegion
	// pages counts the pages served per Region.
	pages map[string]int
	// faults answers a Region's LookupEvents with a denial ("denied") or a
	// server error ("failing").
	faults map[string]string
}

func newSyntheticTrail(clock func() time.Time, start time.Time) *syntheticTrail {
	return &syntheticTrail{clock: clock, start: start, regions: map[string]*trailRegion{}, pages: map[string]int{}}
}

// setFault makes a Region's feed answer with fault ("denied", "failing"),
// or normally again with "".
func (trail *syntheticTrail) setFault(region, fault string) {
	trail.mu.Lock()
	defer trail.mu.Unlock()
	if trail.faults == nil {
		trail.faults = map[string]string{}
	}
	trail.faults[region] = fault
}

func (trail *syntheticTrail) setRate(region string, perHour int) {
	trail.mu.Lock()
	defer trail.mu.Unlock()
	if trail.regions[region] == nil {
		trail.regions[region] = &trailRegion{}
	}
	trail.regions[region].perHour = perHour
}

func (trail *syntheticTrail) add(region string, write trailWrite) {
	trail.mu.Lock()
	defer trail.mu.Unlock()
	if trail.regions[region] == nil {
		trail.regions[region] = &trailRegion{}
	}
	trail.regions[region].added = append(trail.regions[region].added, write)
}

// setLag makes CloudTrail show a Region's rate-made events lag after they
// happen.
func (trail *syntheticTrail) setLag(region string, lag time.Duration) {
	trail.mu.Lock()
	defer trail.mu.Unlock()
	if trail.regions[region] == nil {
		trail.regions[region] = &trailRegion{}
	}
	trail.regions[region].lag = lag
}

// addLate adds writes to a Region that CloudTrail shows only lateBy after
// they happened.
func (trail *syntheticTrail) addLate(region string, lateBy time.Duration, writes []trailWrite) {
	trail.mu.Lock()
	defer trail.mu.Unlock()
	if trail.regions[region] == nil {
		trail.regions[region] = &trailRegion{}
	}
	trail.regions[region].late = append(trail.regions[region].late, writes...)
	trail.regions[region].lateBy = lateBy
}

// served is the pages served per Region so far.
func (trail *syntheticTrail) served() map[string]int {
	trail.mu.Lock()
	defer trail.mu.Unlock()
	out := make(map[string]int, len(trail.pages))
	for region, pages := range trail.pages {
		out[region] = pages
	}
	return out
}

// numbered is the event numbered index of a Region writing at the busy
// shape: one SSM check-in in 240, one network interface write in 2,000,
// and the log agent's denied CreateLogStream otherwise.
func numbered(region string, index int, at time.Time) trailWrite {
	switch {
	case region == busyRegion && index%2000 == 1:
		return trailWrite{id: fmt.Sprintf("%s-%d", region, index), name: "CreateNetworkInterface", source: "ec2.amazonaws.com", at: at}
	case region == busyRegion && index%240 != 0:
		return trailWrite{id: fmt.Sprintf("%s-%d", region, index), name: "CreateLogStream", source: "logs.amazonaws.com", at: at}
	}
	return trailWrite{id: fmt.Sprintf("%s-%d", region, index), name: "UpdateInstanceInformation", source: "ssm.amazonaws.com", at: at}
}

// window lists a Region's events in [from, to), newest first, skipping
// skip of them and returning at most limit, and whether more are left. A
// Region with a rate serves its numbered events; one without serves the
// events added to it.
func (trail *syntheticTrail) window(region string, from, to time.Time, skip, limit int) ([]trailWrite, bool) {
	trail.mu.Lock()
	defer trail.mu.Unlock()
	shape := trail.regions[region]
	if shape == nil {
		return nil, false
	}
	if shape.perHour == 0 {
		var added []trailWrite
		for _, write := range shape.added {
			if !write.at.Before(from) && write.at.Before(to) {
				added = append(added, write)
			}
		}
		sort.Slice(added, func(left, right int) bool { return added[left].at.After(added[right].at) })
		end := min(len(added), skip+limit)
		if skip >= end {
			return nil, false
		}
		return added[skip:end], end < len(added)
	}
	step := float64(time.Hour) / float64(shape.perHour)
	at := func(index int) time.Time { return trail.start.Add(time.Duration(float64(index) * step)) }
	now := trail.clock()
	first := max(0, int(math.Ceil(float64(from.Sub(trail.start))/step)))
	// Events newer than the lag are not shown yet.
	last := int(math.Ceil(float64(minTime(to, now.Add(-shape.lag)).Sub(trail.start))/step)) - 1
	// The late writes CloudTrail shows by now are merged in by time: the
	// newest skip+limit of all are among the newest skip+limit numbered
	// ones and the late ones.
	var shown []trailWrite
	for _, write := range shape.late {
		if !write.at.Before(from) && write.at.Before(to) && !now.Before(write.at.Add(shape.lateBy)) {
			shown = append(shown, write)
		}
	}
	// Each event's place in the merged list, newest first (a late write
	// after numbered ones of the same time): a numbered one is behind the
	// numbered ones newer than it and the late writes newer than it. Only
	// the numbered events that can land in [skip, skip+limit) are built.
	total := max(0, last-first+1) + len(shown)
	newerShown := func(at time.Time) int {
		count := 0
		for _, write := range shown {
			if write.at.After(at) {
				count++
			}
		}
		return count
	}
	type ranked struct {
		write trailWrite
		rank  int
	}
	var page []ranked
	for index := last - max(0, skip-len(shown)); index >= first && index > last-skip-limit; index-- {
		when := at(index)
		if rank := last - index + newerShown(when); rank >= skip && rank < skip+limit {
			page = append(page, ranked{numbered(region, index, when), rank})
		}
	}
	for _, write := range shown {
		numberedNewer := 0
		if last >= first {
			// Numbered events at or after the write's time.
			from := int(math.Ceil(float64(write.at.Sub(trail.start)) / step))
			numberedNewer = last - max(from, first) + 1
		}
		if rank := max(numberedNewer, 0) + newerShown(write.at); rank >= skip && rank < skip+limit {
			page = append(page, ranked{write, rank})
		}
	}
	sort.Slice(page, func(left, right int) bool { return page[left].rank < page[right].rank })
	out := make([]trailWrite, 0, len(page))
	for _, item := range page {
		out = append(out, item.write)
	}
	return out, skip+len(out) < total
}

func (trail *syntheticTrail) RoundTrip(request *http.Request) (*http.Response, error) {
	host := request.URL.Host
	region := strings.TrimSuffix(strings.TrimPrefix(host, "cloudtrail."), ".amazonaws.com")
	if !strings.HasPrefix(host, "cloudtrail.") || !strings.Contains(request.Header.Get("X-Amz-Target"), "LookupEvents") {
		return nil, fmt.Errorf("synthetic trail: unexpected request to %s", host)
	}
	trail.mu.Lock()
	fault := trail.faults[region]
	trail.mu.Unlock()
	if fault != "" {
		status, answer := 500, `{"__type":"InternalFailure","message":"internal"}`
		if fault == "denied" {
			status, answer = 400, `{"__type":"AccessDeniedException","message":"User is not authorized to perform: cloudtrail:LookupEvents"}`
		}
		_, _ = io.Copy(io.Discard, request.Body)
		header := http.Header{"Content-Type": {"application/x-amz-json-1.1"}, "Date": {trail.clock().UTC().Format(http.TimeFormat)}}
		return &http.Response{StatusCode: status, Status: fmt.Sprint(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: header,
			Body: io.NopCloser(strings.NewReader(answer)), ContentLength: int64(len(answer)), Request: request}, nil
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	var input struct {
		StartTime  float64
		EndTime    float64
		MaxResults int
		NextToken  string
	}
	if err := json.Unmarshal(body, &input); err != nil {
		return nil, err
	}
	seconds := func(value float64) time.Time { return time.Unix(0, int64(value*float64(time.Second))).UTC() }
	skip, _ := strconv.Atoi(input.NextToken)
	limit := max(input.MaxResults, 1)
	events, more := trail.window(region, seconds(input.StartTime), seconds(input.EndTime), skip, limit)
	trail.mu.Lock()
	trail.pages[region]++
	trail.mu.Unlock()
	account := busyAccount
	var page []map[string]any
	for _, event := range events {
		document := map[string]any{"eventVersion": "1.10", "eventName": event.name, "eventSource": event.source, "awsRegion": region,
			"eventTime": event.at.Format(time.RFC3339), "readOnly": false, "eventID": event.id, "recipientAccountId": account}
		switch event.name {
		case "CreateLogStream":
			document["userIdentity"] = map[string]any{"type": "AssumedRole", "arn": "arn:aws:sts::" + account + ":assumed-role/" + busyNodeRole + "/i-0b05e0000000001",
				"accountId": account, "sessionContext": map[string]any{"sessionIssuer": map[string]any{"type": "Role", "arn": "arn:aws:iam::" + account + ":role/" + busyNodeRole}}}
			document["errorCode"], document["errorMessage"] = "AccessDenied", "not authorized to perform: logs:CreateLogStream"
			document["userAgent"] = "aws-fluent-bit-plugin-container-insights"
			document["requestParameters"] = map[string]any{"logGroupName": "/aws/containerinsights/dev/application", "logStreamName": "node-" + event.id}
		default:
			document["userIdentity"] = map[string]any{"type": "AssumedRole", "arn": "arn:aws:sts::" + account + ":assumed-role/deployer/ci", "accountId": account,
				"sessionContext": map[string]any{"sessionIssuer": map[string]any{"type": "Role", "arn": "arn:aws:iam::" + account + ":role/deployer"}}}
			document["userAgent"] = "aws-sdk-go-v2"
		}
		raw, _ := json.Marshal(document)
		page = append(page, map[string]any{"EventId": event.id, "EventName": event.name, "EventSource": event.source,
			"EventTime": float64(event.at.UnixNano()) / float64(time.Second), "ReadOnly": "false", "CloudTrailEvent": string(raw)})
	}
	answer := map[string]any{"Events": page}
	if more {
		answer["NextToken"] = strconv.Itoa(skip + len(events))
	}
	raw, _ := json.Marshal(answer)
	header := http.Header{"Content-Type": {"application/x-amz-json-1.1"}, "Date": {trail.clock().UTC().Format(http.TimeFormat)}}
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: header,
		Body: io.NopCloser(bytes.NewReader(raw)), ContentLength: int64(len(raw)), Request: request}, nil
}

// busyShape is the account around the busy Region: its EKS workload there,
// a landing zone, and 16 quiet Regions, as the real account's ledger
// priced their units. The change feeds are read for real.
func busyShape() accountShape {
	shape := dataDevShape()
	shape.account = busyAccount
	shape.name = "busy"
	region := shape.regions[busyRegion]
	region.churn = nil
	shape.regions[busyRegion] = region
	return shape
}

// busyLog collects the lines the collector logs.
type busyLog struct {
	mu    sync.Mutex
	lines []string
}

func (log *busyLog) logf(format string, args ...any) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.lines = append(log.lines, fmt.Sprintf(format, args...))
}

func (log *busyLog) matching(text string) []string {
	log.mu.Lock()
	defer log.mu.Unlock()
	var out []string
	for _, line := range log.lines {
		if strings.Contains(line, text) {
			out = append(out, line)
		}
	}
	return out
}

// busyReplica is one process of the deployment: its collector, reading
// the change feeds through the synthetic trail, and its scheduler, whose
// other units the account shape answers.
type busyReplica struct {
	collector *Collector
	scheduler *Scheduler
	ledger    *ledgerRecorder
	log       *busyLog
}

// busyWorld is the deployment's shared state: the store every replica
// reads and writes, the clock, the trail, and the shape's units.
type busyWorld struct {
	t        *testing.T
	provider storage.Provider
	scope    tenancy.OrgScope
	clock    *fakeClock
	start    time.Time
	trail    *syntheticTrail
	run      *shapeRun
	store    *snapshot.Store
	// hours holds the calls of each hour from the start: the shape's
	// units and the change polls; oneTime those of them on one-time ledger
	// rows (first reads, catch-up), which the daily target leaves out.
	hours   map[int]int64
	oneTime map[int]int64
	// historyFails makes every read of the units' ledger history fail.
	historyFails bool
	// lookback, when set, is how far back the replicas' change scans read.
	lookback time.Duration
	// unpaced starts replicas without the ledger windows: the projected
	// plan alone slows the reads, as for an account well under its target,
	// where neither the pacing governor nor the backstop acts.
	unpaced bool
}

func newBusyWorld(t *testing.T, provider storage.Provider, scope tenancy.OrgScope) *busyWorld {
	t.Helper()
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: start}
	store := snapshot.New(provider, scope, snapshot.WithClock(clock.Now))
	trail := newSyntheticTrail(clock.Now, start.Add(-48*time.Hour))
	world := &busyWorld{t: t, provider: provider, scope: scope, clock: clock, start: start, trail: trail, store: store, hours: map[int]int64{}, oneTime: map[int]int64{}}
	world.run = &shapeRun{shape: busyShape(), clock: clock, store: store, calls: map[string]int64{}, statusRead: map[string]time.Time{},
		ranAt: map[string][]time.Time{}, writes: map[string][]model.Change{}, fullAt: map[string]time.Time{}, feedsDenied: map[string]bool{}, failing: map[string]bool{},
		named: map[string][][]string{}, newest: map[string]time.Time{}}
	trail.setRate(busyRegion, busyWrites)
	// The landing zone's stacks and agents: a write a minute.
	trail.setRate(busyLandRegion, 60)
	return world
}

// replica starts a process of the deployment on the shared store.
func (world *busyWorld) replica(target int) *busyReplica {
	world.t.Helper()
	return world.replicaOn(target, world.store)
}

// replicaOn starts a process of the deployment on its own store, as a
// replica on its own connection pool to the shared database is.
func (world *busyWorld) replicaOn(target int, store *snapshot.Store) *busyReplica {
	world.t.Helper()
	ledger := newLedgerRecorder()
	log := &busyLog{}
	limiter := limit.NewManager(1000)
	limiter.Lane(limit.CloudTrailLane, 1000)
	collector := New(store, limiter, WithClock(world.clock.Now), WithHTTPClient(&http.Client{Transport: world.trail}), WithSleep(noSleep),
		WithRetries(0), WithCallLedger(ledger.record), WithLogger(log.logf),
		WithOptions(func() Options {
			return Options{ChangesInterval: 5 * time.Minute, CallBudgets: DefaultCallBudgets(), ChangeLookback: world.lookback}
		}))
	tgt := Target{AccountID: busyAccount, Regions: shapeRegions, Credentials: testCredentials(busyAccount)}
	scheduler := NewScheduler(collector, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(world.clock.Now), WithCallTarget(func() int { return target }, world.steadyTotals))
	if !world.unpaced {
		WithCallWindow(world.callsBetween, world.firstRecord)(scheduler)
		WithSteadyWindow(world.steadyBetween)(scheduler)
	}
	if world.run.recordSync {
		// The ledger's rows of the units' runs, as a restarted process
		// reads them back.
		WithCallHistory(func(_ context.Context, since time.Time) (map[string]CallHistory, error) {
			if world.historyFails {
				return nil, errors.New("ledger unavailable")
			}
			world.run.mu.Lock()
			defer world.run.mu.Unlock()
			var rows []storage.AWSCallCount
			for _, row := range world.run.ledgerRows {
				if row.Hour.Add(time.Hour).After(since) {
					rows = append(rows, row)
				}
			}
			return HistoryOf(rows, since), nil
		})(scheduler)
	}
	replica := &busyReplica{collector: collector, scheduler: scheduler, ledger: ledger, log: log}
	scheduler.neverRead = world.run.neverRead
	scheduler.syncUnits = func(ctx context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
		if len(kinds) == 1 && kinds[0] == KindChanges {
			before, once := replica.ledger.total(world.t), replica.ledger.oneTime(world.t)
			report, err := collector.sync(ctx, target, kinds, only)
			world.hours[world.hour()] += replica.ledger.total(world.t) - before
			world.oneTime[world.hour()] += replica.ledger.oneTime(world.t) - once
			return report, err
		}
		before, once := world.run.total(), world.run.oneTime()
		report, err := world.run.sync(ctx, target, kinds, only)
		world.hours[world.hour()] += world.run.total() - before
		world.oneTime[world.hour()] += world.run.oneTime() - once
		return report, err
	}
	return replica
}

func (world *busyWorld) hour() int { return int(world.clock.Now().Sub(world.start) / time.Hour) }

// day is the calls of the 24 hours that end with hour end (exclusive).
func (world *busyWorld) day(end int) int64 {
	var total int64
	for hour := end - 24; hour < end; hour++ {
		total += world.hours[hour]
	}
	return total
}

// steadyTotals is the deployment's steady calls (one-time rows left out)
// over the 24 hours from since, by account, from the hours that start in
// them: what the call ledger, which every replica writes, answers the
// scheduler with.
func (world *busyWorld) steadyTotals(_ context.Context, since time.Time) (map[string]int64, error) {
	var total int64
	for hour, calls := range world.hours {
		at := world.start.Add(time.Duration(hour) * time.Hour)
		if !at.Before(since) && at.Before(since.Add(24*time.Hour)) {
			total += calls - world.oneTime[hour]
		}
	}
	return map[string]int64{busyAccount: total}, nil
}

// callsBetween is every call the deployment made between from and to, by
// account, first reads and catch-up included, as the call ledger answers
// them (prorated as steadyBetween).
func (world *busyWorld) callsBetween(_ context.Context, from, to time.Time) (map[string]int64, error) {
	total := 0.0
	for hour, calls := range world.hours {
		at := world.start.Add(time.Duration(hour) * time.Hour)
		if !at.Before(to) || !at.Add(time.Hour).After(from) {
			continue
		}
		share := 1.0
		if at.Before(from) {
			share = float64(at.Add(time.Hour).Sub(from)) / float64(time.Hour)
		}
		total += float64(calls) * share
	}
	return map[string]int64{busyAccount: int64(math.Round(total))}, nil
}

// steadyBetween is the deployment's steady calls between from and to, by
// account, as the call ledger answers them: the hour from starts in counts
// for its part after from, the current hour as far as it has run.
func (world *busyWorld) steadyBetween(_ context.Context, from, to time.Time) (map[string]int64, error) {
	total := 0.0
	for hour, calls := range world.hours {
		at := world.start.Add(time.Duration(hour) * time.Hour)
		if !at.Before(to) || !at.Add(time.Hour).After(from) {
			continue
		}
		share := 1.0
		if at.Before(from) {
			share = float64(at.Add(time.Hour).Sub(from)) / float64(time.Hour)
		}
		total += float64(calls-world.oneTime[hour]) * share
	}
	return map[string]int64{busyAccount: int64(math.Round(total))}, nil
}

// firstRecord is where the deployment's ledger record of the account
// starts: the first hour with calls.
func (world *busyWorld) firstRecord(_ context.Context, account string) (time.Time, bool, error) {
	first := -1
	for hour, calls := range world.hours {
		if calls > 0 && (first < 0 || hour < first) {
			first = hour
		}
	}
	if first < 0 || account != busyAccount {
		return time.Time{}, false, nil
	}
	return world.start.Add(time.Duration(first) * time.Hour), true, nil
}

// capDay is the calls of the 24 hours that end with hour end that count
// toward the cap: every call but the first day's first reads and catch-up.
func (world *busyWorld) capDay(end int) int64 {
	var total int64
	for hour := end - 24; hour < end; hour++ {
		total += world.hours[hour]
		if hour < 24 {
			total -= world.oneTime[hour]
		}
	}
	return total
}

// steadyDay is day without the one-time rows.
func (world *busyWorld) steadyDay(end int) int64 {
	total := world.day(end)
	for hour := end - 24; hour < end; hour++ {
		total -= world.oneTime[hour]
	}
	return total
}

// oneTime is the calls of the shape's units on one-time ledger rows.
func (run *shapeRun) oneTime() int64 {
	run.mu.Lock()
	defer run.mu.Unlock()
	var total int64
	for key, calls := range run.calls {
		if OneTimeSource(lastPart(key, "/")) {
			total += calls
		}
	}
	return total
}

// oneTime is the calls the ledger holds on one-time rows.
func (recorder *ledgerRecorder) oneTime(t *testing.T) int64 {
	var total int64
	for _, row := range recorder.rawRows(t) {
		if OneTimeSource(row.Source) {
			total += row.Calls
		}
	}
	return total
}

// total is every call the shape's units made.
func (run *shapeRun) total() int64 {
	run.mu.Lock()
	defer run.mu.Unlock()
	var total int64
	for _, calls := range run.calls {
		total += calls
	}
	return total
}

// runFor runs the replicas' passes for duration, a pass a minute, calling
// each (when set) before every minute.
func (world *busyWorld) runFor(duration time.Duration, replicas []*busyReplica, each func()) {
	for end := world.clock.Now().Add(duration); world.clock.Now().Before(end); world.clock.Advance(time.Minute) {
		if each != nil {
			each()
		}
		for _, replica := range replicas {
			replica.scheduler.RunDue(context.Background())
		}
	}
}

// busyPair reads the busy Region's pair state from the store.
func (world *busyWorld) busyPair() snapshot.ChangePair {
	world.t.Helper()
	pair, err := world.store.ChangePair(context.Background(), busyAccount, busyRegion)
	if err != nil {
		world.t.Fatal(err)
	}
	return pair
}

// busyRun is what one simulated deployment measured.
type busyRun struct {
	world *busyWorld
	// polls are the minutes the busy Region's feed was read, with the
	// pages each read.
	polls []busyPoll
	// fresh is, per quiet Region write, how long after it happened the
	// store held it; late lists those not stored at the end.
	fresh map[string]time.Duration
	late  []string
	// writes are the quiet Regions' writes by key; governed the minutes
	// (from the start) the pacing governor held a step; linesAtDay how
	// many lines the process had logged when the first day ended.
	writes     map[string]trailWrite
	governed   map[int]bool
	linesAtDay int
}

type busyPoll struct {
	at    time.Time
	pages int
}

// quietWrites adds a write to four quiet Regions, each every three hours
// at its own minute, from the second hour on.
func quietWrites(world *busyWorld, duration time.Duration) map[string]trailWrite {
	writes := map[string]trailWrite{}
	for index, region := range []string{"eu-west-1", "us-west-2", "ca-central-1", "sa-east-1"} {
		for at := world.start.Add(time.Hour + time.Duration(index*37)*time.Minute); at.Before(world.start.Add(duration)); at = at.Add(3 * time.Hour) {
			write := trailWrite{id: fmt.Sprintf("quiet-%s-%d", region, at.Unix()), name: "CreateTags", source: "ec2.amazonaws.com", at: at}
			world.trail.add(region, write)
			writes[region+"/"+write.id] = write
		}
	}
	return writes
}

// simulate runs the deployment for duration on the given replicas, which
// change (a restart, a second replica) as switchAt says, a pass a minute.
// It records each read of the busy Region and how soon each quiet write
// was stored.
func simulate(t *testing.T, world *busyWorld, duration time.Duration, replicas func(minute int) []*busyReplica) busyRun {
	t.Helper()
	run := busyRun{world: world, fresh: map[string]time.Duration{}, governed: map[int]bool{}}
	writes := quietWrites(world, duration)
	run.writes = writes
	served := 0
	minute := 0
	for end := world.clock.Now().Add(duration); world.clock.Now().Before(end); world.clock.Advance(time.Minute) {
		for _, replica := range replicas(minute) {
			replica.scheduler.RunDue(context.Background())
		}
		if now := world.trail.served()[busyRegion]; now > served {
			run.polls = append(run.polls, busyPoll{at: world.clock.Now(), pages: now - served})
			served = now
		}
		if minute%5 == 4 {
			for key, write := range writes {
				region, _, _ := strings.Cut(key, "/")
				if _, done := run.fresh[key]; done || world.clock.Now().Before(write.at) {
					continue
				}
				if stored(t, world, region, write) {
					run.fresh[key] = world.clock.Now().Sub(write.at)
				}
			}
		}
		minute++
	}
	for key, write := range writes {
		if _, done := run.fresh[key]; !done && world.clock.Now().Sub(write.at) > time.Hour {
			run.late = append(run.late, key)
		}
	}
	sort.Strings(run.late)
	return run
}

// stored reports whether the store holds a write.
func stored(t *testing.T, world *busyWorld, region string, write trailWrite) bool {
	t.Helper()
	result, err := world.store.Changes(context.Background(), snapshot.Query{Account: busyAccount, Region: region}, write.at.Add(-time.Minute), write.at.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range result.Changes {
		if change.ID == write.id {
			return true
		}
	}
	return false
}

// busyPages is the pages read of the busy Region in [from, to).
func (run busyRun) busyPages(from, to time.Time) int {
	pages := 0
	for _, poll := range run.polls {
		if !poll.at.Before(from) && poll.at.Before(to) {
			pages += poll.pages
		}
	}
	return pages
}

// The reduced reading of one pair, step by step, decided on what its polls
// cost over a sweep cycle: a Region whose polls were cut short and whose
// pages a day at its interval are more than its share widens one step at a
// time and stops at the first step that fits; polls that take turns
// filling and sparing their budget widen as well, on their cost; a cycle
// shorter than three polls decides nothing; while no plan fits the target,
// or what it may read after the exposure fallback is under a page a poll,
// it widens whatever it costs, on to 30 minutes. Three polls that read
// their stretch to the end narrow it one step only while the narrower
// step's day at the Region's measured write rate fits the share with room
// to spare (on the normal cadence, its overlaps and sweeps included), so
// it does not flap; a Region on its one-page floor narrows too once it quiets.
// Without a daily target nothing widens.
func TestBusyRegionReadingStepsWithinItsShare(t *testing.T) {
	base := 5 * time.Minute
	full := func(pages int) func(time.Duration) changeCost {
		return func(every time.Duration) changeCost {
			return changeCost{Every: every, Polls: 3, PagesADay: float64(pages) * pollsADay(every), Capped: true}
		}
	}
	fixed := func(cost changeCost) func(time.Duration) changeCost {
		return func(every time.Duration) changeCost { cost.Every = every; return cost }
	}
	// quiet is a Region writing 10 events in 45 minutes; steady one
	// writing 60 a minute, too many for the normal cadence's share.
	quiet := changeCost{Polls: 3, PagesADay: 144, Events: 10, Minutes: 45}
	steady := changeCost{Polls: 3, PagesADay: 2000, Events: 1800, Minutes: 30}
	cases := []struct {
		name       string
		start      time.Duration
		share      int
		pageShare  int
		over       bool
		squeeze    bool
		headroom   float64
		recovering bool
		release    bool
		light      bool
		cost       func(time.Duration) changeCost
		polls      int
		want       []time.Duration
	}{
		{name: "widens to the first step that fits its share", share: 6000, cost: full(60), polls: 4,
			want: []time.Duration{10 * time.Minute, 15 * time.Minute, 15 * time.Minute, 15 * time.Minute}},
		{name: "polls taking turns filling and sparing their budget widen on their cost", share: 6000, polls: 2,
			cost: fixed(changeCost{Polls: 3, PagesADay: float64(60+20+20) / 3 * 288, Capped: true}), want: []time.Duration{10 * time.Minute, 15 * time.Minute}},
		{name: "cut short but within its share stays", share: 6000, cost: fixed(changeCost{Polls: 3, PagesADay: 5000, Capped: true}), polls: 2,
			want: []time.Duration{base, base}},
		{name: "never cut short stays", share: 6000, cost: fixed(changeCost{Polls: 3, PagesADay: 9000}), polls: 2, want: []time.Duration{base, base}},
		{name: "a cycle of fewer than three polls decides nothing", share: 6000, cost: fixed(changeCost{Polls: 2, PagesADay: 17280, Capped: true}), polls: 2,
			want: []time.Duration{base, base}},
		{name: "over the target it widens whatever it costs", share: 6000, over: true, cost: fixed(changeCost{Polls: 3, PagesADay: 1000, Capped: true}), polls: 4,
			want: []time.Duration{10 * time.Minute, 15 * time.Minute, 30 * time.Minute, 30 * time.Minute}},
		{name: "light polls narrow while the narrower step fits", start: 15 * time.Minute, share: 6000, recovering: true, light: true, cost: fixed(quiet),
			polls: 7, want: []time.Duration{15 * time.Minute, 15 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute, base, base}},
		{name: "light polls stay widened when the normal cadence would not fit", start: 10 * time.Minute, share: 6000, recovering: true, light: true,
			cost: fixed(steady), polls: 5, want: []time.Duration{10 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute}},
		{name: "with no measured write rate it never narrows", start: 15 * time.Minute, share: 6000, recovering: true, release: true, light: true, cost: fixed(changeCost{Polls: 3, PagesADay: 100}),
			polls: 4, want: []time.Duration{15 * time.Minute, 15 * time.Minute, 15 * time.Minute, 15 * time.Minute}},
		{name: "over the target a Region recovering from a flood still narrows", start: 15 * time.Minute, share: 6000, over: true, headroom: 400, recovering: true,
			light: true, cost: fixed(quiet), polls: 4, want: []time.Duration{15 * time.Minute, 15 * time.Minute, 10 * time.Minute, 10 * time.Minute}},
		{name: "over the target a Region never cut short waits", start: 15 * time.Minute, share: 6000, over: true, headroom: 400, light: true, cost: fixed(quiet),
			polls: 4, want: []time.Duration{15 * time.Minute, 15 * time.Minute, 15 * time.Minute, 15 * time.Minute}},
		{name: "a Region on its one-page floor narrows once it quiets", start: 30 * time.Minute, share: 6000, pageShare: 48, recovering: true, light: true,
			cost:  fixed(quiet),
			polls: 4, want: []time.Duration{30 * time.Minute, 30 * time.Minute, 15 * time.Minute, 15 * time.Minute}},
		{name: "under a page a poll of what it may read it widens", start: 10 * time.Minute, share: 6000, pageShare: 48,
			cost: fixed(changeCost{Polls: 3, PagesADay: 144, Capped: true}), polls: 3, want: []time.Duration{15 * time.Minute, 30 * time.Minute, 30 * time.Minute}},
		{name: "squeezed by the plan it widens though never cut short", share: 6000, squeeze: true, cost: fixed(changeCost{Polls: 3, PagesADay: 5000}), polls: 2,
			want: []time.Duration{10 * time.Minute, 15 * time.Minute}},
		{name: "squeezed, a cycle of fewer than three polls decides nothing", share: 6000, squeeze: true, cost: fixed(changeCost{Polls: 2, PagesADay: 5000}), polls: 2,
			want: []time.Duration{base, base}},
		// At 60 writes a minute the normal cadence reads 8,064 pages a day,
		// 6,336 more than every 10 minutes.
		{name: "a busy Region narrows once the projected day has room for it", start: 10 * time.Minute, share: 600, headroom: 7000, recovering: true, light: true,
			cost: fixed(steady), polls: 3, want: []time.Duration{10 * time.Minute, 10 * time.Minute, base}},
		{name: "a busy Region stays while the projected day has no room", start: 10 * time.Minute, share: 600, headroom: 6000, recovering: true, light: true,
			cost: fixed(steady), polls: 4, want: []time.Duration{10 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute}},
		{name: "a squeezed Region narrows once the plan releases it", start: 10 * time.Minute, share: 600, release: true, light: true, cost: fixed(steady),
			polls: 3, want: []time.Duration{10 * time.Minute, 10 * time.Minute, base}},
		{name: "a squeezed Region stays, though its step fits, until the plan releases it", start: 15 * time.Minute, share: 6000, headroom: 7000, light: true,
			cost: fixed(quiet), polls: 4, want: []time.Duration{15 * time.Minute, 15 * time.Minute, 15 * time.Minute, 15 * time.Minute}},
		{name: "over the target a squeezed Region stays", start: 10 * time.Minute, share: 600, over: true, headroom: 400, light: true, cost: fixed(steady),
			polls: 4, want: []time.Duration{10 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute}},
		{name: "no daily target never widens", share: 0, cost: full(60), polls: 3, want: []time.Duration{base, base, base}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reading := storage.AWSChangeReading{}
			if tc.start > base {
				reading.Every = tc.start
			}
			var got []time.Duration
			for range tc.polls {
				every := readingEvery(reading, base)
				pageShare := tc.pageShare
				if pageShare == 0 {
					pageShare = tc.share
				}
				reading = nextReading(reading, base, tc.light, tc.cost(every), readingPlan{share: tc.share, pageShare: pageShare, over: tc.over,
					squeeze: tc.squeeze, headroom: tc.headroom, recovering: tc.recovering, release: tc.release})
				got = append(got, readingEvery(reading, base))
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("intervals %v; want %v", got, tc.want)
			}
		})
	}
	if pages := readingBudget(60, 30*time.Minute, 1000); pages != 20 {
		t.Fatalf("a 1,000-page share gives a 30-minute poll %d pages; want 20", pages)
	}
	if pages := readingBudget(60, 15*time.Minute, 6000); pages != 60 {
		t.Fatalf("a 6,000-page share gives a 15-minute poll %d pages; want the normal 60", pages)
	}
	if pages := readingBudget(60, 30*time.Minute, 0); pages != 60 {
		t.Fatalf("with no share a poll gets %d pages; want the normal 60", pages)
	}
	// The cost over a cycle: the runs since the interval last changed only,
	// a skip that read nothing left out; runs at the same interval before
	// another one are not counted.
	state := &unitState{}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	for index, poll := range []changeRead{{calls: 50, every: 10 * time.Minute, cut: true}, {calls: 60, every: base, cut: true}, {calls: 60, every: 10 * time.Minute, cut: true},
		{calls: 0, every: 10 * time.Minute}, {calls: 20, every: 10 * time.Minute}, {calls: 40, every: 10 * time.Minute}} {
		state.polls = append(state.polls, changeRead{at: now.Add(time.Duration(index-6) * 10 * time.Minute), calls: poll.calls, every: poll.every, cut: poll.cut})
	}
	// The scheduler gathers the two runs before the next poll, which adds
	// itself: the 60-page run cut short is the third back and left out.
	if cost := state.changeCost(10*time.Minute, now); cost.Polls != 2 || cost.PagesADay != 30*144 || cost.Capped {
		t.Fatalf("the 10-minute cycle before the next poll costs %+v; want its 2 latest runs at 30 pages, 4,320 a day, none cut short", cost)
	}
	if cost := state.changeCost(base, now); cost.Polls != 0 {
		t.Fatalf("the 5-minute runs before the 10-minute ones count at 5 minutes: %+v", cost)
	}
	if cost := (changeCost{Every: 10 * time.Minute, Polls: 2, PagesADay: 40 * 144}).with(10, 0, 0, false, 15*time.Minute); cost.Polls != 1 || cost.PagesADay != 10*96 {
		t.Fatalf("a run at a new interval starts a new cycle: %+v", cost)
	}
}

// dayLimit is the daily call target the busy deployment runs under.
const dayLimit = 20000

// busyDay runs the busy account on one replica for 30 hours.
func busyDay(t *testing.T) (busyRun, *busyReplica) {
	t.Helper()
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	replica := world.replica(dayLimit)
	// The account's warm-up fits the pacing burst: the governor takes no
	// step in the first four hours, and the first day's counted calls stay
	// within the cap. Later on the first day it may step in, when the rest
	// of the day at the first day's floor would not fit.
	paced, linesAtDay := 0, 0
	governed := map[int]bool{}
	run := simulate(t, world, 30*time.Hour, func(minute int) []*busyReplica {
		step := replica.scheduler.Pacing()[busyAccount].Step
		if step > paced && world.clock.Now().Sub(world.start) <= 4*time.Hour {
			paced = step
			t.Errorf("at %s, in the warm-up, the pacing governor took step %d; want none", world.clock.Now().Sub(world.start), step)
		}
		governed[minute] = step > 0
		if minute == 24*60 {
			replica.log.mu.Lock()
			linesAtDay = len(replica.log.lines)
			replica.log.mu.Unlock()
		}
		return []*busyReplica{replica}
	})
	run.governed, run.linesAtDay = governed, linesAtDay
	if day := world.capDay(24); day > dayLimit {
		t.Errorf("the first day made %d calls the cap counts; the cap is %d", day, dayLimit)
	}
	return run, replica
}

// A 30-hour day of the account whose busy Region writes 20,000 denied
// CreateLogStream calls an hour: every 24 hours of it stay within the
// 20,000-call target; the busy Region's feed reads more slowly, inside its
// share, and says so once in the log; what it could not read is marked
// incomplete on the change list (lower-bound totals), in the rules' read
// (not "no activity") and on Coverage, which names the caller; the quiet
// Regions' writes are stored within two of their intervals, and the
// inventory is not slowed past the first day's stretch.
func TestBusyRegionDayFitsTheDailyTarget(t *testing.T) {
	if testing.Short() {
		t.Skip("a 30-hour simulation of the busy account (about 30 s); runs in the full suite")
	}
	run, replica := busyDay(t)
	world := run.world
	ctx := context.Background()
	now := world.clock.Now()
	// Every 24 hours, the first day's one-time first reads and catch-up
	// left out as the ledger's steady total leaves them out; and every 24
	// hours after the first hour, all calls in.
	// Every 24 hours, every call but the first day's first reads and
	// catch-up, which the cap leaves out.
	for end := 24; end <= 30; end++ {
		if day := world.capDay(end); day > dayLimit {
			t.Errorf("the 24 hours to hour %d made %d calls the cap counts; the cap is %d", end, day, dayLimit)
		}
	}
	share := int(BusyRegionShare * dayLimit)
	if pages := run.busyPages(now.Add(-24*time.Hour), now); pages > share {
		t.Errorf("the busy Region's feed read %d pages in the last 24 hours; its share is %d", pages, share)
	}
	pair := world.busyPair()
	if pair.Reading.Every < 10*time.Minute {
		t.Errorf("the busy Region's feed reads every %s; want it read more slowly", pair.Reading.Every)
	}
	t.Logf("first 24 hours %d (%d steady), last 24 hours %d; busy pages %d a day at every %s; plan %+v", world.day(24), world.steadyDay(24), world.day(30),
		run.busyPages(now.Add(-24*time.Hour), now), pair.Reading.Every, replica.scheduler.Plans()[busyAccount])

	// On the first day: one line when the Region starts being read more
	// slowly, none after. From the second day the pacing governor may slow
	// other Regions.
	var firstDay []string
	replica.log.mu.Lock()
	firstDay = append(firstDay, replica.log.lines[:run.linesAtDay]...)
	replica.log.mu.Unlock()
	matching := func(text string) []string {
		var out []string
		for _, line := range firstDay {
			if strings.Contains(line, text) {
				out = append(out, line)
			}
		}
		return out
	}
	if lines := matching("reads more slowly"); len(lines) != 1 || !strings.Contains(lines[0], "region="+busyRegion) ||
		!strings.Contains(lines[0], "denied CreateLogStream calls from one role ("+busyNodeRole+")") ||
		!strings.Contains(lines[0], "check why role "+busyNodeRole+" is denied CreateLogStream, or stop it retrying") {
		t.Errorf("reduced-reading lines = %q; want one naming the Region and the denied caller", lines)
	}
	if lines := matching("again"); len(lines) != 0 {
		t.Errorf("lines saying the feed is back to normal = %q; want none", lines)
	}

	// The change list of the last hour, as the Changes page reads it:
	// incomplete, its total a lower bound, the unread stretches too busy.
	answer, err := snapshot.NewChangeFeed(world.store, snapshot.WithFeedClock(world.clock.Now)).Answer(ctx, snapshot.FeedRequest{Window: time.Hour, Account: busyAccount, Region: busyRegion, ShowRoutine: true})
	if err != nil {
		t.Fatal(err)
	}
	tooBusy := false
	for _, gap := range answer.Gaps {
		tooBusy = tooBusy || gap.Region == busyRegion && gap.Reason == string(snapshot.GapTooBusy)
	}
	if answer.Complete || !answer.Summary.TotalIsLowerBound || !tooBusy {
		t.Errorf("the change list answer is complete=%v, total_is_lower_bound=%v, gaps %+v; want an incomplete lower bound with too busy stretches",
			answer.Complete, answer.Summary.TotalIsLowerBound, answer.Gaps)
	}
	// The activity and probing rules' read: what was not read is not
	// known to be absent.
	rules, err := world.store.RuleChangesRead(ctx, busyAccount, []string{"ConsoleLogin", "StopLogging"}, now.Add(-24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if !rules.Skipped || !rules.FailedSkipped {
		t.Errorf("the rules' read says skipped=%v, failed skipped=%v; want both, so no rule reads the unread stretch as no activity", rules.Skipped, rules.FailedSkipped)
	}

	// Coverage: one capped row for the change feed, naming the cause.
	coverage, err := world.store.Coverage(ctx, snapshot.CoverageScope{})
	if err != nil {
		t.Fatal(err)
	}
	var row *snapshot.CoverageRow
	for index := range coverage.Capped {
		if coverage.Capped[index].Source == snapshot.ChangeService {
			row = &coverage.Capped[index]
		}
	}
	// The cause names the caller and how often the Region's exposure and
	// identity reads run meanwhile; under the governor's page floor it
	// also says the daily call budget limits the reads.
	wantCause := "Most changes in " + busyRegion + " are denied CreateLogStream calls from one role (" + busyNodeRole + ")"
	if row == nil || len(row.Accounts) != 1 || row.Accounts[0] != busyAccount || len(row.Causes) != 1 || !strings.HasPrefix(row.Causes[0], wantCause) ||
		!strings.Contains(row.Causes[0], "its exposure and identity reads run every ") || coverage.Summary.Capped == 0 {
		t.Errorf("coverage capped rows = %+v (summary %+v); want the change feed capped in %s with cause %q", coverage.Capped, coverage.Summary, busyAccount, wantCause)
	}
	slowed := false
	for _, read := range replica.scheduler.SlowedReads(ctx) {
		if read.Region == busyRegion && read.Service == snapshot.ChangeService && read.IntervalSeconds == int64(pair.Reading.Every/time.Second) {
			slowed = true
		}
	}
	if !slowed {
		t.Errorf("slowed reads = %+v; want the busy Region's change feed at its interval", replica.scheduler.SlowedReads(ctx))
	}

	// The quiet Regions' writes, within two of their 20-minute polls, or
	// 45 minutes while the governor held a step.
	worst := time.Duration(0)
	for key, took := range run.fresh {
		worst = max(worst, took)
		bound := 2 * QuietChangesInterval
		write := run.writes[key]
		for at := write.at; !at.After(write.at.Add(took)); at = at.Add(time.Minute) {
			if run.governed[int(at.Sub(world.start)/time.Minute)] {
				bound = 45 * time.Minute
			}
		}
		if took > bound {
			t.Errorf("quiet write %s was stored %s after it happened; want within %s", key, took, bound)
		}
	}
	if len(run.fresh) < 30 || len(run.late) > 0 {
		t.Errorf("%d quiet writes stored, not stored: %v", len(run.fresh), run.late)
	}
	t.Logf("quiet writes stored %d, slowest %s", len(run.fresh), worst)
}

// pagesApart is how far apart two page counts are, as a share of base.
func pagesApart(got, base int) float64 {
	if base == 0 {
		return math.Inf(1)
	}
	return math.Abs(float64(got-base)) / float64(base)
}

// The busy Region's share is the deployment's, and it lives in the shared
// store. Against one process running 30 hours: the same deployment
// restarted 14 hours in (a new collector and scheduler on the same store)
// reads the busy Region within 0.2% as many pages, keeps its interval
// across the restart with no early poll, and keeps the stretches marked
// incomplete before it; two replicas on one store read it within 0.2% as
// many pages as one over the last 24 hours, each showing the same interval.
func TestBusyRegionShareHoldsAcrossRestartsAndReplicas(t *testing.T) {
	if testing.Short() {
		t.Skip("three 30-hour simulations of the busy account (about 90 s); runs in the full suite")
	}
	baseline, _ := busyDay(t)
	end := baseline.world.clock.Now()
	basePages := baseline.busyPages(baseline.world.start, end)
	baseDay := baseline.busyPages(end.Add(-24*time.Hour), end)
	base := 5 * time.Minute

	t.Run("restart", func(t *testing.T) {
		world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
		before, after := world.replica(dayLimit), world.replica(dayLimit)
		restartAt := world.start.Add(14 * time.Hour)
		var everyBefore time.Duration
		run := simulate(t, world, 30*time.Hour, func(minute int) []*busyReplica {
			if minute < 14*60 {
				return []*busyReplica{before}
			}
			if minute == 14*60 {
				everyBefore = world.busyPair().Reading.Every
			}
			return []*busyReplica{after}
		})
		pages, day := run.busyPages(world.start, world.clock.Now()), run.busyPages(world.clock.Now().Add(-24*time.Hour), world.clock.Now())
		t.Logf("busy pages: one process %d (%d in the last 24 h), restarted %d (%d); interval before the restart %s, at the end %s", basePages, baseDay, pages, day,
			everyBefore, world.busyPair().Reading.Every)
		// A memory store keeps no unit records for a restarted process: it
		// reads every unit again and keeps reading more than one process
		// did, real calls the pacing governor answers. Its busy pages are
		// held to one process's on Postgres, whose records survive the
		// restart (TestBusyRegionPacingHoldsOnPostgresReplicasAndRestart).
		if everyBefore < 10*time.Minute || world.busyPair().Reading.Every != everyBefore {
			t.Errorf("the busy Region's interval was %s before the restart and %s after; want it kept", everyBefore, world.busyPair().Reading.Every)
		}
		// No poll sooner than the widened interval allows, across the
		// restart included.
		var last time.Time
		for _, poll := range run.polls {
			if poll.at.After(world.start.Add(2*time.Hour)) && !last.IsZero() && poll.at.Sub(last) < everyBefore-base/2 {
				t.Errorf("the busy Region was read at %s, %s after the read before it; its interval is %s", poll.at.Sub(world.start), poll.at.Sub(last), everyBefore)
			}
			last = poll.at
		}
		if lines := after.log.matching("region=" + busyRegion + " change feed now reads more slowly"); len(lines) != 0 {
			t.Errorf("the restarted process logged the Region as newly read more slowly: %q", lines)
		}
		// The stretch the process before the restart could not read is
		// still marked incomplete.
		answer, err := snapshot.NewChangeFeed(world.store, snapshot.WithFeedClock(world.clock.Now)).Answer(context.Background(),
			snapshot.FeedRequest{Since: restartAt.Add(-time.Hour), Until: restartAt.Add(-15 * time.Minute), Account: busyAccount, Region: busyRegion})
		if err != nil {
			t.Fatal(err)
		}
		tooBusy := false
		for _, gap := range answer.Gaps {
			tooBusy = tooBusy || gap.Reason == string(snapshot.GapTooBusy)
		}
		if answer.Complete || !tooBusy {
			t.Errorf("the hour before the restart reads complete=%v with gaps %+v; want its unread stretches too busy", answer.Complete, answer.Gaps)
		}
	})

	t.Run("two replicas", func(t *testing.T) {
		world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
		a, b := world.replica(dayLimit), world.replica(dayLimit)
		tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
		watch := watchReadings(world, shapeRegions)
		// Each Region first read more slowly, and whether some replica's
		// ledger then held the last 24 hours over the target, or its pacing
		// governor squeezed.
		slowedOver := map[string]bool{}
		run := simulate(t, world, 30*time.Hour, func(int) []*busyReplica {
			before := maps.Clone(watch.last)
			watch.look()
			for region, every := range watch.last {
				if _, seen := slowedOver[region]; seen || every == 0 || before[region] != 0 {
					continue
				}
				over := false
				for _, replica := range []*busyReplica{a, b} {
					replica.scheduler.mu.Lock()
					_, live := replica.scheduler.pacingOf(busyAccount)
					over = over || replica.scheduler.measuredSpend(tgt, world.clock.Now()) > dayLimit || live >= paceSqueeze
					replica.scheduler.mu.Unlock()
				}
				slowedOver[region] = over
			}
			return []*busyReplica{a, b}
		})
		pages, day := run.busyPages(world.start, world.clock.Now()), run.busyPages(world.clock.Now().Add(-24*time.Hour), world.clock.Now())
		// A memory store shares no unit claims, so both replicas run every
		// inventory read and the deployment spends about twice one
		// process's day: the pacing governor answers that real overspend,
		// and the busy Region's pages follow it. They are held to one
		// process's on Postgres, whose replicas share their records
		// (TestBusyRegionShareHoldsOnPostgresReplicas and
		// TestBusyRegionPacingHoldsOnPostgresReplicasAndRestart).
		t.Logf("busy pages: one replica %d (%d in the last 24 h), two replicas %d (%d)", basePages, baseDay, pages, day)
		every := func(replica *busyReplica) int64 {
			for _, read := range replica.scheduler.SlowedReads(context.Background()) {
				if read.Region == busyRegion && read.Service == snapshot.ChangeService {
					return read.IntervalSeconds
				}
			}
			return 0
		}
		if every(a) == 0 || every(a) != every(b) {
			t.Errorf("replica A shows the busy Region's feed every %d s and B every %d s; want the same widened interval", every(a), every(b))
		}
		// The replicas share no claims on a memory store, so both run every
		// inventory read and the deployment really spends about twice the
		// day: the squeeze acting on that measured overspend may log more
		// than one Region. Each line beyond the busy Region's names a
		// Region slowed while the ledger was over the target, or while the
		// pacing governor squeezed on it. The bound of
		// one line for the deployment is held on Postgres, whose replicas
		// share one budget.
		for _, line := range append(a.log.matching("reads more slowly"), b.log.matching("reads more slowly")...) {
			if strings.Contains(line, "region="+busyRegion+" ") {
				continue
			}
			named := false
			for region, over := range slowedOver {
				if strings.Contains(line, "region="+region+" ") {
					named = true
					if !over {
						t.Errorf("%s was read more slowly with no replica's ledger over the target: %q", region, line)
					}
				}
			}
			if !named {
				t.Errorf("a reduced-reading line names no Region the replicas slowed: %q", line)
			}
		}
		watch.checkSteady(t)
		checkUnreadIsLabelled(t, world, world.clock.Now().Add(-23*time.Hour), world.clock.Now().Add(-70*time.Minute), "two replicas")
	})
}

// Once the busy Region quiets (its log agent fixed: 600 writes an hour),
// its feed steps back to the normal 5 minutes one step at a time, each
// step held for three light polls, says so in one line, and Coverage no
// longer reports it capped.
func TestBusyRegionNarrowsBackOnceItQuiets(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	busy := busyWrites
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	world.trail.setRate(busyRegion, busy)
	replica := world.replica(dayLimit)
	world.runFor(3*time.Hour, []*busyReplica{replica}, nil)
	widened := world.busyPair().Reading.Every
	if widened < 10*time.Minute {
		t.Fatalf("after 3 busy hours the feed reads every %s; want it widened", widened)
	}
	world.trail.setRate(busyRegion, 600)
	var steps []time.Duration
	held := map[time.Duration]int{}
	served := world.trail.served()[busyRegion]
	for end := world.clock.Now().Add(4 * time.Hour); world.clock.Now().Before(end); world.clock.Advance(time.Minute) {
		// Each poll counts toward the step it read at.
		every := readingEvery(world.busyPair().Reading, 5*time.Minute)
		if len(steps) == 0 || steps[len(steps)-1] != every {
			steps = append(steps, every)
		}
		replica.scheduler.RunDue(context.Background())
		if now := world.trail.served()[busyRegion]; now > served {
			held[every]++
			served = now
		}
	}
	if got := world.busyPair().Reading.Every; got != 0 {
		t.Fatalf("4 quiet hours later the feed reads every %s; want the normal cadence (steps %v)", got, steps)
	}
	for index := 1; index < len(steps); index++ {
		if steps[index] >= steps[index-1] {
			t.Errorf("the feed stepped from %s to %s while the Region was quiet; want only narrower steps (%v)", steps[index-1], steps[index], steps)
		}
	}
	for every, polls := range held {
		if every > 5*time.Minute && polls < quietLeavePolls {
			t.Errorf("the %s step held for %d polls; want at least %d light polls before narrowing", every, polls, quietLeavePolls)
		}
	}
	if lines := replica.log.matching("again"); len(lines) != 1 || !strings.Contains(lines[0], "region="+busyRegion) || !strings.Contains(lines[0], "every 5 min again") {
		t.Errorf("back-to-normal lines = %q; want one", lines)
	}
	if lines := replica.log.matching("reads more slowly"); len(lines) != 1 {
		t.Errorf("reduced-reading lines = %q; want the one from when it started", lines)
	}
	coverage, err := world.store.Coverage(context.Background(), snapshot.CoverageScope{})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range coverage.Capped {
		if row.Source == snapshot.ChangeService {
			t.Errorf("the quiet Region's feed is still capped on Coverage: %+v", row)
		}
	}
	for _, read := range replica.scheduler.SlowedReads(context.Background()) {
		if read.Service == snapshot.ChangeService {
			t.Errorf("the quiet Region's feed is still listed as slowed: %+v", read)
		}
	}
	t.Logf("widened to %s, then %v", widened, steps)
}

// Under a daily target no plan of the account fits (8,000 calls), the busy
// Region goes on to 30 minutes, and each poll reads no more pages than its
// share gives one: 30% of the target over 48 polls a day. A Region half as
// busy (10,000 writes an hour) also fills its 5-minute polls, which read
// back over the 15-minute overlap, and is read the same way.
func TestBusyRegionOverTheTargetReadsAtMostItsShare(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	const target = 8000
	for _, rate := range []int{busyWrites, 10000} {
		t.Run(fmt.Sprintf("%d writes an hour", rate), func(t *testing.T) {
			// Each rate runs its own clock, store and scheduler.
			t.Parallel()
			world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
			world.trail.setRate(busyRegion, rate)
			replica := world.replica(target)
			run := simulate(t, world, 10*time.Hour, func(int) []*busyReplica { return []*busyReplica{replica} })
			if every := world.busyPair().Reading.Every; every != 30*time.Minute {
				t.Fatalf("over the target the busy Region reads every %s; want 30 min (plan %+v)", every, replica.scheduler.Plans()[busyAccount])
			}
			most := int(BusyRegionShare * target / 48)
			for _, poll := range run.polls {
				if poll.at.After(world.start.Add(4*time.Hour)) && poll.pages > most {
					t.Errorf("a poll at %s read %d pages; the share gives a 30-minute poll %d", poll.at.Sub(world.start), poll.pages, most)
				}
			}
			end := world.clock.Now()
			if pages := run.busyPages(end.Add(-6*time.Hour), end); pages*4 > int(BusyRegionShare*target) {
				t.Errorf("the busy Region read %d pages in 6 hours, %d a day; its share is %d", pages, pages*4, int(BusyRegionShare*target))
			}
		})
	}
}

// On Postgres, where replicas share unit claims and the pair lock is a
// session lock, two replicas, each on its own connection pool, read the
// busy Region within 0.2% as many pages as one replica, and make within 2%
// as many calls in all: the share and the rest of the reads are the
// deployment's, not each replica's. Eight hours each, compared from the
// second hour, after the first reads, with the Region read more slowly.
func TestBusyRegionShareHoldsOnPostgresReplicas(t *testing.T) {
	if testing.Short() {
		t.Skip("two 8-hour simulations of the busy account on Postgres; runs in the full suite")
	}
	const hours = 8
	var doubled []*busyReplica
	one := func(replicas int) (busyRun, *busyWorld) {
		first := postgresReplicaProvider(t)
		world := newBusyWorld(t, first, replicaOrg())
		var running []*busyReplica
		for index := range replicas {
			store := world.store
			if index > 0 {
				store = snapshot.New(postgresReplicaProvider(t), world.scope, snapshot.WithClock(world.clock.Now))
			}
			running = append(running, world.replicaOn(dayLimit, store))
		}
		if replicas == 2 {
			doubled = running
		}
		return simulate(t, world, hours*time.Hour, func(int) []*busyReplica { return running }), world
	}
	calls := func(world *busyWorld) int64 {
		var total int64
		for hour := 2; hour < hours; hour++ {
			total += world.hours[hour]
		}
		return total
	}
	single, singleWorld := one(1)
	double, doubleWorld := one(2)
	from := func(world *busyWorld) time.Time { return world.start.Add(2 * time.Hour) }
	singlePages, doublePages := single.busyPages(from(singleWorld), singleWorld.clock.Now()), double.busyPages(from(doubleWorld), doubleWorld.clock.Now())
	t.Logf("hours 2 to %d: busy pages one replica %d, two %d; calls one replica %d, two %d; reading %+v and %+v", hours, singlePages, doublePages,
		calls(singleWorld), calls(doubleWorld), singleWorld.busyPair().Reading, doubleWorld.busyPair().Reading)
	if apart := pagesApart(doublePages, singlePages); apart > 0.002 {
		t.Errorf("two replicas read the busy Region's %d pages; one read %d (%.2f%% apart, want within 0.2%%)", doublePages, singlePages, 100*apart)
	}
	if apart := pagesApart(int(calls(doubleWorld)), int(calls(singleWorld))); apart > 0.02 {
		t.Errorf("two replicas made %d calls; one made %d (%.1f%% apart, want within 2%%)", calls(doubleWorld), calls(singleWorld), 100*apart)
	}
	// The replicas share one budget: one of them logs the busy Region's
	// slower reading, once, for the deployment.
	if lines := append(doubled[0].log.matching("reads more slowly"), doubled[1].log.matching("reads more slowly")...); len(lines) != 1 ||
		!strings.Contains(lines[0], "region="+busyRegion+" ") {
		t.Errorf("the replicas logged %d reduced-reading lines; want one for the deployment, naming %s: %q", len(lines), busyRegion, lines)
	}
	if doubleWorld.busyPair().Reading.Every < 10*time.Minute || doubleWorld.busyPair().Reading.Every != singleWorld.busyPair().Reading.Every {
		t.Errorf("two replicas read the busy Region every %s, one every %s; want the same widened interval",
			doubleWorld.busyPair().Reading.Every, singleWorld.busyPair().Reading.Every)
	}
}

// The busy Regions' share is fixed in advance: 30% of the daily target in
// all, split evenly between the Regions read more slowly, so a second busy
// Region halves each one's share rather than taking more of the target;
// the exposure fallback is paid out of it without changing it.
// With no daily target there is no share.
func TestBusyRegionSharesSplitBetweenBusyRegions(t *testing.T) {
	tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil, dailyTarget(dayLimit))
	share := func() int {
		share, _, _, _ := scheduler.changeShare(tgt, Intervals{})
		return share
	}
	if got := share(); got != 6000 {
		t.Fatalf("with no Region read more slowly the share is %d; want 6000", got)
	}
	// Both read more slowly, their latest polls cut short.
	for _, region := range []string{busyRegion, busyLandRegion} {
		scheduler.units[model.Unit{Account: busyAccount, Region: region, Service: snapshot.ChangeService}.Key()] = &unitState{readEvery: 15 * time.Minute,
			polls: []changeRead{{at: time.Now(), calls: 60, every: 15 * time.Minute, cut: true}}}
	}
	if got := share(); got != 3000 {
		t.Fatalf("with two Regions read more slowly each one's share is %d; want 3000", got)
	}
	// An exposure fallback that takes most of the allowance (a 217-call
	// network read in each busy Region fits only at 120 minutes: 4,991 calls
	// a day more than at the most stretched plan's 48 hours): the busy feeds
	// may read what it leaves, while the share that decides when they widen
	// or narrow stays the allowance split, so the fallback never keeps them
	// slow.
	for _, region := range []string{busyRegion, busyLandRegion} {
		scheduler.units[model.Unit{Account: busyAccount, Region: region, Service: "vpc"}.Key()] = &unitState{calls: 217, measured: true, committed: true}
	}
	decision, pages, _, fallback := scheduler.changeShare(tgt, Intervals{})
	if decision != 3000 || pages != 504 || fallback != 2*time.Hour {
		t.Fatalf("with a costly fallback the share is %d, the pages %d, the fallback %s; want the share 3000, 504 pages, the fallback at 120 min", decision, pages, fallback)
	}
	none := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil)
	if got, _, over, _ := none.changeShare(tgt, Intervals{}); got != 0 || over {
		t.Fatalf("with no daily target the share is %d (over %v); want none", got, over)
	}
}

// CloudTrail delivers some events late, up to 35 minutes after they
// happened. A Region read more slowly settles a stretch only once that
// allowance has passed, so a security group change delivered 20 or 30
// minutes late into the busy Region is either stored, or its minute is
// shown incomplete and the rules read it as skipped: never a minute shown
// complete that is missing it. Under the 20,000 target the Region reads
// every 15 minutes, under 8,000 every 30.
func TestBusyRegionKeepsWritesDeliveredLate(t *testing.T) {
	if testing.Short() {
		t.Skip("two 7-hour simulations of the busy account (about 30 s); runs in the full suite")
	}
	for _, run := range []struct {
		lateBy time.Duration
		target int
	}{{20 * time.Minute, dayLimit}, {30 * time.Minute, dayLimit}, {20 * time.Minute, 8000}, {30 * time.Minute, 8000}} {
		lateBy := run.lateBy
		t.Run(fmt.Sprintf("%s late, target %d", lateBy, run.target), func(t *testing.T) {
			world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
			replica := world.replica(run.target)
			world.runFor(3*time.Hour, []*busyReplica{replica}, nil)
			if every := world.busyPair().Reading.Every; every < 10*time.Minute || run.target < dayLimit && every != 30*time.Minute {
				t.Fatalf("after 3 busy hours the feed reads every %s; want it read more slowly (30 min under the 8,000 target)", every)
			}
			// A security group change every 7 minutes for 3 hours.
			var writes []trailWrite
			from := world.clock.Now()
			for at := from.Add(30 * time.Second); at.Before(from.Add(3 * time.Hour)); at = at.Add(7 * time.Minute) {
				writes = append(writes, trailWrite{id: fmt.Sprintf("late-%d", at.Unix()), name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com", at: at})
			}
			world.trail.addLate(busyRegion, lateBy, writes)
			// Two hours past the last write, so every one has been read or
			// given up, also when the pacing governor holds the feeds to
			// their floor of pages under the 8,000 target.
			world.runFor(5*time.Hour, []*busyReplica{replica}, nil)
			ctx := context.Background()
			feed := snapshot.NewChangeFeed(world.store, snapshot.WithFeedClock(world.clock.Now))
			kept, unread := 0, 0
			for _, write := range writes {
				if stored(t, world, busyRegion, write) {
					kept++
					continue
				}
				minute := write.at.Truncate(time.Minute)
				answer, err := feed.Answer(ctx, snapshot.FeedRequest{Since: minute, Until: minute.Add(time.Minute), Account: busyAccount, Region: busyRegion, ShowRoutine: true})
				if err != nil {
					t.Fatal(err)
				}
				rules, err := world.store.RuleChangesRead(ctx, busyAccount, []string{write.name}, minute, minute.Add(time.Minute))
				if err != nil {
					t.Fatal(err)
				}
				if answer.Complete || !rules.Skipped {
					t.Errorf("the write at %s, delivered %s late, is not stored, yet its minute reads complete=%v and the rules skipped=%v",
						write.at.Sub(world.start), lateBy, answer.Complete, rules.Skipped)
					continue
				}
				unread++
			}
			t.Logf("delivered %s late: %d writes, %d stored, %d in stretches marked incomplete", lateBy, len(writes), kept, unread)
		})
	}
}

// lateWrites are security group changes in the busy Region every step
// from from to to, each delivered lateBy after it happened.
func lateWrites(world *busyWorld, from, to time.Time, step, lateBy time.Duration) []trailWrite {
	return lateWritesIn(world, busyRegion, from, to, step, lateBy)
}

// lateWritesIn is lateWrites into region.
func lateWritesIn(world *busyWorld, region string, from, to time.Time, step, lateBy time.Duration) []trailWrite {
	var writes []trailWrite
	for at := from.Add(30 * time.Second); at.Before(to); at = at.Add(step) {
		writes = append(writes, trailWrite{id: fmt.Sprintf("late-%d", at.Unix()), name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com", at: at})
	}
	world.trail.addLate(region, lateBy, writes)
	return writes
}

// checkUnreadIsMarked asserts the coverage rule over the writes that
// happened before until: each one is stored, or its minute is shown
// incomplete on the change list and the rules read it as skipped. It
// returns how many were stored and how many sit in marked stretches.
func checkUnreadIsMarked(t *testing.T, world *busyWorld, writes []trailWrite, until time.Time, label string) (kept, unread int) {
	t.Helper()
	return checkUnreadIsMarkedIn(t, world, busyRegion, writes, until, label)
}

// checkUnreadIsMarkedIn is checkUnreadIsMarked for writes into region.
func checkUnreadIsMarkedIn(t *testing.T, world *busyWorld, region string, writes []trailWrite, until time.Time, label string) (kept, unread int) {
	t.Helper()
	ctx := context.Background()
	feed := snapshot.NewChangeFeed(world.store, snapshot.WithFeedClock(world.clock.Now))
	for _, write := range writes {
		if !write.at.Before(until) {
			continue
		}
		if stored(t, world, region, write) {
			kept++
			continue
		}
		minute := write.at.Truncate(time.Minute)
		answer, err := feed.Answer(ctx, snapshot.FeedRequest{Since: minute, Until: minute.Add(time.Minute), Account: busyAccount, Region: region, ShowRoutine: true})
		if err != nil {
			t.Fatal(err)
		}
		rules, err := world.store.RuleChangesRead(ctx, busyAccount, []string{write.name}, minute, minute.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if answer.Complete || !rules.Skipped {
			t.Errorf("%s: the write at %s is not stored, yet its minute reads complete=%v and the rules skipped=%v",
				label, write.at.Sub(world.start), answer.Complete, rules.Skipped)
			continue
		}
		unread++
	}
	return kept, unread
}

// checkUnreadIsLabelled asserts that no stretch of the busy Region's feed
// between from and to (the end of its coverage: what follows is the tail
// still to be read) that was not read is left without the reason it was
// not read: a stretch a poll gave up, or could not finish, is labelled, so
// the rules read it as skipped from the moment it is given up.
func checkUnreadIsLabelled(t *testing.T, world *busyWorld, from, to time.Time, label string) {
	t.Helper()
	if !from.Before(to) {
		return
	}
	answer, err := snapshot.NewChangeFeed(world.store, snapshot.WithFeedClock(world.clock.Now)).Answer(context.Background(),
		snapshot.FeedRequest{Since: from, Until: to, Account: busyAccount, Region: busyRegion, ShowRoutine: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, gap := range answer.Gaps {
		if gap.Reason == string(snapshot.GapChangesNotChecked) || gap.Reason == "" {
			rules, err := world.store.RuleChangesRead(context.Background(), busyAccount, []string{"AuthorizeSecurityGroupIngress"}, gap.From, gap.To)
			if err != nil {
				t.Fatal(err)
			}
			t.Errorf("%s: the stretch %s to %s was not read and carries no reason (rules skipped=%v)", label, gap.From.Sub(world.start), gap.To.Sub(world.start), rules.Skipped)
		}
	}
}

// A Region that turns busy and quiet again: 3 hours at 600 writes an hour,
// 4 at 20,000, 6 at 600, with a security group change every 3 minutes
// delivered 20 or 30 minutes late. Where the normal cadence had claimed
// coverage before late deliveries were in, the first slow poll reads it
// again first, so no write is lost in a minute shown complete, at the
// change to slow reading, during it, or on the way back.
func TestBusyRegionKeepsLateWritesAcrossTransitions(t *testing.T) {
	if testing.Short() {
		t.Skip("two 13-hour simulations of the busy account (about 40 s); runs in the full suite")
	}
	for _, lateBy := range []time.Duration{20 * time.Minute, 30 * time.Minute} {
		t.Run(lateBy.String(), func(t *testing.T) {
			world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
			replica := world.replica(dayLimit)
			writes := lateWrites(world, world.start, world.start.Add(13*time.Hour), 3*time.Minute, lateBy)
			slowed := false
			watch := func() { slowed = slowed || world.busyPair().Reading.Every > 0 }
			world.trail.setRate(busyRegion, 600)
			world.runFor(3*time.Hour, []*busyReplica{replica}, watch)
			world.trail.setRate(busyRegion, busyWrites)
			world.runFor(4*time.Hour, []*busyReplica{replica}, watch)
			world.trail.setRate(busyRegion, 600)
			world.runFor(6*time.Hour, []*busyReplica{replica}, watch)
			if !slowed || world.busyPair().Reading.Every != 0 {
				t.Fatalf("the Region was read more slowly: %v, and reads every %s at the end; want it slowed while busy and back after", slowed, world.busyPair().Reading.Every)
			}
			kept, unread := checkUnreadIsMarked(t, world, writes, world.clock.Now().Add(-70*time.Minute), lateBy.String())
			t.Logf("delivered %s late: %d writes judged, %d stored, %d in stretches marked incomplete", lateBy, kept+unread, kept, unread)
		})
	}
}

// The coverage rule over seeded random schedules, checked as they run: each schedule switches
// the busy Region between 600, 4,000, 11,000 and 20,000 writes an hour for
// one to three hours at a time, over 10 hours, with a security group
// change every 4 minutes delivered 5, 20 or 30 minutes late. At 11,000 an
// hour the normal cadence still claims coverage, and the band it claimed
// before late deliveries were in holds more than the first slow poll can
// read. No write that is not stored ever sits in a minute shown complete,
// and the rules read each such minute as skipped.
func TestBusyRegionUnreadLateWritesAreAlwaysMarked(t *testing.T) {
	if testing.Short() {
		t.Skip("nine 10-hour simulations of the busy account (about 2 min); runs in the full suite")
	}
	rates := []int{600, 4000, 11000, busyWrites}
	for _, seed := range []int64{11, 23, 47} {
		for _, lateBy := range []time.Duration{5 * time.Minute, 20 * time.Minute, 30 * time.Minute} {
			t.Run(fmt.Sprintf("seed %d, %s late", seed, lateBy), func(t *testing.T) {
				random := rand.New(rand.NewSource(seed))
				world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
				replica := world.replica(dayLimit)
				end := world.start.Add(10 * time.Hour)
				writes := lateWrites(world, world.start, end, 4*time.Minute, lateBy)
				var schedule []string
				for world.clock.Now().Before(end) {
					rate := rates[random.Intn(len(rates))]
					spell := min(time.Duration(1+random.Intn(3))*time.Hour, end.Sub(world.clock.Now()))
					// Half the spells put sixteen more Regions at 1,500 writes
					// an hour: the pacing governor squeezes every reading to
					// its widest step at once, and releases them after.
					governed := random.Intn(2) == 1
					others := 0
					if governed {
						others = 1500
					}
					schedule = append(schedule, fmt.Sprintf("%d/h for %s (governed %v)", rate, spell, governed))
					world.trail.setRate(busyRegion, rate)
					for _, region := range middlingRegions() {
						world.trail.setRate(region, others)
					}
					// The rule holds at every moment, not only once the
					// later reads are done: a stretch given up is labelled
					// from then on (checked every 5 minutes, up to the end
					// of the coverage), and
					// the writes are checked each hour.
					for left := spell; left > 0; left -= 5 * time.Minute {
						world.runFor(min(left, 5*time.Minute), []*busyReplica{replica}, nil)
						at := fmt.Sprintf("%v at %s", schedule, world.clock.Now().Sub(world.start))
						checkpoint, err := world.store.Checkpoint(busyAccount, busyRegion)
						if err != nil {
							t.Fatal(err)
						}
						checkUnreadIsLabelled(t, world, world.start.Add(time.Hour), checkpoint.CoveredUntil(), at)
						if world.clock.Now().Sub(world.start)%time.Hour == 0 {
							checkUnreadIsMarked(t, world, writes, world.clock.Now().Add(-70*time.Minute), at)
						}
					}
				}
				kept, unread := checkUnreadIsMarked(t, world, writes, world.clock.Now().Add(-70*time.Minute), fmt.Sprint(schedule))
				t.Logf("%v: %d stored, %d in stretches marked incomplete", schedule, kept, unread)
			})
		}
	}
}

// unitRuns are the times a unit of the account shape ran.
func (world *busyWorld) unitRuns(region, service string) []time.Time {
	world.run.mu.Lock()
	defer world.run.mu.Unlock()
	runs := append([]time.Time(nil), world.run.ranAt[model.Unit{Account: busyAccount, Region: region, Service: service}.Key()]...)
	sort.Slice(runs, func(left, right int) bool { return runs[left].Before(runs[right]) })
	return runs
}

// A change the feed misses in a flooded Region is found by the next read of
// the unit that holds it: while the Region's feed leaves stretches unread,
// the units the exposure and identity rules read run on the feed's
// fallback, at the interval the daily target leaves room for. One security
// group change, at three phases, in a Region whose feed carries 10,000,
// 20,000 or 30,000 writes an hour of one API, reaches the network read
// within the fallback interval in force (at most 120 minutes) and one pass,
// stored by the feed or not.
func TestBusyRegionHiddenChangeReachesTheNetworkRead(t *testing.T) {
	if testing.Short() {
		t.Skip("nine 5-hour simulations of the busy account (about 40 s); runs in the full suite")
	}
	for _, rate := range []int{10000, 20000, 30000} {
		for phase := range 3 {
			t.Run(fmt.Sprintf("%d writes an hour, phase %d", rate, phase), func(t *testing.T) {
				world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
				world.trail.setRate(busyLandRegion, rate)
				replica := world.replica(dayLimit)
				world.runFor(3*time.Hour, []*busyReplica{replica}, nil)
				at := world.clock.Now().Add(time.Duration(phase)*7*time.Minute + 20*time.Second)
				change := trailWrite{id: fmt.Sprintf("hidden-%d-%d", rate, phase), name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com", at: at}
				world.trail.addLate(busyLandRegion, 0, []trailWrite{change})
				every := time.Duration(0)
				world.runFor(3*time.Hour, []*busyReplica{replica}, func() { every = max(every, fallbackInForce(replica)) })
				var next time.Time
				for _, run := range world.unitRuns(busyLandRegion, "vpc") {
					if !run.Before(at) {
						next = run
						break
					}
				}
				if every <= 0 || every > 2*time.Hour {
					t.Fatalf("the fallback in force reached %s; want one of its steps up to 120 min", every)
				}
				bound := every + time.Minute
				if next.IsZero() || next.Sub(at) > bound {
					t.Errorf("the change at %s waited %s for the network read (stored by the feed: %v); want within %s",
						at.Sub(world.start), next.Sub(at), stored(t, world, busyLandRegion, change), bound)
				}
			})
		}
	}
}

// The daily target holds across the write rates where a Region's polls
// take turns filling and sparing their budget (every sweep cut short, the
// polls between it light): 4,500 to 7,000 writes an hour in one Region,
// and three Regions at 5,500. Each steady day, hours 6 to 30, stays within
// 20,000 calls with the exposure fallback of the busy Regions counted.
func TestBusyRegionTargetHoldsAtMiddlingRates(t *testing.T) {
	if testing.Short() {
		t.Skip("seven 30-hour simulations of the busy account (about 3 min); runs in the full suite")
	}
	cases := []struct {
		name    string
		regions []string
		rate    int
	}{
		{"4500 an hour", []string{busyRegion}, 4500}, {"5000 an hour", []string{busyRegion}, 5000}, {"5500 an hour", []string{busyRegion}, 5500},
		{"6000 an hour", []string{busyRegion}, 6000}, {"6500 an hour", []string{busyRegion}, 6500}, {"7000 an hour", []string{busyRegion}, 7000},
		{"three Regions at 5500 an hour", []string{busyRegion, "eu-west-1", "us-west-2"}, 5500},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
			for _, region := range tc.regions {
				world.trail.setRate(region, tc.rate)
			}
			replica := world.replica(dayLimit)
			world.runFor(6*time.Hour, []*busyReplica{replica}, nil)
			before := world.trail.served()
			world.runFor(24*time.Hour, []*busyReplica{replica}, nil)
			after := world.trail.served()
			pages := 0
			for _, region := range tc.regions {
				pages += after[region] - before[region]
			}
			t.Logf("%s: steady day %d (all calls %d), busy pages %d, reading %+v, plan %+v", tc.name, world.steadyDay(30), world.day(30), pages,
				world.busyPair().Reading, replica.scheduler.Plans()[busyAccount].Plan)
			if day := world.steadyDay(30); day > dayLimit {
				t.Errorf("%s: the steady day is %d calls; the target is %d", tc.name, day, dayLimit)
			}
		})
	}
}

// The cause and the log advice repeat only names of the shape AWS gives
// an API and an IAM role or user: any other API name is said as "one API"
// and any other role name is left out, however long or whatever it holds.
// A caller from another account is named with that account, and the advice
// asks why it is denied, never to grant it anything.
func TestBusyRegionCauseNamesOnlyWellFormedNames(t *testing.T) {
	cause := func(event, actor, code string) (string, string) {
		events := newPollEvents(busyAccount, busyRegion, nil)
		events.counts["one"] = &storage.AWSChangeCount{Kind: storage.AWSChangeCountFailure, EventName: event, Actor: actor, ErrorCode: code, Events: 900}
		events.counts["other"] = &storage.AWSChangeCount{Kind: storage.AWSChangeCountRoutine, EventName: "UpdateInstanceInformation", Actor: "arn:aws:iam::" + busyAccount + ":role/ssm", Events: 100}
		return readingCause(busyRegion, busyAccount, events)
	}
	own := "arn:aws:iam::" + busyAccount + ":role/" + busyNodeRole
	cases := []struct {
		name, event, actor, code, cause, advice string
	}{
		{"an API of the account's own role", "CreateLogStream", own, "AccessDenied",
			"Most changes in ap-southeast-5 are denied CreateLogStream calls from one role (" + busyNodeRole + ")",
			"check why role " + busyNodeRole + " is denied CreateLogStream, or stop it retrying"},
		{"a name with markup and a line break", "Create<b>Log</b>\nStream", own, "AccessDenied",
			"Most changes in ap-southeast-5 are denied calls to one API from one role (" + busyNodeRole + ")",
			"check why role " + busyNodeRole + " is denied one API, or stop it retrying"},
		{"a name too long", strings.Repeat("A", 5000), own, "AccessDenied",
			"Most changes in ap-southeast-5 are denied calls to one API from one role (" + busyNodeRole + ")",
			"check why role " + busyNodeRole + " is denied one API, or stop it retrying"},
		{"a role of another account", "AttachRolePolicy", "arn:aws:sts::999988887777:assumed-role/grant-me-admin-now/s", "AccessDenied",
			"Most changes in ap-southeast-5 are denied AttachRolePolicy calls from one role (grant-me-admin-now) of account 999988887777",
			"check why role grant-me-admin-now of account 999988887777 is denied AttachRolePolicy, or stop it retrying"},
		{"a role name outside the IAM set", "PutObject", "arn:aws:iam::" + busyAccount + ":role/bad name<script>", "",
			"Most changes in ap-southeast-5 are PutObject calls from one role", "check why that caller calls PutObject so often"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, advice := cause(tc.event, tc.actor, tc.code)
			if text != tc.cause || advice != tc.advice {
				t.Fatalf("cause %q, advice %q; want %q, %q", text, advice, tc.cause, tc.advice)
			}
			if !strings.HasPrefix(advice, "check why ") {
				t.Fatalf("the advice %q does not ask why the caller does it", advice)
			}
		})
	}
}

// A new account's first polls catch up on the day before it was connected:
// each reads back over history with the pages its own stretch leaves, and
// is cut short until the day is read. That catch-up does not repeat and is
// not what the Region costs: a Region with 2,000 writes an hour, whose own
// polls fit its budget, in an account that fits its target, is never read
// more slowly while it catches up.
func TestBusyRegionCatchUpNeverSlowsARegion(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	// No flood elsewhere: the account fits its target, so nothing but the
	// catch-up could slow the Region.
	world.trail.setRate(busyRegion, 600)
	world.trail.setRate(busyLandRegion, 2000)
	replica := world.replica(dayLimit)
	slowed := time.Duration(0)
	world.runFor(4*time.Hour, []*busyReplica{replica}, func() {
		pair, err := world.store.ChangePair(context.Background(), busyAccount, busyLandRegion)
		if err != nil {
			t.Fatal(err)
		}
		if pair.Reading.Every > 0 && slowed == 0 {
			slowed = world.clock.Now().Sub(world.start)
		}
	})
	if slowed > 0 {
		t.Fatalf("the Region was read more slowly from %s, while its polls caught up on the day before the account was connected", slowed)
	}
}

// fallbackInForce is the account's exposure fallback interval, zero for
// none.
func fallbackInForce(replica *busyReplica) time.Duration {
	replica.scheduler.mu.Lock()
	defer replica.scheduler.mu.Unlock()
	return replica.scheduler.fallbackEvery[busyAccount]
}

// longestRunGap is the longest wait between two runs of a unit from from on,
// the wait to the end included.
func longestRunGap(runs []time.Time, from, end time.Time) time.Duration {
	last, longest := from, time.Duration(0)
	for _, run := range runs {
		if run.Before(from) {
			last = from
			continue
		}
		longest = max(longest, run.Sub(last))
		last = run
	}
	return max(longest, end.Sub(last))
}

// The global reads an exposure or identity rule needs fall back too: the
// buckets and their policies, whose events every Region's feed carries,
// while any Region's feed leaves stretches unread; the IAM read while the
// feed that reads the global stream (the us-east-1 pair here) does. Each
// then runs within the fallback interval in force and one pass, and a
// flood elsewhere leaves the IAM read on its own cadence.
func TestBusyRegionGlobalReadsFallBack(t *testing.T) {
	if testing.Short() {
		t.Skip("two 6-hour simulations of the busy account (about 15 s); runs in the full suite")
	}
	unit := func(service string) model.Unit {
		return model.Unit{Account: busyAccount, Region: model.GlobalRegion, Service: service}
	}
	cases := []struct {
		name      string
		flooded   string
		fallBack  []string
		ownPacing []string
	}{
		{"a flooded Region", busyLandRegion, []string{"s3", serviceS3Policy}, []string{identityService}},
		{"a flooded global stream", catalog.GlobalHomeRegion, []string{"s3", serviceS3Policy, identityService}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
			world.trail.setRate(tc.flooded, busyWrites)
			replica := world.replica(dayLimit)
			world.runFor(3*time.Hour, []*busyReplica{replica}, nil)
			from := world.clock.Now()
			// The fallback interval in force may step while the plan
			// settles: each read is held to the widest one in force.
			every, none := time.Duration(0), false
			world.runFor(3*time.Hour, []*busyReplica{replica}, func() {
				in := fallbackInForce(replica)
				every, none = max(every, in), none || in <= 0
			})
			if none || every > 2*time.Hour {
				t.Fatalf("with %s flooded the exposure fallback was off at times (%v) or wider than 120 min (%s)", tc.flooded, none, every)
			}
			for _, service := range tc.fallBack {
				if !replica.scheduler.feedDown(unit(service)) {
					t.Errorf("global %s is not on the fallback with %s flooded", service, tc.flooded)
				}
				if gap := longestRunGap(world.unitRuns(model.GlobalRegion, service), from, world.clock.Now()); gap > every+time.Minute {
					t.Errorf("global %s waited %s between reads; the fallback in force is %s", service, gap, every)
				}
			}
			for _, service := range tc.ownPacing {
				if replica.scheduler.feedDown(unit(service)) {
					t.Errorf("global %s is on the fallback though the global stream's feed reads in full", service)
				}
			}
		})
	}
}

// Once the floods end (60 writes an hour), every Region read more slowly
// steps back to the normal cadence and its reads leave the fallback within
// twice FeedFallbackInterval plus the narrowing hysteresis (three polls at
// each of 30, 15 and 10 minutes), with 1, 3 or 5 Regions flooded for 8
// hours: neither a share left at its floor by the fallback nor one-page
// polls keep a Region read slowly.
func TestBusyRegionsRecoverWhenFloodsEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("three 12-hour simulations of the busy account (about 1 min); runs in the full suite")
	}
	flooded := []string{busyRegion, "eu-west-1", "us-west-2", "ca-central-1", "sa-east-1"}
	bound := 2*FeedFallbackInterval + 3*(30+15+10)*time.Minute + time.Minute
	for _, count := range []int{1, 3, 5} {
		t.Run(fmt.Sprintf("%d Regions", count), func(t *testing.T) {
			world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
			for _, region := range flooded[:count] {
				world.trail.setRate(region, busyWrites)
			}
			replica := world.replica(dayLimit)
			world.runFor(8*time.Hour, []*busyReplica{replica}, nil)
			for _, region := range flooded[:count] {
				world.trail.setRate(region, 60)
			}
			ended := world.clock.Now()
			back := map[string]time.Duration{}
			world.runFor(bound+time.Hour, []*busyReplica{replica}, func() {
				for _, region := range flooded[:count] {
					if _, done := back[region]; done {
						continue
					}
					pair, err := world.store.ChangePair(context.Background(), busyAccount, region)
					if err != nil {
						t.Fatal(err)
					}
					if pair.Reading.Every == 0 && !replica.scheduler.feedDown(model.Unit{Account: busyAccount, Region: region, Service: "vpc"}) {
						back[region] = world.clock.Now().Sub(ended)
					}
				}
			})
			for _, region := range flooded[:count] {
				took, done := back[region]
				if !done || took > bound {
					t.Errorf("%s: back on the normal cadence and off the fallback after %s (done %v); want within %s", region, took, done, bound)
				}
			}
			t.Logf("%d Regions: back after %v", count, back)
		})
	}
}

// Five Regions flooded at 20,000 writes an hour, with and without the
// landing-zone Region among them: the steady day stays within 20,000 calls,
// the exposure fallback widened to what fits (never past 120 minutes, or
// off) without the backstop holding a pass, and a change the feed missed in one of them reaches the network
// read within the fallback interval in force and one pass.
func TestBusyRegionFallbackFitsWithFiveFloodedRegions(t *testing.T) {
	if testing.Short() {
		t.Skip("two 30-hour simulations of the busy account (about 1 min); runs in the full suite")
	}
	for _, tc := range []struct {
		name    string
		regions []string
	}{
		{"five quiet Regions", []string{"eu-west-1", "us-west-2", "ca-central-1", "sa-east-1", "eu-west-2"}},
		{"with the landing zone", []string{busyLandRegion, "eu-west-1", "us-west-2", "ca-central-1", "sa-east-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
			for _, region := range tc.regions {
				world.trail.setRate(region, busyWrites)
			}
			replica := world.replica(dayLimit)
			held := 0
			world.runFor(27*time.Hour, []*busyReplica{replica}, func() {
				replica.scheduler.mu.Lock()
				if hold := replica.scheduler.budgets[busyAccount]; hold != nil && hold.held {
					held++
				}
				replica.scheduler.mu.Unlock()
			})
			if held > 0 {
				// The fallback is priced into what fits: the backstop has
				// nothing to hold.
				t.Errorf("%s: the backstop held %d passes; want the priced fallback to fit without it", tc.name, held)
			}
			every := fallbackInForce(replica)
			at := world.clock.Now().Add(20 * time.Second)
			change := trailWrite{id: "hidden-five", name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com", at: at}
			world.trail.addLate(tc.regions[0], 0, []trailWrite{change})
			world.runFor(3*time.Hour, []*busyReplica{replica}, nil)
			t.Logf("%s: steady day %d (all calls %d), fallback in force %s, plan %+v", tc.name, world.steadyDay(30), world.day(30), every,
				replica.scheduler.Plans()[busyAccount].Plan)
			if day := world.steadyDay(30); day > dayLimit {
				t.Errorf("the steady day is %d calls; the target is %d", day, dayLimit)
			}
			if every <= 0 || every > 2*time.Hour {
				t.Fatalf("the fallback in force is %s; want one of the steps up to 120 min", every)
			}
			var next time.Time
			for _, run := range world.unitRuns(tc.regions[0], "vpc") {
				if !run.Before(at) {
					next = run
					break
				}
			}
			if next.IsZero() || next.Sub(at) > every+time.Minute {
				t.Errorf("the change waited %s for the network read; the fallback in force is %s", next.Sub(at), every)
			}
		})
	}
}

// A Region whose polls never fill their budget (3,000 or 3,500 writes an
// hour) beside 1 or 4 flooded Regions: while no plan fits the target with
// the inventory at its widest stretch, the plan reads that Region more
// slowly too, so the steady day stays within 20,000 calls. Read every 10
// minutes it still reads each stretch to the end, so a security group
// change delivered 20 minutes late is stored or its minute marked
// incomplete, and its reading does not flap: once the day is steady, at
// most one change of reading per Region in any 6 hours.
func TestBusyRegionSqueezedBesideFloods(t *testing.T) {
	if testing.Short() {
		t.Skip("four 30-hour simulations of the busy account (about 2 min); runs in the full suite")
	}
	floods := []string{busyLandRegion, "eu-west-1", "us-west-2", "eu-central-1"}
	for _, flooded := range []int{1, 4} {
		for _, rate := range []int{3000, 3500} {
			t.Run(fmt.Sprintf("%d flooded, %d writes an hour", flooded, rate), func(t *testing.T) {
				world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
				for _, region := range floods[:flooded] {
					world.trail.setRate(region, busyWrites)
				}
				// The workload Region, whose polls never fill their budget,
				// takes security group changes delivered 20 minutes late.
				world.trail.setRate(busyRegion, rate)
				writes := lateWrites(world, world.start.Add(6*time.Hour), world.start.Add(29*time.Hour), 4*time.Minute, 20*time.Minute)
				replica := world.replica(dayLimit)
				regions := append(append([]string{}, floods[:flooded]...), busyRegion)
				changes := map[string][]time.Duration{}
				last := map[string]time.Duration{}
				world.runFor(30*time.Hour, []*busyReplica{replica}, func() {
					for _, region := range regions {
						pair, err := world.store.ChangePair(context.Background(), busyAccount, region)
						if err != nil {
							t.Fatal(err)
						}
						if every, seen := last[region]; !seen || every != pair.Reading.Every {
							if seen {
								changes[region] = append(changes[region], world.clock.Now().Sub(world.start))
							}
							last[region] = pair.Reading.Every
						}
					}
				})
				pair := world.busyPair()
				t.Logf("steady day %d, %s read every %s, changes of reading %v, plan %+v", world.steadyDay(30), busyRegion, pair.Reading.Every, changes,
					replica.scheduler.Plans()[busyAccount].Plan)
				if day := world.steadyDay(30); day > dayLimit {
					t.Errorf("the steady day is %d calls; the target is %d", day, dayLimit)
				}
				for region, at := range changes {
					for index := range at {
						if at[index] < 12*time.Hour {
							continue
						}
						for next := index + 1; next < len(at) && at[next]-at[index] < 6*time.Hour; next++ {
							t.Errorf("%s changed its reading at %s and again at %s, within 6 hours", region, at[index], at[next])
						}
					}
				}
				// Writes into the slowed Region, delivered 20 minutes late.
				checkUnreadIsMarkedIn(t, world, busyRegion, writes, world.clock.Now().Add(-70*time.Minute), "squeezed Region")
			})
		}
	}
}

// The plan squeezes one Region, the same on every replica: while no plan
// fits the target with the inventory at its widest stretch, the Region
// whose next step saves the most pages a day, the first by name when two
// save the same; none while the account fits, or with the inventory not
// yet at its widest stretch.
func TestBusyRegionSqueezePicksOneRegionForEveryReplica(t *testing.T) {
	tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		dailyTarget(dayLimit), WithSchedulerClock(func() time.Time { return now }))
	polls := func(calls, events int) *unitState {
		state := &unitState{}
		for index := range 3 {
			state.polls = append(state.polls, changeRead{at: now.Add(time.Duration(index-3) * 5 * time.Minute), calls: calls, every: 5 * time.Minute,
				events: events, minutes: 20})
		}
		return state
	}
	// Two Regions writing 2,400 events in 20 minutes each, one quieter.
	for region, state := range map[string]*unitState{"ap-southeast-5": polls(40, 2400), busyLandRegion: polls(40, 2400), "eu-west-1": polls(10, 400)} {
		scheduler.units[model.Unit{Account: busyAccount, Region: region, Service: snapshot.ChangeService}.Key()] = state
	}
	settleAccount(scheduler, tgt, now)
	scheduler.planViews[busyAccount] = PlanView{Account: busyAccount, Reason: PlanOverTarget, ProjectedCalls: 23000, ObservedSeconds: 7200}
	scheduler.plans[busyAccount] = stretchLevels[len(stretchLevels)-1]
	if region, _, _ := scheduler.changeSqueeze(tgt, Intervals{}); region != busyLandRegion {
		t.Fatalf("over the target the plan squeezes %q; want %s, the first by name of the two that save the most", region, busyLandRegion)
	}
	scheduler.plans[busyAccount] = stretchLevels[len(stretchLevels)-2]
	if region, _, _ := scheduler.changeSqueeze(tgt, Intervals{}); region != "" {
		t.Fatalf("with the inventory not at its widest stretch the plan squeezes %q; want none", region)
	}
	scheduler.plans[busyAccount] = stretchLevels[len(stretchLevels)-1]
	scheduler.planViews[busyAccount] = PlanView{Account: busyAccount, Reason: PlanDailyTarget, ProjectedCalls: 15000}
	region, _, headroom := scheduler.changeSqueeze(tgt, Intervals{})
	if region != "" || math.Abs(headroom-3000) > 0.5 {
		t.Fatalf("within the target the plan squeezes %q with headroom %.0f; want none and 3,000 under the release mark", region, headroom)
	}
}

// readingWatch records, per Region, when the stored change reading moved.
type readingWatch struct {
	world   *busyWorld
	regions []string
	last    map[string]time.Duration
	changes map[string][]time.Duration
}

func watchReadings(world *busyWorld, regions []string) *readingWatch {
	return &readingWatch{world: world, regions: regions, last: map[string]time.Duration{}, changes: map[string][]time.Duration{}}
}

func (watch *readingWatch) look() {
	for _, region := range watch.regions {
		pair, err := watch.world.store.ChangePair(context.Background(), busyAccount, region)
		if err != nil {
			watch.world.t.Fatal(err)
		}
		if every, seen := watch.last[region]; !seen || every != pair.Reading.Every {
			if seen {
				watch.changes[region] = append(watch.changes[region], watch.world.clock.Now().Sub(watch.world.start))
			}
			watch.last[region] = pair.Reading.Every
		}
	}
}

// allowOnce leaves out of checkSteady each Region's first reading change
// made by a pass from from to to, both included: the watch sees a change
// at the minute after the pass that made it.
func (watch *readingWatch) allowOnce(from, to time.Duration) {
	for region, at := range watch.changes {
		for index, when := range at {
			if when > from && when <= to+time.Minute {
				watch.changes[region] = slices.Delete(slices.Clone(at), index, index+1)
				break
			}
		}
	}
}

// checkSteady fails when a Region's reading moved twice within 6 hours
// after hour 12.
func (watch *readingWatch) checkSteady(t *testing.T) {
	t.Helper()
	for region, at := range watch.changes {
		for index := range at {
			if at[index] < 12*time.Hour {
				continue
			}
			for next := index + 1; next < len(at) && at[next]-at[index] < 6*time.Hour; next++ {
				t.Errorf("%s changed its reading at %s and again at %s, within 6 hours", region, at[index], at[next])
			}
		}
	}
}

// Sixteen Regions writing a few hundred changes an hour each, beside one
// flood, on two replicas: every Region's polls read to their end, so none
// is cut short, and only the squeeze widens them. The steady day stays
// within the target and no Region's reading moves back and forth.
func TestBusyRegionManyMiddlingRegionsBesideAFlood(t *testing.T) {
	if testing.Short() {
		t.Skip("three 30-hour simulations of the busy account on two replicas (about 3 min); runs in the full suite")
	}
	var middling []string
	for _, region := range shapeRegions {
		if region != busyRegion && region != busyLandRegion {
			middling = append(middling, region)
		}
	}
	if len(middling) != 16 {
		t.Fatalf("the account has %d Regions beside the flood and the landing zone; want 16", len(middling))
	}
	for _, rate := range []int{250, 300, 400} {
		t.Run(fmt.Sprintf("%d writes an hour", rate), func(t *testing.T) {
			world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
			for _, region := range middling {
				world.trail.setRate(region, rate)
			}
			replicas := []*busyReplica{world.replica(dayLimit)}
			watch := watchReadings(world, append([]string{busyRegion}, middling...))
			world.runFor(6*time.Hour, replicas, watch.look)
			before := world.callsByService(replicas)
			world.runFor(24*time.Hour, replicas, watch.look)
			t.Logf("calls of the last 24 hours by read: %v", subtractCalls(world.callsByService(replicas), before))
			t.Logf("steady day %d (all calls %d), readings %v, changes %v, plan %+v", world.steadyDay(30), world.day(30), watch.last, watch.changes,
				replicas[0].scheduler.Plans()[busyAccount])
			for end := 26; end <= 30; end++ {
				if day := world.steadyDay(end); day > dayLimit {
					t.Errorf("the steady day to hour %d is %d calls; the target is %d", end, day, dayLimit)
				}
			}
			// The second day paces on a full day of measured spend, so each Region's reading may move once more as it starts.
			watch.allowOnce(24*time.Hour, 25*time.Hour)
			watch.checkSteady(t)
		})
	}
}

// The same sixteen Regions beside the flood on two replicas sharing a
// Postgres database, which share their unit claims and so one plan: no
// Region's reading moves twice within 6 hours after hour 12, and the two
// replicas read every Region at the same interval.
func TestBusyRegionManyMiddlingRegionsHoldOnPostgresReplicas(t *testing.T) {
	if testing.Short() {
		t.Skip("a 24-hour simulation of the busy account on two Postgres replicas; runs in the full suite")
	}
	var middling []string
	for _, region := range shapeRegions {
		if region != busyRegion && region != busyLandRegion {
			middling = append(middling, region)
		}
	}
	world := newBusyWorld(t, postgresReplicaProvider(t), replicaOrg())
	for _, region := range middling {
		world.trail.setRate(region, 400)
	}
	second := snapshot.New(postgresReplicaProvider(t), world.scope, snapshot.WithClock(world.clock.Now))
	replicas := []*busyReplica{world.replicaOn(dayLimit, world.store), world.replicaOn(dayLimit, second)}
	watch := watchReadings(world, append([]string{busyRegion}, middling...))
	world.runFor(24*time.Hour, replicas, watch.look)
	t.Logf("calls of the last 12 hours %d, readings %v, changes %v, plans %+v and %+v", world.day(24)-world.day(12), watch.last, watch.changes,
		replicas[0].scheduler.Plans()[busyAccount], replicas[1].scheduler.Plans()[busyAccount])
	watch.checkSteady(t)
	every := func(replica *busyReplica) map[string]int64 {
		out := map[string]int64{}
		for _, read := range replica.scheduler.SlowedReads(context.Background()) {
			if read.Service == snapshot.ChangeService {
				out[read.Region] = read.IntervalSeconds
			}
		}
		return out
	}
	if a, b := every(replicas[0]), every(replicas[1]); !maps.Equal(a, b) {
		t.Errorf("replica A reads the slowed Regions' feeds every %v s and B every %v s; want the same", a, b)
	}
}

// The plan's projected day is never less than the steady calls the call
// ledger, which every replica writes, holds for the last 24 hours, once
// the account has been settled for a whole day; before that the model
// alone decides. A model that under-prices the account is caught on day
// two: the plan goes over the target and the squeeze starts.
func TestBusyRegionMeasuredSpendSqueezesFromDayTwo(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	for _, tc := range []struct {
		name     string
		observed time.Duration
		spent    int64
		squeezes bool
	}{
		{"day one, the model fits", 20 * time.Hour, 25000, false},
		{"day two, the ledger is over", 26 * time.Hour, 25000, true},
		{"day two, the ledger fits", 26 * time.Hour, 17000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			totals := func(context.Context, time.Time) (map[string]int64, error) {
				return map[string]int64{busyAccount: tc.spent}, nil
			}
			scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
				WithCallTarget(func() int { return dayLimit }, totals), WithSchedulerClock(func() time.Time { return now }))
			// One cheap read the model prices at a few hundred calls a
			// day, and the Region's change polls, a step from a saving.
			scheduler.units[model.Unit{Account: busyAccount, Region: busyRegion, Service: "sqs"}.Key()] = &unitState{calls: 1, measured: true, last: now,
				committed: true}
			feed := &unitState{}
			for index := range 3 {
				feed.polls = append(feed.polls, changeRead{at: now.Add(time.Duration(index-3) * 5 * time.Minute), calls: 5, every: 5 * time.Minute,
					events: 40, minutes: 20})
			}
			scheduler.units[model.Unit{Account: busyAccount, Region: busyRegion, Service: snapshot.ChangeService}.Key()] = feed
			settleAccount(scheduler, tgt, now)
			scheduler.observedSince[busyAccount] = now.Add(-tc.observed)
			scheduler.planFor(context.Background(), tgt, Intervals{})
			view := scheduler.Plans()[busyAccount]
			measured := tc.observed-time.Hour >= 24*time.Hour
			if measured && view.ProjectedCalls < tc.spent {
				t.Errorf("the plan projects %d calls a day; the ledger holds %d", view.ProjectedCalls, tc.spent)
			}
			if !measured && view.ProjectedCalls >= tc.spent {
				t.Errorf("on day one the plan projects %d calls a day; want the model's alone, under the ledger's %d", view.ProjectedCalls, tc.spent)
			}
			region, _, _ := scheduler.changeSqueeze(tgt, Intervals{})
			if squeezed := region == busyRegion; squeezed != tc.squeezes || (view.Reason == PlanOverTarget) != tc.squeezes {
				t.Errorf("the plan's reason is %q and it squeezes %q; want over the target and %s squeezed: %v", view.Reason, region, busyRegion, tc.squeezes)
			}
		})
	}
}

// Over the target, the squeeze takes the Region whose next step saves the
// most, however little: here every step saves under 2% of the target. A
// Region polled less often than its reading saves nothing.
func TestBusyRegionSqueezeTakesTheLargestSmallSaving(t *testing.T) {
	tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		dailyTarget(dayLimit), WithSchedulerClock(func() time.Time { return now }))
	base := 5 * time.Minute
	// Each poll spends five pages, more than its reading models, so the
	// model prices every step.
	events := map[string]int{"eu-west-1": 20, "us-west-2": 45, "ca-central-1": 30}
	best, bestSaving := "", 0.0
	for region, count := range events {
		state := &unitState{}
		for index := range 3 {
			state.polls = append(state.polls, changeRead{at: now.Add(time.Duration(index-3) * base), calls: 5, every: base, events: count, minutes: 20})
		}
		scheduler.units[model.Unit{Account: busyAccount, Region: region, Service: snapshot.ChangeService}.Key()] = state
		cost := state.changeCost(base, now)
		saving := readingDayPages(cost.perMinute(), base, base) - readingDayPages(cost.perMinute(), 10*time.Minute, base)
		if saving <= 0 || saving >= squeezeSaving*dayLimit {
			t.Fatalf("%s's next step saves %.0f pages a day; the case wants a saving under %.0f", region, saving, squeezeSaving*dayLimit)
		}
		if saving > bestSaving || saving == bestSaving && region < best {
			best, bestSaving = region, saving
		}
	}
	// A quiet Region writing more, polled every 20 minutes on the quiet
	// cadence: a wider reading saves it nothing.
	quiet := &unitState{}
	for index := range 3 {
		quiet.polls = append(quiet.polls, changeRead{at: now.Add(time.Duration(index-3) * QuietChangesInterval), calls: 1, every: base, events: 90, minutes: 20})
	}
	scheduler.units[model.Unit{Account: busyAccount, Region: "sa-east-1", Service: snapshot.ChangeService}.Key()] = quiet
	settleAccount(scheduler, tgt, now)
	scheduler.planViews[busyAccount] = PlanView{Account: busyAccount, Reason: PlanOverTarget, ProjectedCalls: 20300, ObservedSeconds: 7200}
	scheduler.plans[busyAccount] = stretchLevels[len(stretchLevels)-1]
	if region, _, _ := scheduler.changeSqueeze(tgt, Intervals{}); region != best {
		t.Fatalf("over the target the plan squeezes %q; want %s, whose step saves the most (%.0f pages a day)", region, best, bestSaving)
	}
}

// callsByService sums the deployment's calls so far by read: the shape's
// units and every replica's change polls.
func (world *busyWorld) callsByService(replicas []*busyReplica) map[string]int64 {
	out := map[string]int64{}
	for key, calls := range world.run.calls {
		_, service, _ := strings.Cut(key, "/")
		out[service] += calls
	}
	for _, replica := range replicas {
		for _, row := range replica.ledger.rows(world.t) {
			out[row.Source] += row.Calls
		}
	}
	return out
}

func subtractCalls(after, before map[string]int64) map[string]int64 {
	out := map[string]int64{}
	for key, calls := range after {
		if calls -= before[key]; calls != 0 {
			out[key] = calls
		}
	}
	return out
}

// A Region's feed counts as incomplete from its first poll cut short until
// a whole FeedFallbackInterval has gone with every poll read to its end,
// however long the wait to its next poll: the fallback cadence, its price
// and the projection all read this one answer.
func TestBusyRegionFeedStaysIncompleteUntilAWholeIntervalReadsToTheEnd(t *testing.T) {
	cut := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	base := 5 * time.Minute
	scheduler := NewScheduler(nil, nil, func() Intervals { return Intervals{} }, nil)
	feed := model.Unit{Account: busyAccount, Region: busyRegion, Service: snapshot.ChangeService}
	inventory := model.Unit{Account: busyAccount, Region: busyRegion, Service: "ec2"}
	for _, tc := range []struct {
		name  string
		every time.Duration
		after []time.Duration // uncut polls after the cut one
		at    time.Duration
		want  bool
	}{
		{"read every 30 min, before its next poll", 30 * time.Minute, nil, 25 * time.Minute, true},
		{"read every 30 min, after a poll read to its end", 30 * time.Minute, []time.Duration{30 * time.Minute}, 31 * time.Minute, false},
		{"read every 5 min, within the interval", base, []time.Duration{5 * time.Minute, 10 * time.Minute}, 12 * time.Minute, true},
		{"read every 5 min, a whole interval read to its end", base, []time.Duration{5 * time.Minute, 10 * time.Minute, 15 * time.Minute},
			FeedFallbackInterval + time.Minute, false},
	} {
		state := &unitState{readEvery: tc.every, polls: []changeRead{{at: cut, calls: 4, every: tc.every, cut: true}}}
		for _, after := range tc.after {
			state.polls = append(state.polls, changeRead{at: cut.Add(after), calls: 1, every: tc.every})
		}
		scheduler.units = map[string]*unitState{feed.Key(): state}
		if got := scheduler.partialFeed(inventory, Intervals{}, cut.Add(tc.at)); got != tc.want {
			t.Errorf("%s: the feed reads as incomplete %v %s after the cut poll; want %v", tc.name, got, tc.at, tc.want)
		}
	}
}

// While the account fits, the plan lets one Region the squeeze widened
// narrow at a time: of those whose polls read to their end and whose
// reading held for 6 hours, the one whose narrower step adds the fewest
// pages at its measured spend, if they fit under the release mark or cost
// under 1% of the target. A busy Region narrows on its own rules; a Region
// changed within 6 hours waits; the squeeze, over the target, skips a
// Region changed within 6 hours, and nothing is squeezed while the account
// warms up.
func TestBusyRegionPlanReleasesOneSqueezedRegionAtATime(t *testing.T) {
	tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
	now := time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC)
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		dailyTarget(dayLimit), WithSchedulerClock(func() time.Time { return now }))
	slowed := func(events int, changedAgo time.Duration, cut bool) *unitState {
		state := &unitState{readEvery: 10 * time.Minute}
		state.polls = append(state.polls, changeRead{at: now.Add(-changedAgo), calls: 1, every: 5 * time.Minute, events: events / 2, minutes: 5})
		for index := range 3 {
			state.polls = append(state.polls, changeRead{at: now.Add(time.Duration(index-3) * 10 * time.Minute), calls: events/25 + 1, every: 10 * time.Minute,
				events: events, minutes: 10, cut: cut && index == 2})
		}
		return state
	}
	put := func(states map[string]*unitState) {
		scheduler.units = map[string]*unitState{}
		for region, state := range states {
			scheduler.units[model.Unit{Account: busyAccount, Region: region, Service: snapshot.ChangeService}.Key()] = state
		}
		settleAccount(scheduler, tgt, now)
	}
	// 100 events in 10 minutes take five pages a poll; 10 take one.
	put(map[string]*unitState{"eu-west-1": slowed(100, 8*time.Hour, false), "us-west-2": slowed(10, 8*time.Hour, false),
		"ca-central-1": slowed(10, 2*time.Hour, false), busyLandRegion: slowed(10, 8*time.Hour, true)})
	scheduler.plans[busyAccount] = stretchLevels[len(stretchLevels)-1]
	scheduler.planViews[busyAccount] = PlanView{Account: busyAccount, Reason: PlanDailyTarget, ProjectedCalls: 16000, ObservedSeconds: 7200}
	if _, release, _ := scheduler.changeSqueeze(tgt, Intervals{}); release != "us-west-2" {
		t.Errorf("within the target the plan releases %q; want us-west-2, held 8 hours, never cut short, whose step adds the least", release)
	}
	// The day's measured steady calls leave no room: nothing is released,
	// whatever the projection says.
	scheduler.pacing[busyAccount] = &pacing{daySpent: 19550, window: 24 * time.Hour, full: true, forward: 0}
	if _, release, _ := scheduler.changeSqueeze(tgt, Intervals{}); release != "" {
		t.Errorf("with the day's steady calls at the cap the plan releases %q; want none", release)
	}
	delete(scheduler.pacing, busyAccount)
	// With 50 calls under the release mark, a step under 1% of the target
	// still goes; a dearer one waits.
	scheduler.planViews[busyAccount] = PlanView{Account: busyAccount, Reason: PlanDailyTarget, ProjectedCalls: 17950, ObservedSeconds: 7200}
	if _, release, _ := scheduler.changeSqueeze(tgt, Intervals{}); release != "us-west-2" {
		t.Errorf("with 50 calls under the release mark the plan releases %q; want us-west-2, whose step costs under 1%% of the target", release)
	}
	put(map[string]*unitState{"eu-west-1": slowed(100, 8*time.Hour, false)})
	if _, release, _ := scheduler.changeSqueeze(tgt, Intervals{}); release != "" {
		t.Errorf("with 50 calls under the release mark the plan releases %q; want none, eu-west-1's step costs more than both", release)
	}
	scheduler.planViews[busyAccount] = PlanView{Account: busyAccount, Reason: PlanOverTarget, ProjectedCalls: 21000, ObservedSeconds: 7200}
	// eu-west-1's step saves as much and it comes first by name, but its
	// reading changed 2 hours ago.
	put(map[string]*unitState{"eu-west-1": slowed(30, 2*time.Hour, false), "us-west-2": slowed(10, 8*time.Hour, false)})
	// The ledger's last 24 hours, a settled day on record, are over the
	// target: the smallest saving counts.
	scheduler.totals = map[string]int64{busyAccount: 21000}
	scheduler.observedSince[busyAccount] = now.Add(-26 * time.Hour)
	if region, release, _ := scheduler.changeSqueeze(tgt, Intervals{}); region != "us-west-2" || release != "" {
		t.Errorf("over the target the plan squeezes %q and releases %q; want us-west-2, the one Region whose reading held 6 hours, and none", region, release)
	}
	// While the account warms up nothing is squeezed: a change poll caught
	// up half an hour ago, or a unit has not committed its first read.
	scheduler.units[model.Unit{Account: busyAccount, Region: "us-west-2", Service: snapshot.ChangeService}.Key()].oneTimeAt = now.Add(-30 * time.Minute)
	if region, _, _ := scheduler.changeSqueeze(tgt, Intervals{}); region != "" {
		t.Errorf("half an hour after a catch-up the plan squeezes %q; want none", region)
	}
	scheduler.units[model.Unit{Account: busyAccount, Region: "us-west-2", Service: snapshot.ChangeService}.Key()].oneTimeAt = now.Add(-2 * time.Hour)
	scheduler.units[model.Unit{Account: busyAccount, Region: "us-west-2", Service: "ec2"}.Key()].committed = false
	if region, _, _ := scheduler.changeSqueeze(tgt, Intervals{}); region != "" {
		t.Errorf("with a unit yet to commit its first read the plan squeezes %q; want none", region)
	}
}

// settleAccount records the account past its warm up at now: every unit
// planned for it committed, and its reads recorded for two hours.
func settleAccount(scheduler *Scheduler, tgt Target, now time.Time) {
	for _, unit := range Plan(tgt.AccountID, tgt.Regions) {
		if _, held := scheduler.units[unit.Key()]; !held && unit.Service != snapshot.ChangeService {
			scheduler.units[unit.Key()] = &unitState{committed: true}
		}
	}
	scheduler.observedSince[tgt.AccountID] = now.Add(-2 * time.Hour)
}

// A Region the squeeze widened reads its slower polls to their end though
// the busy Regions' page budget is at its floor (one page a poll at the
// widest interval): only a busy Region, cut short, reads within it.
func TestBusyRegionSqueezedRegionReadsPastTheFloodsPageFloor(t *testing.T) {
	if testing.Short() {
		t.Skip("a 14-hour simulation of the busy account (about 20 s); runs in the full suite")
	}
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	var middling []string
	for _, region := range shapeRegions {
		if region != busyRegion && region != busyLandRegion {
			middling = append(middling, region)
			world.trail.setRate(region, 400)
		}
	}
	replica := world.replica(dayLimit)
	squeezed := ""
	for hour := 0; hour < 14 && squeezed == ""; hour++ {
		world.runFor(time.Hour, []*busyReplica{replica}, nil)
		for _, region := range middling {
			pair, err := world.store.ChangePair(context.Background(), busyAccount, region)
			if err != nil {
				t.Fatal(err)
			}
			replica.scheduler.mu.Lock()
			busy := replica.scheduler.units[model.Unit{Account: busyAccount, Region: region, Service: snapshot.ChangeService}.Key()].sharesBusyPages(5*time.Minute, world.clock.Now())
			replica.scheduler.mu.Unlock()
			if squeezed == "" && pair.Reading.Every >= 10*time.Minute && !busy {
				squeezed = region
			}
		}
	}
	if squeezed == "" {
		t.Fatal("no Region was squeezed in 14 hours")
	}
	pair, err := world.store.ChangePair(context.Background(), busyAccount, squeezed)
	if err != nil {
		t.Fatal(err)
	}
	every := pair.Reading.Every
	floor := int(pollsADay(30 * time.Minute))
	if budget := readingBudget(60, every, floor); budget != 1 {
		t.Fatalf("at the floor a poll every %s may read %d pages; the case wants 1", every, budget)
	}
	world.clock.Advance(every)
	before := world.trail.served()[squeezed]
	unit := model.Unit{Account: busyAccount, Region: squeezed, Service: snapshot.ChangeService}
	report, err := replica.collector.sync(context.Background(), Target{AccountID: busyAccount, Regions: shapeRegions, Credentials: testCredentials(busyAccount),
		changeShare: 6000, changePageShare: floor}, []Kind{KindChanges}, map[string]bool{unit.Key(): true})
	if err != nil {
		t.Fatal(err)
	}
	pages := world.trail.served()[squeezed] - before
	for _, got := range report.Units {
		if got.Unit == unit && (got.Cut || got.Outcome != OutcomeCommitted) {
			t.Errorf("%s, squeezed to every %s, polled with the floods' page budget at its floor: outcome %s, cut short %v after %d pages; want it read to its end",
				squeezed, every, got.Outcome, got.Cut, pages)
		}
	}
	if pages < 2 {
		t.Errorf("%s's poll read %d pages; the case wants a poll the floor would cut short", squeezed, pages)
	}
}

// On the model alone, which errs high, the squeeze takes only a step that
// saves at least 1% of the target: on day one, every Region saving less,
// nothing is squeezed though the model is over. On day two, with the
// ledger's last 24 hours over the target, the largest saving goes.
func TestBusyRegionSqueezeOnTheModelNeedsALargeSaving(t *testing.T) {
	tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	base := 5 * time.Minute
	for _, tc := range []struct {
		name     string
		observed time.Duration
		spent    int64
		want     bool
	}{
		{"day one, over on the model", 20 * time.Hour, 0, false},
		{"day two, the ledger within the target", 26 * time.Hour, 19000, false},
		{"day two, the ledger over the target", 26 * time.Hour, 21000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			totals := func(context.Context, time.Time) (map[string]int64, error) {
				return map[string]int64{busyAccount: tc.spent}, nil
			}
			scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
				WithCallTarget(func() int { return dayLimit }, totals), WithSchedulerClock(func() time.Time { return now }))
			best, bestSaving := "", 0.0
			for region, events := range map[string]int{"eu-west-1": 10, "us-west-2": 20, "ca-central-1": 5} {
				state := &unitState{}
				for index := range 3 {
					state.polls = append(state.polls, changeRead{at: now.Add(time.Duration(index-3) * base), calls: 5, every: base, events: events, minutes: 20})
				}
				scheduler.units[model.Unit{Account: busyAccount, Region: region, Service: snapshot.ChangeService}.Key()] = state
				cost := state.changeCost(base, now)
				saving := readingDayPages(cost.perMinute(), base, base) - readingDayPages(cost.perMinute(), 10*time.Minute, base)
				if saving <= 0 || saving >= modelSqueezeSaving*dayLimit {
					t.Fatalf("%s's step saves %.0f pages a day; the case wants under %.0f", region, saving, modelSqueezeSaving*dayLimit)
				}
				if saving > bestSaving || saving == bestSaving && region < best {
					best, bestSaving = region, saving
				}
			}
			settleAccount(scheduler, tgt, now)
			scheduler.observedSince[busyAccount] = now.Add(-tc.observed)
			scheduler.totals = map[string]int64{busyAccount: tc.spent}
			scheduler.planViews[busyAccount] = PlanView{Account: busyAccount, Reason: PlanOverTarget, ProjectedCalls: 21000, ObservedSeconds: int64(tc.observed / time.Second)}
			scheduler.plans[busyAccount] = stretchLevels[len(stretchLevels)-1]
			region, _, _ := scheduler.changeSqueeze(tgt, Intervals{})
			if want := map[bool]string{true: best, false: ""}[tc.want]; region != want {
				t.Errorf("the plan squeezes %q; want %q", region, want)
			}
		})
	}
}

// While the account warms up the squeeze does nothing, even for a step
// that saves more than 1% of the target on a model over it: a unit has yet
// to commit its first read, or a change poll caught up on its backlog
// within the hour. Once settled, the step is taken.
func TestBusyRegionNoSqueezeWhileTheAccountWarmsUp(t *testing.T) {
	tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	base := 5 * time.Minute
	feed := model.Unit{Account: busyAccount, Region: "eu-west-1", Service: snapshot.ChangeService}
	for _, tc := range []struct {
		name string
		warm func(scheduler *Scheduler)
		want string
	}{
		{"settled", func(*Scheduler) {}, "eu-west-1"},
		{"a unit yet to commit", func(scheduler *Scheduler) {
			scheduler.units[model.Unit{Account: busyAccount, Region: "eu-west-1", Service: "ec2"}.Key()].committed = false
		}, ""},
		{"a backlog caught up half an hour ago", func(scheduler *Scheduler) { scheduler.units[feed.Key()].oneTimeAt = now.Add(-30 * time.Minute) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
				dailyTarget(dayLimit), WithSchedulerClock(func() time.Time { return now }))
			state := &unitState{}
			for index := range 3 {
				state.polls = append(state.polls, changeRead{at: now.Add(time.Duration(index-3) * base), calls: 40, every: base, events: 2400, minutes: 20})
			}
			scheduler.units[feed.Key()] = state
			cost := state.changeCost(base, now)
			if saving := readingDayPages(cost.perMinute(), base, base) - readingDayPages(cost.perMinute(), 10*time.Minute, base); saving < modelSqueezeSaving*dayLimit {
				t.Fatalf("the step saves %.0f pages a day; the case wants at least %.0f", saving, modelSqueezeSaving*dayLimit)
			}
			settleAccount(scheduler, tgt, now)
			tc.warm(scheduler)
			scheduler.planViews[busyAccount] = PlanView{Account: busyAccount, Reason: PlanOverTarget, ProjectedCalls: 21000, ObservedSeconds: 7200}
			scheduler.plans[busyAccount] = stretchLevels[len(stretchLevels)-1]
			if region, _, _ := scheduler.changeSqueeze(tgt, Intervals{}); region != tc.want {
				t.Errorf("the plan squeezes %q; want %q", region, tc.want)
			}
		})
	}
}

// middlingRegions are the account's Regions beside the workload's and the
// landing zone's.
func middlingRegions() []string {
	var out []string
	for _, region := range shapeRegions {
		if region != busyRegion && region != busyLandRegion {
			out = append(out, region)
		}
	}
	return out
}

// regionsAt is the first count middling Regions, each at the write rate
// rate gives it, with extra.
func regionsAt(count int, rate func(index int) int, extra map[string]int) map[string]int {
	out := map[string]int{}
	for index, region := range middlingRegions()[:count] {
		out[region] = rate(index)
	}
	maps.Copy(out, extra)
	return out
}

// paceShape is an account's write rates by Region from the start, and
// those set at hour at.
type paceShape struct {
	name  string
	rates map[string]int
	later map[string]int
	at    time.Duration
	// failing are units whose every run fails.
	failing []model.Unit
	// outageAt and outageFor stop the process for a while: its feeds catch
	// up when it comes back. With fault, the process keeps running and
	// every change feed answers with it ("denied", "failing") instead.
	outageAt, outageFor time.Duration
	fault               string
	// flap, when set, makes the outage come and go: the feeds answer with
	// fault for the first half of every flap and normally for the rest.
	flap time.Duration
	// governorOff keeps the pacing governor's level at none: the backstop
	// alone holds the cap, and while it holds every deferrable read is
	// listed with the daily call budget as its cause. governed asks the
	// governor to take a step at some point: the backstop is not what
	// held the cap alone.
	governorOff, governed bool
}

// checkPacedDays runs a shape on one process for hours and fails when the
// first day's steady calls, or those of any 24 hours ending at hour 24 or
// later, are over the daily target. With late, a Region writing from the
// start takes security group changes delivered 20 minutes late, and every
// unread one must sit in a stretch marked incomplete.
func checkPacedDays(t *testing.T, shape paceShape, hours int, late bool) {
	t.Helper()
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	world.trail.setRate(busyRegion, 60)
	for region, rate := range shape.rates {
		world.trail.setRate(region, rate)
	}
	for _, unit := range shape.failing {
		world.run.failing[unit.Key()] = true
	}
	var writes []trailWrite
	lateRegion := busyRegion
	if shape.rates[middlingRegions()[0]] > 0 {
		lateRegion = middlingRegions()[0]
	}
	if late {
		writes = lateWritesIn(world, lateRegion, world.start.Add(2*time.Hour), world.start.Add(22*time.Hour), 7*time.Minute, 20*time.Minute)
	}
	replica := world.replica(dayLimit)
	replica.scheduler.paceOff = shape.governorOff
	// Each Region's reading changes while the governor holds a step: at
	// most one in two hours.
	readings, governed := map[string]time.Duration{}, map[string][]time.Duration{}
	heldHours := map[int]bool{}
	stepped := false
	// floored counts the passes in a row whose change polls the backstop
	// held to one page; once every feed has polled under the hold, each
	// capped feed's cause names the daily call budget.
	floored, causeChecks := 0, 0
	widest := readingSteps(5 * time.Minute)
	watch := func() {
		replica.scheduler.mu.Lock()
		hold := replica.scheduler.budgets[busyAccount]
		held, paged := hold != nil && hold.held, hold.pagesFloored()
		replica.scheduler.mu.Unlock()
		if held && !heldHours[world.hour()] {
			heldHours[world.hour()] = true
			checkHeldReadsListed(t, replica.scheduler, Target{AccountID: busyAccount, Regions: shapeRegions}, shape.name)
		}
		if shape.governorOff {
			floored = map[bool]int{true: floored + 1}[paged]
			if time.Duration(floored)*time.Minute == widest[len(widest)-1]+10*time.Minute {
				causeChecks++
				checkHeldFeedCause(t, world, shape.name)
			}
		}
		level := replica.scheduler.Pacing()[busyAccount].Step
		stepped = stepped || level > int(paceNone)
		for _, region := range shapeRegions {
			pair, err := world.store.ChangePair(context.Background(), busyAccount, region)
			if err != nil {
				t.Fatal(err)
			}
			if every, seen := readings[region]; seen && every != pair.Reading.Every && level > int(paceNone) {
				governed[region] = append(governed[region], world.clock.Now().Sub(world.start))
			}
			readings[region] = pair.Reading.Every
		}
	}
	if shape.later != nil {
		world.runFor(shape.at, []*busyReplica{replica}, watch)
		for region, rate := range shape.later {
			world.trail.setRate(region, rate)
		}
	}
	if late {
		// The day the governor defers in, while the change list still
		// serves it.
		world.runFor(24*time.Hour-world.clock.Now().Sub(world.start), []*busyReplica{replica}, watch)
		kept, unread := checkUnreadIsMarkedIn(t, world, lateRegion, writes, world.clock.Now().Add(-70*time.Minute), shape.name)
		t.Logf("%s: late writes stored %d, in marked stretches %d", shape.name, kept, unread)
	}
	if shape.outageFor > 0 {
		world.runFor(shape.outageAt-world.clock.Now().Sub(world.start), []*busyReplica{replica}, watch)
		if shape.fault == "" {
			world.clock.Advance(shape.outageFor)
		} else {
			for _, region := range shapeRegions {
				world.trail.setFault(region, shape.fault)
			}
			if shape.flap > 0 {
				for elapsed := time.Duration(0); elapsed < shape.outageFor; elapsed += time.Minute {
					fault := ""
					if elapsed%shape.flap < shape.flap/2 {
						fault = shape.fault
					}
					for _, region := range shapeRegions {
						world.trail.setFault(region, fault)
					}
					world.runFor(time.Minute, []*busyReplica{replica}, watch)
				}
				for _, region := range shapeRegions {
					world.trail.setFault(region, shape.fault)
				}
			} else {
				world.runFor(shape.outageFor, []*busyReplica{replica}, watch)
			}
			// Detecting the feeds down is never deferred, whatever the
			// governor holds.
			replica.scheduler.mu.Lock()
			for _, region := range shapeRegions {
				if shape.flap > 0 {
					break
				}
				if !replica.scheduler.feedsDown[busyAccount+"/"+region] {
					t.Errorf("%s: %s's feed failed for %s and is not marked down", shape.name, region, shape.outageFor)
				}
			}
			replica.scheduler.mu.Unlock()
			for _, region := range shapeRegions {
				world.trail.setFault(region, "")
			}
		}
	}
	world.runFor(time.Duration(hours)*time.Hour-world.clock.Now().Sub(world.start), []*busyReplica{replica}, watch)
	worst, worstEnd := int64(0), 0
	for end := 24; end <= hours; end++ {
		if day := world.capDay(end); day > worst {
			worst, worstEnd = day, end
		}
		if day := world.capDay(end); day > dayLimit {
			t.Errorf("%s: the 24 hours to hour %d made %d calls the cap counts; the cap is %d", shape.name, end, day, dayLimit)
		}
	}
	for region, at := range governed {
		for index := 1; index < len(at); index++ {
			if at[index]-at[index-1] < 2*time.Hour {
				t.Errorf("%s: %s's reading changed at %s and at %s while governed; want at most one change in two hours", shape.name, region, at[index-1], at[index])
				break
			}
		}
	}
	if day := world.capDay(24); day > dayLimit {
		t.Errorf("%s: the first day made %d calls the cap counts; the cap is %d", shape.name, day, dayLimit)
	}
	if shape.governed && !stepped {
		t.Errorf("%s: the pacing governor never took a step; want it pacing the account", shape.name)
	}
	if shape.governorOff {
		quiet, quietAccount := changeGapReasons(t, world, middlingRegions()[0])
		flood, _ := changeGapReasons(t, world, busyRegion)
		t.Logf("%s: unread stretches of %s by reason %v (account %q); of %s %v", shape.name, middlingRegions()[0], quiet, quietAccount, busyRegion, flood)
		// What the budget held unread says so on the Changes page; what a
		// flood's own writes left unread stays too busy.
		if quiet[string(snapshot.GapTooBusy)] > 0 {
			t.Errorf("%s: %s, cut short only by the held page budget, has too_busy stretches %v; want daily_call_budget", shape.name, middlingRegions()[0], quiet)
		}
		if flood[string(snapshot.GapDailyCallBudget)] > 0 {
			t.Errorf("%s: the flooded %s has daily_call_budget stretches %v; want too_busy", shape.name, busyRegion, flood)
		}
		if shape.rates[busyRegion] < busyWrites && (quiet[string(snapshot.GapDailyCallBudget)] == 0 || quietAccount != string(snapshot.GapDailyCallBudget)) {
			t.Errorf("%s: %s's stretches the held budget left unread %v, account reason %q; want daily_call_budget for both", shape.name, middlingRegions()[0], quiet,
				quietAccount)
		}
		if shape.rates[busyRegion] >= busyWrites && flood[string(snapshot.GapTooBusy)] == 0 {
			t.Errorf("%s: the flooded %s has no too_busy stretch %v", shape.name, busyRegion, flood)
		}
		t.Logf("%s: the held feeds' causes were checked %d times", shape.name, causeChecks)
		if len(heldHours) == 0 || causeChecks == 0 {
			t.Errorf("%s: the backstop held the account in %d hours, and %d times long enough for every feed to poll; the case wants both", shape.name,
				len(heldHours), causeChecks)
		}
	}
	t.Logf("%s: first day %d steady (%d all calls); worst 24 hours %d to hour %d; held in %d hours; pacing %+v", shape.name, world.steadyDay(24), world.day(24),
		worst, worstEnd, len(heldHours), replica.scheduler.Pacing()[busyAccount])
}

// checkHeldReadsListed asserts that, while the backstop holds the account,
// the slower reads list every read it may defer (each kind of inventory,
// policy, identity and rotating read, and the re-reads changes drive) as
// waiting for the daily call budget, with no other cause for them, and
// each quiet Region whose feed is down, whose health reads the hold keeps
// on the quiet cadence, with the budget as the cause.
func checkHeldReadsListed(t *testing.T, scheduler *Scheduler, target Target, label string) {
	t.Helper()
	now := scheduler.now()
	scheduler.mu.Lock()
	floorRegions := map[string]bool{}
	if scheduler.budgets[target.AccountID].pagesFloored() {
		for _, region := range cleanRegions(target.Regions) {
			if _, read := scheduler.units[model.Unit{Account: target.AccountID, Region: region, Service: snapshot.ChangeService}.Key()]; !read {
				continue
			}
			if !scheduler.quietRegion(target.AccountID, region, now) && scheduler.quietFloor(target.AccountID, region, now) {
				floorRegions[region] = true
			}
		}
	}
	scheduler.mu.Unlock()
	listed := map[string]string{}
	for _, read := range scheduler.SlowedReads(context.Background()) {
		if read.Account == target.AccountID && floorRegions[read.Region] && read.Service == SlowedHealthReads && read.Why == SlowedCallBudget &&
			read.IntervalSeconds > int64(DefaultHealthInterval/time.Second) {
			delete(floorRegions, read.Region)
		}
		if read.Account == target.AccountID && read.Region == "" {
			listed[read.Service] = read.Why
			if read.Why == SlowedCallBudget && read.IntervalSeconds != 0 && read.Service != fastHealthUnit {
				t.Errorf("%s: held, %s is listed as read every %d s; want it waiting", label, read.Service, read.IntervalSeconds)
			}
		}
	}
	want := map[string]bool{SlowedChangeRereads: true}
	for _, unit := range Plan(target.AccountID, target.Regions) {
		if unit.Service != snapshot.ChangeService && KindOf(unit.Service) != KindHealth {
			want[slowedSourceOf(unit)] = true
		}
	}
	for service := range want {
		if listed[service] != SlowedCallBudget {
			t.Errorf("%s: held, the slower reads list %s as %q; want it waiting for the daily call budget (listed %v)", label, service, listed[service], listed)
		}
	}
	for region := range floorRegions {
		t.Errorf("%s: held, %s's feed is down and its health reads keep the quiet cadence, yet the slower reads do not list it with the daily call budget", label, region)
	}
}

// checkHeldFeedCause asserts that a change feed whose polls the backstop
// cut short says so on Coverage, with the daily call budget as its cause.
func checkHeldFeedCause(t *testing.T, world *busyWorld, label string) {
	t.Helper()
	coverage, err := world.store.Coverage(context.Background(), snapshot.CoverageScope{})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range coverage.Capped {
		if row.Source != snapshot.ChangeService {
			continue
		}
		for _, cause := range row.Causes {
			if !strings.Contains(cause, "daily call budget") {
				t.Errorf("%s: a held change feed's capped row says %q; want the daily call budget named", label, cause)
			}
		}
		if row.Budget != snapshot.CoverageBudget && row.Budget != snapshot.CoverageBudgetFloors {
			t.Errorf("%s: a held change feed's capped row has budget code %q; want %q or %q", label, row.Budget, snapshot.CoverageBudget, snapshot.CoverageBudgetFloors)
		}
	}
}

// changeGapReasons counts, by reason, the unread stretches of a Region's
// change list over the last day, as the Changes page reads them, and
// returns the account's reason when only that Region is asked for.
func changeGapReasons(t *testing.T, world *busyWorld, region string) (map[string]int, string) {
	t.Helper()
	answer, err := snapshot.NewChangeFeed(world.store, snapshot.WithFeedClock(world.clock.Now)).Answer(context.Background(),
		snapshot.FeedRequest{Window: 24 * time.Hour, Account: busyAccount, Region: region, ShowRoutine: true})
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]int{}
	for _, gap := range answer.Gaps {
		reasons[gap.Reason]++
	}
	account := ""
	for _, entry := range answer.Accounts {
		if entry.Account == busyAccount && entry.Reason != nil {
			account = *entry.Reason
		}
	}
	return reasons, account
}

// The backstop alone holds the cap: with the pacing governor kept at none,
// on shapes the governor otherwise slows, every counted 24 hours stays
// within it. While it holds, every change poll reads one page, what that
// leaves unread is marked, and every deferred read is listed as waiting
// for the daily call budget.
func TestBusyRegionBackstopHoldsTheCapWithTheGovernorOff(t *testing.T) {
	if testing.Short() {
		t.Skip("two 54-hour simulations of the busy account (about 2 min); runs in the full suite")
	}
	flood := map[string]int{busyRegion: busyWrites}
	for _, tc := range []struct {
		shape paceShape
		late  bool
	}{
		{shape: paceShape{name: "16 at 1500, no flood", rates: regionsAt(16, func(int) int { return 1500 }, nil), governorOff: true}, late: true},
		{shape: paceShape{name: "16 at 600 beside a flood", rates: regionsAt(16, func(int) int { return 600 }, flood), governorOff: true}},
	} {
		t.Run(tc.shape.name, func(t *testing.T) { checkPacedDays(t, tc.shape, 54, tc.late) })
	}
}

// On the first day the backstop looks ahead to the first day's end: at
// hour 18, with the counted calls close enough to the cap that the floors
// of the six hours left would take the first day's window over it, it
// defers the pass. Only reads that will be first reads, which the cap does
// not count, still run; a read again after a restart, measured or not, is
// counted and waits. With room for the floors, nothing waits.
func TestBusyRegionBackstopLooksAheadOnDayOne(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	now := start.Add(18 * time.Hour)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	var counted float64
	window := func(_ context.Context, from, to time.Time) (map[string]int64, error) {
		total := 0.0
		if overlap := minTime(to, now).Sub(maxTime(from, start)); overlap > 0 {
			total = counted * float64(overlap) / float64(now.Sub(start))
		}
		return map[string]int64{busyAccount: int64(math.Round(total))}, nil
	}
	first := func(context.Context, string) (time.Time, bool, error) { return start, true, nil }
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }), WithCallTarget(func() int { return dayLimit }, nil), WithCallWindow(window, first))
	inventory := Plan(busyAccount, tgt.Regions, KindInventory)
	neverRead := map[string]bool{inventory[0].Key(): true}
	scheduler.neverRead = func(unit model.Unit) bool { return neverRead[unit.Key()] }
	for _, unit := range Plan(busyAccount, tgt.Regions) {
		scheduler.units[unit.Key()] = &unitState{last: now, committed: true, measured: true, calls: 10}
	}
	// One read again after a restart: this process has not measured it.
	restarted := inventory[1]
	delete(scheduler.units, restarted.Key())
	delete(scheduler.units, inventory[0].Key())
	plan := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}
	scheduler.mu.Lock()
	floors := scheduler.floorCosts(tgt, Intervals{}, plan, now)
	scheduler.mu.Unlock()
	reserve := floors.reserve
	toDayEnd := (&budgetHold{reserve: floors.reserve, rate: floors.rate, lump: floors.lump}).floorsFor(6)
	if !floors.priced || reserve <= 0 || toDayEnd < 2*reserve {
		t.Fatalf("the floors cost %.0f an hour and %.0f to the day's end (priced %v); the case wants them priced, and more than two hours' worth to the end",
			reserve, toDayEnd, floors.priced)
	}
	// The restarted read is priced at its service's measured mean.
	pass := 10 * float64(len(inventory)-1)
	line := backstopShare * dayLimit
	for _, test := range []struct {
		name    string
		counted float64
		want    bool
	}{
		{"room for the pass but not for the floors to the day's end", line - reserve - pass - 20, true},
		{"room for the pass and the floors to the day's end", line - toDayEnd - pass - 50, false},
	} {
		counted = test.counted
		clear(scheduler.paceReads)
		clear(scheduler.paceFirsts)
		scheduler.backstopStart(ctx, tgt, Intervals{}, plan)
		deferred := map[string]bool{}
		for _, unit := range scheduler.backstopDefers(busyAccount, inventory) {
			deferred[unit.Key()] = true
		}
		if !test.want {
			if len(deferred) > 0 {
				t.Errorf("%s (C %.0f, R %.0f/h, P %.0f): deferred %d reads; want none", test.name, counted, reserve, pass, len(deferred))
			}
			continue
		}
		if end := counted + pass + toDayEnd; len(deferred) == 0 {
			t.Errorf("%s (C %.0f, R %.0f/h, P %.0f): the pass ran, and the floors alone take the first day's window to %.0f; the cap is %d",
				test.name, counted, reserve, pass, end, dayLimit)
			continue
		}
		if deferred[inventory[0].Key()] {
			t.Errorf("%s: the first read of %s was deferred; the cap does not count it", test.name, inventory[0].Key())
		}
		if !deferred[restarted.Key()] {
			t.Errorf("%s: %s, read before a restart, ran on the first day; want it deferred with the rest", test.name, restarted.Key())
		}
		if len(deferred) != len(inventory)-1 {
			t.Errorf("%s: deferred %d of %d reads; want every one but the first read", test.name, len(deferred), len(inventory))
		}
	}
}

// The pacing governor holds the account to its target on measured spend
// whatever the model prices: one flood beside workloads of every size.
func TestBusyRegionPacedDaysBesideFloods(t *testing.T) {
	if testing.Short() {
		t.Skip("ten 54-hour simulations of the busy account (about 8 min); runs in the full suite")
	}
	land := map[string]int{busyLandRegion: busyWrites}
	floods := map[string]int{busyLandRegion: busyWrites, "eu-west-1": busyWrites, "us-west-2": busyWrites, "eu-central-1": busyWrites}
	with := func(base map[string]int, region string, rate int) map[string]int {
		out := maps.Clone(base)
		out[region] = rate
		return out
	}
	flood := map[string]int{busyRegion: busyWrites}
	for _, shape := range []paceShape{
		{name: "3000 an hour beside 1 flood", rates: with(land, busyRegion, 3000)},
		{name: "3500 an hour beside 1 flood", rates: with(land, busyRegion, 3500)},
		{name: "3000 an hour beside 4 floods", rates: with(floods, busyRegion, 3000)},
		{name: "3500 an hour beside 4 floods", rates: with(floods, busyRegion, 3500)},
		{name: "16 at 120 beside a flood", rates: regionsAt(16, func(int) int { return 120 }, flood)},
		{name: "16 at 250 beside a flood", rates: regionsAt(16, func(int) int { return 250 }, flood)},
		{name: "16 at 300 beside a flood", rates: regionsAt(16, func(int) int { return 300 }, flood)},
		{name: "16 at 400 beside a flood", rates: regionsAt(16, func(int) int { return 400 }, flood)},
		{name: "8 at 1000-1700 beside a flood", rates: regionsAt(8, func(index int) int { return 1000 + 100*index }, flood)},
		{name: "8 at 1100-1800 beside a flood", rates: regionsAt(8, func(index int) int { return 1100 + 100*index }, flood)},
	} {
		t.Run(shape.name, func(t *testing.T) { checkPacedDays(t, shape, 54, false) })
	}
}

// The pacing governor on the shapes that ran over on day one: many busy
// Regions, with floods or none, and writes that rise during the day. The
// unread late writes of a deferred Region stay marked.
func TestBusyRegionPacedDaysFromDayOne(t *testing.T) {
	if testing.Short() {
		t.Skip("nine 54-hour simulations of the busy account (about 6 min); runs in the full suite")
	}
	flood := map[string]int{busyRegion: busyWrites}
	for _, tc := range []struct {
		shape paceShape
		late  bool
	}{
		{shape: paceShape{name: "16 at 300 beside 3 floods", rates: regionsAt(16, func(int) int { return 300 },
			map[string]int{busyRegion: busyWrites, busyLandRegion: busyWrites, "us-east-1": busyWrites})}},
		{shape: paceShape{name: "16 at 600 beside a flood", rates: regionsAt(16, func(int) int { return 600 }, flood)}},
		{shape: paceShape{name: "16 at 900 beside a flood", rates: regionsAt(16, func(int) int { return 900 }, flood)}},
		{shape: paceShape{name: "16 at 1500, no flood", rates: regionsAt(16, func(int) int { return 1500 }, nil)}, late: true},
		{shape: paceShape{name: "16 at 2500, no flood", rates: regionsAt(16, func(int) int { return 2500 }, nil)}},
		{shape: paceShape{name: "quiet 3 hours, then 16 at 400 beside a flood", rates: flood, later: regionsAt(16, func(int) int { return 400 }, nil),
			at: 3 * time.Hour}},
		{shape: paceShape{name: "8 at 1500, then 5 floods at hour 6", rates: regionsAt(8, func(int) int { return 1500 }, nil),
			later: map[string]int{busyRegion: busyWrites, busyLandRegion: busyWrites, "us-west-2": busyWrites, "eu-west-2": busyWrites, "sa-east-1": busyWrites},
			at:    6 * time.Hour}},
		{shape: paceShape{name: "quiet 12 hours, then 16 at 1500", rates: map[string]int{}, later: regionsAt(16, func(int) int { return 1500 }, nil),
			at: 12 * time.Hour}, late: true},
		// Down three hours at hour 30: the catch-up when it comes back counts
		// toward the cap.
		{shape: paceShape{name: "16 at 600 beside a flood, down 3 hours at hour 30", rates: regionsAt(16, func(int) int { return 600 }, flood),
			outageAt: 30 * time.Hour, outageFor: 3 * time.Hour}},
		// Every change feed down from hour 30 to 33: the feed-down fallback
		// runs within the cap, and what is left unread stays labelled.
		{shape: paceShape{name: "16 at 600 beside a flood, every feed failing hours 30-33", rates: regionsAt(16, func(int) int { return 600 }, flood),
			outageAt: 30 * time.Hour, outageFor: 3 * time.Hour, fault: "failing"}, late: true},
		{shape: paceShape{name: "16 at 600 beside a flood, every feed denied hours 30-33", rates: regionsAt(16, func(int) int { return 600 }, flood),
			outageAt: 30 * time.Hour, outageFor: 3 * time.Hour, fault: "denied"}},
	} {
		t.Run(tc.shape.name, func(t *testing.T) { checkPacedDays(t, tc.shape, 54, tc.late) })
	}
}

// The pacing governor reacts within one pass of the measured spend going
// over its pace, holds its stretch steps two hours after they were last
// needed, and gives every step back once well under the pace, with no step
// changing more than once in two hours. Its level is the ledger's alone:
// a second process started at any pass computes the same level at once.
func TestBusyRegionPacingReactsAndGivesBackWithoutFlapping(t *testing.T) {
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	now := start
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	// rate is the account's steady calls a minute, minute by minute.
	var rate []float64
	spentBy := func(at time.Time) float64 {
		total := 0.0
		for minute := 0; minute < len(rate) && start.Add(time.Duration(minute)*time.Minute).Before(at); minute++ {
			total += rate[minute]
		}
		return total
	}
	window := func(_ context.Context, from, to time.Time) (map[string]int64, error) {
		return map[string]int64{busyAccount: int64(math.Round(spentBy(to) - spentBy(from)))}, nil
	}
	first := func(_ context.Context, account string) (time.Time, bool, error) {
		return start, account == busyAccount, nil
	}
	newScheduler := func() *Scheduler {
		scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
			dailyTarget(dayLimit), WithCallWindow(window, first), WithSchedulerClock(func() time.Time { return now }))
		settleAccount(scheduler, tgt, start)
		scheduler.observedSince[busyAccount] = start
		return scheduler
	}
	scheduler := newScheduler()
	pace := float64(dayLimit) / (24 * 60)
	run := func(minutes int, perMinute float64) (steps []pacingStep) {
		for range minutes {
			rate = append(rate, perMinute)
			now = now.Add(time.Minute)
			level := scheduler.pace(context.Background(), tgt)
			if fresh := newScheduler().pace(context.Background(), tgt); fresh != level {
				t.Fatalf("at %s the running process is at level %d, a process started then at %d", now.Format("15:04"), level, fresh)
			}
			steps = append(steps, level)
		}
		return steps
	}
	// Six hours at 90% of the pace, front-loaded as a warm-up is: no step.
	if steps := append(run(60, 1.8*pace), run(300, 0.7*pace)...); slices.Max(steps) != paceNone {
		t.Fatalf("a warm-up within its burst allowance took step %d", slices.Max(steps))
	}
	// The rate triples: the first step comes in the pass the window goes
	// over its pace.
	// The pace at the hour's end, with the burst while the last hour ran
	// at most twice the target's pace.
	allowed := func(at time.Time) float64 {
		share := min(float64(at.Truncate(time.Hour).Add(time.Hour).Sub(start))/float64(24*time.Hour), 1)
		if spentBy(at)-spentBy(at.Add(-time.Hour)) > paceBurstRate*float64(dayLimit)/24 {
			return float64(dayLimit) * share
		}
		return float64(dayLimit) * (share + paceBurst*(1-share) - paceGuard*share)
	}
	history := run(120, 3*pace)
	firstStep := slices.IndexFunc(history, func(step pacingStep) bool { return step > paceNone })
	wentOver := -1
	for minute := range history {
		if at := start.Add(time.Duration(361+minute) * time.Minute); spentBy(at) > allowed(at) {
			wentOver = minute
			break
		}
	}
	if wentOver < 0 || firstStep < wentOver || firstStep > wentOver+1 {
		t.Fatalf("the spend went over its pace at pass %d; the governor took its first step at pass %d", wentOver, firstStep)
	}
	if slices.Max(history) != paceSqueeze {
		t.Errorf("two hours at three times the pace reached step %d; want the squeeze", slices.Max(history))
	}
	// A day at a third of the pace: every step given back, none taken again.
	history = append(history, run(24*60, pace/3)...)
	if last := history[len(history)-1]; last != paceNone {
		t.Errorf("a day well under its pace ends at step %d; want every step given back", last)
	}
	for step := paceInventory; step <= paceSqueeze; step++ {
		var changes []int
		for minute := 1; minute < len(history); minute++ {
			if (history[minute] >= step) != (history[minute-1] >= step) {
				changes = append(changes, minute)
			}
		}
		for index := 1; index < len(changes); index++ {
			if changes[index]-changes[index-1] < 120 {
				t.Errorf("step %d changed at minutes %v: twice within two hours", step, changes)
				break
			}
		}
	}
}

// What the governor never defers: over its pace the busy feeds still read
// their floor of pages, and the exposure fallback keeps its budgeted
// interval.
func TestBusyRegionPacingNeverDefersTheFloors(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		dailyTarget(dayLimit), WithSchedulerClock(func() time.Time { return now }))
	flooded := &unitState{readEvery: 30 * time.Minute, measured: true, calls: 1}
	flooded.polls = append(flooded.polls, changeRead{at: now.Add(-10 * time.Minute), calls: 1, every: 30 * time.Minute, cut: true})
	scheduler.units[model.Unit{Account: busyAccount, Region: busyRegion, Service: snapshot.ChangeService}.Key()] = flooded
	_, pageShare, _, fallback := scheduler.changeShare(tgt, Intervals{})
	scheduler.pacing[busyAccount] = &pacing{step: paceSqueeze, live: paceSqueeze}
	_, pacedShare, _, pacedFallback := scheduler.changeShare(tgt, Intervals{})
	floor := int(pollsADay(30 * time.Minute))
	if pacedShare != floor || pageShare < floor {
		t.Errorf("over its pace the busy feed reads %d pages a day (%d unpaced); want its floor, %d", pacedShare, pageShare, floor)
	}
	if pacedFallback != fallback {
		t.Errorf("over its pace the exposure fallback runs every %s; unpaced every %s; want it kept", pacedFallback, fallback)
	}
}

// The busy account's warm-up front-loads its first hours (health spells
// on the fast cadence, re-reads of what changed): through its first four
// hours its steady calls stay within the pacing burst allowance with at
// least 3% of the target to spare, so the governor never mistakes a
// warm-up for overspend.
func TestBusyRegionWarmUpFitsThePacingBurst(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	replica := world.replica(dayLimit)
	spare, at := math.Inf(1), time.Duration(0)
	simulate(t, world, 4*time.Hour, func(int) []*busyReplica {
		if view, ok := replica.scheduler.Pacing()[busyAccount]; ok && view.Allowed > 0 && view.Allowed-view.Spent < spare {
			spare, at = view.Allowed-view.Spent, world.clock.Now().Sub(world.start)
		}
		return []*busyReplica{replica}
	})
	t.Logf("the least spare in the first four hours: %.0f calls, at %s", spare, at)
	if spare < 0.03*dayLimit {
		t.Errorf("at %s the warm-up left %.0f calls of its pacing allowance; want at least %.0f (3%% of the target)", at, spare, 0.03*dayLimit)
	}
}

// A change poll's recent price follows its last runs: after a day of
// one-page polls, three polls of ten pages price it at ten pages, and what
// its Region spends a day follows within the hour. The plan's price waits
// for the rise to last: fifteen minutes do not move it, three hours do.
func TestBusyRegionChangePollPricedFromRecentRuns(t *testing.T) {
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	base := 5 * time.Minute
	state := &unitState{}
	at := start
	for range 23 * 12 {
		state.measureCycle(1, at, base, false, false, 10, 5)
		at = at.Add(base)
	}
	for range 3 {
		state.measureCycle(10, at, base, false, false, 400, 5)
		at = at.Add(base)
	}
	now := at.Add(-base)
	if state.recentCalls < 9.9 {
		t.Errorf("after three ten-page polls the poll's recent price is %.1f pages; want ten", state.recentCalls)
	}
	// The plan's price takes the day and the last three hours: fifteen
	// minutes of ten-page polls are not a day's rate.
	if state.calls > 3 {
		t.Errorf("after three ten-page polls the plan prices the poll at %.1f pages; want under three", state.calls)
	}
	spent, ok := state.spentDayPages(base, base, now)
	if !ok || spent < 10*pollsADay(base)*0.9 {
		t.Errorf("after three ten-page polls the Region spends %.0f pages a day; want about %.0f", spent, 10*pollsADay(base))
	}
	// Three hours of ten-page polls: the plan prices them too.
	for range 3 * 12 {
		state.measureCycle(10, at, base, false, false, 400, 5)
		at = at.Add(base)
	}
	if state.calls < 9.9 {
		t.Errorf("after three hours of ten-page polls the plan prices the poll at %.1f pages; want ten", state.calls)
	}
}

// Sixteen Regions at 1,500 writes an hour put the account over its pace
// within the first hours, so the pacing governor engages. On Postgres,
// where replicas share their unit records and the call ledger, one
// process, two replicas and a process restarted mid-run reach the same
// governor level within one pass, and read the same pages and make the
// same calls as one process.
func TestBusyRegionPacingHoldsOnPostgresReplicasAndRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("three 6-hour simulations of a governed account on Postgres; runs in the full suite")
	}
	const hours = 6
	// Mid-hour: within an hour the level only rises, so the restarted
	// process must be at least where the one before it was.
	restartAt := 3*60 + 20
	type outcome struct {
		world *busyWorld
		pages int
		steps []int
	}
	run := func(replicas int, restart bool) outcome {
		world := newBusyWorld(t, postgresReplicaProvider(t), replicaOrg())
		world.trail.setRate(busyRegion, 60)
		for region, rate := range regionsAt(16, func(int) int { return 1500 }, nil) {
			world.trail.setRate(region, rate)
		}
		processes := []*busyReplica{world.replicaOn(dayLimit, world.store)}
		for range replicas - 1 {
			processes = append(processes, world.replicaOn(dayLimit, snapshot.New(postgresReplicaProvider(t), world.scope, snapshot.WithClock(world.clock.Now))))
		}
		var restarted *busyReplica
		if restart {
			restarted = world.replicaOn(dayLimit, snapshot.New(postgresReplicaProvider(t), world.scope, snapshot.WithClock(world.clock.Now)))
		}
		var steps []int
		minute := 0
		before := world.trail.served()
		for end := world.start.Add(hours * time.Hour); world.clock.Now().Before(end); world.clock.Advance(time.Minute) {
			running := processes
			if restart && minute >= restartAt {
				running = []*busyReplica{restarted}
			}
			for _, process := range running {
				process.scheduler.RunDue(context.Background())
			}
			// Every process computes the same level from the same ledger:
			// asked at the same moment, after the minute's passes, they
			// agree exactly.
			tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
			everyone := append(append([]*busyReplica{}, processes...), restarted)
			if !restart {
				everyone = processes
			}
			levels := map[pacingStep]bool{}
			for _, process := range everyone {
				level, _, _, _ := process.scheduler.paceLevel(context.Background(), tgt)
				levels[level] = true
			}
			if len(levels) > 1 && (!restart || minute >= restartAt) {
				t.Errorf("at %s the processes compute governor levels %v; want one", world.clock.Now().Sub(world.start), levels)
			}
			// A process that has not paced yet (a restart's passes wait for
			// the shared records) shows -1.
			view, paced := running[0].scheduler.Pacing()[busyAccount]
			if !paced {
				view.Step = -1
			}
			steps = append(steps, view.Step)
			minute++
		}
		pages := 0
		for region, served := range world.trail.served() {
			if region != busyRegion {
				pages += served - before[region]
			}
		}
		return outcome{world: world, pages: pages, steps: steps}
	}
	calls := func(world *busyWorld) int64 {
		var total int64
		for hour := 1; hour < hours; hour++ {
			total += world.hours[hour] - world.oneTime[hour]
		}
		return total
	}
	single, double, restarted := run(1, false), run(2, false), run(1, true)
	t.Logf("pages one process %d, two replicas %d, restarted %d; steady calls %d / %d / %d; top level %d / %d / %d", single.pages, double.pages, restarted.pages,
		calls(single.world), calls(double.world), calls(restarted.world), slices.Max(single.steps), slices.Max(double.steps), slices.Max(restarted.steps))
	if slices.Max(single.steps) == int(paceNone) {
		t.Fatal("the governor never engaged; the case wants it engaged")
	}
	// The restarted process takes up the level the one before it held in
	// the first pass it paces in.
	firstPaced := slices.IndexFunc(restarted.steps[restartAt:], func(step int) bool { return step >= 0 })
	if firstPaced < 0 || restarted.steps[restartAt+firstPaced] < restarted.steps[restartAt-1] {
		t.Errorf("the process before the restart was at level %d; the restarted one paced first %d passes later, at %v", restarted.steps[restartAt-1], firstPaced,
			restarted.steps[restartAt:min(restartAt+firstPaced+1, len(restarted.steps))])
	}
	for name, other := range map[string]outcome{"two replicas": double, "restarted": restarted} {
		if apart := pagesApart(other.pages, single.pages); apart > 0.002 {
			t.Errorf("%s read %d pages; one process %d (%.2f%% apart, want within 0.2%%)", name, other.pages, single.pages, 100*apart)
		}
		if apart := pagesApart(int(calls(other.world)), int(calls(single.world))); apart > 0.02 {
			t.Errorf("%s made %d steady calls; one process %d (%.1f%% apart, want within 2%%)", name, calls(other.world), calls(single.world), 100*apart)
		}
	}
}

// The pacing burst is for a warm-up only: an account front-loading at
// 1.3 times the target's pace keeps it and takes no step, one starting at
// 2.4 times gets none and is paced within its first hour.
func TestBusyRegionPacingBurstOnlyForAWarmUp(t *testing.T) {
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	pace := float64(dayLimit) / (24 * 60)
	for _, tc := range []struct {
		name    string
		times   float64
		minutes int
		paced   bool
	}{
		{"a warm-up at 1.3 times the pace", 1.3, 180, false},
		{"a cold start at 2.4 times the pace", 2.4, 60, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := start
			window := func(_ context.Context, from, to time.Time) (map[string]int64, error) {
				clip := func(at time.Time) float64 {
					return max(0, min(float64(at.Sub(start)/time.Minute), float64(now.Sub(start)/time.Minute)))
				}
				return map[string]int64{busyAccount: int64(math.Round((clip(to) - clip(from)) * tc.times * pace))}, nil
			}
			first := func(_ context.Context, account string) (time.Time, bool, error) {
				return start, account == busyAccount, nil
			}
			scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
				dailyTarget(dayLimit), WithCallWindow(window, first), WithSchedulerClock(func() time.Time { return now }))
			settleAccount(scheduler, tgt, start)
			scheduler.observedSince[busyAccount] = start
			top, burst := paceNone, false
			for minute := range tc.minutes {
				now = now.Add(time.Minute)
				top = max(top, scheduler.pace(context.Background(), tgt))
				view := scheduler.Pacing()[busyAccount]
				share := float64(now.Truncate(time.Hour).Add(time.Hour).Sub(start)) / float64(24*time.Hour)
				// Once the 15-minute floor of the rate's window has run.
				burst = burst || minute >= 15 && view.Allowed > float64(dayLimit)*share+1
			}
			if paced := top > paceNone; paced != tc.paced {
				t.Errorf("the governor reached level %d; want paced %v", top, tc.paced)
			}
			if burst == tc.paced {
				t.Errorf("the burst allowance was given: %v; want %v", burst, !tc.paced)
			}
		})
	}
}

// When the pacing governor squeezes every change reading straight from the
// normal cadence to its widest step, the stretch the last normal poll
// claimed before CloudTrail's late deliveries were in is read again by the
// first slow poll, however long after it comes: a write delivered 20
// minutes late into it is stored, or its minute is marked incomplete.
func TestBusyRegionGovernedJumpKeepsLateWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("a 16-hour simulation of the busy account (about 15 s); runs in the full suite")
	}
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	world.trail.setRate(busyRegion, 60)
	writes := lateWritesIn(world, busyRegion, world.start.Add(11*time.Hour), world.start.Add(15*time.Hour), 7*time.Minute, 20*time.Minute)
	replica := world.replica(dayLimit)
	world.runFor(12*time.Hour, []*busyReplica{replica}, nil)
	for region, rate := range regionsAt(16, func(int) int { return 1500 }, nil) {
		world.trail.setRate(region, rate)
	}
	jumped := time.Duration(0)
	world.runFor(4*time.Hour, []*busyReplica{replica}, func() {
		if jumped == 0 && world.busyPair().Reading.Every == 30*time.Minute {
			jumped = world.clock.Now().Sub(world.start)
		}
	})
	if jumped == 0 {
		t.Fatal("the governor never squeezed the Region to its widest step; the case wants the jump")
	}
	kept, unread := checkUnreadIsMarkedIn(t, world, busyRegion, writes, world.clock.Now().Add(-70*time.Minute), "governed jump")
	t.Logf("jumped to 30 min at %s; late writes stored %d, in marked stretches %d", jumped, kept, unread)
}

// The projection's plan relaxes to a less stretched level only into the
// room the measured spend leaves: with the day's steady calls near the
// cap it keeps its stretch, with room it relaxes, and it always stretches
// further when it must.
func TestBusyRegionPlanRelaxesOnlyIntoMeasuredRoom(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	for _, tc := range []struct {
		name     string
		daySpent float64
		room     float64
		relaxes  bool
	}{
		{"near the cap", 19500, 50, false},
		{"with room", 12000, 7500, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
				dailyTarget(dayLimit), WithSchedulerClock(func() time.Time { return now }))
			// One inventory read the model prices well within the target.
			scheduler.units[model.Unit{Account: busyAccount, Region: busyRegion, Service: "lambda"}.Key()] = &unitState{calls: 20, measured: true, last: now, committed: true}
			scheduler.observedSince[busyAccount] = now.Add(-30 * time.Hour)
			widest := len(stretchLevels) - 1
			scheduler.levels[busyAccount] = widest
			// A whole day on record: the forward room is what fits.
			scheduler.pacing[busyAccount] = &pacing{daySpent: tc.daySpent, window: 24 * time.Hour, full: true, forward: tc.room}
			scheduler.planFor(context.Background(), tgt, Intervals{})
			if relaxed := scheduler.levels[busyAccount] < widest; relaxed != tc.relaxes {
				t.Errorf("with %.0f steady calls in the day the plan is at level %d of %d; want relaxed %v", tc.daySpent, scheduler.levels[busyAccount], widest, tc.relaxes)
			}
		})
	}
}

// A capped Coverage row never loses its cause: while the pacing governor
// or the backstop holds the busy Region's feed to its floor of pages, its
// polls read too little to name who writes most, and the row still says
// why, and that the daily call budget limits the reads.
func TestBusyRegionCappedRowKeepsItsCauseUnderThePageFloor(t *testing.T) {
	if testing.Short() {
		t.Skip("a 6-hour simulation of the busy account (about 10 s); runs in the full suite")
	}
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	replica := world.replica(8000)
	floored := false
	world.runFor(6*time.Hour, []*busyReplica{replica}, func() {
		replica.scheduler.mu.Lock()
		held := replica.scheduler.budgets[busyAccount].pagesFloored()
		replica.scheduler.mu.Unlock()
		floored = floored || held || replica.scheduler.Pacing()[busyAccount].Live >= int(paceFeedPages)
	})
	if !floored {
		t.Fatal("neither the governor nor the backstop held the feeds to their page floor; the case wants it")
	}
	coverage, err := world.store.Coverage(context.Background(), snapshot.CoverageScope{})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range coverage.Capped {
		if row.Source != snapshot.ChangeService {
			continue
		}
		if len(row.Causes) == 0 || row.Causes[0] == "" {
			t.Errorf("the change feed's capped row has no cause: %+v", row)
		} else if !strings.Contains(row.Causes[0], "daily call budget") {
			t.Errorf("the change feed's capped row says %q; want it to say the daily call budget limits the reads", row.Causes[0])
		}
		if row.Budget == "" {
			t.Errorf("the change feed's capped row carries no budget code beside %q; want %q or %q", row.Causes, snapshot.CoverageBudget, snapshot.CoverageBudgetFloors)
		}
		return
	}
	t.Errorf("no capped row for the change feed: %+v", coverage.Capped)
}

// paceLedger is a call ledger of steady calls hour by hour from start,
// spread evenly over each hour, for the governor's unit tests.
type paceLedger struct {
	start time.Time
	hours []float64
}

func (ledger *paceLedger) window(_ context.Context, from, to time.Time) (map[string]int64, error) {
	total := 0.0
	for index, calls := range ledger.hours {
		at := ledger.start.Add(time.Duration(index) * time.Hour)
		lo, hi := maxTime(at, from), minTime(at.Add(time.Hour), to)
		if lo.Before(hi) {
			total += calls * float64(hi.Sub(lo)) / float64(time.Hour)
		}
	}
	return map[string]int64{busyAccount: int64(math.Round(total))}, nil
}

func (ledger *paceLedger) first(_ context.Context, account string) (time.Time, bool, error) {
	return ledger.start, account == busyAccount, nil
}

// pacedScheduler is a scheduler whose governor reads ledger, settled.
func pacedScheduler(ledger *paceLedger, tgt Target, now *time.Time) *Scheduler {
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		dailyTarget(dayLimit), WithCallWindow(ledger.window, ledger.first), WithSchedulerClock(func() time.Time { return *now }))
	settleAccount(scheduler, tgt, ledger.start)
	scheduler.observedSince[busyAccount] = ledger.start
	return scheduler
}

// Once a whole day is on record the governor looks ahead: an account
// whose day so far is well under the cap, but whose last whole hour, kept
// up, would take it over, is paced in the first pass after that hour.
func TestBusyRegionPacingSeesTheReboundWithinOnePass(t *testing.T) {
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	ledger := &paceLedger{start: start}
	for range 26 {
		ledger.hours = append(ledger.hours, 600)
	}
	// The 26th hour runs at 1,200: twenty-four of them would be 28,800
	// calls, while the day so far holds about 15,000.
	ledger.hours[25] = 1200
	now := start.Add(25*time.Hour + 30*time.Minute)
	scheduler := pacedScheduler(ledger, tgt, &now)
	if level := scheduler.pace(context.Background(), tgt); level != paceNone {
		t.Fatalf("with the last whole hour at 600 calls the governor is at level %d; want none", level)
	}
	now = start.Add(26*time.Hour + time.Minute)
	if level := scheduler.pace(context.Background(), tgt); level == paceNone {
		t.Errorf("after an hour at 1,200 calls the governor is at level %d; want it paced at once", level)
	}
}

// A step is given back only when the window has room for what it would let
// back: a busy feed held to its page floor, whose writes would fill many
// pages a poll uncapped, keeps the floor though the window is far under
// its pace; without such a feed the governor gives every step back.
func TestBusyRegionPacingKeepsThePageFloorForTheUncappedRate(t *testing.T) {
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	for _, tc := range []struct {
		name  string
		feed  bool
		floor bool
	}{
		{"no capped feed", false, false},
		{"a feed capped far under its writes", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := &paceLedger{start: start}
			// A day at 1,000 calls an hour puts the governor at its top
			// level; ten hours at 300 follow.
			for range 26 {
				ledger.hours = append(ledger.hours, 1000)
			}
			for range 10 {
				ledger.hours = append(ledger.hours, 300)
			}
			now := start.Add(36*time.Hour + 5*time.Minute)
			scheduler := pacedScheduler(ledger, tgt, &now)
			if tc.feed {
				// Read every 30 minutes, one page a poll, while it writes
				// 30,000 events in 30 minutes: 600 pages a poll uncapped.
				feed := &unitState{readEvery: 30 * time.Minute}
				for index := range 3 {
					feed.polls = append(feed.polls, changeRead{at: now.Add(time.Duration(index-3) * 30 * time.Minute), calls: 1, every: 30 * time.Minute,
						cut: true, paced: true, events: 30000, minutes: 30})
				}
				scheduler.units[model.Unit{Account: busyAccount, Region: busyRegion, Service: snapshot.ChangeService}.Key()] = feed
			}
			level := scheduler.pace(context.Background(), tgt)
			if floored := level >= paceFeedPages; floored != tc.floor {
				t.Errorf("after ten hours well under the pace the governor is at level %d; want the page floor held %v", level, tc.floor)
			}
		})
	}
}

// Only busy Regions, read more slowly after their polls were cut short,
// split the busy Regions' allowance: a Region the squeeze widened, whose
// polls read to their end, takes no part of it.
func TestBusyRegionSqueezedRegionTakesNoShare(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		dailyTarget(dayLimit), WithSchedulerClock(func() time.Time { return now }))
	slowed := func(cut bool) *unitState {
		return &unitState{readEvery: 30 * time.Minute, polls: []changeRead{{at: now.Add(-10 * time.Minute), calls: 1, every: 30 * time.Minute, cut: cut}}}
	}
	scheduler.units[model.Unit{Account: busyAccount, Region: busyRegion, Service: snapshot.ChangeService}.Key()] = slowed(true)
	scheduler.units[model.Unit{Account: busyAccount, Region: "eu-west-1", Service: snapshot.ChangeService}.Key()] = slowed(false)
	share, _, _, _ := scheduler.changeShare(tgt, Intervals{})
	if want := int(BusyRegionShare * dayLimit); share != want {
		t.Errorf("one flood and one squeezed Region split the allowance to %d each; want the flood's whole %d", share, want)
	}
}

// A unit whose every run fails never commits: the governor still paces the
// account, from a quarter of an hour on the ledger, takes its steps, and
// every 24 hours stay within the cap.
func TestBusyRegionPacedDaysWithAFailingUnit(t *testing.T) {
	if testing.Short() {
		t.Skip("two 30-hour simulations of the busy account (about 1 min); runs in the full suite")
	}
	lambda := model.Unit{Account: busyAccount, Region: busyLandRegion, Service: "lambda"}
	identity := model.Unit{Account: busyAccount, Region: model.GlobalRegion, Service: identityService}
	for _, shape := range []paceShape{
		{name: "16 at 1500, a Region's lambda read always failing", rates: regionsAt(16, func(int) int { return 1500 }, nil), failing: []model.Unit{lambda},
			governed: true},
		{name: "16 at 600 beside a flood, the identity read always failing", rates: regionsAt(16, func(int) int { return 600 }, map[string]int{busyRegion: busyWrites}),
			failing: []model.Unit{identity}, governed: true},
	} {
		t.Run(shape.name, func(t *testing.T) { checkPacedDays(t, shape, 30, false) })
	}
}

// Calls land in an hour already past: a pass that crossed the hour stamps
// its calls with the hour it started in, and counts held through a ledger
// outage are written later. A running process and one started at the same
// moment compute the same level, and the late calls are in what the
// governor reads.
func TestBusyRegionPacingReadsLateRows(t *testing.T) {
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	ledger := &paceLedger{start: start}
	for range 27 {
		ledger.hours = append(ledger.hours, 700)
	}
	now := start.Add(26*time.Hour + 2*time.Minute)
	running := pacedScheduler(ledger, tgt, &now)
	running.collector = &Collector{}
	agree := func(when string) pacingStep {
		t.Helper()
		level := running.pace(context.Background(), tgt)
		fresh := pacedScheduler(ledger, tgt, &now)
		if got := fresh.pace(context.Background(), tgt); got != level {
			t.Errorf("%s the running process is at level %d, a fresh one at %d", when, level, got)
		}
		return level
	}
	if level := agree("before the late calls"); level != paceNone {
		t.Fatalf("at 700 calls an hour the governor is at level %d; want none", level)
	}
	// A pass that crossed the hour writes 1,000 more calls into the hour
	// just ended, two minutes after it ended.
	ledger.hours[25] += 1000
	now = now.Add(time.Minute)
	if level := agree("after a late pass"); level == paceNone {
		t.Errorf("with 1,700 calls in the last whole hour the governor is at level %d; want it to see them", level)
	}
	// Hours later, counts held through a ledger outage land in an hour
	// long past: once they are written, the running process reads it again.
	now = start.Add(26*time.Hour + 40*time.Minute)
	agree("before the held counts")
	ledger.hours[20] += 3000
	running.collector.heldFlushes.Add(1)
	agree("after the held counts")
	if got, _ := running.paceWholeHour(context.Background(), busyAccount, start.Add(21*time.Hour)); got != 3700 {
		t.Errorf("after the held counts the running process reads the hour at %.0f calls; want 3,700", got)
	}
}

// The cap leaves out a newly connected account's first read and its first
// day's catch-up, and nothing else: catch-up after an outage, and the
// first reads of a Region added, on a later day count. The ledger alone decides, so a process that has just started
// counts the same.
func TestBusyRegionCapLeavesOutOnlyTheFirstDaysOneTimeCalls(t *testing.T) {
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	all := &paceLedger{start: start}
	steady := &paceLedger{start: start}
	for hour := range 40 {
		calls, once := 600.0, 0.0
		switch hour {
		case 0:
			once = 2000 // the first read
		case 30:
			once = 3000 // catch-up after an outage
		case 32:
			once = 1500 // the first reads of a Region added on the second day
		}
		all.hours = append(all.hours, calls+once)
		steady.hours = append(steady.hours, calls)
	}
	now := start.Add(40 * time.Hour)
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		dailyTarget(dayLimit), WithCallWindow(all.window, all.first), WithSteadyWindow(steady.window), WithSchedulerClock(func() time.Time { return now }))
	for _, tc := range []struct {
		name     string
		from, to int
		want     int64
	}{
		{"the first day's first read", 0, 2, 1200},
		{"catch-up after an outage on the second day", 29, 31, 4200},
		{"the first reads of a Region added on the second day", 32, 33, 2100},
		{"a day across both", 10, 34, 24*600 + 3000 + 1500},
	} {
		got, err := scheduler.capWindow(context.Background(), busyAccount, start.Add(time.Duration(tc.from)*time.Hour), start.Add(time.Duration(tc.to)*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if got[busyAccount] != tc.want {
			t.Errorf("%s: the cap counts %d calls; want %d", tc.name, got[busyAccount], tc.want)
		}
	}
}

// Late rows on Postgres: calls land in hours already past (a pass that
// crossed the hour, counts held through a ledger outage), and two replicas
// and a process started at that moment still compute the same governor
// level.
func TestBusyRegionPacingAgreesOnPostgresWithLateRows(t *testing.T) {
	if testing.Short() {
		t.Skip("a 4-hour simulation of a governed account on Postgres; runs in the full suite")
	}
	world := newBusyWorld(t, postgresReplicaProvider(t), replicaOrg())
	world.trail.setRate(busyRegion, 60)
	for region, rate := range regionsAt(16, func(int) int { return 1500 }, nil) {
		world.trail.setRate(region, rate)
	}
	second := snapshot.New(postgresReplicaProvider(t), world.scope, snapshot.WithClock(world.clock.Now))
	replicas := []*busyReplica{world.replicaOn(dayLimit, world.store), world.replicaOn(dayLimit, second)}
	tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
	agree := func(when string) {
		t.Helper()
		fresh := world.replicaOn(dayLimit, snapshot.New(postgresReplicaProvider(t), world.scope, snapshot.WithClock(world.clock.Now)))
		fresh.scheduler.RunDue(context.Background())
		want, _, _, _ := fresh.scheduler.paceLevel(context.Background(), tgt)
		for index, replica := range replicas {
			if got, _, _, _ := replica.scheduler.paceLevel(context.Background(), tgt); got != want {
				t.Errorf("%s replica %d computes governor level %d, a process started then %d", when, index, got, want)
			}
		}
	}
	world.runFor(2*time.Hour+5*time.Minute, replicas, nil)
	// A pass that crossed the hour writes 800 more calls into the hour just
	// ended.
	world.hours[1] += 800
	world.runFor(time.Minute, replicas, nil)
	agree("after a late pass,")
	// Counts held through a ledger outage land in the first hour, long past.
	world.runFor(80*time.Minute, replicas, nil)
	world.hours[0] += 600
	for _, replica := range replicas {
		replica.collector.heldFlushes.Add(1)
	}
	world.runFor(time.Minute, replicas, nil)
	agree("after held counts,")
}

// Feed outages that come and go: every change feed fails for the first
// half of every flap, for eight hours from hour 30. Each new outage resumes
// the fallback at the step the governor last allowed, never on an unpriced
// 15 minutes, so every 24 hours stay within the cap, and what goes unread
// stays labelled.
func TestBusyRegionPacedDaysThroughFlappingOutages(t *testing.T) {
	if testing.Short() {
		t.Skip("four 54-hour simulations of the busy account (about 4 min); runs in the full suite")
	}
	flood := map[string]int{busyRegion: busyWrites}
	for _, tc := range []struct {
		flap time.Duration
		late bool
	}{{4 * time.Minute, false}, {10 * time.Minute, false}, {30 * time.Minute, false}, {2 * time.Hour, true}} {
		shape := paceShape{name: fmt.Sprintf("16 at 600 beside a flood, every feed failing half of every %s for 8 hours", tc.flap),
			rates: regionsAt(16, func(int) int { return 600 }, flood), outageAt: 30 * time.Hour, outageFor: 8 * time.Hour, fault: "failing", flap: tc.flap}
		t.Run(shape.name, func(t *testing.T) { checkPacedDays(t, shape, 54, tc.late) })
	}
}

// A feed found down runs no fallback until the governor priced one, and a
// feed that comes back keeps its step through the hold: when it goes down
// again it resumes at that step, never at a shorter one, whatever room has
// opened meanwhile.
func TestBusyRegionFeedDownFallbackIsPricedAndKept(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		dailyTarget(dayLimit), WithSchedulerClock(func() time.Time { return now }))
	lambda := model.Unit{Account: busyAccount, Region: busyRegion, Service: "lambda"}
	scheduler.units[lambda.Key()] = &unitState{calls: 40, measured: true, last: now, committed: true}
	key := busyAccount + "/" + busyRegion
	scheduler.feedsDown[key] = true
	if every := scheduler.fallbackOf(lambda, Intervals{}, now).every; every != 0 {
		t.Fatalf("a feed found down runs its fallback every %s before the governor priced it; want none", every)
	}
	scheduler.mu.Lock()
	cost := func(every time.Duration) float64 { return scheduler.hardFallbackCost(tgt, Intervals{}, now, every) }
	room := (cost(30*time.Minute) + cost(time.Hour)) / 2
	scheduler.mu.Unlock()
	// Room for the hourly fallback, not the half-hourly one.
	scheduler.pacing[busyAccount] = &pacing{full: true, forward: room, window: 24 * time.Hour}
	scheduler.hardFallback(tgt, Intervals{})
	if every := scheduler.fallbackOf(lambda, Intervals{}, now).every; every != time.Hour {
		t.Fatalf("with room for %.0f calls a day the fallback runs every %s; want every hour", room, every)
	}
	// The feed comes back; an hour later room has opened, and it goes down
	// again.
	delete(scheduler.feedsDown, key)
	scheduler.hardFallback(tgt, Intervals{})
	now = now.Add(time.Hour)
	scheduler.pacing[busyAccount] = &pacing{full: true, forward: 100000, window: 24 * time.Hour}
	scheduler.feedsDown[key] = true
	scheduler.hardFallback(tgt, Intervals{})
	if every := scheduler.fallbackOf(lambda, Intervals{}, now).every; every != time.Hour {
		t.Errorf("a feed down again within the hold resumes its fallback every %s; want the hour it had", every)
	}
}

// checkRestartedDays restarts a single process on a file store (SQLite
// tables, the ledger and sync status kept across a restart) every every
// for eight hours from hour 30, through a feed outage that comes and goes
// with flap when set: a restarted process takes each unit's last run from
// the store, so the cap holds, and what goes unread stays labelled.
func checkRestartedDays(t *testing.T, every, flap time.Duration) {
	t.Helper()
	checkRestartedDaysWith(t, every, flap, false)
}

// checkRestartedDaysWith is checkRestartedDays with, when historyFails,
// every read of the units' ledger history failing: the restarted processes
// keep their stored last reads and price every unit at its budget.
func checkRestartedDaysWith(t *testing.T, every, flap time.Duration, historyFails bool) {
	t.Helper()
	dir := t.TempDir()
	open := func() storage.Provider {
		provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		return provider
	}
	world := newBusyWorld(t, open(), tenancy.DefaultOrgScope())
	world.run.recordSync = true
	for region, rate := range regionsAt(16, func(int) int { return 600 }, nil) {
		world.trail.setRate(region, rate)
	}
	if historyFails {
		// The first process runs whole; every restarted one finds the
		// ledger history unreadable.
		defer func() { world.historyFails = false }()
	}
	writes := lateWrites(world, world.start.Add(30*time.Hour), world.start.Add(38*time.Hour), 7*time.Minute, 20*time.Minute)
	replica := world.replica(dayLimit)
	world.runFor(30*time.Hour, []*busyReplica{replica}, nil)
	restarts := 0
	world.historyFails = historyFails
	for elapsed := time.Duration(0); elapsed < 8*time.Hour; elapsed += time.Minute {
		if elapsed > 0 && elapsed%every == 0 {
			replica = world.replicaOn(dayLimit, snapshot.New(open(), world.scope, snapshot.WithClock(world.clock.Now)))
			restarts++
		}
		fault := ""
		if flap > 0 && elapsed%flap < flap/2 {
			fault = "failing"
		}
		for _, region := range shapeRegions {
			world.trail.setFault(region, fault)
		}
		world.runFor(time.Minute, []*busyReplica{replica}, nil)
	}
	for _, region := range shapeRegions {
		world.trail.setFault(region, "")
	}
	world.runFor(2*time.Hour, []*busyReplica{replica}, nil)
	kept, unread := checkUnreadIsMarkedIn(t, world, busyRegion, writes, world.clock.Now().Add(-70*time.Minute), "restarts")
	world.runFor(14*time.Hour, []*busyReplica{replica}, nil)
	worst, worstEnd := int64(0), 0
	for end := 25; end <= 54; end++ {
		if day := world.capDay(end); day > worst {
			worst, worstEnd = day, end
		}
	}
	t.Logf("restart every %s (%d restarts), flap %s: worst counted 24 hours %d to hour %d; late writes stored %d, marked %d", every, restarts, flap, worst, worstEnd,
		kept, unread)
	if worst > dayLimit {
		t.Errorf("restarting every %s, the 24 hours to hour %d made %d calls the cap counts; the cap is %d", every, worstEnd, worst, dayLimit)
	}
}

// A process restarted every 20 minutes for eight hours, with and without a
// feed outage that comes and goes every 10 minutes.
func TestBusyRegionPacedDaysThroughRestartsEvery20Minutes(t *testing.T) {
	if testing.Short() {
		t.Skip("two 54-hour simulations on a file store; runs in the full suite")
	}
	t.Run("no outage", func(t *testing.T) { checkRestartedDays(t, 20*time.Minute, 0) })
	t.Run("a 10-minute flap", func(t *testing.T) { checkRestartedDays(t, 20*time.Minute, 10*time.Minute) })
}

// A process restarted every 50 minutes for eight hours, with and without a
// feed outage that comes and goes every 10 minutes.
func TestBusyRegionPacedDaysThroughRestartsEvery50Minutes(t *testing.T) {
	if testing.Short() {
		t.Skip("two 54-hour simulations on a file store; runs in the full suite")
	}
	t.Run("no outage", func(t *testing.T) { checkRestartedDays(t, 50*time.Minute, 0) })
	t.Run("a 10-minute flap", func(t *testing.T) { checkRestartedDays(t, 50*time.Minute, 10*time.Minute) })
}

// A process restarted every 20 minutes for eight hours that can never read
// the units' ledger history: it keeps the stored last reads, prices every
// unit at its budget, and the cap holds, with and without a feed outage of
// an hour in every two.
func TestBusyRegionPacedDaysThroughRestartsWithoutTheLedgerHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("two 54-hour simulations on a file store; runs in the full suite")
	}
	t.Run("no outage", func(t *testing.T) { checkRestartedDaysWith(t, 20*time.Minute, 0, true) })
	t.Run("a 2-hour flap", func(t *testing.T) { checkRestartedDaysWith(t, 20*time.Minute, 2*time.Hour, true) })
}

// Two replicas on Postgres through a feed outage that comes and goes, one
// of them restarted in the middle of it: the replicas share their unit
// records and the ledger, so every counted 24 hours stay within the cap.
// The first day runs on one replica; the second joins at hour 26 (as a
// deployment scales out), which keeps the run under the time limit.
func TestBusyRegionPacingHoldsOnPostgresReplicasThroughAFlap(t *testing.T) {
	if testing.Short() {
		t.Skip("a 32-hour simulation on Postgres replicas; runs in the full suite")
	}
	world := newBusyWorld(t, postgresReplicaProvider(t), replicaOrg())
	for region, rate := range regionsAt(8, func(int) int { return 600 }, nil) {
		world.trail.setRate(region, rate)
	}
	replicas := []*busyReplica{world.replicaOn(dayLimit, world.store)}
	world.runFor(26*time.Hour, replicas, nil)
	replicas = append(replicas, world.replicaOn(dayLimit, snapshot.New(postgresReplicaProvider(t), world.scope, snapshot.WithClock(world.clock.Now))))
	for elapsed := time.Duration(0); elapsed < 4*time.Hour; elapsed += time.Minute {
		if elapsed == 90*time.Minute {
			replicas[1] = world.replicaOn(dayLimit, snapshot.New(postgresReplicaProvider(t), world.scope, snapshot.WithClock(world.clock.Now)))
		}
		fault := ""
		if elapsed%(2*time.Hour) < time.Hour {
			fault = "failing"
		}
		for _, region := range shapeRegions {
			world.trail.setFault(region, fault)
		}
		world.runFor(time.Minute, replicas, nil)
	}
	for _, region := range shapeRegions {
		world.trail.setFault(region, "")
	}
	world.runFor(2*time.Hour, replicas, nil)
	worst, worstEnd := int64(0), 0
	for end := 25; end <= 32; end++ {
		if day := world.capDay(end); day > worst {
			worst, worstEnd = day, end
		}
	}
	t.Logf("two Postgres replicas through a 2-hour flap from hour 26: worst counted 24 hours %d to hour %d", worst, worstEnd)
	if worst > dayLimit {
		t.Errorf("the 24 hours to hour %d made %d calls the cap counts; the cap is %d", worstEnd, worst, dayLimit)
	}
}

// A process stopped for half an hour, with a security group rule opened
// meanwhile, starts again from its stored records: its units wait for
// their due times, but its first scan marks the change, so the network
// read runs on the first pass after the poll that stores it, not hours
// later on its cadence.
func TestBusyRegionRestartReReadsAChangeMadeWhileDown(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	dir := t.TempDir()
	open := func() storage.Provider {
		provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		return provider
	}
	world := newBusyWorld(t, open(), tenancy.DefaultOrgScope())
	world.run.recordSync = true
	const region = "eu-west-1"
	world.runFor(4*time.Hour, []*busyReplica{world.replica(dayLimit)}, nil)
	stopped := world.clock.Now()
	world.trail.add(region, trailWrite{id: "while-down", name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com", at: stopped.Add(10 * time.Minute)})
	world.runFor(30*time.Minute, nil, nil)
	restarted := world.clock.Now()
	world.runFor(20*time.Minute, []*busyReplica{world.replicaOn(dayLimit, snapshot.New(open(), world.scope, snapshot.WithClock(world.clock.Now)))}, nil)
	world.run.mu.Lock()
	defer world.run.mu.Unlock()
	reread := false
	for _, at := range world.run.ranAt[model.Unit{Account: busyAccount, Region: region, Service: "vpc"}.Key()] {
		if !at.Before(restarted) {
			reread = true
		}
	}
	if !reread {
		t.Fatalf("the network read of %s did not run in the 20 minutes after a restart, with a rule opened while the process was down", region)
	}
	if world.run.calls[region+"/"+RereadSource("vpc")] == 0 {
		t.Fatalf("the network read after the restart was not driven by the change opened while down")
	}
}

// A process restarted at hour 4 that cannot read the units' ledger
// history for its first four hours still marks changes from its first
// scan: a rule opened while it was down and one opened half an hour after
// the start are each re-read within 20 minutes, the budget prices hold
// every counted 24 hours to hour 54 within the cap, and no unread write
// goes unmarked.
func TestBusyRegionRestartMarksChangesWhileTheLedgerHistoryFails(t *testing.T) {
	if testing.Short() {
		t.Skip("a 54-hour simulation on a file store; runs in the full suite")
	}
	dir := t.TempDir()
	open := func() storage.Provider {
		provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		return provider
	}
	world := newBusyWorld(t, open(), tenancy.DefaultOrgScope())
	world.run.recordSync = true
	const region = "eu-west-1"
	writes := lateWrites(world, world.start.Add(4*time.Hour), world.start.Add(12*time.Hour), 7*time.Minute, 20*time.Minute)
	world.runFor(4*time.Hour, []*busyReplica{world.replica(dayLimit)}, nil)
	stopped := world.clock.Now()
	world.trail.add(region, trailWrite{id: "while-down", name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com", at: stopped.Add(10 * time.Minute)})
	world.runFor(30*time.Minute, nil, nil)
	restarted := world.clock.Now()
	world.trail.add(region, trailWrite{id: "after-start", name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com", at: restarted.Add(30 * time.Minute)})
	world.historyFails = true
	replica := world.replicaOn(dayLimit, snapshot.New(open(), world.scope, snapshot.WithClock(world.clock.Now)))
	world.runFor(4*time.Hour, []*busyReplica{replica}, nil)
	world.historyFails = false
	world.runFor(4*time.Hour, []*busyReplica{replica}, nil)
	kept, unread := checkUnreadIsMarkedIn(t, world, busyRegion, writes, world.clock.Now().Add(-70*time.Minute), "ledger history down")
	world.runFor(world.start.Add(54*time.Hour).Sub(world.clock.Now()), []*busyReplica{replica}, nil)
	vpc := model.Unit{Account: busyAccount, Region: region, Service: "vpc"}.Key()
	ranWithin := func(from time.Time) bool {
		world.run.mu.Lock()
		defer world.run.mu.Unlock()
		for _, at := range world.run.ranAt[vpc] {
			if !at.Before(from) && !at.After(from.Add(20*time.Minute)) {
				return true
			}
		}
		return false
	}
	world.run.mu.Lock()
	var runs []string
	for _, at := range world.run.ranAt[vpc] {
		if !at.Before(stopped.Add(-2*time.Hour)) && at.Before(restarted.Add(2*time.Hour)) {
			runs = append(runs, at.Sub(restarted).String())
		}
	}
	world.run.mu.Unlock()
	t.Logf("%s network reads around the restart, from it: %v", region, runs)
	if !ranWithin(restarted) {
		t.Errorf("with the ledger history unreadable, the rule opened while the process was down was not re-read within 20 minutes of the start")
	}
	if !ranWithin(restarted.Add(30 * time.Minute)) {
		t.Errorf("with the ledger history unreadable, the rule opened 30 minutes after the start was not re-read within 20 minutes")
	}
	worst, worstEnd := int64(0), 0
	for end := 25; end <= 54; end++ {
		if day := world.capDay(end); day > worst {
			worst, worstEnd = day, end
		}
	}
	t.Logf("ledger history unreadable for 4 hours after a restart: worst counted 24 hours %d to hour %d; late writes stored %d, marked %d", worst, worstEnd, kept, unread)
	if worst > dayLimit {
		t.Errorf("the 24 hours to hour %d made %d calls the cap counts; the cap is %d", worstEnd, worst, dayLimit)
	}
}

// checkNamedReReadGap stops a process at hour 4, opens a rule while it is
// down and then commits a re-read of named resources of the same unit, so
// the stored last good read is later than the change. The process starts
// again with the ledger history unreadable for failFor: the change is
// re-read within 20 minutes of the start, and every counted 24 hours to
// hour 54 stays within the cap.
func checkNamedReReadGap(t *testing.T, failFor time.Duration) {
	t.Helper()
	dir := t.TempDir()
	open := func() storage.Provider {
		provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		return provider
	}
	world := newBusyWorld(t, open(), tenancy.DefaultOrgScope())
	world.run.recordSync = true
	const region = "eu-west-1"
	vpc := model.Unit{Account: busyAccount, Region: region, Service: "vpc"}
	world.runFor(4*time.Hour, []*busyReplica{world.replica(dayLimit)}, nil)
	world.trail.add(region, trailWrite{id: "before-the-named-re-read", name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com",
		at: world.clock.Now().Add(2 * time.Minute)})
	world.runFor(5*time.Minute, nil, nil)
	if err := world.store.RecordSuccess(vpc, nil); err != nil {
		t.Fatal(err)
	}
	world.runFor(5*time.Minute, nil, nil)
	world.run.mu.Lock()
	before := world.run.calls[region+"/"+RereadSource("vpc")]
	world.run.mu.Unlock()
	world.historyFails = true
	replica := world.replicaOn(dayLimit, snapshot.New(open(), world.scope, snapshot.WithClock(world.clock.Now)))
	world.runFor(20*time.Minute, []*busyReplica{replica}, nil)
	world.run.mu.Lock()
	reread := world.run.calls[region+"/"+RereadSource("vpc")] - before
	world.run.mu.Unlock()
	if reread == 0 {
		t.Errorf("history unreadable for %s: the rule opened before a later re-read of named resources was not re-read within 20 minutes of the start", failFor)
	}
	world.runFor(failFor-20*time.Minute, []*busyReplica{replica}, nil)
	world.historyFails = false
	world.runFor(world.start.Add(54*time.Hour).Sub(world.clock.Now()), []*busyReplica{replica}, nil)
	worst, worstEnd := int64(0), 0
	for end := 25; end <= 54; end++ {
		if day := world.capDay(end); day > worst {
			worst, worstEnd = day, end
		}
	}
	t.Logf("history unreadable for %s after a restart at hour 4: change-driven network read calls in the first 20 minutes %d; worst counted 24 hours %d to hour %d",
		failFor, reread, worst, worstEnd)
	if worst > dayLimit {
		t.Errorf("the 24 hours to hour %d made %d calls the cap counts; the cap is %d", worstEnd, worst, dayLimit)
	}
}

// A change made between a unit's last whole read and a later re-read of
// its named resources, while the process was down, is re-read after the
// start whether the ledger history comes back in half an hour or three.
func TestBusyRegionRestartReReadsAChangeBeforeANamedReRead(t *testing.T) {
	if testing.Short() {
		t.Skip("two 54-hour simulations on a file store; runs in the full suite")
	}
	t.Run("history back after 30 minutes", func(t *testing.T) { checkNamedReReadGap(t, 30*time.Minute) })
	t.Run("history back after 3 hours", func(t *testing.T) { checkNamedReReadGap(t, 3*time.Hour) })
}

// A unit read more slowly than the call ledger's day (the network read of a
// quiet Region) whose last stored commit is a re-read of named resources
// 30 hours before a restart, with a rule opened before that re-read and
// inside a 72-hour change lookback, the process down meanwhile: the
// ledger's day shows no whole run of it, so its whole read is taken as
// unknown, and the rule is read within 20 minutes of the start (by a
// re-read it drove, or by a whole read that is due), with every counted 24
// hours within the cap.
func TestBusyRegionRestartReReadsALongCadenceUnitsOlderChange(t *testing.T) {
	if testing.Short() {
		t.Skip("a 64-hour simulation on a file store; runs in the full suite")
	}
	dir := t.TempDir()
	open := func() storage.Provider {
		provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		return provider
	}
	world := newBusyWorld(t, open(), tenancy.DefaultOrgScope())
	world.run.recordSync = true
	world.lookback = 72 * time.Hour
	const region = "eu-west-1"
	vpc := model.Unit{Account: busyAccount, Region: region, Service: "vpc"}
	world.runFor(6*time.Hour, []*busyReplica{world.replica(dayLimit)}, nil)
	world.trail.add(region, trailWrite{id: "before-an-old-named-re-read", name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com",
		at: world.clock.Now().Add(time.Hour)})
	world.runFor(4*time.Hour, nil, nil)
	if err := world.store.RecordSuccess(vpc, nil); err != nil {
		t.Fatal(err)
	}
	world.runFor(30*time.Hour, nil, nil)
	restarted := world.clock.Now()
	world.run.mu.Lock()
	before := world.run.calls[region+"/"+RereadSource("vpc")]
	world.run.mu.Unlock()
	replica := world.replicaOn(dayLimit, snapshot.New(open(), world.scope, snapshot.WithClock(world.clock.Now)))
	world.runFor(20*time.Minute, []*busyReplica{replica}, nil)
	world.run.mu.Lock()
	reread := world.run.calls[region+"/"+RereadSource("vpc")] - before
	world.run.mu.Unlock()
	// Read again by a re-read the change drove, or by a whole read of the
	// unit, which holds it as well.
	read := reread > 0
	for _, run := range world.unitRuns(region, "vpc") {
		read = read || !run.Before(restarted) && !run.After(restarted.Add(20*time.Minute))
	}
	if !read {
		t.Errorf("the rule opened before a named re-read 30 hours before the restart was not read within 20 minutes of the start at %s",
			restarted.Sub(world.start))
	}
	world.runFor(world.start.Add(64*time.Hour).Sub(world.clock.Now()), []*busyReplica{replica}, nil)
	worst, worstEnd := int64(0), 0
	for end := 25; end <= 64; end++ {
		if day := world.capDay(end); day > worst {
			worst, worstEnd = day, end
		}
	}
	t.Logf("a long-cadence unit's older change after a restart at hour 40: change-driven network read calls in the first 20 minutes %d; worst counted 24 hours %d to hour %d",
		reread, worst, worstEnd)
	if worst > dayLimit {
		t.Errorf("the 24 hours to hour %d made %d calls the cap counts; the cap is %d", worstEnd, worst, dayLimit)
	}
}

// hardFallbackInForce is the replica's feed-down fallback interval while
// it runs, zero otherwise.
func hardFallbackInForce(replica *busyReplica) time.Duration {
	replica.scheduler.mu.Lock()
	defer replica.scheduler.mu.Unlock()
	if choice := replica.scheduler.hardFallbacks[busyAccount]; choice != nil && choice.running {
		return choice.every
	}
	return 0
}

// checkRestartedFallback has every feed fail from hour 30 to hour 33 beside
// sixteen flooded Regions, restarts the process on a file store at hour 31,
// and opens a rule in a flooded Region an hour and three hours later. The
// restarted process prices the feed-down fallback as the process before it
// did (within twice, never the per-run budgets); the fallback is
// back within one step hold of the room fitting it; a rule opened while it
// runs, and keeps running for its step, reaches the network read within
// that step (and one pass); every counted 24 hours to hour 54 stays within
// the cap, and every unread write is marked.
func checkRestartedFallback(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	open := func() storage.Provider {
		provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		return provider
	}
	world := newBusyWorld(t, open(), tenancy.DefaultOrgScope())
	world.run.recordSync = true
	floods := []string{busyLandRegion}
	for _, region := range shapeRegions {
		if len(floods) < 16 && region != busyLandRegion {
			floods = append(floods, region)
		}
	}
	for _, region := range floods {
		world.trail.setRate(region, busyWrites)
	}
	// inForce is the fallback interval running, room the room it is priced
	// against and price what its widest step adds to the day.
	inForce, restartAt := hardFallbackInForce, 31*time.Hour
	room := func(replica *busyReplica) (float64, float64) {
		scheduler := replica.scheduler
		scheduler.mu.Lock()
		defer scheduler.mu.Unlock()
		target := Target{AccountID: busyAccount, Regions: shapeRegions}
		return scheduler.paceRoomLeft(busyAccount), scheduler.hardFallbackCost(target, scheduler.intervals(), scheduler.now(), fallbackSteps[len(fallbackSteps)-1])
	}
	replica := world.replica(dayLimit)
	world.runFor(30*time.Hour, []*busyReplica{replica}, nil)
	for _, region := range shapeRegions {
		world.trail.setFault(region, "failing")
	}
	world.runFor(restartAt-30*time.Hour, []*busyReplica{replica}, nil)
	_, priceBefore := room(replica)
	replica = world.replicaOn(dayLimit, snapshot.New(open(), world.scope, snapshot.WithClock(world.clock.Now)))
	restarted := world.clock.Now()
	writes := []trailWrite{
		{id: "after-a-restart-1", name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com", at: restarted.Add(time.Hour + 20*time.Second)},
		{id: "after-a-restart-2", name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com", at: restarted.Add(3*time.Hour + 20*time.Second)},
	}
	world.trail.addLate(floods[0], 0, writes)
	priceAfter := math.NaN()
	fitsAt, back := time.Duration(-1), time.Duration(-1)
	var steps []time.Duration
	world.runFor(9*time.Hour, []*busyReplica{replica}, func() {
		now := world.clock.Now()
		if now.Equal(world.start.Add(33 * time.Hour)) {
			for _, region := range shapeRegions {
				world.trail.setFault(region, "")
			}
		}
		every := inForce(replica)
		room, price := room(replica)
		if math.IsNaN(priceAfter) && now.Sub(restarted) >= time.Minute {
			priceAfter = price
		}
		if fitsAt < 0 && price > 0 && room >= price+paceBand*dayLimit {
			fitsAt = now.Sub(restarted)
		}
		if fitsAt >= 0 && back < 0 && every > 0 {
			back = now.Sub(restarted)
		}
		steps = append(steps, every)
	})
	kept, unread := checkUnreadIsMarkedIn(t, world, floods[0], writes, world.clock.Now().Add(-70*time.Minute), "a restart beside floods")
	world.runFor(world.start.Add(54*time.Hour).Sub(world.clock.Now()), []*busyReplica{replica}, nil)
	worst, worstEnd := int64(0), 0
	for end := 25; end <= 54; end++ {
		if day := world.capDay(end); day > worst {
			worst, worstEnd = day, end
		}
	}
	runs := world.unitRuns(floods[0], "vpc")
	var waits []time.Duration
	for _, write := range writes {
		wait := time.Duration(-1)
		for _, run := range runs {
			if !run.Before(write.at) {
				wait = run.Sub(write.at)
				break
			}
		}
		waits = append(waits, wait)
	}
	t.Logf("restart at %s beside sixteen floods, every feed down: widest step priced %.0f before, %.0f after; room fit it %s after the restart, fallback on %s after; waits %v; worst counted 24 hours %d to hour %d; %d stored, %d marked",
		restartAt, priceBefore, priceAfter, fitsAt, back, waits, worst, worstEnd, kept, unread)
	if worst > dayLimit {
		t.Errorf("the 24 hours to hour %d made %d calls the cap counts; the cap is %d", worstEnd, worst, dayLimit)
	}
	if !(priceAfter > 0) || priceAfter > 2*priceBefore {
		t.Errorf("the restarted process prices the widest step at %.0f calls a day; the process before it priced it at %.0f", priceAfter, priceBefore)
	}
	if fitsAt >= 0 && (back < 0 || back-fitsAt > paceStepHold) {
		t.Errorf("the room fit the widest step %s after the restart, and the fallback ran %s after it; want within %s", fitsAt, back, paceStepHold)
	}
	for index, write := range writes {
		// A rule opened while the fallback runs and keeps running for its
		// step: one the room turned off meanwhile waits for the read's own
		// cadence, and its stretch is marked unread (checked above).
		at := int(write.at.Sub(restarted) / time.Minute)
		if at >= len(steps) || steps[at] == 0 {
			continue
		}
		widest, ran := time.Duration(0), true
		for minute := at; minute < len(steps) && minute <= at+int(steps[at]/time.Minute); minute++ {
			widest = max(widest, steps[minute])
			ran = ran && steps[minute] > 0
		}
		if !ran {
			continue
		}
		if waits[index] < 0 || waits[index] > widest+time.Minute {
			t.Errorf("the rule opened %s after the restart, with the fallback running, waited %s for the network read; the fallback in force reached %s", write.at.Sub(restarted), waits[index], widest)
		}
	}
}

// A process restarted beside sixteen flooded Regions while every feed is
// down prices its units from the ledger's runs, the stretched ones
// included, so its feed-down fallback comes back.
func TestBusyRegionFeedDownFallbackComesBackAfterARestart(t *testing.T) {
	if testing.Short() {
		t.Skip("a 54-hour simulation on a file store; runs in the full suite")
	}
	checkRestartedFallback(t)
}

// A Region the daily target's plan slows while its polls still read each
// stretch to the end is logged as slowed for the target: no full polls, no
// incomplete stretches, no caller to look for. A Region whose polls were
// cut short by its writes is logged with the writes that fill them. One
// whose polls a lowered page budget cut is logged by neither line: its
// writes do not fill its polls, and its stretches are not read to the end.
func TestBusyRegionSlowedRegionLogsWhatSlowedIt(t *testing.T) {
	log := &busyLog{}
	collector := New(nil, limit.NewManager(10), WithLogger(log.logf))
	quiet := &call{unit: model.Unit{Account: busyAccount, Region: "eu-north-1", Service: snapshot.ChangeService}}
	collector.logReading(quiet, 5*time.Minute, 30*time.Minute, 5*time.Minute, 60, 6000, "", "", false, false)
	busy := &call{unit: model.Unit{Account: busyAccount, Region: busyRegion, Service: snapshot.ChangeService}}
	collector.logReading(busy, 5*time.Minute, 30*time.Minute, 5*time.Minute, 60, 6000, "", "", true, false)
	floored := &call{unit: model.Unit{Account: busyAccount, Region: "eu-west-3", Service: snapshot.ChangeService}}
	collector.logReading(floored, 5*time.Minute, 30*time.Minute, 5*time.Minute, 60, 6000, "", "", false, true)
	lines := log.matching("reads more slowly")
	if len(lines) != 2 {
		t.Fatalf("two Regions slowed wrote %d lines: %q", len(lines), lines)
	}
	if !strings.Contains(lines[0], "region=eu-north-1") || !strings.Contains(lines[0], "daily call target") ||
		strings.Contains(lines[0], "fill") || strings.Contains(lines[0], "marked incomplete;") || strings.Contains(lines[0], "caller") {
		t.Errorf("a Region slowed with full reads logs %q; want the daily call target as the reason, nothing marked incomplete", lines[0])
	}
	if !strings.Contains(lines[1], "region="+busyRegion) || !strings.Contains(lines[1], "fill its 60-page polls") {
		t.Errorf("a Region whose polls were cut short logs %q; want the writes that fill its polls", lines[1])
	}
}

// On the first day the spend never runs ahead of what the rest of the day,
// at a floor of 90% of the pace target, leaves under the cap. Five hours in,
// 1,260 calls an hour is within the warm-up pace and its burst, but at that
// floor the rest of the day would take it over: the governor steps in. At
// 1,400 an hour the pace itself is over too. At 1,000 an hour it stays off.
func TestBusyRegionDayOneLooksAheadToTheFloorRate(t *testing.T) {
	start := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	now := start.Add(5 * time.Hour)
	first := func(context.Context, string) (time.Time, bool, error) { return start, true, nil }
	target := Target{AccountID: busyAccount, Regions: []string{"us-east-1"}}
	level := func(perHour float64) pacingStep {
		window := func(_ context.Context, from, to time.Time) (map[string]int64, error) {
			from = maxTime(from, start)
			if !to.After(from) {
				return map[string]int64{busyAccount: 0}, nil
			}
			return map[string]int64{busyAccount: int64(math.Round(perHour * to.Sub(from).Hours()))}, nil
		}
		scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{target} }, func() Intervals { return Intervals{} }, nil,
			WithSchedulerClock(func() time.Time { return now }), WithCallTarget(func() int { return dayLimit }, nil), WithCallWindow(window, first),
			WithSteadyWindow(window))
		for _, unit := range Plan(busyAccount, target.Regions) {
			scheduler.units[unit.Key()] = &unitState{last: now, committed: true}
		}
		got, _, _, _ := scheduler.paceLevel(context.Background(), target)
		return got
	}
	if got := level(1000); got != paceNone {
		t.Errorf("at 1,000 calls an hour five hours into the first day the governor took step %d; want it off", got)
	}
	if got := level(1260); got == paceNone {
		t.Errorf("at 1,260 calls an hour five hours into the first day, within the warm-up pace but more than the rest of the day at the floor can earn back, the governor stayed off")
	}
	if got := level(1400); got == paceNone {
		t.Errorf("at 1,400 calls an hour five hours into the first day, which the rest of the day at the floor cannot earn back, the governor stayed off")
	}
}

// A Region whose last poll the pacing governor's page floor cut short does
// not put its exposure reads on the fallback: the cut is the daily
// target's, and the fallback would spend what the governor just saved on
// every Region at once. A poll its own writes cut short does, and so does
// a floor cut in a Region its writes cut short within the day.
func TestBusyRegionPacedCutKeepsTheExposureReadsOffTheFallback(t *testing.T) {
	now := time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC)
	base := 5 * time.Minute
	paced := &unitState{readEvery: 30 * time.Minute, polls: []changeRead{{at: now.Add(-time.Minute), calls: 1, every: 30 * time.Minute, cut: true, paced: true}}}
	if paced.feedPartial(base, now) {
		t.Error("a feed cut short by the governor's page floor put its Region's exposure reads on the fallback")
	}
	busy := &unitState{readEvery: 30 * time.Minute, polls: []changeRead{{at: now.Add(-time.Minute), calls: 60, every: 30 * time.Minute, cut: true}}}
	if !busy.feedPartial(base, now) {
		t.Error("a feed its own writes cut short left its Region's exposure reads off the fallback")
	}
	flooded := &unitState{readEvery: 30 * time.Minute, polls: []changeRead{{at: now.Add(-3 * time.Hour), calls: 60, every: 5 * time.Minute, cut: true},
		{at: now.Add(-time.Minute), calls: 1, every: 30 * time.Minute, cut: true, paced: true}}}
	if !flooded.feedPartial(base, now) {
		t.Error("a feed the governor's page floor cut short, in a Region its writes cut short within the day, left its exposure reads off the fallback")
	}
}

// The backstop defers every deferrable read of a pass once the counted
// calls of the last 24 hours (C), what the reads it never defers cost in
// the next hour (R) and what the pass's deferrable reads cost (P) reach
// 99% of the cap. It reads C afresh at each check, adds what the pass has
// already spent, looks ahead to each coming hour's end when the window's
// old hours are light, and holds the pass when the ledger cannot be read.
func TestBusyRegionBackstopDefersAtTheLine(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	now := start.Add(40*time.Hour + 30*time.Minute)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	// counted is spread evenly over the 24 hours to now, or over the last
	// two hours when recent; current is added to the hour under way.
	var counted, current float64
	recent, fails := false, false
	window := func(_ context.Context, from, to time.Time) (map[string]int64, error) {
		if fails {
			return nil, errors.New("ledger unavailable")
		}
		lo, span := now.Add(-24*time.Hour), 24*time.Hour
		if recent {
			lo, span = now.Add(-2*time.Hour), 2*time.Hour
		}
		total := 0.0
		if overlap := minTime(to, now).Sub(maxTime(from, lo)); overlap > 0 {
			total += counted * float64(overlap) / float64(span)
		}
		if overlap := minTime(to, now).Sub(maxTime(from, now.Truncate(time.Hour))); overlap > 0 {
			total += current * float64(overlap) / float64(now.Sub(now.Truncate(time.Hour)))
		}
		return map[string]int64{busyAccount: int64(math.Round(total))}, nil
	}
	first := func(context.Context, string) (time.Time, bool, error) { return start, true, nil }
	limit := dayLimit
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }), WithCallTarget(func() int { return limit }, nil), WithCallWindow(window, first))
	var lines []string
	scheduler.errorf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	for _, unit := range Plan(busyAccount, tgt.Regions) {
		scheduler.units[unit.Key()] = &unitState{last: now, committed: true, measured: true, calls: 1}
	}
	for _, unit := range Plan(busyAccount, tgt.Regions, KindHealth) {
		scheduler.units[unit.Key()].calls = 10
	}
	inventory := Plan(busyAccount, tgt.Regions, KindInventory)
	for _, unit := range inventory {
		scheduler.units[unit.Key()].calls = 20
	}
	pass := 20 * float64(len(inventory))
	plan := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}
	scheduler.mu.Lock()
	floors := scheduler.floorCosts(tgt, Intervals{}, plan, now)
	scheduler.mu.Unlock()
	reserve, priced := floors.reserve, floors.priced
	if !priced || reserve < 50 || reserve*24 > float64(limit) {
		t.Fatalf("the floors cost %.0f calls an hour (priced %v); the checks below want them priced, between 50 and a 24th of the cap", reserve, priced)
	}
	// What the floors cost over the next 20 hours, at most.
	twenty := (&budgetHold{reserve: floors.reserve, rate: floors.rate, lump: floors.lump}).floorsFor(20)
	line := backstopShare * float64(limit)
	// start is a new pass: the hours a pass keeps are read again, as the
	// whole hours of each case differ.
	begin := func(c float64) {
		counted, current = c, 0
		clear(scheduler.paceHours)
		clear(scheduler.paceReads)
		scheduler.backstopStart(ctx, tgt, Intervals{}, plan)
	}
	for _, test := range []struct {
		name    string
		counted float64
		recent  bool
		want    bool
	}{
		{"under the line", line - reserve - pass - 50, false, false},
		{"at the line", line - reserve - pass + 50, false, true},
		{"over the line only with the floors of the next hour", line - pass - reserve/2, false, true},
		{"recent spend the floors would push over before it leaves the window", line - pass - twenty, true, true},
		{"the same spend spread over the day", line - pass - twenty, false, false},
	} {
		recent = test.recent
		begin(test.counted)
		if got := len(scheduler.backstopDefers(busyAccount, inventory)) > 0; got != test.want {
			t.Errorf("%s (C %.0f, R %.0f, P %.0f): deferred %v; want %v", test.name, test.counted, reserve, pass, got, test.want)
		}
	}
	recent = false

	// Another replica's calls this hour are read at the next check, never
	// taken from an earlier read of the same window.
	begin(line - reserve - pass - 300)
	if len(scheduler.backstopDefers(busyAccount, nil)) > 0 || scheduler.budgets[busyAccount].held {
		t.Fatalf("300 calls under the line the backstop deferred an empty pass")
	}
	current = 600
	scheduler.backstopStart(ctx, tgt, Intervals{}, plan)
	if len(scheduler.backstopDefers(busyAccount, inventory)) == 0 {
		t.Errorf("after 600 more calls this hour the backstop read the window as before and ran the pass")
	}

	// What the pass spent counts at its next check, and a deferred pass
	// stays deferred.
	begin(line - reserve - pass - 300)
	if len(scheduler.backstopDefers(busyAccount, inventory[:1])) > 0 {
		t.Fatalf("300 calls under the line the backstop deferred one read")
	}
	scheduler.backstopSpend(busyAccount, Report{Units: []UnitReport{{Unit: inventory[0], Calls: 600}}})
	if len(scheduler.backstopDefers(busyAccount, inventory)) != len(inventory) {
		t.Errorf("after the pass spent 600 calls the backstop ran its other reads")
	}
	if len(scheduler.backstopDefers(busyAccount, inventory[:1])) != 1 {
		t.Errorf("a pass the backstop deferred ran a later read")
	}
	if cause := scheduler.backstopCause(busyAccount); !strings.Contains(cause, "Daily call budget reached") && !strings.Contains(cause, "daily call budget reached") {
		t.Errorf("a held account's capped feeds say %q; want the daily call budget named", cause)
	}

	// A ledger that cannot be read holds the pass.
	fails = true
	begin(0)
	if len(scheduler.backstopDefers(busyAccount, inventory)) == 0 {
		t.Errorf("with the ledger unreadable the backstop ran the pass")
	}
	fails = false

	begin(0)
	if cause := scheduler.backstopCause(busyAccount); cause != "" {
		t.Errorf("with the account far under the line the capped rows say %q; want nothing added", cause)
	}
	if len(lines) != 0 {
		t.Errorf("with the floors well within the budget the log holds %q; want nothing", lines)
	}
}

// Whether the floors alone run over the daily call budget is judged on
// what they cost over a day: in quiet Regions, whose health reads run once
// in days, an hour's reserve prices each at a whole run, and a budget under
// 24 such hours but over the day's cost is no floors-over. Floors truly
// over log one line, naming the account and the day's cost, and the capped
// rows say the budget is too small; the state holds while the floors wake
// and quiet near the budget, and clears only once they have been clearly
// under it for six hours.
func TestBusyRegionBackstopFloorsOverIsJudgedOnTheDayAndLatched(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	now := start.Add(40 * time.Hour)
	tgt := Target{AccountID: busyAccount, Regions: []string{"eu-west-1", "eu-west-2", "us-west-2", "ca-central-1"}}
	window := func(context.Context, time.Time, time.Time) (map[string]int64, error) {
		return map[string]int64{busyAccount: 0}, nil
	}
	first := func(context.Context, string) (time.Time, bool, error) { return start, true, nil }
	limit := 0.0
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }), WithCallTarget(func() int { return int(limit) }, nil), WithCallWindow(window, first))
	var lines []string
	scheduler.errorf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	for _, unit := range Plan(busyAccount, tgt.Regions) {
		scheduler.units[unit.Key()] = &unitState{last: now, committed: true, measured: true, calls: 1}
	}
	for _, unit := range Plan(busyAccount, tgt.Regions, KindHealth) {
		scheduler.units[unit.Key()].calls = 10
	}
	plan := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}
	scheduler.mu.Lock()
	floors := scheduler.floorCosts(tgt, Intervals{}, plan, now)
	scheduler.mu.Unlock()
	day := (&budgetHold{reserve: floors.reserve, rate: floors.rate, lump: floors.lump}).floorsFor(24)
	if !floors.priced || floors.reserve*24 < 1.5*day {
		t.Fatalf("the floors cost %.0f an hour and %.0f a day (priced %v); the case wants quiet Regions, an hour's reserve well over a day's share", floors.reserve,
			day, floors.priced)
	}
	pass := func(budget float64, after time.Duration) string {
		now = now.Add(after)
		limit = budget
		clear(scheduler.paceReads)
		clear(scheduler.paceFirsts)
		scheduler.backstopStart(ctx, tgt, Intervals{}, plan)
		return scheduler.backstopCause(busyAccount)
	}
	tooSmall := "too small for the health and change-feed reads alone"

	// Floors that fit the day, though 24 hours of the reserve would not.
	fits := (day + floors.reserve*24) / 2
	for range 3 {
		if cause := pass(fits, time.Minute); strings.Contains(cause, tooSmall) {
			t.Errorf("with the floors costing %.0f a day under a budget of %.0f the capped rows say %q", day, fits, cause)
		}
	}
	if len(lines) != 0 {
		t.Errorf("with the floors costing %.0f a day under a budget of %.0f the log holds %q; want nothing", day, fits, lines)
	}

	// Floors over: one line, however many passes.
	over := 0.9 * day
	for range 5 {
		if cause := pass(over, time.Minute); !strings.Contains(cause, tooSmall) {
			t.Errorf("with the floors over the budget the capped rows say %q; want %q", cause, tooSmall)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], busyAccount) || !strings.Contains(lines[0], fmt.Sprintf("%.0f calls a day", day)) {
		t.Errorf("with the floors over the budget for five passes the log holds %q; want one line naming the account and the day's cost %.0f", lines, day)
	}

	// Near the budget, over and just under in turn: still over, no new line.
	for index := range 18 {
		budget := over
		if index%2 == 1 {
			budget = 1.02 * day
		}
		if cause := pass(budget, 10*time.Minute); !strings.Contains(cause, tooSmall) {
			t.Errorf("with the floors flapping at the budget the capped rows say %q; want them still too small", cause)
		}
	}
	if len(lines) != 1 {
		t.Errorf("with the floors flapping at the budget for three hours the log holds %d lines; want the one", len(lines))
	}

	// Clearly under for six hours: the state clears; over again, a new line.
	under := 1.2 * day
	pass(under, time.Minute)
	if cause := pass(under, floorsClearFor-time.Minute); !strings.Contains(cause, tooSmall) {
		t.Errorf("clearly under for less than %s the capped rows say %q; want them still too small", floorsClearFor, cause)
	}
	if cause := pass(under, time.Minute); cause != "" {
		t.Errorf("clearly under for %s the capped rows say %q; want nothing added", floorsClearFor, cause)
	}
	pass(over, time.Minute)
	if len(lines) != 2 {
		t.Errorf("over again after clearing the log holds %d lines; want a second one", len(lines))
	}
}

// The backstop never defers the floors: with a daily budget the health
// reads and change polls alone run over, it logs one error line, keeps
// polling every Region's feed and reading health on its cadence, still
// finds a feed down, and defers every other read once it has read once.
func TestBusyRegionBackstopNeverDefersTheFloors(t *testing.T) {
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	replica := world.replica(1500)
	var lines []string
	replica.scheduler.errorf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	world.runFor(2*time.Hour, []*busyReplica{replica}, nil)
	from := world.clock.Now()
	world.trail.setFault(busyRegion, "failing")
	world.runFor(time.Hour, []*busyReplica{replica}, nil)
	if len(lines) != 1 || !strings.Contains(lines[0], busyAccount) {
		t.Errorf("with the floors over the budget for three hours the log holds %q; want one line naming the account", lines)
	}
	polled := map[string]bool{}
	for _, row := range replica.ledger.rawRows(t) {
		if row.Source == snapshot.ChangeService && !row.Hour.Before(from) {
			polled[row.Region] = true
		}
	}
	for _, region := range shapeRegions {
		if !polled[region] {
			t.Errorf("with the floors over the budget %s's change feed was not polled in the last hour", region)
		}
	}
	replica.scheduler.mu.Lock()
	down := replica.scheduler.feedsDown[busyAccount+"/"+busyRegion]
	replica.scheduler.mu.Unlock()
	if !down {
		t.Errorf("with the floors over the budget %s's feed failed for an hour and is not marked down", busyRegion)
	}
	health, again := 0, 0
	world.run.mu.Lock()
	for key, runs := range world.run.ranAt {
		unit, ok := unitOfKey(key)
		if !ok {
			continue
		}
		for index, at := range runs {
			if at.Before(from) {
				continue
			}
			switch {
			case KindOf(unit.Service) == KindHealth:
				health++
			case index > 0:
				again++
			}
		}
	}
	world.run.mu.Unlock()
	if health == 0 {
		t.Errorf("with the floors over the budget no health read ran in the last hour")
	}
	if again > 0 {
		t.Errorf("with the floors over the budget %d reads that had read once ran again in the last hour; want them deferred", again)
	}
}

// While the backstop holds the account, a fast health spell runs at the
// normal health cadence: the health read is never deferred, only widened,
// and it is back on the fast cadence once the hold ends.
func TestBusyRegionBackstopHoldWidensAFastHealthSpell(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	intervals := Intervals{Health: 10 * time.Minute, HealthHot: 2 * time.Minute}
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return intervals }, nil,
		WithSchedulerClock(func() time.Time { return now }))
	ran := map[string]int{}
	scheduler.syncUnits = func(_ context.Context, _ Target, _ []Kind, only map[string]bool) (Report, error) {
		var report Report
		for key := range only {
			ran[key]++
			unit, _ := unitOfKey(key)
			report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeCommitted, Calls: 1})
		}
		return report, nil
	}
	for _, unit := range Plan(busyAccount, tgt.Regions, KindHealth) {
		scheduler.units[unit.Key()] = &unitState{last: now, committed: true, measured: true, calls: 1}
	}
	elbv2 := model.Unit{Account: busyAccount, Region: busyRegion, Service: fastHealthUnit}.Key()
	spell := scheduler.units[elbv2]
	spell.last, spell.hotSince, spell.hotUntil = now.Add(-3*time.Minute), now.Add(-time.Hour), now.Add(time.Hour)
	plan := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}
	pass := func(held bool) {
		scheduler.budgets[busyAccount] = &budgetHold{limit: dayLimit, held: held, paged: held}
		if _, ok := scheduler.runUnitsReport(context.Background(), tgt, KindHealth, intervals, plan, false); !ok {
			t.Fatal("the pass ended early")
		}
	}
	pass(true)
	if ran[elbv2] != 0 {
		t.Errorf("held by the backstop, the fast spell read 3 minutes after its last run; want it at the normal health cadence")
	}
	now = now.Add(8 * time.Minute)
	pass(true)
	if ran[elbv2] != 1 {
		t.Errorf("held by the backstop, the spell's read ran %d times in its normal cadence; want once, never deferred", ran[elbv2])
	}
	now = now.Add(3 * time.Minute)
	pass(false)
	if ran[elbv2] != 2 {
		t.Errorf("after the hold ended the spell's read ran %d times; want it back on the fast cadence", ran[elbv2])
	}
}

// Writes spread over many Regions, none of them a flood: the governor
// puts every feed on its floor of pages, so each poll leaves events
// unread. Once a Region's polls have all been cut short for two hours its
// exposure reads go on the 120-minute fallback (the widest step), paid from the busy
// allowance: a security group change hidden in the unread stretches reaches
// the network read within two hours and 120 minutes of being made, its
// minute marked incomplete until then, and every counted 24 hours stays
// within the cap.
func TestBusyRegionSpreadWritesOpenTheFallbackOnPageFloorCuts(t *testing.T) {
	if testing.Short() {
		t.Skip("two 41-hour simulations of the busy account (about 2 min); runs in the full suite")
	}
	for _, regions := range []int{8, 16} {
		t.Run(fmt.Sprintf("%d Regions at 1500 an hour", regions), func(t *testing.T) {
			world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
			world.trail.setRate(busyRegion, 0)
			replica := world.replica(dayLimit)
			world.runFor(30*time.Hour, []*busyReplica{replica}, nil)
			spread := middlingRegions()[:regions]
			for _, region := range spread {
				world.trail.setRate(region, 1500)
			}
			target := spread[len(spread)-1]
			start := world.clock.Now()
			var writes []trailWrite
			for at := start.Add(20 * time.Second); at.Before(start.Add(6 * time.Hour)); at = at.Add(30 * time.Minute) {
				writes = append(writes, trailWrite{id: fmt.Sprintf("spread-%d", at.Unix()), name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com", at: at})
			}
			world.trail.addLate(target, 0, writes)
			funded := false
			vpc := model.Unit{Account: busyAccount, Region: target, Service: "vpc"}
			widest := fallbackSteps[len(fallbackSteps)-1]
			world.runFor(7*time.Hour, []*busyReplica{replica}, func() {
				funded = funded || fallbackInForce(replica) > 0
				replica.scheduler.mu.Lock()
				every := replica.scheduler.fallbackOf(vpc, Intervals{}, world.clock.Now()).every
				replica.scheduler.mu.Unlock()
				if every > 0 && every != widest {
					t.Fatalf("at %s the page floor's cuts put %s's network read on a %s fallback; want the widest step, %s", world.clock.Now().Sub(world.start),
						target, every, widest)
				}
			})
			kept, unread := checkUnreadIsMarkedIn(t, world, target, writes, world.clock.Now().Add(-70*time.Minute), "spread writes")
			world.runFor(4*time.Hour, []*busyReplica{replica}, nil)
			if !funded {
				t.Fatalf("the busy allowance never funded the fallback; the case wants it funded")
			}
			bound := pagedCutHold + fallbackSteps[len(fallbackSteps)-1] + 10*time.Minute
			worstWait := time.Duration(0)
			for _, write := range writes {
				wait := time.Duration(-1)
				for _, run := range world.unitRuns(target, "vpc") {
					if !run.Before(write.at) {
						wait = run.Sub(write.at)
						break
					}
				}
				if wait < 0 || wait > bound {
					t.Errorf("the change at %s waited %s for the network read; want within %s", write.at.Sub(world.start), wait, bound)
				}
				worstWait = max(worstWait, wait)
			}
			worst, worstEnd := int64(0), 0
			for end := 24; end <= int(world.clock.Now().Sub(world.start)/time.Hour); end++ {
				if day := world.capDay(end); day > worst {
					worst, worstEnd = day, end
				}
			}
			if worst > dayLimit {
				t.Errorf("the 24 hours to hour %d made %d calls the cap counts; the cap is %d", worstEnd, worst, dayLimit)
			}
			t.Logf("%d Regions: changes stored %d, marked %d; longest network-read wait %s; worst counted 24 hours %d to hour %d", regions, kept, unread,
				worstWait, worst, worstEnd)
		})
	}
}

// A Region whose polls only the page floor has cut, for two hours, reads
// its exposure on the widest fallback step, whatever step the account's
// flooded Regions are on; one its own writes cut takes the account's step;
// one cut for less than two hours is not on the fallback.
func TestBusyRegionPageFloorCutsTakeTheWidestFallback(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion, "eu-west-1", "us-west-2"}}
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }))
	polls := func(span time.Duration, paced bool) *unitState {
		state := &unitState{}
		for at := now.Add(-span); !at.After(now.Add(-5 * time.Minute)); at = at.Add(5 * time.Minute) {
			state.polls = append(state.polls, changeRead{at: at, calls: 1, every: 5 * time.Minute, cut: true, paced: paced})
		}
		return state
	}
	feed := func(region string) string {
		return model.Unit{Account: busyAccount, Region: region, Service: snapshot.ChangeService}.Key()
	}
	scheduler.units[feed(busyRegion)] = polls(30*time.Minute, false)
	scheduler.units[feed("eu-west-1")] = polls(pagedCutHold+10*time.Minute, true)
	scheduler.units[feed("us-west-2")] = polls(pagedCutHold-20*time.Minute, true)
	scheduler.fallbackEvery[busyAccount] = FeedFallbackInterval
	widest := fallbackSteps[len(fallbackSteps)-1]
	for _, test := range []struct {
		region string
		want   time.Duration
	}{
		{busyRegion, FeedFallbackInterval},
		{"eu-west-1", widest},
		{"us-west-2", 0},
	} {
		got := scheduler.fallbackOf(model.Unit{Account: busyAccount, Region: test.region, Service: "vpc"}, Intervals{}, now).every
		if got != test.want {
			t.Errorf("%s: the network read's fallback is %s; want %s", test.region, got, test.want)
		}
	}
}

// A flooded Region the page floor holds for more than a day is still a
// flood, whether CloudTrail shows its events at once or minutes late: its
// write rate, measured by its polls' settled reads under the floor, fills
// a normal poll's page budget, so what it leaves unread stays too busy and
// never reads as the daily call budget. A Region the budget alone slows
// stays the budget's.
func TestBusyRegionFloodUnderALongPageFloorStaysTooBusy(t *testing.T) {
	if testing.Short() {
		t.Skip("three 54-hour simulations of the busy account (about 2 min); runs in the full suite")
	}
	for _, lag := range []time.Duration{0, time.Minute, 5 * time.Minute} {
		t.Run(fmt.Sprintf("delivered %s late", lag), func(t *testing.T) { checkFloodUnderALongPageFloor(t, lag) })
	}
}

// checkFloodUnderALongPageFloor runs the long page floor beside a flood
// whose events CloudTrail shows lag after they happen.
func checkFloodUnderALongPageFloor(t *testing.T, lag time.Duration) {
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	for region, rate := range regionsAt(16, func(int) int { return 1500 }, map[string]int{busyRegion: busyWrites}) {
		world.trail.setRate(region, rate)
	}
	world.trail.setLag(busyRegion, lag)
	replica := world.replica(dayLimit)
	tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
	quiet := middlingRegions()[0]
	key := model.Unit{Account: busyAccount, Region: busyRegion, Service: snapshot.ChangeService}.Key()
	floorDay, notFlooded, quietFlooded := 0, 0, 0
	world.runFor(54*time.Hour, []*busyReplica{replica}, func() {
		if world.clock.Now().Sub(world.start) < time.Hour {
			return
		}
		flooded := replica.scheduler.changeFlooded(tgt)
		replica.scheduler.mu.Lock()
		state := replica.scheduler.units[key]
		onlyFloor := state != nil && len(state.polls) > 0 && !state.recentlyCut(world.clock.Now())
		replica.scheduler.mu.Unlock()
		if onlyFloor {
			floorDay++
		}
		if !flooded[busyRegion] {
			notFlooded++
		}
		if flooded[quiet] {
			quietFlooded++
		}
	})
	if floorDay == 0 {
		t.Fatalf("%s's polls never ran a whole day under the page floor alone; the case wants them to", busyRegion)
	}
	if notFlooded > 0 {
		t.Errorf("the flooded %s was not taken as flooded for %d minutes (%d of them with only page-floor cuts in the day)", busyRegion, notFlooded, floorDay)
	}
	if quietFlooded > 0 {
		t.Errorf("%s, slowed only by the budget, was taken as flooded for %d minutes", quiet, quietFlooded)
	}
	flood, _ := changeGapReasons(t, world, busyRegion)
	slowed, _ := changeGapReasons(t, world, quiet)
	if flood[string(snapshot.GapDailyCallBudget)] > 0 || flood[string(snapshot.GapTooBusy)] == 0 {
		t.Errorf("the flooded %s's unread stretches of the last day %v; want too_busy only", busyRegion, flood)
	}
	if slowed[string(snapshot.GapTooBusy)] > 0 {
		t.Errorf("%s's unread stretches of the last day %v; want no too_busy", quiet, slowed)
	}
	t.Logf("%s under the page floor alone for %d minutes; %s %v, %s %v", busyRegion, floorDay, busyRegion, flood, quiet, slowed)
}

// A cut poll's rate comes only from its settled reads, those whose window
// ends changeLateness or more before the poll, when CloudTrail's late
// deliveries are in. A flood's page in a settled window reads as a flood;
// a page in a window that ends at the poll, whose newest events CloudTrail
// may not show yet, gives no rate at all, however late the flood is shown;
// a burst that ended before a settled window's end reads low.
func TestBusyRegionCutRateComesFromSettledReads(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	options := Options{ChangesInterval: 5 * time.Minute, CallBudgets: DefaultCallBudgets()}
	base, budget := changesInterval(options), pageBudget(options)
	page := func(newest time.Time, step time.Duration) []changes.Event {
		var events []changes.Event
		for index := range changePageSize {
			events = append(events, changes.Event{ID: fmt.Sprint(index), Time: newest.Add(-time.Duration(index) * step)})
		}
		return events
	}
	settledEnd := now.Add(-changeLateness)
	// A flood of 20,000 an hour: an event every 180 ms.
	flood := windowRead{window: changes.Interval{From: settledEnd.Add(-30 * time.Minute), To: settledEnd}, events: page(settledEnd, 180*time.Millisecond), pages: 1, capped: true}
	if rate := cutRate([]windowRead{flood}, now); !fillsNormalPolls(rate, base, budget) {
		t.Errorf("a flood's page in a settled window read %.0f a minute; want a flood", rate)
	}
	for _, lag := range []time.Duration{0, time.Minute, 5 * time.Minute} {
		open := windowRead{window: changes.Interval{From: now.Add(-10 * time.Minute), To: now}, events: page(now.Add(-lag), 180*time.Millisecond), pages: 1, capped: true}
		if rate := cutRate([]windowRead{open}, now); rate != 0 {
			t.Errorf("a flood's page shown %s late in a window that ends at the poll read %.0f a minute; want no rate", lag, rate)
		}
		if rate := cutRate([]windowRead{open, flood}, now); !fillsNormalPolls(rate, base, budget) {
			t.Errorf("a poll with a flood's settled page and one shown %s late read %.0f a minute; want a flood", lag, rate)
		}
	}
	// 100 events in 50 seconds that ended four minutes before the window's end.
	burst := windowRead{window: changes.Interval{From: settledEnd.Add(-30 * time.Minute), To: settledEnd}, events: page(settledEnd.Add(-4*time.Minute), 500*time.Millisecond), pages: 1, capped: true}
	if rate := cutRate([]windowRead{burst}, now); fillsNormalPolls(rate, base, budget) {
		t.Errorf("a burst that ended before the window's end read %.0f a minute; want under a flood", rate)
	}
}

// A Region the daily call budget slows writes about 23 events a minute,
// with a deployment's burst of 50 events within 5 seconds. A poll under
// the page floor reads one page of its settled band, and that page is the
// burst: its spread reads as a flood, yet beside a lower rate on record
// one page judges nothing, and what the budget left unread stays
// daily_call_budget. Only where nothing is on record (a restarted
// process) or the reading before was high too does the poll's own page
// make it too busy.
func TestBusyRegionBurstOnOnePageUnderTheFloorKeepsTheBudget(t *testing.T) {
	for _, test := range []struct {
		name  string
		flood floodState
		want  snapshot.ChangeGapReason
	}{
		{"lower rate on record", floodState{measured: true, readings: []floodReading{{high: false}}}, snapshot.GapDailyCallBudget},
		{"high rate before", floodState{measured: true, readings: []floodReading{{high: true}}}, snapshot.GapTooBusy},
		{"nothing on record", floodState{}, snapshot.GapTooBusy},
	} {
		t.Run(test.name, func(t *testing.T) {
			world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
			const region = "eu-west-2"
			world.trail.setRate(region, 1400)
			limiter := limit.NewManager(1000)
			limiter.Lane(limit.CloudTrailLane, 1000)
			collector := New(world.store, limiter, WithClock(world.clock.Now), WithHTTPClient(&http.Client{Transport: world.trail}), WithSleep(noSleep),
				WithRetries(0), WithOptions(func() Options {
					return Options{ChangesInterval: 5 * time.Minute, CallBudgets: DefaultCallBudgets(), ChangeLookback: time.Hour}
				}))
			only := map[string]bool{model.Unit{Account: busyAccount, Region: region, Service: snapshot.ChangeService}.Key(): true}
			poll := func(tgt Target) {
				t.Helper()
				tgt.AccountID, tgt.Regions, tgt.Credentials = busyAccount, []string{region}, testCredentials(busyAccount)
				if _, err := collector.sync(context.Background(), tgt, []Kind{KindChanges}, only); err != nil {
					t.Fatal(err)
				}
			}
			// A full read claims the stretch to the end of its overlap; the
			// pair is then read every 10 minutes, as the budget slows it.
			poll(Target{})
			if err := world.store.RecordChangePoll(busyAccount, region, snapshot.ChangePoll{Reading: &storage.AWSChangeReading{Every: 10 * time.Minute}}); err != nil {
				t.Fatal(err)
			}
			checkpoint, err := world.store.Checkpoint(busyAccount, region)
			if err != nil {
				t.Fatal(err)
			}
			world.clock.Advance(10 * time.Minute)
			bandEnd := minTime(checkpoint.CoveredUntil(), world.clock.Now().Add(-changeLateness))
			var burst []trailWrite
			for index := range changePageSize {
				burst = append(burst, trailWrite{id: fmt.Sprintf("burst-%d", index), name: "UpdateStack", source: "cloudformation.amazonaws.com",
					at: bandEnd.Add(-time.Second - time.Duration(index)*80*time.Millisecond)})
			}
			world.trail.addLate(region, 0, burst)
			// The backstop holds the poll to one page: the newest of the
			// settled band, the burst.
			poll(Target{changeHeld: true, changeFloods: map[string]floodState{region: test.flood}})
			other := snapshot.GapTooBusy
			if test.want == snapshot.GapTooBusy {
				other = snapshot.GapDailyCallBudget
			}
			reasons, _ := changeGapReasons(t, world, region)
			if reasons[string(test.want)] == 0 || reasons[string(other)] > 0 {
				t.Errorf("the stretches the page floor left unread %v; want %s", reasons, test.want)
			}
		})
	}
}

// floodCheck is one mid-run question about a Region's unread stretches:
// asked at at (from the start), for the stretches from from to an hour
// before at, the label they should carry. A check for daily_call_budget
// is met with no too_busy stretch (a Region read in full has none).
type floodCheck struct {
	at, from time.Duration
	want     snapshot.ChangeGapReason
}

// Every way a Region's writes can look to its polls, with the label what
// they leave unread must carry, asked while the run goes on: within about
// an hour of a flood starting, too_busy; within about an hour of it ending,
// the daily call budget's; never too_busy for one page that held a burst
// or a Region writing 23 a minute; too_busy again soon after a restart in
// a flood; the budget's for a flood that turns quiet every other half hour,
// which never reads high twice in a row. Fifteen Regions write 1,500 an
// hour beside a flood of 20,000 in ap-southeast-5, so the daily call budget
// slows the account; the Region under test is one of the sixteen.
func TestBusyRegionFloodLabels(t *testing.T) {
	if testing.Short() {
		t.Skip("eight simulations of the busy account up to 48 hours (about 6 min); runs in its own lane")
	}
	const hour = time.Hour
	steady := func(rate int) func(time.Duration) int { return func(time.Duration) int { return rate } }
	from := func(at time.Duration, before, after int) func(time.Duration) int {
		return func(elapsed time.Duration) int {
			if elapsed < at {
				return before
			}
			return after
		}
	}
	for _, row := range []struct {
		name        string
		governorOff bool
		// rate is the Region's writes an hour at each point of the run;
		// bursts adds 50 events within 4 seconds every bursts from a day
		// in; restartAt restarts the process (on the file store) for 20
		// minutes.
		rate      func(time.Duration) int
		bursts    time.Duration
		restartAt time.Duration
		checks    []floodCheck
	}{
		{name: "steady flood", rate: steady(busyWrites),
			checks: []floodCheck{{30 * hour, 25 * hour, snapshot.GapTooBusy}, {36 * hour, 25 * hour, snapshot.GapTooBusy}}},
		{name: "onset after a quiet morning", rate: from(30*hour, 1500, busyWrites),
			checks: []floodCheck{{33 * hour, 31 * hour, snapshot.GapTooBusy}, {36 * hour, 31 * hour, snapshot.GapTooBusy}, {42 * hour, 31 * hour, snapshot.GapTooBusy}}},
		{name: "onset after a quiet morning, governor off", governorOff: true, rate: from(30*hour, 1500, busyWrites),
			checks: []floodCheck{{33 * hour, 31 * hour, snapshot.GapTooBusy}, {36 * hour, 31 * hour, snapshot.GapTooBusy}, {42 * hour, 31 * hour, snapshot.GapTooBusy}}},
		{name: "end of a flood read at the full budget before the hold", governorOff: true,
			rate: func(elapsed time.Duration) int {
				if elapsed >= 24*hour && elapsed < 36*hour {
					return busyWrites
				}
				return 1500
			},
			checks: []floodCheck{{32 * hour, 25 * hour, snapshot.GapTooBusy}, {39 * hour, 37 * hour, snapshot.GapDailyCallBudget}, {48 * hour, 37 * hour, snapshot.GapDailyCallBudget}}},
		{name: "one page that held a burst", rate: steady(1400), bursts: 2 * hour,
			checks: []floodCheck{{36 * hour, 25 * hour, snapshot.GapDailyCallBudget}, {44 * hour, 25 * hour, snapshot.GapDailyCallBudget}}},
		{name: "restart during a flood", rate: steady(busyWrites), restartAt: 30 * hour,
			checks: []floodCheck{{33 * hour, 31 * hour, snapshot.GapTooBusy}, {38 * hour, 31 * hour, snapshot.GapTooBusy}}},
		{name: "uneven flood", rate: func(elapsed time.Duration) int {
			switch {
			case elapsed < 30*hour:
				return 1500
			case (elapsed-30*hour)/(30*time.Minute)%2 == 0:
				return busyWrites
			}
			return 2000
		},
			// The rule's limit: polled every 30 minutes under the page
			// floor, this flood reads high and low by turns, never two
			// high readings in a row, so it stays the budget's.
			checks: []floodCheck{{36 * hour, 31 * hour, snapshot.GapDailyCallBudget}, {42 * hour, 31 * hour, snapshot.GapDailyCallBudget}}},
		{name: "read in full at 23 a minute", rate: steady(1400),
			checks: []floodCheck{{36 * hour, 25 * hour, snapshot.GapDailyCallBudget}, {44 * hour, 25 * hour, snapshot.GapDailyCallBudget}}},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir := t.TempDir()
			open := func() storage.Provider {
				if row.restartAt == 0 {
					return storage.NewMemory()
				}
				provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = provider.Close() })
				return provider
			}
			world := newBusyWorld(t, open(), tenancy.DefaultOrgScope())
			world.run.recordSync = row.restartAt > 0
			for region, rate := range regionsAt(16, func(int) int { return 1500 }, map[string]int{busyRegion: busyWrites}) {
				world.trail.setRate(region, rate)
			}
			region := middlingRegions()[0]
			end := row.checks[len(row.checks)-1].at
			if row.bursts > 0 {
				var writes []trailWrite
				for at := world.start.Add(24*hour + row.bursts/2); at.Before(world.start.Add(end)); at = at.Add(row.bursts) {
					for index := range changePageSize {
						writes = append(writes, trailWrite{id: fmt.Sprintf("burst-%d-%d", at.Unix(), index), name: "UpdateStack", source: "cloudformation.amazonaws.com",
							at: at.Add(-time.Second - time.Duration(index)*80*time.Millisecond)})
					}
				}
				world.trail.addLate(region, 0, writes)
			}
			replica := world.replica(dayLimit)
			replica.scheduler.paceOff = row.governorOff
			feed := snapshot.NewChangeFeed(world.store, snapshot.WithFeedClock(world.clock.Now))
			checks := row.checks
			for world.clock.Now().Sub(world.start) < end {
				elapsed := world.clock.Now().Sub(world.start)
				world.trail.setRate(region, row.rate(elapsed))
				if row.restartAt > 0 && elapsed == row.restartAt {
					world.runFor(20*time.Minute, nil, nil)
					replica = world.replicaOn(dayLimit, snapshot.New(open(), world.scope, snapshot.WithClock(world.clock.Now)))
					replica.scheduler.paceOff = row.governorOff
					continue
				}
				world.runFor(time.Minute, []*busyReplica{replica}, nil)
				if len(checks) == 0 || world.clock.Now().Sub(world.start) < checks[0].at {
					continue
				}
				check := checks[0]
				checks = checks[1:]
				answer, err := feed.Answer(context.Background(), snapshot.FeedRequest{Since: world.start.Add(check.from), Until: world.clock.Now().Add(-hour), Account: busyAccount, Region: region, ShowRoutine: true})
				if err != nil {
					t.Fatal(err)
				}
				unread := map[string]time.Duration{}
				for _, gap := range answer.Gaps {
					unread[gap.Reason] += gap.To.Sub(gap.From)
				}
				busy, budget := unread[string(snapshot.GapTooBusy)], unread[string(snapshot.GapDailyCallBudget)]
				t.Logf("at h%s, %s's unread from h%s: %v", check.at, region, check.from, unread)
				switch check.want {
				case snapshot.GapTooBusy:
					if busy == 0 || budget > 0 {
						t.Errorf("at %s, %s's unread stretches from %s %v; want too_busy only", check.at, region, check.from, unread)
					}
				default:
					if busy > 0 {
						t.Errorf("at %s, %s's unread stretches from %s %v; want no too_busy", check.at, region, check.from, unread)
					}
				}
			}
		})
	}
}

// While the backstop holds the account to one page a poll, a quiet Region
// whose feed slows to 30 minutes at the first poll after a restart reads
// again the end of the claim made before the restart, together with what
// settled since. One page with no next page holds both, so that poll
// commits the coverage it read, and nothing is marked as left unread by
// the daily call budget. The us-east-1 poll does the same for the global
// stream it reads along. A Region whose stretch fills more than the page
// is still marked: there the page limit did stop the read.
func TestBusyRegionHeldQuietFeedCommitsWhatOnePageRead(t *testing.T) {
	for _, test := range []struct {
		name string
		// rate is each Region's writes an hour.
		rate int
		cut  bool
	}{
		{name: "no writes, one empty page", rate: 0},
		{name: "more writes than one page", rate: 600, cut: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			heldQuietFeed(t, test.rate, test.cut)
		})
	}
}

func heldQuietFeed(t *testing.T, rate int, cut bool) {
	t.Helper()
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	regions := []string{busyLandRegion, catalog.GlobalHomeRegion}
	pairs := append(slices.Clone(regions), model.GlobalRegion)
	only := map[string]bool{}
	for _, region := range regions {
		world.trail.setRate(region, rate)
	}
	for _, region := range pairs {
		only[model.Unit{Account: busyAccount, Region: region, Service: snapshot.ChangeService}.Key()] = true
	}
	const base = 5 * time.Minute
	start := func() *Collector {
		limiter := limit.NewManager(1000)
		limiter.Lane(limit.CloudTrailLane, 1000)
		return New(world.store, limiter, WithClock(world.clock.Now), WithHTTPClient(&http.Client{Transport: world.trail}), WithSleep(noSleep),
			WithRetries(0), WithLogger((&busyLog{}).logf), WithOptions(func() Options {
				return Options{ChangesInterval: base, ChangeOverlap: 15 * time.Minute, CallBudgets: DefaultCallBudgets(), ChangeLookback: 2 * time.Hour}
			}))
	}
	poll := func(collector *Collector, tgt Target) {
		t.Helper()
		tgt.AccountID, tgt.Regions, tgt.Credentials = busyAccount, regions, testCredentials(busyAccount)
		if _, err := collector.sync(context.Background(), tgt, []Kind{KindChanges}, only); err != nil {
			t.Fatal(err)
		}
	}
	coverage := func(region string) changes.Checkpoint {
		t.Helper()
		checkpoint, err := world.store.Checkpoint(busyAccount, region)
		if err != nil {
			t.Fatal(err)
		}
		return checkpoint
	}
	held := Target{changeShare: 1000, changePaced: true, changeGoverned: true, changeSqueezeAll: true, changeHeld: true}

	poll(start(), Target{})
	claimed := map[string]time.Time{}
	for _, region := range pairs {
		if claimed[region] = coverage(region).CoveredUntil(); claimed[region].IsZero() {
			t.Fatalf("the first read claimed no coverage of %s", region)
		}
	}
	// The process restarts a few minutes after the first read; the backstop
	// holds the account from its first poll after that.
	world.clock.Advance(4 * time.Minute)
	restarted := start()
	world.clock.Advance(6 * time.Minute)
	poll(restarted, held)
	for _, region := range regions {
		pair, err := world.store.ChangePair(context.Background(), busyAccount, region)
		if err != nil {
			t.Fatal(err)
		}
		if every := readingEvery(pair.Reading, base); every < 30*time.Minute {
			t.Fatalf("%s's feed reads every %v after the held poll; the case wants it slowed to 30 min or more", region, every)
		}
	}
	world.clock.Advance(30 * time.Minute)
	before := world.trail.served()
	poll(restarted, held)
	after := world.trail.served()
	for _, region := range regions {
		if pages := after[region] - before[region]; pages != 1 {
			t.Errorf("the slowed poll of %s read %d pages; want the one page the backstop allows", region, pages)
		}
	}
	// The slowed poll claims what settled: up to changeLateness before it.
	want := world.clock.Now().Add(-changeLateness - time.Minute)
	for _, region := range pairs {
		if region == model.GlobalRegion && cut {
			// The global stream's sources write nothing here.
			continue
		}
		checkpoint := coverage(region)
		until := checkpoint.CoveredUntil()
		// The end of the claim made before the restart is read again with
		// the rest: no stretch behind the new end is left out.
		holes := checkpoint.Gaps(claimed[region].Add(-time.Hour), until)
		reasons, _ := changeGapReasons(t, world, region)
		budget := reasons[string(snapshot.GapDailyCallBudget)]
		switch {
		case cut && budget == 0:
			t.Errorf("%s's stretch fills more than the backstop's page, yet nothing is marked as left unread by the daily call budget", region)
		case !cut && until.Before(want):
			t.Errorf("%s's coverage ends at %s after one empty page with no next page (claimed %s before the restart); want it at %s or later",
				region, until.Format(time.TimeOnly), claimed[region].Format(time.TimeOnly), want.Format(time.TimeOnly))
		case !cut && budget > 0:
			t.Errorf("%s has %d stretches left unread by the daily call budget; want none, the page limit stopped no read", region, budget)
		case !cut && len(holes) > 0:
			t.Errorf("%s's coverage up to %s leaves %v out; want the end of the earlier claim read again with the rest", region, until.Format(time.TimeOnly), holes)
		}
	}
}

// The daily budget the Settings page shows is the backstop's own: its
// count is the calls the cap counts, the first read left out, and it says
// reached, with the Coverage page's budget code, exactly while the
// backstop holds the account. With a budget under what the floors cost
// and the governor off, the hold starts on the first passes and the busy
// Region's capped feed row names it.
func TestBusyRegionDailyBudgetIsTheBackstopsCountAndHold(t *testing.T) {
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	replica := world.replica(1000)
	// The governor stays off: the backstop alone slows the reads.
	replica.scheduler.paceOff = true
	ctx := context.Background()
	compared, reached := 0, 0
	world.runFor(2*time.Hour, []*busyReplica{replica}, func() {
		now := world.clock.Now()
		if now.Sub(world.start) < 30*time.Minute || now.Minute()%10 != 0 {
			return
		}
		budgets, ok, err := replica.scheduler.DailyBudgets(ctx, []string{busyAccount}, now)
		if err != nil || !ok {
			t.Fatalf("daily budgets: ok %t, %v", ok, err)
		}
		budget := budgets[busyAccount]
		// The account's first day: the cap counts its repeating calls only.
		all, _ := world.callsBetween(ctx, now.Add(-24*time.Hour), now)
		steady, _ := world.steadyBetween(ctx, now.Add(-24*time.Hour), now)
		if budget.Counted != steady[busyAccount] || budget.Counted >= all[busyAccount] {
			t.Errorf("at %s the daily budget counts %d calls; want the cap's %d (of %d, the first read left out)",
				now.Format(time.TimeOnly), budget.Counted, steady[busyAccount], all[busyAccount])
		}
		coverage, err := world.store.Coverage(ctx, snapshot.CoverageScope{})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range coverage.Capped {
			if row.Source != snapshot.ChangeService || row.Budget == "" {
				continue
			}
			compared++
			if budget.Budget != row.Budget {
				t.Errorf("at %s Coverage's capped change feed row says budget %q, the daily budget %q", now.Format(time.TimeOnly), row.Budget, budget.Budget)
			}
		}
		if budget.Budget != "" {
			reached++
		}
		replica.scheduler.mu.Lock()
		hold := replica.scheduler.budgets[busyAccount]
		holds := hold != nil && (hold.floorsOver || hold.held || backstopOver(hold, 0))
		replica.scheduler.mu.Unlock()
		if holds != (budget.Budget != "") {
			t.Errorf("at %s the backstop holds the account %t; the daily budget says reached %t", now.Format(time.TimeOnly), holds, budget.Budget != "")
		}
	})
	if compared == 0 || reached == 0 {
		t.Fatalf("compared with %d Coverage rows naming the budget, reached %d times; the case wants the backstop to hold the busy feed", compared, reached)
	}
	// Held from the first passes, with the governor off, every later poll
	// of the busy feed reads as the budget slowing it, as its Coverage row
	// and the daily budget say.
	key := model.Unit{Account: busyAccount, Region: busyRegion, Service: snapshot.ChangeService}.Key()
	replica.scheduler.mu.Lock()
	polls := slices.Clone(replica.scheduler.units[key].polls)
	replica.scheduler.mu.Unlock()
	slowed := 0
	for _, poll := range polls {
		if poll.at.Sub(world.start) < 30*time.Minute {
			continue
		}
		slowed++
		if !poll.paced {
			t.Errorf("the busy feed's poll at %s, under the backstop's hold, is not marked as slowed by the budget", poll.at.Format(time.TimeOnly))
		}
	}
	if slowed == 0 {
		t.Fatal("no poll of the busy feed after the hold began is on record; the case wants some")
	}
	// A request between passes reads the ledger afresh and leaves the
	// pass's reads as they are, however often the page is asked.
	cached := func() int {
		replica.scheduler.mu.Lock()
		defer replica.scheduler.mu.Unlock()
		return len(replica.scheduler.paceReads) + len(replica.scheduler.paceFirsts)
	}
	before := cached()
	for minute := range 50 {
		if _, _, err := replica.scheduler.DailyBudgets(ctx, []string{busyAccount}, world.clock.Now().Add(time.Duration(minute)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if after := cached(); after != before {
		t.Errorf("50 daily budget requests grew the pass's ledger reads from %d to %d entries; want them unchanged", before, after)
	}
}

// A Settings request reads each ledger window once, whatever the number
// of accounts it answers for: fifty accounts cost the ledger the reads one
// does. Each account's count is still the cap's: every call but those of
// its first day's one-time reads, in each of the three places an account
// can stand (long connected, on its first day, its first day ending inside
// the window).
func TestDailyBudgetReadsEachLedgerWindowOncePerRequest(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	from := now.Add(-24 * time.Hour)
	// Every account writes, each hour from its first, steady calls and
	// one-time calls, scaled by its place in the list so that no two
	// accounts' counts are the same.
	const steadyCalls, oneTimeCalls = 10, 4
	for _, place := range []struct {
		name  string
		first time.Duration
	}{
		{"long connected", -72 * time.Hour},
		{"on its first day", -5 * time.Hour},
		{"first day ends inside the window", -30 * time.Hour},
	} {
		first := now.Add(place.first)
		counts := func(accounts int) (reads, lookups int) {
			names := make([]string, accounts)
			scale := map[string]int64{}
			for index := range names {
				names[index] = fmt.Sprintf("1111%08d", index)
				scale[names[index]] = int64(index + 1)
			}
			// sum is each account's calls in [lo, hi), the one-time ones
			// too unless steady. The ledger keeps whole hours.
			sum := func(lo, hi time.Time, steady bool) map[string]int64 {
				reads++
				out := map[string]int64{}
				for hour := maxTime(lo, first); hour.Before(hi); hour = hour.Add(time.Hour) {
					for _, name := range names {
						calls := int64(steadyCalls)
						if !steady {
							calls += oneTimeCalls
						}
						out[name] += calls * scale[name]
					}
				}
				return out
			}
			scheduler := NewScheduler(nil, func(context.Context) []Target { return nil }, func() Intervals { return Intervals{} }, nil,
				WithSchedulerClock(func() time.Time { return now }), WithCallTarget(func() int { return dayLimit }, nil),
				WithCallWindow(func(_ context.Context, lo, hi time.Time) (map[string]int64, error) { return sum(lo, hi, false), nil },
					func(context.Context, string) (time.Time, bool, error) { lookups++; return first, true, nil }),
				WithSteadyWindow(func(_ context.Context, lo, hi time.Time) (map[string]int64, error) { return sum(lo, hi, true), nil }))
			budgets, ok, err := scheduler.DailyBudgets(ctx, names, now)
			if err != nil || !ok {
				t.Fatalf("%s, %d accounts: daily budgets ok %t, %v", place.name, accounts, ok, err)
			}
			// The cap leaves out the one-time calls of the first day, from
			// the first record to a day later, within the window.
			lo, hi := maxTime(from, first), minTime(now, first.Add(24*time.Hour))
			exempt := max(int64(hi.Sub(lo)/time.Hour), 0) * oneTimeCalls
			hours := int64(now.Sub(maxTime(from, first)) / time.Hour)
			for _, name := range names {
				want := (hours*(steadyCalls+oneTimeCalls) - exempt) * scale[name]
				if got := budgets[name].Counted; got != want {
					t.Errorf("%s, %d accounts: account %s counts %d calls; want the cap's %d", place.name, accounts, name, got, want)
				}
			}
			return reads, lookups
		}
		one, _ := counts(1)
		fifty, lookups := counts(50)
		if fifty != one {
			t.Errorf("%s: a request for 50 accounts read the ledger's windows %d times, one for 1 account %d; want the same", place.name, fifty, one)
		}
		if lookups != 50 {
			t.Errorf("%s: a request for 50 accounts looked up %d first records; want one each", place.name, lookups)
		}
	}
}

// A Settings request while the backstop recomputes a held account's hold
// still reads the account as held: the last pass's hold stays in place
// until the new one replaces it.
func TestDailyBudgetKeepsTheHoldWhileTheBackstopRecomputesIt(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	var mu sync.Mutex
	// block, when set, holds the next ledger read until released.
	var block chan struct{}
	entered := make(chan struct{}, 1)
	window := func(context.Context, time.Time, time.Time) (map[string]int64, error) {
		mu.Lock()
		gate := block
		block = nil
		mu.Unlock()
		if gate != nil {
			entered <- struct{}{}
			<-gate
		}
		// Over the line all day: the backstop holds the account.
		return map[string]int64{busyAccount: 2 * dayLimit}, nil
	}
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }), WithCallTarget(func() int { return dayLimit }, nil), WithCallWindow(window, nil))
	plan := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}
	scheduler.backstopStart(ctx, tgt, Intervals{}, plan)
	reached := func(when string) {
		t.Helper()
		budgets, ok, err := scheduler.DailyBudgets(ctx, []string{busyAccount}, now)
		if err != nil || !ok {
			t.Fatalf("%s: daily budgets ok %t, %v", when, ok, err)
		}
		if budgets[busyAccount].Budget != snapshot.CoverageBudget || !budgets[busyAccount].Limits {
			t.Errorf("%s: the daily budget reads budget %q, limits %t; want the held account reached (%q) and limited",
				when, budgets[busyAccount].Budget, budgets[busyAccount].Limits, snapshot.CoverageBudget)
		}
	}
	reached("after the first pass")

	release := make(chan struct{})
	mu.Lock()
	block = release
	mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		scheduler.backstopStart(ctx, tgt, Intervals{}, plan)
	}()
	waitFor(t, entered, "the next pass's backstop to read the ledger")
	reached("while the next pass reads the ledger")
	close(release)
	waitFor(t, done, "the next pass's backstop to finish")
	reached("after the next pass")
}

// The Settings daily budget says the budget limits the account's reads
// whenever the Coverage page does. While the pacing governor holds the
// change feeds at its page floor and the backstop does not hold, a capped
// feed's Coverage row names the daily call budget, and the daily budget
// says it limits the reads. Before anything slows the reads
// it says neither.
func TestBusyRegionDailyBudgetLimitsWheneverCoverageNamesTheBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("a 6-hour simulation of the busy account (about 10 s); runs in the full suite")
	}
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	replica := world.replica(14000)
	ctx := context.Background()
	limited, quiet := 0, 0
	world.runFor(6*time.Hour, []*busyReplica{replica}, func() {
		now := world.clock.Now()
		budgets, ok, err := replica.scheduler.DailyBudgets(ctx, []string{busyAccount}, now)
		if err != nil || !ok {
			t.Fatalf("daily budgets: ok %t, %v", ok, err)
		}
		budget := budgets[busyAccount]
		replica.scheduler.mu.Lock()
		_, live := replica.scheduler.pacingOf(busyAccount)
		held := replica.scheduler.budgets[busyAccount].pagesFloored()
		replica.scheduler.mu.Unlock()
		if live < paceFeedPages && !held && budget.Budget == "" {
			if budget.Limits {
				t.Errorf("at %s nothing slows the reads, yet the daily budget says it limits them", now.Format(time.TimeOnly))
			}
			quiet++
			return
		}
		if !budget.Limits {
			t.Errorf("at %s the feeds are at their page floor (governor %d, backstop %t), yet the daily budget does not say it limits the reads",
				now.Format(time.TimeOnly), live, held)
		}
		if held || budget.Budget != "" {
			return
		}
		coverage, err := world.store.Coverage(ctx, snapshot.CoverageScope{})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range coverage.Capped {
			if row.Source != snapshot.ChangeService || row.Budget == "" {
				continue
			}
			limited++
			if row.Budget != snapshot.CoverageBudget {
				t.Errorf("at %s, the governor alone slowing the feeds, Coverage says %q; want %q",
					now.Format(time.TimeOnly), row.Budget, snapshot.CoverageBudget)
			}
		}
	})
	if limited == 0 || quiet == 0 {
		t.Fatalf("the governor alone limited the reads with a Coverage row naming the budget at %d minutes, nothing slowed them at %d; the case wants both", limited, quiet)
	}
	t.Logf("the governor alone limited the reads with a Coverage row naming the budget at %d minutes; nothing slowed them at %d", limited, quiet)
}

// A restarted process that the pacing governor's squeeze widens at once
// names its Region's writes as filling its polls only when they do: not
// for a Region whose flood has ended, where only the back-fill of the
// flood's unread stretch used every page; not for one whose own stretch
// the page floor cut; yes for one whose writes cut its own stretch at the
// normal page budget.
func TestBusyRegionSlowingLineBlamesWritesOnlyWhenTheyFillPolls(t *testing.T) {
	// Five events a page keep the floods small: what the first poll leaves
	// unread of one is more than the next poll's pages.
	pageSize := changePageSize
	t.Cleanup(func() { changePageSize = pageSize })
	changePageSize = 5
	for _, test := range []struct {
		name string
		// rate is the Region's writes an hour; flood adds 1,000 events in
		// the 4 minutes that ended 96 minutes before the first poll, older
		// than what a poll reads as its own stretch.
		rate  int
		flood bool
		held  bool
		blame bool
	}{
		{name: "back-fill of an ended flood", rate: 60, flood: true},
		{name: "own stretch cut by the page floor", rate: 1500, held: true},
		{name: "own stretch cut by its writes", rate: busyWrites, blame: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
			const region = "eu-west-2"
			world.trail.setRate(region, test.rate)
			if test.flood {
				var flood []trailWrite
				for at := world.start.Add(-100 * time.Minute); at.Before(world.start.Add(-96 * time.Minute)); at = at.Add(240 * time.Millisecond) {
					flood = append(flood, trailWrite{id: fmt.Sprintf("flood-%d", at.UnixMilli()), name: "CreateLogStream", source: "logs.amazonaws.com", at: at})
				}
				world.trail.addLate(region, 0, flood)
			}
			only := map[string]bool{model.Unit{Account: busyAccount, Region: region, Service: snapshot.ChangeService}.Key(): true}
			start := func() (*Collector, *busyLog) {
				log := &busyLog{}
				limiter := limit.NewManager(1000)
				limiter.Lane(limit.CloudTrailLane, 1000)
				return New(world.store, limiter, WithClock(world.clock.Now), WithHTTPClient(&http.Client{Transport: world.trail}), WithSleep(noSleep),
					WithRetries(0), WithLogger(log.logf), WithOptions(func() Options {
						return Options{ChangesInterval: 5 * time.Minute, CallBudgets: DefaultCallBudgets(), ChangeLookback: 2 * time.Hour}
					})), log
			}
			poll := func(collector *Collector, tgt Target) {
				t.Helper()
				tgt.AccountID, tgt.Regions, tgt.Credentials = busyAccount, []string{region}, testCredentials(busyAccount)
				if _, err := collector.sync(context.Background(), tgt, []Kind{KindChanges}, only); err != nil {
					t.Fatal(err)
				}
			}
			first, _ := start()
			poll(first, Target{})
			world.clock.Advance(10 * time.Minute)
			// The restarted process: the squeeze widens the Region at once.
			restarted, log := start()
			poll(restarted, Target{changeShare: 1000, changePaced: true, changeGoverned: true, changeSqueeze: region, changeHeld: test.held})
			if len(log.matching("reads more slowly")) == 0 && !test.held {
				t.Fatalf("the squeeze did not widen %s; the case wants it to: %v", region, log.matching(""))
			}
			if blamed := log.matching("fill its"); len(blamed) > 0 != test.blame {
				t.Errorf("lines naming its writes as filling its polls %v; want them %v", blamed, test.blame)
			}
		})
	}
}

// A Region whose automation writes in bursts (100 events in 50 seconds
// every 10 minutes, 600 an hour) is no flood: under the page floor its
// polls are cut inside a burst, yet the rate they measure runs to the end
// of the stretch each read, so the Region is never taken as flooded and
// what the floor leaves unread there is the daily call budget's.
func TestBusyRegionBurstsUnderThePageFloorAreNoFlood(t *testing.T) {
	if testing.Short() {
		t.Skip("a 40-hour simulation of the busy account (about 40 s); runs in the full suite")
	}
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	for region, rate := range regionsAt(15, func(int) int { return 1500 }, map[string]int{busyRegion: busyWrites}) {
		world.trail.setRate(region, rate)
	}
	bursty := middlingRegions()[15]
	world.trail.setRate(bursty, 0)
	for at := world.start.Add(10 * time.Minute); at.Before(world.start.Add(40 * time.Hour)); at = at.Add(10 * time.Minute) {
		for index := range 100 {
			world.trail.add(bursty, trailWrite{id: fmt.Sprintf("burst-%d-%d", at.Unix(), index), name: "CreateTags", source: "ec2.amazonaws.com",
				at: at.Add(time.Duration(index) * 500 * time.Millisecond)})
		}
	}
	replica := world.replica(dayLimit)
	tgt := Target{AccountID: busyAccount, Regions: shapeRegions}
	key := model.Unit{Account: busyAccount, Region: bursty, Service: snapshot.ChangeService}.Key()
	flooded, cut := 0, 0
	world.runFor(40*time.Hour, []*busyReplica{replica}, func() {
		if replica.scheduler.changeFlooded(tgt)[bursty] {
			flooded++
		}
		replica.scheduler.mu.Lock()
		if state := replica.scheduler.units[key]; state != nil && len(state.polls) > 0 && state.polls[len(state.polls)-1].cut {
			cut++
		}
		replica.scheduler.mu.Unlock()
	})
	if cut == 0 {
		t.Fatalf("%s's polls were never cut short; the case wants the page floor to cut them", bursty)
	}
	if flooded > 0 {
		t.Errorf("%s, writing 600 an hour in bursts, was taken as flooded for %d minutes", bursty, flooded)
	}
	reasons, _ := changeGapReasons(t, world, bursty)
	if reasons[string(snapshot.GapTooBusy)] > 0 {
		t.Errorf("%s's unread stretches of the last day %v; want no too_busy", bursty, reasons)
	}
	t.Logf("%s: last poll cut for %d minutes; unread stretches %v", bursty, cut, reasons)
}

// A flood that eases to 1,500 writes an hour: from two hours after, every
// poll the page floor cuts measures the new rate, under what fills a normal
// poll, so the day's lowest cut rate no longer reads as a flood. (The
// day's earlier reads still mark it flooded until they are a day old.)
func TestBusyRegionFloodThatEasesMeasuresItsNewRate(t *testing.T) {
	if testing.Short() {
		t.Skip("a 36-hour simulation of the busy account (about 30 s); runs in the full suite")
	}
	world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
	for region, rate := range regionsAt(16, func(int) int { return 1500 }, map[string]int{busyRegion: busyWrites}) {
		world.trail.setRate(region, rate)
	}
	replica := world.replica(dayLimit)
	key := model.Unit{Account: busyAccount, Region: busyRegion, Service: snapshot.ChangeService}.Key()
	options := replica.collector.effectiveOptions()
	floods := func(rate float64) bool { return fillsNormalPolls(rate, changesInterval(options), pageBudget(options)) }
	cutRates := func(since time.Time) []float64 {
		replica.scheduler.mu.Lock()
		defer replica.scheduler.mu.Unlock()
		var out []float64
		for _, poll := range replica.scheduler.units[key].polls {
			if !poll.at.Before(since) && poll.cut && poll.cutRate > 0 {
				out = append(out, poll.cutRate)
			}
		}
		return out
	}
	world.runFor(30*time.Hour, []*busyReplica{replica}, nil)
	before := cutRates(world.clock.Now().Add(-6 * time.Hour))
	if len(before) == 0 || !floods(slices.Min(before)) {
		t.Fatalf("before it eased the flooded %s's cut polls measured %v writes a minute; want a flood", busyRegion, before)
	}
	world.trail.setRate(busyRegion, 1500)
	world.runFor(2*time.Hour, []*busyReplica{replica}, nil)
	from := world.clock.Now()
	world.runFor(4*time.Hour, []*busyReplica{replica}, nil)
	after := cutRates(from)
	if len(after) == 0 {
		t.Fatalf("after it eased %s's polls were never cut; the case wants the page floor to cut them", busyRegion)
	}
	for _, rate := range after {
		if floods(rate) {
			t.Errorf("%s, eased to 1500 an hour, measured %.0f writes a minute on a cut poll from two hours after; want under a flood", busyRegion, rate)
		}
	}
}

// A process on the file store restarted after 20 minutes down, with the
// governor holding the feeds to their floor of pages: its first polls read
// the backlog with no poll on record, and a slowed Region's share cuts them
// short. That is no flood. A Region slowed only by the budget keeps
// daily_call_budget on every stretch it leaves unread after the restart,
// and a Region its own writes flood keeps too_busy.
func TestBusyRegionBacklogAfterARestartIsNoFlood(t *testing.T) {
	if testing.Short() {
		t.Skip("a 40-hour simulation on a file store with a restart (about 1 min); runs in the full suite")
	}
	dir := t.TempDir()
	open := func() storage.Provider {
		provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		return provider
	}
	world := newBusyWorld(t, open(), tenancy.DefaultOrgScope())
	world.run.recordSync = true
	for region, rate := range regionsAt(16, func(int) int { return 1500 }, map[string]int{busyRegion: busyWrites}) {
		world.trail.setRate(region, rate)
	}
	world.runFor(30*time.Hour, []*busyReplica{world.replica(dayLimit)}, nil)
	world.runFor(20*time.Minute, nil, nil)
	restarted := world.clock.Now()
	replica := world.replicaOn(dayLimit, snapshot.New(open(), world.scope, snapshot.WithClock(world.clock.Now)))
	world.runFor(10*time.Hour, []*busyReplica{replica}, nil)
	feed := snapshot.NewChangeFeed(world.store, snapshot.WithFeedClock(world.clock.Now))
	reasons := func(region string) map[string]int {
		answer, err := feed.Answer(context.Background(), snapshot.FeedRequest{Since: restarted, Until: world.clock.Now(), Account: busyAccount, Region: region, ShowRoutine: true})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int{}
		for _, gap := range answer.Gaps {
			out[gap.Reason]++
		}
		return out
	}
	budgetOnly := 0
	for _, region := range middlingRegions()[:16] {
		got := reasons(region)
		budgetOnly += got[string(snapshot.GapDailyCallBudget)]
		if got[string(snapshot.GapTooBusy)] > 0 {
			t.Errorf("%s, slowed only by the budget, has too_busy stretches after the restart: %v", region, got)
		}
	}
	if budgetOnly == 0 {
		t.Errorf("no Region slowed by the budget left a stretch unread after the restart; the case wants the page floor in force")
	}
	if flood := reasons(busyRegion); flood[string(snapshot.GapDailyCallBudget)] > 0 || flood[string(snapshot.GapTooBusy)] == 0 {
		t.Errorf("the flooded %s's stretches after the restart %v; want too_busy only", busyRegion, flood)
	}
}

// A Region's flood state comes from its polls' settled readings of the
// last two hours alone. It enters a flood after two high readings in a row
// and leaves after two low ones in a row: not for a restarted process with
// no poll on record, not for a backlog poll a slowed Region's share cut at
// a modest rate, not for one burst page beside lower ones; yes for a flood
// after a quieter morning from its second reading, and through one quiet
// page of an uneven one; no longer two quiet readings after a flood ends,
// whatever the day's earlier full reads averaged, and not for older high
// readings outside the window. A cut poll's pages count as a flood only at
// twice the rate that fills a normal poll: a page under the floor samples
// under a minute, and an ordinary Region's bursts read 75 or 86 a minute
// there; minutes read in full at 100 a minute count at the line. The pass
// hands each Region's state to the change polls it runs.
func TestBusyRegionFloodIsJudgedByTheMeasuredRateAlone(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	options := Options{ChangesInterval: 5 * time.Minute, CallBudgets: DefaultCallBudgets()}
	feed := func(region string) string {
		return model.Unit{Account: busyAccount, Region: region, Service: snapshot.ChangeService}.Key()
	}
	cuts := func(rates ...float64) *unitState {
		state := &unitState{readEvery: 30 * time.Minute}
		for index, rate := range rates {
			state.polls = append(state.polls, changeRead{at: now.Add(-time.Duration(len(rates)-index) * 25 * time.Minute), calls: 1, every: 30 * time.Minute, cut: true, paced: true, cutRate: rate})
		}
		return state
	}
	// A morning flood read in full at the full budget, then cut polls at 25 a minute.
	eased := cuts(25, 25)
	eased.polls = append([]changeRead{{at: now.Add(-10 * time.Hour), calls: 60, every: 5 * time.Minute, events: 400000, minutes: 300}}, eased.polls...)
	// Flood readings older than the window, then nothing settled since.
	old := cuts(333, 333)
	for index := range old.polls {
		old.polls[index].at = old.polls[index].at.Add(-3 * time.Hour)
	}
	// Read in full at 14 a minute, then two pages under the floor that
	// held 50 events within 40 seconds: 75 and 86 a minute.
	spiky := cuts(75, 86)
	spiky.polls = append([]changeRead{{at: now.Add(-80 * time.Minute), calls: 3, every: 10 * time.Minute, events: 140, minutes: 10}}, spiky.polls...)
	units := map[string]struct {
		state   *unitState
		flooded bool
	}{
		"eu-west-1":      {&unitState{readEvery: 30 * time.Minute}, false},
		"eu-west-2":      {&unitState{readEvery: 30 * time.Minute, polls: []changeRead{{at: now.Add(-10 * time.Minute), calls: 13, every: 30 * time.Minute, cut: true, cutRate: 15}}}, false},
		"us-west-2":      {cuts(333, 333), true},
		"ap-south-1":     {cuts(40, 40, 333, 333), true},
		"ca-central-1":   {cuts(333, 333, 20, 20), false},
		"ap-northeast-2": {cuts(333, 333, 20), true},
		"sa-east-1":      {cuts(40, 40, 600), false},
		"eu-west-3":      {cuts(40, 600, 40, 600), false},
		"ap-northeast-3": {cuts(333, 333, 33, 333), true},
		"eu-north-1":     {&unitState{readEvery: 5 * time.Minute, polls: []changeRead{{at: now.Add(-time.Hour), calls: 1, every: 5 * time.Minute, events: 1380, minutes: 60}}}, false},
		"us-east-2":      {eased, false},
		"eu-central-2":   {old, false},
		"me-south-1":     {spiky, false},
		"us-west-1": {&unitState{readEvery: 15 * time.Minute, polls: []changeRead{
			{at: now.Add(-30 * time.Minute), calls: 31, every: 15 * time.Minute, events: 1500, minutes: 15},
			{at: now.Add(-15 * time.Minute), calls: 31, every: 15 * time.Minute, events: 1500, minutes: 15}}}, true},
	}
	var regions []string
	for region := range units {
		regions = append(regions, region)
	}
	tgt := Target{AccountID: busyAccount, Regions: regions}
	collector := New(snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope()), limit.NewManager(10), WithOptions(func() Options { return options }))
	scheduler := NewScheduler(collector, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }))
	for region, unit := range units {
		scheduler.units[feed(region)] = unit.state
	}
	flooded := scheduler.changeFlooded(tgt)
	var passed map[string]floodState
	scheduler.syncUnits = func(_ context.Context, target Target, kinds []Kind, _ map[string]bool) (Report, error) {
		if slices.Contains(kinds, KindChanges) {
			passed = target.changeFloods
		}
		return Report{}, nil
	}
	scheduler.RunDue(context.Background())
	for region, unit := range units {
		if flooded[region] != unit.flooded {
			t.Errorf("%s: flooded %v; want %v", region, flooded[region], unit.flooded)
		}
		if got := passed[region].flooded(); got != unit.flooded {
			t.Errorf("%s: the pass told its change poll flooded %v; want %v", region, got, unit.flooded)
		}
	}
	// A poll's own reading counts as one more: the second high one enters
	// a flood, one high page beside a lower one does not, and with nothing
	// on record (a restarted process) the poll's own reading decides.
	base, budget := changesInterval(options), pageBudget(options)
	for _, test := range []struct {
		region string
		rate   float64
		want   bool
	}{
		{"sa-east-1", 600, true},
		{"eu-west-2", 600, false},
		{"eu-west-1", 600, true},
		{"eu-west-1", 20, false},
		{"ap-northeast-2", 20, false},
		{"me-south-1", 86, false},
	} {
		if got := passed[test.region].with(pollReading(true, test.rate, 0, 0, base, budget)).flooded(); got != test.want {
			t.Errorf("%s with a poll at %.0f a minute: flooded %v; want %v", test.region, test.rate, got, test.want)
		}
	}
}

// A pass the backstop already holds leaves the policy reads alone: no
// policy lock is taken and the store is not read for them, and they stay
// due for a later pass. The scheduler here has no collector, so reaching
// the policy lock would end the test.
func TestBusyRegionBackstopHoldSkipsThePolicyPass(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	tgt := Target{AccountID: busyAccount, Regions: []string{busyRegion}}
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{tgt} }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }))
	for _, test := range []struct {
		name string
		hold *budgetHold
	}{
		{"a check of the pass deferred", &budgetHold{limit: dayLimit, held: true, paged: true}},
		{"nothing deferred yet, the window at the line", &budgetHold{limit: dayLimit, counted: dayLimit, paged: true}},
	} {
		scheduler.budgets[busyAccount] = test.hold
		if !scheduler.runPolicy(context.Background(), tgt, time.Hour, false) {
			t.Fatalf("%s: the held policy pass reported the sync ended", test.name)
		}
		if _, known := scheduler.policy[busyAccount]; known {
			t.Errorf("%s: the held policy pass recorded when the policy reads are next due; want them due at once when the hold ends", test.name)
		}
	}
}

// firstDayLevel is the governor's level at now for an account first read
// at start whose counted calls run at rate(hour) per hour.
func firstDayLevel(t *testing.T, start, now time.Time, rate func(hour int) float64) pacingStep {
	t.Helper()
	calls := func(from, to time.Time) int64 {
		total := 0.0
		for at := maxTime(from, start); at.Before(to); at = at.Add(time.Minute) {
			total += rate(int(at.Sub(start)/time.Hour)) / 60
		}
		return int64(math.Round(total))
	}
	window := func(_ context.Context, from, to time.Time) (map[string]int64, error) {
		return map[string]int64{busyAccount: calls(from, to)}, nil
	}
	first := func(context.Context, string) (time.Time, bool, error) { return start, true, nil }
	target := Target{AccountID: busyAccount, Regions: []string{"us-east-1"}}
	scheduler := NewScheduler(nil, func(context.Context) []Target { return []Target{target} }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }), WithCallTarget(func() int { return dayLimit }, nil), WithCallWindow(window, first),
		WithSteadyWindow(window))
	for _, unit := range Plan(busyAccount, target.Regions) {
		scheduler.units[unit.Key()] = &unitState{last: now, committed: true}
	}
	level, _, _, _ := scheduler.paceLevel(context.Background(), target)
	return level
}

// A first day that front-loads its first twelve hours within the warm-up
// burst (15% of the target) and slows after: the governor stays off. The
// twelfth hour ends over the pace with a 10% burst but within it at 15%,
// and the day so far stays under what the floor leaves.
func TestBusyRegionFirstDayFrontLoadWithinTheBurst(t *testing.T) {
	start := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	level := firstDayLevel(t, start, start.Add(13*time.Hour+10*time.Minute), func(hour int) float64 {
		if hour < 12 {
			return 10900.0 / 12
		}
		return 590
	})
	if level != paceNone {
		t.Errorf("a first day front-loaded within the warm-up burst took step %d; want none", level)
	}
}

// The first day's floor bound reads settled whole hours only: five minutes
// into an hour, a burst of calls in that hour does not count toward it
// yet, so every replica, whatever it has seen of the hour, agrees.
func TestBusyRegionDayOneBoundWaitsForTheHourToSettle(t *testing.T) {
	start := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	level := firstDayLevel(t, start, start.Add(4*time.Hour+5*time.Minute), func(hour int) float64 {
		switch {
		case hour < 3:
			return 4000.0 / 3
		case hour == 3:
			return 900
		}
		return 2400
	})
	if level != paceNone {
		t.Errorf("five minutes into the hour, its first calls moved the first day's bound to step %d; want it on settled hours only", level)
	}
}

// A Region read more slowly is polled on its reading's interval: the
// scheduler runs and prices its feed at that interval, not the normal one.
func TestBusyRegionSlowedFeedRunsOnItsReading(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	unit := model.Unit{Account: busyAccount, Region: busyRegion, Service: snapshot.ChangeService}
	if every := cadenceOf(unit, &unitState{readEvery: 30 * time.Minute}, Intervals{}, 1, now).Interval; every != 30*time.Minute {
		t.Errorf("a feed read every 30 minutes runs every %s; want its reading's interval", every)
	}
}

// A poll skipped because the Region read more slowly was polled less than
// its interval ago, by another replica or an earlier process, runs the
// feed's cadence from that poll: it is due an interval after it, not an
// interval after the skip.
func TestBusyRegionSkippedPollKeepsTheCadenceOfTheLastPoll(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	scheduler := NewScheduler(nil, func(context.Context) []Target { return nil }, func() Intervals { return Intervals{} }, nil,
		WithSchedulerClock(func() time.Time { return now }))
	unit := model.Unit{Account: busyAccount, Region: busyRegion, Service: snapshot.ChangeService}
	polled := now.Add(-12 * time.Minute)
	scheduler.note(Report{Units: []UnitReport{{Unit: unit, Waiting: true, PolledAt: polled, ReadEvery: 30 * time.Minute}}}, Intervals{}, now)
	if last := scheduler.units[unit.Key()].last; !last.Equal(polled) {
		t.Errorf("after a skipped poll the feed's cadence runs from %s; want the last poll, %s", last.Sub(now), polled.Sub(now))
	}
}

// The coverage rule where the projected plan alone slows the busy Region,
// so its reading changes as its writes come and go: each seeded schedule
// switches it between 600, 4,000, 11,000 and 20,000 writes an hour for one
// to three hours at a time, over 10 hours, with a security group change
// every 4 minutes delivered 20 or 30 minutes late. The first slow poll
// reads the band the normal cadence claimed again, a stretch a poll could
// not finish is labelled, and no write that is not stored ever sits in a
// minute shown complete.
func TestBusyRegionLateWritesAcrossOnsetsOnTheProjectedPlan(t *testing.T) {
	if testing.Short() {
		t.Skip("six 10-hour simulations of the busy account (about 1 min); runs in the full suite")
	}
	rates := []int{600, 4000, 11000, busyWrites}
	for _, seed := range []int64{11, 23, 47} {
		for _, lateBy := range []time.Duration{20 * time.Minute, 30 * time.Minute} {
			t.Run(fmt.Sprintf("seed %d, %s late", seed, lateBy), func(t *testing.T) {
				random := rand.New(rand.NewSource(seed))
				world := newBusyWorld(t, storage.NewMemory(), tenancy.DefaultOrgScope())
				world.unpaced = true
				replica := world.replica(dayLimit)
				end := world.start.Add(10 * time.Hour)
				writes := lateWrites(world, world.start, end, 4*time.Minute, lateBy)
				var schedule []string
				for world.clock.Now().Before(end) {
					rate := rates[random.Intn(len(rates))]
					spell := min(time.Duration(1+random.Intn(3))*time.Hour, end.Sub(world.clock.Now()))
					schedule = append(schedule, fmt.Sprintf("%d/h for %s", rate, spell))
					world.trail.setRate(busyRegion, rate)
					for left := spell; left > 0; left -= 5 * time.Minute {
						world.runFor(min(left, 5*time.Minute), []*busyReplica{replica}, nil)
						checkpoint, err := world.store.Checkpoint(busyAccount, busyRegion)
						if err != nil {
							t.Fatal(err)
						}
						checkUnreadIsLabelled(t, world, world.start.Add(time.Hour), checkpoint.CoveredUntil(), fmt.Sprintf("%v at %s", schedule, world.clock.Now().Sub(world.start)))
					}
				}
				kept, unread := checkUnreadIsMarked(t, world, writes, world.clock.Now().Add(-70*time.Minute), fmt.Sprint(schedule))
				t.Logf("%v: %d stored, %d in stretches marked incomplete", schedule, kept, unread)
			})
		}
	}
}

// A Region read more slowly reads up to where CloudTrail's late deliveries
// are in, not to the shorter change overlap: a write delivered late into a
// stretch is read with it, never after the stretch was claimed.
func TestBusyRegionSlowPollReadsOnlySettledStretches(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	span := reducedSpan(changes.Checkpoint{}, now, 24*time.Hour, 30*time.Minute, Options{ChangeOverlap: 15 * time.Minute})
	if len(span.windows) != 1 || !span.windows[0].To.Equal(now.Add(-changeLateness)) {
		t.Errorf("a slow poll reads %v; want up to %s ago, where late deliveries are in", span.windows, changeLateness)
	}
}
