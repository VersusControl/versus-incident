package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

type breakLogFixture struct {
	t        *testing.T
	provider storage.Provider
	store    storage.KubernetesBreakLogStore
	scope    storage.KubernetesBreakLogScope
	leaseKey string
}

func newBreakLogFixture(t *testing.T, provider storage.Provider) *breakLogFixture {
	t.Helper()
	store := storage.KubernetesBreakLogStoreOf(provider)
	if store == nil {
		t.Fatalf("%T does not keep Kubernetes break logs", provider)
	}
	cluster := "cluster-" + uuid.NewString()
	return &breakLogFixture{t: t, provider: provider, store: store, scope: storage.KubernetesBreakLogScope{OrgID: "default", ClusterID: cluster}, leaseKey: "kubernetes/capture-lease/" + cluster}
}

// lease writes the capture lease record; an empty owner is a released lease.
func (fixture *breakLogFixture) lease(owner string, ttl time.Duration, epoch time.Time) {
	fixture.t.Helper()
	raw, err := json.Marshal(struct {
		Owner   string
		Expires time.Time
		Epoch   time.Time
	}{owner, time.Now().Add(ttl), epoch})
	if err != nil {
		fixture.t.Fatal(err)
	}
	if err := fixture.provider.WriteBlob(fixture.leaseKey, raw); err != nil {
		fixture.t.Fatal(err)
	}
}

func (fixture *breakLogFixture) commit(commit storage.KubernetesBreakLogCommit) (int64, error) {
	commit.Scope, commit.LeaseKey = fixture.scope, fixture.leaseKey
	if commit.Header == nil {
		commit.Header = []byte(`{}`)
	}
	return fixture.store.CommitKubernetesBreakLogs(context.Background(), commit)
}

func (fixture *breakLogFixture) read() storage.KubernetesBreakLogRead {
	fixture.t.Helper()
	read, found, err := fixture.store.ReadKubernetesBreakLogs(context.Background(), fixture.scope)
	if err != nil || !found {
		fixture.t.Fatalf("read: found=%t err=%v", found, err)
	}
	return read
}

func breakLogSnapshot(id string, at time.Time, text string) storage.KubernetesBreakLogSnapshot {
	return storage.KubernetesBreakLogSnapshot{ID: id, Namespace: "shop", RootUID: "root-" + id, CapturedAt: at.UTC().Truncate(time.Microsecond), Data: fmt.Appendf(nil, `{"id":%q,"text":%q}`, id, text)}
}

