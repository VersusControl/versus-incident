package snapshot

import (
	"context"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

func change(id string, at time.Time, service string, resources ...string) model.Change {
	return model.Change{ID: id, Time: at, Account: account, Region: region, Service: service, EventName: "Update", Summary: id, Resources: resources}
}

func TestChangesReportCoverageGaps(t *testing.T) {
	eachBackend(t, func(t *testing.T) {
		store, _, c := newStore(t)
		now := c.Now()
		ctx := context.Background()

		// Nothing polled yet but the unit is expected: the whole window is a gap.
		store.RecordPending([]model.Unit{unit(ChangeService)})
		empty, err := store.Changes(ctx, Query{Account: account}, now.Add(-time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		if empty.Complete || len(empty.Gaps) != 1 || empty.Gaps[0].Reason != model.GapNotChecked {
			t.Fatalf("unpolled = %+v", empty)
		}

		found := []model.Change{
			change("a", now.Add(-50*time.Minute), "ecs", "arn:aws:ecs:us-east-1:111122223333:service/versus/checkout"),
			change("b", now.Add(-10*time.Minute), "lambda", "arn:aws:lambda:us-east-1:111122223333:function:worker"),
		}
		if err := store.AppendChanges(account, region, found, []changes.Interval{{From: now.Add(-time.Hour), To: now}}, ""); err != nil {
			t.Fatal(err)
		}
		full, _ := store.Changes(ctx, Query{Account: account}, now.Add(-time.Hour), now)
		if !full.Complete || len(full.Changes) != 2 || full.Changes[0].ID != "a" {
			t.Fatalf("covered window = %+v", full)
		}
		// Re-appending the same events does not duplicate them.
		store.AppendChanges(account, region, found, nil, "")
		again, _ := store.Changes(ctx, Query{Account: account}, now.Add(-time.Hour), now)
		if len(again.Changes) != 2 {
			t.Fatalf("duplicates after re-append: %d", len(again.Changes))
		}

		byService, _ := store.Changes(ctx, Query{Account: account, Service: "lambda"}, now.Add(-time.Hour), now)
		byARN, _ := store.Changes(ctx, Query{Account: account, ARN: "arn:aws:lambda:us-east-1:111122223333:function:worker"}, now.Add(-time.Hour), now)
		if len(byService.Changes) != 1 || len(byARN.Changes) != 1 || byARN.Changes[0].ID != "b" {
			t.Fatalf("filters = %+v / %+v", byService.Changes, byARN.Changes)
		}

		// A wider window than was read reports exactly the unread stretch.
		wide, _ := store.Changes(ctx, Query{Account: account}, now.Add(-2*time.Hour), now.Add(time.Hour))
		if wide.Complete || len(wide.Gaps) != 2 || !wide.Gaps[0].To.Equal(now.Add(-time.Hour)) || !wide.Gaps[1].From.Equal(now) {
			t.Fatalf("wide window gaps = %+v", wide.Gaps)
		}

		// A failed poll names its reason on the uncovered stretch.
		c.Advance(time.Hour)
		store.AppendChanges(account, region, nil, nil, "throttled")
		failed, _ := store.Changes(ctx, Query{Account: account}, now, c.Now())
		if failed.Complete || len(failed.Gaps) != 1 || failed.Gaps[0].Reason != model.GapThrottled {
			t.Fatalf("failed poll = %+v", failed.Gaps)
		}

		// As-of caps the window.
		asOf, _ := store.Changes(ctx, Query{Account: account, AsOf: now.Add(-30 * time.Minute)}, now.Add(-time.Hour), now)
		if len(asOf.Changes) != 1 || asOf.Changes[0].ID != "a" {
			t.Fatalf("as of = %+v", asOf.Changes)
		}

		// Another account with no checkpoint is not reported complete.
		other, _ := store.Changes(ctx, Query{Account: "444455556666"}, now.Add(-time.Hour), now)
		if other.Complete {
			t.Fatal("an account that was never polled claimed a complete window")
		}
	})
}

func TestChangeRetentionTrimsCoverageAndDays(t *testing.T) {
	eachBackend(t, func(t *testing.T) {
		store, _, c := newStore(t, WithOptions(func() Options { return Options{ChangeRetention: 24 * time.Hour} }))
		start := c.Now()
		store.AppendChanges(account, region, []model.Change{change("old", start.Add(-time.Hour), "ec2")}, []changes.Interval{{From: start.Add(-2 * time.Hour), To: start}}, "")
		c.Advance(72 * time.Hour)
		store.AppendChanges(account, region, []model.Change{change("new", c.Now().Add(-time.Minute), "ec2")}, []changes.Interval{{From: c.Now().Add(-time.Hour), To: c.Now()}}, "")
		checkpoint, _ := store.Checkpoint(account, region)
		if len(checkpoint.Covered) != 1 || !checkpoint.Covered[0].From.Equal(c.Now().Add(-time.Hour)) {
			t.Fatalf("checkpoint after retention = %+v", checkpoint)
		}
		kept, _ := store.Changes(context.Background(), Query{Account: account}, start.Add(-3*time.Hour), c.Now())
		if len(kept.Changes) != 1 || kept.Changes[0].ID != "new" {
			t.Fatalf("expired change still stored: %+v", kept.Changes)
		}
		result, _ := store.Changes(context.Background(), Query{Account: account}, start.Add(-2*time.Hour), start)
		if result.Complete || len(result.Changes) != 0 {
			t.Fatalf("pruned window = %+v", result)
		}
	})
}

// A Region whose change read was refused as not enabled has no changes to
// read: it is no gap and leaves the read complete. A Region never read is
// unknown, not off, and still leaves it incomplete.
func TestChangesRegionNotEnabledIsNoGap(t *testing.T) {
	eachBackend(t, func(t *testing.T) {
		store, _, c := newStore(t)
		now := c.Now()
		ctx := context.Background()
		if err := store.AppendChanges(account, region, nil, []changes.Interval{{From: now.Add(-time.Hour), To: now}}, ""); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordFailure(model.Unit{Account: account, Region: "af-south-1", Service: ChangeService}, regionDisabledCode); err != nil {
			t.Fatal(err)
		}
		off, err := store.Changes(ctx, Query{Account: account}, now.Add(-time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		if !off.Complete || len(off.Gaps) != 0 {
			t.Fatalf("a Region not enabled made the read incomplete: %+v", off.Gaps)
		}
		if err := store.RecordPending([]model.Unit{{Account: account, Region: "me-south-1", Service: ChangeService}}); err != nil {
			t.Fatal(err)
		}
		unknown, err := store.Changes(ctx, Query{Account: account}, now.Add(-time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		if unknown.Complete || len(unknown.Gaps) != 1 || unknown.Gaps[0].Region != "me-south-1" {
			t.Fatalf("a Region never read = %+v; want its gap, the read incomplete", unknown.Gaps)
		}
	})
}

// A Region Settings found not enabled is no gap of the change read behind
// suspects, as it is no gap of the change list: both read one Settings
// scope, so they agree even before any read was refused there.
func TestChangesAndFeedAgreeOnSettingsOffRegion(t *testing.T) {
	eachBackend(t, func(t *testing.T) {
		const offRegion = "eu-west-1"
		scope := []ScopeAccount{{Account: account, Name: "production", Regions: []string{region}, NotEnabled: []string{offRegion}}}
		fixture := newFeedFixture(t, scope)
		fixture.store.regionScope = func(context.Context) ([]ScopeAccount, bool, error) { return scope, true, nil }
		now := fixture.clock.Now()
		fixture.pollSettled(account, region)
		if err := fixture.store.RecordPending([]model.Unit{{Account: account, Region: offRegion, Service: ChangeService}}); err != nil {
			t.Fatal(err)
		}
		since, until := now.Add(-2*time.Hour), now.Add(-time.Hour)
		read, err := fixture.store.Changes(context.Background(), Query{Account: account}, since, until)
		if err != nil {
			t.Fatal(err)
		}
		for _, gap := range read.Gaps {
			if gap.Region == offRegion {
				t.Fatalf("change read reports the Settings-off Region as a gap: %+v", read.Gaps)
			}
		}
		if !read.Complete {
			t.Fatalf("change read incomplete over a Settings-off Region: %+v", read)
		}
		if gaps := gapsOf(fixture.answer(FeedRequest{}), offRegion); len(gaps) != 0 {
			t.Fatalf("change list reports the Settings-off Region as a gap: %+v", gaps)
		}
	})
}
