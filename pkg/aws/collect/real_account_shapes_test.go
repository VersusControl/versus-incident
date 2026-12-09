package collect

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// The real account shapes: three accounts read with the shipped defaults
// and every enabled Region, as their call ledgers recorded them. Each has
// 18 Regions turned on; the workloads live in one Region (an EKS cluster
// behind 20 or so target groups, some unhealthy), a landing-zone Region
// holds the baseline stacks, keys, a function and a Config recorder with
// GuardDuty on, and the other Regions hold only what AWS gives every
// Region (the default VPC) and a copy of the organization trail. The calls
// one run of each unit makes are the ledger's, per Region; a change poll
// makes as many calls as its Region's write rate needs at 50 events a
// page. The us-east-1 poll reads the account's global stream from the same
// pages.

// shapeRegions are the 18 Regions every real account has turned on.
var shapeRegions = []string{"ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ap-south-1", "ap-southeast-1", "ap-southeast-2",
	"ap-southeast-5", "ca-central-1", "eu-central-1", "eu-north-1", "eu-west-1", "eu-west-2", "eu-west-3", "sa-east-1", "us-east-1", "us-east-2",
	"us-west-1", "us-west-2"}

// emptyRegionCalls are the calls one run of each unit makes in a Region
// with nothing in it; a unit not listed makes one.
var emptyRegionCalls = map[string]int{
	"ec2": 2, "elbv2": 2, "rds": 2, "vpc": 8, "ram": 5, "sns": 3, "lambda": 2, serviceTrails: 2, serviceSupportDates: 2, serviceQuotas: 3,
	serviceTransitGateway: 2, serviceDBSnapshots: 2, serviceAPIAuth: 2, serviceDatabaseEvents: 2, servicePublicImages: 2,
}

// findingsStatusCalls are the calls a detection service's daily status
// read makes on top of its findings.
var findingsStatusCalls = map[string]int{serviceGuardDuty: 2, serviceInspector: 1, serviceAccessAnalyzer: 1, serviceSecurityHub: 0}

// regionShape is one Region of an account that holds something.
type regionShape struct {
	// calls are the calls one run of each unit makes, over the empty mix.
	calls map[string]int
	// workload are the units that find something there; unhealthy are the
	// health units that report a problem, which keeps them on the fast
	// cadence; on are the detection services that are on, with the calls
	// each hourly findings read makes.
	workload  []string
	unhealthy []string
	on        map[string]int
	// feed is the calls one change poll makes, the re-reads its changes
	// drive included.
	feed int
	// churn are the writes each change poll of the Region finds (a busy
	// account's tags, volumes and security groups): the scheduler re-reads
	// the units they make stale.
	churn []model.Change
	// hotCalls are the calls a run on the fast cadence makes when it reads
	// only what made the unit fast (the unhealthy target groups and the
	// two lists), by unit; a unit not listed reads everything every run.
	hotCalls map[string]int
	// writesPerHour, when set, prices the Region's change polls by the
	// stretch each one reads, as the poller plans it (planChangeSpan), at
	// 50 events a page, instead of feed.
	writesPerHour int
}

// accountShape is one real account.
type accountShape struct {
	name    string
	account string
	regions map[string]regionShape
	// global are the calls one run of each global unit makes; globalFeed
	// those of one poll of the account's global change feed.
	global     map[string]int
	globalFeed int
}

// landingZone is the Region every account's landing zone uses: baseline
// stacks, keys, a function, topics and rules, a Config recorder, and
// GuardDuty on with one page of high findings.
func landingZone(stacks, keys int) regionShape {
	return regionShape{calls: map[string]int{"cloudformation": 1 + stacks, serviceKMS: 1 + keys, "eventbridge": 3, "guardduty": 2},
		workload: []string{"cloudformation", serviceKMS, "lambda", "sns", "eventbridge", serviceConfig, serviceGuardDuty, snapshot.TagService},
		on:       map[string]int{serviceGuardDuty: 2}, feed: 1}
}

// workloadRegion is the Region that runs an account's EKS cluster.
func workloadRegion(calls map[string]int, feed int, on map[string]int) regionShape {
	return regionShape{calls: calls, feed: feed, on: on, unhealthy: []string{"elbv2", "ec2"},
		workload: []string{"cloudformation", "cloudwatch", "ec2", "ecs", "elbv2", "rds", "eks", "lambda", "sqs", "sns", "eventbridge", serviceKMS,
			serviceECR, serviceVolumes, serviceInsights, serviceGuardDuty, serviceConfig, "auto-scaling"}}
}

// realAccountShapes are the accounts of the real read-only runs.
func realAccountShapes() []accountShape {
	return []accountShape{
		{name: "development", account: "123400000021", globalFeed: 2,
			global: map[string]int{"s3": 134, serviceS3Policy: 45, serviceRoleUse: 85, "iam": 2, "route53": 4},
			regions: map[string]regionShape{
				"ap-southeast-5": workloadRegion(map[string]int{"cloudformation": 11, "elbv2": 23, "eks": 5, "eventbridge": 6, serviceKMS: 37,
					serviceFunctionURLs: 21, serviceAPIAuth: 21, serviceDBSnapshots: 7, "sqs": 12, snapshot.TagService: 9, "vpc": 24, serviceInsights: 2,
					"guardduty": 4}, 3, map[string]int{serviceGuardDuty: 2}),
				"ap-southeast-1": landingZone(6, 4),
				// The certificates CloudFront uses live in us-east-1.
				"us-east-1": {calls: map[string]int{serviceCertificates: 2, serviceKMS: 3}, workload: []string{serviceCertificates}, feed: 1},
			}},
		{name: "staging", account: "123400000022", globalFeed: 2,
			global: map[string]int{"s3": 83, serviceS3Policy: 28, serviceRoleUse: 54, "iam": 2, "route53": 2},
			regions: map[string]regionShape{
				"ap-southeast-5": workloadRegion(map[string]int{"cloudformation": 9, "elbv2": 21, "eks": 5, "eventbridge": 4, serviceKMS: 24,
					serviceFunctionURLs: 15, serviceAPIAuth: 10, serviceDBSnapshots: 10, "sqs": 11, snapshot.TagService: 17, "vpc": 24, serviceInsights: 3,
					"guardduty": 4}, 4, map[string]int{serviceGuardDuty: 2}),
				"ap-southeast-1": landingZone(6, 2),
				"us-east-1":      {calls: map[string]int{serviceCertificates: 1}, workload: []string{serviceCertificates}, feed: 1},
			}},
		{name: "shared infrastructure", account: "123400000023", globalFeed: 2,
			global: map[string]int{"s3": 18, serviceS3Policy: 6, serviceRoleUse: 24, "iam": 2, "route53": 33},
			regions: map[string]regionShape{
				// Inspector is on here: its instance and function findings
				// take a few pages an hour.
				"ap-southeast-5": workloadRegion(map[string]int{"cloudformation": 4, "elbv2": 25, "eks": 4, "eventbridge": 11, serviceKMS: 16,
					serviceECR: 181, serviceFunctionURLs: 3, serviceAPIAuth: 3, snapshot.TagService: 10, "vpc": 24, serviceInsights: 2, "guardduty": 4},
					5, map[string]int{serviceGuardDuty: 2, serviceInspector: 6}),
				"ap-southeast-1": landingZone(6, 2),
			}},
		dataDevShape(),
	}
}

// dataDevShape is the real data account: one busy Region runs a dev EKS
// cluster behind 47 target groups, 7 of them unhealthy for days, with
// about 1,100 CloudTrail writes an hour, every poll finding tags, volumes
// and security groups changed, whose units the scheduler re-reads; a
// landing-zone Region; 16 quiet Regions, us-east-1 among them.
func dataDevShape() accountShape {
	busy := workloadRegion(map[string]int{"cloudformation": 5, "elbv2": 43, "eks": 4, "eventbridge": 11, serviceKMS: 51, serviceECR: 21,
		serviceFunctionURLs: 6, serviceAPIAuth: 2, serviceDBSnapshots: 3, "sqs": 2, snapshot.TagService: 14, "vpc": 8, serviceVolumes: 2,
		serviceInsights: 3, "guardduty": 4},
		// Two pages a poll at 1,100 writes an hour.
		2, map[string]int{serviceGuardDuty: 2})
	busy.hotCalls = map[string]int{"elbv2": 2 + 7}
	// Every poll finds tags, volumes and security groups changing.
	busy.churn = []model.Change{{Service: "ec2", EventSource: "ec2.amazonaws.com", EventName: "CreateTags"},
		{Service: "ec2", EventSource: "ec2.amazonaws.com", EventName: "CreateVolume"},
		{Service: "ec2", EventSource: "ec2.amazonaws.com", EventName: "AuthorizeSecurityGroupIngress"}}
	lz := landingZone(11, 14)
	lz.on[serviceInspector] = 3
	return accountShape{name: "data", account: "123400000024", globalFeed: 2,
		global:  map[string]int{"s3": 90, serviceS3Policy: 29, serviceRoleUse: 87, "iam": 2, "route53": 2},
		regions: map[string]regionShape{"ap-southeast-5": busy, "ap-southeast-1": lz}}
}

// shapeRun is a compressed day of one account shape on the real scheduler,
// its units answered from the shape.
type shapeRun struct {
	shape accountShape
	clock *fakeClock
	store *snapshot.Store
	// quietless reads every Region as if it held a workload: the scheduler
	// as it was before quiet Regions.
	quietless bool
	// recordSync stores each committed run's sync status, as the collector
	// does, so a restarted scheduler reads when each unit last ran, and
	// keeps each run's call ledger row in ledgerRows, so it prices what ran.
	recordSync bool
	ledgerRows []storage.AWSCallCount

	mu         sync.Mutex
	calls      map[string]int64
	statusRead map[string]time.Time
	// ranAt holds when each unit ran, by unit key.
	ranAt map[string][]time.Time
	// writes are, by Region, the write events its change feed finds on
	// its next poll.
	writes map[string][]model.Change
	// fullAt is when each unit with hotCalls last read everything.
	fullAt map[string]time.Time
	// feedsDenied are the Regions whose change polls AWS denies; failing
	// the units whose runs never commit.
	feedsDenied map[string]bool
	failing     map[string]bool
	// catchUp, until catchUpUntil, is how many calls each change poll of
	// the Regions with a workload makes reading back history (the first
	// day's back-fill); marked says the poll reports them as catch-up.
	catchUp      int
	catchUpUntil time.Time
	marked       bool
	// named holds, by unit key, the resources each re-read fetched alone;
	// a whole read is an empty entry.
	named map[string][][]string
	// newest is, by Region, the newest event its last priced poll read.
	newest map[string]time.Time
}

