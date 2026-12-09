package issues

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// estateAccounts are four accounts connected together.
var estateAccounts = []string{"123400000011", "123400000012", "123400000013", "123400000014"}

// collectingSource is a fakeSource that also says how far each account's
// first collection has come, the way the collectors' unit states do. An
// account it has no progress for has not started.
type collectingSource struct {
	*fakeSource
	mu       sync.Mutex
	progress map[string]AccountCollection
}

func newCollectingSource(accounts ...string) *collectingSource {
	source := &collectingSource{fakeSource: newFakeSource(accounts...), progress: map[string]AccountCollection{}}
	for _, account := range accounts {
		// Nothing of the account is read before its first sync.
		source.read(account, "s3", "eu-west-1", ReadNotRead)
	}
	return source
}

func (source *collectingSource) Collection(context.Context) ([]AccountCollection, error) {
	source.mu.Lock()
	defer source.mu.Unlock()
	out := make([]AccountCollection, 0, len(source.progress))
	for _, entry := range source.progress {
		out = append(out, entry)
	}
	return out, nil
}

// begin starts the account's first sync at.
func (source *collectingSource) begin(account string, at time.Time) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.progress[account] = AccountCollection{Account: account, Pending: true, StartedAt: at}
}

// readBuckets commits the account's bucket read with its public buckets,
// each critical; the account's first collection may still be running.
func (source *collectingSource) readBuckets(account string, names ...string) {
	source.read(account, "s3", "eu-west-1", ReadOK)
	source.public(account, "1", names...)
}

// finish ends the account's first collection: every unit has read once.
func (source *collectingSource) finish(account string) {
	source.mu.Lock()
	defer source.mu.Unlock()
	entry := source.progress[account]
	entry.Pending = false
	source.progress[account] = entry
}

// holdingReplica is one process over provider with the estate connected
// and no earlier assessment.
func holdingReplica(t *testing.T, provider storage.Provider, scope tenancy.OrgScope, source Source, now *clock) *alerting {
	t.Helper()
	sink := &recordingSink{}
	alerter, err := NewAlerter(provider, scope, sink, WithAlertClock(now.Now))
	if err != nil {
		t.Fatal(err)
	}
	connected := func(context.Context) ([]ConnectedAccount, error) { return connectedOnly(estateAccounts), nil }
	evaluator, err := NewEvaluator(provider, scope, source, WithRules(severityRules()), WithClock(now.Now), WithConnectedAccounts(connected),
		WithAfterEvaluate(func(ctx context.Context, report Report) { _ = alerter.Pump(ctx, report) }))
	if err != nil {
		t.Fatal(err)
	}
	return &alerting{evaluator: evaluator, alerter: alerter, sink: sink}
}

// sent counts what the sinks sent: first-read summaries, and alerts and
// digests, each of which pages.
func sentBy(replicas ...*alerting) (summaries [][]Alert, pages int) {
	for _, replica := range replicas {
		summaries = append(summaries, replica.sink.summaries()...)
		alerts, digests := replica.sink.alerts()
		pages += len(alerts) + len(digests)
	}
	return summaries, pages
}

// summaryAccounts lists the accounts a summary names, each once, and how
// many issues it holds for each.
func summaryAccounts(summary []Alert) map[string]int {
	out := map[string]int{}
	for _, alert := range summary {
		out[alert.Issue.Account]++
	}
	return out
}

