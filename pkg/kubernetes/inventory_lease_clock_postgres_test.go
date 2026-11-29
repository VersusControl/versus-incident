package kubernetes

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// On Postgres a lease's expiry is judged on the database's clock: a replica
// whose own clock runs ten minutes ahead cannot take a live lease, and one
// running ten minutes behind takes an expired lease at once.
func TestInventoryLeaseExpiryUsesTheDatabaseClock(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	scope := Scope{OrgID: "default", ClusterID: "clock-" + uuid.NewString()}
	skewed := func(offset time.Duration) *Service {
		service := NewService(nil, scope, 0)
		service.leaseClock = func() time.Time { return time.Now().Add(offset) }
		return service
	}

	owner := NewService(nil, scope, 0)
	if _, owned, err := owner.claimInventory(t.Context(), provider, "owner"); err != nil || !owned {
		t.Fatalf("owner claim: owned=%v err=%v", owned, err)
	}
	if _, owned, err := skewed(10*time.Minute).claimInventory(t.Context(), provider, "ahead"); err != nil || owned {
		t.Fatalf("a replica whose clock runs ahead took a live lease: owned=%v err=%v", owned, err)
	}
	if lease := inventoryLeaseOf(t, provider, scope); lease.Owner != "owner" {
		t.Fatalf("lease owner = %q after the skewed claim", lease.Owner)
	}

	// The lease runs out on the database's clock.
	databaseNow, err := provider.(storage.StoreClock).StoreNow(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	expired, err := json.Marshal(inventoryLeaseRecord{Owner: "owner", Expires: databaseNow.Add(-time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.WriteBlob(inventoryLeaseKey(scope), expired); err != nil {
		t.Fatal(err)
	}
	behind := skewed(-10 * time.Minute)
	lease, owned, err := behind.claimInventory(t.Context(), provider, "behind")
	if err != nil || !owned {
		t.Fatalf("a replica whose clock runs behind did not take an expired lease: owned=%v err=%v", owned, err)
	}
	// Its lease is written in database time and holds for a whole lease
	// there, whatever its own clock says.
	if stored := inventoryLeaseOf(t, provider, scope); stored.Owner != "behind" || stored.Expires.Before(databaseNow.Add(inventoryLeaseTTL/2)) {
		t.Fatalf("taken lease = %+v, database time %s", stored, databaseNow)
	}
	if left := time.Until(lease.expiresAt()); left < inventoryLeaseTTL/2 || left > inventoryLeaseTTL+time.Minute {
		t.Fatalf("the behind replica thinks its lease has %s left", left)
	}
	if err := lease.renew(t.Context(), behind); err != nil {
		t.Fatalf("renewal by the behind replica: %v", err)
	}
	if _, owned, err := skewed(10*time.Minute).claimInventory(t.Context(), provider, "ahead"); err != nil || owned {
		t.Fatalf("a replica whose clock runs ahead took the renewed lease: owned=%v err=%v", owned, err)
	}
}

// clocklessStore stands for a wrapper that forwards the store clock but whose
// own store keeps none.
type clocklessStore struct {
	storage.Provider
	storage.BlobCAS
	storage.KubernetesInventoryStore
}

func (clocklessStore) StoreNow(context.Context) (time.Time, error) {
	return time.Time{}, storage.ErrUnsupported
}

// A store that answers it has no clock is claimed on the local clock, as a
// memory or file store is; it is not a failed claim.
func TestInventoryLeaseClaimUsesTheLocalClockWhenTheStoreHasNone(t *testing.T) {
	base := storage.NewMemory()
	provider := clocklessStore{Provider: base, BlobCAS: base.(storage.BlobCAS), KubernetesInventoryStore: base.(storage.KubernetesInventoryStore)}
	scope := Scope{OrgID: "default", ClusterID: "clockless"}
	lease, owned, err := NewService(nil, scope, 0).claimInventory(t.Context(), provider, "owner")
	if err != nil || !owned {
		t.Fatalf("claim on a store without a clock: owned=%v err=%v", owned, err)
	}
	if lease.skew != 0 {
		t.Fatalf("lease skew = %s on the local clock", lease.skew)
	}
	if left := time.Until(lease.expiresAt()); left <= 0 || left > inventoryLeaseTTL {
		t.Fatalf("claimed lease has %s left", left)
	}
}

// slowClockStore answers the store's time after a simulated wait: it moves
// the replica's injected clock forward by delay before it answers with the
// time the store read when the request arrived.
type slowClockStore struct {
	storage.Provider
	storage.BlobCAS
	storage.KubernetesInventoryStore
	local *time.Time
	store time.Time
	delay time.Duration
}

func (clock *slowClockStore) StoreNow(context.Context) (time.Time, error) {
	*clock.local = clock.local.Add(clock.delay)
	return clock.store, nil
}

// Time spent waiting for the store's answer is not clock skew: a replica whose
// clock read took 10 s cannot take a lease that is live on the store's clock,
// and the slow sample does not change the skew it measured before.
func TestInventoryLeaseClaimIgnoresTheWaitForTheStoreClock(t *testing.T) {
	base := storage.NewMemory()
	scope := Scope{OrgID: "default", ClusterID: "slow-clock"}
	start := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	local := start
	provider := &slowClockStore{Provider: base, BlobCAS: base.(storage.BlobCAS), KubernetesInventoryStore: base.(storage.KubernetesInventoryStore), local: &local, store: start}
	live, err := json.Marshal(inventoryLeaseRecord{Owner: "owner", Expires: start.Add(5 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if err := base.WriteBlob(inventoryLeaseKey(scope), live); err != nil {
		t.Fatal(err)
	}
	replica := NewService(nil, scope, 0)
	replica.leaseClock = func() time.Time { return local }

	// A quick answer measures the skew: the store's clock is 2 s ahead.
	provider.store, provider.delay = start.Add(2*time.Second), 0
	if _, owned, err := replica.claimInventory(t.Context(), provider, "replica"); err != nil || owned {
		t.Fatalf("quick claim of a live lease: owned=%v err=%v", owned, err)
	}
	if skew := replica.leaseSkew.Skew(); skew != 2*time.Second {
		t.Fatalf("measured skew = %s, want 2s", skew)
	}

	// A slow answer: the store read 12:00:03, and the reply took 10 s.
	provider.store, provider.delay = start.Add(3*time.Second), 10*time.Second
	if _, owned, err := replica.claimInventory(t.Context(), provider, "replica"); err != nil || owned {
		t.Fatalf("a 10 s wait for the store's clock let a replica take a live lease: owned=%v err=%v", owned, err)
	}
	if skew := replica.leaseSkew.Skew(); skew != 2*time.Second {
		t.Fatalf("a slow sample changed the skew to %s", skew)
	}
	if record := inventoryLeaseOf(t, base, scope); record.Owner != "owner" {
		t.Fatalf("lease owner = %q", record.Owner)
	}
}
