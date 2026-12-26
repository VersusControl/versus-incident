package httpserver

import (
	"bufio"
	"net"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"
)

// serveShared runs the app the way the binaries do, on the given listener.
func serveShared(t *testing.T, app *fiber.App, listener net.Listener) {
	t.Helper()
	served := make(chan error, 1)
	go func() { served <- Serve(app, listener) }()
	t.Cleanup(func() {
		if err := app.ShutdownWithTimeout(hangGuard); err != nil {
			t.Error(err)
		}
		if err := <-served; err != nil {
			t.Error(err)
		}
	})
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return listener
}

// Serve counts the connections and bounds what the kernel holds for each.
func TestServedConnectionsAreLimited(t *testing.T) {
	app := New(Options{})
	app.Get("/", func(c *fiber.Ctx) error {
		conn, ok := c.Context().Conn().(*limitedConn)
		if !ok {
			t.Error("the connection is not counted")
			return nil
		}
		if limit, overflow := conn.listener.max, conn.listener.overflowMax; limit != maxConnections || overflow != maxOverflow {
			t.Errorf("%d connections and %d past them, want %d and %d", limit, overflow, maxConnections, maxOverflow)
		}
		raw, err := conn.Conn.(*net.TCPConn).SyscallConn()
		if err != nil {
			t.Error(err)
			return nil
		}
		for name, option := range map[string]int{"receive": syscall.SO_RCVBUF, "send": syscall.SO_SNDBUF} {
			size := 0
			_ = raw.Control(func(fd uintptr) { size, err = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, option) })
			if name == "receive" && runtime.GOOS != "linux" {
				continue // macOS goes on to grow it
			}
			// Linux doubles the value it is given.
			if err != nil || size > 2*socketBuffer {
				t.Errorf("the %s buffer has %d bytes (%v), want at most %d", name, size, err, 2*socketBuffer)
			}
		}
		return nil
	})
	listener := listen(t)
	serveShared(t, app, listener)
	if status, _, _ := dial(t, listener.Addr().String()).send("GET / HTTP/1.1\r\nHost: x\r\n\r\n").answer(); status != 200 {
		t.Errorf("status %d", status)
	}
}

// failingListener returns errors before it accepts connections.
type failingListener struct {
	net.Listener
	errors chan error
}

func (l *failingListener) Accept() (net.Conn, error) {
	select {
	case err := <-l.errors:
		return nil, err
	default:
		return l.Listener.Accept()
	}
}

// No error of accept ends the server but its own shutdown.
func TestAcceptErrorsDoNotStopTheServer(t *testing.T) {
	listener := &failingListener{Listener: listen(t), errors: make(chan error, 20)}
	for _, number := range []syscall.Errno{syscall.EMFILE, syscall.ENFILE, syscall.ECONNABORTED, syscall.ENOBUFS, syscall.ENOMEM, syscall.EPROTO, syscall.EPERM, syscall.ENETDOWN, syscall.EINVAL} {
		listener.errors <- &net.OpError{Op: "accept", Net: "tcp", Err: number}
	}
	serveShared(t, New(Options{}), listener)
	if status, _, _ := dial(t, listener.Addr().String()).send(getHealth).answer(); status != 404 {
		t.Errorf("status %d, want an answer from the app", status)
	}
}

// readDeadlines records the read deadlines the server sets.
type readDeadlines struct {
	net.Conn
	last atomic.Int64
}

func (c *readDeadlines) SetReadDeadline(at time.Time) error {
	c.last.Store(at.UnixNano())
	return c.Conn.SetReadDeadline(at)
}

type recordingListener struct{ net.Listener }

func (l *recordingListener) Accept() (net.Conn, error) {
	raw, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &readDeadlines{Conn: raw}, nil
}

