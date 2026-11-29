package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// kubernetesBreakLogRowsPerStatement bounds one upsert of break-log rows.
const kubernetesBreakLogRowsPerStatement = 1000

func (p *postgresProvider) KubernetesBreakLogHead(parent context.Context, scope KubernetesBreakLogScope) (int64, bool, error) {
	if !scope.valid() {
		return 0, false, ErrInvalidKubernetesBreakLogs
	}
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	var seq int64
	err := p.inventoryDB(parent).QueryRowContext(ctx, `SELECT seq FROM kubernetes_break_log_heads WHERE org_id=$1 AND cluster_id=$2`, scope.OrgID, scope.ClusterID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("storage: read kubernetes break log head: %w", err)
	}
	return seq, true, nil
}

// ReadKubernetesBreakLogs reads the head and every row in one repeatable-read
// snapshot, so they always belong to the same commit. A page read (a context
// from EvidenceReadContext) uses the history read pool; the capture's own
// reads use the history save pool with the commits they go with.
func (p *postgresProvider) ReadKubernetesBreakLogs(parent context.Context, scope KubernetesBreakLogScope) (KubernetesBreakLogRead, bool, error) {
	if !scope.valid() {
		return KubernetesBreakLogRead{}, false, ErrInvalidKubernetesBreakLogs
	}
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	tx, err := p.inventoryDB(parent).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return KubernetesBreakLogRead{}, false, fmt.Errorf("storage: read kubernetes break logs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var read KubernetesBreakLogRead
	err = tx.QueryRowContext(ctx, `SELECT seq, header FROM kubernetes_break_log_heads WHERE org_id=$1 AND cluster_id=$2`, scope.OrgID, scope.ClusterID).Scan(&read.Seq, &read.Header)
	if errors.Is(err, sql.ErrNoRows) {
		return KubernetesBreakLogRead{}, false, nil
	}
	if err != nil {
		return KubernetesBreakLogRead{}, false, fmt.Errorf("storage: read kubernetes break log head: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT snapshot_id, namespace, root_uid, captured_at, data FROM kubernetes_break_log_snapshots WHERE org_id=$1 AND cluster_id=$2 ORDER BY snapshot_id`, scope.OrgID, scope.ClusterID)
	if err != nil {
		return KubernetesBreakLogRead{}, false, fmt.Errorf("storage: read kubernetes break log snapshots: %w", err)
	}
	for rows.Next() {
		var snapshot KubernetesBreakLogSnapshot
		if err := rows.Scan(&snapshot.ID, &snapshot.Namespace, &snapshot.RootUID, &snapshot.CapturedAt, &snapshot.Data); err != nil {
			_ = rows.Close()
			return KubernetesBreakLogRead{}, false, fmt.Errorf("storage: read kubernetes break log snapshot: %w", err)
		}
		snapshot.CapturedAt = snapshot.CapturedAt.UTC()
		read.Snapshots = append(read.Snapshots, snapshot)
	}
	if err := rows.Err(); err != nil {
		return KubernetesBreakLogRead{}, false, fmt.Errorf("storage: read kubernetes break log snapshots: %w", err)
	}
	rows, err = tx.QueryContext(ctx, `SELECT kind, record_key, expires_at, data FROM kubernetes_break_log_records WHERE org_id=$1 AND cluster_id=$2 ORDER BY kind, record_key`, scope.OrgID, scope.ClusterID)
	if err != nil {
		return KubernetesBreakLogRead{}, false, fmt.Errorf("storage: read kubernetes break log records: %w", err)
	}
	for rows.Next() {
		var record KubernetesBreakLogRecord
		var expires sql.NullTime
		if err := rows.Scan(&record.Kind, &record.Key, &expires, &record.Data); err != nil {
			_ = rows.Close()
			return KubernetesBreakLogRead{}, false, fmt.Errorf("storage: read kubernetes break log record: %w", err)
		}
		if expires.Valid {
			record.ExpiresAt = expires.Time.UTC()
		}
		read.Records = append(read.Records, record)
	}
	if err := rows.Err(); err != nil {
		return KubernetesBreakLogRead{}, false, fmt.Errorf("storage: read kubernetes break log records: %w", err)
	}
	return read, true, nil
}

// CommitKubernetesBreakLogs runs one transaction on the history save pool,
// with the capture lease and the saves it goes with, so incident writes that
// hold the shared pool never stop a capture. The lease row is held FOR SHARE,
// so a claim that would take the lease waits for the commit; the head row is
// held FOR UPDATE, so two writers cannot both move it from the same base. A
// failed or abandoned transaction leaves the previous state whole.
func (p *postgresProvider) CommitKubernetesBreakLogs(parent context.Context, commit KubernetesBreakLogCommit) (int64, error) {
	if err := validKubernetesBreakLogCommit(commit); err != nil {
		return 0, err
	}
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	tx, err := p.evidenceSaveDB().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("storage: commit kubernetes break logs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var lease []byte
	err = tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT data FROM %s WHERE name=$1 FOR SHARE`, blobTable(commit.LeaseKey)), commit.LeaseKey).Scan(&lease)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("storage: check kubernetes capture lease: %w", err)
	}
	// The lease is kept in the database's time, so it is judged on the
	// database's clock, whatever this process's clock says.
	var now time.Time
	if err = tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return 0, fmt.Errorf("storage: read database time: %w", err)
	}
	if !captureLeaseHolds(lease, commit.Owner, commit.Epoch, now) {
		return 0, ErrKubernetesBreakLogLeaseLost
	}
	var current int64
	err = tx.QueryRowContext(ctx, `SELECT seq FROM kubernetes_break_log_heads WHERE org_id=$1 AND cluster_id=$2 FOR UPDATE`, commit.Scope.OrgID, commit.Scope.ClusterID).Scan(&current)
	exists := err == nil
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if err != nil {
		return 0, fmt.Errorf("storage: read kubernetes break log head: %w", err)
	}
	if current != commit.BaseSeq {
		return 0, ErrKubernetesBreakLogBaseMoved
	}
	org, cluster := commit.Scope.OrgID, commit.Scope.ClusterID
	if len(commit.RemovedSnapshots) > 0 {
		if _, err = tx.ExecContext(ctx, `DELETE FROM kubernetes_break_log_snapshots WHERE org_id=$1 AND cluster_id=$2 AND snapshot_id = ANY($3::text[])`, org, cluster, commit.RemovedSnapshots); err != nil {
			return 0, fmt.Errorf("storage: remove kubernetes break log snapshots: %w", err)
		}
	}
	if len(commit.RemovedRecords) > 0 {
		kinds, keys := make([]int16, len(commit.RemovedRecords)), make([]string, len(commit.RemovedRecords))
		for i, key := range commit.RemovedRecords {
			kinds[i], keys[i] = key.Kind, key.Key
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM kubernetes_break_log_records r USING unnest($3::smallint[], $4::text[]) AS d(kind, record_key)
 WHERE r.org_id=$1 AND r.cluster_id=$2 AND r.kind=d.kind AND r.record_key=d.record_key`, org, cluster, kinds, keys); err != nil {
			return 0, fmt.Errorf("storage: remove kubernetes break log records: %w", err)
		}
	}
	for start := 0; start < len(commit.Snapshots); start += kubernetesBreakLogRowsPerStatement {
		batch := commit.Snapshots[start:min(start+kubernetesBreakLogRowsPerStatement, len(commit.Snapshots))]
		ids, namespaces, roots, captured, data := make([]string, len(batch)), make([]string, len(batch)), make([]string, len(batch)), make([]time.Time, len(batch)), make([][]byte, len(batch))
		for i, snapshot := range batch {
			ids[i], namespaces[i], roots[i], captured[i], data[i] = snapshot.ID, snapshot.Namespace, snapshot.RootUID, snapshot.CapturedAt.UTC(), snapshot.Data
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO kubernetes_break_log_snapshots (org_id, cluster_id, snapshot_id, namespace, root_uid, captured_at, data)
 SELECT $1, $2, r.id, r.namespace, r.root_uid, r.captured_at, r.data FROM unnest($3::text[], $4::text[], $5::text[], $6::timestamptz[], $7::bytea[]) AS r(id, namespace, root_uid, captured_at, data)
 ON CONFLICT (org_id, cluster_id, snapshot_id) DO UPDATE SET namespace=EXCLUDED.namespace, root_uid=EXCLUDED.root_uid, captured_at=EXCLUDED.captured_at, data=EXCLUDED.data`,
			org, cluster, ids, namespaces, roots, captured, data); err != nil {
			return 0, fmt.Errorf("storage: write kubernetes break log snapshots: %w", err)
		}
	}
	for start := 0; start < len(commit.Records); start += kubernetesBreakLogRowsPerStatement {
		batch := commit.Records[start:min(start+kubernetesBreakLogRowsPerStatement, len(commit.Records))]
		kinds, keys, expires, data := make([]int16, len(batch)), make([]string, len(batch)), make([]*time.Time, len(batch)), make([][]byte, len(batch))
		for i, record := range batch {
			kinds[i], keys[i], data[i] = record.Kind, record.Key, record.Data
			if !record.ExpiresAt.IsZero() {
				at := record.ExpiresAt.UTC()
				expires[i] = &at
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO kubernetes_break_log_records (org_id, cluster_id, kind, record_key, expires_at, data)
 SELECT $1, $2, r.kind, r.record_key, r.expires_at, r.data FROM unnest($3::smallint[], $4::text[], $5::timestamptz[], $6::bytea[]) AS r(kind, record_key, expires_at, data)
 ON CONFLICT (org_id, cluster_id, kind, record_key) DO UPDATE SET expires_at=EXCLUDED.expires_at, data=EXCLUDED.data`,
			org, cluster, kinds, keys, expires, data); err != nil {
			return 0, fmt.Errorf("storage: write kubernetes break log records: %w", err)
		}
	}
	if !commit.SnapshotsBefore.IsZero() {
		if _, err = tx.ExecContext(ctx, `DELETE FROM kubernetes_break_log_snapshots WHERE org_id=$1 AND cluster_id=$2 AND captured_at < $3`, org, cluster, commit.SnapshotsBefore.UTC()); err != nil {
			return 0, fmt.Errorf("storage: expire kubernetes break log snapshots: %w", err)
		}
	}
	if !commit.RecordsExpiredBefore.IsZero() {
		if _, err = tx.ExecContext(ctx, `DELETE FROM kubernetes_break_log_records WHERE org_id=$1 AND cluster_id=$2 AND expires_at < $3`, org, cluster, commit.RecordsExpiredBefore.UTC()); err != nil {
			return 0, fmt.Errorf("storage: expire kubernetes break log records: %w", err)
		}
	}
	seq := commit.BaseSeq + 1
	if !exists {
		// The first commit of a cluster. Two writers racing here both find
		// no head; the one that inserts second changes nothing and is told
		// the base moved.
		result, err := tx.ExecContext(ctx, `INSERT INTO kubernetes_break_log_heads (org_id, cluster_id, seq, updated_at, header) VALUES ($1, $2, $3, clock_timestamp(), $4) ON CONFLICT (org_id, cluster_id) DO NOTHING`, org, cluster, seq, commit.Header)
		if err != nil {
			return 0, fmt.Errorf("storage: write kubernetes break log head: %w", err)
		}
		if inserted, err := result.RowsAffected(); err != nil || inserted != 1 {
			return 0, ErrKubernetesBreakLogBaseMoved
		}
	} else if _, err = tx.ExecContext(ctx, `UPDATE kubernetes_break_log_heads SET seq=$3, header=$4, updated_at=clock_timestamp() WHERE org_id=$1 AND cluster_id=$2`, org, cluster, seq, commit.Header); err != nil {
		return 0, fmt.Errorf("storage: write kubernetes break log head: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("storage: commit kubernetes break logs: %w", err)
	}
	return seq, nil
}
