package finops

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type failingFinder struct{}

func (failingFinder) Suspect(context.Context, Detected) (SuspectView, *UsageSignal, error) {
	return SuspectView{}, nil, errors.New("store unavailable")
}

type rankedFinder struct{}

func (rankedFinder) Suspect(context.Context, Detected) (SuspectView, *UsageSignal, error) {
	return SuspectView{}, nil, nil
}

func (rankedFinder) Suspects(context.Context, Detected) ([]SuspectView, *UsageSignal, error) {
	var out []SuspectView
	for _, ref := range []string{"a", "b", "c", "d"} {
		out = append(out, SuspectView{State: "found", Summary: ref, Confidence: "possible", Ref: ref})
	}
	return out, nil, nil
}

// TestSuspectStatesFromTheFinder: a finder that cannot read the history
// says so (never "no change found"); a ranker shows at most three.
func TestSuspectStatesFromTheFinder(t *testing.T) {
	src, cfg := natStory()
	svc := NewService(src, newMemStore(), cfg).WithSuspectFinder(failingFinder{})
	if _, err := svc.SyncIncreases(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, err := svc.Increases(context.Background(), Query{Period: "2026-10", Status: "all"})
	if err != nil || len(list.Items) == 0 {
		t.Fatal(err)
	}
	for _, it := range list.Items {
		if it.Suspect.State != "history_incomplete" || it.Suspect.Note == "" || len(it.Suspects) != 0 {
			t.Fatalf("finder error: %+v", it.Suspect)
		}
	}
	svc = NewService(src, newMemStore(), cfg).WithSuspectFinder(rankedFinder{})
	if _, err := svc.SyncIncreases(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _ = svc.Increases(context.Background(), Query{Period: "2026-10", Status: "all"})
	it := list.Items[0]
	if len(it.Suspects) != MaxSuspects || it.Suspect.Ref != "a" || it.Suspects[2].Ref != "c" || it.Suspects[0].ConfidenceWord != "Possible" {
		t.Fatalf("ranked: %+v", it.Suspects)
	}
}

// tiedFinder ties two changes and names no billed resource, as the AWS
// finder does when resource-level cost cannot narrow the line.
type tiedFinder struct{}

func (tiedFinder) Suspect(context.Context, Detected) (SuspectView, *UsageSignal, error) {
	return SuspectView{}, nil, nil
}

func (tiedFinder) Suspects(context.Context, Detected) ([]SuspectView, *UsageSignal, error) {
	note := "Several changes fit this cost line equally well"
	return []SuspectView{
		{State: "found", Summary: "a", Confidence: "possible", Ref: "a", Tied: true, Note: note},
		{State: "found", Summary: "b", Confidence: "possible", Ref: "b", Tied: true, Note: note},
	}, nil, nil
}

// TestTieHintFollowsTheResourceState: a tie suggests turning resource-level
// data on only when the provider answered that it is off. Not read yet
// says the next refresh reads it; Organization billing, an increase that
// is no longer open, and resource data that is available carry no hint.
func TestTieHintFollowsTheResourceState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  func(*SourceStatus)
		closed bool
		want   string
		absent []string
	}{
		{"off", func(st *SourceStatus) {}, false, "turn on resource-level data", nil},
		{"pending", func(st *SourceStatus) { st.ResourceDataPending = true }, false, "next daily cost refresh", []string{"turn on"}},
		{"pending, not open", func(st *SourceStatus) { st.ResourceDataPending = true }, true, "", []string{"turn on", "refresh"}},
		{"organization", func(st *SourceStatus) { st.ResourceDataNotRead = true }, false, "", []string{"turn on", "refresh"}},
		{"available", func(st *SourceStatus) { st.ResourceData = true }, false, "", []string{"turn on", "refresh"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, cfg := natStory()
			src.status.ResourceData = false
			tc.state(&src.status)
			svc := NewService(src, newMemStore(), cfg).WithSuspectFinder(tiedFinder{})
			ctx := context.Background()
			if _, err := svc.SyncIncreases(ctx); err != nil {
				t.Fatal(err)
			}
			list, err := svc.Increases(ctx, Query{Period: "2026-10", Status: "all"})
			if err != nil || len(list.Items) == 0 {
				t.Fatalf("increases %v", err)
			}
			id := list.Items[0].ID
			if tc.closed {
				if _, err := svc.SetIncreaseStatus(ctx, id, StatusChange{Status: StatusExpected, Reason: "launch traffic", Until: MustDate("2026-11-20")}, "admin"); err != nil {
					t.Fatal(err)
				}
			}
			det, err := svc.Increase(ctx, Query{Period: "2026-10"}, id)
			if err != nil {
				t.Fatal(err)
			}
			if len(det.Increase.Suspects) != 2 {
				t.Fatalf("suspects %+v", det.Increase.Suspects)
			}
			for _, sv := range det.Increase.Suspects {
				note := strings.ToLower(sv.Note)
				if !strings.HasPrefix(note, "several changes fit") {
					t.Fatalf("tie note lost: %q", sv.Note)
				}
				if tc.want != "" && !strings.Contains(note, tc.want) {
					t.Fatalf("tie note %q, want %q", sv.Note, tc.want)
				}
				for _, a := range tc.absent {
					if strings.Contains(note, a) {
						t.Fatalf("tie note %q says %q", sv.Note, a)
					}
				}
			}
		})
	}
}
