package finops

import (
	"context"
	"errors"
	"testing"
)

// natWithResources is the NAT story with its resource lines replaced: the
// steady gateway bills $20 a day throughout, and a new gateway bills the
// $65 a day the increase added from its start on October 9. Resource detail
// covers the days from first through October 31.
func natWithResources(t *testing.T, first Date) *Service {
	t.Helper()
	src, cfg := natResources(first, true)
	return syncedService(t, src, cfg)
}

// natResources builds the NAT story's resource lines from first through
// October 31: the steady gateway always, the new one when withNew is set.
func natResources(first Date, withNew bool) (*fakeSource, Config) {
	src, cfg := natStory()
	tmpl := src.resources[0]
	src.resources = nil
	for d := first; !d.After(MustDate("2026-10-31")); d = d.AddDays(1) {
		steady := tmpl
		steady.Day, steady.ResourceID, steady.NetAmortizedMicros = d, "nat-steady", 20_000_000
		src.resources = append(src.resources, steady)
		if withNew && !d.Before(MustDate("2026-10-09")) {
			added := tmpl
			added.Day, added.ResourceID, added.NetAmortizedMicros = d, "nat-new", 65_000_000
			src.resources = append(src.resources, added)
		}
	}
	return src, cfg
}

func syncedService(t *testing.T, src CostSource, cfg Config) *Service {
	t.Helper()
	svc := NewService(src, newMemStore(), cfg).WithSuspectFinder(storySuspects())
	if _, err := svc.SyncIncreases(t.Context()); err != nil {
		t.Fatal(err)
	}
	return svc
}

// baselineTooLarge refuses any resource read that reaches before the
// increase start, as a source over its line budget does.
type baselineTooLarge struct {
	*fakeSource
	start Date
}

func (b baselineTooLarge) ResourceLines(ctx context.Context, r DateRange) ([]CostLine, error) {
	if r.Start.Before(b.start) {
		return nil, ErrPeriodTooLarge
	}
	return b.fakeSource.ResourceLines(ctx, r)
}