// Every backend keeps rows, fences commits with the capture lease and its
// epoch, refuses a stale base, and leaves the state whole when it refuses.
func TestKubernetesBreakLogStoreContract(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		fixture := newBreakLogFixture(t, provider)
		ctx := context.Background()
		if seq, found, err := fixture.store.KubernetesBreakLogHead(ctx, fixture.scope); err != nil || found || seq != 0 {
			t.Fatalf("head before any commit: %d %t %v", seq, found, err)
		}
		now := time.Now().UTC()
		epoch := now.Add(-time.Minute).Truncate(time.Microsecond)

		// No lease: an owner is refused, an ownerless commit is admitted.
		if _, err := fixture.commit(storage.KubernetesBreakLogCommit{Owner: "owner", Snapshots: []storage.KubernetesBreakLogSnapshot{breakLogSnapshot("a", now, "one")}}); !errors.Is(err, storage.ErrKubernetesBreakLogLeaseLost) {
			t.Fatalf("owner without a lease: %v", err)
		}
		seq, err := fixture.commit(storage.KubernetesBreakLogCommit{Header: []byte(`{"pod_history_at":"x"}`),
			Snapshots: []storage.KubernetesBreakLogSnapshot{breakLogSnapshot("a", now, "one"), breakLogSnapshot("b", now, "two")},
			Records:   []storage.KubernetesBreakLogRecord{{Kind: 3, Key: "job", ExpiresAt: now.Add(time.Hour), Data: []byte(`"t"`)}, {Kind: 5, Key: "pod", Data: []byte(`{"uid":"pod"}`)}, {Kind: 1, Key: "raw", ExpiresAt: now.Add(time.Hour), Data: []byte{0xff, 0x00, 'x'}}}})
		if err != nil || seq != 1 {
			t.Fatalf("ownerless first commit: %d %v", seq, err)
		}

		// A live lease: only its owner, with its epoch, may commit.
		fixture.lease("owner", time.Minute, epoch)
		for name, commit := range map[string]storage.KubernetesBreakLogCommit{
			"ownerless": {}, "other owner": {Owner: "other"}, "other epoch": {Owner: "owner", Epoch: epoch.Add(time.Second)},
		} {
			commit.BaseSeq = 1
			if _, err := fixture.commit(commit); !errors.Is(err, storage.ErrKubernetesBreakLogLeaseLost) {
				t.Fatalf("%s admitted under a held lease: %v", name, err)
			}
		}
		if _, err := fixture.commit(storage.KubernetesBreakLogCommit{Owner: "owner", Epoch: epoch, BaseSeq: 0}); !errors.Is(err, storage.ErrKubernetesBreakLogBaseMoved) {
			t.Fatalf("stale base admitted: %v", err)
		}
		before := fixture.read()
		seq, err = fixture.commit(storage.KubernetesBreakLogCommit{Owner: "owner", Epoch: epoch, BaseSeq: 1, Header: []byte(`{"pod_history_at":"y"}`),
			Snapshots:        []storage.KubernetesBreakLogSnapshot{breakLogSnapshot("b", now, "two, longer")},
			RemovedSnapshots: []string{"a"},
			Records:          []storage.KubernetesBreakLogRecord{{Kind: 4, Key: "manifest", ExpiresAt: now.Add(time.Hour), Data: []byte(`{"id":"manifest"}`)}},
			RemovedRecords:   []storage.KubernetesBreakLogRecordKey{{Kind: 3, Key: "job"}}})
		if err != nil || seq != 2 {
			t.Fatalf("owner commit: %d %v", seq, err)
		}
		if before.Seq != 1 || len(before.Snapshots) != 2 || len(before.Records) != 3 {
			t.Fatalf("a refused commit changed the state: %+v", before)
		}
		after := fixture.read()
		if after.Seq != 2 || string(after.Header) != `{"pod_history_at":"y"}` || len(after.Snapshots) != 1 || after.Snapshots[0].ID != "b" || string(after.Snapshots[0].Data) != `{"id":"b","text":"two, longer"}` || !after.Snapshots[0].CapturedAt.Equal(breakLogSnapshot("b", now, "").CapturedAt) || after.Snapshots[0].RootUID != "root-b" {
			t.Fatalf("read after owner commit: %+v", after)
		}
		kinds := []string{}
		for _, record := range after.Records {
			kinds = append(kinds, fmt.Sprintf("%d/%s", record.Kind, record.Key))
		}
		if !reflect.DeepEqual(kinds, []string{"1/raw", "4/manifest", "5/pod"}) || string(after.Records[0].Data) != string([]byte{0xff, 0x00, 'x'}) || !after.Records[2].ExpiresAt.IsZero() {
			t.Fatalf("records after owner commit: %v %+v", kinds, after.Records)
		}
		if head, found, err := fixture.store.KubernetesBreakLogHead(ctx, fixture.scope); err != nil || !found || head != 2 {
			t.Fatalf("head after two commits: %d %t %v", head, found, err)
		}

		// The safety net removes only what expired; a row with no expiry stays.
		seq, err = fixture.commit(storage.KubernetesBreakLogCommit{Owner: "owner", Epoch: epoch, BaseSeq: 2,
			Snapshots:       []storage.KubernetesBreakLogSnapshot{breakLogSnapshot("old", now.Add(-30*time.Hour), "old")},
			Records:         []storage.KubernetesBreakLogRecord{{Kind: 3, Key: "expired", ExpiresAt: now.Add(-2 * time.Hour), Data: []byte(`"t"`)}},
			SnapshotsBefore: now.Add(-25 * time.Hour), RecordsExpiredBefore: now.Add(-time.Hour)})
		if err != nil || seq != 3 {
			t.Fatalf("retention commit: %d %v", seq, err)
		}
		kept := fixture.read()
		if len(kept.Snapshots) != 1 || kept.Snapshots[0].ID != "b" || len(kept.Records) != 3 {
			t.Fatalf("retention removed the wrong rows: %+v", kept)
		}

		// An expired or released lease admits only an ownerless commit.
		fixture.lease("owner", -time.Second, epoch)
		if _, err := fixture.commit(storage.KubernetesBreakLogCommit{Owner: "owner", Epoch: epoch, BaseSeq: 3}); !errors.Is(err, storage.ErrKubernetesBreakLogLeaseLost) {
			t.Fatalf("expired owner admitted: %v", err)
		}
		fixture.lease("", time.Hour, time.Time{})
		if seq, err := fixture.commit(storage.KubernetesBreakLogCommit{BaseSeq: 3}); err != nil || seq != 4 {
			t.Fatalf("ownerless commit under a released lease: %d %v", seq, err)
		}
		if _, err := fixture.commit(storage.KubernetesBreakLogCommit{BaseSeq: 4, Records: []storage.KubernetesBreakLogRecord{{Kind: 1, Key: "x", Data: []byte(`1`)}}, RemovedRecords: []storage.KubernetesBreakLogRecordKey{{Kind: 1, Key: "x"}}}); !errors.Is(err, storage.ErrInvalidKubernetesBreakLogs) {
			t.Fatalf("a row both written and removed was accepted: %v", err)
		}

		// Another cluster and another org see nothing.
		for _, other := range []storage.KubernetesBreakLogScope{{OrgID: "default", ClusterID: fixture.scope.ClusterID + "-other"}, {OrgID: "acme", ClusterID: fixture.scope.ClusterID}} {
			if _, found, err := fixture.store.ReadKubernetesBreakLogs(ctx, other); err != nil || found {
				t.Fatalf("scope %+v sees another cluster's rows: %t %v", other, found, err)
			}
		}
	})
}

