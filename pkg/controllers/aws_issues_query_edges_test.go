package controllers

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// What a user types in the Issues search box reaches the store as typed:
// LIKE wildcards and the escape character match only themselves, a
// non-ASCII search is taken, 128 two-byte characters are taken and 129 are
// refused; a Region or tier the queue does not know is a 400, whatever its
// shape, and the global pseudo-Region is a Region.
func TestIssueListQueryEdges(t *testing.T) {
	provider := storage.NewMemory()
	seedIssueSet(t, provider, []issueSeed{
		{owner: `arn:aws:s3:::logs-100%`, kind: issues.KindSecurity, severity: issues.SeverityHigh, state: issues.StateOpen},
		{owner: `arn:aws:s3:::a_b`, kind: issues.KindSecurity, severity: issues.SeverityHigh, state: issues.StateOpen},
		{owner: `arn:aws:s3:::axb`, kind: issues.KindSecurity, severity: issues.SeverityHigh, state: issues.StateOpen},
		{owner: `arn:aws:s3:::café-日本`, kind: issues.KindSecurity, severity: issues.SeverityHigh, state: issues.StateOpen},
		{owner: `arn:aws:s3:::back\slash`, kind: issues.KindSecurity, severity: issues.SeverityHigh, state: issues.StateOpen},
	})
	app := issuesApp(t, issuesViewer, provider)
	type listPage struct {
		Summary issues.Summary `json:"summary"`
		Items   []issues.Issue `json:"items"`
	}
	get := func(query string) (int, []byte) {
		t.Helper()
		res, body := awsTestRequest(t, app, http.MethodGet, "/api/admin/aws/issues?"+query, "")
		return res.StatusCode, body
	}
	for q, want := range map[string]string{
		"%":     "arn:aws:s3:::logs-100%",
		"_":     "arn:aws:s3:::a_b",
		"a_b":   "arn:aws:s3:::a_b",
		`\`:     `arn:aws:s3:::back\slash`,
		"日本":    "arn:aws:s3:::café-日本",
		"CAFÉ":  "arn:aws:s3:::café-日本",
		" a_b ": "arn:aws:s3:::a_b",
	} {
		status, body := get("q=" + url.QueryEscape(q))
		page := decodeBody[listPage](t, body)
		if status != http.StatusOK || len(page.Items) != 1 || page.Items[0].Owner != want || page.Summary.Open != 5 {
			t.Errorf("q=%q = %d, %d items %v; want only %s and the whole summary", q, status, len(page.Items), page.Items, want)
		}
	}
	if status, body := get("q=" + url.QueryEscape(strings.Repeat("é", storage.MaxAWSIssueSearch))); status != http.StatusOK {
		t.Errorf("q of %d two-byte characters = %d %s; want 200", storage.MaxAWSIssueSearch, status, body)
	}
	for _, query := range []string{
		"q=" + url.QueryEscape(strings.Repeat("é", storage.MaxAWSIssueSearch+1)),
		"region=EU-WEST-1", "region=eu-west", "region=" + url.QueryEscape("eu-west-1' OR '1'='1"), "region=" + strings.Repeat("a", 65),
		"region=" + url.QueryEscape("eu-west-1\n"), "tier=ACT_NOW", "tier=" + url.QueryEscape("act_now "), "tier=urgent",
	} {
		status, body := get(query)
		if status != http.StatusBadRequest || !strings.Contains(string(body), "invalid_filter") {
			t.Errorf("GET ?%s = %d %s; want 400 invalid_filter", query, status, body)
		}
	}
	for _, query := range []string{"region=global", "region=us-gov-west-1", "tier=worth_a_look", "q=" + url.QueryEscape("   ")} {
		if status, body := get(query); status != http.StatusOK {
			t.Errorf("GET ?%s = %d %s; want 200", query, status, body)
		}
	}
}
