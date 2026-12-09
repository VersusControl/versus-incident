package rules

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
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

// waveOnePolicy answers every GuardDuty, Inspector and Access Analyzer
// call as AWS answers a reader role whose policy predates those reads.
type waveOnePolicy struct{ next http.RoundTripper }

func (policy waveOnePolicy) RoundTrip(request *http.Request) (*http.Response, error) {
	for _, prefix := range []string{"guardduty.", "inspector2.", "access-analyzer."} {
		if strings.HasPrefix(request.URL.Host, prefix) {
			return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Request: request,
				Header: http.Header{"Content-Type": {"application/json"}, "X-Amzn-Errortype": {"AccessDeniedException"}},
				Body:   io.NopCloser(strings.NewReader(`{"message":"User is not authorized to perform this action"}`))}, nil
		}
	}
	return policy.next.RoundTrip(request)
}

// An install whose reader policy predates the imported findings reads
// reads each findings rule as not assessed, naming the actions to add;
// it raises nothing and clears nothing, and three runs log each denial
// once, not once a run.
func TestFindingsRulesUnderTheWaveOnePolicy(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioEstateHubSpoke)
	fake.SetClock(func() time.Time { return estateNow })
	logs := &logLines{}
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return estateNow }))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(&http.Client{Transport: waveOnePolicy{next: fake.HTTPClient().Transport}}),
		collect.WithRetries(0), collect.WithClock(func() time.Time { return estateNow }), collect.WithLogger(logs.logf),
		collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	for range 3 {
		for _, account := range fakeaws.EstateAccounts() {
			target := collect.Target{AccountID: account, Regions: []string{fakeaws.EstateHomeRegion},
				Credentials: credentials.NewStaticCredentialsProvider("AKIDESTATE", "estate-secret", "session-"+account)}
			if _, err := collector.Sync(context.Background(), target, collect.KindInventory); err != nil {
				t.Fatal(err)
			}
		}
	}
	source := estateSource(store)
	for _, account := range fakeaws.EstateAccounts() {
		view, err := source.View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		for rule, want := range map[issues.Rule]string{
			guardDutyFinding{}:       "guardduty:ListDetectors",
			exploitedVulnerability{}: "inspector2:BatchGetAccountStatus",
			externalAccess{}:         "access-analyzer:ListAnalyzers",
		} {
			assessed := issues.AssessWhere(rule, view, fakeaws.EstateHomeRegion)
			if assessed.Assessment != issues.AssessNotAssessed || !slices.Contains(assessed.Add, want) {
				t.Errorf("%s %s under the wave-one policy: %s, add %v; want not assessed, add %s", account, rule.ID(), assessed.Assessment, assessed.Add, want)
			}
			if findings := rule.Evaluate(view); len(findings) != 0 {
				t.Errorf("%s %s under the wave-one policy found %+v", account, rule.ID(), findings)
			}
		}
	}
	denials := 0
	logs.mu.Lock()
	for _, line := range logs.lines {
		if strings.Contains(line, "failed code=") {
			denials++
		}
	}
	logs.mu.Unlock()
	if want := 3 * len(fakeaws.EstateAccounts()); denials != want {
		t.Fatalf("three runs logged %d denials; want one per unit (%d)", denials, want)
	}
}
