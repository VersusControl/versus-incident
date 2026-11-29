package kubernetes

import (
	"context"
	"strings"
	"testing"
	"time"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// stalledNoteStore holds every read of a history-save note until stall is
// closed, as a store whose shared connections all wait on another table
// does. A read that brings its own context gives up when that ends.
type stalledNoteStore struct {
	storage.Provider
	stall chan struct{}
}

func (store stalledNoteStore) ReadBlob(name string) ([]byte, error) {
	if strings.HasPrefix(name, "kubernetes/history-save/") {
		<-store.stall
	}
	return store.Provider.ReadBlob(name)
}

func (store stalledNoteStore) ReadBlobContext(ctx context.Context, name string) ([]byte, error) {
	if strings.HasPrefix(name, "kubernetes/history-save/") {
		select {
		case <-store.stall:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return store.Provider.ReadBlob(name)
}

func (store stalledNoteStore) WriteBlobContext(ctx context.Context, name string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return store.Provider.WriteBlob(name, data)
}

// A history page keeps answering while the store cannot read the note of a
// refused capture: it reports history as delayed rather than waiting on the
// store.
func TestHistoryPageAnswersWhileTheRefusalNoteCannotBeRead(t *testing.T) {
	previous := historySaveNoteReadTimeout
	historySaveNoteReadTimeout = 50 * time.Millisecond
	t.Cleanup(func() { historySaveNoteReadTimeout = previous })
	now := time.Now().UTC().Truncate(time.Second)
	kinds := map[string]kubeindex.KindStatus{}
	for _, kind := range []string{"Pod", "ReplicaSet", "Deployment", "StatefulSet", "DaemonSet", "Job", "Node", "Event"} {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: now, CompletedAt: now}
	}
	service := newTestService(t, "http://127.0.0.1:1", Scope{OrgID: "default", ClusterID: "note-stall", CredentialID: "unchanged"})
	service.historySaveGrace = time.Minute
	memory := storage.NewMemory()
	t.Cleanup(func() { _ = memory.Close() })
	store := stalledNoteStore{Provider: memory, stall: make(chan struct{})}
	t.Cleanup(func() { close(store.stall) })
	service.SetChangeStorage(store)
	cache := &inventoryCache{generation: inventoryGeneration{View: kubeindex.Snapshot{Kinds: kinds}, EvidenceBatch: &storage.EvidenceBatch{ID: "next", Generation: 4, At: now}}}
	service.changes.mu.Lock()
	service.changes.inventories[service.indexScope()] = cache
	service.changes.mu.Unlock()

	answered := make(chan *CaptureStatus, 1)
	go func() {
		answered <- service.historyCapture(storage.EvidenceCheckpoint{ID: "saved", Generation: 4, At: now.Add(-10 * time.Minute)})
	}()
	status := waitFor(t, answered, "the history page's capture status while the note read stalls")
	if !status.Behind || status.HistorySave == nil || status.HistorySave.Code != "history_save_delayed" {
		t.Fatalf("status %+v while the note cannot be read, want history reported delayed", status.HistorySave)
	}
}

// The refusal note is read under the page's own request: a page whose request
// has ended stops waiting on the store at once, whatever the note read's own
// bound.
func TestHistoryPageStopsReadingTheRefusalNoteWithItsRequest(t *testing.T) {
	previous := historySaveNoteReadTimeout
	historySaveNoteReadTimeout = time.Hour
	t.Cleanup(func() { historySaveNoteReadTimeout = previous })
	now := time.Now().UTC().Truncate(time.Second)
	kinds := map[string]kubeindex.KindStatus{}
	for _, kind := range []string{"Pod", "ReplicaSet", "Deployment", "StatefulSet", "DaemonSet", "Job", "Node", "Event"} {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: now, CompletedAt: now}
	}
	service := newTestService(t, "http://127.0.0.1:1", Scope{OrgID: "default", ClusterID: "note-request", CredentialID: "unchanged"})
	service.historySaveGrace = time.Minute
	memory := storage.NewMemory()
	t.Cleanup(func() { _ = memory.Close() })
	store := stalledNoteStore{Provider: memory, stall: make(chan struct{})}
	t.Cleanup(func() { close(store.stall) })
	service.SetChangeStorage(store)
	cache := &inventoryCache{generation: inventoryGeneration{View: kubeindex.Snapshot{Kinds: kinds}, EvidenceBatch: &storage.EvidenceBatch{ID: "next", Generation: 4, At: now}}}
	service.changes.mu.Lock()
	service.changes.inventories[service.indexScope()] = cache
	service.changes.mu.Unlock()

	request, end := context.WithCancel(context.Background())
	end()
	answered := make(chan *CaptureStatus, 1)
	go func() {
		answered <- service.historyCaptureContext(request, storage.EvidenceCheckpoint{ID: "saved", Generation: 4, At: now.Add(-10 * time.Minute)})
	}()
	status := waitFor(t, answered, "the capture status of a page whose request ended")
	if !status.Behind || status.HistorySave == nil || status.HistorySave.Code != "history_save_delayed" {
		t.Fatalf("status %+v, want history reported delayed", status.HistorySave)
	}
}
