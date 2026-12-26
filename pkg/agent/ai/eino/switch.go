package eino

import (
	"context"
	"sync/atomic"
)

// aiSwitch answers whether a request may go to a provider now. It is one per
// process and asked for every request of every client this package builds, so
// an agent that does not look at the AI settings itself still obeys them.
var aiSwitch atomic.Pointer[func(context.Context) bool]

// SetSwitch sets what decides, for the context of a request, whether AI is on.
// While it says no, the request fails with core.ErrAIOff and nothing is sent.
// nil, the default, lets every request through: the caller then builds no
// client while AI is off.
func SetSwitch(on func(ctx context.Context) bool) {
	if on == nil {
		aiSwitch.Store(nil)
		return
	}
	aiSwitch.Store(&on)
}

func aiAllowed(ctx context.Context) bool {
	on := aiSwitch.Load()
	return on == nil || (*on)(ctx)
}

var offText atomic.Pointer[func() string]

// SetOffText sets what a user reads when a request was refused because AI is
// off. It should say where this deployment turns AI on.
func SetOffText(text func() string) {
	if text == nil {
		offText.Store(nil)
		return
	}
	offText.Store(&text)
}

func offMessage() string {
	if text := offText.Load(); text != nil {
		return (*text)()
	}
	return "AI is off, so Versus sent nothing to a model."
}
