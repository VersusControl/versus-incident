// Package redisconn keeps a shared Redis client usable while Redis is down.
//
// Versus keeps only positions and short-lived marks in Redis, so an outage must
// neither stop it from starting nor hold up an alert. A watched client answers
// at once with ErrUnavailable while Redis is down, and one loop asks Redis
// again until it answers.
package redisconn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/utils"
	"github.com/redis/go-redis/v9"
)

const (
	// checkLimit bounds one check, so a Redis that never answers does not
	// hold up the start.
	checkLimit = 3 * time.Second
	// checkEvery is the pause between two checks.
	checkEvery = 10 * time.Second
)

// ErrUnavailable marks a command that did not reach Redis. The watcher logs the
// outage, so a caller that sees this error has nothing to add to the log.
var ErrUnavailable = errors.New("Redis is not available")

var errNoAnswer = errors.New("no answer in time")

type unavailableError struct{ cause error }

func (err *unavailableError) Error() string {
	if err.cause == nil {
		return ErrUnavailable.Error()
	}
	return ErrUnavailable.Error() + ": " + utils.SafeErrorText(err.cause)
}

func (err *unavailableError) Is(target error) bool { return target == ErrUnavailable }
func (err *unavailableError) Unwrap() error        { return err.cause }

type watcher struct {
	client  redis.UniversalClient
	address string
	limit   time.Duration
	tick    <-chan time.Time
	stop    func()
	warn    *logging.Throttle

	down atomic.Bool
	wake chan struct{}
}

// Watch checks Redis once, so the caller knows its state when this returns,
// and then keeps checking until ctx ends. It returns whether Redis answered.
func Watch(ctx context.Context, client redis.UniversalClient, address string) bool {
	redis.SetLogger(debugLogger{})
	ticker := time.NewTicker(checkEvery)
	w := &watcher{client: client, address: address, limit: checkLimit, tick: ticker.C, stop: ticker.Stop, warn: &logging.Throttle{}}
	return w.start(ctx)
}

func (w *watcher) start(ctx context.Context) bool {
	w.wake = make(chan struct{}, 1)
	w.client.AddHook(hook{w})
	w.check(ctx)
	go safego.Loop(ctx, "redis connection", func() { w.run(ctx) })
	return !w.down.Load()
}

func (w *watcher) run(ctx context.Context) {
	if w.stop != nil {
		defer w.stop()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.tick:
		case <-w.wake:
		}
		w.check(ctx)
	}
}

// check asks Redis for an answer and logs a change of its state.
func (w *watcher) check(ctx context.Context) {
	err := w.ping(ctx)
	if ctx.Err() != nil {
		return
	}
	cause, advice := diagnose(err)
	if cause == "" {
		w.down.Store(false)
		if w.warn.Clear(w.address, "redis: %s answers", w.address) {
			logging.Infof("redis: connected to %s again", w.address)
		}
		return
	}
	w.down.Store(true)
	w.warn.Fail(slog.LevelWarn, w.address, cause,
		"redis: %s is not usable (%s: %s); %s. Alerts and on-call pages are still sent, and Versus connects again by itself",
		w.address, cause, utils.SafeErrorText(err), advice)
}

// ping returns within the limit even when the client doesn't: it notices the
// end of a context only between two reads.
func (w *watcher) ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, passKey{}, true), w.limit)
	answer := make(chan error, 1)
	safego.Go("redis check", func() {
		defer cancel()
		answer <- w.client.Ping(ctx).Err()
	})
	select {
	case err := <-answer:
		return err
	case <-ctx.Done():
	}
	select {
	case err := <-answer: // it answered, and that ended the context
		return err
	default:
		return errNoAnswer
	}
}

// lost notes that a command could not reach Redis and asks for a check now.
func (w *watcher) lost() {
	w.down.Store(true)
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// diagnose names why Redis can't be used and what to check. An empty cause
// means that Redis answered, even if it refused the command.
func diagnose(err error) (cause, advice string) {
	var refused redis.Error
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var record tls.RecordHeaderError
	switch {
	case err == nil || errors.Is(err, redis.Nil):
		return "", ""
	case passwordRefused(err):
		return "credential rejected", "check redis.password (REDIS_PASSWORD)"
	case redis.IsLoadingError(err), redis.IsClusterDownError(err), redis.IsMasterDownError(err), redis.IsMaxClientsError(err):
		return "not ready", "check the state of the Redis server"
	case errors.As(err, &refused):
		return "", ""
	case errors.As(err, &authority), errors.As(err, &hostname), errors.As(err, &invalid), errors.As(err, &record):
		return "TLS failed", "check redis.tls and the certificate of the Redis server"
	}
	return "unreachable", "check redis.host, redis.port, redis.tls and the network"
}

func passwordRefused(err error) bool {
	if redis.IsAuthError(err) {
		return true
	}
	text := err.Error()
	return strings.Contains(text, "WRONGPASS") || strings.Contains(text, "NOAUTH") ||
		strings.Contains(text, "ERR invalid password") || strings.Contains(text, "without any password configured")
}

// passKey marks the context of a check, and of the commands the client itself
// sends while it opens a connection for another command.
type passKey struct{}

type hook struct{ w *watcher }

func (h hook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h hook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if ctx.Value(passKey{}) != nil {
			return next(ctx, cmd)
		}
		return h.guard(ctx, func(ctx context.Context) error { return next(ctx, cmd) })
	}
}

func (h hook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if ctx.Value(passKey{}) != nil {
			return next(ctx, cmds)
		}
		err := h.guard(ctx, func(ctx context.Context) error { return next(ctx, cmds) })
		if errors.Is(err, ErrUnavailable) {
			for _, cmd := range cmds {
				cmd.SetErr(err)
			}
		}
		return err
	}
}

func (h hook) guard(ctx context.Context, send func(context.Context) error) error {
	if h.w.down.Load() {
		return &unavailableError{}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := send(context.WithValue(ctx, passKey{}, true))
	if errors.Is(err, context.Canceled) {
		return err
	}
	if cause, _ := diagnose(err); cause != "" {
		h.w.lost()
		return &unavailableError{cause: err}
	}
	return err
}

// debugLogger sends the client's own lines, which repeat on every attempt, to
// the debug log.
type debugLogger struct{}

func (debugLogger) Printf(_ context.Context, format string, args ...any) {
	if logging.Enabled(slog.LevelDebug) {
		logging.Debugf("redis client: %s", utils.RedactSecrets(fmt.Sprintf(format, args...)))
	}
}
