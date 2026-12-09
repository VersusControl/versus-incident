package awsreplicas

// The findings and activity tests run the imported-findings rules
// (GuardDuty, Inspector, IAM Access Analyzer, Security Hub) and the
// CloudTrail activity rules (detection switched off, persistence by a
// person, a key scheduled for deletion, probing, an exposure opened by a
// person) end to end: real server binaries on one Postgres database, the
// estate accounts connected through the Settings wizard, the in-code fake
// AWS behind a front in this process.
//
// The front here wraps the estate front (reliability_test.go). On top of
// what that refuses and counts, it can hold every findings read (to keep a
// first read going across a restart), answer one account's GuardDuty from
// the fake's world (so a test can add findings whose count moves on every
// read, or suspend the detector), answer one account's GuardDuty list as
// empty (the findings archived in AWS) or failing (a read that is not
// complete), and answer a trail's status as not logging. Change-feed events
// are added to the fake with fakeaws.AddEvent.
//
// They skip unless the variables reliability_test.go lists are set.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// Rule IDs of the imported findings and the activity.
const (
	guardDutyRule     = "guardduty-finding"
	exploitRule       = "known-exploited-vulnerability"
	externalRule      = "external-access"
	hubControlsRule   = "security-hub-controls"
	detectionOffRule  = "detection-off"
	persistenceRule   = "persistence-by-person"
	keyDeletionRule   = "kms-key-pending-deletion"
	probingRule       = "probing"
	publicImageRule   = "public-snapshot-image"
	estatePersonRole  = "AWSReservedSSO_Admin_0123456789abcdef"
	estatePipeline    = "terraform-apply"
	pipelineUserAgent = "APN/1.0 HashiCorp/1.0 Terraform/1.9.0"
)

// findingActivityRules are the rule IDs these tests watch.
var findingActivityRules = []string{guardDutyRule, exploitRule, externalRule, hubControlsRule, detectionOffRule, persistenceRule, keyDeletionRule, probingRule}

func estateRoleARN(account, role string) string { return "arn:aws:iam::" + account + ":role/" + role }

func estateTrailARN(account, name string) string {
	return "arn:aws:cloudtrail:" + fakeaws.EstateHomeRegion + ":" + account + ":trail/" + name
}

// worldDetectorID is the detector ID the fake's world gives an account.
func worldDetectorID(account string) string { return strings.Repeat(account[len(account)-4:], 8) }

func person(account string) string {
	return "a person (" + estateRoleARN(account, estatePersonRole) + ")"
}

// findingsWant are the estate's imported-findings issues, and its key
// scheduled for deletion that a volume uses, which need no change event
// (pkg/aws/rules/findings_estate_test.go and activity_estate_test.go).
var findingsWant = []wantIssue{
	{fakeaws.EstateShared, guardDutyRule, "critical", regexp.MustCompile(`^` + regexp.QuoteMeta("GuardDuty: EKS cluster "+fakeaws.EstateClusterName(fakeaws.EstateShared)+" may be compromised (attack sequence)") + `$`), false},
	{fakeaws.EstateHub, exploitRule, "critical", regexp.MustCompile(`^` + regexp.QuoteMeta(fakeaws.EstateBastion+" has "+fakeaws.EstateBastionVulnerability+", which has a known exploit, and is reachable from the internet") + `$`), false},
	{fakeaws.EstateData, externalRule, "medium", regexp.MustCompile(`^` + regexp.QuoteMeta(fakeaws.EstateSharedKey+" is shared with unknown account "+fakeaws.EstateOutside) + `$`), false},
	{fakeaws.EstateData, externalRule, "medium", regexp.MustCompile(`^` + regexp.QuoteMeta(fakeaws.EstateVpcQueue+" is shared with anyone matching a condition (not fully proven)") + `$`), false},
	{fakeaws.EstateData, keyDeletionRule, "critical", regexp.MustCompile(`^KMS key ` + fakeaws.EstatePendingKeyID + ` is scheduled for deletion$`), false},
	// The old volume the key pending deletion encrypts, left attached to
	// nothing (pkg/aws/rules/identity_estate_test.go).
	{fakeaws.EstateData, "detached-volumes", "medium", regexp.MustCompile(`^1 volume in ` + fakeaws.EstateHomeRegion + ` attached to nothing, 20 GiB, all encrypted$`), false},
}

// activityWant are the issues the estate's change events (activityEvents)
// open beside findingsWant.
func activityWant() []wantIssue {
	return []wantIssue{
		{fakeaws.EstateData, detectionOffRule, "critical", regexp.MustCompile(`^AWS Config recorder default stopped$`), false},
		{fakeaws.EstateData, detectionOffRule, "critical", regexp.MustCompile(`^Logging stopped on trail ` + fakeaws.EstateWritesTrail + `$`), false},
		{fakeaws.EstateWorkloads, persistenceRule, "high", regexp.MustCompile(`^` + regexp.QuoteMeta("svc-legacy-sync was given administrator rights by "+person(fakeaws.EstateWorkloads)) + `$`), false},
		{fakeaws.EstateData, persistenceRule, "high", regexp.MustCompile(`^` + regexp.QuoteMeta("analyst was given a console password by "+person(fakeaws.EstateData)) + `$`), false},
		{fakeaws.EstateWorkloads, probingRule, "high", regexp.MustCompile(`^recon made a burst of denied calls$`), false},
	}
}

// probeEvents are an outside account's 25 denied writes across 6 APIs
// within half an hour (probing) and Versus's own reader refused 30 writes
// across 5 APIs (never probing), ending at end, in the workloads account's
// global feed.
func probeEvents(end time.Time) []fakeaws.Event {
	var events []fakeaws.Event
	probe := []string{"CreateUser", "AttachUserPolicy", "PutBucketPolicy", "RunInstances", "CreateAccessKey", "PutRolePolicy"}
	for index := range 25 {
		events = append(events, fakeaws.Event{Account: fakeaws.EstateWorkloads, Region: fakeaws.EstateGlobalRegion, Name: probe[index%len(probe)],
			Source: "iam.amazonaws.com", At: end.Add(-time.Duration(25-index) * time.Minute), Principal: estateRoleARN(fakeaws.EstateOutside, "recon"),
			UserAgent: "aws-cli/2.15.0", ErrorCode: "AccessDenied"})
	}
	reader := []string{"GenerateCredentialReport", "PutBucketPolicy", "CreateTags", "PutEventSelectors", "UpdateTrail"}
	for index := range 30 {
		events = append(events, fakeaws.Event{Account: fakeaws.EstateWorkloads, Region: fakeaws.EstateGlobalRegion, Name: reader[index%len(reader)],
			Source: "iam.amazonaws.com", At: end.Add(-time.Duration(30-index) * time.Minute), Principal: estateRoleARN(fakeaws.EstateWorkloads, "versus-reader"),
			ErrorCode: "AccessDenied"})
	}
	return events
}

// activityEvents are the estate's change events of the last day as of
// now, inside the first read's 24-hour lookback: the data account's
// writes trail stopped by a person and its recorder by a pipeline, a key
// scheduled for deletion, a console password and administrator rights
// given by a person, the workloads trail stopped and started again (it
// logs: nothing), a pipeline's console password (nothing), a person
// opening the hub bastion's SSH group (evidence on the path issue), the
// probe and the reader's refused writes.
func activityEvents(now time.Time) []fakeaws.Event {
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	home, global := fakeaws.EstateHomeRegion, fakeaws.EstateGlobalRegion
	data, workloads, hub := fakeaws.EstateData, fakeaws.EstateWorkloads, fakeaws.EstateHub
	events := []fakeaws.Event{
		{Account: data, Region: home, Name: "StopLogging", Source: "cloudtrail.amazonaws.com", At: ago(20 * time.Hour),
			Principal: estateRoleARN(data, estatePersonRole), UserAgent: "AWS Internal", RequestParameters: map[string]any{"name": estateTrailARN(data, fakeaws.EstateWritesTrail)}},
		{Account: data, Region: home, Name: "StopConfigurationRecorder", Source: "config.amazonaws.com", At: ago(18 * time.Hour),
			Principal: estateRoleARN(data, estatePipeline), UserAgent: pipelineUserAgent, RequestParameters: map[string]any{"configurationRecorderName": "default"}},
		{Account: workloads, Region: home, Name: "StopLogging", Source: "cloudtrail.amazonaws.com", At: ago(10 * time.Hour),
			Principal: estateRoleARN(workloads, estatePersonRole), RequestParameters: map[string]any{"name": estateTrailARN(workloads, fakeaws.EstateAuditTrailName)}},
		{Account: workloads, Region: home, Name: "StartLogging", Source: "cloudtrail.amazonaws.com", At: ago(9 * time.Hour),
			Principal: estateRoleARN(workloads, estatePersonRole), RequestParameters: map[string]any{"name": estateTrailARN(workloads, fakeaws.EstateAuditTrailName)}},
		{Account: data, Region: global, Name: "CreateLoginProfile", Source: "iam.amazonaws.com", At: ago(16 * time.Hour),
			Principal: estateRoleARN(data, estatePersonRole), RequestParameters: map[string]any{"userName": "analyst"}},
		{Account: workloads, Region: global, Name: "AttachUserPolicy", Source: "iam.amazonaws.com", At: ago(15 * time.Hour),
			Principal:         estateRoleARN(workloads, estatePersonRole),
			RequestParameters: map[string]any{"userName": "svc-legacy-sync", "policyArn": "arn:aws:iam::aws:policy/AdministratorAccess"}},
		{Account: workloads, Region: global, Name: "CreateLoginProfile", Source: "iam.amazonaws.com", At: ago(10 * time.Hour),
			Principal: estateRoleARN(workloads, estatePipeline), UserAgent: pipelineUserAgent, RequestParameters: map[string]any{"userName": "svc-legacy-sync"}},
		{Account: data, Region: home, Name: "ScheduleKeyDeletion", Source: "kms.amazonaws.com", At: ago(14 * time.Hour),
			Principal: estateRoleARN(data, estatePersonRole), RequestParameters: map[string]any{"keyId": fakeaws.EstatePendingKeyID, "pendingWindowInDays": 30}},
		{Account: hub, Region: home, Name: "AuthorizeSecurityGroupIngress", Source: "ec2.amazonaws.com", At: ago(12 * time.Hour),
			Principal: estateRoleARN(hub, estatePersonRole), RequestParameters: map[string]any{"groupId": fakeaws.WorldAdminGroup,
				"ipPermissions": map[string]any{"items": []any{map[string]any{"ipProtocol": "tcp", "fromPort": 22, "toPort": 22,
					"ipRanges": map[string]any{"items": []any{map[string]any{"cidrIp": "0.0.0.0/0"}}}}}}}},
	}
	return append(events, probeEvents(ago(2*time.Hour))...)
}

// ---- the front ----

// findingsFront adds the findings and activity controls to the estate
// front.
type findingsFront struct {
	*estateFront

	mu sync.Mutex
	// hold, while set, keeps every GuardDuty, Inspector and Access
	// Analyzer request waiting until it is closed.
	hold     chan struct{}
	heldSeen int
	// holdOnly, when not empty, limits the hold to these accounts' reads.
	holdOnly map[string]bool
	// deniedFeed are the Regions whose change-feed reads (LookupEvents)
	// are refused.
	deniedFeed map[string]bool
	// worldSnapshots are the accounts whose manual database snapshots
	// the fake's world serves (SetDBSnapshots), not the estate.
	worldSnapshots map[string]bool
	// regionalFeed, while set, holds the regional change-feed reads
	// (LookupEvents outside the global stream's Region) with the findings
	// reads, so the account-wide stream is read while they are pending.
	regionalFeed bool
	// world are the accounts whose GuardDuty the fake's world answers.
	world map[string]bool
	// archived answers an account's GuardDuty list empty; failing answers
	// it with a server error.
	archived, failing map[string]bool
	listFails         map[string]int
	findingReads      map[string]int
	// trailOff answers the trails named (by ARN) as not logging, trailOn
	// as logging.
	trailOff, trailOn map[string]bool
	// lookups counts the change-feed reads (LookupEvents) by
	// "<account> <Region>".
	lookups map[string]int
}

// lookupCounts copies the change-feed read counts.
func (f *findingsFront) lookupCounts() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int, len(f.lookups))
	for key, n := range f.lookups {
		out[key] = n
	}
	return out
}

func newFindingsFront(t *testing.T) (*fakeaws.Server, *findingsFront) {
	t.Helper()
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	inner := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	inner.server.Close()
	f := &findingsFront{estateFront: inner, world: map[string]bool{}, archived: map[string]bool{}, failing: map[string]bool{},
		listFails: map[string]int{}, findingReads: map[string]int{}, trailOff: map[string]bool{}, trailOn: map[string]bool{}, lookups: map[string]int{}}
	inner.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(inner.server.Close)
	return fake, f
}

func (f *findingsFront) holdFindings() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hold = make(chan struct{})
}

func (f *findingsFront) releaseFindings() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hold != nil {
		close(f.hold)
		f.hold = nil
	}
}

func (f *findingsFront) set(field map[string]bool, key string, on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	field[key] = on
}

func (f *findingsFront) heldCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.heldSeen
}

func (f *findingsFront) reads(account string) (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.findingReads[account], f.listFails[account]
}

func (f *findingsFront) refuses(action string) bool {
	f.estateFront.mu.Lock()
	defer f.estateFront.mu.Unlock()
	for _, pattern := range f.estateFront.denied {
		if actionMatches(pattern, action) {
			f.estateFront.refused[action]++
			return true
		}
	}
	return false
}

// guardDutyOperation names a GuardDuty REST request.
func guardDutyOperation(request *http.Request) string {
	parts := strings.Split(strings.Trim(request.URL.Path, "/"), "/")
	switch {
	case request.Method == http.MethodGet && len(parts) == 1 && parts[0] == "detector":
		return "ListDetectors"
	case request.Method == http.MethodGet && len(parts) == 2 && parts[0] == "detector":
		return "GetDetector"
	case request.Method == http.MethodPost && len(parts) == 3 && parts[2] == "findings":
		return "ListFindings"
	case request.Method == http.MethodPost && len(parts) == 4 && parts[2] == "findings" && parts[3] == "get":
		return "GetFindings"
	}
	return request.Method + " " + request.URL.Path
}

// findingsOperation names a GuardDuty, Inspector or Access Analyzer REST
// request as its IAM action does; the estate front's mapper names only
// query and JSON-target requests.
func findingsOperation(service string, request *http.Request) string {
	path := strings.Trim(request.URL.Path, "/")
	switch service {
	case "guardduty":
		return guardDutyOperation(request)
	case "inspector2":
		switch path {
		case "status/batch/get":
			return "BatchGetAccountStatus"
		case "findings/list":
			return "ListFindings"
		}
	case "access-analyzer":
		switch {
		case request.Method == http.MethodGet && path == "analyzer":
			return "ListAnalyzers"
		case path == "finding":
			return "ListFindings"
		case path == "findingv2":
			return "ListFindingsV2"
		}
	}
	return request.Method + " " + request.URL.Path
}

func writeAWSJSON(writer http.ResponseWriter, status int, body string) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_, _ = io.WriteString(writer, body)
}

func (f *findingsFront) serve(writer http.ResponseWriter, request *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(request.Body, 8<<20))
	request.Body = io.NopCloser(bytes.NewReader(body))
	request.ContentLength = int64(len(body))
	service := ""
	if match := credentialScope.FindStringSubmatch(request.Header.Get("Authorization")); match != nil {
		service = match[1]
	}
	account := twelveDigits.FindString(request.Header.Get("X-Amz-Security-Token"))
	if service == "rds" {
		f.mu.Lock()
		routed := f.worldSnapshots[account]
		f.mu.Unlock()
		action := request.URL.Query().Get("Action")
		if values, err := url.ParseQuery(string(body)); err == nil && values.Get("Action") != "" {
			action = values.Get("Action")
		}
		if routed && (action == "DescribeDBSnapshots" || action == "DescribeDBSnapshotAttributes") {
			request.Header.Set(fakeaws.ScenarioHeader, fakeaws.ScenarioBadDeploy)
			f.fake.ServeHTTP(writer, request)
			return
		}
	}
	region := ""
	if match := credentialRegion.FindStringSubmatch(request.Header.Get("Authorization")); match != nil {
		region = match[1]
	}
	f.mu.Lock()
	lookup := service == "cloudtrail" && strings.HasSuffix(request.Header.Get("X-Amz-Target"), ".LookupEvents")
	regionalFeed := f.regionalFeed && lookup && region != fakeaws.EstateGlobalRegion
	feedDenied := lookup && f.deniedFeed[region]
	if lookup {
		f.lookups[account+" "+region]++
	}
	f.mu.Unlock()
	if feedDenied {
		writeAccessDenied(writer, request, "cloudtrail", "cloudtrail:LookupEvents", account)
		return
	}
	if service == "guardduty" || service == "inspector2" || service == "access-analyzer" || regionalFeed {
		f.mu.Lock()
		hold := f.hold
		if hold != nil && len(f.holdOnly) > 0 && !f.holdOnly[account] {
			hold = nil
		}
		if hold != nil {
			f.heldSeen++
		}
		f.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-request.Context().Done():
				return
			}
		}
	}
	if service == "guardduty" || service == "inspector2" || service == "access-analyzer" {
		if action := service + ":" + findingsOperation(service, request); f.refuses(action) {
			writeAccessDenied(writer, request, service, action, account)
			return
		}
	}
	if service == "cloudtrail" && strings.HasSuffix(request.Header.Get("X-Amz-Target"), ".GetTrailStatus") {
		var doc struct{ Name string }
		_ = json.Unmarshal(body, &doc)
		f.mu.Lock()
		off, on := f.trailOff[doc.Name], f.trailOn[doc.Name]
		f.mu.Unlock()
		if (off || on) && !f.refuses("cloudtrail:GetTrailStatus") {
			writer.Header().Set("Content-Type", "application/x-amz-json-1.1")
			_, _ = fmt.Fprintf(writer, `{"IsLogging":%t}`, on)
			return
		}
	}
	if service == "guardduty" {
		f.mu.Lock()
		routed, archived, failing := f.world[account], f.archived[account], f.failing[account]
		f.mu.Unlock()
		if routed {
			operation := guardDutyOperation(request)
			switch {
			case operation == "ListFindings" && failing:
				f.mu.Lock()
				f.listFails[account]++
				f.mu.Unlock()
				writer.Header().Set("X-Amzn-Errortype", "InternalServerErrorException")
				writeAWSJSON(writer, http.StatusInternalServerError, `{"message":"Internal server error","__type":"InternalServerErrorException"}`)
				return
			case operation == "ListFindings" && archived:
				// GuardDuty leaves archived findings out of a read that
				// asks for service.archived = false.
				writeAWSJSON(writer, http.StatusOK, `{"findingIds":[]}`)
				return
			case operation == "GetFindings":
				f.mu.Lock()
				f.findingReads[account]++
				f.mu.Unlock()
			}
			request.Header.Set(fakeaws.ScenarioHeader, fakeaws.ScenarioBadDeploy)
			f.fake.ServeHTTP(writer, request)
			return
		}
	}
	f.estateFront.ServeHTTP(writer, request)
}

