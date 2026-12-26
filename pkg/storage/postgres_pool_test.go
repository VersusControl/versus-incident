package storage

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
)

// silentPostgres accepts connections. It answers nothing, or with login only
// the login, and never a query. gone gets a value for each connection that the
// client ended.
func silentPostgres(t *testing.T, login bool) (dsn string, gone chan struct{}) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone = make(chan struct{}, 100)
	var serving sync.WaitGroup
	t.Cleanup(func() { listener.Close(); serving.Wait() })
	serving.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			serving.Go(func() {
				defer conn.Close()
				if login {
					backend := pgproto3.NewBackend(conn, conn)
					if _, err := backend.ReceiveStartupMessage(); err != nil {
						return
					}
					backend.Send(&pgproto3.AuthenticationOk{})
					backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
					if backend.Flush() != nil {
						return
					}
				}
				for buf := make([]byte, 1024); ; {
					if _, err := conn.Read(buf); err != nil {
						gone <- struct{}{}
						return
					}
				}
			})
		}
	})
	return "postgres://u:p@" + listener.Addr().String() + "/db?sslmode=disable", gone
}

// A database that accepts connections and then says nothing holds no caller
// for longer than its limit, and the connection is dropped.
func TestIncidentCallsEndWhileTheDatabaseIsSilent(t *testing.T) {
	hold := DeliveryHold{Owner: "one", For: time.Minute}
	ref := DeliveryRef{ID: "a", IncidentID: "a"}
	page := time.Duration(0)
	calls := map[string]func(ctx context.Context, p *postgresProvider) error{
		"add": func(ctx context.Context, p *postgresProvider) error {
			return p.AddIncidents(ctx, []*IncidentRecord{{ID: "a"}}, []*PendingDelivery{{DeliveryRef: ref, Step: StepSending, PageIn: &page}}, hold)
		},
		"claim": func(ctx context.Context, p *postgresProvider) error {
			_, err := p.ClaimDeliveries(ctx, DeliveryClaim{Hold: hold, Pages: 1, Sends: 1, GiveUpAfter: time.Hour})
			return err
		},
		"hold": func(ctx context.Context, p *postgresProvider) error {
			_, err := p.HoldDeliveries(ctx, hold, []string{"a"}, nil)
			return err
		},
		"take page": func(ctx context.Context, p *postgresProvider) error {
			_, err := p.TakePage(ctx, hold, ref)
			return err
		},
		"record": func(ctx context.Context, p *postgresProvider) error {
			return p.RecordDelivery(ctx, ref, IncidentDelivery{}, nil, hold)
		},
		"withdraw": func(ctx context.Context, p *postgresProvider) error {
			return p.WithdrawIncidents(ctx, "one", []string{"a"})
		},
		// These have only the limit of their own.
		"save": func(_ context.Context, p *postgresProvider) error { return p.SaveIncident(&IncidentRecord{ID: "a"}) },
		"ack":  func(_ context.Context, p *postgresProvider) error { return p.UpdateIncidentAck("a", time.Now()) },
		"get": func(_ context.Context, p *postgresProvider) error {
			_, err := p.GetIncident("a")
			return err
		},
	}
	for _, login := range []bool{true, false} {
		for name, call := range calls {
			t.Run(map[bool]string{true: "query/", false: "connect/"}[login]+name, func(t *testing.T) {
				t.Parallel()
				dsn, gone := silentPostgres(t, login)
				p := &postgresProvider{db: openPostgresPool(dsn)}
				defer p.db.Close()
				ended := make(chan error, 1)
				go func() { ended <- call(context.Background(), p) }()
				select {
				case err := <-ended:
					if err == nil {
						t.Fatal("a silent database gave an answer")
					}
				case <-time.After(6 * IncidentCallTimeout):
					t.Fatal("the call still waits")
				}
				if open := p.db.Stats().InUse; open != 0 {
					t.Fatalf("%d connections still in use", open)
				}
				select {
				case <-gone:
				case <-time.After(12 * IncidentCallTimeout):
					t.Fatal("the connection is still open")
				}
			})
		}
	}
}
