package storage

import (
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// publishTestInventory publishes rows objects for a cluster under the lease
// at leaseKey, held by owner.
func publishTestInventory(t *testing.T, p *postgresProvider, cluster, leaseKey, owner string, rows int) {
	t.Helper()
	publish := KubernetesInventoryPublish{Scope: KubernetesInventoryScope{OrgID: "default", ClusterID: cluster}, LeaseKey: leaseKey, Owner: owner, Revision: "r1", Header: []byte(`{"view":{}}`)}
	for i := range rows {
		publish.Rows = append(publish.Rows, KubernetesInventoryRow{Part: 1, Key: fmt.Sprintf("object-%05d", i), Data: fmt.Appendf(nil, `{"name":"object-%05d","padding":"%0200d"}`, i, i)})
	}
	if _, err := p.PublishKubernetesInventory(t.Context(), publish); err != nil {
		t.Fatal(err)
	}
}

// Page reads of stored inventory use the history read pool, and overlapping
// page reads of one cluster share one database read. With every page read
// waiting on the inventory table, history saves and lease renewals on the
// history save pool keep committing.
func TestPostgresPageInventoryReadsLeaveTheSavePoolFree(t *testing.T) {
	const clusters, repeats = 5, 3
	dsn := worstCaseDatabase(t)
	p := worstCaseProvider(t, dsn, PostgresOptions{})
	leaseKey, owner := "kubernetes/inventory-lease/page-reads", "replica-a"
	lease := mustHistoryLease(t, owner, time.Now().Add(time.Minute))
	if err := p.WriteBlob(leaseKey, lease); err != nil {
		t.Fatal(err)
	}
	for c := range clusters {
		publishTestInventory(t, p, fmt.Sprintf("page-%d", c), leaseKey, owner, 2000)
	}

	// Every read of inventory objects waits until the table is released.
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	lock, err := admin.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			_ = lock.Rollback()
		}
	}
	defer release()
	if _, err = lock.ExecContext(t.Context(), `LOCK TABLE kubernetes_inventory_objects IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	before, callersBefore := p.inventoryReads.reads.Load(), p.inventoryReads.callers.Load()
	type answer struct {
		rows int
		err  error
	}
	answers := make(chan answer, clusters*repeats)
	ctx := EvidenceReadContext(t.Context())
	for c := range clusters {
		for range repeats {
			go func() {
				read, _, err := p.ReadKubernetesInventory(ctx, KubernetesInventoryScope{OrgID: "default", ClusterID: fmt.Sprintf("page-%d", c)}, 0)
				answers <- answer{len(read.Rows), err}
			}()
		}
	}
	eventually(t, "one waiting read of inventory objects per cluster", func() bool {
		var waiting int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%FROM kubernetes_inventory_objects%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting == clusters && p.inventoryReads.callers.Load()-callersBefore == clusters*repeats
	})

	// The save pool is free: a lease renewal and lease-fenced saves commit.
	renewal := mustHistoryLease(t, owner, time.Now().Add(time.Minute+time.Second))
	if won, err := p.CompareAndSwapBlobContext(t.Context(), leaseKey, lease, renewal); err != nil || !won {
		t.Fatalf("lease renewal while page reads wait: won %t, %v", won, err)
	}
	lease = renewal
	scope := EvidenceScope{OrgID: "default", ClusterID: "page-reads", ClusterUID: "physical"}
	for _, batch := range historyCaptures(t, time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond), steadyIssues, steadyIssues) {
		if _, err := leaseFencedSave(t.Context(), p, scope, leaseKey, owner, &lease, batch); err != nil {
			t.Fatalf("history save while page reads wait: %v", err)
		}
	}

	release()
	for range clusters * repeats {
		got := waitFor(t, answers, "a page read after the table is released")
		if got.err != nil || got.rows != 2000 {
			t.Fatalf("page read answered %d rows, %v; want 2000", got.rows, got.err)
		}
	}
	if reads := p.inventoryReads.reads.Load() - before; reads != clusters {
		t.Fatalf("%d database reads for %d page reads of %d clusters, want one per cluster", reads, clusters*repeats, clusters)
	}
}
