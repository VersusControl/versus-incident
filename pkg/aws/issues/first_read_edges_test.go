package issues

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// replicaOver is one replica over provider with the given rules, sending
// to sink: an evaluator that pumps its alerter after each evaluation.
func replicaOver(t *testing.T, provider storage.Provider, scope tenancy.OrgScope, source Source, rules *Registry, now *clock, sink *recordingSink,
	options []Option, alerterOptions ...AlerterOption) *alerting {
	t.Helper()
	alerter, err := NewAlerter(provider, scope, sink, append([]AlerterOption{WithAlertClock(now.Now)}, alerterOptions...)...)
	if err != nil {
		t.Fatal(err)
	}
	evaluator, err := NewEvaluator(provider, scope, source, append([]Option{WithRules(rules), WithClock(now.Now), WithMinInterval(0),
		WithAfterEvaluate(func(ctx context.Context, report Report) { _ = alerter.Pump(ctx, report) })}, options...)...)
	if err != nil {
		t.Fatal(err)
	}
	return &alerting{evaluator: evaluator, alerter: alerter, sink: sink}
}

// summaryOwners lists the owners a first-read summary holds, sorted.
func summaryOwners(summary []Alert) []string {
	out := make([]string, 0, len(summary))
	for _, alert := range summary {
		out = append(out, alert.Issue.Owner)
	}
	slices.Sort(out)
	return out
}

// The critical page cap at its edges, on every backend: exactly the cap
// pages each issue and sends no digest; one over pages the cap and sends a
// digest of one; a cap of 0 or below is the default of 5; a higher cap
// set in the configuration is kept.
func TestCriticalPageCapAtItsEdges(t *testing.T) {
	cases := []struct {
		name      string
		criticals int
		limit     int
		sent      int
		digests   []int
	}{
		{"exactly the default cap", 5, DefaultCriticalPageCap, 5, nil},
		{"one over the default cap", 6, DefaultCriticalPageCap, 5, []int{1}},
		{"cap 0 is the default", 6, 0, 5, []int{1}},
		{"a negative cap is the default", 6, -1, 5, []int{1}},
		{"under the cap", 4, 0, 4, nil},
		{"a higher cap", 7, 6, 6, []int{1}},
	}
	for _, set := range replicaBackends(t) {
		t.Run(set.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					scope := tenancy.NewOrgScope(uniqueOrg("cap"))
					source := newFakeSource(testAccount)
					estate := map[string]Severity{}
					for index := range tc.criticals {
						estate[fmt.Sprintf("crit-%d", index)] = SeverityCritical
					}
					estateBuckets(source, estate)
					now := &clock{now: start}
					replica := newAlerting(t, set.a, scope, source, severityRules(), now, WithCriticalPageCap(func() int { return tc.limit }))
					replica.evaluate(t)
					sent, digests := replica.sink.alerts()
					if len(sent) != tc.sent || !slices.Equal(digestSizes(digests), tc.digests) {
						t.Fatalf("%d critical issues under a cap of %d: %d alerts, digests %v; want %d alerts, digests %v",
							tc.criticals, tc.limit, len(sent), digestSizes(digests), tc.sent, tc.digests)
					}
					// Nothing is sent twice on the next quiet evaluation.
					now.Add(time.Minute)
					replica.evaluate(t)
					if again, digestsAgain := replica.sink.alerts(); len(again) != tc.sent || len(digestsAgain) != len(tc.digests) {
						t.Fatalf("a quiet evaluation sent more: %d alerts, %d digests", len(again), len(digestsAgain))
					}
				})
			}
		})
	}
}

// A rule first assessed after 40 accounts were connected, together with a
// new issue of a rule already assessed: the new rule's findings on all 40
// accounts go in one first-read summary and page nobody, and the new issue
// of the old rule pages as usual.
func TestRuleFirstAssessedLaterOnFortyAccounts(t *testing.T) {
	for _, set := range replicaBackends(t) {
		t.Run(set.name, func(t *testing.T) {
			scope := tenancy.NewOrgScope(uniqueOrg("later-rule"))
			source, ids := multiAccountSource(40, 1)
			now := &clock{now: start}
			sink := &recordingSink{}
			replicaOver(t, set.a, scope, source, severityRules(), now, sink, nil).evaluate(t)
			if sent, digests := sink.alerts(); len(sent)+len(digests) != 0 || len(sink.summaries()) != 1 || len(sink.summaries()[0]) != 40 {
				t.Fatalf("connecting 40 accounts: %d alerts, %d digests, summaries %d; want one summary of 40", len(sent), len(digests), len(sink.summaries()))
			}

			rules := severityRules()
			if err := rules.Register(&severityRule{testRule{id: "later-rule", kind: KindSecurity, inputs: []Input{{Service: "s3"}}}}); err != nil {
				t.Fatal(err)
			}
			now.Add(time.Minute)
			source.add(ids[0], "eu-west-1", "new-critical")
			replicaOver(t, set.b, scope, source, rules, now, sink, nil).evaluate(t)
			sent, digests := sink.alerts()
			if len(sent) != 1 || sent[0].Issue.Rule != testRuleID || sent[0].Issue.Owner != "arn:aws:s3:::new-critical" || len(digests) != 0 {
				t.Fatalf("after the new rule: alerts %+v, %d digests; want one page, for the old rule's new issue", sent, len(digests))
			}
			summaries := sink.summaries()
			if len(summaries) != 2 {
				t.Fatalf("summaries = %d; want the first connect's and one for the new rule", len(summaries))
			}
			accounts := map[string]bool{}
			for _, alert := range summaries[1] {
				if alert.Issue.Rule != "later-rule" {
					t.Fatalf("the new rule's summary holds a %s issue", alert.Issue.Rule)
				}
				accounts[alert.Issue.Account] = true
			}
			if len(summaries[1]) != 41 || len(accounts) != 40 {
				t.Fatalf("the new rule's summary holds %d issues over %d accounts; want 41 over 40", len(summaries[1]), len(accounts))
			}
		})
	}
}

