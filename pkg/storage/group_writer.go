package storage

import (
	"errors"
	"sync"
)

// groupWriter lets saves that arrive while a file is being written share the
// next write. A save waits for at most the write in progress and the one after
// it, however many saves wait with it.
type groupWriter struct {
	writing sync.Mutex // held during a write

	mu      sync.Mutex
	waiting *writeGroup // the saves the next write covers; nil when there are none
}

type writeGroup struct {
	done chan struct{}
	err  error
}

var errWriteStopped = errors.New("the write stopped on an internal error")

// commit returns once a write that began after the call has finished, with the
// result of that write. The caller has already changed what write puts on disk.
// write runs in the first save of the group.
func (w *groupWriter) commit(write func() error) error {
	w.mu.Lock()
	group, first := w.waiting, w.waiting == nil
	if first {
		group = &writeGroup{done: make(chan struct{}), err: errWriteStopped}
		w.waiting = group
	}
	w.mu.Unlock()
	if !first {
		<-group.done
		return group.err
	}

	w.writing.Lock()
	defer func() {
		w.writing.Unlock()
		close(group.done)
	}()
	// The write is about to look at the records: later saves need another one.
	w.mu.Lock()
	w.waiting = nil
	w.mu.Unlock()
	group.err = write()
	return group.err
}
