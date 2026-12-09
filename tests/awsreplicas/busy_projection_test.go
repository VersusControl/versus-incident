package awsreplicas

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/callcost"
	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// projectionChurn is a busy account's minute of writes on the busy
// network: node interfaces created and deleted, SSM check-ins, instant
// fleets naming their instances, tags, and a security group toggled every
// 20 minutes. They drive named and whole re-reads at a steady rate, so a
// correct projection stays put from hour to hour.
type projectionChurn struct {
	net     *busyNet
	minute  int
	eniSeq  int
	nodeSeq int
	nodes   []string
	churned []string
}

func newProjectionChurn(net *busyNet) *projectionChurn {
	c := &projectionChurn{net: net}
	net.mutate(func(n *busyNet) {
		for range 30 {
			c.newNode(n)
		}
	})
	return c
}

func (c *projectionChurn) newNode(n *busyNet) string {
	c.nodeSeq++
	c.eniSeq++
	instance, eni := fmt.Sprintf("i-0b05e00000%07d", c.nodeSeq), fmt.Sprintf("eni-0b05e000%09d", c.eniSeq)
	n.interfaces[eni] = &busyInterface{subnet: busyPrivateSubnet, groups: []string{busyNodeGroup}, instance: instance}
	c.nodes = append(c.nodes, instance)
	return instance
}

func (c *projectionChurn) tick() {
	c.minute++
	ec2 := func(name string, request, response map[string]any) busyEvent {
		return busyEvent{name: name, source: "ec2.amazonaws.com", request: request, response: response, userAgent: "aws-sdk-go-v2 karpenter"}
	}
	for range 3 {
		var eni string
		c.net.mutate(func(n *busyNet) {
			c.eniSeq++
			eni = fmt.Sprintf("eni-0b05e000%09d", c.eniSeq)
			n.interfaces[eni] = &busyInterface{subnet: busyPrivateSubnet, groups: []string{busyNodeGroup}}
		})
		c.churned = append(c.churned, eni)
		c.net.deliver(ec2("CreateNetworkInterface", map[string]any{"subnetId": busyPrivateSubnet},
			map[string]any{"networkInterface": map[string]any{"networkInterfaceId": eni}}))
	}
	for range 3 {
		if len(c.churned) == 0 {
			break
		}
		eni := c.churned[0]
		c.churned = c.churned[1:]
		c.net.mutate(func(n *busyNet) { delete(n.interfaces, eni) })
		c.net.deliver(ec2("DeleteNetworkInterface", map[string]any{"networkInterfaceId": eni}, nil))
	}
	for index := range 3 {
		c.net.deliver(busyEvent{name: "UpdateInstanceInformation", source: "ssm.amazonaws.com", userAgent: "amazon-ssm-agent",
			request: map[string]any{"instanceId": c.nodes[(c.minute*3+index)%len(c.nodes)], "agentStatus": "Active"}})
	}
	if c.minute%5 == 0 {
		var instance string
		c.net.mutate(func(n *busyNet) { instance = c.newNode(n) })
		c.net.deliver(ec2("CreateFleet", map[string]any{"type": "instant"}, map[string]any{"fleetId": "fleet-" + instance,
			"fleetInstanceSet": map[string]any{"item": []any{map[string]any{"instanceIds": map[string]any{"item": []any{instance}}}}}}))
	}
	if c.minute%10 == 3 {
		c.net.deliver(ec2("CreateTags", map[string]any{"resourcesSet": map[string]any{"items": []any{map[string]any{"resourceId": c.nodes[len(c.nodes)-1]}}},
			"tagSet": map[string]any{"items": []any{map[string]any{"key": "karpenter.sh/nodeclaim", "value": "default"}}}}, nil))
	}
	if c.minute%20 == 0 {
		group := busyServiceGroup(c.minute / 20 % 5)
		open := false
		c.net.mutate(func(n *busyNet) {
			open = !n.groups[group][5432]
			n.groups[group][5432] = open
		})
		name := "RevokeSecurityGroupIngress"
		if open {
			name = "AuthorizeSecurityGroupIngress"
		}
		c.net.deliver(ec2(name, map[string]any{"groupId": group, "ipPermissions": map[string]any{"items": []any{map[string]any{"ipProtocol": "tcp",
			"fromPort": 5432, "toPort": 5432, "ipRanges": map[string]any{"items": []any{map[string]any{"cidrIp": "0.0.0.0/0"}}}}}}}, map[string]any{"_return": true}))
	}
}

