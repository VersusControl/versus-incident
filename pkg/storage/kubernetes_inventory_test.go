package storage_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// inventoryBackends runs one contract test against every backend that keeps
// Kubernetes inventory. Postgres runs when TEST_POSTGRES_DSN is set; each test
// uses its own cluster ID, so the shared database needs no cleanup.
func inventoryBackends(t *testing.T, run func(t *testing.T, provider storage.Provider)) {
	t.Run("memory", func(t *testing.T) { run(t, storage.NewMemory()) })
	t.Run("file", func(t *testing.T) {
		provider, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		run(t, provider)
	})
	t.Run("postgres", func(t *testing.T) { run(t, newTestPostgres(t)) })
}

type inventoryFixture struct {
	t        *testing.T
	provider storage.Provider
	store    storage.KubernetesInventoryStore
	scope    storage.KubernetesInventoryScope
	leaseKey string
}

func newInventoryFixture(t *testing.T, provider storage.Provider) *inventoryFixture {
	t.Helper()
	store, ok := provider.(storage.KubernetesInventoryStore)
	if !ok {
		t.Fatalf("%T does not keep Kubernetes inventory", provider)
	}
	cluster := "cluster-" + uuid.NewString()
	fixture := &inventoryFixture{t: t, provider: provider, store: store, scope: storage.KubernetesInventoryScope{OrgID: "default", ClusterID: cluster}, leaseKey: "kubernetes/inventory-lease/" + cluster}
	fixture.lease("owner", time.Minute)
	return fixture
}

// lease writes the lease blob naming owner, expiring after ttl (negative for
// an expired lease).
func (fixture *inventoryFixture) lease(owner string, ttl time.Duration) {
	fixture.t.Helper()
	raw, err := json.Marshal(struct {
		Owner   string
		Expires time.Time
	}{owner, time.Now().Add(ttl)})
	if err != nil {
		fixture.t.Fatal(err)
	}
	if err := fixture.provider.WriteBlob(fixture.leaseKey, raw); err != nil {
		fixture.t.Fatal(err)
	}
}

func (fixture *inventoryFixture) publish(base int64, revision string, age time.Duration, rows ...storage.KubernetesInventoryRow) (int64, error) {
	return fixture.store.PublishKubernetesInventory(context.Background(), storage.KubernetesInventoryPublish{
		Scope: fixture.scope, LeaseKey: fixture.leaseKey, Owner: "owner", BaseSeq: base, Revision: revision,
		Header: []byte(`{"revision":"` + revision + `"}`), Rows: rows, TombstoneAge: age,
	})
}

func (fixture *inventoryFixture) mustPublish(base int64, revision string, age time.Duration, rows ...storage.KubernetesInventoryRow) int64 {
	fixture.t.Helper()
	seq, err := fixture.publish(base, revision, age, rows...)
	if err != nil {
		fixture.t.Fatalf("publish %s on %d: %v", revision, base, err)
	}
	if seq != base+1 {
		fixture.t.Fatalf("publish %s on %d returned seq %d", revision, base, seq)
	}
	return seq
}

func (fixture *inventoryFixture) read(since int64) storage.KubernetesInventoryRead {
	fixture.t.Helper()
	read, found, err := fixture.store.ReadKubernetesInventory(context.Background(), fixture.scope, since)
	if err != nil || !found {
		fixture.t.Fatalf("read since %d: found=%v err=%v", since, found, err)
	}
	return read
}

func row(part int16, scope, key, data string) storage.KubernetesInventoryRow {
	return storage.KubernetesInventoryRow{Part: part, Scope: scope, Key: key, Data: []byte(data)}
}

func removed(part int16, scope, key string) storage.KubernetesInventoryRow {
	return storage.KubernetesInventoryRow{Part: part, Scope: scope, Key: key}
}

// rowText renders rows as "part/scope/key@seq=data", "-" for a removed row.
func rowText(rows []storage.KubernetesInventoryRow) []string {
	out := []string{}
	for _, row := range rows {
		data := "-"
		if row.Data != nil {
			data = string(row.Data)
		}
		out = append(out, fmt.Sprintf("%d/%s/%s@%d=%s", row.Part, row.Scope, row.Key, row.Seq, data))
	}
	return out
}

