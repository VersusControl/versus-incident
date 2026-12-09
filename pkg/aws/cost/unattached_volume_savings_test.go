package cost

import (
	"testing"

	"github.com/VersusControl/versus-incident/pkg/finops"
)

// The issue source reads, per account, the saving Cost Optimization Hub
// gave for deleting each unattached volume: only that account's volumes,
// only unattached volumes, and nothing before the hub was read.
func TestUnattachedVolumeSavingsByAccount(t *testing.T) {
	sc := loadScenario(t, "single-account")
	h := newHarness(t, sc, nil)
	backend := NewBackend(h.adapter, nil, nil)
	if got, err := backend.UnattachedVolumeSavings(ctx, "111111111111"); err != nil || len(got) != 0 {
		t.Fatalf("before any refresh: %v, %v; want none", got, err)
	}
	if _, err := h.adapter.Refresh(ctx, KindScheduled); err != nil {
		t.Fatal(err)
	}
	st, err := h.adapter.cache.status()
	if err != nil {
		t.Fatal(err)
	}
	payer := st.Payers["111111111111"]
	payer.IdleFound = append(payer.IdleFound,
		finops.IdleResource{Kind: finops.IdleUnattachedVolume, ID: "vol-0aaa", Account: "111111111111", Region: "us-east-1", Monthly: 8_000_000},
		finops.IdleResource{Kind: finops.IdleUnattachedVolume, ID: "vol-0bbb", Account: "222222222222", Region: "us-east-1", Monthly: 9_000_000},
		finops.IdleResource{Kind: finops.IdleIdleInstance, ID: "i-0ccc", Account: "111111111111", Region: "us-east-1", Monthly: 30_000_000})
	if err := h.adapter.cache.putStatus(st); err != nil {
		t.Fatal(err)
	}
	got, err := backend.UnattachedVolumeSavings(ctx, "111111111111")
	if err != nil || len(got) != 1 || got["vol-0aaa"] != 8_000_000 {
		t.Fatalf("savings = %v, %v; want vol-0aaa only", got, err)
	}
}