// A baseline read over the line budget still names the resources from the
// increase window, split by cost; only an increase window over the budget
// names none.
func TestResourceSplitFallsBackToCostWhenTheBaselineIsTooLarge(t *testing.T) {
	src, cfg := natResources(MustDate("2026-09-25"), true)
	n := natCause(t, syncedService(t, baselineTooLarge{src, MustDate("2026-10-09")}, cfg))
	if n.Split != SplitByCost || len(n.Resources) != 2 {
		t.Fatalf("baseline over the budget: %+v", n)
	}
	src, cfg = natResources(MustDate("2026-09-25"), true)
	svc := syncedService(t, baselineTooLarge{src, MustDate("2026-11-01")}, cfg)
	list, _ := svc.Increases(t.Context(), october)
	det, err := svc.Increase(t.Context(), october, list.Items[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if det.ResourceData != "too_large" || len(det.CauseTree[0].Resources) != 0 {
		t.Fatalf("increase window over the budget: %q %+v", det.ResourceData, det.CauseTree[0])
	}
}

// Every resource steady over a covered baseline: no parts and no split,
// and the node says no single resource changed.
func TestResourceSplitNamesNoneWhenNoResourceChanged(t *testing.T) {
	src, cfg := natResources(MustDate("2026-09-25"), false)
	n := natCause(t, syncedService(t, src, cfg))
	if len(n.Resources) != 0 || n.Split != "" || !n.NoResourceChange {
		t.Fatalf("steady resources: %+v", n)
	}
}

func natCause(t *testing.T, svc *Service) CauseNode {
	t.Helper()
	list, err := svc.Increases(t.Context(), october)
	if err != nil || len(list.Items) == 0 {
		t.Fatalf("increases %v", err)
	}
	det, err := svc.Increase(t.Context(), october, list.Items[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return det.CauseTree[0]
}

// With the baseline covered, each gateway carries its own change: a new
// gateway carries all of the increase and a steady one none of it.
func TestResourceSplitByChangeWhenTheBaselineIsCovered(t *testing.T) {
	n := natCause(t, natWithResources(t, MustDate("2026-09-25")))
	if n.Split != SplitByChange || len(n.Resources) != 1 || n.Resources[0].ID != "nat-new" || n.Resources[0].Amount != n.Amount {
		t.Fatalf("split with a covered baseline: %+v", n)
	}
}

// Without the baseline, the split is by cost, labelled so, and no part is
// more than the gateway billed in the window.
func TestResourceSplitByCostWhenTheBaselineIsNotCovered(t *testing.T) {
	n := natCause(t, natWithResources(t, MustDate("2026-10-18")))
	if n.Split != SplitByCost || len(n.Resources) != 2 {
		t.Fatalf("split without a covered baseline: %+v", n)
	}
	own := map[string]Micros{"nat-new": 65_000_000 * 14, "nat-steady": 20_000_000 * 14}
	var sum Micros
	for _, r := range n.Resources {
		if r.Amount > own[r.ID] {
			t.Fatalf("%s gets %d, more than the %d it billed", r.ID, r.Amount, own[r.ID])
		}
		sum += r.Amount
	}
	if sum > n.Amount {
		t.Fatalf("parts add %d, the usage type added %d", sum, n.Amount)
	}
}

func days(from string, n int) map[Date]bool {
	out := map[Date]bool{}
	for d, i := MustDate(from), 0; i < n; d, i = d.AddDays(1), i+1 {
		out[d] = true
	}
	return out
}

func flat(from string, n int, amount Micros) map[Date]Micros {
	out := map[Date]Micros{}
	for d := range days(from, n) {
		out[d] = amount
	}
	return out
}

func TestResourceSharesEdgeCases(t *testing.T) {
	start, end := MustDate("2026-10-20"), MustDate("2026-10-29")
	// A usage type that went down has nothing to split.
	t.Run("decrease", func(t *testing.T) {
		got, mode, _ := resourceShares(resourceInput{added: -500, start: start, end: end, covered: days("2026-10-20", 10),
			line: flat("2026-10-20", 10, 100), resources: map[string]map[Date]Micros{"a": flat("2026-10-20", 10, 100)}})
		if got != nil || mode != "" {
			t.Fatalf("decrease split %v %q", got, mode)
		}
	})
	// Resources that billed nothing in the window carry nothing.
	t.Run("zero covered cost", func(t *testing.T) {
		got, _, _ := resourceShares(resourceInput{added: 500, start: start, end: end, covered: days("2026-10-20", 10),
			line: map[Date]Micros{}, resources: map[string]map[Date]Micros{"a": flat("2026-10-20", 10, 0)}})
		if len(got) != 0 {
			t.Fatalf("zero cost split %v", got)
		}
	})
	// Seven resources billing the whole line in equal parts carry exactly
	// the whole increase between them, each within a micro of the others.
	t.Run("rounding", func(t *testing.T) {
		res := map[string]map[Date]Micros{}
		for _, id := range []string{"a", "b", "c", "d", "e", "f", "g"} {
			res[id] = flat("2026-10-20", 10, 1_000_000)
		}
		got, mode, _ := resourceShares(resourceInput{added: 1_000_000, start: start, end: end, covered: days("2026-10-20", 10),
			line: flat("2026-10-20", 10, 7_000_000), resources: res})
		var sum Micros
		for _, r := range got {
			sum += r.Amount
			if r.Amount < 1_000_000/7 || r.Amount > 1_000_000/7+1 {
				t.Fatalf("uneven part %v", got)
			}
		}
		if mode != SplitByCost || len(got) != 7 || sum != 1_000_000 {
			t.Fatalf("rounded parts %v sum %d mode %q", got, sum, mode)
		}
	})
	// Cost billed without a resource ID keeps its part unnamed.
	t.Run("unnamed cost", func(t *testing.T) {
		got, _, _ := resourceShares(resourceInput{added: 1_000, start: start, end: end, covered: days("2026-10-20", 10),
			line: flat("2026-10-20", 10, 400), resources: map[string]map[Date]Micros{"a": flat("2026-10-20", 10, 100)}})
		if len(got) != 1 || got[0].Amount != 250 {
			t.Fatalf("named part with a quarter of the line billed to it: %v", got)
		}
	})
	// A covered baseline: missing days inside it are $0 for that resource,
	// days outside the coverage are not counted at all.
	t.Run("change counts only covered days", func(t *testing.T) {
		covered := days("2026-10-15", 15)
		got, mode, _ := resourceShares(resourceInput{added: 1_000, start: start, end: end, covered: covered,
			line: flat("2026-10-15", 15, 100), resources: map[string]map[Date]Micros{"new": flat("2026-10-20", 10, 100)}})
		if mode != SplitByChange || len(got) != 1 || got[0].Amount != 1_000 {
			t.Fatalf("new resource over a covered baseline: %v %q", got, mode)
		}
	})
}

// baselineFails fails any resource read that reaches before the increase
// start with a storage error.
type baselineFails struct {
	*fakeSource
	start Date
}

func (b baselineFails) ResourceLines(ctx context.Context, r DateRange) ([]CostLine, error) {
	if r.Start.Before(b.start) {
		return nil, errors.New("storage unavailable")
	}
	return b.fakeSource.ResourceLines(ctx, r)
}

// A baseline read that fails for any reason leaves the page working: the
// resources are named from the increase window, split by cost.
func TestResourceSplitFallsBackToCostWhenTheBaselineReadFails(t *testing.T) {
	src, cfg := natResources(MustDate("2026-09-25"), true)
	n := natCause(t, syncedService(t, baselineFails{src, MustDate("2026-10-09")}, cfg))
	if n.Split != SplitByCost || len(n.Resources) != 2 {
		t.Fatalf("baseline read failed: %+v", n)
	}
}
