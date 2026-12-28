package httpserver

import (
	"bufio"
	"bytes"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
)

const getHealth = "GET /healthz HTTP/1.1\r\nHost: x\r\n\r\n"

func TestRecoveryAndSecurityHeadersComeFirst(t *testing.T) {
	app := New(Options{})
	app.Post("/api/incidents", func(*fiber.Ctx) error { panic("handler failed") })
	for _, body := range []string{"{}", strings.Repeat("[", 100)} {
		resp, _ := post(t, app, "/api/incidents", []byte(body))
		if resp.StatusCode < 400 || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%.3s: status %d, X-Content-Type-Options %q", body, resp.StatusCode, resp.Header.Get("X-Content-Type-Options"))
		}
	}
}

// A sender over the limit gets the answer, whether or not it waits for one
// before sending everything, and what it sent is never taken for a request.
func TestOversizeSenderSeesTheAnswer(t *testing.T) {
	handled := make(chan string, 10)
	app := newApp(Options{}, newBudgets())
	app.All("/*", func(c *fiber.Ctx) error { handled <- c.Path(); return c.SendStatus(200) })
	address := serve(t, app, 100, 10)
	inner := "POST /inner HTTP/1.1\r\nHost: x\r\n\r\n"
	chunk := strings.Repeat("a", 0x10000)
	for name, request := range map[string]string{
		"announced only":  "POST /api/incidents HTTP/1.1\r\nHost: x\r\nContent-Length: 9999999\r\n\r\n{",
		"sent in full":    "POST /api/incidents HTTP/1.1\r\nHost: x\r\nContent-Length: 6000000\r\n\r\n" + strings.Repeat("a", 6_000_000),
		"chunked":         "POST /api/incidents HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n" + strings.Repeat("10000\r\n"+chunk+"\r\n", 20) + "0\r\n\r\n",
		"holds a request": "POST /healthz HTTP/1.1\r\nHost: x\r\nContent-Length: 5000\r\n\r\n" + inner,
	} {
		c := dial(t, address)
		// The server drops the rest of a request only for a short time. On a busy
		// machine it closes before all is sent, and the answer is there all the same.
		if _, err := c.Write([]byte(request)); err != nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
			t.Fatalf("%s: %v", name, err)
		}
		if status, _, _ := c.answer(); status != 413 {
			t.Errorf("%s: %d, want 413", name, status)
		}
		_ = c.Conn.(*net.TCPConn).CloseWrite()
		c.closedByServer()
	}
	select {
	case path := <-handled:
		t.Errorf("%s was handled", path)
	default:
	}
}

// Bodies read in full leave the connection ready for the next request.
func TestConnectionIsReusedAfterACompleteBody(t *testing.T) {
	address := serve(t, echoApp(Options{}, newBudgets()), 100, 10)
	c := dial(t, address)
	c.send("%s", "POST /api/incidents HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n"+
		"POST /api/incidents HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\n\r\nworld"+
		"POST /api/incidents HTTP/1.1\r\nHost: x\r\nContent-Length: 40\r\n\r\n"+strings.Repeat("[", 40)+getHealth)
	for _, want := range []struct {
		status int
		body   string
	}{{200, "hello"}, {200, "world"}, {400, ""}, {200, ""}} {
		if status, _, body := c.answer(); status != want.status || want.body != "" && body != want.body {
			t.Fatalf("answer %d %q, want %d %q", status, body, want.status, want.body)
		}
	}
	c.send("POST /api/incidents HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\nContent-Length: 5\r\n\r\n")
	if line, _ := c.in.ReadString('\n'); !strings.Contains(line, "100") {
		t.Fatalf("got %q, want 100 Continue", line)
	}
	_, _ = c.in.ReadString('\n')
	c.send("again")
	if status, _, body := c.answer(); status != 200 || body != "again" {
		t.Errorf("after 100 Continue: %d %q", status, body)
	}
}

func TestLongHeadersAreRefused(t *testing.T) {
	address := serve(t, echoApp(Options{}, newBudgets()), 100, 10)
	c := dial(t, address).send("GET / HTTP/1.1\r\nHost: x\r\nX-A: %s\r\n\r\n", strings.Repeat("a", maxHeaderBytes))
	if status, _, _ := c.answer(); status != fiber.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("status %d, want 431", status)
	}
}

// clock is a time tests move by hand.
type clock struct{ offset atomic.Int64 }

func (c *clock) now() time.Time               { return time.Now().Add(time.Duration(c.offset.Load())) }
func (c *clock) advance(passed time.Duration) { c.offset.Add(int64(passed)) }

