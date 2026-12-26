package httpserver

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"
)

// readsEverything is an app whose handlers make the server parse each part of a
// request, as the real ones do. A request to /held is answered after release.
func readsEverything(t *testing.T) (app *fiber.App, held *sync.WaitGroup, release chan struct{}) {
	t.Helper()
	app, held, release = New(Options{SignedIn: func(*fiber.Ctx) bool { return true }}), new(sync.WaitGroup), make(chan struct{})
	app.Use(func(c *fiber.Ctx) error {
		_ = c.Queries()
		_ = c.Cookies("none")
		_ = c.FormValue("none")
		_, _ = c.MultipartForm()
		switch c.Path() {
		case "/held":
			held.Done()
			<-release
		case "/large":
			return c.SendString(strings.Repeat("x", 1<<20))
		case "/missing":
			return fiber.ErrNotFound
		}
		return c.SendString("ok")
	})
	return app, held, release
}

// exchange sends one request on an open connection and reads the answer. It
// keeps nothing.
func exchange(t *testing.T, conn net.Conn, request string) int {
	t.Helper()
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatal(err)
	}
	return readAnswer(t, conn)
}

func readAnswer(t *testing.T, conn net.Conn) int {
	t.Helper()
	var answer fasthttp.Response
	if err := answer.Read(bufio.NewReader(conn)); err != nil {
		t.Fatalf("no answer: %v", err)
	}
	return answer.StatusCode()
}

func liveHeap() int64 {
	for range 3 { // a pool gives its content up in the second one
		runtime.GC()
	}
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc + stats.StackInuse)
}

func openMany(t *testing.T, address string, count int) []net.Conn {
	t.Helper()
	conns := make([]net.Conn, count)
	for i := range conns {
		conn, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(hangGuard))
		conns[i] = conn
	}
	return conns
}

const host = "Host: x\r\n"

func form(contentType, body string) string {
	return fmt.Sprintf("POST /api/agent/runbooks HTTP/1.1\r\n%sContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s", host, contentType, len(body), body)
}

func manyParts(count int) string {
	var body strings.Builder
	for i := range count {
		fmt.Fprintf(&body, "--b\r\nContent-Disposition: form-data; name=\"%d\"\r\n\r\n1\r\n", i)
	}
	return body.String() + "--b--\r\n"
}

// tooMany are requests with as many parts as the text has room for, and with one
// more than is allowed.
var tooMany = map[string]struct{ most, over string }{
	"query":            {"GET /any?" + strings.Repeat("a&", 1850) + " HTTP/1.1\r\n" + host + "\r\n", "GET /any?a" + strings.Repeat("&a", maxQueryFields) + " HTTP/1.1\r\n" + host + "\r\n"},
	"headers":          {"GET /any HTTP/1.1\r\n" + host + strings.Repeat("a:\r\n", 980) + "\r\n", "GET /any HTTP/1.1\r\n" + host + strings.Repeat("a:1\r\n", maxHeaderLines-1) + "\r\n"},
	"cookies":          {"GET /any HTTP/1.1\r\n" + host + "Cookie: " + strings.Repeat("a;", 1900) + "\r\n\r\n", "GET /any HTTP/1.1\r\n" + host + "Cookie: a" + strings.Repeat(";a", maxHeaderItems+1) + "\r\n\r\n"},
	"lines of cookies": {"GET /any HTTP/1.1\r\n" + host + strings.Repeat("Cookie: a;a;a;a;a;a;a;a;a;a;a;a;a;a;a;a;a;a;a;a;a;a\r\n", 65) + "\r\n", "GET /any HTTP/1.1\r\n" + host + strings.Repeat("Cookie: a;a;a;a\r\n", maxHeaderItems/3) + "cookie: a;a;a;a\r\n\r\n"},
	"names of a list":  {"GET /any HTTP/1.1\r\n" + host + "Trailer: " + strings.Repeat("a,", 1900) + "\r\n\r\n", "GET /any HTTP/1.1\r\n" + host + "Trailer: a" + strings.Repeat(",a", maxHeaderItems+1) + "\r\n\r\n"},
	"trailers":         {"POST /any HTTP/1.1\r\n" + host + "Transfer-Encoding: chunked\r\n\r\n0\r\n" + strings.Repeat("a:\r\n", 980) + "\r\n", "POST /any HTTP/1.1\r\n" + host + "Transfer-Encoding: chunked\r\n\r\n0\r\n" + strings.Repeat("a:1\r\n", maxHeaderLines) + "\r\n"},
}

