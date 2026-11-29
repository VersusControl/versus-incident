package kubernetes

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/tests/fakekube"
)

// carryJournal records every history save and can hold one: once armed, the
// next new capture's save waits until the test releases it or the saving
// worker stops.
type carryJournal struct {
	storage.Provider
	storage.BlobCAS
	storage.EvidenceStore
	storage.KubernetesInventoryStore

	mu  sync.Mutex
	arm bool
	// land lets the held save commit when its worker stops, as a commit
	// already sent to the database does, instead of ending with it.
	land     bool
	held     string
	heldOf   storage.EvidenceBatch
	holding  chan string
	release  chan struct{}
	attempts map[string]int
	saved    []storage.EvidenceBatch
}

func newCarryJournal(provider storage.Provider) *carryJournal {
	return &carryJournal{Provider: provider, BlobCAS: provider.(storage.BlobCAS), EvidenceStore: provider.(storage.EvidenceStore),
		KubernetesInventoryStore: inventoryStoreOf(provider), holding: make(chan string, 1), release: make(chan struct{}), attempts: map[string]int{}}
}

func (store *carryJournal) CommitEvidence(ctx context.Context, scope storage.EvidenceScope, batch storage.EvidenceBatch) error {
	store.mu.Lock()
	store.attempts[batch.ID]++
	if store.arm && store.held == "" && len(store.saved) > 0 && batch.ID != store.saved[len(store.saved)-1].ID {
		store.arm, store.held, store.heldOf = false, batch.ID, batch
		release := store.release
		store.mu.Unlock()
		store.holding <- batch.ID
		select {
		case <-release:
		case <-ctx.Done():
			store.mu.Lock()
			land := store.land
			store.mu.Unlock()
			if !land {
				return ctx.Err()
			}
			ctx = context.WithoutCancel(ctx)
		}
	} else {
		store.mu.Unlock()
	}
	err := store.EvidenceStore.CommitEvidence(ctx, scope, batch)
	if err == nil {
		store.mu.Lock()
		store.saved = append(store.saved, batch)
		store.mu.Unlock()
	}
	return err
}

// savedSnapshot copies the saves so far.
func (store *carryJournal) savedSnapshot() []storage.EvidenceBatch {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]storage.EvidenceBatch(nil), store.saved...)
}

func gapRecords(batch storage.EvidenceBatch) []storage.EvidenceRecord {
	var gaps []storage.EvidenceRecord
	for _, record := range batch.Records {
		if record.Type == "coverage_gap" {
			gaps = append(gaps, record)
		}
	}
	return gaps
}

// carryBackends runs a capture carry test on memory and, when configured, on
// Postgres, each with its own cluster.
func carryBackends(t *testing.T, run func(t *testing.T, provider storage.Provider, cluster string)) {
	t.Run("memory", func(t *testing.T) {
		run(t, storage.NewMemory(), fmt.Sprintf("carry-memory-%d", time.Now().UnixNano()))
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
		run(t, provider, fmt.Sprintf("carry-postgres-%d", time.Now().UnixNano()))
	})
}

// addPod adds one pod to the fake cluster.
func addPod(t *testing.T, fixture *fakekube.Server, name string) {
	t.Helper()
	pod := `{"operation":"upsert","resource":"pods","namespace":"batch","name":"` + name + `","object":{"apiVersion":"v1","kind":"Pod","metadata":{"name":"` + name + `","namespace":"batch","uid":"` + name + `"},"status":{"phase":"Running"}}}`
	mutation := httptest.NewRecorder()
	fixture.ServeHTTP(mutation, httptest.NewRequest(http.MethodPost, "/_fake/mutate", strings.NewReader(pod)))
	if mutation.Code != http.StatusOK {
		t.Fatal("pod mutation failed")
	}
}

