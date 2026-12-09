package issues

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// grantAccounts are three accounts whose reader policy refuses the read
// the rule needs until the user grants it.
var grantAccounts = estateAccounts[:3]

// connectWithoutTheRead connects the accounts and finishes their first
// collection with the rule's read refused, so nothing is assessed and
// nothing is sent.
func connectWithoutTheRead(t *testing.T, source *collectingSource, now *clock, replica *alerting) {
	t.Helper()
	for _, account := range grantAccounts {
		source.begin(account, now.Now())
		source.finish(account)
	}
	replica.evaluate(t)
	requireHeld(t, "the first collection with the read refused", replica)
}

// settleReplica is one process over provider with the grant accounts
// connected.
func settleReplica(t *testing.T, provider storage.Provider, scope tenancy.OrgScope, source Source, now *clock) *alerting {
	t.Helper()
	connected := &connectedSet{}
	connected.set(grantAccounts...)
	sink := &recordingSink{}
	alerter, err := NewAlerter(provider, scope, sink, WithAlertClock(now.Now))
	if err != nil {
		t.Fatal(err)
	}
	evaluator, err := NewEvaluator(provider, scope, source, WithRules(severityRules()), WithClock(now.Now), WithConnectedAccounts(connected.list),
		WithAfterEvaluate(func(ctx context.Context, report Report) { _ = alerter.Pump(ctx, report) }))
	if err != nil {
		t.Fatal(err)
	}
	return &alerting{evaluator: evaluator, alerter: alerter, sink: sink}
}

// grantSettles walks a grant picked up by the three accounts in three
// evaluations, five minutes apart; next picks the replica of each step.
// Nothing goes out until the last account has assessed the rule, then one
// summary holds every account's issue, and nobody is paged.
func grantSettles(t *testing.T, source *collectingSource, now *clock, next func(step int) *alerting, all func() []*alerting) {
	t.Helper()
	for step, account := range grantAccounts {
		now.Add(5 * time.Minute)
		source.readBuckets(account, "granted-"+account)
		next(step).evaluate(t)
		if step < len(grantAccounts)-1 {
			requireHeld(t, account+" picked up the grant, the others have not", all()...)
		}
	}
	summaries, pages := sentBy(all()...)
	want := map[string]int{grantAccounts[0]: 1, grantAccounts[1]: 1, grantAccounts[2]: 1}
	if len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), want) {
		t.Fatalf("after every account picked up the grant: %d summaries, %d pages; want one summary with each account's issue", len(summaries), pages)
	}
	now.Add(time.Minute)
	next(len(grantAccounts)).evaluate(t)
	if summaries, pages := sentBy(all()...); len(summaries) != 1 || pages != 0 {
		t.Fatalf("the next evaluation: %d summaries, %d pages; want the one summary", len(summaries), pages)
	}
}

// A permission granted after connect, picked up by three accounts in three
// evaluations within the settle window, sends one first-read summary and
// pages nobody.
func TestGrantPickedUpAcrossEvaluationsSendsOneSummary(t *testing.T) {
	for name, provider := range singleReplicaBackends(t) {
		t.Run(name, func(t *testing.T) {
			source := newCollectingSource(grantAccounts...)
			now := &clock{now: start}
			replica := settleReplica(t, provider, tenancy.DefaultOrgScope(), source, now)
			connectWithoutTheRead(t, source, now, replica)
			grantSettles(t, source, now, func(int) *alerting { return replica }, func() []*alerting { return []*alerting{replica} })
		})
	}
}

