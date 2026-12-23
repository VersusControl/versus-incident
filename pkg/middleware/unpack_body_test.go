package middleware

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/recover"
)

func gzipBytes(t *testing.T, plain []byte) []byte {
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

// sendEncoded posts body with one Content-Encoding line per value.
func sendEncoded(t *testing.T, app *fiber.App, body []byte, encodings ...string) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/echo", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for _, value := range encodings {
		req.Header.Add("Content-Encoding", value)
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

// echoApp answers with the body its handler reads, and fails the request when
// a second read, the raw read or the header disagree with it.
func echoApp(limit int) *fiber.App {
	app := fiber.New(fiber.Config{DisableStartupMessage: true, Immutable: true, BodyLimit: limit})
	app.Use(UnpackBody())
	app.Post("/echo", func(c *fiber.Ctx) error {
		body := c.Body()
		if !bytes.Equal(body, c.Body()) || !bytes.Equal(body, c.BodyRaw()) {
			return c.Status(fiber.StatusTeapot).SendString("reads disagree")
		}
		if left := c.Get(fiber.HeaderContentEncoding); left != "" {
			return c.Status(fiber.StatusTeapot).SendString("encoding left: " + left)
		}
		return c.Send(body)
	})
	return app
}

func TestUnpackBodyEncodings(t *testing.T) {
	plain := []byte(`{"title":"disk full"}`)
	packed := gzipBytes(t, plain)
	var zlibbed bytes.Buffer
	zw := zlib.NewWriter(&zlibbed)
	_, _ = zw.Write(plain)
	_ = zw.Close()

	for _, tc := range []struct {
		name      string
		encodings []string
		body      []byte
		status    int
		want      string // body the handler sees, when status is 200
	}{
		{"gzip", []string{"gzip"}, packed, 200, string(plain)},
		{"mixed case", []string{"GZip"}, packed, 200, string(plain)},
		{"alias", []string{"x-gzip"}, packed, 200, string(plain)},
		{"empty list items", []string{" , gzip ,"}, packed, 200, string(plain)},
		{"identity then gzip", []string{"identity, gzip"}, packed, 200, string(plain)},
		{"identity and gzip on two lines", []string{"gzip", "identity"}, packed, 200, string(plain)},
		{"several gzip members", []string{"gzip"}, append(bytes.Clone(packed), packed...), 200, string(plain) + string(plain)},
		{"gzip of nothing", []string{"gzip"}, gzipBytes(t, nil), 200, ""},

		{"two gzip layers", []string{"gzip, gzip"}, gzipBytes(t, packed), 415, ""},
		{"two gzip layers on two lines", []string{"gzip", "gzip"}, gzipBytes(t, packed), 415, ""},
		{"br", []string{"br"}, packed, 415, ""},
		{"brotli", []string{"Brotli"}, packed, 415, ""},
		{"deflate", []string{"deflate"}, zlibbed.Bytes(), 415, ""},
		{"zstd", []string{"zstd"}, packed, 415, ""},
		{"gzip then br", []string{"gzip, br"}, packed, 415, ""},
		{"br on the second line", []string{"identity", "br"}, packed, 415, ""},

		{"not gzip", []string{"gzip"}, []byte("CANARY-not-gzip-at-all"), 400, ""},
		{"header cut", []string{"gzip"}, packed[:5], 400, ""},
		{"stream cut", []string{"gzip"}, packed[:len(packed)-12], 400, ""},
		{"checksum cut", []string{"gzip"}, packed[:len(packed)-3], 400, ""},
		{"bytes after the end", []string{"gzip"}, append(bytes.Clone(packed), "CANARY"...), 400, ""},

		{"empty body with gzip", []string{"gzip"}, nil, 200, ""},
		{"empty body with br", []string{"br"}, nil, 200, ""},

		{"plain body", nil, plain, 200, string(plain)},
		{"plain body with an empty header", []string{""}, plain, 200, string(plain)},
		{"plain body labelled identity", []string{"identity"}, plain, 200, string(plain)},
		{"plain body labelled with a charset", []string{"UTF-8"}, plain, 200, string(plain)},
		{"gzip bytes without a header", nil, packed, 200, string(packed)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, answer := sendEncoded(t, echoApp(0), tc.body, tc.encodings...)
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d, want %d; body %q", resp.StatusCode, tc.status, answer)
			}
			if tc.status == 200 {
				if answer != tc.want {
					t.Fatalf("handler saw %q, want %q", answer, tc.want)
				}
				return
			}
			if !strings.HasPrefix(answer, `{"error":"`) || strings.Contains(answer, "CANARY") {
				t.Fatalf("answer %q, want an error object that repeats no input", answer)
			}
			if got := resp.Header.Get("Accept-Encoding"); (tc.status == 415) != (got == "gzip") {
				t.Fatalf("Accept-Encoding %q with status %d", got, tc.status)
			}
		})
	}
}

// A body may unpack to exactly the limit, and not one byte further.
func TestUnpackBodyStopsAtTheBodyLimit(t *testing.T) {
	for _, limit := range []int{600, 10_000, fiber.DefaultBodyLimit} {
		app := echoApp(limit)
		at := bytes.Repeat([]byte("a"), limit)
		if resp, answer := sendEncoded(t, app, gzipBytes(t, at), "gzip"); resp.StatusCode != 200 || answer != string(at) {
			t.Fatalf("limit %d: a body at the limit answered %d with %d bytes", limit, resp.StatusCode, len(answer))
		}
		resp, answer := sendEncoded(t, app, gzipBytes(t, append(at, 'a')), "gzip")
		if resp.StatusCode != fiber.StatusRequestEntityTooLarge || !strings.HasPrefix(answer, `{"error":"`) {
			t.Fatalf("limit %d: one byte over answered %d %.80q", limit, resp.StatusCode, answer)
		}
	}
}

