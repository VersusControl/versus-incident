package core_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/redis/go-redis/v9"
)

// markRedis hands every write of the marks to the test.
type markRedis struct {
	redis.UniversalClient
	set, deleted chan string
	hold         chan struct{}
}

func (r *markRedis) Pipelined(ctx context.Context, fill func(redis.Pipeliner) error) ([]redis.Cmder, error) {
	<-r.hold
	return nil, fill(&markPipe{set: r.set})
}

type markPipe struct {
	redis.Pipeliner
	set chan string
}

func (p *markPipe) Set(ctx context.Context, key string, _ interface{}, _ time.Duration) *redis.StatusCmd {
	p.set <- key
	return redis.NewStatusCmd(ctx)
}

func (r *markRedis) Del(ctx context.Context, keys ...string) *redis.IntCmd {
	r.deleted <- keys[0]
	return redis.NewIntCmd(ctx)
}

// Replicas with an earlier version read the marks. A Redis that hangs, or none
// at all, holds up nobody.
func TestMarksDoNotWaitForRedis(t *testing.T) {
	client := &markRedis{set: make(chan string, 2), deleted: make(chan string, 1), hold: make(chan struct{})}
	w := core.NewOnCallWorkflow(client, nil)
	w.MarkWaiting([]string{"a", "b"}, time.Minute) // returns while Redis hangs
	close(client.hold)
	if a, b := <-client.set, <-client.set; a != "a" || b != "b" {
		t.Fatalf("marked %s and %s", a, b)
	}
	w.ClearWaiting("a")
	if got := <-client.deleted; got != "a" {
		t.Fatalf("cleared %s", got)
	}
	none := core.NewOnCallWorkflow(nil, nil)
	none.MarkWaiting([]string{"a"}, time.Minute)
	none.ClearWaiting("a")
}

// The error of a page is stored on the incident, so it holds no credential.
func TestPageErrorHoldsNoCredential(t *testing.T) {
	w := core.NewOnCallWorkflow(nil, funcOnCall(func(context.Context) error {
		return &url.Error{Op: "Post", URL: "https://events.example.com/v2?token=page-secret", Err: errors.New("connection refused")}
	}))
	err := w.Page(t.Context(), "inc", config.OnCallConfig{})
	if err == nil || strings.Contains(err.Error(), "page-secret") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("err = %v", err)
	}
}

func TestRateLimited(t *testing.T) {
	refused := errors.New("status 429")
	for _, test := range []struct {
		status  int
		header  string
		limited bool
		after   time.Duration
	}{
		{http.StatusTooManyRequests, "7", true, 7 * time.Second},
		{http.StatusTooManyRequests, "", true, 0},
		{http.StatusTooManyRequests, "soon", true, 0},
		{http.StatusTooManyRequests, "-4", true, 0},
		{http.StatusBadRequest, "7", false, 0},
	} {
		err := core.RateLimited(&http.Response{StatusCode: test.status, Header: http.Header{"Retry-After": {test.header}}}, refused)
		var limit *core.RateLimitError
		if errors.As(err, &limit) != test.limited || test.limited && limit.After != test.after || !errors.Is(err, refused) {
			t.Errorf("%d %q: %#v", test.status, test.header, err)
		}
	}
	at := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	var limit *core.RateLimitError
	if err := core.RateLimited(&http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {at}}}, refused); !errors.As(err, &limit) || limit.After < 59*time.Minute || limit.After > time.Hour {
		t.Errorf("a date: %#v", err)
	}
}
