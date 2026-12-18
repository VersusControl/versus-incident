package collect

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/graph"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// reportRule is a rule that reads only the credential report, to ask the
// issue kit what a read leaves it able to say.
type reportRule struct{}

func (reportRule) ID() string                            { return "credential-report-reader" }
func (reportRule) Kind() issues.Kind                     { return issues.KindSecurity }
func (reportRule) Inputs() []issues.Input                { return []issues.Input{{Service: serviceCredentialReport}} }
func (reportRule) Evaluate(issues.View) []issues.Finding { return nil }

// lines records the collector's log lines, formatted.
type lines struct {
	mu  sync.Mutex
	all []string
}

func (l *lines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, fmt.Sprintf(format, args...))
}

func (l *lines) count(part string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	count := 0
	for _, line := range l.all {
		if strings.Contains(line, part) {
			count++
		}
	}
	return count
}

// credentialRecordsOf are the stored credential records of the account, by
// subject.
func credentialRecordsOf(t *testing.T, h harness) map[string]model.Resource {
	t.Helper()
	out := map[string]model.Resource{}
	for _, resource := range exposureResources(t, h, productionAccount) {
		if kind := resource.Attributes[model.AttrKind]; resource.Service == serviceCredentialReport && (kind == "root" || kind == "user") {
			out[resource.Attributes[model.AttrSubject]] = resource
		}
	}
	return out
}

// generating turns on the optional data setting that lets the reader ask
// IAM to generate the credential report.
func generating(on bool) Option {
	return WithOptions(func() Options { return Options{GenerateCredentialReport: on} })
}

var reportUnit = model.Unit{Account: productionAccount, Region: model.GlobalRegion, Service: serviceCredentialReport}

func syncReport(t *testing.T, h harness) {
	t.Helper()
	if _, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, map[string]bool{reportUnit.Key(): true}); err != nil {
		t.Fatal(err)
	}
}

// The credential report reads as each of AWS's answers means, run twice
// an hour apart:
//   - not generated yet: with the optional setting on, the reader asks IAM
//     for one, once, and the read is "not read yet" with nothing to add;
//     the next run reads it. With the setting off, it never asks: "not
//     assessed", optional data off (never denied), with the setting as the
//     fix and no permission to add;
//   - being generated: not read yet, and nothing is asked;
//   - present and recent: read as of its own generation time;
//   - older than four hours: read as of its time and, with the setting on,
//     a new one asked for once; with it off, marked not refreshed;
//   - older than four hours and IAM denies the request: read, marked not
//     refreshed, not asked again;
//   - none and IAM denies the request: not assessed, add
//     iam:GenerateCredentialReport;
//   - a reader policy without GetCredentialReport: not assessed, add
//     iam:GetCredentialReport, logged once.
//
// No log line carries a user from the report.
func TestCredentialReportStates(t *testing.T) {
	type want struct {
		read      issues.Read
		add       string
		generates int64
		records   int
		refresh   string
		logged    int
	}
	for _, tc := range []struct {
		name           string
		state          fakeaws.CredentialReportState
		off            bool
		reportDenied   bool
		generateDenied bool
		first, second  want
		generatedAt    time.Duration
		// reason is the credential report's gap, when it has one.
		reason model.GapReason
	}{
		{name: "not present", state: fakeaws.CredentialReportNotPresent,
			first:  want{read: issues.ReadNotRead, generates: 1},
			second: want{read: issues.ReadOK, generates: 1, records: 2}},
		{name: "not present, setting off", state: fakeaws.CredentialReportNotPresent, off: true, reason: model.GapOptionalOff,
			first:  want{read: issues.ReadNotRead},
			second: want{read: issues.ReadNotRead}},
		{name: "being generated", state: fakeaws.CredentialReportGenerating,
			first:  want{read: issues.ReadNotRead},
			second: want{read: issues.ReadNotRead}},
		{name: "present", state: fakeaws.CredentialReportPresent,
			first:  want{read: issues.ReadOK, records: 2},
			second: want{read: issues.ReadOK, records: 2}, generatedAt: time.Hour},
		{name: "stale", state: fakeaws.CredentialReportStale,
			first:  want{read: issues.ReadOK, generates: 1, records: 2},
			second: want{read: issues.ReadOK, generates: 1, records: 2}, generatedAt: 6 * time.Hour},
		{name: "stale, setting off", state: fakeaws.CredentialReportStale, off: true,
			first:  want{read: issues.ReadOK, records: 2, refresh: "off"},
			second: want{read: issues.ReadOK, records: 2, refresh: "off"}, generatedAt: 6 * time.Hour},
		{name: "stale and generate denied", state: fakeaws.CredentialReportStale, generateDenied: true,
			first:  want{read: issues.ReadOK, generates: 1, records: 2, refresh: "denied"},
			second: want{read: issues.ReadOK, generates: 1, records: 2, refresh: "denied"}, generatedAt: 6 * time.Hour},
		{name: "not present and generate denied", state: fakeaws.CredentialReportNotPresent, generateDenied: true, reason: model.GapDenied,
			first:  want{read: issues.ReadNotRead, add: "iam:GenerateCredentialReport", generates: 1},
			second: want{read: issues.ReadNotRead, add: "iam:GenerateCredentialReport", generates: 1}},
		{name: "old reader policy", state: fakeaws.CredentialReportPresent, reportDenied: true,
			first:  want{read: issues.ReadNotRead, add: "iam:GetCredentialReport", logged: 1},
			second: want{read: issues.ReadNotRead, add: "iam:GetCredentialReport", logged: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
			logs := &lines{}
			h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, WithLogger(logs.logf), generating(!tc.off))
			h.fake.SetCredentialReport(tc.state)
			h.fake.SetCredentialReportDenied(tc.reportDenied)
			h.fake.SetGenerateCredentialReportDenied(tc.generateDenied)
			for run, expected := range []want{tc.first, tc.second} {
				if run == 1 {
					clock.Advance(time.Hour)
				}
				syncReport(t, h)
				where := fmt.Sprintf("run %d", run+1)
				view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
				if err != nil {
					t.Fatal(err)
				}
				assessed := issues.AssessWhere(reportRule{}, view, "")
				if got := view.Read(serviceCredentialReport); got != expected.read || strings.Join(assessed.Add, ",") != expected.add {
					t.Errorf("%s: read %s, add %v; want %s, add %q", where, got, assessed.Add, expected.read, expected.add)
				}
				if got := h.fake.OperationCount("iam:GenerateCredentialReport"); got != expected.generates {
					t.Errorf("%s: GenerateCredentialReport called %d times; want %d", where, got, expected.generates)
				}
				if tc.reason != "" {
					var reasons []model.GapReason
					for _, gap := range view.Gaps() {
						if gap.Service == serviceCredentialReport {
							reasons = append(reasons, gap.Reason)
						}
					}
					if len(reasons) == 0 || slices.ContainsFunc(reasons, func(reason model.GapReason) bool { return reason != tc.reason }) {
						t.Errorf("%s: credential report gaps %v; want %s", where, reasons, tc.reason)
					}
				}
				records := credentialRecordsOf(t, h)
				if len(records) != expected.records {
					t.Errorf("%s: %d credential records; want %d", where, len(records), expected.records)
				}
				root := records["arn:aws:iam::"+productionAccount+":root"]
				if expected.records > 0 {
					if got := root.Attributes[model.AttrRefresh]; got != expected.refresh {
						t.Errorf("%s: refresh %q; want %q", where, got, expected.refresh)
					}
					if want := clock.Now().Add(-tc.generatedAt).Format(time.RFC3339); tc.generatedAt > 0 && run == 0 && root.Attributes[model.AttrCheckedAt] != want {
						t.Errorf("%s: report as of %s; want %s", where, root.Attributes[model.AttrCheckedAt], want)
					}
				}
				if got := logs.count("service=" + serviceCredentialReport); got != expected.logged {
					t.Errorf("%s: %d log lines for the report; want %d: %q", where, got, expected.logged, logs.all)
				}
				if logs.count("versus-ci") != 0 || logs.count("<root_account>") != 0 {
					t.Errorf("%s: a log line carries the report's contents: %q", where, logs.all)
				}
			}
		})
	}
}

