package storage

import (
	"testing"
	"time"
)

// SetKubernetesPruneHooks gives a store's cluster prune the clock it judges
// against (memory and file) and a step that runs between its blob and head
// passes (file and Postgres). Both are removed when the test ends.
func SetKubernetesPruneHooks(t testing.TB, provider Provider, clock func() time.Time, beforeHeads func()) {
	t.Helper()
	switch store := provider.(type) {
	case *memoryProvider:
		if beforeHeads != nil {
			t.Fatal("a memory prune has no step between its blob and head passes")
		}
		store.mu.Lock()
		store.kubernetesPruneClock = clock
		store.mu.Unlock()
		t.Cleanup(func() {
			store.mu.Lock()
			store.kubernetesPruneClock = nil
			store.mu.Unlock()
		})
	case *fileProvider:
		store.kubernetesPruneClock, store.kubernetesPruneBeforeHeads = clock, beforeHeads
		t.Cleanup(func() { store.kubernetesPruneClock, store.kubernetesPruneBeforeHeads = nil, nil })
	case *postgresProvider:
		if clock != nil {
			t.Fatal("a Postgres prune judges on the database's clock; age the rows instead")
		}
		store.kubernetesPruneBeforeHeads = beforeHeads
		t.Cleanup(func() { store.kubernetesPruneBeforeHeads = nil })
	default:
		t.Fatalf("%T has no cluster prune hooks", provider)
	}
}

// SetKubernetesPruneBlobStep gives a file store's cluster prune a step that
// runs after it judged a blob quiet and before it takes the blob's lock to
// remove it. It is removed when the test ends.
func SetKubernetesPruneBlobStep(t testing.TB, provider Provider, step func(name string)) {
	t.Helper()
	store, ok := provider.(*fileProvider)
	if !ok {
		t.Fatalf("%T has no step between judging and removing a blob", provider)
	}
	store.kubernetesPruneBeforeBlobRemove = step
	t.Cleanup(func() { store.kubernetesPruneBeforeBlobRemove = nil })
}