// serverCollectOptions are the collector options the server sets from the
// shipped connector defaults (pkg/aws/mount): the change poll interval among
// them, which makes a replica leave a pair another replica polled within
// half an interval alone.
func serverCollectOptions() collect.Option {
	var connector config.AWSConnectorConfig
	return collect.WithOptions(func() collect.Options {
		settings := connector.Collect
		return collect.Options{ChangeLookback: settings.ChangeLookback(), ChangeOverlap: settings.ChangeOverlap(), HealthInterval: settings.HealthInterval(),
			ChangesInterval: settings.ChangesInterval(), ChangePageBudget: settings.Changes.PageBudget, RoutineEvents: settings.ChangeRoutineEvents(),
			FailureKeep: settings.ChangeFailureKeep(), CallBudgets: connector.Budgets.CycleBudgets()}
	})
}

// projectionSample is one replica's plan and projected day at a moment.
type projectionSample struct {
	At        string              `json:"at"`
	Replica   string              `json:"replica"`
	Plan      collect.StretchPlan `json:"plan"`
	Projected int64               `json:"projected"`
	Reason    string              `json:"reason"`
	FirstDay  bool                `json:"first_day"`
	Observed  int64               `json:"observed_seconds"`
	offset    time.Duration
}

func stretchedBeyond(plan, limit collect.StretchPlan) bool {
	return plan.Quiet > limit.Quiet || plan.Healthy > limit.Healthy || plan.Rotation > limit.Rotation || plan.Inventory > limit.Inventory
}

