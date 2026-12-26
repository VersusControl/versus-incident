package storage_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

func eachIncidentStore(t *testing.T, run func(*testing.T, storage.Provider)) {
	t.Run("memory", func(t *testing.T) { run(t, storage.NewMemory()) })
	t.Run("file", func(t *testing.T) {
		store, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		run(t, store)
	})
	t.Run("postgres", func(t *testing.T) { run(t, newTestPostgres(t)) })
}

func saveIncidents(t *testing.T, store storage.Provider, records ...*storage.IncidentRecord) {
	t.Helper()
	for _, rec := range records {
		if err := store.SaveIncident(rec); err != nil {
			t.Fatalf("save %s: %v", rec.ID, err)
		}
	}
}

// listReads calls every read of more than one incident the store has.
func listReads(t *testing.T, store storage.Provider, now time.Time) map[string][]*storage.IncidentRecord {
	t.Helper()
	ctx, scope, start := t.Context(), tenancy.DefaultOrgScope(), now.Add(-time.Hour)
	reads := map[string][]*storage.IncidentRecord{}
	keep := func(name string, records []*storage.IncidentRecord, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		reads[name] = records
	}
	records, err := store.ListIncidents(10)
	keep("list", records, err)
	records, err = store.ListIncidents(0)
	keep("list all", records, err)
	pager := store.(storage.IncidentPager)
	records, err = pager.ListIncidentsPage("", 0, 10)
	keep("page", records, err)
	records, err = pager.ListIncidentsPage(storage.OriginWebhook, 0, 10)
	keep("page of one origin", records, err)
	records, err = store.(storage.IncidentServiceCounter).ListIncidentsByServiceSince("", "checkout", start, 10)
	keep("service", records, err)
	var walked []*storage.IncidentRecord
	err = storage.WalkIncidentsInRange(ctx, store, start, now, func(rec *storage.IncidentRecord) error {
		walked = append(walked, rec)
		return nil
	})
	keep("walk", walked, err)
	if searcher, ok := store.(storage.ScopedSearcher); ok {
		records, err = searcher.SearchIncidentsForScope(scope, "", 10)
		keep("search nothing", records, err)
		records, err = searcher.SearchIncidentsForScope(scope, "only-in-content", 10)
		keep("search", records, err)
	}
	if searcher, ok := store.(storage.IncidentSearchPager); ok {
		records, err = searcher.SearchIncidentsPage("only-in-content", "", 0, 10)
		keep("search page", records, err)
		records, err = searcher.SearchIncidentsPage("only-in-content", storage.OriginWebhook, 0, 10)
		keep("search page of one origin", records, err)
	}
	if lister, ok := store.(storage.RangeLister); ok {
		records, err = lister.ListIncidentsInRange(start, now, 0)
		keep("range", records, err)
	}
	return reads
}

func TestListReadsShowTheFieldsButNeverTheContent(t *testing.T) {
	eachIncidentStore(t, func(t *testing.T, store storage.Provider) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		content := map[string]interface{}{
			"alertname": "Checkout errors",
			"labels":    map[string]interface{}{"service": "checkout", "severity": "critical"},
			"Verdict":   "spike",
			"note":      "only-in-content",
		}
		saveIncidents(t, store, &storage.IncidentRecord{ID: "one", Source: "webhook", CreatedAt: now.Add(-time.Minute), Content: content, NotifyStatus: "failed", NotifyError: "timeout"})
		reads := listReads(t, store, now)
		if len(reads) < 6 {
			t.Fatalf("only %d list reads were checked", len(reads))
		}
		for name, records := range reads {
			if len(records) != 1 {
				t.Errorf("%s returned %d incidents, want 1", name, len(records))
				continue
			}
			rec := records[0]
			if rec.Content != nil {
				t.Errorf("%s returned the content", name)
			}
			got := []string{rec.Title, rec.ServiceLabel(), rec.SeverityLabel(), rec.VerdictLabel(), rec.NotifyStatus, rec.NotifyError}
			if want := []string{"Checkout errors", "checkout", "critical", "spike", "failed", "timeout"}; !reflect.DeepEqual(got, want) {
				t.Errorf("%s shows %q, want %q", name, got, want)
			}
			if !rec.CreatedAt.Equal(now.Add(-time.Minute)) {
				t.Errorf("%s created at %v", name, rec.CreatedAt)
			}
		}
		full, err := store.GetIncident("one")
		if err != nil || !reflect.DeepEqual(full.Content, content) {
			t.Fatalf("one incident's own content = %v, %v, want %v", full.Content, err, content)
		}
	})
}