func sameRows(t *testing.T, what string, got []storage.KubernetesInventoryRow, want ...string) {
	t.Helper()
	text := rowText(got)
	if fmt.Sprint(text) != fmt.Sprint(append([]string{}, want...)) {
		t.Fatalf("%s rows = %q, want %q", what, text, want)
	}
}

func TestKubernetesInventoryPublishesAndReadsWholeGenerations(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		fixture := newInventoryFixture(t, provider)
		ctx := context.Background()
		if _, found, err := fixture.store.KubernetesInventoryHead(ctx, fixture.scope); found || err != nil {
			t.Fatalf("head before any publish: found=%v err=%v", found, err)
		}
		if _, found, err := fixture.store.ReadKubernetesInventory(ctx, fixture.scope, 0); found || err != nil {
			t.Fatalf("read before any publish: found=%v err=%v", found, err)
		}
		fixture.mustPublish(0, "r1", time.Hour, row(0, "", "a", `{"v":1}`), row(0, "", "b", `{"v":1}`), row(3, "usage", "", ``), row(1, "ns", "c", `{"v":1}`))
		first := fixture.read(0)
		if !first.Full || first.Head.Seq != 1 || first.Head.Revision != "r1" || string(first.Head.Header) != `{"revision":"r1"}` || first.Head.PublishedAt.IsZero() {
			t.Fatalf("first read head = %+v full=%v", first.Head, first.Full)
		}
		sameRows(t, "first full read", first.Rows, `0//a@1={"v":1}`, `0//b@1={"v":1}`, `1/ns/c@1={"v":1}`, `3/usage/@1=`)
		if first.Rows[3].Data == nil {
			t.Fatal("an empty row was read back as removed")
		}

		fixture.mustPublish(1, "r2", time.Hour, row(0, "", "a", `{"v":2}`), removed(0, "", "b"))
		head, found, err := fixture.store.KubernetesInventoryHead(ctx, fixture.scope)
		if err != nil || !found || head.Seq != 2 || head.Revision != "r2" || head.Header != nil {
			t.Fatalf("head after second publish = %+v found=%v err=%v", head, found, err)
		}
		delta := fixture.read(1)
		if delta.Full || delta.Head.Seq != 2 || string(delta.Head.Header) != `{"revision":"r2"}` {
			t.Fatalf("delta head = %+v full=%v", delta.Head, delta.Full)
		}
		sameRows(t, "delta since 1", delta.Rows, `0//a@2={"v":2}`, `0//b@2=-`)
		sameRows(t, "delta at head", fixture.read(2).Rows)
		sameRows(t, "full read", fixture.read(0).Rows, `0//a@2={"v":2}`, `1/ns/c@1={"v":1}`, `3/usage/@1=`)
		// A reader claiming a seq the store never reached reads everything.
		if read := fixture.read(9); !read.Full || len(read.Rows) != 3 {
			t.Fatalf("read past the head = full %v with %d rows", read.Full, len(read.Rows))
		}
		// A row removed and then written again is present again.
		fixture.mustPublish(2, "r3", time.Hour, row(0, "", "b", `{"v":3}`))
		sameRows(t, "delta after a return", fixture.read(2).Rows, `0//b@3={"v":3}`)
	})
}

