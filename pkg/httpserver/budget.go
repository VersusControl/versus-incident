package httpserver

import (
	"container/list"
	"net"
	"sync"
	"time"
)

const (
	// smallBody is the largest body that uses the budget kept for small ones.
	smallBody = 64 << 10
	// freeBody is the largest body that needs no budget.
	freeBody          = 8 << 10
	smallUploadBudget = 8 << 20
	largeUploadBudget = 32 << 20
	objectBudget      = 64 << 20
	arrayBudget       = 32 << 20
	maxUnpackers      = 32
	uploadGrace       = time.Second
	budgetWait        = 2 * time.Second
	budgetCheck       = 250 * time.Millisecond
	// bytesPerBodyByte and bytesPerValue estimate a decoded alert: its strings
	// are copied for decoding, storing, rendering and sending, and each value
	// costs a map or slice entry and its boxed value.
	bytesPerBodyByte = 4
	bytesPerValue    = 200
	// cheapAlert is the highest cost of an ordinary alert, and costlyAlert the
	// lowest cost of one that few senders need.
	cheapAlert  = 64 << 10
	costlyAlert = 512 << 10
)

// budgets is the memory all requests in progress may hold together.
type budgets struct {
	// small and large hold bodies, from the first byte until they are parsed.
	small, large *budget
	// unpackers bounds how many gzip bodies are unpacked at the same time.
	unpackers chan struct{}
	// objects and arrays hold decoded alerts until the handler releases them or
	// returns. Arrays are apart because one of them takes much longer.
	objects, arrays *budget
	// reads counts what LargeRead takes of objects, and slowReads the part of
	// it that SlowRead takes.
	reads, slowReads *budget
	// answers holds what is made and not yet sent.
	answers *answers
}

func newBudgets() *budgets {
	return &budgets{
		small:     newBudget(smallUploadBudget),
		large:     newBudget(largeUploadBudget),
		objects:   newBudget(objectBudget),
		arrays:    newBudget(arrayBudget),
		reads:     newBudget(readBudget),
		slowReads: newBudget(readBudget / 2),
		answers:   newAnswers(answerBudget),

		unpackers: make(chan struct{}, maxUnpackers),
	}
}

// budget is one amount of memory shared by requests. A request that finds it
// used up waits shortly for a share.
type budget struct {
	max   int64
	wait  time.Duration
	grace time.Duration

	mu    sync.Mutex
	held  int64
	freed chan struct{}
	// uploads are the shares whose body is still arriving, oldest first.
	uploads list.List
}

func newBudget(size int64) *budget {
	return &budget{max: size, wait: budgetWait, grace: uploadGrace, freed: make(chan struct{})}
}

// take reserves n while no more than ceiling is held, and waits shortly when it
// does not fit. The upload that has been arriving longest, and at least for the
// grace period, is then closed: an honest upload takes far less, so what is
// left there are the ones that hold memory and send nothing. gone ends the wait
// when the client has left; nil means it is not known.
func (b *budget) take(n, ceiling int64, gone <-chan struct{}) bool {
	if b.takeNow(n, ceiling) {
		return true
	}
	expired := time.NewTimer(b.wait)
	defer expired.Stop()
	check := time.NewTicker(budgetCheck)
	defer check.Stop()
	for {
		taken, freed, victim := b.takeOrDrop(n, ceiling)
		if taken {
			return true
		}
		if victim != nil {
			closeLater(victim)
		}
		select {
		case <-freed:
		case <-check.C:
		case <-gone:
			return false
		case <-expired.C:
			return false
		}
	}
}

// takeOrDrop reserves n if it fits. If not, it returns the channel closed at
// the next release, and the connection of the upload to close, if one is due.
func (b *budget) takeOrDrop(n, ceiling int64) (taken bool, freed <-chan struct{}, victim net.Conn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held+n <= ceiling {
		b.held += n
		return true, nil, nil
	}
	if oldest := b.uploads.Front(); oldest != nil {
		if slow := oldest.Value.(*uploadShare); time.Since(slow.started) >= b.grace {
			slow.dropped = true
			victim = slow.conn
			b.uploads.Remove(oldest)
		}
	}
	return false, b.freed, victim
}

func (b *budget) takeNow(n, ceiling int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held+n > ceiling {
		return false
	}
	b.held += n
	return true
}

