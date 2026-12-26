package storage

import (
	"context"
	"syscall"

	"golang.org/x/sys/unix"
)

// limitUnconfirmedData ends a connection whose peer does not confirm what was
// sent. Keepalive does not cover that: Linux tries again for 15 minutes.
func limitUnconfirmedData(_ context.Context, network, _ string, conn syscall.RawConn) error {
	if network == "unix" {
		return nil
	}
	var failed error
	err := conn.Control(func(fd uintptr) {
		failed = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(deadConnectionAfter.Milliseconds()))
	})
	if err != nil {
		return err
	}
	return failed
}
