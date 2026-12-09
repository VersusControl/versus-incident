package mount

import (
	"crypto/rand"
	"errors"
	"fmt"
	"sync"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// principalKeyBlob is the settings blob that holds the deployment's secret
// for keyed principal hashes (model.PrincipalKey). It is small metadata in
// the settings store: vs_blobs on Postgres, the local settings file in file
// mode. It is never logged, exported or rotated. If it is lost a new one is
// made: the hashed principals then change, so the issues owned by one
// resolve and open again once, which is accepted.
const principalKeyBlob = storage.SecretBlobPrefix + "aws-principal-key"

// principalKeySecretLength is the secret's size in bytes.
const principalKeySecretLength = 32

// principalKeySecret returns the deployment's secret, creating it once,
// atomically, on first use: every replica adopts the one that was written
// first.
func principalKeySecret(store storage.Provider) ([]byte, error) {
	creator, ok := store.(storage.BlobCreator)
	if !ok {
		return nil, errors.New("the store cannot create a blob atomically")
	}
	if held, err := store.ReadBlob(principalKeyBlob); err != nil {
		return nil, err
	} else if len(held) == principalKeySecretLength {
		return held, nil
	}
	secret := make([]byte, principalKeySecretLength)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	if _, err := creator.CreateBlobIfAbsent(principalKeyBlob, secret); err != nil {
		return nil, err
	}
	held, err := store.ReadBlob(principalKeyBlob)
	if err != nil {
		return nil, err
	}
	if len(held) != principalKeySecretLength {
		return nil, fmt.Errorf("the stored principal key secret has %d bytes, want %d", len(held), principalKeySecretLength)
	}
	return held, nil
}

// principalKeyLoader loads the deployment's secret into model.PrincipalKey
// and retries each cycle until it has: until then PrincipalKey gives no key,
// so masked principals are neither matched nor stored by key. A failing
// streak logs one warning; its end logs one debug line.
type principalKeyLoader struct {
	store  storage.Provider
	warnf  func(string, ...any)
	debugf func(string, ...any)

	mu      sync.Mutex
	loaded  bool
	failing bool
}

// ensure loads the secret unless it already has.
func (loader *principalKeyLoader) ensure() {
	loader.mu.Lock()
	defer loader.mu.Unlock()
	if loader.loaded {
		return
	}
	secret, err := principalKeySecret(loader.store)
	if err != nil {
		if !loader.failing {
			loader.warnf("aws: principal key secret could not be read or created (storage unavailable): email-named principals are not matched until it loads; check the settings store; retrying each cycle: %v", err)
		}
		loader.failing = true
		return
	}
	model.SetPrincipalKeySecret(secret)
	if loader.failing {
		loader.debugf("aws: principal key secret loaded")
	}
	loader.loaded, loader.failing = true, false
}
