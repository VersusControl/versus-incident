package awsreplicas

// The reliability tests run the AWS reliability rules end to end: a real
// server binary (a harness_awsendpoint build, so every AWS call goes to the
// in-code fake AWS of the test) on one Postgres database, accounts connected
// through the Settings wizard, the collectors, the issue evaluator, its alert
// pump, the Issues list, the Settings cost card API and the server log.
//
// The fake answers through a front in this process that keeps a count of
// every operation, refuses the IAM actions a test names as AWS refuses a
// role whose policy lacks them, and can add database events and a user's
// cluster reboot to what the fake serves.
//
// The binary carries the test rules of tests/awsreplicas/issuerule (a build
// overlay): on the estate they find nothing, and they report every
// evaluation to a gate here, which is how a test knows an evaluation ran.
//
// They skip unless these are set:
//
//	TEST_POSTGRES_DSN, AWS_REPLICAS_DIR
//	AWS_RELIABILITY_BIN        the server binary (OSS or Enterprise build)
//	AWS_ISSUES_REDIS_ADDR      the harness Redis the on-call path pages through
//	AWS_ISSUES_REDIS_PASSWORD
//	AWS_RELIABILITY_LABEL      names the run's folder (oss, enterprise, ...)
//	AWS_RELIABILITY_LICENSE_KEY and AWS_RELIABILITY_LICENSE_ORG
//	                           a test licence the binary accepts, and the
//	                           organization it names (licensed runs only)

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
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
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

const (
	// reliabilityGuard bounds one wait for collection or an evaluation.
	// The evaluator runs at most once a minute after a collector write,
	// so this is a hang guard, not a pass condition.
	reliabilityGuard = 5 * time.Minute
	// confirmGuard bounds the wait for every estate issue, transient ones
	// included: they confirm on a second health read at least five
	// minutes after the first (the hot health cadence is two minutes).
	confirmGuard = 10 * time.Minute
)

// reliabilityRules are the S1 rule IDs.
var reliabilityRules = []string{
	"target-group-unhealthy", "ecs-service-below-desired", "rds-database-event", "eks-insight-error",
	"lambda-runtime-end-of-support", "engine-version-end-of-support", "certificate-expiring", "quota-near-limit", "stack-failed",
}

// checkServices are the collector units of the reliability and exposure
// reads, as the sync table and the call ledger name them, by the cost
// card's line (collect.NamedReads).
var checkServices = map[string]string{
	"certificates": "acm", "eks_insights": "eks-insights", "service_quotas": "service-quotas",
	"support_dates": "support-dates", "rds_events": "rds-events",
	"network_acls": "network-acls", "listeners": "elb-listeners", "function_urls": "lambda-urls",
	"api_auth": "api-gateway-auth", "public_images": "public-images", "rds_snapshots": "rds-snapshots",
	"role_use": "role-use", "detached_volumes": "ebs-volumes",
	"guardduty": "guardduty", "inspector": "inspector", "access_analyzer": "access-analyzer",
}

// checkUnits lists the collector units of checkServices.
func checkUnits() []string {
	var out []string
	for _, unit := range checkServices {
		out = append(out, unit)
	}
	sort.Strings(out)
	return out
}

// estateNames are the display names the wizard gives the estate accounts.
var estateNames = map[string]string{
	fakeaws.EstateHub: "network", fakeaws.EstateWorkloads: "prod", fakeaws.EstateShared: "platform", fakeaws.EstateData: "data",
}

// ---- the expected estate issues (pkg/aws/rules/estate_test.go) ----

type wantIssue struct {
	account, rule, severity string
	title                   *regexp.Regexp
	transient               bool
}

func (w wantIssue) String() string {
	return w.account + " " + w.rule + " " + w.severity + " " + w.title.String()
}

func (w wantIssue) tier() string {
	if w.severity == "critical" || w.severity == "high" {
		return "act_now"
	}
	return "worth_a_look"
}

var anyDate = `\d{4}-\d{2}-\d{2}`

// estateWant are the 13 reliability issues of the fake estate. Dates the
// fake states relative to its clock are matched as any date.
var estateWant = []wantIssue{
	{fakeaws.EstateHub, "quota-near-limit", "medium", regexp.MustCompile(`^VPCs per Region in eu-south-2 is at 85% of its limit$`), false},
	{fakeaws.EstateWorkloads, "certificate-expiring", "medium", regexp.MustCompile(`^Certificate partner-api\.shop\.example\.com expires on ` + anyDate + `$`), false},
	{fakeaws.EstateData, "ecs-service-below-desired", "medium", regexp.MustCompile(`^Service ingest-worker runs fewer tasks than desired$`), true},
	{fakeaws.EstateWorkloads, "eks-insight-error", "medium", regexp.MustCompile(`^Cluster estate-wkl: Deprecated APIs removed in Kubernetes v1\.32$`), false},
	{fakeaws.EstateWorkloads, "lambda-runtime-end-of-support", "high", regexp.MustCompile(`^Function orders-export runtime python3\.8 is past end of support \(2024-10-14\)$`), false},
	{fakeaws.EstateWorkloads, "lambda-runtime-end-of-support", "high", regexp.MustCompile(`^Function payments-webhook runtime nodejs16\.x is past end of support \(2024-06-12\)$`), false},
	{fakeaws.EstateWorkloads, "lambda-runtime-end-of-support", "high", regexp.MustCompile(`^Function status-page runtime nodejs20\.x is past end of support \(2026-04-30\)$`), false},
	{fakeaws.EstateWorkloads, "stack-failed", "medium", regexp.MustCompile(`^Stack payments-infra is in UPDATE_ROLLBACK_FAILED$`), false},
	{fakeaws.EstateWorkloads, "target-group-unhealthy", "medium", regexp.MustCompile(`^Target group k8s-payments-paymentsapi-0b0b0b0b0b has unhealthy targets$`), true},
	{fakeaws.EstateShared, "engine-version-end-of-support", "medium", regexp.MustCompile(`^Database ci-db on postgres 13\.15 reaches end of support on ` + anyDate + `$`), false},
	{fakeaws.EstateData, "rds-database-event", "high", regexp.MustCompile(`^Database analytics-db failed over with no planned cause and restarted with no planned cause$`), false},
	{fakeaws.EstateData, "stack-failed", "low", regexp.MustCompile(`^Stack ingest-trial failed to create and was not retried$`), false},
	{fakeaws.EstateData, "target-group-unhealthy", "high", regexp.MustCompile(`^Target group k8s-ingest-ingestnl-0c0c0c0c0c has no healthy targets$`), true},
}

// listedIssue is one row of the Issues list.
type listedIssue struct {
	ID       string `json:"id"`
	Rule     string `json:"rule"`
	Severity string `json:"severity"`
	Tier     string `json:"tier"`
	Account  string `json:"account"`
	Region   string `json:"region"`
	Owner    string `json:"owner"`
	Title    string `json:"title"`
	State    string `json:"state"`
	Confirm  string `json:"confirm"`
}

func (i listedIssue) String() string {
	return i.Account + " " + i.Rule + " " + i.Severity + "/" + i.Tier + " " + i.State + "/" + i.Confirm + " " + i.Title
}

type notAssessedRow struct {
	Rule    string   `json:"rule"`
	Region  string   `json:"region"`
	Missing []string `json:"missing"`
	Add     []string `json:"add"`
}

type accountNotAssessed struct {
	Account     string           `json:"account"`
	NotAssessed []notAssessedRow `json:"not_assessed"`
}

type issuesAnswer struct {
	Items       []listedIssue        `json:"items"`
	NotAssessed []accountNotAssessed `json:"not_assessed"`
	NextCursor  *string              `json:"next_cursor"`
}

// matchIssues pairs listed issues with the wanted ones, one to one, and returns
// the wanted ones not listed and the listed ones not wanted.
func matchIssues(want []wantIssue, got []listedIssue) (missingWant []wantIssue, extra []listedIssue, matched map[int]listedIssue) {
	used := map[int]bool{}
	matched = map[int]listedIssue{}
	for _, item := range got {
		found := false
		for index, w := range want {
			if used[index] || w.account != item.Account || w.rule != item.Rule || w.severity != item.Severity || !w.title.MatchString(item.Title) {
				continue
			}
			used[index], matched[index], found = true, item, true
			break
		}
		if !found {
			extra = append(extra, item)
		}
	}
	for index, w := range want {
		if !used[index] {
			missingWant = append(missingWant, w)
		}
	}
	return missingWant, extra, matched
}

// ---- the fake AWS front ----

var credentialRegion = regexp.MustCompile(`Credential=[^/]+/\d{8}/([^/]+)/[^/]+/aws4_request`)

// iamAction names the IAM action a request needs, for the requests the
// tests refuse; other path-routed requests read as "service:METHOD path".
func iamAction(service string, request *http.Request, body []byte) string {
	prefix := service
	switch service {
	case "monitoring":
		prefix = "cloudwatch"
	case "tagging":
		prefix = "tag"
	}
	path := strings.Trim(request.URL.Path, "/")
	parts := strings.Split(path, "/")
	get, post := request.Method == http.MethodGet, request.Method == http.MethodPost
	switch service {
	case "eks":
		switch {
		case post && len(parts) == 3 && parts[0] == "clusters" && parts[2] == "insights":
			return "eks:ListInsights"
		case get && len(parts) == 4 && parts[0] == "clusters" && parts[2] == "insights":
			return "eks:DescribeInsight"
		case get && path == "clusters":
			return "eks:ListClusters"
		case get && len(parts) == 2 && parts[0] == "clusters":
			return "eks:DescribeCluster"
		case get && parts[0] == "cluster-versions":
			return "eks:DescribeClusterVersions"
		}
	case "ram":
		switch path {
		case "getresourceshareassociations":
			return "ram:GetResourceShareAssociations"
		case "listresources":
			return "ram:ListResources"
		case "getresourceshares":
			return "ram:GetResourceShares"
		}
	case "s3":
		// S3 Control signs as s3; its account settings live under one path.
		query := request.URL.Query()
		switch {
		case get && strings.HasPrefix(request.URL.Path, "/v20180820/configuration/publicAccessBlock"):
			return "s3:GetAccountPublicAccessBlock"
		case get && path == "":
			return "s3:ListAllMyBuckets"
		case get && query.Has("policy"):
			return "s3:GetBucketPolicy"
		case get && query.Has("policyStatus"):
			return "s3:GetBucketPolicyStatus"
		case get && query.Has("publicAccessBlock"):
			return "s3:GetBucketPublicAccessBlock"
		case get && query.Has("acl"):
			return "s3:GetBucketAcl"
		case get && query.Has("website"):
			return "s3:GetBucketWebsite"
		case get && query.Has("encryption"):
			return "s3:GetEncryptionConfiguration"
		}
	case "lambda":
		switch {
		case get && len(parts) == 4 && parts[0] == "2021-10-31" && parts[3] == "urls":
			return "lambda:ListFunctionUrlConfigs"
		case get && len(parts) == 2 && parts[1] == "functions":
			return "lambda:ListFunctions"
		}
	case "apigateway":
		// Every API Gateway read, REST or HTTP, is one IAM action.
		if get {
			return "apigateway:GET"
		}
	}
	return prefix + ":" + operationOf(request, body)
}