// A credential report Versus may not generate reads, on a coverage notice,
// as a missing or expired report with the optional setting and policy as
// the fix, whether the setting is off or the optional permission was never
// granted: nothing was removed. A reader policy without the base
// GetCredentialReport still reads as a permission to add back. AWS answers
// a missing and an expired report the same way to the collector.
func TestCredentialReportGapWordsNameTheOptionalFix(t *testing.T) {
	const optionalFix = "turn on optional data credential report (it needs iam:GenerateCredentialReport from the optional policy), " +
		"or run aws iam generate-credential-report"
	for _, tc := range []struct {
		name           string
		off            bool
		reportDenied   bool
		generateDenied bool
		cause, fix     string
	}{
		{name: "setting off", off: true,
			cause: "the IAM credential report is missing or expired, and Versus may not generate one", fix: "To fix: " + optionalFix},
		{name: "setting on, optional permission never granted", generateDenied: true,
			cause: "the IAM credential report is missing or expired, and Versus may not generate one", fix: "To fix: " + optionalFix},
		{name: "base read revoked", reportDenied: true,
			cause: "permission removed", fix: "Add iam:GetCredentialReport back to the Versus read role"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
			h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, generating(!tc.off))
			h.fake.SetCredentialReport(fakeaws.CredentialReportNotPresent)
			h.fake.SetCredentialReportDenied(tc.reportDenied)
			h.fake.SetGenerateCredentialReportDenied(tc.generateDenied)
			syncReport(t, h)
			view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
			if err != nil {
				t.Fatal(err)
			}
			unread := issues.UnreadOf(view, reportRule{}, "")
			if len(unread) != 1 {
				t.Fatalf("unread inputs = %+v; want the credential report", unread)
			}
			cause, fix := issues.UnreadWords(unread[0])
			if cause != tc.cause || fix != tc.fix {
				t.Fatalf("notice words for %+v = %q, %q; want %q, %q", unread[0], cause, fix, tc.cause, tc.fix)
			}
		})
	}
}

// A denied request to generate is kept in the unit's stored state: a
// restarted collector and a second replica on the same store don't ask
// again within the report's 4-hour cycle; after it one of them asks once.
func TestGenerateDenialSurvivesRestartAndReplicas(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, generating(true))
	h.fake.SetCredentialReport(fakeaws.CredentialReportNotPresent)
	h.fake.SetGenerateCredentialReportDenied(true)
	syncReport(t, h)
	replica := func() harness {
		other := h
		other.collector = New(h.store, h.limiter, WithHTTPClient(h.fake.HTTPClient()), WithSleep(noSleep), WithRetries(0),
			WithClock(clock.Now), generating(true))
		return other
	}
	for _, step := range []time.Duration{time.Hour, time.Hour, time.Hour + 59*time.Minute} {
		clock.Advance(step)
		syncReport(t, replica())
	}
	if got := h.fake.OperationCount("iam:GenerateCredentialReport"); got != 1 {
		t.Fatalf("restarted collectors within 4 h asked IAM %d times in all; want the first request only", got)
	}
	clock.Advance(time.Minute)
	syncReport(t, replica())
	if got := h.fake.OperationCount("iam:GenerateCredentialReport"); got != 2 {
		t.Fatalf("4 h after the denial IAM was asked %d times in all; want 2", got)
	}
}

// A permission granted after a denial shows within one cycle: the next
// request is 4 h after the denial, and it reads the report.
func TestGrantAfterDenialShowsWithinACycle(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, generating(true))
	h.fake.SetCredentialReport(fakeaws.CredentialReportNotPresent)
	h.fake.SetGenerateCredentialReportDenied(true)
	denied := clock.Now()
	syncReport(t, h)
	clock.Advance(30 * time.Minute)
	h.fake.SetGenerateCredentialReportDenied(false)
	for clock.Now().Before(denied.Add(4 * time.Hour)) {
		syncReport(t, h)
		if got := h.fake.OperationCount("iam:GenerateCredentialReport"); got != 1 {
			t.Fatalf("at %s IAM was asked %d times; want no request before 4 h after the denial", clock.Now().Sub(denied), got)
		}
		clock.Advance(30 * time.Minute)
	}
	syncReport(t, h)
	if got := h.fake.OperationCount("iam:GenerateCredentialReport"); got != 2 {
		t.Fatalf("4 h after the denial IAM was asked %d times in all; want 2", got)
	}
	clock.Advance(2 * time.Minute)
	syncReport(t, h)
	if len(credentialRecordsOf(t, h)) != 2 {
		t.Fatal("the report generated after the grant was not read")
	}
}

