package kubernetes

import (
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
)

// Pod history keeps one row per Pod UID, so a reported lifetime is known only
// while live status or the latest history row holds it. When nobody read the
// break logs before the next restart, live status and the next history row
// show only the newer lifetime. The older lines are then refused rather than
// guessed: the gap stays partial, says linking cannot fill it, and no linked
// line is attributed to the Pod.
func TestOverwrittenHistoryLifetimeKeepsTheGapOpen(t *testing.T) {
	fixture := newRestartGapFixture(t, "gap-overwritten")
	lifetimeStart := fixture.firstEnd.Add(2 * time.Second)
	store := fixture.service.changeStore()
	observe := func(at time.Time, restarts int32, started, ended time.Time) {
		t.Helper()
		if err := store.ClaimLease("owner", at, time.Minute); err != nil {
			t.Fatal(err)
		}
		row := breaklogs.ManifestPod{Namespace: fixture.namespace, RootUID: fixture.podUID, Name: fixture.pod, UID: fixture.podUID, CreatedAt: fixture.created, Containers: []breaklogs.ManifestContainer{{Name: "app", Restarts: restarts, PreviousStartedAt: started, TerminationAt: ended}}}
		if err := store.ObserveBreakPods([]breaklogs.ManifestPod{row}, "owner", at); err != nil {
			t.Fatal(err)
		}
	}
	// One LIST reports the restart-3 lifetime that holds the linked lines.
	first := time.Now().UTC()
	fixture.status(t, 3, fixture.secondEnd, lifetimeStart)
	observe(first, 3, lifetimeStart, fixture.secondEnd)
	// The next restart: status and the next history row show restart 4 only.
	nextStart, nextEnd := fixture.secondEnd.Add(10*time.Second), fixture.secondEnd.Add(20*time.Second)
	fixture.status(t, 4, nextEnd, nextStart)
	observe(first.Add(time.Second), 4, nextStart, nextEnd)
	fixture.link(t)
	page := fixture.page(t)
	if lines := linkedLines(page); len(lines) != 0 {
		t.Fatalf("lines of an overwritten lifetime were attributed: %+v", lines)
	}
	for _, line := range page.Lines {
		if line.Source == "linked" || line.Text == fixture.linked[0].Text {
			t.Fatalf("linked line shown after its lifetime was overwritten: %+v", line)
		}
	}
	gap, found := restartGap(page)
	if !found || page.Coverage.State != "partial" || page.Coverage.Reason != "restarted_since" {
		t.Fatalf("restart gap closed without an attributable lifetime: %+v", page.Coverage)
	}
	if !gap.LinkedCannotFill || !page.Coverage.LinkedCannotFill {
		t.Fatalf("gap with refused lines still offers linking: %+v", page.Coverage)
	}
}
