package services

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
)

// onEachStore runs the test on a store in memory and, with a test server, on
// Postgres. Each call of open makes another, empty store.
func onEachStore(t *testing.T, test func(t *testing.T, open func() storage.Provider)) {
	t.Run("memory", func(t *testing.T) { test(t, storage.NewMemory) })
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("TEST_POSTGRES_DSN") == "" {
			t.Skip("TEST_POSTGRES_DSN not set; skipping postgres test")
		}
		test(t, func() storage.Provider {
			saved, err := storage.New(storage.Config{Type: "postgres", Postgres: storage.PostgresOptions{DSN: isolatedPostgresDSN(t), WithoutHistoryMaintenance: true}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = saved.Close() })
			return saved
		})
	})
}

func (s *hookStore) use(saved storage.Provider) {
	s.Provider, s.PendingDeliveryStore = saved, saved.(storage.PendingDeliveryStore)
}

// savedUnheard is an alert whose save came through and had no answer.
func savedUnheard(t *testing.T, saved *hookStore, finished bool) *alertDelivery {
	t.Helper()
	d := missingAlerts(t, saved, 1)[0]
	record := *d.record
	if err := saved.PendingDeliveryStore.AddIncidents(t.Context(), []*storage.IncidentRecord{&record}, []*storage.PendingDelivery{d.leftToSave()}, alertSends.hold()); err != nil {
		t.Fatal(err)
	}
	d.triesToSave()
	if finished {
		d.states[0].finish(nil)
	}
	return d
}

// directStore also puts a result on an incident in one call, like the real ones.
type directStore struct{ *hookStore }

func (s directStore) RecordIncidentDelivery(id string, result storage.IncidentDelivery) error {
	if err := s.ask("state"); err != nil {
		return err
	}
	return s.Provider.(storage.IncidentDeliveryStore).RecordIncidentDelivery(id, result)
}

// After a failover to a replica that is behind, the storage says first that it
// has an alert and then that it does not. The alert is stored again.
func TestAlertInMemory_IsStoredWhenTheStorageGoesBackMeanwhile(t *testing.T) {
	onEachStore(t, func(t *testing.T, open func() storage.Provider) {
		for _, finished := range []bool{true, false} {
			for _, alone := range []bool{true, false} {
				t.Run(fmt.Sprintf("everything is sent %t, the incident is there alone %t", finished, alone), func(t *testing.T) {
					calls := 0
					for call := 2; call <= calls+1 || call == 2; call++ { // before each of the calls it takes
						calls = goesBackBefore(t, open, call, finished, alone)
					}
				})
			}
		}
	})
}

// goesBackBefore switches to a replica that has nothing, before a call for an
// alert that the storage has. It returns how many calls came before that.
func goesBackBefore(t *testing.T, open func() storage.Provider, call int, finished, alone bool) (calls int) {
	t.Helper()
	useChats(t, newFakeChat(t, false), nil)
	hooks := useHookStore(t)
	hooks.use(open())
	saved := directStore{hooks}
	SetStorage(saved)
	alertSends.tendEvery = time.Hour // the test writes the results
	d := savedUnheard(t, hooks, finished)
	d.saved = saved
	if alone {
		if err := hooks.PendingDeliveryStore.RecordDelivery(t.Context(), d.ref(), storage.IncidentDelivery{}, nil, alertSends.hold()); err != nil {
			t.Fatal(err)
		}
	}
	behind, all := open(), 0
	hooks.on(func(string) error {
		if all++; all == call {
			hooks.use(behind)
		}
		return nil
	})
	for range 3 {
		if err := d.recordResult(); err != nil {
			t.Fatal(err)
		}
	}
	if all < call {
		return all
	}
	rec, err := behind.GetIncident(d.id)
	if err != nil {
		t.Fatalf("before call %d: the incident is gone: %v", call, err)
	}
	want := map[bool]string{true: "sent", false: "pending"}[finished]
	if rec.NotifyStatus != want || d.isClosed() != finished {
		t.Errorf("before call %d: the incident says %q, and the alert is over %t", call, rec.NotifyStatus, d.isClosed())
	}
	holders, err := hooks.PendingDeliveryStore.HoldDeliveries(t.Context(), alertSends.hold(), []string{d.key}, nil)
	if err != nil || (holders[d.key] == storage.HeldByOwner) == finished {
		t.Errorf("before call %d: the storage says %v about who sends it, %v", call, holders, err)
	}
	return call
}

// An incident that somebody deleted, or that was too old to keep, does not come
// back with the next result of its alert, and nobody sends it again.
func TestDeletedIncident_DoesNotComeBack(t *testing.T) {
	deletions := map[string]func(storage.Lifecycle, string) error{
		"by a person": func(saved storage.Lifecycle, id string) error { return saved.DeleteByID(storage.DomainIncidents, id) },
		"by its age": func(saved storage.Lifecycle, _ string) error {
			_, err := saved.PurgeOlderThan(storage.DomainIncidents, time.Now().Add(time.Hour))
			return err
		},
	}
	onEachStore(t, func(t *testing.T, open func() storage.Provider) {
		for name, deleted := range deletions {
			t.Run(name, func(t *testing.T) {
				useChats(t, newFakeChat(t, false), nil)
				saved := useHookStore(t)
				saved.use(open())
				alertSends.tendEvery = time.Hour
				d := savedUnheard(t, saved, false)
				d.isStoredWith(saved)
				if err := deleted(saved.Provider.(storage.Lifecycle), d.id); err != nil {
					t.Fatal(err)
				}
				if err := d.recordResult(); err != nil {
					t.Fatal(err)
				}
				d.mu.Lock()
				d.states[0].finish(nil)
				d.mu.Unlock()
				if err := d.recordResult(); err != nil {
					t.Fatal(err)
				}
				if _, err := saved.GetIncident(d.id); !errors.Is(err, storage.ErrNotFound) {
					t.Errorf("the deleted incident is back: %v", err)
				}
				holders, err := saved.PendingDeliveryStore.HoldDeliveries(t.Context(), alertSends.hold(), []string{d.key}, nil)
				if err != nil || len(holders) != 0 || !d.isClosed() {
					t.Errorf("there is still something to do for it: %v, %v", holders, err)
				}
			})
		}
	})
}
