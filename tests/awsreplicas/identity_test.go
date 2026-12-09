package awsreplicas

// The identity tests run the AWS identity and leftover rules end to end on
// the same real server binary, Postgres database and in-code fake AWS as
// the reliability and exposure tests (reliability_test.go): the credential
// report with its optional generation turned off and on, a refused request
// to generate it, the previous release's reader policy, the S3 actions
// taken away, and the account labels a user sets or that can't be read.
//
// They skip unless the variables reliability_test.go lists are set.

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// identityRules are the identity and leftover rule IDs.
var identityRules = []string{
	"access-key-old-in-use", "root-access-key-or-use", "console-user-without-mfa",
	"role-trusts-unknown-account", "ci-trust-unpinned", "detached-volumes",
}

// credentialRules are the rules that read the credential report.
var credentialRules = []string{"access-key-old-in-use", "root-access-key-or-use", "console-user-without-mfa"}

const trustRule = "role-trusts-unknown-account"

// identityWant are the 8 identity and leftover issues of the fake estate
// with the security tooling account labelled by a user
// (pkg/aws/rules/identity_estate_test.go).
var identityWant = []wantIssue{
	{fakeaws.EstateWorkloads, "access-key-old-in-use", "high", regexp.MustCompile(`^Access key of user svc-legacy-sync is over 2 years old and still in use$`), false},
	{fakeaws.EstateWorkloads, "access-key-old-in-use", "high", regexp.MustCompile(`^Access key of user svc-reporting is over 1 year old and still in use$`), false},
	{fakeaws.EstateShared, "root-access-key-or-use", "critical", regexp.MustCompile(`^The root user has an access key that was used in the last 90 days$`), false},
	{fakeaws.EstateData, "console-user-without-mfa", "high", regexp.MustCompile(`^Console user analyst signs in without MFA$`), false},
	{fakeaws.EstateShared, "ci-trust-unpinned", "high", regexp.MustCompile(`^Role ci-runner lets every GitHub repository matching repo:example-org/\* assume it$`), false},
	{fakeaws.EstateData, trustRule, "medium", regexp.MustCompile(`^Role vendor-monitoring trusts unknown account ` + fakeaws.EstateVendor + `$`), false},
	{fakeaws.EstateData, trustRule, "medium", regexp.MustCompile(`^2 roles trust unknown account ` + fakeaws.EstateOutside + `$`), false},
	{fakeaws.EstateData, "detached-volumes", "medium", regexp.MustCompile(`^12 volumes left behind by cluster estate-dat, 1\.2 TiB, not encrypted$`), false},
}

// identityOwners are the stable owners of the identity issues, by the
// wanted issue: the user's or role's ARN, the account root, the unknown
// account the roles trust, or the cluster the volumes were created by.
var identityOwners = func() map[string]*regexp.Regexp {
	owners := []string{
		`^arn:aws:iam::` + fakeaws.EstateWorkloads + `:user/svc-legacy-sync$`,
		`^arn:aws:iam::` + fakeaws.EstateWorkloads + `:user/svc-reporting$`,
		`^arn:aws:iam::` + fakeaws.EstateShared + `:root$`,
		`^arn:aws:iam::` + fakeaws.EstateData + `:user/analyst$`,
		`^arn:aws:iam::` + fakeaws.EstateShared + `:role/(.+/)?ci-runner$`,
		`^` + fakeaws.EstateVendor + `$`,
		`^` + fakeaws.EstateOutside + `$`,
		`^arn:aws:eks:` + fakeaws.EstateHomeRegion + `:` + fakeaws.EstateData + `:cluster/estate-dat$`,
	}
	out := map[string]*regexp.Regexp{}
	for index, w := range identityWant {
		out[w.String()] = regexp.MustCompile(owners[index])
	}
	return out
}()

// identityNegatives are the real-shape identity negatives of the estate: a
// listed identity issue that names one is a false alarm. The landing-zone
// roles trust the management account (labelled from the organization) and
// the security tooling account (labelled by the user); the rest trust
// connected accounts, the organization, AWS services, the SSO provider,
// the clusters' service accounts, deleted principals, or pin GitHub; the
// users have deactivated or young unused keys, or a password never used;
// the workloads cluster's volumes are days old, the data cluster's newest
// two days old.
var identityNegatives = []string{
	"lz-admin", "lz-security-audit", "gha-payments-deploy", "network-deployer", "image-promoter", "etl-reader",
	"legacy-cross-deploy", "payments-api-irsa", "orders-worker-irsa", "scheduler-tag-audit", "AWSReservedSSO", "eks-node",
	"lambda-exec", "svc-s3-export", "break-glass", "deploy-bot", "estate-wkl", "13 volumes",
}

func identityNegativesListed(items []listedIssue) []string {
	var out []string
	for _, item := range items {
		if !slices.Contains(identityRules, item.Rule) {
			continue
		}
		for _, negative := range identityNegatives {
			if strings.Contains(item.Title, negative) || strings.Contains(item.Owner, negative) {
				out = append(out, negative+": "+item.String())
			}
		}
	}
	return out
}

// wantedOwner finds the wanted owner of an identity or exposure issue.
func wantedOwner(w wantIssue) (*regexp.Regexp, bool) {
	if owner, ok := exposureOwners[w.String()]; ok {
		return owner, true
	}
	owner, ok := identityOwners[w.String()]
	return owner, ok
}

// itemsOfRules keeps the listed issues of the named rules.
func itemsOfRules(items []listedIssue, rules ...string) []listedIssue {
	var out []listedIssue
	for _, item := range items {
		if slices.Contains(rules, item.Rule) {
			out = append(out, item)
		}
	}
	return out
}

func itemStrings(items []listedIssue) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.String())
	}
	sort.Strings(out)
	return out
}

// wantOf keeps the wanted issues of the named rules.
func wantOf(want []wantIssue, rules ...string) []wantIssue {
	var out []wantIssue
	for _, w := range want {
		if slices.Contains(rules, w.rule) {
			out = append(out, w)
		}
	}
	return out
}

// wantIn keeps the wanted issues of the named accounts.
func wantIn(want []wantIssue, accounts []string) []wantIssue {
	var out []wantIssue
	for _, w := range want {
		if slices.Contains(accounts, w.account) {
			out = append(out, w)
		}
	}
	return out
}

// wantWithout drops the wanted issues of the named rules.
func wantWithout(want []wantIssue, rules ...string) []wantIssue {
	var out []wantIssue
	for _, w := range want {
		if !slices.Contains(rules, w.rule) {
			out = append(out, w)
		}
	}
	return out
}

// accountRuleRows builds "account rule add=..." rows, sorted, for each
// account and rule.
func accountRuleRows(accounts, rules []string, add string) []string {
	var out []string
	for _, account := range accounts {
		for _, rule := range rules {
			out = append(out, account+" "+rule+" add="+add)
		}
	}
	sort.Strings(out)
	return out
}

// multiLogged lists the denial lines logged more than once.
func multiLogged(denials map[string]int) []string {
	var out []string
	for key, n := range denials {
		if n > 1 {
			out = append(out, fmt.Sprintf("%s x%d", key, n))
		}
	}
	sort.Strings(out)
	return out
}

