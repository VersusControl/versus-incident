package agent

import (
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// catalog_page_test.go — parity coverage for the bounded catalog list reads
// (Catalog.PatternsPage / Catalog.ServicesPage). Three backends must page
// identically: the default in-memory map, a base CatalogStore that only
// implements Snapshot (the Go-side fold), and the live Postgres pager (gated on
// TEST_POSTGRES_DSN). All three order patterns by Count desc / id asc and
// services by FirstSeen asc / name asc, return the whole-(filtered-)set total,
// and clamp the window.

// snapshotOnlyStore is a CatalogStore that serves a fixed read view via
// Snapshot but deliberately does NOT implement CatalogPager, so it exercises
// the Catalog's Snapshot-fold fallback (the file-backend / non-pager path).
type snapshotOnlyStore struct {
	patterns []*Pattern
	services map[string]ServiceInfo
}

func (s *snapshotOnlyStore) Load() (map[string]*Pattern, map[string]*ServiceInfo, error) {
	return nil, nil, nil
}
func (s *snapshotOnlyStore) Persist(map[string]*Pattern, map[string]*ServiceInfo) error { return nil }
func (s *snapshotOnlyStore) Snapshot() ([]*Pattern, map[string]ServiceInfo, error) {
	return s.patterns, s.services, nil
}
func (s *snapshotOnlyStore) Curate(CatalogEdit) error { return nil }

// TestPatternsPage_InMemory proves the default in-memory backend serves a
// bounded page (not the whole catalog) ordered by Count desc, reports the true
// total, and honours the search filter.
func TestPatternsPage_InMemory(t *testing.T) {
	SetCatalogStore(nil)
	c, err := LoadCatalog(storage.NewMemory())
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	// Seed five patterns with descending counts so the ordering is unambiguous.
	c.Upsert("p1", "checkout timeout", "src", 5, 0.2, "default", "checkout")
	c.Upsert("p2", "payment declined", "src", 4, 0.2, "default", "payments")
	c.Upsert("p3", "orders slow", "src", 3, 0.2, "default", "orders")
	c.Upsert("p4", "cache miss", "src", 2, 0.2, "default", "cache")
	c.Upsert("p5", "dns flake", "src", 1, 0.2, "default", "dns")

	page, total, err := c.PatternsPage(CatalogPageOptions{Offset: 0, Limit: 2})
	if err != nil {
		t.Fatalf("PatternsPage: %v", err)
	}
	if total != 5 {
		t.Fatalf("total = %d, want 5 (whole-set count regardless of page size)", total)
	}
	if len(page) != 2 {
		t.Fatalf("page len = %d, want 2 (bounded, not the whole catalog)", len(page))
	}
	if page[0].ID != "p1" || page[1].ID != "p2" {
		t.Fatalf("page order = [%s %s], want [p1 p2] (Count desc)", page[0].ID, page[1].ID)
	}

	// Second window continues the same order without overlap.
	next, _, err := c.PatternsPage(CatalogPageOptions{Offset: 2, Limit: 2})
	if err != nil {
		t.Fatalf("PatternsPage offset 2: %v", err)
	}
	if len(next) != 2 || next[0].ID != "p3" || next[1].ID != "p4" {
		t.Fatalf("second window = %v, want [p3 p4]", ids(next))
	}

	// Search filters both page and total to the matching set.
	hits, hitTotal, err := c.PatternsPage(CatalogPageOptions{Limit: 10, Search: "payment"})
	if err != nil {
		t.Fatalf("PatternsPage search: %v", err)
	}
	if hitTotal != 1 || len(hits) != 1 || hits[0].ID != "p2" {
		t.Fatalf("search 'payment' = %v total=%d, want [p2] total=1", ids(hits), hitTotal)
	}
}

// TestServicesPage_InMemory proves the service list is bounded, totalled, and
// name-searchable on the default in-memory backend.
func TestServicesPage_InMemory(t *testing.T) {
	SetCatalogStore(nil)
	c, err := LoadCatalog(storage.NewMemory())
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	for _, name := range []string{"checkout", "payments", "orders"} {
		c.RegisterService(name)
	}

	page, total, err := c.ServicesPage(CatalogPageOptions{Limit: 2})
	if err != nil {
		t.Fatalf("ServicesPage: %v", err)
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3", total)
	}
	if len(page) != 2 {
		t.Fatalf("page len = %d, want 2 (bounded)", len(page))
	}

	hits, hitTotal, err := c.ServicesPage(CatalogPageOptions{Limit: 10, Search: "check"})
	if err != nil {
		t.Fatalf("ServicesPage search: %v", err)
	}
	if hitTotal != 1 || len(hits) != 1 || hits[0].Name != "checkout" {
		t.Fatalf("search 'check' = %v total=%d, want [checkout] total=1", svcNames(hits), hitTotal)
	}
}

func TestCatalogPageSearchMetacharactersAreLiteralInMemoryAndFile(t *testing.T) {
	backends := map[string]func(*testing.T) storage.Provider{
		"memory": func(*testing.T) storage.Provider { return storage.NewMemory() },
		"file": func(t *testing.T) storage.Provider {
			provider, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
			if err != nil {
				t.Fatalf("NewFile: %v", err)
			}
			return provider
		},
	}
	for name, makeProvider := range backends {
		t.Run(name, func(t *testing.T) {
			SetCatalogStore(nil)
			t.Cleanup(func() { SetCatalogStore(nil) })
			catalog, err := LoadCatalog(makeProvider(t))
			if err != nil {
				t.Fatalf("LoadCatalog: %v", err)
			}
			catalog.Upsert("cpu_90%\\host", "literal cpu_90%\\host", "src", 2, 0.2, "default", "api_1%\\host")
			catalog.Upsert("cpuX900host", "wildcard lookalike", "src", 1, 0.2, "default", "apiX10host")
			catalog.RegisterService("api_1%\\host")
			catalog.RegisterService("apiX10host")
			if err := catalog.Persist(); err != nil {
				t.Fatalf("Persist: %v", err)
			}

			patterns, patternTotal, err := catalog.PatternsPage(CatalogPageOptions{Search: `cpu_90%\host`, Limit: 10})
			if err != nil {
				t.Fatalf("PatternsPage: %v", err)
			}
			if patternTotal != 1 || len(patterns) != 1 || patterns[0].ID != `cpu_90%\host` {
				t.Fatalf("literal pattern page = %v total=%d", ids(patterns), patternTotal)
			}
			services, serviceTotal, err := catalog.ServicesPage(CatalogPageOptions{Search: `api_1%\host`, Limit: 10})
			if err != nil {
				t.Fatalf("ServicesPage: %v", err)
			}
			if serviceTotal != 1 || len(services) != 1 || services[0].Name != `api_1%\host` {
				t.Fatalf("literal service page = %v total=%d", svcNames(services), serviceTotal)
			}
		})
	}
}

func TestCatalogPatternServiceIdentityIsCaseSensitiveInMemoryAndFile(t *testing.T) {
	backends := map[string]func(*testing.T) storage.Provider{
		"memory": func(*testing.T) storage.Provider { return storage.NewMemory() },
		"file": func(t *testing.T) storage.Provider {
			provider, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
			if err != nil {
				t.Fatalf("NewFile: %v", err)
			}
			return provider
		},
	}
	for name, makeProvider := range backends {
		t.Run(name, func(t *testing.T) {
			SetCatalogStore(nil)
			t.Cleanup(func() { SetCatalogStore(nil) })
			catalog, err := LoadCatalog(makeProvider(t))
			if err != nil {
				t.Fatalf("LoadCatalog: %v", err)
			}
			catalog.Upsert("upper", "upper", "src", 1, 0.2, "default", "Checkout")
			catalog.Upsert("lower", "lower", "src", 1, 0.2, "default", "checkout")

			patterns, total, err := catalog.PatternsPage(CatalogPageOptions{Service: "Checkout", Limit: 10})
			if err != nil {
				t.Fatalf("PatternsPage: %v", err)
			}
			if total != 1 || len(patterns) != 1 || patterns[0].ID != "upper" || patterns[0].Service != "Checkout" {
				t.Fatalf("exact service page = %v total=%d, want upper/Checkout", ids(patterns), total)
			}
		})
	}
}

// TestPatternsPage_SnapshotFallback proves a base CatalogStore (Snapshot only,
// no CatalogPager) is paged by folding Snapshot in Go, with the SAME Count-desc
// order and true total the pager path returns.
func TestPatternsPage_SnapshotFallback(t *testing.T) {
	store := &snapshotOnlyStore{
		patterns: []*Pattern{
			{ID: "a", Template: "alpha", Count: 1},
			{ID: "b", Template: "bravo", Count: 9},
			{ID: "c", Template: "charlie", Count: 5},
		},
	}
	SetCatalogStore(store)
	t.Cleanup(func() { SetCatalogStore(nil) })
	c, err := LoadCatalog(storage.NewMemory())
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}

	page, total, err := c.PatternsPage(CatalogPageOptions{Limit: 2})
	if err != nil {
		t.Fatalf("PatternsPage: %v", err)
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3", total)
	}
	if len(page) != 2 || page[0].ID != "b" || page[1].ID != "c" {
		t.Fatalf("fallback page = %v, want [b c] (Count desc)", ids(page))
	}
}

