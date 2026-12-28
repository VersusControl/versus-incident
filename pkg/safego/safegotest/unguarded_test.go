package safegotest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The HTTP server recovers a panic only in the goroutine of a request, so
// every other goroutine, timer and stream writer has to guard itself.
func TestNoUnguardedWork(t *testing.T) {
	found, err := Unguarded("../../..",
		// The guard itself.
		"pkg/safego/safego.go",
		// A test tool, not part of the server.
		"tests/fakekube/cmd/main.go",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Fatalf("a panic here ends the process:\n%s", strings.Join(found, "\n"))
	}
}

// A panic between a lock and its unlock would leave it held.
func TestNoLockHeldAfterAPanic(t *testing.T) {
	found, err := HeldLocks("../../..",
		// A test tool, not part of the server.
		"tests/fakekube/server.go", "tests/fakekube/store.go",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Fatalf("a panic here stops everyone who needs the lock:\n%s", strings.Join(found, "\n"))
	}
}

func write(t *testing.T, source string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "p.go"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestUnguardedFindsEachForm(t *testing.T) {
	tests := []struct {
		name, line string
		found      bool
	}{
		{"goroutine", `go func() { work() }()`, true},
		{"named goroutine", `go work()`, true},
		{"guard after the work", `go func() { work(); defer safego.Recover("w") }()`, true},
		{"timer", `time.AfterFunc(1, func() { work() })`, true},
		{"stream", `c.Context().SetBodyStreamWriter(func(w *bufio.Writer) {})`, true},
		{"timer of a clock", `clock.AfterFunc(1, func() { work() })`, true},
		{"timer of a named function", `time.AfterFunc(1, work)`, true},
		{"timer of a method value", `context.AfterFunc(ctx, s.stop)`, true},
		{"timer of a renamed import", `clocks.AfterFunc(1, func() { work() })`, true},
		{"group", `g.Go(func() error { return work() })`, true},
		{"group with a limit", `g.TryGo(work)`, true},
		{"deferred call that does not recover", `go func() { defer safego.Do("w", work) ; work() }()`, true},
		{"other package named like the guard", `go other.Go("w", work)`, true},
		{"exception without a reason", "// safego:allow\n\tgo work()", true},
		{"exception for another line", "go work() // safego:allow it only counts\n\tx()\n\tgo work()", true},
		{"guarded goroutine", `safego.Go("w", func() { work() })`, false},
		{"guarded literal", `go func() { defer safego.Recover("w"); work() }()`, false},
		{"guarded loop", `go safego.Loop(ctx, "w", work)`, false},
		{"guarded timer", `context.AfterFunc(ctx, func() { safego.Do("w", work) })`, false},
		{"cancel", `context.AfterFunc(ctx, cancel)`, false},
		{"cancel under another name", `stop := cancel; context.AfterFunc(ctx, stop)`, false},
		{"cancel with a cause", `clock.AfterFunc(1, func() { cancel(err) })`, false},
		{"close method value", `context.AfterFunc(ctx, conn.Close)`, false},
		{"guard under another name", `go func() { defer guard.Recover("w"); work() }()`, false},
		{"guarded group", `g.Go(func() error { return safego.Call("w", work) })`, false},
		{"group that recovers", `g.Go(func() (err error) { defer safego.Catch("w", &err); return work() })`, false},
		{"exception", "// safego:allow it only counts\n\tgo work()", false},
		{"exception on the line", "go work() // safego:allow it only counts", false},
		{"close", `context.AfterFunc(ctx, func() { _ = conn.Close() })`, false},
		{"guarded stream", `c.Context().SetBodyStreamWriter(safego.Stream("w", func(w *bufio.Writer) {}))`, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			found, err := Unguarded(write(t, `package p

import (
	"context"
	"time"
	clocks "time"

	"github.com/VersusControl/versus-incident/pkg/safego"
	guard "github.com/VersusControl/versus-incident/pkg/safego"
)

func f(ctx context.Context, cancel context.CancelFunc) {
	`+test.line+`
}
`))
			if err != nil {
				t.Fatal(err)
			}
			if (len(found) > 0) != test.found {
				t.Fatalf("%s: found %q, want found=%v", test.line, found, test.found)
			}
		})
	}
}

func TestHeldLocksFindsEachForm(t *testing.T) {
	tests := []struct {
		name, body string
		found      bool
	}{
		{"call", `mu.Lock(); s.load(); mu.Unlock()`, true},
		{"read lock", `mu.RLock(); s.load(); mu.RUnlock()`, true},
		{"call after a branch that returned", `mu.Lock(); if done { mu.Unlock(); return }; s.load(); mu.Unlock()`, true},
		{"call in a branch", `mu.Lock(); if done { s.load() }; mu.Unlock()`, true},
		{"call in a condition", `mu.Lock(); if s.load() { n++ }; mu.Unlock()`, true},
		{"lock taken in a branch", `if mu != nil { mu.Lock() }; s.load(); if mu != nil { mu.Unlock() }`, true},
		{"lock in a case", `switch n { case 1: mu.Lock(); s.load(); mu.Unlock() }`, true},
		{"lock in a function literal", `g(func() { mu.Lock(); s.load(); mu.Unlock() })`, true},
		{"never released", `mu.Lock(); s.load()`, true},
		{"defer of another lock", `mu.Lock(); defer other.Unlock(); s.load(); mu.Unlock()`, true},
		{"defer of the read unlock", `mu.Lock(); defer mu.RUnlock(); s.load(); mu.Unlock()`, true},
		{"local function that calls one", `mu.Lock(); risky(); mu.Unlock()`, true},
		{"explicit panic", `mu.Lock(); panic("no")`, true},
		{"exception without a reason", "mu.Lock() // safego:allow\n s.load(); mu.Unlock()", true},
		{"deferred", `mu.Lock(); defer mu.Unlock(); s.load()`, false},
		{"deferred in a literal", `mu.Lock(); defer func() { n--; mu.Unlock() }(); s.load()`, false},
		{"call after the unlock", `mu.Lock(); n++; mu.Unlock(); s.load()`, false},
		{"call after the unlock in a branch", `mu.Lock(); if done { mu.Unlock(); s.load(); return }; mu.Unlock()`, false},
		{"released in both branches", `mu.Lock(); if done { mu.Unlock() } else { mu.Unlock() }; s.load()`, false},
		{"harmless calls", `mu.Lock(); m[strings.ToLower(k)] = append(m[k], len(k)); at = time.Now().Add(1); mu.Unlock()`, false},
		{"harmless local function", `mu.Lock(); count(); mu.Unlock()`, false},
		{"work started elsewhere", `mu.Lock(); safego.Go("w", func() { s.load() }); go s.load(); mu.Unlock()`, false},
		{"function literal kept for later", `mu.Lock(); later = func() { s.load() }; mu.Unlock()`, false},
		{"exception", "// safego:allow load can't fail here\n mu.Lock(); s.load(); mu.Unlock()", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			found, err := HeldLocks(write(t, `package p

import (
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/safego"
)

func count() { n++; count() }

func risky() { s.load() }

func f() {
	`+test.body+`
}
`))
			if err != nil {
				t.Fatal(err)
			}
			if (len(found) > 0) != test.found {
				t.Fatalf("%s: found %q, want found=%v", test.body, found, test.found)
			}
		})
	}
}
