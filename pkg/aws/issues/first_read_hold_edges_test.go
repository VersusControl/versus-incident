package issues

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// Edges of the first-read hold: an account that never starts, a pump
// whose evaluation could not read the collection progress, an account
// connected while the hold is open, and a process that stops between
// recording the summary and sending it.

// connectedSet is the connector's account list, changed while a test runs.
type connectedSet struct {
	mu       sync.Mutex
	accounts []string
}

func (set *connectedSet) set(accounts ...string) {
	set.mu.Lock()
	defer set.mu.Unlock()
	set.accounts = append([]string(nil), accounts...)
}

func (set *connectedSet) list(context.Context) ([]ConnectedAccount, error) {
	set.mu.Lock()
	defer set.mu.Unlock()
	return connectedOnly(set.accounts), nil
}

// flakyProgress is a collecting source whose progress read can fail.
type flakyProgress struct {
	*collectingSource
	mu   sync.Mutex
	fail bool
}

func (source *flakyProgress) Collection(ctx context.Context) ([]AccountCollection, error) {
	source.mu.Lock()
	fail := source.fail
	source.mu.Unlock()
	if fail {
		return nil, errors.New("unit states not readable")
	}
	return source.collectingSource.Collection(ctx)
}

// heldReplica is holdingReplica with the connected accounts taken from
// connected, and a sink of its own.
func heldReplica(t *testing.T, provider storage.Provider, source Source, now *clock, connected *connectedSet, sink *recordingSink) *alerting {
	t.Helper()
	scope := tenancy.DefaultOrgScope()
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

func requireHeld(t *testing.T, when string, replicas ...*alerting) {
	t.Helper()
	if summaries, pages := sentBy(replicas...); len(summaries) != 0 || pages != 0 {
		t.Fatalf("%s: %d summaries, %d pages; want the summary held and no page", when, len(summaries), pages)
	}
}

// A connected account whose first collection never even starts (no unit
// recorded, so no start time) holds the summary for at most the cap,
// counted from when the summary's first issue was held.
func TestFirstReadHoldReleasesWhenAnAccountNeverStarts(t *testing.T) {
	a, b := estateAccounts[0], estateAccounts[1]
	source := newCollectingSource(a, b)
	now := &clock{now: start}
	connected := &connectedSet{}
	connected.set(a, b)
	replica := heldReplica(t, storage.NewMemory(), source, now, connected, &recordingSink{})
	source.begin(a, now.Now())
	source.readBuckets(a, "a-1")
	source.finish(a)
	replica.evaluate(t)
	held := now.Now()
	for _, after := range []time.Duration{time.Minute, 20 * time.Minute, FirstReadHoldAtMost - time.Second} {
		now.Add(held.Add(after).Sub(now.Now()))
		replica.evaluate(t)
		requireHeld(t, after.String()+" after the first issue was held, the other account never started", replica)
	}
	now.Add(held.Add(FirstReadHoldAtMost).Sub(now.Now()))
	replica.evaluate(t)
	summaries, pages := sentBy(replica)
	if len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), map[string]int{a: 1}) {
		t.Fatalf("at the cap: %d summaries, %d pages; want one summary with %s's issue and no page", len(summaries), pages, a)
	}
}

// An evaluation that can't read the collection progress (a store read
// that fails once) knows nothing new about the first read: its pump keeps
// the summary held. The summary goes out once, when the last account
// finishes.
func TestFirstReadHoldSurvivesAFailedProgressRead(t *testing.T) {
	a, b := estateAccounts[0], estateAccounts[1]
	source := &flakyProgress{collectingSource: newCollectingSource(a, b)}
	now := &clock{now: start}
	connected := &connectedSet{}
	connected.set(a, b)
	replica := heldReplica(t, storage.NewMemory(), source, now, connected, &recordingSink{})
	source.begin(a, now.Now())
	source.begin(b, now.Now())
	source.readBuckets(a, "a-1")
	source.finish(a)
	replica.evaluate(t)
	requireHeld(t, "account b still reading", replica)

	now.Add(time.Minute)
	source.mu.Lock()
	source.fail = true
	source.mu.Unlock()
	replica.evaluate(t)
	requireHeld(t, "an evaluation that could not read the collection progress", replica)

	now.Add(time.Minute)
	source.mu.Lock()
	source.fail = false
	source.mu.Unlock()
	source.readBuckets(b, "b-1")
	source.finish(b)
	replica.evaluate(t)
	summaries, pages := sentBy(replica)
	if len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), map[string]int{a: 1, b: 1}) {
		t.Fatalf("after the last first sync: %d summaries, %d pages; want one summary with both accounts", len(summaries), pages)
	}
}

