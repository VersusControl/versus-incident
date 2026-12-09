package rules

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// The organization trail the management account owns refuses its status
// to a member: it reads not logging-unknown, never off, and is no gap the
// member could fix.
func TestOrganizationTrailStatusRefusedIsNotOff(t *testing.T) {
	store := readEstateActivity(t)
	view, err := estateSource(store).View(context.Background(), fakeaws.EstateHub)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, record := range view.Resources() {
		if record.ARN == fakeaws.EstateOrgTrailARN && record.Region == fakeaws.EstateGlobalRegion {
			found = true
			if logging := record.Attributes[model.AttrLogging]; logging != "" {
				t.Fatalf("organization trail logging = %q; want not read", logging)
			}
		}
	}
	if !found {
		t.Fatal("the hub's us-east-1 read holds no organization trail")
	}
	for _, gap := range view.Gaps() {
		if gap.Operation == "GetTrailStatus" {
			t.Fatalf("a refused organization trail status is a gap: %+v", gap)
		}
	}
	for _, finding := range (detectionOff{}).Evaluate(view) {
		t.Fatalf("detection off raised %+v on the hub", finding)
	}
}

// A trail read logging and found stopped on a later read, with no event in
// the feed, opens the detection-off issue with an unknown actor; started
// again, it resolves.
func TestTrailStoppedWithNoEventIsAnUnknownActor(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	fake.SetClock(clock)
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(clock))
	collector := collect.New(store, limit.NewManager(1000), collect.WithHTTPClient(fake.HTTPClient()), collect.WithRetries(0),
		collect.WithClock(clock), collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	const account, region = "111122223333", "us-east-1"
	target := collect.Target{AccountID: account, Regions: []string{region},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDWORLD", "world-secret", "session-"+account)}
	read := func() []issues.Finding {
		t.Helper()
		if _, err := collector.Sync(context.Background(), target, collect.KindInventory); err != nil {
			t.Fatal(err)
		}
		view, err := issues.NewSnapshotSource(store).View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		return (detectionOff{}).Evaluate(view)
	}
	if found := read(); len(found) != 0 {
		t.Fatalf("a logging trail raised %+v", found)
	}
	fake.SetTrailStopped(true)
	now = now.Add(25 * time.Hour)
	found := read()
	if len(found) != 1 || found[0].Severity != issues.SeverityCritical || !evidenceHas(found[0], "an unknown actor") {
		t.Fatalf("trail stopped with no event = %+v; want one critical issue naming an unknown actor", found)
	}
	fake.SetTrailStopped(false)
	now = now.Add(25 * time.Hour)
	if found := read(); len(found) != 0 {
		t.Fatalf("a trail started again still raises %+v", found)
	}
}