// feedDelay is how long after it happens CloudTrail shows a busy Region's
// newest event.
const feedDelay = 5 * time.Minute

// spanPoll prices one change poll of a Region priced by its write rate,
// and how many of its pages are catch-up:
// the poller's plan for its windows from the stored coverage and the
// newest event the last poll read, at 50 events a page. Only a sweep
// claims coverage, settled ChangeOverlap back. The caller holds run.mu.
func (run *shapeRun) spanPoll(unit model.Unit, rate int, now time.Time) (calls, catchUp int, err error) {
	options := Options{ChangeOverlap: DefaultChangeOverlap}
	sincePoll := time.Duration(0)
	if runs := run.ranAt[unit.Key()]; len(runs) > 0 {
		sincePoll = now.Sub(runs[len(runs)-1])
	}
	steadyFrom := now.Add(-steadySpan(options, sincePoll))
	for _, region := range run.pollRegions(unit.Region) {
		checkpoint, err := run.store.Checkpoint(unit.Account, region)
		if err != nil {
			return 0, 0, err
		}
		span := planChangeSpan(checkpoint, now, DefaultChangeLookback, run.newest[region], time.Time{}, options)
		if region == unit.Region {
			for _, window := range span.windows {
				pages := max(1, int(math.Ceil(float64(rate)*window.To.Sub(window.From).Hours()/float64(changePageSize))))
				// The pages a steady poll reads too, as the poller counts
				// them: those reaching back to steadyFrom. The rest read
				// history back (the first poll's back-fill) and are
				// catch-up.
				steady := 0
				if window.To.After(steadyFrom) {
					from := window.From
					if from.Before(steadyFrom) {
						from = steadyFrom
					}
					steady = min(pages, max(1, int(math.Ceil(float64(rate)*window.To.Sub(from).Hours()/float64(changePageSize)))))
				}
				calls += pages
				catchUp += pages - steady
			}
		}
		var covered []changes.Interval
		if span.sweep {
			covered = []changes.Interval{{From: span.windows[0].From, To: now.Add(-DefaultChangeOverlap)}}
		}
		if err := run.store.AppendChanges(unit.Account, region, nil, covered, ""); err != nil {
			return 0, 0, err
		}
		run.newest[region] = now.Add(-feedDelay)
	}
	return calls, catchUp, nil
}

// namedCalls are the calls a re-read of named resources makes: one
// filtered list per kind of resource for the network reads (interfaces
// gone since are simply not in the answer), a state and a policy read per
// key, one tag read per 100 ARNs.
func namedCalls(service string, arns []string) int {
	switch service {
	case serviceKMS:
		return 2 * len(arns)
	case snapshot.TagService:
		return (len(arns) + taggingARNListSize - 1) / taggingARNListSize
	}
	kinds := map[string]bool{}
	for _, arn := range arns {
		kind, _, _, _ := arnKind(arn)
		kinds[kind] = true
	}
	return len(kinds)
}

// ledger is every call the run made but its one-time rows (catch-up,
// first reads), the way the stored ledger's steady totals read an
// account's day.
func (run *shapeRun) ledger(context.Context, time.Time) (map[string]int64, error) {
	run.mu.Lock()
	defer run.mu.Unlock()
	var total int64
	for key, count := range run.calls {
		if !OneTimeSource(lastPart(key, "/")) {
			total += count
		}
	}
	return map[string]int64{run.shape.account: total}, nil
}

// pollRegions are the pairs one change poll of region records: us-east-1's
// records the account's global stream too.
func (run *shapeRun) pollRegions(region string) []string {
	if region == "us-east-1" {
		return []string{region, model.GlobalRegion}
	}
	return []string{region}
}

// denyFeed makes AWS deny the change polls of region from now on.
func (run *shapeRun) denyFeed(region string) {
	run.mu.Lock()
	defer run.mu.Unlock()
	run.feedsDenied[region] = true
}

// write makes a write event happen in region now: the Region's change
// feed finds it on its next poll.
func (run *shapeRun) write(region string, change model.Change) {
	run.mu.Lock()
	defer run.mu.Unlock()
	run.writes[region] = append(run.writes[region], change)
}

// runsBetween counts the runs of the unit at key in [from, to).
func (run *shapeRun) runsBetween(key string, from, to time.Time) int {
	run.mu.Lock()
	defer run.mu.Unlock()
	count := 0
	for _, at := range run.ranAt[key] {
		if !at.Before(from) && at.Before(to) {
			count++
		}
	}
	return count
}

// populate puts a workload in a Region from now on: its units find it.
func (run *shapeRun) populate(region string, services ...string) {
	run.mu.Lock()
	defer run.mu.Unlock()
	regions := make(map[string]regionShape, len(run.shape.regions)+1)
	for name, shape := range run.shape.regions {
		regions[name] = shape
	}
	shape := regions[region]
	shape.workload = append(append([]string(nil), shape.workload...), services...)
	regions[region] = shape
	run.shape.regions = regions
}

// unitCalls is what one run of a unit makes in the shape, and whether it
// finds something.
func (run *shapeRun) unitCalls(unit model.Unit, now time.Time) (calls int, found, unhealthy bool) {
	if unit.Region == model.GlobalRegion {
		calls, ok := run.shape.global[unit.Service]
		if !ok {
			calls = 1
		}
		return calls, true, false
	}
	region := run.shape.regions[unit.Region]
	calls, ok := region.calls[unit.Service]
	if !ok {
		calls, ok = emptyRegionCalls[unit.Service]
	}
	if !ok {
		calls = 1
	}
	if findingsServices[unit.Service] {
		// The status is read once a day; the findings every run, only
		// where the service is on.
		calls = 0
		if last, read := run.statusRead[unit.Key()]; !read || now.Sub(last) >= FindingsStatusInterval {
			run.statusRead[unit.Key()] = now
			calls = findingsStatusCalls[unit.Service]
		}
		calls += region.on[unit.Service]
	}
	for _, service := range region.workload {
		found = found || service == unit.Service
	}
	for _, service := range region.unhealthy {
		unhealthy = unhealthy || service == unit.Service
	}
	return calls, found || run.quietless, unhealthy
}