// putLabel labels an account known, as a user does on Settings.
func (s session) putLabel(t *testing.T, account, name string) {
	t.Helper()
	got := s.do(http.MethodPut, "/api/admin/aws/accounts/labels/"+account, `{"label":"known","name":"`+name+`"}`)
	if got.status != http.StatusOK {
		t.Fatalf("%s: label %s = %d %.300s", s.r.name, account, got.status, got.body)
	}
}

// ---- coverage notices ----

// coverageCheck compares the channel messages sent since a change of
// reads with what the alert path promises (pkg/aws/issues alerts.go,
// AlertCoverage): one coverage notice for each open high or critical issue
// whose input is no longer read, naming it, and nothing else; no page.
// misleading lists the notices that tell the user to add a permission back
// when it is an optional permission that was never granted (optional set).
func coverageCheck(messages []string, items []listedIssue, optional bool) (problems, misleading []string) {
	var notices []string
	for _, message := range messages {
		if strings.Contains(message, "Coverage notice") {
			notices = append(notices, message)
		} else {
			problems = append(problems, "not a coverage notice: "+message)
		}
	}
	want := 0
	for _, item := range items {
		if item.Severity != "high" && item.Severity != "critical" {
			continue
		}
		want++
		found := 0
		for _, notice := range notices {
			if strings.Contains(notice, item.Title) {
				found++
			}
		}
		if found != 1 {
			problems = append(problems, fmt.Sprintf("%d coverage notices name %q, want 1", found, item.Title))
		}
	}
	if len(notices) != want {
		problems = append(problems, fmt.Sprintf("%d coverage notices for %d open high or critical issues", len(notices), want))
	}
	if optional {
		for _, notice := range notices {
			if strings.Contains(notice, "permission removed") || strings.Contains(notice, " back to the Versus read role") {
				misleading = append(misleading, notice)
			}
		}
	}
	return problems, misleading
}

// ---- the held first-read summary ----

// firstReadPending lists every pending first-read entry of the issues.
const firstReadPending = `jsonb_array_elements(CASE WHEN jsonb_typeof(payload->'alerted'->'pending') = 'array'
	THEN payload->'alerted'->'pending' ELSE '[]'::jsonb END) WITH ORDINALITY AS pending(entry, ord)`

// oldestFirstRead is the recorded time of the oldest first-read alert not
// yet sent; empty when there is none.
func (d *database) oldestFirstRead() string {
	out := d.texts(`SELECT coalesce(min(entry->>'recorded_at'), '') FROM aws_issues, ` + firstReadPending + ` WHERE entry->>'group' = 'first-read'`)
	if len(out) == 0 {
		return ""
	}
	return out[0]
}

// shiftFirstRead moves the recorded time of every first-read alert not yet
// sent to 16 minutes ago, past issues.FirstReadSettle, as if the summary
// had waited that long. It returns the issues it changed. A write the
// server makes at the same moment may undo it; the caller repeats.
func (d *database) shiftFirstRead() int {
	d.t.Helper()
	result, err := d.db.Exec(`UPDATE aws_issues SET payload = jsonb_set(payload, '{alerted,pending}', (
		SELECT jsonb_agg(CASE WHEN entry->>'group' = 'first-read' AND (entry->>'recorded_at')::timestamptz > now() - interval '16 minutes'
			THEN jsonb_set(entry, '{recorded_at}', to_jsonb(to_char((now() - interval '16 minutes') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')))
			ELSE entry END ORDER BY ord) FROM ` + firstReadPending + `))
		WHERE EXISTS (SELECT 1 FROM ` + firstReadPending + ` WHERE entry->>'group' = 'first-read' AND (entry->>'recorded_at')::timestamptz > now() - interval '16 minutes')`)
	if err != nil {
		d.t.Fatalf("shift the held first-read alerts: %v", err)
	}
	n, _ := result.RowsAffected()
	return int(n)
}

// ---- the credential report as IAM keeps it ----

// reportSim plays IAM's credential report for every account the front
// serves: none until a request to generate one, built after build, then
// read as of its own generation time; expired once expire is called. It
// keeps every call it answered.
type reportSim struct {
	mu       sync.Mutex
	build    time.Duration
	accounts map[string]*simReport
	calls    []reportCall
}

type simReport struct {
	generated, askedAt time.Time
	building, expired  bool
}

type reportCall struct {
	At                         time.Time
	Account, Operation, Answer string
}

func (c reportCall) String() string {
	return c.At.Format("15:04:05") + " " + c.Account + " " + c.Operation + " " + c.Answer
}

func newReportSim(build time.Duration) *reportSim {
	return &reportSim{build: build, accounts: map[string]*simReport{}}
}

func (r *reportSim) report(account string) *simReport {
	state := r.accounts[account]
	if state == nil {
		state = &simReport{}
		r.accounts[account] = state
	}
	return state
}

// present gives every account in accounts a report generated age ago.
func (r *reportSim) present(age time.Duration, accounts ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, account := range accounts {
		*r.report(account) = simReport{generated: time.Now().UTC().Add(-age)}
	}
}

// expire makes every account's report expired, as IAM answers 4 hours on.
func (r *reportSim) expire() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, state := range r.accounts {
		state.expired, state.building = true, false
	}
}

func (r *reportSim) note(account, operation, answer string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, reportCall{At: time.Now().UTC(), Account: account, Operation: operation, Answer: answer})
}

func (r *reportSim) log() []reportCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// countOf counts the calls of one operation and answer ("" any) from since.
func (r *reportSim) countOf(account, operation, answer string, since time.Time) int {
	n := 0
	for _, call := range r.log() {
		if (account == "" || call.Account == account) && call.Operation == operation && (answer == "" || call.Answer == answer) && !call.At.Before(since) {
			n++
		}
	}
	return n
}

const iamNamespace = `https://iam.amazonaws.com/doc/2010-05-08/`

func iamFault(writer http.ResponseWriter, status int, code, message string) {
	writer.Header().Set("Content-Type", "text/xml")
	writer.WriteHeader(status)
	fmt.Fprintf(writer, `<ErrorResponse xmlns="%s"><Error><Type>Sender</Type><Code>%s</Code><Message>%s</Message></Error><RequestId>qa-report</RequestId></ErrorResponse>`,
		iamNamespace, code, message)
}

func iamAnswer(writer http.ResponseWriter, operation, inner string) {
	writer.Header().Set("Content-Type", "text/xml")
	fmt.Fprintf(writer, `<%sResponse xmlns="%s"><%sResult>%s</%sResult><ResponseMetadata><RequestId>qa-report</RequestId></ResponseMetadata></%sResponse>`,
		operation, iamNamespace, operation, inner, operation, operation)
}

