package storage

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
)

const fakeSecret = "Zx9fakeSecretValue77"

// postgresAnswering speaks just enough of the protocol to answer each
// connection with answer, and returns an address to reach it.
func postgresAnswering(t *testing.T, answer func(connection int, server *pgproto3.Backend)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for connection := 1; ; connection++ {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			server := pgproto3.NewBackend(conn, conn)
			if _, err := server.ReceiveStartupMessage(); err == nil {
				answer(connection, server)
			}
			conn.Close()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		<-done
	})
	return "postgres://versus@" + listener.Addr().String() + "/versus?sslmode=disable"
}

func refuseWithSecret(_ int, server *pgproto3.Backend) {
	server.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "08006", Message: "pooler cannot reach host=db password=" + fakeSecret})
	_ = server.Flush()
}

func TestUnreachablePostgresLogHoldsNoPassword(t *testing.T) {
	t.Setenv("POSTGRES_CONNECT_TIMEOUT", "5m")
	dsn := postgresAnswering(t, func(connection int, server *pgproto3.Backend) {
		if connection == 1 {
			refuseWithSecret(connection, server)
			return
		}
		// The second try gets in, and the connection ends with its first real
		// statement, so opening the storage ends here.
		server.Send(&pgproto3.AuthenticationOk{})
		server.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		_ = server.Flush()
		for {
			message, err := server.Receive()
			if err != nil {
				return
			}
			if query, ok := message.(*pgproto3.Query); !ok || !strings.HasPrefix(query.String, "-- ping") {
				return
			}
			server.Send(&pgproto3.EmptyQueryResponse{})
			server.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			_ = server.Flush()
		}
	})
	buf := captureStorageLog(t, "info")
	provider, err := NewPostgres(PostgresOptions{DSN: dsn})
	if err == nil {
		provider.Close()
		t.Fatal("the storage opened on a server that answers nothing")
	}
	lines := logLines(buf, "cannot reach postgres")
	if len(lines) == 0 {
		t.Fatal("the failed try is not logged")
	}
	for _, line := range lines {
		if strings.Contains(line, fakeSecret) || !strings.Contains(line, "pooler cannot reach host=db password=[redacted]") {
			t.Errorf("log = %s", line)
		}
	}
}

func TestUnreadableOldestMonthLogHoldsNoPassword(t *testing.T) {
	db := openPostgresPool(postgresAnswering(t, refuseWithSecret))
	defer db.Close()
	buf := captureStorageLog(t, "debug")
	(&postgresProvider{db: db, evidenceRetention: time.Hour}).noteCompactionSkipped(t.Context())
	lines := logLines(buf, "oldest stored month")
	if len(lines) != 1 || strings.Contains(lines[0], fakeSecret) || !strings.Contains(lines[0], "pooler cannot reach") {
		t.Errorf("log = %q", lines)
	}
}