// While IAM takes 3 h to build a report it was asked for, the quick
// re-read runs only for 30 minutes after the request; then the report
// follows its 4-hour cadence from the last read, and is read then.
func TestSlowReportRechecksForHalfAnHourOnly(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, generating(true))
	h.fake.SetCredentialReport(fakeaws.CredentialReportNotPresent)
	h.fake.SetCredentialReportBuildTime(3 * time.Hour)
	tgt := target(productionAccount)
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return []Target{tgt} },
		func() Intervals { return Intervals{} }, nil, WithSchedulerClock(clock.Now))
	start := clock.Now()
	reads := func() int64 { return h.fake.OperationCount("iam:GetCredentialReport") }
	var early, late int64
	for clock.Now().Before(start.Add(4*time.Hour + 40*time.Minute)) {
		before := reads()
		scheduler.RunDue(context.Background())
		if clock.Now().Before(start.Add(30 * time.Minute)) {
			early += reads() - before
		} else {
			late += reads() - before
		}
		clock.Advance(time.Minute)
	}
	if early > 7 {
		t.Fatalf("%d reads in the first 30 minutes; want at most 7", early)
	}
	if late > 2 {
		t.Fatalf("%d reads from 30 minutes to 4 h 40 min; want the cadence's read only", late)
	}
	if len(credentialRecordsOf(t, h)) != 2 {
		t.Fatal("the report was not read once IAM had built it")
	}
}

// With the setting off the reader never asks IAM for a report, however
// long none exists or how old it is.
func TestGenerateOffNeverAsks(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	for _, state := range []fakeaws.CredentialReportState{fakeaws.CredentialReportNotPresent, fakeaws.CredentialReportStale} {
		h.fake.SetCredentialReport(state)
		for range 3 {
			clock.Advance(5 * time.Hour)
			syncReport(t, h)
		}
	}
	if got := h.fake.OperationCount("iam:GenerateCredentialReport"); got != 0 {
		t.Fatalf("with the setting off IAM was asked %d times; want 0", got)
	}
}

// A report IAM is slow to build is asked for once per cadence, however
// often the read is retried meanwhile.
func TestReportIsAskedForOncePerCadence(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, generating(true))
	h.fake.SetCredentialReport(fakeaws.CredentialReportNotPresent)
	h.fake.SetCredentialReportSlow(true)
	for run := range 17 {
		if run > 0 {
			clock.Advance(15 * time.Minute)
		}
		syncReport(t, h)
	}
	if got := h.fake.OperationCount("iam:GenerateCredentialReport"); got != 2 {
		t.Fatalf("17 runs 15 minutes apart asked IAM %d times; want 2 (at the start and 4 h later)", got)
	}
}

// A stale report the reader asked IAM to refresh is read again within
// minutes, not at the next four-hourly run: the scheduler re-reads it
// once IAM is done, and meanwhile the old report shows as of its time.
func TestRefreshedReportIsReadWithinMinutes(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, generating(true))
	h.fake.SetCredentialReport(fakeaws.CredentialReportStale)
	tgt := target(productionAccount)
	scheduler := NewScheduler(h.collector, func(context.Context) []Target { return []Target{tgt} },
		func() Intervals { return Intervals{} }, nil, WithSchedulerClock(clock.Now))
	scheduler.RunDue(context.Background())
	asked := clock.Now()
	root := credentialRecordsOf(t, h)["arn:aws:iam::"+productionAccount+":root"]
	if want := asked.Add(-6 * time.Hour).Format(time.RFC3339); root.Attributes[model.AttrCheckedAt] != want {
		t.Fatalf("first read as of %s; want the stale report's %s", root.Attributes[model.AttrCheckedAt], want)
	}
	for range 6 {
		clock.Advance(time.Minute)
		scheduler.RunDue(context.Background())
	}
	root = credentialRecordsOf(t, h)["arn:aws:iam::"+productionAccount+":root"]
	if want := asked.Add(time.Minute).Format(time.RFC3339); root.Attributes[model.AttrCheckedAt] != want {
		t.Fatalf("six minutes later the report reads as of %s; want the new one of %s", root.Attributes[model.AttrCheckedAt], want)
	}
	if got := h.fake.OperationCount("iam:GenerateCredentialReport"); got != 1 {
		t.Fatalf("IAM was asked %d times; want once", got)
	}
}

// A report that is missing a column the rules read, cut short, or without
// the root user's row is not read: the last records stay, the read is a
// gap, and nothing resolves. "N/A", "no_information" and "not_supported"
// are no time.
func TestCredentialReportShapes(t *testing.T) {
	header := strings.Join(fakeaws.CredentialReportColumns(), ",")
	root := "<root_account>,arn:aws:iam::111122223333:root,2022-10-22T06:38:07Z,true,no_information,2022-10-23T06:38:07Z,not_supported,true," +
		"false,N/A,N/A,N/A,N/A,false,N/A,N/A,N/A,N/A,false,N/A,false,N/A"
	user := "ops,arn:aws:iam::111122223333:user/ops,2024-01-02T03:04:05Z,true,N/A,N/A,N/A,false," +
		"true,2024-01-02T03:04:05Z,N/A,N/A,N/A,false,N/A,N/A,N/A,N/A,false,N/A,false,N/A"
	c := &call{unit: reportUnit, partition: "aws"}
	records, ok := c.credentialRecords([]byte(header+"\n"+root+"\n"+user), time.Now(), "")
	if !ok || len(records) != 2 {
		t.Fatalf("a well-formed report: %d records, %v", len(records), ok)
	}
	ops := records[1].Attributes
	keys := model.DecodeAccessKeys(ops[model.AttrAccessKeys])
	if ops[model.AttrPasswordUsed] != "" || records[0].Attributes[model.AttrPasswordUsed] != "" || len(keys) != 1 || !keys[0].LastUsed.IsZero() {
		t.Fatalf("N/A and no_information read as times: %v, keys %+v", ops, keys)
	}
	without := strings.Replace(header, "access_key_2_last_used_date", "access_key_2_last_used", 1)
	for name, content := range map[string]string{
		"a column the rules read is missing": without + "\n" + root + "\n" + user,
		"the last row is cut short":          header + "\n" + root + "\n" + user[:40],
		"no root row":                        header + "\n" + user,
		"only a header":                      header,
		"not a CSV":                          "<html>",
	} {
		if records, ok := c.credentialRecords([]byte(content), time.Now(), ""); ok {
			t.Errorf("%s: read %d records; want not read", name, len(records))
		}
	}
}