// serve answers GetCredentialReport or GenerateCredentialReport.
func (r *reportSim) serve(writer http.ResponseWriter, account, operation string) {
	now := time.Now().UTC()
	r.mu.Lock()
	state := r.report(account)
	if state.building && !now.Before(state.askedAt.Add(r.build)) {
		state.building, state.expired, state.generated = false, false, state.askedAt.Add(r.build)
	}
	snapshot := *state
	answer := ""
	if operation == "GenerateCredentialReport" {
		switch {
		case state.building:
			answer = "INPROGRESS"
		case !state.generated.IsZero() && !state.expired && now.Sub(state.generated) < 4*time.Hour:
			answer = "COMPLETE"
		default:
			state.building, state.askedAt = true, now
			answer = "STARTED"
		}
	}
	r.mu.Unlock()
	if operation == "GenerateCredentialReport" {
		r.note(account, operation, answer)
		iamAnswer(writer, operation, "<State>"+answer+"</State><Description>qa report</Description>")
		return
	}
	switch {
	case snapshot.building:
		r.note(account, operation, "ReportInProgress")
		iamFault(writer, http.StatusNotFound, "ReportInProgress", "Report generation in progress")
	case snapshot.expired:
		r.note(account, operation, "ReportExpired")
		iamFault(writer, http.StatusGone, "ReportExpired", "The report has expired")
	case snapshot.generated.IsZero():
		r.note(account, operation, "ReportNotPresent")
		iamFault(writer, http.StatusGone, "ReportNotPresent", "Report not present")
	default:
		r.note(account, operation, "report")
		content := base64.StdEncoding.EncodeToString([]byte(fakeaws.EstateCredentialReport(account, now)))
		iamAnswer(writer, operation, "<Content>"+content+"</Content><ReportFormat>text/csv</ReportFormat><GeneratedTime>"+
			snapshot.generated.Format(time.RFC3339)+"</GeneratedTime>")
	}
}

// ---- shared setup ----

type identityRun struct {
	s        *reliabilitySetup
	front    *estateFront
	server   *replica
	api      session
	password string
	accounts []string
	failures []string
}

func newIdentityRun(t *testing.T, dir string) *identityRun {
	s := newReliabilitySetup(t, dir)
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	front := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	t.Cleanup(front.server.Close)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	return &identityRun{s: s, front: front, server: server, accounts: fakeaws.EstateAccounts()}
}

func (run *identityRun) fail(format string, args ...any) {
	run.failures = append(run.failures, fmt.Sprintf(format, args...))
	run.s.t.Errorf(format, args...)
}

func (run *identityRun) start() {
	run.api = run.s.start(run.server, run.front, &run.password)
}

func (run *identityRun) connect() {
	for _, account := range run.accounts {
		run.api.connectIn(run.s.t, account, estateNames[account], fakeaws.EstateHomeRegion)
	}
}

// restart stops the server and starts it again on the same database.
func (run *identityRun) restart() {
	run.server.stop()
	run.start()
}

func (run *identityRun) evaluations(n int, what string) {
	marks := run.s.gate.evaluations(run.server.name, run.accounts)
	waitEvaluations(run.s.t, run.s.gate, run.server.name, marks, n, what)
}

func (run *identityRun) unitsSince(since time.Time, what string, services ...string) {
	waitFor(run.s.t, what, reliabilityGuard, func() bool { return run.s.db.unitsAttempted(run.accounts, services, since) })
}

// identityRows are the identity rules' not-assessed rows as "account rule
// add=...", one per account and rule whatever the Region.
func identityRows(answer issuesAnswer, rules ...string) []string {
	if len(rules) == 0 {
		rules = identityRules
	}
	return rowRules(notAssessedFor(answer, rules))
}

// resolvedEvents lists the resolved and regressed events since.
func (run *identityRun) resolvedEvents(since time.Time) []string {
	return run.s.db.texts(`SELECT issue_id || ' ' || kind || ' ' || detail FROM aws_issue_events WHERE kind IN ('resolved', 'regressed') AND at >= $1 ORDER BY at`, since)
}

// states reads the state of the named issues from the database.
func (run *identityRun) states(ids map[string]string) []string {
	var out []string
	for id, text := range ids {
		var state string
		if err := run.s.db.db.QueryRow(`SELECT state FROM aws_issues WHERE id = $1`, id).Scan(&state); err != nil {
			run.fail("issue %s: %v", id, err)
			continue
		}
		out = append(out, text+" -> "+state)
	}
	sort.Strings(out)
	return out
}

func idsByString(items []listedIssue) map[string]string {
	out := map[string]string{}
	for _, item := range items {
		out[item.ID] = item.String()
	}
	return out
}

// ---- the suites ----

// TestAWSIdentityCredentialReportOff runs the estate on an install where
// no account has a credential report yet, with the shipped default
// (generating off): the credential rules read not assessed, naming
// iam:GenerateCredentialReport, in every account, nothing of them opens
// over two more evaluations, IAM is never asked to generate, and the rest
// of the identity issues open with one first-read summary and no page.
func TestAWSIdentityCredentialReportOff(t *testing.T) {
	run := newIdentityRun(t, "identity-report-off")
	sim := newReportSim(20 * time.Second)
	run.front.setReports(sim)
	started := time.Now().UTC()
	run.start()
	run.api.putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	run.connect()
	run.reportOff(sim, started, 2)
}

// reportOff waits, with generating off and no report anywhere, for the
// credential report reads of every account, the other identity issues and
// the first-read summary, then evaluations more evaluations, and checks
// that no credential issue opened, the not-assessed rows name
// iam:GenerateCredentialReport, IAM was never asked, and one summary and
// no page went out.
func (run *identityRun) reportOff(sim *reportSim, started time.Time, evaluations int) {
	s, t := run.s, run.s.t
	t.Helper()
	run.unitsSince(started, "the credential report and role reads of every account", "credential-report", "role-use", "ebs-volumes")
	others := wantIn(wantWithout(identityWant, credentialRules...), run.accounts)
	var openedOff []string
	offComplete := sampleUntil(t, reliabilityGuard, func() bool {
		answer := run.api.issues(t)
		for _, item := range itemsOfRules(answer.Items, credentialRules...) {
			openedOff = append(openedOff, time.Now().UTC().Format(time.RFC3339)+" "+item.String())
		}
		missingWant, _, _ := matchIssues(others, itemsOfRules(answer.Items, identityRules...))
		return len(missingWant) == 0 && len(kindsOf(s.lark.messages()).summaries) == 1
	})
	if evaluations > 0 {
		run.evaluations(evaluations, "more evaluations with generating off")
	}
	off := run.api.issues(t)
	offRows := identityRows(off, credentialRules...)
	offKinds := kindsOf(s.lark.messages())
	offGenerates := sim.countOf("", "GenerateCredentialReport", "", started)
	ops, _ := run.front.counts()
	if !offComplete {
		run.fail("with generating off the other identity issues or the first-read summary did not come: %v", itemStrings(itemsOfRules(off.Items, identityRules...)))
	}
	openedOff = append(openedOff, itemStrings(itemsOfRules(off.Items, credentialRules...))...)
	if len(openedOff) > 0 {
		run.fail("with generating off and no report, credential issues opened: %v", openedOff)
	}
	if want := accountRuleRows(run.accounts, credentialRules, "iam:GenerateCredentialReport"); !slices.Equal(offRows, want) {
		run.fail("with generating off the credential not-assessed rows are\n%s\nwant\n%s", strings.Join(offRows, "\n"), strings.Join(want, "\n"))
	}
	if offGenerates != 0 || ops["iam:GenerateCredentialReport"] != 0 {
		run.fail("with generating off IAM was asked to generate %d times (front %d)", offGenerates, ops["iam:GenerateCredentialReport"])
	}
	if len(offKinds.summaries) != 1 || len(offKinds.singles) != 0 || len(offKinds.digests) != 0 || s.pages.count() != 0 {
		run.fail("with generating off: %d summaries, %d alerts, %d digests, %d pages; want 1, 0, 0, 0",
			len(offKinds.summaries), len(offKinds.singles), len(offKinds.digests), s.pages.count())
	}
	s.out.put("generate_off", map[string]any{"not_assessed": offRows, "generates": offGenerates, "listed": itemStrings(itemsOfRules(off.Items, identityRules...)),
		"opened_credential": openedOff, "summaries": len(offKinds.summaries), "lark": len(s.lark.messages()), "pages": s.pages.count(),
		"evaluations_after": evaluations, "report_calls": fmt.Sprint(sim.log()), "failures": run.failures})
}

