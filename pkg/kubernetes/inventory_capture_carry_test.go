package kubernetes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// historyCache is a worker cache whose saves run under a live context.
func historyCache(t *testing.T) *inventoryCache {
	t.Helper()
	cache := &inventoryCache{}
	cache.historySave.ctx = t.Context()
	return cache
}

// A capture whose save ended without saving it is never queued again, even
// when a generation that still holds it in memory is offered again.
func TestCaptureWhoseSaveEndedUnsavedIsNotQueuedAgain(t *testing.T) {
	isolateProblems(t, 0, nil)
	service := NewService(nil, Scope{OrgID: "default", ClusterID: "ended"}, 0)
	cache := historyCache(t)
	batch := &storage.EvidenceBatch{ID: "capture:dropped"}
	failed := storageStageFailure("journal", context.DeadlineExceeded)
	service.finishHistorySave(cache, inventoryGeneration{Revision: "first", EvidenceBatch: batch}, failed)
	service.queueHistorySave(&inventoryLease{}, cache, inventoryGeneration{Revision: "second", EvidenceBatch: batch})
	cache.mu.RLock()
	queued, inFlight := cache.historySave.queued, cache.historySave.inFlight
	cache.mu.RUnlock()
	if queued != nil || inFlight != "" {
		t.Fatalf("a capture whose save ended unsaved was queued again: queued=%v inFlight=%q", queued != nil, inFlight)
	}
}

// A replica that owned the scope, then followed another owner, and owns it
// again diffs its next capture from the generation the other owner published,
// not from its own last saved one: the other owner's captures cover that
// stretch, so no gap is recorded for it, and nothing is captured twice.
func TestReplicaOwningAgainDiffsFromTheOtherOwnersGeneration(t *testing.T) {
	cache := historyCache(t)
	mine := inventoryGeneration{Revision: "a-1", CaptureID: "capture:a-1", CaptureRevision: "a-1", EvidenceBatch: &storage.EvidenceBatch{ID: "capture:a-1"}}
	NewService(nil, Scope{OrgID: "default", ClusterID: "a-b-a"}, 0).finishHistorySave(cache, mine, nil)

	// The other replica owned the scope and saved its captures; this one
	// served its latest generation, whose own capture is the one saved last.
	theirs := inventoryGeneration{Revision: "b-3", CaptureID: "capture:b-3", CaptureRevision: "b-3"}
	followOwner(cache, theirs)
	checkpoint := storage.EvidenceCheckpoint{ID: "capture:b-3"}

	previous := previousCapture(cache)
	if previous.Revision != theirs.Revision {
		t.Fatalf("owning again, the next capture is diffed from %q, want the other owner's %q", previous.Revision, theirs.Revision)
	}
	if captureLeftGap(previous, checkpoint) || previous.EvidenceFailure != "" {
		t.Fatalf("owning again after a settled handover records a gap: failure %q", previous.EvidenceFailure)
	}
	// Its own old generation would have been a false gap.
	if !captureLeftGap(mine, checkpoint) {
		t.Fatal("the stale own generation was expected to look unsaved")
	}
}

// The gap rule: nothing prepared is no gap; a capture prepared from the
// previous generation itself and saved last is no gap; a capture never saved,
// or one prepared from an earlier generation than the previous one, is.
func TestCaptureLeftGapRule(t *testing.T) {
	checkpoint := storage.EvidenceCheckpoint{ID: "capture:1"}
	for _, test := range []struct {
		name     string
		previous inventoryGeneration
		gap      bool
	}{
		{"nothing prepared", inventoryGeneration{Revision: "g1"}, false},
		{"own capture saved", inventoryGeneration{Revision: "g1", CaptureID: "capture:1", CaptureRevision: "g1"}, false},
		{"capture never saved", inventoryGeneration{Revision: "g2", CaptureID: "capture:2", CaptureRevision: "g2"}, true},
		{"published while the capture saved", inventoryGeneration{Revision: "g2", CaptureID: "capture:1", CaptureRevision: "g1"}, true},
	} {
		if got := captureLeftGap(test.previous, checkpoint); got != test.gap {
			t.Errorf("%s: gap = %v, want %v", test.name, got, test.gap)
		}
	}
}

// recordingJournal saves every capture at once and records its name.
type recordingJournal struct {
	storage.Provider
	storage.BlobCAS
	storage.EvidenceStore
	storage.KubernetesInventoryStore
	mu    sync.Mutex
	saved []string
}