// sync answers the units a pass found due from the shape, and records what
// the store records of them: change coverage, policy attempts.
func (run *shapeRun) sync(_ context.Context, target Target, kinds []Kind, only map[string]bool) (Report, error) {
	now := run.clock.Now()
	run.mu.Lock()
	defer run.mu.Unlock()
	var report Report
	for _, unit := range Plan(target.AccountID, target.Regions, kinds...) {
		if only != nil && !only[unit.Key()] {
			continue
		}
		if unit.Service == "aws-health" {
			// AWS Health is not on the accounts' support plan.
			run.calls[unit.Region+"/"+unit.Service]++
			run.ranAt[unit.Key()] = append(run.ranAt[unit.Key()], now)
			report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeKept, ErrorCode: CodeNotOnPlan, Calls: 1})
			continue
		}
		calls, found, unhealthy := run.unitCalls(unit, now)
		named := target.named[unit.Key()]
		if unit.Service != snapshot.ChangeService {
			run.named[unit.Key()] = append(run.named[unit.Key()], named)
		}
		if len(named) > 0 {
			calls = namedCalls(unit.Service, named)
		}
		if region, ok := run.shape.regions[unit.Region]; ok && region.writesPerHour > 0 && unit.Service == snapshot.ChangeService &&
			!run.feedsDenied[unit.Region] && !now.Before(run.catchUpUntil) {
			polled, catchUp, err := run.spanPoll(unit, region.writesPerHour, now)
			if err != nil {
				return report, err
			}
			found := run.writes[unit.Region]
			delete(run.writes, unit.Region)
			for index, change := range region.churn {
				change.ID = fmt.Sprintf("churn-%s-%d-%d", unit.Region, now.Unix(), index)
				change.Account, change.Region, change.Time = unit.Account, unit.Region, now.Add(-feedDelay)
				change.Resources = churnResources(change, now, index)
				found = append(found, change)
			}
			if err := run.store.AppendChanges(unit.Account, unit.Region, found, nil, ""); err != nil {
				return report, err
			}
			run.calls[unit.Region+"/"+unit.Service] += int64(polled - catchUp)
			if catchUp > 0 {
				run.calls[unit.Region+"/"+CatchUpSource] += int64(catchUp)
			}
			run.ranAt[unit.Key()] = append(run.ranAt[unit.Key()], now)
			report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeCommitted, Calls: polled, CatchUp: catchUp})
			continue
		}
		if unit.Service == snapshot.ChangeService {
			calls = 1
			catchUp := 0
			if unit.Region == model.GlobalRegion {
				// The us-east-1 poll reads the global stream from the same
				// pages.
				run.ranAt[unit.Key()] = append(run.ranAt[unit.Key()], now)
				report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeSkipped})
				continue
			}
			if unit.Region == "us-east-1" {
				calls = max(calls, run.shape.globalFeed)
			}
			if region, ok := run.shape.regions[unit.Region]; ok {
				calls = max(calls, region.feed)
				if now.Before(run.catchUpUntil) {
					calls += run.catchUp
					if run.marked {
						catchUp = run.catchUp
					}
				}
			}
			if catchUp > 0 {
				for _, region := range run.pollRegions(unit.Region) {
					if err := run.store.AppendChanges(unit.Account, region, nil, []changes.Interval{{From: now.Add(-time.Hour), To: now}}, ""); err != nil {
						return report, err
					}
				}
				// The ledger keeps catch-up calls on their own row.
				run.calls[unit.Region+"/"+unit.Service] += int64(calls - catchUp)
				run.calls[unit.Region+"/"+CatchUpSource] += int64(catchUp)
				run.ranAt[unit.Key()] = append(run.ranAt[unit.Key()], now)
				report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeCommitted, Calls: calls, CatchUp: catchUp})
				continue
			}
			if run.feedsDenied[unit.Region] {
				for _, region := range run.pollRegions(unit.Region) {
					if err := run.store.AppendChanges(unit.Account, region, nil, nil, CodeDenied); err != nil {
						return report, err
					}
				}
				run.calls[unit.Region+"/"+unit.Service] += int64(calls)
				run.ranAt[unit.Key()] = append(run.ranAt[unit.Key()], now)
				report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeKept, ErrorCode: CodeDenied, Calls: calls})
				continue
			}
			found := run.writes[unit.Region]
			delete(run.writes, unit.Region)
			for index, change := range run.shape.regions[unit.Region].churn {
				change.ID = fmt.Sprintf("churn-%s-%d-%d", unit.Region, now.Unix(), index)
				change.Account, change.Region, change.Time = unit.Account, unit.Region, now.Add(-time.Minute)
				found = append(found, change)
			}
			if err := run.store.AppendChanges(unit.Account, unit.Region, found, []changes.Interval{{From: now.Add(-time.Hour), To: now}}, ""); err != nil {
				return report, err
			}
			if unit.Region == "us-east-1" {
				if err := run.store.AppendChanges(unit.Account, model.GlobalRegion, nil, []changes.Interval{{From: now.Add(-time.Hour), To: now}}, ""); err != nil {
					return report, err
				}
			}

		}
		if KindOf(unit.Service) == KindPolicy {
			if err := run.store.RecordSuccess(unit, nil); err != nil {
				return report, err
			}
		}
		row := unit.Service
		switch {
		case len(run.ranAt[unit.Key()]) == 0 && !run.failing[unit.Key()] && len(named) == 0:
			// The unit's first read goes on its own ledger row.
			row = FirstReadSource(unit.Service)
		case len(named) > 0 || target.rereads[unit.Key()]:
			// So does a run changes drove.
			row = RereadSource(unit.Service)
		}
		run.calls[unit.Region+"/"+row] += int64(calls)
		if run.recordSync && calls > 0 {
			runs := int64(1)
			if len(named) > 0 {
				runs = 0
			}
			run.ledgerRows = append(run.ledgerRows, storage.AWSCallCount{AccountID: unit.Account, Region: unit.Region, Source: row,
				Hour: now.Truncate(time.Hour), Calls: int64(calls), Runs: runs})
		}
		run.ranAt[unit.Key()] = append(run.ranAt[unit.Key()], now)
		if run.failing[unit.Key()] {
			report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeKept, ErrorCode: "throttled", Calls: calls})
			continue
		}
		partial := false
		if hot, ok := run.shape.regions[unit.Region].hotCalls[unit.Service]; ok {
			// Sooner than the normal health interval after its last full
			// read, the unit reads only what made it fast.
			if last, read := run.fullAt[unit.Key()]; read && now.Sub(last) < DefaultHealthInterval {
				run.calls[unit.Region+"/"+unit.Service] += int64(hot - calls)
				calls, partial = hot, true
			} else {
				run.fullAt[unit.Key()] = now
			}
		}
		partialCalls := 0
		if hot, ok := run.shape.regions[unit.Region].hotCalls[unit.Service]; ok && !partial {
			partialCalls = hot
		}
		if run.recordSync && KindOf(unit.Service) != KindPolicy && unit.Service != snapshot.ChangeService {
			if err := run.store.RecordSuccess(unit, nil); err != nil {
				return report, err
			}
		}
		report.Units = append(report.Units, UnitReport{Unit: unit, Outcome: OutcomeCommitted, Calls: calls, Workload: found && unit.Region != model.GlobalRegion,
			Unhealthy: unhealthy, Partial: partial, PartialCalls: partialCalls, Named: len(named)})
	}
	return report, nil
}

// neverRead reports whether the unit's next run here is its first read,
// as sync puts it on the first-read ledger row.
func (run *shapeRun) neverRead(unit model.Unit) bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	return len(run.ranAt[unit.Key()]) == 0 && !run.failing[unit.Key()]
}

// shapeDay runs a compressed day of an account shape on the default
// cadences, calling each (when set) before every minute's pass, and returns
// its calls by Region and unit.
func shapeDay(t *testing.T, shape accountShape, quietless bool, each func(minute int, run *shapeRun, scheduler *Scheduler), options ...SchedulerOption) (map[string]int64, *Scheduler, *shapeRun) {
	return shapeMinutes(t, shape, quietless, 24*60, each, options...)
}

// shapeMinutes is shapeDay over a number of minutes.
func shapeMinutes(t *testing.T, shape accountShape, quietless bool, minutes int, each func(minute int, run *shapeRun, scheduler *Scheduler), options ...SchedulerOption) (map[string]int64, *Scheduler, *shapeRun) {
	t.Helper()
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: start}
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(clock.Now))
	run := &shapeRun{shape: shape, clock: clock, store: store, quietless: quietless, calls: map[string]int64{}, statusRead: map[string]time.Time{},
		ranAt: map[string][]time.Time{}, writes: map[string][]model.Change{}, fullAt: map[string]time.Time{}, feedsDenied: map[string]bool{}, failing: map[string]bool{},
		named: map[string][][]string{}, newest: map[string]time.Time{}}
	collector := New(store, limit.NewManager(1000), WithClock(clock.Now))
	target := Target{AccountID: shape.account, Regions: shapeRegions}
	scheduler := NewScheduler(collector, func(context.Context) []Target { return []Target{target} }, func() Intervals { return Intervals{} }, nil,
		append([]SchedulerOption{WithSchedulerClock(clock.Now)}, options...)...)
	scheduler.syncUnits = run.sync
	scheduler.neverRead = run.neverRead
	for minute := 0; minute < minutes; minute++ {
		if each != nil {
			each(minute, run, scheduler)
		}
		scheduler.RunDue(context.Background())
		clock.Advance(time.Minute)
	}
	return run.calls, scheduler, run
}

// dayTotal adds up a day's calls, and splits them into the Regions that
// hold something, the quiet Regions and the global units.
func dayTotal(shape accountShape, calls map[string]int64) (total, populated, quiet, global int64) {
	for key, count := range calls {
		region := key[:len(key)-len(lastPart(key, "/"))-1]
		total += count
		switch _, ok := shape.regions[region]; {
		case region == model.GlobalRegion:
			global += count
		case ok:
			populated += count
		default:
			quiet += count
		}
	}
	return total, populated, quiet, global
}

// lastPart is the text after the last sep.
func lastPart(value, sep string) string {
	for index := len(value) - len(sep); index >= 0; index-- {
		if value[index:index+len(sep)] == sep {
			return value[index+len(sep):]
		}
	}
	return value
}

// topUnits names a day's costliest units, for the log.
func topUnits(calls map[string]int64, count int) []string {
	keys := make([]string, 0, len(calls))
	for key := range calls {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(left, right int) bool { return calls[keys[left]] > calls[keys[right]] })
	out := make([]string, 0, count)
	for _, key := range keys[:min(count, len(keys))] {
		out = append(out, key)
	}
	return out
}

// regionDay adds up one Region's calls of a day.
func regionDay(calls map[string]int64, region string) int64 {
	var total int64
	for key, count := range calls {
		if key[:len(key)-len(lastPart(key, "/"))-1] == region {
			total += count
		}
	}
	return total
}

// dailyTarget is the daily call target the shapes run under.
func dailyTarget(target int) SchedulerOption {
	return WithCallTarget(func() int { return target }, func(context.Context, time.Time) (map[string]int64, error) { return map[string]int64{}, nil })
}

// On every real account shape, the Regions turned on that hold only what
// AWS gives every Region read each unit once a day and poll their change
// feed every 20 minutes; the Regions that hold the workload keep the
// normal cadence, health every ten minutes and the change feed every five;
// the scheduler shows a quiet unit with its real interval. A quiet
// Region's day falls from about 1,900 calls to under 200.
func TestQuietRegionsReadOnTheQuietCadence(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	for _, shape := range realAccountShapes() {
		t.Run(shape.name, func(t *testing.T) {
			// Each shape runs its own clock, store and scheduler.
			t.Parallel()
			before, _, _ := shapeDay(t, shape, true, nil)
			calls, scheduler, run := shapeDay(t, shape, false, nil)
			start := run.clock.Now().Add(-24 * time.Hour)
			end := run.clock.Now()
			for _, region := range shapeRegions {
				if _, ok := shape.regions[region]; ok {
					continue
				}
				// The us-east-1 poll reads the global stream too, on its
				// cadence.
				limit := int64(200)
				if region == "us-east-1" {
					limit += 288 * int64(max(shape.globalFeed, 1))
				}
				if day := regionDay(calls, region); day > limit {
					t.Errorf("quiet Region %s made %d calls in the day; want at most %d", region, day, limit)
				}
				if day := regionDay(before, region); day < 1800 {
					t.Errorf("before quiet Regions, %s made %d calls; the shape no longer models an empty Region", region, day)
				}
				for _, unit := range Plan(shape.account, []string{region}) {
					if unit.Region != region || KindOf(unit.Service) == KindPolicy {
						continue
					}
					runs := run.runsBetween(unit.Key(), start, end)
					switch {
					case unit.Service == snapshot.ChangeService && region == "us-east-1" && runs < 280:
						t.Errorf("the us-east-1 change feed, which reads the global stream too, polled %d times; want every five minutes", runs)
					case unit.Service == snapshot.ChangeService && region != "us-east-1" && (runs < 70 || runs > 80):
						t.Errorf("the change feed of quiet Region %s polled %d times; want every 20 minutes", region, runs)
					case unit.Service != snapshot.ChangeService && runs > 2:
						t.Errorf("%s ran %d times in a quiet Region; want once a day", unit.Key(), runs)
					}
				}
			}
			busy := model.Unit{Account: shape.account, Region: "ap-southeast-5", Service: "cloudwatch"}
			if runs := run.runsBetween(busy.Key(), start, end); runs < 140 {
				t.Errorf("%s ran %d times; want the normal health cadence in the Region with the workload", busy.Key(), runs)
			}
			feed := model.Unit{Account: shape.account, Region: "ap-southeast-5", Service: snapshot.ChangeService}
			if runs := run.runsBetween(feed.Key(), start, end); runs < 280 {
				t.Errorf("%s polled %d times; want every five minutes in the Region with the workload", feed.Key(), runs)
			}
			quietUnit := model.Unit{Account: shape.account, Region: "eu-west-3", Service: "ec2"}
			if cadence := scheduler.Cadence(quietUnit); !cadence.Quiet || cadence.Interval != QuietRegionInterval {
				t.Errorf("%s cadence = %+v; want quiet, once a day", quietUnit.Key(), cadence)
			}
			quietFeed := model.Unit{Account: shape.account, Region: "eu-west-3", Service: snapshot.ChangeService}
			if cadence := scheduler.Cadence(quietFeed); !cadence.Quiet || cadence.Interval != QuietChangesInterval {
				t.Errorf("%s cadence = %+v; want quiet, every 20 minutes", quietFeed.Key(), cadence)
			}
			if cadence := scheduler.Cadence(busy); cadence.Quiet || cadence.Interval > DefaultHealthInterval {
				t.Errorf("%s cadence = %+v; want the normal health cadence", busy.Key(), cadence)
			}
		})
	}
}

