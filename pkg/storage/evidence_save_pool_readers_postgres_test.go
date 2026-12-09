package storage

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Followers read each cluster's inventory head and lease over and over, on the same
// few connections lease-fenced saves use, while incident writes hold every
// connection of the shared pool. Neither starves the other: every reader
// keeps reading and every cluster keeps publishing, renewing and saving, both
// while the other runs.
func TestPostgresInventoryReadersAndFencedSavesShareTheSavePool(t *testing.T) {
	const clusters, readers, rounds, readsEach, captureCount = 4, 32, 3, 20, 200
	total := postgresPositiveOption(0, "POSTGRES_MAX_OPEN_CONNS", defaultPostgresMaxOpenConns)
	saves := historySaveConnections(total)
	if saves == 0 {
		t.Skipf("POSTGRES_MAX_OPEN_CONNS=%d is under four: the store keeps no save pool apart from the shared one", total)
	}
	dsn := worstCaseDatabase(t)
	p := worstCaseProvider(t, dsn, PostgresOptions{})
	if p.historySaveDB == nil || p.historySaveDB.Stats().MaxOpenConnections != saves {
		t.Fatalf("the history save pool is not the %d connections a total of %d gives", saves, total)
	}
	leases := make([][]byte, clusters)
	leaseKey := func(c int) string { return fmt.Sprintf("kubernetes/inventory-lease/readers-%d", c) }
	inventory := func(c int) KubernetesInventoryScope {
		return KubernetesInventoryScope{OrgID: "default", ClusterID: fmt.Sprintf("readers-%d", c)}
	}
	publish := func(ctx context.Context, c int, base int64, round int) (int64, error) {
		return p.PublishKubernetesInventory(ctx, KubernetesInventoryPublish{Scope: inventory(c), LeaseKey: leaseKey(c), Owner: "replica", BaseSeq: base, Revision: fmt.Sprintf("r%d", round), Header: []byte(`{}`),
			Rows: []KubernetesInventoryRow{{Key: "pod", Data: fmt.Appendf(nil, `{"round":%d}`, round)}}, TombstoneAge: time.Hour})
	}
	seqs := make([]int64, clusters)
	for c := range clusters {
		leases[c] = mustHistoryLease(t, "replica", time.Now().Add(time.Minute))
		if err := p.WriteBlob(leaseKey(c), leases[c]); err != nil {
			t.Fatal(err)
		}
		seq, err := publish(t.Context(), c, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		seqs[c] = seq
	}
	release := holdSharedPool(t, p, dsn)

	ctx, stop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	failures := make(chan error, readers+clusters)
	reads := make([]atomic.Int64, readers)
	for r := range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := r % clusters
			for ctx.Err() == nil {
				data, err := p.ReadBlobContext(ctx, leaseKey(c))
				if ctx.Err() != nil {
					return
				}
				if err != nil || len(data) == 0 {
					failures <- fmt.Errorf("reader %d: lease: %d bytes, %v", r, len(data), err)
					return
				}
				head, found, err := p.KubernetesInventoryHead(ctx, inventory(c))
				if ctx.Err() != nil {
					return
				}
				if err != nil || !found || head.Seq == 0 {
					failures <- fmt.Errorf("reader %d: inventory head %+v found=%v: %v", r, head, found, err)
					return
				}
				reads[r].Add(1)
			}
		}()
	}
	saved := make([]atomic.Int64, clusters)
	var exhausted atomic.Bool
	// Every capture is built here, before the goroutines start: more than
	// the savers get through before the readers reach their counts.
	issues := make([]map[string]string, captureCount)
	for round := range captureCount {
		issues[round] = steadyIssues
	}
	captures := historyCaptures(t, time.Now().UTC().Add(-4*time.Hour).Truncate(time.Microsecond), issues...)
	for c := range clusters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			scope := EvidenceScope{OrgID: "default", ClusterID: fmt.Sprintf("readers-%d", c), ClusterUID: "physical"}
			for round := 0; ctx.Err() == nil; round++ {
				if round == len(captures) {
					exhausted.Store(true)
					return
				}
				next, err := publish(ctx, c, seqs[c], round+1)
				if err != nil {
					if ctx.Err() == nil {
						failures <- fmt.Errorf("cluster %d round %d publication: %w", c, round, err)
					}
					return
				}
				seqs[c] = next
				renewal, err := historyLease("replica", time.Now().Add(time.Minute))
				if err != nil {
					failures <- err
					return
				}
				if won, err := p.CompareAndSwapBlobContext(ctx, leaseKey(c), leases[c], renewal); err != nil || !won {
					if ctx.Err() == nil {
						failures <- fmt.Errorf("cluster %d round %d lease: won %t, %v", c, round, won, err)
					}
					return
				}
				leases[c] = renewal
				renewed, err := leaseFencedSave(t.Context(), p, scope, leaseKey(c), "replica", &leases[c], captures[round])
				if err != nil {
					if ctx.Err() == nil {
						failures <- fmt.Errorf("cluster %d round %d save: %w", c, round, err)
					}
					return
				}
				if renewed == 0 {
					failures <- fmt.Errorf("cluster %d round %d: the save never asked to keep its lease", c, round)
					return
				}
				saved[c].Add(1)
			}
		}()
	}
	failed := func() bool {
		select {
		case err := <-failures:
			t.Fatal(err)
		default:
		}
		return false
	}
	// Both sides are still running when each reaches its count, so each
	// made that progress while the other was working.
	for phase := 1; phase <= rounds; phase++ {
		eventually(t, fmt.Sprintf("every cluster saving %d captures and every reader reading %d times beside them", phase, phase*readsEach), func() bool {
			if failed() {
				return false
			}
			for c := range clusters {
				if saved[c].Load() < int64(phase) {
					return false
				}
			}
			for r := range readers {
				if reads[r].Load() < int64(phase*readsEach) {
					return false
				}
			}
			return true
		})
	}
	if exhausted.Load() {
		t.Fatal("a cluster ran out of captures before the readers reached their counts")
	}
	stop()
	wg.Wait()
	failed()
	for c := range clusters {
		cp, err := p.EvidenceCheckpoint(t.Context(), EvidenceScope{OrgID: "default", ClusterID: fmt.Sprintf("readers-%d", c), ClusterUID: "physical"})
		if err != nil {
			t.Fatal(err)
		}
		if cp.ID == "" {
			t.Fatalf("cluster %d saved nothing", c)
		}
	}
	release()
}