// At the connection limit a new client takes the place of the one that has
// waited longest with no request, an unfinished one, or between requests.
func TestNewConnectionReplacesTheOldestWaitingOne(t *testing.T) {
	var time clock
	address := serveAt(t, echoApp(Options{}, newBudgets()), 3, 1, time.now)
	unfinished := dial(t, address).send("POST /api/incidents HTTP/1.1\r\nHost: x\r\nX-A: ")
	upload := dial(t, address).send("POST /api/incidents HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\n\r\nhe")
	idle := dial(t, address).send(getHealth)
	if status, _, _ := idle.answer(); status != 200 {
		t.Fatalf("status %d", status)
	}
	// A client that has just connected is left alone, the new one is told to
	// come back.
	if status, _, _ := dial(t, address).send("GET / HTTP/1.1\r\nHost: x\r\n\r\n").answer(); status != 503 {
		t.Fatalf("with only fresh connections a new client answered %d, want 503", status)
	}
	for _, oldest := range []*client{unfinished, upload, idle} {
		time.advance(2 * stalledAfter)
		if status, _, _ := dial(t, address).send("GET / HTTP/1.1\r\nHost: x\r\n\r\n").answer(); status != 200 {
			t.Fatalf("a new client answered %d, want 200", status)
		}
		oldest.closedByServer()
	}
}

// When every connection is busy, health probes are still answered, others are
// told to come back, and a connection that sends nothing can't block that.
func TestHealthIsAnsweredWhileEveryConnectionIsBusy(t *testing.T) {
	const limit, overflow = 2, 3
	app := newApp(Options{}, newBudgets())
	entered, release := make(chan struct{}), make(chan struct{})
	app.Post("/api/incidents", func(c *fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendStatus(201)
	})
	address := serve(t, app, limit, overflow)
	alert := "POST /api/incidents HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}"
	var busy []*client
	for range limit {
		busy = append(busy, dial(t, address).send("%s", alert))
		<-entered
	}
	for range 3 * overflow {
		dial(t, address) // says nothing
	}
	for request, want := range map[string]int{
		getHealth: 200,
		"GET /healthz?probe=1 HTTP/1.1\r\nHost: x\r\nUser-Agent: kube-probe/1.33\r\nConnection: close\r\n\r\n": 200,
		alert:                               503,
		"GET / HTTP/1.1\r\nHost: x\r\n\r\n": 503,
	} {
		status, header, body := dial(t, address).send("%s", request).answer()
		if status != want || want == 200 && body != overflowBody || want == 503 && header.Get("Retry-After") != "1" {
			t.Errorf("%.24q: %d %q, want %d", request, status, body, want)
		}
	}
	for range busy {
		release <- struct{}{}
	}
	for _, c := range busy {
		if status, _, _ := c.answer(); status != 201 {
			t.Errorf("a request in progress answered %d, want 201", status)
		}
	}
}

// deadlineConn records the write deadline of every write and can block one.
type deadlineConn struct {
	net.Conn
	mu        sync.Mutex
	deadlines []time.Time
	sizes     []int
	blocked   chan struct{}
	closed    chan struct{}
	once      sync.Once
}

func (c *deadlineConn) SetWriteDeadline(at time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadlines = append(c.deadlines, at)
	return nil
}

func (c *deadlineConn) Write(p []byte) (int, error) {
	if c.blocked != nil {
		close(c.blocked)
		<-c.closed
		return 0, net.ErrClosed
	}
	c.sizes = append(c.sizes, len(p))
	return len(p), nil
}

func (c *deadlineConn) Close() error {
	c.once.Do(func() {
		if c.closed != nil {
			close(c.closed)
		}
	})
	return nil
}

// Each piece of an answer has its own deadline, so only a reader that stops
// reading is cut off, never a long answer or an open event stream.
func TestEveryWriteHasItsOwnDeadline(t *testing.T) {
	raw := &deadlineConn{closed: make(chan struct{})}
	conn := limitConnections(nil, 1, 1).admit(raw)
	start := time.Now()
	if n, err := conn.Write(make([]byte, 2*writePiece+1)); err != nil || n != 2*writePiece+1 {
		t.Fatalf("wrote %d, %v", n, err)
	}
	if len(raw.sizes) != 3 || len(raw.deadlines) != 3 {
		t.Fatalf("pieces %v with %d deadlines, want 3 of each", raw.sizes, len(raw.deadlines))
	}
	// A slow link takes a larger one too late.
	if raw.sizes[0] > 16<<10 {
		t.Errorf("%d bytes have to be taken within one deadline", raw.sizes[0])
	}
	for _, at := range raw.deadlines {
		if at.Before(start.Add(writeTimeout)) {
			t.Errorf("deadline %s after the start, want at least %s", at.Sub(start), writeTimeout)
		}
	}
	// A handler's own, shorter deadline stays in force until it clears it.
	own := start.Add(time.Second)
	_ = conn.SetWriteDeadline(own)
	_, _ = conn.Write([]byte("a"))
	if last := raw.deadlines[len(raw.deadlines)-1]; !last.Equal(own) {
		t.Errorf("a write replaced the handler's deadline with %s", last)
	}
	_ = conn.SetWriteDeadline(time.Time{})
	_, _ = conn.Write([]byte("a"))
	if last := raw.deadlines[len(raw.deadlines)-1]; !last.After(own) {
		t.Errorf("no deadline after the handler cleared its own")
	}
}

