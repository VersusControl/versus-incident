package kubernetes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// inventoryStoreBackends runs a test against every store that keeps
// Kubernetes inventory. Postgres runs when TEST_POSTGRES_DSN is set; each run
// uses its own cluster ID, so the shared database needs no cleanup.
func inventoryStoreBackends(t *testing.T, run func(t *testing.T, provider storage.Provider, scope Scope)) {
	scope := func() Scope {
		return Scope{OrgID: "default", ClusterID: "cluster-" + uuid.NewString(), CredentialID: "credential"}
	}
	t.Run("memory", func(t *testing.T) { run(t, storage.NewMemory(), scope()) })
	t.Run("file", func(t *testing.T) {
		provider, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		run(t, provider, scope())
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("TEST_POSTGRES_DSN not set")
		}
		provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		run(t, provider, scope())
	})
}

// richGeneration has every part a stored generation can have, including the
// awkward ones: records without a UID, two records sharing one, a namespace
// view without records, nil and empty lists, and a key holding a NUL, which
// the store keeps encoded.
func richGeneration(now time.Time) inventoryGeneration {
	ready := kubeindex.KindStatus{State: "ready", ObservedAt: now, CompletedAt: now, Records: 3}
	pod := func(name, uid string) kubeindex.Record {
		return kubeindex.Record{Kind: "Pod", Namespace: "shop", Name: name, UID: uid, ResourceVersion: "1", Labels: map[string]string{"app": name},
			Containers: []kubeindex.ContainerState{{Name: "app", Ready: true, RestartCount: 1}}, CreatedAt: now.Add(-time.Hour)}
	}
	discovery := Discovery{ObservedAt: now, Resources: []ResourceDefinition{{ID: "example.io~v1~widgets", Kind: "Widget", Group: "example.io", Version: "v1", Resource: "widgets", Namespaced: true, Available: true}}}
	return inventoryGeneration{
		Discovery:     &discovery,
		EvidenceScope: storage.EvidenceScope{OrgID: "default", ClusterID: "cluster", ClusterUID: "physical"},
		EvidenceBatch: &storage.EvidenceBatch{ID: "batch-1", At: now},
		View: kubeindex.Snapshot{
			Records: []kubeindex.Record{pod("b", "uid-b"), pod("a", "uid-a"), pod("no-uid", ""), {Kind: "Namespace", Name: "shop", UID: "ns-shop"}, pod("twin-1", "same"), pod("twin-2", "same"), pod("odd", "nul\x00uid")},
			Kinds:   map[string]kubeindex.KindStatus{"Pod": ready, "Namespace": ready},
		},
		Usage:          Usage{ObservedAt: now, Availability: "available", Fresh: true, Pods: []ResourceUsage{{Kind: "Pod", Namespace: "shop", Name: "a", CPU: "5m", Memory: "10Mi"}}},
		Resources:      map[string][]ProjectedResource{"example.io~v1~widgets": {{ResourceID: "example.io~v1~widgets", Kind: "Widget", Namespace: "shop", Name: "w2", UID: "w2"}, {ResourceID: "example.io~v1~widgets", Kind: "Widget", Namespace: "shop", Name: "w1", UID: "w1"}}, "example.io~v1~empty": {}, "example.io~v1~nil": nil},
		ResourceStatus: map[string]kubeindex.KindStatus{"example.io~v1~widgets": ready, "example.io~v1~empty": {State: "ready", ObservedAt: now}},
		Namespaces: map[string]kubeindex.Snapshot{
			"team": {Records: []kubeindex.Record{{Kind: "Pod", Namespace: "team", Name: "t", UID: "uid-t"}}, Kinds: map[string]kubeindex.KindStatus{"Pod": ready}},
			"idle": {Records: []kubeindex.Record{}, Kinds: map[string]kubeindex.KindStatus{}},
			"bare": {},
		},
		Crashes:          []kubechanges.CrashEvent{{ID: "crash-1", Namespace: "shop", Pod: "a", PodUID: "uid-a"}},
		PodSampledAt:     now,
		DiscoveryPartial: []PartialFailure{{ResourceID: "example.io~v1~gadgets", Class: "forbidden"}},
		NamespaceProof:   map[string]time.Time{"team": now},
		Pending:          []string{"apps~v1~statefulsets"},
		FirstReadyAt:     now.Add(-time.Hour),
	}
}