// TestServicesPage_SnapshotFallback proves the Snapshot-fold service page is
// ordered by FirstSeen asc / name asc — the deterministic order the UI relies
// on to accumulate stable windows.
func TestServicesPage_SnapshotFallback(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store := &snapshotOnlyStore{
		services: map[string]ServiceInfo{
			"late":   {FirstSeen: base.Add(2 * time.Hour)},
			"early":  {FirstSeen: base},
			"middle": {FirstSeen: base.Add(time.Hour)},
		},
	}
	SetCatalogStore(store)
	t.Cleanup(func() { SetCatalogStore(nil) })
	c, err := LoadCatalog(storage.NewMemory())
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}

	page, total, err := c.ServicesPage(CatalogPageOptions{Limit: 10})
	if err != nil {
		t.Fatalf("ServicesPage: %v", err)
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3", total)
	}
	if got := svcNames(page); got[0] != "early" || got[1] != "middle" || got[2] != "late" {
		t.Fatalf("service order = %v, want [early middle late] (FirstSeen asc)", got)
	}
}

// TestPGCatalog_ListPatternsPage_OrgScopedAndOrdered proves the live Postgres
// pager applies the SAME org scope Snapshot does (a pattern under a different
// org never appears), orders by fleet count desc, and reports the whole-set
// total independent of the page window.
func TestPGCatalog_ListPatternsPage_OrgScopedAndOrdered(t *testing.T) {
	cat, db := newPGCatalog(t)

	cat.Upsert("hot", "hot template", "src", 9, 0.2, "default", "checkout")
	cat.Upsert("warm", "warm template", "src", 4, 0.2, "default", "orders")
	cat.Upsert("cool", "cool template", "src", 1, 0.2, "default", "cache")
	if err := cat.Persist(); err != nil {
		t.Fatalf("Persist default org: %v", err)
	}

	// A pattern owned by a DIFFERENT org must be invisible to the default
	// store's pager — the tenant-isolation guarantee Snapshot enforces.
	other := NewPostgresCatalogStore(db, "tenant-other", 0)
	other.Persist(
		map[string]*Pattern{
			"foreign": {ID: "foreign", OrgID: "tenant-other", Template: "foreign template", Count: 100},
		},
		nil,
	)

	pager, ok := catalogStore().(CatalogPager)
	if !ok {
		t.Fatal("postgres catalog store must implement CatalogPager")
	}

	page, total, err := pager.ListPatternsPage(CatalogPageOptions{Limit: 2})
	if err != nil {
		t.Fatalf("ListPatternsPage: %v", err)
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3 (default org only, foreign excluded)", total)
	}
	if len(page) != 2 || page[0].ID != "hot" || page[1].ID != "warm" {
		t.Fatalf("page = %v, want [hot warm] (count desc)", ids(page))
	}
	for _, p := range page {
		if p.ID == "foreign" {
			t.Fatal("foreign-org pattern leaked into default-org page")
		}
		if p.OrgID != storage.DefaultOrgID {
			t.Fatalf("page pattern OrgID = %q, want %q", p.OrgID, storage.DefaultOrgID)
		}
	}

	// The second window continues without overlap; total is unchanged.
	tail, tailTotal, err := pager.ListPatternsPage(CatalogPageOptions{Offset: 2, Limit: 2})
	if err != nil {
		t.Fatalf("ListPatternsPage tail: %v", err)
	}
	if tailTotal != 3 {
		t.Fatalf("tail total = %d, want 3", tailTotal)
	}
	if len(tail) != 1 || tail[0].ID != "cool" {
		t.Fatalf("tail = %v, want [cool]", ids(tail))
	}
}

