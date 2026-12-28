package httpserver

import (
	"cmp"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"
)

const (
	// freeAnswer is the largest answer that needs no budget. It has the place of
	// the body, which is gone by then, and of the last answer in the memory of
	// its connection.
	freeAnswer = freeBody + keptBody
	// answerBudget holds the larger ones until their clients have taken them.
	answerBudget = 8 << 20
	// answerGrace is how long a client may take none of its answer before that
	// one may be dropped for others.
	answerGrace = 2 * time.Second

	// ListMemory and RecordMemory are what a handler uses at most while it makes
	// an answer of many short rows, or loads whole records. An incident of a few
	// hundred KiB with many small values takes most of RecordMemory.
	ListMemory   = 4 << 20
	RecordMemory = 16 << 20
	// readBudget is what all of these handlers use together.
	readBudget = 2 * RecordMemory
	// readCeiling keeps the rest of the memory for decoded alerts free of them,
	// so there is always room for ordinary alerts.
	readCeiling = objectBudget / 8 * 7

	answerRetryAfter = "2"
	busyAnswer       = `{"code":"busy","error":"Versus is sending too many large answers at the moment. Try again in a few seconds.","retryable":true}`
	budgetsKey       = "versus.budgets"
)

// answers is the memory of the answers that are made and not yet sent.
type answers struct {
	max  int64
	wait time.Duration

	mu    sync.Mutex
	held  int64
	conns map[*limitedConn]int64

	warnings logging.Throttle
}

func newAnswers(size int64) *answers {
	return &answers{max: size, wait: budgetWait, conns: make(map[*limitedConn]int64)}
}

// hold counts an answer until release. One that is larger than the whole budget
// is sent when no other is there. With must it is counted however little is free.
func (a *answers) hold(conn *limitedConn, size int, must bool) bool {
	cost := min(int64(size), a.max)
	a.mu.Lock()
	defer a.mu.Unlock()
	if over := a.held + cost - a.max/2; over > 0 {
		a.dropStalledLocked(over, conn.listener.now().Add(-answerGrace).UnixNano())
	}
	if a.held+cost > a.max && !must {
		return false
	}
	a.held += cost
	a.conns[conn] += cost
	conn.answers.Store(a)
	return true
}

// holdSoon waits shortly when there is no room. The answer is made already, so
// until then it takes its memory from what reads may use, or does not wait.
func (b *budgets) holdSoon(conn *limitedConn, size int) bool {
	if b.answers.hold(conn, size, false) {
		return true
	}
	cost := min(int64(size), b.answers.max)
	if !b.reads.takeNow(cost, b.reads.max) {
		return false
	}
	defer b.reads.give(cost)
	if !b.objects.takeNow(cost, readCeiling) {
		return false
	}
	defer b.objects.give(cost)
	expired := time.NewTimer(b.answers.wait)
	defer expired.Stop()
	check := time.NewTicker(budgetCheck)
	defer check.Stop()
	for {
		select {
		case <-check.C:
			if b.answers.hold(conn, size, false) {
				return true
			}
		case <-conn.gone:
			return false
		case <-expired.C:
			return b.answers.hold(conn, size, false)
		}
	}
}

// dropStalledLocked closes the connections whose clients took nothing since
// latest, longest first, until they give enough back. Their memory is free when
// the server has noticed, a moment later.
func (a *answers) dropStalledLocked(enough, latest int64) {
	var stalled []stalledConn
	for conn, cost := range a.conns {
		if conn.isEvicted() {
			enough -= cost
		} else if since := conn.writing.Load(); since != 0 && since <= latest {
			stalled = append(stalled, stalledConn{conn, since})
		}
	}
	slices.SortFunc(stalled, func(a, b stalledConn) int { return cmp.Compare(a.since, b.since) })
	for _, slow := range stalled {
		if enough <= 0 {
			return
		}
		if slow.conn.evict(slow.since) {
			enough -= a.conns[slow.conn]
			closeLater(slow.conn.Conn)
		}
	}
}

func (a *answers) release(conn *limitedConn) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.held -= a.conns[conn]
	delete(a.conns, conn)
}

// releaseAnswer gives the memory of the last answer back: it was sent, or its
// connection is closed.
func (c *limitedConn) releaseAnswer() {
	if a := c.answers.Swap(nil); a != nil {
		a.release(c)
	}
}

// bounded wraps the whole app and counts each large answer until its client has
// taken it. A client can ask for many of them and read none. Streams are not
// counted, because they are made as they are read. Only reads are refused: any
// other request has already done its work.
func (b *budgets) boundAnswers(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		next(ctx)
		conn, ok := ctx.Conn().(*limitedConn)
		if !ok || ctx.IsHead() || ctx.Response.IsBodyStream() {
			return
		}
		size := cap(ctx.Response.Body())
		if size <= freeAnswer {
			return
		}
		if !ctx.IsGet() {
			b.answers.hold(conn, size, true)
			return
		}
		if b.holdSoon(conn, size) {
			return
		}
		b.answers.warnings.Fail(slog.LevelWarn, "answers", "full", "http: large answers that clients have not read use all the memory set aside for them, so requests for more answer 503; check for a client that asks for many pages and does not read them")
		refuseAnswer(&ctx.Response)
	}
}

func refuseAnswer(answer *fasthttp.Response) {
	for _, about := range []string{fiber.HeaderContentDisposition, fiber.HeaderContentEncoding, fiber.HeaderETag, fiber.HeaderLastModified, fiber.HeaderCacheControl} {
		answer.Header.Del(about)
	}
	answer.ResetBody()
	answer.SetStatusCode(fiber.StatusServiceUnavailable)
	answer.Header.Set(fiber.HeaderRetryAfter, answerRetryAfter)
	answer.Header.SetContentType(fiber.MIMEApplicationJSON)
	answer.SetBodyString(busyAnswer)
}

// LargeRead goes before a handler that needs up to memory, ListMemory or
// RecordMemory, to make its answer. Only so many of them run at once. The others
// wait shortly.
func LargeRead(memory int64) fiber.Handler {
	return func(c *fiber.Ctx) error { return largeRead(c, memory, false) }
}

// SlowRead is LargeRead for a handler that may take seconds, such as a search.
// Those get at most half of the memory, so they never keep all others waiting.
func SlowRead(memory int64) fiber.Handler {
	return func(c *fiber.Ctx) error { return largeRead(c, memory, true) }
}

func largeRead(c *fiber.Ctx, memory int64, slow bool) error {
	shared, ok := c.Locals(budgetsKey).(*budgets)
	if !ok {
		return c.Next()
	}
	var gone <-chan struct{}
	if conn, ok := c.Context().Conn().(*limitedConn); ok {
		gone = conn.gone
	}
	type share struct {
		*budget
		ceiling int64
	}
	shares := []share{{shared.reads, shared.reads.max}, {shared.objects, readCeiling}}
	if slow {
		shares = append([]share{{shared.slowReads, shared.slowReads.max}}, shares...)
	}
	for _, from := range shares {
		if !from.take(memory, from.ceiling, gone) {
			shared.answers.warnings.Fail(slog.LevelWarn, "reads", "full", "http: too many requests for large lists and records at once, so some of them answer 503; check for a client that sends too many")
			refuseAnswer(&c.Context().Response)
			return nil
		}
		defer from.give(memory)
	}
	return c.Next()
}
