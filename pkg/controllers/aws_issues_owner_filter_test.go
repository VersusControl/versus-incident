package controllers

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// The issue list's owner parameter keeps the issues of exactly that
// resource, an EKS insight on it included, never those of a resource whose
// ARN only starts with it; an owner the store cannot hold, or an owner
// parameter given empty, is refused as invalid_owner without echoing it.
func TestIssueListOwnerFilterIsExact(t *testing.T) {
	cluster := "arn:aws:eks:eu-west-1:" + issuesAccount + ":cluster/estate"
	insight := cluster + storage.AWSIssueInsightOwnerSep + "0a0a0a0a-0000-4000-8000-0000000000b1"
	provider := storage.NewMemory()
	seedIssueSet(t, provider, []issueSeed{
		{owner: cluster, kind: issues.KindSecurity, severity: issues.SeverityHigh, state: issues.StateOpen},
		{owner: insight, kind: issues.KindReliability, severity: issues.SeverityMedium, state: issues.StateOpen},
		{owner: cluster + "-v2", kind: issues.KindSecurity, severity: issues.SeverityHigh, state: issues.StateOpen},
		{owner: "arn:aws:s3:::estate", kind: issues.KindSecurity, severity: issues.SeverityHigh, state: issues.StateOpen},
	})
	app := issuesApp(t, issuesViewer, provider)
	type listPage struct {
		Items []issues.Issue `json:"items"`
	}
	get := func(query string) (int, []byte) {
		t.Helper()
		res, body := awsTestRequest(t, app, http.MethodGet, "/api/admin/aws/issues?"+query, "")
		return res.StatusCode, body
	}
	status, body := get("owner=" + url.QueryEscape(cluster))
	if status != http.StatusOK {
		t.Fatalf("owner filter = %d %s", status, body)
	}
	var owners []string
	for _, issue := range decodeBody[listPage](t, body).Items {
		owners = append(owners, issue.Owner)
	}
	slices.Sort(owners)
	if want := []string{cluster, insight}; !slices.Equal(owners, want) {
		t.Errorf("owner=%s lists %v; want %v: the cluster and its insight, not the -v2 cluster", cluster, owners, want)
	}

	long := "arn:aws:s3:::" + strings.Repeat("q", storage.MaxAWSIssueOwnerBytes)
	for name, owner := range map[string]string{"over the byte limit": long, "a NUL": "arn:aws:s3:::a\x00b", "not UTF-8": "arn:aws:s3:::\xff",
		"empty": ""} {
		status, body := get("owner=" + url.QueryEscape(owner))
		if status != http.StatusBadRequest || !strings.Contains(string(body), `"code":"invalid_owner"`) || strings.Contains(string(body), "qqqq") {
			t.Errorf("owner %s = %d %s; want 400 invalid_owner, not echoed", name, status, body)
		}
	}
}
