package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// pruneCluster writes one inventory generation and one break-log commit for
// org and cluster, their rows named for generation.
func pruneCluster(t *testing.T, provider storage.Provider, org, cluster, generation string) {
	t.Helper()
	leaseKey := "kubernetes/inventory-lease/" + org + "/" + cluster
	raw, err := json.Marshal(struct {
		Owner   string
		Expires time.Time
	}{"owner", time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.WriteBlob(leaseKey, raw); err != nil {
		t.Fatal(err)
	}
	inventory := provider.(storage.KubernetesInventoryStore)
	if _, err := inventory.PublishKubernetesInventory(context.Background(), storage.KubernetesInventoryPublish{
		Scope: storage.KubernetesInventoryScope{OrgID: org, ClusterID: cluster}, LeaseKey: leaseKey, Owner: "owner", Revision: "r1",
		Header: []byte(`{}`), Rows: []storage.KubernetesInventoryRow{row(0, "", "object-"+generation, `{"v":1}`)},
	}); err != nil {
		t.Fatalf("publish %s/%s: %v", org, cluster, err)
	}
	breakLogs := storage.KubernetesBreakLogStoreOf(provider)
	if _, err := breakLogs.CommitKubernetesBreakLogs(context.Background(), storage.KubernetesBreakLogCommit{
		Scope: storage.KubernetesBreakLogScope{OrgID: org, ClusterID: cluster}, LeaseKey: "kubernetes/capture-lease/" + org + "/" + cluster, Header: []byte(`{}`),
		Snapshots: []storage.KubernetesBreakLogSnapshot{breakLogSnapshot("snapshot-"+generation, time.Now(), "line")},
		Records:   []storage.KubernetesBreakLogRecord{{Kind: 5, Key: "pod-" + generation, Data: []byte(`{}`)}},
	}); err != nil {
		t.Fatalf("commit %s/%s: %v", org, cluster, err)
	}
}

// stored reports whether org's cluster still has an inventory and break logs.
func stored(t *testing.T, provider storage.Provider, org, cluster string) (bool, bool) {
	t.Helper()
	_, inventory, err := provider.(storage.KubernetesInventoryStore).ReadKubernetesInventory(context.Background(), storage.KubernetesInventoryScope{OrgID: org, ClusterID: cluster}, 0)
	if err != nil {
		t.Fatal(err)
	}
	read, breakLogs, err := storage.KubernetesBreakLogStoreOf(provider).ReadKubernetesBreakLogs(context.Background(), storage.KubernetesBreakLogScope{OrgID: org, ClusterID: cluster})
	if err != nil {
		t.Fatal(err)
	}
	if !breakLogs && (len(read.Snapshots) > 0 || len(read.Records) > 0) {
		t.Fatalf("%s/%s break-log rows outlived their head", org, cluster)
	}
	return inventory, breakLogs
}

// pruneAge lets a test make a cluster's stored state old without waiting.
// at is the time the store judges leases against once the state is aged:
// two hours on for memory and file, whose prune clock it moves, and now for
// Postgres, which judges on the database's clock. age(org, blobs) makes the
// org's row heads and the named blobs two hours old: memory and file by
// moving the prune clock on, Postgres by moving their times back.
type pruneAge struct {
	at  time.Time
	age func(org string, blobs []string)
}

func newPruneAge(t *testing.T, provider storage.Provider) pruneAge {
	t.Helper()
	db, ok := provider.(storage.SQLAccessor)
	if !ok {
		later := time.Now().Add(2 * time.Hour)
		var aged bool
		storage.SetKubernetesPruneHooks(t, provider, func() time.Time {
			if aged {
				return later
			}
			return time.Now()
		}, nil)
		return pruneAge{at: later, age: func(string, []string) { aged = true }}
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.DB().ExecContext(context.Background(), statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	return pruneAge{at: time.Now(), age: func(org string, blobs []string) {
		exec(`UPDATE kubernetes_inventory_heads SET published_at = published_at - interval '2 hours' WHERE org_id=$1`, org)
		exec(`UPDATE kubernetes_break_log_heads SET updated_at = updated_at - interval '2 hours' WHERE org_id=$1`, org)
		exec(`UPDATE vs_blobs SET updated_at = updated_at - interval '2 hours' WHERE name = ANY($1::text[])`, blobs)
	}}
}

// A prune removes the inventory and break logs of the org's clusters that are
// not kept and were not written for longer than the idle time, and nothing
// else: not a kept cluster, not one written within the idle time, not another
// org's.
func TestKubernetesClusterPruneRemovesOnlyUnkeptIdleClusters(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		pruner, ok := provider.(storage.KubernetesClusterPruner)
		if !ok {
			t.Fatalf("%T does not prune Kubernetes clusters", provider)
		}
		org, other := "org-"+uuid.NewString(), "org-"+uuid.NewString()
		clock := newPruneAge(t, provider)
		for _, scope := range [][2]string{{org, "kept"}, {org, "removed"}, {other, "removed"}} {
			pruneCluster(t, provider, scope[0], scope[1], "first")
		}
		ctx := context.Background()
		if removed, err := pruner.PruneKubernetesClusters(ctx, storage.KubernetesClusterPrune{OrgID: org, Keep: []string{"kept"}, Idle: time.Hour}); err != nil || removed != 0 {
			t.Fatalf("prune of clusters written within the idle time removed %d: %v", removed, err)
		}
		if inventory, breakLogs := stored(t, provider, org, "removed"); !inventory || !breakLogs {
			t.Fatalf("a cluster written within the idle time lost its state: inventory %t break logs %t", inventory, breakLogs)
		}
		clock.age(org, nil)
		clock.age(other, nil)
		removed, err := pruner.PruneKubernetesClusters(ctx, storage.KubernetesClusterPrune{OrgID: org, Keep: []string{"kept"}, Idle: time.Hour})
		if err != nil || removed != 2 {
			t.Fatalf("prune removed %d cluster states (%v), want the unkept cluster's inventory and break logs", removed, err)
		}
		if inventory, breakLogs := stored(t, provider, org, "removed"); inventory || breakLogs {
			t.Fatalf("the unkept idle cluster kept its state: inventory %t break logs %t", inventory, breakLogs)
		}
		if inventory, breakLogs := stored(t, provider, org, "kept"); !inventory || !breakLogs {
			t.Fatalf("the kept cluster lost its state: inventory %t break logs %t", inventory, breakLogs)
		}
		if inventory, breakLogs := stored(t, provider, other, "removed"); !inventory || !breakLogs {
			t.Fatalf("another org's cluster lost its state: inventory %t break logs %t", inventory, breakLogs)
		}
		// A pruned cluster that comes back starts again from nothing: no row
		// of its first life is left to read.
		pruneCluster(t, provider, org, "removed", "second")
		inventory, _, err := provider.(storage.KubernetesInventoryStore).ReadKubernetesInventory(ctx, storage.KubernetesInventoryScope{OrgID: org, ClusterID: "removed"}, 0)
		if err != nil || inventory.Head.Seq != 1 || len(inventory.Rows) != 1 || inventory.Rows[0].Key != "object-second" {
			t.Fatalf("a returning cluster's inventory: %+v %v, want only its new row", inventory, err)
		}
		breakLogs, _, err := storage.KubernetesBreakLogStoreOf(provider).ReadKubernetesBreakLogs(ctx, storage.KubernetesBreakLogScope{OrgID: org, ClusterID: "removed"})
		if err != nil || breakLogs.Seq != 1 || len(breakLogs.Snapshots) != 1 || breakLogs.Snapshots[0].ID != "snapshot-second" || len(breakLogs.Records) != 1 || breakLogs.Records[0].Key != "pod-second" {
			t.Fatalf("a returning cluster's break logs: %+v %v, want only its new rows", breakLogs, err)
		}
		if _, err := pruner.PruneKubernetesClusters(ctx, storage.KubernetesClusterPrune{OrgID: org, Keep: nil, Idle: 0}); !errors.Is(err, storage.ErrInvalidKubernetesClusterPrune) {
			t.Fatalf("prune without an idle time: %v", err)
		}
	})
}

// writeClusterBlobs writes, under namespace, the blobs a cluster keeps beside
// its rows: both leases, the first-publication time and a capture-state
// document naming the cluster. The capture lease expires at captureExpires;
// everything else holds no live lease. It returns the blob names.
func writeClusterBlobs(t *testing.T, provider storage.Provider, namespace, org, cluster string, captureExpires time.Time) []string {
	t.Helper()
	digest := storage.KubernetesClusterDigest(org, cluster)
	lease := func(expires time.Time) []byte {
		raw, err := json.Marshal(struct {
			Owner   string
			Expires time.Time
		}{"owner", expires})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	document, err := json.Marshal(map[string]any{
		"changes": []any{},
		storage.KubernetesCaptureStateClusterField: digest,
		"lease": map[string]any{"owner": "owner", "expires": time.Now().Add(-time.Hour), "mirrored": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	blobs := map[string][]byte{
		namespace + storage.KubernetesInventoryLeasePrefix + digest:                   lease(time.Now().Add(-time.Minute)),
		namespace + storage.KubernetesCaptureLeasePrefix + digest:                     lease(captureExpires),
		namespace + storage.KubernetesFirstPublicationPrefix + digest:                 []byte(`"2026-11-01T00:00:00Z"`),
		namespace + storage.KubernetesCaptureStatePrefix + uuid.NewString() + ".json": document,
	}
	names := []string{}
	for name, data := range blobs {
		if err := provider.WriteBlob(name, data); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		names = append(names, name)
	}
	return names
}

// blobsLeft returns which of names the store still holds.
func blobsLeft(t *testing.T, provider storage.Provider, names []string) []string {
	t.Helper()
	left := []string{}
	for _, name := range names {
		raw, err := storage.ReadBlobContext(context.Background(), provider, name)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("read %s: %v", name, err)
		}
		if len(raw) > 0 {
			left = append(left, name)
		}
	}
	return left
}

// A prune removes the leases, the first-publication time and the
// capture-state documents of an unkept idle cluster with its rows, matched by
// the digest of its org and cluster, and nothing else: not a kept cluster's,
// not another org's cluster of the same name, not the same blobs in another
// blob namespace, not a document that names another cluster. A cluster
// whose capture lease is still live keeps its blobs and its rows.
func TestKubernetesClusterPruneRemovesARemovedClustersBlobs(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		pruner := provider.(storage.KubernetesClusterPruner)
		org, other := "org-"+uuid.NewString(), "org-"+uuid.NewString()
		clock := newPruneAge(t, provider)
		expired, live := clock.at.Add(-time.Minute), clock.at.Add(time.Minute)
		for _, scope := range [][2]string{{org, "kept"}, {org, "removed"}, {org, "leased"}, {org, "pinned"}, {other, "removed"}} {
			pruneCluster(t, provider, scope[0], scope[1], "first")
		}
		removed := writeClusterBlobs(t, provider, "", org, "removed", expired)
		kept := writeClusterBlobs(t, provider, "", org, "kept", expired)
		kept = append(kept, writeClusterBlobs(t, provider, "", other, "removed", expired)...)
		kept = append(kept, writeClusterBlobs(t, provider, "org/"+org+"/", org, "removed", expired)...)
		leased := writeClusterBlobs(t, provider, "", org, "leased", live)
		// A capture lease set further ahead than any writer renews it is
		// held by no one, as the lease fences judge it, so it does not
		// keep a removed cluster.
		pinned := writeClusterBlobs(t, provider, "", org, "pinned", clock.at.AddDate(1, 0, 0))
		// A document that carries the removed cluster's digest only as text
		// inside a change names the kept cluster, and stays with it.
		decoy := storage.KubernetesCaptureStatePrefix + uuid.NewString() + ".json"
		raw, err := json.Marshal(map[string]any{
			"changes": []any{map[string]any{"note": `"` + storage.KubernetesCaptureStateClusterField + `":"` + storage.KubernetesClusterDigest(org, "removed") + `"`}},
			storage.KubernetesCaptureStateClusterField: storage.KubernetesClusterDigest(org, "kept"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := provider.WriteBlob(decoy, raw); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, decoy)
		ctx := context.Background()
		if _, err := pruner.PruneKubernetesClusters(ctx, storage.KubernetesClusterPrune{OrgID: org, Keep: []string{"kept"}, Idle: time.Hour}); err != nil {
			t.Fatal(err)
		}
		if left := blobsLeft(t, provider, removed); len(left) != len(removed) {
			t.Fatalf("blobs written within the idle time were removed: %d of %d left", len(left), len(removed))
		}
		every := append(append(append(append([]string{}, removed...), kept...), leased...), pinned...)
		clock.age(org, every)
		clock.age(other, nil)
		count, err := pruner.PruneKubernetesClusters(ctx, storage.KubernetesClusterPrune{OrgID: org, Keep: []string{"kept"}, Idle: time.Hour})
		if err != nil || count != 4 {
			t.Fatalf("prune removed %d cluster states (%v), want the inventory and break logs of the removed and the far-future leased cluster", count, err)
		}
		if left := blobsLeft(t, provider, pinned); len(left) != 0 {
			t.Fatalf("a far-future capture lease kept blobs %v", left)
		}
		if inventory, breakLogs := stored(t, provider, org, "pinned"); inventory || breakLogs {
			t.Fatalf("a far-future capture lease kept rows: inventory %t break logs %t", inventory, breakLogs)
		}
		if left := blobsLeft(t, provider, removed); len(left) != 0 {
			t.Fatalf("the removed idle cluster kept blobs %v", left)
		}
		if left := blobsLeft(t, provider, kept); len(left) != len(kept) {
			t.Fatalf("a kept cluster, another org or another namespace lost blobs: %d of %d left", len(left), len(kept))
		}
		if left := blobsLeft(t, provider, leased); len(left) != len(leased) {
			t.Fatalf("a cluster with a live capture lease lost blobs: %d of %d left", len(left), len(leased))
		}
		if inventory, breakLogs := stored(t, provider, org, "leased"); !inventory || !breakLogs {
			t.Fatalf("a cluster with a live capture lease lost its rows: inventory %t break logs %t", inventory, breakLogs)
		}
		for _, namespace := range []string{"org/../", "org", "/", "org//", `org\x/`} {
			if _, err := pruner.PruneKubernetesClusters(ctx, storage.KubernetesClusterPrune{OrgID: org, Idle: time.Hour, BlobNamespace: namespace}); !errors.Is(err, storage.ErrInvalidKubernetesClusterPrune) {
				t.Fatalf("prune in blob namespace %q: %v, want it refused", namespace, err)
			}
		}
	})
}

// On Postgres, as on memory and file, a row head that names no cluster is
// never pruned, even when the keep set is empty.
func TestKubernetesClusterPruneLeavesHeadsWithoutClusterOnPostgres(t *testing.T) {
	provider := newTestPostgres(t)
	db := provider.(storage.SQLAccessor).DB()
	org := "org-" + uuid.NewString()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `INSERT INTO kubernetes_break_log_heads (org_id, cluster_id, seq, updated_at, header) VALUES ($1, '', 1, now() - interval '2 days', '\x7b7d'::bytea)`, org); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM kubernetes_break_log_heads WHERE org_id=$1`, org)
	})
	if _, err := provider.(storage.KubernetesClusterPruner).PruneKubernetesClusters(ctx, storage.KubernetesClusterPrune{OrgID: org, Idle: time.Hour}); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM kubernetes_break_log_heads WHERE org_id=$1 AND cluster_id=''`, org).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 1 {
		t.Fatal("a break-log head without a cluster was pruned")
	}
}

// Every backend reads a capture-state document as naming a cluster only by
// one top-level cluster field written exactly as the capture writes it, so a
// prune removes the same documents on memory, file and Postgres: the exact
// one goes with its cluster, and a field in another case, spaced, escaped,
// nested, given twice or in a broken document keeps its document.
func TestKubernetesClusterPruneMatchesTheClusterFieldExactlyOnEveryBackend(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		pruner := provider.(storage.KubernetesClusterPruner)
		org := "org-" + uuid.NewString()
		clock := newPruneAge(t, provider)
		pruneCluster(t, provider, org, "removed", "first")
		digest := storage.KubernetesClusterDigest(org, "removed")
		other := storage.KubernetesClusterDigest(org, "other")
		document := func(body string) string {
			name := storage.KubernetesCaptureStatePrefix + uuid.NewString() + ".json"
			if err := provider.WriteBlob(name, []byte(body)); err != nil {
				t.Fatalf("write %s: %v", body, err)
			}
			return name
		}
		exact := document(`{"changes":[],"cluster_key":"` + digest + `"}`)
		kept := map[string]string{}
		for what, body := range map[string]string{
			"upper case":         `{"CLUSTER_KEY":"` + digest + `"}`,
			"mixed case":         `{"Cluster_Key":"` + digest + `"}`,
			"space after colon":  `{"cluster_key": "` + digest + `"}`,
			"space before colon": `{"cluster_key" :"` + digest + `"}`,
			"escaped name":       `{"cluster\u005fkey":"` + digest + `"}`,
			"nested":             `{"state":{"cluster_key":"` + digest + `"}}`,
			"given twice":        `{"cluster_key":"` + digest + `","cluster_key":"` + digest + `"}`,
			"last of two":        `{"cluster_key":"` + other + `","cluster_key":"` + digest + `"}`,
			"first of two":       `{"cluster_key":"` + digest + `","cluster_key":"` + other + `"}`,
			"broken":             `{"cluster_key":"` + digest + `"} trailing`,
			"not an object":      `["cluster_key","` + digest + `"]`,
		} {
			kept[what] = document(body)
		}
		every := []string{exact}
		for _, name := range kept {
			every = append(every, name)
		}
		clock.age(org, every)
		if _, err := pruner.PruneKubernetesClusters(context.Background(), storage.KubernetesClusterPrune{OrgID: org, Idle: time.Hour}); err != nil {
			t.Fatal(err)
		}
		if left := blobsLeft(t, provider, []string{exact}); len(left) != 0 {
			t.Fatal("the document naming the removed cluster exactly was kept")
		}
		for what, name := range kept {
			if left := blobsLeft(t, provider, []string{name}); len(left) != 1 {
				t.Errorf("the document with the cluster field %s was removed", what)
			}
		}
	})
}

// A cluster whose blobs are quiet but stay because one of its row heads was
// still recent keeps its heads in the same prune, even when that head turns
// idle between the blob pass and the head pass: a cluster never keeps blobs
// with no head to lead back to them. The next prune removes both.
func TestKubernetesClusterPruneKeepsHeadsOfBlobsKeptForARecentRow(t *testing.T) {
	type backend struct {
		provider storage.Provider
		ageBlobs func(names []string)
		ageHeads func(org string)
		clock    func() time.Time
	}
	run := func(t *testing.T, b backend) {
		provider := b.provider
		org := "org-" + uuid.NewString()
		pruneCluster(t, provider, org, "removed", "first")
		blobs := writeClusterBlobs(t, provider, "", org, "removed", time.Now().Add(-time.Minute))
		b.ageBlobs(blobs)
		crossed := 0
		storage.SetKubernetesPruneHooks(t, provider, b.clock, func() {
			crossed++
			if crossed == 1 {
				b.ageHeads(org)
			}
		})
		pruner := provider.(storage.KubernetesClusterPruner)
		prune := storage.KubernetesClusterPrune{OrgID: org, Idle: time.Hour}
		if _, err := pruner.PruneKubernetesClusters(context.Background(), prune); err != nil {
			t.Fatal(err)
		}
		if crossed != 1 {
			t.Fatalf("the step between the blob and head passes ran %d times", crossed)
		}
		left := blobsLeft(t, provider, blobs)
		inventory, breakLogs := stored(t, provider, org, "removed")
		if len(left) > 0 && !inventory && !breakLogs {
			t.Fatalf("the prune left blobs %v with no row head", left)
		}
		if len(left) != len(blobs) || !inventory || !breakLogs {
			t.Fatalf("a cluster with a recent row lost state: %d of %d blobs left, inventory %t, break logs %t", len(left), len(blobs), inventory, breakLogs)
		}
		if _, err := pruner.PruneKubernetesClusters(context.Background(), prune); err != nil {
			t.Fatal(err)
		}
		if left := blobsLeft(t, provider, blobs); len(left) != 0 {
			t.Fatalf("the next prune kept blobs %v", left)
		}
		if inventory, breakLogs := stored(t, provider, org, "removed"); inventory || breakLogs {
			t.Fatalf("the next prune kept rows: inventory %t break logs %t", inventory, breakLogs)
		}
	}
	t.Run("file", func(t *testing.T) {
		dir := t.TempDir()
		provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		// The rows are half an hour old on the prune's clock until the step
		// between its passes moves the clock two hours on.
		now := time.Now().Add(30 * time.Minute)
		run(t, backend{
			provider: provider,
			clock:    func() time.Time { return now },
			ageBlobs: func(names []string) {
				old := time.Now().Add(-3 * time.Hour)
				for _, name := range names {
					if err := os.Chtimes(filepath.Join(dir, name+".json"), old, old); err != nil {
						t.Fatal(err)
					}
				}
			},
			ageHeads: func(string) { now = time.Now().Add(2 * time.Hour) },
		})
	})
	t.Run("postgres", func(t *testing.T) {
		provider := newTestPostgres(t)
		db := provider.(storage.SQLAccessor).DB()
		exec := func(statement string, args ...any) {
			if _, err := db.ExecContext(context.Background(), statement, args...); err != nil {
				t.Fatal(err)
			}
		}
		run(t, backend{
			provider: provider,
			ageBlobs: func(names []string) {
				exec(`UPDATE vs_blobs SET updated_at = clock_timestamp() - interval '3 hours' WHERE name = ANY($1::text[])`, names)
			},
			ageHeads: func(org string) {
				exec(`UPDATE kubernetes_inventory_heads SET published_at = clock_timestamp() - interval '2 hours' WHERE org_id=$1`, org)
				exec(`UPDATE kubernetes_break_log_heads SET updated_at = clock_timestamp() - interval '2 hours' WHERE org_id=$1`, org)
			},
		})
	})
}

// On file, where a prune judges a cluster's blobs and then removes each under
// its own lock, a blob written again between the two stays, and so do the
// cluster's other blobs and its row heads in that prune: the cluster is in
// use again, and its heads are what lead a later prune back to its blobs.
func TestKubernetesClusterPruneKeepsAClusterWhoseBlobIsWrittenBeforeItsRemoval(t *testing.T) {
	dir := t.TempDir()
	provider, err := storage.NewFile(storage.FileOptions{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	org := "org-" + uuid.NewString()
	pruneCluster(t, provider, org, "removed", "first")
	blobs := writeClusterBlobs(t, provider, "", org, "removed", time.Now().Add(-time.Minute))
	// Everything is two hours old on the prune's clock.
	now := time.Now().Add(2 * time.Hour)
	storage.SetKubernetesPruneHooks(t, provider, func() time.Time { return now }, nil)
	var rewritten string
	storage.SetKubernetesPruneBlobStep(t, provider, func(name string) {
		if rewritten != "" {
			return
		}
		rewritten = name
		raw, err := storage.ReadBlobContext(context.Background(), provider, name)
		if err != nil {
			t.Fatal(err)
		}
		if err := provider.WriteBlob(name, raw); err != nil {
			t.Fatal(err)
		}
		// The write lands at the prune's now.
		if err := os.Chtimes(filepath.Join(dir, name+".json"), now, now); err != nil {
			t.Fatal(err)
		}
	})
	removed, err := provider.(storage.KubernetesClusterPruner).PruneKubernetesClusters(context.Background(), storage.KubernetesClusterPrune{OrgID: org, Idle: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if rewritten == "" {
		t.Fatal("the prune removed no blob, so nothing was written before a removal")
	}
	if left := blobsLeft(t, provider, []string{rewritten}); len(left) != 1 {
		t.Fatalf("the blob written after it was judged was removed")
	}
	left := blobsLeft(t, provider, blobs)
	inventory, breakLogs := stored(t, provider, org, "removed")
	if removed != 0 || !inventory || !breakLogs {
		t.Fatalf("a cluster whose blob was written again lost %d row sets (inventory %t, break logs %t) with %d of %d blobs left", removed, inventory, breakLogs, len(left), len(blobs))
	}
	if len(left) != len(blobs) {
		t.Fatalf("a cluster whose blob was written again lost blobs: %d of %d left", len(left), len(blobs))
	}
}
