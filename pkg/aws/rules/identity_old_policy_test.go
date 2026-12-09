package rules

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/graph"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// oldIdentityPolicy answers iam:GetCredentialReport and
// iam:GenerateCredentialReport as AWS answers a reader whose policy
// predates them (the documented reader policy before the credential
// report), while on is set. Everything else the slice reads (role use
// through iam:GetRole and iam:List*, volumes through ec2:Describe*) that
// policy already granted.
type oldIdentityPolicy struct {
	next http.RoundTripper
	on   atomic.Bool
}

func (policy *oldIdentityPolicy) RoundTrip(request *http.Request) (*http.Response, error) {
	if !policy.on.Load() || !strings.HasPrefix(request.URL.Host, "iam.") || request.Body == nil {
		return policy.next.RoundTrip(request)
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	form, _ := url.ParseQuery(string(body))
	if action := form.Get("Action"); action == "GetCredentialReport" || action == "GenerateCredentialReport" {
		return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Request: request, Header: http.Header{"Content-Type": {"text/xml"}},
			Body: io.NopCloser(strings.NewReader(`<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>User is not authorized to perform: iam:` +
				action + `</Message></Error><RequestId>0</RequestId></ErrorResponse>`))}, nil
	}
	return policy.next.RoundTrip(request)
}

// An install whose reader policy predates the credential report: the three
// credential rules read "not assessed, add iam:GetCredentialReport" in
// every account and raise nothing; the role and volume rules, whose reads
// the old policy already granted, read in full; three runs log each
// account's denied report once. Then an install that found an old key with
// the new policy and lost the permission: the issue's rule is not assessed,
// so it is neither raised again nor cleared.
func TestOldReaderPolicyIdentityReads(t *testing.T) {
	// Each sync runs an hour after the last, so a line logged once over
	// three runs is one line for three real attempts.
	var mu sync.Mutex
	now := estateNow
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	fake := fakeaws.New(t, fakeaws.ScenarioEstateHubSpoke)
	fake.SetClock(clock)
	policy := &oldIdentityPolicy{next: fake.HTTPClient().Transport}
	logs := &logLines{}
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(clock))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(&http.Client{Transport: policy}), collect.WithRetries(0),
		collect.WithClock(clock), collect.WithLogger(func(format string, args ...any) { logs.logf(fmt.Sprintf(format, args...)) }),
		collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	syncAll := func() {
		t.Helper()
		mu.Lock()
		now = now.Add(time.Hour)
		mu.Unlock()
		for _, account := range fakeaws.EstateAccounts() {
			target := collect.Target{AccountID: account, Regions: []string{fakeaws.EstateHomeRegion},
				Credentials: credentials.NewStaticCredentialsProvider("AKIDESTATE", "estate-secret", "session-"+account)}
			if _, err := collector.Sync(context.Background(), target); err != nil {
				t.Fatalf("sync %s: %v", account, err)
			}
		}
	}
	source := estateSource(store, graph.Label{AccountID: fakeaws.EstateSecurityTooling, Label: graph.LabelKnown})
	credentialRules := []issues.Rule{oldKeyInUse{}, rootUse{}, consoleWithoutMFA{}}

	policy.on.Store(true)
	for range 3 {
		syncAll()
	}
	for _, account := range fakeaws.EstateAccounts() {
		view, err := source.View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		for _, rule := range credentialRules {
			assessed := issues.AssessWhere(rule, view, "")
			if assessed.Assessment != issues.AssessNotAssessed || strings.Join(assessed.Add, ",") != "iam:GetCredentialReport" {
				t.Errorf("%s %s under the old policy: %s, add %v; want not assessed, add iam:GetCredentialReport", account, rule.ID(), assessed.Assessment, assessed.Add)
			}
			if findings := rule.Evaluate(view); len(findings) != 0 {
				t.Errorf("%s %s under the old policy raised %+v", account, rule.ID(), findings)
			}
		}
		for _, rule := range []issues.Rule{unknownAccountTrust{}, ciTrustUnpinned{}, detachedVolumes{}} {
			if assessed := issues.AssessWhere(rule, view, fakeaws.EstateHomeRegion); assessed.Assessment != issues.AssessComplete {
				t.Errorf("%s %s under the old policy: %s, missing %v; want complete", account, rule.ID(), assessed.Assessment, assessed.Missing)
			}
		}
	}
	logs.mu.Lock()
	reportLines := 0
	for _, line := range logs.lines {
		if strings.Contains(line, "service=credential-report") {
			reportLines++
		}
	}
	logs.mu.Unlock()
	if reportLines != len(fakeaws.EstateAccounts()) {
		t.Errorf("three runs logged %d credential report lines; want one per account", reportLines)
	}

	// The new policy finds the workloads account's old keys; narrowing it
	// again leaves the rule not assessed over the keys it last read.
	policy.on.Store(false)
	syncAll()
	view, err := source.View(context.Background(), fakeaws.EstateWorkloads)
	if err != nil {
		t.Fatal(err)
	}
	if assessed, found := issues.AssessWhere(oldKeyInUse{}, view, ""), len(oldKeyInUse{}.Evaluate(view)); assessed.Assessment != issues.AssessComplete || found != 2 {
		t.Fatalf("with the new policy: %s with %d old keys; want complete with 2", assessed.Assessment, found)
	}
	policy.on.Store(true)
	syncAll()
	view, err = source.View(context.Background(), fakeaws.EstateWorkloads)
	if err != nil {
		t.Fatal(err)
	}
	if assessed := issues.AssessWhere(oldKeyInUse{}, view, ""); assessed.Assessment != issues.AssessNotAssessed ||
		strings.Join(assessed.Add, ",") != "iam:GetCredentialReport" {
		t.Fatalf("after the policy lost iam:GetCredentialReport: %s, add %v; want not assessed, add iam:GetCredentialReport", assessed.Assessment, assessed.Add)
	}
}
