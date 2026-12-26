package httpserver

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/utils"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"
)

const (
	uploadShareKey = "versus.upload_share"
	alertShareKey  = "versus.alert_share"
	bodyReadKey    = "versus.body_read"
	// unknownLength is the Content-Length of a request that names none and
	// has no body.
	unknownLength = -2
)

var (
	errBodyTooLarge = errors.New("the request body is too large")
	errBadGzip      = errors.New("the request body is not valid gzip")
	errBusy         = errors.New("too many large requests at once, try again shortly")
	errConnection   = errors.New("the request body did not arrive")
	errCompression  = errors.New("unsupported Content-Encoding: send the body as gzip or uncompressed")
	errFormFields   = errors.New("the form has too many fields")
)

// unsupportedCompression names the compressions that are refused. Any other
// unknown Content-Encoding value is a label on a plain body: some senders put
// a charset such as utf-8 there, and those requests keep working.
var unsupportedCompression = map[string]bool{
	"br": true, "brotli": true, "deflate": true, "zstd": true,
	"compress": true, "x-compress": true, "snappy": true, "x-snappy-framed": true,
	"lz4": true, "xz": true, "bzip2": true, "x-bzip2": true, "dcb": true, "dcz": true,
}

type limiter struct {
	routes   *routeLimits
	budgets  *budgets
	signedIn func(*fiber.Ctx) bool
	config   fiber.Config
	tokens   alertTokens
	warnings logging.Throttle
}

func newLimiter(options Options, budgets *budgets, app fiber.Config) *limiter {
	return &limiter{routes: newRouteLimits(options, app), budgets: budgets, signedIn: options.SignedIn, config: app, tokens: newAlertTokens(options.AlertTokens)}
}

// bodyTimeout picks the time a body may take, before any of it is read.
func (l *limiter) bodyTimeout(header *fasthttp.RequestHeader) time.Duration {
	uri := fasthttp.AcquireURI()
	defer fasthttp.ReleaseURI(uri)
	if uri.Parse(nil, header.RequestURI()) == nil {
		path := middleware.NormalizePath(string(uri.PathOriginal()), l.config)
		if l.routes.match(string(header.Method()), path).kind == SignIn {
			return signInBodyTimeout
		}
	}
	return bodyTimeout
}

// handle reads the body within the limits of its route and hands later
// handlers a plain request: unpacked, without Content-Encoding, and safe to
// decode. Every refusal happens here, before a handler runs, so nothing is
// stored for a refused request.
func (l *limiter) handle(c *fiber.Ctx) error {
	path := middleware.RoutePath(c)
	limit := l.routes.match(c.Method(), path)
	c.Locals(budgetsKey, l.budgets)
	if hasTooManyParts(c) {
		return l.refuse(c, limit, errTooManyParts)
	}
	if c.Method() == fiber.MethodPost && path == alertPath && !l.tokens.accept(c) {
		return l.refuse(c, limit, errAlertToken)
	}
	conn := c.Context().Conn()
	if limit.kind == Upload {
		if l.signedIn != nil && l.signedIn(c) {
			_ = conn.SetReadDeadline(time.Now().Add(uploadBodyTimeout))
		} else {
			limit = l.routes.limits[AdminJSON]
		}
	}
	share := &uploadShare{budgets: l.budgets, conn: conn}
	defer share.release()

	body, err := readBody(c, limit.bytes, share)
	if err != nil {
		return l.refuse(c, limit, err)
	}
	if limited, ok := conn.(*limitedConn); ok && !limited.requestReceived() {
		// The connection was closed to make room, so the client gets no answer
		// and sends the request again.
		c.Context().SetConnectionClose()
		return c.SendStatus(fiber.StatusServiceUnavailable)
	}
	req := &c.Context().Request
	req.SetBodyRaw(body)
	if len(body) > 0 {
		req.Header.SetContentLength(len(body))
	}

	shape, err := checkBody(&req.Header, body, limit)
	if err != nil {
		return l.refuse(c, limit, err)
	}
	if limit.kind == AlertIntake && len(body) > 0 {
		release, ok := l.budgets.admitDecoded(len(body), shape)
		if !ok {
			return l.refuse(c, limit, errBusy)
		}
		defer release()
		c.Locals(alertShareKey, release)
	}
	c.Locals(uploadShareKey, share)
	// A streamed answer goes on after this returns; it must not hold the body.
	defer req.ResetBody()
	return c.Next()
}

// ReleaseBody drops the request body and gives its memory back. A handler
// calls it when it has decoded the body and goes on to slow work.
func ReleaseBody(c *fiber.Ctx) {
	if share, ok := c.Locals(uploadShareKey).(*uploadShare); ok {
		c.Context().Request.ResetBody()
		share.release()
	}
}

// ReleaseAlert gives back the memory set aside for the decoded alert. A
// handler calls it once the alerts are stored, when what it does next has a
// limit of its own. Without the call the memory is held until the handler
// returns. It must be called before that, and calling it again does nothing.
func ReleaseAlert(c *fiber.Ctx) {
	if release, ok := c.Locals(alertShareKey).(func()); ok {
		release()
	}
}

