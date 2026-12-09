package controllers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/agent"
	"github.com/VersusControl/versus-incident/pkg/storage"

	"github.com/gofiber/fiber/v2"
)

// agent_paged_test.go — the pattern/service list reads now serve one bounded
// page plus a cheap total instead of the whole catalog, mirroring the
// incidents/analyses pager. These tests pin the additive paged envelope
// (total / offset / page_size / next_offset) and prove a full page advertises a
// continuation while an underfull page ends it.

func pagedListApp(t *testing.T, cat *agent.Catalog) *fiber.App {
	t.Helper()
	ctrl := NewAgentController(cat, nil, nil, nil, nil, false)
	app := fiber.New()
	app.Get("/api/agent/patterns", ctrl.listPatterns)
	app.Get("/api/agent/services", ctrl.listServices)
	return app
}

// TestListPatterns_PagedEnvelope proves a bounded page_size returns only that
// many rows, the true whole-set total, and a next_offset that walks the pages
// without overlap — then nils out on the final underfull page.
func TestListPatterns_PagedEnvelope(t *testing.T) {
	cat, err := agent.LoadCatalog(storage.NewMemory())
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	cat.Upsert("p1", "alpha", "src", 5, 0.2, "default", "checkout")
	cat.Upsert("p2", "bravo", "src", 4, 0.2, "default", "orders")
	cat.Upsert("p3", "charlie", "src", 3, 0.2, "default", "cache")

	app := pagedListApp(t, cat)

	code, body := getJSON(t, app, "/api/agent/patterns?page_size=2")
	if code != fiber.StatusOK {
		t.Fatalf("status = %d, want 200; body=%v", code, body)
	}
	patterns, _ := body["patterns"].([]any)
	if len(patterns) != 2 {
		t.Fatalf("patterns len = %d, want 2 (bounded page, not whole catalog)", len(patterns))
	}
	if body["total"] != float64(3) {
		t.Fatalf("total = %v, want 3 (whole-set count)", body["total"])
	}
	if body["page_size"] != float64(2) {
		t.Fatalf("page_size = %v, want 2", body["page_size"])
	}
	if body["next_offset"] != float64(2) {
		t.Fatalf("next_offset = %v, want 2 (full page ⇒ continue)", body["next_offset"])
	}

	// The final window is underfull ⇒ next_offset nils out.
	_, tail := getJSON(t, app, "/api/agent/patterns?offset=2&page_size=2")
	tailRows, _ := tail["patterns"].([]any)
	if len(tailRows) != 1 {
		t.Fatalf("tail len = %d, want 1", len(tailRows))
	}
	if tail["total"] != float64(3) {
		t.Fatalf("tail total = %v, want 3 (unchanged)", tail["total"])
	}
	if tail["next_offset"] != nil {
		t.Fatalf("tail next_offset = %v, want nil (underfull ⇒ last page)", tail["next_offset"])
	}
}

// TestListServices_PagedEnvelope proves the services list keeps its back-compat
// name→facts MAP shape while gaining the same bounded paged envelope.
func TestListServices_PagedEnvelope(t *testing.T) {
	cat, err := agent.LoadCatalog(storage.NewMemory())
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	for _, name := range []string{"checkout", "orders", "cache"} {
		cat.RegisterService(name)
	}

	app := pagedListApp(t, cat)

	code, body := getJSON(t, app, "/api/agent/services?page_size=2")
	if code != fiber.StatusOK {
		t.Fatalf("status = %d, want 200; body=%v", code, body)
	}
	// Back-compat: services stays a MAP, not an array.
	svcs, ok := body["services"].(map[string]any)
	if !ok {
		t.Fatalf("services is not a map: %T", body["services"])
	}
	if len(svcs) != 2 {
		t.Fatalf("services page len = %d, want 2 (bounded)", len(svcs))
	}
	if body["total"] != float64(3) {
		t.Fatalf("total = %v, want 3", body["total"])
	}
	if body["next_offset"] != float64(2) {
		t.Fatalf("next_offset = %v, want 2", body["next_offset"])
	}
	// Each page entry still carries the grace facts the UI reads.
	for name, raw := range svcs {
		m, _ := raw.(map[string]any)
		if _, has := m["manual"]; !has {
			t.Fatalf("service %q missing manual flag: %v", name, m)
		}
		if _, has := m["in_grace"]; !has {
			t.Fatalf("service %q missing in_grace: %v", name, m)
		}
	}
}

