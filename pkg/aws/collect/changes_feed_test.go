package collect

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/awsauth"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// The global stream keeps only global-service events and the us-east-1
// pair leaves them to it, so one event never flips region; every account
// with regions plans a global stream, us-east-1 selected or not.
func TestGlobalStreamKeepsOnlyGlobalSources(t *testing.T) {
	cases := []struct {
		region, source string
		keep           bool
	}{
		{model.GlobalRegion, "iam.amazonaws.com", true},
		{model.GlobalRegion, "ec2.amazonaws.com", false},
		{"us-east-1", "iam.amazonaws.com", false},
		{"us-east-1", "ec2.amazonaws.com", true},
		{"eu-west-1", "cloudfront.amazonaws.com", false},
	}
	for _, tc := range cases {
		if keepEvent(tc.region, tc.source) != tc.keep {
			t.Errorf("keepEvent(%s, %s) = %v", tc.region, tc.source, !tc.keep)
		}
	}
	units := Plan(productionAccount, []string{"eu-west-1"}, KindChanges)
	if len(units) != 2 || units[1].Region != model.GlobalRegion || units[1].Service != snapshot.ChangeService {
		t.Fatalf("planned change units = %+v", units)
	}
}

// heldElsewhere is a shared backend where another replica holds every
// poller lock.
type heldElsewhere struct {
	feedProvider
}

type feedProvider interface {
	storage.Provider
	storage.AWSInventoryStore
	storage.AWSChangeFeedStore
}

func (heldElsewhere) TryLockSession(context.Context, int64) (func(), bool, error) {
	return nil, false, nil
}

// Two replicas on one database: the one without the pair's lock neither
// calls LookupEvents nor writes the pair's state.
func TestOnePollerPerPairAcrossReplicas(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	provider := heldElsewhere{storage.NewMemory().(feedProvider)}
	store := snapshot.New(provider, tenancy.DefaultOrgScope())
	collector := New(store, h.limiter, WithHTTPClient(h.fake.HTTPClient()), WithSleep(noSleep), WithRetries(0))
	report, err := collector.Sync(context.Background(), target(productionAccount), KindChanges)
	if err != nil {
		t.Fatal(err)
	}
	for _, unit := range report.Units {
		if unit.Outcome != OutcomeSkipped {
			t.Fatalf("unit without the lock = %+v", unit)
		}
	}
	if report.Failed() != 0 || h.fake.OperationCount("cloudtrail:LookupEvents") != 0 {
		t.Fatalf("failed %d, lookups %d", report.Failed(), h.fake.OperationCount("cloudtrail:LookupEvents"))
	}
	checkpoint, err := store.Checkpoint(productionAccount, testRegion)
	if err != nil || !checkpoint.LastAttemptAt.IsZero() || len(checkpoint.Covered) != 0 {
		t.Fatalf("skipped replica wrote state: %+v, %v", checkpoint, err)
	}
}

func feedGaps(t *testing.T, h harness, reason snapshot.ChangeGapReason) int {
	t.Helper()
	stored, err := h.provider.(storage.AWSChangeFeedStore).AWSChangeFeed(context.Background(), tenancy.DefaultOrgScope(), storage.AWSChangeFeedQuery{Account: productionAccount, Region: testRegion})
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, gap := range stored.Gaps {
		if gap.Reason == string(reason) {
			found++
		}
	}
	return found
}

// The page budget decides too_busy: below it the window is read in full,
// above it the unread stretch is labelled too_busy.
func TestPageBudgetTooBusyOnlyAboveBudget(t *testing.T) {
	pageSize := changePageSize
	t.Cleanup(func() { changePageSize = pageSize })
	changePageSize = 2
	for _, tc := range []struct {
		budget int
		busy   bool
	}{{1, true}, {50, false}} {
		h := newHarness(t, fakeaws.ScenarioBadDeploy, WithOptions(func() Options { return Options{ChangePageBudget: tc.budget} }))
		mustSync(t, h, target(productionAccount), KindChanges)
		if got := feedGaps(t, h, snapshot.GapTooBusy) > 0; got != tc.busy {
			t.Fatalf("budget %d: too_busy %v", tc.budget, got)
		}
	}
}