// A grant one account picks up 20 minutes after another goes out in two
// summaries: the first when the settle window ends, the second when the
// next window ends, since the third account never picks it up.
func TestGrantPickedUpLaterThanTheWindowSendsTwoSummaries(t *testing.T) {
	a, b := grantAccounts[0], grantAccounts[1]
	source := newCollectingSource(grantAccounts...)
	now := &clock{now: start}
	replica := settleReplica(t, storage.NewMemory(), tenancy.DefaultOrgScope(), source, now)
	connectWithoutTheRead(t, source, now, replica)

	now.Add(time.Minute)
	source.readBuckets(a, "granted-a")
	replica.evaluate(t)
	first := now.Now()
	now.Add(first.Add(FirstReadSettle - time.Second).Sub(now.Now()))
	replica.evaluate(t)
	requireHeld(t, "within the settle window", replica)
	now.Add(first.Add(FirstReadSettle).Sub(now.Now()))
	replica.evaluate(t)
	if summaries, pages := sentBy(replica); len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), map[string]int{a: 1}) {
		t.Fatalf("at the end of the settle window: %d summaries, %d pages; want one summary with %s's issue", len(summaries), pages, a)
	}

	now.Add(first.Add(20 * time.Minute).Sub(now.Now()))
	source.readBuckets(b, "granted-b")
	replica.evaluate(t)
	second := now.Now()
	now.Add(second.Add(FirstReadSettle - time.Second).Sub(now.Now()))
	replica.evaluate(t)
	if summaries, _ := sentBy(replica); len(summaries) != 1 {
		t.Fatalf("within the second window: %d summaries; want the second held", len(summaries))
	}
	now.Add(second.Add(FirstReadSettle).Sub(now.Now()))
	replica.evaluate(t)
	summaries, pages := sentBy(replica)
	if len(summaries) != 2 || pages != 0 || !maps.Equal(summaryAccounts(summaries[1]), map[string]int{b: 1}) {
		t.Fatalf("after the second window: %d summaries, %d pages; want a second summary with %s's issue", len(summaries), pages, b)
	}
}

// A process that restarts while a grant settles, and two replicas taking
// turns, still send one summary: the window is read from what is stored.
func TestGrantSettleSurvivesRestartAndReplicas(t *testing.T) {
	for _, set := range replicaBackends(t) {
		t.Run(set.name+"/restart", func(t *testing.T) {
			scope := tenancy.NewOrgScope(uniqueOrg("grant-restart"))
			source := newCollectingSource(grantAccounts...)
			now := &clock{now: start}
			before := settleReplica(t, set.a, scope, source, now)
			connectWithoutTheRead(t, source, now, before)
			var after *alerting
			next := func(step int) *alerting {
				if step < 1 {
					return before
				}
				if after == nil {
					after = settleReplica(t, set.restart(t), scope, source, now)
				}
				return after
			}
			all := func() []*alerting {
				if after == nil {
					return []*alerting{before}
				}
				return []*alerting{before, after}
			}
			grantSettles(t, source, now, next, all)
		})
		t.Run(set.name+"/replicas", func(t *testing.T) {
			scope := tenancy.NewOrgScope(uniqueOrg("grant-replicas"))
			source := newCollectingSource(grantAccounts...)
			now := &clock{now: start}
			pair := []*alerting{settleReplica(t, set.a, scope, source, now), settleReplica(t, set.b, scope, source, now)}
			connectWithoutTheRead(t, source, now, pair[0])
			grantSettles(t, source, now, func(step int) *alerting { return pair[step%2] }, func() []*alerting { return pair })
		})
	}
}