// ---- shared reads ----

// messageSort splits channel messages: first-read summaries, coverage
// notices, and the rest (an alert on its own, or a digest).
type messageSort struct{ summaries, notices, alerts []string }

func sortMessages(messages []string) messageSort {
	var out messageSort
	for _, message := range messages {
		switch {
		case strings.Contains(message, "found on first read"):
			out.summaries = append(out.summaries, message)
		case strings.Contains(message, "Coverage notice"):
			out.notices = append(out.notices, message)
		default:
			out.alerts = append(out.alerts, message)
		}
	}
	return out
}

// mentions counts the messages that name text.
func mentions(messages []string, text string) int {
	n := 0
	for _, message := range messages {
		// A channel's markdown escapes _, ( and ) in a title (\\_ in the
		// JSON body); the title is matched with the escapes taken out.
		if strings.Contains(message, text) || strings.Contains(strings.ReplaceAll(message, `\\`, ""), text) {
			n++
		}
	}
	return n
}

// tablesHolding lists the tables of the test database with a row whose
// text holds needle.
func (d *database) tablesHolding(needle string) []string {
	tables := d.texts(`SELECT table_name::text FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE' ORDER BY 1`)
	var out []string
	for _, table := range tables {
		if n := d.count(`SELECT count(*) FROM "`+strings.ReplaceAll(table, `"`, `""`)+`" t WHERE t::text LIKE '%' || $1 || '%'`, needle); n > 0 {
			out = append(out, fmt.Sprintf("%s:%d", table, n))
		}
	}
	return out
}

// issueStates maps issue ID to "state severity".
func (d *database) issueStates(ids []string) map[string]string {
	out := map[string]string{}
	for _, row := range d.texts(`SELECT id || ' ' || state || ' ' || severity FROM aws_issues WHERE id = ANY($1)`, ids) {
		id, rest, _ := strings.Cut(row, " ")
		out[id] = rest
	}
	return out
}

// eventsOf lists "issue kind detail" events of the issues since.
func (d *database) eventsOf(ids []string, since time.Time) []string {
	return d.texts(`SELECT issue_id || ' ' || kind || ' ' || detail FROM aws_issue_events WHERE issue_id = ANY($1) AND at >= $2 ORDER BY at, seq`, ids, since)
}

// leanChangeReads samples pg_stat_activity until stop and returns the
// distinct statements of the lean change read (storage.AWSChangeRows) it
// saw: the last statement of every connection to the test database stays
// in pg_stat_activity while the connection idles. A sample that fails is
// reported in the list as "sample error: ...". Each query runs under a
// context cancelled when stop closes, so the sampler never outlives it.
func leanChangeReads(dsn string, stop <-chan struct{}) <-chan []string {
	out := make(chan []string, 1)
	go func() {
		seen := map[string]bool{}
		defer func() {
			var list []string
			for query := range seen {
				list = append(list, query)
			}
			sort.Strings(list)
			out <- list
		}()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-stop
			cancel()
		}()
		pool, err := sql.Open("pgx", dsn)
		if err != nil {
			seen["sample error: "+err.Error()] = true
			return
		}
		defer pool.Close()
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			rows, err := pool.QueryContext(ctx, `SELECT query FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()`)
			if err != nil {
				if ctx.Err() == nil {
					seen["sample error: "+err.Error()] = true
				}
				continue
			}
			for rows.Next() {
				var query string
				if err := rows.Scan(&query); err != nil {
					seen["sample error: "+err.Error()] = true
					continue
				}
				if strings.Contains(query, "c.detail FROM aws_changes c WHERE") && strings.Contains(query, " LIMIT ") &&
					(strings.Contains(query, "c.event_name IN (") || strings.Contains(query, "c.error_code <> ''")) {
					seen[strings.Join(strings.Fields(query), " ")] = true
				}
			}
			if err := rows.Err(); err != nil && ctx.Err() == nil {
				seen["sample error: "+err.Error()] = true
			}
			rows.Close()
		}
	}()
	return out
}

// detail reads one issue's page as text.
func (s session) detail(t *testing.T, id string) string {
	t.Helper()
	got := s.do(http.MethodGet, "/api/admin/aws/issues/"+id, "")
	if got.status != http.StatusOK {
		t.Fatalf("issue %s = %d %.300s", id, got.status, got.body)
	}
	return string(got.body)
}

// findingsRun is one findings or activity test on one or two replicas.
type findingsRun struct {
	t        *testing.T
	s        *reliabilitySetup
	fake     *fakeaws.Server
	front    *findingsFront
	accounts []string
	replicas []*replica
	apis     map[string]session
	password map[string]*string
	failures []string
	// violations are invariants a sample broke, with its time.
	violations []string
	samples    int
}

func newFindingsRun(t *testing.T, dir string, intervals map[string]string, names ...string) *findingsRun {
	s := newReliabilitySetup(t, dir)
	s.health = "30s"
	s.intervals = intervals
	s.out.put("intervals", map[string]any{"health": s.health, "more": intervals})
	fake, front := newFindingsFront(t)
	run := &findingsRun{t: t, s: s, fake: fake, front: front, accounts: fakeaws.EstateAccounts(), apis: map[string]session{}, password: map[string]*string{}}
	for _, name := range names {
		r := newReplica(t, s.root, name, nil)
		t.Cleanup(r.stop)
		run.replicas = append(run.replicas, r)
		run.password[name] = new(string)
	}
	return run
}

func (run *findingsRun) fail(format string, args ...any) {
	run.failures = append(run.failures, fmt.Sprintf(format, args...))
	run.t.Errorf(format, args...)
}

func (run *findingsRun) start(r *replica) {
	run.apis[r.name] = run.s.start(r, run.front.estateFront, run.password[r.name])
}

// restart kills a replica, the way a lost node ends, and starts it again.
func (run *findingsRun) restart(r *replica) {
	r.kill()
	run.start(r)
}

// connect labels the security tooling account and connects the estate
// through the first replica.
func (run *findingsRun) connect() {
	api := run.apis[run.replicas[0].name]
	api.putLabel(run.t, fakeaws.EstateSecurityTooling, "security tooling")
	for _, account := range run.accounts {
		api.connectIn(run.t, account, estateNames[account], fakeaws.EstateHomeRegion)
	}
}

func (run *findingsRun) running() []*replica {
	var out []*replica
	for _, r := range run.replicas {
		if r.cmd != nil {
			out = append(out, r)
		}
	}
	return out
}

// evaluated counts every account's evaluations across the replicas.
func (run *findingsRun) evaluated() map[string]int {
	out := map[string]int{}
	for _, account := range run.accounts {
		for _, r := range run.replicas {
			out[account] += run.s.gate.count(r.name, account)
		}
	}
	return out
}

// waitEvaluated waits until every account has n more evaluations, on any
// replica, sampling with sample on the way.
func (run *findingsRun) waitEvaluated(n int, what string, sample func(string)) {
	from := run.evaluated()
	waitFor(run.t, what, reliabilityGuard, func() bool {
		if sample != nil {
			sample(what)
		}
		now := run.evaluated()
		for account, count := range from {
			if now[account] < count+n {
				return false
			}
		}
		return true
	})
}

// lists reads the Issues list on every running replica.
func (run *findingsRun) lists() map[string][]listedIssue {
	out := map[string][]listedIssue{}
	for _, r := range run.running() {
		out[r.name] = run.apis[r.name].issues(run.t).Items
	}
	return out
}