// A local clock ahead of AWS never claims coverage past AWS time, and the
// skew is recorded for Settings.
func TestFastLocalClockNeverClaimsPastAWSTime(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	awsNow := time.Now().UTC().Truncate(time.Second)
	h.fake.SetClock(func() time.Time { return awsNow })
	local := awsNow.Add(20 * time.Minute)
	collector := New(h.store, h.limiter, WithHTTPClient(h.fake.HTTPClient()), WithSleep(noSleep), WithRetries(0), WithClock(func() time.Time { return local }))
	if _, err := collector.Sync(context.Background(), target(productionAccount), KindChanges); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := h.store.Checkpoint(productionAccount, testRegion)
	if err != nil {
		t.Fatal(err)
	}
	if until := checkpoint.CoveredUntil(); until.IsZero() || until.After(awsNow.Add(-DefaultChangeOverlap)) {
		t.Fatalf("coverage until %s, AWS settled %s", until, awsNow.Add(-DefaultChangeOverlap))
	}
	feed := snapshot.NewChangeFeed(h.store, snapshot.WithFeedClock(func() time.Time { return local }))
	answer, err := feed.Answer(context.Background(), snapshot.FeedRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if answer.Sync.ClockSkewSeconds < 1100 {
		t.Fatalf("clock skew = %d s", answer.Sync.ClockSkewSeconds)
	}
}

// Polls between sweeps read only from shortly before the newest event, so
// an event CloudTrail delivers late is read by the next sweep: one up to 35
// minutes late is caught, and stored once although later polls read its
// stretch again. One later than the sweep reaches is missed, unless a
// longer overlap reaches it.
func TestLateEventCaughtByTheNextSweepAndStoredOnce(t *testing.T) {
	const lateID = "00000000-0000-0000-0000-0000000000d1"
	for _, tc := range []struct {
		overlap time.Duration
		late    time.Duration
		caught  bool
	}{{0, 35 * time.Minute, true}, {0, 70 * time.Minute, false}, {60 * time.Minute, 70 * time.Minute, true}} {
		h := newHarness(t, fakeaws.ScenarioBadDeploy)
		first := time.Now().UTC().Truncate(time.Minute)
		at := first
		h.fake.SetClock(func() time.Time { return at })
		collector := New(h.store, h.limiter, WithHTTPClient(h.fake.HTTPClient()), WithSleep(noSleep), WithRetries(0),
			WithClock(func() time.Time { return at }), WithOptions(func() Options { return Options{ChangeOverlap: tc.overlap} }))
		poll := func() {
			t.Helper()
			if report, err := collector.Sync(context.Background(), target(productionAccount), KindChanges); err != nil || report.Failed() != 0 {
				t.Fatalf("poll = %+v, %v", report, err)
			}
		}
		poll()
		// Delivered now, tc.late after it happened.
		h.fake.AddLateEvent(lateID, "PutRule", "events.amazonaws.com", first.Add(-tc.late))
		// Half an hour of polls: two sweeps and the steady polls between.
		for step := 1; step <= 6; step++ {
			at = first.Add(time.Duration(step) * 5 * time.Minute)
			poll()
		}
		window, err := h.store.Changes(context.Background(), snapshot.Query{Account: productionAccount, Region: testRegion}, first.Add(-2*time.Hour), at)
		if err != nil {
			t.Fatal(err)
		}
		stored := 0
		for _, change := range window.Changes {
			if change.ID == lateID {
				stored++
			}
		}
		if want := map[bool]int{true: 1, false: 0}[tc.caught]; stored != want {
			t.Fatalf("overlap %s, %s late: stored %d times, want %d", tc.overlap, tc.late, stored, want)
		}
		feed := snapshot.NewChangeFeed(h.store, snapshot.WithFeedClock(func() time.Time { return at }))
		answer, err := feed.Answer(context.Background(), snapshot.FeedRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int64{true: 1, false: 0}[tc.caught]; answer.Sync.LateArrivals != want {
			t.Fatalf("overlap %s, %s late: late arrivals %d, want %d", tc.overlap, tc.late, answer.Sync.LateArrivals, want)
		}
	}
}

// A revoked or rotated key is a credential failure, never "Region not
// enabled": the key fails the account's identity check, which decides the
// ambiguous answer.
func TestRevokedKeyIsCredentialFailure(t *testing.T) {
	err := &smithy.GenericAPIError{Code: "InvalidClientTokenId", Message: "The security token included in the request is invalid."}
	code := env{identity: AccountHealthFailing}.resolve(errorCode(err))
	if code != "no_server_identity" || snapshot.ChangeGapReasonForCode(code) != snapshot.GapCredentialsInvalid {
		t.Fatalf("revoked key = %s / %s", code, snapshot.ChangeGapReasonForCode(code))
	}
}

// Each unit service maps to its collection kind, which sizes its
// generation cap.
func TestKindOfSizesEachService(t *testing.T) {
	for service, kind := range map[string]Kind{"cloudwatch": KindHealth, "ecs": KindHealth, "ec2": KindHealth, "lambda": KindInventory, "iam": KindInventory,
		snapshot.ChangeService: KindChanges} {
		if got := KindOf(service); got != kind {
			t.Errorf("KindOf(%s) = %s, want %s", service, got, kind)
		}
	}
}

// One poll takes each EventId once, so a page or window that returns an
// event twice never doubles a count or a row.
func TestPollEventsTakesEachEventOnce(t *testing.T) {
	at := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	events := newPollEvents(productionAccount, testRegion, DefaultRoutineEvents())
	routine := changesEvent("r1", "UpdateInstanceInformation", "ssm.amazonaws.com", at, `{"userIdentity":{"type":"AWSService","invokedBy":"ssm.amazonaws.com"}}`)
	failed := changesEvent("f1", "UpdateService", "ecs.amazonaws.com", at, `{"userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111122223333:user/ci"},"errorCode":"AccessDenied"}`)
	for range 3 {
		events.add(routine, at.Add(-time.Hour))
		events.add(failed, at.Add(-time.Hour))
	}
	counts := events.countList()
	if len(events.found) != 1 || len(counts) != 2 {
		t.Fatalf("found %d, counts %+v", len(events.found), counts)
	}
	for _, count := range counts {
		if count.Events != 1 {
			t.Fatalf("count doubled: %+v", count)
		}
	}
}

// AWS Config's rule evaluations are routine: counted, not listed. Sign-ins,
// token calls and reads CloudTrail flags as writes are neither listed nor
// counted as changes; they add to the not-changes count once, in the
// stretch the poll newly settles. A real write is kept.
func TestPollEventsLeavesOutNonChanges(t *testing.T) {
	at := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	events := newPollEvents(productionAccount, testRegion, DefaultRoutineEvents())
	service := `{"readOnly":false,"userIdentity":{"type":"AssumedRole","arn":"arn:aws:sts::111122223333:assumed-role/AWSServiceRoleForConfig/config-session",` +
		`"invokedBy":"config.amazonaws.com","sessionContext":{"sessionIssuer":{"type":"Role","arn":"arn:aws:iam::111122223333:role/aws-service-role/config.amazonaws.com/AWSServiceRoleForConfig"}}}}`
	anonymous := `{"readOnly":false,"userIdentity":{"type":"Unknown","principalId":"Anonymous"}}`
	user := `{"readOnly":false,"userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111122223333:user/app"},"userAgent":"aws-sdk-java/2.25.0"}`
	for _, event := range []changes.Event{
		changesEvent("pe1", "PutEvaluations", "config.amazonaws.com", at, service),
		changesEvent("pe2", "PutEvaluations", "config.amazonaws.com", at, service),
		changesEvent("tok", "Token_POST", "cognito-idp.amazonaws.com", at, anonymous),
		changesEvent("auth", "AdminInitiateAuth", "cognito-idp.amazonaws.com", at, user),
		changesEvent("login", "ConsoleLogin", "signin.amazonaws.com", at.Add(-30*time.Minute), anonymous),
		changesEvent("desc", "DescribeDomainConfiguration", "iot.amazonaws.com", at.Add(-90*time.Minute), user),
		changesEvent("tail", "ListMlflowApps", "sagemaker.amazonaws.com", at.Add(10*time.Minute), user),
		changesEvent("run", "RunInstances", "ec2.amazonaws.com", at, user),
	} {
		events.add(event, at.Add(-2*time.Hour))
		events.add(event, at.Add(-2*time.Hour))
	}
	if len(events.found) != 1 || events.found[0].EventName != "RunInstances" {
		t.Fatalf("found = %+v", events.found)
	}
	counts := events.countList()
	if len(counts) != 1 || counts[0].EventName != "PutEvaluations" || counts[0].Kind != storage.AWSChangeCountRoutine || counts[0].Events != 2 {
		t.Fatalf("counts = %+v", counts)
	}
	// An earlier poll covered up to an hour ago; this one settles up to
	// five minutes past at. The read an hour before that and the unsettled
	// tail are not counted again.
	previous := changes.Checkpoint{Covered: []changes.Interval{{From: at.Add(-3 * time.Hour), To: at.Add(-time.Hour)}}}
	covered := []changes.Interval{{From: at.Add(-2 * time.Hour), To: at.Add(5 * time.Minute)}}
	if got := events.notChangeCount(previous, covered); got != 3 {
		t.Fatalf("not changes = %d, want 3 (token, auth, login)", got)
	}
}

func changesEvent(id, name, source string, at time.Time, raw string) changes.Event {
	return changes.Event{ID: id, Name: name, Source: source, Time: at, Raw: raw}
}

// Under the lock, a pair any replica polled within half an interval is
// skipped; once the interval passes it is polled again.
func TestRecentlyPolledPairIsSkipped(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	now := time.Now().UTC()
	collector := New(h.store, h.limiter, WithHTTPClient(h.fake.HTTPClient()), WithSleep(noSleep), WithRetries(0), WithClock(func() time.Time { return now }),
		WithOptions(func() Options { return Options{ChangesInterval: 5 * time.Minute} }))
	if report, err := collector.Sync(context.Background(), target(productionAccount), KindChanges); err != nil || report.Units[0].Outcome != OutcomeCommitted {
		t.Fatalf("first poll = %+v, %v", report, err)
	}
	lookups := h.fake.OperationCount("cloudtrail:LookupEvents")
	report, err := collector.Sync(context.Background(), target(productionAccount), KindChanges)
	if err != nil {
		t.Fatal(err)
	}
	for _, unit := range report.Units {
		if unit.Outcome != OutcomeSkipped {
			t.Fatalf("recently polled pair = %+v", unit)
		}
	}
	if h.fake.OperationCount("cloudtrail:LookupEvents") != lookups {
		t.Fatal("a recently polled pair read CloudTrail again")
	}
	now = now.Add(5 * time.Minute)
	h.fake.SetClock(func() time.Time { return now })
	if report, err := collector.Sync(context.Background(), target(productionAccount), KindChanges); err != nil || report.Units[0].Outcome != OutcomeCommitted {
		t.Fatalf("poll after the interval = %+v, %v", report, err)
	}
}

// Clock skew compares AWS's Date with the middle of each round trip and
// keeps the smallest offset: a long paged read, a slow or retried call never
// reads as skew, and a real offset still shows.
func TestClockSkewIgnoresSlowAndPagedReads(t *testing.T) {
	sent := time.Date(2026, 11, 19, 2, 38, 0, 0, time.UTC)
	var skew clockSkew
	// A call that waited out retries for 40 s still gives an estimate from
	// the middle of its round trip, until a prompt answer replaces it.
	skew.sample(sent, sent.Add(40*time.Second), sent.Add(20*time.Second))
	if !skew.known || skew.precise || absDuration(skew.value) > time.Second {
		t.Fatalf("slow call estimate = %+v", skew)
	}
	// Pages answered across a 49 s read, each promptly.
	for page := 0; page < 50; page++ {
		at := sent.Add(time.Duration(page) * time.Second)
		skew.sample(at, at.Add(300*time.Millisecond), at.Truncate(time.Second))
	}
	if !skew.known || skew.value.Round(time.Second) != 0 {
		t.Fatalf("paged read skew = %s", skew.value)
	}
	var fast clockSkew
	fast.sample(sent, sent.Add(200*time.Millisecond), sent.Add(-20*time.Minute))
	if got := fast.value.Round(time.Second); got != 20*time.Minute {
		t.Fatalf("real skew = %s", got)
	}
}

// Each malformed event is counted once: the global stream re-reads
// us-east-1 but counts only events whose source it keeps.
func TestMalformedEventsCountedOnceAcrossGlobalStream(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioChangesMalformed)
	mustSync(t, h, target(productionAccount), KindChanges)
	answer, err := snapshot.NewChangeFeed(h.store).Answer(context.Background(), snapshot.FeedRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if answer.Sync.Dropped != 3 {
		t.Fatalf("dropped = %d, want 3 (no ID, no time, NUL name)", answer.Sync.Dropped)
	}
}

// With only slow answers there is still an estimate, and coverage is capped
// by the most the local clock can be ahead, so it never passes AWS time.
func TestClockSkewFromSlowAnswersNeverClaimsPastAWSTime(t *testing.T) {
	sent := time.Date(2026, 11, 19, 2, 38, 0, 0, time.UTC)
	var skew clockSkew
	// Every answer takes 30 s; AWS is really 10 s behind the local clock
	// and stamped each answer at the end of its round trip.
	for page := 0; page < 5; page++ {
		at := sent.Add(time.Duration(page) * 30 * time.Second)
		skew.sample(at, at.Add(30*time.Second), at.Add(30*time.Second-10*time.Second))
	}
	if !skew.known || skew.precise {
		t.Fatalf("no estimate from slow answers: %+v", skew)
	}
	if skew.ahead() < 10*time.Second {
		t.Fatalf("bound %s under the real 10 s offset: coverage could pass AWS time", skew.ahead())
	}
}

// An event a cut-short window could not count is counted when a later
// window of the same poll reads its minute in full, and only once.
func TestEventCountedWhenALaterWindowReadsItsMinute(t *testing.T) {
	at := time.Date(2026, 11, 9, 12, 0, 30, 0, time.UTC)
	events := newPollEvents(productionAccount, testRegion, DefaultRoutineEvents())
	routine := changesEvent("r1", "UpdateInstanceInformation", "ssm.amazonaws.com", at, `{"userIdentity":{"type":"AWSService","invokedBy":"ssm.amazonaws.com"}}`)
	// The forward window stopped part-way: its read starts after this
	// event's minute.
	events.add(routine, at.Add(time.Minute))
	if len(events.countList()) != 0 {
		t.Fatal("an event outside the fully read minutes was counted")
	}
	// The back-fill reads that minute in full.
	events.add(routine, at.Add(-time.Hour))
	events.add(routine, at.Add(-time.Hour))
	if counts := events.countList(); len(counts) != 1 || counts[0].Events != 1 {
		t.Fatalf("counts = %+v", counts)
	}
}

// Credential answers are credential failures, an opt-in refusal is a
// disabled region (a real gap until Settings records it), and a host that
// does not resolve is collector_down, never a disabled region.
func TestPollErrorReasonsNeverGuessARegionOff(t *testing.T) {
	healthy, failing := env{identity: AccountHealthHealthy}, env{identity: AccountHealthFailing}
	for code, want := range map[string]snapshot.ChangeGapReason{
		failing.resolve(errorCode(&smithy.GenericAPIError{Code: "UnrecognizedClientException"})): snapshot.GapCredentialsInvalid,
		failing.resolve(errorCode(&smithy.GenericAPIError{Code: "AuthFailure"})):                 snapshot.GapCredentialsInvalid,
		healthy.resolve(errorCode(&smithy.GenericAPIError{Code: "OptInRequired"})):               snapshot.GapRegionNotEnabled,
		CodeNotInRegion: snapshot.GapCollectorDown,
	} {
		if got := snapshot.ChangeGapReasonForCode(code); got != want {
			t.Errorf("code %s = %s, want %s", code, got, want)
		}
	}
}

// A disabled opt-in region answers UnrecognizedClientException, but so does
// an enabled one that refuses the token. With the account's identity check
// passing or not known, the account's opt-in status (DescribeRegions lists
// the Region as not opted in) is what makes it a Region that is not
// enabled; with the check failing it is a credential failure. Inventory
// units follow the same rule. With every read in the Region refused as not
// enabled the Region is off, before and after Settings records it: no gap
// and no Region of the answer. A credential failure stays a real gap.
func TestUnrecognizedClientLabelledByAccountHealth(t *testing.T) {
	regions := []string{testRegion, fakeaws.NotEnabledRegion}
	for _, tc := range []struct {
		health AccountHealth
		code   string
		reason snapshot.ChangeGapReason
	}{
		{AccountHealthHealthy, "region_disabled", ""},
		{AccountHealthUnknown, "region_disabled", ""},
		{AccountHealthFailing, "no_server_identity", snapshot.GapCredentialsInvalid},
	} {
		h := newHarness(t, fakeaws.ScenarioRegionNotEnabled, WithAccountHealth(func(string) AccountHealth { return tc.health }))
		report := mustSync(t, h, target(productionAccount, regions...), KindChanges, KindInventory)
		checked := map[string]bool{}
		for _, unit := range report.Units {
			// CloudTrail and Lambda answer UnrecognizedClientException;
			// Auto Scaling, a query service, answers InvalidClientTokenId.
			if unit.Unit.Region != fakeaws.NotEnabledRegion || unit.Unit.Service != snapshot.ChangeService && unit.Unit.Service != "lambda" && unit.Unit.Service != "auto-scaling" {
				continue
			}
			checked[unit.Unit.Service] = true
			if unit.ErrorCode != tc.code {
				t.Fatalf("health %d: %s/%s code = %q, want %q", tc.health, unit.Unit.Region, unit.Unit.Service, unit.ErrorCode, tc.code)
			}
		}
		if len(checked) != 3 {
			t.Fatalf("units checked = %v", checked)
		}
		scope := []snapshot.ScopeAccount{{Account: productionAccount, Regions: regions}}
		feed := snapshot.NewChangeFeed(h.store, snapshot.WithScope(func(context.Context) ([]snapshot.ScopeAccount, bool, error) { return scope, true, nil }))
		answer, err := feed.Answer(context.Background(), snapshot.FeedRequest{})
		if err != nil {
			t.Fatal(err)
		}
		reason := ""
		for _, gap := range answer.Gaps {
			if gap.Region == fakeaws.NotEnabledRegion {
				reason = gap.Reason
			}
		}
		if reason != string(tc.reason) || answer.Complete != (tc.reason == "") {
			t.Fatalf("health %d: gap %q (complete %v), want %q", tc.health, reason, answer.Complete, tc.reason)
		}
		if tc.reason == "" {
			for _, entry := range answer.Regions {
				if entry.Region == fakeaws.NotEnabledRegion {
					t.Fatalf("health %d: a Region every read found off is offered: %+v", tc.health, answer.Regions)
				}
			}
		}
		if tc.health != AccountHealthHealthy {
			continue
		}
		// Settings records the region as off: it has nothing to read, so it
		// is neither a gap nor a Region of the answer.
		scope = []snapshot.ScopeAccount{{Account: productionAccount, Regions: []string{testRegion}, NotEnabled: []string{fakeaws.NotEnabledRegion}}}
		confirmed, err := feed.Answer(context.Background(), snapshot.FeedRequest{})
		if err != nil {
			t.Fatal(err)
		}
		for _, gap := range confirmed.Gaps {
			if gap.Region == fakeaws.NotEnabledRegion {
				t.Fatalf("confirmed region keeps gap %+v", gap)
			}
		}
		for _, entry := range confirmed.Regions {
			if entry.Region == fakeaws.NotEnabledRegion {
				t.Fatalf("regions = %+v", confirmed.Regions)
			}
		}
	}
}

// Each email-named user's failed attempts are counted under its own keyed
// hash, never under the masked ARN they share; any other principal's count
// has no hash. With no hash loaded the email-named users share one count.
func TestFailedAttemptsCountedPerEmailNamedCaller(t *testing.T) {
	at := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	failed := func(id, arn string) changes.Event {
		return changesEvent(id, "UpdateService", "ecs.amazonaws.com", at, `{"userIdentity":{"type":"IAMUser","arn":"`+arn+`"},"errorCode":"AccessDenied"}`)
	}
	callers := []string{"arn:aws:iam::111122223333:user/ana@example.com", "arn:aws:iam::111122223333:user/bob@example.com", "arn:aws:iam::111122223333:user/ci"}
	count := func(t *testing.T) []storage.AWSChangeCount {
		events := newPollEvents(productionAccount, testRegion, DefaultRoutineEvents())
		for index, arn := range callers {
			for call := range 3 {
				events.add(failed(fmt.Sprintf("e%d-%d", index, call), arn), at.Add(-time.Hour))
			}
		}
		return events.countList()
	}
	t.Run("keyed", func(t *testing.T) {
		model.SetPrincipalKeySecret([]byte("collect-test-secret-of-32-bytes!"))
		t.Cleanup(func() { model.SetPrincipalKeySecret(nil) })
		keys := map[string]int64{}
		for _, count := range count(t) {
			masked := strings.Contains(count.Actor, changes.MaskedEmail)
			if masked == (count.ActorKey == "") {
				t.Fatalf("count %+v: a masked caller must carry its hash, any other none", count)
			}
			keys[count.Actor+" "+count.ActorKey] += count.Events
		}
		ana, bob := model.PrincipalKey(callers[0]), model.PrincipalKey(callers[1])
		if len(keys) != 3 || ana == bob || keys[maskedARN(callers[0])+" "+ana] != 3 || keys[maskedARN(callers[1])+" "+bob] != 3 || keys[callers[2]+" "] != 3 {
			t.Fatalf("counts = %v; want 3 for each email-named caller under its hash and 3 for ci", keys)
		}
	})
	t.Run("no key", func(t *testing.T) {
		keys := map[string]int64{}
		for _, count := range count(t) {
			keys[count.Actor+" "+count.ActorKey] += count.Events
		}
		if len(keys) != 2 || keys[maskedARN(callers[0])+" "] != 6 {
			t.Fatalf("counts = %v; want the two email-named callers sharing one count of 6", keys)
		}
	})
}

// maskedARN is arn with its email-shaped user name masked, as the feed
// stores it.
func maskedARN(arn string) string {
	return arn[:strings.LastIndex(arn, "/")+1] + changes.MaskedEmail
}

// With us-east-1 read, each poll reads its CloudTrail pages once, for the
// account's global stream and the us-east-1 pair alike: the global-service
// events go to the global stream and the rest to us-east-1, each stored
// once; each pair keeps its own coverage, and a later poll reads on from
// it without counting an event twice.
func TestUsEast1PagesReadOncePerPoll(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	at := clock.Now().Add(-10 * time.Minute)
	for index, event := range []struct{ name, source string }{
		{"AddRoleToInstanceProfile", "iam.amazonaws.com"}, {"RemoveRoleFromInstanceProfile", "iam.amazonaws.com"},
		{"CreateRole", "iam.amazonaws.com"}, {"AuthorizeSecurityGroupIngress", "ec2.amazonaws.com"}, {"CreateVolume", "ec2.amazonaws.com"},
	} {
		h.fake.AddEvent(fakeaws.Event{Account: productionAccount, Region: testRegion, Name: event.name, Source: event.source,
			At: at.Add(time.Duration(index) * time.Second), Principal: "arn:aws:iam::" + productionAccount + ":role/karpenter"})
	}
	stored := func() map[string][]string {
		t.Helper()
		out := map[string][]string{}
		for _, region := range []string{model.GlobalRegion, testRegion} {
			result, err := h.store.Changes(context.Background(), snapshot.Query{Account: productionAccount, Region: region}, clock.Now().Add(-time.Hour), clock.Now().Add(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			for _, change := range result.Changes {
				if change.EventName == "AddRoleToInstanceProfile" || change.EventName == "RemoveRoleFromInstanceProfile" || change.EventName == "CreateRole" ||
					change.EventName == "AuthorizeSecurityGroupIngress" || change.EventName == "CreateVolume" {
					out[region] = append(out[region], change.EventName)
				}
			}
		}
		return out
	}
	before := h.fake.OperationCount("cloudtrail:LookupEvents")
	report := mustSync(t, h, target(productionAccount), KindChanges)
	pages := h.fake.OperationCount("cloudtrail:LookupEvents") - before
	if report.Failed() != 0 || pages != 1 {
		t.Fatalf("one poll of us-east-1 and the global stream made %d LookupEvents calls (units %+v); want one page read once", pages, report.Units)
	}
	first := stored()
	if len(first[model.GlobalRegion]) != 3 || len(first[testRegion]) != 2 {
		t.Fatalf("stored %v; want the 3 IAM events under global and the 2 EC2 events under us-east-1, each once", first)
	}
	for _, region := range []string{model.GlobalRegion, testRegion} {
		checkpoint, err := h.store.Checkpoint(productionAccount, region)
		if err != nil || len(checkpoint.Covered) == 0 || checkpoint.ErrorCode != "" {
			t.Fatalf("%s checkpoint = %+v, %v; want its own coverage", region, checkpoint, err)
		}
	}
	// A later poll reads on from each pair's coverage: one page again, and
	// nothing stored twice.
	clock.Advance(5 * time.Minute)
	before = h.fake.OperationCount("cloudtrail:LookupEvents")
	mustSync(t, h, target(productionAccount), KindChanges)
	if pages := h.fake.OperationCount("cloudtrail:LookupEvents") - before; pages != 1 {
		t.Fatalf("the next poll made %d LookupEvents calls; want one", pages)
	}
	if again := stored(); len(again[model.GlobalRegion]) != 3 || len(again[testRegion]) != 2 {
		t.Fatalf("after the next poll stored %v; want each event once", again)
	}
}

// A first poll that reads a day of CloudTrail back reports the pages
// beyond its steady stretch as catch-up; the next poll, reading only what
// is new, reports none. The daily projection leaves catch-up out.
func TestChangePollReportsItsCatchUp(t *testing.T) {
	pageSize := changePageSize
	t.Cleanup(func() { changePageSize = pageSize })
	changePageSize = 2
	clock := &fakeClock{now: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}
	ledger := newLedgerRecorder()
	h := harnessAt(t, fakeaws.ScenarioChangesQuiet, clock, WithCallLedger(ledger.record))
	for index := range 40 {
		h.fake.AddEvent(fakeaws.Event{Account: productionAccount, Region: "eu-west-1", Name: "PutRule", Source: "events.amazonaws.com",
			At: clock.Now().Add(-time.Duration(index+1) * 30 * time.Minute), Principal: "arn:aws:iam::" + productionAccount + ":role/deployer"})
	}
	poll := func() UnitReport {
		t.Helper()
		for _, unit := range mustSync(t, h, target(productionAccount, "eu-west-1"), KindChanges).Units {
			if unit.Unit.Region == "eu-west-1" {
				return unit
			}
		}
		t.Fatal("no eu-west-1 change poll")
		return UnitReport{}
	}
	first := poll()
	if first.Outcome != OutcomeCommitted || first.CatchUp < first.Calls-2 || first.CatchUp == 0 {
		t.Fatalf("the first poll = %+v; want its back-fill pages reported as catch-up", first)
	}
	// The ledger keeps the catch-up pages on their own row, so the daily
	// floor read from it, by any replica or after a restart, leaves them
	// out.
	rows := map[string]int64{}
	for _, row := range ledger.rows(t) {
		if row.Region == "eu-west-1" {
			rows[row.Source] += row.Calls
		}
	}
	if rows[CatchUpSource] != int64(first.CatchUp) || rows[snapshot.ChangeService] != int64(first.Calls-first.CatchUp) {
		t.Fatalf("ledger rows %v; want %d steady and %d catch-up calls", rows, first.Calls-first.CatchUp, first.CatchUp)
	}
	clock.Advance(5 * time.Minute)
	if next := poll(); next.Outcome != OutcomeCommitted || next.CatchUp != 0 {
		t.Fatalf("the next poll = %+v; want no catch-up", next)
	}
	// Polled every 20 minutes, as a quiet Region is, with writes spread
	// over the hour before: each sweep reads back further than one every
	// 5 minutes would, and that is its steady stretch, not catch-up.
	for index := range 30 {
		h.fake.AddEvent(fakeaws.Event{Account: productionAccount, Region: "eu-west-1", Name: "PutRule", Source: "events.amazonaws.com",
			At: clock.Now().Add(time.Duration(index*4-60) * time.Minute), Principal: "arn:aws:iam::" + productionAccount + ":role/deployer"})
	}
	for range 2 * changeSweepEvery {
		clock.Advance(QuietChangesInterval)
		if next := poll(); next.Outcome != OutcomeCommitted || next.CatchUp != 0 || next.Backlog {
			t.Fatalf("a poll 20 minutes after the last = %+v; want no catch-up", next)
		}
	}
}

// The pages a steady poll reads too are counted as steady by where the
// read reaches, newest first, not by how full they are: sparse pages in the
// steady stretch (a slow hour, a filter AWS applies after paging) are
// steady cost; only the pages past it are catch-up. A back-fill window is
// catch-up throughout.
func TestSteadyPagesFollowWhereTheReadReaches(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	steadyFrom := now.Add(-35 * time.Minute)
	sparse := windowRead{window: changes.Interval{From: now.Add(-24 * time.Hour), To: now}, pages: 5,
		pageOldest: []time.Time{now.Add(-10 * time.Minute), now.Add(-20 * time.Minute), now.Add(-30 * time.Minute), now.Add(-3 * time.Hour), now.Add(-10 * time.Hour)}}
	if got := sparse.steadyPages(steadyFrom); got != 4 {
		t.Fatalf("three sparse pages in the steady stretch and the page that reaches past it: %d steady; want 4", got)
	}
	empty := windowRead{window: changes.Interval{From: now.Add(-10 * time.Minute), To: now}, pages: 2, pageOldest: []time.Time{{}, {}}}
	if got := empty.steadyPages(steadyFrom); got != 2 {
		t.Fatalf("pages with no event in the steady stretch: %d steady; want 2", got)
	}
	backfill := windowRead{window: changes.Interval{From: now.Add(-24 * time.Hour), To: now.Add(-2 * time.Hour)}, pages: 3,
		pageOldest: []time.Time{now.Add(-3 * time.Hour), now.Add(-8 * time.Hour), now.Add(-20 * time.Hour)}}
	if got := backfill.steadyPages(steadyFrom); got != 0 {
		t.Fatalf("a back-fill window: %d steady; want 0", got)
	}
}

// A malformed event counts once on the pair that keeps its source, even
// when one read holds two of that pair's windows (its forward window and a
// gap the union read covers too).
func TestMalformedEventCountsOncePerPair(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	read := windowRead{window: changes.Interval{From: now.Add(-3 * time.Hour), To: now}, from: now.Add(-3 * time.Hour), pages: 1,
		malformed: []string{"iam.amazonaws.com", "ec2.amazonaws.com", "ec2.amazonaws.com"}}
	twoWindows := []changes.Interval{{From: now.Add(-3 * time.Hour), To: now.Add(-2 * time.Hour)}, {From: now.Add(-30 * time.Minute), To: now}}
	regional := &pairPoll{region: testRegion, windows: twoWindows, events: newPollEvents(productionAccount, testRegion, nil)}
	global := &pairPoll{region: model.GlobalRegion, windows: twoWindows, events: newPollEvents(productionAccount, model.GlobalRegion, nil)}
	for _, one := range []*pairPoll{regional, global} {
		one.take(read, func(code string) string { return code }, false)
	}
	if regional.poll.Dropped != 2 || global.poll.Dropped != 1 {
		t.Fatalf("malformed counted %d on us-east-1 and %d on the global stream; want 2 and 1, once per pair", regional.poll.Dropped, global.poll.Dropped)
	}
	if len(regional.reads) != 2 {
		t.Fatalf("us-east-1 took %d parts of the read; want both its windows", len(regional.reads))
	}
}

// A us-east-1 poll that fails before it reads anything (no credentials)
// labels the account's global stream too, which it reads: its feed shows
// the stretch it could not read, with the cause, and its unit the failure.
func TestUsEast1PollThatCannotStartLabelsTheGlobalStream(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	tgt := target(productionAccount)
	tgt.Credentials = nil
	mustSync(t, h, tgt, KindChanges)
	for _, region := range []string{testRegion, model.GlobalRegion} {
		checkpoint, err := h.store.Checkpoint(productionAccount, region)
		if err != nil || checkpoint.ErrorCode != awsauth.ErrNoServerIdentity.Error() {
			t.Fatalf("%s checkpoint = %+v, %v; want the failure named", region, checkpoint, err)
		}
		stored, err := h.provider.(storage.AWSChangeFeedStore).AWSChangeFeed(context.Background(), tenancy.DefaultOrgScope(),
			storage.AWSChangeFeedQuery{Account: productionAccount, Region: region})
		if err != nil || len(stored.Gaps) == 0 {
			t.Fatalf("%s feed gaps = %+v, %v; want the stretch it could not read", region, stored.Gaps, err)
		}
	}
}

// Each poll stores the interval its pair is polled at, so the change list
// knows how old the pair's coverage gets on its own cadence: the base
// interval on the normal cadence, the scheduler's 20 minutes for a quiet
// Region.
func TestChangePollStoresItsPollInterval(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioChangesQuiet, clock)
	pollEvery := func() time.Duration {
		t.Helper()
		pair, err := h.store.ChangePair(context.Background(), productionAccount, "eu-west-1")
		if err != nil {
			t.Fatal(err)
		}
		return pair.PollEvery
	}
	mustSync(t, h, target(productionAccount, "eu-west-1"), KindChanges)
	if got := pollEvery(); got != 5*time.Minute {
		t.Fatalf("a poll on the normal cadence stored %s; want 5m", got)
	}
	clock.Advance(QuietChangesInterval)
	quiet := target(productionAccount, "eu-west-1")
	unit := model.Unit{Account: productionAccount, Region: "eu-west-1", Service: snapshot.ChangeService}
	quiet.cadences = map[string]time.Duration{unit.Key(): QuietChangesInterval}
	mustSync(t, h, quiet, KindChanges)
	if got := pollEvery(); got != QuietChangesInterval {
		t.Fatalf("a quiet Region's poll stored %s; want %s", got, QuietChangesInterval)
	}
}

// A poll due only to store a longer interval decides from the pair's
// record under its lock: it runs and stores the longer interval while the
// record holds a shorter one, and reads nothing once another replica's
// poll stored it.
func TestQuietSwitchPollDecidesFromThePairRecord(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioChangesQuiet, clock)
	const region = "eu-west-1"
	unit := model.Unit{Account: productionAccount, Region: region, Service: snapshot.ChangeService}
	switchPoll := func() UnitReport {
		t.Helper()
		tgt := target(productionAccount, region)
		tgt.cadences = map[string]time.Duration{unit.Key(): QuietChangesInterval}
		tgt.switches = map[string]bool{unit.Key(): true}
		report, err := h.collector.sync(context.Background(), tgt, []Kind{KindChanges}, map[string]bool{unit.Key(): true})
		if err != nil {
			t.Fatal(err)
		}
		for _, got := range report.Units {
			if got.Unit == unit {
				return got
			}
		}
		t.Fatalf("no report for %s: %+v", unit.Key(), report.Units)
		return UnitReport{}
	}
	stored := func() time.Duration {
		t.Helper()
		pair, err := h.store.ChangePair(context.Background(), productionAccount, region)
		if err != nil {
			t.Fatal(err)
		}
		return pair.PollEvery
	}
	mustSync(t, h, target(productionAccount, region), KindChanges)
	if got := stored(); got != 5*time.Minute {
		t.Fatalf("a poll on the normal cadence stored %s; want 5m", got)
	}
	clock.Advance(5 * time.Minute)
	if got := switchPoll(); got.Outcome != OutcomeCommitted || got.PairEvery != QuietChangesInterval || stored() != QuietChangesInterval {
		t.Fatalf("switch poll over a record of 5m = %+v, stored %s; want it to run and store %s", got, stored(), QuietChangesInterval)
	}
	lookups := h.fake.OperationCount("cloudtrail:LookupEvents")
	// Another replica's switch poll, minutes later: the record already
	// holds the quiet interval.
	clock.Advance(4 * time.Minute)
	got := switchPoll()
	if got.Outcome != OutcomeSkipped || !got.Waiting || got.PairEvery != QuietChangesInterval {
		t.Fatalf("switch poll over a record of %s = %+v; want it to wait and report the stored interval", QuietChangesInterval, got)
	}
	if extra := h.fake.OperationCount("cloudtrail:LookupEvents") - lookups; extra != 0 {
		t.Fatalf("a switch poll the record already settled read CloudTrail %d times; want none", extra)
	}
}