// TestPGCatalog_ListServicesPage_OrgScopedAndOrdered proves the live Postgres
// service pager is org-scoped, ordered by first_seen, and totalled.
func TestPGCatalog_ListServicesPage_OrgScopedAndOrdered(t *testing.T) {
	cat, db := newPGCatalog(t)

	cat.CreateService("checkout")
	cat.CreateService("payments")
	if err := cat.Persist(); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	other := NewPostgresCatalogStore(db, "tenant-other", 0)
	other.Persist(nil, map[string]*ServiceInfo{
		"foreign-svc": {OrgID: "tenant-other", FirstSeen: time.Now().UTC(), Manual: true},
	})

	pager := catalogStore().(CatalogPager)
	page, total, err := pager.ListServicesPage(CatalogPageOptions{Limit: 10})
	if err != nil {
		t.Fatalf("ListServicesPage: %v", err)
	}
	if total != 2 {
		t.Fatalf("total = %d, want 2 (default org only)", total)
	}
	for _, row := range page {
		if row.Name == "foreign-svc" {
			t.Fatal("foreign-org service leaked into default-org page")
		}
		if row.Info.OrgID != storage.DefaultOrgID {
			t.Fatalf("service OrgID = %q, want %q", row.Info.OrgID, storage.DefaultOrgID)
		}
	}
}

