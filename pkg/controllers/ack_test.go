package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/storage"

	"github.com/gofiber/fiber/v2"
	"github.com/redis/go-redis/v9"
)

// ackTestKey is the signing key installed for the ack handler tests so they can
// mint valid tokens the same way the running service does.
var ackTestKey = []byte("ack-test-signing-key-0123456789ab")

// installAckKey installs a known signing key for the duration of a test and
// restores the previous one on cleanup.
func installAckKey(t *testing.T) {
	t.Helper()
	prev := services.AckSigningKey()
	services.SetAckSigningKey(ackTestKey)
	t.Cleanup(func() { services.SetAckSigningKey(prev) })
}

// ackTestApp mounts HandleAck on the public ack route the same way the router
// registers it, so requests exercise the real handler path.
func ackTestApp() *fiber.App {
	app := fiber.New()
	app.Get("/api/ack/:incidentID", HandleAck)
	return app
}

// signedAckPath builds the ack URL path (with exp + sig query) for id, valid
// for the given TTL from now, using the installed test key.
func signedAckPath(id string, ttl time.Duration) string {
	exp := time.Now().Add(ttl).Unix()
	sig := services.SignAckToken(ackTestKey, id, exp)
	return fmt.Sprintf("/api/ack/%s?exp=%d&sig=%s", id, exp, sig)
}

type ackStorage struct {
	storage.Provider
	updateErr error
}

// CheckIncidentMutable is about changing the incident, and the link may
// acknowledge one that can't be changed otherwise.
func (s *ackStorage) CheckIncidentMutable(string) error {
	return storage.ErrReadOnlyIncident
}

func (s *ackStorage) UpdateIncidentAck(string, time.Time) error {
	return s.updateErr
}

type ackRedis struct {
	redis.UniversalClient
	cleared chan string
}

func (r ackRedis) Del(ctx context.Context, keys ...string) *redis.IntCmd {
	r.cleared <- keys[0]
	return redis.NewIntCmd(ctx)
}

// The answer says whether the acknowledgement is stored, because on-call is
// paged otherwise. It holds no error text of the storage.
func TestHandleAck_StorageResponses(t *testing.T) {
	installAckKey(t)
	t.Cleanup(func() {
		core.SetOnCallWorkflow(nil)
		services.SetStorage(nil)
	})
	backend := fmt.Errorf("disk path /secret/store")
	for _, tc := range []struct {
		name       string
		updateErr  error
		wantStatus int
		wantError  string
	}{
		{"update not found", storage.ErrNotFound, fiber.StatusNotFound, "not in the history"},
		{"update read only", storage.ErrReadOnlyIncident, fiber.StatusConflict, "acknowledge it in your on-call service"},
		{"update backend failure", backend, fiber.StatusServiceUnavailable, "could not be stored"},
		{"stored", nil, fiber.StatusCreated, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cleared := make(chan string, 1)
			core.SetOnCallWorkflow(core.NewOnCallWorkflow(ackRedis{cleared: cleared}, nil))
			services.SetStorage(&ackStorage{Provider: storage.NewMemory(), updateErr: tc.updateErr})
			resp, err := ackTestApp().Test(httptest.NewRequest("GET", signedAckPath("i-123", time.Hour), nil))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var body struct{ Error, Status string }
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.wantStatus || !strings.Contains(body.Error, tc.wantError) || strings.Contains(body.Error, "secret") {
				t.Fatalf("answered %d %q, want %d %q", resp.StatusCode, body.Error, tc.wantStatus, tc.wantError)
			}
			if tc.wantError == "" {
				if id := <-cleared; id != "i-123" || body.Status != "success" || body.Error != "" {
					t.Fatalf("cleared %q, body %+v", id, body)
				}
			}
		})
	}
}