// Each real account shape runs under the 20,000-call daily target: its
// second day (after the first read) and the scheduler's projected day are
// both within it. The days are logged with the day before quiet Regions.
func TestRealAccountShapesFitTheDailyTarget(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	for _, shape := range realAccountShapes() {
		t.Run(shape.name, func(t *testing.T) {
			// Each shape runs its own clock, store and scheduler.
			t.Parallel()
			before, _, _ := shapeDay(t, shape, true, nil)
			beforeTotal, _, _, _ := dayTotal(shape, before)
			// The second day: the first holds the account's first read.
			var firstDay map[string]int64
			all, scheduler, run := shapeMinutes(t, shape, false, 48*60, func(minute int, run *shapeRun, _ *Scheduler) {
				if minute == 24*60 {
					run.mu.Lock()
					firstDay = maps.Clone(run.calls)
					run.mu.Unlock()
				}
			}, dailyTarget(20000))
			firstTotal, _, _, _ := dayTotal(shape, firstDay)
			calls := maps.Clone(all)
			for key, count := range firstDay {
				calls[key] -= count
			}
			total, populated, quiet, global := dayTotal(shape, calls)
			scheduler.mu.Lock()
			plan := scheduler.plans[shape.account]
			projected, _ := scheduler.projectDay(shape.account, Intervals{}, plan, quietMap(scheduler, shape, run.clock.Now()), run.clock.Now())
			scheduler.mu.Unlock()
			t.Logf("%s: %d calls a day before quiet Regions; day one %d, day two %d (%d in the Regions with a workload, %d in %d quiet Regions, %d global), projected %.0f, stretch %+v",
				shape.name, beforeTotal, firstTotal, total, populated, quiet, len(shapeRegions)-len(shape.regions), global, projected, plan)
			if total > 20000 || projected > 20000 {
				t.Errorf("%s: %d calls in the day, %.0f projected; want both within the 20,000 daily target", shape.name, total, projected)
			}
		})
	}
}

// quietMap says which of the shape's Regions the scheduler reads as quiet.
// The caller holds scheduler.mu.
func quietMap(scheduler *Scheduler, shape accountShape, now time.Time) map[string]bool {
	out := map[string]bool{}
	for _, region := range shapeRegions {
		out[region] = scheduler.quietRegion(shape.account, region, now)
	}
	return out
}

// Over a daily target tighter than the reads need, the scheduler stretches
// the quiet Regions first, then the rotating per-item reads, then
// inventory and policies, and keeps the second day (after the first read)
// within the target; the health
// and change reads of the Regions that hold the workload keep their
// cadence. The coverage list names each slowed read with its interval.
func TestDailyTargetStretchesTheLeastValuableReadsFirst(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	shape := realAccountShapes()[0]
	const target = 15000
	// The second day: the first one holds the account's first read.
	var firstDay map[string]int64
	calls, scheduler, run := shapeMinutes(t, shape, false, 48*60, func(minute int, run *shapeRun, _ *Scheduler) {
		if minute == 24*60 {
			run.mu.Lock()
			firstDay = maps.Clone(run.calls)
			run.mu.Unlock()
		}
	}, dailyTarget(target))
	secondDay := maps.Clone(calls)
	for key, count := range firstDay {
		secondDay[key] -= count
	}
	total, _, _, _ := dayTotal(shape, secondDay)
	plan := scheduler.plans[shape.account]
	t.Logf("a day under a %d target: %d calls at stretch %+v", target, total, plan)
	if total > target || plan.Quiet < 2 {
		t.Fatalf("a day under a %d target made %d calls at stretch %+v; want it within the target, the quiet Regions stretched first", target, total, plan)
	}
	if plan.Inventory > 1 && plan.Rotation < 4 || plan.Rotation > 1 && plan.Quiet < 4 {
		t.Fatalf("stretch %+v; want quiet Regions, then rotating reads, then inventory", plan)
	}
	start, end := run.clock.Now().Add(-24*time.Hour), run.clock.Now()
	for _, region := range []string{"ap-southeast-5", "ap-southeast-1", "us-east-1"} {
		health := model.Unit{Account: shape.account, Region: region, Service: "cloudwatch"}
		feed := model.Unit{Account: shape.account, Region: region, Service: snapshot.ChangeService}
		if runs := run.runsBetween(health.Key(), start, end); runs < 140 {
			t.Errorf("%s ran %d times under the stretch; health is never stretched where there is a workload", health.Key(), runs)
		}
		if runs := run.runsBetween(feed.Key(), start, end); runs < 280 {
			t.Errorf("%s polled %d times under the stretch; the change feed is never stretched where there is a workload", feed.Key(), runs)
		}
	}
	slowed := scheduler.SlowedReads(context.Background())
	quietRows := 0
	for _, row := range slowed {
		if row.Why == SlowedQuietRegion {
			quietRows++
			if row.IntervalSeconds != int64(QuietRegionInterval/time.Second)*int64(plan.Quiet) || row.ChangesSeconds != 20*60 {
				t.Errorf("slowed read %+v; want the quiet reads times %d and the change poll every 20 minutes", row, plan.Quiet)
			}
		}
	}
	if quietRows != len(shapeRegions)-len(shape.regions) {
		t.Errorf("slowed reads %+v; want one row per quiet Region", slowed)
	}
	quietUnit := model.Unit{Account: shape.account, Region: "eu-west-3", Service: "ec2"}
	if cadence := scheduler.Cadence(quietUnit); cadence.Interval != QuietRegionInterval*time.Duration(plan.Quiet) || !cadence.Stretched {
		t.Errorf("%s cadence = %+v; want its stretched interval", quietUnit.Key(), cadence)
	}
	// The stretch never lengthens a quiet Region's change poll: it is what
	// wakes the Region.
	for _, region := range []string{"eu-west-3", "sa-east-1"} {
		feed := model.Unit{Account: shape.account, Region: region, Service: snapshot.ChangeService}
		if runs := run.runsBetween(feed.Key(), start, end); runs < 70 {
			t.Errorf("%s polled %d times under the stretch; want every 20 minutes", feed.Key(), runs)
		}
		if cadence := scheduler.Cadence(feed); cadence.Interval != 20*time.Minute || cadence.Stretched {
			t.Errorf("%s cadence = %+v under the stretch; want 20 minutes, not stretched", feed.Key(), cadence)
		}
	}
}

// A quiet Region goes back to the normal cadence within 20 minutes of a
// write there, its change feed's quiet poll, and goes quiet again an hour
// later when its reads find nothing; its daily read that finds something
// keeps it on the normal cadence.
func TestQuietRegionWakesOnAWriteOrAFind(t *testing.T) {
	shape := realAccountShapes()[0]
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	// The write lands a minute after the Region's quiet poll, so the next
	// poll is the furthest away it can be.
	var written, found time.Time
	feed := model.Unit{Account: shape.account, Region: "eu-west-3", Service: snapshot.ChangeService}.Key()
	// A day and a few hours: a quiet Region's other reads run once a day.
	_, _, run := shapeMinutes(t, shape, false, 28*60, func(minute int, run *shapeRun, _ *Scheduler) {
		now := run.clock.Now()
		switch {
		case written.IsZero() && minute >= 10*60 && run.runsBetween(feed, now.Add(-time.Minute), now) > 0:
			// A write in eu-west-3 that creates nothing Versus reads.
			written = now
			run.write("eu-west-3", model.Change{ID: "write-eu-west-3", Time: now, Account: shape.account, Region: "eu-west-3", Service: "ec2",
				EventSource: "ec2.amazonaws.com", EventName: "CreateTags"})
		case minute == 3*60:
			// A function appears in us-west-2 with no write the feed saw.
			run.populate("us-west-2", "lambda")
		}
		if found.IsZero() && minute > 3*60 && run.runsBetween(model.Unit{Account: shape.account, Region: "us-west-2", Service: "lambda"}.Key(),
			day.Add(3*time.Hour), now) > 0 {
			found = now
		}
	})
	wake := model.Unit{Account: shape.account, Region: "eu-west-3", Service: "cloudwatch"}.Key()
	var woke time.Time
	run.mu.Lock()
	for _, at := range run.ranAt[wake] {
		if !at.Before(written) {
			woke = at
			break
		}
	}
	run.mu.Unlock()
	// The quiet poll finds the write within 20 minutes; the Region's
	// reads run on that pass or the next minute's.
	if woke.IsZero() || woke.Sub(written) > 21*time.Minute {
		t.Fatalf("after a write at %s in the quiet Region, %s next ran at %s; want within the 20-minute quiet poll", written, wake, woke)
	}
	if runs := run.runsBetween(wake, woke, woke.Add(QuietWakeFor-10*time.Minute)); runs < 5 {
		t.Errorf("after the wake %s ran %d times in the hour; want the normal ten-minute cadence", wake, runs)
	}
	if runs := run.runsBetween(wake, woke.Add(QuietWakeFor+10*time.Minute), woke.Add(QuietWakeFor+5*time.Hour)); runs > 1 {
		t.Errorf("with nothing found, %s ran %d times in the five hours after the wake; want the quiet cadence again", wake, runs)
	}
	if found.IsZero() || found.Sub(day.Add(3*time.Hour)) > QuietRegionInterval {
		t.Fatalf("the function in us-west-2 was found at %s; want within one quiet interval", found)
	}
	health := model.Unit{Account: shape.account, Region: "us-west-2", Service: "cloudwatch"}.Key()
	if runs := run.runsBetween(health, found.Add(10*time.Minute), found.Add(70*time.Minute)); runs < 5 {
		t.Errorf("after the find, %s ran %d times in an hour; want the normal ten-minute cadence", health, runs)
	}
}

