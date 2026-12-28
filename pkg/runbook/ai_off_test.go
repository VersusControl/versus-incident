package runbook

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// switchedEmbedder embeds while err is nil and counts the texts it was given.
type switchedEmbedder struct {
	err   error
	texts int
}

func (e *switchedEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if e.err != nil {
		return nil, e.err
	}
	e.texts += len(texts)
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1, 0}
	}
	return out, nil
}

// A runbook uploaded while AI is off is stored, and the first search after AI
// is on again finds it, also after a restart.
func TestRunbookUploadedWhileAIIsOffGetsItsVectorLater(t *testing.T) {
	provider := storage.NewMemory()
	store, err := LoadStore(provider)
	if err != nil {
		t.Fatal(err)
	}
	embedder := &switchedEmbedder{err: core.ErrAIOff}
	m := NewManager(store, embedder, "acme", nil)
	if n, err := m.Upload(context.Background(), []UploadFile{{Name: "disk.md", Content: []byte("# Disk full")}}); err != nil || n != 1 {
		t.Fatalf("upload with AI off = %d, %v; want it stored", n, err)
	}
	if rec, err := m.Get("disk.md"); err != nil || len(rec.Vector) != 0 {
		t.Fatalf("stored %+v, %v; want no vector", rec, err)
	}

	if store, err = LoadStore(provider); err != nil {
		t.Fatal(err)
	}
	m = NewManager(store, embedder, "acme", nil)
	if _, err := m.Embedder().Embed(context.Background(), []string{"query"}); !errors.Is(err, core.ErrAIOff) {
		t.Fatalf("search with AI off: %v", err)
	}
	embedder.err = nil
	query, err := m.Embedder().Embed(context.Background(), []string{"query"})
	if err != nil {
		t.Fatal(err)
	}
	if found := m.Index().Search(query[0], "", 5); len(found) != 1 || found[0].ID != "disk.md" {
		t.Fatalf("the search found %+v, want the runbook", found)
	}
	if saved, _ := LoadStore(provider); len(saved.withoutVector()) != 0 {
		t.Fatal("the vector was not saved")
	}
	if _, err := m.Embedder().Embed(context.Background(), []string{"query"}); err != nil || embedder.texts != 3 {
		t.Fatalf("%d texts embedded (%v), want two queries and the runbook once", embedder.texts, err)
	}
}

// failsOn refuses the runbooks and embeds queries.
type failsOn struct{ tries int }

func (f *failsOn) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if texts[0] != "query" {
		f.tries++
		return nil, errors.New("too long")
	}
	return [][]float32{{1, 0}}, nil
}

// A runbook the provider refuses doesn't break the search and isn't sent with
// every search.
func TestRefusedRunbookIsNotSentWithEverySearch(t *testing.T) {
	store, _ := LoadStore(nil)
	store.Upsert(Record{ID: "a.md", Body: "text"})
	embedder := &failsOn{}
	m := NewManager(store, embedder, "acme", nil)
	at := time.Unix(1_800_000_000, 0)
	m.now = func() time.Time { return at }
	search := func(want int) {
		t.Helper()
		if _, err := m.Embedder().Embed(context.Background(), []string{"query"}); err != nil {
			t.Fatal(err)
		}
		if embedder.tries != want {
			t.Fatalf("the runbook was sent %d times, want %d", embedder.tries, want)
		}
	}
	search(1)
	search(1)
	at = at.Add(embedAgainAfter)
	search(2)
}

// slowEmbedder embeds queries at once and holds runbooks until it is released.
type slowEmbedder struct {
	started, release chan struct{}
}

func newSlowEmbedder() *slowEmbedder {
	return &slowEmbedder{started: make(chan struct{}, 10), release: make(chan struct{})}
}

func (e *slowEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if texts[0] != "query" {
		e.started <- struct{}{}
		select {
		case <-e.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return [][]float32{{1, 0}}, nil
}

// A search does not wait for an upload whose provider is slow.
func TestSearchDoesNotWaitForAnUpload(t *testing.T) {
	store, _ := LoadStore(nil)
	store.Upsert(Record{ID: "old.md", Body: "text"})
	embedder := newSlowEmbedder()
	m := NewManager(store, embedder, "acme", nil)
	m.giveUp = func(time.Duration) <-chan time.Time {
		t.Error("the search waited")
		over := make(chan time.Time)
		close(over)
		return over
	}
	uploaded := make(chan error, 1)
	go func() {
		_, err := m.Upload(context.Background(), []UploadFile{{Name: "disk.md", Content: []byte("# Disk full")}})
		uploaded <- err
	}()
	<-embedder.started
	if _, err := m.Embedder().Embed(context.Background(), []string{"query"}); err != nil {
		t.Fatal(err)
	}
	close(embedder.release)
	if err := <-uploaded; err != nil {
		t.Fatal(err)
	}
	if missing := store.withoutVector(); len(missing) != 0 {
		t.Fatalf("%d runbooks have no vector after the upload", len(missing))
	}
}

// Slow vectors of older runbooks cost one search a short wait and the next ones
// nothing. They count once they are there, also when that search is over.
func TestSlowVectorsHoldOneSearchForAShortTime(t *testing.T) {
	store, _ := LoadStore(nil)
	store.Upsert(Record{ID: "old.md", Body: "text"})
	embedder := newSlowEmbedder()
	m := NewManager(store, embedder, "acme", nil)
	waits := 0
	m.giveUp = func(limit time.Duration) <-chan time.Time {
		if waits++; limit > 5*time.Second {
			t.Errorf("a search waits up to %s", limit)
		}
		<-embedder.started
		over := make(chan time.Time)
		close(over)
		return over
	}
	ctx, end := context.WithCancel(context.Background())
	for range 3 {
		if _, err := m.Embedder().Embed(ctx, []string{"query"}); err != nil {
			t.Fatal(err)
		}
	}
	end()
	if waits != 1 || len(embedder.started) != 0 {
		t.Fatalf("%d searches waited and %d more requests began, want one of each", waits, len(embedder.started))
	}
	close(embedder.release)
	m.mu.Lock() // held until the vectors are in
	defer m.mu.Unlock()
	if found := m.Index().Search([]float32{1, 0}, "", 5); len(found) != 1 {
		t.Fatalf("found %+v, want the runbook", found)
	}
}