// Signed-in users get the time a large upload needs on a slow link. Anyone else
// has the usual time.
func TestSignedInUploadsHaveMoreTime(t *testing.T) {
	app := New(Options{SignedIn: signedInByHeader})
	allowed := make(chan time.Duration, 1)
	app.Post("/api/agent/runbooks", func(c *fiber.Ctx) error {
		conn := c.Context().Conn().(*limitedConn).Conn.(*readDeadlines)
		allowed <- time.Until(time.Unix(0, conn.last.Load()))
		return nil
	})
	listener := &recordingListener{listen(t)}
	serveShared(t, app, listener)
	for header, signedIn := range map[string]bool{"X-Test-Session: yes\r\n": true, "": false} {
		c := dial(t, listener.Addr().String())
		if status, _, _ := c.send("%s", "POST /api/agent/runbooks HTTP/1.1\r\nHost: x\r\n"+header+"Content-Length: 2\r\n\r\n{}").answer(); status != 200 {
			t.Fatalf("status %d", status)
		}
		if left := <-allowed; left > uploadBodyTimeout || (left > bodyTimeout) != signedIn {
			t.Errorf("signed in %t: the body may take %s", signedIn, left)
		}
	}
}

// A request in progress keeps its connection however long it takes.
func TestBusyConnectionIsNotReplaced(t *testing.T) {
	app := newApp(Options{}, newBudgets())
	entered, release := make(chan struct{}), make(chan struct{})
	app.Post("/api/incidents", func(c *fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendStatus(201)
	})
	var time clock
	address := serveAt(t, app, 1, 1, time.now)
	busy := dial(t, address).send("POST /api/incidents HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}")
	<-entered
	time.advance(100 * stalledAfter)
	if status, _, _ := dial(t, address).send("GET / HTTP/1.1\r\nHost: x\r\n\r\n").answer(); status != 503 {
		t.Errorf("a new client answered %d, want 503", status)
	}
	release <- struct{}{}
	if status, _, _ := busy.answer(); status != 201 {
		t.Errorf("the request in progress answered %d, want 201", status)
	}
}

// A request whose connection was closed to make room is not handled: its client
// got no answer and sends it again.
func TestReplacedConnectionIsNotHandled(t *testing.T) {
	handled := make(chan struct{}, 1)
	app := newApp(Options{SignedIn: func(c *fiber.Ctx) bool {
		// The last moment before the body is read.
		conn := c.Context().Conn().(*limitedConn)
		if !conn.evict(conn.waiting.Load()) {
			t.Error("a connection waiting for its request can't be replaced")
		}
		return true
	}}, newBudgets())
	app.Post("/api/agent/runbooks", func(c *fiber.Ctx) error { handled <- struct{}{}; return nil })
	c := dial(t, serve(t, app, 10, 1)).send("POST /api/agent/runbooks HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}")
	if status, _, _ := c.answer(); status != 503 {
		t.Errorf("status %d, want 503", status)
	}
	c.closedByServer()
	if len(handled) != 0 {
		t.Error("the request was handled")
	}

	// A connection that went on to a request in the meantime stays.
	conn := limitConnections(nil, 1, 1).admit(&deadlineConn{})
	since := conn.waiting.Load()
	if !conn.requestReceived() || conn.evict(since) {
		t.Error("a busy connection was replaced")
	}
}

// A streamed answer goes on after the handler, without the request body.
func TestStreamedAnswerDoesNotHoldTheBody(t *testing.T) {
	app := newApp(Options{}, newBudgets())
	left, returned := make(chan int, 1), make(chan struct{})
	app.Post("/api/incidents", func(c *fiber.Ctx) error {
		request := &c.Context().Request
		c.Context().SetBodyStreamWriter(func(w *bufio.Writer) {
			<-returned
			left <- len(request.Body())
		})
		return nil
	})
	handler := app.Server().Handler
	app.Server().Handler = func(ctx *fasthttp.RequestCtx) {
		handler(ctx)
		close(returned)
	}
	post(t, app, "/api/incidents", []byte(`{"a":1}`))
	if size := <-left; size != 0 {
		t.Errorf("%d bytes of the body are still held", size)
	}
}

// Fiber accepts a path without its leading slash, so the limits do too.
func TestSNSPathWithoutLeadingSlash(t *testing.T) {
	for _, path := range []string{"sns", "/sns", "SNS/"} {
		app := newApp(Options{SNSPath: path}, newBudgets())
		app.Post(path, func(c *fiber.Ctx) error { return c.SendStatus(200) })
		if resp, _ := post(t, app, "/sns", make([]byte, 300<<10)); resp.StatusCode != 200 {
			t.Errorf("with the path %q a 300 KiB message answered %d, want 200", path, resp.StatusCode)
		}
	}
}
