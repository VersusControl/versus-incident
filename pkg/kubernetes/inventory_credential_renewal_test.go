package kubernetes

import (
	"context"
	"database/sql"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
)

// blobWriteRecorder records the name of every blob written through it and the
// rows of every inventory publish, so a test can tell which keys a sequence
// of steps created.
type blobWriteRecorder struct {
	storage.Provider
	cas   storage.BlobCAS
	store storage.KubernetesInventoryStore

	mu      sync.Mutex
	written map[string]bool
	objects int
	removed int
}

func newBlobWriteRecorder(provider storage.Provider) *blobWriteRecorder {
	return &blobWriteRecorder{Provider: provider, cas: provider.(storage.BlobCAS), store: provider.(storage.KubernetesInventoryStore), written: map[string]bool{}}
}

func (recorder *blobWriteRecorder) note(name string) {
	recorder.mu.Lock()
	recorder.written[name] = true
	recorder.mu.Unlock()
}

// take returns the names written and the object rows and removals published
// since the last take, and starts counting again.
func (recorder *blobWriteRecorder) take() (names []string, objects, removed int) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	for name := range recorder.written {
		names = append(names, name)
	}
	sort.Strings(names)
	objects, removed = recorder.objects, recorder.removed
	recorder.written, recorder.objects, recorder.removed = map[string]bool{}, 0, 0
	return names, objects, removed
}

func (recorder *blobWriteRecorder) WriteBlob(name string, data []byte) error {
	recorder.note(name)
	return recorder.Provider.WriteBlob(name, data)
}

func (recorder *blobWriteRecorder) CompareAndSwapBlob(name string, expected, replacement []byte) (bool, error) {
	recorder.note(name)
	return recorder.cas.CompareAndSwapBlob(name, expected, replacement)
}

func (recorder *blobWriteRecorder) KubernetesInventoryHead(ctx context.Context, scope storage.KubernetesInventoryScope) (storage.KubernetesInventoryHead, bool, error) {
	return recorder.store.KubernetesInventoryHead(ctx, scope)
}

func (recorder *blobWriteRecorder) ReadKubernetesInventory(ctx context.Context, scope storage.KubernetesInventoryScope, since int64) (storage.KubernetesInventoryRead, bool, error) {
	return recorder.store.ReadKubernetesInventory(ctx, scope, since)
}

func (recorder *blobWriteRecorder) PublishKubernetesInventory(ctx context.Context, publish storage.KubernetesInventoryPublish) (int64, error) {
	recorder.mu.Lock()
	for _, row := range publish.Rows {
		switch {
		case row.Data == nil:
			recorder.removed++
		case row.Part != inventoryPartSection:
			recorder.objects++
		}
	}
	recorder.mu.Unlock()
	return recorder.store.PublishKubernetesInventory(ctx, publish)
}

