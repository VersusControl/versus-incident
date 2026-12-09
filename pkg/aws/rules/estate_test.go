package rules

import (
	"context"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

var estateNow = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

// oldPolicy answers every ACM and Service Quotas call, and the S3
// account block, ACL and website reads, as AWS answers a reader role whose
// policy predates those reads.
type oldPolicy struct{ next http.RoundTripper }

func (policy oldPolicy) RoundTrip(request *http.Request) (*http.Response, error) {
	if query := request.URL.Query(); strings.Contains(request.URL.Host, "s3-control") || query.Has("acl") || query.Has("website") {
		body := `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`
		if strings.Contains(request.URL.Host, "s3-control") {
			body = `<ErrorResponse>` + body + `</ErrorResponse>`
		}
		return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Request: request,
			Header: http.Header{"Content-Type": {"application/xml"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	if strings.HasPrefix(request.URL.Host, "acm.") || strings.HasPrefix(request.URL.Host, "servicequotas.") {
		action := request.Header.Get("X-Amz-Target")
		body := `{"__type":"AccessDeniedException","Message":"User: arn:aws:sts::` + fakeaws.EstateWorkloads +
			`:assumed-role/versus-reader/versus is not authorized to perform: ` + action + `"}`
		return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Request: request,
			Header: http.Header{"Content-Type": {"application/x-amz-json-1.1"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	return policy.next.RoundTrip(request)
}

// logLines collects the collector's log lines.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (logs *logLines) logf(format string, _ ...any) {
	logs.mu.Lock()
	defer logs.mu.Unlock()
	logs.lines = append(logs.lines, format)
}

// readEstate syncs the four estate accounts from the fake, cycles times.
func readEstate(t *testing.T, old bool, cycles int) (*snapshot.Store, *logLines) {
	t.Helper()
	fake := fakeaws.New(t, fakeaws.ScenarioEstateHubSpoke)
	fake.SetClock(func() time.Time { return estateNow })
	client := fake.HTTPClient()
	if old {
		client = &http.Client{Transport: oldPolicy{next: client.Transport}}
	}
	logs := &logLines{}
	// The store stamps reads with the estate's clock, so a view's as-of
	// time is the day the fake describes, whatever day the test runs.
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return estateNow }))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(client), collect.WithRetries(0),
		collect.WithClock(func() time.Time { return estateNow }), collect.WithLogger(logs.logf),
		collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	for range cycles {
		for _, account := range fakeaws.EstateAccounts() {
			target := collect.Target{AccountID: account, Regions: []string{fakeaws.EstateHomeRegion},
				Credentials: credentials.NewStaticCredentialsProvider("AKIDESTATE", "estate-secret", "session-"+account)}
			if _, err := collector.Sync(context.Background(), target); err != nil {
				t.Fatalf("sync %s: %v", account, err)
			}
		}
	}
	return store, logs
}

// estateFindings runs every reliability rule over each estate account's
// view, as the evaluator reads it, and lists "account rule severity title".
func estateFindings(t *testing.T, store *snapshot.Store) []string {
	t.Helper()
	source := issues.NewSnapshotSource(store)
	var out []string
	for _, account := range fakeaws.EstateAccounts() {
		view, err := source.View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		for _, rule := range reliabilityRules() {
			for _, finding := range rule.Evaluate(view) {
				out = append(out, account+" "+rule.ID()+" "+string(finding.Severity)+" "+finding.Title)
			}
		}
	}
	sort.Strings(out)
	return out
}

// The estate, read through the collectors as AWS answers, raises exactly
// the reliability issues its shapes hold, one or more per rule: the data
// account's ingest group with nothing healthy behind an internal load
// balancer and one of three payments targets failing; the data account's
// ingest worker running one of its two tasks; the analytics database that
// failed over two hours ago; one cluster insight in error; three functions on
// deprecated runtimes; the CI database on PostgreSQL 13 two months before
// the end of standard support; an imported partner certificate on the
// payments load balancer with 20 days left; the hub's six VPCs of seven; a
// stack stuck in UPDATE_ROLLBACK_FAILED and one whose creation was rolled
// back months ago. The real-shape negatives raise nothing: expired
// certificates attached to nothing, the group no load balancer uses,
// warning insights, the CI database's failover three days ago, supported
// versions, the other accounts' quotas, the baseline stacks and a cleanly
// rolled-back update.
func TestEstateReliabilityFindings(t *testing.T) {
	// Two reads: the second judges database events against the CloudTrail
	// the first one polled.
	store, _ := readEstate(t, false, 2)
	got := estateFindings(t, store)
	want := []string{
		fakeaws.EstateHub + " quota-near-limit medium VPCs per Region in eu-south-2 is at 85% of its limit",
		fakeaws.EstateWorkloads + " certificate-expiring medium Certificate partner-api.shop.example.com expires on 2026-12-12",
		fakeaws.EstateData + " ecs-service-below-desired medium Service ingest-worker runs fewer tasks than desired",
		fakeaws.EstateWorkloads + " eks-insight-error medium Cluster estate-wkl: Deprecated APIs removed in Kubernetes v1.32",
		fakeaws.EstateWorkloads + " lambda-runtime-end-of-support high Function orders-export runtime python3.8 is past end of support (2024-10-14)",
		fakeaws.EstateWorkloads + " lambda-runtime-end-of-support high Function payments-webhook runtime nodejs16.x is past end of support (2024-06-12)",
		fakeaws.EstateWorkloads + " lambda-runtime-end-of-support high Function status-page runtime nodejs20.x is past end of support (2026-04-30)",
		fakeaws.EstateWorkloads + " stack-failed medium Stack payments-infra is in UPDATE_ROLLBACK_FAILED",
		fakeaws.EstateWorkloads + " target-group-unhealthy medium Target group k8s-payments-paymentsapi-0b0b0b0b0b has unhealthy targets",
		fakeaws.EstateShared + " engine-version-end-of-support medium Database ci-db on postgres 13.15 reaches end of support on 2027-01-21",
		fakeaws.EstateData + " rds-database-event high Database analytics-db failed over with no planned cause and restarted with no planned cause",
		fakeaws.EstateData + " stack-failed low Stack ingest-trial failed to create and was not retried",
		fakeaws.EstateData + " target-group-unhealthy high Target group k8s-ingest-ingestnl-0c0c0c0c0c has no healthy targets",
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("estate findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// An install whose reader policy predates the certificate, quota and S3
// account block, ACL and website reads reads those rules as not assessed,
// naming the permissions to add; they raise nothing and clear nothing,
// every other rule still reads, and three runs log the denial once per
// unit, not once per run (a denied detail read inside a unit that commits
// logs nothing: the coverage page names it).
func TestEstateOldReaderPolicy(t *testing.T) {
	store, logs := readEstate(t, true, 3)
	source := issues.NewSnapshotSource(store)
	view, err := source.View(context.Background(), fakeaws.EstateWorkloads)
	if err != nil {
		t.Fatal(err)
	}
	for rule, want := range map[issues.Rule][]string{
		certificateExpiring{}: {"acm:DescribeCertificate", "acm:ListCertificates"},
		quotaNearLimit{}:      {"servicequotas:GetServiceQuota"},
		publicBucket{}:        {"s3:GetAccountPublicAccessBlock", "s3:GetBucketAcl", "s3:GetBucketWebsite"},
	} {
		assessed := issues.AssessWhere(rule, view, fakeaws.EstateHomeRegion)
		if assessed.Assessment != issues.AssessNotAssessed || strings.Join(assessed.Add, ",") != strings.Join(want, ",") {
			t.Errorf("%s under the old policy: %s, add %v; want not assessed, add %v", rule.ID(), assessed.Assessment, assessed.Add, want)
		}
		if findings := rule.Evaluate(view); len(findings) != 0 {
			t.Errorf("%s under the old policy found %+v", rule.ID(), findings)
		}
	}
	if assessed := issues.AssessWhere(runtimeEndOfSupport{}, view, fakeaws.EstateHomeRegion); assessed.Assessment != issues.AssessComplete {
		t.Errorf("the runtime rule under the old policy: %s; the denial must not spread", assessed.Assessment)
	}
	denials := 0
	logs.mu.Lock()
	for _, line := range logs.lines {
		if strings.Contains(line, "failed code=") {
			denials++
		}
	}
	logs.mu.Unlock()
	// Two units (certificates, quotas) in one Region of four accounts. The
	// hub's missing credential report, which the reader may not generate,
	// is a coverage row, not a failure.
	if want := 2 * len(fakeaws.EstateAccounts()); denials != want {
		t.Fatalf("three runs logged %d denials; want one per unit (%d)", denials, want)
	}
}

// A capped event read leaves the database rule partly assessed: what it
// found stands, and nothing it no longer sees resolves.
func TestCappedDatabaseEventsNeverResolve(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	fake.SetClock(func() time.Time { return estateNow })
	fake.SetDBFleet(500, 40)
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return estateNow }))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(fake.HTTPClient()), collect.WithRetries(0),
		collect.WithClock(func() time.Time { return estateNow }), collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	const account, region = "111122223333", "us-east-1"
	target := collect.Target{AccountID: account, Regions: []string{region},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDFLEET", "fleet-secret", "session-"+account)}
	if _, err := collector.Sync(context.Background(), target, collect.KindHealth, collect.KindInventory); err != nil {
		t.Fatal(err)
	}
	view, err := issues.NewSnapshotSource(store).View(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	assessed := issues.AssessWhere(databaseEvent{}, view, region)
	if assessed.Assessment != issues.AssessPartial || !strings.Contains(strings.Join(assessed.Missing, ","), "rds-events capped") {
		t.Fatalf("database rule over a capped event read: %s, missing %v; want partial, rds-events capped", assessed.Assessment, assessed.Missing)
	}
}

// One transient gap between two complete reads changes nothing: the rds
// read throttled once leaves the database rule partly assessed over the
// last judgement, so the finding keeps its severity and material (no
// reopen of a rejected issue, no alert) and nothing resolves; the next
// complete read finds the same.
func TestTransientDatabaseReadGapChangesNothing(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	now := estateNow
	fake.SetClock(func() time.Time { return now })
	fake.SetDBEvents(0, 0, true)
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return now }))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(fake.HTTPClient()), collect.WithRetries(0),
		collect.WithClock(func() time.Time { return now }), collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	const account, region = "111122223333", "us-east-1"
	if err := store.AppendChanges(account, region, nil, []changes.Interval{{From: now.Add(-27 * time.Hour), To: now.Add(-10 * time.Minute)}}, ""); err != nil {
		t.Fatal(err)
	}
	target := collect.Target{AccountID: account, Regions: []string{region},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDGAP", "gap-secret", "session-"+account)}
	read := func(kinds ...collect.Kind) (issues.View, []issues.Finding) {
		t.Helper()
		if _, err := collector.Sync(context.Background(), target, kinds...); err != nil {
			t.Fatal(err)
		}
		view, err := issues.NewSnapshotSource(store).View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		return view, databaseEvent{}.Evaluate(view)
	}
	_, first := read(collect.KindHealth, collect.KindInventory)
	if len(first) != 1 || first[0].Severity != issues.SeverityHigh {
		t.Fatalf("complete read: findings = %+v; want one high", first)
	}
	if err := store.Writer(account).RecordFailure(model.Unit{Account: account, Region: region, Service: "rds"}, "throttled"); err != nil {
		t.Fatal(err)
	}
	view, gap := read(collect.KindInventory)
	assessed := issues.AssessWhere(databaseEvent{}, view, region)
	if assessed.Assessment == issues.AssessComplete {
		t.Fatalf("after a transient gap the rule reads %s; want it not complete, so nothing resolves", assessed.Assessment)
	}
	// A transient gap is no missing permission: the not-assessed note
	// names nothing to add.
	if len(assessed.Add) != 0 {
		t.Fatalf("after a transient gap the rule asks to add %v; want nothing", assessed.Add)
	}
	for _, unread := range issues.UnreadOf(view, databaseEvent{}, region) {
		if len(unread.Fix) != 0 {
			t.Fatalf("unread %+v names a fix; a transient gap needs none", unread)
		}
	}
	_, last := read(collect.KindHealth, collect.KindInventory)
	for name, findings := range map[string][]issues.Finding{"gap": gap, "next complete read": last} {
		if len(findings) != 1 || findings[0].Severity != first[0].Severity || findings[0].Material.Digest() != first[0].Material.Digest() {
			t.Errorf("%s: findings = %+v; want the first read's severity and material", name, findings)
		}
	}
}