// An account connected while the summary is held joins the hold: the one
// summary waits for it and holds its issues too.
func TestAccountConnectedDuringAnOpenHoldJoinsIt(t *testing.T) {
	a, b, c := estateAccounts[0], estateAccounts[1], estateAccounts[2]
	source := newCollectingSource(a, b, c)
	now := &clock{now: start}
	connected := &connectedSet{}
	connected.set(a, b)
	replica := heldReplica(t, storage.NewMemory(), source, now, connected, &recordingSink{})
	source.begin(a, now.Now())
	source.begin(b, now.Now())
	source.readBuckets(a, "a-1")
	source.finish(a)
	replica.evaluate(t)
	requireHeld(t, "b still reading", replica)

	// c is connected; its sync has not started yet.
	now.Add(time.Minute)
	connected.set(a, b, c)
	source.readBuckets(b, "b-1")
	source.finish(b)
	replica.evaluate(t)
	requireHeld(t, "c connected, not started", replica)

	now.Add(time.Minute)
	source.begin(c, now.Now())
	source.readBuckets(c, "c-1", "c-2")
	replica.evaluate(t)
	requireHeld(t, "c read its buckets, still in its first collection", replica)

	now.Add(time.Minute)
	source.finish(c)
	replica.evaluate(t)
	summaries, pages := sentBy(replica)
	if len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), map[string]int{a: 1, b: 1, c: 2}) {
		t.Fatalf("after c finished: %d summaries, %d pages; want one summary with a, b and c's issues", len(summaries), pages)
	}
	now.Add(time.Minute)
	replica.evaluate(t)
	if summaries, pages := sentBy(replica); len(summaries) != 1 || pages != 0 {
		t.Fatalf("the next evaluation: %d summaries, %d pages; want the one summary", len(summaries), pages)
	}
}

// A process that stops after recording the released summary and before
// sending it: the next process sends it once, and nothing is sent twice
// or paged.
func TestFirstReadReleaseInterruptedSendsOnce(t *testing.T) {
	a, b := estateAccounts[0], estateAccounts[1]
	provider := storage.NewMemory()
	source := newCollectingSource(a, b)
	now := &clock{now: start}
	connected := &connectedSet{}
	connected.set(a, b)
	dying := heldReplica(t, provider, source, now, connected, &recordingSink{})
	source.begin(a, now.Now())
	source.begin(b, now.Now())
	source.readBuckets(a, "a-1")
	source.finish(a)
	dying.evaluate(t)
	requireHeld(t, "b still reading", dying)

	now.Add(time.Minute)
	source.readBuckets(b, "b-1")
	source.finish(b)
	dying.sink.dies = true
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the release did not reach the send")
			}
		}()
		_, _ = dying.evaluator.Evaluate(context.Background())
	}()
	dying.sink.dies = false
	requireHeld(t, "the process stopped before the send", dying)

	now.Add(time.Minute)
	restarted := heldReplica(t, provider, source, now, connected, &recordingSink{})
	restarted.evaluate(t)
	now.Add(time.Minute)
	restarted.evaluate(t)
	summaries, pages := sentBy(dying, restarted)
	if len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), map[string]int{a: 1, b: 1}) {
		t.Fatalf("after the restart: %d summaries, %d pages; want one summary with both accounts and no page", len(summaries), pages)
	}
}

