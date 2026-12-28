package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// sendGrace is how long a caller keeps waiting after a send's deadline for the
// sender to hand back its own result. A sender that honours its context returns
// at once, so only one that ignores the context uses it up.
var sendGrace = time.Second

// SendTime is the time a channel has for one alert when alert.send_timeout is
// timeout. Waiting for a turn to render a large alert, rendering it and sending
// it have a limit each, so that none uses up the time of the next.
func SendTime(timeout time.Duration) time.Duration {
	return timeout + utils.MaxRenderTime + timeout
}

// LongestSend is the longest SendAllAlerts takes when alert.send_timeout is
// timeout. Whoever holds something for an alert that is being sent holds it
// for longer than this.
func LongestSend(timeout time.Duration) time.Duration { return SendTime(timeout) + sendGrace }

// SendTimeoutError reports a channel, on-call provider or Redis call that did
// not finish within the send limit. Its text names no URL or credential.
type SendTimeoutError struct{ Limit time.Duration }

func (e *SendTimeoutError) Error() string {
	return fmt.Sprintf("no answer within %s; check that Versus can reach it, or raise alert.send_timeout", e.Limit)
}

// Unwrap lets callers match it with errors.Is(err, context.DeadlineExceeded).
func (e *SendTimeoutError) Unwrap() error { return context.DeadlineExceeded }

// SendContext bounds one send to limit. An earlier deadline or a cancellation
// on parent still wins.
func SendContext(parent context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeoutCause(parent, limit, &SendTimeoutError{Limit: limit})
}

// SendError replaces the error of a send whose context ended with the reason
// it ended. The transport's own error is dropped because it only repeats the
// request URL. Any other error is returned as it is.
func SendError(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	cause := context.Cause(ctx)
	var timeout *SendTimeoutError
	if errors.As(cause, &timeout) {
		return cause
	}
	return fmt.Errorf("stopped before an answer arrived: %w", cause)
}

// startSend runs send in its own goroutine and returns the channel its result
// arrives on. A panic becomes an error, so one broken sender can't end the
// process.
func startSend(what string, send func() error) <-chan error {
	done := make(chan error, 1)
	safego.Go("alert: sending to "+what, func() {
		err := safego.ErrPanic
		defer func() { done <- err }()
		err = send()
	})
	return done
}

// callWithin runs call under limit and returns by the deadline plus sendGrace,
// also when call ignores its context.
func callWithin(parent context.Context, limit time.Duration, what string, call func(context.Context) error) error {
	ctx, cancel := SendContext(parent, limit)
	defer cancel()
	done := startSend(what, func() error { return call(ctx) })
	select {
	case err := <-done:
		return SendError(ctx, err)
	case <-ctx.Done():
	}
	grace := time.NewTimer(sendGrace)
	defer grace.Stop()
	select {
	case err := <-done:
		return SendError(ctx, err)
	case <-grace.C:
		return SendError(ctx, ctx.Err())
	}
}
