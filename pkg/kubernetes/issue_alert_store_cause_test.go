package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// An alert run that failed in its own store reads and writes warns that the
// database did not answer, once per throttle window, never naming the alert
// channel; a channel failure keeps the channel warning.
func TestIssueAlertStoreFailureNamesTheDatabase(t *testing.T) {
	logs := captureLogLines(t, "info")
	clock := newFakeClock()
	isolateProblems(t, 10*time.Minute, clock.Now)
	service := NewService(nil, Scope{OrgID: "default", ClusterID: "alerts"}, 0)
	stalled := issueAlertStore(fmt.Errorf("storage: read blob %q: %w", "settings", context.DeadlineExceeded))
	service.logIssueAlertDelivery(stalled)
	service.logIssueAlertDelivery(stalled)
	want := `WARN kubernetes: cluster "alerts" issue alerts are waiting: the database did not answer in time; they are sent once it answers; check the database's load and free connections`
	if lines := logs.all(); len(lines) != 1 || lines[0] != want {
		t.Fatalf("store timeout lines = %q", lines)
	}
	service.logIssueAlertDelivery(nil)
	clock.advance(11 * time.Minute)
	service.logIssueAlertDelivery(errors.New("webhook answered 500"))
	lines := logs.all()
	if last := lines[len(lines)-1]; !strings.Contains(last, "check the issue alert channel settings") {
		t.Fatalf("a channel failure logged %q, want the channel warning", last)
	}
	for _, line := range lines[:len(lines)-1] {
		if strings.Contains(line, "channel") {
			t.Fatalf("a store failure blamed the channel: %q", line)
		}
	}
}
