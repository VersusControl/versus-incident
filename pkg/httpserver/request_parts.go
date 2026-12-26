package httpserver

import (
	"bytes"
	"crypto/rand"
	"errors"
	"net"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"
)

// A request of a few kilobytes can have thousands of parts: "a&a&a&…". The HTTP
// library keeps an entry for each of them, many times larger than its text, for
// as long as the connection is open, and also hands the lists with every text
// they ever held to the next request. So a request with more parts than anybody
// needs is refused before they are parsed, and a finished one leaves nothing.
const (
	// maxHeaderLines is far above the 60 of a browser behind several proxies.
	maxHeaderLines = 100
	// maxHeaderItems bounds the cookies and the names of trailers together, the
	// only headers whose items are kept. A browser keeps at most 180 cookies for
	// a site.
	maxHeaderItems = 200
	// maxQueryFields is far above the 20 of an alert with every parameter.
	maxQueryFields = 100
	// keptBody is the largest buffer for a body that is used again.
	keptBody = 8 << 10
)

var errTooManyParts = errors.New("the request has too many headers, cookies or query fields")

func init() { fasthttp.SetBodySizePoolLimit(keptBody, keptBody) }

// refusedHeader marks a request with too many parts for the limits middleware,
// which answers it. No client can know the value.
const refusedHeader = "Versus-Refused"

var refusedMark = rand.Text()

// tooManyParts looks only at the text of a request.
func tooManyParts(header *fasthttp.RequestHeader) bool {
	if bytes.Count(header.RawHeaders(), []byte("\n")) > maxHeaderLines || bytes.Count(header.RequestURI(), []byte("&")) >= maxQueryFields {
		return true
	}
	items := 0
	for name, value := range header.AllInOrder() {
		switch {
		case bytes.EqualFold(name, []byte(fasthttp.HeaderCookie)):
			items += bytes.Count(value, []byte(";"))
		case bytes.EqualFold(name, []byte(fasthttp.HeaderTrailer)):
			items += bytes.Count(value, []byte(","))
		}
	}
	return items > maxHeaderItems
}

// refuseTooManyParts drops what the client sent when that has too many parts. What
// is left is the method and the path, for the answer. The rest of the request
// stays unread, so the connection ends with it.
func refuseTooManyParts(header *fasthttp.RequestHeader) {
	if !tooManyParts(header) {
		return
	}
	method, http11 := string(header.Method()), header.IsHTTP11()
	path, _, _ := bytes.Cut(header.RequestURI(), []byte("?"))
	path = bytes.Clone(path)
	*header = fasthttp.RequestHeader{}
	header.SetMethod(method)
	if !http11 {
		header.SetProtocol("HTTP/1.0")
	}
	header.SetRequestURIBytes(path)
	header.SetConnectionClose()
	header.Set(refusedHeader, refusedMark)
}

func hasTooManyParts(c *fiber.Ctx) bool {
	if string(c.Context().Request.Header.Peek(refusedHeader)) != refusedMark {
		return false
	}
	lingerOnClose(c.Context().Conn())
	return true
}

// tooManyTrailers looks for headers that came after a chunked body. The library
// adds them to those before it.
func tooManyTrailers(header *fasthttp.RequestHeader) bool {
	count := 0
	for range header.All() {
		count++
	}
	return count > maxHeaderLines
}

func lingerOnClose(conn net.Conn) {
	if limited, ok := conn.(*limitedConn); ok {
		limited.lingerOnClose()
	}
}

// forgetRequest wraps the whole app and drops the lists of a request once it was
// handled. The answer may still be written for a long time after that.
func forgetRequest(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		defer forgetParts(ctx)
		next(ctx)
	}
}

// forgetParts keeps what the server needs to write the answer.
func forgetParts(ctx *fasthttp.RequestCtx) {
	header := &ctx.Request.Header
	head, http11 := header.IsHead(), header.IsHTTP11()
	*header = fasthttp.RequestHeader{}
	if head {
		header.SetMethod(fasthttp.MethodHead)
	}
	if !http11 {
		header.SetProtocol("HTTP/1.0")
	}
	*ctx.Request.URI() = fasthttp.URI{}
	*ctx.Request.PostArgs() = fasthttp.Args{}
}
