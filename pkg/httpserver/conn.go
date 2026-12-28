package httpserver

import (
	"bytes"
	"cmp"
	"container/list"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

const (
	// maxOverflow is how many connections past the limit are answered at once.
	maxOverflow = 256
	// overflowTimeout is how long such a connection has to send its headers.
	overflowTimeout = 2 * time.Second
	// stalledAfter is how long a connection may send no complete request, or
	// take nothing of its answer, before it may be closed to make room for a
	// new one.
	stalledAfter = 250 * time.Millisecond
	// replacedShare is the part of the connections, one in this many, that may
	// be closed at once to make room.
	replacedShare = 64
	// writePiece is the largest write covered by one writeTimeout.
	writePiece = 16 << 10
	// lingerTimeout and lingerBytes bound what is read and dropped after a
	// refusal, so the sender reads the answer instead of a reset.
	lingerTimeout = 2 * time.Second
	lingerBytes   = 16 << 20
	acceptRetry   = 50 * time.Millisecond
	// socketBuffer is what the kernel may hold of a request before the server
	// reads it, and of an answer before the client takes it. The default grows
	// to megabytes per connection and counts towards the container's memory; see
	// connectionLimit.
	socketBuffer = 16 << 10
)

var connectionWarnings logging.Throttle

// limitedListener keeps at most max connections open. When it is full, a new
// connection takes the place of one that has gone longest without sending a whole
// request or without taking any of its answer. When every connection is busy
// with a request, the new one gets a short answer: 200 for a health probe, 503
// for anything else.
type limitedListener struct {
	net.Listener
	max int
	now func() time.Time

	mu    sync.Mutex
	conns map[*limitedConn]struct{}

	overflowMax int
	overflow    list.List
}

func limitConnections(listener net.Listener, limit, overflow int) *limitedListener {
	return &limitedListener{Listener: listener, max: limit, overflowMax: overflow, now: time.Now, conns: make(map[*limitedConn]struct{})}
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		raw, err := l.Listener.Accept()
		if err != nil {
			// The server stops on any error returned here, so only its own
			// shutdown is one. Everything else passes: a lack of file
			// descriptors or memory, a network that is down, a client that left.
			if errors.Is(err, net.ErrClosed) {
				return nil, err
			}
			connectionWarnings.Fail(slog.LevelWarn, "accept", "accept failed", "http: a new connection can't be accepted (%v); check the open file limit and the memory of the process", utils.SafeErrorText(err))
			time.Sleep(acceptRetry)
			continue
		}
		if tcp, ok := raw.(*net.TCPConn); ok {
			_ = tcp.SetReadBuffer(socketBuffer)
			_ = tcp.SetWriteBuffer(socketBuffer)
		}
		if conn := l.admit(raw); conn != nil {
			return conn, nil
		}
		l.answerOverflow(raw)
	}
}

func (l *limitedListener) admit(raw net.Conn) *limitedConn {
	conn := &limitedConn{Conn: raw, listener: l, gone: make(chan struct{})}
	conn.waiting.Store(l.now().UnixNano())
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.conns) >= l.max {
		replaced := 0
		for _, stalled := range l.stalledLocked() {
			if !stalled.conn.evict(stalled.since) {
				continue
			}
			stalled.conn.leaveLocked()
			closeLater(stalled.conn.Conn)
			if replaced++; replaced >= l.max/replacedShare {
				break
			}
		}
		if replaced == 0 {
			return nil
		}
	}
	l.conns[conn] = struct{}{}
	return conn
}

// stalledConn is a connection with the time since when it is stalled.
type stalledConn struct {
	conn  *limitedConn
	since int64
}

// stalledLocked returns the connections that are stalled, whether in sending a
// request or in taking an answer, longest first. It looks at every connection,
// so that nothing is shared between them while requests run. A few are replaced
// at a time, so that a rush of clients doesn't repeat that for each one.
func (l *limitedListener) stalledLocked() []stalledConn {
	var all []stalledConn
	latest := l.now().Add(-stalledAfter).UnixNano()
	for conn := range l.conns {
		since := conn.waiting.Load()
		if writing := conn.writing.Load(); since == 0 || writing != 0 && writing < since {
			since = writing
		}
		if since != 0 && since <= latest {
			all = append(all, stalledConn{conn, since})
		}
	}
	slices.SortFunc(all, func(a, b stalledConn) int { return cmp.Compare(a.since, b.since) })
	return all
}

// closeLater closes a stalled connection another goroutine is using. Close
// waits for that goroutine to notice, and on a busy server the caller can't
// wait for it. What the client did not take is dropped: the kernel would
// otherwise keep it in memory for minutes.
func closeLater(conn net.Conn) {
	safego.Go("closing a stalled connection", func() {
		defer conn.Close()
		dropUnsent(conn)
	})
}

func dropUnsent(conn net.Conn) {
	if limited, ok := conn.(*limitedConn); ok {
		conn = limited.Conn
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
}

// limitedConn is one counted connection.
type limitedConn struct {
	net.Conn
	listener *limitedListener

	// waiting is when the connection began to wait for a whole request, and
	// writing when the current write began, in Unix nanoseconds. Zero means it
	// does neither.
	waiting, writing atomic.Int64
	// lingers is set after a refusal that left part of the request unread.
	lingers atomic.Bool
	// ownDeadline is set while a handler controls the write deadline.
	ownDeadline atomic.Bool

	// ended is set when the client has sent all it will send.
	ended atomic.Bool

	// evicted is set when the connection was closed to make room. mu makes that
	// and the start of a request exclude each other.
	mu      sync.Mutex
	evicted bool

	// answers is set while a large answer of this connection is counted there.
	answers atomic.Pointer[answers]

	// gone is closed, under listener.mu, when the connection no longer counts.
	gone chan struct{}

	closing sync.Once
	closed  error
}

// awaitRequest marks the connection as waiting for its next request.
func (c *limitedConn) awaitRequest() { c.waiting.Store(c.listener.now().UnixNano()) }

// requestReceived marks the connection as busy: it is not closed to make room
// for another one while its request is handled. It reports false when that has
// already happened. The request must then not be handled, because its client
// will send it again.
func (c *limitedConn) requestReceived() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.evicted {
		return false
	}
	c.waiting.Store(0)
	return true
}