// A request with thousands of parts is refused on every route, also one that is
// wrong or takes a body, and the connection ends with it.
func TestRequestWithTooManyPartsIsRefused(t *testing.T) {
	app, _, _ := readsEverything(t)
	address := serve(t, app, 200, 10)
	for name, request := range tooMany {
		for _, text := range []string{request.most, request.over} {
			for _, path := range []string{"/any", "/healthz", "/missing", "/api/incidents"} {
				c := dial(t, address).send("%s", strings.Replace(text, "/any", path, 1))
				status, _, answer, last := c.lastAnswer()
				if status != fiber.StatusRequestHeaderFieldsTooLarge || !last || !strings.Contains(answer, "too many headers, cookies or query fields") {
					t.Errorf("%s at %s: %d %s, closes %t", name, path, status, answer, last)
				}
				c.closedByServer()
			}
		}
	}
	// Its body is not taken for another request.
	c := dial(t, address).send("POST /any?%s HTTP/1.1\r\n%sContent-Length: 40\r\n\r\nGET /large HTTP/1.1\r\n%s\r\n", strings.Repeat("a&", 1000), host, host)
	if status, _, _ := c.answer(); status != fiber.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("the status is %d", status)
	}
	c.closedByServer()
}

// What browsers and senders really send is far below the limits and arrives
// unchanged.
func TestOrdinaryRequestsKeepTheirParts(t *testing.T) {
	app := New(Options{})
	app.All("/*", func(c *fiber.Ctx) error {
		return c.JSON(fiber.Map{"query": c.Queries(), "cookies": len(c.GetReqHeaders()["Cookie"]), "last": c.Cookies("c179"), "header": c.Get("X-79"), "path": c.Path()})
	})
	address := serve(t, app, 200, 10)
	var headers, cookies strings.Builder
	for i := range 80 {
		fmt.Fprintf(&headers, "X-%d: %d\r\n", i, i)
	}
	for i := range 180 {
		fmt.Fprintf(&cookies, "c%d=%d,%d; ", i, i, i)
	}
	for name, test := range map[string]struct{ request, want string }{
		"alert with parameters": {"GET /api/incidents?slack_channel_id=C1&msteams_other_power_url=ops&oncall_enable=true HTTP/1.1\r\n" + host + "\r\n", `"query":{"msteams_other_power_url":"ops","oncall_enable":"true","slack_channel_id":"C1"}`},
		"sign-in redirect":      {"GET /api/auth/callback?code=" + strings.Repeat("c", 1500) + "&state=s&session_state=1&iss=https%3A%2F%2Fid HTTP/1.1\r\n" + host + "\r\n", `"iss":"https://id"`},
		"behind proxies":        {"GET / HTTP/1.1\r\n" + host + headers.String() + "\r\n", `"header":"79"`},
		"many cookies":          {"GET / HTTP/1.1\r\n" + host + "Cookie: " + cookies.String() + "\r\n\r\n", `"last":"179,179"`},
	} {
		if status, _, answer := dial(t, address).send("%s", test.request).answer(); status != 200 || !strings.Contains(answer, test.want) {
			t.Errorf("%s: %d %s", name, status, answer)
		}
	}
	// A HEAD request and an old client are answered in their own way.
	c := dial(t, address).send("HEAD / HTTP/1.1\r\n%s\r\nGET / HTTP/1.0\r\nConnection: keep-alive\r\n\r\n", host)
	head, err := http.ReadResponse(c.in, &http.Request{Method: http.MethodHead})
	if err != nil || head.StatusCode != 200 {
		t.Fatalf("HEAD: %v", err)
	}
	if old, err := http.ReadResponse(c.in, nil); err != nil || old.StatusCode != 200 || old.Header.Get("Connection") != "keep-alive" {
		t.Fatalf("the old client got %+v: %v", old, err)
	}
}