// establishAlone connects account a alone, lets its first read finish and
// its first-read summary go out, then moves a day on.
func establishAlone(t *testing.T, a string, source *collectingSource, now *clock, connected *connectedSet) *alerting {
	t.Helper()
	connected.set(a)
	replica := heldReplica(t, storage.NewMemory(), source, now, connected, &recordingSink{})
	source.begin(a, now.Now())
	source.readBuckets(a, "a-1")
	source.finish(a)
	replica.evaluate(t)
	if summaries, pages := sentBy(replica); len(summaries) != 1 || pages != 0 {
		t.Fatalf("setup: %d summaries, %d pages; want the first-read summary only", len(summaries), pages)
	}
	now.Add(24 * time.Hour)
	replica.evaluate(t)
	return replica
}

// A new critical issue in a Region baselined a day ago pages at once, even
// while the first-read summary is held for another account that never
// started and holds a first-read issue from a Region of the same account
// read for the first time. Once that account has settled, a new opening in
// the new Region pages too: only its first read joins the summary, which
// goes out once the account that never started has been connected for the
// hold's cap.
func TestNewCriticalInAnEstablishedRegionPagesWhileAFirstReadIsHeld(t *testing.T) {
	a, b := estateAccounts[0], estateAccounts[1]
	source := newCollectingSource(a, b)
	now := &clock{now: start}
	connected := &connectedSet{}
	replica := establishAlone(t, a, source, now, connected)
	connected.set(a, b)
	replica.evaluate(t)

	source.read(a, "s3", "us-east-1", ReadOK)
	source.add(a, "us-east-1", "a-new-region")
	replica.evaluate(t)
	if summaries, pages := sentBy(replica); len(summaries) != 1 || pages != 0 {
		t.Fatalf("new Region read for the first time: %d summaries, %d pages; want its issue held and no page", len(summaries), pages)
	}

	now.Add(10 * time.Minute)
	source.add(a, "eu-west-1", "a-real-critical")
	source.add(a, "us-east-1", "a-new-region-later")
	replica.evaluate(t)
	summaries, pages := sentBy(replica)
	if len(summaries) != 1 || pages != 2 {
		t.Fatalf("new criticals after the account settled: %d summaries, %d pages; want 2 pages and the summary still held", len(summaries), pages)
	}

	now.Add(FirstReadHoldAtMost)
	replica.evaluate(t)
	summaries, pages = sentBy(replica)
	if len(summaries) != 2 || pages != 2 || !maps.Equal(summaryAccounts(summaries[1]), map[string]int{a: 1}) {
		t.Fatalf("after the cap: %d summaries, %d pages; want a second summary with the new Region's first-read issue and no new page", len(summaries), pages)
	}
	for _, alert := range summaries[1] {
		if alert.Issue.Region != "us-east-1" {
			t.Fatalf("the summary holds %s in %s; want only the new Region's issues", alert.Issue.Owner, alert.Issue.Region)
		}
	}
}

// A connected account whose first read never starts is pending for at
// most the hold's cap after its stored connect time: one added long ago no
// longer holds the summary as a collection would. Only the wait for other
// accounts to assess the rule remains, up to the initial episode's cap.
func TestAccountThatNeverStartedSettlesFromItsConnectTime(t *testing.T) {
	a, b := estateAccounts[0], estateAccounts[1]
	source := newCollectingSource(a, b)
	now := &clock{now: start}
	added := now.Now().Add(-FirstReadHoldAtMost)
	list := func(context.Context) ([]ConnectedAccount, error) {
		return []ConnectedAccount{{Account: a, ConnectedAt: now.Now()}, {Account: b, ConnectedAt: added}}, nil
	}
	sink := &recordingSink{}
	scope := tenancy.DefaultOrgScope()
	provider := storage.NewMemory()
	alerter, err := NewAlerter(provider, scope, sink, WithAlertClock(now.Now))
	if err != nil {
		t.Fatal(err)
	}
	evaluator, err := NewEvaluator(provider, scope, source, WithRules(severityRules()), WithClock(now.Now), WithConnectedAccounts(list),
		WithAfterEvaluate(func(ctx context.Context, report Report) { _ = alerter.Pump(ctx, report) }))
	if err != nil {
		t.Fatal(err)
	}
	replica := &alerting{evaluator: evaluator, alerter: alerter, sink: sink}
	source.begin(a, now.Now())
	source.readBuckets(a, "a-1")
	source.finish(a)
	replica.evaluate(t)
	requireHeld(t, "a's first read, waiting for b to assess the rule", replica)
	now.Add(FirstReadSettle)
	replica.evaluate(t)
	requireHeld(t, "a's initial episode within its cap", replica)
	now.Add(FirstReadHoldAtMost - FirstReadSettle)
	replica.evaluate(t)
	summaries, pages := sentBy(replica)
	if len(summaries) != 1 || pages != 0 || !maps.Equal(summaryAccounts(summaries[0]), map[string]int{a: 1}) {
		t.Fatalf("b connected long ago and never started: %d summaries, %d pages after %s; want a's summary", len(summaries), pages, FirstReadHoldAtMost)
	}
}

