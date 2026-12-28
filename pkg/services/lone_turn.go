package services

import "sync"

// loneTurn lets an alert that may end the process be sent while no other one is
// going to a channel. The others would be repeated after that, and it would be
// unclear which of them did it. Pages do not wait for it.
type loneTurn struct {
	mu      sync.Mutex
	changed *sync.Cond
	sending int  // others that are being sent
	wants   bool // one waits until these are done, and no other starts
	alone   bool
	// waiting are others that wait, and owed those of them that are next because
	// a lone one was before them.
	waiting, owed int
}

func newLoneTurn() *loneTurn {
	t := &loneTurn{}
	t.changed = sync.NewCond(&t.mu)
	return t
}

// enter waits until the send may start. After each lone one, those that waited
// for it have their turn before the next.
func (t *loneTurn) enter(alone bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !alone {
		if t.alone || t.wants {
			t.waiting++
			for t.owed == 0 {
				t.changed.Wait()
			}
			t.waiting--
			t.owed--
			t.changed.Broadcast()
		}
		t.sending++
		return
	}
	for t.wants || t.alone || t.owed > 0 {
		t.changed.Wait()
	}
	t.wants = true
	for t.sending > 0 {
		t.changed.Wait()
	}
	t.wants, t.alone = false, true
}

func (t *loneTurn) leave(alone bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if alone {
		t.alone = false
		t.owed = t.waiting
	} else {
		t.sending--
	}
	t.changed.Broadcast()
}