// sameGeneration fails unless got and want serialize alike, which is what a
// generation read back from the old single-document store promised.
func sameGeneration(t *testing.T, what string, got, want inventoryGeneration) {
	t.Helper()
	left, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	right, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(left, right) {
		t.Fatalf("%s differs:\n got %s\nwant %s", what, left, right)
	}
}

// publishAs claims scope's lease as owner, unless owner already holds it, and
// publishes generation through service.
func publishAs(t *testing.T, service *Service, provider storage.Provider, owner string, generation *inventoryGeneration) {
	t.Helper()
	lease, owned, err := service.claimInventory(t.Context(), provider, owner)
	if err != nil || !owned {
		t.Fatalf("claim as %s: owned=%v err=%v", owner, owned, err)
	}
	if err := lease.publish(t.Context(), service, generation); err != nil {
		t.Fatal(err)
	}
}

// ownerCache gives service a worker cache that serves what it publishes, as
// the worker's own publish does.
func ownerCache(service *Service) *inventoryCache {
	cache := &inventoryCache{}
	service.changes.mu.Lock()
	service.changes.inventories[service.indexScope()] = cache
	service.changes.mu.Unlock()
	return cache
}

func TestStoredInventoryReadsBackEveryPublishedGeneration(t *testing.T) {
	inventoryStoreBackends(t, func(t *testing.T, provider storage.Provider, scope Scope) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		owner := NewService(nil, scope, 0)
		owner.SetChangeStorage(provider)
		ownerCache(owner)
		follower := NewService(nil, scope, 0)
		follower.SetChangeStorage(provider)
		followerCache := ownerCache(follower)

		first := richGeneration(now)
		publishAs(t, owner, provider, "owner", &first)
		read, head, err := readInventoryGeneration(provider, scope, "")
		if err != nil || head.Revision != first.Revision || head.Seq != 1 {
			t.Fatalf("full read: head=%+v err=%v", head, err)
		}
		sameGeneration(t, "full read of the first generation", read, first)
		refreshed, _, err := follower.refreshStoredInventory(t.Context(), followerCache, provider, scope, "")
		if err != nil {
			t.Fatal(err)
		}
		sameGeneration(t, "follower's first read", refreshed, first)
		if unchanged, _, err := follower.refreshStoredInventory(t.Context(), followerCache, provider, scope, first.Revision); err != nil || unchanged.Revision != "" {
			t.Fatalf("a follower holding the stored generation read it again: %q %v", unchanged.Revision, err)
		}

		// The next generation changes, adds and removes records, drops a
		// namespace view, a resource list and a status, and leaves most rows
		// as they were.
		second, err := cloneInventoryGeneration(first)
		if err != nil {
			t.Fatal(err)
		}
		second.View.Records[0].ResourceVersion = "2"
		second.View.Records = append(second.View.Records[:2], second.View.Records[3:]...)
		second.View.Records = append(second.View.Records, kubeindex.Record{Kind: "Pod", Namespace: "shop", Name: "c", UID: "uid-c"})
		delete(second.Namespaces, "team")
		delete(second.Resources, "example.io~v1~empty")
		delete(second.ResourceStatus, "example.io~v1~empty")
		second.Usage.ObservedAt = now.Add(time.Minute)
		second.Discovery = nil
		publishAs(t, owner, provider, "owner", &second)
		delta, _, err := follower.refreshStoredInventory(t.Context(), followerCache, provider, scope, first.Revision)
		if err != nil {
			t.Fatal(err)
		}
		sameGeneration(t, "follower's delta read", delta, second)
		read, _, err = readInventoryGeneration(provider, scope, "")
		if err != nil {
			t.Fatal(err)
		}
		sameGeneration(t, "full read of the second generation", read, second)
		if followerCache.stored == nil || followerCache.stored.seq != 2 {
			t.Fatalf("follower state after the delta: %+v", followerCache.stored)
		}
	})
}

