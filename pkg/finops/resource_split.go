package finops

import (
	"math"
	"sort"
)

// How a usage type's increase is split between its resources.
const (
	// SplitByChange splits by each resource's own change over its baseline.
	SplitByChange = "by_change"
	// SplitByCost splits by each resource's cost in the increase window,
	// when resource detail does not reach back to the baseline.
	SplitByCost = "by_cost"
)

// minResourceBaselineDays is the fewest covered baseline days a resource's
// own baseline is taken from. Resource detail reaches back about two weeks,
// so an increase that started more than about eleven days ago has fewer and
// is split by cost instead.
const minResourceBaselineDays = 3

// resourceInput is one usage type's increase and its resources' cost.
type resourceInput struct {
	// added is the usage type's added cost from start through end.
	added      Micros
	start, end Date
	// covered are the days resource-level data covers.
	covered map[Date]bool
	// line is the usage type's daily cost, all resources and none.
	line map[Date]Micros
	// resources is each resource's daily cost on covered days.
	resources map[string]map[Date]Micros
}

// resourceShares splits a usage type's added cost between the resources
// that billed it, and says how. When resource detail covers enough of the
// baseline, each resource's part is its own change, measured as its parent
// is: its cost over the covered increase days minus its baseline median on
// the covered baseline days, times those days. A missing day inside the
// covered days is a day the resource billed nothing; days outside them are
// unknown and never count as zero. A steady resource gets no part, and a
// resource new in the window has a baseline of zero. Otherwise the increase
// is split by each resource's cost in the covered increase days, marked as
// a split by cost.
//
// Either way no part is more than the resource billed on the covered
// increase days, the parts never add up to more than the usage type added,
// and cost billed without a resource ID keeps its part unnamed. A usage
// type that did not go up has nothing to split. With no part, the mode is
// empty; unchanged then says the baseline was covered and no single
// resource accounts for the increase.
func resourceShares(in resourceInput) (parts []ResourceCost, mode string, unchanged bool) {
	if in.added <= 0 || len(in.resources) == 0 {
		return nil, "", false
	}
	var baseDays, afterDays []Date
	for d := in.start.AddDays(-DefaultBaselineDays); d.Before(in.start); d = d.AddDays(1) {
		if in.covered[d] {
			baseDays = append(baseDays, d)
		}
	}
	for d := in.start; !d.After(in.end); d = d.AddDays(1) {
		if in.covered[d] {
			afterDays = append(afterDays, d)
		}
	}
	if len(afterDays) == 0 {
		return nil, "", false
	}
	ids := sortedKeys(in.resources)
	own := make([]Micros, len(ids))
	for i, id := range ids {
		for _, d := range afterDays {
			own[i] += in.resources[id][d]
		}
	}
	weights := make([]float64, len(ids))
	mode = SplitByCost
	if len(baseDays) >= minResourceBaselineDays {
		mode = SplitByChange
		var total float64
		for i, id := range ids {
			base := make([]int64, 0, len(baseDays))
			for _, d := range baseDays {
				base = append(base, in.resources[id][d])
			}
			med := median(base)
			var change Micros
			for _, d := range afterDays {
				change += in.resources[id][d] - med
			}
			if change > 0 {
				weights[i] = float64(min(change, own[i]))
				total += weights[i]
			}
		}
		// Changes that add up to more than the usage type added are
		// scaled down to it; changes that add up to less keep their
		// amounts, and the rest of the increase stays unnamed.
		if total > float64(in.added) {
			for i := range weights {
				weights[i] *= float64(in.added) / total
			}
		}
	} else {
		var line, billed Micros
		for _, d := range afterDays {
			line += in.line[d]
		}
		for _, c := range own {
			billed += max(c, 0)
		}
		denom := max(line, billed)
		if denom <= 0 {
			return nil, "", false
		}
		for i, c := range own {
			if c > 0 {
				weights[i] = float64(in.added) * float64(c) / float64(denom)
			}
		}
	}
	amounts := roundParts(weights)
	var out []ResourceCost
	for i, id := range ids {
		a := min(amounts[i], max(own[i], 0), in.added)
		if a > 0 {
			out = append(out, ResourceCost{ID: id, Amount: a})
		}
	}
	if len(out) == 0 {
		return nil, "", mode == SplitByChange
	}
	return out, mode, false
}

// roundParts rounds non-negative parts to whole micros whose sum is the
// rounded sum of the parts, handing the remainder to the largest fractions,
// so parts that make up a whole stay exactly that whole.
func roundParts(parts []float64) []Micros {
	out := make([]Micros, len(parts))
	var sum, exact float64
	for i, p := range parts {
		out[i] = Micros(math.Floor(p))
		sum += float64(out[i])
		exact += p
	}
	left := Micros(math.Round(exact - sum))
	order := make([]int, len(parts))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		return parts[order[i]]-math.Floor(parts[order[i]]) > parts[order[j]]-math.Floor(parts[order[j]])
	})
	for k := 0; left > 0 && k < len(order); k++ {
		if parts[order[k]] > 0 {
			out[order[k]]++
			left--
		}
	}
	return out
}