// A connection closed to make room is reset, so the kernel does not keep what
// its client never took.
func TestStalledConnectionIsDroppedNotDrained(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	stalled := dial(t, listener.Addr().String())
	raw, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	closeLater(limitConnections(nil, 1, 1).admit(raw))
	if _, err := stalled.in.ReadByte(); !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("the client read %v, want a reset", err)
	}
}

// A client that takes none of its answer gives way when the server is full.
func TestStalledReaderGivesWay(t *testing.T) {
	listener := limitConnections(nil, 1, 1)
	var time clock
	listener.now = time.now
	raw := &deadlineConn{closed: make(chan struct{}), blocked: make(chan struct{})}
	conn := listener.admit(raw)
	conn.requestReceived()
	wrote := make(chan error, 1)
	go func() { _, err := conn.Write([]byte("answer")); wrote <- err }()
	<-raw.blocked
	if listener.admit(&deadlineConn{}) != nil {
		t.Fatal("a write that just started was cut off")
	}
	time.advance(2 * stalledAfter)
	if listener.admit(&deadlineConn{}) == nil {
		t.Fatal("a stalled reader keeps its place")
	}
	if err := <-wrote; err == nil {
		t.Error("the stalled write did not end")
	}
	_ = conn.Close()
	if open := len(listener.conns); open != 1 {
		t.Errorf("%d connections counted, want 1", open)
	}
}

// An event stream goes on after the time to send a request has passed.
func TestEventStreamOutlivesTheRequestTimeouts(t *testing.T) {
	app := newApp(Options{}, newBudgets())
	next := make(chan string)
	app.Get("/api/events", func(c *fiber.Ctx) error {
		conn := c.Context().Conn()
		c.Set(fiber.HeaderContentType, "text/event-stream")
		c.Context().SetBodyStreamWriter(func(w *bufio.Writer) {
			for event := range next {
				// The time to read a request is over from here on.
				_ = conn.SetReadDeadline(time.Now().Add(-time.Minute))
				if _, err := w.WriteString(event + "\n"); err != nil || w.Flush() != nil {
					return
				}
			}
		})
		return nil
	})
	c := dial(t, serve(t, app, 10, 1)).send("GET /api/events HTTP/1.1\r\nHost: x\r\n\r\n")
	resp := make(chan *http.Response, 1)
	go func() {
		answer, err := http.ReadResponse(c.in, nil)
		if err != nil {
			t.Error(err)
		}
		resp <- answer
	}()
	next <- "one"
	stream := <-resp
	if stream == nil {
		t.FailNow()
	}
	lines := bufio.NewScanner(stream.Body)
	for _, want := range []string{"one", "two", "three"} {
		if want != "one" {
			next <- want
		}
		if !lines.Scan() || lines.Text() != want {
			t.Fatalf("got %q %v, want %q", lines.Text(), lines.Err(), want)
		}
	}
	close(next)
}

type panickingConn struct {
	net.Conn
	closed chan struct{}
}

func (*panickingConn) SetDeadline(time.Time) error { panic("secret of the client") }
func (c *panickingConn) Close() error              { close(c.closed); return nil }

// A panic while a connection past the limit is answered frees its place.
func TestOverflowPlaceIsFreedAfterAPanic(t *testing.T) {
	var out lockedBuffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })

	listener := limitConnections(nil, 1, 1)
	for range 3 {
		conn := &panickingConn{closed: make(chan struct{})}
		listener.answerOverflow(conn)
		select {
		case <-conn.closed:
		case <-time.After(hangGuard):
			t.Fatal("the connection was not closed")
		}
		listener.mu.Lock()
		left := listener.overflow.Len()
		listener.mu.Unlock()
		if left != 0 {
			t.Fatalf("%d places held after the panic, want 0", left)
		}
	}
	if strings.Contains(out.String(), "secret of the client") {
		t.Fatalf("the log holds the text of the panic: %q", out.String())
	}
}

type lockedBuffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}
