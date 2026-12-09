package awsreplicas

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/callcost"
	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// healthReads counts DescribeTargetHealth requests by target group.
type healthReads struct {
	next   http.RoundTripper
	mu     sync.Mutex
	counts map[string]int
}

func (reads *healthReads) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		_ = request.Body.Close()
		request.Body = io.NopCloser(bytes.NewReader(body))
		if values, err := url.ParseQuery(string(body)); err == nil && values.Get("Action") == "DescribeTargetHealth" {
			reads.mu.Lock()
			reads.counts[values.Get("TargetGroupArn")]++
			reads.mu.Unlock()
		}
	}
	return reads.next.RoundTrip(request)
}

func (reads *healthReads) take() map[string]int {
	reads.mu.Lock()
	defer reads.mu.Unlock()
	out := reads.counts
	reads.counts = map[string]int{}
	return out
}

// inProcessAccount is one world account's Region collected in this
// process in compressed time, on the default cadences and the daily
// target as the server wires them (the default 20,000, steady ledger
// totals), into the Postgres database the test runs on. reads counts the
// target health reads by group, ranAt the runs of each unit by the
// ledger's writes.
type inProcessAccount struct {
	account, region string
	clock           *dayClock
	fake            *fakeaws.Server
	reads           *healthReads
	scheduler       *collect.Scheduler
	out             *results

	mu    sync.Mutex
	ranAt map[string][]time.Time
}

func newInProcessAccount(t *testing.T, dir string) *inProcessAccount {
	t.Helper()
	dsn, root := os.Getenv("TEST_POSTGRES_DSN"), os.Getenv("AWS_REPLICAS_DIR")
	if dsn == "" || root == "" {
		t.Skip("needs TEST_POSTGRES_DSN and AWS_REPLICAS_DIR")
	}
	root = filepath.Join(root, dir+"-oss")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	ledger, ok := storage.AWSCallCountsOf(provider)
	if !ok {
		t.Fatal("the Postgres provider keeps no call ledger")
	}
	a := &inProcessAccount{account: "111122223333", region: "us-east-1", clock: &dayClock{now: time.Now().UTC().Truncate(time.Hour)},
		out: &results{path: filepath.Join(root, dir+"-verdict.json"), data: map[string]any{}}, ranAt: map[string][]time.Time{}}
	a.fake, err = fakeaws.NewServer(fakeaws.ScenarioBadDeploy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.fake.Close)
	a.fake.SetClock(a.clock.Now)
	a.reads = &healthReads{next: a.fake.HTTPClient().Transport, counts: map[string]int{}}
	scope := tenancy.DefaultOrgScope()
	store := snapshot.New(provider, scope, snapshot.WithClock(a.clock.Now))
	limiter := limit.NewManager(1000)
	limiter.Lane(limit.CloudTrailLane, 1000)
	collector := collect.New(store, limiter, collect.WithHTTPClient(&http.Client{Transport: a.reads}), collect.WithClock(a.clock.Now),
		collect.WithSleep(func(context.Context, time.Duration) error { return nil }),
		collect.WithCallLedger(func(ctx context.Context, counts []storage.AWSCallCount) error {
			a.mu.Lock()
			for _, count := range counts {
				for range count.Runs {
					a.ranAt[count.Region+"/"+count.Source] = append(a.ranAt[count.Region+"/"+count.Source], a.clock.Now())
				}
			}
			a.mu.Unlock()
			return ledger.AddAWSCallCounts(ctx, scope, counts)
		}))
	target := collect.Target{AccountID: a.account, Regions: []string{a.region},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDINPROCESS", "in-process-secret", "session-"+a.account)}
	a.scheduler = collect.NewScheduler(collector, func(context.Context) []collect.Target { return []collect.Target{target} },
		func() collect.Intervals { return collect.Intervals{} }, nil, collect.WithSchedulerClock(a.clock.Now),
		collect.WithCallTarget(func() int { return 20000 }, func(ctx context.Context, since time.Time) (map[string]int64, error) {
			return callcost.SteadyTotals(ctx, ledger, scope, since.Add(24*time.Hour))
		}))
	return a
}

// run advances the clock by duration in 10-second scheduler ticks.
func (a *inProcessAccount) run(duration time.Duration) {
	for end := a.clock.Now().Add(duration); a.clock.Now().Before(end); a.clock.Advance(10 * time.Second) {
		a.scheduler.RunDue(context.Background())
	}
}

// runs lists when the unit (Region/service) ran in [from, to).
func (a *inProcessAccount) runs(unit string, from, to time.Time) []time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []time.Time
	for _, at := range a.ranAt[unit] {
		if !at.Before(from) && at.Before(to) {
			out = append(out, at)
		}
	}
	return out
}

