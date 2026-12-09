package cost

import (
	"context"
	"errors"
	"sort"

	"github.com/VersusControl/versus-incident/pkg/finops"
)

// modeResources is the commit group of a resource-level read made right
// after a scheduled refresh.
const modeResources = "resources"

// readOpenIncreaseResources reads resource-level cost right after a
// scheduled refresh has found its increases. The refresh plans that read
// before the increases exist, so without this an increase opened by the
// refresh would name no resources until the next day's refresh.
//
// It runs under the replica lock, at most once per payer and day, only for
// single-account payers whose open increases name a service today's reads
// did not ask for. The call is optional: it goes through the meter and is
// dropped when the daily cap is short. A failed or dropped read leaves the
// state as it was; the next daily refresh asks again.
func (a *Adapter) readOpenIncreaseResources(ctx context.Context) error {
	o := a.options()
	if !o.enabled() || o.ResourceServices == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	unlock, err := a.acquireReplicas(ctx, 0)
	if errors.Is(err, ErrBusy) {
		// Another replica is doing paid cost work; its refresh or its own
		// follow-up covers the day.
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	st, err := a.cache.status()
	if err != nil {
		return err
	}
	today := o.today()
	removed := a.removedPayers(st)
	payers := append([]Payer(nil), o.Payers...)
	sort.Slice(payers, func(i, j int) bool { return payers[i].AccountID < payers[j].AccountID })
	pl := planned{groups: map[string]groupSpec{}}
	for i, p := range payers {
		ps := st.Payers[p.AccountID]
		if p.Organization || removed[p.AccountID] || ps == nil || ps.Organization || !ps.hasData() || ps.ResourceFollowUpOn == today {
			continue
		}
		if !resourceServicesToRead(o, ps, today) {
			continue
		}
		g := groupName(p.AccountID, modeResources)
		pl.groups[g] = groupSpec{payer: p.AccountID, mode: modeResources, window: window{today.AddDays(-resourceDays), today}}
		pl.calls = append(pl.calls, finops.Call{Name: callResources, Group: g, Priority: i*100 + 8, Requests: 1, DropOrder: dropResources})
	}
	if len(pl.calls) == 0 {
		return nil
	}
	plan := finops.BuildPlan(pl.calls, a.meter.Remaining(ctx))
	if len(plan.Run) == 0 {
		return nil
	}
	r := &run{tables: map[string]map[string]*grouped{}, drills: map[string]map[string]*grouped{}, extras: map[string]*payerExtras{}, pages: map[string]map[string]pageStat{}}
	failed := map[string]bool{}
	finops.Execute(ctx, plan, a.meter, func(ctx context.Context, c finops.Call, m finops.Meter) (string, error) {
		return a.runCall(ctx, st, pl.groups[c.Group], c, m, r, failed, today)
	})
	works := map[string]*payerWork{}
	for _, payer := range sortedKeys(r.extras) {
		ps := st.Payers[payer]
		ex := r.extras[payer]
		if ps == nil || ex.services == nil {
			continue
		}
		ps.ResourceFollowUpOn = today
		w := a.newWork(payer, ps)
		works[payer] = w
		if err := a.writeResources(ctx, w, ps, ex, today); err != nil {
			return err
		}
	}
	now := o.Now()
	for _, payer := range sortedKeys(works) {
		if _, err := works[payer].flush(ctx, now); err != nil {
			return err
		}
	}
	return a.saveStatus(st)
}
