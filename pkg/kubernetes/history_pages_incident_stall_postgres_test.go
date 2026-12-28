package kubernetes

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/tests/fakekube"
	"github.com/jackc/pgx/v5"
)

// A Postgres-backed cluster keeps its Timeline and Changes pages answering
// while incident intake is stalled: one session holds the incident table so
// inserts wait, and the waiting inserts and other work hold every connection
// of the shared pool, while the cluster's saves wait so that each page asks for the
// refusal note. Each page answers, with history or with the history store
// timeout, before its bound on that note read could run out, and while the
// stall still lasts.
func TestPostgresHistoryPagesAnswerWhileIncidentInsertsHoldTheSharedPool(t *testing.T) {
	dsn := worstHistoryDatabase(t)
	store := worstHistoryStore(t, dsn)
	fixture, err := fakekube.NewServer(fakekube.Config{Scenario: "crash-evidence"})
	if err != nil {
		t.Fatal(err)
	}
	worstMutate(t, fixture, `{"operation":"upsert","resource":"namespaces","name":"kube-system","object":{"kind":"Namespace","metadata":{"uid":"stall-physical"}}}`)
	upstream := httptest.NewServer(fixture)
	t.Cleanup(upstream.Close)
	service := saveDelayReplica(t, upstream.URL, store, "incident-stall", fixturePace)
	scope := storage.EvidenceScope{OrgID: "default", ClusterID: "incident-stall", ClusterUID: "stall-physical"}
	evidence := store.(storage.EvidenceStore)
	eventuallyWithin(t, 90*time.Second, "a first capture saved to Postgres", func() bool {
		checkpoint, err := evidence.EvidenceCheckpoint(t.Context(), scope)
		return err == nil && checkpoint.ID != ""
	})

	// The stall: inserts wait on the incident table holding every shared
	// connection they may, and the rest of the shared pool is held too.
	locker, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = locker.Close(context.Background()) })
	lock, err := locker.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = lock.Exec(t.Context(), `LOCK TABLE vs_incidents IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	pool := store.(storage.SQLAccessor).DB()
	sharedConnections := pool.Stats().MaxOpenConnections
	writes := storage.IncidentWriteConnections(sharedConnections)
	released := make(chan struct{})
	var pinned []*sql.Conn
	var once sync.Once
	release := func() {
		once.Do(func() {
			close(released)
			for _, conn := range pinned {
				_ = conn.Close()
			}
			_ = lock.Rollback(context.Background())
		})
	}
	t.Cleanup(release)
	inserts := 2 * sharedConnections
	inserted := make(chan error, inserts)
	for i := range inserts {
		go func() {
			inserted <- saveOnceReleased(store, released, &storage.IncidentRecord{ID: fmt.Sprintf("stall-%02d", i), CreatedAt: time.Now().UTC(), Title: "stalled intake"})
		}()
	}
	watcher, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = watcher.Close(context.Background()) })
	eventually(t, "every shared connection waiting on the incident table", func() bool {
		var waiting int
		if err := watcher.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query ILIKE '%vs_incidents%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting >= writes
	})
	// The rest of the shared pool is free while incident writes are
	// bounded; if they are not, there is no connection left to pin, and the
	// test fails at the hang guard instead of waiting for the package
	// timeout.
	for range sharedConnections - writes {
		ctx, cancel := context.WithTimeout(t.Context(), scaledTimeout(hangGuard))
		conn, err := pool.Conn(ctx)
		cancel()
		if err != nil {
			t.Fatalf("pinning a shared connection beside %d stalled incident writes: %v (incident writes hold more of the shared pool than their share)", writes, err)
		}
		pinned = append(pinned, conn)
	}

	// And the cluster's saves are held behind its checkpoint row, as on a
	// slow disk: the published capture is newer than the saved one, so each
	// page asks whether the store refused it.
	saveLocker, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = saveLocker.Close(context.Background()) })
	saveLock, err := saveLocker.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = saveLock.Rollback(context.Background()) })
	if _, err = saveLock.Exec(t.Context(), `SELECT 1 FROM kubernetes_evidence_scopes WHERE cluster_id=$1 FOR UPDATE`, scope.ClusterID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a save waiting on the cluster's checkpoint row", func() bool {
		var waiting int
		if err := watcher.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query ILIKE '%kubernetes_evidence_scopes%FOR UPDATE%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting > 0
	})

	saved, err := evidence.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "a capture published after the saved one, waiting to be saved", func() bool {
		service.changes.mu.Lock()
		cache := service.changes.inventories[service.indexScope()]
		service.changes.mu.Unlock()
		if cache == nil {
			return false
		}
		cache.mu.RLock()
		defer cache.mu.RUnlock()
		batch := cache.generation.EvidenceBatch
		return batch != nil && batch.ID != saved.ID && batch.At.After(saved.At)
	})

	// The cluster has been read well past the saved capture: the pages now
	// report history as delayed, which asks the store for a refusal note.
	eventually(t, "history reported delayed while saves wait", func() bool {
		status := service.historyCapture(saved)
		return status.HistorySave != nil
	})

	type answer struct {
		page    string
		err     error
		took    time.Duration
		capture *CaptureStatus
	}
	for round := range 3 {
		for _, page := range []string{"timeline", "changes"} {
			answered := make(chan answer, 1)
			began := time.Now()
			go func() {
				var err error
				var capture *CaptureStatus
				if page == "timeline" {
					var got TimelinePage
					got, err = service.Timeline(t.Context(), TimelineQuery{})
					capture = got.Capture
				} else {
					var got ChangePage
					got, err = service.Changes(t.Context(), ChangeQuery{})
					capture = got.Capture
				}
				answered <- answer{page: page, err: err, took: time.Since(began), capture: capture}
			}()
			// The bound is the product's own: the longest a page waits for
			// the refusal note. A page that answers within it never waited
			// on the stalled shared pool for the note.
			bound := time.NewTimer(historySaveNoteReadTimeout)
			select {
			case got := <-answered:
				bound.Stop()
				if got.err != nil {
					if code := DiagnoseError(got.err).Code; code != "history_store_timeout" {
						t.Fatalf("round %d: the %s page answered %v (%s), want history or the history store timeout", round, page, got.err, code)
					}
				}
				if got.err == nil && (got.capture == nil || got.capture.HistorySave == nil) {
					t.Fatalf("round %d: the %s page did not report the delayed history save, so it never asked for the refusal note", round, page)
				}
				t.Logf("round %d: %s answered in %s (error %v)", round, page, got.took, got.err)
			case <-bound.C:
				t.Fatalf("round %d: the %s page waited as long as a refusal note read that the stalled shared pool never answers", round, page)
			}
		}
	}
	// An insert that ran out of time is tried again, so there may be a moment
	// with fewer of them.
	eventually(t, "the inserts still waiting after the pages answered", func() bool {
		var waiting int
		if err := watcher.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query ILIKE '%vs_incidents%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting >= writes
	})
	release()
	for range inserts {
		if err := waitFor(t, inserted, "an incident insert after the stall"); err != nil {
			t.Errorf("incident insert after the stall: %v", err)
		}
	}
}
