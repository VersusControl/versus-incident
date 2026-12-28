package storage

import (
	"net"
	"time"

	"github.com/jackc/pgx/v5"
)

// A connection to a database that is gone, for example after a network cut or
// a host that lost its power, ends by itself after about this long. There is
// no such limit on a query: a long one on a healthy connection may go on.
const deadConnectionAfter = 30 * time.Second

// EndDeadConnections makes the connections of cfg end by themselves when the
// database is gone, like those of the storage. Queries get no time limit. Call
// it after ConnectTimeout is set.
func EndDeadConnections(cfg *pgx.ConnConfig) {
	cfg.DialFunc = (&net.Dialer{
		Timeout: cfg.ConnectTimeout,
		// An idle connection, or one that waits for an answer.
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: deadConnectionAfter / 2, Interval: deadConnectionAfter / 6, Count: 3},
		// One with data under way that nobody confirms.
		ControlContext: limitUnconfirmedData,
	}).DialContext
}
