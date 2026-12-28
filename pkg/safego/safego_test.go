package safego

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

type logged struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *logged) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

func captureLog(t *testing.T) *logged {
	t.Helper()
	out, previous := &logged{}, log.Writer()
	log.SetOutput(out)
	t.Cleanup(func() { log.SetOutput(previous) })
	return out
}

func panicWith(value any) { panic(value) }

// A repeated panic is one log line with the place it happened, and never with
// the text it was made of, which may come from a request.
func TestPanicIsLoggedOnceWithoutItsText(t *testing.T) {
	out := captureLog(t)
	for range 3 {
		if err := Call("reading an alert", func() error { panicWith("content of the alert"); return nil }); !errors.Is(err, ErrPanic) {
			t.Fatalf("err = %v, want ErrPanic", err)
		}
	}
	text := out.String()
	if strings.Count(text, "ERROR reading an alert stopped on an internal error (string)") != 1 {
		t.Fatalf("log = %q, want one line", text)
	}
	if !strings.Contains(text, "panicWith") || strings.Contains(text, "content of the alert") {
		t.Fatalf("log = %q, want the stack and not the text", text)
	}

	var missing map[string]int
	_ = Call("counting", func() error { missing["a"] = 1; return nil })
	if !strings.Contains(out.String(), "assignment to entry in nil map") {
		t.Fatalf("log = %q, want the text of a runtime error", out.String())
	}
}

func panicHere()  { panic("here") }
func panicThere() { panic("there") }

// Two places of the same work that panic in turn are each logged once.
func TestPanicsOfTwoPlacesInTurnAreEachLoggedOnce(t *testing.T) {
	out := captureLog(t)
	for range 5 {
		_ = Call("alternating work", func() error { panicHere(); return nil })
		_ = Call("alternating work", func() error { panicThere(); return nil })
	}
	if got := strings.Count(out.String(), "ERROR alternating work"); got != 2 {
		t.Fatalf("%d log lines for two places, want 2:\n%s", got, out.String())
	}
}

func TestPlacesAreBounded(t *testing.T) {
	table := places{limit: 2}
	if !table.add("a") || !table.add("b") || table.add("c") || !table.add("a") {
		t.Fatal("want room for two places, and the known ones kept")
	}
	if len(table.keys) != 2 {
		t.Fatalf("%d places, want 2", len(table.keys))
	}
}

func TestCallPassesTheResultOn(t *testing.T) {
	want := errors.New("refused")
	if err := Call("work", func() error { return want }); err != want {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

// Whoever waits for guarded work is still released, and the process lives on.
func TestGoAndStreamEndAfterAPanic(t *testing.T) {
	captureLog(t)
	var done sync.WaitGroup
	done.Add(2)
	Go("goroutine work", func() { defer done.Done(); panicWith("boom") })
	AfterFunc(0, "timer work", func() { defer done.Done(); panicWith("boom") })
	done.Wait()

	Stream("stream work", func(w *bufio.Writer) { panicWith("boom") })(bufio.NewWriter(io.Discard))
	func() {
		defer Recover("deferred work")
		panicWith("boom")
	}()
}

// A loop that panics starts again after a growing pause, until it ends by
// itself or its context does.
func TestLoopStartsAgainAfterAPanic(t *testing.T) {
	captureLog(t)
	var pauses []time.Duration
	at := func(pause time.Duration) <-chan time.Time {
		pauses = append(pauses, pause)
		now := make(chan time.Time, 1)
		now <- time.Time{}
		return now
	}
	runs := 0
	runLoop(context.Background(), "loop", func() {
		if runs++; runs < 9 {
			panicWith("boom")
		}
	}, at)
	if runs != 9 {
		t.Fatalf("runs = %d, want 9", runs)
	}
	if pauses[0] != firstRestart || pauses[1] != 2*firstRestart || pauses[7] != maxRestart {
		t.Fatalf("pauses = %v, want from %s to %s", pauses, firstRestart, maxRestart)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runs = 0
	runLoop(ctx, "loop", func() { runs++; cancel(); panicWith("boom") }, at)
	if runs != 1 {
		t.Fatalf("runs after the context ended = %d, want 1", runs)
	}
}

// passOn ends its ledger, say, and lets the panic go on.
func passOn(work func()) {
	defer func() {
		if value := recover(); value != nil {
			panic(value)
		}
	}()
	work()
}

// A panic passed on by a deferred call is told apart by where it began.
func TestPanicsPassedOnAreToldApart(t *testing.T) {
	out := captureLog(t)
	for range 3 {
		_ = Call("passed on work", func() error { passOn(panicHere); return nil })
		_ = Call("passed on work", func() error { passOn(panicThere); return nil })
	}
	if got := strings.Count(out.String(), "ERROR passed on work"); got != 2 {
		t.Fatalf("%d log lines for two places, want 2:\n%s", got, out.String())
	}
}
