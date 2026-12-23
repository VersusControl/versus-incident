package middleware

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strings"
	"sync/atomic"

	"github.com/VersusControl/versus-incident/pkg/logging"

	"github.com/gofiber/fiber/v2"
)

var (
	errUnpackedTooLarge = errors.New("request body is too large when unpacked")
	errBadGzip          = errors.New("request body is not valid gzip")
	errUnpackBusy       = errors.New("too many compressed requests at once, try again shortly")
)

// unsupportedCompression names the compressions that are refused. Any other
// unknown Content-Encoding value is a label on a plain body: some senders put
// a charset such as utf-8 there, and those requests keep working.
var unsupportedCompression = map[string]bool{
	"br": true, "brotli": true, "deflate": true, "zstd": true,
	"compress": true, "x-compress": true, "snappy": true, "x-snappy-framed": true,
	"lz4": true, "xz": true, "bzip2": true, "x-bzip2": true, "dcb": true, "dcz": true,
}

// UnpackBody unpacks a gzip request body, stopping at the app's body limit,
// and hands later handlers a plain request. Fiber's own Body and BodyParser
// unpack without any limit whenever Content-Encoding is present, so this must
// be mounted ahead of every route and every middleware that reads the body.
//
// The Content-Encoding header is removed, so nothing later unpacks again.
// After this runs, both Body and BodyRaw return the unpacked bytes. A check of
// a signature made over the compressed bytes would need them kept here.
//
// All requests in progress together may hold one body limit of unpacked bytes.
// A few kilobytes of gzip can unpack to the whole limit, and parsing that much
// JSON can take dozens of times its size, so a limit per request alone would
// still let a handful of small requests fill the memory. Past the shared
// allowance a compressed request answers 503 and can be sent again; plain
// requests are not counted.
//
// A body over the limit answers 413, a damaged one 400, and any compression
// other than a single gzip 415. Requests without a Content-Encoding pass
// through untouched.
func UnpackBody() fiber.Handler {
	var held atomic.Int64
	return func(c *fiber.Ctx) error {
		req := c.Request()
		values := req.Header.PeekAll(fiber.HeaderContentEncoding)
		if len(values) == 0 {
			return c.Next()
		}
		gzipped, supported := requestCompression(values)
		req.Header.Del(fiber.HeaderContentEncoding)

		packed := req.Body()
		if len(packed) == 0 {
			return c.Next()
		}
		if !supported {
			c.Set(fiber.HeaderAcceptEncoding, "gzip")
			return refuseBody(c, fiber.StatusUnsupportedMediaType, "unsupported Content-Encoding: send the body as gzip or uncompressed")
		}
		if !gzipped {
			return c.Next()
		}

		limit := c.App().Config().BodyLimit
		if limit <= 0 {
			limit = fiber.DefaultBodyLimit
		}
		lease := &unpackLease{held: &held, max: int64(limit)}
		defer lease.release()
		body, err := gunzipWithin(packed, limit, lease)
		switch {
		case errors.Is(err, errUnpackedTooLarge):
			return refuseBody(c, fiber.StatusRequestEntityTooLarge, err.Error())
		case errors.Is(err, errUnpackBusy):
			c.Set(fiber.HeaderRetryAfter, "1")
			return refuseBody(c, fiber.StatusServiceUnavailable, err.Error())
		case err != nil:
			return refuseBody(c, fiber.StatusBadRequest, errBadGzip.Error())
		}
		req.SetBodyRaw(body)
		req.Header.SetContentLength(len(body))
		return c.Next()
	}
}

func refuseBody(c *fiber.Ctx, status int, reason string) error {
	logging.Debugf("http: request body refused status=%d: %s", status, reason)
	return c.Status(status).JSON(fiber.Map{"error": reason})
}

// requestCompression reads every Content-Encoding line as one list. gzipped
// reports a single gzip layer; supported is false for any other compression
// and for more than one layer.
func requestCompression(values [][]byte) (gzipped, supported bool) {
	for _, value := range values {
		for _, name := range strings.Split(string(value), ",") {
			name = strings.ToLower(strings.TrimSpace(name))
			switch {
			case name == "gzip" || name == "x-gzip":
				if gzipped {
					return false, false
				}
				gzipped = true
			case unsupportedCompression[name]:
				return false, false
			}
		}
	}
	return gzipped, true
}

// gunzipWithin unpacks packed into at most limit bytes. The buffer never grows
// past limit, and each growth is taken from the lease first.
func gunzipWithin(packed []byte, limit int, lease *unpackLease) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, errBadGzip
	}
	size := min(max(4*len(packed), 512), limit)
	if !lease.growTo(size) {
		return nil, errUnpackBusy
	}
	body := make([]byte, 0, size)
	for {
		n, err := zr.Read(body[len(body):cap(body)])
		body = body[:len(body)+n]
		if err == nil && len(body) == cap(body) {
			// Full: look one byte ahead, so a body that ends here never grows.
			var next [1]byte
			n, err = io.ReadFull(zr, next[:])
			if n == 1 {
				if len(body) == limit {
					return nil, errUnpackedTooLarge
				}
				size = min(2*len(body), limit)
				if !lease.growTo(size) {
					return nil, errUnpackBusy
				}
				grown := make([]byte, len(body), size)
				copy(grown, body)
				body = append(grown, next[0])
			}
		}
		if err == io.EOF {
			return body, nil
		}
		if err != nil {
			return nil, errBadGzip
		}
	}
}

// unpackLease is one request's share of the memory all unpacked bodies may
// hold together.
type unpackLease struct {
	held *atomic.Int64
	max  int64
	mine int64
}

func (l *unpackLease) growTo(size int) bool {
	more := int64(size) - l.mine
	if l.held.Add(more) > l.max {
		l.held.Add(-more)
		return false
	}
	l.mine = int64(size)
	return true
}

func (l *unpackLease) release() {
	l.held.Add(-l.mine)
	l.mine = 0
}
