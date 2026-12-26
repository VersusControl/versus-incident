package httpserver

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
)

// hangGuard only ends a test that is stuck; no test passes or fails by it.
const hangGuard = 60 * time.Second

func gzipBytes(t testing.TB, plain []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	if _, err := zw.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// post sends one request through the app without a network connection.
func post(t testing.TB, app *fiber.App, path string, body []byte, header ...string) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(header); i += 2 {
		if header[i] == "Content-Type" {
			req.Header.Set(header[i], header[i+1])
			continue
		}
		req.Header.Add(header[i], header[i+1])
	}
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(answer)
}

// requestConn is a connection that brings one request and keeps the answer.
type requestConn struct {
	net.Conn // none: a call that is not below panics
	request  *bytes.Reader
	answer   bytes.Buffer
}

func (c *requestConn) Read(p []byte) (int, error)       { return c.request.Read(p) }
func (c *requestConn) Write(p []byte) (int, error)      { return c.answer.Write(p) }
func (c *requestConn) Close() error                     { return nil }
func (c *requestConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *requestConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *requestConn) SetDeadline(time.Time) error      { return nil }
func (c *requestConn) SetReadDeadline(time.Time) error  { return nil }
func (c *requestConn) SetWriteDeadline(time.Time) error { return nil }

// allocatedFor sends a gzip body and returns the answer and the memory that the
// server took for it. app.Test would add several copies of the request.
func allocatedFor(t *testing.T, app *fiber.App, method, path string, packed []byte) (int, string, uint64) {
	t.Helper()
	app.Handler() // makes the routes ready
	request := fmt.Appendf(nil, "%s %s HTTP/1.1\r\nHost: example.com\r\nContent-Type: application/json\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", method, path, len(packed))
	conn := &requestConn{request: bytes.NewReader(append(request, packed...))}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := app.Server().ServeConn(conn)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(&conn.answer), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(answer), after.TotalAlloc - before.TotalAlloc
}

// serve runs the app on a real listener and returns its address.
func serve(t testing.TB, app *fiber.App, connections, overflow int) string {
	t.Helper()
	return serveAt(t, app, connections, overflow, time.Now)
}

func serveAt(t testing.TB, app *fiber.App, connections, overflow int, now func() time.Time) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	limited := limitConnections(listener, connections, overflow)
	limited.now = now
	go func() { served <- app.Listener(limited) }()
	t.Cleanup(func() {
		if err := app.ShutdownWithTimeout(hangGuard); err != nil {
			t.Error(err)
		}
		if err := <-served; err != nil {
			t.Error(err)
		}
	})
	return listener.Addr().String()
}

// client is one raw connection.
type client struct {
	t testing.TB
	net.Conn
	in *bufio.Reader
}

func dial(t testing.TB, address string) *client {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(hangGuard))
	return &client{t: t, Conn: conn, in: bufio.NewReader(conn)}
}

func (c *client) send(format string, args ...any) *client {
	c.t.Helper()
	if _, err := fmt.Fprintf(c.Conn, format, args...); err != nil {
		c.t.Fatal(err)
	}
	return c
}

func (c *client) answer() (int, http.Header, string) {
	c.t.Helper()
	status, header, body, _ := c.lastAnswer()
	return status, header, body
}

// lastAnswer is answer that also reports whether the server announced that it
// closes the connection.
func (c *client) lastAnswer() (status int, header http.Header, text string, last bool) {
	c.t.Helper()
	resp, err := http.ReadResponse(c.in, nil)
	if err != nil {
		c.t.Fatalf("no answer: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(body), resp.Close
}

// closedByServer waits until the server closes the connection.
func (c *client) closedByServer() {
	c.t.Helper()
	if _, err := c.in.ReadByte(); err == nil {
		c.t.Fatal("the server sent more instead of closing the connection")
	} else if network, ok := err.(net.Error); ok && network.Timeout() {
		c.t.Fatal("the server kept the connection open")
	}
}

func eventually(t testing.TB, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(hangGuard)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
		time.Sleep(time.Millisecond) // testlint:allow polling an event under a hang guard
	}
}