// A publish writes only the rows whose bytes changed: relisting unchanged
// objects writes no object rows, and a failed list that keeps its records
// removes none.
func TestInventoryPublishWritesOnlyChangedRows(t *testing.T) {
	inventoryStoreBackends(t, func(t *testing.T, provider storage.Provider, scope Scope) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		counter := &publishCounter{Provider: provider, BlobCAS: provider.(storage.BlobCAS), store: provider.(storage.KubernetesInventoryStore)}
		owner := NewService(nil, scope, 0)
		owner.SetChangeStorage(counter)
		ownerCache(owner)
		generation := richGeneration(now)
		publishAs(t, owner, counter, "owner", &generation)
		if counter.objects == 0 {
			t.Fatal("the first publish wrote no rows")
		}

		relisted, err := cloneInventoryGeneration(generation)
		if err != nil {
			t.Fatal(err)
		}
		// A relist moves the list times, which live in the kind statuses in
		// the header, not in the objects.
		ready := relisted.View.Kinds["Pod"]
		ready.ObservedAt, ready.LastAttemptAt = now.Add(time.Minute), now.Add(time.Minute)
		relisted.View.Kinds["Pod"] = ready
		counter.reset()
		publishAs(t, owner, counter, "owner", &relisted)
		if counter.objects != 0 || counter.removed != 0 {
			t.Fatalf("relisting unchanged objects wrote %d object rows and %d removals", counter.objects, counter.removed)
		}

		failing, err := cloneInventoryGeneration(relisted)
		if err != nil {
			t.Fatal(err)
		}
		state := failing.View.Kinds["Pod"]
		state.Error, state.Partial, state.FailingSince = "timeout", true, now.Add(2*time.Minute)
		failing.View.Kinds["Pod"] = state
		counter.reset()
		publishAs(t, owner, counter, "owner", &failing)
		if counter.objects != 0 || counter.removed != 0 {
			t.Fatalf("a failed list that kept its records wrote %d object rows and %d removals", counter.objects, counter.removed)
		}

		changed, err := cloneInventoryGeneration(failing)
		if err != nil {
			t.Fatal(err)
		}
		changed.View.Records[1].ResourceVersion = "2"
		changed.View.Records = changed.View.Records[1:]
		counter.reset()
		publishAs(t, owner, counter, "owner", &changed)
		if counter.objects != 1 || counter.removed != 1 {
			t.Fatalf("one changed and one removed record wrote %d object rows and %d removals", counter.objects, counter.removed)
		}
	})
}

// publishCounter counts the rows each inventory publish sends.
type publishCounter struct {
	storage.Provider
	storage.BlobCAS
	store                           storage.KubernetesInventoryStore
	objects, sections, removed      int
	publishes                       int
	lastRows                        []storage.KubernetesInventoryRow
	lastHeader                      []byte
	lastRevision, lastLeaseKeyOwner string
}

func (counter *publishCounter) reset() {
	counter.objects, counter.sections, counter.removed, counter.publishes = 0, 0, 0, 0
}

func (counter *publishCounter) KubernetesInventoryHead(ctx context.Context, scope storage.KubernetesInventoryScope) (storage.KubernetesInventoryHead, bool, error) {
	return counter.store.KubernetesInventoryHead(ctx, scope)
}

func (counter *publishCounter) ReadKubernetesInventory(ctx context.Context, scope storage.KubernetesInventoryScope, since int64) (storage.KubernetesInventoryRead, bool, error) {
	return counter.store.ReadKubernetesInventory(ctx, scope, since)
}

func (counter *publishCounter) PublishKubernetesInventory(ctx context.Context, publish storage.KubernetesInventoryPublish) (int64, error) {
	counter.publishes++
	counter.lastRows = publish.Rows
	for _, row := range publish.Rows {
		switch {
		case row.Data == nil:
			counter.removed++
		case row.Part == inventoryPartSection:
			counter.sections++
		default:
			counter.objects++
		}
	}
	return counter.store.PublishKubernetesInventory(ctx, publish)
}

