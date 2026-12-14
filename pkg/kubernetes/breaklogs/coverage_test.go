package breaklogs

import (
	"testing"
	"time"
)

func TestCoverageRequiresAffirmativeIntervalsAndPreservesReasons(t *testing.T) {
	from := time.Now().UTC().Add(-time.Hour)
	to := from.Add(time.Hour)
	if got := Cover(from, to, nil, nil, false); got.State != "none" || !got.Tip || len(got.Gaps) != 1 {
		t.Fatalf("empty: %+v", got)
	}
	if got := Cover(from, to, []Gap{{From: from, To: to}}, nil, false); got.State != "complete" || got.Tip {
		t.Fatalf("full: %+v", got)
	}
	for _, reason := range []string{"restarted_since", "pod_deleted", "capture_late", "rotated", "forbidden", "budget"} {
		got := Cover(from, to, []Gap{{From: from, To: to}}, []Gap{{From: from, To: from.Add(time.Minute), Reason: reason}}, false)
		if got.State != "partial" || got.Reason != reason || !got.Tip {
			t.Fatalf("reason: %+v", got)
		}
		got = Cover(from, to, nil, got.Gaps, true)
		if got.State != "complete" || got.Tip {
			t.Fatalf("linked: %+v", got)
		}
	}
	intervals := []Gap{{From: to.Add(-time.Minute), To: to}, {From: from, To: from.Add(time.Minute)}}
	before := intervals[0]
	Cover(from, to, intervals, nil, false)
	if intervals[0] != before {
		t.Fatal("coverage mutated input")
	}
}

func TestCoverObservedFutureIsPendingWithoutUnavailableTip(t *testing.T) {
	now := time.Now().UTC()
	from, to := now.Add(-time.Minute), now.Add(2*time.Minute)
	got := CoverObserved(from, to, now, []Gap{{From: from, To: now}}, nil)
	if got.State != "pending" || got.Tip || got.Reason != "pending" || len(got.Gaps) != 1 || !got.Gaps[0].From.Equal(now) || got.Gaps[0].Reason != "pending" {
		t.Fatalf("future became unavailable: %+v", got)
	}
	got = CoverObserved(now.Add(time.Minute), to, now, nil, nil)
	if got.State != "pending" || got.Tip || len(got.Gaps) != 1 || !got.Gaps[0].From.Equal(now.Add(time.Minute)) {
		t.Fatalf("wholly future window became unavailable: %+v", got)
	}
	for _, reason := range []string{"budget", "pod_deleted", "forbidden", "capture_late", "rotated", "restarted_since"} {
		got = CoverObserved(from, to, now, []Gap{{From: from, To: now}}, []Gap{{From: from, To: now, Reason: reason}})
		if !got.Tip || got.Reason != reason || len(got.Gaps) != 2 || got.Gaps[1].Reason != "pending" {
			t.Fatalf("future hid completed interval %s: %+v", reason, got)
		}
	}
	got = CoverObserved(from, to, now, []Gap{{From: from, To: now}}, []Gap{{From: from, To: from, Reason: "rotated"}})
	if !got.Tip || got.Reason != "rotated" {
		t.Fatalf("future hid completed boundary truncation: %+v", got)
	}
}

func TestAssessInfersContainerCoverageReasons(t *testing.T) {
	now := time.Now().UTC()
	from := now.Add(-time.Hour)
	item := testSnapshot(now, "pod")
	item.From = from
	item.Restarts = 1
	base := ContainerObservation{PodUID: "pod", Container: "app", Slot: "previous", Restarts: 1}
	if got := Assess(from, now, []Snapshot{item}, base); got.State != "complete" {
		t.Fatal("complete", got)
	}
	for _, reason := range []string{"restarted_since", "pod_deleted", "capture_late", "rotated", "forbidden", "budget"} {
		observation := base
		samples := []Snapshot{item}
		switch reason {
		case "restarted_since":
			observation.Restarts = 3
		case "pod_deleted":
			samples = nil
			observation.Deleted = true
		case "capture_late":
			samples[0].From = from.Add(time.Minute)
		case "rotated":
			samples[0].Truncated = true
		case "forbidden":
			observation.Forbidden = true
		case "budget":
			observation.Deferred = true
		}
		got := Assess(from, now, samples, observation)
		if got.State == "complete" || got.Reason != reason || !got.Tip {
			t.Fatalf("%s: %+v", reason, got)
		}
	}
}