// costAnswerProblems reads the collection cost answer as the server builds
// it (callcost.Read, the controller's only call) from one replica, and
// checks it against the Postgres ledger: no line or source carries a
// first-read or re-read row's own name, each named read's line is the sum
// of its unit's rows (first-read and re-read included), the direct USD is
// every metered call priced as its unit's, and plans[] is the scheduler's.
func costAnswerProblems(t *testing.T, r *busyReplica, account string, now time.Time) ([]string, map[string]any) {
	t.Helper()
	scope := tenancy.DefaultOrgScope()
	view, err := callcost.Read(context.Background(), callcost.Inputs{Ledger: r.ledger, Scope: scope, Snapshots: r.store, Accounts: []string{account},
		CallsPerDay: 20000, Now: now, Stretched: r.scheduler.Stretched, Plans: r.scheduler.Plans})
	if err != nil {
		return []string{"the cost answer failed: " + err.Error()}, nil
	}
	encoded, _ := json.Marshal(view)
	var problems []string
	for _, suffix := range []string{"-first-read", "-reread"} {
		if strings.Contains(string(encoded), suffix+`"`) {
			problems = append(problems, fmt.Sprintf("the cost answer names a %s row on its own: %.400s", suffix, encoded))
		}
	}
	rows, err := r.ledger.AWSCallCounts(context.Background(), scope, storage.AWSCallCountQuery{Since: callcost.WindowStart(now).Truncate(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	start := callcost.WindowStart(now)
	byUnit, bySource := map[string]int64{}, map[string]int64{}
	suffixed := map[string]int64{}
	var usd float64
	for _, row := range rows {
		if row.AccountID != account {
			continue
		}
		calls, metered := row.Calls, row.Metered
		if row.Hour.Before(start) {
			share := float64(row.Hour.Add(time.Hour).Sub(start)) / float64(time.Hour)
			calls = int64(math.Round(float64(calls) * share))
			metered = min(int64(math.Round(float64(metered)*share)), calls)
		}
		unit := collect.UnitOfRow(row.Source)
		byUnit[unit] += calls
		bySource[row.Source] += calls
		if unit != row.Source {
			suffixed[row.Source] += calls
		}
		usd += float64(metered) * catalog.MeteredPriceUSD(unit)
	}
	for _, line := range view.Reads {
		for _, named := range collect.NamedReads() {
			if named.Key == line.Read && line.Calls != byUnit[named.Row] {
				problems = append(problems, fmt.Sprintf("the %s line shows %d calls; its unit's rows (first-read and re-read included) hold %d", line.Read, line.Calls, byUnit[named.Row]))
			}
		}
	}
	want := math.Round(usd*30*100) / 100
	if math.Abs(view.EstimateMonth.DirectUSD-want) > 0.011 {
		problems = append(problems, fmt.Sprintf("the direct USD is %.2f; the ledger's metered calls priced as their units' give %.2f", view.EstimateMonth.DirectUSD, want))
	}
	held := r.scheduler.Plans()[account]
	if len(view.Plans) != 1 {
		problems = append(problems, fmt.Sprintf("plans[] holds %d entries; want 1", len(view.Plans)))
	} else if got := view.Plans[0]; got.Account != account || got.Plan != held.Plan || got.ProjectedCalls != held.ProjectedCalls || got.Reason != held.Reason ||
		got.Target != 20000 || got.FirstDay != held.FirstDay || got.ProjectedCalls <= 0 {
		problems = append(problems, fmt.Sprintf("plans[] %+v; the scheduler holds %+v", got, held))
	}
	return problems, map[string]any{"direct_usd": view.EstimateMonth.DirectUSD, "direct_usd_from_ledger": want, "suffixed_rows": suffixed,
		"calls_24h": view.Calls24h, "reads": view.Reads, "plans": view.Plans}
}

// TestAWSBusyProjectionHoldsAcrossARestart collects a busy account's Region
// into Postgres on the shipped cadences and the 20,000-call target for 14
// hours of its first day, then restarts the process (a new collector and
// scheduler on the same database) and runs 4 hours more. The projected day
// after the restart stays within 10% of the one before at every sample
// (the observed window and the re-read rates come from the ledger, not
// from process start); the plan is never more stretched than before; the
// restart books no new first-read row; and the cost answer agrees with the
// ledger and the scheduler on both sides of the restart.
func TestAWSBusyProjectionHoldsAcrossARestart(t *testing.T) {
	dsn, out := busyDir(t, "busy-projection-restart")
	fake, err := fakeaws.NewServer(fakeaws.ScenarioBadDeploy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	const account, region = "111122223333", "us-east-1"
	clock := &dayClock{now: time.Now().UTC().Truncate(time.Hour).Add(-20 * time.Hour)}
	start := clock.Now()
	fake.SetClock(clock.Now)
	fake.SetTargetGroups(30, 0, 10)
	net := newBusyNet(account, region, clock.Now, fake.HTTPClient().Transport)
	churn := newProjectionChurn(net)
	before := newBusyReplica(t, dsn, clock, busyView{net: net}, account, region, true, serverCollectOptions())
	var samples []projectionSample
	sample := func(name string, r *busyReplica) projectionSample {
		plan := r.scheduler.Plans()[account]
		s := projectionSample{At: clock.Now().Sub(start).String(), offset: clock.Now().Sub(start), Replica: name, Plan: plan.Plan, Projected: plan.ProjectedCalls, Reason: plan.Reason,
			FirstDay: plan.FirstDay, Observed: plan.ObservedSeconds}
		samples = append(samples, s)
		return s
	}
	run := func(r *busyReplica, name string, duration time.Duration, every time.Duration) {
		lastMinute := clock.Now()
		next := clock.Now().Add(every)
		for end := clock.Now().Add(duration); clock.Now().Before(end); clock.Advance(10 * time.Second) {
			if clock.Now().Sub(lastMinute) >= time.Minute {
				lastMinute = lastMinute.Add(time.Minute)
				churn.tick()
			}
			r.scheduler.RunDue(context.Background())
			if !clock.Now().Before(next) {
				sample(name, r)
				next = next.Add(every)
			}
		}
	}
	var problems []string
	run(before, "before", 14*time.Hour, time.Hour)
	last := sample("before", before)
	costBefore, costBeforeDoc := costAnswerProblems(t, before, account, clock.Now())
	for _, problem := range costBefore {
		problems = append(problems, "before the restart: "+problem)
	}
	// The most stretched plan of the two hours before the restart.
	limit := last.Plan
	for _, s := range samples {
		if s.Replica == "before" && s.offset >= 12*time.Hour {
			limit.Quiet, limit.Healthy = max(limit.Quiet, s.Plan.Quiet), max(limit.Healthy, s.Plan.Healthy)
			limit.Rotation, limit.Inventory = max(limit.Rotation, s.Plan.Rotation), max(limit.Inventory, s.Plan.Inventory)
		}
	}

	// The restart: a new process on the same database. The old one stops.
	restartAt := clock.Now()
	after := newBusyReplica(t, dsn, clock, busyView{net: net}, account, region, true, serverCollectOptions())
	run(after, "after", 4*time.Hour, 10*time.Minute)
	var drift []string
	var worst float64
	firstAfter := projectionSample{}
	for _, s := range samples {
		if s.Replica != "after" {
			continue
		}
		if firstAfter.Replica == "" {
			firstAfter = s
		}
		gap := float64(s.Projected-last.Projected) / float64(last.Projected)
		if math.Abs(gap) > math.Abs(worst) {
			worst = gap
		}
		if math.Abs(gap) > 0.10 {
			drift = append(drift, fmt.Sprintf("%s: %d (%+.1f%%, %s %+v)", s.At, s.Projected, 100*gap, s.Reason, s.Plan))
		}
		if stretchedBeyond(s.Plan, limit) {
			problems = append(problems, fmt.Sprintf("at %s after the restart the plan is %+v (%s, projected %d); before it was at most %+v", s.At, s.Plan, s.Reason, s.Projected, limit))
		}
	}
	if last.Projected <= 0 {
		problems = append(problems, fmt.Sprintf("before the restart the projected day is %d", last.Projected))
	}
	if len(drift) > 0 {
		problems = append(problems, fmt.Sprintf("after the restart the projected day left 10%% of %d (before) at %d samples: %v", last.Projected, len(drift), drift))
	}
	if firstAfter.Plan != last.Plan {
		problems = append(problems, fmt.Sprintf("the first plan after the restart is %+v (%s); before it was %+v (%s)", firstAfter.Plan, firstAfter.Reason, last.Plan, last.Reason))
	}
	costAfter, costAfterDoc := costAnswerProblems(t, after, account, clock.Now())
	for _, problem := range costAfter {
		problems = append(problems, "after the restart: "+problem)
	}
	// The restart reads nothing for the first time again.
	var firstReadRows []string
	rows, err := after.ledger.AWSCallCounts(context.Background(), tenancy.DefaultOrgScope(), storage.AWSCallCountQuery{Since: restartAt})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if !row.Hour.Before(restartAt) && strings.HasSuffix(row.Source, "-first-read") {
			firstReadRows = append(firstReadRows, fmt.Sprintf("%s %s %s %d", row.Hour.Format("15:04"), row.Region, row.Source, row.Calls))
		}
	}
	if len(firstReadRows) > 0 {
		problems = append(problems, fmt.Sprintf("the restarted process booked first-read rows: %v", firstReadRows))
	}
	if len(costBeforeDoc) > 0 {
		if suffixed, _ := costBeforeDoc["suffixed_rows"].(map[string]int64); len(suffixed) == 0 {
			problems = append(problems, "the ledger holds no first-read or re-read row before the restart: the cost answer check is not exercised")
		}
	}
	out.put("busy_projection_restart", map[string]any{"restart_at": restartAt.Sub(start).String(), "before": last, "first_after": firstAfter,
		"worst_gap_pct": 100 * worst, "limit_before": limit, "samples": samples, "first_read_rows_after_restart": firstReadRows,
		"cost_before": costBeforeDoc, "cost_after": costAfterDoc, "problems": problems})
	t.Logf("before the restart %d at %+v (%s); first after %d at %+v (%s); worst gap %+.1f%%", last.Projected, last.Plan, last.Reason,
		firstAfter.Projected, firstAfter.Plan, firstAfter.Reason, 100*worst)
	for _, problem := range problems {
		t.Error(problem)
	}
}

// TestAWSBusyProjectionAgreesOnTwoReplicas runs two replicas, each with its
// collector and scheduler, on one Postgres database over the same busy
// account for 30 hours from connect, with the collector options the server
// sets. The replicas share one budget: each unit is read by one of them.
// Every hour both name the same plan, and their projected days are within
// 2% of each other: each prices the deployment's day, not only its own
// reads. After 30 hours the projected day is within 5% of the account's
// last 24 hours on the ledger: those hours start after the first day's
// longest fast health spell (MaxHot), which the day ahead no longer holds.
// The cost answer from each agrees with the ledger and its own scheduler.
func TestAWSBusyProjectionAgreesOnTwoReplicas(t *testing.T) {
	dsn, out := busyDir(t, "busy-projection-replicas")
	fake, err := fakeaws.NewServer(fakeaws.ScenarioBadDeploy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	const account, region = "111122223333", "us-east-1"
	clock := &dayClock{now: time.Now().UTC().Truncate(time.Hour).Add(-34 * time.Hour)}
	start := clock.Now()
	fake.SetClock(clock.Now)
	fake.SetTargetGroups(30, 0, 10)
	net := newBusyNet(account, region, clock.Now, fake.HTTPClient().Transport)
	churn := newProjectionChurn(net)
	a := newBusyReplica(t, dsn, clock, busyView{net: net}, account, region, true, serverCollectOptions())
	b := newBusyReplica(t, dsn, clock, busyView{net: net}, account, region, true, serverCollectOptions())
	var problems []string
	type pair struct {
		At     string           `json:"at"`
		A      projectionSample `json:"a"`
		B      projectionSample `json:"b"`
		GapPct float64          `json:"gap_pct"`
	}
	var pairs []pair
	var worst float64
	lastMinute := clock.Now()
	next := clock.Now().Add(time.Hour)
	for end := clock.Now().Add(30 * time.Hour); clock.Now().Before(end); clock.Advance(10 * time.Second) {
		if clock.Now().Sub(lastMinute) >= time.Minute {
			lastMinute = lastMinute.Add(time.Minute)
			churn.tick()
		}
		a.scheduler.RunDue(context.Background())
		b.scheduler.RunDue(context.Background())
		if clock.Now().Before(next) {
			continue
		}
		next = next.Add(time.Hour)
		at := clock.Now().Sub(start).String()
		pa, pb := a.scheduler.Plans()[account], b.scheduler.Plans()[account]
		sa := projectionSample{At: at, Replica: "a", Plan: pa.Plan, Projected: pa.ProjectedCalls, Reason: pa.Reason, FirstDay: pa.FirstDay, Observed: pa.ObservedSeconds}
		sb := projectionSample{At: at, Replica: "b", Plan: pb.Plan, Projected: pb.ProjectedCalls, Reason: pb.Reason, FirstDay: pb.FirstDay, Observed: pb.ObservedSeconds}
		gap := 0.0
		if low := min(sa.Projected, sb.Projected); low > 0 {
			gap = float64(max(sa.Projected, sb.Projected)-low) / float64(low)
		}
		worst = max(worst, gap)
		pairs = append(pairs, pair{At: at, A: sa, B: sb, GapPct: 100 * gap})
		if sa.Plan != sb.Plan {
			problems = append(problems, fmt.Sprintf("at %s replica A plans %+v (%s) and B %+v (%s)", at, sa.Plan, sa.Reason, sb.Plan, sb.Reason))
		}
		if gap > 0.02 || sa.Projected <= 0 || sb.Projected <= 0 {
			problems = append(problems, fmt.Sprintf("at %s replica A projects %d and B %d (%.1f%% apart; want within 2%%)", at, sa.Projected, sb.Projected, 100*gap))
		}
	}
	costA, docA := costAnswerProblems(t, a, account, clock.Now())
	costB, docB := costAnswerProblems(t, b, account, clock.Now())
	for _, problem := range costA {
		problems = append(problems, "replica A: "+problem)
	}
	for _, problem := range costB {
		problems = append(problems, "replica B: "+problem)
	}
	steady, err := callcost.SteadyTotals(context.Background(), a.ledger, tenancy.DefaultOrgScope(), clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	// The account's day is what both replicas read: the projected day either
	// one shows is checked against the shared ledger's last 24 hours.
	final := a.scheduler.Plans()[account]
	finalB := b.scheduler.Plans()[account]
	// The last hourly sample can be up to an hour old: the replicas are
	// compared once more at the end of the run.
	if final.Plan != finalB.Plan {
		problems = append(problems, fmt.Sprintf("at the end replica A plans %+v (%s) and B %+v (%s)", final.Plan, final.Reason, finalB.Plan, finalB.Reason))
	}
	endGap := 1.0
	if low := min(final.ProjectedCalls, finalB.ProjectedCalls); low > 0 {
		endGap = float64(max(final.ProjectedCalls, finalB.ProjectedCalls)-low) / float64(low)
	}
	worst = max(worst, endGap)
	if endGap > 0.02 {
		problems = append(problems, fmt.Sprintf("at the end replica A projects %d and B %d (%.1f%% apart; want within 2%%)", final.ProjectedCalls, finalB.ProjectedCalls, 100*endGap))
	}
	accountGap := 0.0
	if steady[account] <= 0 {
		problems = append(problems, "the ledger holds no steady calls for the account's last 24 hours: the projection cannot be checked against it")
	} else {
		for _, projected := range []int64{final.ProjectedCalls, finalB.ProjectedCalls} {
			gap := float64(projected-steady[account]) / float64(steady[account])
			if math.Abs(gap) > math.Abs(accountGap) {
				accountGap = gap
			}
		}
		if math.Abs(accountGap) > 0.05 {
			problems = append(problems, fmt.Sprintf("after 30 hours replica A projects %d and B %d calls a day; the account's last 24 hours on the ledger, both replicas' reads, are %d (%+.1f%%)",
				final.ProjectedCalls, finalB.ProjectedCalls, steady[account], 100*accountGap))
		}
	}
	out.put("busy_projection_replicas", map[string]any{"pairs": pairs, "worst_gap_pct": 100 * worst, "steady_24h": steady[account], "projection_vs_ledger_pct": 100 * accountGap,
		"runs_a": a.unitRuns(start, clock.Now()), "runs_b": b.unitRuns(start, clock.Now()), "cost_a": docA, "cost_b": docB, "problems": problems})
	t.Logf("worst gap between the replicas' projected days %.1f%%; steady calls of the last 24 h %d", 100*worst, steady[account])
	for _, problem := range problems {
		t.Error(problem)
	}
}