// publishedWhileHeld reports whether service serves a generation published
// while the capture id waits for its save: it holds no capture, and its
// marker still names the held capture as the newest one prepared.
func publishedWhileHeld(service *Service, id string) bool {
	cache := service.inventoryCache()
	if cache == nil {
		return false
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	generation := cache.generation
	return generation.EvidenceBatch == nil && generation.CaptureID == id
}

// waitForNewSave adds a pod and waits until a capture other than the ones
// already saved is saved.
func waitForNewSave(t *testing.T, fixture *fakekube.Server, store *carryJournal, name string) {
	t.Helper()
	before := len(store.savedSnapshot())
	addPod(t, fixture, name)
	eventuallyWithin(t, 75*time.Second, "a capture after "+name+" saved", func() bool { return len(store.savedSnapshot()) > before })
}

// Within one process, generations published while a capture's save waits
// hold no capture; the save lands as soon as it is let go, and over several
// cycles no capture is saved twice and none records a coverage gap.
func TestCaptureHeldInOneProcessLeavesNoGap(t *testing.T) {
	carryBackends(t, func(t *testing.T, provider storage.Provider, cluster string) {
		store := newCarryJournal(provider)
		endpoint, fixture := saveDelayFixture(t)
		service := saveDelayReplica(t, endpoint, store, cluster, fixturePace)
		eventuallyWithin(t, 75*time.Second, "the first capture saved", func() bool { return len(store.savedSnapshot()) > 0 })
		historySavesSettled(t, service.inventoryCache())

		store.mu.Lock()
		store.arm = true
		store.mu.Unlock()
		addPod(t, fixture, "carry-held")
		held := waitFor(t, store.holding, "a capture's save held")
		addPod(t, fixture, "carry-while-held")
		eventuallyWithin(t, 75*time.Second, "a later generation published while the capture is held", func() bool { return publishedWhileHeld(service, held) })
		close(store.release)
		eventuallyWithin(t, 75*time.Second, "the held capture saved", func() bool {
			for _, batch := range store.savedSnapshot() {
				if batch.ID == held {
					return true
				}
			}
			return false
		})
		for round := range 3 {
			waitForNewSave(t, fixture, store, fmt.Sprintf("carry-after-%d", round))
		}
		historySavesSettled(t, service.inventoryCache())

		saved := store.savedSnapshot()
		seen := map[string]bool{}
		for _, batch := range saved {
			if seen[batch.ID] {
				t.Fatalf("capture %s saved twice", batch.ID)
			}
			seen[batch.ID] = true
			if gaps := gapRecords(batch); len(gaps) != 0 {
				t.Fatalf("capture %s saved in one healthy process records %d coverage gaps (from %s to %s)", batch.ID, len(gaps), gaps[0].GapFrom, gaps[0].GapTo)
			}
		}
		if previous := previousCapture(service.inventoryCache()); previous.EvidenceFailure != "" {
			t.Fatalf("after %d saves in one process the next capture is prepared as after a failure: %q", len(saved), previous.EvidenceFailure)
		}
	})
}

// A capture still saving when its process stops, or when another replica
// takes the cluster over, is lost with that process: it lives only in memory
// and is never saved. The stored generation keeps only its marker, so the
// next process's first capture records exactly one coverage gap per kind,
// spanning the stretch the lost capture would have covered; later captures
// record none.
func TestCaptureLostMidSaveLeavesOneGap(t *testing.T) {
	for _, handover := range []string{"restart", "takeover"} {
		t.Run(handover, func(t *testing.T) {
			carryBackends(t, func(t *testing.T, provider storage.Provider, cluster string) {
				store := newCarryJournal(provider)
				endpoint, fixture := saveDelayFixture(t)
				first, registry := saveDelayReplicaRegistry(t, endpoint, store, cluster, fixturePace)
				eventuallyWithin(t, 75*time.Second, "the first capture saved", func() bool { return len(store.savedSnapshot()) > 0 })
				historySavesSettled(t, first.inventoryCache())

				store.mu.Lock()
				store.arm = true
				store.mu.Unlock()
				addPod(t, fixture, "stop-held")
				held := waitFor(t, store.holding, "a capture's save held")
				addPod(t, fixture, "stop-while-held")
				scope := first.scope
				var marked inventoryGeneration
				eventuallyWithin(t, 75*time.Second, "a stored generation published while the capture is held", func() bool {
					generation, _, err := readInventoryGeneration(provider, scope, "")
					if err != nil || generation.CaptureID != held || generation.EvidenceBatch != nil || len(podNames(generation)) == 0 {
						return false
					}
					marked = generation
					return true
				})
				store.mu.Lock()
				heldOf := store.heldOf
				store.mu.Unlock()
				var second *Service
				if handover == "takeover" {
					// The other replica follows the owner, then takes over
					// when it stops.
					second = saveDelayReplica(t, endpoint, store, cluster, fixturePace)
					eventuallyWithin(t, 75*time.Second, "the follower to load the stored generation", func() bool {
						cache := second.inventoryCache()
						if cache == nil {
							return false
						}
						cache.mu.RLock()
						defer cache.mu.RUnlock()
						return cache.generation.CaptureID == held
					})
				}
				before := len(store.savedSnapshot())
				registry.Close()
				if handover == "restart" {
					second = saveDelayReplica(t, endpoint, store, cluster, fixturePace)
				}
				for round := range 3 {
					waitForNewSave(t, fixture, store, fmt.Sprintf("%s-after-%d", handover, round))
				}
				historySavesSettled(t, second.inventoryCache())

				saved := store.savedSnapshot()
				store.mu.Lock()
				attempts := store.attempts[held]
				store.mu.Unlock()
				for _, batch := range saved {
					if batch.ID == held {
						t.Fatal("the capture lost with its process was saved")
					}
				}
				if attempts != 1 {
					t.Fatalf("the lost capture's save was attempted %d times, want once (the stopped save)", attempts)
				}
				withGaps := 0
				for i, batch := range saved {
					gaps := gapRecords(batch)
					if len(gaps) == 0 {
						continue
					}
					withGaps++
					if i != before {
						t.Fatalf("save %d (%s) records %d gaps; only the first save after the %s (save %d) may", i, batch.ID, len(gaps), handover, before)
					}
					kinds := map[string]bool{}
					var pod *storage.EvidenceRecord
					for j, gap := range gaps {
						if kinds[gap.Kind] {
							t.Fatalf("the first capture after the %s records two gaps for kind %q", handover, gap.Kind)
						}
						kinds[gap.Kind] = true
						if gap.Kind == "Pod" {
							pod = &gaps[j]
						}
					}
					listed := marked.View.Kinds["Pod"].ObservedAt
					if pod == nil || pod.GapFrom.After(heldOf.Coverage["Pod"].To) || pod.GapTo.Before(listed) {
						t.Fatalf("the Pod gap %+v does not span from before the lost capture's coverage (%s) to the stored generation's listing (%s)", pod, heldOf.Coverage["Pod"].To, listed)
					}
				}
				if withGaps != 1 {
					t.Fatalf("%d saves record coverage gaps after a capture lost in a %s, want exactly one", withGaps, handover)
				}
			})
		})
	}
}

// A capture whose save lands just before its process stops, or another
// replica takes over, after a later generation was already published: the
// changes in that later generation were never captured. The next process
// starts from it, so its first capture records exactly one coverage gap per
// kind over that stretch, and no capture is saved twice.
func TestCaptureSavedAfterALaterPublishLeavesOneGap(t *testing.T) {
	for _, handover := range []string{"restart", "takeover"} {
		t.Run(handover, func(t *testing.T) {
			carryBackends(t, func(t *testing.T, provider storage.Provider, cluster string) {
				store := newCarryJournal(provider)
				endpoint, fixture := saveDelayFixture(t)
				first, registry := saveDelayReplicaRegistry(t, endpoint, store, cluster, fixturePace)
				eventuallyWithin(t, 75*time.Second, "the first capture saved", func() bool { return len(store.savedSnapshot()) > 0 })
				historySavesSettled(t, first.inventoryCache())

				store.mu.Lock()
				store.arm, store.land = true, true
				store.mu.Unlock()
				addPod(t, fixture, "landed-held")
				held := waitFor(t, store.holding, "a capture's save held")
				addPod(t, fixture, "landed-while-held")
				scope := first.scope
				var marked inventoryGeneration
				eventuallyWithin(t, 75*time.Second, "a stored generation published while the capture saves", func() bool {
					generation, _, err := readInventoryGeneration(provider, scope, "")
					if err != nil || generation.CaptureID != held || generation.CaptureRevision == generation.Revision {
						return false
					}
					marked = generation
					return true
				})
				store.mu.Lock()
				heldOf := store.heldOf
				store.mu.Unlock()
				var second *Service
				if handover == "takeover" {
					second = saveDelayReplica(t, endpoint, store, cluster, fixturePace)
					eventuallyWithin(t, 75*time.Second, "the follower to load the stored generation", func() bool {
						cache := second.inventoryCache()
						if cache == nil {
							return false
						}
						cache.mu.RLock()
						defer cache.mu.RUnlock()
						return cache.generation.CaptureID == held
					})
				}
				before := len(store.savedSnapshot())
				registry.Close()
				if saved := store.savedSnapshot(); len(saved) != before+1 || saved[before].ID != held {
					t.Fatalf("the held save did not land as the process stopped: %d saves, want %d ending with %s", len(saved), before+1, held)
				}
				if handover == "restart" {
					second = saveDelayReplica(t, endpoint, store, cluster, fixturePace)
				}
				for round := range 3 {
					waitForNewSave(t, fixture, store, fmt.Sprintf("landed-%s-after-%d", handover, round))
				}
				historySavesSettled(t, second.inventoryCache())

				saved := store.savedSnapshot()
				seen := map[string]bool{}
				for _, batch := range saved {
					if seen[batch.ID] {
						t.Fatalf("capture %s saved twice", batch.ID)
					}
					seen[batch.ID] = true
				}
				withGaps := 0
				for i, batch := range saved {
					gaps := gapRecords(batch)
					if len(gaps) == 0 {
						continue
					}
					withGaps++
					if i != before+1 {
						t.Fatalf("save %d (%s) records %d gaps; only the first save after the %s (save %d) may", i, batch.ID, len(gaps), handover, before+1)
					}
					kinds := map[string]bool{}
					var pod *storage.EvidenceRecord
					for j, gap := range gaps {
						if kinds[gap.Kind] {
							t.Fatalf("the first capture after the %s records two gaps for kind %q", handover, gap.Kind)
						}
						kinds[gap.Kind] = true
						if gap.Kind == "Pod" {
							pod = &gaps[j]
						}
					}
					listed := marked.View.Kinds["Pod"].ObservedAt
					if pod == nil || pod.GapFrom.After(heldOf.Coverage["Pod"].To) || pod.GapTo.Before(listed) {
						t.Fatalf("the Pod gap %+v does not span from the landed capture's coverage (%s) to the later generation's listing (%s)", pod, heldOf.Coverage["Pod"].To, listed)
					}
				}
				if withGaps != 1 {
					t.Fatalf("%d saves record coverage gaps after a %s that followed a later publish, want exactly one", withGaps, handover)
				}
			})
		})
	}
}
