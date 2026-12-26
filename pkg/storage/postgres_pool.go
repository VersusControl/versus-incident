package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// openPostgresPool returns a pool for dsn. It connects at the first use.
func openPostgresPool(dsn string) *sql.DB {
	return sql.OpenDB(postgresConnector(dsn))
}

// postgresConnector is a DSN. It is read for every connection, so a changed
// password file counts for the next one.
type postgresConnector string

func (postgresConnector) Driver() driver.Driver { return stdlib.GetDefaultDriver() }

func (dsn postgresConnector) Connect(ctx context.Context) (driver.Conn, error) {
	cfg, err := pgx.ParseConfig(string(dsn))
	if err != nil {
		return nil, err
	}
	EndDeadConnections(cfg)
	return stdlib.GetConnector(*cfg).Connect(ctx)
}
