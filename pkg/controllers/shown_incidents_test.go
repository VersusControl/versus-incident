package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/storage"

	"github.com/gofiber/fiber/v2"
)

// incidentApp serves the incident and analysis routes over store.
func incidentApp(t *testing.T, store storage.Provider) *fiber.App {
	t.Helper()
	services.SetStorage(store)
	t.Cleanup(func() { services.SetStorage(nil) })
	app := fiber.New()
	controller := &IncidentAdminController{}
	incidents := app.Group("/incidents")
	incidents.Get("/", controller.list)
	incidents.Get("/:id", controller.get)
	incidents.Get("/:id/analyses", controller.listAnalyses)
	incidents.Post("/:id/analyze", controller.analyze)
	app.Get("/analyses", controller.listAllAnalyses)
	app.Get("/analyses/:analysis_id", controller.getAnalysis)
	return app
}

func textOf(t *testing.T, app *fiber.App, method, path string) (int, string) {
	t.Helper()
	resp, err := app.Test(httptest.NewRequest(method, path, nil), -1)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// repeatingAgent keeps the task it got and writes all of it in its analysis, as
// a model may do.
type repeatingAgent struct{ task string }

func (a *repeatingAgent) Name() string          { return "repeating" }
func (a *repeatingAgent) Kind() core.AITaskKind { return core.AITaskAnalyze }
func (a *repeatingAgent) Run(_ context.Context, task core.AITask) (*core.AICallResult, error) {
	text, err := json.Marshal(task)
	a.task = string(text)
	return &core.AICallResult{RawResponse: a.task, Finding: &core.AIFinding{Summary: a.task}}, err
}

// Whoever has the acknowledge link can acknowledge the incident, so no answer
// and no AI model gets it.
func TestAcknowledgeLinkIsInNoAnswer(t *testing.T) {
	store := storage.NewMemory()
	if err := store.SaveIncident(&storage.IncidentRecord{ID: "inc-1", Title: "disk", CreatedAt: time.Now(), Content: map[string]any{"AckURL": "https://x.example.com/ack?token=t0ken", "Message": "disk full", "severity": "high"}}); err != nil {
		t.Fatal(err)
	}
	app := incidentApp(t, store)
	agent := &repeatingAgent{}
	services.SetAnalyzeAgent(agent)
	t.Cleanup(func() { services.SetAnalyzeAgent(nil) })

	if status, answer := textOf(t, app, http.MethodPost, "/incidents/inc-1/analyze"); status >= 300 {
		t.Fatalf("the analysis answers %d %s", status, answer)
	}
	if !strings.Contains(agent.task, "disk full") || !strings.Contains(agent.task, `"high"`) {
		t.Errorf("the agent got %s, want the content and its severity", agent.task)
	}
	texts := map[string]string{"the task of the agent": agent.task}
	analyses, err := store.ListAnalyses(1)
	if err != nil || len(analyses) != 1 {
		t.Fatalf("%d analyses, %v", len(analyses), err)
	}
	for _, path := range []string{"/incidents", "/incidents?page_size=10", "/incidents/inc-1", "/incidents/inc-1/analyses", "/analyses", "/analyses/" + analyses[0].ID} {
		status, answer := textOf(t, app, http.MethodGet, path)
		if status != 200 {
			t.Fatalf("%s answers %d %s", path, status, answer)
		}
		texts[path] = answer
	}
	if !strings.Contains(texts["/incidents/inc-1"], "disk full") {
		t.Errorf("the incident answers %s, want its content", texts["/incidents/inc-1"])
	}
	for where, text := range texts {
		if strings.Contains(text, "t0ken") || strings.Contains(strings.ToLower(text), "ackurl") {
			t.Errorf("the link is in %s", where)
		}
	}
	if rec, err := store.GetIncident("inc-1"); err != nil || rec.Content["AckURL"] == nil {
		t.Errorf("the stored incident has lost its link, %v", err)
	}
}

// Text with < and & is not written as six characters each, which would make a
// large alert several times larger.
func TestIncidentAnswerIsAboutAsLargeAsTheAlert(t *testing.T) {
	text := strings.Repeat("<&>", 100_000)
	store := storage.NewMemory()
	if err := store.SaveIncident(&storage.IncidentRecord{ID: "inc-1", CreatedAt: time.Now(), Content: map[string]any{"Message": text}}); err != nil {
		t.Fatal(err)
	}
	_, answer := textOf(t, incidentApp(t, store), http.MethodGet, "/incidents/inc-1")
	var got struct{ Content map[string]string }
	if err := json.Unmarshal([]byte(answer), &got); err != nil || got.Content["Message"] != text {
		t.Fatalf("the message is not the same, %v", err)
	}
	if len(answer) > len(text)+2_000 {
		t.Errorf("%d bytes for a message of %d", len(answer), len(text))
	}
}

// What the pages of the API hold at most.
const (
	pageRows  = 200
	pageBytes = 2 << 20
)

// However many incidents a caller asks for, it gets a page, and next_offset
// leads through all of them.
func TestIncidentPagesAreLimited(t *testing.T) {
	const count = 2*pageRows + 50
	memory := storage.NewMemory()
	for i := range count {
		if err := memory.SaveIncident(&storage.IncidentRecord{ID: fmt.Sprintf("inc-%d", i), CreatedAt: time.Now().Add(-time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	for name, store := range map[string]storage.Provider{"pages": memory, "no pages": nonPagerStore{memory}} {
		app := incidentApp(t, store)
		for _, query := range []string{"", "?page_size=5000", "?limit=5000", "?limit=5000&page_size=5000", "?page=1&page_size=5000"} {
			var got struct{ Incidents []storage.IncidentRecord }
			if _, answer := textOf(t, app, http.MethodGet, "/incidents"+query); json.Unmarshal([]byte(answer), &got) != nil || len(got.Incidents) != pageRows {
				t.Errorf("%s: %q gives %d incidents, want %d", name, query, len(got.Incidents), pageRows)
			}
		}
	}
	app := incidentApp(t, memory)
	seen := map[string]bool{}
	for offset := new(int); offset != nil; {
		var got struct {
			Incidents  []storage.IncidentRecord
			NextOffset *int `json:"next_offset"`
		}
		if _, answer := textOf(t, app, http.MethodGet, fmt.Sprintf("/incidents?page_size=5000&offset=%d", *offset)); json.Unmarshal([]byte(answer), &got) != nil {
			t.Fatal(answer)
		}
		for _, row := range got.Incidents {
			seen[row.ID] = true
		}
		if got.NextOffset != nil && *got.NextOffset <= *offset {
			t.Fatalf("offset %d leads to %d", *offset, *got.NextOffset)
		}
		offset = got.NextOffset
	}
	if len(seen) != count {
		t.Errorf("the pages show %d incidents, want %d", len(seen), count)
	}
}

// A page of analyses ends at its size in bytes too, and the next one goes on
// from there.
func TestAnalysisPagesAreLimited(t *testing.T) {
	for _, tc := range []struct {
		name             string
		count, textBytes int
		wantFirst        int
	}{
		{"many", pageRows + 30, 10, pageRows},
		{"large", 30, pageBytes / 20, 9},
		{"one larger than a page", 3, pageBytes, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory := storage.NewMemory()
			for i := tc.count - 1; i >= 0; i-- { // the oldest first
				if err := memory.SaveAnalysis(&storage.AnalysisRecord{ID: fmt.Sprintf("an-%d", i), IncidentID: "inc-1", RequestedAt: time.Now().Add(-time.Duration(i) * time.Second), Status: "ok", RawResponse: strings.Repeat("x", tc.textBytes)}); err != nil {
					t.Fatal(err)
				}
			}
			type page struct {
				Analyses   []storage.AnalysisRecord
				More       bool
				NextOffset *int `json:"next_offset"`
			}
			read := func(app *fiber.App, path string) (got page) {
				t.Helper()
				if _, answer := textOf(t, app, http.MethodGet, path); json.Unmarshal([]byte(answer), &got) != nil {
					t.Fatal(answer)
				}
				return got
			}
			if got := read(incidentApp(t, nonPagerStore{memory}), "/analyses?limit=5000"); len(got.Analyses) != tc.wantFirst {
				t.Errorf("without pages %d analyses, want %d", len(got.Analyses), tc.wantFirst)
			}
			app := incidentApp(t, memory)
			if got := read(app, "/incidents/inc-1/analyses?limit=5000"); len(got.Analyses) != tc.wantFirst || !got.More {
				t.Errorf("one incident gives %d analyses, more %t, want %d and more", len(got.Analyses), got.More, tc.wantFirst)
			}
			var ids []string
			for offset := new(int); offset != nil; {
				got := read(app, fmt.Sprintf("/analyses?page_size=5000&offset=%d", *offset))
				if *offset == 0 && len(got.Analyses) != tc.wantFirst {
					t.Errorf("the first page has %d analyses, want %d", len(got.Analyses), tc.wantFirst)
				}
				if got.NextOffset != nil && *got.NextOffset <= *offset {
					t.Fatalf("offset %d leads to %d", *offset, *got.NextOffset)
				}
				for _, rec := range got.Analyses {
					ids = append(ids, rec.ID)
				}
				offset = got.NextOffset
			}
			for i, id := range ids {
				if id != fmt.Sprintf("an-%d", i) {
					t.Fatalf("analysis %d is %s", i, id)
				}
			}
			if len(ids) != tc.count {
				t.Errorf("the pages show %d analyses, want %d", len(ids), tc.count)
			}
		})
	}
}

func TestReadAnalysesReportsAFailure(t *testing.T) {
	failed := errors.New("no connection")
	calls := 0
	_, _, err := readAnalyses(100, func(_, count int) ([]*storage.AnalysisRecord, error) {
		if calls++; calls == 2 {
			return nil, failed
		}
		recs := make([]*storage.AnalysisRecord, count)
		for i := range recs {
			recs[i] = &storage.AnalysisRecord{}
		}
		return recs, nil
	})
	if !errors.Is(err, failed) {
		t.Errorf("error %v, want the failure and no short page", err)
	}
}