// A follower whose copy is older than the purge of removed rows reads the
// whole generation again, and ends up with the same generation.
func TestInventoryFollowerBehindThePurgeReadsEverything(t *testing.T) {
	inventoryStoreBackends(t, func(t *testing.T, provider storage.Provider, scope Scope) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		owner := NewService(nil, scope, 0)
		owner.SetChangeStorage(provider)
		ownerCache(owner)
		follower := NewService(nil, scope, 0)
		follower.SetChangeStorage(provider)
		followerCache := ownerCache(follower)
		first := richGeneration(now)
		publishAs(t, owner, provider, "owner", &first)
		if _, _, err := follower.refreshStoredInventory(t.Context(), followerCache, provider, scope, ""); err != nil {
			t.Fatal(err)
		}
		second, err := cloneInventoryGeneration(first)
		if err != nil {
			t.Fatal(err)
		}
		second.View.Records = second.View.Records[1:]
		publishAs(t, owner, provider, "owner", &second)
		// Two more publishes that purge at once remove the record's removal,
		// so the follower at the first publish cannot read it as a change.
		store := inventoryStoreOf(provider)
		for range 2 {
			current := storedInventory(t, provider, scope)
			if _, err := store.PublishKubernetesInventory(t.Context(), storage.KubernetesInventoryPublish{
				Scope: storedInventoryScope(scope), LeaseKey: inventoryLeaseKey(scope), Owner: "owner", BaseSeq: current.Head.Seq,
				Revision: second.Revision, Header: current.Head.Header,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if head := storedInventory(t, provider, scope).Head; head.PurgedSeq < 2 {
			t.Fatalf("the removal was not purged: %+v", head)
		}
		got, _, err := follower.refreshStoredInventory(t.Context(), followerCache, provider, scope, first.Revision)
		if err != nil {
			t.Fatal(err)
		}
		sameGeneration(t, "follower behind the purge", got, second)
	})
}

// Every page reader answers the same from a generation a follower read from
// the store as from the one its owner published.
func TestPageReadersAnswerTheSameFromAStoredGeneration(t *testing.T) {
	inventoryStoreBackends(t, func(t *testing.T, provider storage.Provider, scope Scope) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		owner := NewService(nil, scope, 0)
		owner.SetChangeStorage(provider)
		ownerState := ownerCache(owner)
		generation := richGeneration(now)
		publishAs(t, owner, provider, "owner", &generation)
		// The owner serves the copy of what it published, as its worker does.
		committed, err := cloneInventoryGeneration(generation)
		if err != nil {
			t.Fatal(err)
		}
		ownerState.generation = committed

		follower := NewService(nil, scope, 0)
		follower.SetChangeStorage(provider)
		followerState := ownerCache(follower)
		read, _, err := follower.refreshStoredInventory(t.Context(), followerState, provider, scope, "")
		if err != nil {
			t.Fatal(err)
		}
		followerState.generation = read

		answers := func(service *Service) string {
			var out bytes.Buffer
			for _, namespace := range []string{"", "shop", "team", "idle"} {
				view, status, err := service.CachedNamespaceSnapshot(t.Context(), namespace, "Pod", "Namespace")
				fmt.Fprintf(&out, "snapshot %q: %v %v %v\n", namespace, pageJSON(t, view), pageJSON(t, status), err)
			}
			namespaces, err := service.Namespaces(t.Context())
			fmt.Fprintf(&out, "namespaces: %v %v\n", pageJSON(t, namespaces), err)
			list, err := service.cachedList(t.Context(), ListOptions{ResourceID: indexedResourceIDs["Pod"]})
			fmt.Fprintf(&out, "pods: %v %v\n", pageJSON(t, list), err)
			stored, err := service.readInventory(t.Context())
			fmt.Fprintf(&out, "resources: %v usage: %v %v\n", pageJSON(t, stored.Resources), pageJSON(t, stored.Usage), err)
			fmt.Fprintf(&out, "observed: %s\n", service.recordedSnapshotObservedAt(t.Context()).Format(time.RFC3339Nano))
			// Ages are measured at the call, so they are not compared.
			return regexp.MustCompile(`"age_s":[0-9.e+-]+,?`).ReplaceAllString(out.String(), "")
		}
		if got, want := answers(follower), answers(owner); got != want {
			t.Fatalf("pages answer differently from the stored generation:\n got %s\nwant %s", got, want)
		}
	})
}

func pageJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Keys that are not valid UTF-8 or hold a NUL are stored encoded and read
// back as they were.
func TestInventoryRowKeysRoundTrip(t *testing.T) {
	for _, key := range []string{"plain", "x:looks-encoded", "bad\xff", "nul\x00inside", ""} {
		stored := storedKey(key)
		if !utfSafe(stored) {
			t.Fatalf("stored key %q for %q is not safe to store", stored, key)
		}
		back, err := storedName(stored)
		if err != nil || back != key {
			t.Fatalf("key %q came back as %q (%v)", key, back, err)
		}
	}
	keys := uniqueKeys([]kubeindex.Record{{UID: "same"}, {UID: "same"}, {UID: "same"}, {UID: "other"}}, recordKey)
	if fmt.Sprint(keys) != "[same same#2 same#3 other]" {
		t.Fatalf("repeated keys numbered %v", keys)
	}
}

func utfSafe(key string) bool {
	for _, r := range key {
		if r == 0 || r == '�' {
			return false
		}
	}
	return true
}

// Two healthy publishes and the follower's reads of them log nothing at the
// default level.
func TestInventoryPublishAndRefreshLogNothingWhenHealthy(t *testing.T) {
	provider := storage.NewMemory()
	scope := Scope{OrgID: "default", ClusterID: "quiet"}
	lines := captureLogLines(t, "info")
	owner := NewService(nil, scope, 0)
	owner.SetChangeStorage(provider)
	ownerCache(owner)
	follower := NewService(nil, scope, 0)
	follower.SetChangeStorage(provider)
	followerCache := ownerCache(follower)
	for i := range 2 {
		generation := richGeneration(time.Now().UTC())
		generation.View.Records[0].ResourceVersion = strconv.Itoa(i)
		publishAs(t, owner, provider, "owner", &generation)
		if _, _, err := follower.refreshStoredInventory(t.Context(), followerCache, provider, scope, ""); err != nil {
			t.Fatal(err)
		}
	}
	if shown := visible(lines.all()); len(shown) != 0 {
		t.Fatalf("healthy publishes logged at the default level: %q", shown)
	}
}

// A prepared history capture is never stored with the inventory: no row and
// no header holds the batch, only the header's marker naming it.
func TestNoStoredInventoryRowCarriesACapture(t *testing.T) {
	inventoryStoreBackends(t, func(t *testing.T, provider storage.Provider, scope Scope) {
		const payload = "capture-payload-only-in-memory"
		generation := richGeneration(time.Now().UTC())
		generation.Revision = "with-capture"
		generation.EvidenceBatch = &storage.EvidenceBatch{ID: "capture:marker", Records: []storage.EvidenceRecord{{ID: "change:1", Type: "change", Payload: json.RawMessage(`{"note":"` + payload + `"}`)}}}
		generation.CaptureID = generation.EvidenceBatch.ID
		encoded, err := encodeInventoryGeneration(&generation)
		if err != nil {
			t.Fatal(err)
		}
		lease, err := json.Marshal(inventoryLeaseRecord{Owner: "owner", Expires: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if err := provider.WriteBlob(inventoryLeaseKey(scope), lease); err != nil {
			t.Fatal(err)
		}
		rows, _, _, _, _ := inventoryDelta(encoded, nil)
		if _, err := inventoryStoreOf(provider).PublishKubernetesInventory(t.Context(), storage.KubernetesInventoryPublish{
			Scope: storedInventoryScope(scope), LeaseKey: inventoryLeaseKey(scope), Owner: "owner",
			Revision: generation.Revision, Header: encoded.header, Rows: rows, TombstoneAge: time.Hour,
		}); err != nil {
			t.Fatal(err)
		}
		stored := storedInventory(t, provider, scope)
		if bytes.Contains(stored.Head.Header, []byte(payload)) || !bytes.Contains(stored.Head.Header, []byte(`"CaptureID":"capture:marker"`)) {
			t.Fatalf("stored header = %s; want the capture's marker and none of its records", stored.Head.Header)
		}
		for _, row := range stored.Rows {
			if bytes.Contains(row.Data, []byte(payload)) || row.Part == inventoryPartSection && strings.Contains(row.Scope, "capture") {
				t.Fatalf("stored row %d/%s/%s carries the capture", row.Part, row.Scope, row.Key)
			}
		}
		read, _, err := readInventoryGeneration(provider, scope, "")
		if err != nil || read.EvidenceBatch != nil || read.CaptureID != "capture:marker" {
			t.Fatalf("read back: batch %+v marker %q err %v", read.EvidenceBatch, read.CaptureID, err)
		}
	})
}

// Every row the encoder writes decodes through the exported reader: record
// rows give back the records of the generation, other rows are skipped, and
// each row has its own ID.
func TestInventoryRecordRowDecodesEveryEncodedRow(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	generation := richGeneration(now)
	encoded, err := encodeInventoryGeneration(&generation)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]kubeindex.Record{}
	for i, key := range uniqueKeys(generation.View.Records, recordKey) {
		want[InventoryRowID(storage.KubernetesInventoryRow{Part: inventoryPartRecord, Key: key})] = generation.View.Records[i]
	}
	for namespace, snapshot := range generation.Namespaces {
		for i, key := range uniqueKeys(snapshot.Records, recordKey) {
			want[InventoryRowID(storage.KubernetesInventoryRow{Part: inventoryPartNamespaceRecord, Scope: storedKey(namespace), Key: key})] = snapshot.Records[i]
		}
	}
	got := map[string]kubeindex.Record{}
	ids := map[string]bool{}
	others := map[int16]int{}
	for id, data := range encoded.rows {
		row := storage.KubernetesInventoryRow{Part: id.part, Scope: id.scope, Key: id.key, Data: data}
		rowID := InventoryRowID(row)
		if ids[rowID] {
			t.Fatalf("two rows share ID %q", rowID)
		}
		ids[rowID] = true
		record, isRecord, err := InventoryRecordRow(row)
		if err != nil {
			t.Fatalf("row %d/%s/%s: %v", id.part, id.scope, id.key, err)
		}
		if !isRecord {
			if record.UID != "" || record.Kind != "" {
				t.Fatalf("row %d/%s returned a record while not a record row", id.part, id.scope)
			}
			others[id.part]++
			continue
		}
		got[rowID] = record
	}
	if others[inventoryPartResource] == 0 || others[inventoryPartSection] == 0 {
		t.Fatalf("expected resource and section rows to be skipped, skipped %v", others)
	}
	if len(got) != len(want) || len(got) < 8 {
		t.Fatalf("decoded %d records, want %d", len(got), len(want))
	}
	for rowID, record := range want {
		left, _ := json.Marshal(got[rowID])
		right, _ := json.Marshal(record)
		if !bytes.Equal(left, right) {
			t.Fatalf("row %q decoded as %s, want %s", rowID, left, right)
		}
	}
}

// A removal row of a record part is a record row with nothing to decode, and
// keeps the ID of the row it removes.
func TestInventoryRecordRowRemoval(t *testing.T) {
	for _, part := range []int16{inventoryPartRecord, inventoryPartNamespaceRecord} {
		row := storage.KubernetesInventoryRow{Part: part, Scope: "team", Key: "uid-t"}
		record, isRecord, err := InventoryRecordRow(row)
		if err != nil || !isRecord || record.UID != "" {
			t.Fatalf("part %d removal: record=%+v isRecord=%v err=%v", part, record, isRecord, err)
		}
		written := row
		written.Data = []byte(`{"kind":"Pod","uid":"uid-t"}`)
		if InventoryRowID(row) != InventoryRowID(written) {
			t.Fatalf("part %d removal ID %q differs from the written row's %q", part, InventoryRowID(row), InventoryRowID(written))
		}
	}
}

// Rows that are not records are skipped even when their data is not a record,
// and a record row whose data does not decode is an error.
func TestInventoryRecordRowRejectsCorruptRecords(t *testing.T) {
	for _, row := range []storage.KubernetesInventoryRow{
		{Part: inventoryPartSection, Scope: inventorySectionUsage, Data: []byte("not json")},
		{Part: inventoryPartResource, Scope: "example.io~v1~widgets", Key: "w1", Data: []byte(`{"kind":"Widget"}`)},
		{Part: 9, Scope: "future", Data: []byte("{}")},
	} {
		if _, isRecord, err := InventoryRecordRow(row); isRecord || err != nil {
			t.Fatalf("part %d: isRecord=%v err=%v", row.Part, isRecord, err)
		}
	}
	for _, part := range []int16{inventoryPartRecord, inventoryPartNamespaceRecord} {
		for _, data := range []string{"{not json", `"a string"`, `{"kind":7}`} {
			_, isRecord, err := InventoryRecordRow(storage.KubernetesInventoryRow{Part: part, Key: "k", Data: []byte(data)})
			if err == nil || !isRecord {
				t.Fatalf("part %d data %s: isRecord=%v err=%v", part, data, isRecord, err)
			}
		}
	}
}

// Rows that differ only in where the separator falls have different IDs.
func TestInventoryRowIDKeepsPartsApart(t *testing.T) {
	rows := []storage.KubernetesInventoryRow{
		{Part: 0, Scope: "", Key: "ab"},
		{Part: 0, Scope: "a", Key: "b"},
		{Part: 0, Scope: "ab", Key: ""},
		{Part: 1, Scope: "", Key: "ab"},
		{Part: 10, Scope: "", Key: "ab"},
	}
	seen := map[string]bool{}
	for _, row := range rows {
		id := InventoryRowID(row)
		if seen[id] {
			t.Fatalf("row %+v shares ID %q", row, id)
		}
		seen[id] = true
	}
}