// A malformed report never resolves the identity issues: the read is a
// gap and the last good records stay.
func TestMalformedReportKeepsTheLastRecords(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	syncReport(t, h)
	h.fake.SetCredentialReportMalformed(true)
	clock.Advance(5 * time.Hour)
	syncReport(t, h)
	view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
	if err != nil {
		t.Fatal(err)
	}
	if read := view.Read(serviceCredentialReport); read != issues.ReadNotRead || len(credentialRecordsOf(t, h)) != 2 {
		t.Fatalf("malformed report: read %s with %d records; want not read with the last 2", read, len(credentialRecordsOf(t, h)))
	}
}

// The credential report records keep a user's password, MFA and keys as
// the report gives them, and nothing that is a secret.
func TestCredentialRecordsFromTheEstateReport(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioEstateHubSpoke)
	unit := model.Unit{Account: fakeaws.EstateWorkloads, Region: model.GlobalRegion, Service: serviceCredentialReport}
	if _, err := h.collector.sync(context.Background(), target(fakeaws.EstateWorkloads, fakeaws.EstateHomeRegion), []Kind{KindInventory},
		map[string]bool{unit.Key(): true}); err != nil {
		t.Fatal(err)
	}
	result, err := h.store.Resources(context.Background(), snapshot.Query{Account: fakeaws.EstateWorkloads, Service: serviceCredentialReport, PolicyEntries: true})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]model.Resource{}
	for _, resource := range result.Resources {
		byName[resource.Name] = resource
	}
	reporting := byName["svc-reporting"]
	keys := model.DecodeAccessKeys(reporting.Attributes[model.AttrAccessKeys])
	if len(keys) != 2 || !keys[0].Active || keys[0].LastUsed.IsZero() || !keys[1].LastUsed.IsZero() || reporting.Attributes[model.AttrPassword] != "no" {
		t.Fatalf("svc-reporting = %+v, keys %+v", reporting, keys)
	}
	if glass := byName["break-glass"]; glass.Attributes[model.AttrPassword] != "yes" || glass.Attributes[model.AttrPasswordUsed] != "" ||
		glass.Attributes[model.AttrMFA] != "no" {
		t.Fatalf("break-glass = %+v; a password never used has no use time", glass)
	}
	if root := byName["root"]; root.Attributes[model.AttrKind] != "root" || root.Attributes[model.AttrMFA] != "yes" || root.Attributes[model.AttrAccessKeys] != "" {
		t.Fatalf("root = %+v", root)
	}
	if len(byName) != 6 {
		t.Fatalf("%d records; want root and 5 users", len(byName))
	}
}

