package storage_test

// blobcreate_test.go — covers the optional storage.BlobCreator capability:
// the atomic create-if-absent blob primitive that elects ONE
// writer across instances sharing a store (the substrate for generate-once
// secrets under HA / multi-instance).
//
// The race semantics are exercised against the memory backend (the test
// substrate) and the file backend (in-process O_EXCL is atomic on one node).
// A Postgres-backed run is gated on TEST_POSTGRES_DSN exactly like the rest
// of the parity suite, so the standard CI loop (no live Postgres) stays
// green while a real database, when present, proves the
// INSERT … ON CONFLICT DO NOTHING + read-after-write path.

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/storage"
)

// asCreator type-asserts the optional capability, failing the test when the
// backend does not implement it (memory/file/postgres must).
func asCreator(t *testing.T, p storage.Provider) storage.BlobCreator {
	t.Helper()
	bc, ok := p.(storage.BlobCreator)
	if !ok {
		t.Fatalf("backend %T must implement storage.BlobCreator", p)
	}
	return bc
}

// runCreateIfAbsent exercises the single-threaded contract: first create
// wins, a second create is a no-op that leaves the first writer's bytes, and
// create over a key already set by WriteBlob is a no-op read.
func runCreateIfAbsent(t *testing.T, p storage.Provider) {
	t.Helper()
	bc := asCreator(t, p)

	const key = "enterprise/bootstrap"
	first := []byte(`{"session_key":"AAA","master_key":"BBB"}`)

	// First create on an absent key writes and reports written==true.
	written, err := bc.CreateBlobIfAbsent(key, first)
	if err != nil {
		t.Fatalf("CreateBlobIfAbsent(first): %v", err)
	}
	if !written {
		t.Fatal("first create should report written==true")
	}
	got, err := p.ReadBlob(key)
	if err != nil {
		t.Fatalf("ReadBlob after first create: %v", err)
	}
	if string(got) != string(first) {
		t.Fatalf("ReadBlob = %q, want %q", got, first)
	}

	// A second create with DIFFERENT bytes must not overwrite — it reports
	// written==false and the stored bytes remain the first writer's.
	second := []byte(`{"session_key":"ZZZ","master_key":"YYY"}`)
	written, err = bc.CreateBlobIfAbsent(key, second)
	if err != nil {
		t.Fatalf("CreateBlobIfAbsent(second): %v", err)
	}
	if written {
		t.Fatal("second create should report written==false (loser of the race)")
	}
	got, err = p.ReadBlob(key)
	if err != nil {
		t.Fatalf("ReadBlob after second create: %v", err)
	}
	if string(got) != string(first) {
		t.Fatalf("second create clobbered the survivor: got %q, want %q", got, first)
	}

	// Create over a key already set by WriteBlob is a no-op read returning
	// the stored bytes.
	const wkey = "shadow"
	stored := []byte(`{"version":1}`)
	if err := p.WriteBlob(wkey, stored); err != nil {
		t.Fatalf("WriteBlob(%s): %v", wkey, err)
	}
	written, err = bc.CreateBlobIfAbsent(wkey, []byte(`{"version":99}`))
	if err != nil {
		t.Fatalf("CreateBlobIfAbsent over existing WriteBlob key: %v", err)
	}
	if written {
		t.Fatal("create over an existing WriteBlob key should report written==false")
	}
	got, err = p.ReadBlob(wkey)
	if err != nil {
		t.Fatalf("ReadBlob after create over existing: %v", err)
	}
	if string(got) != string(stored) {
		t.Fatalf("create clobbered a WriteBlob value: got %q, want %q", got, stored)
	}
}

// runCreateRace fires N concurrent creators at one key, each with distinct
// bytes, and asserts exactly one observes written==true and every caller can
// read the single surviving value (the winner's bytes). Run with -race this
// also flags any unsynchronized access in a backend.
func runCreateRace(t *testing.T, p storage.Provider) {
	t.Helper()
	bc := asCreator(t, p)

	const (
		key = "enterprise/bootstrap"
		n   = 16
	)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		winners  int
		winData  []byte
		firstErr error
	)
	start := make(chan struct{})

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			payload := fmt.Appendf(nil, "writer-%02d", i)
			<-start // line every goroutine up so they race
			written, err := bc.CreateBlobIfAbsent(key, payload)
			mu.Lock()
			defer mu.Unlock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if written {
				winners++
				winData = payload
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if firstErr != nil {
		t.Fatalf("a concurrent CreateBlobIfAbsent failed: %v", firstErr)
	}
	if winners != 1 {
		t.Fatalf("expected exactly one winner, got %d", winners)
	}

	// Every caller — winner and losers alike — reads the one surviving value.
	got, err := p.ReadBlob(key)
	if err != nil {
		t.Fatalf("ReadBlob after race: %v", err)
	}
	if string(got) != string(winData) {
		t.Fatalf("survivor mismatch: ReadBlob = %q, want winner's bytes %q", got, winData)
	}
}

