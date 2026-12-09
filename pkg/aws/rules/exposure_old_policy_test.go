package rules

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// oldExposurePolicy answers s3:GetBucketAcl, apigateway:GET and
// lambda:ListFunctionUrlConfigs as AWS answers a reader whose policy
// predates them, while on is set.
type oldExposurePolicy struct {
	next http.RoundTripper
	on   atomic.Bool
}

func (policy *oldExposurePolicy) RoundTrip(request *http.Request) (*http.Response, error) {
	if !policy.on.Load() {
		return policy.next.RoundTrip(request)
	}
	if request.URL.Query().Has("acl") {
		return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Request: request, Header: http.Header{"Content-Type": {"application/xml"}},
			Body: io.NopCloser(strings.NewReader(`<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`))}, nil
	}
	lambdaURLs := strings.HasPrefix(request.URL.Host, "lambda.") && strings.HasSuffix(request.URL.Path, "/urls")
	if strings.HasPrefix(request.URL.Host, "apigateway.") || lambdaURLs {
		return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Request: request,
			Header: http.Header{"Content-Type": {"application/json"}, "X-Amzn-Errortype": {"AccessDeniedException"}},
			Body:   io.NopCloser(strings.NewReader(`{"message":"User is not authorized to perform this action"}`))}, nil
	}
	return policy.next.RoundTrip(request)
}

// An install whose reader policy predates the bucket ACL, API Gateway and
// function URL reads: the three rules read "not assessed" with the
// permission to add, raise nothing, and an issue the new policy found is
// not cleared once the policy is narrowed again; three runs log each
// denied unit once, not once per run.
//
// The data account's scratch bucket, public only through its ACL, is the
// bucket the ACL denial hides.
func TestOldReaderPolicyExposureReads(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioEstateHubSpoke)
	fake.SetClock(func() time.Time { return estateNow })
	policy := &oldExposurePolicy{next: fake.HTTPClient().Transport}
	logs := &logLines{}
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return estateNow }))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(&http.Client{Transport: policy}), collect.WithRetries(0),
		collect.WithClock(func() time.Time { return estateNow }), collect.WithLogger(func(format string, args ...any) { logs.logf(fmt.Sprintf(format, args...)) }),
		collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	syncAll := func() {
		t.Helper()
		for _, account := range fakeaws.EstateAccounts() {
			target := collect.Target{AccountID: account, Regions: []string{fakeaws.EstateHomeRegion},
				Credentials: credentials.NewStaticCredentialsProvider("AKIDESTATE", "estate-secret", "session-"+account)}
			if _, err := collector.Sync(context.Background(), target); err != nil {
				t.Fatalf("sync %s: %v", account, err)
			}
		}
	}
	viewOfAccount := func(account string) issues.View {
		t.Helper()
		view, err := issues.NewSnapshotSource(store).View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	wants := map[issues.Rule][]string{
		publicBucket{}:    {"s3:GetBucketAcl"},
		apiOpen{}:         {"apigateway:GET"},
		functionURLOpen{}: {"lambda:ListFunctionUrlConfigs"},
	}

	// A fresh install under the old policy.
	policy.on.Store(true)
	for range 3 {
		syncAll()
	}
	for _, account := range fakeaws.EstateAccounts() {
		view := viewOfAccount(account)
		for rule, add := range wants {
			if rule.ID() == "public-bucket" && account != fakeaws.EstateData {
				// The other accounts' buckets all ignore public ACLs, so
				// their ACLs are never asked for.
				continue
			}
			assessed := issues.AssessWhere(rule, view, fakeaws.EstateHomeRegion)
			if assessed.Assessment != issues.AssessNotAssessed || !containsAll(assessed.Add, add) {
				t.Errorf("%s %s under the old policy: %s, add %v; want not assessed, add %v", account, rule.ID(), assessed.Assessment, assessed.Add, add)
			}
			if findings := rule.Evaluate(view); len(findings) != 0 {
				t.Errorf("%s %s under the old policy raised %+v", account, rule.ID(), findings)
			}
		}
	}
	// A denied unit (the API inventory and the API authorization read, in
	// each account) logs once over the three runs; the ACL and function
	// URL denials are detail reads inside units that commit, which log
	// nothing.
	logs.mu.Lock()
	defer logs.mu.Unlock()
	seen := map[string]int{}
	for _, line := range logs.lines {
		if strings.Contains(line, "failed code=") {
			seen[line]++
			if strings.Contains(line, "service=lambda") || strings.Contains(line, "service=s3") {
				t.Errorf("a denied detail read logged %q", line)
			}
		}
	}
	for line, count := range seen {
		if count != 1 {
			t.Errorf("three runs logged %q %d times; want once", line, count)
		}
	}
}

// An install that read with the new policy and then lost the three
// permissions: the API issue it found is neither raised again nor cleared,
// since the rule reads "not assessed" until the permission is back.
func TestNarrowedPolicyClearsNothing(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioEstateHubSpoke)
	fake.SetClock(func() time.Time { return estateNow })
	policy := &oldExposurePolicy{next: fake.HTTPClient().Transport}
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return estateNow }))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(&http.Client{Transport: policy}), collect.WithRetries(0),
		collect.WithClock(func() time.Time { return estateNow }), collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	target := collect.Target{AccountID: fakeaws.EstateWorkloads, Regions: []string{fakeaws.EstateHomeRegion},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDESTATE", "estate-secret", "session-"+fakeaws.EstateWorkloads)}
	assess := func() (issues.Assessed, int) {
		t.Helper()
		if _, err := collector.Sync(context.Background(), target); err != nil {
			t.Fatal(err)
		}
		view, err := issues.NewSnapshotSource(store).View(context.Background(), fakeaws.EstateWorkloads)
		if err != nil {
			t.Fatal(err)
		}
		return issues.AssessWhere(apiOpen{}, view, fakeaws.EstateHomeRegion), len(apiOpen{}.Evaluate(view))
	}
	if assessed, found := assess(); assessed.Assessment != issues.AssessComplete || found != 1 {
		t.Fatalf("with the new policy the API rule is %s with %d findings; want complete with the open API", assessed.Assessment, found)
	}
	policy.on.Store(true)
	if assessed, _ := assess(); assessed.Assessment != issues.AssessNotAssessed || !containsAll(assessed.Add, []string{"apigateway:GET"}) {
		t.Fatalf("after the policy lost apigateway:GET the API rule is %s, add %v; want not assessed, add apigateway:GET", assessed.Assessment, assessed.Add)
	}
}

func containsAll(have, want []string) bool {
	for _, item := range want {
		found := false
		for _, held := range have {
			found = found || held == item
		}
		if !found {
			return false
		}
	}
	return true
}