func TestListReadsCutLongText(t *testing.T) {
	eachIncidentStore(t, func(t *testing.T, store storage.Provider) {
		now := time.Now().UTC()
		long := strings.Repeat("é", 5000)
		saveIncidents(t, store, &storage.IncidentRecord{ID: "long", Service: "checkout", NotifyError: long, OnCallError: long, CreatedAt: now.Add(-time.Minute),
			Content: map[string]interface{}{"title": long, "severity": long, "note": "only-in-content"}})
		for name, records := range listReads(t, store, now) {
			if len(records) != 1 {
				t.Fatalf("%s returned %d incidents, want 1", name, len(records))
			}
			rec := records[0]
			if got := []int{len([]rune(rec.Title)), len([]rune(rec.SeverityLabel())), len([]rune(rec.NotifyError)), len([]rune(rec.OnCallError))}; !reflect.DeepEqual(got, []int{500, 64, 1000, 1000}) {
				t.Errorf("%s text lengths = %v", name, got)
			}
			if !strings.HasPrefix(long, rec.Title) {
				t.Errorf("%s broke a character", name)
			}
		}
		full, err := store.GetIncident("long")
		if err != nil || full.Content["title"] != long || full.NotifyError != long {
			t.Fatalf("the incident itself was cut: %v", err)
		}
	})
}

func TestListedSeverityFollowsADetection(t *testing.T) {
	eachIncidentStore(t, func(t *testing.T, store storage.Provider) {
		now := time.Now().UTC()
		save := func(observed, written string) string {
			t.Helper()
			rec := &storage.IncidentRecord{ID: "detected", Service: "checkout", Source: "agent", CreatedAt: now, DetectionEpisodeID: "episode", DetectionFingerprint: "print",
				HighestObservedSeverity: observed, OccurrenceCount: 1, Content: map[string]interface{}{"Severity": written}}
			if err := store.(storage.DetectionIncidentStore).SaveDetectionIncident(rec); err != nil {
				t.Fatal(err)
			}
			full, err := store.GetIncident("detected")
			if err != nil {
				t.Fatal(err)
			}
			listed, err := store.ListIncidents(1)
			if err != nil || len(listed) != 1 {
				t.Fatalf("list = %v, %v", listed, err)
			}
			if got, want := listed[0].SeverityLabel(), full.SeverityLabel(); got != want {
				t.Fatalf("list shows %q, the incident %q", got, want)
			}
			return listed[0].SeverityLabel()
		}
		save("medium", "medium")
		if got := save("critical", "critical"); got != "critical" {
			t.Fatalf("after an escalation the list shows %q", got)
		}
		if got := save("low", "low"); got != "critical" {
			t.Fatalf("a later low sighting lowered the list to %q", got)
		}
		// A resolve or an acknowledgement saves the whole record again.
		full, err := store.GetIncident("detected")
		if err != nil {
			t.Fatal(err)
		}
		full.Resolved = true
		saveIncidents(t, store, full)
		if listed, err := store.ListIncidents(1); err != nil || listed[0].SeverityLabel() != "critical" || !listed[0].Resolved {
			t.Fatalf("after resolving the list shows %+v, %v", listed, err)
		}
	})
}