func actionMatches(pattern, action string) bool {
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(strings.ToLower(action), strings.ToLower(strings.TrimSuffix(pattern, "*")))
	}
	return strings.EqualFold(pattern, action)
}

// databaseRestart is what the front adds to the fake for the database
// rule: a user's reboot of the cluster in one account's CloudTrail, and,
// once restarts is set, a restart of the cluster's member versus-db in
// every account's RDS events.
type databaseRestart struct {
	cluster  string
	rebootIn string
	reboot   time.Time
	at       time.Time
	restarts bool
}

type estateFront struct {
	fake   *fakeaws.Server
	server *httptest.Server

	mu       sync.Mutex
	scenario string
	denied   []string
	ops      map[string]int64 // service:operation as signed
	refused  map[string]int64 // IAM action refused
	restart  *databaseRestart
	// churn, once set, replaces the hub bastion with its generation's
	// nodes (exposure_test.go); served counts the answers of each
	// generation by operation, and churnFailed the answers the front
	// could not rewrite.
	churn       *nodeGeneration
	served      map[string]int64
	churnFailed int64
	// reports, once set, answers the credential report calls in IAM's
	// place (identity_test.go).
	reports *reportSim
	// bucketRegion, once set, is the Region ListBuckets gives the estate's
	// public bucket; bucketPrivate drops its public grant
	// (region_selection_test.go).
	bucketRegion  string
	bucketPrivate bool
}

func newEstateFront(fake *fakeaws.Server, scenario string) *estateFront {
	f := &estateFront{fake: fake, scenario: scenario, ops: map[string]int64{}, refused: map[string]int64{}, served: map[string]int64{}}
	f.server = httptest.NewServer(f)
	return f
}

// deny sets the IAM actions (a trailing * matches a prefix) the reader
// role is refused from now on; none grants everything.
func (f *estateFront) deny(actions ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.denied = slices.Clone(actions)
}

func (f *estateFront) setReports(sim *reportSim) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports = sim
}

func (f *estateFront) setRestart(plan *databaseRestart) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restart = plan
}

func (f *estateFront) restarting() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restart.restarts = true
}

// counts copies the operation counts.
func (f *estateFront) counts() (map[string]int64, map[string]int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ops, refused := map[string]int64{}, map[string]int64{}
	for key, value := range f.ops {
		ops[key] = value
	}
	for key, value := range f.refused {
		refused[key] = value
	}
	return ops, refused
}

// metricReads lists every operation counted that reads CloudWatch metric
// data, billed per metric.
func (f *estateFront) metricReads() map[string]int64 {
	ops, _ := f.counts()
	out := map[string]int64{}
	for key, value := range ops {
		if strings.Contains(key, "GetMetricData") || strings.Contains(key, "GetMetricStatistics") || strings.Contains(key, "GetMetricWidgetImage") {
			out[key] = value
		}
	}
	return out
}

func (f *estateFront) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(request.Body, 8<<20))
	request.Body = io.NopCloser(bytes.NewReader(body))
	request.ContentLength = int64(len(body))
	service, region := "", ""
	if match := credentialScope.FindStringSubmatch(request.Header.Get("Authorization")); match != nil {
		service = match[1]
	}
	if match := credentialRegion.FindStringSubmatch(request.Header.Get("Authorization")); match != nil {
		region = match[1]
	}
	account := twelveDigits.FindString(request.Header.Get("X-Amz-Security-Token"))
	operation := operationOf(request, body)
	action := iamAction(service, request, body)

	f.mu.Lock()
	scenario, plan, churn, reports := f.scenario, f.restart, f.churn, f.reports
	bucketRegion, bucketPrivate := f.bucketRegion, f.bucketPrivate
	f.ops[service+":"+operation]++
	refuse := false
	if service != "sts" {
		for _, pattern := range f.denied {
			if actionMatches(pattern, action) {
				refuse = true
				f.refused[action]++
				break
			}
		}
	}
	f.mu.Unlock()
	request.Header.Set(fakeaws.ScenarioHeader, scenario)
	if refuse {
		writeAccessDenied(writer, request, service, action, account)
		return
	}
	if service == "s3" && (bucketRegion != "" || bucketPrivate) && (action == "s3:ListAllMyBuckets" || action == "s3:GetBucketAcl") {
		f.serveBucket(writer, request, action, bucketRegion, bucketPrivate)
		return
	}
	if reports != nil && service == "iam" && (operation == "GetCredentialReport" || operation == "GenerateCredentialReport") {
		reports.serve(writer, account, operation)
		return
	}
	if plan != nil && service == "rds" && operation == "DescribeEvents" && plan.restarts {
		f.serveWithRestart(writer, request, body, plan, account, region)
		return
	}
	if plan != nil && service == "cloudtrail" && operation == "LookupEvents" && account == plan.rebootIn {
		f.serveWithReboot(writer, request, body, plan, account, region)
		return
	}
	if churn != nil && service == "ec2" && account == fakeaws.EstateHub && (operation == "DescribeInstances" || operation == "DescribeNetworkInterfaces") {
		f.serveChurned(writer, request, operation, *churn)
		return
	}
	f.fake.ServeHTTP(writer, request)
}