// The trust conditions a CI role can carry, in every operator form AWS
// accepts, judged for GitHub, GitLab and Terraform Cloud; any other OIDC
// provider is "other", and an EKS cluster's issuer or Cognito is no CI
// trust at all.
func TestCITrustConditionForms(t *testing.T) {
	statement := func(provider, conditions string) string {
		return `{"Effect":"Allow","Principal":{"Federated":"arn:aws:iam::111122223333:oidc-provider/` + provider + `"},` +
			`"Action":"sts:AssumeRoleWithWebIdentity","Condition":{` + conditions + `}}`
	}
	policy := func(statements ...string) string {
		return `{"Version":"2012-10-17","Statement":[` + strings.Join(statements, ",") + `]}`
	}
	const gh = "token.actions.githubusercontent.com"
	// A made-up EKS issuer, built here because its ID has the shape of a
	// secret key.
	eksIssuer := "oidc.eks.eu-south-2.amazonaws.com/id/" + strings.Repeat("2", 8) + "00A1B2C3D4E5F6A7B8C9D0E1F"
	aud := `"StringEquals":{"` + gh + `:aud":"sts.amazonaws.com"}`
	for _, tc := range []struct {
		name, document         string
		provider, pinning, sub string
		none, unrecognised     bool
	}{
		// Mixed roles: each statement judged by its own provider.
		{name: "pinned GitHub beside an unknown provider",
			document: policy(statement(gh, `"StringEquals":{"`+gh+`:sub":"repo:acme/app:ref:refs/heads/main"}`),
				statement("agent.buildkite.com", `"StringLike":{"agent.buildkite.com:sub":"organization:acme:*"}`)),
			provider: ProviderGitHub, pinning: PinningPinned, unrecognised: true},
		{name: "pinned GitHub beside an unpinned GitLab",
			document: policy(statement(gh, `"StringEquals":{"`+gh+`:sub":"repo:acme/app:ref:refs/heads/main"}`),
				statement("gitlab.com", `"StringLike":{"gitlab.com:sub":"project_path:platform/*"}`)),
			provider: ProviderGitLab, pinning: PinningWildcard, sub: "project_path:platform/*"},
		// GitHub, the survey's shapes.
		{name: "StringLike list pinned to one repository's branch and environment",
			document: policy(statement(gh, aud+`,"StringLike":{"`+gh+`:sub":["repo:example-org/payments-api:ref:refs/heads/main","repo:example-org/payments-api:environment:production"]}`)),
			provider: ProviderGitHub, pinning: PinningPinned},
		{name: "StringLike single value over the organization, aud under ForAllValues",
			document: `{"Version":"2012-10-17","Statement":{"Effect":"Allow","Principal":{"Federated":"arn:aws:iam::111122223333:oidc-provider/` + gh +
				`"},"Action":"sts:AssumeRoleWithWebIdentity","Condition":{"StringLike":{"` + gh + `:sub":"repo:example-org/*"},` +
				`"ForAllValues:StringEquals":{"` + gh + `:aud":"sts.amazonaws.com"}}}}`,
			provider: ProviderGitHub, pinning: PinningWildcard, sub: "repo:example-org/*"},
		{name: "StringEquals single value", document: policy(statement(gh, `"StringEquals":{"`+gh+`:sub":"repo:acme/app:ref:refs/heads/main"}`)),
			provider: ProviderGitHub, pinning: PinningPinned},
		{name: "StringEquals reads a wildcard literally", document: policy(statement(gh, `"StringEquals":{"`+gh+`:sub":"repo:acme/*"}`)),
			provider: ProviderGitHub, pinning: PinningPinned},
		{name: "StringEqualsIgnoreCase list", document: policy(statement(gh, `"StringEqualsIgnoreCase":{"`+gh+`:sub":["repo:Acme/App:ref:refs/heads/main"]}`)),
			provider: ProviderGitHub, pinning: PinningPinned},
		{name: "StringLike wildcard after the repository", document: policy(statement(gh, `"StringLike":{"`+gh+`:sub":"repo:acme/app:*"}`)),
			provider: ProviderGitHub, pinning: PinningPinned},
		{name: "StringLike wildcard inside the repository name", document: policy(statement(gh, `"StringLike":{"`+gh+`:sub":"repo:acme/app-*:ref:refs/heads/main"}`)),
			provider: ProviderGitHub, pinning: PinningWildcard, sub: "repo:acme/app-*:ref:refs/heads/main"},
		{name: "StringLike any owner", document: policy(statement(gh, `"StringLike":{"`+gh+`:sub":"repo:*/app:*"}`)),
			provider: ProviderGitHub, pinning: PinningWildcard, sub: "repo:*/app:*"},
		{name: "StringLike everything", document: policy(statement(gh, `"StringLike":{"`+gh+`:sub":"*"}`)),
			provider: ProviderGitHub, pinning: PinningWildcard, sub: "*"},
		// A GitHub subject is repo:<owner>/<name>:<context>: a second "/"
		// in the repository part matches no token.
		{name: "StringLike a path under a repository matches no token",
			document: policy(statement(gh, `"StringLike":{"`+gh+`:sub":"repo:example-org/airflow-pipelines/*"}`)),
			provider: ProviderGitHub, pinning: PinningNever, sub: "repo:example-org/airflow-pipelines/*"},
		{name: "StringLike a wildcard over repository names stays a wildcard",
			document: policy(statement(gh, `"StringLike":{"`+gh+`:sub":"repo:example-org/airflow-pipelines*"}`)),
			provider: ProviderGitHub, pinning: PinningWildcard, sub: "repo:example-org/airflow-pipelines*"},
		{name: "StringLike a value no token matches beside a loose one",
			document: policy(statement(gh, `"StringLike":{"`+gh+`:sub":["repo:example-org/airflow-pipelines/*","repo:example-org/*"]}`)),
			provider: ProviderGitHub, pinning: PinningWildcard, sub: "repo:example-org/*"},
		{name: "StringLike a value no token matches beside a pinned one",
			document: policy(statement(gh, `"StringLike":{"`+gh+`:sub":["repo:example-org/airflow-pipelines/*","repo:example-org/data-glue-jobs:*"]}`)),
			provider: ProviderGitHub, pinning: PinningPinned},
		{name: "StringLike list with one loose value", document: policy(statement(gh, `"StringLike":{"`+gh+`:sub":["repo:acme/app:*","repo:acme/*"]}`)),
			provider: ProviderGitHub, pinning: PinningWildcard, sub: "repo:acme/*"},
		{name: "ForAnyValue:StringLike over the organization", document: policy(statement(gh, `"ForAnyValue:StringLike":{"`+gh+`:sub":["repo:acme/*"]}`)),
			provider: ProviderGitHub, pinning: PinningWildcard, sub: "repo:acme/*"},
		{name: "ForAnyValue:StringEquals pinned", document: policy(statement(gh, `"ForAnyValue:StringEquals":{"`+gh+`:sub":["repo:acme/app:environment:prod"]}`)),
			provider: ProviderGitHub, pinning: PinningPinned},
		{name: "a loose and a pinned condition are both required: pinned",
			document: policy(statement(gh, `"StringLike":{"`+gh+`:sub":"repo:acme/*"},"StringEquals":{"`+gh+`:sub":"repo:acme/app:ref:refs/heads/main"}`)),
			provider: ProviderGitHub, pinning: PinningPinned},
		{name: "aud only", document: policy(statement(gh, aud)), provider: ProviderGitHub, pinning: PinningNoSubject},
		{name: "no condition", document: `{"Statement":[{"Effect":"Allow","Principal":{"Federated":"arn:aws:iam::111122223333:oidc-provider/` + gh +
			`"},"Action":"sts:AssumeRoleWithWebIdentity"}]}`, provider: ProviderGitHub, pinning: PinningNoSubject},
		{name: "StringNotLike narrows nothing", document: policy(statement(gh, `"StringNotLike":{"`+gh+`:sub":"repo:evil/*"}`)),
			provider: ProviderGitHub, pinning: PinningNoSubject},
		{name: "StringLikeIfExists narrows nothing", document: policy(statement(gh, `"StringLikeIfExists":{"`+gh+`:sub":"repo:acme/app:*"}`)),
			provider: ProviderGitHub, pinning: PinningNoSubject},
		{name: "ForAllValues:StringLike narrows nothing", document: policy(statement(gh, `"ForAllValues:StringLike":{"`+gh+`:sub":["repo:acme/app:*"]}`)),
			provider: ProviderGitHub, pinning: PinningNoSubject},
		{name: "the key's case does not matter", document: policy(statement(gh, `"StringLike":{"Token.Actions.GitHubUserContent.com:SUB":"repo:acme/*"}`)),
			provider: ProviderGitHub, pinning: PinningWildcard, sub: "repo:acme/*"},
		{name: "a GitHub Enterprise issuer path", document: policy(statement(gh+"/acme-corp", `"StringLike":{"`+gh+`/acme-corp:sub":"repo:acme/*"}`)),
			provider: ProviderGitHub, pinning: PinningWildcard, sub: "repo:acme/*"},
		{name: "the weakest statement wins", document: policy(statement(gh, `"StringEquals":{"`+gh+`:sub":"repo:acme/app:ref:refs/heads/main"}`), statement(gh, aud)),
			provider: ProviderGitHub, pinning: PinningNoSubject},
		// GitLab.
		{name: "GitLab project pinned", document: policy(statement("gitlab.com", `"StringLike":{"gitlab.com:sub":"project_path:platform/deploy:ref_type:branch:ref:*"}`)),
			provider: ProviderGitLab, pinning: PinningPinned},
		{name: "GitLab every project of a group", document: policy(statement("gitlab.com", `"StringLike":{"gitlab.com:sub":"project_path:platform/*"}`)),
			provider: ProviderGitLab, pinning: PinningWildcard, sub: "project_path:platform/*"},
		{name: "self-hosted GitLab known by its subject",
			document: policy(statement("gitlab.example.com", `"StringLike":{"gitlab.example.com:sub":"project_path:platform/*:ref_type:branch:ref:main"}`)),
			provider: ProviderGitLab, pinning: PinningWildcard, sub: "project_path:platform/*:ref_type:branch:ref:main"},
		// Terraform Cloud.
		{name: "Terraform Cloud workspace pinned",
			document: policy(statement("app.terraform.io", `"StringLike":{"app.terraform.io:sub":"organization:acme:project:*:workspace:prod-network:run_phase:*"}`)),
			provider: ProviderTerraform, pinning: PinningPinned},
		{name: "Terraform Cloud every workspace",
			document: policy(statement("app.terraform.io", `"StringLike":{"app.terraform.io:sub":"organization:acme:project:*:workspace:*:run_phase:*"}`)),
			provider: ProviderTerraform, pinning: PinningWildcard, sub: "organization:acme:project:*:workspace:*:run_phase:*"},
		{name: "Terraform Cloud the whole organization", document: policy(statement("app.terraform.io", `"StringLike":{"app.terraform.io:sub":"organization:acme:*"}`)),
			provider: ProviderTerraform, pinning: PinningWildcard, sub: "organization:acme:*"},
		{name: "Terraform Cloud audience only", document: policy(statement("app.terraform.io", `"StringEquals":{"app.terraform.io:aud":"aws.workload.identity"}`)),
			provider: ProviderTerraform, pinning: PinningNoSubject},
		// Other providers.
		{name: "an unknown OIDC provider", document: policy(statement("agent.buildkite.com", `"StringLike":{"agent.buildkite.com:sub":"organization:acme:*"}`)),
			provider: ProviderOther, pinning: PinningWildcard, sub: "organization:acme:*"},
		{name: "an EKS cluster's service account is not CI",
			document: policy(statement(eksIssuer, `"StringEquals":{"`+eksIssuer+`:sub":"system:serviceaccount:payments:payments-api"}`)),
			none:     true},
		{name: "Cognito is not CI", document: `{"Statement":[{"Effect":"Allow","Principal":{"Federated":"cognito-identity.amazonaws.com"},` +
			`"Action":"sts:AssumeRoleWithWebIdentity","Condition":{"StringEquals":{"cognito-identity.amazonaws.com:aud":"eu-west-1:pool"}}}]}`, none: true},
		{name: "a SAML provider is not CI", document: `{"Statement":[{"Effect":"Allow","Principal":{"Federated":"arn:aws:iam::111122223333:saml-provider/AWSSSO_0a1b2c3d4e5f6a7b_DO_NOT_DELETE"},` +
			`"Action":["sts:AssumeRoleWithSAML","sts:TagSession"]}]}`, none: true},
		{name: "a deny statement is not a trust", document: `{"Statement":[{"Effect":"Deny","Principal":{"Federated":"arn:aws:iam::111122223333:oidc-provider/` + gh +
			`"},"Action":"sts:AssumeRoleWithWebIdentity"}]}`, none: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ciTrustOf(tc.document)
			if tc.none {
				if ok {
					t.Fatalf("judged %+v; want no CI trust", got)
				}
				return
			}
			if want := (CITrust{Provider: tc.provider, Pinning: tc.pinning, Subject: tc.sub, Unrecognised: tc.unrecognised}); !ok || got != want {
				t.Fatalf("got %+v (%v); want %+v", got, ok, want)
			}
		})
	}
}

