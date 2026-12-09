package finops

import (
	"strings"
	"testing"

	core_finops "github.com/VersusControl/versus-incident/pkg/finops"
)

// The model sees how a cause's resources were split, so a share by cost is
// never told as that resource's own increase.
func TestIncreaseDetailKeepsTheResourceSplit(t *testing.T) {
	v := core_finops.IncreaseDetailView{CauseTree: []core_finops.CauseNode{{
		UsageType: "USE1-NatGateway-Bytes", Label: "NAT data processing", Amount: 1_495_000_000,
		Split: core_finops.SplitByCost, Resources: []core_finops.ResourceCost{{ID: "nat-1a", Amount: 1_176_000_000}},
	}}}
	out := increaseDetailView(v)
	causes, _ := out["cause_tree"].([]map[string]any)
	if len(causes) != 1 || causes[0]["resource_split"] != core_finops.SplitByCost {
		t.Fatalf("cause tree %v", out["cause_tree"])
	}
}

// The tool description tells the model what each resource split means.
func TestIncreaseDetailDescriptionExplainsTheResourceSplit(t *testing.T) {
	d := descriptions["cost_increase_detail"]
	for _, want := range []string{"by_change", "own increase", "by_cost", "not its own increase"} {
		if !strings.Contains(d, want) {
			t.Fatalf("cost_increase_detail description %q does not say %q", d, want)
		}
	}
}

// The model also sees when no single resource accounts for the increase.
func TestIncreaseDetailKeepsNoResourceChange(t *testing.T) {
	v := core_finops.IncreaseDetailView{CauseTree: []core_finops.CauseNode{{
		UsageType: "USE1-NatGateway-Bytes", Label: "NAT data processing", Amount: 1_495_000_000, NoResourceChange: true,
	}}}
	causes, _ := increaseDetailView(v)["cause_tree"].([]map[string]any)
	if len(causes) != 1 || causes[0]["no_resource_change"] != true {
		t.Fatalf("cause tree %v", causes)
	}
}