// writeAccessDenied answers as AWS answers a role whose policy lacks the
// action, in the error shape of the request's protocol.
func writeAccessDenied(writer http.ResponseWriter, request *http.Request, service, action, account string) {
	message := "User: arn:aws:sts::" + account + ":assumed-role/versus-reader/versus is not authorized to perform: " + action +
		" because no identity-based policy allows the " + action + " action"
	quoted, _ := json.Marshal(message)
	switch {
	case request.Header.Get("X-Amz-Target") != "":
		writer.Header().Set("Content-Type", "application/x-amz-json-1.1")
		writer.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(writer, `{"__type":"AccessDeniedException","message":%s}`, quoted)
	case service == "s3" && strings.HasPrefix(request.URL.Path, "/v20180820/"):
		// S3 Control wraps its errors in an ErrorResponse.
		writer.Header().Set("Content-Type", "application/xml")
		writer.WriteHeader(http.StatusForbidden)
		fmt.Fprint(writer, `<?xml version="1.0" encoding="UTF-8"?><ErrorResponse><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error><RequestId>qa-front</RequestId><HostId>qa-front</HostId></ErrorResponse>`)
	case service == "s3":
		writer.Header().Set("Content-Type", "application/xml")
		writer.WriteHeader(http.StatusForbidden)
		fmt.Fprint(writer, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message><RequestId>qa-front</RequestId><HostId>qa-front</HostId></Error>`)
	case strings.HasPrefix(request.Header.Get("Content-Type"), "application/x-www-form-urlencoded"):
		writer.Header().Set("Content-Type", "text/xml")
		writer.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(writer, `<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>%s</Message></Error><RequestId>qa-front</RequestId></ErrorResponse>`, message)
	default:
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("X-Amzn-Errortype", "AccessDeniedException")
		writer.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(writer, `{"message":%s}`, quoted)
	}
}

// relay writes a recorded answer with a new body.
func relay(writer http.ResponseWriter, recorder *httptest.ResponseRecorder, body []byte) {
	for key, values := range recorder.Header() {
		if strings.EqualFold(key, "Content-Length") {
			continue
		}
		writer.Header()[key] = values
	}
	writer.Header().Set("Content-Length", strconv.Itoa(len(body)))
	writer.WriteHeader(recorder.Code)
	_, _ = writer.Write(body)
}

// serveWithRestart answers DescribeEvents from the fake with the restart
// of versus-db added, when it falls inside the request's window and the
// answer is the last page.
func (f *estateFront) serveWithRestart(writer http.ResponseWriter, request *http.Request, body []byte, plan *databaseRestart, account, region string) {
	recorder := httptest.NewRecorder()
	f.fake.ServeHTTP(recorder, request)
	answer := recorder.Body.String()
	form, _ := url.ParseQuery(string(body))
	start, errStart := time.Parse(time.RFC3339Nano, form.Get("StartTime"))
	end, errEnd := time.Parse(time.RFC3339Nano, form.Get("EndTime"))
	inside := (errStart != nil || !plan.at.Before(start)) && (errEnd != nil || plan.at.Before(end))
	if recorder.Code == http.StatusOK && inside && !strings.Contains(answer, "<Marker>") {
		arn := "arn:aws:rds:" + region + ":" + account + ":db:versus-db"
		event := "<Event><SourceIdentifier>versus-db</SourceIdentifier><SourceType>db-instance</SourceType>" +
			"<Message>DB instance restarted.</Message><EventCategories><EventCategory>availability</EventCategory></EventCategories>" +
			"<Date>" + plan.at.UTC().Format(time.RFC3339) + "</Date><SourceArn>" + arn + "</SourceArn></Event>"
		switch {
		case strings.Contains(answer, "<Events/>"):
			answer = strings.Replace(answer, "<Events/>", "<Events>"+event+"</Events>", 1)
		default:
			answer = strings.Replace(answer, "<Events>", "<Events>"+event, 1)
		}
	}
	relay(writer, recorder, []byte(answer))
}

// serveWithReboot answers LookupEvents from the fake with the user's
// RebootDBCluster added, in the shape CloudTrail returns it, when it falls
// inside the request's window and the answer is the last page.
func (f *estateFront) serveWithReboot(writer http.ResponseWriter, request *http.Request, body []byte, plan *databaseRestart, account, region string) {
	recorder := httptest.NewRecorder()
	f.fake.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		relay(writer, recorder, recorder.Body.Bytes())
		return
	}
	var fields map[string]any
	_ = json.Unmarshal(body, &fields)
	epoch := func(key string) (time.Time, bool) {
		value, ok := fields[key].(float64)
		if !ok {
			return time.Time{}, false
		}
		return time.Unix(0, int64(value*float64(time.Second))).UTC(), true
	}
	start, hasStart := epoch("StartTime")
	end, hasEnd := epoch("EndTime")
	var answer map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
		relay(writer, recorder, recorder.Body.Bytes())
		return
	}
	_, more := answer["NextToken"]
	if more || (hasStart && plan.reboot.Before(start)) || (hasEnd && !plan.reboot.Before(end)) {
		relay(writer, recorder, recorder.Body.Bytes())
		return
	}
	clusterARN := "arn:aws:rds:" + region + ":" + account + ":cluster:" + plan.cluster
	document, _ := json.Marshal(map[string]any{
		"eventVersion": "1.10", "eventTime": plan.reboot.UTC().Format(time.RFC3339), "eventSource": "rds.amazonaws.com",
		"eventName": "RebootDBCluster", "awsRegion": region, "readOnly": false, "eventType": "AwsApiCall", "managementEvent": true,
		"recipientAccountId": account, "eventID": "0b0b0b0b-0000-4000-8000-00000000qa01", "userAgent": "[RDSConsole]",
		"userIdentity": map[string]any{
			"type": "AssumedRole", "arn": "arn:aws:sts::" + account + ":assumed-role/AWSReservedSSO_DBA_0123456789abcdef/jordan.lee",
			"sessionContext": map[string]any{"sessionIssuer": map[string]any{"type": "Role",
				"arn": "arn:aws:iam::" + account + ":role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_DBA_0123456789abcdef", "userName": "AWSReservedSSO_DBA_0123456789abcdef"}},
		},
		"requestParameters": map[string]any{"dBClusterIdentifier": plan.cluster},
		"responseElements":  map[string]any{"dBClusterIdentifier": plan.cluster, "dBClusterArn": clusterARN, "status": "rebooting"},
	})
	entry := map[string]any{
		"EventId": "0b0b0b0b-0000-4000-8000-00000000qa01", "EventName": "RebootDBCluster", "EventSource": "rds.amazonaws.com",
		"EventTime": float64(plan.reboot.Unix()), "ReadOnly": "false", "Username": "jordan.lee",
		"Resources":       []any{map[string]any{"ResourceType": "AWS::RDS::DBCluster", "ResourceName": plan.cluster}},
		"CloudTrailEvent": string(document),
	}
	events, _ := answer["Events"].([]any)
	at := len(events)
	for index, event := range events {
		if when, ok := event.(map[string]any)["EventTime"].(float64); ok && when < float64(plan.reboot.Unix()) {
			at = index
			break
		}
	}
	events = slices.Insert(events, at, any(entry))
	answer["Events"] = events
	encoded, _ := json.Marshal(answer)
	relay(writer, recorder, encoded)
}

// ---- the server ----

type reliabilityProcess struct {
	bin, dsn, licence string
	front             *estateFront
	gate              *evaluationGate
	lark              *larkReceiver
	pages             *pageReceiver
	// accounts, when set, are configured in connectors.yaml instead of
	// connected through the wizard, and collection is off.
	accounts []string
	// health and inventory, when set, are the health and inventory
	// cadences (collect.intervals) instead of the shipped defaults.
	health, inventory string
	// intervals are further collect.intervals keys (findings, changes,
	// trails, ...) and their values, written beside health and inventory.
	intervals map[string]string
	// credentialReport turns generating the credential report on through
	// connectors.yaml ("config") or the environment ("env"); empty is the
	// shipped default, off.
	credentialReport string
	// env are further NAME=value settings appended to the server's
	// environment.
	env []string
	// callsPerDay, when set, is connectors.aws.budgets.calls_per_day: the
	// daily call target the scheduler stretches reads to keep.
	callsPerDay int
}

// startReliability starts the server with the shipped collection defaults
// (no intervals set), a Lark channel, and on-call when pages is set.
func (r *replica) startReliability(p reliabilityProcess) {
	t := r.t
	t.Helper()
	config := fmt.Sprintf(`name: aws-reliability-%s
host: 127.0.0.1
port: %d
gateway_secret: ${GATEWAY_SECRET}
alert:
  lark:
    enable: true
    webhook_url: %s
    template_path: "config/lark_message.tmpl"
queue:
  enable: false
storage:
  type: postgres
  postgres:
    dsn: ${POSTGRES_DSN}
agent:
  enable: false
`, r.name, r.port, p.lark.server.URL)
	if p.pages != nil {
		config += p.pages.config()
	}
	var connectors strings.Builder
	connectors.WriteString("connectors:\n  aws:\n    enable: true\n")
	if len(p.accounts) == 0 {
		connectors.WriteString("    accounts: []\n")
		if p.health != "" || p.inventory != "" || len(p.intervals) > 0 {
			connectors.WriteString("    collect:\n      intervals:\n")
			if p.health != "" {
				fmt.Fprintf(&connectors, "        health: %s\n", p.health)
			}
			if p.inventory != "" {
				fmt.Fprintf(&connectors, "        inventory: %s\n", p.inventory)
			}
			keys := make([]string, 0, len(p.intervals))
			for key := range p.intervals {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				fmt.Fprintf(&connectors, "        %s: %s\n", key, p.intervals[key])
			}
		}
	} else {
		connectors.WriteString("    accounts:\n")
		for _, account := range p.accounts {
			name := estateNames[account]
			if name == "" {
				name = "account-" + account
			}
			fmt.Fprintf(&connectors, "      - account_id: %q\n        display_name: %s\n        regions: [%s]\n        auth:\n          mode: assume_role\n"+
				"          role_arn: %s\n          external_id: ${AWS_RELIABILITY_EXTERNAL_ID}\n", account, name, fakeaws.EstateHomeRegion, roleOf(account))
		}
		connectors.WriteString("    collect:\n      enable: false\n")
	}
	if p.callsPerDay > 0 {
		fmt.Fprintf(&connectors, "    budgets:\n      calls_per_day: %d\n", p.callsPerDay)
	}
	connectors.WriteString("    tags:\n      value_allowlist: [Name, app, service, team, env]\n    optional_data:\n      cost_explorer: false\n")
	if p.credentialReport == "config" {
		connectors.WriteString("      credential_report: true\n")
	}
	if err := os.WriteFile(filepath.Join(r.dir, "config", "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.dir, "config", "connectors.yaml"), []byte(connectors.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.OpenFile(filepath.Join(r.dir, "server.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(logFile, "\n==== %s start %s licensed=%t\n", r.name, time.Now().UTC().Format(time.RFC3339), p.licence != "")
	cmd := exec.Command(p.bin)
	cmd.Dir = r.dir
	// Nothing from the caller's shell, so no real AWS credential, profile or
	// licence can be picked up; every AWS request goes to the front.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + r.dir,
		"TZ=UTC",
		"GATEWAY_SECRET=" + gatewaySecret,
		"POSTGRES_DSN=" + p.dsn,
		"VERSUS_HARNESS_AWS_ENDPOINT_URL=" + p.front.server.URL,
		"AWS_ACCESS_KEY_ID=ASIAVERSUSBASE00001",
		"AWS_SECRET_ACCESS_KEY=versus-reliability-base-secret",
		"AWS_REGION=us-east-1",
		"AWS_EC2_METADATA_DISABLED=true",
		"AWS_CONFIG_FILE=" + filepath.Join(r.dir, "no-aws-config"),
		"AWS_SHARED_CREDENTIALS_FILE=" + filepath.Join(r.dir, "no-aws-credentials"),
		"AWS_ISSUE_RULE_GATE_URL=" + p.gate.server.URL,
		"AWS_ISSUE_RULE_REPLICA=" + r.name,
		"AWS_RELIABILITY_EXTERNAL_ID=vrs-ext-reliability01",
		"LICENSE_KEY=" + p.licence,
		"LICENSE_CACHE_PATH=",
		"VERSUS_ENTERPRISE_COOKIE_INSECURE=1",
	}
	if p.pages != nil {
		cmd.Env = append(cmd.Env, "REDIS_PASSWORD="+p.pages.redisPassword)
	}
	if p.credentialReport == "env" {
		cmd.Env = append(cmd.Env, "VERSUS_CONNECTORS_AWS_OPTIONAL_DATA_CREDENTIAL_REPORT=true")
	}
	cmd.Env = append(cmd.Env, p.env...)
	if err := r.launch(cmd, logFile); err != nil {
		t.Fatalf("%s: start: %v", r.name, err)
	}
	r.cmd, r.log, r.done = cmd, logFile, make(chan struct{})
	go func(done chan struct{}) { _ = cmd.Wait(); close(done) }(r.done)
	waitFor(t, r.name+" to answer /healthz", 90*time.Second, func() bool {
		select {
		case <-r.done:
			t.Fatalf("%s exited during boot; see %s", r.name, filepath.Join(r.dir, "server.log"))
		default:
		}
		response, err := http.Get(r.url() + "/healthz")
		if err != nil {
			return false
		}
		response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
}

// connectIn runs the setup wizard for one account, reading regions.
func (s session) connectIn(t *testing.T, account, name string, regions ...string) {
	t.Helper()
	created := s.do(http.MethodPost, "/api/admin/aws/connect/drafts", `{"method":"cloudformation"}`)
	if created.status != http.StatusCreated {
		t.Fatalf("%s: draft = %d %.300s", s.r.name, created.status, created.body)
	}
	draft, _ := created.json()["draft_id"].(string)
	verify := s.do(http.MethodPost, "/api/admin/aws/connect/drafts/"+draft+"/verify", `{"role_arn":"`+roleOf(account)+`"}`)
	if verify.status != http.StatusAccepted {
		t.Fatalf("%s: verify %s = %d %.300s", s.r.name, account, verify.status, verify.body)
	}
	waitFor(t, "the draft for "+account+" to verify", 60*time.Second, func() bool {
		view := s.do(http.MethodGet, "/api/admin/aws/connect/drafts/"+draft, "")
		status, _ := view.json()["status"].(string)
		if status == "failed" {
			t.Fatalf("%s: draft for %s failed: %.400s", s.r.name, account, view.body)
		}
		return status == "verified"
	})
	encoded, _ := json.Marshal(map[string]any{"draft_id": draft, "display_name": name, "regions": regions})
	commit := s.do(http.MethodPost, "/api/admin/aws/accounts", string(encoded))
	if commit.status != http.StatusCreated {
		t.Fatalf("%s: commit %s = %d %.300s", s.r.name, account, commit.status, commit.body)
	}
}

// issues reads every page of the default Issues list.
func (s session) issues(t *testing.T) issuesAnswer {
	t.Helper()
	var out issuesAnswer
	cursor := ""
	for page := 0; page < 20; page++ {
		path := "/api/admin/aws/issues?limit=200"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		got := s.do(http.MethodGet, path, "")
		if got.status != http.StatusOK {
			t.Fatalf("%s %s = %d %.300s", s.r.name, path, got.status, got.body)
		}
		var doc issuesAnswer
		if err := json.Unmarshal(got.body, &doc); err != nil {
			t.Fatalf("%s %s: %v", s.r.name, path, err)
		}
		out.Items = append(out.Items, doc.Items...)
		if page == 0 {
			out.NotAssessed = doc.NotAssessed
		}
		if doc.NextCursor == nil || *doc.NextCursor == "" {
			return out
		}
		cursor = *doc.NextCursor
	}
	t.Fatalf("the Issues list did not end within 20 pages")
	return out
}

// notAssessedOf lists, for the reliability rules only, "account rule
// region add=[...]" rows.
func notAssessedOf(answer issuesAnswer) []string {
	return notAssessedFor(answer, reliabilityRules)
}

// notAssessedFor lists, for the named rules only, "account rule region
// add=[...]" rows.
func notAssessedFor(answer issuesAnswer, rules []string) []string {
	var out []string
	for _, account := range answer.NotAssessed {
		for _, row := range account.NotAssessed {
			if !slices.Contains(rules, row.Rule) {
				continue
			}
			add := slices.Clone(row.Add)
			sort.Strings(add)
			out = append(out, account.Account+" "+row.Rule+" "+row.Region+" add="+strings.Join(add, ","))
		}
	}
	sort.Strings(out)
	return out
}

// ---- evaluation counts ----

// evaluations is how many times the gate saw each account evaluated by
// one server.
func (g *evaluationGate) evaluations(server string, accounts []string) map[string]int {
	out := map[string]int{}
	for _, account := range accounts {
		out[account] = g.count(server, account)
	}
	return out
}

// waitEvaluations waits until every account has been evaluated n more
// times by server than in from.
func waitEvaluations(t *testing.T, g *evaluationGate, server string, from map[string]int, n int, what string) {
	t.Helper()
	waitFor(t, what, reliabilityGuard, func() bool {
		for account, count := range from {
			if g.count(server, account) < count+n {
				return false
			}
		}
		return true
	})
}

// ---- database reads ----

// unitsAttempted reports whether every account has an attempt of each
// service recorded at or after since.
func (d *database) unitsAttempted(accounts, services []string, since time.Time) bool {
	for _, account := range accounts {
		for _, service := range services {
			if d.count(`SELECT count(*) FROM aws_sync_units WHERE account = $1 AND service = $2 AND attempted_at >= $3`, account, service, since) == 0 {
				return false
			}
		}
	}
	return true
}

// unitRows lists the sync rows of the named services, "org account region
// service state error".
func (d *database) unitRows(services []string) []string {
	d.t.Helper()
	rows, err := d.db.Query(`SELECT org_id, account, region, service, state, error_code FROM aws_sync_units WHERE service = ANY($1) ORDER BY 1, 2, 3, 4`, services)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var org, account, region, service, state, code string
		if err := rows.Scan(&org, &account, &region, &service, &state, &code); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, strings.Join([]string{org, account, region, service, state, code}, " "))
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return out
}

// texts lists one text column.
func (d *database) texts(query string, args ...any) []string {
	d.t.Helper()
	rows, err := d.db.Query(query, args...)
	if err != nil {
		d.t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, value)
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return out
}

// denialLines counts the collector's "failed code=" lines by unit in a
// server log from offset from.
func denialLines(r *replica, from int64) map[string]int {
	data, err := os.ReadFile(filepath.Join(r.dir, "server.log"))
	out := map[string]int{}
	if err != nil || int64(len(data)) < from {
		return out
	}
	pattern := regexp.MustCompile(`aws collect: account=(\d+) region=(\S+) service=(\S+) failed code=(\S+)`)
	for _, match := range pattern.FindAllStringSubmatch(string(data[from:]), -1) {
		out[match[1]+" "+match[2]+" "+match[3]+" "+match[4]]++
	}
	return out
}

// ---- shared setup ----

type reliabilitySetup struct {
	t       *testing.T
	dsn     string
	bin     string
	licence string
	org     string
	root    string
	db      *database
	gate    *evaluationGate
	lark    *larkReceiver
	pages   *pageReceiver
	out     *results
	// health and inventory are the cadences the server runs with; empty
	// is the shipped default. intervals are further collect.intervals keys.
	health, inventory string
	intervals         map[string]string
	// credentialReport is how generating the credential report is turned
	// on ("config", "env"); empty is the shipped default, off.
	credentialReport string
	// env are further NAME=value settings for the server, such as a
	// connectors environment override.
	env []string
	// callsPerDay, when set, raises or lowers the daily call target
	// (connectors.aws.budgets.calls_per_day) for a test whose cadences
	// compress a day into minutes.
	callsPerDay int
}

func newReliabilitySetup(t *testing.T, dir string) *reliabilitySetup {
	t.Helper()
	dsn, bin, root := os.Getenv("TEST_POSTGRES_DSN"), os.Getenv("AWS_RELIABILITY_BIN"), os.Getenv("AWS_REPLICAS_DIR")
	if dsn == "" || bin == "" || root == "" {
		t.Skip("needs TEST_POSTGRES_DSN, AWS_RELIABILITY_BIN and AWS_REPLICAS_DIR")
	}
	pages := newPageReceiver(t)
	label := os.Getenv("AWS_RELIABILITY_LABEL")
	if label == "" {
		label = "oss"
	}
	root = filepath.Join(root, dir+"-"+label)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	pool, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	s := &reliabilitySetup{t: t, dsn: dsn, bin: bin, root: root, db: &database{t: t, db: pool}, gate: newEvaluationGate(),
		lark: newLarkReceiver(), pages: pages, licence: os.Getenv("AWS_RELIABILITY_LICENSE_KEY"), org: "default",
		out: &results{path: filepath.Join(root, dir+"-verdict.json"), data: map[string]any{"label": label}}}
	if s.licence != "" {
		s.org = os.Getenv("AWS_RELIABILITY_LICENSE_ORG")
		if s.org == "" {
			t.Fatal("AWS_RELIABILITY_LICENSE_KEY needs AWS_RELIABILITY_LICENSE_ORG")
		}
	}
	t.Cleanup(func() {
		s.gate.server.Close()
		s.lark.server.Close()
	})
	return s
}

// start starts the server and returns the admin session: the gateway
// secret, or a signed-in session on a licensed server.
func (s *reliabilitySetup) start(r *replica, front *estateFront, password *string, accounts ...string) session {
	from := r.logSize()
	r.startReliability(reliabilityProcess{bin: s.bin, dsn: s.dsn, licence: s.licence, front: front, gate: s.gate, lark: s.lark, pages: s.pages, accounts: accounts, health: s.health, inventory: s.inventory, intervals: s.intervals, credentialReport: s.credentialReport, env: s.env, callsPerDay: s.callsPerDay})
	if s.licence == "" {
		return session{r: r}
	}
	return signIn(s.t, r, from, password)
}

// ---- the suites ----

// TestAWSEstateIssuesEndToEnd labels the security tooling account as a
// user does, then connects the four estate accounts through the wizard on
// one server with the shipped collection defaults. The Issues list must
// reach exactly the estate issues of the three rule families, the 13
// reliability ones, the 9 exposure ones (exposure_test.go) and the 9
// identity and leftover ones (identity_test.go), with their severity, tier
// and, for exposure and identity, owner, and never list anything else: the
// real-shape negatives raise nothing. The hub has no credential report and
// generating is off by default: its credential rules read not assessed
// naming iam:GenerateCredentialReport, and IAM is never asked to generate. The first read sends one
// first-read summary and no page; two more evaluations send nothing. Only
// the function URL rule may read not assessed (the estate denies most
// function URL reads, as the real accounts do). The cost card lists the
// eleven named reads with calls, nothing reads CloudWatch metric data, and
// the reads and issues are stored under the server's organization (the
// licence's, when licensed).
func TestAWSEstateIssuesEndToEnd(t *testing.T) {
	s := newReliabilitySetup(t, "estate")
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	front := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	t.Cleanup(front.server.Close)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	var password string
	api := s.start(server, front, &password)
	api.putLabel(t, fakeaws.EstateSecurityTooling, "security tooling")
	accounts := fakeaws.EstateAccounts()
	want := allEstateWant()

	connectedAt := time.Now().UTC()
	for _, account := range accounts {
		api.connectIn(t, account, estateNames[account], fakeaws.EstateHomeRegion)
	}
	s.out.put("connected", map[string]any{"at": connectedAt, "seconds": time.Since(connectedAt).Seconds()})

	// Sample the list until every estate issue is listed. Every sample
	// must hold: nothing listed that is not an estate issue, no page, no
	// alert, at most one first-read summary.
	var violations []string
	samples := 0
	var lastMissing []wantIssue
	firstSeen := map[string]time.Time{}
	complete := sampleUntil(t, confirmGuard, func() bool {
		samples++
		answer := api.issues(t)
		missingWant, extra, matched := matchIssues(want, answer.Items)
		now := time.Now().UTC()
		for index := range matched {
			key := want[index].String()
			if _, ok := firstSeen[key]; !ok {
				firstSeen[key] = now
			}
		}
		for _, item := range extra {
			violations = append(violations, now.Format(time.RFC3339)+" extra issue listed: "+item.String())
		}
		kinds := kindsOf(s.lark.messages())
		if n := s.pages.count(); n > 0 {
			violations = append(violations, fmt.Sprintf("%s %d pages sent", now.Format(time.RFC3339), n))
		}
		if len(kinds.singles) > 0 || len(kinds.digests) > 0 || len(kinds.summaries) > 1 {
			violations = append(violations, fmt.Sprintf("%s channel messages: %d summaries, %d singles, %d digests",
				now.Format(time.RFC3339), len(kinds.summaries), len(kinds.singles), len(kinds.digests)))
		}
		lastMissing = missingWant
		return len(missingWant) == 0
	})
	allAt := time.Since(connectedAt)
	after := api.issues(t)

	// The hub never reads its credential report (it has none and
	// generating is off by default). That gap needs a user action, so it
	// must not hold the first-read summary for FirstReadSettle (15
	// minutes) waiting for the hub to assess the credential rules
	// (QA-685): the summary is out by the time every issue is listed. If
	// it is held, that fails, and the held entries' recorded time is moved
	// back past the settle in the database so the rest of the run still
	// checks that the summary goes out once, with no page.
	heldWhenListed := len(kindsOf(s.lark.messages()).summaries) == 0
	oldestHeld := s.db.oldestFirstRead()
	shifted, summaryAfterShift := 0, ""
	if heldWhenListed {
		shiftedAt := time.Now()
		if sampleUntil(t, reliabilityGuard, func() bool {
			if len(kindsOf(s.lark.messages()).summaries) > 0 {
				return true
			}
			shifted += s.db.shiftFirstRead()
			return false
		}) {
			summaryAfterShift = time.Since(shiftedAt).Round(time.Second).String()
		}
	}
	afterLark, afterPages := len(s.lark.messages()), s.pages.count()

	// Two more evaluations of every account send nothing new and change
	// nothing listed.
	marks := s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 2, "two more evaluations of every estate account")
	again := api.issues(t)
	missingWant, extra, matched := matchIssues(want, again.Items)
	messages := s.lark.messages()
	kinds := kindsOf(messages)

	cost := api.do(http.MethodGet, "/api/admin/aws/settings/cost", "")
	var costDoc map[string]any
	_ = json.Unmarshal(cost.body, &costDoc)
	reads := map[string]int64{}
	readsByAccount := map[string]int64{}
	if list, ok := costDoc["reads"].([]any); ok {
		for _, entry := range list {
			row, _ := entry.(map[string]any)
			calls, _ := row["calls"].(float64)
			read, _ := row["read"].(string)
			account, _ := row["account"].(string)
			reads[read] += int64(calls)
			readsByAccount[account+" "+read] = int64(calls)
		}
	}
	// The scheduler's plan on the estate: nothing the daily target slowed
	// (the plan {1,1,1,1}) on the cost card or the coverage answer.
	var planStretched []string
	if list, ok := costDoc["stretched"].([]any); ok {
		for _, entry := range list {
			planStretched = append(planStretched, fmt.Sprintf("cost card %v", entry))
		}
	}
	stretchedAccounts, _ := costDoc["stretched_accounts"].(float64)
	coverage := api.do(http.MethodGet, "/api/admin/aws/coverage", "")
	var coverageDoc struct {
		SlowedReads []struct {
			Account         string `json:"account"`
			Region          string `json:"region"`
			Service         string `json:"service"`
			IntervalSeconds int64  `json:"interval_seconds"`
			Why             string `json:"why"`
		} `json:"slowed_reads"`
	}
	_ = json.Unmarshal(coverage.body, &coverageDoc)
	quietRegions := 0
	for _, slowed := range coverageDoc.SlowedReads {
		if slowed.Why == "quiet_region" && slowed.IntervalSeconds <= int64(24*time.Hour/time.Second) {
			quietRegions++
			continue
		}
		planStretched = append(planStretched, fmt.Sprintf("coverage %s %s%s %s every %ds", slowed.Account, slowed.Region, slowed.Service, slowed.Why, slowed.IntervalSeconds))
	}
	ops, refused := front.counts()
	metric := front.metricReads()

	services := checkUnits()
	unitOrgs := s.db.texts(`SELECT DISTINCT org_id FROM aws_sync_units WHERE service = ANY($1) ORDER BY 1`, services)
	issueOrgs := s.db.texts(`SELECT DISTINCT org_id FROM aws_issues ORDER BY 1`)
	ledgerOrgs := s.db.texts(`SELECT DISTINCT org_id FROM aws_call_counts WHERE source = ANY($1) ORDER BY 1`, services)
	labelOrgs := s.db.texts(`SELECT DISTINCT org_id FROM aws_account_labels ORDER BY 1`)
	units := s.db.unitRows(services)
	resolved := s.db.count(`SELECT count(*) FROM aws_issue_events WHERE kind IN ('resolved', 'regressed')`)
	denials := denialLines(server, 0)

	var listed []string
	for _, item := range again.Items {
		listed = append(listed, item.String())
	}
	sort.Strings(listed)
	seen := map[string]string{}
	for key, at := range firstSeen {
		seen[key] = at.Sub(connectedAt).Round(time.Second).String()
	}
	s.out.put("estate", map[string]any{
		"complete": complete, "all_listed_after": allAt.Round(time.Second).String(), "samples": samples, "violations": violations,
		"missing_at_end_of_wait": fmt.Sprint(lastMissing), "first_seen_after_connect": seen, "listed": listed,
		"not_assessed": notAssessedOf(again), "exposure_not_assessed": notAssessedFor(again, exposureRules), "negatives": negativesListed(again.Items),
		"owners": ownersOf(matched, want), "lark_after_all_listed": afterLark, "pages_after_all_listed": afterPages,
		"lark_total": len(messages), "summaries": kinds.summaries, "singles": kinds.singles, "digests": kinds.digests, "pages_total": s.pages.count(),
		"cost_status": cost.status, "cost_reads": reads, "cost_reads_by_account": readsByAccount, "calls_24h": costDoc["calls_24h"],
		"metric_reads": metric, "refused": refused, "operations": len(ops), "unit_orgs": unitOrgs, "issue_orgs": issueOrgs, "ledger_orgs": ledgerOrgs,
		"units": units, "resolved_or_regressed_events": resolved, "denial_lines": denials, "org_expected": s.org,
		"identity_not_assessed": identityRows(again), "identity_negatives": identityNegativesListed(again.Items),
		"generate_requests": ops["iam:GenerateCredentialReport"], "label_orgs": labelOrgs,
		"summary_held_when_all_listed": heldWhenListed, "oldest_held_first_read": oldestHeld, "first_read_rows_shifted": shifted,
		"summary_after_shift": summaryAfterShift, "plan_stretched": planStretched, "stretched_accounts": stretchedAccounts, "coverage_status": coverage.status, "quiet_region_reads": quietRegions,
	})
	if coverage.status != http.StatusOK || cost.status != http.StatusOK {
		t.Errorf("cost card %d, coverage %d %.300s; want both 200", cost.status, coverage.status, coverage.body)
	}
	if len(planStretched) > 0 || stretchedAccounts != 0 {
		t.Errorf("the daily target stretched the estate's reads, want the plan {1,1,1,1}: %d accounts, %v", int(stretchedAccounts), planStretched)
	}

	if !complete {
		t.Errorf("after %s the list still lacks %d estate issues: %v", confirmGuard, len(lastMissing), lastMissing)
	}
	if heldWhenListed {
		t.Errorf("the first-read summary was still held %s after connecting, with every issue listed (QA-685); oldest held %s", allAt.Round(time.Second), oldestHeld)
	}
	if len(violations) > 0 {
		t.Errorf("%d sample violations in %d samples; first: %s", len(violations), samples, violations[0])
	}
	if len(missingWant) > 0 || len(extra) > 0 || len(again.Items) != len(want) {
		t.Errorf("after two more evaluations: %d listed, missing %v, extra %v", len(again.Items), missingWant, extra)
	}
	for index, item := range matched {
		w := want[index]
		if item.Tier != w.tier() || item.State != "open" {
			t.Errorf("%s: tier %s, state %s; want tier %s, open", item, item.Tier, item.State, w.tier())
		}
		// Reliability issues sit in the Region read; an exposure issue's
		// owner is its stable key (exposureOwners).
		if index < len(estateWant) && item.Region != fakeaws.EstateHomeRegion {
			t.Errorf("%s: region %s, want %s", item, item.Region, fakeaws.EstateHomeRegion)
		}
		if owner, ok := wantedOwner(w); ok && !owner.MatchString(item.Owner) {
			t.Errorf("%s: owner %q, want %s", item, item.Owner, owner)
		}
	}
	if found := append(negativesListed(again.Items), identityNegativesListed(again.Items)...); len(found) > 0 {
		t.Errorf("real-shape negatives raised issues: %v", found)
	}
	if rows, want := identityRows(again), accountRuleRows([]string{fakeaws.EstateHub}, credentialRules, "iam:GenerateCredentialReport"); !slices.Equal(rows, want) {
		t.Errorf("identity not-assessed rows:\n%s\nwant (the hub has no report and generating is off):\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	if n := ops["iam:GenerateCredentialReport"]; n != 0 {
		t.Errorf("with generating off by default IAM was asked to generate %d times", n)
	}
	if rows := notAssessedFor(again, exposureRules); !onlyFunctionURLsNotAssessed(rows) {
		t.Errorf("with the full reader policy, exposure rules other than the function URL rule read not assessed, or with other actions: %v", rows)
	}
	if !sameSet(idsOfItems(after.Items), idsOfItems(again.Items)) {
		t.Errorf("two more evaluations changed the list: %v then %v", idsOfItems(after.Items), idsOfItems(again.Items))
	}
	if len(kinds.summaries) != 1 || len(kinds.singles) != 0 || len(kinds.digests) != 0 || s.pages.count() != 0 {
		t.Errorf("channel messages: %d first-read summaries, %d alerts, %d digests, %d pages; want 1, 0, 0, 0", len(kinds.summaries), len(kinds.singles), len(kinds.digests), s.pages.count())
	}
	if len(messages) != afterLark || s.pages.count() != afterPages {
		t.Errorf("the evaluations after the first read sent %d messages and %d pages", len(messages)-afterLark, s.pages.count()-afterPages)
	}
	if rows := notAssessedOf(again); len(rows) > 0 {
		t.Errorf("with the full reader policy, reliability rules read not assessed: %v", rows)
	}
	if resolved != 0 {
		t.Errorf("%d issues resolved or regressed on an unchanged estate", resolved)
	}
	if cost.status != http.StatusOK {
		t.Errorf("cost card = %d %.300s", cost.status, cost.body)
	}
	for read := range checkServices {
		if reads[read] <= 0 {
			t.Errorf("the cost card shows no calls for the %s read: %v", read, reads)
		}
	}
	if len(metric) > 0 {
		t.Errorf("CloudWatch metric data was read: %v", metric)
	}
	for _, orgs := range [][]string{unitOrgs, issueOrgs, ledgerOrgs, labelOrgs} {
		if len(orgs) != 1 || orgs[0] != s.org {
			t.Errorf("rows stored under %v, want only %s (units %v, issues %v, ledger %v, labels %v)", orgs, s.org, unitOrgs, issueOrgs, ledgerOrgs, labelOrgs)
			break
		}
	}
	for key := range denials {
		for _, service := range services {
			if strings.Contains(key, " "+service+" ") {
				t.Errorf("with the full reader policy the %s read failed: %s", service, key)
			}
		}
	}
}

func idsOfItems(items []listedIssue) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.ID)
	}
	return out
}

// sampleUntil samples until done or the guard passes; it returns whether
// done held. Each sample is one call of sample.
func sampleUntil(t *testing.T, limit time.Duration, sample func() bool) bool {
	t.Helper()
	started := time.Now()
	guard := scaledTimeout(limit)
	for pause := 500 * time.Millisecond; ; pause = min(2*pause, 2*time.Second) {
		if sample() {
			return true
		}
		if time.Since(started) > guard {
			return false
		}
		time.Sleep(pause) // testlint:allow the sampler's own pause between two samples
	}
}

// oldPolicyDenied are the actions of the current reader policy the
// previous release's policy did not grant: the literal old policy, as the
// difference of the two (scripts/aws/cli/permissions-policy.json). The
// old policy already grants apigateway:GET and lambda:List*.
var oldPolicyDenied = []string{
	"acm:DescribeCertificate", "acm:ListCertificates", "cloudtrail:DescribeTrails", "cloudtrail:GetEventSelectors",
	"ecr:Describe*", "ecr:GetRepositoryPolicy", "kms:GetKeyPolicy", "kms:ListKeys", "organizations:DescribeOrganization",
	"ram:GetResourceShareAssociations", "ram:ListResources", "s3:GetAccountPublicAccessBlock", "s3:GetBucketAcl",
	"s3:GetBucketPolicy", "s3:GetBucketWebsite", "servicequotas:GetServiceQuota",
}

// reliabilityReadsDenied are the reliability reads' new actions.
var reliabilityReadsDenied = []string{
	"acm:ListCertificates", "acm:DescribeCertificate", "servicequotas:GetServiceQuota", "eks:ListInsights", "eks:DescribeInsight",
}

// TestAWSReliabilityOldReaderPolicy runs the estate under the previous
// release's reader policy from the start. The certificate and quota rules
// read not assessed with the actions to add and open nothing over two more
// evaluations; the other stable issues are listed. Each denial is logged
// once per unit per process, however many evaluations run.
func TestAWSReliabilityOldReaderPolicy(t *testing.T) {
	s := newReliabilitySetup(t, "old-policy")
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	front := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	t.Cleanup(front.server.Close)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	accounts := fakeaws.EstateAccounts()
	var password string
	var failures []string
	fail := func(format string, args ...any) {
		failures = append(failures, fmt.Sprintf(format, args...))
		t.Errorf(format, args...)
	}
	stable := func(want []wantIssue, skip ...string) []wantIssue {
		var out []wantIssue
		for _, w := range want {
			if !w.transient && !slices.Contains(skip, w.rule) && w.rule != "rds-database-event" {
				out = append(out, w)
			}
		}
		return out
	}

	// Phase 1: the old policy from the start.
	front.deny(oldPolicyDenied...)
	started := time.Now().UTC()
	api := s.start(server, front, &password)
	for _, account := range accounts {
		api.connectIn(t, account, estateNames[account], fakeaws.EstateHomeRegion)
	}
	waitFor(t, "the certificate and quota reads of every account", reliabilityGuard, func() bool {
		return s.db.unitsAttempted(accounts, []string{"acm", "service-quotas"}, started)
	})
	wantOld := stable(estateWant, "certificate-expiring", "quota-near-limit")
	opened := []string{}
	sampleUntil(t, reliabilityGuard, func() bool {
		answer := api.issues(t)
		for _, item := range answer.Items {
			if item.Rule == "certificate-expiring" || item.Rule == "quota-near-limit" {
				opened = append(opened, time.Now().UTC().Format(time.RFC3339)+" "+item.String())
			}
		}
		missingWant, _, _ := matchIssues(wantOld, answer.Items)
		return len(missingWant) == 0
	})
	marks := s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 2, "two evaluations of every account under the old policy")
	old := api.issues(t)
	oldMissing, _, _ := matchIssues(wantOld, old.Items)
	oldRows := notAssessedOf(old)
	oldDenials := denialLines(server, 0)
	_, oldRefused := front.counts()
	for _, item := range old.Items {
		if item.Rule == "certificate-expiring" || item.Rule == "quota-near-limit" {
			opened = append(opened, "end "+item.String())
		}
	}
	if len(opened) > 0 {
		fail("under the old policy the certificate or quota rule opened issues: %v", opened)
	}
	if len(oldMissing) > 0 {
		fail("under the old policy the other rules lack %v", oldMissing)
	}
	// Each rule reads not assessed for the account as a whole and in the
	// Region it was read in: both rows, the same actions to add.
	wantRows := []string{}
	for _, account := range accounts {
		for _, region := range []string{"", fakeaws.EstateHomeRegion} {
			wantRows = append(wantRows,
				account+" certificate-expiring "+region+" add=acm:DescribeCertificate,acm:ListCertificates",
				account+" quota-near-limit "+region+" add=servicequotas:GetServiceQuota")
		}
	}
	sort.Strings(wantRows)
	if !slices.Equal(oldRows, wantRows) {
		fail("old policy not-assessed rows:\n%s\nwant:\n%s", strings.Join(oldRows, "\n"), strings.Join(wantRows, "\n"))
	}
	for key, n := range oldDenials {
		if n > 1 {
			fail("under the old policy %q was logged %d times in one process", key, n)
		}
	}
	for _, account := range accounts {
		for _, service := range []string{"acm", "service-quotas"} {
			n := 0
			for key, count := range oldDenials {
				if strings.HasPrefix(key, account+" "+fakeaws.EstateHomeRegion+" "+service+" ") {
					n += count
				}
			}
			if n != 1 {
				fail("under the old policy %s %s logged %d denial lines, want 1", account, service, n)
			}
		}
	}
	s.out.put("old_policy", map[string]any{"denied": oldPolicyDenied, "refused": oldRefused, "not_assessed": oldRows, "denial_lines": oldDenials,
		"listed": len(old.Items), "missing": fmt.Sprint(oldMissing), "evaluations": s.gate.evaluations(server.name, accounts),
		"lark": len(s.lark.messages()), "pages": s.pages.count(), "opened_cert_or_quota": opened})

}

// TestAWSReliabilityPolicyGranted runs the estate under the previous
// release's reader policy until its first read is summarised, then grants
// the current policy and restarts the server. The certificate and quota
// rules open as a first read: exactly one first-read message across the
// accounts, no alert, no digest, no page, and no rule left not assessed.
func TestAWSReliabilityPolicyGranted(t *testing.T) {
	s := newReliabilitySetup(t, "policy-granted")
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	front := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	t.Cleanup(front.server.Close)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	accounts := fakeaws.EstateAccounts()
	var password string
	var failures []string
	fail := func(format string, args ...any) {
		failures = append(failures, fmt.Sprintf(format, args...))
		t.Errorf(format, args...)
	}
	stable := func(want []wantIssue, skip ...string) []wantIssue {
		var out []wantIssue
		for _, w := range want {
			if !w.transient && !slices.Contains(skip, w.rule) && w.rule != "rds-database-event" {
				out = append(out, w)
			}
		}
		return out
	}

	// The old policy from the start, until its first read is summarised.
	front.deny(oldPolicyDenied...)
	started := time.Now().UTC()
	api := s.start(server, front, &password)
	for _, account := range accounts {
		api.connectIn(t, account, estateNames[account], fakeaws.EstateHomeRegion)
	}
	waitFor(t, "the certificate and quota reads of every account", reliabilityGuard, func() bool {
		return s.db.unitsAttempted(accounts, []string{"acm", "service-quotas"}, started)
	})
	wantOld := stable(estateWant, "certificate-expiring", "quota-near-limit")
	if !sampleUntil(t, confirmGuard, func() bool {
		missingWant, _, _ := matchIssues(wantOld, api.issues(t).Items)
		// Accounts connected one after another may settle in different
		// evaluations, each with its own summary: wait for all of them.
		return len(missingWant) == 0 && len(kindsOf(s.lark.messages()).summaries) >= 1 && s.db.unsentEpisodes() == 0
	}) {
		t.Fatalf("under the old policy the stable issues and the first-read summaries did not come within %s: episodes %v", confirmGuard, s.db.episodeRows())
	}
	oldLark, oldPages := len(s.lark.messages()), s.pages.count()
	s.out.put("old_policy", map[string]any{"denied": oldPolicyDenied, "lark": oldLark, "pages": oldPages, "not_assessed": notAssessedOf(api.issues(t)),
		"episodes": s.db.episodeRows(), "at": time.Now().UTC(),
		"held": s.db.heldFirstRead(), "message_times": s.lark.arrivals(), "units": s.db.unitStates(fakeaws.EstateAccounts())})

	// The current policy; a restart reads everything again.
	server.stop()
	front.deny()
	granted := time.Now().UTC()
	logFrom := server.logSize()
	api = s.start(server, front, &password)
	waitFor(t, "the certificate and quota reads after the grant", reliabilityGuard, func() bool {
		return s.db.unitsAttempted(accounts, []string{"acm", "service-quotas"}, granted)
	})
	wantGranted := stable(estateWant)
	grantedComplete := sampleUntil(t, reliabilityGuard, func() bool {
		missingWant, _, _ := matchIssues(wantGranted, api.issues(t).Items)
		return len(missingWant) == 0
	})
	// The rules assessed for the first time in several accounts give one
	// first-read message, held until every account has assessed them
	// (FirstReadSettle); two more evaluations send nothing more.
	summarized := sampleUntil(t, reliabilityGuard, func() bool { return len(kindsOf(s.lark.messages()[oldLark:]).summaries) >= 1 })
	marks := s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 2, "two evaluations after the grant's first-read message")
	grantedAnswer := api.issues(t)
	grantedMissing, _, grantedMatched := matchIssues(wantGranted, grantedAnswer.Items)
	grantedMessages := kindsOf(s.lark.messages()[oldLark:])
	if !grantedComplete || len(grantedMissing) > 0 {
		fail("after the grant the list lacks %v", grantedMissing)
	}
	if rows := notAssessedOf(grantedAnswer); len(rows) > 0 {
		fail("after the grant reliability rules still read not assessed: %v", rows)
	}
	if !summarized || len(grantedMessages.summaries) != 1 {
		fail("the grant sent %d first-read messages, want 1: %.900q", len(grantedMessages.summaries), grantedMessages.summaries)
	}
	if len(grantedMessages.singles) > 0 || len(grantedMessages.digests) > 0 || s.pages.count() != oldPages {
		fail("the grant sent %d alerts, %d digests, %d pages; the rules assessed for the first time must send only a first-read summary",
			len(grantedMessages.singles), len(grantedMessages.digests), s.pages.count()-oldPages)
	}
	keep := map[string]string{}
	for index, item := range grantedMatched {
		if rule := wantGranted[index].rule; rule == "certificate-expiring" || rule == "quota-near-limit" || rule == "eks-insight-error" {
			keep[item.ID] = item.String()
		}
	}
	s.out.put("granted", map[string]any{"missing": fmt.Sprint(grantedMissing), "summaries": grantedMessages.summaries, "summary_count": len(grantedMessages.summaries), "failures": failures,
		"granted_at": granted, "message_times": s.lark.arrivals(), "episodes": s.db.episodeRows(),
		"singles": grantedMessages.singles, "pages": s.pages.count() - oldPages, "kept": keep, "denial_lines": denialLines(server, logFrom)})

}

// TestAWSReliabilityReadsRevoked connects the estate with the current
// reader policy, waits for the stable issues and the first-read summary,
// then takes the reliability reads' actions away and restarts the server.
// The certificate, quota and insight issues stay open (never resolved) and
// read not assessed with the actions to add; nothing is sent (they are
// medium, so no coverage notice); each denial is logged at most once per
// unit per process.
func TestAWSReliabilityReadsRevoked(t *testing.T) {
	s := newReliabilitySetup(t, "reads-revoked")
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	front := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	t.Cleanup(front.server.Close)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	accounts := fakeaws.EstateAccounts()
	var password string
	var failures []string
	fail := func(format string, args ...any) {
		failures = append(failures, fmt.Sprintf(format, args...))
		t.Errorf(format, args...)
	}
	stable := func(want []wantIssue, skip ...string) []wantIssue {
		var out []wantIssue
		for _, w := range want {
			if !w.transient && !slices.Contains(skip, w.rule) && w.rule != "rds-database-event" {
				out = append(out, w)
			}
		}
		return out
	}

	api := s.start(server, front, &password)
	for _, account := range accounts {
		api.connectIn(t, account, estateNames[account], fakeaws.EstateHomeRegion)
	}
	wantFull := stable(estateWant)
	var matched map[int]listedIssue
	if !sampleUntil(t, confirmGuard, func() bool {
		var missingWant []wantIssue
		missingWant, _, matched = matchIssues(wantFull, api.issues(t).Items)
		return len(missingWant) == 0 && len(kindsOf(s.lark.messages()).summaries) == 1
	}) {
		t.Fatalf("the stable issues and the first-read summary did not come within %s: %d first-read summaries, messages %q, episodes %v",
			confirmGuard, len(kindsOf(s.lark.messages()).summaries), s.lark.arrivals(), s.db.episodeRows())
	}
	keep := map[string]string{}
	for index, item := range matched {
		if rule := wantFull[index].rule; rule == "certificate-expiring" || rule == "quota-near-limit" || rule == "eks-insight-error" {
			keep[item.ID] = item.String()
		}
	}
	marks := s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 1, "one more evaluation of every account")

	// The reliability reads' actions taken away; a restart reads them again.
	server.stop()
	front.deny(reliabilityReadsDenied...)
	revoked := time.Now().UTC()
	logFrom := server.logSize()
	revokedLark, revokedPages := len(s.lark.messages()), s.pages.count()
	api = s.start(server, front, &password)
	waitFor(t, "the reliability reads after the revoke", reliabilityGuard, func() bool {
		return s.db.unitsAttempted(accounts, []string{"acm", "service-quotas", "eks-insights"}, revoked)
	})
	marks = s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 2, "two evaluations after the revoke")
	revokedAnswer := api.issues(t)
	revokedRows := notAssessedOf(revokedAnswer)
	revokedDenials := denialLines(server, logFrom)
	resolvedEvents := s.db.texts(`SELECT issue_id || ' ' || kind || ' ' || detail FROM aws_issue_events WHERE kind IN ('resolved', 'regressed') ORDER BY at`)
	var kept []string
	for id, text := range keep {
		var state, confirm string
		if err := s.db.db.QueryRow(`SELECT state, confirm FROM aws_issues WHERE id = $1`, id).Scan(&state, &confirm); err != nil {
			fail("issue %s: %v", id, err)
			continue
		}
		kept = append(kept, text+" -> "+state+"/"+confirm+" events: "+strings.Join(s.db.eventDetails(id, "reread"), "; "))
		if state != "open" {
			fail("after the revoke %s is %s, want still open", text, state)
		}
	}
	sort.Strings(kept)
	if len(keep) != 3 {
		fail("kept %d issues across the revoke (%v), want the certificate, quota and insight issues", len(keep), keep)
	}
	if len(resolvedEvents) > 0 {
		fail("issues resolved or regressed: %v", resolvedEvents)
	}
	if fresh := s.lark.messages()[revokedLark:]; len(fresh) > 0 || s.pages.count() != revokedPages {
		fail("the revoke sent %d channel messages and %d pages: %.600q", len(fresh), s.pages.count()-revokedPages, fresh)
	}
	for _, want := range []string{
		fakeaws.EstateWorkloads + " certificate-expiring " + fakeaws.EstateHomeRegion + " add=acm:DescribeCertificate,acm:ListCertificates",
		fakeaws.EstateHub + " quota-near-limit " + fakeaws.EstateHomeRegion + " add=servicequotas:GetServiceQuota",
		fakeaws.EstateWorkloads + " eks-insight-error " + fakeaws.EstateHomeRegion + " add=eks:DescribeInsight,eks:ListInsights",
	} {
		if !slices.Contains(revokedRows, want) {
			fail("after the revoke the not-assessed rows lack %q: %v", want, revokedRows)
		}
	}
	for key, n := range revokedDenials {
		if n > 1 {
			fail("after the revoke %q was logged %d times in one process", key, n)
		}
	}
	_, revokedRefused := front.counts()
	s.out.put("revoked", map[string]any{"denied": reliabilityReadsDenied, "not_assessed": revokedRows, "denial_lines": revokedDenials,
		"kept": kept, "resolved_events": resolvedEvents, "refused_total": revokedRefused, "evaluations": s.gate.evaluations(server.name, accounts),
		"messages": len(s.lark.messages()) - revokedLark, "pages": s.pages.count() - revokedPages, "failures": failures})
}

// TestAWSReliabilityDatabaseRestartCause connects three accounts whose
// database versus-db is a member of the Aurora cluster orders-aurora. After
// the first read, each account's RDS events show versus-db restarted 58
// minutes ago. In the first account CloudTrail holds a user's
// RebootDBCluster two minutes before: planned, no issue. The second has no
// such call: one high issue, alerted and paged. The third account's
// CloudTrail is denied: one medium "cause not proven" issue, never alerted
// or paged.
func TestAWSReliabilityDatabaseRestartCause(t *testing.T) {
	s := newReliabilitySetup(t, "rds-cause")
	// A quiet world has no hot health unit, and the evaluator runs only
	// after a collector write: a 30 s health cadence (a documented
	// setting) keeps evaluations about a minute apart.
	s.health = "30s"
	s.out.put("health_interval", s.health)
	const (
		planned  = "111122223333" // us-east-1, the reboot in its trail
		denied   = "444455556666" // eu-west-1, LookupEvents denied
		unproven = "777788889999" // ap-southeast-1, no planned cause
	)
	regions := map[string]string{planned: "us-east-1", denied: "eu-west-1", unproven: "ap-southeast-1"}
	accounts := []string{planned, denied, unproven}
	fake, err := fakeaws.NewServer(fakeaws.ScenarioChangesCloudTrailDenied)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	fake.SetDBCluster("orders-aurora", "")
	front := newEstateFront(fake, fakeaws.ScenarioChangesCloudTrailDenied)
	t.Cleanup(front.server.Close)
	anchor := time.Now().UTC().Truncate(time.Second)
	plan := &databaseRestart{cluster: "orders-aurora", rebootIn: planned, reboot: anchor.Add(-60 * time.Minute), at: anchor.Add(-58 * time.Minute)}
	front.setRestart(plan)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	var password string
	started := time.Now().UTC()
	api := s.start(server, front, &password)
	for _, account := range accounts {
		api.connectIn(t, account, "db-"+account, regions[account])
	}
	waitFor(t, "the first database event and change reads", reliabilityGuard, func() bool {
		return s.db.unitsAttempted(accounts, []string{"rds-events", "rds", "cloudtrail"}, started)
	})
	marks := s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 2, "two evaluations after the first read")
	baseline := s.db.issueRows("rds-database-event")
	baseLark, basePages := len(s.lark.messages()), s.pages.count()

	// RDS now shows the restart; a restart of the server reads every unit
	// again at once.
	server.stop()
	front.restarting()
	restarted := time.Now().UTC()
	api = s.start(server, front, &password)
	waitFor(t, "the database event reads after the restart", reliabilityGuard, func() bool {
		return s.db.unitsAttempted(accounts, []string{"rds-events"}, restarted)
	})
	marks = s.gate.evaluations(server.name, accounts)
	waitEvaluations(t, s.gate, server.name, marks, 2, "two evaluations after the restart was read")
	byAccount := map[string][]listedIssue{}
	for _, item := range api.issues(t).Items {
		if item.Rule == "rds-database-event" {
			byAccount[item.Account] = append(byAccount[item.Account], item)
		}
	}
	fresh := s.lark.messages()[baseLark:]
	rows := s.db.issueRows("rds-database-event")
	var events []string
	for _, row := range rows {
		events = append(events, s.db.eventLog(row.id)...)
	}
	units := s.db.unitRows([]string{"rds-events", "cloudtrail"})
	s.out.put("rds_cause", map[string]any{"anchor": anchor, "reboot": plan.reboot, "restart": plan.at, "baseline_rows": len(baseline),
		"by_account": fmt.Sprint(byAccount), "new_messages": fresh, "new_pages": s.pages.count() - basePages, "events": events, "units": units})

	if len(baseline) != 0 {
		t.Errorf("before the restart events, database issues: %+v", baseline)
	}
	if got := byAccount[planned]; len(got) != 0 {
		t.Errorf("a restart after a user's RebootDBCluster opened %v; want no issue", got)
	}
	if got := byAccount[unproven]; len(got) != 1 || got[0].Severity != "high" || !strings.Contains(got[0].Title, "restarted with no planned cause") {
		t.Errorf("the restart with no planned cause: %v; want one high issue", got)
	}
	if got := byAccount[denied]; len(got) != 1 || got[0].Severity != "medium" || !strings.Contains(got[0].Title, "cause not proven") {
		t.Errorf("the restart with CloudTrail denied: %v; want one medium cause-not-proven issue", got)
	}
	// High and critical issues page on-call (pkg/services/aws_issue_alert.go):
	// the high one pages once, the medium one never.
	if len(fresh) != 1 || !strings.Contains(fresh[0], "versus-db") || strings.Contains(fresh[0], "not proven") || s.pages.count()-basePages != 1 {
		t.Errorf("after the restart events: %d channel messages, %d pages; want one alert and one page, both for the high issue: %.800q",
			len(fresh), s.pages.count()-basePages, fresh)
	}
	for _, row := range rows {
		if row.org == s.org && row.severity == "medium" && s.db.events(row.id, "alerted") != 0 {
			t.Errorf("the medium issue %s was alerted: %v", row.id, s.db.eventLog(row.id))
		}
	}
}

// TestAWSEstateReadsCostADay collects the estate for a day of compressed
// time in this process, on the default cadences, into the server's
// Postgres database, then starts the server on that database and reads
// its Settings cost card: each reliability and exposure read is its own
// line with calls, the lines agree with the call ledger, and nothing in
// the day read CloudWatch metric data.
func TestAWSEstateReadsCostADay(t *testing.T) {
	s := newReliabilitySetup(t, "cost-day")
	if s.licence != "" {
		t.Skip("the day is collected under the default organization")
	}
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: s.dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	ledger, ok := storage.AWSCallCountsOf(provider)
	if !ok {
		t.Fatal("the Postgres provider keeps no call ledger")
	}
	now := time.Now().UTC()
	start := now.Truncate(time.Hour).Add(-23 * time.Hour)
	clock := &dayClock{now: start}
	fake, err := fakeaws.NewServer(fakeaws.ScenarioEstateHubSpoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	fake.SetClock(clock.Now)
	scope := tenancy.DefaultOrgScope()
	store := snapshot.New(provider, scope, snapshot.WithClock(clock.Now))
	limiter := limit.NewManager(1000)
	limiter.Lane(limit.CloudTrailLane, 1000)
	collector := collect.New(store, limiter, collect.WithHTTPClient(fake.HTTPClient()), collect.WithClock(clock.Now),
		collect.WithSleep(func(context.Context, time.Duration) error { return nil }),
		collect.WithOptions(func() collect.Options { return collect.Options{CallBudgets: collect.DefaultCallBudgets()} }),
		collect.WithCallLedger(func(ctx context.Context, counts []storage.AWSCallCount) error {
			return ledger.AddAWSCallCounts(ctx, scope, counts)
		}))
	var targets []collect.Target
	for _, account := range fakeaws.EstateAccounts() {
		targets = append(targets, collect.Target{AccountID: account, Regions: []string{fakeaws.EstateHomeRegion},
			Credentials: credentials.NewStaticCredentialsProvider("AKIDESTATE", "estate-secret", "session-"+account)})
	}
	scheduler := collect.NewScheduler(collector, func(context.Context) []collect.Target { return targets },
		func() collect.Intervals { return collect.Intervals{} }, nil, collect.WithSchedulerClock(clock.Now))
	simulated := time.Now()
	for !clock.Now().After(now) {
		scheduler.RunDue(context.Background())
		clock.Advance(time.Minute)
	}
	took := time.Since(simulated)

	// The ledger as stored, per account and named read.
	stored := map[string]int64{}
	rows, err := s.db.db.Query(`SELECT account_id, source, sum(calls) FROM aws_call_counts WHERE org_id = 'default' AND hour >= $1 GROUP BY 1, 2`, now.Add(-24*time.Hour).Truncate(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for rows.Next() {
		var account, source string
		var calls int64
		if err := rows.Scan(&account, &source, &calls); err != nil {
			t.Fatal(err)
		}
		stored[account+" "+source] = calls
		total += calls
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()

	fronted := newEstateFront(fake, fakeaws.ScenarioEstateHubSpoke)
	t.Cleanup(fronted.server.Close)
	server := newReplica(t, s.root, "server", nil)
	t.Cleanup(server.stop)
	var password string
	api := s.start(server, fronted, &password, fakeaws.EstateAccounts()...)
	cost := api.do(http.MethodGet, "/api/admin/aws/settings/cost", "")
	var doc struct {
		Calls24h        int64 `json:"calls_24h"`
		ByAccountSource []struct {
			Account string `json:"account"`
			Source  string `json:"source"`
			Calls   int64  `json:"calls"`
		} `json:"by_account_source"`
		Reads []struct {
			Account string `json:"account"`
			Read    string `json:"read"`
			Source  string `json:"source"`
			Calls   int64  `json:"calls"`
		} `json:"reads"`
		Budgets []struct {
			Source string `json:"source"`
			Limit  int64  `json:"limit"`
			Used   int64  `json:"used"`
		} `json:"budgets"`
	}
	_ = json.Unmarshal(cost.body, &doc)
	// The credential report's budget source, by account, on the card and
	// in the ledger.
	reportCard, reportLedger := map[string]int64{}, map[string]int64{}
	for _, row := range doc.ByAccountSource {
		if row.Source == collect.SourceCredentialReport {
			reportCard[row.Account] += row.Calls
		}
	}
	for key, calls := range stored {
		account, source, _ := strings.Cut(key, " ")
		if collect.SourceOf(source) == collect.SourceCredentialReport {
			reportLedger[account] += calls
		}
	}
	var reportBudget any
	for _, budget := range doc.Budgets {
		if budget.Source == collect.SourceCredentialReport {
			reportBudget = budget
		}
	}
	byRead := map[string]int64{}
	lines := map[string]int64{}
	var disagree []string
	for _, line := range doc.Reads {
		byRead[line.Read] += line.Calls
		lines[line.Account+" "+line.Read] = line.Calls
		if want := stored[line.Account+" "+checkServices[line.Read]]; want != line.Calls {
			disagree = append(disagree, fmt.Sprintf("%s %s: card %d, ledger %d", line.Account, line.Read, line.Calls, want))
		}
	}
	for key, calls := range stored {
		account, source, _ := strings.Cut(key, " ")
		for read, service := range checkServices {
			if service == source && calls > 0 && lines[account+" "+read] == 0 {
				disagree = append(disagree, fmt.Sprintf("%s %s: ledger %d, no card line", account, read, calls))
			}
		}
	}
	sort.Strings(disagree)
	metric := map[string]int64{}
	for _, operation := range []string{"GetMetricData", "GetMetricStatistics"} {
		if n := fake.OperationCount(operation); n > 0 {
			metric[operation] = n
		}
	}
	for key, n := range fronted.metricReads() {
		metric["server "+key] = n
	}
	s.out.put("cost_day", map[string]any{"simulated_from": start, "simulated_to": now, "simulation_seconds": took.Seconds(),
		"fake_requests": fake.TotalRequests(), "ledger_calls": total, "ledger": stored, "card_status": cost.status, "card_calls_24h": doc.Calls24h,
		"card_reads": lines, "card_by_read": byRead, "disagree": disagree, "metric_reads": metric,
		"credential_report_card": reportCard, "credential_report_ledger": reportLedger, "credential_report_budget": reportBudget})
	if fmt.Sprint(reportCard) != fmt.Sprint(reportLedger) || len(reportLedger) != len(fakeaws.EstateAccounts()) {
		t.Errorf("the credential report source: card %v, ledger %v; want equal, every account", reportCard, reportLedger)
	}
	if reportBudget == nil {
		t.Errorf("the cost card has no credential report budget: %+v", doc.Budgets)
	}

	if cost.status != http.StatusOK {
		t.Fatalf("cost card = %d %.300s", cost.status, cost.body)
	}
	for read := range checkServices {
		if byRead[read] <= 0 {
			t.Errorf("after a day the cost card shows no calls for the %s read: %v", read, byRead)
		}
	}
	if len(disagree) > 0 {
		t.Errorf("the cost card and the ledger disagree: %v", disagree)
	}
	if doc.Calls24h <= 0 || doc.Calls24h > total {
		t.Errorf("the card's calls of the last 24 hours, %d, do not fit the %d calls of the simulated day", doc.Calls24h, total)
	}
	if len(metric) > 0 {
		t.Errorf("a day of collection read CloudWatch metric data: %v", metric)
	}

	// Cost per cycle stays flat: every source's calls by hour of the day.
	// The second half of the day, past the first read, costs no more than
	// the first, and no hour of the findings reads (hourly, where the
	// service is on) after the first costs more than the first hour of
	// them did.
	byHour := map[string][]int64{}
	hourRows, err := s.db.db.Query(`SELECT source, hour, sum(calls) FROM aws_call_counts WHERE org_id = 'default' AND hour >= $1 GROUP BY 1, 2 ORDER BY 1, 2`, start)
	if err != nil {
		t.Fatal(err)
	}
	for hourRows.Next() {
		var source string
		var hour time.Time
		var calls int64
		if err := hourRows.Scan(&source, &hour, &calls); err != nil {
			t.Fatal(err)
		}
		index := int(hour.Sub(start) / time.Hour)
		if index < 0 || index > 23 {
			continue
		}
		if byHour[source] == nil {
			byHour[source] = make([]int64, 24)
		}
		byHour[source][index] += calls
	}
	if err := hourRows.Err(); err != nil {
		t.Fatal(err)
	}
	hourRows.Close()
	var firstHalf, secondHalf int64
	var growing []string
	for source, series := range byHour {
		for index, calls := range series {
			if index < 12 {
				firstHalf += calls
			} else {
				secondHalf += calls
			}
		}
		if strings.Contains(source, "guardduty") || strings.Contains(source, "inspector") || strings.Contains(source, "access-analyzer") {
			for index := 2; index < len(series); index++ {
				if series[index] > series[1] {
					growing = append(growing, fmt.Sprintf("%s hour %d: %d calls, hour 1: %d", source, index, series[index], series[1]))
				}
			}
		}
	}
	s.out.put("cost_by_hour", map[string]any{"start": start, "by_source": byHour, "first_half": firstHalf, "second_half": secondHalf, "growing": growing})
	if secondHalf > firstHalf {
		t.Errorf("the second half of the day cost %d calls, more than the first half's %d: %v", secondHalf, firstHalf, byHour)
	}
	if len(growing) > 0 {
		t.Errorf("the findings reads cost more per hour as the day went on: %v", growing)
	}
}

// dayClock is the compressed time of the simulated day.
type dayClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *dayClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *dayClock) Advance(step time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(step)
}