// Four accounts connect together and three find issues. The fourth can't
// read the rule's input. When no later read changes that without the user
// (a denied read, which is also how an optional read with its setting off
// is recorded, or a service not on the support plan), the summary goes
// out with that evaluation and pages nobody. When the read just has not
// happened yet (not checked, throttled, no gap recorded) it waits for the
// fourth account, at most FirstReadHoldAtMost after the first read began:
// an initial episode is capped only from its start.
func TestFirstReadSummaryWaitsOnlyForReadsThatMayStillComeIn(t *testing.T) {
	ready, blocked := estateAccounts[:3], estateAccounts[3]
	for name, tc := range map[string]struct {
		gap  *model.Gap
		held bool
	}{
		"denied":                {gap: &model.Gap{Region: "eu-west-1", Service: "s3", Reason: model.GapDenied}},
		"optional setting off":  {gap: &model.Gap{Region: model.GlobalRegion, Service: "s3", Operation: "GenerateCredentialReport", Reason: model.GapDenied}},
		"not on support plan":   {gap: &model.Gap{Region: "eu-west-1", Service: "s3", Reason: model.GapNotOnPlan}},
		"not checked yet":       {gap: &model.Gap{Region: "eu-west-1", Service: "s3", Reason: model.GapNotChecked}, held: true},
		"throttled":             {gap: &model.Gap{Region: "eu-west-1", Service: "s3", Reason: model.GapThrottled}, held: true},
		"no gap recorded":       {held: true},
		"denied in another one": {gap: &model.Gap{Region: "us-east-1", Service: "s3", Reason: model.GapDenied}, held: true},
	} {
		t.Run(name, func(t *testing.T) {
			source := newCollectingSource(estateAccounts...)
			now := &clock{now: start}
			replica := holdingReplica(t, storage.NewMemory(), tenancy.DefaultOrgScope(), source, now)
			for _, account := range estateAccounts {
				source.begin(account, now.Now())
			}
			for _, account := range ready {
				source.readBuckets(account, "found-"+account)
			}
			if tc.gap != nil {
				source.gap(blocked, *tc.gap)
			}
			for _, account := range estateAccounts {
				source.finish(account)
			}
			replica.evaluate(t)
			if summaries, _ := sentBy(replica); !tc.held && len(summaries) != 1 {
				t.Fatalf("after the first evaluation: %d summaries; want the summary sent", len(summaries))
			}
			now.Add(5 * time.Minute)
			replica.evaluate(t)
			want := map[string]int{ready[0]: 1, ready[1]: 1, ready[2]: 1}
			if tc.held {
				requireHeld(t, "the fourth account may still read the rule", replica)
				now.Add(start.Add(FirstReadHoldAtMost - time.Second).Sub(now.Now()))
				replica.evaluate(t)
				requireHeld(t, "just before the initial episode's cap", replica)
				now.Add(time.Second)
				replica.evaluate(t)
			}
			summaries, pages := sentBy(replica)
			if len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), want) {
				t.Fatalf("%d summaries, %d pages; want one summary with the three accounts' issues", len(summaries), pages)
			}
		})
	}
}

// The three accounts connect under a reader policy that refuses the rule's
// read, recorded as a denied gap on each. Ten minutes later the user grants
// it and the server restarts; the accounts are read again 40 seconds apart.
// Until its next read an account still shows the refusal from before the
// grant, which says nothing about the grant, so the summary waits for it:
// one summary holds every account's issue. An account whose read is still
// refused when tried again after the grant is not waited for.
func TestGrantAfterRestartWithOldRefusalsSendsOneSummary(t *testing.T) {
	refused := model.Gap{Region: "eu-west-1", Service: "s3", Reason: model.GapDenied}
	for name, tc := range map[string]struct {
		granted []string
		want    map[string]int
	}{
		"every account granted":     {granted: grantAccounts, want: map[string]int{grantAccounts[0]: 1, grantAccounts[1]: 1, grantAccounts[2]: 1}},
		"one account still refused": {granted: grantAccounts[:2], want: map[string]int{grantAccounts[0]: 1, grantAccounts[1]: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			provider := storage.NewMemory()
			source := newCollectingSource(grantAccounts...)
			now := &clock{now: start}
			source.clock = now.Now
			before := settleReplica(t, provider, tenancy.DefaultOrgScope(), source, now)
			for _, account := range grantAccounts {
				source.begin(account, now.Now())
				source.gap(account, refused)
				source.finish(account)
			}
			before.evaluate(t)
			requireHeld(t, "the first collection with the read refused", before)

			now.Add(10 * time.Minute)
			after := settleReplica(t, provider, tenancy.DefaultOrgScope(), source, now)
			for step, account := range grantAccounts {
				now.Add(40 * time.Second)
				if slices.Contains(tc.granted, account) {
					source.readBuckets(account, "granted-"+account)
				} else {
					source.gap(account, refused)
				}
				after.evaluate(t)
				if step < len(grantAccounts)-1 {
					requireHeld(t, account+" read again, the others not yet", before, after)
				}
			}
			summaries, pages := sentBy(before, after)
			if len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), tc.want) {
				t.Fatalf("after every account was read again: %d summaries, %d pages; want one summary with %v and no page", len(summaries), pages, tc.want)
			}
			now.Add(FirstReadSettle)
			after.evaluate(t)
			if summaries, pages := sentBy(before, after); len(summaries) != 1 || pages != 0 {
				t.Fatalf("after the settle window: %d summaries, %d pages; want the one summary", len(summaries), pages)
			}
		})
	}
}

