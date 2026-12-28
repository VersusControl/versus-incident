package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Many save at once, and the file can't be written now and then. A save that
// reported success is there after a restart, whatever happened to the saves of
// others, and one that failed is not.
func TestFileStore_FailedWritesDropOnlyTheirOwnSaves(t *testing.T) {
	const savers, rounds, savesEach = 32, 60, 2
	dir := t.TempDir()
	store := openFileStore(t, dir, FileOptions{})
	path, aside := filepath.Join(dir, incidentsFile), filepath.Join(t.TempDir(), "aside")
	hold := DeliveryHold{Owner: "one", For: testHold}
	first, _ := toSend("first", "default", nil)
	if err := store.SaveIncident(first); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	saved := map[string]bool{}
	for round := range rounds {
		// A directory in its place makes each write fail until it is gone.
		if err := errors.Join(os.Rename(path, aside), os.Mkdir(path, 0o755)); err != nil {
			t.Fatal(err)
		}
		var working sync.WaitGroup
		firstFailed, once := make(chan struct{}), sync.Once{}
		for saver := range savers {
			working.Go(func() {
				for i := range savesEach {
					rec, d := toSend(fmt.Sprintf("%d-%d-%d", round, saver, i), "default", nil)
					err := store.AddIncidents(t.Context(), []*IncidentRecord{rec}, []*PendingDelivery{d}, hold)
					mu.Lock()
					saved[rec.ID] = err == nil
					mu.Unlock()
					if err != nil {
						once.Do(func() { close(firstFailed) })
					}
				}
			})
		}
		<-firstFailed
		if err := errors.Join(os.Remove(path), os.Rename(aside, path)); err != nil {
			t.Fatal(err)
		}
		working.Wait()
	}
	last, _ := toSend("last", "default", nil)
	if err := store.SaveIncident(last); err != nil {
		t.Fatal(err)
	}

	again, worked, missing := openFileStore(t, dir, FileOptions{}), 0, 0
	for id := range saved {
		_, err := again.GetIncident(id)
		switch {
		case saved[id] && err != nil:
			missing++
		case saved[id]:
			worked++
		case err == nil:
			t.Errorf("%s is stored, and its save failed", id)
		}
	}
	if missing > 0 {
		t.Errorf("%d of %d saves reported success and are not stored", missing, missing+worked)
	}
	if worked == 0 || worked+missing == len(saved) {
		t.Fatal("the test needs saves that work and saves that fail")
	}
}
