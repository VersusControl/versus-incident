package storage_test

import (
	"context"
	"errors"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// Every backend gives a blob one version while its value stands and another
// after a write, and reports a missing blob as not found.
func TestBlobVersionMovesOnlyWithWrites(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		versioner := storage.BlobVersionerOf(provider)
		if versioner == nil {
			t.Fatalf("%T tells no blob versions", provider)
		}
		ctx := context.Background()
		name := "kubernetes/capture-state/" + uuid.NewString() + ".json"
		if _, found, err := versioner.BlobVersion(ctx, name); err != nil || found {
			t.Fatalf("missing blob: found=%t %v", found, err)
		}
		cas := provider.(storage.BlobCAS)
		first := []byte(`{"lease":{"owner":"a"}}`)
		if swapped, err := cas.CompareAndSwapBlob(name, nil, first); err != nil || !swapped {
			t.Fatalf("create: %t %v", swapped, err)
		}
		v1, found, err := versioner.BlobVersion(ctx, name)
		if err != nil || !found || v1 == "" {
			t.Fatalf("version after a write: %q %t %v", v1, found, err)
		}
		if again, _, _ := versioner.BlobVersion(ctx, name); again != v1 {
			t.Fatalf("version moved without a write: %q then %q", v1, again)
		}
		second := []byte(`{"lease":{"owner":"b"}}`)
		if swapped, err := cas.CompareAndSwapBlob(name, first, second); err != nil || !swapped {
			t.Fatalf("rewrite: %t %v", swapped, err)
		}
		if v2, found, err := versioner.BlobVersion(ctx, name); err != nil || !found || v2 == v1 {
			t.Fatalf("version after a rewrite: %q (was %q) %t %v", v2, v1, found, err)
		}
		if swapped, err := cas.CompareAndSwapBlob(name, second, nil); err != nil || !swapped {
			t.Fatalf("delete: %t %v", swapped, err)
		}
		if _, found, err := versioner.BlobVersion(ctx, name); err != nil || found {
			t.Fatalf("deleted blob: found=%t %v", found, err)
		}
	})
}

// Behind an observed provider the versioner is still reachable, and a probe
// whose context has ended does not reach the store.
func TestBlobVersionerOfReachesThroughObserve(t *testing.T) {
	classified := errors.New("classified")
	observed := storage.Observe(storage.NewMemory(), func(err error) error {
		if err == nil {
			return nil
		}
		return errors.Join(classified, err)
	})
	versioner := storage.BlobVersionerOf(observed)
	if versioner == nil {
		t.Fatal("an observed memory provider tells no blob versions")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := versioner.BlobVersion(ctx, "kubernetes/capture-state/x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled probe: %v", err)
	}
	if storage.BlobVersionerOf(nil) != nil {
		t.Fatal("a nil provider tells blob versions")
	}
}
