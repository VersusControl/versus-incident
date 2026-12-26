package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	c "github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/redisconn"
	"github.com/VersusControl/versus-incident/pkg/redisconn/redistest"
)

// A Pod that restarts during a Redis outage must still start, or it can send no
// alert at all.
func TestOpenRedisDoesNotStopTheStart(t *testing.T) {
	no := false
	server := redistest.New(t)
	server.Down()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &c.Config{Redis: c.RedisConfig{Host: "127.0.0.1", Port: server.Port(), TLS: &no}, OnCall: c.OnCallConfig{Enable: true}}
	client := openRedis(ctx, cfg)
	if client == nil {
		t.Fatal("the client is gone, so it can never connect")
	}
	defer client.Close()
	if err := client.Get(ctx, "key").Err(); !errors.Is(err, redisconn.ErrUnavailable) {
		t.Fatalf("a command during the outage returned %v", err)
	}

	cfg.OnCall.Enable = false
	if openRedis(ctx, cfg) != nil {
		t.Error("a client was opened that nothing uses")
	}
	cfg.OnCall.Enable, cfg.Redis.Host = true, ""
	if openRedis(ctx, cfg) != nil {
		t.Error("a client was opened without an address")
	}
}

// Only main connects these, and a fatal exit here shows only in an outage.
func TestMainStartsOnCallWithoutChecks(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	if !strings.Contains(text, "oncallstart.Start(rootCtx, cfg.OnCall, sharedRedis)") || strings.Contains(text, ".Ping(") {
		t.Error("main must start on-call through oncallstart and leave the check of Redis to redisconn")
	}
}
