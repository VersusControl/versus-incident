package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// PostgresBlobStore reads and writes blobs on a pool its caller owns. It is
// for a component that keeps its own small connection pool and must not open
// the full storage provider's pools just to keep a few blobs.
//
// It shares the provider's blob tables and SQL: a blob written here is the
// blob the Postgres provider reads under the same name, and the other way
// round. Names are stored as given; a caller that scopes blobs to an org adds
// the same "org/<org>/" prefix the provider's callers do. The schema must
// already exist: the store runs no migrations.
type PostgresBlobStore struct {
	db *sql.DB
}

// NewPostgresBlobStore returns a blob store over db. The store opens no pool
// and never closes db; every operation runs on db under the blob operation
// bound. The concrete store also compares and swaps (ContextBlobCAS, BlobCAS)
// and deletes (BlobDeleter) with the provider's semantics.
func NewPostgresBlobStore(db *sql.DB) ContextBlobStore {
	return &PostgresBlobStore{db: db}
}

// ReadBlobContext returns the blob, or nil and no error when it does not
// exist.
func (s *PostgresBlobStore) ReadBlobContext(ctx context.Context, name string) ([]byte, error) {
	return readPostgresBlob(ctx, s.db, name)
}

// WriteBlobContext creates or replaces the blob.
func (s *PostgresBlobStore) WriteBlobContext(ctx context.Context, name string, data []byte) error {
	return writePostgresBlob(ctx, s.db, name, data)
}

// CompareAndSwapBlobContext replaces the blob only while it still holds
// expected. A nil expected creates the blob only when it is absent; a nil
// replacement deletes it only while it holds expected. It reports whether the
// swap happened; a conflict is false with no error.
func (s *PostgresBlobStore) CompareAndSwapBlobContext(ctx context.Context, name string, expected, replacement []byte) (bool, error) {
	return compareAndSwapPostgresBlob(ctx, s.db, name, expected, replacement)
}

// CompareAndSwapBlob is CompareAndSwapBlobContext without a caller context.
func (s *PostgresBlobStore) CompareAndSwapBlob(name string, expected, replacement []byte) (bool, error) {
	return s.CompareAndSwapBlobContext(context.Background(), name, expected, replacement)
}

// DeleteBlob removes the blob, returning ErrNotFound when it did not exist.
func (s *PostgresBlobStore) DeleteBlob(name string) error {
	ctx, cancel := blobOperationContext(context.Background())
	defer cancel()
	return deletePostgresBlob(ctx, s.db, name)
}

// The functions below are the one implementation of the Postgres blob
// operations. The provider calls them with the pool it picks for a name; the
// standalone store calls them with its caller's pool.

func readPostgresBlob(parent context.Context, db *sql.DB, name string) ([]byte, error) {
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	var data []byte
	q := fmt.Sprintf(`SELECT data FROM %s WHERE name = $1`, blobTable(name))
	err := db.QueryRowContext(ctx, q, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // missing blob → nil,nil per Provider contract
	}
	if err != nil {
		return nil, fmt.Errorf("storage: read blob %q: %w", name, err)
	}
	return data, nil
}

func writePostgresBlob(parent context.Context, db *sql.DB, name string, data []byte) error {
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	q := fmt.Sprintf(`
		INSERT INTO %s (name, data, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (name) DO UPDATE
		SET data = EXCLUDED.data, updated_at = NOW()
	`, blobTable(name))
	if _, err := db.ExecContext(ctx, q, name, data); err != nil {
		return fmt.Errorf("storage: write blob %q: %w", name, err)
	}
	return nil
}

func compareAndSwapPostgresBlob(parent context.Context, db *sql.DB, name string, expected, replacement []byte) (bool, error) {
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	table := blobTable(name)
	if expected == nil {
		if replacement == nil {
			return false, nil
		}
		query := fmt.Sprintf(`
			INSERT INTO %s (name, data, updated_at)
			VALUES ($1, $2, NOW())
			ON CONFLICT (name) DO NOTHING
		`, table)
		result, err := db.ExecContext(ctx, query, name, replacement)
		if err != nil {
			return false, fmt.Errorf("storage: compare-and-swap blob %q: %w", name, err)
		}
		rows, err := result.RowsAffected()
		return rows == 1, err
	}
	if replacement == nil {
		query := fmt.Sprintf(`DELETE FROM %s WHERE name = $1 AND data = $2`, table)
		result, err := db.ExecContext(ctx, query, name, expected)
		if err != nil {
			return false, fmt.Errorf("storage: compare-and-swap blob %q: %w", name, err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return false, fmt.Errorf("storage: compare-and-swap blob %q rows: %w", name, err)
		}
		return rows == 1, nil
	}
	query := fmt.Sprintf(`
		UPDATE %s SET data = $3, updated_at = NOW()
		WHERE name = $1 AND data = $2
	`, table)
	result, err := db.ExecContext(ctx, query, name, expected, replacement)
	if err != nil {
		return false, fmt.Errorf("storage: compare-and-swap blob %q: %w", name, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: compare-and-swap blob %q rows: %w", name, err)
	}
	return rows == 1, nil
}

// deletePostgresBlob removes one blob by exact name and returns ErrNotFound
// when no row matched. The table is chosen from the fixed allowlist by name,
// so it is safe to interpolate; the name itself is bound as a parameter.
func deletePostgresBlob(ctx context.Context, db *sql.DB, name string) error {
	res, err := db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE name = $1`, blobTable(name)), name)
	if err != nil {
		return fmt.Errorf("storage: delete %s %q: %w", DomainBlobs, name, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
