package storage

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

var historyStart = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

// historyIncident is incident n, one minute after n-1, with a text of size
// bytes.
func historyIncident(n, size int) *IncidentRecord {
	return &IncidentRecord{
		ID: fmt.Sprintf("inc-%03d", n), CreatedAt: historyStart.Add(time.Duration(n) * time.Minute),
		Content: map[string]interface{}{"text": strings.Repeat("x", size)},
	}
}

// historyLimit fits n incidents of size bytes, and not one more.
func historyLimit(n, size int) int64 {
	return int64(n)*incidentBytes(historyIncident(0, size)) + int64(size)/2
}

func openHistory(t *testing.T, dir string, maxBytes int64) *fileProvider {
	t.Helper()
	provider, err := NewFile(FileOptions{DataDir: dir, MaxHistoryBytes: maxBytes})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	return provider.(*fileProvider)
}

func keptIDs(t *testing.T, p *fileProvider) []string {
	t.Helper()
	records, err := p.ListIncidents(0)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(records))
	for _, rec := range records {
		ids = append(ids, rec.ID)
	}
	return ids
}

func requireIDs(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("kept %v, want %v (newest first)", got, want)
	}
}

// Both save paths keep the newest incidents that fit the byte limit, in memory
// and on disk.
func TestFileHistoryKeepsTheNewestWithinTheByteLimit(t *testing.T) {
	const size = 10 << 10
	limit := historyLimit(3, size)
	for name, save := range map[string]func(*fileProvider, *IncidentRecord) error{
		"alert":     (*fileProvider).SaveIncident,
		"detection": (*fileProvider).SaveDetectionIncident,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			p := openHistory(t, dir, limit)
			for n := range 10 {
				if err := save(p, historyIncident(n, size)); err != nil {
					t.Fatal(err)
				}
			}
			requireIDs(t, keptIDs(t, p), "inc-009", "inc-008", "inc-007")
			requireIDs(t, keptIDs(t, openHistory(t, dir, 0)), "inc-009", "inc-008", "inc-007")
		})
	}
}

// An update that makes a stored incident larger counts against the limit.
func TestFileHistoryCountsAnUpdateInPlace(t *testing.T) {
	limit := historyLimit(4, 10<<10)
	for name, save := range map[string]func(*fileProvider, *IncidentRecord) error{
		"alert":     (*fileProvider).SaveIncident,
		"detection": (*fileProvider).SaveDetectionIncident,
	} {
		t.Run(name, func(t *testing.T) {
			p := openHistory(t, t.TempDir(), limit)
			for n := range 4 {
				if err := p.SaveIncident(historyIncident(n, 10<<10)); err != nil {
					t.Fatal(err)
				}
			}
			if err := save(p, historyIncident(3, 20<<10)); err != nil {
				t.Fatal(err)
			}
			requireIDs(t, keptIDs(t, p), "inc-003", "inc-002", "inc-001")
		})
	}
}

func TestFileHistoryAlwaysKeepsTheNewestIncident(t *testing.T) {
	dir := t.TempDir()
	p := openHistory(t, dir, 1)
	for n := range 3 {
		if err := p.SaveIncident(historyIncident(n, 1<<10)); err != nil {
			t.Fatal(err)
		}
	}
	requireIDs(t, keptIDs(t, p), "inc-002")
	requireIDs(t, keptIDs(t, openHistory(t, dir, 1)), "inc-002")
}

// Many small values need far more memory than text, so the limit must not be
// the size of the JSON.
func TestFileHistoryCountsMemoryNotText(t *testing.T) {
	list := make([]interface{}, 10_000)
	for i := range list {
		list[i] = map[string]interface{}{}
	}
	rec := &IncidentRecord{ID: "a", Content: map[string]interface{}{"list": list}}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if got := incidentBytes(rec); got < int64(len(list))*(interfaceBytes+mapHeaderBytes) {
		t.Fatalf("estimated %d bytes for %d empty objects (%d bytes of JSON)", got, len(list), len(raw))
	}
}

// A file from an earlier version, indented and over the limit, opens with only
// the newest incidents in memory, whatever their order in the file. The file
// itself changes on the first save.
func TestFileHistoryOverTheLimitIsTrimmedOnTheFirstSave(t *testing.T) {
	const size = 10 << 10
	dir := t.TempDir()
	var records []*IncidentRecord
	for _, n := range []int{5, 0, 3, 1, 4, 2} {
		records = append(records, historyIncident(n, size))
	}
	raw, err := json.MarshalIndent(map[string]any{"version": 1, "updated_at": historyStart, "incidents": records}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, incidentsFile)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	p := openHistory(t, dir, historyLimit(3, size))
	requireIDs(t, keptIDs(t, p), "inc-005", "inc-004", "inc-003")
	if onDisk, _ := os.ReadFile(path); string(onDisk) != string(raw) {
		t.Fatal("opening the store changed the file")
	}
	if err := p.SaveIncident(historyIncident(6, size)); err != nil {
		t.Fatal(err)
	}
	requireIDs(t, keptIDs(t, openHistory(t, dir, 0)), "inc-006", "inc-005", "inc-004")
}