// agree samples every running replica and records a violation when two
// list a watched issue (by ID, or every issue of the watched rules when
// ids is empty) with different severities or one lists it and the other
// does not, unless the first replica's answer moved between the reads.
func (run *findingsRun) agree(phase string, rules []string, ids map[string]bool) map[string][]listedIssue {
	run.samples++
	lists := run.lists()
	pick := func(items []listedIssue) map[string]string {
		out := map[string]string{}
		for _, item := range items {
			if ids[item.ID] || (len(ids) == 0 && slices.Contains(rules, item.Rule)) || slices.Contains(rules, item.Rule) {
				out[item.ID] = item.Severity + "/" + item.State
			}
		}
		return out
	}
	names := make([]string, 0, len(lists))
	for name := range lists {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 2 {
		first, second := pick(lists[names[0]]), pick(lists[names[1]])
		if fmt.Sprint(first) != fmt.Sprint(second) {
			again := pick(run.apis[names[0]].issues(run.t).Items)
			if fmt.Sprint(again) == fmt.Sprint(first) {
				run.violations = append(run.violations, fmt.Sprintf("%s %s: replicas disagree: %s %v, %s %v", time.Now().UTC().Format(time.RFC3339), phase,
					names[0], first, names[1], second))
			}
		}
	}
	return lists
}

// rowsLike lists, cut to 700 characters, the rows of table whose text
// holds every one of needles: what a failed check looked at.
func (d *database) rowsLike(table string, needles ...string) []string {
	query := `SELECT left(t::text, 700) FROM "` + strings.ReplaceAll(table, `"`, `""`) + `" t WHERE true`
	args := []any{}
	for index, needle := range needles {
		args = append(args, needle)
		query += fmt.Sprintf(` AND t::text LIKE '%%' || $%d || '%%'`, index+1)
	}
	return d.texts(query+` LIMIT 40`, args...)
}

// activityState is what the activity rules read for the watched
// resources: baselines, stored changes since, trail and detector records.
func (run *findingsRun) activityState(since time.Time) map[string]any {
	d := run.s.db
	out := map[string]any{
		"baselines": append(append(append(d.rowsLike("aws_issue_baselines", persistenceRule), d.rowsLike("aws_issue_baselines", probingRule)...),
			d.rowsLike("aws_issue_baselines", detectionOffRule)...), d.rowsLike("aws_issue_baselines", publicImageRule)...),
		"changes": d.texts(`SELECT org_id || ' ' || account || ' ' || region || ' ' || event_name || ' ' || event_time::text || ' ' || actor_class || ' ' || coalesce(resource_arn, '')
			FROM aws_changes WHERE event_time >= $1 ORDER BY event_time`, since.Add(-5*time.Minute)),
		"trail":    d.rowsLike("aws_resources", fakeaws.EstateAuditTrailName),
		"detector": d.rowsLike("aws_resources", "guardduty", "status"),
		"guardduty_units": d.texts(`SELECT account || ' ' || region || ' ' || state || ' ' || error_code || ' ' || coalesce(attempted_at::text, '')
			FROM aws_sync_units WHERE service = 'guardduty' ORDER BY 1`),
		"image":        d.rowsLike("aws_resources", fakeaws.EstatePublicImage),
		"episodes":     d.episodeRows(),
		"not_assessed": notAssessedFor(run.apis[run.running()[0].name].issues(run.t), []string{detectionOffRule, persistenceRule, probingRule, publicImageRule, trustRule, "public-bucket"}),
	}
	return out
}

// guardDutyTouch adds an analyst's GuardDuty write to an account's feed
// now: the feed marks the account's GuardDuty unit changed, so it reads
// again on the next scheduler pass (the findings cadence is an hour).
func (run *findingsRun) guardDutyTouch(account, name string) {
	run.fake.AddEvent(fakeaws.Event{Account: account, Region: fakeaws.EstateHomeRegion, Name: name, Source: "guardduty.amazonaws.com",
		At: time.Now().UTC().Truncate(time.Second), Principal: estateRoleARN(account, estatePersonRole),
		RequestParameters: map[string]any{"detectorId": worldDetectorID(account), "findingIds": []any{"f000000" + strings.Repeat("a", 25)}}})
}

// ---- the tests ----

// TestAWSImportedFindingsRestartDuringFirstRead connects the estate through
// replica A of two OSS replicas on one database, with a day of change
// events in its feed and every GuardDuty, Inspector and Access Analyzer
// read held, and the regional change-feed reads with them, so the first
// read is still going once the other reads (the account-wide change stream
// among them) are in and their issues held. Both replicas are
// then killed and started again in turn, and the findings reads go
// through. The estate's imported findings, its key scheduled for
// deletion and the activity issues (persistence and probing from the
// account-wide stream, the stopped trail and recorder) join the same
// first-read episode: one first-read summary in
// all, no alert, no page, every imported-findings issue opened as existing
// when first read, and both replicas list the same issues. Then two more
// evaluations send nothing.
func TestAWSImportedFindingsRestartDuringFirstRead(t *testing.T) {
	// The estate's imported findings and the issues of its day of change
	// events: persistence and probing are account-wide (the global
	// stream), the stopped trail and recorder regional.
	imported := append(wantOf(findingsWant, findingActivityRules...), activityWant()...)
	run := newFindingsRun(t, "findings-first-read", map[string]string{"findings": "1m", "changes": "1m"}, "replica-a", "replica-b")
	s := run.s
	a, b := run.replicas[0], run.replicas[1]
	started := time.Now().UTC()
	for _, event := range activityEvents(started) {
		run.fake.AddEvent(event)
	}
	run.front.holdFindings()
	run.front.mu.Lock()
	run.front.regionalFeed = true
	run.front.mu.Unlock()
	run.start(a)
	run.start(b)
	run.connect()
	var summarySeenAt time.Time
	sample := func(phase string) {
		run.agree(phase, findingActivityRules, nil)
		if summarySeenAt.IsZero() && len(sortMessages(s.lark.messages()).summaries) > 0 {
			summarySeenAt = time.Now().UTC()
		}
		if n := s.pages.count(); n > 0 {
			run.violations = append(run.violations, fmt.Sprintf("%s %s: %d pages", time.Now().UTC().Format(time.RFC3339), phase, n))
		}
		if sorted := sortMessages(s.lark.messages()); len(sorted.alerts) > 0 || len(sorted.summaries) > 1 {
			run.violations = append(run.violations, fmt.Sprintf("%s %s: %d alerts, %d summaries", time.Now().UTC().Format(time.RFC3339), phase,
				len(sorted.alerts), len(sorted.summaries)))
		}
	}
	// The other reads are in and their issues held for the summary, while
	// every findings read waits.
	waitFor(t, "the first read's other issues to be held while the findings reads wait", reliabilityGuard, func() bool {
		sample("first read, findings held")
		return run.front.heldCount() > 0 && s.db.firstReadOpened() >= 10 && len(s.db.heldFirstRead()) > 0
	})
	if os.Getenv("AWS_FIRST_READ_RESTART_ON_DATA") != "" {
		// Pressure: restart the moment the last account connected (the
		// data account) has opened its first issues, while their
		// first-read entries are fresh, instead of after one more
		// evaluation.
		waitFor(t, "the data account's first issues to open", reliabilityGuard, func() bool {
			sample("first read, data opening")
			return s.db.count(`SELECT count(*) FROM aws_issues WHERE account_id = $1`, fakeaws.EstateData) > 0
		})
	} else {
		run.waitEvaluated(1, "one evaluation of every account with the findings reads held", sample)
	}
	// Whether the account-wide activity issues opened while the regional
	// streams were held: the case a first read must still fold.
	globalBeforeRelease := s.db.texts(`SELECT account_id || ' ' || rule || ' ' || region || ' ' || state FROM aws_issues WHERE rule = ANY($1) ORDER BY 1`,
		[]string{persistenceRule, probingRule})
	beforeRestart := map[string]any{"held_findings_requests": run.front.heldCount(), "first_read_opened": s.db.firstReadOpened(), "global_activity_issues": globalBeforeRelease,
		"held_first_read": len(s.db.heldFirstRead()), "episodes": s.db.episodeRows(), "summaries": len(sortMessages(s.lark.messages()).summaries)}
	if n := len(sortMessages(s.lark.messages()).summaries); n > 0 {
		run.fail("the first-read summary went out while the findings reads were still held (%d)", n)
	}

	// A restart of both replicas in the middle of the first read.
	restartAt := time.Now().UTC()
	run.restart(a)
	sample("replica A restarted")
	run.restart(b)
	sample("replica B restarted")
	run.front.releaseFindings()
	releasedAt := time.Now().UTC()

	ids := map[string]string{}
	reached := sampleUntil(t, reliabilityGuard, func() bool {
		sample("findings released")
		lists := run.lists()
		for name, items := range lists {
			missing, _, matched := matchIssues(imported, itemsOfRules(items, findingActivityRules...))
			if len(missing) > 0 {
				return false
			}
			for index, item := range matched {
				ids[imported[index].String()] = item.ID
			}
			_ = name
		}
		return len(sortMessages(s.lark.messages()).summaries) > 0
	})
	run.waitEvaluated(2, "two more evaluations of every account after the summary", sample)
	sorted := sortMessages(s.lark.messages())
	idList := make([]string, 0, len(ids))
	for _, id := range ids {
		idList = append(idList, id)
	}
	sort.Strings(idList)
	opened := s.db.texts(`SELECT issue_id || ' ' || detail FROM aws_issue_events WHERE kind = 'opened' AND issue_id = ANY($1) ORDER BY 1`, idList)
	// An issue folded into the summary records "in a first-read
	// summary"; any other alert record is an alert of its own.
	alerted := s.db.texts(`SELECT issue_id || ' ' || kind || ' ' || detail FROM aws_issue_events WHERE kind IN ('alerted', 'alert_given_up') AND issue_id = ANY($1)
		AND detail NOT LIKE '%in a first-read summary%'`, idList)
	// An issue confirmed after the first read waits in a later episode for
	// its follow-up summary (sent at its 15-minute settle); only an initial
	// episode left unsent is a fault.
	unsent := s.db.unsentInitialEpisodes()
	summaryCount := -1
	if len(sorted.summaries) == 1 {
		summaryCount = firstReadCount(sorted.summaries[0])
	}
	firstRead := s.db.firstReadOpened()

	if !reached {
		run.fail("the imported-findings issues or the summary did not arrive within %s of the release", reliabilityGuard)
	}
	if len(sorted.summaries) != 1 || len(sorted.alerts) != 0 || s.pages.count() != 0 {
		run.fail("first read with a restart: %d summaries, %d alerts, %d notices, %d pages; want 1, 0, 0", len(sorted.summaries), len(sorted.alerts), len(sorted.notices), s.pages.count())
	}
	if len(opened) != len(imported) {
		run.fail("opened events of the imported-findings issues: %v (want one each of %d)", opened, len(imported))
	}
	for _, row := range opened {
		if !strings.HasSuffix(row, " existed when first read") {
			run.fail("an imported-findings issue was not opened as existing when first read: %s", row)
		}
	}
	if len(alerted) > 0 {
		run.fail("imported-findings issues were alerted: %v", alerted)
	}
	if unsent != 0 {
		run.fail("%d first-read episodes left unsent", unsent)
	}
	stamps := initialStamps(t, s.db, releasedAt, summarySeenAt)
	for _, problem := range stamps.problems {
		run.fail("%s", problem)
	}
	if summaryCount >= 0 && summaryCount < firstRead {
		run.fail("the summary names %d issues, fewer than the %d the first read opened", summaryCount, firstRead)
	}
	// Whether the summary text names each imported-findings issue (it may
	// list only a count): recorded, not judged.
	named := map[string]bool{}
	for index, w := range imported {
		if len(sorted.summaries) == 1 {
			for _, item := range run.apis[a.name].issues(t).Items {
				if item.ID == ids[w.String()] {
					named[imported[index].String()] = strings.Contains(sorted.summaries[0], item.Title)
				}
			}
		}
	}
	if len(run.violations) > 0 {
		run.fail("%d sample violations in %d samples; first: %s", len(run.violations), run.samples, run.violations[0])
	}
	s.out.put("first_read_restart", map[string]any{"started": started, "restart_at": restartAt, "released_at": releasedAt,
		"before_restart": beforeRestart, "reached": reached, "ids": ids, "opened": opened, "alerted": alerted, "unsent_episodes": unsent,
		"summary_count": summaryCount, "summary_names": named, "first_read_opened": firstRead, "summaries": sorted.summaries, "alerts": sorted.alerts, "notices": sorted.notices,
		"summary_seen_at": summarySeenAt, "initial_stamps": stamps.rows, "opened_after_summary": s.db.confirmedAfterSummary(summarySeenAt),
		"first_read_issues": s.db.texts(`SELECT i.account_id || ' ' || i.rule || ' ' || i.severity || ' ' || i.state || ' | ' || i.title || ' | ' ||
			(SELECT string_agg(e2.kind || ':' || e2.detail || '@' || to_char(e2.at, 'HH24:MI:SS'), '; ' ORDER BY e2.at, e2.seq) FROM aws_issue_events e2 WHERE e2.issue_id = i.id AND e2.org_id = i.org_id)
			FROM aws_issues i WHERE EXISTS (SELECT 1 FROM aws_issue_events e WHERE e.issue_id = i.id AND e.org_id = i.org_id AND e.kind = 'opened' AND e.detail LIKE 'existed when first read%')
			ORDER BY 1`),
		"pages": s.pages.count(), "episodes": s.db.episodeRows(), "samples": run.samples, "violations": run.violations, "failures": run.failures,
		"evaluations": map[string]map[string]int{a.name: s.gate.evaluations(a.name, run.accounts), b.name: s.gate.evaluations(b.name, run.accounts)}})
}

// TestAWSImportedFindingLifecycleOnTwoReplicas runs two OSS replicas on one
// database with the hub's and the workloads account's GuardDuty answered
// by the fake's world (findings read every 30 seconds). Once the first-read
// summary is out, three high-severity GuardDuty findings on one instance
// appear in each account (their details carry an address, a user name and
// a command line): one critical issue per account, each named by exactly
// one message across the two replicas, two pages in all, and none of the
// secret-shaped values stored or sent. Every read moves the findings'
// count and last-seen time.
//
// The hub's issue is rejected on replica B; at least ten more reads, each
// with a new count, never reopen it and send nothing. The workloads
// findings are archived in GuardDuty while its list read fails: three
// failed reads and three evaluations leave the issue open; the next
// complete read resolves it once.
func TestAWSImportedFindingLifecycleOnTwoReplicas(t *testing.T) {
	// The findings units keep their hourly cadence whatever
	// collect.intervals.findings says (checks.go fixedCadences), so the
	// re-reads here are driven by GuardDuty writes in the feed, polled
	// every 30 seconds.
	run := newFindingsRun(t, "findings-lifecycle", map[string]string{"findings": "30s", "changes": "30s"}, "replica-a", "replica-b")
	s := run.s
	a, b := run.replicas[0], run.replicas[1]
	hub, workloads := fakeaws.EstateHub, fakeaws.EstateWorkloads
	run.front.set(run.front.world, hub, true)
	run.front.set(run.front.world, workloads, true)
	run.start(a)
	run.start(b)
	run.connect()
	sample := func(phase string) { run.agree(phase, []string{guardDutyRule}, nil) }
	summaryReached := sampleUntil(t, reliabilityGuard, func() bool {
		sample("first read")
		return len(sortMessages(s.lark.messages()).summaries) > 0
	})
	if !summaryReached {
		t.Fatalf("no first-read summary within %s", reliabilityGuard)
	}
	baseMessages, basePages := len(s.lark.messages()), s.pages.count()

	// New findings in both accounts.
	appeared := time.Now().UTC()
	run.fake.SetGuardDutyFindings(3)
	run.guardDutyTouch(hub, "UpdateFindingsFeedback")
	run.guardDutyTouch(workloads, "UpdateFindingsFeedback")
	ownerOf := func(account string) string {
		return "arn:aws:ec2:" + fakeaws.EstateHomeRegion + ":" + account + ":instance/i-0" + strings.Repeat("7", 16)
	}
	found := map[string]listedIssue{}
	opened := sampleUntil(t, reliabilityGuard, func() bool {
		lists := run.agree("new findings", []string{guardDutyRule}, nil)
		for _, items := range lists {
			for _, item := range itemsOfRules(items, guardDutyRule) {
				if item.Account == hub || item.Account == workloads {
					found[item.Account] = item
				}
			}
		}
		return len(found) == 2
	})
	run.waitEvaluated(2, "two evaluations after the new findings", sample)
	lists := run.lists()
	newMessages := s.lark.messages()[baseMessages:]
	sorted := sortMessages(newMessages)
	perTitle := map[string]int{}
	for account, item := range found {
		// Both accounts' issues share a title: a message names its
		// account by display name ("network · eu-south-2 · ...").
		n := 0
		for _, message := range append(slices.Clone(sorted.alerts), sorted.summaries...) {
			if strings.Contains(message, item.Title) && strings.Contains(message, estateNames[account]+" · ") {
				n++
			}
		}
		perTitle[account+" "+item.Title] = n
		if item.Severity != "critical" || item.State != "open" {
			run.fail("%s GuardDuty issue: %s; want critical, open", account, item)
		}
		if item.Owner != ownerOf(account) {
			run.fail("%s GuardDuty issue owner %q, want %q", account, item.Owner, ownerOf(account))
		}
	}
	rows := s.db.texts(`SELECT account_id || ' ' || id || ' ' || state || ' ' || severity FROM aws_issues WHERE rule = $1 AND account_id = ANY($2) ORDER BY 1`,
		guardDutyRule, []string{hub, workloads})
	if !opened || len(rows) != 2 {
		run.fail("GuardDuty issues of the hub and workloads: %v (listed %v); want one each", rows, found)
	}
	for key, n := range perTitle {
		if n != 1 {
			run.fail("%s was named by %d messages across the replicas, want 1", key, n)
		}
	}
	if pages := s.pages.count() - basePages; pages != 2 {
		run.fail("the two new critical issues paged %d times, want 2", pages)
	}
	if len(sorted.summaries) > 0 {
		run.fail("the new findings went out in a first-read summary: %v", sorted.summaries)
	}
	secrets := map[string][]string{}
	for _, needle := range []string{fakeaws.WorldFindingRemoteIP, fakeaws.WorldFindingUserName, "hunter2", fakeaws.WorldFindingAccessKeyID, "x.sh"} {
		if tables := s.db.tablesHolding(needle); len(tables) > 0 {
			secrets["db "+needle] = tables
		}
		if n := mentions(s.lark.messages(), needle); n > 0 {
			secrets["lark "+needle] = []string{fmt.Sprint(n)}
		}
	}
	if len(secrets) > 0 {
		run.fail("secret-shaped finding fields were stored or sent: %v", secrets)
	}
	s.out.put("new_findings", map[string]any{"appeared": appeared, "found": found, "rows": rows, "messages": newMessages, "per_title": perTitle,
		"pages": s.pages.count() - basePages, "lists": map[string][]string{a.name: itemStrings(itemsOfRules(lists[a.name], guardDutyRule)),
			b.name: itemStrings(itemsOfRules(lists[b.name], guardDutyRule))}, "secrets": secrets})

	// Reject the hub's issue on B; archive the workloads findings while
	// their read fails.
	hubIssue, workloadsIssue := found[hub], found[workloads]
	reject := run.apis[b.name].do(http.MethodPost, "/api/admin/aws/issues/"+hubIssue.ID+"/reject", `{"reason":"Brute force against a honeypot we run on purpose"}`)
	if reject.status != http.StatusOK || pathOf(reject.json(), "issue", "state") != "rejected" {
		t.Fatalf("reject = %d %.400s", reject.status, reject.body)
	}
	rejectedAt := time.Now().UTC()
	afterReject, pagesAtReject := len(s.lark.messages()), s.pages.count()
	hubReadsAtReject, _ := run.front.reads(hub)
	run.front.set(run.front.failing, workloads, true)
	run.front.set(run.front.archived, workloads, true)
	run.guardDutyTouch(workloads, "ArchiveFindings")
	// One analyst write on the hub per read moves its findings' count on
	// each read.
	touchedAt := -1
	touchHub := func() {
		if reads, _ := run.front.reads(hub); reads > touchedAt {
			touchedAt = reads
			run.guardDutyTouch(hub, "UpdateFindingsFeedback")
		}
	}
	watched := []string{hubIssue.ID, workloadsIssue.ID}
	check := func(phase string, workloadsWant string) {
		run.agree(phase, []string{guardDutyRule}, nil)
		states := s.db.issueStates(watched)
		now := time.Now().UTC().Format(time.RFC3339)
		if !strings.HasPrefix(states[hubIssue.ID], "rejected ") {
			run.violations = append(run.violations, now+" "+phase+": the rejected hub issue is "+states[hubIssue.ID])
		}
		if workloadsWant != "" && !strings.HasPrefix(states[workloadsIssue.ID], workloadsWant+" ") {
			run.violations = append(run.violations, now+" "+phase+": the workloads issue is "+states[workloadsIssue.ID]+", want "+workloadsWant)
		}
	}
	evalFrom := run.evaluated()
	// A failed findings read retries after FeedFallbackInterval (15
	// minutes), so one failed read and three evaluations with it are the
	// partial phase.
	waitFor(t, "a failed read and three evaluations of the archived workloads findings", reliabilityGuard, func() bool {
		check("archived, read failing", "open")
		touchHub()
		_, fails := run.front.reads(workloads)
		if fails == 0 {
			evalFrom = run.evaluated()
		}
		return fails >= 1 && run.evaluated()[workloads] >= evalFrom[workloads]+3
	})
	_, failedReads := run.front.reads(workloads)
	partialEvents := s.db.eventsOf([]string{workloadsIssue.ID}, rejectedAt)
	partialUnits := s.db.texts(`SELECT region || ' ' || service || ' ' || state || ' ' || error_code FROM aws_sync_units WHERE account = $1 AND service = 'guardduty'`, workloads)
	run.front.set(run.front.failing, workloads, false)
	// The failed unit waits for its retry; a rolling restart of replica
	// A starts its scheduler afresh, and it reads the unit at once.
	run.restart(a)
	completeAt := time.Now().UTC()
	resolved := sampleUntil(t, reliabilityGuard, func() bool {
		check("archived, read complete", "")
		touchHub()
		return strings.HasPrefix(s.db.issueStates(watched)[workloadsIssue.ID], "resolved ")
	})
	resolveEvents := s.db.texts(`SELECT kind || ' ' || detail FROM aws_issue_events WHERE issue_id = $1 AND kind = 'resolved'`, workloadsIssue.ID)
	// At least ten reads of the hub's findings after the reject, each
	// with a new count.
	waitFor(t, "ten reads of the hub's findings after the reject", reliabilityGuard, func() bool {
		check("rejected, count moving", "")
		touchHub()
		reads, _ := run.front.reads(hub)
		return reads >= hubReadsAtReject+10
	})
	run.waitEvaluated(1, "one more evaluation", func(phase string) { check(phase, "") })
	hubReads, _ := run.front.reads(hub)
	hubEvents := s.db.eventsOf([]string{hubIssue.ID}, rejectedAt)
	since := s.lark.messages()[afterReject:]
	sortedSince := sortMessages(since)
	if failedReads < 1 {
		run.fail("no failed read of the archived workloads findings")
	}
	for _, event := range partialEvents {
		if strings.Contains(event, " resolved ") || strings.Contains(event, " regressed ") {
			run.fail("a failed read moved the archived workloads issue: %s", event)
		}
	}
	if !resolved || len(resolveEvents) != 1 {
		run.fail("the archived workloads issue: resolved %t, resolve events %v; want resolved once on the complete read", resolved, resolveEvents)
	}
	for _, event := range hubEvents {
		if !strings.Contains(event, " rejected ") {
			run.fail("the rejected hub issue moved while its count changed: %s", event)
		}
	}
	if hubReads-hubReadsAtReject < 10 {
		run.fail("only %d reads of the hub findings after the reject", hubReads-hubReadsAtReject)
	}
	if len(sortedSince.alerts) > 0 || len(sortedSince.summaries) > 0 || s.pages.count() != pagesAtReject {
		run.fail("after the reject: %d alerts, %d summaries, %d pages; want none (notices: %d)", len(sortedSince.alerts), len(sortedSince.summaries),
			s.pages.count()-pagesAtReject, len(sortedSince.notices))
	}
	if n := mentions(sortedSince.notices, workloadsIssue.Title); n > 1 {
		run.fail("the workloads issue was named by %d coverage notices, want at most 1", n)
	}
	if len(run.violations) > 0 {
		run.fail("%d sample violations in %d samples; first: %s", len(run.violations), run.samples, run.violations[0])
	}
	s.out.put("lifecycle", map[string]any{"rejected_at": rejectedAt, "hub_reads_after_reject": hubReads - hubReadsAtReject, "hub_events": hubEvents,
		"failed_reads": failedReads, "partial_events": partialEvents, "partial_units": partialUnits, "complete_at": completeAt, "resolved": resolved,
		"resolved_after": time.Since(completeAt).Round(time.Second).String(), "resolve_events": resolveEvents, "messages_after_reject": since,
		"pages_after_reject": s.pages.count() - pagesAtReject, "samples": run.samples, "violations": run.violations, "failures": run.failures,
		"evaluations": map[string]map[string]int{a.name: s.gate.evaluations(a.name, run.accounts), b.name: s.gate.evaluations(b.name, run.accounts)}})
}

// TestAWSActivityRulesOnTwoReplicas runs two OSS replicas on one database
// with the shipped findings and trail cadences (a switch is picked up from
// its change event) and the feed polled every minute. Once the first-read
// summary is out, a person: stops the data account's writes trail and
// suspends its GuardDuty detector (UpdateDetector enable=false); removes
// the public access block of its public bucket; changes the trust policy
// of its vendor-monitoring role; gives a workloads user administrator
// rights. An outside role makes a burst of denied writes and Versus's own
// reader is refused 30 writes; a pipeline gives a console password. The
// same person also stops the workloads trail, suspends the hub's detector
// and shares the shared account's public image: those three are recorded
// as probes (accounts with Access Analyzer or Config off, and an image).
//
// Each new issue is named by exactly one message across the replicas: the
// trail and the detector critical, naming who and when; administrator
// rights high; the probe high and nothing for the reader or the pipeline.
// The bucket issue is raised one step, high to critical, and the trust
// issue medium to high, each with who did it, and each stays one issue.
// Both replicas list the same severities at every sample (at least 50);
// with the change feed then refused and replica A restarted, the raises
// hold (they are kept in the stored issue). Last, the trail logs again
// and the detector is enabled again: both issues resolve once.
func TestAWSActivityRulesOnTwoReplicas(t *testing.T) {
	run := newFindingsRun(t, "activity-replicas", map[string]string{"changes": "1m"}, "replica-a", "replica-b")
	s := run.s
	a, b := run.replicas[0], run.replicas[1]
	hub, workloads, shared, data := fakeaws.EstateHub, fakeaws.EstateWorkloads, fakeaws.EstateShared, fakeaws.EstateData
	run.front.set(run.front.world, hub, true)
	run.front.set(run.front.world, data, true)
	run.start(a)
	run.start(b)
	run.connect()
	watchRules := []string{detectionOffRule, persistenceRule, probingRule, keyDeletionRule, "public-bucket", trustRule, publicImageRule}
	summaryReached := sampleUntil(t, reliabilityGuard, func() bool {
		run.agree("first read", watchRules, nil)
		return len(sortMessages(s.lark.messages()).summaries) > 0
	})
	if !summaryReached {
		t.Fatalf("no first-read summary within %s", reliabilityGuard)
	}
	var bucket, trust, image listedIssue
	for _, item := range run.apis[a.name].issues(t).Items {
		switch {
		case item.Rule == "public-bucket" && item.Account == data:
			bucket = item
		case item.Rule == trustRule && item.Account == data && strings.HasPrefix(item.Title, "Role vendor-monitoring "):
			trust = item
		case item.Rule == publicImageRule && item.Account == shared:
			image = item
		}
	}
	if bucket.Severity != "high" || trust.Severity != "medium" || image.Severity != "medium" {
		t.Fatalf("before the changes: bucket %+v (want high), trust %+v (want medium), image %+v (want medium)", bucket, trust, image)
	}
	// Both replicas hash principals with one deployment secret: one
	// 32-byte row under the secret prefix, made by whichever wrote first.
	principalKeys := s.db.texts(`SELECT name || ' ' || length(data)::text FROM vs_blobs WHERE name LIKE '%' || $1`, "secret/aws-principal-key")
	if len(principalKeys) != 1 || !strings.HasSuffix(principalKeys[0], " 32") {
		run.fail("the principal key secret rows are %v, want one of 32 bytes", principalKeys)
	}
	s.out.put("principal_key_rows", principalKeys)
	baseMessages, basePages := len(s.lark.messages()), s.pages.count()

	// The changes.
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	dataTrail := estateTrailARN(data, fakeaws.EstateWritesTrail)
	workloadsTrail := estateTrailARN(workloads, fakeaws.EstateAuditTrailName)
	run.front.set(run.front.trailOff, workloadsTrail, true)
	run.fake.SetDetectorDisabled(true)
	home, global := fakeaws.EstateHomeRegion, fakeaws.EstateGlobalRegion
	byPerson := func(account, region, name, source string, parameters map[string]any) fakeaws.Event {
		return fakeaws.Event{Account: account, Region: region, Name: name, Source: source, At: now, Principal: estateRoleARN(account, estatePersonRole),
			RequestParameters: parameters}
	}
	// A stored switch event makes the findings unit read the status again
	// on the run it triggers: the status read is the proof, the event says
	// who and when. The detectors were switched just now (the fake answers
	// them off from here), so the events carry a time after the switch: a
	// status read before it honestly read on.
	detectorAt := time.Now().UTC().Add(time.Second).Truncate(time.Second)
	detectorOff := byPerson(data, home, "UpdateDetector", "guardduty.amazonaws.com", map[string]any{"detectorId": worldDetectorID(data), "enable": false})
	detectorOff.At = detectorAt
	events := []fakeaws.Event{
		byPerson(data, home, "StopLogging", "cloudtrail.amazonaws.com", map[string]any{"name": dataTrail}),
		detectorOff,
		byPerson(data, home, "DeleteBucketPublicAccessBlock", "s3.amazonaws.com", map[string]any{"bucketName": fakeaws.EstatePublicBucket}),
		byPerson(data, global, "UpdateAssumeRolePolicy", "iam.amazonaws.com", map[string]any{"roleName": "vendor-monitoring"}),
		byPerson(workloads, global, "AttachUserPolicy", "iam.amazonaws.com",
			map[string]any{"userName": "svc-legacy-sync", "policyArn": "arn:aws:iam::aws:policy/AdministratorAccess"}),
		{Account: workloads, Region: global, Name: "CreateLoginProfile", Source: "iam.amazonaws.com", At: now,
			Principal: estateRoleARN(workloads, estatePipeline), UserAgent: pipelineUserAgent, RequestParameters: map[string]any{"userName": "svc-legacy-sync"}},
		// The probes.
		byPerson(workloads, home, "StopLogging", "cloudtrail.amazonaws.com", map[string]any{"name": workloadsTrail}),
		func() fakeaws.Event {
			event := byPerson(hub, home, "UpdateDetector", "guardduty.amazonaws.com", map[string]any{"detectorId": worldDetectorID(hub), "enable": false})
			event.At = detectorAt
			return event
		}(),
		byPerson(shared, home, "ModifyImageAttribute", "ec2.amazonaws.com", map[string]any{"imageId": fakeaws.EstatePublicImage,
			"launchPermission": map[string]any{"add": map[string]any{"items": []any{map[string]any{"group": "all"}}}}}),
	}
	events = append(events, probeEvents(now)...)
	for _, event := range events {
		run.fake.AddEvent(event)
	}
	injected := time.Now().UTC()
	s.out.put("before_changes", run.activityState(now))

	wantNew := []wantIssue{
		{data, detectionOffRule, "critical", regexp.MustCompile(`^Logging stopped on trail ` + fakeaws.EstateWritesTrail + `$`), false},
		{data, detectionOffRule, "critical", regexp.MustCompile(`^GuardDuty turned off in ` + fakeaws.EstateHomeRegion + `$`), false},
		{workloads, persistenceRule, "high", regexp.MustCompile(`^` + regexp.QuoteMeta("svc-legacy-sync was given administrator rights by "+person(workloads)) + `$`), false},
		{workloads, probingRule, "high", regexp.MustCompile(`^recon made a burst of denied calls$`), false},
		// Accounts with IAM Access Analyzer or AWS Config off in AWS still
		// judge their trails and detectors.
		{workloads, detectionOffRule, "critical", regexp.MustCompile(`^Logging stopped on trail ` + fakeaws.EstateAuditTrailName + `$`), false},
		{hub, detectionOffRule, "critical", regexp.MustCompile(`^GuardDuty turned off in ` + fakeaws.EstateHomeRegion + `$`), false},
	}
	severityOf := func(items []listedIssue, id string) string {
		for _, item := range items {
			if item.ID == id {
				return item.Severity
			}
		}
		return ""
	}
	matched := map[int]listedIssue{}
	var lastMissing []wantIssue
	raised := map[string]string{}
	reached := sampleUntil(t, reliabilityGuard-time.Minute, func() bool {
		lists := run.agree("changes arriving", watchRules, nil)
		ok := true
		for _, items := range lists {
			missing, _, got := matchIssues(wantNew, itemsOfRules(items, detectionOffRule, persistenceRule, probingRule))
			lastMissing, matched = missing, got
			raised = map[string]string{"bucket": severityOf(items, bucket.ID), "trust": severityOf(items, trust.ID), "image": severityOf(items, image.ID)}
			ok = ok && len(missing) == 0 && raised["bucket"] == "critical" && raised["trust"] == "high"
		}
		return ok
	})
	arrivedAfter := time.Since(injected).Round(time.Second)
	s.out.put("after_changes", run.activityState(now))
	if !reached {
		run.fail("within %s of the events: missing %v, raises %v (want bucket critical, trust high)", reliabilityGuard-time.Minute, lastMissing, raised)
	}
	final := run.apis[a.name].issues(t).Items
	for _, item := range itemsOfRules(final, findingActivityRules...) {
		if strings.Contains(item.Title, "versus-reader") || strings.Contains(item.Owner, "versus-reader") {
			run.fail("Versus's own reader was raised: %s", item)
		}
		if strings.Contains(item.Title, "console password") && item.Account == workloads {
			run.fail("a pipeline's console password was raised: %s", item)
		}
	}
	for name, needle := range map[string]string{"bucket": fakeaws.EstatePublicBucket, "trust": "vendor-monitoring"} {
		n := 0
		for _, item := range final {
			if strings.Contains(item.Title, needle) && (item.Rule == "public-bucket" || item.Rule == trustRule || item.Rule == externalRule) {
				n++
			}
		}
		if n != 1 {
			run.fail("the %s is held by %d issues, want 1", name, n)
		}
	}
	trailIssue, detectorIssue := matched[0], matched[1]
	details := map[string]string{}
	for name, item := range map[string]listedIssue{"trail": trailIssue, "detector": detectorIssue, "bucket": bucket, "trust": trust} {
		if item.ID == "" {
			continue
		}
		details[name] = run.apis[b.name].detail(t, item.ID)
	}
	for name, at := range map[string]time.Time{"trail": now, "detector": detectorAt} {
		if text := details[name]; text != "" && !strings.Contains(text, "Switched off by "+person(data)+" at "+at.Format(time.RFC3339)) {
			run.fail("the %s issue does not name who and when (%s at %s): %.600s", name, person(data), at.Format(time.RFC3339), text)
		}
	}
	if !strings.Contains(details["bucket"], "Opened by "+person(data)) {
		run.fail("the raised bucket issue does not say who opened it: %.600s", details["bucket"])
	}
	if !strings.Contains(details["trust"], person(data)) {
		run.fail("the raised trust issue does not say who changed it: %.600s", details["trust"])
	}
	// The probes: recorded, judged in the defects they belong to.
	// A person sharing the image with everyone raises its issue one step,
	// naming who.
	imageDetail := run.apis[a.name].detail(t, image.ID)
	if severityOf(final, image.ID) != "high" || !strings.Contains(imageDetail, "Opened by "+person(shared)) {
		run.fail("the image made public by a person is %q and says: %.600s; want high, opened by %s", severityOf(final, image.ID), imageDetail, person(shared))
	}
	probes := map[string]any{"image_severity": severityOf(final, image.ID), "image_detail_opened_by": strings.Contains(imageDetail, "Opened by")}
	for _, item := range itemsOfRules(final, detectionOffRule) {
		if item.Account == workloads || item.Account == hub {
			probes["off_"+item.Account] = item.String()
		}
	}
	newMessages := s.lark.messages()[baseMessages:]
	sorted := sortMessages(newMessages)
	perIssue := map[string]int{}
	for index, item := range matched {
		// Two accounts can hold issues with one title (GuardDuty turned off
		// in a Region): their messages differ by the account they name.
		n := mentions(sorted.alerts, item.Title)
		if n > 1 {
			var named []string
			for _, message := range sorted.alerts {
				if mentions([]string{message}, item.Title) == 1 {
					named = append(named, message)
				}
			}
			n = mentions(named, item.Account)
		}
		perIssue[wantNew[index].String()] = n
	}
	for key, n := range perIssue {
		if n != 1 {
			run.fail("%s was named by %d alerts across the replicas, want 1", key, n)
		}
	}
	if len(sorted.summaries) > 0 {
		run.fail("changes after the first read went out in %d first-read summaries: %.600v", len(sorted.summaries), sorted.summaries)
	}
	s.out.put("changes", map[string]any{"injected": injected, "event_time": now, "arrived_after": arrivedAfter.String(), "reached": reached,
		"missing": fmt.Sprint(lastMissing), "matched": matched, "raised": raised, "bucket": bucket, "trust": trust, "probes": probes,
		"details": details, "messages": newMessages, "per_issue": perIssue, "pages": s.pages.count() - basePages})

	// Replica agreement over time, then the feed refused and A restarted.
	watch := map[string]bool{bucket.ID: true, trust.ID: true}
	for _, item := range matched {
		watch[item.ID] = true
	}
	// A rejected issue stays rejected: the trust issue, raised by the
	// person's change, is rejected on B before the samples, so neither the
	// restart nor the partial change read below may move its state or drop
	// its stored raise.
	rejectedAt := time.Now().UTC()
	if trust.ID != "" {
		reject := run.apis[b.name].do(http.MethodPost, "/api/admin/aws/issues/"+trust.ID+"/reject", `{"reason":"The vendor role change was approved"}`)
		if reject.status != http.StatusOK || pathOf(reject.json(), "issue", "state") != "rejected" {
			run.fail("reject the raised trust issue = %d %.400s", reject.status, reject.body)
		}
	}
	settled := s.db.issueStates(keysOf(watch))
	stable := func(phase string) {
		run.agree(phase, nil, watch)
		at := time.Now().UTC().Format(time.RFC3339)
		for id, state := range s.db.issueStates(keysOf(watch)) {
			if state != settled[id] {
				run.violations = append(run.violations, fmt.Sprintf("%s %s: %s moved from %q to %q", at, phase, id, settled[id], state))
				settled[id] = state
			}
		}
	}
	samplesFrom := run.samples
	for range 25 {
		stable("steady")
		time.Sleep(2 * time.Second) // testlint:allow the sampler's fixed interval between two samples
	}
	run.front.deny("cloudtrail:LookupEvents")
	refusedAt := time.Now().UTC()
	waitFor(t, "the refused change feed of every account", reliabilityGuard, func() bool {
		stable("feed refused")
		time.Sleep(time.Second) // testlint:allow the sampler's fixed interval on top of the wait's own pause
		for _, account := range run.accounts {
			if s.db.count(`SELECT count(*) FROM aws_sync_units WHERE account = $1 AND service = 'cloudtrail' AND attempted_at >= $2 AND error_code <> ''`, account, refusedAt) == 0 {
				return false
			}
		}
		return true
	})
	a.kill()
	stable("feed refused, A down")
	run.start(a)
	evalA := s.gate.evaluations(a.name, run.accounts)
	waitFor(t, "two evaluations of every account by the restarted replica A with the feed refused", reliabilityGuard, func() bool {
		stable("feed refused, A restarted")
		time.Sleep(time.Second) // testlint:allow the sampler's fixed interval on top of the wait's own pause
		for account, count := range evalA {
			if s.gate.count(a.name, account) < count+2 {
				return false
			}
		}
		return run.samples-samplesFrom >= 50
	})
	// Coverage notices for the issues whose feed is refused are expected;
	// a resolve, regress or reopen is a move.
	feedRefusedEvents := s.db.texts(`SELECT issue_id || ' ' || kind || ' ' || detail FROM aws_issue_events WHERE issue_id = ANY($1) AND at >= $2
		AND kind IN ('resolved', 'regressed', 'reopened') ORDER BY at, seq`, keysOf(watch), refusedAt)
	feedRefusedAll := s.db.eventsOf(keysOf(watch), refusedAt)
	refusedMessages := sortMessages(s.lark.messages()[baseMessages+len(newMessages):])
	run.front.deny()
	agreementSamples := run.samples - samplesFrom
	for _, event := range feedRefusedEvents {
		run.fail("with the feed refused a watched issue moved: %s", event)
	}
	if agreementSamples < 50 {
		run.fail("only %d agreement samples, want at least 50", agreementSamples)
	}
	if len(refusedMessages.alerts) > 0 {
		run.fail("with the feed refused %d alerts were sent: %v", len(refusedMessages.alerts), refusedMessages.alerts)
	}
	var trustEvents []string
	if trust.ID != "" {
		trustEvents = s.db.eventsOf([]string{trust.ID}, rejectedAt)
		if state := s.db.issueStates([]string{trust.ID})[trust.ID]; state != "rejected high" {
			run.fail("the rejected raised trust issue is %q after the restart and the partial change read, want \"rejected high\"", state)
		}
		// Rereads and coverage notices are not moves; a state change is.
		for _, event := range trustEvents {
			if kind := strings.Fields(event + " -")[1]; slices.Contains([]string{"opened", "reopened", "resolved", "regressed", "acknowledged"}, kind) {
				run.fail("the rejected trust issue moved: %s", event)
			}
		}
	}
	s.out.put("agreement", map[string]any{"watched": keysOf(watch), "settled": settled, "samples": agreementSamples, "refused_at": refusedAt,
		"rejected_trust": trust.ID, "rejected_at": rejectedAt, "trust_events": trustEvents,
		"feed_refused_events": feedRefusedEvents, "feed_refused_all_events": feedRefusedAll, "feed_refused_messages": refusedMessages,
		"violations": run.violations})
	var onIDs []string
	for index, item := range matched {
		if wantNew[index].rule == detectionOffRule && item.ID != "" {
			onIDs = append(onIDs, item.ID)
		}
	}
	if len(onIDs) == 0 {
		run.fail("neither logging nor GuardDuty off opened an issue in the data account; the on-again phase is skipped")
		s.out.put("failures", run.failures)
		return
	}

	// On again.
	onAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	run.front.set(run.front.trailOn, dataTrail, true)
	run.front.set(run.front.trailOff, workloadsTrail, false)
	run.fake.SetDetectorDisabled(false)
	run.fake.AddEvent(fakeaws.Event{Account: data, Region: home, Name: "StartLogging", Source: "cloudtrail.amazonaws.com", At: onAt,
		Principal: estateRoleARN(data, estatePersonRole), RequestParameters: map[string]any{"name": dataTrail}})
	run.fake.AddEvent(fakeaws.Event{Account: workloads, Region: home, Name: "StartLogging", Source: "cloudtrail.amazonaws.com", At: onAt,
		Principal: estateRoleARN(workloads, estatePersonRole), RequestParameters: map[string]any{"name": workloadsTrail}})
	detectorOnAt := time.Now().UTC().Add(time.Second).Truncate(time.Second)
	for _, account := range []string{data, hub} {
		run.fake.AddEvent(fakeaws.Event{Account: account, Region: home, Name: "UpdateDetector", Source: "guardduty.amazonaws.com", At: detectorOnAt,
			Principal: estateRoleARN(account, estatePersonRole), RequestParameters: map[string]any{"detectorId": worldDetectorID(account), "enable": true}})
	}
	resolved := sampleUntil(t, reliabilityGuard-time.Minute, func() bool {
		run.agree("on again", watchRules, nil)
		states := s.db.issueStates(onIDs)
		for _, id := range onIDs {
			if !strings.HasPrefix(states[id], "resolved ") {
				return false
			}
		}
		return true
	})
	resolvedAfter := time.Since(onAt).Round(time.Second)
	resolveEvents := s.db.texts(`SELECT issue_id || ' ' || kind || ' ' || detail FROM aws_issue_events WHERE issue_id = ANY($1) AND kind IN ('resolved', 'regressed', 'reopened') ORDER BY at`, onIDs)
	afterAll := sortMessages(s.lark.messages()[baseMessages:])
	if !resolved {
		run.fail("logging and GuardDuty on again did not resolve every detection-off issue: %v", s.db.issueStates(onIDs))
	}
	perResolve := map[string]int{}
	for _, row := range resolveEvents {
		id, _, _ := strings.Cut(row, " ")
		perResolve[id]++
		if !strings.Contains(row, " resolved ") {
			run.fail("a detection-off issue moved other than resolving: %s", row)
		}
	}
	for _, id := range onIDs {
		if perResolve[id] != 1 {
			run.fail("detection-off issue %s resolved %d times, want 1", id, perResolve[id])
		}
	}
	if len(run.violations) > 0 {
		run.fail("%d sample violations in %d samples; first: %s", len(run.violations), run.samples, run.violations[0])
	}
	s.out.put("on_again", map[string]any{"at": onAt, "resolved": resolved, "resolved_after": resolvedAfter.String(), "events": resolveEvents,
		"alerts_total": afterAll.alerts, "notices_total": afterAll.notices, "summaries_total": afterAll.summaries, "pages_total": s.pages.count() - basePages,
		"evaluations": map[string]map[string]int{a.name: s.gate.evaluations(a.name, run.accounts), b.name: s.gate.evaluations(b.name, run.accounts)},
		"failures":    run.failures})
}

// findingsOldDenied are the reads' actions the current reader policy adds
// for the imported findings and the activity rules: what an install with
// the previous release's policy is refused.
var findingsOldDenied = []string{
	"guardduty:GetDetector", "guardduty:GetFindings", "guardduty:ListDetectors", "guardduty:ListFindings",
	"inspector2:BatchGetAccountStatus", "inspector2:ListFindings", "access-analyzer:ListAnalyzers", "access-analyzer:ListFindings",
	"cloudtrail:GetTrailStatus", "kms:DescribeKey", "iam:GetUserPolicy",
}

// TestAWSFindingsActivityOldReaderPolicy runs the estate, with its change
// events, under the previous release's reader policy (the findings,
// trail status, key state and inline policy reads refused), findings
// re-read every 30 seconds. Every imported-findings rule and the key and
// detection-off rules read not assessed in every account, naming the
// actions to add; none of them opens anything or reads clear; each
// refused unit logs one line per streak, not one per attempt; the reliability,
// exposure and identity issues whose reads the old policy grants still open; one first-read
// summary, no alert, no page.
func TestAWSFindingsActivityOldReaderPolicy(t *testing.T) {
	run := newFindingsRun(t, "findings-old-policy", map[string]string{"findings": "30s", "changes": "1m"}, "server")
	s := run.s
	server := run.replicas[0]
	run.front.deny(findingsOldDenied...)
	for _, event := range activityEvents(time.Now().UTC()) {
		run.fake.AddEvent(event)
	}
	started := time.Now().UTC()
	run.start(server)
	run.connect()
	api := run.apis[server.name]
	findingUnits := []string{"guardduty", "inspector", "access-analyzer"}
	waitFor(t, "the findings reads of every account", reliabilityGuard, func() bool {
		return s.db.unitsAttempted(run.accounts, findingUnits, started)
	})
	granted := []wantIssue{}
	for _, w := range allEstateWant() {
		if !w.transient && !slices.Contains(findingActivityRules, w.rule) && !(w.rule == sshPathRule) {
			granted = append(granted, w)
		}
	}
	var opened []string
	complete := sampleUntil(t, reliabilityGuard, func() bool {
		answer := api.issues(t)
		for _, item := range itemsOfRules(answer.Items, guardDutyRule, exploitRule, externalRule, keyDeletionRule) {
			opened = append(opened, time.Now().UTC().Format(time.RFC3339)+" "+item.String())
		}
		missing, _, _ := matchIssues(granted, answer.Items)
		return len(missing) == 0 && len(sortMessages(s.lark.messages()).summaries) > 0
	})
	// Several more evaluations and findings attempts: the denial streaks
	// must still be logged once.
	run.waitEvaluated(3, "three more evaluations of every account under the old policy", nil)
	answer := api.issues(t)
	opened = append(opened, itemStrings(itemsOfRules(answer.Items, guardDutyRule, exploitRule, externalRule, keyDeletionRule))...)
	missing, _, _ := matchIssues(granted, answer.Items)
	rows := notAssessedFor(answer, findingActivityRules)
	denials := denialLines(server, 0)
	_, refused := run.front.counts()
	sorted := sortMessages(s.lark.messages())
	attempts := s.db.texts(`SELECT account || ' ' || region || ' ' || service || ' ' || state || ' ' || error_code FROM aws_sync_units WHERE service = ANY($1) ORDER BY 1`,
		append(slices.Clone(findingUnits), "trails", "kms", "role-use"))
	wantRows := map[string][]string{guardDutyRule: {"guardduty:ListDetectors"}, exploitRule: {"inspector2:BatchGetAccountStatus"},
		externalRule: {"access-analyzer:ListAnalyzers"}, keyDeletionRule: {"kms:DescribeKey"}}
	for _, account := range run.accounts {
		for rule, adds := range wantRows {
			// Only the data account holds customer keys: elsewhere no key
			// state is read and the key rule is truthfully clear.
			if rule == keyDeletionRule && account != fakeaws.EstateData {
				continue
			}
			found := false
			for _, row := range rows {
				if strings.HasPrefix(row, account+" "+rule+" ") {
					found = true
					for _, add := range adds {
						if !strings.Contains(row, add) {
							run.fail("old policy: %s does not name %s", row, add)
						}
					}
				}
			}
			if !found {
				run.fail("old policy: %s %s is not listed as not assessed (it reads clear)", account, rule)
			}
		}
	}
	if len(opened) > 0 {
		run.fail("under the old policy the imported-findings or key rules opened issues: %v", opened)
	}
	if !complete || len(missing) > 0 {
		run.fail("under the old policy the issues whose reads it grants: missing %v", missing)
	}
	if repeated := multiLogged(denials); len(repeated) > 0 {
		run.fail("under the old policy denials were logged more than once per unit: %v", repeated)
	}
	for _, unit := range findingUnits {
		n := 0
		for key := range denials {
			if strings.Contains(key, " "+unit+" ") {
				n++
			}
		}
		if n == 0 {
			run.fail("under the old policy no denial line for the %s unit: %v", unit, denials)
		}
	}
	if len(sorted.alerts) > 0 || s.pages.count() > 0 || len(sorted.summaries) != 1 {
		run.fail("under the old policy: %d summaries, %d alerts, %d pages; want 1, 0, 0", len(sorted.summaries), len(sorted.alerts), s.pages.count())
	}
	if resolved := s.db.texts(`SELECT issue_id || ' ' || kind FROM aws_issue_events WHERE kind IN ('resolved', 'regressed') AND at >= $1`, started); len(resolved) > 0 {
		run.fail("issues resolved or regressed: %v", resolved)
	}
	// The log lines of the denied findings units, by streak.
	s.out.put("old_policy", map[string]any{"denied": findingsOldDenied, "refused": refused, "not_assessed": rows, "denial_lines": denials,
		"opened_findings_or_key": opened, "missing_granted": fmt.Sprint(missing), "listed": itemStrings(answer.Items), "units": attempts,
		"summaries": sorted.summaries, "alerts": sorted.alerts, "pages": s.pages.count(), "failures": run.failures,
		"evaluations": s.gate.evaluations(server.name, run.accounts)})
}

// TestAWSFindingsActivityEstate connects the estate, with a day of change
// events in its feed, on one server: the OSS binary, the Enterprise binary
// without a licence, or (AWS_RELIABILITY_LICENSE_KEY) the licensed
// Enterprise binary. The first read lists exactly the estate's issues: the
// reliability, exposure and identity ones, the imported findings and the activity issues, with
// severity and title; all of them go out in one first-read summary, no
// alert, no page; rows are stored under the server's organization; the
// rules read the changes through the lean change read (seen in
// pg_stat_activity); the cost card has lines for the GuardDuty, Inspector
// and Access Analyzer reads.
//
// With a licence and AWS_FINDINGS_OSS_BIN set, the OSS binary reads the
// estate first, under the default organization, and is stopped; the
// licensed Enterprise binary then starts on the same database. It lists
// the same issues (same IDs: no new opening, no message, no page): the
// data account's stopped trail, opened only because its change event says
// it was on, stays open with who stopped it, so the rules read the default
// organization's changes. Then a person stops the workloads trail: a new
// critical issue under the licensed organization, named by one message
// and one page.
func TestAWSFindingsActivityEstate(t *testing.T) {
	ossBin := os.Getenv("AWS_FINDINGS_OSS_BIN")
	run := newFindingsRun(t, "findings-estate", map[string]string{"changes": "1m"}, "server")
	s := run.s
	server := run.replicas[0]
	connectedAt := time.Now().UTC()
	for _, event := range activityEvents(connectedAt) {
		run.fake.AddEvent(event)
	}
	want := append(allEstateWant(), activityWant()...)
	stopLean := make(chan struct{})
	lean := leanChangeReads(s.dsn, stopLean)
	licensedBin, licence, org := s.bin, s.licence, s.org
	twoPhase := licence != "" && ossBin != ""
	// Issues that open only on a confirming health read, five or more
	// minutes after the first: with two servers in one time box the first
	// phase does not wait for them, and one listed later is not extra.
	var transient []wantIssue
	if twoPhase {
		s.bin, s.licence, s.org = ossBin, "", "default"
		// The data account's GuardDuty is the world's, so the licensed
		// phase can add a finding.
		run.front.set(run.front.world, fakeaws.EstateData, true)
		var settledWant []wantIssue
		for _, w := range want {
			if w.transient {
				transient = append(transient, w)
			} else {
				settledWant = append(settledWant, w)
			}
		}
		want = settledWant
	}
	notTransient := func(extra []listedIssue) []listedIssue {
		if len(transient) == 0 {
			return extra
		}
		_, out, _ := matchIssues(transient, extra)
		return out
	}
	run.start(server)
	run.connect()
	api := run.apis[server.name]
	var violations []string
	samples := 0
	var lastMissing []wantIssue
	guard := confirmGuard
	if twoPhase {
		guard = reliabilityGuard
	}
	reached := sampleUntil(t, guard, func() bool {
		samples++
		answer := api.issues(t)
		missing, extra, _ := matchIssues(want, answer.Items)
		extra = notTransient(extra)
		now := time.Now().UTC().Format(time.RFC3339)
		for _, item := range extra {
			violations = append(violations, now+" extra issue listed: "+item.String())
		}
		sorted := sortMessages(s.lark.messages())
		if len(sorted.alerts) > 0 || s.pages.count() > 0 || len(sorted.summaries) > 1 {
			violations = append(violations, fmt.Sprintf("%s %d summaries, %d alerts, %d pages", now, len(sorted.summaries), len(sorted.alerts), s.pages.count()))
		}
		lastMissing = missing
		return len(missing) == 0 && len(sorted.summaries) > 0
	})
	run.waitEvaluated(2, "two more evaluations of the estate", nil)
	answer := api.issues(t)
	missing, extra, matched := matchIssues(want, answer.Items)
	extra = notTransient(extra)
	sorted := sortMessages(s.lark.messages())
	ids := map[string]string{}
	for index, item := range matched {
		ids[want[index].String()] = item.ID
	}
	trailDetail, pathDetail := "", ""
	for index, item := range matched {
		switch {
		case want[index].rule == detectionOffRule && strings.Contains(item.Title, fakeaws.EstateWritesTrail):
			trailDetail = api.detail(t, item.ID)
		case want[index].rule == sshPathRule && item.Account == fakeaws.EstateHub:
			pathDetail = api.detail(t, item.ID)
		}
	}
	cost := api.do(http.MethodGet, "/api/admin/aws/settings/cost", "")
	var costDoc map[string]any
	_ = json.Unmarshal(cost.body, &costDoc)
	reads := map[string]int64{}
	if list, ok := costDoc["reads"].([]any); ok {
		for _, entry := range list {
			row, _ := entry.(map[string]any)
			calls, _ := row["calls"].(float64)
			read, _ := row["read"].(string)
			reads[read] += int64(calls)
		}
	}
	firstOrg := s.org
	issueOrgs := s.db.texts(`SELECT DISTINCT org_id FROM aws_issues ORDER BY 1`)
	changeOrgs := s.db.texts(`SELECT org_id || ' ' || count(*) FROM aws_changes GROUP BY org_id ORDER BY 1`)
	unitOrgs := s.db.texts(`SELECT DISTINCT org_id FROM aws_sync_units WHERE service IN ('guardduty', 'inspector', 'access-analyzer', 'kms', 'trails') ORDER BY 1`)
	if !reached || len(missing) > 0 || len(extra) > 0 {
		run.fail("the estate with its changes: reached %t, missing %v, extra %v (last missing %v)", reached, missing, extra, lastMissing)
	}
	for index, item := range matched {
		if w := want[index]; item.Tier != w.tier() || item.State != "open" {
			run.fail("%s: tier %s, state %s; want tier %s, open", item, item.Tier, item.State, w.tier())
		}
	}
	if len(sorted.summaries) != 1 || len(sorted.alerts) != 0 || s.pages.count() != 0 {
		run.fail("first read of the estate with its changes: %d summaries, %d alerts, %d pages; want 1, 0, 0", len(sorted.summaries), len(sorted.alerts), s.pages.count())
	}
	if len(violations) > 0 {
		run.fail("%d sample violations in %d samples; first: %s", len(violations), samples, violations[0])
	}
	if !strings.Contains(trailDetail, "Switched off by "+person(fakeaws.EstateData)) {
		run.fail("the stopped data trail does not name who stopped it: %.500s", trailDetail)
	}
	if !strings.Contains(pathDetail, "Opened by "+person(fakeaws.EstateHub)) {
		run.fail("the hub's SSH path does not say who opened it: %.500s", pathDetail)
	}
	for _, read := range []string{"guardduty", "inspector", "access_analyzer"} {
		if reads[read] <= 0 {
			run.fail("the cost card shows no calls for the %s read: %v", read, reads)
		}
	}
	for _, orgs := range [][]string{issueOrgs, unitOrgs} {
		if len(orgs) != 1 || orgs[0] != firstOrg {
			run.fail("rows stored under %v, want only %s (issues %v, units %v)", orgs, firstOrg, issueOrgs, unitOrgs)
			break
		}
	}
	first := map[string]any{"bin": s.bin, "licensed": s.licence != "", "org": firstOrg, "reached": reached, "samples": samples, "violations": violations,
		"listed": itemStrings(answer.Items), "ids": ids, "summaries": sorted.summaries, "alerts": sorted.alerts, "pages": s.pages.count(),
		"trail_detail": trailDetail, "path_detail": pathDetail, "cost_reads": reads, "issue_orgs": issueOrgs, "change_orgs": changeOrgs, "unit_orgs": unitOrgs,
		"not_assessed": notAssessedFor(answer, findingActivityRules)}
	s.out.put("first", first)

	if twoPhase {
		server.stop()
		baseMessages, basePages := len(s.lark.messages()), s.pages.count()
		var transientRules []string
		for _, w := range transient {
			transientRules = append(transientRules, w.rule)
		}
		// Openings of the rules whose issues confirm on a later read are
		// left out: a transient one may confirm under either server.
		openedCount := func() int {
			return s.db.count(`SELECT count(*) FROM aws_issue_events e JOIN aws_issues i ON i.id = e.issue_id AND i.org_id = e.org_id
				WHERE e.kind = 'opened' AND NOT (i.rule = ANY($1))`, transientRules)
		}
		openedBefore := openedCount()
		s.bin, s.licence, s.org = licensedBin, licence, org
		switchedAt := time.Now().UTC()
		run.start(server)
		api = run.apis[server.name]
		run.waitEvaluated(2, "two evaluations of every account by the licensed server", nil)
		licensed := api.issues(t)
		lMissing, lExtra, lMatched := matchIssues(want, licensed.Items)
		lExtra = notTransient(lExtra)
		same := []string{}
		for index, item := range lMatched {
			if ids[want[index].String()] != item.ID {
				same = append(same, want[index].String()+": "+ids[want[index].String()]+" -> "+item.ID)
			}
		}
		lTrail := ""
		for index, item := range lMatched {
			if want[index].rule == detectionOffRule && strings.Contains(item.Title, fakeaws.EstateWritesTrail) {
				lTrail = api.detail(t, item.ID)
			}
		}
		openedAfter := openedCount()
		moved := s.db.texts(`SELECT issue_id || ' ' || kind || ' ' || detail FROM aws_issue_events WHERE kind IN ('resolved', 'regressed', 'reopened') AND at >= $1`, switchedAt)
		if len(lMissing) > 0 || len(lExtra) > 0 || len(same) > 0 {
			run.fail("the licensed server lists missing %v, extra %v, other IDs %v", lMissing, lExtra, same)
		}
		if openedAfter != openedBefore || len(moved) > 0 {
			run.fail("the licence opened %d issues and moved %v", openedAfter-openedBefore, moved)
		}
		if !strings.Contains(lTrail, "Switched off by "+person(fakeaws.EstateData)) {
			run.fail("under the licence the stopped data trail no longer names who stopped it (the default organization's changes are not read): %.500s", lTrail)
		}
		// A new finding under the licence: GuardDuty reports a brute force
		// on an instance of the data account, and an analyst's write in the
		// feed makes the findings unit read it now (its cadence is an
		// hour).
		run.fake.SetGuardDutyFindings(3)
		run.guardDutyTouch(fakeaws.EstateData, "UpdateFindingsFeedback")
		var stopped listedIssue
		stoppedSeen := sampleUntil(t, reliabilityGuard, func() bool {
			for _, item := range api.issues(t).Items {
				if item.Rule == guardDutyRule && item.Account == fakeaws.EstateData {
					stopped = item
				}
			}
			return stopped.ID != ""
		})
		run.waitEvaluated(1, "one more evaluation after the licensed stop", nil)
		stoppedRow := s.db.texts(`SELECT org_id || ' ' || state || ' ' || severity FROM aws_issues WHERE id = $1`, stopped.ID)
		since := sortMessages(s.lark.messages()[baseMessages:])
		if !stoppedSeen || stopped.Severity != "critical" {
			run.fail("under the licence the new data GuardDuty finding: %+v; want a critical issue", stopped)
		}
		if len(stoppedRow) != 1 || !strings.HasPrefix(stoppedRow[0], org+" ") {
			run.fail("the licensed stop is stored as %v, want under %s", stoppedRow, org)
		}
		if mentions(since.alerts, stopped.Title) != 1 || s.pages.count()-basePages != 1 || len(since.summaries) > 0 {
			run.fail("under the licence: %d messages name the new finding, %d pages, %d summaries; want 1, 1, 0", mentions(since.alerts, stopped.Title),
				s.pages.count()-basePages, len(since.summaries))
		}
		s.out.put("licensed", map[string]any{"org": org, "switched_at": switchedAt, "listed": itemStrings(licensed.Items), "missing": fmt.Sprint(lMissing),
			"extra": itemStrings(lExtra), "other_ids": same, "opened_since_switch": openedAfter - openedBefore, "moved": moved, "trail_detail": lTrail,
			"stopped": stopped, "stopped_row": stoppedRow, "messages": since, "pages": s.pages.count() - basePages,
			"alerts_since": since.alerts, "page_records": s.pages.all(),
			"alerted_since_switch": s.db.texts(`SELECT i.account_id || ' ' || i.rule || ' ' || i.severity || ' ' || i.state || ' | ' || i.title || ' | ' || e.kind || ':' || e.detail || '@' || to_char(e.at, 'HH24:MI:SS')
				FROM aws_issue_events e JOIN aws_issues i ON i.id = e.issue_id AND i.org_id = e.org_id WHERE e.at >= $1 AND e.kind IN ('alerted', 'opened', 'reopened', 'regressed')
				ORDER BY e.at, e.seq`, switchedAt),
			"issue_orgs":  s.db.texts(`SELECT org_id || ' ' || count(*) FROM aws_issues GROUP BY org_id ORDER BY 1`),
			"change_orgs": s.db.texts(`SELECT org_id || ' ' || count(*) FROM aws_changes GROUP BY org_id ORDER BY 1`)})
	}
	close(stopLean)
	// The sampler cancels its query when stop closes and then sends its
	// list; the hang guard only fails a sampler that never ends.
	var leanSeen []string
	select {
	case leanSeen = <-lean:
	case <-time.After(scaledTimeout(stopGrace)):
		t.Fatalf("hang guard (%s) reached waiting for the change-read sampler to stop", scaledTimeout(stopGrace))
	}
	leanQueries := 0
	for _, entry := range leanSeen {
		if !strings.HasPrefix(entry, "sample error: ") {
			leanQueries++
		}
	}
	if leanQueries == 0 {
		run.fail("the lean change read was never seen in pg_stat_activity: %v", leanSeen)
	}
	s.out.put("lean_change_reads", leanSeen)
	s.out.put("failures", run.failures)
}

// TestAWSFindingsIntervalHonoured runs one OSS server with
// collect.intervals.findings set to one minute and no change events: once
// the first read is in, the GuardDuty unit of each account whose detector
// is on reads again on that cadence: two more attempts each after its
// first read, none more than three minutes apart (a minute plus the
// scheduler's pass), where the shipped hourly cadence would read it once.
func TestAWSFindingsIntervalHonoured(t *testing.T) {
	run := newFindingsRun(t, "findings-interval", map[string]string{"findings": "1m"}, "server")
	s := run.s
	hub, data := fakeaws.EstateHub, fakeaws.EstateData
	run.front.set(run.front.world, hub, true)
	run.front.set(run.front.world, data, true)
	run.start(run.replicas[0])
	run.connect()
	attempts := map[string]map[string]bool{}
	seen := func() bool {
		rows := s.db.texts(`SELECT account || ' ' || attempted_at::text FROM aws_sync_units WHERE service = 'guardduty' AND region = $1 AND state = 'ok'
			AND account = ANY($2) AND attempted_at IS NOT NULL`, fakeaws.EstateHomeRegion, []string{hub, data})
		for _, row := range rows {
			account, at, _ := strings.Cut(row, " ")
			if attempts[account] == nil {
				attempts[account] = map[string]bool{}
			}
			attempts[account][at] = true
		}
		return len(attempts[hub]) >= 3 && len(attempts[data]) >= 3
	}
	reached := sampleUntil(t, reliabilityGuard, seen)
	counts := map[string]int{hub: len(attempts[hub]), data: len(attempts[data])}
	gaps := map[string][]string{}
	for account, set := range attempts {
		var times []time.Time
		for at := range set {
			parsed, err := time.Parse("2006-01-02 15:04:05.999999-07", at)
			if err != nil {
				t.Fatalf("attempted_at %q: %v", at, err)
			}
			times = append(times, parsed)
		}
		sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
		for index := 1; index < len(times); index++ {
			gap := times[index].Sub(times[index-1])
			gaps[account] = append(gaps[account], gap.Round(time.Second).String())
			if gap > 3*time.Minute {
				t.Errorf("%s: the GuardDuty unit waited %s between two reads with collect.intervals.findings 1m", account, gap.Round(time.Second))
			}
		}
	}
	s.out.put("interval", map[string]any{"findings": "1m", "attempts": attempts, "counts": counts, "gaps": gaps, "reached": reached})
	if !reached {
		t.Errorf("with collect.intervals.findings 1m the GuardDuty units were attempted %v times within %s; want at least 3 each", counts, reliabilityGuard)
	}
}

// stampCheck is what initialStamps found.
type stampCheck struct {
	rows     []string
	problems []string
}

// initialStamps checks the initial first-read episodes against the one
// summary: each is stamped sent, all with one time, after the held reads
// were released and no later than shortly after the summary was seen at
// the channel (the stamp is written once the send returns; the sampler
// sees the message within its pause).
func initialStamps(t *testing.T, d *database, releasedAt, summarySeenAt time.Time) stampCheck {
	t.Helper()
	var out stampCheck
	stamps := map[time.Time]bool{}
	rows, err := d.db.Query(`SELECT account_id, summary_sent_at FROM aws_issue_episodes WHERE kind = 'initial' ORDER BY account_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var account string
		var sent sql.NullTime
		if err := rows.Scan(&account, &sent); err != nil {
			t.Fatal(err)
		}
		out.rows = append(out.rows, fmt.Sprintf("%s %v", account, sent.Time.UTC().Format(time.RFC3339Nano)))
		switch {
		case !sent.Valid:
			out.problems = append(out.problems, "the initial episode of "+account+" was never stamped sent")
		case sent.Time.Before(releasedAt):
			out.problems = append(out.problems, fmt.Sprintf("the initial episode of %s was stamped sent at %s, before the held reads were released at %s",
				account, sent.Time.UTC().Format(time.RFC3339Nano), releasedAt.Format(time.RFC3339Nano)))
		case summarySeenAt.IsZero() || sent.Time.After(summarySeenAt.Add(5*time.Second)):
			out.problems = append(out.problems, fmt.Sprintf("the initial episode of %s was stamped sent at %s, not when the summary went out (seen %s)",
				account, sent.Time.UTC().Format(time.RFC3339Nano), summarySeenAt.Format(time.RFC3339Nano)))
		}
		if sent.Valid {
			stamps[sent.Time.UTC()] = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(out.rows) == 0 {
		out.problems = append(out.problems, "no initial first-read episode was stored")
	}
	if len(stamps) > 1 {
		out.problems = append(out.problems, fmt.Sprintf("the initial episodes carry %d different sent times for one summary: %v", len(stamps), out.rows))
	}
	return out
}

// TestAWSNewIssueWhileAnotherAccountCollects runs two OSS replicas on one
// database with only the hub account's GuardDuty, Inspector and Access
// Analyzer reads held, so the hub's first collection is still going while
// the other accounts have read. A person then stops the data account's
// writes trail: a new critical issue, named by exactly one alert and one
// page across the replicas while the hub still collects and before any
// first-read summary, and no other alert or page. Released, the first
// read ends in exactly one summary and still that one alert and page;
// every initial episode is stamped sent once, after the release.
func TestAWSNewIssueWhileAnotherAccountCollects(t *testing.T) {
	run := newFindingsRun(t, "first-read-settled", map[string]string{"findings": "1m", "changes": "1m"}, "replica-a", "replica-b")
	s := run.s
	a, b := run.replicas[0], run.replicas[1]
	hub, data := fakeaws.EstateHub, fakeaws.EstateData
	run.front.mu.Lock()
	run.front.holdOnly = map[string]bool{hub: true}
	run.front.mu.Unlock()
	run.front.holdFindings()
	run.start(a)
	run.start(b)
	run.connect()
	var summarySeenAt time.Time
	sample := func(phase string) {
		run.agree(phase, findingActivityRules, nil)
		if summarySeenAt.IsZero() && len(sortMessages(s.lark.messages()).summaries) > 0 {
			summarySeenAt = time.Now().UTC()
		}
	}
	// The data account has read: its findings units are attempted and its
	// first-read issues are held, while the hub's findings reads wait.
	waitFor(t, "the data account's first read while the hub's findings reads wait", reliabilityGuard, func() bool {
		sample("data reading, hub held")
		return run.front.heldCount() > 0 &&
			s.db.count(`SELECT count(*) FROM aws_sync_units WHERE account = $1 AND service IN ('guardduty', 'inspector', 'access-analyzer') AND attempted_at IS NOT NULL`, data) >= 3 &&
			s.db.count(`SELECT count(*) FROM aws_issues WHERE account_id = $1`, data) > 0
	})
	run.waitEvaluated(2, "two more evaluations of every account with the hub held", sample)
	settled := map[string]any{"held_requests": run.front.heldCount(), "episodes": s.db.episodeRows(), "first_read_opened": s.db.firstReadOpened()}
	if sorted := sortMessages(s.lark.messages()); len(sorted.alerts) > 0 || len(sorted.summaries) > 0 || s.pages.count() > 0 {
		run.fail("before any new issue, while the hub collects: %d alerts, %d summaries, %d pages; want none", len(sorted.alerts), len(sorted.summaries), s.pages.count())
	}

	// A truly new issue in the settled data account.
	dataTrail := estateTrailARN(data, fakeaws.EstateWritesTrail)
	run.front.set(run.front.trailOff, dataTrail, true)
	stoppedAt := time.Now().UTC().Add(time.Second).Truncate(time.Second)
	run.fake.AddEvent(fakeaws.Event{Account: data, Region: fakeaws.EstateHomeRegion, Name: "StopLogging", Source: "cloudtrail.amazonaws.com", At: stoppedAt,
		Principal: estateRoleARN(data, estatePersonRole), RequestParameters: map[string]any{"name": dataTrail}})
	var trail listedIssue
	alerted := sampleUntil(t, reliabilityGuard, func() bool {
		sample("data trail stopped, hub held")
		for _, item := range run.apis[a.name].issues(t).Items {
			if item.Rule == detectionOffRule && item.Account == data && strings.Contains(item.Title, fakeaws.EstateWritesTrail) {
				trail = item
			}
		}
		return trail.ID != "" && mentions(sortMessages(s.lark.messages()).alerts, trail.Title) > 0 && s.pages.count() > 0
	})
	run.waitEvaluated(1, "one more evaluation of every account after the alert", sample)
	whileHeld := sortMessages(s.lark.messages())
	heldStill := run.front.heldCount()
	if !alerted || trail.Severity != "critical" {
		run.fail("the data trail stopped while the hub collects: %+v, alerted %v; want a critical issue alerted", trail, alerted)
	}
	if n := mentions(whileHeld.alerts, trail.Title); n != 1 || len(whileHeld.alerts) != 1 || s.pages.count() != 1 || len(whileHeld.summaries) != 0 {
		run.fail("while the hub collects: the new trail issue named by %d alerts, %d alerts in all, %d pages, %d summaries; want 1, 1, 1, 0",
			n, len(whileHeld.alerts), s.pages.count(), len(whileHeld.summaries))
	}

	// The hub's reads go through: the first read ends.
	run.front.releaseFindings()
	releasedAt := time.Now().UTC()
	summarised := sampleUntil(t, reliabilityGuard, func() bool {
		sample("hub released")
		return !summarySeenAt.IsZero()
	})
	run.waitEvaluated(2, "two more evaluations of every account after the summary", sample)
	final := sortMessages(s.lark.messages())
	opened := s.db.texts(`SELECT detail FROM aws_issue_events WHERE issue_id = $1 AND kind = 'opened'`, trail.ID)
	stamps := initialStamps(t, s.db, releasedAt, summarySeenAt)
	if !summarised || len(final.summaries) != 1 {
		run.fail("after the hub's reads: %d first-read summaries; want 1", len(final.summaries))
	}
	if len(final.alerts) != 1 || s.pages.count() != 1 {
		run.fail("after the first read: %d alerts, %d pages; want only the trail's 1 and 1: %v", len(final.alerts), s.pages.count(), final.alerts)
	}
	if len(opened) != 1 || strings.Contains(opened[0], "first read") {
		run.fail("the new trail issue opened as %v; want one opening that is not a first read", opened)
	}
	if n := mentions(final.summaries, trail.Title); n > 0 {
		run.fail("the first-read summary names the new trail issue (%d), which was alerted on its own", n)
	}
	for _, problem := range stamps.problems {
		run.fail("%s", problem)
	}
	if unsent := s.db.unsentInitialEpisodes(); unsent != 0 {
		run.fail("%d first-read episodes left unsent", unsent)
	}
	if len(run.violations) > 0 {
		run.fail("%d sample violations in %d samples; first: %s", len(run.violations), run.samples, run.violations[0])
	}
	s.out.put("settled_while_collecting", map[string]any{"settled": settled, "stopped_at": stoppedAt, "trail": trail, "alerted": alerted,
		"opened_after_summary":   s.db.confirmedAfterSummary(summarySeenAt),
		"held_requests_at_alert": heldStill, "alerts_while_held": whileHeld.alerts, "summaries_while_held": len(whileHeld.summaries),
		"released_at": releasedAt, "summary_seen_at": summarySeenAt, "summaries": final.summaries, "alerts": final.alerts, "pages": s.pages.count(),
		"trail_opened": opened, "initial_stamps": stamps.rows, "episodes": s.db.episodeRows(), "samples": run.samples, "violations": run.violations,
		"failures": run.failures})
}

// The capped probe's world database snapshots: the snapshot-sharing read
// keeps at most 100 items a run, three quarters of them for its first
// pass, so the first run never reaches cappedSnapshot.
const (
	cappedSnapshots = 400
	cappedSnapshot  = 350
)

// TestAWSCappedReadSurfacesExistingItem probes a capped, rotating read on
// one OSS server, inventory every minute. The data account's 400 manual
// database snapshots, the first and the 350th shared with everyone since
// before connect, are read 100 a run (75 for the first pass). The 350th,
// read runs after the first-read summary and after a restart, opens as
// existing when first read, never pages, and goes out in a follow-up
// summary; the summaries say the read is partial ("N of M ... read so
// far") until the pass completes. The server is restarted while the pass
// is still running. A snapshot created and shared after connect pages
// once. Then the workloads account, with the same snapshots, joins while
// the data account is settled: its 350th and the earlier created snapshot
// (it existed before workloads connected) fold, and one more snapshot
// created after it joined pages once in each account.
func TestAWSCappedReadSurfacesExistingItem(t *testing.T) { runCappedProbe(t, false) }

// TestAWSCappedReadSecondAccountJoins is the second half of the capped
// probe, in its own time box: the data account is connected and has sent
// its first-read summary; then the workloads account joins. Its 350th
// snapshot folds as in the first half, and a snapshot created after it
// joined pages once in each account.
func TestAWSCappedReadSecondAccountJoins(t *testing.T) { runCappedProbe(t, true) }

// runCappedProbe runs the capped probe: the first half (one account, a
// restart mid-pass) or, with joining, the second (a second account joins).
func runCappedProbe(t *testing.T, joining bool) {
	label := "capped-first-read"
	if joining {
		label = "capped-first-read-join"
	}
	run := newFindingsRun(t, label, map[string]string{"changes": "1m"}, "server")
	s := run.s
	s.inventory = "1m"
	// A one-minute inventory projects far past the shipped 20,000-call day,
	// and the scheduler would stretch the rotating snapshot read first; the
	// probe is of the first pass, so the target is raised out of its way.
	s.callsPerDay = 1000000
	data, workloads := fakeaws.EstateData, fakeaws.EstateWorkloads
	old := time.Now().UTC().Add(-30 * 24 * time.Hour)
	run.fake.SetDBSnapshots(cappedSnapshots)
	for index := range cappedSnapshots + 2 {
		run.fake.SetDBSnapshotCreated(index, old)
	}
	run.fake.SetDBSnapshotPublic(cappedSnapshot)
	run.front.mu.Lock()
	run.front.worldSnapshots = map[string]bool{data: true, workloads: true}
	run.front.mu.Unlock()
	server := run.replicas[0]
	run.start(server)
	api := func() session { return run.apis[server.name] }
	api().putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	titleOf := func(index int) string { return "Database snapshot " + fakeaws.WorldDBSnapshot(index) + " is public" }
	issueOf := func(account string, index int) listedIssue {
		for _, item := range api().issues(t).Items {
			if item.Rule == "public-db-snapshot" && item.Account == account && item.Title == titleOf(index) {
				return item
			}
		}
		return listedIssue{}
	}
	shares := func(account string) int {
		return s.db.count(`SELECT count(DISTINCT arn) FROM aws_resources WHERE account = $1 AND service = 'rds-snapshots' AND arn LIKE '%#share'`, account)
	}
	openedOf := func(id string) []string {
		if id == "" {
			return nil
		}
		return s.db.texts(`SELECT detail FROM aws_issue_events WHERE issue_id = $1 AND kind = 'opened'`, id)
	}
	phases := map[string]any{}
	var connected []string
	// phase connects account, waits for its first-read summary, then makes
	// snapshot created public and created now, restarting the server first
	// when restart is set, and judges both snapshots once the existing one
	// has gone out in a summary and the new one has opened.
	phase := func(name, account string, created int, restart bool, newIn []string) {
		connected = append(connected, account)
		baseMessages, basePages := len(s.lark.messages()), s.pages.count()
		connectedAt := time.Now().UTC()
		api().connectIn(t, account, estateNames[account], fakeaws.EstateHomeRegion)
		var summaryAt time.Time
		sharesAtSummary := -1
		waitFor(t, name+": the account's first-read summary", reliabilityGuard, func() bool {
			if len(sortMessages(s.lark.messages()[baseMessages:]).summaries) > 0 {
				summaryAt, sharesAtSummary = time.Now().UTC(), shares(account)
				return true
			}
			return false
		})
		restartedAt, sharesAtRestart := time.Time{}, -1
		if restart {
			sharesAtRestart = shares(account)
			run.restart(server)
			restartedAt = time.Now().UTC()
		}
		createdAt := time.Now().UTC()
		run.fake.SetDBSnapshots(created + 1)
		run.fake.SetDBSnapshotCreated(created, createdAt)
		run.fake.SetDBSnapshotPublic(created)
		var existing listedIssue
		newIssues := map[string]listedIssue{}
		reached := sampleUntil(t, reliabilityGuard+time.Minute, func() bool {
			if existing.ID == "" {
				existing = issueOf(account, cappedSnapshot)
			}
			for _, one := range newIn {
				if newIssues[one].ID == "" {
					newIssues[one] = issueOf(one, created)
				}
			}
			for _, one := range newIn {
				if newIssues[one].ID == "" {
					return false
				}
			}
			// The existing item goes out in a summary: the first-read one,
			// or a follow-up from a later episode, which is sent at its
			// 15-minute settle (past this time box) and stored until then.
			return existing.ID != "" && (mentions(sortMessages(s.lark.messages()[baseMessages:]).summaries, titleOf(cappedSnapshot)) > 0 ||
				s.db.count(`SELECT count(*) FROM aws_issue_episodes WHERE account_id = $1 AND kind = 'later'`, account) > 0)
		})
		if reached {
			from := s.gate.evaluations(server.name, connected)
			waitFor(t, name+": two more evaluations after both snapshots opened", reliabilityGuard, func() bool {
				for _, one := range connected {
					if s.gate.count(server.name, one) < from[one]+2 {
						return false
					}
				}
				return true
			})
		}
		since := sortMessages(s.lark.messages()[baseMessages:])
		partial := 0
		for _, summary := range since.summaries {
			if strings.Contains(summary, " of ") && strings.Contains(summary, "read so far") {
				partial++
			}
		}
		newOpened := map[string][]string{}
		for one, item := range newIssues {
			newOpened[one] = openedOf(item.ID)
		}
		episodes := s.db.texts(`SELECT kind || ' ' || to_char(started_at, 'HH24:MI:SS') || ' sent ' || coalesce(to_char(summary_sent_at, 'HH24:MI:SS'), '-')
			FROM aws_issue_episodes WHERE account_id = $1 ORDER BY started_at`, account)
		result := map[string]any{"account": account, "connected_at": connectedAt, "summary_at": summaryAt, "shares_at_summary": sharesAtSummary,
			"restarted_at": restartedAt, "shares_at_restart": sharesAtRestart, "created_at": createdAt, "reached": reached, "shares_now": shares(account),
			"existing": existing, "existing_opened": openedOf(existing.ID), "existing_alerts": mentions(since.alerts, titleOf(cappedSnapshot)),
			"existing_summaries": mentions(since.summaries, titleOf(cappedSnapshot)), "existing_in_followup": len(since.summaries) > 1 && mentions(since.summaries[1:], titleOf(cappedSnapshot)) > 0,
			"new": newIssues, "new_opened": newOpened,
			"new_alerts": mentions(since.alerts, titleOf(created)), "partial_summaries": partial, "summaries": since.summaries, "alerts": since.alerts,
			"notices": since.notices, "pages": s.pages.count() - basePages, "episodes": episodes,
			"not_assessed": notAssessedFor(api().issues(t), []string{"public-db-snapshot"})}
		phases[name] = result
		s.out.put("capped", phases)
		if !reached {
			run.fail("%s: within the guard the existing snapshot's issue %q went out in a summary %v and the new snapshot opened in %v; want both",
				name, existing.ID, mentions(since.summaries, titleOf(cappedSnapshot)) > 0, newIssues)
			return
		}
		if n := mentions(since.alerts, titleOf(cappedSnapshot)); n > 0 || len(openedOf(existing.ID)) != 1 || !strings.Contains(openedOf(existing.ID)[0], "existed when first read") {
			run.fail("%s: the snapshot public since before connect, past the first run (%d of %d shares read at the summary), opened %v and was named by %d alerts; want existed when first read and no alert",
				name, sharesAtSummary, cappedSnapshots, openedOf(existing.ID), n)
		}
		if partial == 0 && sharesAtSummary < cappedSnapshots {
			run.fail("%s: no summary says the snapshot read is partial (N of M read so far), with %d of %d shares read at the summary", name, sharesAtSummary, cappedSnapshots)
		}
		if created > cappedSnapshots {
			// The snapshot created in the first phase existed before this
			// account connected.
			if n := mentions(since.alerts, titleOf(cappedSnapshots)); n > 0 {
				run.fail("%s: the snapshot created before this account connected was named by %d alerts; want none", name, n)
			}
		}
		if n := mentions(since.alerts, titleOf(created)); n != len(newIn) {
			run.fail("%s: the snapshot created after connect was named by %d alerts; want %d (one per account it is new in)", name, n, len(newIn))
		}
		for one, opened := range newOpened {
			if len(opened) != 1 || strings.Contains(opened[0], "first read") {
				run.fail("%s: the snapshot created after connect opened in %s as %v; want one opening that is not a first read", name, one, opened)
			}
		}
		if pages := s.pages.count() - basePages; pages != len(newIn) {
			run.fail("%s: %d pages; want %d, only for the snapshot created after connect", name, pages, len(newIn))
		}
	}
	if !joining {
		phase("one account, restart mid-pass", data, cappedSnapshots, true, []string{data})
	} else {
		// The data account reads first and sends its summary.
		base := len(s.lark.messages())
		connected = append(connected, data)
		api().connectIn(t, data, estateNames[data], fakeaws.EstateHomeRegion)
		waitFor(t, "the data account's first-read summary", reliabilityGuard, func() bool {
			return len(sortMessages(s.lark.messages()[base:]).summaries) > 0
		})
		// The workloads account: its 350th existed; the 400th, created
		// after it joined, is new in both accounts.
		phase("second account joins", workloads, cappedSnapshots, false, []string{data, workloads})
	}
	s.out.put("capped", phases)
	s.out.put("failures", run.failures)
}

// burstEvents are n failed write calls by principal in the workloads
// account's global stream, spread evenly from from to to, round-robin over
// names.
func burstEvents(principal, code string, n int, names []string, from, to time.Time) []fakeaws.Event {
	events := make([]fakeaws.Event, 0, n)
	step := to.Sub(from) / time.Duration(max(n, 1))
	for index := range n {
		events = append(events, fakeaws.Event{Account: fakeaws.EstateWorkloads, Region: fakeaws.EstateGlobalRegion, Name: names[index%len(names)],
			Source: "iam.amazonaws.com", At: from.Add(time.Duration(index) * step), Principal: principal, UserAgent: "aws-cli/2.15.0", ErrorCode: code})
	}
	return events
}

// probingIssue finds the probing issue of the workloads account whose
// title or owner holds needle.
func probingIssue(t *testing.T, api session, needle string) listedIssue {
	for _, item := range api.issues(t).Items {
		if item.Rule == probingRule && item.Account == fakeaws.EstateWorkloads && (strings.Contains(item.Title, needle) || strings.Contains(item.Owner, needle)) {
			return item
		}
	}
	return listedIssue{}
}

// waitAccountEvaluations waits for n more evaluations of the accounts on
// the server.
func waitAccountEvaluations(t *testing.T, s *reliabilitySetup, server string, accounts []string, n int, what string) {
	from := s.gate.evaluations(server, accounts)
	waitFor(t, what, reliabilityGuard, func() bool {
		for _, account := range accounts {
			if s.gate.count(server, account) < from[account]+n {
				return false
			}
		}
		return true
	})
}

// TestAWSProbingFloodCountsEveryDeniedCall connects the workloads account
// alone, with an explicit change page budget (collect.changes.page_budget
// 1000) so the first read reads the whole day. In the last whole UTC hour:
// an outside role made 24,000 denied writes across six APIs and another
// outside role 60, a workload role 1,000 writes that failed for other
// reasons, and three email-named IAM users 1,000, 5 and 3 denied writes;
// three hours earlier a third outside role made 25. The feed keeps 20 rows
// per caller, API, error and hour and sums the rest per caller: every
// burst of 20 or more opens with its real count, not the rows kept and not
// "at least"; the small role is not hidden behind the flood; each
// email-named user is counted on its own, so only the 1,000 opens; the
// noise opens nothing and does not crowd out the older 25. All of it is
// the first read: one summary, no alert.
func TestAWSProbingFloodCountsEveryDeniedCall(t *testing.T) {
	run := newFindingsRun(t, "probing-flood", map[string]string{"changes": "6m"}, "server")
	s := run.s
	s.env = []string{"VERSUS_CONNECTORS_AWS_COLLECT_CHANGES_PAGE_BUDGET=1000"}
	server := run.replicas[0]
	workloads := fakeaws.EstateWorkloads
	now := time.Now().UTC().Truncate(time.Second)
	hour := now.Truncate(time.Hour).Add(-time.Hour)
	from, to := hour.Add(time.Minute), hour.Add(59*time.Minute)
	outside := func(name string) string { return estateRoleARN(fakeaws.EstateOutside, name) }
	email := func(name string) string { return "arn:aws:iam::" + workloads + ":user/" + name + "@example.com" }
	six := []string{"CreateUser", "AttachUserPolicy", "PutBucketPolicy", "RunInstances", "CreateAccessKey", "PutRolePolicy"}
	type burst struct {
		principal, code string
		calls           int
		names           []string
		from, to        time.Time
	}
	bursts := []burst{
		{outside("flood"), "AccessDenied", 24000, six, from, to},
		{outside("small"), "AccessDenied", 60, six, from.Add(time.Minute), to.Add(-time.Minute)},
		// The noise is kept to 1,000: a first read of about 26,000 events
		// fits the change unit's five-minute run at two pages a second.
		{estateRoleARN(workloads, "noisy-worker"), "ValidationException", 1000, []string{"PutParameter", "TagResource", "UpdateFunctionConfiguration", "PutMetricData"}, from, to},
		{email("loud.user"), "AccessDenied", 1000, six[:5], from, to},
		{email("quiet.one"), "AccessDenied", 5, six[:5], from, to},
		{email("quiet.two"), "AccessDenied", 3, six[:3], from, to},
		{outside("quiet"), "AccessDenied", 25, six[:5], hour.Add(-2 * time.Hour), hour.Add(-2*time.Hour + 10*time.Minute)},
	}
	for _, b := range bursts {
		for _, event := range burstEvents(b.principal, b.code, b.calls, b.names, b.from, b.to) {
			run.fake.AddEvent(event)
		}
	}
	run.start(server)
	api := run.apis[server.name]
	api.putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	api.connectIn(t, workloads, estateNames[workloads], fakeaws.EstateHomeRegion)
	want := map[string]string{
		"flood made":     "24,000 denied write calls within an hour across 6 APIs",
		"small made":     "60 denied write calls within an hour across 6 APIs",
		"quiet made":     "25 denied write calls within an hour across 5 APIs",
		"principal-key/": "1,000 denied write calls within an hour across 5 APIs",
	}
	found, details := map[string]listedIssue{}, map[string]string{}
	reached := sampleUntil(t, reliabilityGuard+3*time.Minute, func() bool {
		all := true
		for needle := range want {
			found[needle] = probingIssue(t, api, needle)
			if found[needle].ID != "" {
				details[needle] = api.detail(t, found[needle].ID)
			}
			all = all && found[needle].ID != ""
		}
		return all && len(sortMessages(s.lark.messages()).summaries) > 0 && strings.Contains(details["flood made"], want["flood made"])
	})
	waitAccountEvaluations(t, s, server.name, []string{workloads}, 1, "one more evaluation of the workloads account")
	var probing []string
	for _, item := range api.issues(t).Items {
		if item.Rule == probingRule && item.Account == workloads {
			probing = append(probing, item.Owner+" | "+item.Title+" | "+item.Severity)
		}
	}
	evidence := map[string][]string{}
	for needle, text := range details {
		evidence[needle] = regexp.MustCompile(`(At least )?[0-9,]+ denied write calls[^"\\]*`).FindAllString(text, -1)
	}
	sorted := sortMessages(s.lark.messages())
	s.out.put("flood", map[string]any{"reached": reached, "hour": hour, "found": found, "evidence": evidence, "probing_issues": probing,
		"summaries": len(sorted.summaries), "alerts": sorted.alerts, "pages": s.pages.count(),
		"rows_by_actor":   s.db.texts(`SELECT actor || ' ' || error_code || ' ' || count(*) FROM aws_changes WHERE account = $1 AND error_code <> '' GROUP BY actor, error_code ORDER BY 1`, workloads),
		"counts_by_actor": s.db.texts(`SELECT actor || ' ' || error_code || ' ' || sum(events) FROM aws_change_counts WHERE account = $1 GROUP BY actor, error_code ORDER BY 1`, workloads),
		"gaps":            s.db.texts(`SELECT region || ' ' || gap_from::text || ' ' || gap_to::text || ' ' || reason || ' ' || detail FROM aws_change_gaps WHERE account = $1 ORDER BY gap_from`, workloads),
		"coverage":        s.db.texts(`SELECT region || ' ' || covered_from::text || ' ' || covered_until::text FROM aws_change_coverage WHERE account = $1 ORDER BY covered_from`, workloads),
		"units":           s.db.texts(`SELECT region || ' ' || state || ' ' || error_code FROM aws_sync_units WHERE account = $1 AND service = 'cloudtrail'`, workloads)})
	for needle, text := range want {
		if found[needle].ID == "" || !strings.Contains(details[needle], text) || strings.Contains(details[needle], "At least") {
			t.Errorf("%s: %+v reads %v; want %q, not a lower bound", needle, found[needle], evidence[needle], text)
		}
	}
	if len(probing) != len(want) {
		t.Errorf("probing issues %v; want exactly the flood, the small role, the older 25 and the loud email-named user (the quiet ones and the noise open nothing)", probing)
	}
	if len(sorted.summaries) != 1 || len(sorted.alerts) != 0 || s.pages.count() != 0 {
		t.Errorf("first read: %d summaries, %d alerts, %d pages; want 1, 0, 0", len(sorted.summaries), len(sorted.alerts), s.pages.count())
	}
}

// TestAWSProbingResolvesOnACompleteRead connects the workloads account
// alone, with the change feed polled every minute, after an outside role
// made 25 denied writes across six APIs ending 23 hours 53 minutes ago and
// a person created an access key for svc-legacy-sync an hour ago: probing
// and persistence open on the first read. The persistence issue is
// rejected; the same person then gives svc-legacy-sync administrator
// rights: it reopens, with one alert. The probing burst leaves the last
// day seven minutes after connect; while the global stream's change read
// is refused, the issue stays open over two more evaluations past that;
// once it reads again in full, it resolves, once.
func TestAWSProbingResolvesOnACompleteRead(t *testing.T) {
	run := newFindingsRun(t, "probing-resolve", map[string]string{"changes": "1m"}, "server")
	s := run.s
	server := run.replicas[0]
	workloads := fakeaws.EstateWorkloads
	now := time.Now().UTC().Truncate(time.Second)
	end := now.Add(-(24*time.Hour - 7*time.Minute))
	for _, event := range burstEvents(estateRoleARN(fakeaws.EstateOutside, "aged"), "AccessDenied", 25,
		[]string{"CreateUser", "AttachUserPolicy", "PutBucketPolicy", "RunInstances", "CreateAccessKey", "PutRolePolicy"}, end.Add(-3*time.Minute), end) {
		run.fake.AddEvent(event)
	}
	grant := func(name string, at time.Time, parameters map[string]any) fakeaws.Event {
		return fakeaws.Event{Account: workloads, Region: fakeaws.EstateGlobalRegion, Name: name, Source: "iam.amazonaws.com", At: at,
			Principal: estateRoleARN(workloads, estatePersonRole), RequestParameters: parameters}
	}
	run.fake.AddEvent(grant("CreateAccessKey", now.Add(-time.Hour), map[string]any{"userName": "svc-legacy-sync"}))
	run.start(server)
	api := run.apis[server.name]
	api.putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	api.connectIn(t, workloads, estateNames[workloads], fakeaws.EstateHomeRegion)
	var aged, persisted listedIssue
	waitFor(t, "the aged burst's probing and the access key's persistence issues on the first read", reliabilityGuard, func() bool {
		aged = probingIssue(t, api, "aged made")
		for _, item := range api.issues(t).Items {
			if item.Rule == persistenceRule && item.Account == workloads && strings.HasPrefix(item.Title, "svc-legacy-sync ") {
				persisted = item
			}
		}
		return aged.ID != "" && persisted.ID != "" && len(sortMessages(s.lark.messages()).summaries) > 0
	})
	// Rejected, then a new grant to the same user: administrator rights.
	reject := api.do(http.MethodPost, "/api/admin/aws/issues/"+persisted.ID+"/reject", `{"reason":"The key was made for a migration"}`)
	if reject.status != http.StatusOK {
		t.Fatalf("reject = %d %.300s", reject.status, reject.body)
	}
	baseMessages := len(s.lark.messages())
	rejectedAt := time.Now().UTC()
	run.fake.AddEvent(grant("AttachUserPolicy", time.Now().UTC().Add(time.Second).Truncate(time.Second),
		map[string]any{"userName": "svc-legacy-sync", "policyArn": "arn:aws:iam::aws:policy/AdministratorAccess"}))
	// A rejected issue whose material changes comes back as regressed.
	reopened := sampleUntil(t, reliabilityGuard, func() bool {
		state := s.db.issueStates([]string{persisted.ID})[persisted.ID]
		return strings.HasPrefix(state, "open ") || strings.HasPrefix(state, "regressed ")
	})
	reopenEvents := s.db.eventsOf([]string{persisted.ID}, rejectedAt)
	reopenAlerts := mentions(sortMessages(s.lark.messages()[baseMessages:]).alerts, "svc-legacy-sync was given administrator rights")
	if !reopened || reopenAlerts != 1 {
		t.Errorf("the rejected persistence issue after a new administrator grant: reopened %v, %d alerts, events %v; want reopened with one alert",
			reopened, reopenAlerts, reopenEvents)
	}
	// The global stream's change read refused before the burst ages out.
	run.front.mu.Lock()
	run.front.deniedFeed = map[string]bool{fakeaws.EstateGlobalRegion: true}
	run.front.mu.Unlock()
	deniedAt := time.Now().UTC()
	agedOut := end.Add(probeKeepForTest)
	waitFor(t, "the burst to leave the last day", reliabilityGuard+5*time.Minute, func() bool { return time.Now().UTC().After(agedOut) })
	waitAccountEvaluations(t, s, server.name, []string{workloads}, 2, "two evaluations past the age-out with the global feed refused")
	heldState := s.db.issueStates([]string{aged.ID})[aged.ID]
	heldEvents := s.db.eventsOf([]string{aged.ID}, deniedAt)
	// The read again in full.
	run.front.mu.Lock()
	run.front.deniedFeed = nil
	run.front.mu.Unlock()
	grantedAt := time.Now().UTC()
	resolved := sampleUntil(t, reliabilityGuard, func() bool {
		return strings.HasPrefix(s.db.issueStates([]string{aged.ID})[aged.ID], "resolved ")
	})
	waitAccountEvaluations(t, s, server.name, []string{workloads}, 1, "one more evaluation after the resolve")
	resolveEvents := s.db.texts(`SELECT kind || ' ' || detail FROM aws_issue_events WHERE issue_id = $1 AND kind IN ('resolved', 'reopened', 'regressed')`, aged.ID)
	s.out.put("resolve", map[string]any{"issue": aged, "persistence": persisted, "reopened": reopened, "reopen_events": reopenEvents,
		"reopen_alerts": reopenAlerts, "burst_end": end, "aged_out": agedOut, "denied_at": deniedAt, "held_state": heldState,
		"held_events": heldEvents, "granted_at": grantedAt, "resolved": resolved, "resolved_after": time.Since(grantedAt).Round(time.Second).String(),
		"resolve_events": resolveEvents, "units": s.db.texts(`SELECT region || ' ' || state || ' ' || error_code FROM aws_sync_units WHERE account = $1 AND service = 'cloudtrail'`, workloads)})
	if !strings.HasPrefix(heldState, "open ") {
		t.Errorf("with the global feed refused, the probing issue past its day is %q; want open (held)", heldState)
	}
	for _, event := range heldEvents {
		if strings.HasPrefix(event, aged.ID+" resolved") || strings.HasPrefix(event, aged.ID+" regressed") {
			t.Errorf("the probing issue moved while the feed was refused: %s", event)
		}
	}
	if !resolved || len(resolveEvents) != 1 || !strings.HasPrefix(resolveEvents[0], "resolved") {
		t.Errorf("after the feed read again in full: resolved %v, events %v; want one resolve", resolved, resolveEvents)
	}
}

// probeKeepForTest is how long a probing burst stays an issue after its
// last call (rules.probeKeep), plus a minute for the evaluation's as-of.
const probeKeepForTest = 24*time.Hour + time.Minute

// TestAWSPrincipalKeyAcrossLicence connects the workloads account on the
// OSS binary after an email-named IAM user made 25 denied writes: its
// probing issue is owned by the principal's keyed hash. The licensed
// Enterprise binary then takes over the same database: the issue
// continues under the same ID and owner (no opening, resolve or reopen,
// no message, no page), and the deployment holds exactly one principal
// key, written under default.
func TestAWSPrincipalKeyAcrossLicence(t *testing.T) {
	ossBin := os.Getenv("AWS_FINDINGS_OSS_BIN")
	run := newFindingsRun(t, "principal-key-licence", map[string]string{"changes": "1m"}, "server")
	s := run.s
	if s.licence == "" || ossBin == "" {
		t.Skip("needs the licensed Enterprise binary (AWS_RELIABILITY_LICENSE_KEY) and the OSS one (AWS_FINDINGS_OSS_BIN)")
	}
	licensedBin, licence, org := s.bin, s.licence, s.org
	s.bin, s.licence, s.org = ossBin, "", "default"
	server := run.replicas[0]
	workloads := fakeaws.EstateWorkloads
	now := time.Now().UTC().Truncate(time.Second)
	person := "arn:aws:iam::" + workloads + ":user/alice.smith@example.com"
	for _, event := range burstEvents(person, "AccessDenied", 25, []string{"CreateUser", "AttachUserPolicy", "PutBucketPolicy", "RunInstances", "CreateAccessKey"},
		now.Add(-40*time.Minute), now.Add(-20*time.Minute)) {
		run.fake.AddEvent(event)
	}
	run.start(server)
	api := run.apis[server.name]
	api.putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	api.connectIn(t, workloads, estateNames[workloads], fakeaws.EstateHomeRegion)
	var hashed listedIssue
	waitFor(t, "the email-named user's probing issue on OSS", reliabilityGuard, func() bool {
		hashed = probingIssue(t, api, "principal-key/")
		return hashed.ID != "" && len(sortMessages(s.lark.messages()).summaries) > 0
	})
	waitAccountEvaluations(t, s, server.name, []string{workloads}, 1, "one more OSS evaluation")
	ossKeys := s.db.texts(`SELECT name || ' ' || length(data)::text FROM vs_blobs WHERE name LIKE '%aws-principal-key%' ORDER BY 1`)
	baseMessages, basePages := len(s.lark.messages()), s.pages.count()
	server.stop()
	s.bin, s.licence, s.org = licensedBin, licence, org
	switchedAt := time.Now().UTC()
	run.start(server)
	api = run.apis[server.name]
	waitAccountEvaluations(t, s, server.name, []string{workloads}, 2, "two evaluations by the licensed server")
	after := probingIssue(t, api, "principal-key/")
	moved := s.db.texts(`SELECT kind || ' ' || detail FROM aws_issue_events WHERE issue_id = $1 AND at >= $2 AND kind IN ('opened', 'reopened', 'resolved', 'regressed')`,
		hashed.ID, switchedAt)
	keys := s.db.texts(`SELECT name || ' ' || length(data)::text FROM vs_blobs WHERE name LIKE '%aws-principal-key%' ORDER BY 1`)
	rows := s.db.texts(`SELECT org_id || ' ' || state FROM aws_issues WHERE id = $1 ORDER BY 1`, hashed.ID)
	since := sortMessages(s.lark.messages()[baseMessages:])
	s.out.put("principal_key", map[string]any{"oss_issue": hashed, "licensed_issue": after, "moved": moved, "oss_keys": ossKeys, "keys": keys,
		"issue_rows": rows, "messages_since": s.lark.messages()[baseMessages:], "pages_since": s.pages.count() - basePages, "org": org})
	if hashed.ID == "" || after.ID != hashed.ID || after.Owner != hashed.Owner {
		t.Errorf("the email-named user's issue on OSS %+v is %+v under the licence; want the same ID and owner", hashed, after)
	}
	if len(moved) > 0 {
		t.Errorf("the licence moved the issue: %v", moved)
	}
	if n := mentions(since.alerts, hashed.Title); n > 0 || len(since.summaries) > 0 || s.pages.count()-basePages > 0 {
		t.Errorf("after the licence: %d alerts naming the issue, %d summaries, %d pages; want none", n, len(since.summaries), s.pages.count()-basePages)
	}
	if len(keys) != 1 || keys[0] != "secret/aws-principal-key 32" {
		t.Errorf("principal key rows after the licence: %v (on OSS: %v); want exactly one, secret/aws-principal-key under default", keys, ossKeys)
	}
}

// TestAWSProbingWindows connects the workloads account alone after three
// callers' denied writes, all inside the first read's day: one role made 30
// calls across six APIs an hour ago and 40 calls to one API four hours
// before that (one finding, 30); another role made 15 calls to three APIs
// from the CLI six hours ago and 15 calls to three other APIs from an SDK
// two hours ago (two windows of three APIs, no finding); a third role made
// 30 calls across six APIs an hour ago and 100 calls across six APIs 24.5
// hours ago, which the first read's day does not reach (a finding of 30).
func TestAWSProbingWindows(t *testing.T) {
	run := newFindingsRun(t, "probing-windows", map[string]string{"changes": "1m"}, "server")
	s := run.s
	server := run.replicas[0]
	workloads := fakeaws.EstateWorkloads
	now := time.Now().UTC().Truncate(time.Second)
	outside := func(name string) string { return estateRoleARN(fakeaws.EstateOutside, name) }
	six := []string{"CreateUser", "AttachUserPolicy", "PutBucketPolicy", "RunInstances", "CreateAccessKey", "PutRolePolicy"}
	var events []fakeaws.Event
	events = append(events, burstEvents(outside("one-window"), "AccessDenied", 30, six, now.Add(-70*time.Minute), now.Add(-50*time.Minute))...)
	events = append(events, burstEvents(outside("one-window"), "AccessDenied", 40, six[:1], now.Add(-310*time.Minute), now.Add(-290*time.Minute))...)
	for _, event := range burstEvents(outside("two-sessions"), "AccessDenied", 15, six[:3], now.Add(-6*time.Hour), now.Add(-6*time.Hour+10*time.Minute)) {
		event.UserAgent = "aws-cli/2.15.0"
		events = append(events, event)
	}
	for _, event := range burstEvents(outside("two-sessions"), "AccessDenied", 15, six[3:], now.Add(-2*time.Hour), now.Add(-2*time.Hour+10*time.Minute)) {
		event.UserAgent = "aws-sdk-go-v2/1.30.0"
		events = append(events, event)
	}
	events = append(events, burstEvents(outside("late-and-old"), "AccessDenied", 100, six, now.Add(-(24*time.Hour+40*time.Minute)), now.Add(-(24*time.Hour+20*time.Minute)))...)
	events = append(events, burstEvents(outside("late-and-old"), "AccessDenied", 30, six, now.Add(-70*time.Minute), now.Add(-50*time.Minute))...)
	for _, event := range events {
		run.fake.AddEvent(event)
	}
	run.start(server)
	api := run.apis[server.name]
	api.putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	api.connectIn(t, workloads, estateNames[workloads], fakeaws.EstateHomeRegion)
	want := map[string]string{
		"one-window made":   "30 denied write calls within an hour across 6 APIs",
		"late-and-old made": "30 denied write calls within an hour across 6 APIs",
	}
	found, details := map[string]listedIssue{}, map[string]string{}
	reached := sampleUntil(t, reliabilityGuard, func() bool {
		all := true
		for needle := range want {
			found[needle] = probingIssue(t, api, needle)
			if found[needle].ID != "" {
				details[needle] = api.detail(t, found[needle].ID)
			}
			all = all && found[needle].ID != ""
		}
		return all && len(sortMessages(s.lark.messages()).summaries) > 0
	})
	waitAccountEvaluations(t, s, server.name, []string{workloads}, 2, "two more evaluations of the workloads account")
	var probing []string
	for _, item := range api.issues(t).Items {
		if item.Rule == probingRule && item.Account == workloads {
			probing = append(probing, item.Owner+" | "+item.Title)
		}
	}
	evidence := map[string][]string{}
	for needle, text := range details {
		evidence[needle] = regexp.MustCompile(`(At least )?[0-9,]+ denied write calls[^"\\]*`).FindAllString(text, -1)
	}
	s.out.put("windows", map[string]any{"reached": reached, "found": found, "evidence": evidence, "probing_issues": probing,
		"counts_by_actor": s.db.texts(`SELECT actor || ' ' || error_code || ' ' || sum(events) FROM aws_change_counts WHERE account = $1 GROUP BY actor, error_code ORDER BY 1`, workloads),
		"rows_by_actor":   s.db.texts(`SELECT actor || ' ' || count(*) || ' ' || min(event_time)::text || ' ' || max(event_time)::text FROM aws_changes WHERE account = $1 AND error_code <> '' GROUP BY actor ORDER BY 1`, workloads),
		"gaps":            s.db.texts(`SELECT region || ' ' || gap_from::text || ' ' || gap_to::text || ' ' || reason FROM aws_change_gaps WHERE account = $1`, workloads)})
	for needle, text := range want {
		if found[needle].ID == "" || !strings.Contains(details[needle], text) || strings.Contains(details[needle], "At least") {
			t.Errorf("%s: %+v reads %v; want %q", needle, found[needle], evidence[needle], text)
		}
	}
	if len(probing) != len(want) {
		t.Errorf("probing issues %v; want exactly one-window and late-and-old (two-sessions opens nothing)", probing)
	}
}

// TestAWSCoverageOffInRegions connects the data account in its home Region
// and one empty Region on one OSS server. Once the first read is in,
// GET /api/admin/aws/coverage lists the services off in AWS with the
// Regions they are off in and on in, and how many Regions were read
// (Access Analyzer and GuardDuty are on at home, off in the empty Region),
// and answers slowed_reads (the quiet Regions read on the slow cadence).
func TestAWSCoverageOffInRegions(t *testing.T) {
	run := newFindingsRun(t, "coverage-api", map[string]string{"changes": "1m"}, "server")
	s := run.s
	server := run.replicas[0]
	data := fakeaws.EstateData
	run.front.set(run.front.world, data, true)
	run.start(server)
	api := run.apis[server.name]
	api.putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	const empty = "eu-west-1"
	api.connectIn(t, data, estateNames[data], fakeaws.EstateHomeRegion, empty)
	waitFor(t, "the data account's first-read summary", reliabilityGuard, func() bool {
		return len(sortMessages(s.lark.messages()).summaries) > 0
	})
	waitAccountEvaluations(t, s, server.name, []string{data}, 1, "one more evaluation of the data account")
	var doc struct {
		OffInAWS []struct {
			Source   string   `json:"source"`
			Accounts []string `json:"accounts"`
			OffIn    []string `json:"off_in"`
			OnIn     []string `json:"on_in"`
			Regions  int      `json:"regions"`
		} `json:"off_in_aws"`
		SlowedReads *json.RawMessage `json:"slowed_reads"`
	}
	answer := api.do(http.MethodGet, "/api/admin/aws/coverage", "")
	if answer.status != http.StatusOK {
		t.Fatalf("coverage = %d %.300s", answer.status, answer.body)
	}
	if err := json.Unmarshal(answer.body, &doc); err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(answer.body, &raw)
	split := 0
	for _, row := range doc.OffInAWS {
		if slices.Contains(row.Accounts, data) && len(row.OffIn) > 0 && len(row.OnIn) > 0 && row.Regions == 2 &&
			slices.Contains(row.OffIn, empty) && slices.Contains(row.OnIn, fakeaws.EstateHomeRegion) {
			split++
		}
	}
	s.out.put("coverage_api", map[string]any{"off_in_aws": raw["off_in_aws"], "slowed_reads": raw["slowed_reads"], "summary": raw["summary"]})
	if split == 0 {
		t.Errorf("no off-in-AWS row of the data account names the empty Region in off_in, the home Region in on_in and 2 regions: %s", raw["off_in_aws"])
	}
	if doc.SlowedReads == nil {
		t.Errorf("the coverage answer has no slowed_reads: %.600s", answer.body)
	}
}

// unsentInitialEpisodes counts the initial first-read episodes not yet
// sent. A later episode (an issue confirmed after the first read, or a
// capped read's item) waits for its follow-up summary's settle and is not
// counted.
func (d *database) unsentInitialEpisodes() int {
	return d.count(`SELECT count(*) FROM (SELECT account_id, started_at FROM aws_issue_episodes WHERE kind = 'initial'
		GROUP BY account_id, started_at HAVING count(summary_sent_at) = 0) open`)
}

// confirmedAfterSummary lists the issues whose opening came after the
// first summary was seen, with what opened them, and whether any alert was
// recorded for them other than a summary.
func (d *database) confirmedAfterSummary(since time.Time) []string {
	return d.texts(`SELECT i.account_id || ' ' || i.rule || ' ' || i.severity || ' ' || e.detail || ' alerted=' ||
		(SELECT count(*) FROM aws_issue_events a WHERE a.issue_id = i.id AND a.kind = 'alerted' AND a.detail NOT LIKE '%summary%')
		FROM aws_issue_events e JOIN aws_issues i ON i.id = e.issue_id AND i.org_id = e.org_id
		WHERE e.kind = 'opened' AND e.at >= $1 ORDER BY 1`, since)
}
