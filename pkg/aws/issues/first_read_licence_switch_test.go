package issues

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// scopedReplica is one process over provider under scope, with the
// connected accounts taken from connected.
func scopedReplica(t *testing.T, provider storage.Provider, scope tenancy.OrgScope, source Source, now *clock, connected *connectedSet) *alerting {
	t.Helper()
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

// An install that ran under the default organization, with its first read
// done and its summary sent, is licensed a few minutes later: the same
// database is read under the licensed organization and default. The
// licensed process registers units of its own that no organization has
// read yet, so the account reads as still in its first collection, from
// when the default organization's read started. The rule and Region were
// baselined under default, which the licensed process reads, so a new
// critical issue there alerts and pages at once instead of joining a
// first-read summary.
func TestNewCriticalAfterLicensingAnInstallPages(t *testing.T) {
	for name, provider := range singleReplicaBackends(t) {
		t.Run(name, func(t *testing.T) {
			a := estateAccounts[0]
			source := newCollectingSource(a)
			now := &clock{now: start}
			connected := &connectedSet{}
			connected.set(a)
			before := scopedReplica(t, provider, tenancy.DefaultOrgScope(), source, now, connected)
			source.begin(a, now.Now())
			source.readBuckets(a, "a-1")
			source.finish(a)
			before.evaluate(t)
			if summaries, pages := sentBy(before); len(summaries) != 1 || pages != 0 {
				t.Fatalf("first read under the default organization: %d summaries, %d pages; want the summary only", len(summaries), pages)
			}

			firstReadStart := now.Now()
			now.Add(2 * time.Minute)
			licensed := scopedReplica(t, provider, tenancy.NewOrgScope("licensed-org", tenancy.DefaultOrgID), source, now, connected)
			source.begin(a, firstReadStart)
			licensed.evaluate(t)
			if summaries, pages := sentBy(licensed); len(summaries) != 0 || pages != 0 {
				t.Fatalf("first licensed evaluation, nothing new: %d summaries, %d pages; want nothing sent", len(summaries), pages)
			}

			now.Add(5 * time.Minute)
			source.add(a, "eu-west-1", "a-new-critical")
			licensed.evaluate(t)
			if summaries, pages := sentBy(licensed); len(summaries) != 0 || pages != 1 {
				t.Fatalf("new critical after licensing: %d summaries, %d pages; want one page and no summary", len(summaries), pages)
			}
			now.Add(FirstReadHoldAtMost)
			source.finish(a)
			licensed.evaluate(t)
			if summaries, pages := sentBy(licensed); len(summaries) != 0 || pages != 1 {
				t.Fatalf("after the hold's cap: %d summaries, %d pages; want the one page and no summary", len(summaries), pages)
			}
		})
	}
}

// A licence applied while the open-source first read is still collecting,
// its summary not sent yet: the default organization's baselines belong to
// the first read being held, so what that read goes on to find joins the
// one summary and nobody is paged, exactly as when the install stays
// open-source.
func TestLicenceDuringTheFirstReadKeepsItsFindingsInTheSummary(t *testing.T) {
	for name, scope := range map[string]tenancy.OrgScope{
		"stays open-source": tenancy.DefaultOrgScope(),
		"licensed":          tenancy.NewOrgScope("licensed-org", tenancy.DefaultOrgID),
	} {
		t.Run(name, func(t *testing.T) {
			provider := storage.NewMemory()
			a := estateAccounts[0]
			source := newCollectingSource(a)
			now := &clock{now: start}
			connected := &connectedSet{}
			connected.set(a)
			before := scopedReplica(t, provider, tenancy.DefaultOrgScope(), source, now, connected)
			source.begin(a, now.Now())
			source.readBuckets(a, "a-1")
			before.evaluate(t)
			requireHeld(t, "the first read still collecting", before)

			now.Add(2 * time.Minute)
			after := scopedReplica(t, provider, scope, source, now, connected)
			now.Add(3 * time.Minute)
			for _, name := range []string{"a-2", "a-3", "a-4", "a-5", "a-6", "a-7", "a-8"} {
				source.add(a, "eu-west-1", name)
			}
			after.evaluate(t)
			requireHeld(t, "more of the same first read found", before, after)

			now.Add(10 * time.Minute)
			source.finish(a)
			after.evaluate(t)
			summaries, pages := sentBy(before, after)
			if len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), map[string]int{a: 8}) {
				t.Fatalf("after the first read finished: %d summaries, %d pages; want one summary with the eight issues and no page", len(summaries), pages)
			}
		})
	}
}