// A rule whose input is read for the whole account (the bucket list) is
// baselined for the whole account: a public bucket that first appears, a
// day after the account's first read, in a Region the account never reads
// on its own is a new issue and pages, not a first-read summary.
func TestGlobalInputFindingInAnUnreadRegionPages(t *testing.T) {
	a := estateAccounts[0]
	source := newCollectingSource(a)
	now := &clock{now: start}
	connected := &connectedSet{}
	connected.set(a)
	replica := heldReplica(t, storage.NewMemory(), source, now, connected, &recordingSink{})
	source.begin(a, now.Now())
	source.read(a, "s3", model.GlobalRegion, ReadOK)
	source.readBuckets(a, "a-1")
	source.finish(a)
	replica.evaluate(t)
	if summaries, pages := sentBy(replica); len(summaries) != 1 || pages != 0 {
		t.Fatalf("first read: %d summaries, %d pages; want the first-read summary only", len(summaries), pages)
	}
	now.Add(24 * time.Hour)
	replica.evaluate(t)
	source.add(a, "ap-south-1", "a-first-in-region")
	replica.evaluate(t)
	if summaries, pages := sentBy(replica); len(summaries) != 1 || pages != 1 {
		t.Fatalf("a new public bucket in a Region never read on its own: %d summaries, %d pages; want 1 page and no new summary", len(summaries), pages)
	}
}

// regionsSelected is a connector list whose accounts read only the given
// Regions, the shape the mount passes for an account with a Region
// selection. Regions are changed while a test runs.
type regionsSelected struct {
	mu      sync.Mutex
	regions map[string][]string
}

func (selected *regionsSelected) set(account string, regions ...string) {
	selected.mu.Lock()
	defer selected.mu.Unlock()
	if selected.regions == nil {
		selected.regions = map[string][]string{}
	}
	selected.regions[account] = regions
}

func (selected *regionsSelected) list(context.Context) ([]ConnectedAccount, error) {
	selected.mu.Lock()
	defer selected.mu.Unlock()
	var out []ConnectedAccount
	for account, regions := range selected.regions {
		out = append(out, ConnectedAccount{Account: account, Regions: slices.Clone(regions)})
	}
	return out, nil
}

// regionReplica is one process over the source with the accounts' Region
// selection.
func regionReplica(t *testing.T, source Source, now *clock, selected *regionsSelected) (*alerting, storage.Provider) {
	t.Helper()
	provider := storage.NewMemory()
	sink := &recordingSink{}
	alerter, err := NewAlerter(provider, tenancy.DefaultOrgScope(), sink, WithAlertClock(now.Now))
	if err != nil {
		t.Fatal(err)
	}
	evaluator, err := NewEvaluator(provider, tenancy.DefaultOrgScope(), source, WithRules(severityRules()), WithClock(now.Now),
		WithConnectedAccounts(selected.list), WithAfterEvaluate(func(ctx context.Context, report Report) { _ = alerter.Pump(ctx, report) }))
	if err != nil {
		t.Fatal(err)
	}
	return &alerting{evaluator: evaluator, alerter: alerter, sink: sink}, provider
}

