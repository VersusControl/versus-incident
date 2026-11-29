package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// StoreNow is the database's clock, the one its lease checks use. It runs on
// the history save pool, like the lease it judges.
func (p *postgresProvider) StoreNow(parent context.Context) (time.Time, error) {
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	var now time.Time
	if err := p.evidenceSaveDB().QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("storage: read database time: %w", err)
	}
	return now.UTC(), nil
}

// kubernetesInventoryRowsPerStatement bounds one upsert of inventory rows.
const kubernetesInventoryRowsPerStatement = 1000

func (p *postgresProvider) KubernetesInventoryHead(parent context.Context, scope KubernetesInventoryScope) (KubernetesInventoryHead, bool, error) {
	if !scope.valid() {
		return KubernetesInventoryHead{}, false, ErrInvalidKubernetesInventory
	}
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	var head KubernetesInventoryHead
	// The header is not selected, so this lookup never reads it from TOAST.
	err := p.inventoryDB(parent).QueryRowContext(ctx, `SELECT seq, revision, purged_seq, published_at FROM kubernetes_inventory_heads WHERE org_id=$1 AND cluster_id=$2`, scope.OrgID, scope.ClusterID).
		Scan(&head.Seq, &head.Revision, &head.PurgedSeq, &head.PublishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return KubernetesInventoryHead{}, false, nil
	}
	if err != nil {
		return KubernetesInventoryHead{}, false, fmt.Errorf("storage: read kubernetes inventory head: %w", err)
	}
	head.PublishedAt = head.PublishedAt.UTC()
	return head, true, nil
}

// inventoryDB is the pool an inventory read uses. A read made for a page or a
// health report (a context from EvidenceReadContext) uses the history read
// pool; the inventory worker's reads, and every write, use the history save
// pool with the lease and the saves they go with. A page read never takes a
// connection a save or a publication waits for.
func (p *postgresProvider) inventoryDB(ctx context.Context) *sql.DB {
	if history, _ := ctx.Value(evidenceReadContextKey{}).(bool); history && p.historyDB != nil {
		return p.historyDB
	}
	return p.evidenceSaveDB()
}

// ReadKubernetesInventory reads in one repeatable-read snapshot, so the head
// and the rows always belong to the same publish. Page reads of the same
// scope and starting point that overlap share one database read (see
// readInventoryMerged).
func (p *postgresProvider) ReadKubernetesInventory(parent context.Context, scope KubernetesInventoryScope, since int64) (KubernetesInventoryRead, bool, error) {
	if !scope.valid() {
		return KubernetesInventoryRead{}, false, ErrInvalidKubernetesInventory
	}
	if history, _ := parent.Value(evidenceReadContextKey{}).(bool); history {
		return p.readInventoryMerged(parent, scope, since)
	}
	return p.readKubernetesInventory(parent, scope, since)
}

