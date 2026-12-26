//go:build linux || darwin

package storage

import (
	"net"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
	"golang.org/x/sys/unix"
)

// Every connection of the storage ends by itself when the database is gone.
func TestPostgresPool_ConnectionsNoticeADeadDatabase(t *testing.T) {
	dsn, _ := silentPostgres(t, true)
	db := openPostgresPool(dsn)
	defer db.Close()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	probes := 0
	if err := conn.Raw(func(driver any) error {
		raw, err := driver.(*stdlib.Conn).Conn().PgConn().Conn().(*net.TCPConn).SyscallConn()
		if err != nil {
			return err
		}
		var failed error
		err = raw.Control(func(fd uintptr) { probes, failed = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_KEEPCNT) })
		if err != nil {
			return err
		}
		return failed
	}); err != nil {
		t.Fatal(err)
	}
	if probes != 3 {
		t.Fatalf("a connection counts as dead after %d probes without an answer, want 3", probes)
	}
}
