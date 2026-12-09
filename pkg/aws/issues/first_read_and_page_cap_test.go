package issues

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// estateBuckets sets an estate of public buckets on the account: names
// map to severities.
func estateBuckets(source *fakeSource, buckets map[string]Severity) {
	var names []string
	for name := range buckets {
		names = append(names, name)
	}
	source.public(testAccount, "1", names...)
	source.mu.Lock()
	defer source.mu.Unlock()
	for index := range source.buckets[testAccount] {
		resource := &source.buckets[testAccount][index]
		resource.Tags["severity"] = string(buckets[resource.Name])
	}
}

// firstReadReplica is one replica with no earlier assessment: its first
// evaluation is the account's first read.
func firstReadReplica(t *testing.T, provider storage.Provider, source Source, now *clock, options ...AlerterOption) *alerting {
	t.Helper()
	sink := &recordingSink{}
	rules := severityRules()
	alerter, err := NewAlerter(provider, tenancy.DefaultOrgScope(), sink, append([]AlerterOption{WithAlertClock(now.Now)}, options...)...)
	if err != nil {
		t.Fatal(err)
	}
	evaluator, err := NewEvaluator(provider, tenancy.DefaultOrgScope(), source, WithRules(rules), WithClock(now.Now),
		WithAfterEvaluate(func(ctx context.Context, report Report) { _ = alerter.Pump(ctx, report) }))
	if err != nil {
		t.Fatal(err)
	}
	return &alerting{evaluator: evaluator, alerter: alerter, sink: sink}
}

// A first connect of an estate with critical issues pages nobody: its
// first evaluation sends one summary of everything it found, and only an
// issue that opens on a later evaluation alerts.
func TestFirstReadSendsOneSummaryAndPagesNobody(t *testing.T) {
	for name, provider := range singleReplicaBackends(t) {
		t.Run(name, func(t *testing.T) {
			source := newFakeSource(testAccount)
			estate := map[string]Severity{}
			for index := range 8 {
				estate[fmt.Sprintf("crit-%d", index)] = SeverityCritical
			}
			estate["high-1"], estate["high-2"], estate["medium-1"] = SeverityHigh, SeverityHigh, SeverityMedium
			estateBuckets(source, estate)
			now := &clock{now: start}
			replica := firstReadReplica(t, provider, source, now)
			replica.evaluate(t)
			sent, digests := replica.sink.alerts()
			summaries := replica.sink.summaries()
			if len(sent) != 0 || len(digests) != 0 {
				t.Fatalf("the first read paged: %d alerts, %d digests; want none", len(sent), len(digests))
			}
			if len(summaries) != 1 || len(summaries[0]) != len(estate) {
				t.Fatalf("first-read summaries = %d (first holds %d); want one holding all %d issues", len(summaries), len(summaries[0]), len(estate))
			}
			for range 3 {
				now.Add(time.Minute)
				replica.evaluate(t)
			}
			if sent, digests := replica.sink.alerts(); len(sent) != 0 || len(digests) != 0 || len(replica.sink.summaries()) != 1 {
				t.Fatalf("quiet evaluations after the first read sent %d alerts, %d digests, %d summaries", len(sent), len(digests), len(replica.sink.summaries()))
			}
			now.Add(time.Minute)
			source.add(testAccount, "eu-west-1", "new-critical")
			replica.evaluate(t)
			sent, _ = replica.sink.alerts()
			if len(sent) != 1 || sent[0].Issue.Owner != "arn:aws:s3:::new-critical" || sent[0].Kind != AlertOpened {
				t.Fatalf("after a new critical issue: alerts %+v; want one for it", sent)
			}
			if len(replica.sink.summaries()) != 1 {
				t.Fatalf("a later opening went into a first-read summary")
			}
		})
	}
}

