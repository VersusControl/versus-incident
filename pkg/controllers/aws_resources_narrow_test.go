package controllers

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// Taking the Name tag off the allowlist hides a stored name from the next
// export at once: the CSV, its search and its name sort no longer hold or
// place by it, with no new read in between.
func TestAWSResourcesCSVHidesANameAsSoonAsTheAllowlistDropsIt(t *testing.T) {
	allow := []string{model.NameTagKey, "team"}
	app := resourcesApp(t, allow, nil)
	name := "web-" + resourcesProd
	status, body := getResources(t, app, url.Values{"format": {"csv"}, "sort": {"name"}})
	if status != http.StatusOK || !strings.Contains(body, name) {
		t.Fatalf("csv with the Name tag allowlisted = %d %s; want the name %s", status, body, name)
	}
	// The store reads the allowlist through the same slice: narrow it in place.
	allow[0] = "team"
	for _, query := range []url.Values{{"format": {"csv"}, "sort": {"name"}}, {"format": {"csv"}, "q": {name}}, {"sort": {"name"}, "limit": {"1"}}} {
		status, body := getResources(t, app, query)
		if status != http.StatusOK || strings.Contains(body, name) {
			t.Errorf("%v after the Name tag left the allowlist = %d %s; want no %s", query, status, body, name)
		}
	}
}