// TestAWSUnhealthyTargetGroupAloneReadsFast collects one account's Region
// of ten target groups in compressed time, on the default cadences and the
// daily target as the server wires them, into a Postgres store. All
// healthy, every group is read every ten minutes. Once one group turns
// unhealthy, it alone is read on the fast health cadence (every two
// minutes) and the nine healthy groups stay on ten minutes; nothing is
// stretched by the daily target.
func TestAWSUnhealthyTargetGroupAloneReadsFast(t *testing.T) {
	const groups, unhealthy = 10, 3
	a := newInProcessAccount(t, "target-health-fast")
	account, region, fake, reads, scheduler, out := a.account, a.region, a.fake, a.reads, a.scheduler, a.out
	fake.SetTargetGroups(groups)
	run := func(duration time.Duration) map[string]int {
		reads.take()
		a.run(duration)
		return reads.take()
	}
	named := func(counts map[string]int) map[string]int {
		byName := map[string]int{}
		for index := range groups {
			byName[fmt.Sprintf("tg-%02d", index)] = counts[fakeaws.TargetGroupARN(account, region, index)]
		}
		return byName
	}
	var problems []string
	check := func(phase string, counts map[string]int, fastLow, fastHigh, slowLow, slowHigh int, fast map[int]bool) {
		for index := range groups {
			got := counts[fakeaws.TargetGroupARN(account, region, index)]
			low, high, cadence := slowLow, slowHigh, "ten minutes"
			if fast[index] {
				low, high, cadence = fastLow, fastHigh, "two minutes"
			}
			if got < low || got > high {
				problems = append(problems, fmt.Sprintf("%s: tg-%02d read %d times, want %d to %d (every %s)", phase, index, got, low, high, cadence))
			}
		}
	}

	run(10 * time.Minute) // the first read
	healthy := run(60 * time.Minute)
	check("all healthy, an hour", healthy, 0, 0, 5, 7, nil)

	fake.SetTargetGroups(groups, unhealthy)
	joined := run(12 * time.Minute) // the next full read finds it unhealthy
	fastHour := run(60 * time.Minute)
	check("one unhealthy, an hour", fastHour, 25, 31, 5, 7, map[int]bool{unhealthy: true})

	var slowed []string
	for _, read := range scheduler.SlowedReads(context.Background()) {
		if read.Why == collect.SlowedDailyTarget {
			slowed = append(slowed, read.Service)
		}
	}
	sort.Strings(slowed)
	if len(slowed) > 0 {
		problems = append(problems, "the daily target slowed: "+strings.Join(slowed, ", "))
	}
	out.put("target_health", map[string]any{"healthy_hour": named(healthy), "joined_12m": named(joined), "unhealthy_hour": named(fastHour),
		"unhealthy_group": unhealthy, "slowed_by_target": slowed, "problems": problems})
	for _, problem := range problems {
		t.Error(problem)
	}
}