func (b *budget) heldNow() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held
}

func (b *budget) give(n int64) {
	if n == 0 {
		return
	}
	b.mu.Lock()
	b.held -= n
	close(b.freed)
	b.freed = make(chan struct{})
	b.mu.Unlock()
}

// uploadShare is the part of the upload budgets one body holds. The first
// freeBody bytes are not counted: the connection limit bounds them, so a body
// that small is never refused. A share starts in the budget for small bodies
// and moves to the other one when it outgrows it.
type uploadShare struct {
	budgets *budgets
	conn    net.Conn

	in   *budget
	held int64
	// started and element are set while the body is arriving.
	started time.Time
	element *list.Element
	// dropped is set, under in.mu, when the upload was closed to free memory.
	dropped bool
}

// arriving puts the body on the list of uploads that may be closed.
func (s *uploadShare) arriving() {
	if s.conn == nil || s.in == nil {
		return
	}
	s.in.mu.Lock()
	defer s.in.mu.Unlock()
	s.started = time.Now()
	s.element = s.in.uploads.PushBack(s)
}

// arrived takes it off again. It reports false when the upload was closed in
// the meantime: its client has seen no answer and will send it again.
func (s *uploadShare) arrived() bool {
	if s.element != nil {
		s.in.remove(s.element)
		s.element = nil
	}
	return !s.dropped
}

func (b *budget) remove(upload *list.Element) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.uploads.Remove(upload)
}

// growTo reserves memory for size bytes. wait says whether to wait for it. A
// body that moves to the budget for large ones keeps its small share until it
// has the new one, because its buffer is still there. Nobody waits for the
// small budget while holding the large one, so the two can't block each other.
func (s *uploadShare) growTo(size int, wait bool) bool {
	if size <= freeBody || int64(size) <= s.held {
		return true
	}
	need := s.budgets.small
	if size > smallBody {
		need = s.budgets.large
	}
	more := int64(size)
	if s.in == need {
		more -= s.held
	}
	taken := need.takeNow(more, need.max)
	if !taken && wait {
		// Waiting for memory is not the client's fault.
		if !s.arrived() {
			return false
		}
		var gone <-chan struct{}
		if conn, ok := s.conn.(*limitedConn); ok {
			gone = conn.gone
		}
		taken = need.take(more, need.max, gone)
	}
	if !taken {
		return false
	}
	if s.in != need {
		inTime := s.arrived()
		if s.in != nil {
			s.in.give(s.held)
		}
		s.in, s.held = need, more
		return inTime
	}
	s.held = int64(size)
	return true
}

func (s *uploadShare) shrinkTo(size int) {
	if size <= freeBody {
		size = 0
	}
	if less := s.held - int64(size); less > 0 {
		s.in.give(less)
		s.held -= less
	}
}

func (s *uploadShare) release() {
	s.arrived()
	s.shrinkTo(0)
}

// decodedCost estimates the memory an alert needs from decoding to sending.
func decodedCost(size, values int) int64 {
	return bytesPerBodyByte*int64(size) + bytesPerValue*int64(values)
}

// admitDecoded reserves memory for a decoded alert and returns how to give it
// back, which may be called more than once. Costly alerts together get half of
// the budget and all but the cheap ones three quarters, so there is always room
// for ordinary alerts.
func (b *budgets) admitDecoded(size int, shape jsonShape) (release func(), ok bool) {
	in := b.objects
	if shape.array {
		in = b.arrays
	}
	cost, ceiling := decodedCost(size, shape.values), in.max
	switch {
	case cost >= costlyAlert:
		ceiling = in.max / 2
	case cost > cheapAlert:
		ceiling = in.max / 4 * 3
	}
	// With a raised size limit one alert may cost more than its share. It is
	// then handled alone.
	cost = min(cost, ceiling)
	if in == b.objects && ceiling < in.max {
		// What reads hold takes nothing from the share of these alerts, so an
		// alert is not refused because a page waits for a slow database. The part
		// for ordinary alerts stays free.
		ceiling = min(ceiling+b.reads.heldNow(), readCeiling)
	}
	if !in.take(cost, ceiling, nil) {
		return nil, false
	}
	return sync.OnceFunc(func() { in.give(cost) }), true
}
