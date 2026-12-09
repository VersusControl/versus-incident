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

// instanceDownRuleID is a second rule, on its own input, so a test can
// open an issue of one rule while another rule reads a Region for the
// first time.
const instanceDownRuleID = "instance-down"

// instanceDownRule reports every EC2 instance in state "down" as critical.
type instanceDownRule struct{}

func (instanceDownRule) ID() string      { return instanceDownRuleID }
func (instanceDownRule) Kind() Kind      { return KindReliability }
func (instanceDownRule) Inputs() []Input { return []Input{{Service: "ec2"}} }

func (instanceDownRule) Evaluate(view View) []Finding {
	var out []Finding
	for _, resource := range view.Resources() {
		if resource.Service == "ec2" && resource.State == "down" {
			out = append(out, Finding{Owner: resource.ARN, Region: resource.Region, Severity: SeverityCritical,
				Title:    "Instance " + resource.Name + " is down",
				Evidence: []Evidence{{Text: "status check failed", Status: EvidenceProven, Source: "ec2", AsOf: view.AsOf()}}})
		}
	}
	return out
}

// episodeRules are the public-bucket rule and the instance rule.
func episodeRules() *Registry {
	rules := severityRules()
	if err := rules.Register(instanceDownRule{}); err != nil {
		panic(err)
	}
	return rules
}

// instanceDown adds a down instance to the account in region.
func (source *fakeSource) instanceDown(account, region, name string) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.buckets[account] = append(source.buckets[account], model.Resource{
		ARN: "arn:aws:ec2:" + region + ":" + account + ":instance/" + name, Service: "ec2", Type: "instance", Account: account,
		Region: region, Name: name, State: "down",
	})
}

// episodeRun is one deployment's life over one database: the replicas it
// started, in order, under the scope each ran with.
type episodeRun struct {
	t         *testing.T
	provider  storage.Provider
	source    *collectingSource
	now       *clock
	connected *connectedSet
	replicas  []*alerting
	scopes    []tenancy.OrgScope
	// rules, when set, are the rules every process runs instead of
	// episodeRules.
	rules func() *Registry
}

func newEpisodeRun(t *testing.T, accounts ...string) *episodeRun {
	now := &clock{now: start}
	source := newCollectingSource(accounts...)
	source.clock = now.Now
	connected := &connectedSet{}
	connected.set(accounts...)
	return &episodeRun{t: t, provider: storage.NewMemory(), source: source, now: now, connected: connected}
}

// start starts a process under scope; it is the one evaluate runs on.
func (run *episodeRun) start(scope tenancy.OrgScope) {
	run.t.Helper()
	sink := &recordingSink{}
	alerter, err := NewAlerter(run.provider, scope, sink, WithAlertClock(run.now.Now))
	if err != nil {
		run.t.Fatal(err)
	}
	rules := episodeRules
	if run.rules != nil {
		rules = run.rules
	}
	evaluator, err := NewEvaluator(run.provider, scope, run.source, WithRules(rules()), WithClock(run.now.Now),
		WithConnectedAccounts(run.connected.list), WithAfterEvaluate(func(ctx context.Context, report Report) { _ = alerter.Pump(ctx, report) }))
	if err != nil {
		run.t.Fatal(err)
	}
	run.replicas = append(run.replicas, &alerting{evaluator: evaluator, alerter: alerter, sink: sink})
	run.scopes = append(run.scopes, scope)
}

