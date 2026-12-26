package agent

import (
	"context"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/redisconn/redistest"
	"github.com/redis/go-redis/v9"
)

// TestCursorStore_Reset proves that Reset forgets every recorded cursor so a
// subsequent Get reports "no cursor" — which drives loadCursor back to the
// lookback window. This is the seam that lets an operator wipe the catalog and
// have the SAME running worker re-read available history, matching a fresh
// process start with empty in-memory cursors.
func TestCursorStore_Reset(t *testing.T) {
	cs := NewCursorStore(nil) // in-memory
	ctx := context.Background()

	now := time.Now().UTC()
	if err := cs.Set(ctx, "es:prod", now); err != nil {
		t.Fatalf("Set es:prod: %v", err)
	}
	if err := cs.Set(ctx, "loki:staging", now.Add(-time.Minute)); err != nil {
		t.Fatalf("Set loki:staging: %v", err)
	}

	if _, ok := cs.Get(ctx, "es:prod"); !ok {
		t.Fatal("es:prod cursor should be recorded before reset")
	}
	if _, ok := cs.Get(ctx, "loki:staging"); !ok {
		t.Fatal("loki:staging cursor should be recorded before reset")
	}

	if err := cs.Reset(ctx); err != nil {
		t.Fatalf("Reset: %v", err)
	}

	if _, ok := cs.Get(ctx, "es:prod"); ok {
		t.Error("es:prod cursor still present after reset; worker will not re-read the window")
	}
	if _, ok := cs.Get(ctx, "loki:staging"); ok {
		t.Error("loki:staging cursor still present after reset; worker will not re-read the window")
	}
}

// While Redis is down the worker goes on from the position in memory, and an
// older one that Redis still holds is not used when it answers again.
func TestCursorStore_KeepsItsPlaceWhileRedisIsDown(t *testing.T) {
	server := redistest.New(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1, DialerRetries: 1})
	defer client.Close()
	cs, ctx := NewCursorStore(client), context.Background()
	first := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	if err := cs.Set(ctx, "es:prod", first); err != nil {
		t.Fatal(err)
	}

	server.Down()
	second := first.Add(time.Minute)
	if err := cs.Set(ctx, "es:prod", second); err == nil {
		t.Fatal("a write to a closed Redis succeeded")
	}
	if got, ok := cs.Get(ctx, "es:prod"); !ok || !got.Equal(second) {
		t.Fatalf("while Redis is down: %v %v, want %v", got, ok, second)
	}
	if err := cs.Reset(ctx); err == nil {
		t.Fatal("Reset reported success while Redis is down")
	}
	if got, ok := cs.Get(ctx, "es:prod"); !ok || !got.Equal(second) {
		t.Fatalf("a refused reset moved the position to %v %v", got, ok)
	}

	server.Up()
	if got, _ := cs.Get(ctx, "es:prod"); !got.Equal(second) {
		t.Fatalf("after the outage the position went back to %v, want %v", got, second)
	}
	third := second.Add(time.Minute)
	if err := cs.Set(ctx, "es:prod", third); err != nil {
		t.Fatal(err)
	}
	if got, ok := NewCursorStore(client).Get(ctx, "es:prod"); !ok || !got.Equal(third) {
		t.Fatalf("Redis holds %v %v, want %v", got, ok, third)
	}
	if err := cs.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	if got, ok := cs.Get(ctx, "es:prod"); ok {
		t.Fatalf("position %v is left after a reset", got)
	}
}