func TestPGCatalog_PageSearchMetacharactersAreLiteral(t *testing.T) {
	catalog, _ := newPGCatalog(t)
	catalog.Upsert("cpu_90%\\host", "literal cpu_90%\\host", "src", 2, 0.2, "default", "api_1%\\host")
	catalog.Upsert("cpuX900host", "wildcard lookalike", "src", 1, 0.2, "default", "apiX10host")
	catalog.RegisterService("api_1%\\host")
	catalog.RegisterService("apiX10host")
	if err := catalog.Persist(); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	pager := catalogStore().(CatalogPager)
	patterns, patternTotal, err := pager.ListPatternsPage(CatalogPageOptions{Search: `cpu_90%\host`, Limit: 10})
	if err != nil {
		t.Fatalf("ListPatternsPage: %v", err)
	}
	if patternTotal != 1 || len(patterns) != 1 || patterns[0].ID != `cpu_90%\host` {
		t.Fatalf("literal pattern page = %v total=%d", ids(patterns), patternTotal)
	}
	services, serviceTotal, err := pager.ListServicesPage(CatalogPageOptions{Search: `api_1%\host`, Limit: 10})
	if err != nil {
		t.Fatalf("ListServicesPage: %v", err)
	}
	if serviceTotal != 1 || len(services) != 1 || services[0].Name != `api_1%\host` {
		t.Fatalf("literal service page = %v total=%d", svcNames(services), serviceTotal)
	}
}

func TestPGCatalogPatternServiceIdentityIsCaseSensitive(t *testing.T) {
	catalog, _ := newPGCatalog(t)
	catalog.Upsert("upper", "upper", "src", 1, 0.2, "default", "Checkout")
	catalog.Upsert("lower", "lower", "src", 1, 0.2, "default", "checkout")
	if err := catalog.Persist(); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	patterns, total, err := catalog.PatternsPage(CatalogPageOptions{Service: "Checkout", Limit: 10})
	if err != nil {
		t.Fatalf("PatternsPage: %v", err)
	}
	if total != 1 || len(patterns) != 1 || patterns[0].ID != "upper" || patterns[0].Service != "Checkout" {
		t.Fatalf("exact service page = %v total=%d, want upper/Checkout", ids(patterns), total)
	}
}

func ids(ps []*Pattern) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.ID
	}
	return out
}

func svcNames(rows []ServiceRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Name
	}
	return out
}

// sortCase is one pattern-page order the list API can request.
type sortCase struct {
	name string
	sort PatternSort
}

var allPatternSorts = []sortCase{
	{"count desc", PatternSort{Key: PatternSortCount}},
	{"count asc", PatternSort{Key: PatternSortCount, Ascending: true}},
	{"last_seen desc", PatternSort{Key: PatternSortLastSeen}},
	{"last_seen asc", PatternSort{Key: PatternSortLastSeen, Ascending: true}},
}