// An account removed and connected again reads like a first connect: what
// it holds when it comes back, a critical issue that appeared while it was
// away included, goes in one first-read summary and pages nobody; an issue
// that opens after that pages as usual.
func TestReconnectReadsLikeAFirstConnect(t *testing.T) {
	for _, set := range replicaBackends(t) {
		t.Run(set.name, func(t *testing.T) {
			scope := tenancy.NewOrgScope(uniqueOrg("reconnect"))
			source := newFakeSource(testAccount)
			source.public(testAccount, "1", "known")
			now := &clock{now: start}
			connected := []string{testAccount}
			assessedBefore(t, set.a, scope, severityRules(), testAccount)
			replica := replicaOver(t, set.a, scope, source, severityRules(), now, &recordingSink{},
				[]Option{WithConnectedAccounts(func(context.Context) ([]ConnectedAccount, error) { return connectedOnly(connected), nil })})
			replica.evaluate(t)
			if sent, _ := replica.sink.alerts(); len(sent) != 1 {
				t.Fatalf("a new critical issue on a connected account sent %d alerts; want 1", len(sent))
			}

			connected = []string{}
			now.Add(time.Minute)
			replica.evaluate(t)
			source.public(testAccount, "1", "known", "while-away")
			now.Add(time.Minute)
			replica.evaluate(t)

			connected = []string{testAccount}
			now.Add(time.Minute)
			replica.evaluate(t)
			sent, digests := replica.sink.alerts()
			if len(sent) != 1 || len(digests) != 0 {
				t.Fatalf("the reconnect paged: %d alerts in all (want the 1 from before), %d digests", len(sent), len(digests))
			}
			summaries := replica.sink.summaries()
			if len(summaries) != 1 || !slices.Contains(summaryOwners(summaries[0]), "arn:aws:s3:::while-away") {
				t.Fatalf("summaries after the reconnect = %d %v; want one, holding the issue found while away", len(summaries), summaries)
			}

			source.add(testAccount, "eu-west-1", "after-reconnect")
			now.Add(time.Minute)
			replica.evaluate(t)
			if sent, _ := replica.sink.alerts(); len(sent) != 2 || sent[1].Issue.Owner != "arn:aws:s3:::after-reconnect" {
				t.Fatalf("an issue after the reconnect: alerts %+v; want it paged", sent)
			}
		})
	}
}

// A transient finding sighted by one replica's first read, confirmed after
// a restart by another process, goes out once in a first-read summary and
// pages nobody. One sighted later, then confirmed after a restart, pages
// once.
func TestPendingSightingSurvivesARestartBetweenReplicas(t *testing.T) {
	for _, set := range replicaBackends(t) {
		t.Run(set.name, func(t *testing.T) {
			scope := tenancy.NewOrgScope(uniqueOrg("pending-restart"))
			store, _ := storage.AWSIssuesOf(set.a)
			ctx := context.Background()
			source := newFakeSource(testAccount)
			now := &clock{now: start}
			source.clock = now.Now
			first := deployReplica(t, set.a, scope, source, now)
			source.public(testAccount, "1", "checkout-tg")
			first.evaluate(t)
			if pending, _ := store.AWSIssuePending(ctx, scope, testAccount); len(pending) != 1 || !pending[0].FirstRead {
				t.Fatalf("pending after the first read = %+v; want one first-read mark", pending)
			}

			// The process restarts; the other replica confirms.
			restarted := deployReplica(t, set.restart(t), scope, source, now)
			other := deployReplica(t, set.b, scope, source, now)
			now.Add(ConfirmAfter)
			source.public(testAccount, "1", "checkout-tg")
			other.evaluate(t)
			records, _ := store.AWSIssues(ctx, scope, storage.AWSIssueQuery{})
			if len(records) != 1 || records[0].State != string(StateOpen) {
				t.Fatalf("issues after the confirmation = %+v; want one open", records)
			}
			summaries, pages := sentBy(first, restarted, other)
			if pages != 0 || len(summaries) != 1 || len(summaries[0]) != 1 {
				t.Fatalf("a first-read sighting confirmed later sent %d pages and summaries %+v; want one summary with it", pages, summaries)
			}

			now.Add(ConfirmAfter)
			source.public(testAccount, "1", "checkout-tg", "orders-tg")
			other.evaluate(t)
			again := deployReplica(t, set.restart(t), scope, source, now)
			now.Add(ConfirmAfter)
			source.public(testAccount, "1", "checkout-tg", "orders-tg")
			again.evaluate(t)
			summaries, total := sentBy(first, restarted, other, again)
			if len(summaries) != 1 {
				t.Fatal("a later sighting went into a first-read summary")
			}
			if total != 1 {
				t.Fatalf("a later sighting confirmed after a restart sent %d alerts; want 1", total)
			}
			if pending, _ := store.AWSIssuePending(ctx, scope, testAccount); len(pending) != 0 {
				t.Fatalf("marks left after both confirmations: %+v", pending)
			}
		})
	}
}