// A quiet Region whose change feed AWS stops answering, or whose account's
// global feed does, is no longer quiet: no write could wake it, so it is
// read on the feed's fallback and normal cadences. A Region with a unit
// whose runs never commit is never quiet either: that unit can't say the
// Region holds nothing.
func TestQuietRegionNeedsItsFeedsAndEveryUnit(t *testing.T) {
	shape := realAccountShapes()[0]
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	never := model.Unit{Account: shape.account, Region: "us-west-1", Service: "sqs"}
	var regional, global bool
	_, _, run := shapeMinutes(t, shape, false, 16*60, func(minute int, run *shapeRun, scheduler *Scheduler) {
		switch minute {
		case 0:
			run.failing[never.Key()] = true
		case 8 * 60:
			if cadence := scheduler.Cadence(model.Unit{Account: shape.account, Region: "eu-west-3", Service: "ec2"}); !cadence.Quiet {
				t.Errorf("eu-west-3 before its feed is denied: %+v; want quiet", cadence)
			}
			if cadence := scheduler.Cadence(model.Unit{Account: shape.account, Region: "us-west-1", Service: "ec2"}); cadence.Quiet {
				t.Errorf("us-west-1, where %s never commits: %+v; want not quiet", never.Key(), cadence)
			}
			run.denyFeed("eu-west-3")
		case 12 * 60:
			regional = !scheduler.Cadence(model.Unit{Account: shape.account, Region: "eu-west-3", Service: "ec2"}).Quiet
			if cadence := scheduler.Cadence(model.Unit{Account: shape.account, Region: "sa-east-1", Service: "ec2"}); !cadence.Quiet {
				t.Errorf("sa-east-1 with its feeds working: %+v; want quiet", cadence)
			}
			// AWS denies us-east-1's CloudTrail, which holds the global
			// stream.
			run.denyFeed("us-east-1")
		case 13 * 60:
			global = !scheduler.Cadence(model.Unit{Account: shape.account, Region: "sa-east-1", Service: "ec2"}).Quiet
		}
	})
	if !regional {
		t.Error("eu-west-3 with its change feed denied is still quiet")
	}
	if !global {
		t.Error("sa-east-1 with the account's global change feed denied is still quiet")
	}
	lambda := model.Unit{Account: shape.account, Region: "eu-west-3", Service: "lambda"}.Key()
	if runs := run.runsBetween(lambda, day.Add(9*time.Hour), day.Add(11*time.Hour)); runs < 6 {
		t.Errorf("%s ran %d times in two hours with its feed denied; want the %s fallback", lambda, runs, FeedFallbackInterval)
	}
	// Whatever says the Region is quiet, a feed that is down keeps its
	// inventory on the fallback.
	now := run.clock.Now()
	state := &unitState{last: now.Add(-time.Hour), committed: true, measured: true}
	unit := model.Unit{Account: shape.account, Region: "eu-west-3", Service: "lambda"}
	if cadence := planCadence(unit, state, Intervals{}, StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}, now, true, true); cadence.Interval != FeedFallbackInterval || cadence.Quiet {
		t.Errorf("a quiet Region with its feed down reads lambda %+v; want the %s fallback", cadence, FeedFallbackInterval)
	}
}

// A new account's first day reads 24 hours of CloudTrail back in its
// workload Regions: 56 pages a poll more than steady, for two hours, as
// the real accounts' first polls did. Those calls do not repeat, so they
// drive no stretch: neither the steady projection nor the ledger floor
// counts them, and the account stays on its unstretched plan. Counted as
// steady, the same calls stretch the plan: the change poll is priced by
// its polls over the last day, so the plan is released once the burst has
// left that day, never later.
func TestCatchUpNeverDrivesTheStretch(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	shape := realAccountShapes()[0]
	burst := func(marked bool) func(int, *shapeRun, *Scheduler) {
		return func(minute int, run *shapeRun, _ *Scheduler) {
			if minute == 0 {
				run.mu.Lock()
				run.catchUp, run.catchUpUntil, run.marked = 56, run.clock.Now().Add(2*time.Hour), marked
				run.mu.Unlock()
			}
		}
	}
	planAt := func(scheduler *Scheduler) StretchPlan {
		scheduler.mu.Lock()
		defer scheduler.mu.Unlock()
		return scheduler.plans[shape.account]
	}
	// The ledger floor reads every call made, catch-up included.
	var plans []StretchPlan
	var live *shapeRun
	record := func(next func(int, *shapeRun, *Scheduler)) func(int, *shapeRun, *Scheduler) {
		return func(minute int, run *shapeRun, scheduler *Scheduler) {
			live = run
			next(minute, run, scheduler)
			if minute%10 == 0 {
				plans = append(plans, planAt(scheduler))
			}
		}
	}
	shapeMinutes(t, shape, false, 24*60, record(burst(true)), WithCallTarget(func() int { return 20000 }, func(ctx context.Context, since time.Time) (map[string]int64, error) {
		return live.ledger(ctx, since)
	}))
	for index, plan := range plans {
		if plan.Rotation > 1 || plan.Inventory > 1 {
			t.Fatalf("at minute %d the plan was %+v; catch-up calls must drive no inventory or rotation stretch", index*10, plan)
		}
	}
	t.Logf("with the catch-up left out the plan settles on %+v", plans[len(plans)-1])

	// Counted as steady, the burst stretches the plan; on a calm day (no
	// target group unhealthy, so no fast health spell projected) the plan
	// is released once the burst's polls have left the last day.
	calm := shape
	calm.regions = maps.Clone(shape.regions)
	workload := calm.regions["ap-southeast-5"]
	workload.unhealthy = nil
	calm.regions["ap-southeast-5"] = workload
	plans = nil
	shapeMinutes(t, calm, false, 27*60, record(burst(false)), dailyTarget(20000))
	stretched, released := -1, -1
	for index, plan := range plans {
		if stretched < 0 && (plan.Rotation > 1 || plan.Inventory > 1 || plan.Quiet > 1) {
			stretched = index
		}
		if stretched >= 0 && released < 0 && plan.Rotation <= 1 && plan.Inventory <= 1 && plan.Quiet <= 1 {
			released = index
		}
	}
	if stretched < 0 {
		t.Fatalf("plans %+v: a burst counted as steady stretched nothing; the shape no longer models the catch-up", plans)
	}
	if released < 0 || released*10 > 26*60 {
		t.Fatalf("plans %+v: released at minute %d; want by minute %d, when the burst that ended at minute 120 has left the last day", plans, released*10, 26*60)
	}
}

// A busy Region's change polls each find tags, volumes and security groups
// changed. Tags and volumes feed no security rule: the first change is
// re-read at once and the next ones, every poll's within
// ChangeRereadWindow, together at its end, so about once per window. The
// security groups are re-read on every poll.
func TestChangeRereadsAreMerged(t *testing.T) {
	shape := dataDevShape()
	_, scheduler, run := shapeMinutes(t, shape, false, 4*60, nil)
	from := run.clock.Now().Add(-2 * time.Hour)
	// The projection counts the day's change-driven re-reads: they repeat
	// as the account keeps changing.
	scheduler.mu.Lock()
	plan := StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}
	quiet := quietMap(scheduler, shape, run.clock.Now())
	with, _ := scheduler.projectDay(shape.account, Intervals{}, plan, quiet, run.clock.Now())
	tags := scheduler.units[model.Unit{Account: shape.account, Region: "ap-southeast-5", Service: snapshot.TagService}.Key()]
	held := tags.changeReads
	tags.changeReads = nil
	without, _ := scheduler.projectDay(shape.account, Intervals{}, plan, quiet, run.clock.Now())
	tags.changeReads = held
	scheduler.mu.Unlock()
	if with-without < float64(len(held))*10 || len(held) == 0 {
		t.Errorf("projected day %.0f with the tag re-reads, %.0f without; want each of the %d re-reads counted", with, without, len(held))
	}
	for _, service := range []string{snapshot.TagService, serviceVolumes} {
		unit := model.Unit{Account: shape.account, Region: "ap-southeast-5", Service: service}
		if runs := run.runsBetween(unit.Key(), from, run.clock.Now()); runs < 7 || runs > 10 {
			t.Errorf("%s ran %d times in two hours of changes every poll; want about every 15 minutes (8 to 10), not every poll (24)", unit.Key(), runs)
		}
	}
	// Security groups feed the exposure rules: re-read on every poll.
	vpc := model.Unit{Account: shape.account, Region: "ap-southeast-5", Service: "vpc"}
	if runs := run.runsBetween(vpc.Key(), from, run.clock.Now()); runs < 23 {
		t.Errorf("%s ran %d times in two hours of security group changes every poll; want every poll (24)", vpc.Key(), runs)
	}
}

