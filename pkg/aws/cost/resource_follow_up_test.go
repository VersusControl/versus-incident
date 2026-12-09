package cost

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/finops"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// newIncreaseStack is a single-account payer whose first scheduled refresh
// opens a NAT increase: resource-level cost follows the open increases, and
// the scheduler's after-refresh step syncs them as production does.
// afterSync, when set, runs once the increases are synced.
func newIncreaseStack(t *testing.T, maxPaid int, afterSync func(*harness)) (*harness, *Backend, *Scheduler) {
	t.Helper()
	sc := loadScenario(t, "cost-nat-spike-two-nats")
	inv := loadInventory(t, sc)
	h := newHarness(t, sc, func(o *Options) { o.Inventory, o.MaxPaidRequests = inv, maxPaid })
	backend := NewBackend(h.adapter, NewStore(h.provider, h.adapter.cache.scope), func() config.AWSConnectorConfig { return config.AWSConnectorConfig{} })
	h.opts.ResourceServices = func() []string { return backend.OpenIncreaseServices(ctx) }
	if err := h.adapter.Update(h.opts); err != nil {
		t.Fatal(err)
	}
	s := NewScheduler(h.adapter,
		func() (bool, int, int, *time.Location) { return true, 9, 0, time.UTC },
		nil, WithClock(h.clock.Now),
		WithAfterRefresh(func(ctx context.Context, _ RefreshResult) {
			if _, err := backend.Service().SyncIncreases(ctx); err != nil {
				t.Error(err)
			}
			if afterSync != nil {
				afterSync(h)
			}
		}))
	return h, backend, s
}

