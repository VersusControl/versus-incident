package common

import (
	"errors"

	"golang.org/x/sync/semaphore"
)

// Rendering makes several copies of what an alert holds. Many large alerts at
// once, each for every channel, would take more memory than Versus commonly
// has, so together they get turns.

const (
	// maxRenderedAtOnce is how much alert content is rendered at once, over all
	// channels. A larger alert is rendered alone.
	maxRenderedAtOnce = 2 << 20
	// minTurnBytes is the smallest content that waits for a turn. The lanes
	// send 16 alerts at once to each channel, so what is smaller stays under
	// one megabyte for each.
	minTurnBytes = 64 << 10
)

// errNoTurn ends the wait of an alert whose time to be sent is over.
var errNoTurn = errors.New("other large alerts were rendered all the time")

// renderTurns is first come, first served, so a large alert is not passed by
// small ones for ever.
var renderTurns = semaphore.NewWeighted(maxRenderedAtOnce)

// inTurn runs render when there is room for content. The wait is not part of
// the time a render may take. It ends with the time of one send, and with
// Versus; then render does not run and errNoTurn is the result.
func (s *sendScope) inTurn(content map[string]interface{}, render func() error) error {
	size := min(contentBytes(content), maxRenderedAtOnce)
	if size < minTurnBytes {
		return render()
	}
	ctx, cancel := s.begin()
	defer cancel()
	if renderTurns.Acquire(ctx, size) != nil {
		return errNoTurn
	}
	defer renderTurns.Release(size)
	return render()
}

// contentBytes is about the memory of a content: its texts, and something for
// each value and each object. An alert of very many objects is large, however
// short it is as JSON.
func contentBytes(value interface{}) int64 {
	const each, object = 32, 256
	size := int64(each)
	switch v := value.(type) {
	case string:
		size += int64(len(v))
	case []string:
		for _, text := range v {
			size += each + int64(len(text))
		}
	case []interface{}:
		for _, entry := range v {
			size += contentBytes(entry)
		}
	case []map[string]interface{}:
		for _, entry := range v {
			size += contentBytes(entry)
		}
	case map[string]interface{}:
		size += object
		for name, entry := range v {
			size += int64(len(name)) + contentBytes(entry)
		}
	}
	return size
}