func (p *postgresProvider) readKubernetesInventory(parent context.Context, scope KubernetesInventoryScope, since int64) (KubernetesInventoryRead, bool, error) {
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	tx, err := p.inventoryDB(parent).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return KubernetesInventoryRead{}, false, fmt.Errorf("storage: read kubernetes inventory: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var result KubernetesInventoryRead
	head := &result.Head
	err = tx.QueryRowContext(ctx, `SELECT seq, revision, purged_seq, published_at, header FROM kubernetes_inventory_heads WHERE org_id=$1 AND cluster_id=$2`, scope.OrgID, scope.ClusterID).
		Scan(&head.Seq, &head.Revision, &head.PurgedSeq, &head.PublishedAt, &head.Header)
	if errors.Is(err, sql.ErrNoRows) {
		return KubernetesInventoryRead{}, false, nil
	}
	if err != nil {
		return KubernetesInventoryRead{}, false, fmt.Errorf("storage: read kubernetes inventory head: %w", err)
	}
	head.PublishedAt = head.PublishedAt.UTC()
	var rows *sql.Rows
	if since <= 0 || since > head.Seq || since < head.PurgedSeq {
		result.Full = true
		rows, err = tx.QueryContext(ctx, `SELECT part, scope, object_key, seq, data FROM kubernetes_inventory_objects
 WHERE org_id=$1 AND cluster_id=$2 AND seq<=$3 AND data IS NOT NULL ORDER BY part, scope, object_key`, scope.OrgID, scope.ClusterID, head.Seq)
	} else {
		rows, err = tx.QueryContext(ctx, `SELECT part, scope, object_key, seq, data FROM kubernetes_inventory_objects
 WHERE org_id=$1 AND cluster_id=$2 AND seq>$3 AND seq<=$4 ORDER BY part, scope, object_key`, scope.OrgID, scope.ClusterID, since, head.Seq)
	}
	if err != nil {
		return KubernetesInventoryRead{}, false, fmt.Errorf("storage: read kubernetes inventory rows: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var row KubernetesInventoryRow
		if err := rows.Scan(&row.Part, &row.Scope, &row.Key, &row.Seq, &row.Data); err != nil {
			return KubernetesInventoryRead{}, false, fmt.Errorf("storage: scan kubernetes inventory row: %w", err)
		}
		result.Rows = append(result.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return KubernetesInventoryRead{}, false, fmt.Errorf("storage: read kubernetes inventory rows: %w", err)
	}
	return result, true, nil
}

// PublishKubernetesInventory commits one generation in one transaction, on
// the history save pool with the lease and the saves it fences, so incident
// writes that hold the shared pool never stop a publication. The
// lease row is held FOR SHARE, so a claim that would take the lease waits for
// the commit; the head row is held FOR UPDATE, so two writers cannot both
// move it from the same base. The commit is the publication point: a failed
// or abandoned transaction leaves the previous generation whole.
func (p *postgresProvider) PublishKubernetesInventory(parent context.Context, publish KubernetesInventoryPublish) (int64, error) {
	if err := validKubernetesInventoryPublish(publish); err != nil {
		return 0, err
	}
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	tx, err := p.evidenceSaveDB().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("storage: publish kubernetes inventory: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var holds bool
	// An expiry further ahead than an inventory lease can run is not honored.
	err = tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT COALESCE(l->>'Owner'=$2 AND (l->>'Expires')::timestamptz>at AND (l->>'Expires')::timestamptz<=at+$3::interval, false)
 FROM (SELECT convert_from(data,'UTF8')::jsonb AS l, clock_timestamp() AS at FROM %s WHERE name=$1 FOR SHARE) lease`, blobTable(publish.LeaseKey)),
		publish.LeaseKey, publish.Owner, durationInterval(MaxKubernetesInventoryLeaseTerm+KubernetesLeaseSkewLeeway)).Scan(&holds)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrKubernetesInventoryLeaseLost
	}
	if err != nil {
		return 0, fmt.Errorf("storage: check kubernetes inventory lease: %w", err)
	}
	if !holds {
		return 0, ErrKubernetesInventoryLeaseLost
	}
	var current, markSeq int64
	var due bool
	err = tx.QueryRowContext(ctx, `SELECT seq, purge_mark_seq, clock_timestamp()-purge_mark_at>=$3::interval FROM kubernetes_inventory_heads WHERE org_id=$1 AND cluster_id=$2 FOR UPDATE`,
		publish.Scope.OrgID, publish.Scope.ClusterID, durationInterval(publish.TombstoneAge)).Scan(&current, &markSeq, &due)
	exists := err == nil
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if err != nil {
		return 0, fmt.Errorf("storage: read kubernetes inventory head: %w", err)
	}
	if current != publish.BaseSeq {
		return 0, ErrKubernetesInventoryBaseMoved
	}
	seq := publish.BaseSeq + 1
	for start := 0; start < len(publish.Rows); start += kubernetesInventoryRowsPerStatement {
		batch := publish.Rows[start:min(start+kubernetesInventoryRowsPerStatement, len(publish.Rows))]
		parts, scopes, keys, data := make([]int16, len(batch)), make([]string, len(batch)), make([]string, len(batch)), make([][]byte, len(batch))
		for i, row := range batch {
			parts[i], scopes[i], keys[i], data[i] = row.Part, row.Scope, row.Key, row.Data
			if row.Data != nil && len(row.Data) == 0 {
				data[i] = []byte{}
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO kubernetes_inventory_objects (org_id, cluster_id, part, scope, object_key, seq, data)
 SELECT $1, $2, r.part, r.scope, r.object_key, $3, r.data FROM unnest($4::smallint[], $5::text[], $6::text[], $7::bytea[]) AS r(part, scope, object_key, data)
 ON CONFLICT (org_id, cluster_id, part, scope, object_key) DO UPDATE SET seq=EXCLUDED.seq, data=EXCLUDED.data`,
			publish.Scope.OrgID, publish.Scope.ClusterID, seq, parts, scopes, keys, data)
		if err != nil {
			return 0, fmt.Errorf("storage: write kubernetes inventory rows: %w", err)
		}
	}
	if !exists {
		// The first publish of a cluster. Two writers racing here both find
		// no head; the one that inserts second changes nothing and is told
		// the base moved.
		result, err := tx.ExecContext(ctx, `INSERT INTO kubernetes_inventory_heads (org_id, cluster_id, seq, revision, purged_seq, purge_mark_seq, purge_mark_at, published_at, header)
 VALUES ($1, $2, $3, $4, 0, 0, clock_timestamp(), clock_timestamp(), $5) ON CONFLICT (org_id, cluster_id) DO NOTHING`,
			publish.Scope.OrgID, publish.Scope.ClusterID, seq, publish.Revision, publish.Header)
		if err != nil {
			return 0, fmt.Errorf("storage: write kubernetes inventory head: %w", err)
		}
		if inserted, err := result.RowsAffected(); err != nil || inserted != 1 {
			return 0, ErrKubernetesInventoryBaseMoved
		}
	} else {
		// Removed rows are purged once they are older than the tombstone
		// age: the head remembers where it stood at the last purge, and the
		// next purge removes only the rows removed at or before that point.
		update := `UPDATE kubernetes_inventory_heads SET seq=$3, revision=$4, header=$5, published_at=clock_timestamp() WHERE org_id=$1 AND cluster_id=$2`
		args := []any{publish.Scope.OrgID, publish.Scope.ClusterID, seq, publish.Revision, publish.Header}
		if due {
			if _, err = tx.ExecContext(ctx, `DELETE FROM kubernetes_inventory_objects WHERE org_id=$1 AND cluster_id=$2 AND data IS NULL AND seq<=$3`, publish.Scope.OrgID, publish.Scope.ClusterID, markSeq); err != nil {
				return 0, fmt.Errorf("storage: purge kubernetes inventory rows: %w", err)
			}
			update = `UPDATE kubernetes_inventory_heads SET seq=$3, revision=$4, header=$5, published_at=clock_timestamp(),
 purged_seq=GREATEST(purged_seq, $6), purge_mark_seq=$7, purge_mark_at=clock_timestamp() WHERE org_id=$1 AND cluster_id=$2`
			args = append(args, markSeq, publish.BaseSeq)
		}
		if _, err = tx.ExecContext(ctx, update, args...); err != nil {
			return 0, fmt.Errorf("storage: write kubernetes inventory head: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("storage: commit kubernetes inventory: %w", err)
	}
	return seq, nil
}

// durationInterval renders d as a Postgres interval literal.
func durationInterval(d time.Duration) string {
	return fmt.Sprintf("%d microseconds", max(d, 0).Microseconds())
}
