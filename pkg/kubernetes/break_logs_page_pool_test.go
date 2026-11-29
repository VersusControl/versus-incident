package kubernetes

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/tests/fakekube"
)

// pageReadProvider counts the break-log reads made with a page's read
// context, which Postgres serves from the history read pool, and those made
// without one.
type pageReadProvider struct {
	storage.Provider
	mu               sync.Mutex
	marked, unmarked int
}

func (provider *pageReadProvider) note(ctx context.Context) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if storage.EvidenceReadRequested(ctx) {
		provider.marked++
	} else {
		provider.unmarked++
	}
}

func (provider *pageReadProvider) CompareAndSwapBlob(key string, old, next []byte) (bool, error) {
	return provider.Provider.(storage.BlobCAS).CompareAndSwapBlob(key, old, next)
}

func (provider *pageReadProvider) KubernetesBreakLogHead(ctx context.Context, scope storage.KubernetesBreakLogScope) (int64, bool, error) {
	provider.note(ctx)
	return storage.KubernetesBreakLogStoreOf(provider.Provider).KubernetesBreakLogHead(ctx, scope)
}

func (provider *pageReadProvider) ReadKubernetesBreakLogs(ctx context.Context, scope storage.KubernetesBreakLogScope) (storage.KubernetesBreakLogRead, bool, error) {
	provider.note(ctx)
	return storage.KubernetesBreakLogStoreOf(provider.Provider).ReadKubernetesBreakLogs(ctx, scope)
}

func (provider *pageReadProvider) CommitKubernetesBreakLogs(ctx context.Context, commit storage.KubernetesBreakLogCommit) (int64, error) {
	return storage.KubernetesBreakLogStoreOf(provider.Provider).CommitKubernetesBreakLogs(ctx, commit)
}

// A break-log page reads the stored break logs with the page's read context,
// so on Postgres the read uses the history read pool, not the pool the
// capture's commits and history saves use.
func TestBreakLogPageReadsUseThePageReadContext(t *testing.T) {
	fixture, err := fakekube.NewServer(fakekube.Config{Scenario: "crash-evidence"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(fixture)
	defer server.Close()
	service := newTestService(t, server.URL, Scope{OrgID: "org", ClusterID: "cluster"})
	service.SetScrubber(breakLogScrubber{})
	provider := &pageReadProvider{Provider: storage.NewMemory()}
	service.SetChangeStorage(provider)
	defer service.StopCapture()
	now := time.Now().UTC()
	from := now.Add(-5 * time.Minute)
	item := breaklogs.Snapshot{Cluster: "cluster", Namespace: "shop", RootUID: "root", Pod: "api-1", PodUID: "pod", Container: "app", Slot: "previous", CapturedAt: now, From: from.Add(time.Minute), To: now, Lines: []breaklogs.Line{{At: now, Text: "safe"}}}
	item.ID = breaklogs.Identity(item)
	if err := service.changeStore().CommitBreakLogs([]breaklogs.Snapshot{item}, nil, "job", "", now); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	provider.marked, provider.unmarked = 0, 0
	provider.mu.Unlock()
	if _, err := service.BreakLogs(t.Context(), breaklogs.Query{Namespace: "shop", RootUID: "root", From: from, To: now}); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.marked == 0 {
		t.Fatalf("the page read break logs without its read context: %d marked, %d unmarked reads", provider.marked, provider.unmarked)
	}
}