// connectEstate walks four accounts connected together through their
// first syncs, which finish one after another, a minute apart; each step
// evaluates on the replica next picks. The first account's sync finds an
// issue that opens on a later evaluation while it still reads. Nothing is
// sent until the last account finishes, and then one summary holds every
// account's issues.
func connectEstate(t *testing.T, source *collectingSource, now *clock, next func(step int) *alerting, all func() []*alerting) {
	t.Helper()
	for _, account := range estateAccounts[:3] {
		source.begin(account, now.Now())
	}
	// The fourth account's sync has not started: it is connected and has
	// nothing recorded yet.
	steps := []func(){
		func() { source.readBuckets(estateAccounts[0], "a-1", "a-2") },
		func() {
			// Found after the account's own baseline, while it still
			// reads: still part of the first read.
			source.add(estateAccounts[0], "eu-west-1", "a-3")
			source.readBuckets(estateAccounts[1], "b-1")
			source.begin(estateAccounts[3], now.Now())
		},
		func() {
			source.finish(estateAccounts[0])
			source.finish(estateAccounts[1])
			source.readBuckets(estateAccounts[2], "c-1", "c-2", "c-3")
		},
		func() {
			source.finish(estateAccounts[2])
			source.readBuckets(estateAccounts[3], "d-1")
		},
	}
	for step, change := range steps {
		change()
		next(step).evaluate(t)
		now.Add(time.Minute)
		if summaries, pages := sentBy(all()...); len(summaries) != 0 || pages != 0 {
			t.Fatalf("step %d, with an account still in its first collection: %d summaries, %d pages; want none", step, len(summaries), pages)
		}
	}
	source.finish(estateAccounts[3])
	next(len(steps)).evaluate(t)
	summaries, pages := sentBy(all()...)
	if len(summaries) != 1 || pages != 0 {
		t.Fatalf("after the last first sync: %d summaries, %d pages; want 1 summary and no page", len(summaries), pages)
	}
	want := map[string]int{estateAccounts[0]: 3, estateAccounts[1]: 1, estateAccounts[2]: 3, estateAccounts[3]: 1}
	if got := summaryAccounts(summaries[0]); !maps.Equal(got, want) {
		t.Fatalf("summary issues per account = %v; want %v", got, want)
	}
	for range 2 {
		now.Add(time.Minute)
		next(len(steps) + 1).evaluate(t)
	}
	if summaries, pages := sentBy(all()...); len(summaries) != 1 || pages != 0 {
		t.Fatalf("quiet evaluations after the summary: %d summaries, %d pages; want the one summary", len(summaries), pages)
	}
}

// Four accounts connected together, whose first syncs finish one after
// another, send one first-read summary with every account's issues and
// page nobody; an issue that opens after the summary alerts as usual.
func TestFirstReadSummaryWaitsForEveryConnectedAccount(t *testing.T) {
	for name, provider := range singleReplicaBackends(t) {
		t.Run(name, func(t *testing.T) {
			source := newCollectingSource(estateAccounts...)
			now := &clock{now: start}
			replica := holdingReplica(t, provider, tenancy.DefaultOrgScope(), source, now)
			connectEstate(t, source, now, func(int) *alerting { return replica }, func() []*alerting { return []*alerting{replica} })

			now.Add(time.Minute)
			source.add(estateAccounts[1], "eu-west-1", "b-new")
			replica.evaluate(t)
			alerts, digests := replica.sink.alerts()
			if len(alerts) != 1 || len(digests) != 0 || alerts[0].Kind != AlertOpened || alerts[0].Issue.Owner != "arn:aws:s3:::b-new" {
				t.Fatalf("after a new issue: alerts %+v, %d digests; want one opened alert for it", alerts, len(digests))
			}
			if len(replica.sink.summaries()) != 1 {
				t.Fatalf("an issue that opened after the summary went into another summary")
			}
		})
	}
}