// evaluate runs one evaluation, then checks that nothing is held past the
// cap: no issue has waited in a summary FirstReadHoldAtMost or longer, and
// no open episode is past its cap.
func (run *episodeRun) evaluate() {
	run.t.Helper()
	run.replicas[len(run.replicas)-1].evaluate(run.t)
	now := run.now.Now()
	for _, entry := range run.unsentEntries() {
		if now.Sub(entry.RecordedAt) >= FirstReadHoldAtMost {
			run.t.Fatalf("at %v an issue recorded at %v still waits in a summary", now, entry.RecordedAt)
		}
	}
	store, _ := storage.AWSIssuesOf(run.provider)
	episodes, err := store.AWSIssueEpisodes(context.Background(), run.scopes[len(run.scopes)-1], "")
	if err != nil {
		run.t.Fatal(err)
	}
	for _, episode := range episodes {
		limit := FirstReadSettle
		if episode.Kind == storage.AWSIssueEpisodeInitial {
			limit = FirstReadHoldAtMost
		}
		if episode.SummarySentAt.IsZero() && now.Sub(episode.StartedAt) >= limit {
			run.t.Fatalf("at %v the %s episode of %s begun at %v is still open past its cap", now, episode.Kind, episode.AccountID, episode.StartedAt)
		}
	}
}

// sent is what every process sent: the first-read summaries, the alerts
// sent alone, and the pages (alerts and digests).
func (run *episodeRun) sent() (summaries [][]Alert, alerts, pages int) {
	for _, replica := range run.replicas {
		summaries = append(summaries, replica.sink.summaries()...)
		single, digests := replica.sink.alerts()
		alerts += len(single)
		pages += len(single) + len(digests)
	}
	return summaries, alerts, pages
}

// unsent counts the issues still waiting in a first-read summary.
func (run *episodeRun) unsent() int {
	run.t.Helper()
	return len(run.unsentEntries())
}

// unsentEntries are the first-read entries still waiting in a summary.
func (run *episodeRun) unsentEntries() []PendingAlert {
	run.t.Helper()
	store, _ := storage.AWSIssuesOf(run.provider)
	records, err := store.AWSIssues(context.Background(), run.scopes[len(run.scopes)-1], storage.AWSIssueQuery{})
	if err != nil {
		run.t.Fatal(err)
	}
	var held []PendingAlert
	for _, record := range records {
		issue, err := FromRecord(record)
		if err != nil {
			run.t.Fatal(err)
		}
		if issue.Alerted == nil {
			continue
		}
		for _, entry := range issue.Alerted.Pending {
			if entry.Kind == AlertFirstRead && entry.Group == firstReadUnsent {
				held = append(held, entry)
			}
		}
	}
	return held
}

// expect checks what was sent so far: the summaries, each by the issues
// it holds per account, the alerts sent alone and the pages.
func (run *episodeRun) expect(when string, summaries []map[string]int, alerts, pages int) {
	run.t.Helper()
	got, sentAlone, paged := run.sent()
	if len(got) != len(summaries) || sentAlone != alerts || paged != pages {
		run.t.Fatalf("%s: %d summaries, %d alerts, %d pages; want %d, %d, %d", when, len(got), sentAlone, paged, len(summaries), alerts, pages)
	}
	for index, want := range summaries {
		if accounts := summaryAccounts(got[index]); !maps.Equal(accounts, want) {
			run.t.Fatalf("%s: summary %d holds %v; want %v", when, index+1, accounts, want)
		}
	}
}

// refuse records the rule's read as refused on the account now.
func (run *episodeRun) refuse(account string) {
	run.source.gap(account, model.Gap{Region: "eu-west-1", Service: "s3", Reason: model.GapDenied})
}