// A connection that stays open keeps nothing of its requests. Each one here is
// within the limits; without that, their texts would add up in the lists.
func TestFinishedRequestLeavesNothing(t *testing.T) {
	const (
		conns  = 40
		rounds = 50
		most   = 4 << 10 // bytes for each connection
	)
	fill := func(text string, size int) string { return strings.Repeat(text, size) }
	for name, request := range map[string]func(i int) string{
		"query": func(i int) string {
			return "GET /any?" + fill("a&", i) + fill("v", 3600) + " HTTP/1.1\r\n" + host + "\r\n"
		},
		"wrong path": func(i int) string {
			return "GET /missing?" + fill("a&", i) + fill("v", 3600) + " HTTP/1.1\r\n" + host + "\r\n"
		},
		"headers": func(i int) string {
			return "GET /any HTTP/1.1\r\n" + host + fill("a:\r\n", i) + "b: " + fill("v", 3400) + "\r\n\r\n"
		},
		"cookies": func(i int) string {
			return "GET /any HTTP/1.1\r\n" + host + "Cookie: " + fill("a;", i) + fill("v", 3500) + "\r\n\r\n"
		},
		"form":         func(i int) string { return form("application/x-www-form-urlencoded", fill("a&", 900+i)) },
		"form text":    func(i int) string { return form("application/x-www-form-urlencoded", fill("a&", i)+fill("v", 3000)) },
		"multipart":    func(int) string { return form("multipart/form-data; boundary=b", manyParts(40)) },
		"large answer": func(int) string { return "GET /large HTTP/1.1\r\n" + host + "\r\n" },
	} {
		t.Run(name, func(t *testing.T) {
			app, _, _ := readsEverything(t)
			open := openMany(t, serve(t, app, 2*conns, 10), conns)
			for _, conn := range open {
				exchange(t, conn, "GET /any HTTP/1.1\r\n"+host+"\r\n")
			}
			before := liveHeap()
			for _, conn := range open {
				for i := range rounds {
					if code := exchange(t, conn, request(i)); code != 200 && code != 404 {
						t.Fatalf("the status is %d", code)
					}
				}
			}
			if kept := (liveHeap() - before) / conns; kept > most {
				t.Errorf("each connection keeps %d bytes, want at most %d", kept, most)
			}
			runtime.KeepAlive(open)
		})
	}
}

// A request that can't be read leaves nothing either, because the next
// connection gets its lists.
func TestUnreadableRequestLeavesNothing(t *testing.T) {
	app := New(Options{})
	app.Handler()
	var ctx fasthttp.RequestCtx
	header := &ctx.Request.Header
	if err := header.Read(bufio.NewReader(strings.NewReader("GET /?a&b HTTP/1.1\r\n" + host + "Cookie: a\r\nB: 1\r\n\r\n"))); err != nil {
		t.Fatal(err)
	}
	ctx.QueryArgs().Len()
	_ = header.Cookie("a")
	entries := func() (count int) {
		request := reflect.ValueOf(&ctx.Request).Elem()
		for _, path := range [][]string{{"Header", "header", "h"}, {"Header", "header", "cookies"}, {"uri", "queryArgs", "args"}} {
			field := request
			for _, name := range path {
				field = field.FieldByName(name)
			}
			count += field.Cap()
		}
		return count
	}
	if entries() < 4 {
		t.Fatalf("the test sees %d entries", entries())
	}
	app.Server().ErrorHandler(&ctx, errors.New("not a request"))
	if entries() != 0 || ctx.Response.StatusCode() != 400 {
		t.Errorf("%d entries are kept after status %d", entries(), ctx.Response.StatusCode())
	}
}

// While its answer is on the way, a request holds little more than its text,
// however many parts it has.
func TestHeldRequestIsSmall(t *testing.T) {
	const conns, most = 40, heldRequest
	parts := map[string]string{
		"parts": "GET /held?" + strings.Repeat("a&", maxQueryFields-1) + " HTTP/1.1\r\n" + host + strings.Repeat("a:1\r\n", 60) + "Cookie: " + strings.Repeat("a;", maxHeaderItems) + "\r\n\r\n",
		"text":  "GET /held?" + strings.Repeat("a&", maxQueryFields-1) + strings.Repeat("v", 3600) + " HTTP/1.1\r\n" + host + "\r\n",
	}
	for name, request := range parts {
		t.Run(name, func(t *testing.T) {
			app, held, release := readsEverything(t)
			open := openMany(t, serve(t, app, 2*conns, 10), conns)
			before := liveHeap()
			held.Add(conns)
			for _, conn := range open {
				if _, err := io.WriteString(conn, request); err != nil {
					t.Fatal(err)
				}
			}
			held.Wait()
			got := (liveHeap() - before) / conns
			close(release)
			for _, conn := range open {
				readAnswer(t, conn)
			}
			t.Logf("%d bytes for each request", got)
			if got > most {
				t.Errorf("a request holds %d bytes, want at most %d", got, most)
			}
		})
	}
}