// A reader running alongside commits only ever sees a whole commit: every row
// of a read carries the generation its header names.
func TestKubernetesBreakLogReadsSeeWholeCommits(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		fixture := newBreakLogFixture(t, provider)
		fixture.lease("owner", time.Minute, time.Time{})
		const rows, commits = 20, 30
		now := time.Now().UTC()
		generation := func(n int) storage.KubernetesBreakLogCommit {
			commit := storage.KubernetesBreakLogCommit{Owner: "owner", BaseSeq: int64(n), Header: fmt.Appendf(nil, `{"generation":%d}`, n)}
			for i := range rows {
				commit.Records = append(commit.Records, storage.KubernetesBreakLogRecord{Kind: 1, Key: fmt.Sprintf("r%02d", i), Data: fmt.Appendf(nil, `{"generation":%d}`, n)})
			}
			commit.Snapshots = []storage.KubernetesBreakLogSnapshot{breakLogSnapshot("s", now, fmt.Sprint(n))}
			return commit
		}
		done := make(chan struct{})
		var failure error
		var reads int
		var wait sync.WaitGroup
		wait.Add(1)
		go func() {
			defer wait.Done()
			for {
				read, found, err := fixture.store.ReadKubernetesBreakLogs(context.Background(), fixture.scope)
				if err != nil {
					failure = err
					return
				}
				if found {
					reads++
					var header struct{ Generation int }
					_ = json.Unmarshal(read.Header, &header)
					if len(read.Records) != rows || int64(header.Generation) != read.Seq-1 {
						failure = fmt.Errorf("read of seq %d has %d rows and header %s", read.Seq, len(read.Records), read.Header)
						return
					}
					for _, record := range read.Records {
						if string(record.Data) != string(read.Header) {
							failure = fmt.Errorf("read of seq %d mixes row %s with header %s", read.Seq, record.Data, read.Header)
							return
						}
					}
				}
				select {
				case <-done:
					return
				default:
				}
			}
		}()
		for n := range commits {
			if _, err := fixture.commit(generation(n)); err != nil {
				t.Fatalf("commit %d: %v", n, err)
			}
		}
		close(done)
		wait.Wait()
		if failure != nil {
			t.Fatal(failure)
		}
		if final := fixture.read(); final.Seq != commits || reads == 0 {
			t.Fatalf("head %d after %d commits, %d reads", final.Seq, commits, reads)
		}
	})
}

