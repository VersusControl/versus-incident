package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

func usePostgres(t *testing.T) storage.Provider {
	t.Helper()
	if os.Getenv("TEST_POSTGRES_DSN") == "" {
		t.Skip("TEST_POSTGRES_DSN is not set")
	}
	p, err := storage.New(storage.Config{Type: "postgres", Postgres: storage.PostgresOptions{DSN: isolatedPostgresDSN(t)}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	previous := Storage()
	SetStorage(p)
	t.Cleanup(func() { SetStorage(previous) })
	return p
}

// While very many senders post at once, each renewal gets its turn and nobody
// is paged for an incident that was acknowledged.
func TestManySenders_LeaveRenewalsAndPageChecksAlone(t *testing.T) {
	useWaitingOnCall(t, time.Hour)
	useChats(t, newFakeChat(t, true), nil)
	config.GetConfig().OnCall.Enable = true
	answerWithin = time.Second
	var paged atomic.Int64
	alertSends.page = func(_ context.Context, id string, _ config.OnCallConfig) error {
		if strings.HasPrefix(id, "acked-") {
			paged.Add(1)
		}
		return nil
	}
	saved := usePostgres(t)
	pending := saved.(storage.PendingDeliveryStore)
	const acked = 100
	var left []*storage.PendingDelivery
	for i := range acked {
		id, at, due := fmt.Sprintf("acked-%d", i), time.Now().UTC(), time.Duration(0)
		d := &storage.PendingDelivery{DeliveryRef: storage.DeliveryRef{ID: id, IncidentID: id}, Step: storage.StepWaiting, PageIn: &due}
		if err := pending.AddIncidents(t.Context(), []*storage.IncidentRecord{{ID: id, Title: id, CreatedAt: at, AckedAt: &at, NotifyStatus: "sent"}}, []*storage.PendingDelivery{d}, alertSends.hold()); err != nil {
			t.Fatal(err)
		}
		left = append(left, d)
	}
	stop, posts := make(chan struct{}), atomic.Int64{}
	var senders sync.WaitGroup
	for i := range 1900 {
		senders.Add(1)
		go func() {
			defer senders.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				alertSends.ingest(saved, fmt.Sprint("sender", i%50), "", alertsNamed("alert", 1), nil, nil)
				posts.Add(1)
			}
		}()
	}
	eventually(t, "the senders are at work", func() bool { return posts.Load() > 1900 })
	for _, d := range left {
		if err := alertSends.resume(saved, pending, d); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 200 {
		if err := alertSends.storage.do(storeLimit.get(), func(ctx context.Context) error {
			_, err := pending.HoldDeliveries(ctx, alertSends.hold(), nil, nil)
			return err
		}); errors.Is(err, errStoreBusy) {
			t.Fatalf("renewal %d got no turn", i)
		}
	}
	eventually(t, "each page was decided", func() bool {
		for _, d := range left {
			if alertSends.activeOf(d.ID) != nil {
				return false
			}
		}
		return true
	})
	close(stop)
	senders.Wait()
	if paged.Load() != 0 {
		t.Errorf("on-call was paged for %d of %d acknowledged incidents", paged.Load(), acked)
	}
	for _, d := range alertSends.activeList() {
		d.lost()
	}
}

// With a silent channel a flood fills its places, and from then on nothing of
// it is stored.
func TestFloodOnASilentChannel_StopsGrowingTheTables(t *testing.T) {
	useChats(t, newFakeChat(t, true), nil)
	allowWaiting(3000, 1000)
	alertSends.lanePlaces = 200
	answerWithin = time.Millisecond
	saved := usePostgres(t)
	stored := 0
	for range 100 {
		for _, outcome := range alertSends.ingest(saved, "one", "", alertsNamed("alert", 50), nil, nil) {
			if outcome.Err == nil {
				stored++
			}
		}
	}
	var rows, failed int
	if err := saved.(storage.SQLAccessor).DB().QueryRow(`SELECT count(*), count(*) FILTER (WHERE notify_status = 'failed') FROM vs_incidents`).Scan(&rows, &failed); err != nil {
		t.Fatal(err)
	}
	if stored != 1000 || rows != 1000 || failed != 0 {
		t.Errorf("%d alerts accepted and %d stored, %d of them as failed; want 1000 waiting", stored, rows, failed)
	}
	for _, d := range alertSends.activeList() {
		d.lost()
	}
}
