package services

import (
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// While a lone alert is sent no other one is, it does not wait for those that
// come after it, and between two lone ones those that waited have their turn.
func TestLoneTurn_IsAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		turn := newLoneTurn()
		var mu sync.Mutex
		var began []string
		start := func(name string, alone bool) {
			go func() {
				turn.enter(alone)
				mu.Lock()
				defer mu.Unlock()
				began = append(began, name)
			}()
			synctest.Wait()
		}
		expect := func(want ...string) {
			t.Helper()
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(began, want) {
				t.Fatalf("started %v, want %v", began, want)
			}
		}
		start("a", false)
		start("b", false)
		expect("a", "b")
		start("lone 1", true)
		start("c", false)
		start("lone 2", true)
		expect("a", "b")
		turn.leave(false)
		expect("a", "b")
		turn.leave(false)
		expect("a", "b", "lone 1")
		turn.leave(true)
		expect("a", "b", "lone 1", "c")
		turn.leave(false)
		expect("a", "b", "lone 1", "c", "lone 2")
		turn.leave(true)
	})
}

// While a result is written that says no send is in progress, the next send is
// not taken for counted: it is counted again before it starts.
func TestMarkSend_NotCountedOnceTheCountIsTakenBack(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	d := missingAlerts(t, saved, 1)[0]
	d.crashes, d.suspect, d.marked = 1, true, true
	if w, ok := d.toWrite(); !ok || w.left.Crashes != 1 || d.isMarked() {
		t.Fatalf("still counted while %+v is written", w.left)
	}
	d.states[0].running = true
	d.marked = true
	if w, ok := d.toWrite(); !ok || w.left.Crashes != 2 || !d.isMarked() {
		t.Fatalf("the count is given up while %+v is written", w.left)
	}
}

// Alerts that may end the process have a lane of their own, so while one waits
// for its turn it takes no place of the others.
func TestLoneTurn_WaitsInALaneOfItsOwn(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	d := takenAlert(t, useHookStore(t))
	lane := d.sender.lane("lark")
	if d.laneOf(0) != lane {
		t.Error("an innocent alert is not in the lane of its channel")
	}
	d.crashes = 1
	if d.laneOf(0) == lane || d.laneOf(0) != d.laneOf(1) {
		t.Error("a suspect one is in the lane of its channel")
	}
}