// The estate's roles keep only who must give an ExternalId, never the
// ExternalId; the role use read reads only the roles another account may
// assume, with their last use and whether they are administrators.
func TestRoleTrustFactsAndRoleUse(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioEstateHubSpoke)
	only := map[string]bool{}
	for _, service := range []string{identityService, serviceRoleUse} {
		only[model.Unit{Account: fakeaws.EstateData, Region: model.GlobalRegion, Service: service}.Key()] = true
	}
	if _, err := h.collector.sync(context.Background(), target(fakeaws.EstateData, fakeaws.EstateHomeRegion), []Kind{KindInventory}, only); err != nil {
		t.Fatal(err)
	}
	result, err := h.store.Resources(context.Background(), snapshot.Query{Account: fakeaws.EstateData, PolicyEntries: true})
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(result.Resources)
	if strings.Contains(string(encoded), fakeaws.EstateExternalIDValue) {
		t.Fatal("a stored resource carries the vendor's ExternalId")
	}
	roles, uses := map[string]model.Resource{}, map[string]model.Resource{}
	for _, resource := range result.Resources {
		switch resource.Service {
		case identityService:
			roles[resource.Name] = resource
		case serviceRoleUse:
			uses[resource.Name] = resource
		}
	}
	if got := roles["vendor-monitoring"].Attributes[model.AttrExternalIDFor]; got != fakeaws.EstateVendor {
		t.Fatalf("vendor trust ExternalId principals = %q; want the vendor account", got)
	}
	if got := roles["gha-etl-deploy"].Attributes; got[model.AttrCIProvider] != ProviderGitHub || got[model.AttrCIPinning] != PinningPinned {
		t.Fatalf("gha-etl-deploy trust = %v; want GitHub pinned", got)
	}
	// Cross-account roles only: not the SSO, service, service-account and
	// GitHub-only roles.
	var names []string
	for name := range uses {
		names = append(names, name)
	}
	want := []string{"batch-export", "etl-reader", "gha-etl-deploy", "lz-admin", "lz-security-audit", "vendor-monitoring"}
	if strings.Join(sortedStrings(names), ",") != strings.Join(want, ",") {
		t.Fatalf("role use read %v; want %v", sortedStrings(names), want)
	}
	if admin := uses["lz-admin"].Attributes; admin[model.AttrAdmin] != "yes" || admin[model.AttrLastUsed] != "never" {
		t.Fatalf("lz-admin use = %v; want an administrator never used", admin)
	}
	if vendor := uses["vendor-monitoring"].Attributes; vendor[model.AttrAdmin] != "no" || vendor[model.AttrLastUsed] == "never" || vendor[model.AttrLastUsed] == "" {
		t.Fatalf("vendor-monitoring use = %v; want read-only, used", vendor)
	}
}

