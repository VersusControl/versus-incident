package storage_test

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// openBlobStorePair opens the Postgres provider, which migrates the schema,
// and a standalone blob store on a separate one-connection pool the test
// owns, the way a component with its own small pool uses it.
func openBlobStorePair(t *testing.T) (storage.Provider, storage.ContextBlobStore, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set; skipping postgres blob store tests")
	}
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatalf("NewPostgres: %v", err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open caller pool: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return provider, storage.NewPostgresBlobStore(db), db
}

// A blob written through the standalone store is the blob the provider reads
// under the same name, and the other way round, for the shared table and for
// a name in an org namespace.
func TestPostgresBlobStoreSharesBlobsWithTheProvider(t *testing.T) {
	provider, store, _ := openBlobStorePair(t)
	ctx := t.Context()
	base := fmt.Sprintf("blob-store-%d", time.Now().UnixNano())
	for _, name := range []string{base + "/status", "org/acme/" + base + "/status"} {
		t.Cleanup(func() { _ = storage.DeleteBlob(provider, name) })

		if err := store.WriteBlobContext(ctx, name, []byte("from store")); err != nil {
			t.Fatalf("store write %s: %v", name, err)
		}
		if data, err := provider.ReadBlob(name); err != nil || string(data) != "from store" {
			t.Fatalf("provider read of store write %s = %q, %v", name, data, err)
		}
		if err := provider.WriteBlob(name, []byte("from provider")); err != nil {
			t.Fatalf("provider write %s: %v", name, err)
		}
		if data, err := store.ReadBlobContext(ctx, name); err != nil || string(data) != "from provider" {
			t.Fatalf("store read of provider write %s = %q, %v", name, data, err)
		}
		if listed, err := provider.ListBlobs(name); err != nil || len(listed) != 1 || string(listed[0].Data) != "from provider" {
			t.Fatalf("provider list %s = %v, %v; want the one blob", name, listed, err)
		}
	}
}

// The standalone store answers a missing blob, a stale compare, a create over
// an existing blob and a delete of a missing blob exactly as the provider
// does, and each side sees the other's swaps.
func TestPostgresBlobStoreMatchesTheProviderOnMissingBlobsAndConflicts(t *testing.T) {
	provider, store, _ := openBlobStorePair(t)
	ctx := t.Context()
	storeCAS, ok := store.(storage.ContextBlobCAS)
	if !ok {
		t.Fatalf("blob store %T does not compare and swap", store)
	}
	if _, ok := store.(storage.BlobCAS); !ok {
		t.Fatalf("blob store %T does not implement storage.BlobCAS", store)
	}
	providerCAS := provider.(storage.ContextBlobCAS)
	name := fmt.Sprintf("blob-store-%d/cas", time.Now().UnixNano())
	t.Cleanup(func() { _ = storage.DeleteBlob(provider, name) })

	storeData, storeErr := store.ReadBlobContext(ctx, name)
	providerData, providerErr := provider.(storage.ContextBlobStore).ReadBlobContext(ctx, name)
	if storeData != nil || storeErr != nil || providerData != nil || providerErr != nil {
		t.Fatalf("missing blob: store = %q, %v; provider = %q, %v; want nil, nil from both", storeData, storeErr, providerData, providerErr)
	}
	storeDeleter, ok := store.(storage.BlobDeleter)
	if !ok {
		t.Fatalf("blob store %T does not delete", store)
	}
	if err := storeDeleter.DeleteBlob(name); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("store delete of a missing blob = %v; want ErrNotFound", err)
	}
	if err := storage.DeleteBlob(provider, name); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("provider delete of a missing blob = %v; want ErrNotFound", err)
	}

	for _, step := range []struct {
		what                  string
		cas                   storage.ContextBlobCAS
		expected, replacement []byte
		want                  bool
		after                 []byte
	}{
		{"store creates when absent", storeCAS, nil, []byte("one"), true, []byte("one")},
		{"provider create over an existing blob", providerCAS, nil, []byte("other"), false, []byte("one")},
		{"store create over an existing blob", storeCAS, nil, []byte("other"), false, []byte("one")},
		{"provider swaps the store's value", providerCAS, []byte("one"), []byte("two"), true, []byte("two")},
		{"store stale compare", storeCAS, []byte("one"), []byte("other"), false, []byte("two")},
		{"provider stale compare", providerCAS, []byte("one"), []byte("other"), false, []byte("two")},
		{"store swaps the provider's value", storeCAS, []byte("two"), []byte("three"), true, []byte("three")},
		{"store stale delete", storeCAS, []byte("two"), nil, false, []byte("three")},
		{"store matching delete", storeCAS, []byte("three"), nil, true, nil},
		{"store swap with nothing on either side", storeCAS, nil, nil, false, nil},
	} {
		swapped, err := step.cas.CompareAndSwapBlobContext(ctx, name, step.expected, step.replacement)
		if err != nil || swapped != step.want {
			t.Fatalf("%s: swapped=%v err=%v; want %v", step.what, swapped, err, step.want)
		}
		for side, read := range map[string]func() ([]byte, error){
			"provider": func() ([]byte, error) { return provider.ReadBlob(name) },
			"store":    func() ([]byte, error) { return store.ReadBlobContext(ctx, name) },
		} {
			data, err := read()
			if err != nil || string(data) != string(step.after) || (data == nil) != (step.after == nil) {
				t.Fatalf("%s: %s reads %q (%v); want %q", step.what, side, data, err, step.after)
			}
		}
	}

	if err := provider.WriteBlob(name, []byte("kept")); err != nil {
		t.Fatal(err)
	}
	if err := storeDeleter.DeleteBlob(name); err != nil {
		t.Fatalf("store delete of the provider's blob: %v", err)
	}
	if data, err := provider.ReadBlob(name); err != nil || data != nil {
		t.Fatalf("provider read after store delete = %q, %v; want nil, nil", data, err)
	}
}

// The store runs on the pool it was given and opens none of its own: with
// that pool closed, every operation fails instead of reaching the database.
func TestPostgresBlobStoreUsesOnlyTheCallersPool(t *testing.T) {
	_, store, db := openBlobStorePair(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("blob-store-%d/closed", time.Now().UnixNano())
	if _, err := store.ReadBlobContext(t.Context(), name); err == nil {
		t.Fatal("read on a closed pool succeeded; the store reached the database another way")
	}
	if err := store.WriteBlobContext(t.Context(), name, []byte("x")); err == nil {
		t.Fatal("write on a closed pool succeeded; the store reached the database another way")
	}
	if _, err := store.(storage.ContextBlobCAS).CompareAndSwapBlobContext(t.Context(), name, nil, []byte("x")); err == nil {
		t.Fatal("swap on a closed pool succeeded; the store reached the database another way")
	}
	if err := store.(storage.BlobDeleter).DeleteBlob(name); err == nil || errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("delete on a closed pool = %v; want a pool error", err)
	}
}