// A cluster whose credential is renewed a hundred times keeps one inventory
// lease, one stored head and the same rows: each renewal's successor takes
// over the generation its predecessor served, claims the one lease once the
// predecessor lets it go, and publishes only what changed. The sequence moves
// by one on every publish and nothing the cluster had is lost.
func TestCredentialRenewalsKeepOneInventoryLeaseAndHead(t *testing.T) {
	inventoryStoreBackends(t, func(t *testing.T, provider storage.Provider, scope Scope) {
		const renewals = 100
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Microsecond)
		recorder := newBlobWriteRecorder(provider)
		epoch := func(i int) Scope {
			renewed := scope
			renewed.CredentialID = "credential-epoch-" + strconv.Itoa(i)
			return renewed
		}

		previous := NewService(nil, epoch(0), 0)
		previous.SetChangeStorage(recorder)
		previousCache := ownerCache(previous)
		lease, owned, err := previous.claimInventory(ctx, recorder, "worker-0")
		if err != nil || !owned {
			t.Fatalf("first claim: owned=%v err=%v", owned, err)
		}
		generation := richGeneration(now)
		if err := lease.publish(ctx, previous, &generation); err != nil {
			t.Fatal(err)
		}
		served, err := cloneInventoryGeneration(generation)
		if err != nil {
			t.Fatal(err)
		}
		previousCache.mu.Lock()
		previousCache.generation = served
		previousCache.mu.Unlock()
		firstKeys, _, _ := recorder.take()
		firstRead := storedInventory(t, provider, scope)
		firstReady, err := readFirstPublication(provider, scope)
		if err != nil || firstReady.IsZero() {
			t.Fatalf("first publication not recorded: %v %v", firstReady, err)
		}

		for i := 1; i <= renewals; i++ {
			// The predecessor's worker stops and lets the lease go.
			if err := lease.release(); err != nil {
				t.Fatalf("renewal %d: release: %v", i, err)
			}
			successor := NewService(nil, epoch(i), 0)
			successor.SetChangeStorage(recorder)
			successor.inheritInventory(previous)
			successor.changes.mu.Lock()
			cache := successor.changes.inventories[successor.indexScope()]
			successor.changes.mu.Unlock()
			if cache == nil {
				t.Fatalf("renewal %d: the successor took over no inventory", i)
			}
			cache.mu.RLock()
			inherited := cache.generation
			cache.mu.RUnlock()
			if inherited.Revision != served.Revision {
				t.Fatalf("renewal %d: the successor serves revision %q, its predecessor served %q", i, inherited.Revision, served.Revision)
			}

			lease, owned, err = successor.claimInventory(ctx, recorder, "worker-"+strconv.Itoa(i))
			if err != nil || !owned {
				t.Fatalf("renewal %d: claim: owned=%v err=%v", i, owned, err)
			}
			next, err := cloneInventoryGeneration(inherited)
			if err != nil {
				t.Fatal(err)
			}
			next.View.Records[0].ResourceVersion = strconv.Itoa(i + 1)
			if err := lease.publish(ctx, successor, &next); err != nil {
				t.Fatalf("renewal %d: publish: %v", i, err)
			}
			keys, objects, removed := recorder.take()
			for _, key := range keys {
				if !containsString(firstKeys, key) {
					t.Fatalf("renewal %d wrote the new key %q; the first epoch wrote only %q", i, key, firstKeys)
				}
			}
			if objects != 1 || removed != 0 {
				t.Fatalf("renewal %d changed one object and published %d object rows and %d removals", i, objects, removed)
			}
			head, found, err := inventoryStoreOf(provider).KubernetesInventoryHead(ctx, storedInventoryScope(scope))
			if err != nil || !found || head.Seq != int64(i+1) || head.Revision != next.Revision {
				t.Fatalf("renewal %d: head = %+v found=%v err=%v, want seq %d revision %s", i, head, found, err, i+1, next.Revision)
			}

			served, err = cloneInventoryGeneration(next)
			if err != nil {
				t.Fatal(err)
			}
			cache.mu.Lock()
			cache.generation = served
			cache.mu.Unlock()
			previous = successor
		}

		leases := 0
		for _, key := range firstKeys {
			if strings.HasPrefix(key, "kubernetes/inventory-lease/") {
				leases++
			}
		}
		if leases != 1 {
			t.Fatalf("the cluster has %d inventory lease keys: %q", leases, firstKeys)
		}
		final := storedInventory(t, provider, scope)
		if len(final.Rows) != len(firstRead.Rows) {
			t.Fatalf("the stored rows went from %d to %d over %d renewals", len(firstRead.Rows), len(final.Rows), renewals)
		}
		read, head, err := readInventoryGeneration(provider, epoch(renewals+1), "")
		if err != nil || head.Seq != renewals+1 {
			t.Fatalf("read after the renewals: head=%+v err=%v", head, err)
		}
		sameGeneration(t, "generation after the renewals", read, served)
		if read.FirstReadyAt != firstReady {
			t.Fatalf("first ready moved from %v to %v", firstReady, read.FirstReadyAt)
		}
		if dsn := os.Getenv("TEST_POSTGRES_DSN"); dsn != "" && strings.HasSuffix(t.Name(), "/postgres") {
			db, err := sql.Open("pgx", dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var heads, rows int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM kubernetes_inventory_heads WHERE cluster_id=$1`, scope.ClusterID).Scan(&heads); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM kubernetes_inventory_objects WHERE cluster_id=$1`, scope.ClusterID).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if heads != 1 || rows != len(firstRead.Rows) {
				t.Fatalf("after %d renewals the cluster has %d head rows and %d stored rows, want 1 and %d", renewals, heads, rows, len(firstRead.Rows))
			}
		}
	})
}