func sortedStrings(values []string) []string {
	out := append([]string(nil), values...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// 300 roles an outside account may assume: each run reads as many roles as
// fit the identity budget (three calls each: last use, attached and inline
// policies, so 39 in 120 calls), rotating, and never goes over it; the read
// is complete within eight runs, after which the rotation keeps refreshing
// them.
func TestRoleUseReachesCompleteOverRuns(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, WithOptions(func() Options { return Options{CallBudgets: DefaultCallBudgets()} }))
	h.fake.SetCrossAccountRoles(300)
	unit := model.Unit{Account: productionAccount, Region: model.GlobalRegion, Service: serviceRoleUse}
	complete := 0
	for run := 1; run <= 10; run++ {
		clock.Advance(24 * time.Hour)
		report, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, map[string]bool{unit.Key(): true})
		if err != nil {
			t.Fatal(err)
		}
		if calls := report.Units[0].Calls; calls > DefaultCallBudgets()[SourceIdentity] {
			t.Fatalf("run %d made %d calls, over the identity budget", run, calls)
		}
		view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
		if err != nil {
			t.Fatal(err)
		}
		if view.Read(serviceRoleUse) == issues.ReadOK && complete == 0 {
			complete = run
		}
	}
	if complete == 0 || complete > 6 {
		t.Fatalf("role use complete after run %d; want within 6 runs, last use first", complete)
	}
	answered := 0
	for _, resource := range exposureResources(t, h, productionAccount) {
		if resource.Service == serviceRoleUse && resource.Attributes[model.AttrLastUsed] != "" {
			answered++
		}
	}
	if answered != 300 {
		t.Fatalf("%d roles answered; want 300", answered)
	}
}

// A run spends the identity budget on last use first: a full window of
// GetRole reads, the verdicts pending until a run has budget left for the
// role's policies. Every verdict follows within a bounded number of runs,
// in the same order on every replay, and none is read before its role's
// last use.
func TestRoleAdminVerdictsFollowLastUse(t *testing.T) {
	replay := func() (map[string]int, map[string]int) {
		clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
		h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, WithOptions(func() Options { return Options{CallBudgets: DefaultCallBudgets()} }))
		h.fake.SetCrossAccountRoles(300)
		unit := model.Unit{Account: productionAccount, Region: model.GlobalRegion, Service: serviceRoleUse}
		usedAt, judgedAt := map[string]int{}, map[string]int{}
		for run := 1; run <= 10; run++ {
			clock.Advance(24 * time.Hour)
			if _, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, map[string]bool{unit.Key(): true}); err != nil {
				t.Fatal(err)
			}
			pending := 0
			for _, resource := range exposureResources(t, h, productionAccount) {
				if resource.Service != serviceRoleUse || !strings.HasSuffix(resource.ARN, "#use") {
					continue
				}
				if resource.Attributes[model.AttrLastUsed] != "" && usedAt[resource.ARN] == 0 {
					usedAt[resource.ARN] = run
				}
				switch admin := resource.Attributes[model.AttrAdmin]; admin {
				case "yes", "no":
					if judgedAt[resource.ARN] == 0 {
						judgedAt[resource.ARN] = run
					}
				case adminPending:
					pending++
				default:
					t.Fatalf("run %d: role %s admin %q, not read %q; want a verdict or pending", run, resource.ARN, admin, resource.Attributes[model.AttrNotRead])
				}
			}
			if run == 1 && (len(usedAt) != maxRoleUseReads || pending == 0) {
				t.Fatalf("run 1: %d roles' last use read, %d verdicts pending; want a full window of %d last uses before any policy read",
					len(usedAt), pending, maxRoleUseReads)
			}
		}
		return usedAt, judgedAt
	}
	usedAt, judgedAt := replay()
	if len(usedAt) != 300 || len(judgedAt) != 300 {
		t.Fatalf("%d last uses and %d verdicts after 10 runs; want all 300 of each", len(usedAt), len(judgedAt))
	}
	for arn, run := range judgedAt {
		if run < usedAt[arn] {
			t.Fatalf("role %s judged on run %d before its last use on run %d", arn, run, usedAt[arn])
		}
	}
	againUsed, againJudged := replay()
	if !maps.Equal(usedAt, againUsed) || !maps.Equal(judgedAt, againJudged) {
		t.Fatal("a replay read the roles in another order; want the same rotation every time")
	}
}

// A role use run that does not commit stores nothing it read, so its
// windows (where the rotations start, how far changes were matched, the
// changed roles carried over) stay where the last committed run left
// them.
func TestUncommittedRoleUseRunKeepsItsWindows(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, WithOptions(func() Options { return Options{CallBudgets: DefaultCallBudgets()} }))
	h.fake.SetCrossAccountRoles(300)
	unit := model.Unit{Account: productionAccount, Region: model.GlobalRegion, Service: serviceRoleUse}
	sync := func() UnitReport {
		t.Helper()
		clock.Advance(24 * time.Hour)
		report, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, map[string]bool{unit.Key(): true})
		if err != nil {
			t.Fatal(err)
		}
		return report.Units[0]
	}
	windows := func() map[string]rotation {
		out := map[string]rotation{}
		for name, value := range h.collector.rotationsOf(unit) {
			if strings.HasPrefix(name, windowPrefix) {
				out[name] = value
			}
		}
		return out
	}
	if report := sync(); report.Outcome != OutcomeCommitted {
		t.Fatalf("first run = %+v; want committed", report)
	}
	committed := windows()
	if committed[windowPrefix+serviceRoleUse].start == 0 {
		t.Fatalf("windows after the first run = %+v; want the last use window moved on", committed)
	}
	h.fake.SetThrottle(2)
	if report := sync(); report.Outcome == OutcomeCommitted {
		t.Fatalf("throttled run = %+v; want it not committed", report)
	}
	h.fake.SetThrottle(0)
	if got := windows(); !reflect.DeepEqual(got, committed) {
		t.Fatalf("windows after a run that did not commit = %+v; want the committed run's %+v", got, committed)
	}
}

