package services

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// storeLimit bounds one storage call on the way of an alert.
var storeLimit = newTimeLimit(storage.IncidentCallTimeout)

// timeLimit is a limit that a test can change while something still reads it.
type timeLimit struct{ value atomic.Int64 }

func newTimeLimit(d time.Duration) *timeLimit {
	l := &timeLimit{}
	l.set(d)
	return l
}

func (l *timeLimit) set(d time.Duration) { l.value.Store(int64(d)) }

func (l *timeLimit) get() time.Duration { return time.Duration(l.value.Load()) }

// callLane is a kind of storage call. Each has places of its own, so many calls
// of one kind never keep another from the storage.
type callLane int

const (
	// urgentCalls say who works on an alert and whether to page.
	urgentCalls callLane = iota
	// workCalls read alerts to send and write how that went.
	workCalls
	// newCalls store new alerts.
	newCalls
	callLanes
)

// maxStoreCalls bounds the calls that run at the same time, those nobody waits
// for any more included. A disk that hangs would otherwise collect them.
var maxStoreCalls = [callLanes]int{urgentCalls: 1024, workCalls: 512, newCalls: 256}

// newCallWait is how long a new alert waits for a place.
const newCallWait = time.Second

const (
	// outageAfter is how long the storage fails without a break before that
	// counts as an outage, and not as a slow or lost call.
	outageAfter = 10 * time.Second
	// blindAfter is how long the storage fails before on-call is paged
	// after asking it only once. It is longer than outageAfter: a replica that comes out of the
	// same outage waits before it takes pages over, so this one can tell first.
	blindAfter = 15 * time.Second
)

var (
	errStoreSlow = errors.New("the storage did not answer in time")
	errStoreBusy = errors.New("too many calls already wait for the storage")
)

// storeCalls runs storage calls that alerts must not wait for, and remembers
// how long they have been failing.
type storeCalls struct {
	mu    sync.Mutex
	lanes [callLanes]chan struct{}
	// failingSince is when the first call began of those that failed since the
	// last one that worked; zero while calls work.
	failingSince, failedAt, workedAt time.Time
	// recoveredAt is when the last outage ended.
	recoveredAt time.Time
}

// do is doIn for an urgent call.
func (s *storeCalls) do(limit time.Duration, call func(ctx context.Context) error) error {
	return s.doIn(urgentCalls, limit, call)
}

// doIn runs call and returns by limit, also when call ignores its context. call
// must not write to anything its caller reads after an error. The answer is
// errStoreBusy when the storage works and only had no turn for it.
func (s *storeCalls) doIn(in callLane, limit time.Duration, call func(ctx context.Context) error) error {
	if limit <= 0 {
		return errStoreSlow
	}
	lane := s.lane(in)
	if !s.enter(in, lane) {
		if s.isDown() {
			return errStoreSlow
		}
		return errStoreBusy
	}
	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	done := make(chan error, 1)
	safego.Go("incident: storage", func() {
		err := safego.ErrPanic
		defer func() { <-lane; done <- err }()
		err = call(ctx)
	})
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		select {
		case err = <-done:
		default:
			err = errStoreSlow
		}
	}
	if errors.Is(err, storage.ErrTooManyWrites) && s.workedSince(began) {
		return errStoreBusy
	}
	s.note(began, isStoreFailure(err) && !storage.RefusesRecord(err))
	return err
}

func (s *storeCalls) note(began time.Time, failed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	switch {
	case failed:
		s.failedAt = now
		if s.failingSince.IsZero() {
			s.failingSince = began
			if s.workedAt.After(began) {
				s.failingSince = s.workedAt // other calls worked meanwhile
			}
		}
	default:
		if !s.failingSince.IsZero() && now.Sub(s.failingSince) >= outageAfter {
			s.recoveredAt = now
		}
		s.workedAt, s.failingSince = now, time.Time{}
	}
}

// isDown reports whether the storage has been failing for long and still was a
// moment ago, so that asking it again now would only cost time. One slow call
// is no reason.
func (s *storeCalls) isDown() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.failingSince.IsZero() && time.Since(s.failingSince) >= blindAfter && time.Since(s.failedAt) < storeLimit.get()
}

// failedSince reports whether a call failed after t.
func (s *storeCalls) failedSince(t time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failedAt.After(t)
}

// settling reports whether there is an outage, or one ended less than period
// ago: other replicas may still have to say what they are working on.
func (s *storeCalls) settling(period time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.failingSince.IsZero() && time.Since(s.failingSince) >= outageAfter ||
		!s.recoveredAt.IsZero() && time.Since(s.recoveredAt) < period
}

func (s *storeCalls) lane(in callLane) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lanes[in] == nil {
		s.lanes[in] = make(chan struct{}, maxStoreCalls[in])
	}
	return s.lanes[in]
}

func (s *storeCalls) enter(in callLane, lane chan struct{}) bool {
	select {
	case lane <- struct{}{}:
		return true
	default:
	}
	if in != newCalls || s.isDown() {
		return false
	}
	limit := time.NewTimer(newCallWait)
	defer limit.Stop()
	select {
	case lane <- struct{}{}:
		return true
	case <-limit.C:
		return false
	}
}

func (s *storeCalls) running() (calls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, lane := range s.lanes {
		calls += len(lane)
	}
	return calls
}

func (s *storeCalls) workedSince(t time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.workedAt.After(t)
}

// isStoreFailure tells a storage that does not work from an answer it gave.
func isStoreFailure(err error) bool {
	for _, answer := range []error{storage.ErrNotFound, storage.ErrDeliveryTaken, storage.ErrDeliveryMissing, storage.ErrDeliveryExists,
		storage.ErrIncidentExists, storage.ErrHistoryFull, storage.ErrReadOnlyIncident, storage.ErrUnsupported} {
		if errors.Is(err, answer) {
			return false
		}
	}
	var news storage.DeliveryDoneElsewhere
	return err != nil && !errors.As(err, &news)
}

// stored runs an urgent call that returns a value.
func stored[T any](s *storeCalls, limit time.Duration, call func(ctx context.Context) (T, error)) (T, error) {
	return storedIn(s, urgentCalls, limit, call)
}

func storedIn[T any](s *storeCalls, in callLane, limit time.Duration, call func(ctx context.Context) (T, error)) (T, error) {
	result := make(chan T, 1)
	err := s.doIn(in, limit, func(ctx context.Context) error {
		value, err := call(ctx)
		result <- value
		return err
	})
	if err != nil {
		var none T
		return none, err
	}
	return <-result, nil
}