func TestKubernetesInventoryRefusesAPublishThatWouldMixGenerations(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		fixture := newInventoryFixture(t, provider)
		fixture.mustPublish(0, "r1", time.Hour, row(0, "", "a", `1`))
		before := fixture.read(0)

		if _, err := fixture.publish(0, "stale", time.Hour, row(0, "", "a", `stale`)); !errors.Is(err, storage.ErrKubernetesInventoryBaseMoved) {
			t.Fatalf("publish on an old base: %v", err)
		}
		if _, err := fixture.publish(5, "ahead", time.Hour, row(0, "", "a", `ahead`)); !errors.Is(err, storage.ErrKubernetesInventoryBaseMoved) {
			t.Fatalf("publish on a base the store never reached: %v", err)
		}
		fixture.lease("successor", time.Minute)
		if _, err := fixture.publish(1, "lost", time.Hour, row(0, "", "a", `lost`)); !errors.Is(err, storage.ErrKubernetesInventoryLeaseLost) {
			t.Fatalf("publish by a former owner: %v", err)
		}
		fixture.lease("owner", -time.Second)
		if _, err := fixture.publish(1, "expired", time.Hour, row(0, "", "a", `expired`)); !errors.Is(err, storage.ErrKubernetesInventoryLeaseLost) {
			t.Fatalf("publish under an expired lease: %v", err)
		}
		fixture.lease("owner", time.Minute)
		if _, err := fixture.publish(1, "repeated", time.Hour, row(0, "", "a", `1`), row(0, "", "a", `2`)); !errors.Is(err, storage.ErrInvalidKubernetesInventory) {
			t.Fatalf("publish naming a row twice: %v", err)
		}
		after := fixture.read(0)
		if after.Head.Seq != before.Head.Seq || after.Head.Revision != before.Head.Revision || fmt.Sprint(rowText(after.Rows)) != fmt.Sprint(rowText(before.Rows)) {
			t.Fatalf("a refused publish changed the store: before %+v %q, after %+v %q", before.Head, rowText(before.Rows), after.Head, rowText(after.Rows))
		}

		other := *fixture
		other.scope.ClusterID += "-other"
		if _, found, err := other.store.ReadKubernetesInventory(context.Background(), other.scope, 0); found || err != nil {
			t.Fatalf("another cluster sees this cluster's inventory: found=%v err=%v", found, err)
		}
		if _, err := other.publish(1, "other", time.Hour, row(0, "", "a", `x`)); !errors.Is(err, storage.ErrKubernetesInventoryBaseMoved) {
			t.Fatalf("first publish of another cluster on a non-zero base: %v", err)
		}
	})
}

func TestKubernetesInventoryPurgesRemovedRowsAndSendsOldReadersToAFullRead(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		fixture := newInventoryFixture(t, provider)
		// Removed rows outlive a long tombstone age, so a follower reads the
		// removal as a change.
		fixture.mustPublish(0, "r1", time.Hour, row(0, "", "keep", `1`), row(0, "", "gone", `1`))
		fixture.mustPublish(1, "r2", time.Hour, removed(0, "", "gone"))
		for seq := int64(2); seq < 5; seq++ {
			fixture.mustPublish(seq, "r"+strconv.FormatInt(seq+1, 10), time.Hour, row(0, "", "keep", strconv.FormatInt(seq, 10)))
		}
		if read := fixture.read(1); read.Full || read.Head.PurgedSeq != 0 {
			t.Fatalf("a follower one publish behind was sent to a full read: %+v", read.Head)
		} else {
			sameRows(t, "delta keeping the removal", read.Rows, `0//gone@2=-`, `0//keep@5=4`)
		}

		// With no tombstone age, each publish purges what was removed before
		// the previous one.
		purging := newInventoryFixture(t, provider)
		purging.mustPublish(0, "p1", 0, row(0, "", "keep", `1`), row(0, "", "gone", `1`))
		purging.mustPublish(1, "p2", 0, removed(0, "", "gone"))
		purging.mustPublish(2, "p3", 0, row(0, "", "keep", `3`))
		if read := purging.read(2); read.Full {
			t.Fatalf("a follower at the purge mark was sent to a full read: %+v", read.Head)
		}
		sameRows(t, "removal still kept", purging.read(1).Rows, `0//gone@2=-`, `0//keep@3=3`)
		purging.mustPublish(3, "p4", 0, row(0, "", "keep", `4`))
		stale := purging.read(1)
		if !stale.Full || stale.Head.PurgedSeq != 2 {
			t.Fatalf("a follower older than the purge read a delta: %+v full=%v", stale.Head, stale.Full)
		}
		sameRows(t, "full read after the purge", stale.Rows, `0//keep@4=4`)
		if current := purging.read(2); current.Full {
			t.Fatalf("a follower at the purged seq was sent to a full read: %+v", current.Head)
		} else {
			sameRows(t, "delta after the purge", current.Rows, `0//keep@4=4`)
		}
	})
}