// A new rule whose input the install's old reader policy denies is not
// assessed: it opens nothing, sends nothing, takes no baseline, says which
// permission to add, and logs nothing however many evaluations run. Once
// the policy allows the read, its first assessment is a first read: one
// summary, no page.
func TestNewRuleDeniedByAnOldPolicyWaitsForItsFirstRead(t *testing.T) {
	for _, set := range replicaBackends(t) {
		t.Run(set.name, func(t *testing.T) {
			scope := tenancy.NewOrgScope(uniqueOrg("old-policy"))
			store, _ := storage.AWSIssuesOf(set.a)
			ctx := context.Background()
			source := newFakeSource(testAccount)
			source.public(testAccount, "1", "docs-site")
			source.read(testAccount, "ec2", "eu-west-1", ReadNotRead)
			denied := &deniedSource{fakeSource: source, gaps: []model.Gap{{Account: testAccount, Region: "eu-west-1", Service: "ec2",
				Operation: "DescribeSecurityGroups", Reason: model.GapDenied}}}
			rules := NewRegistry()
			if err := rules.Register(&severityRule{testRule{id: "needs-ec2", kind: KindSecurity, inputs: []Input{{Service: "s3"}, {Service: "ec2"}}}}); err != nil {
				t.Fatal(err)
			}
			now := &clock{now: start}
			lines := &logLines{}
			replica := replicaOver(t, set.a, scope, denied, rules, now, &recordingSink{}, []Option{WithLogger(lines.logf)})
			for range 5 {
				report, err := replica.evaluator.Evaluate(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if len(report.Accounts) != 1 || len(report.Accounts[0].Changes) != 0 || len(report.Accounts[0].Baselines) != 0 {
					t.Fatalf("a denied rule changed or baselined something: %+v", report.Accounts)
				}
				missing := report.Accounts[0].NotAssessed
				if len(missing) == 0 || len(missing[len(missing)-1].Add) == 0 {
					t.Fatalf("not assessed = %+v; want the permission to add", missing)
				}
				now.Add(time.Minute)
			}
			if records, _ := store.AWSIssues(ctx, scope, storage.AWSIssueQuery{}); len(records) != 0 {
				t.Fatalf("a denied rule stored issues: %+v", records)
			}
			if pending, _ := store.AWSIssuePending(ctx, scope, testAccount); len(pending) != 0 {
				t.Fatalf("a denied rule left marks: %+v", pending)
			}
			if sent, digests := replica.sink.alerts(); len(sent)+len(digests)+len(replica.sink.summaries()) != 0 {
				t.Fatal("a denied rule sent something")
			}
			if logged := lines.all(); len(logged) != 0 {
				t.Fatalf("a denied rule logged %q; want nothing", logged)
			}
			page, err := NotAssessedNow(ctx, denied, rules, nil)
			if err != nil || len(page) != 1 || len(page[0].NotAssessed) == 0 || len(page[0].NotAssessed[0].Add) == 0 {
				t.Fatalf("not assessed now = %+v, %v; want the rule with the permission to add", page, err)
			}

			// The read role gets the new permission.
			source.read(testAccount, "ec2", "eu-west-1", ReadOK)
			denied.gaps = nil
			replica.evaluate(t)
			sent, digests := replica.sink.alerts()
			if len(sent)+len(digests) != 0 || len(replica.sink.summaries()) != 1 || len(replica.sink.summaries()[0]) != 1 {
				t.Fatalf("the first read after the permission: %d alerts, %d digests, %d summaries; want one summary, no page",
					len(sent), len(digests), len(replica.sink.summaries()))
			}
		})
	}
}