// An issue the first-read summary showed at medium alerts once it rises to
// critical, and an issue it showed at critical never alerts for the same
// opening.
func TestFirstReadIssueAlertsOnlyWhenItsSeverityRises(t *testing.T) {
	source := newFakeSource(testAccount)
	estateBuckets(source, map[string]Severity{"rises": SeverityMedium, "stays": SeverityCritical})
	now := &clock{now: start}
	replica := firstReadReplica(t, storage.NewMemory(), source, now)
	replica.evaluate(t)
	source.mu.Lock()
	for index := range source.buckets[testAccount] {
		resource := &source.buckets[testAccount][index]
		resource.Tags["seen"] = "2"
		if resource.Name == "rises" {
			resource.Tags["severity"] = string(SeverityCritical)
		}
	}
	source.mu.Unlock()
	now.Add(time.Minute)
	replica.evaluate(t)
	sent, _ := replica.sink.alerts()
	if len(sent) != 1 || sent[0].Issue.Owner != "arn:aws:s3:::rises" {
		t.Fatalf("alerts = %+v; want one, for the issue that rose to critical", sent)
	}
}

// One evaluation sends at most the page cap of critical alerts on their
// own; the rest go out in one critical digest. A lower cap set in the
// configuration applies on the next evaluation.
func TestCriticalAlertsOverThePageCapGoInOneDigest(t *testing.T) {
	for name, provider := range singleReplicaBackends(t) {
		t.Run(name, func(t *testing.T) {
			source := newFakeSource(testAccount)
			now := &clock{now: start}
			limit := DefaultCriticalPageCap
			replica := newAlerting(t, provider, tenancy.DefaultOrgScope(), source, severityRules(), now,
				WithCriticalPageCap(func() int { return limit }))
			estate := map[string]Severity{}
			for index := range 8 {
				estate[fmt.Sprintf("crit-%d", index)] = SeverityCritical
			}
			estateBuckets(source, estate)
			replica.evaluate(t)
			sent, digests := replica.sink.alerts()
			if len(sent) != DefaultCriticalPageCap || len(digests) != 1 || len(digests[0]) != 3 {
				t.Fatalf("8 critical issues: %d alerts and digests %v; want 5 alerts and one digest of 3", len(sent), digestSizes(digests))
			}
			for _, alert := range digests[0] {
				if alert.Issue.Severity != SeverityCritical {
					t.Fatalf("a %s issue in the critical digest", alert.Issue.Severity)
				}
			}
			limit = 1
			for index := range 3 {
				source.add(testAccount, "eu-west-1", fmt.Sprintf("later-%d", index))
			}
			now.Add(time.Minute)
			replica.evaluate(t)
			sent, digests = replica.sink.alerts()
			if len(sent) != DefaultCriticalPageCap+1 || len(digests) != 2 || len(digests[1]) != 2 {
				t.Fatalf("with a cap of 1: %d alerts and digests %v; want one more alert and a digest of 2", len(sent), digestSizes(digests))
			}
		})
	}
}

func digestSizes(digests [][]Alert) []int {
	out := make([]int, 0, len(digests))
	for _, digest := range digests {
		out = append(out, len(digest))
	}
	return out
}

// An issue the first-read summary showed alerts when it later resolves and
// comes back: the regress is new, so it pages.
func TestFirstReadIssueAlertsWhenItRegresses(t *testing.T) {
	source := newFakeSource(testAccount)
	estateBuckets(source, map[string]Severity{"docs-site": SeverityCritical})
	now := &clock{now: start}
	replica := firstReadReplica(t, storage.NewMemory(), source, now)
	replica.evaluate(t)
	now.Add(time.Minute)
	source.public(testAccount, "1")
	replica.evaluate(t)
	now.Add(time.Minute)
	estateBuckets(source, map[string]Severity{"docs-site": SeverityCritical})
	replica.evaluate(t)
	sent, _ := replica.sink.alerts()
	if len(replica.sink.summaries()) != 1 || len(sent) != 1 || sent[0].Kind != AlertRegressed {
		t.Fatalf("summaries %d, alerts %+v; want the first read summarized and the regress alerted", len(replica.sink.summaries()), sent)
	}
}

