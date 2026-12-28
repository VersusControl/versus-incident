package storage

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"
)

func deliveryStores(t *testing.T) map[string]Provider {
	t.Helper()
	file, err := NewFile(FileOptions{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	stores := map[string]Provider{"file": file, "memory": NewMemory()}
	if dsn := os.Getenv("TEST_POSTGRES_DSN"); dsn != "" {
		postgres, err := New(Config{Type: "postgres", Postgres: PostgresOptions{DSN: dsn}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = postgres.Close() })
		stores["postgres"] = postgres
	}
	return stores
}

// The result of a send is written beside what people did meanwhile: neither
// an acknowledgement nor a resolve is lost, and a missing part changes nothing.
func TestRecordIncidentDelivery_KeepsWhatHappenedMeanwhile(t *testing.T) {
	for name, store := range deliveryStores(t) {
		t.Run(name, func(t *testing.T) {
			id := fmt.Sprintf("delivery-%d", time.Now().UnixNano())
			created := time.Now().UTC().Truncate(time.Millisecond)
			if err := store.SaveIncident(&IncidentRecord{ID: id, Title: "disk full", CreatedAt: created, NotifyStatus: "pending",
				ChannelsEnabled: []string{"lark", "slack"}, Content: map[string]interface{}{"title": "disk full"}}); err != nil {
				t.Fatal(err)
			}
			acked := created.Add(time.Second)
			if err := store.UpdateIncidentAck(id, acked); err != nil {
				t.Fatal(err)
			}
			direct := store.(IncidentDeliveryStore)
			if err := direct.RecordIncidentDelivery(id, IncidentDelivery{Channels: &ChannelDelivery{
				Enabled: []string{"lark", "slack"}, Notified: []string{"lark"}, Status: "partial", Error: "slack: refused"}}); err != nil {
				t.Fatal(err)
			}
			if err := direct.RecordIncidentDelivery(id, IncidentDelivery{OnCall: &OnCallDelivery{Triggered: true}}); err != nil {
				t.Fatal(err)
			}
			first := created.Add(2 * time.Second)
			for _, at := range []time.Time{first, first.Add(time.Hour)} {
				if err := direct.RecordIncidentDelivery(id, IncidentDelivery{ResolvedAt: &at}); err != nil {
					t.Fatal(err)
				}
			}
			rec, err := store.GetIncident(id)
			if err != nil {
				t.Fatal(err)
			}
			if rec.AckedAt == nil || !rec.AckedAt.Equal(acked) {
				t.Errorf("acknowledged at %v, want %v", rec.AckedAt, acked)
			}
			if rec.NotifyStatus != "partial" || rec.NotifyError != "slack: refused" || !reflect.DeepEqual(rec.ChannelsNotified, []string{"lark"}) || len(rec.ChannelsEnabled) != 2 {
				t.Errorf("channels = %q %q %v of %v", rec.NotifyStatus, rec.NotifyError, rec.ChannelsNotified, rec.ChannelsEnabled)
			}
			if !rec.OnCallTriggered || rec.OnCallError != "" {
				t.Errorf("on-call = %v %q, want started", rec.OnCallTriggered, rec.OnCallError)
			}
			if !rec.Resolved || rec.ResolvedAt == nil || !rec.ResolvedAt.Equal(first) {
				t.Errorf("resolved = %v at %v, want at the first time %v", rec.Resolved, rec.ResolvedAt, first)
			}
			if rec.Content["title"] != "disk full" {
				t.Errorf("content = %v", rec.Content)
			}
			if err := direct.RecordIncidentDelivery(id+"-missing", IncidentDelivery{OnCall: &OnCallDelivery{}}); !errors.Is(err, ErrNotFound) {
				t.Errorf("a missing incident: %v, want ErrNotFound", err)
			}
		})
	}
}

// Every incident whose save returned is on disk, whatever else was being
// saved: another process that opens the directory finds all of them.
func TestFileStore_SavedIncidentsAreOnDisk(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFile(FileOptions{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	var saving sync.WaitGroup
	for i := range 40 {
		saving.Add(1)
		go func() {
			defer saving.Done()
			id := fmt.Sprintf("incident-%d", i)
			if err := store.SaveIncident(&IncidentRecord{ID: id, CreatedAt: time.Now()}); err != nil {
				t.Error(err)
				return
			}
			fresh, err := NewFile(FileOptions{DataDir: dir})
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := fresh.GetIncident(id); err != nil {
				t.Errorf("%s was saved and is not on disk: %v", id, err)
			}
		}()
	}
	saving.Wait()

	batch := []*IncidentRecord{{ID: "batch-1", CreatedAt: time.Now()}, {ID: "batch-2", CreatedAt: time.Now()}}
	if err := store.(PendingDeliveryStore).AddIncidents(t.Context(), batch, nil, DeliveryHold{}); err != nil {
		t.Fatal(err)
	}
	fresh, err := NewFile(FileOptions{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if recs, err := fresh.ListIncidents(0); err != nil || len(recs) != 42 {
		t.Fatalf("on disk = %d (%v), want 42", len(recs), err)
	}
}