// One account whose first collection never finishes holds the summary
// back for at most the cap: it goes out with the other accounts' issues
// 30 minutes after that account started reading, and nobody is paged.
func TestFirstReadSummaryGoesOutAtTheCap(t *testing.T) {
	source := newCollectingSource(estateAccounts...)
	now := &clock{now: start}
	replica := holdingReplica(t, storage.NewMemory(), tenancy.DefaultOrgScope(), source, now)
	for _, account := range estateAccounts {
		source.begin(account, start)
	}
	now.Add(time.Minute)
	for index, account := range estateAccounts[:3] {
		source.readBuckets(account, "bucket-"+account)
		source.finish(account)
		if index == 0 {
			replica.evaluate(t)
		}
	}
	for _, at := range []time.Duration{2 * time.Minute, 15 * time.Minute, FirstReadHoldAtMost - time.Second} {
		now.Add(start.Add(at).Sub(now.Now()))
		replica.evaluate(t)
		if summaries, pages := sentBy(replica); len(summaries) != 0 || pages != 0 {
			t.Fatalf("%s after the stuck account started: %d summaries, %d pages; want the summary held", at, len(summaries), pages)
		}
	}
	now.Add(start.Add(FirstReadHoldAtMost).Sub(now.Now()))
	replica.evaluate(t)
	summaries, pages := sentBy(replica)
	if len(summaries) != 1 || pages != 0 {
		t.Fatalf("at the cap: %d summaries, %d pages; want 1 summary and no page", len(summaries), pages)
	}
	want := map[string]int{estateAccounts[0]: 1, estateAccounts[1]: 1, estateAccounts[2]: 1}
	if got := summaryAccounts(summaries[0]); !maps.Equal(got, want) {
		t.Fatalf("summary issues per account = %v; want %v", got, want)
	}
	now.Add(time.Minute)
	replica.evaluate(t)
	if summaries, pages := sentBy(replica); len(summaries) != 1 || pages != 0 {
		t.Fatalf("after the cap: %d summaries, %d pages; want the one summary", len(summaries), pages)
	}
}

// A process that restarts while the summary is held, and two replicas
// that take turns evaluating, still send one summary between them: the
// hold is read from what is stored, not kept in a process.
func TestFirstReadHoldSurvivesRestartAndReplicas(t *testing.T) {
	for _, set := range replicaBackends(t) {
		t.Run(set.name+"/restart", func(t *testing.T) {
			scope := tenancy.NewOrgScope(uniqueOrg("first-read-restart"))
			source := newCollectingSource(estateAccounts...)
			now := &clock{now: start}
			before := holdingReplica(t, set.a, scope, source, now)
			var after *alerting
			next := func(step int) *alerting {
				if step < 2 {
					return before
				}
				if after == nil {
					after = holdingReplica(t, set.restart(t), scope, source, now)
				}
				return after
			}
			all := func() []*alerting {
				if after == nil {
					return []*alerting{before}
				}
				return []*alerting{before, after}
			}
			connectEstate(t, source, now, next, all)
		})
		t.Run(set.name+"/replicas", func(t *testing.T) {
			scope := tenancy.NewOrgScope(uniqueOrg("first-read-replicas"))
			source := newCollectingSource(estateAccounts...)
			now := &clock{now: start}
			pair := []*alerting{holdingReplica(t, set.a, scope, source, now), holdingReplica(t, set.b, scope, source, now)}
			connectEstate(t, source, now, func(step int) *alerting { return pair[step%2] }, func() []*alerting { return pair })
		})
	}
}

// Without the collection progress (a source that can't say), nothing is
// held: the first evaluation sends its summary as before.
func TestFirstReadNotHeldWithoutCollectionProgress(t *testing.T) {
	source := newFakeSource(testAccount)
	estateBuckets(source, map[string]Severity{"one": SeverityCritical})
	now := &clock{now: start}
	replica := firstReadReplica(t, storage.NewMemory(), source, now)
	replica.evaluate(t)
	if summaries, pages := sentBy(replica); len(summaries) != 1 || pages != 0 {
		t.Fatalf("without collection progress: %d summaries, %d pages; want 1 summary", len(summaries), pages)
	}
}

