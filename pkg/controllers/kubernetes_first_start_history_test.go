package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/tests/fakekube"
	"github.com/gofiber/fiber/v2"
)

// firstStartStore is a healthy history database. While hold is set, every
// evidence commit waits until the test ends, so the inventory is published
// while history stays unestablished. While upgrading is set, the store answers
// that its read models are still being converted.
type firstStartStore struct {
	storage.Provider
	storage.BlobCAS
	storage.EvidenceStore
	storage.KubernetesInventoryStore
	release   <-chan struct{}
	hold      bool
	upgrading atomic.Bool
}

func (store *firstStartStore) CommitEvidence(ctx context.Context, scope storage.EvidenceScope, batch storage.EvidenceBatch) error {
	if !store.hold {
		return store.EvidenceStore.CommitEvidence(ctx, scope, batch)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-store.release:
		return context.Canceled
	}
}

func (store *firstStartStore) EvidenceCheckpoint(ctx context.Context, scope storage.EvidenceScope) (storage.EvidenceCheckpoint, error) {
	if store.upgrading.Load() {
		return storage.EvidenceCheckpoint{}, storage.ErrEvidenceNotReady
	}
	return store.EvidenceStore.EvidenceCheckpoint(ctx, scope)
}

type historyAnswer struct {
	status     int
	retryAfter string
	code       string
	items      int
}

// firstStartApp serves the admin routes of one cluster that starts collecting
// against store, and returns a reader of those routes.
func firstStartApp(t *testing.T, hold bool) (*firstStartStore, func(string) historyAnswer) {
	t.Helper()
	fixture, err := fakekube.NewServer(fakekube.Config{Scenario: "bad-rollout"})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(fixture)
	t.Cleanup(upstream.Close)
	memory := storage.NewMemory()
	t.Cleanup(func() { _ = memory.Close() })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	store := &firstStartStore{Provider: memory, BlobCAS: memory.(storage.BlobCAS), EvidenceStore: memory.(storage.EvidenceStore), KubernetesInventoryStore: memory.(storage.KubernetesInventoryStore), release: release, hold: hold}

	client, err := kubernetes.NewClient(kubernetes.Config{Endpoint: upstream.URL, AllowLoopbackHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	service := kubernetes.NewService(client, kubernetes.Scope{OrgID: "default", ClusterID: "first-start"}, time.Hour)
	service.SetChangeStorage(store)
	registry := kubernetes.NewServiceRegistry(service)
	t.Cleanup(registry.Close)
	registry.StartCapture(t.Context())
	app := fiber.New(fiber.Config{Immutable: true})
	app.Use(func(ctx *fiber.Ctx) error {
		middleware.MarkAuthorized(ctx)
		middleware.SetRequestPermission(ctx, string(core.PermissionInfrastructureView), true)
		return ctx.Next()
	})
	NewKubernetesAdminControllerWithRegistry(registry).Register(app.Group("/api"))
	return store, func(path string) historyAnswer {
		t.Helper()
		response, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil), -1)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var body struct {
			Code  string            `json:"code"`
			Items []json.RawMessage `json:"items"`
		}
		if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return historyAnswer{response.StatusCode, response.Header.Get(fiber.HeaderRetryAfter), body.Code, len(body.Items)}
	}
}

func recentChangesPath() string {
	return "/api/admin/kubernetes/changes?since=" + url.QueryEscape(time.Now().UTC().Add(-time.Hour).Format(time.RFC3339))
}

// On a first start, between the inventory becoming ready and the first saved
// collection, the change read answers a retryable 503 that says when to ask
// again, and the issue read keeps answering its live issues instead of
// failing with that history state.
func TestFirstStartBeforeHistoryIsSavedAnswersRetryAfterAndKeepsIssues(t *testing.T) {
	_, get := firstStartApp(t, true)
	changesPath := recentChangesPath()
	var changes historyAnswer
	eventually(t, "the inventory to be ready while history is not yet saved", func() bool {
		changes = get(changesPath)
		return changes.code != "inventory_not_ready"
	})
	if changes.status != fiber.StatusServiceUnavailable || changes.code != "history_not_established" || changes.retryAfter != "1" {
		t.Fatalf("change read before the first saved collection = %+v, want 503 history_not_established with Retry-After 1", changes)
	}

	// Every issue read answers 200, from the empty syncing answer to the one
	// that lists the broken issues; none falls back to the history state.
	issuesPath := "/api/admin/kubernetes/issues?broken=true&include=changes&limit=5"
	eventually(t, "the live broken issues to be listed", func() bool {
		issues := get(issuesPath)
		if issues.status != fiber.StatusOK {
			t.Fatalf("issue read before the first saved collection = %+v, want 200", issues)
		}
		return issues.items > 0
	})
	if issues := get(issuesPath); issues.status != fiber.StatusOK || issues.items == 0 {
		t.Fatalf("issue read after the issues were listed = %+v, want 200 with the live broken issues", issues)
	}
	if again := get(changesPath); again.status != fiber.StatusServiceUnavailable || again.code != "history_not_established" || again.retryAfter != "1" {
		t.Fatalf("history became saved during the test, so the issue reads did not cover the unsaved state: %+v", again)
	}
}

// A store converting its read models answers a retryable 503 that says when
// to ask again, later than a first collection would.
func TestHistoryUpgradingAnswersRetryAfter(t *testing.T) {
	store, get := firstStartApp(t, false)
	path := recentChangesPath()
	eventually(t, "the first collection to be saved", func() bool {
		return get(path).status == fiber.StatusOK
	})
	store.upgrading.Store(true)
	if answer := get(path); answer.status != fiber.StatusServiceUnavailable || answer.code != "history_upgrading" || answer.retryAfter != "5" {
		t.Fatalf("change read while history converts = %+v, want 503 history_upgrading with Retry-After 5", answer)
	}
}
