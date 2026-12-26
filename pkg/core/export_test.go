package core

import "time"

// SetSendGraceForTest shortens the wait for a sender that ignores its
// deadline; the returned func restores it.
func SetSendGraceForTest(d time.Duration) func() {
	prev := sendGrace
	sendGrace = d
	return func() { sendGrace = prev }
}

// SetSendTimeoutForTest sets the workflow's send limit.
func (w *OnCallWorkflow) SetSendTimeoutForTest(d time.Duration) { w.sendTimeout = d }

// SendGrace is the wait for a sender that ignores its deadline.
func SendGrace() time.Duration { return sendGrace }
