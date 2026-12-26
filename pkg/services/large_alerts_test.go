package services

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// Large alerts that are kept in memory leave room for others, and the first of
// them may use all of it.
func TestKeptGate_LargeAlertsLeaveRoom(t *testing.T) {
	g := newKeptGate()
	const large = 4 << 20
	kept := 0
	for ; kept < 100; kept++ {
		if _, ok := g.tryTake(large); !ok {
			break
		}
	}
	if want := keptMemory / 4 * 3 / large; kept != want {
		t.Fatalf("%d large alerts are kept, want %d", kept, want)
	}
	for used := 0; used+largeCost <= keptMemory/4; used += largeCost {
		if _, ok := g.tryTake(largeCost); !ok {
			t.Fatalf("a small alert has no room after %d bytes of small ones", used)
		}
	}
	if _, ok := newKeptGate().tryTake(keptMemory); !ok {
		t.Fatal("the largest alert has no room when nothing else is kept")
	}
}

// In a lane the large alerts of a sender take turns with its small ones, so a
// small one waits behind at most one large one for its turn. That stays so when
// another process goes on with them.
func TestLargeAlerts_TakeTurnsWithSmallOnesOfTheSameSender(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	saved := useHookStore(t)
	alertSends.tendEvery = time.Hour
	alerts := missingAlerts(t, saved, 5)
	hold := make(chan struct{})
	lane := newSendLane()
	lane.sends = 1
	order := make(chan string, 6)
	lane.add(&sendTask{source: "other", targets: []string{"x"}, run: func() time.Duration { <-hold; return 0 }})
	for i, d := range alerts {
		name := "small"
		if d.setCost(largeCost); i < 4 {
			d.setCost(largeCost + 1)
			name = "large"
		}
		left := d.leftToSave()
		if left.State.Large != (i < 4) {
			t.Fatalf("alert %d is stored as large: %t", i, left.State.Large)
		}
		if name := alertSends.resumed(saved, d.pending, left).queueName(); name != d.queueName() {
			t.Fatalf("alert %d waits in another row after it was taken over", i)
		}
		lane.add(&sendTask{source: d.queueName(), targets: []string{"x"}, run: func() time.Duration { order <- name; return 0 }})
	}
	close(hold)
	var sent []string
	for range alerts {
		sent = append(sent, <-order)
	}
	if at := slices.Index(sent, "small"); at > 1 {
		t.Fatalf("the small alert is sent after %d large ones: %s", at, strings.Join(sent, ", "))
	}
	if alerts[0].share != alerts[4].share {
		t.Fatal("the alerts are not of the same sender")
	}
}