// CheckAlert applies the alert intake limits to an alert that arrives inside
// another message.
func CheckAlert(alert []byte) error {
	_, err := scanJSON(alert, jsonLimits{depth: maxDepth, values: maxAlertValues})
	return err
}

// closeAfterUnreadBody closes the connection after every answer that was given
// before the request body was read to its end. The server would take the rest
// for the next request, and behind a proxy that request can be another
// client's. It wraps the whole app, because some answers are given before any
// middleware runs.
func closeAfterUnreadBody(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		length := ctx.Request.Header.ContentLength()
		next(ctx)
		if length == 0 || length == unknownLength || ctx.UserValue(bodyReadKey) != nil {
			return
		}
		ctx.SetConnectionClose()
		lingerOnClose(ctx.Conn())
	}
}

// refuse answers a request that breaks a limit.
func (l *limiter) refuse(c *fiber.Ctx, limit limit, reason error) error {
	status, advice := fiber.StatusBadRequest, "check the sender"
	switch {
	case errors.Is(reason, errConnection):
		// A slow or interrupted client. Nobody can act on it.
		logging.Debugf("http: a request to %s did not arrive in full", limit.name)
		return c.Status(fiber.StatusRequestTimeout).JSON(fiber.Map{"error": reason.Error()})
	case errors.Is(reason, errBodyTooLarge):
		status, advice = fiber.StatusRequestEntityTooLarge, fmt.Sprintf("the limit is %d bytes unpacked", limit.bytes)
		if limit.setting != "" {
			advice += fmt.Sprintf("; raise %s (at most %d) if your alerts are larger", limit.setting, maxBodyBytes)
		}
	case errors.Is(reason, errTooManyParts):
		status, advice = fiber.StatusRequestHeaderFieldsTooLarge, fmt.Sprintf("the limits are %d headers, %d cookies and trailers, and %d query fields; check the client", maxHeaderLines, maxHeaderItems, maxQueryFields)
	case errors.Is(reason, errTooManyAlerts):
		status, advice = fiber.StatusRequestEntityTooLarge, fmt.Sprintf("the limit is %d alerts; send smaller batches or raise alert.max_alerts_per_request", limit.json.items)
	case errors.Is(reason, errTooManyValues):
		status, advice = fiber.StatusRequestEntityTooLarge, fmt.Sprintf("the limit is %d values; send smaller batches", limit.json.values)
	case errors.Is(reason, errTooDeep):
		advice = fmt.Sprintf("the limit is %d levels; check the sender", limit.json.depth)
	case errors.Is(reason, errCompression):
		status, advice = fiber.StatusUnsupportedMediaType, "set the sender to gzip or no compression"
		c.Set(fiber.HeaderAcceptEncoding, "gzip")
	case errors.Is(reason, errAlertToken):
		status, advice = fiber.StatusUnauthorized, "set the sender to send one of alert.tokens as \"Authorization: Bearer <token>\" or in the "+alertTokenHeader+" header"
		c.Set(fiber.HeaderWWWAuthenticate, "Bearer")
	case errors.Is(reason, errBusy):
		status, advice = fiber.StatusServiceUnavailable, "requests in progress use all the memory set aside for them; check for a client that sends too much, and that the alert channels answer"
		c.Set(fiber.HeaderRetryAfter, "1")
	}
	l.warnings.Fail(slog.LevelWarn, limit.name+": "+reason.Error(), "refused", "http: %s refused a request with %d (%v): %s", limit.name, status, reason, advice)
	return c.Status(status).JSON(fiber.Map{"error": reason.Error()})
}