// Unit states fold into each account's progress: a unit never attempted
// keeps the account pending, a denied, capped or not-offered read counts
// as finished, and the start is the earliest attempt or commit.
func TestCollectionOfUnitStates(t *testing.T) {
	unit := func(account, service string) model.Unit {
		return model.Unit{Account: account, Region: "eu-west-1", Service: service}
	}
	units := []snapshot.UnitStatus{
		{Unit: unit("123400000001", "s3"), Sync: model.SyncState{State: model.SyncOK, AttemptedAt: start.Add(time.Minute), LastGoodAt: start.Add(time.Minute)},
			CommittedAt: start.Add(time.Minute)},
		{Unit: unit("123400000001", "ec2"), Sync: model.SyncState{State: model.SyncFailed, AttemptedAt: start, ErrorCode: "denied"}},
		{Unit: unit("123400000001", "acm"), Sync: model.SyncState{State: model.SyncOK, AttemptedAt: start.Add(2 * time.Minute),
			Gaps: []model.Gap{{Reason: model.GapCapped}, {Reason: model.GapNotInRegion}}}},
		{Unit: unit("123400000002", "s3"), Sync: model.SyncState{State: model.SyncOK, AttemptedAt: start.Add(3 * time.Minute)}},
		{Unit: unit("123400000002", "ec2"), Sync: model.SyncState{State: model.SyncPending}},
		{Unit: unit("123400000003", "s3"), Sync: model.SyncState{State: model.SyncPending}},
	}
	got := CollectionOf(units)
	want := []AccountCollection{
		{Account: "123400000001", StartedAt: start},
		{Account: "123400000002", Pending: true, StartedAt: start.Add(3 * time.Minute)},
		{Account: "123400000003", Pending: true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CollectionOf = %+v; want %+v", got, want)
	}
}

// A unit whose attempts have only timed out has not read: its account's
// first collection is still going (the findings reads held during a first
// read). One that read before, or was refused, has its answer.
func TestTimedOutUnitKeepsTheFirstCollectionGoing(t *testing.T) {
	unit := func(account, service string) model.Unit {
		return model.Unit{Account: account, Region: "eu-west-1", Service: service}
	}
	units := []snapshot.UnitStatus{
		{Unit: unit("123400000001", "s3"), Sync: model.SyncState{State: model.SyncOK, AttemptedAt: start, LastGoodAt: start}, CommittedAt: start},
		{Unit: unit("123400000001", "guardduty"), Sync: model.SyncState{State: model.SyncFailed, AttemptedAt: start, ErrorCode: "timeout"}},
		{Unit: unit("123400000002", "s3"), Sync: model.SyncState{State: model.SyncOK, AttemptedAt: start, LastGoodAt: start}, CommittedAt: start},
		{Unit: unit("123400000002", "guardduty"), Sync: model.SyncState{State: model.SyncFailed, AttemptedAt: start, ErrorCode: "timeout",
			LastGoodAt: start.Add(-time.Hour)}, CommittedAt: start.Add(-time.Hour), HasData: true},
		{Unit: unit("123400000002", "inspector"), Sync: model.SyncState{State: model.SyncFailed, AttemptedAt: start, ErrorCode: "denied"}},
	}
	got := CollectionOf(units)
	want := []AccountCollection{
		{Account: "123400000001", Pending: true, StartedAt: start},
		{Account: "123400000002", StartedAt: start.Add(-time.Hour)},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CollectionOf = %+v; want %+v", got, want)
	}
}

// One account done while another still collects: its episode is not
// recorded as sent while its issues wait for the other account, and an
// issue whose severity rises before the summary goes out (an input such as
// Inspector read late) is in the summary at its new severity, never
// alerted or paged. The summary then goes out once, for both accounts.
func TestEpisodeHeldByAnotherAccountStaysOpen(t *testing.T) {
	a, b := estateAccounts[0], estateAccounts[1]
	run := newEpisodeRun(t, a, b)
	run.start(tenancy.DefaultOrgScope())
	run.source.begin(a, run.now.Now())
	run.source.readBuckets(a, "a-1")
	run.source.setSeverity(a, SeverityHigh)
	run.source.finish(a)
	run.source.begin(b, run.now.Now())
	run.source.readBuckets(b, "b-1")
	run.evaluate()
	run.expect("one account done, the other collecting", nil, 0, 0)
	store, _ := storage.AWSIssuesOf(run.provider)
	episodes, err := store.AWSIssueEpisodes(context.Background(), tenancy.DefaultOrgScope(), a)
	if err != nil || len(episodes) != 1 || !episodes[0].SummarySentAt.IsZero() {
		t.Fatalf("episodes of the account done = %+v, %v; want its initial episode still open", episodes, err)
	}
	// A restart, then the other account finishes in the same read that
	// raises the waiting issue.
	run.now.Add(time.Minute)
	run.start(tenancy.DefaultOrgScope())
	run.source.setSeverity(a, SeverityCritical)
	run.source.finish(b)
	run.evaluate()
	run.expect("both accounts done, the waiting issue raised", []map[string]int{{a: 1, b: 1}}, 0, 0)
	if run.unsent() != 0 {
		t.Fatalf("%d issues still wait in a summary", run.unsent())
	}
}

// An initial episode past its cap is ready, but while another account's
// first collection still holds its issues it is not recorded as sent: its
// summary has not gone out yet.
func TestEpisodePastItsCapStaysOpenWhileItsIssuesAreHeld(t *testing.T) {
	a, b := estateAccounts[0], estateAccounts[1]
	run := newEpisodeRun(t, a, b)
	run.start(tenancy.DefaultOrgScope())
	run.source.begin(a, run.now.Now())
	run.now.Add(10 * time.Minute)
	run.source.readBuckets(a, "a-1")
	run.evaluate()
	run.expect("the account's issue held while it collects", nil, 0, 0)
	run.now.Add(10 * time.Minute)
	run.source.finish(a)
	run.source.begin(b, run.now.Now())
	run.source.readBuckets(b, "b-1")
	run.evaluate()
	// The first account's episode is past its cap; the second account
	// still collects, and holds the first account's issue with it. The
	// run's own check that no episode stays open past its cap is the
	// point in question here, so the evaluation runs on its own.
	run.now.Add(11 * time.Minute)
	run.replicas[len(run.replicas)-1].evaluate(t)
	run.expect("the first episode past its cap, the other account collecting", nil, 0, 0)
	sentAt := func() time.Time {
		t.Helper()
		store, _ := storage.AWSIssuesOf(run.provider)
		episodes, err := store.AWSIssueEpisodes(context.Background(), tenancy.DefaultOrgScope(), a)
		if err != nil || len(episodes) != 1 {
			t.Fatalf("episodes of the first account = %+v, %v; want its initial episode", episodes, err)
		}
		return episodes[0].SummarySentAt
	}
	if at := sentAt(); !at.IsZero() {
		t.Fatalf("the episode past its cap was recorded as sent at %v before its summary went out", at)
	}
	run.now.Add(time.Minute)
	run.source.finish(b)
	run.replicas[len(run.replicas)-1].evaluate(t)
	run.expect("both accounts done", []map[string]int{{a: 1, b: 1}}, 0, 0)
	if at := sentAt(); !at.Equal(run.now.Now()) {
		t.Fatalf("the episode was recorded as sent at %v; want %v, when its summary went out", at, run.now.Now())
	}
}

// settledWhileAnotherCollects connects two accounts: the first finishes its
// first read while the second still collects and has not yet read the
// instances, so it has not assessed the rule of the first account's
// first-read instance issue. With restart set, a new process takes over
// after the first account settles.
func settledWhileAnotherCollects(t *testing.T, restart bool) (*episodeRun, string, string) {
	t.Helper()
	a, b := estateAccounts[0], estateAccounts[1]
	run := newEpisodeRun(t, a, b)
	run.start(tenancy.DefaultOrgScope())
	run.source.begin(a, run.now.Now())
	run.source.begin(b, run.now.Now())
	run.source.readBuckets(a, "a-1")
	run.source.read(a, "ec2", "eu-west-1", ReadOK)
	run.source.instanceDown(a, "eu-west-1", "a-box")
	run.source.finish(a)
	run.source.read(b, "ec2", "eu-west-1", ReadNotRead)
	run.source.readBuckets(b, "b-1")
	run.evaluate()
	run.expect("one account settled, the other collecting", nil, 0, 0)
	run.now.Add(time.Minute)
	if restart {
		run.start(tenancy.DefaultOrgScope())
	}
	return run, a, b
}

// A new issue in an account that has settled pages at once, even while
// another account's first collection still holds the summary; the later
// summary holds only the issues found on first read. The same after a
// restart: the new process reads the account as settled from what is
// stored.
func TestNewIssueInASettledAccountPagesWhileAnotherCollects(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %v", restart), func(t *testing.T) {
			run, a, b := settledWhileAnotherCollects(t, restart)
			run.source.add(a, "eu-west-1", "a-new")
			run.evaluate()
			run.expect("a new issue in the settled account", nil, 1, 1)
			run.now.Add(time.Minute)
			run.source.read(b, "ec2", "eu-west-1", ReadOK)
			run.source.finish(b)
			run.evaluate()
			run.expect("the other account done", []map[string]int{{a: 2, b: 1}}, 1, 1)
		})
	}
}