func TestCountOpenIncidentsByService(t *testing.T) {
	eachIncidentStore(t, func(t *testing.T, store storage.Provider) {
		now := time.Now().UTC()
		id := 0
		add := func(org, service string, resolved bool, content map[string]interface{}) {
			id++
			saveIncidents(t, store, &storage.IncidentRecord{ID: fmt.Sprintf("i-%02d", id), OrgID: org, Service: service, Resolved: resolved, Content: content, CreatedAt: now.Add(-time.Duration(id) * time.Hour)})
		}
		add("org-a", "db", false, nil)
		add("org-a", "", false, map[string]interface{}{"service": "worker"})
		add("org-a", "worker", false, nil)
		for range 3 {
			add("org-a", "api", false, nil)
		}
		add("org-a", "api", true, nil)
		add("org-a", "", false, nil)
		add("org-b", "api", false, nil)

		counts, more, err := storage.CountOpenIncidentsByService(t.Context(), store, "org-a", nil, 10)
		if want := map[string]int{"api": 3, "worker": 2, "db": 1}; err != nil || more || !reflect.DeepEqual(counts, want) {
			t.Fatalf("counts = %v more=%v err=%v, want %v", counts, more, err, want)
		}
		counts, more, err = storage.CountOpenIncidentsByService(t.Context(), store, "org-a", nil, 2)
		if want := map[string]int{"api": 3, "worker": 2}; err != nil || !more || !reflect.DeepEqual(counts, want) {
			t.Fatalf("counts of the two busiest = %v more=%v err=%v, want %v", counts, more, err, want)
		}
		counts, more, err = storage.CountOpenIncidentsByService(t.Context(), store, "org-a", []string{"idle", "db"}, 2)
		if want := map[string]int{"api": 3, "db": 1}; err != nil || !more || !reflect.DeepEqual(counts, want) {
			t.Fatalf("counts with db first = %v more=%v err=%v, want %v", counts, more, err, want)
		}
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		if _, _, err := storage.CountOpenIncidentsByService(ended, store, "org-a", nil, 10); !errors.Is(err, context.Canceled) {
			t.Fatalf("after the caller left: %v", err)
		}
	})
}

func TestWalkIncidentsKeepsToTheWindowAndTheScope(t *testing.T) {
	eachIncidentStore(t, func(t *testing.T, store storage.Provider) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		saveIncidents(t, store,
			&storage.IncidentRecord{ID: "before", CreatedAt: now.Add(-3 * time.Hour)},
			&storage.IncidentRecord{ID: "at-start", CreatedAt: now.Add(-2 * time.Hour)},
			&storage.IncidentRecord{ID: "licensed", OrgID: "licensed", CreatedAt: now.Add(-90 * time.Minute)},
			&storage.IncidentRecord{ID: "foreign", OrgID: "foreign", CreatedAt: now.Add(-80 * time.Minute)},
			&storage.IncidentRecord{ID: "inside", CreatedAt: now.Add(-time.Hour)},
			&storage.IncidentRecord{ID: "at-end", CreatedAt: now},
		)
		walk := func(end time.Time, stopAt string) ([]string, error) {
			var ids []string
			err := storage.WalkIncidentsInRangeForScope(t.Context(), store, tenancy.NewOrgScope("licensed", storage.DefaultOrgID), now.Add(-2*time.Hour), end, func(rec *storage.IncidentRecord) error {
				ids = append(ids, rec.ID)
				if rec.ID == stopAt {
					return errors.New("stopped")
				}
				return nil
			})
			return ids, err
		}
		contains := func(ids []string, want ...string) bool {
			have := map[string]bool{}
			for _, id := range ids {
				have[id] = true
			}
			for _, id := range want {
				if !have[id] {
					return false
				}
			}
			return len(ids) == len(want)
		}
		if ids, err := walk(now, ""); err != nil || !contains(ids, "at-start", "licensed", "inside") {
			t.Fatalf("window = %v, %v", ids, err)
		}
		if ids, err := walk(time.Time{}, ""); err != nil || !contains(ids, "at-start", "licensed", "inside", "at-end") {
			t.Fatalf("open window = %v, %v", ids, err)
		}
		if ids, err := walk(now, "inside"); err == nil || ids[len(ids)-1] != "inside" {
			t.Fatalf("a visit error did not stop the walk: %v, %v", ids, err)
		}
	})
}