// One table over every way a first read starts and ends. Each case ends
// with the same check: well past every cap, nothing more is sent and no
// issue still waits in a summary.
func TestFirstReadEpisodes(t *testing.T) {
	licensed := tenancy.NewOrgScope("licensed-org", tenancy.DefaultOrgID)
	grant := func(restart bool, granted ...string) func(*episodeRun) {
		return func(run *episodeRun) {
			run.start(tenancy.DefaultOrgScope())
			for _, account := range grantAccounts {
				run.source.begin(account, run.now.Now())
				run.refuse(account)
				run.source.finish(account)
			}
			run.evaluate()
			run.expect("the first collection with the read refused", nil, 0, 0)
			run.now.Add(10 * time.Minute)
			if restart {
				run.start(tenancy.DefaultOrgScope())
			}
			for step, account := range grantAccounts {
				run.now.Add(40 * time.Second)
				if slices.Contains(granted, account) {
					run.source.readBuckets(account, "granted-"+account)
				} else {
					run.refuse(account)
				}
				run.evaluate()
				if step < len(grantAccounts)-1 {
					run.expect(account+" read again, the others not yet", nil, 0, 0)
				}
			}
		}
	}
	for _, tc := range []struct {
		name     string
		accounts []string
		run      func(*episodeRun)
		want     []map[string]int
		alerts   int
		pages    int
	}{{
		name:     "initial collection",
		accounts: estateAccounts,
		run: func(run *episodeRun) {
			run.start(tenancy.DefaultOrgScope())
			for _, account := range estateAccounts {
				run.source.begin(account, run.now.Now())
				run.source.readBuckets(account, "found-"+account)
				run.source.finish(account)
			}
			run.evaluate()
			run.expect("the first evaluation", []map[string]int{{estateAccounts[0]: 1, estateAccounts[1]: 1, estateAccounts[2]: 1, estateAccounts[3]: 1}}, 0, 0)
			run.now.Add(5 * time.Minute)
			run.source.add(estateAccounts[0], "eu-west-1", "new-after-the-summary")
			run.evaluate()
		},
		want:   []map[string]int{{estateAccounts[0]: 1, estateAccounts[1]: 1, estateAccounts[2]: 1, estateAccounts[3]: 1}},
		alerts: 1, pages: 1,
	}, {
		name:     "licence during the first read",
		accounts: estateAccounts[:1],
		run: func(run *episodeRun) {
			a := estateAccounts[0]
			run.start(tenancy.DefaultOrgScope())
			run.source.begin(a, run.now.Now())
			run.source.readBuckets(a, "a-1")
			run.evaluate()
			run.expect("the first read still collecting", nil, 0, 0)
			run.now.Add(2 * time.Minute)
			run.start(licensed)
			run.now.Add(3 * time.Minute)
			for _, name := range []string{"a-2", "a-3", "a-4"} {
				run.source.add(a, "eu-west-1", name)
			}
			run.evaluate()
			run.expect("more of the same first read, licensed", nil, 0, 0)
			run.now.Add(10 * time.Minute)
			run.source.finish(a)
			run.evaluate()
		},
		want: []map[string]int{{estateAccounts[0]: 4}},
	}, {
		name:     "licence after the summary",
		accounts: estateAccounts[:1],
		run: func(run *episodeRun) {
			a := estateAccounts[0]
			run.start(tenancy.DefaultOrgScope())
			firstRead := run.now.Now()
			run.source.begin(a, firstRead)
			run.source.readBuckets(a, "a-1")
			run.source.finish(a)
			run.evaluate()
			run.now.Add(2 * time.Minute)
			run.start(licensed)
			// The licensed collectors have units no organization has read
			// yet: the account reads as collecting since the first read.
			run.source.begin(a, firstRead)
			run.evaluate()
			run.now.Add(5 * time.Minute)
			run.source.add(a, "eu-west-1", "a-new-critical")
			run.evaluate()
			run.expect("a new critical after licensing", []map[string]int{{a: 1}}, 1, 1)
			run.source.finish(a)
		},
		want:   []map[string]int{{estateAccounts[0]: 1}},
		alerts: 1, pages: 1,
	}, {
		name:     "grant with a restart",
		accounts: grantAccounts,
		run:      grant(true, grantAccounts...),
		want:     []map[string]int{{grantAccounts[0]: 1, grantAccounts[1]: 1, grantAccounts[2]: 1}},
	}, {
		name:     "grant without a restart",
		accounts: grantAccounts,
		run:      grant(false, grantAccounts...),
		want:     []map[string]int{{grantAccounts[0]: 1, grantAccounts[1]: 1, grantAccounts[2]: 1}},
	}, {
		name:     "refusal from before the grant, tried again after it",
		accounts: grantAccounts,
		run: func(run *episodeRun) {
			grant(false, grantAccounts[:2]...)(run)
			run.expect("the third account refused again", []map[string]int{{grantAccounts[0]: 1, grantAccounts[1]: 1}}, 0, 0)
		},
		want: []map[string]int{{grantAccounts[0]: 1, grantAccounts[1]: 1}},
	}, {
		name:     "refusal from before the grant, not tried again",
		accounts: grantAccounts,
		run: func(run *episodeRun) {
			a, b := grantAccounts[0], grantAccounts[1]
			run.start(tenancy.DefaultOrgScope())
			for _, account := range grantAccounts {
				run.source.begin(account, run.now.Now())
				run.refuse(account)
				run.source.finish(account)
			}
			run.evaluate()
			run.now.Add(10 * time.Minute)
			granted := run.now.Now()
			run.source.readBuckets(a, "granted-a")
			run.evaluate()
			run.now.Add(time.Minute)
			run.source.readBuckets(b, "granted-b")
			run.evaluate()
			// Each account's episode goes out at its own cap; the second
			// began a minute after the first.
			run.now.Add(granted.Add(FirstReadSettle - time.Second).Sub(run.now.Now()))
			run.evaluate()
			run.expect("before the first episode's cap", nil, 0, 0)
			run.now.Add(time.Second)
			run.evaluate()
			run.expect("at the first episode's cap", []map[string]int{{a: 1}}, 0, 0)
			run.now.Add(time.Minute)
			run.evaluate()
		},
		want: []map[string]int{{grantAccounts[0]: 1}, {grantAccounts[1]: 1}},
	}, {
		name:     "refusal early in the first read, every account finished before the first evaluation",
		accounts: estateAccounts,
		run: func(run *episodeRun) {
			run.start(tenancy.DefaultOrgScope())
			for _, account := range estateAccounts {
				run.source.begin(account, run.now.Now())
			}
			run.now.Add(time.Minute)
			run.refuse(estateAccounts[3])
			run.source.finish(estateAccounts[3])
			run.now.Add(2 * time.Minute)
			for _, account := range estateAccounts[:3] {
				run.source.readBuckets(account, "found-"+account)
				run.source.finish(account)
			}
			run.evaluate()
			run.expect("the first evaluation", []map[string]int{{estateAccounts[0]: 1, estateAccounts[1]: 1, estateAccounts[2]: 1}}, 0, 0)
		},
		want: []map[string]int{{estateAccounts[0]: 1, estateAccounts[1]: 1, estateAccounts[2]: 1}},
	}, {
		name:     "a new Region's first read while another rule's critical opens",
		accounts: estateAccounts[:1],
		run: func(run *episodeRun) {
			a := estateAccounts[0]
			run.start(tenancy.DefaultOrgScope())
			run.source.begin(a, run.now.Now())
			run.source.read(a, "ec2", "eu-west-1", ReadOK)
			run.source.readBuckets(a, "a-1")
			run.source.finish(a)
			run.evaluate()
			run.now.Add(time.Hour)
			run.source.read(a, "s3", "us-east-1", ReadOK)
			run.source.add(a, "us-east-1", "a-new-region")
			run.source.instanceDown(a, "eu-west-1", "web-1")
			run.evaluate()
			run.expect("the new Region and the outage in the same evaluation", []map[string]int{{a: 1}, {a: 1}}, 1, 1)
		},
		want:   []map[string]int{{estateAccounts[0]: 1}, {estateAccounts[0]: 1}},
		alerts: 1, pages: 1,
	}, {
		name:     "restart during the first read",
		accounts: estateAccounts[:2],
		run: func(run *episodeRun) {
			a, b := estateAccounts[0], estateAccounts[1]
			run.start(tenancy.DefaultOrgScope())
			run.source.begin(a, run.now.Now())
			run.source.begin(b, run.now.Now())
			run.source.readBuckets(a, "a-1")
			run.evaluate()
			run.expect("both accounts still collecting", nil, 0, 0)
			run.now.Add(5 * time.Minute)
			run.start(tenancy.DefaultOrgScope())
			// More of the first account's first read, after the restart.
			run.source.add(a, "eu-west-1", "a-2")
			run.source.readBuckets(b, "b-1")
			run.evaluate()
			run.expect("after the restart, still collecting", nil, 0, 0)
			run.now.Add(time.Minute)
			run.source.finish(a)
			run.source.finish(b)
			run.evaluate()
		},
		want: []map[string]int{{estateAccounts[0]: 2, estateAccounts[1]: 1}},
	}, {
		name:     "a grant picked up 13 minutes apart",
		accounts: estateAccounts,
		run: func(run *episodeRun) {
			run.start(tenancy.DefaultOrgScope())
			for _, account := range estateAccounts {
				run.source.begin(account, run.now.Now())
				run.source.finish(account)
			}
			run.evaluate()
			run.now.Add(31 * time.Minute)
			run.evaluate()
			base := run.now.Now()
			var want []map[string]int
			for minute := 1; minute <= 60; minute++ {
				run.now.Add(time.Minute)
				if (minute-1)%13 == 0 && minute <= 40 {
					account := estateAccounts[(minute-1)/13]
					run.source.readBuckets(account, "granted-"+account)
				}
				switch minute {
				case 16:
					// In the evaluation that takes the first account's
					// episode past its cap: it pages, it is not folded.
					run.source.add(estateAccounts[0], "eu-west-1", "outage-at-the-cap")
				case 30:
					run.source.add(estateAccounts[0], "eu-west-1", "outage-after-the-cap")
				}
				run.evaluate()
				// The first two accounts' episodes go out at their caps, 15
				// minutes after each picked the grant up. When the last
				// account picks it up every account has assessed the rule,
				// so the two open episodes settle and go out together.
				switch minute {
				case 16:
					want = append(want, map[string]int{estateAccounts[0]: 1})
				case 29:
					want = append(want, map[string]int{estateAccounts[1]: 1})
				case 40:
					want = append(want, map[string]int{estateAccounts[2]: 1, estateAccounts[3]: 1})
				}
				pages := 0
				if minute >= 16 {
					pages++
				}
				if minute >= 30 {
					pages++
				}
				run.expect("+"+run.now.Now().Sub(base).String(), want, pages, pages)
			}
		},
		want:   []map[string]int{{estateAccounts[0]: 1}, {estateAccounts[1]: 1}, {estateAccounts[2]: 1, estateAccounts[3]: 1}},
		alerts: 2, pages: 2,
	}, {
		name:     "an account settled while another still collects",
		accounts: estateAccounts[:2],
		run: func(run *episodeRun) {
			a, b := estateAccounts[0], estateAccounts[1]
			run.start(tenancy.DefaultOrgScope())
			run.source.begin(a, run.now.Now())
			run.source.begin(b, run.now.Now())
			run.source.readBuckets(a, "a-1")
			run.source.finish(a)
			// The second account has read the rule's input and found
			// nothing, but other reads of its first collection go on.
			run.source.read(b, "s3", "eu-west-1", ReadOK)
			run.evaluate()
			run.expect("the second account still collecting", nil, 0, 0)
			run.now.Add(5 * time.Minute)
			run.source.add(a, "eu-west-1", "a-new-outage")
			run.evaluate()
			run.expect("a new outage in the settled account", nil, 1, 1)
			run.now.Add(time.Minute)
			run.source.finish(b)
			run.evaluate()
		},
		want:   []map[string]int{{estateAccounts[0]: 1}},
		alerts: 1, pages: 1,
	}, {
		name:     "an existing critical found 20 minutes into a slow first collection",
		accounts: estateAccounts[:1],
		run: func(run *episodeRun) {
			a := estateAccounts[0]
			run.start(tenancy.DefaultOrgScope())
			run.source.begin(a, run.now.Now())
			run.source.readBuckets(a, "a-1")
			run.evaluate()
			run.expect("the first issue held", nil, 0, 0)
			// Still the same first collection: the initial episode holds
			// for 30 minutes from its start, not 15 from its first issue.
			run.now.Add(20 * time.Minute)
			run.source.add(a, "eu-west-1", "a-critical")
			run.evaluate()
			run.expect("a critical 20 minutes in, still collecting", nil, 0, 0)
			run.now.Add(5 * time.Minute)
			run.source.finish(a)
			run.evaluate()
		},
		want: []map[string]int{{estateAccounts[0]: 2}},
	}, {
		name:     "accounts connected one after another under a policy that refuses a read",
		accounts: estateAccounts,
		run: func(run *episodeRun) {
			// The first account's bucket read is refused while it collects;
			// it finds a down instance. The others connect 40 seconds
			// apart, after that refusal, while the first collections are
			// still going, and find one public bucket each. The server
			// keeps running; nobody reads the refused bucket list again.
			first := estateAccounts[0]
			run.connected.set(first)
			run.start(tenancy.DefaultOrgScope())
			run.source.begin(first, run.now.Now())
			run.source.read(first, "ec2", "eu-west-1", ReadOK)
			run.source.instanceDown(first, "eu-west-1", "web-1")
			run.now.Add(10 * time.Second)
			run.refuse(first)
			run.evaluate()
			for index, account := range estateAccounts[1:] {
				run.now.Add(40 * time.Second)
				run.connected.set(estateAccounts[:index+2]...)
				run.source.begin(account, run.now.Now())
				run.source.read(account, "ec2", "eu-west-1", ReadOK)
				run.source.readBuckets(account, "found-"+account)
				run.evaluate()
				run.expect(account+" connected, collections still going", nil, 0, 0)
			}
			run.now.Add(time.Minute)
			for _, account := range estateAccounts {
				run.source.finish(account)
			}
			run.evaluate()
			run.expect("every first collection finished", []map[string]int{
				{estateAccounts[0]: 1, estateAccounts[1]: 1, estateAccounts[2]: 1, estateAccounts[3]: 1}}, 0, 0)
		},
		want: []map[string]int{{estateAccounts[0]: 1, estateAccounts[1]: 1, estateAccounts[2]: 1, estateAccounts[3]: 1}},
	}, {
		name:     "a new account after the other account's initial episode was pruned",
		accounts: estateAccounts[:2],
		run:      newAccountAfterARefusal(true),
		want:     []map[string]int{{estateAccounts[0]: 1}, {estateAccounts[1]: 1}},
	}, {
		name:     "a new account after an upgrade, the other account connected before episodes existed",
		accounts: estateAccounts[:2],
		run:      newAccountAfterARefusal(false),
		// The first account's rules were assessed before the upgrade, so
		// its down instance is a new finding and pages.
		want:   []map[string]int{{estateAccounts[1]: 1}},
		alerts: 1, pages: 1,
	}, {
		name:     "a new account while the other account's grant is still settling",
		accounts: estateAccounts[:2],
		run: func(run *episodeRun) {
			// Account A was connected before episodes existed, and both its
			// reads are refused. An hour later a grant lets A read its
			// instances, which opens a later episode on A; A's bucket read
			// stays refused from before the grant. Account B connects at
			// the grant, reads its buckets but not yet its instances.
			a, b := estateAccounts[0], estateAccounts[1]
			run.connected.set(a)
			other := NewRegistry()
			if err := other.Register(&testRule{id: "other-rule", kind: KindSecurity, inputs: []Input{{Service: "iam"}}}); err != nil {
				run.t.Fatal(err)
			}
			assessedBefore(run.t, run.provider, tenancy.DefaultOrgScope(), other, a)
			run.start(tenancy.DefaultOrgScope())
			run.source.begin(a, run.now.Now())
			run.refuse(a)
			run.source.gap(a, model.Gap{Region: "eu-west-1", Service: "ec2", Reason: model.GapDenied})
			run.source.finish(a)
			run.evaluate()
			run.now.Add(time.Hour)
			grant := run.now.Now()
			run.connected.set(a, b)
			run.source.read(a, "ec2", "eu-west-1", ReadOK)
			run.source.instanceDown(a, "eu-west-1", "web-1")
			run.evaluate()
			run.expect("A picked up the grant, B not started", nil, 0, 0)
			run.now.Add(30 * time.Second)
			run.source.begin(b, run.now.Now())
			run.source.readBuckets(b, "found-b")
			run.source.finish(b)
			run.evaluate()
			// A's bucket refusal is from before its grant, which is still
			// settling, so it says nothing about B's rule: B's summary
			// waits. A's later episode waits for B to read its instances.
			run.expect("B's first read done", nil, 0, 0)
			for at := grant.Add(time.Minute); at.Before(grant.Add(FirstReadSettle)); at = at.Add(time.Minute) {
				run.now.Add(at.Sub(run.now.Now()))
				run.evaluate()
				run.expect("+"+at.Sub(grant).String()+" after the grant", nil, 0, 0)
			}
			// A's later episode reaches its cap and goes out alone; once it
			// has, nothing the user is doing lifts A's refusal any more and
			// B's summary goes out with the next evaluation.
			run.now.Add(grant.Add(FirstReadSettle).Sub(run.now.Now()))
			run.evaluate()
			run.expect("the grant's episode at its cap", []map[string]int{{a: 1}}, 0, 0)
			run.now.Add(time.Minute)
			run.evaluate()
		},
		want: []map[string]int{{estateAccounts[0]: 1}, {estateAccounts[1]: 1}},
	}, {
		name:     "cap reached",
		accounts: estateAccounts[:2],
		run: func(run *episodeRun) {
			a, b := estateAccounts[0], estateAccounts[1]
			run.start(tenancy.DefaultOrgScope())
			run.source.begin(a, run.now.Now())
			run.source.begin(b, run.now.Now())
			run.source.readBuckets(a, "a-1")
			run.source.finish(a)
			run.evaluate()
			run.now.Add(FirstReadHoldAtMost - time.Second)
			run.evaluate()
			run.expect("just before the cap", nil, 0, 0)
			run.now.Add(time.Second)
			run.evaluate()
		},
		want: []map[string]int{{estateAccounts[0]: 1}},
	}, {
		name:     "a first collection retried every evaluation is released 30 minutes after its first issue",
		accounts: estateAccounts[:1],
		run: func(run *episodeRun) {
			a := estateAccounts[0]
			run.start(tenancy.DefaultOrgScope())
			recorded := run.now.Now()
			run.source.begin(a, recorded)
			run.source.readBuckets(a, "a-1")
			run.evaluate()
			run.expect("the first issue, still collecting", nil, 0, 0)
			// Every evaluation finds units of the first collection tried
			// again and not done, so it begins again: its start never ages.
			// A second issue of the same first read comes 10 minutes in and
			// goes out with the first.
			for run.now.Now().Sub(recorded) < FirstReadHoldAtMost {
				run.now.Add(time.Minute)
				if run.now.Now().Sub(recorded) == 10*time.Minute {
					run.source.add(a, "eu-west-1", "a-2")
				}
				run.source.begin(a, run.now.Now())
				run.evaluate()
				if waited := run.now.Now().Sub(recorded); waited < FirstReadHoldAtMost {
					run.expect("+"+waited.String()+", still collecting", nil, 0, 0)
				}
			}
			run.expect("30 minutes after the first issue", []map[string]int{{a: 2}}, 0, 0)
		},
		want: []map[string]int{{estateAccounts[0]: 2}},
	}, {
		name:     "a later first read goes out 15 minutes after it began, however late its first issue",
		accounts: estateAccounts[:2],
		run: func(run *episodeRun) {
			a, b := estateAccounts[0], estateAccounts[1]
			run.start(tenancy.DefaultOrgScope())
			for _, account := range []string{a, b} {
				run.source.begin(account, run.now.Now())
				run.refuse(account)
				run.source.finish(account)
			}
			run.evaluate()
			run.expect("the first collection with the read refused", nil, 0, 0)
			// The first account picks a grant up: its next collection reads
			// the rule's input, finds nothing yet, and goes on reading. The
			// second account's refusal is from before the grant and is not
			// tried again, so the later episode waits for its cap.
			run.now.Add(10 * time.Minute)
			began := run.now.Now()
			run.source.begin(a, began)
			run.source.readBuckets(a)
			run.evaluate()
			run.expect("the grant picked up", nil, 0, 0)
			for run.now.Now().Sub(began) < FirstReadSettle {
				run.now.Add(time.Minute)
				since := run.now.Now().Sub(began)
				if since == FirstReadSettle-time.Minute {
					run.source.add(a, "eu-west-1", "a-late")
				}
				run.evaluate()
				if since == FirstReadSettle-time.Minute {
					// The collection ends right after the first issue.
					run.source.finish(a)
				}
				if since < FirstReadSettle {
					run.expect("+"+since.String()+" into the later first read", nil, 0, 0)
				}
			}
			run.expect("at the later episode's cap", []map[string]int{{a: 1}}, 0, 0)
		},
		want: []map[string]int{{estateAccounts[0]: 1}},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			run := newEpisodeRun(t, tc.accounts...)
			tc.run(run)
			run.expect("at the end", tc.want, tc.alerts, tc.pages)
			run.now.Add(FirstReadHoldAtMost + FirstReadSettle)
			run.evaluate()
			run.expect("past every cap", tc.want, tc.alerts, tc.pages)
			if held := run.unsent(); held != 0 {
				t.Fatalf("past every cap: %d issues still wait in a summary", held)
			}
		})
	}
}

