package kubernetes

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
)

// recordedInventoryStore records the inventory reads made through it: the
// starting point of each read of rows, and whether it was marked as a page or
// report read.
type recordedInventoryStore struct {
	storage.Provider
	inventory storage.KubernetesInventoryStore
	mu        sync.Mutex
	reads     []recordedInventoryRead
}

type recordedInventoryRead struct {
	since int64
	page  bool
}

func (store *recordedInventoryStore) KubernetesInventoryHead(ctx context.Context, scope storage.KubernetesInventoryScope) (storage.KubernetesInventoryHead, bool, error) {
	return store.inventory.KubernetesInventoryHead(ctx, scope)
}

func (store *recordedInventoryStore) ReadKubernetesInventory(ctx context.Context, scope storage.KubernetesInventoryScope, since int64) (storage.KubernetesInventoryRead, bool, error) {
	store.mu.Lock()
	store.reads = append(store.reads, recordedInventoryRead{since: since, page: storage.EvidenceReadRequested(ctx)})
	store.mu.Unlock()
	return store.inventory.ReadKubernetesInventory(ctx, scope, since)
}

func (store *recordedInventoryStore) PublishKubernetesInventory(ctx context.Context, publish storage.KubernetesInventoryPublish) (int64, error) {
	return store.inventory.PublishKubernetesInventory(ctx, publish)
}

func (store *recordedInventoryStore) taken() []recordedInventoryRead {
	store.mu.Lock()
	defer store.mu.Unlock()
	reads := store.reads
	store.reads = nil
	return reads
}

// A page's read of the stored inventory, and the health report's, are marked
// as page reads, so a database store serves them from its history read pool;
// the health report reads only the stored header, never every object.
func TestPageAndHealthInventoryReadsAreMarkedAndHealthReadsNoObjects(t *testing.T) {
	memory := storage.NewMemory()
	t.Cleanup(func() { _ = memory.Close() })
	scope := Scope{OrgID: "default", ClusterID: "page-read-pool", CredentialID: "credential"}
	now := time.Now().UTC().Truncate(time.Microsecond)
	owner := NewService(nil, scope, 0)
	owner.SetChangeStorage(memory)
	ownerCache(owner)
	generation := richGeneration(now)
	publishAs(t, owner, memory, "owner", &generation)

	store := &recordedInventoryStore{Provider: memory, inventory: memory.(storage.KubernetesInventoryStore)}
	reader := NewService(nil, scope, 0)
	reader.SetChangeStorage(store)

	observed := reader.recordedSnapshotObservedAt(t.Context())
	if want := snapshotObservedAt(generation); !observed.Equal(want) {
		t.Fatalf("health observed %s, want %s", observed, want)
	}
	reads := store.taken()
	if len(reads) == 0 {
		t.Fatal("the health report read nothing from the store")
	}
	for _, read := range reads {
		if !read.page || read.since <= 0 {
			t.Fatalf("health report read %+v, want only marked reads of the rows since the head", reads)
		}
	}

	_, _ = reader.readInventory(t.Context())
	reads = store.taken()
	if len(reads) == 0 {
		t.Fatal("a page with an empty cache read nothing from the store")
	}
	for _, read := range reads {
		if !read.page {
			t.Fatalf("page read %+v, want it marked as a page read", reads)
		}
	}
}