// A new opening in the account still collecting is part of its first read:
// it joins the summary and pages nobody.
func TestOpeningInTheCollectingAccountFolds(t *testing.T) {
	run, a, b := settledWhileAnotherCollects(t, false)
	run.source.add(b, "eu-west-1", "b-later")
	run.evaluate()
	run.expect("an opening in the collecting account", nil, 0, 0)
	run.now.Add(time.Minute)
	run.source.read(b, "ec2", "eu-west-1", ReadOK)
	run.source.finish(b)
	run.evaluate()
	run.expect("the other account done", []map[string]int{{a: 2, b: 2}}, 0, 0)
}

// While the first-read summary is held, an issue read again on every
// evaluation (its volatile facts moving each time) records that it waits
// in the summary once, and once more only when its severity changes;
// nothing is sent until the summary goes out.
func TestHeldIssueRecordsItsSummaryPlaceOnce(t *testing.T) {
	provider := storage.NewMemory()
	scope := tenancy.DefaultOrgScope()
	source := newCollectingSource(estateAccounts...)
	now := &clock{now: start}
	source.clock = now.Now
	replica := holdingReplica(t, provider, scope, source, now)
	account := estateAccounts[0]
	source.begin(account, now.Now())
	severity := func(name string, value Severity) {
		source.mu.Lock()
		defer source.mu.Unlock()
		for index := range source.fakeSource.buckets[account] {
			if source.fakeSource.buckets[account][index].Name == name {
				source.fakeSource.buckets[account][index].Tags["severity"] = string(value)
			}
		}
	}
	for cycle := range 10 {
		source.read(account, "s3", "eu-west-1", ReadOK)
		source.public(account, fmt.Sprint(cycle), "lambda-runtime", "target-group")
		severity("lambda-runtime", SeverityHigh)
		severity("target-group", SeverityMedium)
		if cycle >= 6 {
			severity("target-group", SeverityHigh)
		}
		replica.evaluate(t)
		now.Add(time.Minute)
	}
	if summaries, pages := sentBy(replica); len(summaries) != 0 || pages != 0 {
		t.Fatalf("while held: %d summaries, %d pages; want nothing sent", len(summaries), pages)
	}
	store, _ := storage.AWSIssuesOf(provider)
	want := map[string]int{"arn:aws:s3:::lambda-runtime": 1, "arn:aws:s3:::target-group": 2}
	for owner, count := range want {
		records, err := store.AWSIssueEvents(context.Background(), scope, IssueID(testRuleID, owner))
		if err != nil {
			t.Fatal(err)
		}
		recorded := 0
		for _, record := range records {
			if strings.HasPrefix(EventFromRecord(record).Detail, alertedFirstRead) {
				recorded++
			}
		}
		if recorded != count {
			t.Errorf("%s recorded its place in the held summary %d times over 10 evaluations; want %d", owner, recorded, count)
		}
	}
}