// openIn lists the account's open issues in region.
func openIn(t *testing.T, provider storage.Provider, account, region string) int {
	t.Helper()
	records, err := provider.(storage.AWSIssueStore).AWSIssues(context.Background(), tenancy.DefaultOrgScope(), storage.AWSIssueQuery{AccountID: account})
	if err != nil {
		t.Fatal(err)
	}
	open := 0
	for _, record := range records {
		if record.Region == region && State(record.State).Active() {
			open++
		}
	}
	return open
}

// An account that reads only eu-west-1: a public bucket in ap-south-1
// comes from the account-wide bucket list, so the Region selection never
// removes it. It opens and pages once, stays open over five evaluations,
// and a second bucket there opens and pages too.
func TestGlobalInputFindingOutsideTheRegionSelectionStaysOpen(t *testing.T) {
	a := estateAccounts[0]
	source := newCollectingSource(a)
	now := &clock{now: start}
	selected := &regionsSelected{}
	selected.set(a, "eu-west-1")
	replica, provider := regionReplica(t, source, now, selected)
	source.begin(a, now.Now())
	source.read(a, "s3", model.GlobalRegion, ReadOK)
	source.readBuckets(a, "a-1")
	source.finish(a)
	replica.evaluate(t)
	now.Add(24 * time.Hour)
	replica.evaluate(t)

	source.add(a, "ap-south-1", "a-outside")
	for cycle := range 5 {
		now.Add(10 * time.Minute)
		replica.evaluate(t)
		if summaries, pages := sentBy(replica); len(summaries) != 1 || pages != 1 || openIn(t, provider, a, "ap-south-1") != 1 {
			t.Fatalf("evaluation %d after the bucket in ap-south-1: %d summaries, %d pages, %d open there; want 1 page and the issue open",
				cycle+1, len(summaries), pages, openIn(t, provider, a, "ap-south-1"))
		}
	}
	source.add(a, "ap-south-1", "a-outside-2")
	now.Add(10 * time.Minute)
	replica.evaluate(t)
	if summaries, pages := sentBy(replica); len(summaries) != 1 || pages != 2 || openIn(t, provider, a, "ap-south-1") != 2 {
		t.Fatalf("a second bucket in ap-south-1: %d summaries, %d pages, %d open there; want a second page and both open",
			len(summaries), pages, openIn(t, provider, a, "ap-south-1"))
	}
}

// A Region the account read on its own, then took out of its selection:
// the rule read it there, so its issues there resolve as no longer read.
func TestRemovingASelectedRegionResolvesItsRegionalIssues(t *testing.T) {
	a := estateAccounts[0]
	source := newCollectingSource(a)
	now := &clock{now: start}
	selected := &regionsSelected{}
	selected.set(a, "eu-west-1", "us-east-1")
	replica, provider := regionReplica(t, source, now, selected)
	source.begin(a, now.Now())
	source.read(a, "s3", "us-east-1", ReadOK)
	source.readBuckets(a, "a-1")
	source.add(a, "us-east-1", "a-east")
	source.finish(a)
	replica.evaluate(t)
	if openIn(t, provider, a, "us-east-1") != 1 {
		t.Fatalf("setup: %d open in us-east-1; want the bucket there open", openIn(t, provider, a, "us-east-1"))
	}
	now.Add(time.Hour)
	selected.set(a, "eu-west-1")
	replica.evaluate(t)
	if open := openIn(t, provider, a, "us-east-1"); open != 0 || openIn(t, provider, a, "eu-west-1") != 1 {
		t.Fatalf("us-east-1 taken out of the selection: %d open there, %d in eu-west-1; want it resolved and eu-west-1 kept",
			open, openIn(t, provider, a, "eu-west-1"))
	}
}

// severityBuckets sets an account's public buckets, all read now, each
// with its severity.
func severityBuckets(source *collectingSource, account string, buckets map[string]Severity) {
	names := make([]string, 0, len(buckets))
	for name := range buckets {
		names = append(names, name)
	}
	slices.Sort(names)
	source.readBuckets(account, names...)
	source.mu.Lock()
	defer source.mu.Unlock()
	for index := range source.fakeSource.buckets[account] {
		resource := &source.fakeSource.buckets[account][index]
		resource.Tags["severity"] = string(buckets[resource.Name])
	}
}