// evict claims the connection to make room, unless it has moved on from what
// it was stalled in since the given time.
func (c *limitedConn) evict(since int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.evicted || c.waiting.Load() != since && c.writing.Load() != since {
		return false
	}
	c.evicted = true
	return true
}

func (c *limitedConn) isEvicted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.evicted
}

func (c *limitedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err == io.EOF {
		c.ended.Store(true)
	}
	return n, err
}

func (c *limitedConn) lingerOnClose() { c.lingers.Store(true) }

func (c *limitedConn) hasLeft() bool {
	select {
	case <-c.gone:
		return true
	default:
		return false
	}
}

func (c *limitedConn) leaveLocked() {
	if !c.hasLeft() {
		close(c.gone)
		delete(c.listener.conns, c)
	}
}

func (c *limitedConn) Write(p []byte) (int, error) {
	defer c.writing.Store(0)
	written := 0
	for {
		piece := p[written:min(written+writePiece, len(p))]
		if err := c.startWrite(); err != nil {
			return written, err
		}
		n, err := c.Conn.Write(piece)
		written += n
		if errors.Is(err, os.ErrDeadlineExceeded) {
			dropUnsent(c.Conn)
		}
		if err != nil || written == len(p) {
			return written, err
		}
	}
}

func (c *limitedConn) startWrite() error {
	c.writing.Store(c.listener.now().UnixNano())
	if c.ownDeadline.Load() {
		return nil
	}
	return c.Conn.SetWriteDeadline(time.Now().Add(writeTimeout))
}

// SetWriteDeadline lets a handler set a deadline of its own, which then
// replaces writeTimeout until it is cleared.
func (c *limitedConn) SetWriteDeadline(deadline time.Time) error {
	c.ownDeadline.Store(!deadline.IsZero())
	return c.Conn.SetWriteDeadline(deadline)
}

func (c *limitedConn) Close() error {
	c.closing.Do(func() {
		c.releaseAnswer()
		if c.lingers.Load() && !c.hasLeft() {
			c.awaitRequest()
			linger(c.Conn)
		}
		c.listener.mu.Lock()
		c.leaveLocked()
		c.listener.mu.Unlock()
		c.closed = c.Conn.Close()
	})
	return c.closed
}

// linger ends the sending side and drops what the client still sends. Closing
// with unread data resets the connection, and the client may lose the answer.
func linger(conn net.Conn) {
	half, ok := conn.(interface{ CloseWrite() error })
	if !ok || half.CloseWrite() != nil || conn.SetReadDeadline(time.Now().Add(lingerTimeout)) != nil {
		return
	}
	_, _ = io.CopyN(io.Discard, struct{ io.Reader }{conn}, lingerBytes)
}

// answerOverflow answers a connection past the limit. A client that sends its
// request at once is answered at once; when too many of them wait, the oldest
// one gives way.
func (l *limitedListener) answerOverflow(raw net.Conn) {
	connectionWarnings.Fail(slog.LevelWarn, "connections", "full", "http: all %d connections are busy, so new requests answer 503; check for a client that opens too many connections", l.max)
	element, victim := l.addOverflow(raw)
	if victim != nil {
		closeLater(victim)
	}
	safego.Go("answering a connection past the limit", func() {
		defer raw.Close()
		defer l.removeOverflow(element)
		serveOverflow(raw)
	})
}

// addOverflow notes a connection past the limit, and returns the oldest one
// when it has to give way.
func (l *limitedListener) addOverflow(raw net.Conn) (element *list.Element, victim net.Conn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.overflow.Len() >= l.overflowMax {
		victim = l.overflow.Remove(l.overflow.Front()).(net.Conn)
	}
	return l.overflow.PushBack(raw), victim
}

func (l *limitedListener) removeOverflow(element *list.Element) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.overflow.Remove(element)
}

const (
	overflowHealthy = "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Type: application/json\r\nContent-Length: 15\r\n\r\n"
	overflowBody    = `{"status":"ok"}`
	overflowBusy    = "HTTP/1.1 503 Service Unavailable\r\nConnection: close\r\nRetry-After: 1\r\nContent-Length: 0\r\n\r\n"
)

func serveOverflow(conn net.Conn) {
	if conn.SetDeadline(time.Now().Add(overflowTimeout)) != nil {
		return
	}
	head := make([]byte, 0, maxHeaderBytes)
	for !bytes.Contains(head, []byte("\r\n\r\n")) {
		if len(head) == cap(head) {
			break
		}
		n, err := conn.Read(head[len(head):cap(head)])
		head = head[:len(head)+n]
		if err != nil {
			return
		}
	}
	answer := overflowBusy
	line, _, _ := bytes.Cut(head, []byte("\r\n"))
	method, target, _ := bytes.Cut(line, []byte(" "))
	target, _, _ = bytes.Cut(target, []byte(" "))
	target, _, _ = bytes.Cut(target, []byte("?"))
	if string(target) == healthPath {
		switch string(method) {
		case "GET":
			answer = overflowHealthy + overflowBody
		case "HEAD":
			answer = overflowHealthy
		}
	}
	if _, err := io.WriteString(conn, answer); err == nil {
		linger(conn)
	}
}