// The first change after a quiet spell is re-read on the next pass: a
// security group opened in a quiet Region is read within one poll, not a
// re-read window later.
func TestFirstChangeIsReadOnTheNextPoll(t *testing.T) {
	shape := realAccountShapes()[0]
	var written time.Time
	_, _, run := shapeMinutes(t, shape, false, 9*60, func(minute int, run *shapeRun, _ *Scheduler) {
		if minute == 8*60 {
			written = run.clock.Now()
			run.write("ap-southeast-1", model.Change{ID: "open-to-the-world", Time: written, Account: shape.account, Region: "ap-southeast-1",
				Service: "ec2", EventSource: "ec2.amazonaws.com", EventName: "AuthorizeSecurityGroupIngress"})
		}
	})
	vpc := model.Unit{Account: shape.account, Region: "ap-southeast-1", Service: "vpc"}.Key()
	if runs := run.runsBetween(vpc, written, written.Add(6*time.Minute)); runs != 1 {
		t.Fatalf("%s ran %d times in the poll after a security group change; want one re-read within a poll", vpc, runs)
	}
}

// With the healthy target groups stretched, a populated Region's target
// group read runs every 20 minutes (twice its interval, at most), while a
// fast run, which reads the unhealthy groups, keeps its 2 minutes; a quiet
// Region's read and other health reads are untouched.
func TestHealthyTargetGroupsStretchUnhealthyKeepTheFastRead(t *testing.T) {
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	plan := StretchPlan{Quiet: 4, Healthy: MaxHealthyStretch, Rotation: 1, Inventory: 1}
	elbv2 := model.Unit{Account: "123400000024", Region: "ap-southeast-5", Service: "elbv2"}
	if got := planCadence(elbv2, &unitState{}, Intervals{}, plan, now, false, false); got.Interval != 20*time.Minute || !got.Stretched {
		t.Fatalf("healthy target groups under the stretch = %+v; want every 20 minutes", got)
	}
	hot := &unitState{hotUntil: now.Add(time.Hour), hotSince: now}
	if got := planCadence(elbv2, hot, Intervals{}, plan, now, false, false); got.Interval != DefaultHealthHotInterval {
		t.Fatalf("unhealthy target groups under the stretch = %+v; want the fast read", got)
	}
	ec2 := model.Unit{Account: elbv2.Account, Region: elbv2.Region, Service: "ec2"}
	if got := planCadence(ec2, &unitState{}, Intervals{}, plan, now, false, false); got.Interval != DefaultHealthInterval {
		t.Fatalf("another health read under the stretch = %+v; want it untouched", got)
	}
}

// churnResources are the resources a busy Region's churn event names, as
// the change feed resolves them: each poll's new, deleted, attached and
// re-grouped network interfaces and their tags, the instance an instant
// fleet launched, grants on the account's EBS key, and the load balancer
// controller's rule changes on one security group. IDs have the shape AWS
// issues. A detach names only its attachment, which no read takes; the
// CNI's private addresses and the SSM agent's check-ins name nothing a
// read uses.
func churnResources(change model.Change, now time.Time, index int) []string {
	arn := func(service, resource string) string {
		return "arn:aws:" + service + ":" + change.Region + ":" + change.Account + ":" + resource
	}
	id := fmt.Sprintf("%017x", now.Unix()*100+int64(index))
	switch change.EventName {
	case "CreateTags", "ModifyNetworkInterfaceAttribute", "CreateNetworkInterface", "DeleteNetworkInterface":
		return []string{arn("ec2", "network-interface/eni-"+id)}
	case "AttachNetworkInterface":
		return []string{arn("ec2", "network-interface/eni-"+id), arn("ec2", "instance/i-"+id)}
	case "CreateGrant", "RetireGrant":
		return []string{arn("kms", "key/0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0")}
	case "AuthorizeSecurityGroupIngress", "RevokeSecurityGroupIngress":
		return []string{arn("ec2", "security-group/sg-0b1c2d3e4f5a6b7c8")}
	case "CreateFleet", "RunInstances":
		return []string{arn("ec2", "instance/i-"+id)}
	}
	return nil
}

// karpenterChurn is what each five-minute poll of a busy EKS Region finds,
// at the rates of the real accounts' own CloudTrail (the data account's
// day: per hour about 27 interface creates, 46 deletes, 19 attaches, 14
// detaches, 12 group changes, 89 instant fleets and 17 launches, 163 SSM
// check-ins, 30 tag sets, 16 volume attaches and detaches): Karpenter
// nodes, Glue jobs and Fargate tasks creating interfaces that live about
// four minutes, the VPC CNI attaching, detaching and deleting them and
// setting DeleteOnTermination, EKS dry-running interface creates and
// Karpenter dry-running nearly every fleet and launch (failed calls that
// change nothing), deletes of interfaces already gone, and the volumes,
// grants and tags that come with nodes. Beside them, per poll, the other
// services' top events: Config rules' evaluations (142 an hour), Glue
// table updates, log streams and Karpenter's instance profiles. Target
// registrations (about 12 an hour, in bursts) put the target groups on the
// fast cadence, which the shapes' unhealthy spell already prices.
func karpenterChurn() []model.Change {
	event := func(service, name string) model.Change {
		return model.Change{Service: service, EventSource: service + ".amazonaws.com", EventName: name}
	}
	failed := func(name, code string) model.Change {
		change := event("ec2", name)
		change.ErrorCode = code
		return change
	}
	var churn []model.Change
	glue := event("ec2", "CreateNetworkInterface")
	glue.Actor = model.Actor{Class: model.ActorAWSService, Via: "glue.amazonaws.com"}
	churn = append(churn, event("ec2", "CreateNetworkInterface"), glue, failed("CreateNetworkInterface", "Client.DryRunOperation"))
	for range 2 {
		churn = append(churn, event("ec2", "DeleteNetworkInterface"), failed("DeleteNetworkInterface", "Client.InvalidNetworkInterfaceID.NotFound"),
			event("ec2", "AttachNetworkInterface"))
	}
	churn = append(churn, event("ec2", "DetachNetworkInterface"), event("ec2", "ModifyNetworkInterfaceAttribute"))
	for range 7 {
		churn = append(churn, failed("CreateFleet", "Client.DryRunOperation"))
	}
	churn = append(churn, event("ec2", "CreateFleet"), failed("RunInstances", "Client.DryRunOperation"))
	for range 4 {
		churn = append(churn, event("kms", "CreateGrant"), event("kms", "RetireGrant"))
	}
	for range 14 {
		churn = append(churn, event("ssm", "UpdateInstanceInformation"))
	}
	for range 3 {
		churn = append(churn, event("ec2", "CreateTags"))
	}
	churn = append(churn, event("ec2", "AssignPrivateIpAddresses"))
	for range 12 {
		churn = append(churn, event("config", "PutEvaluations"))
	}
	for range 6 {
		churn = append(churn, event("glue", "UpdateTable"))
	}
	for range 4 {
		churn = append(churn, event("logs", "CreateLogStream"))
	}
	churn = append(churn, event("iam", "CreateInstanceProfile"), event("iam", "AddRoleToInstanceProfile"),
		event("iam", "RemoveRoleFromInstanceProfile"), event("iam", "DeleteInstanceProfile"))
	return append(churn, event("ec2", "CreateVolume"), event("ec2", "AttachVolume"), event("ec2", "DetachVolume"), event("ec2", "DeleteVolume"))
}

// busyAccountShapes are the accounts of the final real budget run: the
// development, staging and data accounts with their EKS Region writing
// about 1,000 events an hour (1,100 for data) of the churn above, two
// target groups (seven for data) unhealthy all the time, staging's topics
// changing too, and the data account's security group rules every poll.
func busyAccountShapes() []accountShape {
	shapes := realAccountShapes()
	busy := func(shape accountShape, name string, writes, unhealthyGroups int, extra ...model.Change) accountShape {
		shape.name = name
		shape.regions = maps.Clone(shape.regions)
		region := shape.regions["ap-southeast-5"]
		region.writesPerHour = writes
		region.churn = append(karpenterChurn(), extra...)
		region.hotCalls = map[string]int{"elbv2": 2 + unhealthyGroups}
		shape.regions["ap-southeast-5"] = region
		return shape
	}
	topic := model.Change{Service: "sns", EventSource: "sns.amazonaws.com", EventName: "SetSubscriptionAttributes"}
	// Staging's Karpenter moves its node role in and out of instance
	// profiles about 10 times a poll.
	var profiles []model.Change
	for range 9 {
		profiles = append(profiles, model.Change{Service: "iam", EventSource: "iam.amazonaws.com", EventName: "AddRoleToInstanceProfile"},
			model.Change{Service: "iam", EventSource: "iam.amazonaws.com", EventName: "RemoveRoleFromInstanceProfile"})
	}
	rule := model.Change{Service: "ec2", EventSource: "ec2.amazonaws.com", EventName: "AuthorizeSecurityGroupIngress"}
	return []accountShape{
		busy(shapes[0], "busy development", 1000, 2),
		busy(shapes[1], "busy staging", 1000, 2, append(profiles, topic)...),
		busy(dataDevShape(), "busy data", 1100, 7, rule),
	}
}

// setUnhealthy changes the health units that report a problem in region.
func (run *shapeRun) setUnhealthy(region string, services ...string) {
	run.mu.Lock()
	defer run.mu.Unlock()
	regions := maps.Clone(run.shape.regions)
	shape := regions[region]
	shape.unhealthy = services
	regions[region] = shape
	run.shape.regions = regions
}