func TestUnpackBodyChunkedAndMultipart(t *testing.T) {
	app := echoApp(0)
	app.Post("/form", func(c *fiber.Ctx) error {
		form, err := c.MultipartForm()
		if err != nil {
			return c.Status(fiber.StatusBadRequest).SendString(err.Error())
		}
		return c.SendString(form.Value["name"][0])
	})
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	_ = mw.WriteField("name", "checkout")
	_ = mw.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- app.Listener(listener) }()
	t.Cleanup(func() {
		http.DefaultClient.CloseIdleConnections()
		if err := app.Shutdown(); err != nil {
			t.Error(err)
		}
		if err := <-served; err != nil {
			t.Error(err)
		}
	})

	for _, tc := range []struct{ path, contentType, plain, want string }{
		{"/echo", "text/plain", "chunked body", "chunked body"},
		{"/form", mw.FormDataContentType(), form.String(), "checkout"},
	} {
		for _, chunked := range []bool{false, true} {
			var body io.Reader = bytes.NewReader(gzipBytes(t, []byte(tc.plain)))
			if chunked {
				body = io.MultiReader(body) // hides the length, so the client sends chunks
			}
			req, err := http.NewRequest(http.MethodPost, "http://"+listener.Addr().String()+tc.path, body)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", tc.contentType)
			req.Header.Set("Content-Encoding", "gzip")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			answer, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || string(answer) != tc.want {
				t.Fatalf("%s chunked=%v: %d %q, want %q", tc.path, chunked, resp.StatusCode, answer, tc.want)
			}
		}
	}
}

// Requests in progress share one memory allowance. Past it a compressed
// request is told to retry, a plain one is still served, and every way a
// request can end gives its share back.
func TestUnpackBodySharesOneAllowanceAcrossRequests(t *testing.T) {
	const (
		limit   = 64 << 10
		holders = 4 // each holds a quarter of the allowance
	)
	entered := make(chan struct{})
	release := make(chan struct{})
	app := fiber.New(fiber.Config{BodyLimit: limit})
	app.Use(recover.New())
	app.Use(UnpackBody())
	app.Post("/hold", func(c *fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendStatus(fiber.StatusOK)
	})
	app.Post("/echo", func(c *fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	app.Post("/panic", func(*fiber.Ctx) error { panic("handler failed") })
	quarter := gzipBytes(t, make([]byte, limit/holders))
	full := gzipBytes(t, make([]byte, limit))
	over := gzipBytes(t, make([]byte, limit+1))
	send := func(path string, body []byte, encoding string) (int, string, error) {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		if encoding != "" {
			req.Header.Set("Content-Encoding", encoding)
		}
		resp, err := app.Test(req, -1)
		if err != nil {
			return 0, "", err
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Retry-After"), nil
	}
	expect := func(path string, body []byte, encoding string, want int, wantRetry string) {
		t.Helper()
		status, retry, err := send(path, body, encoding)
		if err != nil || status != want || retry != wantRetry {
			t.Fatalf("%s: status %d retry %q err %v, want %d %q", path, status, retry, err, want, wantRetry)
		}
	}

	for round := range 2 {
		// Each of these must give its share back, or the round below stalls.
		for range 2 {
			expect("/echo", over, "gzip", fiber.StatusRequestEntityTooLarge, "")
			expect("/echo", full[:len(full)-4], "gzip", fiber.StatusBadRequest, "")
			expect("/panic", full, "gzip", fiber.StatusInternalServerError, "")
		}
		done := make(chan error, holders)
		for range holders {
			go func() {
				status, _, err := send("/hold", quarter, "gzip")
				if err == nil && status != fiber.StatusOK {
					err = fmt.Errorf("held request answered %d", status)
				}
				done <- err
			}()
		}
		for range holders {
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("round %d: a request within the allowance did not reach its handler: %v", round, err)
			}
		}
		expect("/echo", quarter, "gzip", fiber.StatusServiceUnavailable, "1")
		expect("/echo", []byte("plain"), "", fiber.StatusOK, "")
		for range holders {
			release <- struct{}{}
		}
		for range holders {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		// The whole allowance is free again.
		expect("/echo", full, "gzip", fiber.StatusOK, "")
	}
}

// Anyone can send these requests, so a refusal adds nothing to the default log.
func TestUnpackBodyRefusalsStayOutOfTheDefaultLog(t *testing.T) {
	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })

	app := fiber.New(fiber.Config{BodyLimit: 600})
	app.Use(UnpackBody())
	app.Use(Logger())
	app.Post("/echo", func(c *fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
	for _, tc := range []struct {
		encoding string
		body     []byte
		status   int
	}{
		{"gzip", gzipBytes(t, make([]byte, 601)), 413},
		{"gzip", []byte("damaged"), 400},
		{"br", []byte("x"), 415},
	} {
		if resp, _ := sendEncoded(t, app, tc.body, tc.encoding); resp.StatusCode != tc.status {
			t.Fatalf("%s: status %d, want %d", tc.encoding, resp.StatusCode, tc.status)
		}
	}
	if out.Len() != 0 {
		t.Fatalf("refused requests were logged:\n%s", out.String())
	}
}