// TestAWSSecurityChangesRereadEveryPoll collects one account's Region in
// compressed time on the default cadences (a change poll every five
// minutes). Three security group changes, one per poll, are each re-read
// on the poll that finds them: the vpc unit runs three times. Three tag
// changes, one per poll, feed no security rule: the first is re-read on
// the poll that finds it and the later ones together at the end of the
// 15-minute re-read window, so the tagging unit runs at most twice.
func TestAWSSecurityChangesRereadEveryPoll(t *testing.T) {
	a := newInProcessAccount(t, "security-rereads")
	user := "arn:aws:iam::" + a.account + ":user/change-check"
	a.run(90 * time.Minute) // the first read, its catch-up and the re-reads it drives
	settled := a.clock.Now()
	quietRuns := map[string]int{
		"vpc":     len(a.runs(a.region+"/vpc", settled.Add(-30*time.Minute), settled)),
		"tagging": len(a.runs(a.region+"/"+snapshot.TagService, settled.Add(-30*time.Minute), settled)),
	}
	changeEvery := func(name string, parameters map[string]any) (time.Time, []time.Time) {
		from := a.clock.Now()
		var at []time.Time
		for step := range 3 {
			when := a.clock.Now().Truncate(time.Second)
			a.fake.AddEvent(fakeaws.Event{Account: a.account, Region: a.region, Name: name, Source: "ec2.amazonaws.com", At: when,
				Principal: user, RequestParameters: parameters})
			at = append(at, when)
			if step < 2 {
				a.run(5 * time.Minute)
			}
		}
		a.run(17 * time.Minute)
		return from, at
	}
	securityFrom, securityAt := changeEvery("AuthorizeSecurityGroupIngress", map[string]any{"groupId": fakeaws.WorldSecurityGroup})
	vpcRuns := a.runs(a.region+"/vpc", securityFrom, a.clock.Now())
	a.run(30 * time.Minute)
	tagFrom, tagAt := changeEvery("CreateTags", map[string]any{"resourcesSet": map[string]any{"items": []any{map[string]any{"resourceId": "i-0123456789abcdef0"}}}})
	tagRuns := a.runs(a.region+"/"+snapshot.TagService, tagFrom, a.clock.Now())

	var problems []string
	if quietRuns["vpc"] > 0 || quietRuns["tagging"] > 0 {
		problems = append(problems, fmt.Sprintf("the half hour before the changes was not quiet: %v", quietRuns))
	}
	if len(vpcRuns) < 3 {
		problems = append(problems, fmt.Sprintf("three security group changes, one per poll, re-read the vpc unit %d times (%v); want once per poll (3)", len(vpcRuns), vpcRuns))
	}
	for _, at := range securityAt {
		read := false
		for _, ran := range vpcRuns {
			if !ran.Before(at) && ran.Sub(at) <= 6*time.Minute {
				read = true
			}
		}
		if !read {
			problems = append(problems, fmt.Sprintf("the security group change at %s was not re-read within a poll: %v", at.Format(time.TimeOnly), vpcRuns))
		}
	}
	if len(tagRuns) < 1 || len(tagRuns) > 2 {
		problems = append(problems, fmt.Sprintf("three tag changes, one per poll, re-read the tagging unit %d times (%v); want the first at once and the rest merged (1 or 2)", len(tagRuns), tagRuns))
	}
	if len(tagRuns) > 0 && tagRuns[0].Sub(tagAt[0]) > 6*time.Minute {
		problems = append(problems, fmt.Sprintf("the first tag change at %s was re-read at %s; want the poll that found it", tagAt[0].Format(time.TimeOnly), tagRuns[0].Format(time.TimeOnly)))
	}
	format := func(times []time.Time) []string {
		out := make([]string, 0, len(times))
		for _, at := range times {
			out = append(out, at.Format(time.TimeOnly))
		}
		return out
	}
	a.out.put("security_rereads", map[string]any{"quiet_runs_before": quietRuns, "security_changes": format(securityAt), "vpc_runs": format(vpcRuns),
		"tag_changes": format(tagAt), "tagging_runs": format(tagRuns), "problems": problems})
	for _, problem := range problems {
		t.Error(problem)
	}
}