// A search narrows the list and the report rows to titles, owners and
// accounts whose name holds it, and leaves the summary every reader shows
// as it is; a cursor from one search is refused under another.
func TestSearchNarrowsTheListNotTheSummary(t *testing.T) {
	provider := storage.NewMemory()
	store, _ := storage.AWSIssuesOf(provider)
	seedQueue(t, store, tenancy.DefaultOrgScope(), 30)
	actions, err := NewActions(provider, tenancy.DefaultOrgScope(), func() time.Time { return start },
		WithSearchNames(func(context.Context) map[string]string { return map[string]string{testAccount: "Payments Prod"} }))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	whole, err := actions.Page(ctx, Filter{}, CoverageRead{}, Paging{})
	if err != nil {
		t.Fatal(err)
	}
	found, err := actions.Page(ctx, Filter{Query: "BUCKET-0001"}, CoverageRead{}, Paging{})
	if err != nil || len(found.Items) != 1 || found.Items[0].Owner != "arn:aws:s3:::bucket-0001" {
		t.Fatalf("search by owner = %+v, %v; want bucket-0001", found.Items, err)
	}
	if found.Summary != whole.Summary {
		t.Fatalf("a search changed the summary: %+v; want %+v", found.Summary, whole.Summary)
	}
	if byName, _ := actions.Page(ctx, Filter{Query: "payments"}, CoverageRead{}, Paging{}); len(byName.Items) != len(whole.Items) {
		t.Fatalf("search by account name listed %d; want all %d", len(byName.Items), len(whole.Items))
	}
	report, err := actions.Report(ctx, Filter{Query: "bucket 2 is"}, CoverageRead{}, start)
	if err != nil || report.Included != 1 || report.Summary != whole.Summary {
		t.Fatalf("report of a search: included %d, summary %+v, %v; want 1 row and the whole summary", report.Included, report.Summary, err)
	}
	first, _ := actions.Page(ctx, Filter{Query: "bucket"}, CoverageRead{}, Paging{Limit: 5})
	if first.NextCursor == nil {
		t.Fatal("no cursor on a search with more issues")
	}
	if _, err := actions.Page(ctx, Filter{Query: "bucket 1"}, CoverageRead{}, Paging{Limit: 5, Cursor: *first.NextCursor}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("a cursor under another search = %v; want refused", err)
	}
	if _, err := actions.Page(ctx, Filter{Query: "bucket", Tier: "act_now"}, CoverageRead{}, Paging{Limit: 5, Cursor: *first.NextCursor}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("a cursor under another filter = %v; want refused", err)
	}
}

// multiAccountSource is a fake source over many accounts, each with the
// given public buckets, all critical.
func multiAccountSource(accounts int, buckets int) (*fakeSource, []string) {
	var ids []string
	for index := range accounts {
		ids = append(ids, fmt.Sprintf("1234%08d", 1000+index))
	}
	source := newFakeSource(ids...)
	for _, account := range ids {
		var names []string
		for bucket := range buckets {
			names = append(names, fmt.Sprintf("b%s-%d", account, bucket))
		}
		source.public(account, "1", names...)
	}
	return source, ids
}

// Connecting 40 accounts at once sends one first-read summary for all of
// them and pages nobody.
func TestFortyAccountsConnectedSendOneSummary(t *testing.T) {
	source, ids := multiAccountSource(40, 2)
	now := &clock{now: start}
	replica := firstReadReplica(t, storage.NewMemory(), source, now)
	replica.evaluate(t)
	sent, digests := replica.sink.alerts()
	summaries := replica.sink.summaries()
	if len(sent)+len(digests) != 0 || len(summaries) != 1 || len(summaries[0]) != 2*len(ids) {
		t.Fatalf("40 accounts: %d alerts, %d digests, %d summaries (first holds %d); want 0 pages and one summary of %d",
			len(sent), len(digests), len(summaries), len(summaries[0]), 2*len(ids))
	}
}