// On the busy real accounts a whole day, with one six-hour spell of the
// unhealthy target groups on the fast cadence, fits the 20,000-call daily
// target at {quiet 4, healthy 2, rotation 1, inventory 1} or milder: their
// churn re-reads only what it changes, the change feed reads only the new
// events between sweeps, and the projected day the plan is chosen from
// counts both, so it is within the measured day. The plan, its projected
// day and why are what the cost answer shows.
func TestBusyAccountShapesFitTheDailyTargetWithAHotSpell(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	limit := slices.Index(stretchLevels, StretchPlan{Quiet: 4, Healthy: MaxHealthyStretch, Rotation: 1, Inventory: 1})
	for _, shape := range busyAccountShapes() {
		t.Run(shape.name, func(t *testing.T) {
			// Each shape runs its own clock, store and scheduler.
			t.Parallel()
			unhealthy := shape.regions["ap-southeast-5"].unhealthy
			var firstDay map[string]int64
			var levels []int
			all, scheduler, run := shapeMinutes(t, shape, false, 48*60, func(minute int, run *shapeRun, scheduler *Scheduler) {
				switch minute {
				case 24 * 60:
					run.mu.Lock()
					firstDay = maps.Clone(run.calls)
					run.mu.Unlock()
					// The groups clear for 70 minutes, so the second day
					// starts a new spell on the fast cadence.
					run.setUnhealthy("ap-southeast-5")
				case 24*60 + 70:
					run.setUnhealthy("ap-southeast-5", unhealthy...)
				}
				if minute >= 24*60 && minute%10 == 0 {
					scheduler.mu.Lock()
					levels = append(levels, scheduler.levels[shape.account])
					scheduler.mu.Unlock()
				}
			}, dailyTarget(20000))
			calls := maps.Clone(all)
			for key, count := range firstDay {
				calls[key] -= count
			}
			total, populated, quiet, global := dayTotal(shape, calls)
			hot := model.Unit{Account: shape.account, Region: "ap-southeast-5", Service: "elbv2"}.Key()
			second := run.clock.Now().Add(-24 * time.Hour)
			fast := run.runsBetween(hot, second, run.clock.Now())
			plan := scheduler.Plans()[shape.account]
			feed := int64(0)
			for key, count := range calls {
				if lastPart(key, "/") == snapshot.ChangeService {
					feed += count
				}
			}
			t.Logf("%s: day two %d calls (%d in the busy Regions, %d quiet, %d global; change feed %d), target groups read %d times; plan %+v projected %d (%s); costliest %v",
				shape.name, total, populated, quiet, global, feed, fast, plan.Plan, plan.ProjectedCalls, plan.Reason, topUnits(calls, 6))
			if fast < 180 {
				t.Fatalf("%s read %d times on day two; the shape no longer models a six-hour spell on the fast cadence", hot, fast)
			}
			if total > 20000 || plan.ProjectedCalls > 20000 {
				t.Errorf("%s: %d calls on day two, %d projected; want both within the 20,000 daily target", shape.name, total, plan.ProjectedCalls)
			}
			for index, level := range levels {
				if level > limit {
					t.Errorf("%s: at minute %d of day two the plan was %+v; want {4,2,1,1} or milder", shape.name, 24*60+index*10, stretchLevels[level])
					break
				}
			}
			// The projection is the day it plans for, within 15%.
			if diff := math.Abs(float64(plan.ProjectedCalls)-float64(total)) / float64(total); diff > 0.15 {
				t.Errorf("%s: projected %d against %d measured on day two; want within 15%%", shape.name, plan.ProjectedCalls, total)
			}
			if plan.FirstDay || plan.Target != 20000 || plan.Reason == "" {
				t.Errorf("%s: plan view %+v; want the second day's plan against the 20,000 target, with its reason", shape.name, plan)
			}
		})
	}
}

// A busy half hour on the change feed (an afternoon deploy) and the first
// read of every unit when the account is connected are not the account's
// day. The feed is priced by its polls over the day, not by its last few,
// and the first reads go on their own ledger row, outside the last 24
// hours the target is checked against, so neither stretches the plan past
// {4,2,1,1} on the first day, and the second day runs unstretched.
func TestABusyHalfHourAndTheFirstReadsDoNotStretchTheFirstDay(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	shape := realAccountShapes()[0]
	const region, busyFrom, busyFor, busyFeed, target = "ap-southeast-5", 6 * 60, 30, 30, 18000
	most := slices.Index(stretchLevels, StretchPlan{Quiet: 4, Healthy: MaxHealthyStretch, Rotation: 1, Inventory: 1})
	// The ledger by hour, as the stored one keeps it: each minute's calls
	// under the minute they were made.
	ledger := &replayLedger{hours: map[time.Time]map[string]int64{}}
	counted := map[string]int64{}
	var levels []int
	var reasons []string
	_, scheduler, _ := shapeMinutes(t, shape, false, 48*60, func(minute int, run *shapeRun, scheduler *Scheduler) {
		run.mu.Lock()
		for key, calls := range run.calls {
			ledger.add(run.clock.Now().Add(-time.Minute), key, calls-counted[key])
			counted[key] = calls
		}
		if minute == busyFrom || minute == busyFrom+busyFor {
			regions := maps.Clone(run.shape.regions)
			busy := regions[region]
			busy.feed = shape.regions[region].feed
			if minute == busyFrom {
				busy.feed = busyFeed
			}
			regions[region] = busy
			run.shape.regions = regions
		}
		run.mu.Unlock()
		if minute%10 == 0 {
			view := scheduler.Plans()[shape.account]
			scheduler.mu.Lock()
			levels = append(levels, scheduler.levels[shape.account])
			scheduler.mu.Unlock()
			reasons = append(reasons, view.Reason)
		}
	}, WithCallTarget(func() int { return target }, func(_ context.Context, since time.Time) (map[string]int64, error) {
		total, _ := ledger.since(since)
		return map[string]int64{shape.account: total}, nil
	}))
	for index, level := range levels {
		minute := index * 10
		switch {
		case minute < 24*60 && level > most:
			t.Fatalf("at minute %d of day one the plan was %+v (%s); want {4,2,1,1} or milder", minute, stretchLevels[level], reasons[index])
		case minute >= 25*60 && level != 0:
			t.Fatalf("at minute %d of day two the plan was %+v (%s); want it unstretched", minute, stretchLevels[level], reasons[index])
		}
	}
	plan := scheduler.Plans()[shape.account]
	steady, _ := ledger.since(scheduler.now().Add(-24 * time.Hour))
	t.Logf("day two: %d steady calls, ends at %+v projected %d (%s)", steady, plan.Plan, plan.ProjectedCalls, plan.Reason)
}

// The ledger's last 24 hours over the target stretch the inventory, and
// that stretch is held until they fall below StretchRelease of it. A
// stretch the projected day chose is the plan's own: the ledger does not
// hold it once the ledger is back under the target.
func TestOnlyTheLedgersOwnStretchIsHeldByTheLedger(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)}
	var calls int64
	scheduler := NewScheduler(nil, nil, nil, nil, WithSchedulerClock(clock.Now),
		WithCallTarget(func() int { return 20000 }, func(context.Context, time.Time) (map[string]int64, error) {
			return map[string]int64{productionAccount: calls}, nil
		}))
	factor := func(ledger int64) int {
		calls = ledger
		clock.Advance(totalsRefresh)
		return scheduler.stretchFactor(context.Background(), productionAccount)
	}
	// The projected day chose inventory 4; the ledger is under the target.
	scheduler.mu.Lock()
	scheduler.stretched[productionAccount] = 4
	scheduler.mu.Unlock()
	if got := factor(17000); got != 1 {
		t.Fatalf("with the ledger at 17,000 of 20,000 the ledger holds the plan's stretch: %d; want none", got)
	}
	for _, step := range []struct {
		ledger int64
		want   int
	}{{25000, 2}, {17000, 2}, {15000, 1}} {
		if got := factor(step.ledger); got != step.want {
			t.Fatalf("with the ledger at %d the stretch is %d; want %d", step.ledger, got, step.want)
		}
	}
}

// After a restart the scheduler prices re-reads by the call ledger, which
// holds every earlier process's and replica's, over the window it records:
// a restart is not a new first day, and a 30-minute watch is not scaled as
// if it were a day. What only this process holds (its own re-reads when
// there is no ledger, its hot spells) is scaled over the 30 minutes it
// covers, never less than an hour.
func TestARestartKeepsTheObservedWindow(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 40, 0, 0, time.UTC)
	const region = "ap-southeast-5"
	vpc := model.Unit{Account: productionAccount, Region: region, Service: "vpc"}
	// Four re-reads of 50 calls in the 30 minutes since the restart.
	watched := func() *unitState {
		state := &unitState{last: now, calls: 20, measured: true}
		for index := range 4 {
			state.changeReads = append(state.changeReads, changeRead{at: now.Add(-time.Duration(index*5) * time.Minute), calls: 50})
		}
		return state
	}
	project := func(scheduler *Scheduler, rereads bool) float64 {
		scheduler.mu.Lock()
		defer scheduler.mu.Unlock()
		scheduler.units = map[string]*unitState{vpc.Key(): watched()}
		held, ok := scheduler.history[productionAccount]
		if !rereads {
			scheduler.units[vpc.Key()].changeReads = nil
			if ok {
				scheduler.history[productionAccount] = CallHistory{Since: held.Since}
			}
		}
		day, _ := scheduler.projectDay(productionAccount, Intervals{}, stretchLevels[0], map[string]bool{}, now)
		if ok {
			scheduler.history[productionAccount] = held
		}
		return day
	}
	for _, tc := range []struct {
		name     string
		history  *CallHistory
		rereads  float64
		observed time.Duration
	}{
		// The ledger holds a day of re-reads of named resources, 96 of 50
		// calls: the day's rate.
		{"restart after a day", &CallHistory{Since: now.Add(-24 * time.Hour), Rereads: map[string]RereadCount{region + "/vpc": {Calls: 4800}}},
			4800, 24 * time.Hour},
		// Twenty hours of record, 40 re-reads: scaled over the 20h40m.
		{"restart after 20 hours", &CallHistory{Since: now.Add(-20 * time.Hour).Truncate(time.Hour), Rereads: map[string]RereadCount{region + "/vpc": {Calls: 2000}}},
			2000 * 24 / (20 + 40.0/60), 20*time.Hour + 40*time.Minute},
		// No ledger: the four re-reads this process saw, over the hour
		// floor of its 30-minute watch.
		{"no ledger", nil, 4 * 50 * 24, 30 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := []SchedulerOption{WithSchedulerClock(func() time.Time { return now }),
				WithCallTarget(func() int { return 20000 }, func(context.Context, time.Time) (map[string]int64, error) { return map[string]int64{}, nil })}
			if tc.history != nil {
				options = append(options, WithCallHistory(func(_ context.Context, since time.Time) (map[string]CallHistory, error) {
					if !since.Equal(now.Add(-24 * time.Hour)) {
						t.Errorf("history read from %s; want the last 24 hours", since)
					}
					return map[string]CallHistory{productionAccount: *tc.history}, nil
				}))
			}
			scheduler := NewScheduler(nil, nil, nil, nil, options...)
			scheduler.observedSince[productionAccount] = now.Add(-30 * time.Minute)
			scheduler.stretchFactor(context.Background(), productionAccount)
			if got := project(scheduler, true) - project(scheduler, false); math.Abs(got-tc.rereads) > 1 {
				t.Errorf("re-reads projected at %.0f calls a day; want %.0f", got, tc.rereads)
			}
			scheduler.mu.Lock()
			observed, scale := scheduler.observedFor(productionAccount, now), scheduler.dayScale(productionAccount, now)
			scheduler.mu.Unlock()
			if observed != tc.observed {
				t.Errorf("recorded for %s; want %s", observed, tc.observed)
			}
			if scale != 24 {
				t.Errorf("what this process holds is scaled by %.2f; want 24, over the hour floor of its 30-minute watch", scale)
			}
		})
	}
}

