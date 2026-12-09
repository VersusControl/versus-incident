package rules

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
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

// noInsights answers the EKS insight calls as AWS answers a reader role
// whose policy allows eks:ListClusters and eks:DescribeCluster but predates
// eks:ListInsights and eks:DescribeInsight.
type noInsights struct{ next http.RoundTripper }

func (policy noInsights) RoundTrip(request *http.Request) (*http.Response, error) {
	if strings.HasPrefix(request.URL.Host, "eks.") && strings.Contains(request.URL.Path, "/insights") {
		action := "eks:ListInsights"
		if request.Method == http.MethodGet {
			action = "eks:DescribeInsight"
		}
		body := `{"message":"User: arn:aws:sts::` + fakeaws.EstateWorkloads + `:assumed-role/versus-reader/versus is not authorized to perform: ` +
			action + ` on resource: ` + request.URL.Path + `"}`
		return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Request: request,
			Header: http.Header{"Content-Type": {"application/json"}, "X-Amzn-Errortype": {"AccessDeniedException:"}},
			Body:   io.NopCloser(strings.NewReader(body))}, nil
	}
	return policy.next.RoundTrip(request)
}

// fullLines keeps each log line with its values.
type fullLines struct {
	mu    sync.Mutex
	lines []string
}

func (logs *fullLines) logf(format string, args ...any) {
	logs.mu.Lock()
	defer logs.mu.Unlock()
	logs.lines = append(logs.lines, fmt.Sprintf(format, args...))
}

// An install whose reader policy predates the insight reads, on the estate
// with its workloads cluster in error: the insight rule reads not assessed
// in the Region, names both insight actions to add (the denied list stops
// the read before the describe is tried), raises nothing, resolves
// nothing it found before, every other rule still reads, and three runs log
// the denial at most once per account.
func TestEstateOldPolicyWithoutInsights(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioEstateHubSpoke)
	fake.SetClock(func() time.Time { return estateNow })
	client := &http.Client{Transport: noInsights{next: fake.HTTPClient().Transport}}
	logs := &fullLines{}
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(func() time.Time { return estateNow }))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(client), collect.WithRetries(0),
		collect.WithClock(func() time.Time { return estateNow }), collect.WithLogger(logs.logf),
		collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	for range 3 {
		for _, account := range fakeaws.EstateAccounts() {
			target := collect.Target{AccountID: account, Regions: []string{fakeaws.EstateHomeRegion},
				Credentials: credentials.NewStaticCredentialsProvider("AKIDESTATE", "estate-secret", "session-"+account)}
			if _, err := collector.Sync(context.Background(), target); err != nil {
				t.Fatalf("sync %s: %v", account, err)
			}
		}
	}
	view, err := issues.NewSnapshotSource(store).View(context.Background(), fakeaws.EstateWorkloads)
	if err != nil {
		t.Fatal(err)
	}
	assessed := issues.AssessWhere(clusterInsight{}, view, fakeaws.EstateHomeRegion)
	if assessed.Assessment != issues.AssessNotAssessed || strings.Join(assessed.Add, ",") != "eks:DescribeInsight,eks:ListInsights" {
		t.Fatalf("insight rule without eks:ListInsights: %s, add %v, missing %v; want not assessed, add eks:DescribeInsight,eks:ListInsights",
			assessed.Assessment, assessed.Add, assessed.Missing)
	}
	if findings := (clusterInsight{}).Evaluate(view); len(findings) != 0 {
		t.Fatalf("insight rule without eks:ListInsights found %+v", findings)
	}
	// Not assessed clears nothing: an insight issue opened before the
	// policy lost the read stays open.
	before := issues.Issue{ID: issues.IssueID("eks-insight-error", issues.OwnerKey(fakeaws.EstateWorkloads, "cluster/insight/x")), Rule: "eks-insight-error",
		Kind: issues.KindReliability, Severity: issues.SeverityMedium, Tier: issues.TierFor(issues.SeverityMedium), Account: fakeaws.EstateWorkloads,
		Region: fakeaws.EstateHomeRegion, Owner: "cluster/insight/x", Title: "open before", State: issues.StateOpen, Confirm: issues.Confirmed,
		FirstSeen: estateNow, OpenedAt: estateNow, Version: 1, UpdatedAt: estateNow}
	whole := issues.AssessWhere(clusterInsight{}, view, "")
	outcome := issues.RuleOutcome{Rule: "eks-insight-error", Kind: issues.KindReliability, Assessment: whole.Assessment, Missing: whole.Missing, Needs: whole.Needs, Add: whole.Add, Fix: whole.Fix,
		Regions: map[string]issues.Assessed{fakeaws.EstateHomeRegion: assessed}}
	result := issues.Advance(issues.Cycle{Account: fakeaws.EstateWorkloads, Now: estateNow.Add(time.Hour), Issues: []issues.Issue{before},
		Outcomes: []issues.RuleOutcome{outcome}})
	for _, change := range result.Changes {
		if !change.Issue.State.Active() {
			t.Fatalf("a not-assessed insight rule moved the open issue to %s", change.Issue.State)
		}
	}
	for _, rule := range []issues.Rule{runtimeEndOfSupport{}, stackFailed{}, certificateExpiring{}} {
		if got := issues.AssessWhere(rule, view, fakeaws.EstateHomeRegion); got.Assessment != issues.AssessComplete {
			t.Errorf("%s without eks:ListInsights: %s; the denial must not spread", rule.ID(), got.Assessment)
		}
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	mentions := 0
	for _, line := range logs.lines {
		if strings.Contains(line, "ListInsights") || strings.Contains(line, "eks-insights") {
			mentions++
		}
	}
	if mentions > len(fakeaws.EstateAccounts()) {
		t.Fatalf("three runs logged the insight denial %d times; want at most once per account:\n%s", mentions, strings.Join(logs.lines, "\n"))
	}
}
