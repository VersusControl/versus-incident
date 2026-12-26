package httpserver

import (
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"

	"github.com/gofiber/fiber/v2"
)

func TestGoMemoryFollowsTheContainerLimit(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	limitFile := func(content string) string {
		file := filepath.Join(t.TempDir(), "limit")
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	for content, want := range map[string]int64{
		"536870912\n": 536870912, "max\n": 0, "9223372036854771712\n": 0, "": 0,
	} {
		if got := containerLimit([]string{missing, limitFile(content)}); got != want {
			t.Errorf("container limit %q gives %d, want %d", content, got, want)
		}
	}
	if got := containerLimit([]string{missing}); got != 0 {
		t.Errorf("without a container the limit is %d, want none", got)
	}

	files, before := containerLimitFiles, debug.SetMemoryLimit(-1)
	t.Cleanup(func() { containerLimitFiles = files; debug.SetMemoryLimit(before) })
	containerLimitFiles = []string{limitFile("1073741824")}
	t.Setenv("GOMEMLIMIT", "1GiB")
	limitGoMemory()
	if got := debug.SetMemoryLimit(-1); got != before {
		t.Errorf("GOMEMLIMIT was overridden: %d", got)
	}
	t.Setenv("GOMEMLIMIT", "")
	// Listening sets it, also when the address turns out to be wrong.
	if err := Listen(New(Options{}), "127.0.0.1:-1"); err == nil {
		t.Fatal("listening on an invalid port succeeded")
	}
	if got, want := debug.SetMemoryLimit(-1), int64(1073741824/100*goMemoryPercent); got != want {
		t.Errorf("the memory limit is %d, want %d", got, want)
	}
}

// More memory allows more connections, up to a limit; no size gets fewer than the
// smallest container.
func TestConnectionsFollowTheMemory(t *testing.T) {
	for mib, want := range map[int64]int{0: maxConnections, 256: minConnections, 4096: maxConnections, 1024: maxConnections} {
		if got := connectionLimit(mib << 20); got != want {
			t.Errorf("%d connections with %d MiB, want %d", got, mib, want)
		}
	}
	budgets, past := newBudgets(), int64(maxOverflow*(maxHeaderBytes+socketMemory))
	if least := budgets.small.max + budgets.large.max + budgets.objects.max + budgets.arrays.max + budgets.answers.max + past; limitedMemory < least {
		t.Errorf("%d MiB are set aside, and the budgets and the connections past the limit use %d", limitedMemory>>20, least>>20)
	}
	if few, more := connectionLimit(512<<20), connectionLimit(640<<20); few < minConnections || more <= few || more >= maxConnections {
		t.Errorf("%d connections with 512 MiB and %d with 640", few, more)
	}
}

// The server reads the size of its container when it starts to serve.
func TestServedConnectionsFollowTheContainer(t *testing.T) {
	files := containerLimitFiles
	t.Cleanup(func() { containerLimitFiles = files })
	file := filepath.Join(t.TempDir(), "limit")
	if err := os.WriteFile(file, []byte("536870912"), 0o600); err != nil {
		t.Fatal(err)
	}
	containerLimitFiles = []string{file}
	app := New(Options{})
	most := make(chan int, 1)
	app.Get("/", func(c *fiber.Ctx) error {
		most <- c.Context().Conn().(*limitedConn).listener.max
		return nil
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- Serve(app, listener) }()
	dial(t, listener.Addr().String()).send("GET / HTTP/1.1\r\n%sConnection: close\r\n\r\n", host).answer()
	if got := <-most; got != connectionLimit(512<<20) || got >= maxConnections {
		t.Errorf("%d connections in a container of 512 MiB, want %d", got, connectionLimit(512<<20))
	}
	if err := app.ShutdownWithTimeout(hangGuard); err != nil {
		t.Error(err)
	}
	if err := <-served; err != nil {
		t.Error(err)
	}
}