// TestAWSIdentityCredentialReportTurnedOn runs the estate with no report
// anywhere and generating off until the first-read summary is sent, then
// turns generating on in connectors.yaml and restarts the server: each
// account asks IAM once, reads the report within minutes of asking, and
// the credential issues open with one first-read message and no alert,
// digest or page; one more evaluation asks nothing more. Two accounts
// (the shared account's root key, the data account's console user without
// MFA) and a 30-second health cadence (a documented setting) fit both
// phases in the time box: accounts are read about 45 seconds apart, and
// a report asked for is read again 5 minutes later.
func TestAWSIdentityCredentialReportTurnedOn(t *testing.T) {
	run := newIdentityRun(t, "identity-report-on")
	run.accounts = []string{fakeaws.EstateShared, fakeaws.EstateData}
	s := run.s
	s.health = "30s"
	sim := newReportSim(20 * time.Second)
	run.front.setReports(sim)
	started := time.Now().UTC()
	run.start()
	run.api.putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	run.connect()
	run.reportOff(sim, started, 0)
	offLark, offPages := len(s.lark.messages()), s.pages.count()

	// Phase 2: generating on in connectors.yaml, then a restart.
	s.credentialReport = "config"
	on := time.Now().UTC()
	logFrom := run.server.logSize()
	run.restart()
	credentialWant := wantIn(wantOf(identityWant, credentialRules...), run.accounts)
	samples := 0
	onComplete := sampleUntil(t, confirmGuard, func() bool {
		if samples++; samples%10 == 0 {
			s.out.put("generate_on_progress", map[string]any{"at": time.Now().UTC(), "report_calls": fmt.Sprint(sim.log())})
		}
		missingWant, _, _ := matchIssues(credentialWant, itemsOfRules(run.api.issues(t).Items, credentialRules...))
		return len(missingWant) == 0
	})
	settled := sampleUntil(t, reliabilityGuard, func() bool { return len(kindsOf(s.lark.messages()[offLark:]).summaries) >= 1 })
	run.evaluations(1, "one more evaluation after the credential issues opened")
	onAnswer := run.api.issues(t)
	onMissing, onExtra, _ := matchIssues(credentialWant, itemsOfRules(onAnswer.Items, credentialRules...))
	onKinds := kindsOf(s.lark.messages()[offLark:])
	onRows := identityRows(onAnswer, credentialRules...)
	// Per account: one request to generate, and the report read within
	// minutes of it.
	reread := map[string]string{}
	for _, account := range run.accounts {
		var asked, read time.Time
		for _, call := range sim.log() {
			if call.Account != account || call.At.Before(on) {
				continue
			}
			if call.Operation == "GenerateCredentialReport" && call.Answer == "STARTED" && asked.IsZero() {
				asked = call.At
			}
			if call.Operation == "GetCredentialReport" && call.Answer == "report" && !asked.IsZero() && read.IsZero() {
				read = call.At
			}
		}
		generates := sim.countOf(account, "GenerateCredentialReport", "", on)
		switch {
		case generates != 1:
			run.fail("%s asked IAM to generate %d times after the setting was turned on, want 1", account, generates)
		case asked.IsZero() || read.IsZero():
			run.fail("%s: generated at %v, read at %v; want both", account, asked, read)
		case read.Sub(asked) > 7*time.Minute:
			run.fail("%s read its report %s after asking, want within minutes (the 5-minute re-read)", account, read.Sub(asked).Round(time.Second))
		}
		if !asked.IsZero() && !read.IsZero() {
			reread[account] = read.Sub(asked).Round(time.Second).String()
		}
	}
	if !onComplete || len(onMissing) > 0 || len(onExtra) > 0 {
		run.fail("with generating on the credential issues are %v; missing %v, extra %v", itemStrings(itemsOfRules(onAnswer.Items, credentialRules...)), onMissing, onExtra)
	}
	if len(onRows) > 0 {
		run.fail("with generating on the credential rules still read not assessed: %v", onRows)
	}
	if !settled || len(onKinds.summaries) != 1 || len(onKinds.singles) != 0 || len(onKinds.digests) != 0 || s.pages.count() != offPages {
		run.fail("after turning generating on: %d first-read messages, %d alerts, %d digests, %d pages; want 1, 0, 0, 0: %.900q",
			len(onKinds.summaries), len(onKinds.singles), len(onKinds.digests), s.pages.count()-offPages, s.lark.messages()[offLark:])
	}
	if resolved := run.resolvedEvents(started); len(resolved) > 0 {
		run.fail("issues resolved or regressed: %v", resolved)
	}
	s.out.put("generate_on", map[string]any{"setting": "connectors.yaml optional_data.credential_report: true", "listed": itemStrings(itemsOfRules(onAnswer.Items, identityRules...)),
		"missing": fmt.Sprint(onMissing), "not_assessed": onRows, "reread_after_ask": reread, "summaries": onKinds.summaries, "singles": onKinds.singles,
		"pages": s.pages.count() - offPages, "report_calls": fmt.Sprint(sim.log()), "denial_lines": denialLines(run.server, logFrom), "failures": run.failures})
}

