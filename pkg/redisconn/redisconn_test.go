package redisconn

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/redisconn/redistest"
	"github.com/redis/go-redis/v9"
)

type lines struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *lines) count(part string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.text.String(), part)
}

func (l *lines) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

func captureLog(t *testing.T) *lines {
	t.Helper()
	logged := &lines{}
	old := log.Writer()
	log.SetOutput(logged)
	t.Cleanup(func() { log.SetOutput(old) })
	return logged
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) read() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fixture struct {
	server *redistest.Server
	client *redis.Client
	clock  *clock
	tick   chan time.Time
	up     bool
}

func watch(t *testing.T, server *redistest.Server, password string, limit time.Duration) *fixture {
	t.Helper()
	redis.SetLogger(debugLogger{})
	f := &fixture{server: server, clock: &clock{now: time.Unix(1_700_000_000, 0)}, tick: make(chan time.Time)}
	f.client = redis.NewClient(&redis.Options{Addr: server.Addr(), Password: password, MaxRetries: -1})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); _ = f.client.Close() })
	w := &watcher{client: f.client, address: server.Addr(), limit: limit, tick: f.tick, warn: logging.NewThrottle(0, f.clock.read)}
	f.up = w.start(ctx)
	return f
}

// check runs one whole check: the loop takes the second tick only after it
// has finished the work of the first.
func (f *fixture) check() {
	f.tick <- time.Time{}
	f.tick <- time.Time{}
}

func TestWatchStartsWithoutRedisAndConnectsByItself(t *testing.T) {
	logged := captureLog(t)
	server := redistest.New(t)
	server.Down()
	f := watch(t, server, "", time.Minute)
	if f.up {
		t.Fatal("Watch says that a closed Redis answered")
	}
	if logged.count("is not usable (unreachable") != 1 || logged.count("check redis.host") != 1 {
		t.Fatalf("want one warning that names the settings to check, got:\n%s", logged.all())
	}
	if err := f.client.Set(context.Background(), "key", "value", 0).Err(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("a write while Redis is down returned %v", err)
	}
	server.Up()
	f.check()
	if err := f.client.Set(context.Background(), "key", "value", 0).Err(); err != nil {
		t.Fatalf("a write after Redis came back: %v", err)
	}
	if server.Get("key") != "value" || logged.count("connected to "+server.Addr()+" again") != 1 {
		t.Fatalf("no reconnect; log:\n%s", logged.all())
	}
}

func TestWatchAnswersAtOnceWhileRedisIsDown(t *testing.T) {
	captureLog(t)
	server := redistest.New(t)
	f := watch(t, server, "", time.Minute)
	server.Down()
	ctx := context.Background()
	if err := f.client.Get(ctx, "key").Err(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("the command that met the outage returned %v", err)
	}
	f.check()
	server.Up() // The client doesn't know it yet, so nothing may reach the server.
	before := server.Asked("get") + server.Asked("set")
	_, err := f.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.Set(ctx, "a", "1", 0)
		return nil
	})
	if !errors.Is(err, ErrUnavailable) || !errors.Is(f.client.Get(ctx, "a").Err(), ErrUnavailable) {
		t.Fatalf("a command was sent while Redis counted as down: %v", err)
	}
	if after := server.Asked("get") + server.Asked("set"); after != before {
		t.Fatalf("%d commands reached the server", after-before)
	}
}

func TestWatchDoesNotWaitForASilentRedis(t *testing.T) {
	logged := captureLog(t)
	server := redistest.New(t)
	server.Silence()
	f := watch(t, server, "", time.Millisecond)
	if f.up || logged.count("is not usable (unreachable") != 1 {
		t.Fatalf("up=%v, log:\n%s", f.up, logged.all())
	}
}

func TestWrongPasswordIsLoggedAndNotRepeated(t *testing.T) {
	logged := captureLog(t)
	server := redistest.New(t)
	server.SetPassword("right")
	f := watch(t, server, "mistyped-value", time.Minute)
	for range 5 {
		f.check()
		_ = f.client.Get(context.Background(), "key").Err()
	}
	if f.up || logged.count("credential rejected") != 1 || logged.count("check redis.password") != 1 {
		t.Fatalf("want one line about the password, got:\n%s", logged.all())
	}
	f.clock.add(logging.DefaultThrottleWindow)
	f.check()
	if logged.count("credential rejected") != 2 || logged.count("still failing") != 1 {
		t.Fatalf("want one more line after the window, got:\n%s", logged.all())
	}
	if logged.count("mistyped-value") != 0 {
		t.Fatal("the password is in the log")
	}
}

func TestAHealthyRedisLogsNothing(t *testing.T) {
	logged := captureLog(t)
	f := watch(t, redistest.New(t), "", time.Minute)
	f.check()
	f.check()
	if err := f.client.Get(context.Background(), "missing").Err(); !errors.Is(err, redis.Nil) {
		t.Fatalf("a missing key returned %v", err)
	}
	if err := f.client.Incr(context.Background(), "key").Err(); err == nil || errors.Is(err, ErrUnavailable) {
		t.Fatalf("an answer of Redis was taken for an outage: %v", err)
	}
	if !f.up || logged.all() != "" {
		t.Fatalf("up=%v, log:\n%s", f.up, logged.all())
	}
}