// Four accounts connect together. The fourth account's read is refused a
// minute into the first read, before the other three find their issues
// while the third is still collecting. The refusal was seen inside the
// first read the summary holds, so the summary goes out as soon as the
// third account finishes instead of waiting for the fourth account.
func TestRefusalSeenEarlyInTheFirstReadDoesNotHoldTheSummary(t *testing.T) {
	ready, blocked := estateAccounts[:3], estateAccounts[3]
	source := newCollectingSource(estateAccounts...)
	now := &clock{now: start}
	source.clock = now.Now
	replica := holdingReplica(t, storage.NewMemory(), tenancy.DefaultOrgScope(), source, now)
	for _, account := range estateAccounts {
		source.begin(account, now.Now())
	}
	now.Add(time.Minute)
	source.gap(blocked, model.Gap{Region: "eu-west-1", Service: "s3", Reason: model.GapDenied})
	source.finish(blocked)
	now.Add(2 * time.Minute)
	for _, account := range ready {
		source.readBuckets(account, "found-"+account)
	}
	source.finish(ready[0])
	source.finish(ready[1])
	replica.evaluate(t)
	requireHeld(t, "the third account is still collecting", replica)
	now.Add(time.Minute)
	source.finish(ready[2])
	replica.evaluate(t)
	summaries, pages := sentBy(replica)
	if len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), map[string]int{ready[0]: 1, ready[1]: 1, ready[2]: 1}) {
		t.Fatalf("%d summaries, %d pages; want one summary with the three accounts' issues once the third finished", len(summaries), pages)
	}
}

// The same grant as above without a restart, the way the connect wizard
// asks for it: the accounts are read again 40 seconds apart in the running
// process. The summary holds rules assessed for the first time after the
// first collection, so the first read's refusals don't settle it: one
// summary holds every account's issue.
func TestGrantWithoutRestartWithOldRefusalsSendsOneSummary(t *testing.T) {
	refused := model.Gap{Region: "eu-west-1", Service: "s3", Reason: model.GapDenied}
	source := newCollectingSource(grantAccounts...)
	now := &clock{now: start}
	source.clock = now.Now
	replica := settleReplica(t, storage.NewMemory(), tenancy.DefaultOrgScope(), source, now)
	for _, account := range grantAccounts {
		source.begin(account, now.Now())
		source.gap(account, refused)
		source.finish(account)
	}
	replica.evaluate(t)
	requireHeld(t, "the first collection with the read refused", replica)
	now.Add(10 * time.Minute)
	for step, account := range grantAccounts {
		now.Add(40 * time.Second)
		source.readBuckets(account, "granted-"+account)
		replica.evaluate(t)
		if step < len(grantAccounts)-1 {
			requireHeld(t, account+" read again, the others not yet", replica)
		}
	}
	summaries, pages := sentBy(replica)
	want := map[string]int{grantAccounts[0]: 1, grantAccounts[1]: 1, grantAccounts[2]: 1}
	if len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), want) {
		t.Fatalf("after every account was read again: %d summaries, %d pages; want one summary with each account's issue", len(summaries), pages)
	}
}