func TestEmptySnapshotCannotCloseCoverage(t *testing.T) {
	at := time.Now().UTC()
	from := at.Add(-time.Minute)
	got := Assess(from, at, []Snapshot{{PodUID: "pod", Container: "app", From: from, To: at}}, ContainerObservation{PodUID: "pod", Container: "app"})
	if got.State == "complete" || len(got.Gaps) == 0 {
		t.Fatalf("empty snapshot counted as coverage: %+v", got)
	}
}

// Whether linking can help is decided from the reported lifetimes on every
// read: a gap none overlaps cannot be filled, nor one where the source
// already returned lines outside every reported lifetime.
func TestMarkLinkedFillOffersLinkingOnlyWhereItCanHelp(t *testing.T) {
	gapFrom := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Minute)
	gapTo := gapFrom.Add(time.Minute)
	created := gapFrom.Add(-time.Hour)
	pod := func(lifetimes ...Lifetime) []ManifestPod {
		return []ManifestPod{{Name: "api-0", UID: "pod", CreatedAt: created, Containers: []ManifestContainer{{Name: "app", Restarts: 1, Lifetimes: lifetimes}}}}
	}
	coverage := func(extra ...Gap) Coverage {
		return Coverage{State: "partial", Reason: "restarted_since", Tip: true, Gaps: append([]Gap{{From: gapFrom, To: gapTo, PodUID: "pod", Container: "app", Reason: "restarted_since"}}, extra...)}
	}
	inside := Lifetime{Restarts: 3, StartedAt: gapFrom.Add(10 * time.Second), EndedAt: gapTo}
	for _, test := range []struct {
		name       string
		coverage   Coverage
		pods       []ManifestPod
		refused    []RefusedLine
		cannotFill bool
		gapFlag    bool
	}{
		{"no reported lifetime", coverage(), pod(), nil, true, true},
		{"lifetime after the gap", coverage(), pod(Lifetime{Restarts: 3, StartedAt: gapTo.Add(2 * time.Second), EndedAt: gapTo.Add(time.Minute)}), nil, true, true},
		{"lifetime inside the gap", coverage(), pod(inside), nil, false, false},
		{"source lines refused inside the gap", coverage(), pod(inside), []RefusedLine{{At: gapFrom.Add(time.Second), Pod: "api-0", Container: "app"}}, true, true},
		{"refused line of another container", coverage(), pod(inside), []RefusedLine{{At: gapFrom.Add(time.Second), Pod: "api-0", Container: "sidecar"}}, false, false},
		{"pinned incarnation's own reported lifetime", coverage(), []ManifestPod{{Name: "api-0", UID: "pod", CreatedAt: created, Containers: []ManifestContainer{{Name: "app", Restarts: 3, PreviousStartedAt: gapFrom.Add(2 * time.Second), TerminationAt: gapTo}}}}, nil, false, false},
		{"pinned lifetime ending where the gap starts", coverage(), []ManifestPod{{Name: "api-0", UID: "pod", CreatedAt: created, Containers: []ManifestContainer{{Name: "app", Restarts: 1, PreviousStartedAt: gapFrom.Add(-time.Minute), TerminationAt: gapFrom.Add(-time.Second)}}}}, nil, true, true},
		{"pinned restart with no reported start", coverage(), []ManifestPod{{Name: "api-0", UID: "pod", CreatedAt: created, Containers: []ManifestContainer{{Name: "app", Restarts: 3, TerminationAt: gapTo}}}}, nil, true, true},
		{"same-name UID alive through the gap", coverage(), append(pod(inside), ManifestPod{Name: "api-0", UID: "replacement", CreatedAt: gapFrom.Add(-time.Minute), Containers: []ManifestContainer{{Name: "app", StartedAt: gapFrom.Add(-time.Minute)}}}), nil, true, true},
		{"same-name UID gone before the lifetime", coverage(), append(pod(inside), ManifestPod{Name: "api-0", UID: "earlier", CreatedAt: created.Add(-time.Hour), DeletedAt: gapFrom.Add(5 * time.Second), Containers: []ManifestContainer{{Name: "app", StartedAt: created.Add(-time.Hour)}}}), nil, false, false},
		{"pod deleted before the lifetime", coverage(), []ManifestPod{{Name: "api-0", UID: "pod", CreatedAt: created, DeletedAt: gapFrom.Add(5 * time.Second), Containers: []ManifestContainer{{Name: "app", Restarts: 1, Lifetimes: []Lifetime{inside}}}}}, nil, true, true},
		{"pod with no creation time", coverage(), []ManifestPod{{Name: "api-0", UID: "pod", Containers: []ManifestContainer{{Name: "app", Restarts: 1, Lifetimes: []Lifetime{inside}}}}}, nil, true, true},
		{"another gap linking can fill", coverage(Gap{From: gapFrom, To: gapTo, Reason: "rotated"}), pod(), nil, false, true},
		{"pending tail does not count", coverage(Gap{From: gapTo, To: gapTo.Add(time.Minute), Reason: "pending"}), pod(), nil, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := test.coverage
			MarkLinkedFill(&got, test.pods, test.refused)
			if got.LinkedCannotFill != test.cannotFill || got.Gaps[0].LinkedCannotFill != test.gapFlag {
				t.Fatalf("coverage cannot-fill=%v gap=%v, want %v/%v: %+v", got.LinkedCannotFill, got.Gaps[0].LinkedCannotFill, test.cannotFill, test.gapFlag, got)
			}
		})
	}
	t.Run("a lifetime reported later reopens the offer", func(t *testing.T) {
		got := coverage()
		MarkLinkedFill(&got, pod(), nil)
		MarkLinkedFill(&got, pod(inside), nil)
		if got.LinkedCannotFill || got.Gaps[0].LinkedCannotFill {
			t.Fatalf("stale cannot-fill answer kept: %+v", got)
		}
	})
}

