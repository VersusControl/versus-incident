package storage

import (
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// waitForGroup counts the saves that wait for the write of another one. Such a
// save has joined the group: it can't become the first of the next.
func waitForGroup() int {
	buf := make([]byte, 4<<20)
	joined := 0
	for _, stack := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if state, _, _ := strings.Cut(stack, "\n"); strings.Contains(state, "chan receive") && strings.Contains(stack, "(*groupWriter).commit(") {
			joined++
		}
	}
	return joined
}

// insideCommit counts the goroutines that are saving.
func insideCommit() int {
	buf := make([]byte, 4<<20)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), "(*groupWriter).commit(")
}

// Saves that wait together share one write, and each returns only after a
// write that has its change.
func TestGroupWriter_WaitingSavesShareOneWrite(t *testing.T) {
	var writer groupWriter
	var mu sync.Mutex
	changed, written := map[int]bool{}, map[int]bool{}
	var writes atomic.Int32
	hold := make(chan struct{})
	write := func() error {
		if writes.Add(1) == 1 {
			<-hold
		}
		mu.Lock()
		defer mu.Unlock()
		for id := range changed {
			written[id] = true
		}
		return nil
	}
	const saves = 50
	var done sync.WaitGroup
	save := func(id int) {
		defer done.Done()
		mu.Lock()
		changed[id] = true
		mu.Unlock()
		if err := writer.commit(write); err != nil {
			t.Errorf("save %d: %v", id, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if !written[id] {
			t.Errorf("save %d returned before it was written", id)
		}
	}
	done.Add(saves + 1)
	go save(0)
	eventually(t, "the first write runs", func() bool { return writes.Load() == 1 })
	for id := range saves {
		go save(id + 1)
	}
	eventually(t, "every save waits", func() bool { return insideCommit() == saves+1 })
	close(hold)
	done.Wait()
	// One for the first save and one for the rest; a save that had not joined
	// yet when the write began needs another.
	if got := writes.Load(); got > 5 {
		t.Fatalf("%d writes for %d saves that waited together", got, saves+1)
	}
}

// Everyone that shares a failed write learns it, and a write that panics
// leaves the next one possible.
func TestGroupWriter_FailureReachesEverySave(t *testing.T) {
	var writer groupWriter
	full := errors.New("disk full")
	if err := writer.commit(func() error { return full }); !errors.Is(err, full) {
		t.Fatalf("err = %v, want %v", err, full)
	}

	hold, started := make(chan struct{}), make(chan struct{})
	results := make(chan error, 2)
	go func() { results <- writer.commit(func() error { close(started); <-hold; return nil }) }()
	waitFor(t, started, "the running write")
	stop := func() error { panic("boom") }
	for range 2 {
		go func() {
			defer func() { _ = recover() }()
			results <- writer.commit(stop)
		}()
	}
	// The running write waits for hold in the test, and also shows as inside
	// commit.
	eventually(t, "one save in the group of the other", func() bool { return waitForGroup() == 2 })
	close(hold)
	if err := waitFor(t, results, "the running save"); err != nil {
		t.Fatal(err)
	}
	if err := waitFor(t, results, "the save that shared the panicking write"); err == nil {
		t.Fatal("a save that was not written reported success")
	}
	if err := writer.commit(func() error { return nil }); err != nil {
		t.Fatalf("the write after a panic: %v", err)
	}
}
