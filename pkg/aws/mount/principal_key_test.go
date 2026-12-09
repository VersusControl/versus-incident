package mount

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// The secret is made once and shared: replicas starting together on one
// store all adopt the same 32 bytes, and a later start reads it back.
func TestPrincipalKeySecretIsCreatedOnceAndShared(t *testing.T) {
	store := storage.NewMemory()
	secrets := make([][]byte, 8)
	var group sync.WaitGroup
	for index := range secrets {
		group.Add(1)
		go func() {
			defer group.Done()
			secret, err := principalKeySecret(store)
			if err != nil {
				t.Errorf("secret: %v", err)
			}
			secrets[index] = secret
		}()
	}
	group.Wait()
	for _, secret := range secrets {
		if len(secret) != principalKeySecretLength || !bytes.Equal(secret, secrets[0]) {
			t.Fatalf("secrets differ or have the wrong size: %x vs %x", secret, secrets[0])
		}
	}
	again, err := principalKeySecret(store)
	if err != nil || !bytes.Equal(again, secrets[0]) {
		t.Fatalf("a later start read %x, %v; want the stored secret", again, err)
	}
}

// flakyBlobs fails every blob read while broken, as a storage outage does.
type flakyBlobs struct {
	storage.Provider
	mu     sync.Mutex
	broken bool
}

func (store *flakyBlobs) ReadBlob(name string) ([]byte, error) {
	store.mu.Lock()
	broken := store.broken
	store.mu.Unlock()
	if broken {
		return nil, errors.New("settings store closed")
	}
	return store.Provider.ReadBlob(name)
}

func (store *flakyBlobs) CreateBlobIfAbsent(name string, data []byte) (bool, error) {
	return store.Provider.(storage.BlobCreator).CreateBlobIfAbsent(name, data)
}

// A secret that cannot be read leaves principals unkeyed, never keyed by a
// guessable hash; the load is retried each cycle with one warning for the
// streak, and keys come back once the store answers.
func TestPrincipalKeyFailsClosedUntilTheSecretLoads(t *testing.T) {
	const arn = "arn:aws:iam::123400000099:user/jane@example.com"
	model.SetPrincipalKeySecret(nil)
	t.Cleanup(func() { model.SetPrincipalKeySecret(nil) })
	store := &flakyBlobs{Provider: storage.NewMemory(), broken: true}
	var warnings, debugs []string
	loader := &principalKeyLoader{store: store,
		warnf:  func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) },
		debugf: func(format string, args ...any) { debugs = append(debugs, fmt.Sprintf(format, args...)) }}
	for range 3 {
		loader.ensure()
		if key := model.PrincipalKey(arn); key != "" {
			t.Fatalf("key while the secret is not loaded = %q; want none", key)
		}
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "check the settings store") {
		t.Fatalf("warnings over a failing streak = %q; want one naming what to check", warnings)
	}
	store.mu.Lock()
	store.broken = false
	store.mu.Unlock()
	loader.ensure()
	if key := model.PrincipalKey(arn); len(key) != 24 {
		t.Fatalf("key after the store answers = %q; want a keyed hash", key)
	}
	if len(warnings) != 1 || len(debugs) != 1 {
		t.Fatalf("after recovery: warnings %q, debug %q; want no new warning, one debug line", warnings, debugs)
	}
}