// A licence applied during the first read, over the collectors' own unit
// states: the default organization registered every unit and read only
// some before it stopped, so its other rows stay pending for good. The
// licensed collectors register every unit again; the change poller, which
// keeps no generation, they have not read yet, but the default
// organization had. Once the licensed collectors have read the other
// units, the account is no longer collecting and the one summary goes out
// with the first read's findings.
func TestLicenceDuringTheFirstReadReleasesOnceTheLicensedReadsFinish(t *testing.T) {
	for name, provider := range singleReplicaBackends(t) {
		t.Run(name, func(t *testing.T) {
			now := &clock{now: start}
			a := testAccount
			units := []model.Unit{{Account: a, Region: "us-east-1", Service: "ec2"}, {Account: a, Region: model.GlobalRegion, Service: "s3"},
				{Account: a, Region: "us-east-1", Service: "acm"}, {Account: a, Region: "us-east-1", Service: "cloudtrail"}}
			down := model.Resource{ARN: "arn:aws:ec2:us-east-1:" + a + ":instance/i-1", Service: "ec2", Type: "instance", Account: a,
				Region: "us-east-1", Name: "i-1", State: "down"}
			bucket := model.Resource{ARN: "arn:aws:s3:::open", Service: "s3", Type: "bucket", Account: a, Region: "us-east-1", Name: "open",
				State: "public", Tags: map[string]string{"principals": "*"}}
			connected := &connectedSet{}
			connected.set(a)
			replica := func(scope tenancy.OrgScope, store *snapshot.Store) *alerting {
				sink := &recordingSink{}
				alerter, err := NewAlerter(provider, scope, sink, WithAlertClock(now.Now))
				if err != nil {
					t.Fatal(err)
				}
				evaluator, err := NewEvaluator(provider, scope, NewSnapshotSource(store), WithRules(episodeRules()), WithClock(now.Now),
					WithConnectedAccounts(connected.list), WithAfterEvaluate(func(ctx context.Context, report Report) { _ = alerter.Pump(ctx, report) }))
				if err != nil {
					t.Fatal(err)
				}
				return &alerting{evaluator: evaluator, alerter: alerter, sink: sink}
			}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			community := snapshot.New(provider, tenancy.DefaultOrgScope(), snapshot.WithClock(now.Now))
			must(community.RecordPending(units))
			_, err := community.Commit(units[0], snapshot.Candidate{Resources: []model.Resource{down}})
			must(err)
			must(community.RecordSuccess(units[3], nil))
			before := replica(tenancy.DefaultOrgScope(), community)
			before.evaluate(t)
			now.Add(time.Minute)
			must(community.RecordFailure(units[1], "timeout"))

			now.Add(time.Minute)
			licensedScope := tenancy.NewOrgScope("licensed-org", tenancy.DefaultOrgID)
			licensed := snapshot.New(provider, licensedScope, snapshot.WithClock(now.Now))
			must(licensed.RecordPending(units))
			after := replica(licensedScope, licensed)
			after.evaluate(t)
			if summaries, pages := sentBy(before, after); len(summaries) != 0 || pages != 0 {
				t.Fatalf("licensed, still collecting: %d summaries, %d pages; want nothing sent", len(summaries), pages)
			}
			now.Add(time.Minute)
			for _, unit := range units[:3] {
				resources := []model.Resource{}
				switch unit.Service {
				case "ec2":
					resources = []model.Resource{down}
				case "s3":
					resources = []model.Resource{bucket}
				}
				_, err := licensed.Commit(unit, snapshot.Candidate{Resources: resources})
				must(err)
			}
			after.evaluate(t)
			summaries, pages := sentBy(before, after)
			if len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), map[string]int{a: 2}) {
				t.Fatalf("the licensed reads finished: %d summaries, %d pages; want one summary with both findings", len(summaries), pages)
			}
		})
	}
}