// sortedListApp serves the pattern list over a catalog loaded from a stored
// blob, so each pattern's count and last-seen stamp are fixed by the test:
//
//	a: count 1, last seen 12:03
//	b: count 3, last seen 12:01
//	c: count 2, last seen 12:02
//	d: count 2, last seen 12:02 (ties c on both columns)
func sortedListApp(t *testing.T) *fiber.App {
	t.Helper()
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	row := func(id string, count int, minute int) map[string]any {
		return map[string]any{
			"id": id, "org_id": storage.DefaultOrgID, "template": "template " + id,
			"count": count, "first_seen": base, "last_seen": base.Add(time.Duration(minute) * time.Minute),
		}
	}
	blob, err := json.Marshal(map[string]any{
		"version": 1,
		"patterns": map[string]any{
			"a": row("a", 1, 3), "b": row("b", 3, 1), "c": row("c", 2, 2), "d": row("d", 2, 2),
		},
	})
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	provider := storage.NewMemory()
	if err := provider.WriteBlob("patterns", blob); err != nil {
		t.Fatalf("WriteBlob: %v", err)
	}
	cat, err := agent.LoadCatalog(provider)
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	return pagedListApp(t, cat)
}

func patternIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	rows, _ := body["patterns"].([]any)
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		m, _ := r.(map[string]any)
		id, _ := m["id"].(string)
		out = append(out, id)
	}
	return out
}

// TestListPatterns_SortAndDirection proves the list honours sort and dir,
// breaks ties on id ascending in both directions, and pages in that order.
func TestListPatterns_SortAndDirection(t *testing.T) {
	app := sortedListApp(t)
	cases := []struct {
		query string
		want  string
	}{
		{"", "b c d a"},
		{"?sort=count&dir=desc", "b c d a"},
		{"?sort=count&dir=asc", "a c d b"},
		{"?sort=last_seen", "a c d b"},
		{"?sort=last_seen&dir=desc", "a c d b"},
		{"?sort=last_seen&dir=asc", "b c d a"},
		{"?dir=asc", "a c d b"},
	}
	for _, tc := range cases {
		code, body := getJSON(t, app, "/api/agent/patterns"+tc.query)
		if code != fiber.StatusOK {
			t.Fatalf("%q: status = %d, want 200; body=%v", tc.query, code, body)
		}
		if got := strings.Join(patternIDs(t, body), " "); got != tc.want {
			t.Fatalf("%q: order = %s, want %s", tc.query, got, tc.want)
		}
	}

	// The second page continues the sorted order without overlap.
	_, first := getJSON(t, app, "/api/agent/patterns?sort=last_seen&dir=asc&page_size=2")
	_, second := getJSON(t, app, "/api/agent/patterns?sort=last_seen&dir=asc&page_size=2&offset=2")
	if got := strings.Join(append(patternIDs(t, first), patternIDs(t, second)...), " "); got != "b c d a" {
		t.Fatalf("paged last_seen asc = %s, want b c d a", got)
	}
}

// TestListPatterns_EmptySortMeansDefault proves an empty sort or dir is the
// default, and that the default response is byte-identical to a request with
// no sort parameters.
func TestListPatterns_EmptySortMeansDefault(t *testing.T) {
	app := sortedListApp(t)
	raw := func(path string) string {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest("GET", path, nil))
		if err != nil {
			t.Fatalf("app.Test %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("%s: status = %d, want 200; body=%s", path, resp.StatusCode, body)
		}
		return string(body)
	}
	want := raw("/api/agent/patterns")
	for _, q := range []string{"?sort=", "?dir=", "?sort=&dir=", "?sort=count&dir=desc"} {
		if got := raw("/api/agent/patterns" + q); got != want {
			t.Fatalf("%q body differs from the default:\n got %s\nwant %s", q, got, want)
		}
	}
}

// TestListPatterns_RejectsUnknownSortValues proves a sort or dir outside the
// allowed values is a 400 naming the allowed values, never a fallback and
// never passed on to the store.
func TestListPatterns_RejectsUnknownSortValues(t *testing.T) {
	app := sortedListApp(t)
	for _, q := range []string{
		"?sort=bogus",
		"?sort=Count",
		"?sort=first_seen",
		"?sort=count;%20DROP%20TABLE%20vs_patterns;--",
		"?sort=last_seen%20DESC",
		"?dir=sideways",
		"?dir=DESC",
		"?sort=last_seen&dir=asc;%20DROP%20TABLE%20vs_logs",
	} {
		code, body := getJSON(t, app, "/api/agent/patterns"+q)
		if code != fiber.StatusBadRequest {
			t.Fatalf("%q: status = %d, want 400; body=%v", q, code, body)
		}
		if _, ok := body["patterns"]; ok {
			t.Fatalf("%q: a rejected request must not return rows: %v", q, body)
		}
		msg, _ := body["error"].(string)
		if msg == "" {
			t.Fatalf("%q: missing error message: %v", q, body)
		}
		if fmt.Sprint(body["allowed_sort"]) != "[count last_seen]" || fmt.Sprint(body["allowed_dir"]) != "[desc asc]" {
			t.Fatalf("%q: allowed values = %v / %v, want [count last_seen] / [desc asc]", q, body["allowed_sort"], body["allowed_dir"])
		}
	}
}