// A reader running beside a publisher only ever sees whole generations: every
// row it reads was written by the publish its head names or an earlier one, and
// no row of a later publish. The publisher keeps going until the reader has
// seen the generation change several times, so the two always run side by side.
func TestKubernetesInventoryReadersNeverSeeAMixOfGenerations(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		fixture := newInventoryFixture(t, provider)
		const objects, publishes, changes = 40, 30, 5
		rows := func(generation int) []storage.KubernetesInventoryRow {
			out := make([]storage.KubernetesInventoryRow, 0, objects)
			for i := range objects {
				out = append(out, row(0, "", "object-"+strconv.Itoa(i), strconv.Itoa(generation)))
			}
			return out
		}
		fixture.mustPublish(0, "g1", time.Hour, rows(1)...)
		var wait sync.WaitGroup
		done := make(chan struct{})
		stop := sync.OnceFunc(func() {
			close(done)
			wait.Wait()
		})
		defer stop()
		failures := make(chan string, 1)
		var changesSeen atomic.Int64
		wait.Add(1)
		go func() {
			defer wait.Done()
			lastSeq := int64(0)
			for {
				select {
				case <-done:
					return
				default:
				}
				read, found, err := fixture.store.ReadKubernetesInventory(context.Background(), fixture.scope, 0)
				if err != nil || !found {
					failures <- fmt.Sprintf("read: found=%v err=%v", found, err)
					return
				}
				want := []byte(strconv.FormatInt(read.Head.Seq, 10))
				if len(read.Rows) != objects {
					failures <- fmt.Sprintf("seq %d read %d rows", read.Head.Seq, len(read.Rows))
					return
				}
				for _, got := range read.Rows {
					if !bytes.Equal(got.Data, want) || got.Seq != read.Head.Seq || string(read.Head.Header) != `{"revision":"g`+string(want)+`"}` {
						failures <- fmt.Sprintf("head seq %d revision %s holds row %s@%d=%s", read.Head.Seq, read.Head.Revision, got.Key, got.Seq, got.Data)
						return
					}
				}
				if lastSeq != 0 && read.Head.Seq != lastSeq {
					changesSeen.Add(1)
				}
				lastSeq = read.Head.Seq
			}
		}()
		generation := 1
		storage.Eventually(t, "the reader seeing the generation change", func() bool {
			// The lease is renewed as its owner would, so it outlives a slow run.
			fixture.lease("owner", time.Minute)
			for range publishes {
				generation++
				fixture.mustPublish(int64(generation-1), "g"+strconv.Itoa(generation), time.Hour, rows(generation)...)
			}
			return changesSeen.Load() >= changes || len(failures) > 0
		})
		stop()
		select {
		case failure := <-failures:
			t.Fatal(failure)
		default:
		}
	})
}

// The memory store hands out copies: a reader that changes what it read does
// not change the store.
func TestKubernetesInventoryReadsAreCopies(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		fixture := newInventoryFixture(t, provider)
		fixture.mustPublish(0, "r1", time.Hour, row(0, "", "a", `abc`))
		read := fixture.read(0)
		read.Rows[0].Data[0] = 'X'
		read.Head.Header[0] = 'X'
		again := fixture.read(0)
		if string(again.Rows[0].Data) != "abc" || string(again.Head.Header) != `{"revision":"r1"}` {
			t.Fatalf("changing a read changed the store: %q %q", again.Rows[0].Data, again.Head.Header)
		}
	})
}

// A lease expiring further ahead than an inventory lease can run was not
// written by a writer that keeps it: the publish fence refuses it, so a record
// set to a far-future expiry cannot stand as a holder.
func TestKubernetesInventoryRefusesALeaseExpiringTooFarAhead(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		fixture := newInventoryFixture(t, provider)
		fixture.lease("owner", storage.MaxKubernetesInventoryLeaseTerm+storage.KubernetesLeaseSkewLeeway+time.Hour)
		if _, err := fixture.publish(0, "far", 0, row(0, "", "a", `{}`)); !errors.Is(err, storage.ErrKubernetesInventoryLeaseLost) {
			t.Fatalf("publish under a lease expiring an hour past its term: %v, want lease lost", err)
		}
		fixture.lease("owner", storage.MaxKubernetesInventoryLeaseTerm)
		fixture.mustPublish(0, "term", 0, row(0, "", "a", `{}`))
	})
}
