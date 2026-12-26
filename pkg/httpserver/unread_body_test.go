package httpserver

import (
	"net"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
)

// Whatever answers a request before its body is read, the connection ends
// there. The body holds a second request, which must never be handled.
func TestUnreadBodyIsNeverTheNextRequest(t *testing.T) {
	inner := make(chan string, 10)
	app := newApp(Options{
		AlertTokens: []string{currentToken},
		SignedIn: func(c *fiber.Ctx) bool {
			if c.Get("X-Fail") != "" {
				panic("session lookup failed")
			}
			return false
		},
	}, newBudgets())
	app.All("/inner", func(c *fiber.Ctx) error { inner <- c.Path(); return c.SendStatus(200) })
	address := serve(t, app, 100, 10)

	hidden := "GET /inner HTTP/1.1\r\nHost: x\r\n\r\n"
	padded := hidden + strings.Repeat(" ", noBodyBytes)
	length := "Content-Length: 1058\r\n\r\n" + padded
	chunked := "Transfer-Encoding: chunked\r\n\r\n422\r\n" + padded + "\r\n0\r\n\r\n"
	for name, test := range map[string]struct {
		request string
		want    int
	}{
		"unknown method":               {"QUERY / HTTP/1.1\r\nHost: x\r\n" + length, 400},
		"unknown method, chunked":      {"QUERY / HTTP/1.1\r\nHost: x\r\n" + chunked, 400},
		"unknown method, waits":        {"QUERY / HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\n" + length, 400},
		"panic before the body":        {"POST /api/agent/runbooks HTTP/1.1\r\nHost: x\r\nX-Fail: 1\r\n" + length, 500},
		"no alert token":               {"POST /api/incidents HTTP/1.1\r\nHost: x\r\n" + length, 401},
		"no alert token, chunked":      {"POST /api/incidents HTTP/1.1\r\nHost: x\r\n" + chunked, 401},
		"no alert token, waits":        {"POST /api/incidents HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\n" + length, 401},
		"GET":                          {"GET / HTTP/1.1\r\nHost: x\r\n" + length, 413},
		"GET, chunked":                 {"GET / HTTP/1.1\r\nHost: x\r\n" + chunked, 413},
		"OPTIONS":                      {"OPTIONS / HTTP/1.1\r\nHost: x\r\n" + length, 413},
		"no such route":                {"POST /nowhere HTTP/1.1\r\nHost: x\r\n" + length, 413},
		"unsupported compression":      {"POST /api/x HTTP/1.1\r\nHost: x\r\nContent-Encoding: br\r\n" + length, 415},
		"HTTP/1.0 that asks to go on":  {"QUERY / HTTP/1.0\r\nHost: x\r\nConnection: keep-alive\r\n" + length, 400},
		"length and chunked, together": {"QUERY / HTTP/1.1\r\nHost: x\r\nContent-Length: 3\r\n" + chunked, 400},
	} {
		c := dial(t, address).send("%s", test.request)
		if strings.Contains(test.request, "Expect") {
			if status, _, _ := c.answer(); status != 100 {
				t.Errorf("%s: %d, want 100 first", name, status)
			}
		}
		status, _, _, last := c.lastAnswer()
		if status != test.want {
			t.Errorf("%s: %d, want %d", name, status, test.want)
		}
		if !last {
			t.Errorf("%s: the client is not told that the connection ends", name)
		}
		_ = c.Conn.(*net.TCPConn).CloseWrite()
		c.closedByServer()
	}
	// It is no different after a request on the connection that was read.
	c := dial(t, address).send("%s", "POST /nowhere HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}")
	if status, _, _ := c.answer(); status != 404 {
		t.Fatalf("a request that was read answered %d, want 404", status)
	}
	if status, _, _, last := c.send("%s", "QUERY / HTTP/1.1\r\nHost: x\r\n"+length).lastAnswer(); status != 400 || !last {
		t.Errorf("second request on the connection: %d, last answer %t, want 400 and the last", status, last)
	}
	// The answer to HEAD has no body, whatever its length says.
	c = dial(t, address).send("%s", "HEAD / HTTP/1.1\r\nHost: x\r\n"+length)
	for line := ""; line != "\r\n"; {
		var err error
		if line, err = c.in.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}
	_ = c.Conn.(*net.TCPConn).CloseWrite()
	c.closedByServer()
	select {
	case path := <-inner:
		t.Errorf("%s, sent as a body, was handled", path)
	default:
	}
}

// Requests without a body, or with one that was read, keep the connection,
// also after an answer that is an error.
func TestReadBodyKeepsTheConnection(t *testing.T) {
	address := serve(t, newApp(Options{}, newBudgets()), 100, 10)
	c := dial(t, address)
	for request, want := range map[string]int{
		"QUERY / HTTP/1.1\r\nHost: x\r\n\r\n":                              400,
		"POST /nowhere HTTP/1.1\r\nHost: x\r\n\r\n":                        404,
		"POST /nowhere HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n":   404,
		"POST /nowhere HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}": 404,
		"GET /nowhere HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}":  404,
	} {
		if status, _, _, last := c.send("%s", request).lastAnswer(); status != want || last {
			t.Errorf("%q: %d, want %d and an open connection", request, status, want)
		}
	}
}

// A client that stops before the end of the body has not sent the alert.
func TestBodyCutShortIsNotHandled(t *testing.T) {
	app := newApp(Options{}, newBudgets())
	handled := make(chan string, 10)
	app.Post("/api/incidents", func(c *fiber.Ctx) error { handled <- string(c.Body()); return c.SendStatus(200) })
	address := serve(t, app, 100, 10)
	head := "POST /api/incidents HTTP/1.1\r\nHost: x\r\n"
	for name, test := range map[string]struct {
		request string
		want    int
	}{
		"length":               {"Content-Length: 50\r\n\r\n{}", 408},
		"gzip":                 {"Content-Encoding: gzip\r\nContent-Length: 50\r\n\r\n{}", 408},
		"chunked, in a chunk":  {"Transfer-Encoding: chunked\r\n\r\n5\r\n{}", 408},
		"chunked, after one":   {"Transfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n", 408},
		"chunked, no last end": {"Transfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n0", 408},
		"complete":             {"Content-Length: 2\r\n\r\n{}", 200},
		"chunked, complete":    {"Transfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n0\r\n\r\n", 200},
	} {
		c := dial(t, address).send("%s", head+test.request)
		if err := c.Conn.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := c.answer(); status != test.want {
			t.Errorf("%s: %d, want %d", name, status, test.want)
		}
		if test.want == 200 {
			if body := <-handled; body != "{}" {
				t.Errorf("%s: handled %q", name, body)
			}
		}
	}
	if len(handled) != 0 {
		t.Errorf("a part of an alert was handled: %q", <-handled)
	}
}
