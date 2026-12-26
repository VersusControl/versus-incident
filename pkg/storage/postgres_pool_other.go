//go:build !linux

package storage

import (
	"context"
	"syscall"
)

// limitUnconfirmedData has no equal here; the system's own limit counts.
func limitUnconfirmedData(context.Context, string, string, syscall.RawConn) error { return nil }