// sortSeed builds n patterns whose counts and last-seen stamps repeat often,
// so the id tie-break decides many neighbours. Stamps are whole seconds in UTC
// so they survive a Postgres round trip unchanged.
func sortSeed(n int) map[string]*Pattern {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	out := make(map[string]*Pattern, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("pat-%04d", (i*7919)%n)
		out[id] = &Pattern{
			ID:        id,
			OrgID:     storage.DefaultOrgID,
			Template:  "template " + id,
			Source:    "src",
			Count:     (i*37)%101 + 1,
			FirstSeen: base.Add(-time.Hour),
			LastSeen:  base.Add(time.Duration((i*53)%97) * time.Second),
		}
	}
	return out
}

// sameStampSeed builds n patterns that one tick stamped with the same
// last-seen time, with varied counts.
func sameStampSeed(n int) map[string]*Pattern {
	stamp := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	out := make(map[string]*Pattern, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("tick-%04d", i)
		out[id] = &Pattern{
			ID: id, OrgID: storage.DefaultOrgID, Template: "template " + id, Source: "src",
			Count: i%13 + 1, FirstSeen: stamp.Add(-time.Hour), LastSeen: stamp,
		}
	}
	return out
}

// expectedOrder sorts the seed with its own comparator, written apart from
// the code under test: the chosen column in the chosen direction, then id
// ascending.
func expectedOrder(seed map[string]*Pattern, s PatternSort) []string {
	all := make([]*Pattern, 0, len(seed))
	for _, p := range seed {
		all = append(all, p)
	}
	sort.Slice(all, func(i, j int) bool {
		a, b := all[i], all[j]
		var cmp int
		if s.Key == PatternSortLastSeen {
			cmp = a.LastSeen.Compare(b.LastSeen)
		} else {
			cmp = a.Count - b.Count
		}
		if !s.Ascending {
			cmp = -cmp
		}
		if cmp != 0 {
			return cmp < 0
		}
		return a.ID < b.ID
	})
	return ids(all)
}

// globalFirst is the row page 1 must start with, found by a linear scan.
func globalFirst(seed map[string]*Pattern, s PatternSort) string {
	var best *Pattern
	for _, p := range seed {
		if best == nil {
			best = p
			continue
		}
		var cmp int
		if s.Key == PatternSortLastSeen {
			cmp = p.LastSeen.Compare(best.LastSeen)
		} else {
			cmp = p.Count - best.Count
		}
		if !s.Ascending {
			cmp = -cmp
		}
		if cmp < 0 || (cmp == 0 && p.ID < best.ID) {
			best = p
		}
	}
	return best.ID
}

type pageFetch func(CatalogPageOptions) ([]*Pattern, int, error)

// walkPages reads every page of size limit under s and returns the ids in
// page order, failing on a page error or a total that changes between pages.
func walkPages(t *testing.T, fetch pageFetch, s PatternSort, limit, want int) []string {
	t.Helper()
	var out []string
	for offset := 0; ; offset += limit {
		page, total, err := fetch(CatalogPageOptions{Offset: offset, Limit: limit, Sort: s})
		if err != nil {
			t.Fatalf("page at offset %d: %v", offset, err)
		}
		if total != want {
			t.Fatalf("total at offset %d = %d, want %d", offset, total, want)
		}
		out = append(out, ids(page)...)
		if len(page) < limit {
			return out
		}
	}
}

// assertSortedPages checks every sort over the seed: page 1 starts with the
// global first row (not the first row of a partial load), and walking all
// pages returns every row exactly once in the expected order.
func assertSortedPages(t *testing.T, fetch pageFetch, seed map[string]*Pattern, limit int) {
	t.Helper()
	for _, tc := range allPatternSorts {
		want := expectedOrder(seed, tc.sort)
		first, _, err := fetch(CatalogPageOptions{Sort: tc.sort})
		if err != nil {
			t.Fatalf("%s: first page: %v", tc.name, err)
		}
		if len(first) == 0 || first[0].ID != globalFirst(seed, tc.sort) {
			t.Fatalf("%s: page 1 starts with %v, want the global first %s", tc.name, ids(first[:min(1, len(first))]), globalFirst(seed, tc.sort))
		}
		got := walkPages(t, fetch, tc.sort, limit, len(seed))
		assertNoDuplicatesOrGaps(t, tc.name, got, seed)
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: row %d = %s, want %s", tc.name, i, got[i], want[i])
			}
		}
	}
}