// A gap whose Pod name another UID shares for its whole span offers no
// linking, because the resolver refuses every line in it for the same reason.
func TestCannotFillAgreesWithResolverForSharedPodName(t *testing.T) {
	gapFrom := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Minute)
	gapTo := gapFrom.Add(time.Minute)
	pods := []ManifestPod{
		{Name: "api-0", UID: "pod", CreatedAt: gapFrom.Add(-time.Hour), Containers: []ManifestContainer{{Name: "app", Restarts: 1, Lifetimes: []Lifetime{{Restarts: 3, StartedAt: gapFrom.Add(10 * time.Second), EndedAt: gapTo}}}}},
		{Name: "api-0", UID: "replacement", CreatedAt: gapFrom.Add(-time.Minute), Containers: []ManifestContainer{{Name: "app", StartedAt: gapFrom.Add(-time.Minute)}}},
	}
	coverage := Coverage{State: "partial", Reason: "restarted_since", Tip: true, Gaps: []Gap{{From: gapFrom, To: gapTo, PodUID: "pod", Container: "app", Reason: "restarted_since"}}}
	MarkLinkedFill(&coverage, pods, nil)
	for at := gapFrom; !at.After(gapTo); at = at.Add(5 * time.Second) {
		if pod, _, ok := ResolveLinkedLine(pods, LinkedLine{At: at, Pod: "api-0", Container: "app"}); ok && pod.UID == "pod" {
			t.Fatalf("resolver attributed a line at %s although the name is shared", at)
		}
	}
	if !coverage.LinkedCannotFill || !coverage.Gaps[0].LinkedCannotFill {
		t.Fatalf("shared-name gap still offers linking: %+v", coverage)
	}
}