// newAccountAfterARefusal connects a second account two hours after the
// first, whose bucket read is refused and has no initial episode on record:
// it was pruned after its summary went out, or, after an upgrade, the
// account was connected before episodes existed. Nothing the user did since
// lifts that refusal, so the new account's summary goes out once its own
// first read is done, not at its cap.
func newAccountAfterARefusal(pruned bool) func(*episodeRun) {
	return func(run *episodeRun) {
		a, b := estateAccounts[0], estateAccounts[1]
		run.connected.set(a)
		if !pruned {
			instances := NewRegistry()
			if err := instances.Register(instanceDownRule{}); err != nil {
				run.t.Fatal(err)
			}
			assessedBefore(run.t, run.provider, tenancy.DefaultOrgScope(), instances, a)
		}
		run.start(tenancy.DefaultOrgScope())
		run.source.begin(a, run.now.Now())
		run.source.read(a, "ec2", "eu-west-1", ReadOK)
		run.source.instanceDown(a, "eu-west-1", "web-1")
		run.refuse(a)
		run.source.finish(a)
		run.evaluate()
		run.now.Add(time.Hour)
		run.evaluate()
		if pruned {
			store, _ := storage.AWSIssuesOf(run.provider)
			if _, err := store.PruneAWSIssues(context.Background(), tenancy.DefaultOrgScope(), run.now.Now()); err != nil {
				run.t.Fatal(err)
			}
		}
		if episodes, err := mustIssueStore(run).AWSIssueEpisodes(context.Background(), tenancy.DefaultOrgScope(), a); err != nil || len(episodes) != 0 {
			run.t.Fatalf("setup: %s still has episodes %+v (%v)", a, episodes, err)
		}
		before, _, _ := run.sent()
		run.now.Add(time.Hour)
		run.connected.set(a, b)
		run.source.begin(b, run.now.Now())
		run.source.read(b, "ec2", "eu-west-1", ReadOK)
		run.source.readBuckets(b, "found-b")
		run.source.finish(b)
		run.evaluate()
		if after, _, _ := run.sent(); len(after) != len(before)+1 {
			run.t.Fatalf("the new account's first read done: %d summaries; want its summary at once", len(after)-len(before))
		}
	}
}

func mustIssueStore(run *episodeRun) storage.AWSIssueStore {
	store, ok := storage.AWSIssuesOf(run.provider)
	if !ok {
		run.t.Fatal("provider has no issue store")
	}
	return store
}
