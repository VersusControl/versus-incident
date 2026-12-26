package core_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	m "github.com/VersusControl/versus-incident/pkg/models"
)

const (
	shortLimit = 20 * time.Millisecond
	// hangGuard only ends a test whose call never returns.
	hangGuard = time.Minute
)

func returned[T any](t *testing.T, call func() T) T {
	t.Helper()
	done := make(chan T, 1)
	go func() { done <- call() }()
	select {
	case v := <-done:
		return v
	case <-time.After(hangGuard):
		t.Fatal("the call never returned")
		panic("unreachable")
	}
}

func isSendTimeout(err error) bool {
	var timeout *core.SendTimeoutError
	return errors.As(err, &timeout) && timeout.Limit == shortLimit
}

// funcChannel is an alert channel made of a function.
type funcChannel struct {
	name string
	send func() error
}

func (c funcChannel) Name() string                { return c.name }
func (c funcChannel) SendLimit() time.Duration    { return shortLimit }
func (c funcChannel) SendAlert(*m.Incident) error { return c.send() }

// Channels are sent to at the same time: each one here finishes only after
// both have started.
func TestChannelsDoNotWaitForEachOther(t *testing.T) {
	started := map[string]chan struct{}{"a": make(chan struct{}), "b": make(chan struct{})}
	meet := func(self, other string) funcChannel {
		return funcChannel{self, func() error { close(started[self]); <-started[other]; return nil }}
	}
	// Both must meet well before the fan-out gives up.
	t.Cleanup(core.SetSendGraceForTest(hangGuard))
	res := returned(t, func() core.AlertResult {
		return core.NewAlert(meet("a", "b"), meet("b", "a")).SendAllAlerts(&m.Incident{})
	})
	if res.Err != nil || !slices.Equal(res.Succeeded, []string{"a", "b"}) {
		t.Fatalf("succeeded=%v err=%v, want both in the configured order", res.Succeeded, res.Err)
	}
}

// Several channels that ignore their deadline end together at the limit, and
// the healthy ones are still reported as delivered.
func TestFanOutEndsWhenChannelsIgnoreTheirDeadline(t *testing.T) {
	t.Cleanup(core.SetSendGraceForTest(shortLimit))
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stuck := func() error { <-release; return nil }
	res := returned(t, func() core.AlertResult {
		return core.NewAlert(
			funcChannel{"stuck-1", stuck}, funcChannel{"healthy", func() error { return nil }}, funcChannel{"stuck-2", stuck},
		).SendAllAlerts(&m.Incident{})
	})
	if !slices.Equal(res.Succeeded, []string{"healthy"}) || !isSendTimeout(res.Failed["stuck-1"]) || !isSendTimeout(res.Failed["stuck-2"]) {
		t.Fatalf("succeeded=%v failed=%v", res.Succeeded, res.Failed)
	}
}

func TestPanickingChannelIsAFailedDelivery(t *testing.T) {
	res := returned(t, func() core.AlertResult {
		return core.NewAlert(
			funcChannel{"broken", func() error { panic("template") }}, funcChannel{"healthy", func() error { return nil }},
		).SendAllAlerts(&m.Incident{})
	})
	if !slices.Equal(res.Succeeded, []string{"healthy"}) || res.Failed["broken"] == nil {
		t.Fatalf("succeeded=%v failed=%v", res.Succeeded, res.Failed)
	}
}

// funcOnCall is an on-call provider made of a function.
type funcOnCall func(context.Context) error

func (f funcOnCall) TriggerOnCall(ctx context.Context, _ string, _ *config.OnCallConfig) error {
	return f(ctx)
}

func shortWorkflow(t *testing.T, provider core.OnCallProvider) *core.OnCallWorkflow {
	t.Cleanup(core.SetSendGraceForTest(shortLimit))
	w := core.NewOnCallWorkflow(nil, provider)
	w.SetSendTimeoutForTest(shortLimit)
	return w
}

func TestOnCallProviderGetsTheSendLimit(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	for name, provider := range map[string]funcOnCall{
		"honours the deadline": func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
		"ignores the deadline": func(context.Context) error { <-release; return nil },
	} {
		t.Run(name, func(t *testing.T) {
			w := shortWorkflow(t, provider)
			err := returned(t, func() error { return w.Page(t.Context(), "inc", config.OnCallConfig{}) })
			if !isSendTimeout(err) {
				t.Fatalf("err = %v, want the send limit", err)
			}
		})
	}
}

// The caller's own shorter deadline ends the call and is named as the reason.
func TestCallersDeadlineWinsOverTheSendLimit(t *testing.T) {
	w := core.NewOnCallWorkflow(nil, funcOnCall(func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }))
	ctx, cancel := context.WithTimeout(t.Context(), shortLimit)
	defer cancel()
	err := returned(t, func() error { return w.Page(ctx, "inc", config.OnCallConfig{}) })
	var limit *core.SendTimeoutError
	if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &limit) {
		t.Fatalf("err = %v, want the caller's deadline", err)
	}
}

// The longest send is known to who waits for one: each step has its own time.
func TestTheLongestSendHoldsEachStep(t *testing.T) {
	for timeout, want := range map[time.Duration]time.Duration{time.Second: 13 * time.Second, config.DefaultSendTimeout: 31 * time.Second, config.MaxSendTimeout: 39 * time.Second} {
		if got := core.LongestSend(timeout); got != want || got != core.SendTime(timeout)+core.SendGrace() {
			t.Errorf("a timeout of %s gives %s, want %s", timeout, got, want)
		}
	}
}
