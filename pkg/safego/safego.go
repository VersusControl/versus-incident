// Package safego keeps a panic in one goroutine from ending the process. The
// HTTP server recovers only in the goroutine of a request; every other
// goroutine, timer and stream writer goes through this package.
package safego

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
)

// ErrPanic is the error Call returns for a function that panicked.
var ErrPanic = errors.New("stopped on an internal error; see the log")

var warnings logging.Throttle

// Recover ends a panic and logs it with its stack. It must be deferred
// directly: defer safego.Recover("..."). what says which work stopped, as a
// constant: it also limits how often a repeating panic is logged.
func Recover(what string) {
	if value := recover(); value != nil {
		report(what, value)
	}
}

// Catch ends a panic, logs it like Recover and stores ErrPanic in err, the
// named result of the function that defers it: defer safego.Catch("...", &err).
func Catch(what string, err *error) {
	if value := recover(); value != nil {
		report(what, value)
		*err = ErrPanic
	}
}

func report(what string, value any) {
	// Two places that panic in turn are two failures, each logged once per
	// window. The table is bounded: past the limit, places share the key of
	// their work.
	where := place()
	key := what + "\x00" + where
	if !remembered.add(key) {
		key = what
	}
	warnings.Fail(slog.LevelError, key, "panic", "%s stopped on an internal error (%s); please report it with these lines:\n%s", what, Reason(value), debug.Stack())
}

// maxPlaces is how many pairs of work and place the log throttle tells apart.
const maxPlaces = 256

var remembered = places{limit: maxPlaces}

type places struct {
	mu    sync.Mutex
	limit int
	keys  map[string]struct{}
}

// add reports whether key is in the table, adding it while there is room.
func (p *places) add(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, known := p.keys[key]; known {
		return true
	}
	if len(p.keys) >= p.limit {
		return false
	}
	if p.keys == nil {
		p.keys = map[string]struct{}{}
	}
	p.keys[key] = struct{}{}
	return true
}

// Reason describes a panic without the text a caller may have built from a
// request. The errors of the Go runtime hold none.
func Reason(value any) string {
	if err, ok := value.(runtime.Error); ok {
		return err.Error()
	}
	return fmt.Sprintf("%T", value)
}

// place returns the function and line that panicked. When a deferred call
// panics while a panic runs, or passes one on, it names both, the last first.
func place() string {
	var pcs [64]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs[:])])
	panicked := false
	found := ""
	for {
		frame, more := frames.Next()
		switch {
		case frame.Function == "runtime.gopanic":
			panicked = true
		case panicked && !isRuntime(frame.Function):
			panicked = false
			if found != "" {
				found += " < "
			}
			found += fmt.Sprintf("%s:%d", frame.Function, frame.Line)
		}
		if !more {
			if found == "" {
				return "unknown"
			}
			return found
		}
	}
}

func isRuntime(function string) bool {
	return len(function) > 8 && function[:8] == "runtime."
}

// Go runs work in a new goroutine. Its own deferred calls run before the panic
// is reported, so a WaitGroup or a result channel is still served by them.
func Go(what string, work func()) {
	go func() {
		defer Recover(what)
		work()
	}()
}

// Do runs work here and reports a panic instead of passing it on.
func Do(what string, work func()) {
	defer Recover(what)
	work()
}

// Call runs work here and turns a panic into ErrPanic.
func Call(what string, work func() error) (err error) {
	defer Catch(what, &err)
	return work()
}

// AfterFunc is time.AfterFunc for work that may panic.
func AfterFunc(after time.Duration, what string, work func()) *time.Timer {
	return time.AfterFunc(after, func() { Do(what, work) })
}

// Stream guards the writer of a streamed answer, which the HTTP server runs in
// a goroutine of its own. A panic ends the answer.
func Stream(what string, write func(*bufio.Writer)) func(*bufio.Writer) {
	return func(w *bufio.Writer) { Do(what, func() { write(w) }) }
}

const (
	firstRestart = time.Second
	maxRestart   = time.Minute
)

// Loop runs a loop here until it returns or ctx ends, and starts it again
// after a panic. The pause before it grows while the loop keeps panicking.
func Loop(ctx context.Context, what string, loop func()) {
	runLoop(ctx, what, loop, time.After)
}

func runLoop(ctx context.Context, what string, loop func(), after func(time.Duration) <-chan time.Time) {
	for pause := firstRestart; ; pause = min(2*pause, maxRestart) {
		started := time.Now()
		if Call(what, func() error { loop(); return nil }) == nil || ctx.Err() != nil {
			return
		}
		if time.Since(started) > maxRestart {
			pause = firstRestart
		}
		select {
		case <-ctx.Done():
			return
		case <-after(pause):
		}
	}
}