// A replica whose process stops after its evaluation committed and before
// its alert pump ran leaves the issues it opened with nothing recorded.
// Another replica's summary still names every one of them, the medium and
// low ones as well as the critical and high: every issue that existed at
// first read is in the one summary. The shape is the real run's: four
// accounts' 32 issues summarised by one replica, and the data account's
// first batch of 6 medium and low issues opened by the replica that was
// killed.
func TestFirstReadSummaryNamesIssuesOpenedBeforeAKill(t *testing.T) {
	for _, set := range replicaBackends(t) {
		t.Run(set.name, func(t *testing.T) {
			scope := tenancy.NewOrgScope(uniqueOrg("killed"))
			accounts := estateAccounts
			source := newCollectingSource(accounts...)
			now := &clock{now: start}
			source.clock = now.Now
			connected := func(context.Context) ([]ConnectedAccount, error) { return connectedOnly(accounts), nil }
			survivor := &recordingSink{}
			alerter, err := NewAlerter(set.b, scope, survivor, WithAlertClock(now.Now))
			if err != nil {
				t.Fatal(err)
			}
			pumping, err := NewEvaluator(set.b, scope, source, WithRules(severityRules()), WithClock(now.Now), WithConnectedAccounts(connected),
				WithAfterEvaluate(func(ctx context.Context, report Report) { _ = alerter.Pump(ctx, report) }))
			if err != nil {
				t.Fatal(err)
			}
			// The killed replica commits its evaluation; its pump never runs.
			killed, err := NewEvaluator(set.a, scope, source, WithRules(severityRules()), WithClock(now.Now), WithConnectedAccounts(connected))
			if err != nil {
				t.Fatal(err)
			}
			evaluate := func(evaluator *Evaluator) {
				t.Helper()
				if _, err := evaluator.Evaluate(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			severities := []Severity{SeverityCritical, SeverityHigh, SeverityMedium}
			estate := map[string]map[string]Severity{}
			for index, account := range accounts[:3] {
				estate[account] = map[string]Severity{}
				for item := range []int{7, 10, 12}[index] {
					estate[account][fmt.Sprintf("a%d-%02d", index, item)] = severities[item%3]
				}
			}
			for _, account := range accounts {
				source.begin(account, now.Now())
			}
			for _, account := range accounts[:3] {
				severityBuckets(source, account, estate[account])
			}
			evaluate(pumping)
			now.Add(time.Minute)
			// The data account's first batch: medium and low issues the
			// killed replica opens just before it stops.
			data := map[string]Severity{"d-volume-1": SeverityMedium, "d-volume-2": SeverityMedium, "d-endpoint": SeverityMedium,
				"d-trust-1": SeverityMedium, "d-trust-2": SeverityMedium, "d-stack": SeverityLow}
			severityBuckets(source, accounts[3], data)
			evaluate(killed)
			now.Add(time.Minute)
			for name, severity := range map[string]Severity{"d-critical-1": SeverityCritical, "d-critical-2": SeverityCritical, "d-high": SeverityHigh} {
				data[name] = severity
			}
			severityBuckets(source, accounts[3], data)
			evaluate(pumping)
			now.Add(time.Minute)
			for _, account := range accounts {
				source.finish(account)
			}
			for range 3 {
				evaluate(pumping)
				now.Add(time.Minute)
			}
			store, _ := storage.AWSIssuesOf(set.b)
			records, err := store.AWSIssues(context.Background(), scope, storage.AWSIssueQuery{})
			if err != nil {
				t.Fatal(err)
			}
			summaries := survivor.summaries()
			named := 0
			for _, summary := range summaries {
				named += len(summary)
			}
			alerts, digests := survivor.alerts()
			if len(records) != 38 || len(summaries) != 1 || named != 38 || len(alerts)+len(digests) != 0 {
				t.Fatalf("%d issues opened; %d summaries naming %d issues, %d alerts, %d digests; want 38 issues all named in one summary, no page",
					len(records), len(summaries), named, len(alerts), len(digests))
			}
		})
	}
}
