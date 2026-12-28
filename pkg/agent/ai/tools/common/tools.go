// Package tools contains cross-cutting read-only AI tools backed by external sources.
package tools

import (
	"context"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
)

// SignalReader is the read-only slice of configured signal sources used by tools.
type SignalReader interface {
	Sources() []string
	Pull(ctx context.Context, source string, since time.Time) ([]core.Signal, error)
}

// LineRedactor scrubs sensitive substrings before they reach a model.
type LineRedactor interface {
	Scrub(s string) string
}

// ServiceExtractor extracts an operator-configured service name from a message.
type ServiceExtractor interface {
	Extract(message string) string
}