// TestAWSIdentityGenerateDenied runs the estate with generating turned on
// through the environment variable and a report two hours old in every
// account, so IAM is never asked. The credential issues open with one
// first-read message. Then every report expires and IAM refuses to
// generate (restart): each account asks once and is refused, the
// credential rules read not assessed naming iam:GenerateCredentialReport,
// the open issues stay open, each high or critical one gets one coverage
// notice (that does not claim the optional permission was removed) and
// nothing pages. A second restart asks
// nothing more: the refusal is kept in the database.
func TestAWSIdentityGenerateDenied(t *testing.T) {
	run := newIdentityRun(t, "identity-generate-denied")
	s := run.s
	sim := newReportSim(20 * time.Second)
	sim.present(2*time.Hour, run.accounts...)
	run.front.setReports(sim)
	s.credentialReport = "env"

	started := time.Now().UTC()
	run.start()
	run.api.putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	run.connect()
	credentialWant := wantOf(identityWant, credentialRules...)
	var listed []listedIssue
	if !sampleUntil(t, confirmGuard, func() bool {
		listed = itemsOfRules(run.api.issues(t).Items, credentialRules...)
		missingWant, _, _ := matchIssues(credentialWant, listed)
		return len(missingWant) == 0 && len(kindsOf(s.lark.messages()).summaries) == 1
	}) {
		t.Fatalf("the credential issues and the first-read summary did not come within %s: %v", confirmGuard, itemStrings(listed))
	}
	keep := idsByString(listed)
	freshGenerates := sim.countOf("", "GenerateCredentialReport", "", started)
	if freshGenerates != 0 {
		run.fail("with a report two hours old IAM was asked to generate %d times", freshGenerates)
	}
	baseLark, basePages := len(s.lark.messages()), s.pages.count()

	// Every report expires; IAM refuses to generate. A restart reads the
	// report at once.
	run.server.stop()
	sim.expire()
	run.front.deny("iam:GenerateCredentialReport")
	denied := time.Now().UTC()
	logFrom := run.server.logSize()
	run.start()
	run.unitsSince(denied, "the credential report read after the refusal", "credential-report")
	run.evaluations(2, "two evaluations after the refusal")
	_, refused := run.front.counts()
	firstRefused := refused["iam:GenerateCredentialReport"]
	deniedAnswer := run.api.issues(t)
	deniedRows := identityRows(deniedAnswer, credentialRules...)
	deniedDenials := denialLines(run.server, logFrom)
	if firstRefused != int64(len(run.accounts)) {
		run.fail("after the refusal IAM was asked to generate %d times, want one per account (%d)", firstRefused, len(run.accounts))
	}
	if want := accountRuleRows(run.accounts, credentialRules, "iam:GenerateCredentialReport"); !slices.Equal(deniedRows, want) {
		run.fail("after the refusal the credential not-assessed rows are\n%s\nwant\n%s", strings.Join(deniedRows, "\n"), strings.Join(want, "\n"))
	}
	if repeated := multiLogged(deniedDenials); len(repeated) > 0 {
		run.fail("after the refusal denials were logged more than once per unit: %v", repeated)
	}
	deniedLark := len(s.lark.messages())
	noticeProblems, misleading := coverageCheck(s.lark.messages()[baseLark:deniedLark], listed, true)
	for _, problem := range noticeProblems {
		run.fail("after the refusal: %s", problem)
	}
	if len(misleading) > 0 {
		run.fail("after the refusal %d coverage notices say the optional iam:GenerateCredentialReport was removed and must be added back (QA-686): %.400q", len(misleading), misleading[0])
	}

	// A second restart: the stored refusal holds for 4 hours.
	run.server.stop()
	again := time.Now().UTC()
	logAgain := run.server.logSize()
	run.start()
	run.unitsSince(again, "the credential report read after the second restart", "credential-report")
	run.evaluations(2, "two evaluations after the second restart")
	_, refused = run.front.counts()
	againAnswer := run.api.issues(t)
	reads := sim.countOf("", "GetCredentialReport", "", again)
	if refused["iam:GenerateCredentialReport"] != firstRefused {
		run.fail("after a restart IAM was asked to generate again: %d refused requests in all, %d before the restart",
			refused["iam:GenerateCredentialReport"], firstRefused)
	}
	if reads < len(run.accounts) {
		run.fail("after the second restart the report was read %d times; the unit did not run in every account", reads)
	}
	states := run.states(keep)
	for _, state := range states {
		if !strings.HasSuffix(state, "-> open") {
			run.fail("an open credential issue changed state: %s", state)
		}
	}
	if resolved := run.resolvedEvents(started); len(resolved) > 0 {
		run.fail("issues resolved or regressed: %v", resolved)
	}
	if fresh := s.lark.messages()[deniedLark:]; len(fresh) > 0 || s.pages.count() != basePages {
		run.fail("the second restart sent %d channel messages and the refusal %d pages: %.600q", len(fresh), s.pages.count()-basePages, fresh)
	}
	if rows := identityRows(againAnswer, credentialRules...); !slices.Equal(rows, deniedRows) {
		run.fail("after the second restart the credential not-assessed rows changed: %v", rows)
	}
	s.out.put("generate_denied", map[string]any{"setting": "VERSUS_CONNECTORS_AWS_OPTIONAL_DATA_CREDENTIAL_REPORT=true", "fresh_generates": freshGenerates,
		"refused_after_expiry": firstRefused, "refused_after_second_restart": refused["iam:GenerateCredentialReport"], "reads_after_second_restart": reads,
		"not_assessed": deniedRows, "denial_lines": deniedDenials, "denial_lines_second": denialLines(run.server, logAgain), "kept": states,
		"messages": len(s.lark.messages()) - baseLark, "notices": s.lark.messages()[baseLark:], "pages": s.pages.count() - basePages,
		"report_calls": fmt.Sprint(sim.log()), "failures": run.failures})
}