// What is written record by record reads back unchanged, an empty history
// included, and a damaged file is still refused.
func TestFileHistoryRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := openHistory(t, dir, 0)
	acked := historyStart.Add(time.Hour)
	want := historyIncident(1, 0)
	want.OrgID, want.Title, want.AckedAt = DefaultOrgID, "<b>\"quoted\" \u2028 title</b>", &acked
	want.Content = map[string]interface{}{"n": 1.5, "null": nil, "list": []interface{}{true, "a"}, "map": map[string]interface{}{"k": "v"}}
	for _, rec := range []*IncidentRecord{historyIncident(0, 0), want} {
		if err := p.SaveIncident(rec); err != nil {
			t.Fatal(err)
		}
	}
	got, err := openHistory(t, dir, 0).GetIncident(want.ID)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("read back %+v (%v), want %+v", got, err, want)
	}
	raw, err := os.ReadFile(filepath.Join(dir, incidentsFile))
	if err != nil || !json.Valid(raw) {
		t.Fatalf("the file is not JSON: %v", err)
	}

	for name, text := range map[string]string{
		"empty list": `{"version":1,"updated_at":"2026-03-01T00:00:00Z","incidents":[]}`,
		"null list":  `{"version":1,"incidents":null}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, incidentsFile), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if ids := keptIDs(t, openHistory(t, dir, 0)); len(ids) != 0 {
			t.Fatalf("%s: kept %v", name, ids)
		}
	}
	for name, text := range map[string]string{
		"empty": "", "cut short": string(raw[:len(raw)-10]), "followed by more": string(raw) + "{}", "another shape": `{"incidents":{}}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, incidentsFile), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFile(FileOptions{DataDir: dir}); err == nil {
			t.Fatalf("%s: a damaged history file was accepted", name)
		}
	}
}

// Saved analyses have a byte limit too: their tool output comes from the
// systems being investigated.
func TestFileAnalysesKeepTheNewestWithinTheByteLimit(t *testing.T) {
	dir := t.TempDir()
	p := openHistory(t, dir, 0)
	output, err := json.Marshal(strings.Repeat("x", maxAnalysesBytes/4))
	if err != nil {
		t.Fatal(err)
	}
	for n := range 6 {
		if err := p.SaveAnalysis(&AnalysisRecord{
			ID: fmt.Sprintf("an-%d", n), RequestedAt: historyStart.Add(time.Duration(n) * time.Minute), Status: "ok",
			ToolCalls: []AnalysisToolCall{{Name: "logs", Output: output}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for name, store := range map[string]*fileProvider{"after saving": p, "after reopening": openHistory(t, dir, 0)} {
		records, err := store.ListAnalyses(0)
		if err != nil || len(records) != 3 || records[0].ID != "an-5" || records[2].ID != "an-3" {
			t.Fatalf("%s: kept %d analyses (%v), want the newest three", name, len(records), err)
		}
	}
}

// An alert nested deeper than JSON can be read back is stored up to the depth
// limit, stays small on disk and never keeps the store from opening.
func TestFileHistoryLimitsNesting(t *testing.T) {
	var deep interface{} = "end"
	for range 9_999 {
		deep = []interface{}{deep}
	}
	for name, save := range map[string]func(*fileProvider, *IncidentRecord) error{
		"alert": (*fileProvider).SaveIncident, "detection": (*fileProvider).SaveDetectionIncident,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			p := openHistory(t, dir, 0)
			rec := historyIncident(1, 0)
			rec.Content = map[string]interface{}{"title": "kept", "deep": deep}
			if err := save(p, rec); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(dir, incidentsFile))
			if err != nil || len(raw) > 4<<10 || !strings.Contains(string(raw), tooDeep) {
				t.Fatalf("file of %d bytes (%v), want a short one with the note", len(raw), err)
			}
			got, err := openHistory(t, dir, 0).GetIncident(rec.ID)
			if err != nil || got.Content["title"] != "kept" {
				t.Fatalf("read back %v (%v)", got, err)
			}
			if !reflect.DeepEqual(rec.Content["deep"], deep) {
				t.Fatal("saving changed the caller's alert")
			}
		})
	}
}

func TestCompactReaderKeepsStrings(t *testing.T) {
	const text = "{ \"a b\" : \"x \\\" y \\\\\" ,\n\t\"c\": [ 1 , \" \" ] }\r\n"
	const want = "{\"a b\":\"x \\\" y \\\\\",\"c\":[1,\" \"]}"
	got, err := io.ReadAll(&compactReader{r: iotest.OneByteReader(strings.NewReader(text))})
	if err != nil || string(got) != want {
		t.Fatalf("got %s (%v), want %s", got, err, want)
	}
}