// ---------------------------------------------------------------------------
// Memory backend
// ---------------------------------------------------------------------------

func TestMemoryCreateIfAbsent(t *testing.T) {
	runCreateIfAbsent(t, storage.NewMemory())
}

func TestMemoryCreateRace(t *testing.T) {
	runCreateRace(t, storage.NewMemory())
}

// ---------------------------------------------------------------------------
// File backend (single-node O_EXCL)
// ---------------------------------------------------------------------------

func TestFileCreateIfAbsent(t *testing.T) {
	p, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewFile: %v", err)
	}
	defer p.Close()
	runCreateIfAbsent(t, p)
}

func TestFileCreateRace(t *testing.T) {
	p, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewFile: %v", err)
	}
	defer p.Close()
	runCreateRace(t, p)
}

// ---------------------------------------------------------------------------
// Postgres backend (gated on TEST_POSTGRES_DSN, like the parity suite)
// ---------------------------------------------------------------------------

func TestPostgresCreateIfAbsent(t *testing.T) {
	runCreateIfAbsent(t, newTestPostgres(t))
}

func TestPostgresCreateRace(t *testing.T) {
	runCreateRace(t, newTestPostgres(t))
}

// In file mode a secret blob is readable by the server's user only, however
// it was written; any other blob stays readable by all.
func TestFileSecretBlobsAreOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file permissions are POSIX")
	}
	dir := t.TempDir()
	p, err := storage.NewFile(storage.FileOptions{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := asCreator(t, p).CreateBlobIfAbsent(storage.SecretBlobPrefix+"created", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := p.WriteBlob(storage.SecretBlobPrefix+"written", []byte("two")); err != nil {
		t.Fatal(err)
	}
	if err := p.WriteBlob(storage.SecretBlobPrefix+"swapped", []byte("three")); err != nil {
		t.Fatal(err)
	}
	if swapped, err := p.(storage.BlobCAS).CompareAndSwapBlob(storage.SecretBlobPrefix+"swapped", []byte("three"), []byte("four")); err != nil || !swapped {
		t.Fatalf("swap = %v, %v", swapped, err)
	}
	if err := p.WriteBlob("settings/plain", []byte("five")); err != nil {
		t.Fatal(err)
	}
	// A secret under an org-scoped name, as Enterprise writes it.
	if _, err := asCreator(t, p).CreateBlobIfAbsent("org/acme/"+storage.SecretBlobPrefix+"scoped", []byte("six")); err != nil {
		t.Fatal(err)
	}
	// A name that only contains the word is not a secret.
	if err := p.WriteBlob("settings/secrets-help", []byte("seven")); err != nil {
		t.Fatal(err)
	}
	modes := map[string]fs.FileMode{}
	if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		modes[entry.Name()] = info.Mode().Perm()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The process umask narrows every mode the store asks for, as it should:
	// an operator who runs the server under umask 077 wants no file readable
	// by others. So the expected mode is the requested one less the umask,
	// and a secret blob never has a group or world bit under any umask.
	umask := processUmask(t)
	for name, requested := range map[string]fs.FileMode{"created.json": 0o600, "written.json": 0o600, "swapped.json": 0o600, "plain.json": 0o644,
		"scoped.json": 0o600, "secrets-help.json": 0o644} {
		want := requested &^ umask
		got, ok := modes[name]
		if !ok || got != want {
			t.Errorf("%s mode = %o (found %v); want %o (%o under umask %03o)", name, got, ok, want, requested, umask)
		}
		if requested == 0o600 && got&0o077 != 0 {
			t.Errorf("%s mode = %o; a secret blob must not be readable by group or others", name, got)
		}
	}
}

// processUmask reports the umask files are created under, read from a probe
// file rather than by setting the umask, which is process-wide state.
func processUmask(t *testing.T) fs.FileMode {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "umask-probe")
	f, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o777)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(probe)
	if err != nil {
		t.Fatal(err)
	}
	return 0o777 &^ info.Mode().Perm()
}
