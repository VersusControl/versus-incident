package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
)

// BlobVersioner is a store that can tell whether a blob changed without
// reading it. A version names one stored value: a write that changes the
// blob gives it another version. Two reads with the same version saw the
// same value. A caller that keeps a large blob's version reads the value
// again only when the version moved.
//
// Memory, file and Postgres implement it. A wrapper that renames blobs (an
// org namespace) must forward it under the same name it reads and writes.
type BlobVersioner interface {
	// BlobVersion returns the blob's current version, and false when the
	// blob does not exist. ErrUnsupported means this blob has no version;
	// the caller reads the value instead.
	BlobVersion(ctx context.Context, name string) (version string, found bool, err error)
}

// BlobVersion is the row's transaction id: every insert or update of a row
// writes a new one. The lookup reads the primary-key index and the heap
// tuple only, never the TOASTed value, on the pool the blob is written
// with.
func (p *postgresProvider) BlobVersion(parent context.Context, name string) (string, bool, error) {
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	var version string
	err := p.blobDB(name).QueryRowContext(ctx, fmt.Sprintf(`SELECT xmin::text FROM %s WHERE name=$1`, blobTable(name)), name).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("storage: read blob version %s: %w", name, err)
	}
	return version, true, nil
}

// BlobVersion is a digest of the value: the store is in memory, so hashing
// it costs no read of a database or a disk, and a write that leaves the
// value as it was keeps the version, which is the same value.
func (m *memoryProvider) BlobVersion(ctx context.Context, name string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	data, ok := m.blobs[name]
	if !ok {
		return "", false, nil
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16]), true, nil
}

// BlobVersion is the blob file's size, modification time and file identity.
// Every write replaces the file by a rename, so a write gives the blob a new
// file. Blobs kept outside plain blob files (local evidence, model state)
// have no version.
func (p *fileProvider) BlobVersion(ctx context.Context, name string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if isLocalEvidenceKey(name) {
		return "", false, ErrUnsupported
	}
	if _, _, ok := parseModelStateName(name); ok {
		return "", false, ErrUnsupported
	}
	rel, err := p.blobRel(name)
	if err != nil {
		return "", false, err
	}
	info, err := p.root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("storage: read blob version %s: %w", name, blobError(name, err))
	}
	if blobLinkMode(info.Mode()) {
		return "", false, fmt.Errorf("%w: %q", ErrInvalidBlobName, name)
	}
	return strconv.FormatInt(info.Size(), 10) + ":" + strconv.FormatInt(info.ModTime().UnixNano(), 10) + ":" + blobFileIdentity(info), true, nil
}