// TestAWSIdentityReportExpiredSettingOff runs the estate with the shipped
// default (generating off) and a report two hours old in every account:
// the credential issues open with one first-read summary. Then every
// report expires (restart): IAM is never asked to generate, the credential
// rules read not assessed naming iam:GenerateCredentialReport, the open
// issues stay open, each high or critical one gets one coverage notice
// that does not claim a permission was removed, and nothing pages.
func TestAWSIdentityReportExpiredSettingOff(t *testing.T) {
	run := newIdentityRun(t, "identity-expired-off")
	s := run.s
	sim := newReportSim(20 * time.Second)
	sim.present(2*time.Hour, run.accounts...)
	run.front.setReports(sim)
	started := time.Now().UTC()
	run.start()
	run.api.putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	run.connect()
	credentialWant := wantOf(identityWant, credentialRules...)
	var listed []listedIssue
	if !sampleUntil(t, confirmGuard, func() bool {
		listed = itemsOfRules(run.api.issues(t).Items, credentialRules...)
		missingWant, _, _ := matchIssues(credentialWant, listed)
		return len(missingWant) == 0 && len(kindsOf(s.lark.messages()).summaries) == 1
	}) {
		t.Fatalf("the credential issues and the first-read summary did not come within %s: %v", confirmGuard, itemStrings(listed))
	}
	keep := idsByString(listed)
	baseLark, basePages := len(s.lark.messages()), s.pages.count()

	run.server.stop()
	sim.expire()
	expired := time.Now().UTC()
	logFrom := run.server.logSize()
	run.start()
	run.unitsSince(expired, "the credential report read after the reports expired", "credential-report")
	run.evaluations(2, "two evaluations after the reports expired")
	answer := run.api.issues(t)
	rows := identityRows(answer, credentialRules...)
	ops, _ := run.front.counts()
	generates := sim.countOf("", "GenerateCredentialReport", "", started)
	states := run.states(keep)
	if generates != 0 || ops["iam:GenerateCredentialReport"] != 0 {
		run.fail("with generating off IAM was asked to generate %d times (front %d)", generates, ops["iam:GenerateCredentialReport"])
	}
	if want := accountRuleRows(run.accounts, credentialRules, "iam:GenerateCredentialReport"); !slices.Equal(rows, want) {
		run.fail("after the reports expired the credential not-assessed rows are\n%s\nwant\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	for _, state := range states {
		if !strings.HasSuffix(state, "-> open") {
			run.fail("an open credential issue changed state: %s", state)
		}
	}
	if resolved := run.resolvedEvents(started); len(resolved) > 0 {
		run.fail("issues resolved or regressed: %v", resolved)
	}
	noticeProblems, misleading := coverageCheck(s.lark.messages()[baseLark:], listed, true)
	for _, problem := range noticeProblems {
		run.fail("after the reports expired: %s", problem)
	}
	if len(misleading) > 0 {
		run.fail("with generating off, %d coverage notices say iam:GenerateCredentialReport was removed and must be added back (QA-686): %.400q", len(misleading), misleading[0])
	}
	if s.pages.count() != basePages {
		run.fail("the expired reports sent %d pages", s.pages.count()-basePages)
	}
	if repeated := multiLogged(denialLines(run.server, logFrom)); len(repeated) > 0 {
		run.fail("denials were logged more than once per unit: %v", repeated)
	}
	s.out.put("expired_off", map[string]any{"not_assessed": rows, "generates": generates, "kept": states, "notices": s.lark.messages()[baseLark:],
		"pages": s.pages.count() - basePages, "denial_lines": denialLines(run.server, logFrom), "report_calls": fmt.Sprint(sim.log()), "failures": run.failures})
}

// TestAWSCredentialReportRefusalClock collects one account with
// generating on and no report, IAM refusing to generate, for six and a
// half hours of compressed time on the scheduler's clock, into Postgres,
// with the collector and scheduler started again two hours in (a server
// restart on the same database). IAM is asked once at the start and not
// again until the 4-hour hold is over; the restarted scheduler reads the
// report at once and does not ask.
func TestAWSCredentialReportRefusalClock(t *testing.T) {
	s := newReliabilitySetup(t, "identity-refusal-clock")
	if s.licence != "" {
		t.Skip("collected under the default organization")
	}
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: s.dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	start := time.Now().UTC().Truncate(time.Minute)
	clock := &dayClock{now: start}
	fake, err := fakeaws.NewServer(fakeaws.ScenarioBadDeploy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	fake.SetClock(clock.Now)
	fake.SetCredentialReport(fakeaws.CredentialReportNotPresent)
	fake.SetGenerateCredentialReportDenied(true)
	scope := tenancy.DefaultOrgScope()
	target := collect.Target{AccountID: sizingAccount, Regions: []string{"us-east-1"},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDCLOCK", "clock-secret", "session-"+sizingAccount)}
	boot := func() *collect.Scheduler {
		store := snapshot.New(provider, scope, snapshot.WithClock(clock.Now))
		limiter := limit.NewManager(1000)
		limiter.Lane(limit.CloudTrailLane, 1000)
		collector := collect.New(store, limiter, collect.WithHTTPClient(fake.HTTPClient()), collect.WithClock(clock.Now),
			collect.WithSleep(func(context.Context, time.Duration) error { return nil }),
			collect.WithOptions(func() collect.Options {
				return collect.Options{CallBudgets: collect.DefaultCallBudgets(), GenerateCredentialReport: true}
			}))
		return collect.NewScheduler(collector, func(context.Context) []collect.Target { return []collect.Target{target} },
			func() collect.Intervals { return collect.Intervals{} }, nil, collect.WithSchedulerClock(clock.Now))
	}
	type mark struct {
		At                 string
		Generates, Reports int64
	}
	var marks []mark
	generates := func() int64 { return fake.OperationCount("iam:GenerateCredentialReport") }
	reports := func() int64 { return fake.OperationCount("iam:GetCredentialReport") }
	scheduler := boot()
	restartAt := start.Add(2 * time.Hour)
	var beforeRestart, afterRestart int64
	restarted := false
	var firstAgain time.Duration
	for clock.Now().Before(start.Add(6*time.Hour + 30*time.Minute)) {
		if !restarted && !clock.Now().Before(restartAt) {
			beforeRestart = reports()
			scheduler = boot()
			restarted = true
		}
		before := generates()
		scheduler.RunDue(context.Background())
		if after := generates(); after != before {
			marks = append(marks, mark{At: clock.Now().Sub(start).String(), Generates: after, Reports: reports()})
			if after == 2 && firstAgain == 0 {
				firstAgain = clock.Now().Sub(start)
			}
		}
		if restarted && afterRestart == 0 && reports() > beforeRestart {
			afterRestart = reports()
			marks = append(marks, mark{At: "restart read " + clock.Now().Sub(start).String(), Generates: generates(), Reports: reports()})
		}
		clock.Advance(time.Minute)
	}
	s.out.put("refusal_clock", map[string]any{"start": start, "restart_at": "2h0m0s", "marks": marks, "generates": generates(), "reports": reports(),
		"second_request_after": firstAgain.String()})
	if len(marks) == 0 || marks[0].At != "0s" || marks[0].Generates != 1 {
		t.Errorf("IAM was not asked once at the start: %+v", marks)
	}
	if afterRestart == 0 {
		t.Errorf("the restarted scheduler did not read the report: %+v", marks)
	}
	if firstAgain != 0 && firstAgain < 4*time.Hour {
		t.Errorf("IAM was asked again %s after the refusal, inside the 4-hour hold: %+v", firstAgain, marks)
	}
	if generates() != 2 || firstAgain == 0 {
		t.Errorf("over 6.5 hours IAM was asked %d times; want the first request and one after the 4-hour hold: %+v", generates(), marks)
	}
}

// identityOldDenied are the identity reads' actions the previous release's
// reader policy did not grant (the current policy's additions); it granted
// ec2:Describe* (detached volumes) and iam:List*. Generating the report is
// in the optional policy, which that install never had.
var identityOldDenied = []string{"iam:GetCredentialReport", "iam:GetRole", "iam:GenerateCredentialReport"}

// TestAWSIdentityOldReaderPolicy runs the estate under the previous
// release's reader policy, run literally (every action the current policy
// adds is refused, the S3 actions among them), with no account labelled.
// The credential rules read not assessed naming iam:GetCredentialReport
// and the trust rule naming iam:GetRole in every account; none of them
// opens over two more evaluations; the CI trust and detached volume rules,
// whose reads the old policy granted, open their issues; each denied unit
// is logged once; one first-read summary and no alert or page.
func TestAWSIdentityOldReaderPolicy(t *testing.T) {
	run := newIdentityRun(t, "identity-old-policy")
	s := run.s
	denied := append(slices.Clone(oldPolicyDenied), identityOldDenied...)
	run.front.deny(denied...)
	started := time.Now().UTC()
	run.start()
	run.connect()
	run.unitsSince(started, "the credential report, role and volume reads of every account", "credential-report", "role-use", "ebs-volumes")
	granted := wantOf(identityWant, "ci-trust-unpinned", "detached-volumes")
	var opened []string
	complete := sampleUntil(t, reliabilityGuard, func() bool {
		answer := run.api.issues(t)
		for _, item := range itemsOfRules(answer.Items, append(slices.Clone(credentialRules), trustRule)...) {
			opened = append(opened, time.Now().UTC().Format(time.RFC3339)+" "+item.String())
		}
		missingWant, _, _ := matchIssues(granted, itemsOfRules(answer.Items, "ci-trust-unpinned", "detached-volumes"))
		return len(missingWant) == 0
	})
	run.evaluations(2, "two evaluations of every account under the old policy")
	old := run.api.issues(t)
	opened = append(opened, itemStrings(itemsOfRules(old.Items, append(slices.Clone(credentialRules), trustRule)...))...)
	oldMissing, oldExtra, _ := matchIssues(granted, itemsOfRules(old.Items, "ci-trust-unpinned", "detached-volumes"))
	rows := identityRows(old)
	denials := denialLines(run.server, 0)
	_, refused := run.front.counts()
	kinds := kindsOf(s.lark.messages())
	if len(opened) > 0 {
		run.fail("under the old policy the credential or trust rules opened issues: %v", opened)
	}
	if !complete || len(oldMissing) > 0 || len(oldExtra) > 0 {
		run.fail("under the old policy the CI trust and volume issues: missing %v, extra %v", oldMissing, oldExtra)
	}
	want := append(accountRuleRows(run.accounts, credentialRules, "iam:GetCredentialReport"), accountRuleRows(run.accounts, []string{trustRule}, "iam:GetRole")...)
	sort.Strings(want)
	if !slices.Equal(rows, want) {
		run.fail("old policy identity not-assessed rows:\n%s\nwant:\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	if repeated := multiLogged(denials); len(repeated) > 0 {
		run.fail("under the old policy denials were logged more than once per unit: %v", repeated)
	}
	for _, account := range run.accounts {
		n := 0
		for key, count := range denials {
			if strings.HasPrefix(key, account+" ") && strings.Contains(key, " credential-report ") {
				n += count
			}
		}
		if n != 1 {
			run.fail("under the old policy %s credential-report logged %d denial lines, want 1 (%v)", account, n, denials)
		}
	}
	if refused["iam:GenerateCredentialReport"] != 0 {
		run.fail("with generating off IAM was asked to generate %d times", refused["iam:GenerateCredentialReport"])
	}
	if len(kinds.singles) > 0 || len(kinds.digests) > 0 || s.pages.count() > 0 || len(kinds.summaries) != 1 {
		run.fail("under the old policy: %d summaries, %d alerts, %d digests, %d pages; want 1, 0, 0, 0",
			len(kinds.summaries), len(kinds.singles), len(kinds.digests), s.pages.count())
	}
	if resolved := run.resolvedEvents(started); len(resolved) > 0 {
		run.fail("issues resolved or regressed: %v", resolved)
	}
	s.out.put("old_policy", map[string]any{"denied": denied, "refused": refused, "not_assessed": rows, "denial_lines": denials,
		"listed": itemStrings(itemsOfRules(old.Items, identityRules...)), "opened_credential_or_trust": opened, "summaries": kinds.summaries,
		"pages": s.pages.count(), "evaluations": s.gate.evaluations(run.server.name, run.accounts), "failures": run.failures})
}

// TestAWSIdentityReadsRevoked runs the estate with the current reader
// policy, a credential report in every account and the security tooling
// account labelled until the identity issues are listed, then takes the S3 read actions away (restart). The
// credential and trust issues stay open (never resolved), the rules read
// not assessed with the actions to add, each high or critical one gets one
// coverage notice and nothing pages, and each denied unit is logged at
// most once.
func TestAWSIdentityReadsRevoked(t *testing.T) {
	run := newIdentityRun(t, "identity-revoked")
	s := run.s
	// Every account has a report two hours old, so no rule waits on the
	// hub and the first-read summary is not held (see the estate test).
	sim := newReportSim(20 * time.Second)
	sim.present(2*time.Hour, run.accounts...)
	run.front.setReports(sim)
	started := time.Now().UTC()
	run.start()
	run.api.putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	run.connect()
	var listed []listedIssue
	if !sampleUntil(t, confirmGuard, func() bool {
		listed = itemsOfRules(run.api.issues(t).Items, identityRules...)
		missingWant, _, _ := matchIssues(identityWant, listed)
		return len(missingWant) == 0 && len(kindsOf(s.lark.messages()).summaries) == 1
	}) {
		t.Fatalf("the identity issues and the first-read summary did not come within %s: %v", confirmGuard, itemStrings(listed))
	}
	keep := idsByString(itemsOfRules(listed, append(slices.Clone(credentialRules), trustRule)...))
	run.evaluations(1, "one more evaluation of every account")
	baseLark, basePages := len(s.lark.messages()), s.pages.count()

	run.server.stop()
	run.front.deny(identityOldDenied...)
	revoked := time.Now().UTC()
	logFrom := run.server.logSize()
	run.start()
	run.unitsSince(revoked, "the credential report and role reads after the revoke", "credential-report", "role-use")
	run.evaluations(2, "two evaluations after the revoke")
	answer := run.api.issues(t)
	rows := identityRows(answer, append(slices.Clone(credentialRules), trustRule)...)
	denials := denialLines(run.server, logFrom)
	states := run.states(keep)
	for _, state := range states {
		if !strings.HasSuffix(state, "-> open") {
			run.fail("after the revoke an issue changed state: %s", state)
		}
	}
	if wantKept := len(wantOf(identityWant, append(slices.Clone(credentialRules), trustRule)...)); len(keep) != wantKept {
		run.fail("kept %d credential and trust issues across the revoke, want %d: %v", len(keep), wantKept, keep)
	}
	if resolved := run.resolvedEvents(started); len(resolved) > 0 {
		run.fail("issues resolved or regressed: %v", resolved)
	}
	noticeProblems, _ := coverageCheck(s.lark.messages()[baseLark:], itemsOfRules(listed, append(slices.Clone(credentialRules), trustRule)...), false)
	for _, problem := range noticeProblems {
		run.fail("after the revoke: %s", problem)
	}
	if s.pages.count() != basePages {
		run.fail("the revoke sent %d pages", s.pages.count()-basePages)
	}
	want := append(accountRuleRows(run.accounts, credentialRules, "iam:GetCredentialReport"), accountRuleRows(run.accounts, []string{trustRule}, "iam:GetRole")...)
	sort.Strings(want)
	if !slices.Equal(rows, want) {
		run.fail("after the revoke the not-assessed rows:\n%s\nwant:\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	if repeated := multiLogged(denials); len(repeated) > 0 {
		run.fail("after the revoke denials were logged more than once per unit: %v", repeated)
	}
	_, refused := run.front.counts()
	s.out.put("revoked", map[string]any{"denied": identityOldDenied, "not_assessed": rows, "denial_lines": denials, "kept": states,
		"refused": refused, "messages": len(s.lark.messages()) - baseLark, "notices": s.lark.messages()[baseLark:], "pages": s.pages.count() - basePages,
		"failures": run.failures})
}

// TestAWSIdentityAccountLabels runs the estate with the organization
// unreadable (organizations:DescribeOrganization refused, so the
// management account is not known from it) and no account labelled: the
// landing-zone roles in every account trust two unknown accounts, one
// issue on each per account. The user labels the management account and
// the security tooling account: those trust issues resolve and the two
// real ones stay. Then the labels
// can't be read (their table is renamed under the server): the trust rule
// reads not assessed, nothing opens, resolves or regresses, and nothing is
// sent. A 30-second health cadence (a documented setting) keeps the
// evaluations about a minute apart.
func TestAWSIdentityAccountLabels(t *testing.T) {
	run := newIdentityRun(t, "identity-labels")
	s := run.s
	s.health = "30s"
	s.out.put("health_interval", s.health)
	run.front.deny("organizations:DescribeOrganization")
	// Every account has a report two hours old, so the first-read summary
	// is not held for the hub (see the estate test) and goes out early.
	sim := newReportSim(20 * time.Second)
	sim.present(2*time.Hour, run.accounts...)
	run.front.setReports(sim)
	started := time.Now().UTC()
	run.start()
	run.connect()
	trustWant := wantOf(identityWant, trustRule)
	landing := func(items []listedIssue) []listedIssue {
		var out []listedIssue
		for _, item := range itemsOfRules(items, trustRule) {
			if item.Owner == fakeaws.EstateManagement || item.Owner == fakeaws.EstateSecurityTooling {
				out = append(out, item)
			}
		}
		return out
	}
	var trusts []listedIssue
	unlabelled := sampleUntil(t, reliabilityGuard, func() bool {
		trusts = itemsOfRules(run.api.issues(t).Items, trustRule)
		missingWant, _, _ := matchIssues(trustWant, trusts)
		return len(missingWant) == 0 && len(landing(trusts)) >= 2*len(run.accounts)
	})
	run.evaluations(1, "one more evaluation before labelling")
	trusts = itemsOfRules(run.api.issues(t).Items, trustRule)
	landingIDs := idsByString(landing(trusts))
	realIDs := map[string]string{}
	for id, text := range idsByString(trusts) {
		if _, ok := landingIDs[id]; !ok {
			realIDs[id] = text
		}
	}
	if !unlabelled || len(landingIDs) != 2*len(run.accounts) || len(realIDs) != 2 {
		run.fail("unlabelled: %d landing-zone and %d other trust issues, want %d and 2: %v", len(landingIDs), len(realIDs), 2*len(run.accounts), itemStrings(trusts))
	}
	s.out.put("unlabelled", map[string]any{"trusts": itemStrings(trusts), "landing_zone": len(landingIDs)})
	baseLark, basePages := len(s.lark.messages()), s.pages.count()

	// The user labels the management and security tooling accounts.
	labelled := time.Now().UTC()
	run.api.putLabel(t, fakeaws.EstateManagement, "management")
	run.api.putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	cleared := sampleUntil(t, reliabilityGuard, func() bool { return len(landing(run.api.issues(t).Items)) == 0 })
	run.evaluations(2, "two evaluations after labelling")
	after := run.api.issues(t)
	afterTrusts := itemsOfRules(after.Items, trustRule)
	landingStates := run.states(landingIDs)
	if !cleared || len(landing(after.Items)) > 0 {
		run.fail("after labelling, landing-zone trust issues are still listed: %v", itemStrings(landing(after.Items)))
	}
	for _, state := range landingStates {
		if !strings.HasSuffix(state, "-> resolved") {
			run.fail("after labelling a landing-zone trust issue is not resolved: %s", state)
		}
	}
	if missingWant, extra, _ := matchIssues(trustWant, afterTrusts); len(missingWant) > 0 || len(extra) > 0 {
		run.fail("after labelling the trust issues are %v; missing %v, extra %v", itemStrings(afterTrusts), missingWant, extra)
	}
	if s.pages.count() != basePages {
		run.fail("labelling sent %d pages", s.pages.count()-basePages)
	}
	s.out.put("labelled", map[string]any{"at": labelled, "trusts": itemStrings(afterTrusts), "landing_zone_states": landingStates,
		"messages": s.lark.messages()[baseLark:], "pages": s.pages.count() - basePages})
	labelLark := len(s.lark.messages())

	// The labels can't be read.
	if _, err := s.db.db.Exec(`ALTER TABLE aws_account_labels RENAME TO aws_account_labels_unreadable`); err != nil {
		t.Fatal(err)
	}
	broken := time.Now().UTC()
	listAnswer := run.api.do(http.MethodGet, "/api/admin/aws/accounts/labels", "")
	run.evaluations(2, "two evaluations with the labels unreadable")
	brokenAnswer := run.api.issues(t)
	brokenRows := identityRows(brokenAnswer, trustRule)
	brokenTrusts := itemsOfRules(brokenAnswer.Items, trustRule)
	realStates := run.states(realIDs)
	landingAfter := run.states(landingIDs)
	if _, err := s.db.db.Exec(`ALTER TABLE aws_account_labels_unreadable RENAME TO aws_account_labels`); err != nil {
		t.Fatal(err)
	}
	for _, state := range realStates {
		if !strings.HasSuffix(state, "-> open") {
			run.fail("with the labels unreadable an open trust issue changed state: %s", state)
		}
	}
	for _, state := range landingAfter {
		if !strings.HasSuffix(state, "-> resolved") {
			run.fail("with the labels unreadable a resolved landing-zone issue changed state: %s", state)
		}
	}
	if missingWant, extra, _ := matchIssues(trustWant, brokenTrusts); len(missingWant) > 0 || len(extra) > 0 {
		run.fail("with the labels unreadable the trust issues are %v; missing %v, extra %v", itemStrings(brokenTrusts), missingWant, extra)
	}
	if len(brokenRows) != len(run.accounts) {
		run.fail("with the labels unreadable the trust rule's not-assessed rows are %v; want one per account", brokenRows)
	}
	if resolved := run.resolvedEvents(broken); len(resolved) > 0 {
		run.fail("with the labels unreadable issues resolved or regressed: %v", resolved)
	}
	if fresh := s.lark.messages()[labelLark:]; len(fresh) > 0 || s.pages.count() != basePages {
		run.fail("with the labels unreadable %d channel messages and %d pages were sent: %.600q", len(fresh), s.pages.count()-basePages, fresh)
	}
	s.out.put("labels_unreadable", map[string]any{"label_list_status": listAnswer.status, "not_assessed": brokenRows, "real_states": realStates,
		"landing_zone_states": landingAfter, "trusts": itemStrings(brokenTrusts), "messages": len(s.lark.messages()) - labelLark,
		"resolved_since_start": run.resolvedEvents(started), "failures": run.failures})
}