// The critical page cap counts every account of one evaluation: two
// accounts with four new critical issues each page five times and send one
// digest of three.
func TestCriticalPageCapSpansAccounts(t *testing.T) {
	source, ids := multiAccountSource(2, 4)
	provider := storage.NewMemory()
	now := &clock{now: start}
	assessedBefore(t, provider, tenancy.DefaultOrgScope(), severityRules(), ids...)
	replica := firstReadReplica(t, provider, source, now)
	replica.evaluate(t)
	sent, digests := replica.sink.alerts()
	if len(sent) != DefaultCriticalPageCap || len(digests) != 1 || len(digests[0]) != 3 {
		t.Fatalf("8 critical issues over 2 accounts: %d alerts, digests %v; want 5 and one digest of 3", len(sent), digestSizes(digests))
	}
}

// Transient findings first seen by the baseline evaluation and confirmed by
// a later one page nobody: they existed when first read, and go out
// together in one first-read summary, never again.
func TestTransientFirstReadConfirmedLaterGoesInOneSummary(t *testing.T) {
	provider := storage.NewMemory()
	source := newFakeSource(testAccount)
	now := &clock{now: start}
	source.clock = now.Now
	replica := deployReplica(t, provider, tenancy.DefaultOrgScope(), source, now)
	source.public(testAccount, "1", "checkout-tg", "steady")
	replica.evaluate(t)
	for range 3 {
		now.Add(ConfirmAfter)
		source.public(testAccount, "1", "checkout-tg", "steady")
		replica.evaluate(t)
	}
	store, _ := storage.AWSIssuesOf(provider)
	records, _ := store.AWSIssues(context.Background(), tenancy.DefaultOrgScope(), storage.AWSIssueQuery{})
	sent, digests := replica.sink.alerts()
	summaries := replica.sink.summaries()
	if len(records) != 2 || len(sent)+len(digests) != 0 || len(summaries) != 1 || len(summaries[0]) != 2 {
		t.Fatalf("issues %d, alerts %d, digests %d, summaries %+v; want 2 issues in one summary, nothing paged", len(records), len(sent), len(digests), summaries)
	}
}

// riseSink fails every first-read summary until told otherwise, and
// delivers every alert.
type riseSink struct {
	recordingSink
	failSummary bool
}

func (sink *riseSink) SendFirstRead(ctx context.Context, alerts []Alert) error {
	if sink.failSummary {
		return errors.New("lark: unreachable")
	}
	return sink.recordingSink.SendFirstRead(ctx, alerts)
}

// An issue's first-read entry and a later alert on the same opening (its
// severity rose) are claimed and settled apart: the alert going out does
// not take the failed summary with it, and the summary is sent once later.
func TestFirstReadEntryAndRiseAlertSettleApart(t *testing.T) {
	provider := storage.NewMemory()
	source := newFakeSource(testAccount)
	estateBuckets(source, map[string]Severity{"rises": SeverityMedium})
	now := &clock{now: start}
	sink := &riseSink{failSummary: true}
	alerter, err := NewAlerter(provider, tenancy.DefaultOrgScope(), sink, WithAlertClock(now.Now))
	if err != nil {
		t.Fatal(err)
	}
	evaluator, _ := NewEvaluator(provider, tenancy.DefaultOrgScope(), source, WithRules(severityRules()), WithClock(now.Now),
		WithAfterEvaluate(func(ctx context.Context, report Report) { _ = alerter.Pump(ctx, report) }))
	evaluate := func() {
		t.Helper()
		if _, err := evaluator.Evaluate(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	evaluate()
	now.Add(time.Minute)
	source.setSeverity(testAccount, SeverityCritical)
	evaluate()
	sent, _ := sink.alerts()
	if len(sent) != 1 || len(sink.summaries()) != 0 {
		t.Fatalf("after the rise: %d alerts, %d summaries; want the alert out and the summary still pending", len(sent), len(sink.summaries()))
	}
	sink.failSummary = false
	for range 3 {
		now.Add(RetryAtMost)
		evaluate()
	}
	if sent, _ := sink.alerts(); len(sent) != 1 || len(sink.summaries()) != 1 {
		t.Fatalf("after the retries: %d alerts, %d summaries; want one of each", len(sent), len(sink.summaries()))
	}
}