// The scheduled refresh that first opens an increase reads its resources in
// the same run: one paid call, and the increase names its resources at once
// instead of a day later. Later refreshes that day do not pay for it again.
func TestFirstIncreaseReadsResourcesInTheSameRun(t *testing.T) {
	h, backend, s := newIncreaseStack(t, 40, nil)
	h.clock.set(at("2026-11-09", 10))
	if !s.RunDue(ctx) {
		t.Fatal("the scheduled refresh runs once its time has passed")
	}
	if n := h.fake.count(callResources); n != 1 {
		t.Fatalf("resource-level calls in the run that opened the increase: %d, want 1", n)
	}
	st, err := h.adapter.Source().Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ResourceData || st.ResourceDataPending {
		t.Fatalf("resource data after the read: available=%v pending=%v", st.ResourceData, st.ResourceDataPending)
	}
	inc := natIncreaseView(t, backend.Service())
	det, err := backend.Service().Increase(ctx, finops.Query{Period: "2026-10"}, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if det.ResourceData != "available" {
		t.Fatalf("increase detail resource data %q, want available", det.ResourceData)
	}

	// A later scheduled run the same day (a resumed refresh) and the
	// follow-up after it pay nothing more for the same increase.
	h.adapter.mu.Lock()
	rec := mustStatus(t, h)
	rec.ScheduledOn = finops.Date{}
	rec.Payers["111111111111"].ScheduledRefreshedOn = finops.Date{}
	if err := h.adapter.cache.putStatus(rec); err != nil {
		t.Fatal(err)
	}
	h.adapter.mu.Unlock()
	h.clock.set(at("2026-11-09", 18))
	if !s.RunDue(ctx) {
		t.Fatal("the resumed scheduled refresh runs")
	}
	if n := h.fake.count(callResources); n != 1 {
		t.Fatalf("resource-level calls after a second refresh the same day: %d, want 1", n)
	}
}

// With the daily cap spent by the time the increases are found, the read
// for a new increase is dropped: no call, and the increase stays "not read
// yet" for the next daily refresh.
func TestNewIncreaseResourceReadDroppedWhenTheCapIsSpent(t *testing.T) {
	opened := 0
	h, _, s := newIncreaseStack(t, 40, func(h *harness) {
		opened = len(h.opts.ResourceServices())
		m := h.adapter.Meter()
		if err := m.Take(ctx, m.Remaining(ctx)); err != nil {
			t.Error(err)
		}
	})
	h.clock.set(at("2026-11-09", 10))
	if !s.RunDue(ctx) {
		t.Fatal("the scheduled refresh runs once its time has passed")
	}
	if opened == 0 {
		t.Fatal("the refresh opened no increase to read")
	}
	if n := h.fake.count(callResources); n != 0 {
		t.Fatalf("resource-level calls with the cap spent: %d, want 0", n)
	}
	if used, limit := h.adapter.Meter().Used(ctx), h.adapter.Meter().Cap(); used > limit {
		t.Fatalf("paid %d past the cap of %d", used, limit)
	}
	st, err := h.adapter.Source().Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.ResourceData || !st.ResourceDataPending {
		t.Fatalf("resource data with the read dropped: available=%v pending=%v, want not read yet", st.ResourceData, st.ResourceDataPending)
	}
	if ps := mustStatus(t, h).Payers["111111111111"]; !ps.ResourceFollowUpOn.IsZero() {
		t.Fatal("a dropped read was recorded as the day's read")
	}
}

// Organization billing is not read at resource level, so an open increase
// spends nothing on it, and the source says it is not read: neither "not
// read yet" nor "off".
func TestOrganizationPayerIsNeverReadAtResourceLevel(t *testing.T) {
	sc := loadScenario(t, "organization")
	h := newHarness(t, sc, func(o *Options) {
		o.Payers = []Payer{{AccountID: "999999999999", Organization: true, Credentials: testCreds}}
		o.MaxPaidRequests = 60
		o.ResourceServices = func() []string { return []string{"EC2 - Other"} }
	})
	s := NewScheduler(h.adapter,
		func() (bool, int, int, *time.Location) { return true, 9, 0, time.UTC },
		nil, WithClock(h.clock.Now))
	h.clock.set(at("2026-11-09", 10))
	if !s.RunDue(ctx) {
		t.Fatal("the scheduled refresh runs once its time has passed")
	}
	if n := h.fake.count(callResources); n != 0 {
		t.Fatalf("resource-level calls for an Organization payer: %d, want 0", n)
	}
	st, err := h.adapter.Source().Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.ResourceData || st.ResourceDataPending || !st.ResourceDataNotRead {
		t.Fatalf("Organization resource data: available=%v pending=%v not_read=%v, want not read", st.ResourceData, st.ResourceDataPending, st.ResourceDataNotRead)
	}
}

// Two replicas that both reach the read for a new increase pay for it once:
// the second sees the first one's read under the replica lock.
func TestNewIncreaseResourceReadRunsOncePerDeployment(t *testing.T) {
	sc := loadScenario(t, "single-account")
	h := newHarness(t, sc, func(o *Options) { o.MaxPaidRequests = 40 })
	h.clock.set(at("2026-11-09", 10))
	if _, err := h.adapter.Refresh(ctx, KindScheduled); err != nil {
		t.Fatal(err)
	}
	if h.fake.count(callResources) != 0 {
		t.Fatal("no open increase at plan time, no resource-level call")
	}
	h.opts.ResourceServices = func() []string { return []string{"EC2 - Other"} }
	if err := h.adapter.Update(h.opts); err != nil {
		t.Fatal(err)
	}
	other, err := New(h.provider, tenancy.DefaultOrgScope(), h.opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []*Adapter{h.adapter, other} {
		if err := a.readOpenIncreaseResources(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := h.fake.count(callResources); n != 1 {
		t.Fatalf("resource-level calls across two replicas: %d, want 1", n)
	}
	// A manual refresh never reads resources.
	if _, err := h.adapter.Refresh(ctx, KindManual); err != nil {
		t.Fatal(err)
	}
	if n := h.fake.count(callResources); n != 1 {
		t.Fatalf("a manual refresh read resources: %d calls", n)
	}
}

// An "off" answer holds for a week; the first read after it that succeeds
// turns resource data back to available, not pending and not off.
func TestResourceOffRecoversAfterASuccessfulRead(t *testing.T) {
	sc := loadScenario(t, "single-account")
	h := newHarness(t, sc, func(o *Options) {
		o.MaxPaidRequests = 40
		o.ResourceServices = func() []string { return []string{"EC2 - Other"} }
	})
	h.fake.failures[callResources] = fakeFailure{Type: "AccessDeniedException", Message: "Resource-level data granularity is an opt-in only feature"}
	h.clock.set(at("2026-11-09", 10))
	if _, err := h.adapter.Refresh(ctx, KindScheduled); err != nil {
		t.Fatal(err)
	}
	st, _ := h.adapter.Source().Status(ctx)
	if st.ResourceData || st.ResourceDataPending || st.ResourceDataNotRead {
		t.Fatalf("after the opt-in answer: %+v, want off", st)
	}
	delete(h.fake.failures, callResources)
	h.clock.set(at("2026-11-16", 10))
	if _, err := h.adapter.Refresh(ctx, KindScheduled); err != nil {
		t.Fatal(err)
	}
	if n := h.fake.count(callResources); n != 2 {
		t.Fatalf("resource-level calls: %d, want the refused one and one a week later", n)
	}
	st, _ = h.adapter.Source().Status(ctx)
	if !st.ResourceData || st.ResourceDataPending || st.ResourceDataNotRead {
		t.Fatalf("after a successful read: available=%v pending=%v not_read=%v, want available", st.ResourceData, st.ResourceDataPending, st.ResourceDataNotRead)
	}
}

// At the suggested cap, the day an increase first opens beside one already
// open pays for both resource reads: the one the refresh planned for the
// open increase and the one right after it for the new one.
func TestSuggestedCapCoversTheNewIncreaseResourceRead(t *testing.T) {
	sc := loadScenario(t, "single-account")
	var services []string
	h := newHarness(t, sc, func(o *Options) {
		o.MaxPaidRequests = 40
		o.ResourceServices = func() []string { return slices.Clone(services) }
	})
	h.clock.set(at("2026-11-09", 10))
	if _, err := h.adapter.Refresh(ctx, KindScheduled); err != nil {
		t.Fatal(err)
	}
	h.clock.set(at("2026-11-10", 10))
	services = []string{"EC2 - Other"}
	suggested, err := h.adapter.SuggestedCap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h.opts.MaxPaidRequests = suggested
	if err := h.adapter.Update(h.opts); err != nil {
		t.Fatal(err)
	}
	s := NewScheduler(h.adapter,
		func() (bool, int, int, *time.Location) { return true, 9, 0, time.UTC },
		nil, WithClock(h.clock.Now),
		WithAfterRefresh(func(context.Context, RefreshResult) {
			// The refresh opened a second increase.
			services = append(services, "Amazon Elastic Compute Cloud - Compute")
		}))
	before := h.fake.count(callResources)
	if !s.RunDue(ctx) {
		t.Fatal("the scheduled refresh runs once its time has passed")
	}
	if n := h.fake.count(callResources) - before; n != 2 {
		t.Fatalf("resource-level calls at the suggested cap of %d: %d, want the planned read and the one for the new increase", suggested, n)
	}
}