// readBody returns the unpacked body. It marks a request that was read to its
// end, so the connection can carry another one.
func readBody(c *fiber.Ctx, limit int, share *uploadShare) ([]byte, error) {
	req := &c.Context().Request
	encodings := req.Header.PeekAll(fiber.HeaderContentEncoding)
	gzipped, supported := requestCompression(encodings)
	if len(encodings) > 0 {
		req.Header.Del(fiber.HeaderContentEncoding)
	}
	length := req.Header.ContentLength()
	if length == 0 || length == unknownLength {
		return nil, nil
	}
	if !supported {
		return nil, errCompression
	}
	if length > limit {
		return nil, errBodyTooLarge
	}

	wire := &wireReader{left: limit, length: length}
	wire.conn, _ = c.Context().Conn().(*limitedConn)
	if wire.from = req.BodyStream(); wire.from == nil {
		wire.from = bytes.NewReader(req.Body())
	}
	body, err := readWithin(wire, limit, max(length, 0), share)
	switch {
	case wire.tooLarge:
		return nil, errBodyTooLarge
	case err != nil:
		return nil, err
	}
	c.Context().SetUserValue(bodyReadKey, true)
	if length < 0 && tooManyTrailers(&req.Header) {
		c.Context().SetConnectionClose()
		return nil, errTooManyParts
	}
	if !share.arrived() {
		return nil, errConnection
	}
	if gzipped && len(body) > 0 {
		return unpack(body, limit, share)
	}
	return body, nil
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

// readWithin reads the body as it arrives. The buffer never grows past limit,
// and each growth is reserved first. length is the announced size, zero when it
// is not known.
func readWithin(wire *wireReader, limit, length int, share *uploadShare) ([]byte, error) {
	ceiling := limit
	if length > 0 {
		ceiling = min(length, limit)
	}
	body := make([]byte, 0, min(freeBody, ceiling))
	for {
		n, err := wire.Read(body[len(body):cap(body)])
		body = body[:len(body)+n]
		if err == nil && len(body) == cap(body) {
			// Full: look one byte ahead, so a body that ends here never grows.
			var next [1]byte
			n, err = io.ReadFull(wire, next[:])
			if n == 1 {
				if len(body) >= ceiling {
					return nil, errBodyTooLarge
				}
				size := min(2*len(body), ceiling)
				if !share.growTo(size, true) {
					return nil, errBusy
				}
				if !share.arrived() {
					return nil, errConnection
				}
				share.arriving()
				grown := make([]byte, len(body), size)
				copy(grown, body)
				body = append(grown, next[0])
				continue
			}
		}
		if err == io.EOF {
			return body, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

var gzipReaders sync.Pool

// emptyGzip is a gzip file with nothing in it.
var emptyGzip = func() []byte {
	var out bytes.Buffer
	_ = gzip.NewWriter(&out).Close()
	return out.Bytes()
}()

// forgetInput makes a gzip reader let go of the body it read, so a pooled one
// does not keep it in memory.
func forgetInput(reader *gzip.Reader) { _ = reader.Reset(bytes.NewReader(emptyGzip)) }

// unpack unpacks a gzip body that has arrived in full, stopping at limit. Its
// memory is reserved from the size the gzip trailer gives. A wrong size only
// means the rest is reserved without waiting, so nobody holds an unpacker
// while waiting for memory.
func unpack(packed []byte, limit int, share *uploadShare) ([]byte, error) {
	size := 0
	if len(packed) > 4 {
		size = int(min(uint64(binary.LittleEndian.Uint32(packed[len(packed)-4:])), uint64(limit)))
	}
	if !share.growTo(len(packed)+size, true) {
		return nil, errBusy
	}
	share.budgets.unpackers <- struct{}{}
	defer func() { <-share.budgets.unpackers }()

	reader, _ := gzipReaders.Get().(*gzip.Reader)
	if reader == nil {
		reader = new(gzip.Reader)
	}
	defer func() {
		forgetInput(reader)
		gzipReaders.Put(reader)
	}()
	if reader.Reset(bytes.NewReader(packed)) != nil {
		return nil, errBadGzip
	}
	body := make([]byte, 0, max(size, 512))
	for {
		n, err := reader.Read(body[len(body):cap(body)])
		body = body[:len(body)+n]
		if err == nil && len(body) == cap(body) {
			var next [1]byte
			n, err = io.ReadFull(reader, next[:])
			if n == 1 {
				if len(body) >= limit {
					return nil, errBodyTooLarge
				}
				size = min(2*len(body), limit)
				if !share.growTo(len(packed)+size, false) {
					return nil, errBusy
				}
				grown := make([]byte, len(body), size)
				copy(grown, body)
				body = append(grown, next[0])
				continue
			}
		}
		if err == io.EOF {
			share.shrinkTo(cap(body))
			return body, nil
		}
		if err != nil {
			return nil, errBadGzip
		}
	}
}

// wireReader reads the body as it was sent. It stops for good at the end, at
// the first error and past the limit, because reading the server's stream
// again after its end would take bytes of the next request.
type wireReader struct {
	from io.Reader
	left int
	// length is the announced size, negative when the body is chunked, and
	// read what came of it. conn may be nil.
	length, read int
	conn         *limitedConn

	ended, failed, tooLarge bool
}

func (r *wireReader) Read(p []byte) (int, error) {
	switch {
	case r.ended:
		return 0, io.EOF
	case r.failed:
		return 0, errConnection
	case r.tooLarge:
		return 0, errBodyTooLarge
	}
	n, err := r.from.Read(p)
	r.read += n
	if r.left -= n; r.left < 0 {
		r.tooLarge = true
		return 0, errBodyTooLarge
	}
	switch {
	case err == io.EOF && r.cutShort():
		r.failed = true
		err = errConnection
	case err == io.EOF:
		r.ended = true
	case err != nil:
		r.failed = true
		var network net.Error
		if !errors.As(err, &network) && !errors.Is(err, os.ErrDeadlineExceeded) {
			logging.Debugf("http: reading a request body failed: %v", utils.SafeErrorText(err))
		}
		err = errConnection
	}
	return n, err
}

// cutShort reports whether the client stopped sending before the end of the
// body. The server's stream ends in the same way for both. The end of a chunked
// body is in what was sent, so reading it never needs the end of the
// connection.
func (r *wireReader) cutShort() bool {
	if r.length >= 0 {
		return r.read < r.length
	}
	return r.conn != nil && r.conn.ended.Load()
}