// Two replicas read one account. The re-reads one makes go on the shared
// ledger, and the other's projected day prices them: neither projects
// only its own half of the account's re-reads.
func TestReplicasPriceEachOthersRereads(t *testing.T) {
	ledger := newLedgerRecorder()
	h := newHarness(t, fakeaws.ScenarioEstateHubSpoke, WithCallLedger(ledger.record))
	tgt := target(fakeaws.EstateWorkloads, fakeaws.EstateHomeRegion)
	mustSync(t, h, tgt)
	result, err := h.store.Resources(context.Background(), snapshot.Query{Account: tgt.AccountID, Region: fakeaws.EstateHomeRegion, Service: "vpc"})
	if err != nil {
		t.Fatal(err)
	}
	var group string
	for _, resource := range result.Resources {
		if resource.Type == "security-group" {
			group = resource.ARN
			break
		}
	}
	if group == "" {
		t.Fatal("the estate holds no security group")
	}
	// Replica A re-reads the group a change named.
	vpc := model.Unit{Account: tgt.AccountID, Region: fakeaws.EstateHomeRegion, Service: "vpc"}
	named := tgt
	named.named = map[string][]string{vpc.Key(): {group}}
	report, err := h.collector.sync(context.Background(), named, []Kind{KindOf("vpc")}, map[string]bool{vpc.Key(): true})
	if err != nil || len(report.Units) != 1 || report.Units[0].Named == 0 {
		t.Fatalf("named re-read %+v, %v", report.Units, err)
	}
	reread := int64(report.Units[0].Calls)
	// And re-reads it whole for a change that named nothing usable: a
	// whole re-read, which starts the cadence again.
	whole := tgt
	whole.rereads = map[string]bool{vpc.Key(): true}
	report, err = h.collector.sync(context.Background(), whole, []Kind{KindOf("vpc")}, map[string]bool{vpc.Key(): true})
	if err != nil || len(report.Units) != 1 || report.Units[0].Named != 0 {
		t.Fatalf("whole re-read %+v, %v", report.Units, err)
	}
	wholeCalls := int64(report.Units[0].Calls)
	for _, row := range ledger.rawRows(t) {
		if row.Region == vpc.Region && row.Source == RereadSource("vpc") && (row.Calls != reread+wholeCalls || row.Runs != 1) {
			t.Errorf("re-read row %+v; want %d calls and the whole re-read's one run", row, reread+wholeCalls)
		}
	}
	// Replica B has not re-read the unit itself.
	now := h.collector.now()
	b := NewScheduler(nil, nil, nil, nil, WithSchedulerClock(func() time.Time { return now }),
		WithCallTarget(func() int { return 20000 }, func(context.Context, time.Time) (map[string]int64, error) { return map[string]int64{}, nil }),
		WithCallHistory(func(_ context.Context, since time.Time) (map[string]CallHistory, error) {
			return HistoryOf(ledger.rawRows(t), since), nil
		}))
	b.observedSince[tgt.AccountID] = now.Add(-24 * time.Hour)
	b.stretchFactor(context.Background(), tgt.AccountID)
	b.mu.Lock()
	b.units = map[string]*unitState{vpc.Key(): {last: now, calls: float64(wholeCalls), measured: true}}
	withRereads, _ := b.projectDay(tgt.AccountID, Intervals{}, stretchLevels[0], map[string]bool{}, now)
	b.history[tgt.AccountID] = CallHistory{Since: now.Add(-24 * time.Hour)}
	without, _ := b.projectDay(tgt.AccountID, Intervals{}, stretchLevels[0], map[string]bool{}, now)
	b.mu.Unlock()
	// The whole re-read stood in for one of the cadence's runs, which cost
	// the same: the named re-read is what the day adds.
	if got, want := withRereads-without, float64(reread); reread == 0 || math.Abs(got-want) > 0.5 {
		t.Fatalf("replica B projects %.1f calls a day of the re-reads replica A made (%d named, %d whole); want %.0f", got, reread, wholeCalls, want)
	}
}

// Every run changes drove, whole or of named resources, is on the unit's
// re-read ledger row; the unit's own row holds only its cadence's runs. The
// projected day prices the row's runs, every replica's, over the window it
// records: a deploy-heavy account's 192 whole S3 re-reads of 50 calls a
// day project 9,600 calls after a day and after a restart 30 minutes ago.
// Each whole re-read started the cadence again and stands in for one of
// its runs: two of them are not counted on top of the cadence they
// replaced.
func TestChangeDrivenRunsOnTheLedgerArePricedOnce(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 40, 0, 0, time.UTC)
	s3 := model.Unit{Account: productionAccount, Region: model.GlobalRegion, Service: "s3"}
	project := func(rereads RereadCount, watched time.Duration) float64 {
		t.Helper()
		scheduler := NewScheduler(nil, nil, nil, nil, WithSchedulerClock(func() time.Time { return now }),
			WithCallTarget(func() int { return 20000 }, func(context.Context, time.Time) (map[string]int64, error) { return map[string]int64{}, nil }),
			WithCallHistory(func(context.Context, time.Time) (map[string]CallHistory, error) {
				return map[string]CallHistory{productionAccount: {Since: now.Add(-24 * time.Hour),
					Rereads: map[string]RereadCount{model.GlobalRegion + "/s3": rereads}}}, nil
			}))
		scheduler.observedSince[productionAccount] = now.Add(-watched)
		scheduler.stretchFactor(context.Background(), productionAccount)
		scheduler.mu.Lock()
		defer scheduler.mu.Unlock()
		scheduler.units = map[string]*unitState{s3.Key(): {last: now, calls: 50, measured: true}}
		day, _ := scheduler.projectDay(productionAccount, Intervals{}, stretchLevels[0], map[string]bool{}, now)
		return day
	}
	cadence := project(RereadCount{}, 24*time.Hour)
	if cadence < 100 || cadence >= 9600 {
		t.Fatalf("the cadence alone projects %.0f; the case needs at least two runs, under the re-reads", cadence)
	}
	for _, watched := range []time.Duration{24 * time.Hour, 30 * time.Minute} {
		if got := project(RereadCount{Calls: 9600, Runs: 192}, watched); got != 9600 {
			t.Errorf("192 whole re-reads of 50 calls a day on the ledger, watched %s: projected %.0f; want 9,600", watched, got)
		}
	}
	if got := project(RereadCount{Calls: 100, Runs: 2}, 24*time.Hour); got != cadence {
		t.Errorf("two whole re-reads that replaced two cadence runs: projected %.0f; want the cadence's %.0f", got, cadence)
	}
	if got := project(RereadCount{Calls: 30}, 24*time.Hour); got != cadence+30 {
		t.Errorf("re-reads of named resources, 30 calls: projected %.0f; want %.0f, on top of the cadence", got, cadence+30)
	}
}

// Each stretch level projects no more than the one before it, and a level
// that slows the inventory projects less: an inventory read of 200 calls
// the ledger shows ran a whole day unstretched is not a floor no stretch
// can go under.
func TestAStretchedLevelProjectsLessThanTheDayItReplaces(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 40, 0, 0, time.UTC)
	lambda := model.Unit{Account: productionAccount, Region: "ap-southeast-5", Service: "lambda"}
	scheduler := NewScheduler(nil, nil, nil, nil, WithSchedulerClock(func() time.Time { return now }),
		WithCallTarget(func() int { return 20000 }, func(context.Context, time.Time) (map[string]int64, error) { return map[string]int64{}, nil }),
		WithCallHistory(func(context.Context, time.Time) (map[string]CallHistory, error) {
			return map[string]CallHistory{productionAccount: {Since: now.Add(-24 * time.Hour), Rereads: map[string]RereadCount{}}}, nil
		}))
	scheduler.observedSince[productionAccount] = now.Add(-24 * time.Hour)
	scheduler.stretchFactor(context.Background(), productionAccount)
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	scheduler.units = map[string]*unitState{lambda.Key(): {last: now, calls: 200, measured: true}}
	previous := math.Inf(1)
	for index, level := range stretchLevels {
		day, _ := scheduler.projectDay(productionAccount, Intervals{}, level, map[string]bool{}, now)
		if day > previous || index > 0 && level.Inventory > stretchLevels[index-1].Inventory && day >= previous {
			t.Errorf("level %+v projects %.0f after %.0f; want less for a slower inventory, never more", level, day, previous)
		}
		previous = day
	}
}