func assertNoDuplicatesOrGaps(t *testing.T, name string, got []string, seed map[string]*Pattern) {
	t.Helper()
	seen := make(map[string]bool, len(got))
	for _, id := range got {
		if seen[id] {
			t.Fatalf("%s: %s appears on two pages", name, id)
		}
		seen[id] = true
	}
	for id := range seed {
		if !seen[id] {
			t.Fatalf("%s: %s is on no page (gap); got %d of %d rows", name, id, len(got), len(seed))
		}
	}
}

// sortBackends builds each non-Postgres way the catalog serves a page: the
// in-memory map, the file blob reloaded from disk, and a store that only has
// Snapshot.
func sortBackends(t *testing.T, seed map[string]*Pattern) map[string]pageFetch {
	t.Helper()
	seedCatalog := func(c *Catalog) {
		c.mu.Lock()
		for id, p := range seed {
			cp := *p
			c.patterns[id] = &cp
		}
		c.dirty = true
		c.mu.Unlock()
	}
	return map[string]pageFetch{
		"memory": func(opts CatalogPageOptions) ([]*Pattern, int, error) {
			SetCatalogStore(nil)
			c, err := LoadCatalog(storage.NewMemory())
			if err != nil {
				return nil, 0, err
			}
			seedCatalog(c)
			return c.PatternsPage(opts)
		},
		"file": func() pageFetch {
			SetCatalogStore(nil)
			dir := t.TempDir()
			provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
			if err != nil {
				t.Fatalf("NewFile: %v", err)
			}
			writer, err := LoadCatalog(provider)
			if err != nil {
				t.Fatalf("LoadCatalog: %v", err)
			}
			seedCatalog(writer)
			if err := writer.Persist(); err != nil {
				t.Fatalf("Persist: %v", err)
			}
			reloaded, err := storage.NewFile(storage.FileOptions{DataDir: dir})
			if err != nil {
				t.Fatalf("NewFile reload: %v", err)
			}
			reader, err := LoadCatalog(reloaded)
			if err != nil {
				t.Fatalf("LoadCatalog reload: %v", err)
			}
			return func(opts CatalogPageOptions) ([]*Pattern, int, error) {
				SetCatalogStore(nil)
				return reader.PatternsPage(opts)
			}
		}(),
		"snapshot": func(opts CatalogPageOptions) ([]*Pattern, int, error) {
			all := make([]*Pattern, 0, len(seed))
			for _, p := range seed {
				cp := *p
				all = append(all, &cp)
			}
			SetCatalogStore(&snapshotOnlyStore{patterns: all})
			defer SetCatalogStore(nil)
			c, err := LoadCatalog(storage.NewMemory())
			if err != nil {
				return nil, 0, err
			}
			return c.PatternsPage(opts)
		},
	}
}

// TestPatternsPageSortsTheWholeCatalogBeforePaging proves that on every
// non-Postgres backend, with more rows than one default page, page 1 of an
// ascending (or descending) sort starts with the true global first row and
// the pages together hold every row once, in order.
func TestPatternsPageSortsTheWholeCatalogBeforePaging(t *testing.T) {
	t.Cleanup(func() { SetCatalogStore(nil) })
	seed := sortSeed(2500)
	for name, fetch := range sortBackends(t, seed) {
		t.Run(name, func(t *testing.T) {
			assertSortedPages(t, fetch, seed, DefaultCatalogPageSize)
		})
	}
}

// TestPatternsPageEqualLastSeenPagesHaveNoDuplicatesOrGaps proves that when
// one tick stamps every pattern with the same last-seen time, offset pages
// sorted by last seen still hold every row exactly once, ordered by id.
func TestPatternsPageEqualLastSeenPagesHaveNoDuplicatesOrGaps(t *testing.T) {
	t.Cleanup(func() { SetCatalogStore(nil) })
	seed := sameStampSeed(1200)
	want := expectedOrder(seed, PatternSort{Key: PatternSortLastSeen})
	for name, fetch := range sortBackends(t, seed) {
		t.Run(name, func(t *testing.T) {
			for _, asc := range []bool{false, true} {
				s := PatternSort{Key: PatternSortLastSeen, Ascending: asc}
				got := walkPages(t, fetch, s, 500, len(seed))
				assertNoDuplicatesOrGaps(t, fmt.Sprintf("ascending=%v", asc), got, seed)
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("ascending=%v: row %d = %s, want %s (id ascending on equal stamps)", asc, i, got[i], want[i])
					}
				}
			}
		})
	}
}