// A Postgres commit that fails after some of its statements ran leaves the
// previous state whole: the removal it made first is rolled back too.
func TestPostgresKubernetesBreakLogCommitAbortedMidwayChangesNothing(t *testing.T) {
	fixture := newBreakLogFixture(t, newTestPostgres(t))
	fixture.lease("owner", time.Minute, time.Time{})
	now := time.Now().UTC()
	if _, err := fixture.commit(storage.KubernetesBreakLogCommit{Owner: "owner", Header: []byte(`{"n":1}`), Snapshots: []storage.KubernetesBreakLogSnapshot{breakLogSnapshot("a", now, "kept")},
		Records: []storage.KubernetesBreakLogRecord{{Kind: 3, Key: "job", Data: []byte(`"t"`)}}}); err != nil {
		t.Fatal(err)
	}
	before := fixture.read()
	// The removal runs first; the snapshot insert then fails on a NUL in a
	// text column, so the transaction aborts after a statement that changed
	// rows.
	bad := breakLogSnapshot("b", now, "bad")
	bad.Namespace = "shop\x00"
	if _, err := fixture.commit(storage.KubernetesBreakLogCommit{Owner: "owner", BaseSeq: 1, Header: []byte(`{"n":2}`), RemovedSnapshots: []string{"a"},
		RemovedRecords: []storage.KubernetesBreakLogRecordKey{{Kind: 3, Key: "job"}}, Snapshots: []storage.KubernetesBreakLogSnapshot{bad}}); err == nil {
		t.Fatal("a commit with an unstorable namespace succeeded")
	}
	if after := fixture.read(); !reflect.DeepEqual(before, after) {
		t.Fatalf("an aborted commit changed the state:\nbefore %+v\nafter  %+v", before, after)
	}
}

// Behind an observed provider, the break-log store's errors go through the
// provider's classify, like its other calls.
func TestKubernetesBreakLogStoreOfObservedClassifies(t *testing.T) {
	classified := errors.New("classified")
	observed := storage.Observe(storage.NewMemory(), func(err error) error {
		if err == nil {
			return nil
		}
		return fmt.Errorf("%w: %w", classified, err)
	})
	fixture := newBreakLogFixture(t, observed)
	_, err := fixture.commit(storage.KubernetesBreakLogCommit{Owner: "owner"})
	if !errors.Is(err, classified) || !errors.Is(err, storage.ErrKubernetesBreakLogLeaseLost) {
		t.Fatalf("observed break-log error not classified: %v", err)
	}
	if storage.KubernetesBreakLogStoreOf(nil) != nil {
		t.Fatal("a nil provider has a break-log store")
	}
}

// A capture lease expiring further ahead than a capture lease can run is held
// by no one: its owner's commit is refused and an ownerless one admitted, the
// same answer a claim gets, so the lease can be taken over.
func TestKubernetesBreakLogsDoNotHonorALeaseExpiringTooFarAhead(t *testing.T) {
	inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
		fixture := newBreakLogFixture(t, provider)
		fixture.lease("owner", storage.MaxKubernetesCaptureLeaseTerm+storage.KubernetesLeaseSkewLeeway+time.Hour, time.Time{})
		if _, err := fixture.commit(storage.KubernetesBreakLogCommit{Owner: "owner"}); !errors.Is(err, storage.ErrKubernetesBreakLogLeaseLost) {
			t.Fatalf("owner commit under a lease expiring an hour past its term: %v, want lease lost", err)
		}
		if seq, err := fixture.commit(storage.KubernetesBreakLogCommit{}); err != nil || seq != 1 {
			t.Fatalf("ownerless commit under a lease no one holds: %d %v", seq, err)
		}
		fixture.lease("owner", storage.MaxKubernetesCaptureLeaseTerm, time.Time{})
		if seq, err := fixture.commit(storage.KubernetesBreakLogCommit{Owner: "owner", BaseSeq: 1}); err != nil || seq != 2 {
			t.Fatalf("owner commit under a lease within its term: %d %v", seq, err)
		}
	})
}