// Somebody can acknowledge as soon as the incident is stored, also without
// Redis, and again: the first time stays.
func TestHandleAck_NeedsOnlyTheIncident(t *testing.T) {
	installAckKey(t)
	core.SetOnCallWorkflow(core.NewOnCallWorkflow(nil, nil))
	mem := storage.NewMemory()
	services.SetStorage(mem)
	t.Cleanup(func() {
		core.SetOnCallWorkflow(nil)
		services.SetStorage(nil)
	})
	if err := mem.SaveIncident(&storage.IncidentRecord{ID: "i-123", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var first time.Time
	for i := range 2 {
		resp, err := ackTestApp().Test(httptest.NewRequest("GET", signedAckPath("i-123", time.Hour), nil))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		rec, err := mem.GetIncident("i-123")
		if err != nil || resp.StatusCode != fiber.StatusCreated || rec.AckedAt == nil {
			t.Fatalf("ack %d answered %d, stored %+v (%v)", i, resp.StatusCode, rec, err)
		}
		if i == 0 {
			first = *rec.AckedAt
		} else if !rec.AckedAt.Equal(first) {
			t.Fatalf("acknowledged at %v, want the first time %v", rec.AckedAt, first)
		}
	}
}

// TestHandleAck_UninitializedReturns503 proves the DoS fix: an ack request with
// a VALID token but on-call never initialized (the default) returns a clean 503
// instead of panicking and taking down the process.
func TestHandleAck_UninitializedReturns503(t *testing.T) {
	installAckKey(t)
	core.SetOnCallWorkflow(nil)

	app := ackTestApp()
	resp, err := app.Test(httptest.NewRequest("GET", signedAckPath("anything", time.Hour), nil))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != fiber.StatusServiceUnavailable {
		t.Fatalf("expected %d when on-call uninitialized, got %d", fiber.StatusServiceUnavailable, resp.StatusCode)
	}
}

// TestHandleAck_MissingTokenRejected proves the auth check runs FIRST: a
// request with no token is rejected 401 BEFORE the on-call 503 guard, even
// though on-call is uninitialized.
func TestHandleAck_MissingTokenRejected(t *testing.T) {
	installAckKey(t)
	core.SetOnCallWorkflow(core.NewOnCallWorkflow(nil, nil))
	t.Cleanup(func() { core.SetOnCallWorkflow(nil) })

	app := ackTestApp()
	resp, err := app.Test(httptest.NewRequest("GET", "/api/ack/i-123", nil))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("expected %d for a missing token, got %d", fiber.StatusUnauthorized, resp.StatusCode)
	}
}

// TestHandleAck_ExpiredTokenRejected proves an expired but correctly-signed
// token is rejected 403 without acking.
func TestHandleAck_ExpiredTokenRejected(t *testing.T) {
	installAckKey(t)
	core.SetOnCallWorkflow(core.NewOnCallWorkflow(nil, nil))
	t.Cleanup(func() { core.SetOnCallWorkflow(nil) })

	app := ackTestApp()
	resp, err := app.Test(httptest.NewRequest("GET", signedAckPath("i-123", -time.Hour), nil))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != fiber.StatusForbidden {
		t.Fatalf("expected %d for an expired token, got %d", fiber.StatusForbidden, resp.StatusCode)
	}
}

// TestHandleAck_TamperedTokenRejected proves a token whose id was swapped (a
// valid signature for a DIFFERENT incident) is rejected 401 — the IDOR fix.
func TestHandleAck_TamperedTokenRejected(t *testing.T) {
	installAckKey(t)
	core.SetOnCallWorkflow(core.NewOnCallWorkflow(nil, nil))
	t.Cleanup(func() { core.SetOnCallWorkflow(nil) })

	// Sign for one incident, then request a different one with that signature.
	exp := time.Now().Add(time.Hour).Unix()
	sig := services.SignAckToken(ackTestKey, "other-incident", exp)
	path := fmt.Sprintf("/api/ack/i-123?exp=%d&sig=%s", exp, sig)

	app := ackTestApp()
	resp, err := app.Test(httptest.NewRequest("GET", path, nil))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("expected %d for a tampered token, got %d", fiber.StatusUnauthorized, resp.StatusCode)
	}
}