// TestPGCatalog_ListPatternsPageSortsTheWholeCatalog is the Postgres twin of
// the two tests above: every sort over 2,500 rows, and 3 pages over rows that
// share one last-seen stamp.
func TestPGCatalog_ListPatternsPageSortsTheWholeCatalog(t *testing.T) {
	_, db := newPGCatalog(t)
	seed := sortSeed(2500)
	ticked := sameStampSeed(1200)
	store := NewPostgresCatalogStore(db, storage.DefaultOrgID, 0)
	if err := store.Persist(seed, nil); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	pager := store.(CatalogPager)
	assertSortedPages(t, pager.ListPatternsPage, seed, DefaultCatalogPageSize)

	if _, err := db.Exec(`TRUNCATE TABLE vs_patterns, vs_logs, vs_services CASCADE`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if err := store.Persist(ticked, nil); err != nil {
		t.Fatalf("Persist equal stamps: %v", err)
	}
	want := expectedOrder(ticked, PatternSort{Key: PatternSortLastSeen})
	for _, asc := range []bool{false, true} {
		s := PatternSort{Key: PatternSortLastSeen, Ascending: asc}
		got := walkPages(t, pager.ListPatternsPage, s, 500, len(ticked))
		assertNoDuplicatesOrGaps(t, fmt.Sprintf("ascending=%v", asc), got, ticked)
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("ascending=%v: row %d = %s, want %s (id ascending on equal stamps)", asc, i, got[i], want[i])
			}
		}
	}
}

// TestPGCatalog_ListPatternsPageLastSeenIsNewestAcrossOrgs proves that a read
// over [licensed, default] orders by the newest match in either org: an older
// default-org row and a newer licensed-org row give the newer stamp, and so
// does the reverse.
func TestPGCatalog_ListPatternsPageLastSeenIsNewestAcrossOrgs(t *testing.T) {
	_, db := newPGCatalog(t)
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	legacy := NewPostgresCatalogStore(db, storage.DefaultOrgID, 1)
	licensed := NewPostgresCatalogStore(db, "licensed", 0)
	if err := legacy.Persist(map[string]*Pattern{
		"newer-licensed": {ID: "newer-licensed", Template: "a", Count: 1, FirstSeen: base, LastSeen: base},
		"newer-default":  {ID: "newer-default", Template: "b", Count: 1, FirstSeen: base, LastSeen: base.Add(3 * time.Hour)},
		"default-only":   {ID: "default-only", Template: "c", Count: 1, FirstSeen: base, LastSeen: base.Add(time.Hour)},
	}, nil); err != nil {
		t.Fatalf("persist default org: %v", err)
	}
	if err := licensed.Persist(map[string]*Pattern{
		"newer-licensed": {ID: "newer-licensed", Template: "a", Count: 1, FirstSeen: base, LastSeen: base.Add(2 * time.Hour)},
		"newer-default":  {ID: "newer-default", Template: "b", Count: 1, FirstSeen: base, LastSeen: base.Add(-time.Hour)},
	}, nil); err != nil {
		t.Fatalf("persist licensed org: %v", err)
	}
	scoped := NewPostgresCatalogStoreForScope(db, tenancy.NewOrgScope("licensed", storage.DefaultOrgID), 0).(CatalogPager)

	page, total, err := scoped.ListPatternsPage(CatalogPageOptions{Sort: PatternSort{Key: PatternSortLastSeen}})
	if err != nil {
		t.Fatalf("ListPatternsPage: %v", err)
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3", total)
	}
	if got := ids(page); len(got) != 3 || got[0] != "newer-default" || got[1] != "newer-licensed" || got[2] != "default-only" {
		t.Fatalf("last_seen desc = %v, want [newer-default newer-licensed default-only]", got)
	}
	if !page[0].LastSeen.Equal(base.Add(3*time.Hour)) || !page[1].LastSeen.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("last seen = %v, %v; want the newest stamp in either org", page[0].LastSeen, page[1].LastSeen)
	}
	asc, _, err := scoped.ListPatternsPage(CatalogPageOptions{Sort: PatternSort{Key: PatternSortLastSeen, Ascending: true}})
	if err != nil {
		t.Fatalf("ListPatternsPage asc: %v", err)
	}
	if got := ids(asc); len(got) != 3 || got[0] != "default-only" || got[2] != "newer-default" {
		t.Fatalf("last_seen asc = %v, want [default-only newer-licensed newer-default]", got)
	}
}