// Every path that changes a detected incident's severity changes what the list
// shows, and a stale copy saved later changes neither.
func TestListedSeverityFollowsAnEpisode(t *testing.T) {
	eachIncidentStore(t, func(t *testing.T, store storage.Provider) {
		episodes := store.(storage.DetectionEpisodeStore)
		now := time.Now().UTC().Truncate(time.Microsecond)
		occur := func(severity string, at time.Time, existingOnly bool) storage.DetectionEpisodeDecision {
			t.Helper()
			decision, err := episodes.RecordDetectionOccurrence(storage.DetectionOccurrence{
				Identity:  storage.DetectionIdentity{AgentKind: "detect", Source: "loki", Service: "checkout", SignalKind: "logs", ConditionKey: "errors"},
				Frequency: 1, Severity: severity, ReceivedAt: at, ExistingOnly: existingOnly,
			})
			if err != nil {
				t.Fatal(err)
			}
			return decision
		}
		same := func(step, want string) {
			t.Helper()
			listed, err := store.ListIncidents(1)
			if err != nil || len(listed) != 1 {
				t.Fatalf("%s: list = %v, %v", step, listed, err)
			}
			full, err := store.GetIncident(listed[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			if got := listed[0].SeverityLabel(); got != want || full.SeverityLabel() != want {
				t.Errorf("%s: the list shows %q, the incident %q, want %q", step, got, full.SeverityLabel(), want)
			}
		}
		first := occur("medium", now, false)
		if err := store.(storage.DetectionIncidentStore).SaveDetectionIncident(&storage.IncidentRecord{ID: first.IncidentID, Service: "checkout", Origin: storage.OriginAIDetect, CreatedAt: now,
			DetectionEpisodeID: first.EpisodeID, HighestObservedSeverity: "medium", OccurrenceCount: 1, Content: map[string]interface{}{"Severity": "medium"}}); err != nil {
			t.Fatal(err)
		}
		same("first sighting", "medium")
		occur("high", now.Add(time.Second), true)
		same("sighting of a known incident", "high")
		occur("critical", now.Add(2*time.Second), false)
		if err := episodes.CompleteDetectionNotification(storage.DetectionNotificationCompletion{EpisodeID: first.EpisodeID, ClaimToken: first.ClaimToken, Outcome: "sent", CompletedAt: now.Add(3 * time.Second)}); err != nil {
			t.Fatal(err)
		}
		same("notification after an escalation", "critical")
		stale, err := store.GetIncident(first.IncidentID)
		if err != nil {
			t.Fatal(err)
		}
		stale.Content["Severity"] = "low"
		saveIncidents(t, store, stale)
		same("stale copy saved", "critical")
	})
}

// A row saved before the columns existed keeps saying so until a save has a
// severity and a verdict to write.
func TestSavingAnOldIncidentAgainKeepsItRecognisable(t *testing.T) {
	store := newTestPostgres(t)
	db := store.(storage.SQLAccessor).DB()
	detection := store.(storage.DetectionIncidentStore)
	record := func(content map[string]interface{}) *storage.IncidentRecord {
		return &storage.IncidentRecord{ID: "old", Service: "checkout", CreatedAt: time.Now().UTC(), DetectionEpisodeID: "episode", DetectionFingerprint: "print", Content: content}
	}
	unfilled := func(step string, want bool) {
		t.Helper()
		var severity, verdict bool
		if err := db.QueryRow(`SELECT severity IS NULL, verdict IS NULL FROM vs_incidents WHERE id = 'old'`).Scan(&severity, &verdict); err != nil {
			t.Fatal(err)
		}
		if severity != want || verdict != want {
			t.Errorf("%s: severity unfilled=%v, verdict unfilled=%v, want %v", step, severity, verdict, want)
		}
	}
	if err := detection.SaveDetectionIncident(record(nil)); err != nil {
		t.Fatal(err)
	}
	unfilled("a new incident", false)
	if _, err := db.Exec(`UPDATE vs_incidents SET severity = NULL, verdict = NULL, content = '{"Severity": "high", "Verdict": "spike"}' WHERE id = 'old'`); err != nil {
		t.Fatal(err)
	}
	if err := detection.SaveDetectionIncident(record(nil)); err != nil {
		t.Fatal(err)
	}
	unfilled("a detection save without them", true)
	saveIncidents(t, store, record(nil))
	unfilled("an incident save without them", true)
	if err := detection.SaveDetectionIncident(record(map[string]interface{}{"Severity": "high", "Verdict": "spike"})); err != nil {
		t.Fatal(err)
	}
	unfilled("a detection save with them", false)
}

// A row saved before the columns existed lists without a severity and still
// opens in full.
func TestIncidentSavedBeforeTheListColumns(t *testing.T) {
	store := newTestPostgres(t)
	now := time.Now().UTC()
	saveIncidents(t, store, &storage.IncidentRecord{ID: "old", Service: "checkout", CreatedAt: now, Content: map[string]interface{}{"severity": "high"}})
	if _, err := store.(storage.SQLAccessor).DB().Exec(`UPDATE vs_incidents SET severity = NULL, verdict = NULL WHERE id = 'old'`); err != nil {
		t.Fatal(err)
	}
	listed, err := store.ListIncidents(1)
	if err != nil || len(listed) != 1 || listed[0].SeverityLabel() != "" {
		t.Fatalf("old row = %+v, %v", listed, err)
	}
	count, severities, err := store.(storage.IncidentServiceCounter).CountIncidentsByServiceSince("", "checkout", now.Add(-time.Hour))
	if err != nil || count != 1 || severities[""] != 1 {
		t.Fatalf("old row counts = %d %v, %v", count, severities, err)
	}
	full, err := store.GetIncident("old")
	if err != nil || full.SeverityLabel() != "high" {
		t.Fatalf("old incident = %+v, %v", full, err)
	}
}

// Whoever has the acknowledge link can acknowledge the incident, so an answer
// never holds it, and the stored record keeps it for the messages.
func TestShownIncidentLeavesOutTheAcknowledgeLink(t *testing.T) {
	eachIncidentStore(t, func(t *testing.T, store storage.Provider) {
		const link = "https://versus.example.com/api/incidents/ack/linked?token=t0ken"
		saveIncidents(t, store, &storage.IncidentRecord{ID: "linked", CreatedAt: time.Now(), Content: map[string]any{"AckURL": link, "Message": "disk full"}})
		for range 2 { // the second time shows that the first changed nothing
			rec, err := store.GetIncident("linked")
			if err != nil {
				t.Fatal(err)
			}
			if rec.Content["AckURL"] != link {
				t.Fatalf("stored content %v has lost its link", rec.Content)
			}
			shown := storage.ShownIncident(rec)
			if want := map[string]any{"Message": "disk full"}; shown.ID != "linked" || !reflect.DeepEqual(shown.Content, want) {
				t.Errorf("shown %s %v, want %v", shown.ID, shown.Content, want)
			}
		}
	})
	content := map[string]any{"ackurl": 1, "ACKURL": 2, "AckURLs": 3}
	if shown := storage.ShownContent(content); !reflect.DeepEqual(shown, map[string]any{"AckURLs": 3}) || len(content) != 3 {
		t.Errorf("shown %v of %v", shown, content)
	}
	if storage.ShownIncident(nil) != nil || storage.ShownContent(nil) != nil {
		t.Error("nothing became something")
	}
}

// A search that found the link would tell it to whoever guesses its parts.
func TestSearchDoesNotLookInTheAcknowledgeLink(t *testing.T) {
	store := newTestPostgres(t)
	now := time.Now()
	saveIncidents(t, store,
		&storage.IncidentRecord{ID: "linked", Title: "one", CreatedAt: now, Content: map[string]any{"AckURL": "https://versus.example.com/ack?token=t0ken", "Message": "disk full"}},
		&storage.IncidentRecord{ID: "without", Title: "two", CreatedAt: now, Content: map[string]any{"Message": "disk full"}},
		&storage.IncidentRecord{ID: "empty", Title: "three", CreatedAt: now},
		// A word of the link that is in the rest too is found.
		&storage.IncidentRecord{ID: "twice", Title: "four", CreatedAt: now, Content: map[string]any{"AckURL": "https://versus.example.com/both", "Other": "both"}})
	scope := tenancy.DefaultOrgScope()
	for query, want := range map[string]int{"t0k": 0, "ack?token": 0, "AckURL": 0, "disk full": 2, "three": 1,
		`"AckURL`: 0, `": "https`: 0, `ken", "Mess`: 0, `"Message": "disk`: 2, `k\`: 0, "100%": 0, "_": 0, "t0ken_": 0, "both": 1} {
		found := map[string]int{}
		keep := func(name string, count int, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			found[name] = count
		}
		records, err := store.(storage.Searcher).SearchIncidents(query, 10)
		keep("search", len(records), err)
		records, err = store.(storage.ScopedSearcher).SearchIncidentsForScope(scope, query, 10)
		keep("search of a scope", len(records), err)
		pager := store.(storage.IncidentSearchPager)
		records, err = pager.SearchIncidentsPage(query, "", 0, 10)
		keep("page", len(records), err)
		records, err = pager.SearchIncidentsPage(query, storage.OriginWebhook, 0, 10)
		keep("page of one origin", len(records), err)
		counts, err := pager.CountIncidentsMatching(query)
		keep("count", counts.Total, err)
		byStatus, err := store.(interface {
			CountIncidentsMatchingByStatus(string) (storage.IncidentStatusCounts, error)
		}).CountIncidentsMatchingByStatus(query)
		keep("count by status", byStatus.Total.Total, err)
		for name, count := range found {
			if count != want {
				t.Errorf("%s for %q finds %d, want %d", name, query, count, want)
			}
		}
	}
}