// 5,000 detached volumes in a Region: the read stops at its cap within a
// few calls, says it is capped, and keeps no volume as a Topology node.
func TestDetachedVolumesAreCappedAndNotInventory(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	h.fake.SetDetachedVolumes(5000, 30*24*time.Hour)
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: serviceVolumes}
	report, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, map[string]bool{unit.Key(): true})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Units) != 1 || report.Units[0].Calls != 2 {
		t.Fatalf("report %+v; want one unit run of 2 calls (two pages of 500)", report.Units)
	}
	view, err := issues.NewSnapshotSource(h.store).View(context.Background(), productionAccount)
	if err != nil {
		t.Fatal(err)
	}
	if read := view.ReadIn(serviceVolumes, testRegion); read != issues.ReadCapped {
		t.Fatalf("volume read %s; want capped", read)
	}
	var records []model.Resource
	for _, resource := range exposureResources(t, h, productionAccount) {
		if resource.Service == serviceVolumes {
			records = append(records, resource)
			if resource.Type != model.SettingType || resource.Attributes[model.AttrCreatedBy] != "cluster:"+fakeaws.WorldVolumeCluster {
				t.Fatalf("volume record %+v", resource)
			}
		}
	}
	if len(records) != maxVolumeReads {
		t.Fatalf("%d volume records; want the cap of %d", len(records), maxVolumeReads)
	}
	for _, node := range graph.Build(records, nil, nil).Nodes {
		if strings.Contains(node.ID, ":volume/") {
			t.Fatalf("volume %s is a Topology node", node.ID)
		}
	}
}

// A volume's detach time comes from the stored DetachVolume change, so a
// volume created long ago and detached yesterday is judged from yesterday.
func TestVolumeDetachTimeFromStoredChanges(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetDetachedVolumes(2, 400*24*time.Hour)
	volume := model.ARN("aws", "ec2", testRegion, productionAccount, "volume/vol-00000000000000001")
	detached := clock.Now().Add(-26 * time.Hour)
	change := model.Change{ID: "detach-1", Time: detached, Account: productionAccount, Region: testRegion, Service: "ec2",
		EventName: "DetachVolume", Resources: []string{volume}}
	if err := h.store.AppendChanges(productionAccount, testRegion, []model.Change{change},
		[]changes.Interval{{From: clock.Now().Add(-48 * time.Hour), To: clock.Now()}}, ""); err != nil {
		t.Fatal(err)
	}
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: serviceVolumes}
	if _, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, map[string]bool{unit.Key(): true}); err != nil {
		t.Fatal(err)
	}
	stored := exposureResources(t, h, productionAccount)
	if got := stored[volume+"#available"].Attributes[model.AttrDetachedAt]; got != detached.Format(time.RFC3339) {
		t.Fatalf("detached volume's detach time %q; want %s", got, detached.Format(time.RFC3339))
	}
	other := model.ARN("aws", "ec2", testRegion, productionAccount, "volume/vol-00000000000000000")
	if got := stored[other+"#available"].Attributes; got[model.AttrDetachedAt] != "" || got[model.AttrCreatedAt] == "" {
		t.Fatalf("volume with no detach change = %v; want its creation time only", got)
	}
}

// A GitHub trust condition is judged against the subjects GitHub really
// issues: repo:<owner>/<name>:ref:refs/heads/<branch>,
// repo:<owner>/<name>:environment:<env>, repo:<owner>/<name>:pull_request
// and repo:<owner>/<name>:ref:refs/tags/<tag>. A pattern that pins one
// repository pins; a wildcard over owners or names is loose; a pattern
// with a second "/" in the repository part matches none of them.
func TestGitHubSubjectPatterns(t *testing.T) {
	subjects := []string{"repo:o/r:ref:refs/heads/x", "repo:o/r:environment:e", "repo:o/r:pull_request", "repo:o/r:ref:refs/tags/v1",
		"repo:o/other:ref:refs/heads/main"}
	for _, tc := range []struct {
		pattern      string
		pins, never  bool
		matchesSomeR bool
	}{
		{pattern: "repo:o/r:ref:refs/heads/x", pins: true, matchesSomeR: true},
		{pattern: "repo:o/r:*", pins: true, matchesSomeR: true},
		{pattern: "repo:o/r:environment:*", pins: true, matchesSomeR: true},
		{pattern: "repo:o/r:pull_request", pins: true, matchesSomeR: true},
		{pattern: "repo:o/*", matchesSomeR: true},
		{pattern: "repo:o/r*", matchesSomeR: true},
		{pattern: "repo:*/r:*", matchesSomeR: true},
		{pattern: "repo:o/*/*", matchesSomeR: true},
		{pattern: "repo:o/r/*", never: true},
		{pattern: "repo:o/r/x:*", pins: true, never: true},
		{pattern: "repo:o/r:ref:refs/heads/*", pins: true, matchesSomeR: true},
	} {
		if got := neverMatches(ProviderGitHub, tc.pattern); got != tc.never {
			t.Errorf("neverMatches(%q) = %v; want %v", tc.pattern, got, tc.never)
		}
		if !tc.never {
			if got := pinsRepository(ProviderGitHub, tc.pattern); got != tc.pins {
				t.Errorf("pinsRepository(%q) = %v; want %v", tc.pattern, got, tc.pins)
			}
		}
		// Whether the pattern matches any real subject must agree.
		matched := false
		for _, subject := range subjects {
			if likeMatch(tc.pattern, subject) {
				matched = true
			}
		}
		if matched != tc.matchesSomeR {
			t.Errorf("%q matches a real subject: %v; want %v", tc.pattern, matched, tc.matchesSomeR)
		}
		if tc.never && matched {
			t.Errorf("%q is judged to match no token, but matches a real subject", tc.pattern)
		}
	}
}

// likeMatch is IAM StringLike: "*" any run of characters, "?" one.
func likeMatch(pattern, value string) bool {
	if pattern == "" {
		return value == ""
	}
	switch pattern[0] {
	case '*':
		for index := 0; index <= len(value); index++ {
			if likeMatch(pattern[1:], value[index:]) {
				return true
			}
		}
		return false
	case '?':
		return value != "" && likeMatch(pattern[1:], value[1:])
	}
	return value != "" && value[0] == pattern[0] && likeMatch(pattern[1:], value[1:])
}