func (store *recordingJournal) CommitEvidence(_ context.Context, _ storage.EvidenceScope, batch storage.EvidenceBatch) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.saved = append(store.saved, batch.ID)
	return nil
}

func (store *recordingJournal) savedCaptures() []string {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]string(nil), store.saved...)
}

// While a replica of the previous release holds a cluster's capture lease it
// saves that cluster's history itself, so a newer replica that learned so from
// its own claim saves none: no store failure, no backoff, no dropped count.
// Once that replica lets the lease go, the next claim finds no holder and the
// newer replica saves again.
func TestHistorySaveWaitsWhileAPreviousReleaseOwnsTheCapture(t *testing.T) {
	isolateProblems(t, 0, nil)
	base := storage.NewMemory()
	journal := &recordingJournal{Provider: base, BlobCAS: base.(storage.BlobCAS), EvidenceStore: base.(storage.EvidenceStore), KubernetesInventoryStore: inventoryStoreOf(base)}
	scope := Scope{OrgID: "default", ClusterID: "previous-release", CredentialID: "credential"}
	service := NewService(nil, scope, 0)
	service.SetChangeStorage(journal)
	service.changes.evidenceEnabled = true
	cache := &inventoryCache{}
	service.changes.mu.Lock()
	service.changes.inventories[service.indexScope()] = cache
	service.changes.mu.Unlock()
	t.Cleanup(service.startHistorySaver(t.Context(), cache))
	lease := &inventoryLease{scope: service.scope, record: inventoryLeaseRecord{Owner: "inventory-owner", Expires: time.Now().Add(time.Hour)}}

	// The capture-state document as the previous release keeps it: its live
	// lease, without the mark a newer replica's copy carries.
	digest := sha256.Sum256([]byte(scope.OrgID + "\x00" + scope.ClusterID + "\x00" + scope.CredentialID))
	documentKey := "kubernetes/capture-state/" + hex.EncodeToString(digest[:]) + ".json"
	writeDocument := func(lease any) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"changes": []any{}, "lease": lease})
		if err != nil {
			t.Fatal(err)
		}
		if err := base.WriteBlob(documentKey, raw); err != nil {
			t.Fatal(err)
		}
	}
	writeDocument(map[string]any{"owner": "previous-release", "expires": time.Now().Add(time.Hour)})
	captureStore := service.changeStore()
	if err := captureStore.ClaimLeaseContext(t.Context(), "newer", time.Now().UTC(), time.Minute); !errors.Is(err, kubechanges.ErrLeaseLost) {
		t.Fatalf("claim under the previous release's lease answered %v, want the lease lost", err)
	}

	settled := func() pendingHistorySave {
		t.Helper()
		var pending pendingHistorySave
		eventually(t, "the history save to settle", func() bool {
			cache.mu.RLock()
			defer cache.mu.RUnlock()
			pending = cache.historySave
			return pending.inFlight == ""
		})
		return pending
	}
	for _, name := range []string{"first", "second", "third"} {
		service.queueHistorySave(lease, cache, inventoryGeneration{Revision: name, EvidenceBatch: &storage.EvidenceBatch{ID: "capture:" + name}})
		pending := settled()
		if pending.queued != nil || pending.dropped != 0 || pending.failing || pending.lost || pending.failures != 0 {
			t.Fatalf("a skipped save left queue=%v dropped=%d failing=%t lost=%t failures=%d, want nothing waiting and no failure", pending.queued != nil, pending.dropped, pending.failing, pending.lost, pending.failures)
		}
	}
	if saved := journal.savedCaptures(); len(saved) != 0 {
		t.Fatalf("saved %v while the previous release owned the capture, want none", saved)
	}

	// The previous release stops and clears its lease: the next claim takes
	// the lease, and history saves resume.
	writeDocument(nil)
	if err := captureStore.ClaimLeaseContext(t.Context(), "newer", time.Now().UTC(), time.Minute); err != nil {
		t.Fatalf("claim after the previous release let go: %v", err)
	}
	service.queueHistorySave(lease, cache, inventoryGeneration{Revision: "after", EvidenceBatch: &storage.EvidenceBatch{ID: "capture:after"}})
	eventually(t, "the capture after the handover to be saved", func() bool {
		return len(journal.savedCaptures()) == 1
	})
	settled()
	if saved := journal.savedCaptures(); len(saved) != 1 || saved[0] != "capture:after" {
		t.Fatalf("saved %v, want only the capture after the handover", saved)
	}
}
