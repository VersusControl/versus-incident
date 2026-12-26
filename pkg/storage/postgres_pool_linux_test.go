package storage

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
	"golang.org/x/sys/unix"
)

// Every connection carries the settings that end it when the database's host
// is gone.
func TestPostgresConnectionsEndWhenTheHostIsGone(t *testing.T) {
	dsn, _ := silentPostgres(t, true)
	conn, err := postgresConnector(dsn).Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	file, err := conn.(*stdlib.Conn).Conn().PgConn().Conn().(interface{ File() (*os.File, error) }).File()
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for name, option := range map[string]struct{ level, name, want int }{
		"keepalive":        {unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1},
		"keepalive idle":   {unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, 15},
		"keepalive probes": {unix.IPPROTO_TCP, unix.TCP_KEEPCNT, 3},
		"unconfirmed data": {unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, 30000},
	} {
		if got, err := unix.GetsockoptInt(int(file.Fd()), option.level, option.name); err != nil || got != option.want {
			t.Errorf("%s = %d, %v; want %d", name, got, err, option.want)
		}
	}
}
