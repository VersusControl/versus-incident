package kubernetes

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
)

// storedInventory reads every stored row of scope's org and cluster.
func storedInventory(t testing.TB, provider storage.Provider, scope Scope) storage.KubernetesInventoryRead {
	t.Helper()
	store := inventoryStoreOf(provider)
	if store == nil {
		t.Fatalf("%T keeps no Kubernetes inventory", provider)
	}
	read, _, err := store.ReadKubernetesInventory(context.Background(), storedInventoryScope(scope), 0)
	if err != nil {
		t.Fatal(err)
	}
	return read
}

// corruptStoredInventory publishes rows over scope's stored generation as
// owner, keeping its header, so the stored copy no longer reads back.
func corruptStoredInventory(t testing.TB, provider storage.Provider, scope Scope, owner string, rows ...storage.KubernetesInventoryRow) {
	t.Helper()
	current := storedInventory(t, provider, scope)
	_, err := inventoryStoreOf(provider).PublishKubernetesInventory(context.Background(), storage.KubernetesInventoryPublish{
		Scope: storedInventoryScope(scope), LeaseKey: inventoryLeaseKey(scope), Owner: owner, BaseSeq: current.Head.Seq,
		Revision: "corrupt-" + current.Head.Revision, Header: current.Head.Header, Rows: rows, TombstoneAge: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
}

// inventoryLeaseOf reads scope's inventory lease.
func inventoryLeaseOf(t testing.TB, provider storage.Provider, scope Scope) inventoryLeaseRecord {
	t.Helper()
	raw, err := provider.ReadBlob(inventoryLeaseKey(scope))
	if err != nil {
		t.Fatal(err)
	}
	var record inventoryLeaseRecord
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &record); err != nil {
			t.Fatal(err)
		}
	}
	return record
}

// expireInventoryLease ends scope's inventory lease now, as if its holder had
// crashed a lease ago.
func expireInventoryLease(t testing.TB, provider storage.Provider, scope Scope) {
	t.Helper()
	record := inventoryLeaseOf(t, provider, scope)
	record.Expires = time.Now().Add(-time.Second)
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.WriteBlob(inventoryLeaseKey(scope), raw); err != nil {
		t.Fatal(err)
	}
}

// seedStoredInventory publishes generation as scope's stored generation, as a
// replica that has since stopped would have, and returns it as published.
func seedStoredInventory(t testing.TB, provider storage.Provider, scope Scope, generation inventoryGeneration) inventoryGeneration {
	t.Helper()
	seeder := NewService(nil, scope, 0)
	seeder.SetChangeStorage(provider)
	lease, owned, err := seeder.claimInventory(context.Background(), provider, "seed-owner")
	if err != nil || !owned {
		t.Fatalf("seed claim: owned=%v err=%v", owned, err)
	}
	if err := lease.publish(context.Background(), seeder, &generation); err != nil {
		t.Fatal(err)
	}
	if err := lease.release(); err != nil {
		t.Fatal(err)
	}
	return generation
}

// rewriteStoredHeader republishes scope's stored generation with its header
// changed by edit and its rows and revision unchanged, under a lease taken
// for the rewrite and then put back as it was.
func rewriteStoredHeader(t testing.TB, provider storage.Provider, scope Scope, edit func(map[string]json.RawMessage)) {
	t.Helper()
	current := storedInventory(t, provider, scope)
	header := map[string]json.RawMessage{}
	if err := json.Unmarshal(current.Head.Header, &header); err != nil {
		t.Fatal(err)
	}
	edit(header)
	rewritten, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := provider.ReadBlob(inventoryLeaseKey(scope))
	if err != nil {
		t.Fatal(err)
	}
	held, err := json.Marshal(inventoryLeaseRecord{Owner: "header-rewrite", Expires: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.WriteBlob(inventoryLeaseKey(scope), held); err != nil {
		t.Fatal(err)
	}
	_, err = inventoryStoreOf(provider).PublishKubernetesInventory(context.Background(), storage.KubernetesInventoryPublish{
		Scope: storedInventoryScope(scope), LeaseKey: inventoryLeaseKey(scope), Owner: "header-rewrite", BaseSeq: current.Head.Seq,
		Revision: current.Head.Revision, Header: rewritten, TombstoneAge: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.WriteBlob(inventoryLeaseKey(scope), lease); err != nil {
		t.Fatal(err)
	}
}
