package services

import (
	"context"
	"log/slog"
	"sync"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

const (
	// alwaysRoom is what a source gets also when others use all the room, and
	// extraRoom is what all sources together get that way.
	alwaysRoom = 100
	extraRoom  = 10000
)

// storedRoom limits the stored alerts that still have to be sent to a channel
// that can be reached. A database has no limit of its own, and a flood would
// fill it.
//
// held is what this process works on, exact at any time. counted is what the
// storage said others have or nobody does, and moved what this process has put
// there or taken from there since.
type storedRoom struct {
	mu                   sync.Mutex
	held, counted, moved map[string]int
	// during is what moved while a count runs; nil while none does.
	during map[string]int
}

func newStoredRoom() *storedRoom {
	return &storedRoom{held: map[string]int{}, moved: map[string]int{}}
}

// takenLocked returns the places in use, those of source and all.
func (r *storedRoom) takenLocked(source string) (own, total int) {
	return r.held[source] + max(0, r.counted[source]+r.moved[source]), sum(r.held) + max(0, sum(r.counted)+sum(r.moved))
}

func sum(numbers map[string]int) (total int) {
	for _, number := range numbers {
		total += number
	}
	return total
}

func change(numbers map[string]int, source string, by int) {
	if numbers == nil {
		return
	}
	if numbers[source] += by; numbers[source] == 0 {
		delete(numbers, source)
	}
}

// take gives source places for all need alerts of a request, or for none. A
// request with more than there can ever be room for is let in when nothing else
// of its source waits.
func (r *storedRoom) take(source string, need int) bool {
	if need == 0 {
		return true
	}
	all, each := config.GetConfig().WaitingAlertLimits()
	r.mu.Lock()
	defer r.mu.Unlock()
	own, total := r.takenLocked(source)
	switch {
	case total+need <= all && (own == 0 || own+need <= each):
	case total < all+extraRoom && (own == 0 || own+need <= alwaysRoom):
	default:
		deliveryWarnings.Fail(slog.LevelWarn, "room", "full", "incident: %d alerts of one sender and %d in all wait to be sent, so its next ones are refused and it has to send them again; check that your channels answer, and what sends so many alerts. Senders behind one ingress or proxy count as one: when they are many, raise alert.max_waiting_alerts_per_source (now %d) or alert.max_waiting_alerts (now %d)", own, total, each, all)
		return false
	}
	change(r.held, source, need)
	return true
}

// add counts one more alert, whether there is room or not: it is stored already.
func (r *storedRoom) add(source string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change(r.held, source, 1)
}

func (r *storedRoom) giveBack(source string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change(r.held, source, -1)
}

// putBack is for an alert that this process leaves in the storage for later.
func (r *storedRoom) putBack(source string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change(r.held, source, -1)
	r.movedLocked(source, 1)
}

// claimed is for one that this process took from the storage.
func (r *storedRoom) claimed(source string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.movedLocked(source, -1)
}

func (r *storedRoom) movedLocked(source string, by int) {
	change(r.moved, source, by)
	change(r.during, source, by)
}

func (r *storedRoom) startCount() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.during = map[string]int{}
}

// endCount takes over a new count. Without one the last is used, with what this
// process has moved since: what waits in a storage that does not answer does not
// get less.
func (r *storedRoom) endCount(counted map[string]int, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ok {
		r.counted, r.moved = counted, r.during
	}
	r.during = nil
}

// countFirst makes sure that the first alerts after a start are not let in
// before what waits in the storage was counted once, or could not be.
func (s *alertSender) countFirst(saved storage.Provider) {
	if s.counted.Load() {
		return // a count that runs now keeps no alert waiting
	}
	s.counting <- struct{}{}
	defer func() { <-s.counting }()
	if !s.counted.Load() {
		s.count(saved)
	}
}

// countOthers counts what waits in the storage and is not held here.
func (s *alertSender) countOthers(saved storage.Provider) {
	s.counting <- struct{}{}
	defer func() { <-s.counting }()
	s.count(saved)
}

func (s *alertSender) count(saved storage.Provider) {
	defer s.counted.Store(true)
	counter, ok := saved.(storage.DeliveryCounter)
	if !ok {
		return
	}
	all, _ := config.GetConfig().WaitingAlertLimits()
	s.room.startCount()
	counted, err := stored(&s.storage, storeLimit.get(), func(ctx context.Context) (map[string]int, error) {
		return counter.CountDeliveries(ctx, s.owner, all+extraRoom)
	})
	s.room.endCount(counted, err == nil)
	if err != nil {
		deliveryWarnings.Fail(slog.LevelWarn, "count", "storage", "incident: could not count the alerts that wait to be sent, so the limit for floods uses the last count; check the storage: %s", utils.SafeErrorText(err))
		return
	}
	deliveryWarnings.Clear("count", "incident: counting the alerts that wait to be sent works again")
}
