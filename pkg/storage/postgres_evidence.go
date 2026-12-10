package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/jackc/pgx/v5/pgconn"
)

func (p *postgresProvider) EvidencePolicy() EvidencePolicy {
	return EvidencePolicy{Mode: "unbounded_database", Retention: p.evidenceRetention}
}

func (p *postgresProvider) CommitEvidence(parent context.Context, scope EvidenceScope, batch EvidenceBatch) error {
	key, err := evidenceScopeKey(scope)
	if err != nil {
		return err
	}
	batch = normalizeEvidenceBatch(batch)
	if err = validEvidenceBatch(batch); err != nil {
		return err
	}
	if batch.ObservationHeartbeat == 0 {
		batch.ObservationHeartbeat = p.observationHeartbeat
	}
	return evidenceSaveError(p.saveEvidence(parent, key, scope, batch))
}

// errEvidenceAlreadySaved ends a save whose capture an earlier attempt saved.
var errEvidenceAlreadySaved = errors.New("storage: capture already saved")

// errEvidenceSaveSplit reports that a capture's own journal records do not
// fit one save part.
var errEvidenceSaveSplit = errors.New("storage: capture is saved in parts")

// saveEvidence saves a capture in transactions that each write at most one
// part: the save chunk in records and the part byte bound in payload.
//
// A capture whose journal records fit one part is saved in one transaction.
// A larger one writes the producer's journal records part by part, each in its
// own transaction, and then a final transaction that holds the issue records
// it derives, the read models and the checkpoint. Readers pin to the checkpoint's sequence, so they never
// see a partly saved capture. Each record write is idempotent by event and
// content: a failed part is retried alone, a later retry of the capture
// appends nothing twice, and a part that times out is retried at half the
// size, never the whole capture at full size. Every transaction runs inside
// the caller's fence and confirms the lease first, so a caller can serve
// other work between parts.
func (p *postgresProvider) saveEvidence(parent context.Context, key string, scope EvidenceScope, batch EvidenceBatch) error {
	batch.Records = latestEvidenceRecords(batch.Records)
	cutoff := p.evidenceCutoff()
	size := max(1, p.evidenceSaveChunk)
	stats := evidenceWriteStats{Offered: len(batch.Records)}
	part := 0
	// A capture saved before, such as the one a process restores at start
	// and offers again in case its predecessor never saved it, ends here,
	// without a save transaction.
	if done, err := p.evidenceCaptureSaved(parent, key, batch); done || err != nil {
		return err
	}
	started := p.evidenceSaveNow()
	batch.catchUpBatch = p.catchUpBatchFor(key)
	var written evidenceWriteStats
	var records []EvidenceRecord
	var err error
	catchUps := 0
	// The final and its retries together take at most twice one save's time
	// limit, and never past the caller's own.
	attempts, stopAttempts := context.WithTimeout(parent, 2*p.evidenceSaveLimit())
	for {
		written, records, catchUps, err = p.commitEvidenceFinal(attempts, key, scope, batch, nil, 0, size, part, cutoff)
		if !evidenceSaveTimedOut(err) {
			break
		}
		// A final that timed out once its catch-up read had started (it
		// read catch-up candidates, or ran out of time while reading them)
		// halves the scope's catch-up batch, and runs again with the smaller
		// batch while the batch can shrink and time is left; its journal is
		// not split into parts for a slow catch-up. A final that ran out of
		// time before that read (waiting for a connection, the partition
		// lock or the lease guard) was not slowed by catching up: the batch
		// stays and the final does not run again.
		if catchUps != catchUpReadUnfinished && catchUps <= 0 {
			break
		}
		shrinkable := batch.catchUpBatch > minCatchUpBatch
		batch.catchUpBatch = p.shrinkCatchUpBatch(key, batch.catchUpLimit(), started)
		if !shrinkable || attempts.Err() != nil {
			break
		}
		logging.Debugf("storage: evidence save timed out; running it again with a catch-up batch of %d", batch.catchUpBatch)
	}
	stopAttempts()
	if errors.Is(err, errEvidenceAlreadySaved) {
		return nil
	}
	if err == nil {
		p.noteCatchUpRead(key, batch, catchUps, started)
		stats.add(written)
		p.noteEvidenceWrite(stats)
		return nil
	}
	if records == nil || !errors.Is(err, errEvidenceSaveSplit) && !evidenceSaveTimedOut(err) {
		return err
	}
	// A final transaction that timed out is not run again for this capture:
	// its journal records are saved in parts, which is lasting progress the
	// next capture's final transaction adopts, and the timeout is returned,
	// marked as saved in parts, so the caller backs off before that capture
	// and knows none of its changes is lost.
	//
	// The parts hold only the producer's records whose identities stay the
	// same in the next capture. Records named after this capture are written
	// only by the final transaction that commits it, so a final that fails
	// leaves none behind for the next capture to write again under its own
	// name: the issue records a save derives (openings, observations and
	// resolutions), and the producer's coverage gaps, which the next capture
	// reports again over the longer stretch.
	records = make([]EvidenceRecord, 0, len(batch.Records))
	for _, record := range batch.Records {
		if record.Type != "coverage_gap" {
			records = append(records, record)
		}
	}
	finalTimeout := error(nil)
	if evidenceSaveTimedOut(err) {
		if parent.Err() != nil || size <= minEvidenceSaveChunk {
			return err
		}
		finalTimeout = err
		size = max(minEvidenceSaveChunk, size/2)
		logging.Debugf("storage: evidence save timed out in one transaction; saving its journal records in parts of %d records and the rest with a later capture", size)
	}
	saved := map[string]bool{}
	for start := 0; start < len(records); {
		end := evidencePartEnd(records, start, size)
		part++
		written, committed, err := p.commitEvidencePart(parent, key, scope, batch, records[start:end], part, cutoff)
		if evidenceSaveTimedOut(err) {
			// A save whose own deadline has passed stops; otherwise the part
			// is retried alone at half the size.
			if parent.Err() != nil || size <= minEvidenceSaveChunk {
				return err
			}
			size = max(minEvidenceSaveChunk, size/2)
			logging.Debugf("storage: evidence save part timed out; retrying it alone at %d records", size)
			continue
		}
		if err != nil {
			return err
		}
		if committed {
			// This capture was already saved in full by an earlier attempt.
			return nil
		}
		stats.add(written)
		stats.Parts++
		for _, record := range records[start:end] {
			saved[record.ID+"\x00"+evidenceVersion(record)] = true
		}
		start = end
	}
	if finalTimeout != nil {
		return fmt.Errorf("%w: %w", ErrEvidenceSavedInParts, finalTimeout)
	}
	written, _, catchUps, err = p.commitEvidenceFinal(parent, key, scope, batch, saved, stats.High, size, part+1, cutoff)
	if errors.Is(err, errEvidenceAlreadySaved) {
		return nil
	}
	if evidenceSaveTimedOut(err) && (catchUps == catchUpReadUnfinished || catchUps > 0) {
		p.shrinkCatchUpBatch(key, batch.catchUpLimit(), started)
	}
	if err != nil {
		// Every part is saved, so the next capture's final adopts them.
		return fmt.Errorf("%w: %w", ErrEvidenceSavedInParts, err)
	}
	p.noteCatchUpRead(key, batch, catchUps, started)
	stats.add(written)
	p.noteEvidenceWrite(stats)
	return nil
}

// evidenceCaptureSaved answers a capture the scope already holds, the way a
// save transaction would but without the partition lock, the checkpoint lock
// or the issue read. It looks the capture up under the deletion generation the
// batch was prepared for; only a capture found saved goes on to the checks a
// save makes before it: inside the caller's fence, the lease confirmed
// (KeepLease) and the save's guard holding. It reports done when the capture
// is saved and those pass, and the error a save would answer when the fence,
// the lease or the guard refuses it. Anything else, including a store that
// cannot answer in time, leaves the capture to the save, which decides it
// inside its own transaction.
func (p *postgresProvider) evidenceCaptureSaved(parent context.Context, key string, batch EvidenceBatch) (done bool, err error) {
	if batch.GuardKey != "" && batch.GuardOwner == "" {
		// A guard by exact bytes locks the guard row: left to the save.
		return false, nil
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	var saved bool
	if p.evidenceSaveDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM kubernetes_evidence_captures c JOIN kubernetes_evidence_scopes s ON s.scope_key=c.scope_key
 WHERE c.scope_key=$1 AND c.capture_id=$2 AND COALESCE((s.checkpoint->>'generation')::numeric,0)=$3::numeric)`, key, batch.ID, strconv.FormatUint(batch.Generation, 10)).Scan(&saved) != nil || !saved {
		return false, nil
	}
	err = evidenceFenced(parent, batch, func() error {
		if batch.KeepLease != nil {
			guard, err := batch.KeepLease(parent)
			if err != nil {
				return err
			}
			batch.GuardExpected = guard
		}
		tx, err := p.evidenceSaveDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil
		}
		defer tx.Rollback()
		if err = evidenceSaveGuard(ctx, tx, batch); err != nil {
			if errors.Is(err, ErrEvidenceConflict) {
				return err
			}
			return nil
		}
		done = tx.Commit() == nil
		return nil
	})
	return done, err
}

// evidenceFenced runs one save transaction inside the caller's fence.
func evidenceFenced(ctx context.Context, batch EvidenceBatch, transaction func() error) error {
	if batch.Fence == nil {
		return transaction()
	}
	return batch.Fence(ctx, transaction)
}

// commitEvidencePart writes one part of a capture's journal records in its
// own transaction. It reports committed when the capture is already saved.
func (p *postgresProvider) commitEvidencePart(parent context.Context, key string, scope EvidenceScope, batch EvidenceBatch, records []EvidenceRecord, part int, cutoff time.Time) (evidenceWriteStats, bool, error) {
	var written evidenceWriteStats
	committed := false
	// Every statement input that comes from the part alone is built before
	// the transaction opens, so it never waits on this process while it holds
	// the partition lock and the scope's checkpoint row.
	partitions := evidencePartitionsFor(EvidenceBatch{At: batch.At, Records: records}, cutoff)
	events, err := newEvidenceEventsInput(records, batch.ObservationHeartbeat, cutoff)
	if err != nil {
		return written, committed, err
	}
	err = evidenceFenced(parent, batch, func() error {
		ctx, cancel, tx, err := p.beginEvidenceSave(parent, &batch)
		if err != nil {
			return err
		}
		defer cancel()
		defer tx.Rollback()
		if p.evidenceChunkFault != nil {
			if err = p.evidenceChunkFault(ctx, tx, part, len(records)); err != nil {
				return err
			}
		}
		if err = prepareEvidencePartitions(ctx, tx, partitions); err != nil {
			return err
		}
		if err = evidenceSaveGuard(ctx, tx, batch); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO kubernetes_evidence_scopes(scope_key,org_id,cluster_id,cluster_uid,read_model_ready,heads_backfill,observed_lag_scan) VALUES($1,$2,$3,$4,TRUE,NULL,NULL) ON CONFLICT DO NOTHING`, key, NormalizeOrgID(scope.OrgID), scope.ClusterID, scope.ClusterUID); err != nil {
			return err
		}
		var raw []byte
		if err = tx.QueryRowContext(ctx, `SELECT checkpoint FROM kubernetes_evidence_scopes WHERE scope_key=$1 FOR UPDATE`, key).Scan(&raw); err != nil {
			return err
		}
		var checkpoint EvidenceCheckpoint
		if err = json.Unmarshal(raw, &checkpoint); err != nil {
			return err
		}
		if checkpoint.Generation != batch.Generation {
			return ErrEvidenceConflict
		}
		var exists bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM kubernetes_evidence_captures WHERE scope_key=$1 AND capture_id=$2)`, key, batch.ID).Scan(&exists); err != nil {
			return err
		}
		if exists {
			committed = true
			return tx.Commit()
		}
		if checkpoint.ID != batch.Expected || batch.At.Before(checkpoint.At) {
			return ErrEvidenceConflict
		}
		if written, err = writeEvidenceEventsInput(ctx, tx, key, events); err != nil {
			return err
		}
		// Mark the save in progress and remember the highest sequence it
		// wrote, which a later attempt that re-offers this part cannot see.
		// A save abandoned after this part (rejected, lease lost or timed
		// out) leaves both behind on purpose. Its rows already moved the
		// scope's event counters, which readers pinned to the older
		// checkpoint must not use, so the marker stays until the next final
		// transaction covers those rows; clearing it earlier would count rows
		// no reader can list.
		if _, err = tx.ExecContext(ctx, `UPDATE kubernetes_evidence_scopes SET checkpoint=jsonb_set(jsonb_set(checkpoint,'{saving}',to_jsonb($2::text)),'{saving_high}',to_jsonb(GREATEST(COALESCE((checkpoint->>'saving_high')::bigint,0),$3::bigint))) WHERE scope_key=$1`, key, batch.ID, int64(written.High)); err != nil {
			return err
		}
		return tx.Commit()
	})
	return written, committed, err
}

// beginEvidenceSave opens one save transaction, bounded by the save timeout.
// The lease is confirmed, and renewed when needed, before every transaction,
// so a long capture never outlives it. Every save statement is planned for its
// actual values: a generic plan can look new events up through an index that
// does not lead with the event's key and read the scope's whole history.
func (p *postgresProvider) beginEvidenceSave(parent context.Context, batch *EvidenceBatch) (context.Context, context.CancelFunc, *sql.Tx, error) {
	if batch.KeepLease != nil {
		guard, err := batch.KeepLease(parent)
		if err != nil {
			return nil, nil, nil, err
		}
		batch.GuardExpected = guard
	}
	timeout := p.evidenceSaveTimeout
	if timeout <= 0 {
		timeout = defaultEvidenceSaveTimeout
	}
	// The database bounds each statement and lock wait too, set before the
	// partition lock is requested, so a wait ends even if this process stops
	// watching it. Its limit is a second past the transaction's deadline, so
	// a save normally ends on that deadline, and either reads as a timeout.
	settings := fmt.Sprintf(`SET LOCAL plan_cache_mode = force_custom_plan; SET LOCAL statement_timeout='%[1]dms'; SET LOCAL lock_timeout='%[1]dms'; `, (timeout + time.Second).Milliseconds())
	ctx, cancel := context.WithTimeout(parent, timeout)
	tx, err := p.evidenceSaveDB().BeginTx(ctx, nil)
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	if _, err = tx.ExecContext(ctx, settings+evidenceHeadsWriter); err != nil {
		_ = tx.Rollback()
		cancel()
		return nil, nil, nil, err
	}
	return ctx, cancel, tx, nil
}

// evidenceSaveGuard fences a save to the lease holder named by the batch.
func evidenceSaveGuard(ctx context.Context, tx *sql.Tx, batch EvidenceBatch) error {
	if batch.GuardKey == "" {
		return nil
	}
	if batch.GuardOwner != "" {
		// A conditional read, not a row lock: the holder's own publications
		// and renewals write the lease row while a save runs and never wait
		// on it. Without the lock, a takeover can commit between this check
		// and this transaction's commit; what protects the history then is
		// the checkpoint chain, since the new holder's save and this one
		// cannot both advance the same checkpoint, and the later one fails
		// with a conflict. The expiry is read against the clock at the
		// check, not the transaction's start: the check runs after the
		// partition lock wait, which can outlast the lease.
		var holds bool
		err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT EXISTS(SELECT 1 FROM %s WHERE name=$1 AND convert_from(data,'UTF8')::jsonb->>'Owner'=$2 AND (convert_from(data,'UTF8')::jsonb->>'Expires')::timestamptz>clock_timestamp())`, blobTable(batch.GuardKey)), batch.GuardKey, batch.GuardOwner).Scan(&holds)
		if err != nil {
			return err
		}
		if !holds {
			return ErrEvidenceConflict
		}
		return nil
	}
	var actual []byte
	err := tx.QueryRowContext(ctx, fmt.Sprintf("SELECT data FROM %s WHERE name=$1 FOR UPDATE", blobTable(batch.GuardKey)), batch.GuardKey).Scan(&actual)
	if err == sql.ErrNoRows {
		return ErrEvidenceConflict
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(actual, batch.GuardExpected) {
		return ErrEvidenceConflict
	}
	return nil
}

// commitEvidenceFinal is the transaction that advances the checkpoint. With
// saved nil it also writes the capture's journal records, but only when the
// producer's records fit one part: otherwise it writes nothing and answers
// errEvidenceSaveSplit
// with the records to save in parts. With saved set, the producer's records
// were written by earlier parts, and the records not among them, which are the
// issue records this transaction derives, are written here beside the read
// models and the checkpoint, which then covers savedHigh, the highest
// sequence the parts wrote.
//
// It also answers how many catch-up candidates the save read: -1 when the
// transaction ended before its catch-up read started, catchUpReadUnfinished
// when it ended during that read.
func (p *postgresProvider) commitEvidenceFinal(parent context.Context, key string, scope EvidenceScope, batch EvidenceBatch, saved map[string]bool, savedHigh uint64, size, part int, cutoff time.Time) (evidenceWriteStats, []EvidenceRecord, int, error) {
	var written evidenceWriteStats
	var derived []EvidenceRecord
	catchUps := -1
	// The partitions come from the capture alone and are listed before the
	// transaction opens. The records, read models and checkpoint it writes
	// are derived from the issue state it reads, so they are built inside it,
	// between the read and the writes, and nothing else runs there.
	partitions := evidencePartitionsFor(batch, cutoff)
	err := evidenceFenced(parent, batch, func() error {
		ctx, cancel, tx, err := p.beginEvidenceSave(parent, &batch)
		if err != nil {
			return err
		}
		defer cancel()
		defer tx.Rollback()
		// Partitions first: their shared lock is always taken before the
		// guard and checkpoint rows, as retention takes its own.
		if err = prepareEvidencePartitions(ctx, tx, partitions); err != nil {
			return err
		}
		readStarted := false
		base, err := loadEvidenceSaveBase(context.WithValue(ctx, catchUpReadStartedKey{}, &readStarted), tx, key, scope, batch, false)
		if err != nil {
			if readStarted {
				catchUps = catchUpReadUnfinished
			}
			return err
		}
		catchUps = base.catchUps
		state, records, err := p.applyEvidenceToBase(ctx, tx, key, &base, batch)
		if err != nil {
			return err
		}
		records, observed, err := catchUpWithoutMonth(ctx, tx, state, records)
		if err != nil {
			return err
		}
		derived = records
		pending := records
		if saved == nil {
			// Only the producer's own records are ever written in parts;
			// the records a save derives (openings, resolutions, catch-ups)
			// are written by the final transaction either way. So a capture
			// is split only when its own journal is too large for one part,
			// never for a large catch-up.
			if len(batch.Records) > 0 && evidencePartEnd(batch.Records, 0, size) < len(batch.Records) {
				return errEvidenceSaveSplit
			}
		} else {
			pending = make([]EvidenceRecord, 0)
			for _, record := range records {
				if !saved[record.ID+"\x00"+evidenceVersion(record)] {
					pending = append(pending, record)
				}
			}
		}
		if p.evidenceChunkFault != nil {
			if err = p.evidenceChunkFault(ctx, tx, part, len(pending)); err != nil {
				return err
			}
		}
		events, err := newEvidenceEventsInput(pending, batch.ObservationHeartbeat, cutoff)
		if err != nil {
			return err
		}
		if written, err = writeEvidenceEventsInput(ctx, tx, key, events); err != nil {
			return err
		}
		// Readers pin to this sequence: it covers every part of the capture.
		// It also adopts the parts of an earlier save that was abandoned:
		// they are real observed changes, journal sequences only grow, and a
		// re-offered change matches its stored row by event and content, so
		// they become history here, each once, rather than being fenced out.
		state.Checkpoint.HighSequence = max(state.Checkpoint.HighSequence, state.Checkpoint.SavingHigh, savedHigh, written.High)
		state.Checkpoint.Saving, state.Checkpoint.SavingHigh = "", 0
		observed.Checkpoint = state.Checkpoint
		if err = writeOccurrenceVersions(ctx, tx, key, observed); err != nil {
			return err
		}
		if err = writeOccurrenceReadModels(ctx, tx, key, state, batch.ObservationHeartbeat); err != nil {
			return err
		}
		raw, err := json.Marshal(state.Checkpoint)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE kubernetes_evidence_scopes SET checkpoint=$2,high_sequence=GREATEST(high_sequence,$3),scope_binding=COALESCE(NULLIF($4,''),scope_binding),updated_at=$5 WHERE scope_key=$1`, key, raw, int64(state.Checkpoint.HighSequence), batch.ScopeBinding, batch.At); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO kubernetes_evidence_captures(scope_key,capture_id,observed_at) VALUES($1,$2,$3)`, key, batch.ID, batch.At); err != nil {
			return err
		}
		return tx.Commit()
	})
	return written, derived, catchUps, err
}

// loadEvidenceSaveState locks the scope's checkpoint and builds the issue
// state a save applies the capture to; see loadEvidenceSaveBase.
func loadEvidenceSaveState(ctx context.Context, tx *sql.Tx, key string, scope EvidenceScope, batch EvidenceBatch, full bool) (evidenceState, error) {
	base, err := loadEvidenceSaveBase(ctx, tx, key, scope, batch, full)
	if err != nil {
		return evidenceState{}, err
	}
	return base.state()
}

// loadEvidenceSaveBase locks the scope's checkpoint and reads the issue rows
// a save applies the capture to. It answers errEvidenceAlreadySaved when the
// capture was saved by an earlier attempt. Unless full is set, the rows the
// capture is not expected to write are read without their payloads; see
// readEvidenceIssues.
func loadEvidenceSaveBase(ctx context.Context, tx *sql.Tx, key string, scope EvidenceScope, batch EvidenceBatch, full bool) (evidenceSaveBase, error) {
	if err := evidenceSaveGuard(ctx, tx, batch); err != nil {
		return evidenceSaveBase{}, err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO kubernetes_evidence_scopes(scope_key,org_id,cluster_id,cluster_uid,read_model_ready,heads_backfill,observed_lag_scan) VALUES($1,$2,$3,$4,TRUE,NULL,NULL) ON CONFLICT DO NOTHING`, key, NormalizeOrgID(scope.OrgID), scope.ClusterID, scope.ClusterUID)
	if err != nil {
		return evidenceSaveBase{}, err
	}
	var raw []byte
	var storedHigh uint64
	err = tx.QueryRowContext(ctx, `SELECT checkpoint,high_sequence FROM kubernetes_evidence_scopes WHERE scope_key=$1 FOR UPDATE`, key).Scan(&raw, &storedHigh)
	if err != nil {
		return evidenceSaveBase{}, err
	}
	var checkpoint EvidenceCheckpoint
	if err = json.Unmarshal(raw, &checkpoint); err != nil {
		return evidenceSaveBase{}, err
	}
	if checkpoint.Generation != batch.Generation {
		return evidenceSaveBase{}, ErrEvidenceConflict
	}
	var exists bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM kubernetes_evidence_captures WHERE scope_key=$1 AND capture_id=$2)`, key, batch.ID).Scan(&exists)
	if err != nil {
		return evidenceSaveBase{}, err
	}
	if exists {
		return evidenceSaveBase{}, errEvidenceAlreadySaved
	}
	if checkpoint.ID != batch.Expected || batch.At.Before(checkpoint.At) {
		return evidenceSaveBase{}, ErrEvidenceConflict
	}
	base, err := readEvidenceIssues(ctx, tx, key, batch, checkpoint, full)
	if err != nil {
		return evidenceSaveBase{}, err
	}
	base.checkpoint, base.storedHigh = raw, storedHigh
	return base, nil
}

func (p *postgresProvider) EvidenceCheckpoint(parent context.Context, scope EvidenceScope) (EvidenceCheckpoint, error) {
	key, err := evidenceScopeKey(scope)
	if err != nil {
		return EvidenceCheckpoint{}, err
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	var raw []byte
	var high uint64
	if history, _ := ctx.Value(evidenceReadContextKey{}).(bool); history {
		tx, readErr := p.beginEvidenceRead(ctx)
		if readErr != nil {
			return EvidenceCheckpoint{}, readErr
		}
		defer tx.Rollback()
		err = tx.QueryRowContext(ctx, `SELECT checkpoint,high_sequence FROM kubernetes_evidence_scopes WHERE scope_key=$1`, key).Scan(&raw, &high)
		if err == nil {
			err = tx.Commit()
		}
	} else {
		err = p.evidenceSaveDB().QueryRowContext(ctx, `SELECT checkpoint,high_sequence FROM kubernetes_evidence_scopes WHERE scope_key=$1`, key).Scan(&raw, &high)
	}
	if err == sql.ErrNoRows {
		return EvidenceCheckpoint{}, nil
	}
	if err != nil {
		return EvidenceCheckpoint{}, err
	}
	var checkpoint EvidenceCheckpoint
	err = json.Unmarshal(raw, &checkpoint)
	checkpoint.HighSequence = max(checkpoint.HighSequence, high)
	return checkpoint, err
}

func (p *postgresProvider) QueryEvidence(parent context.Context, scope EvidenceScope, query EvidenceQuery) (EvidencePage, error) {
	if query.Type == "occurrence" {
		return p.queryOccurrences(parent, scope, query)
	}
	query, cursor, err := prepareEvidenceQuery(scope, query)
	if err != nil {
		return EvidencePage{}, err
	}
	readScopes, err := evidenceReadScopes(scope)
	if err != nil {
		return EvidencePage{}, err
	}
	keys := []string{}
	for _, readScope := range readScopes {
		key, keyErr := evidenceScopeKey(readScope)
		if keyErr != nil {
			return EvidencePage{}, keyErr
		}
		keys = append(keys, key)
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	page, err := p.queryEvidencePage(ctx, keys, query, cursor)
	if evidenceMonthDropped(err) {
		// Retention dropped a month the read had listed but not yet read:
		// read again with the months that remain.
		page, err = p.queryEvidencePage(ctx, keys, query, cursor)
	}
	return page, err
}

// evidenceMonthDropped reports a read that named a monthly partition removed
// after the read listed the months.
func evidenceMonthDropped(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

// queryEvidencePage reads one page of the scopes' journal in one transaction.
func (p *postgresProvider) queryEvidencePage(ctx context.Context, keys []string, query EvidenceQuery, cursor evidenceCursor) (EvidencePage, error) {
	tx, err := p.beginEvidenceRead(ctx)
	if err != nil {
		return EvidencePage{}, err
	}
	defer tx.Rollback()
	countGeneration := p.evidenceCountGeneration()
	page := EvidencePage{Policy: p.EvidencePolicy(), Since: query.Since, Until: query.Until, Counts: map[string]int{}}
	generations := make([]uint64, len(keys))
	pruneRevisions := make([]uint64, len(keys))
	ready := true
	highSequences := make([]uint64, len(keys))
	summaryCounts := map[string]int{}
	checkpointRows, err := tx.QueryContext(ctx, `SELECT scope_key,checkpoint,high_sequence,read_model_ready,event_counts FROM kubernetes_evidence_scopes WHERE scope_key=ANY($1::text[]) ORDER BY array_position($1::text[],scope_key)`, keys)
	if err != nil {
		return page, err
	}
	for checkpointRows.Next() {
		var raw []byte
		var checkpoint EvidenceCheckpoint
		var key string
		var high uint64
		var modelReady bool
		var countsRaw []byte
		if err = checkpointRows.Scan(&key, &raw, &high, &modelReady, &countsRaw); err != nil {
			checkpointRows.Close()
			return page, err
		}
		ready = ready && modelReady
		if len(keys) == 1 {
			if err = json.Unmarshal(countsRaw, &summaryCounts); err != nil {
				checkpointRows.Close()
				return page, err
			}
		}
		if err = json.Unmarshal(raw, &checkpoint); err != nil {
			checkpointRows.Close()
			return page, err
		}
		for i, candidate := range keys {
			if candidate == key {
				generations[i] = checkpoint.Generation
				highSequences[i] = high
				pruneRevisions[i] = checkpoint.PruneRevision
			}
		}
		page.Checkpoint = mergeEvidenceCheckpoint(page.Checkpoint, checkpoint)
	}
	if err = checkpointRows.Err(); err != nil {
		checkpointRows.Close()
		return page, err
	}
	checkpointRows.Close()
	if !ready {
		return page, ErrEvidenceNotReady
	}

	if query.Cursor == "" {
		cursor.Generations = generations
		cursor.PruneRevisions = pruneRevisions
		cursor.Highs = highSequences
	} else if len(cursor.Generations) != len(keys) || len(cursor.Highs) != len(keys) {
		return page, ErrInvalidEvidence
	}
	if len(cursor.PruneRevisions) != len(keys) {
		return page, ErrEvidenceConflict
	}
	for i, generation := range generations {
		if cursor.Generations[i] != generation || cursor.PruneRevisions[i] != pruneRevisions[i] {
			// History was pruned or replaced since the cursor was issued.
			return page, ErrEvidenceCursorExpired
		}
	}
	return p.queryJournalPage(ctx, tx, keys, query, cursor, page, countGeneration, summaryCounts)
}

// DeleteEvidence is explicit operator lifecycle, never part of normal capture.
func (p *postgresProvider) DeleteEvidence(parent context.Context, scope EvidenceScope) error {
	key, err := evidenceScopeKey(scope)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	finish := p.beginEvidenceDeletion()
	defer finish()
	tx, err := p.evidenceSaveDB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, evidenceHeadsWriter); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO kubernetes_evidence_scopes(scope_key,org_id,cluster_id,cluster_uid) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, key, NormalizeOrgID(scope.OrgID), scope.ClusterID, scope.ClusterUID)
	if err != nil {
		return err
	}
	var raw []byte
	if err = tx.QueryRowContext(ctx, `SELECT checkpoint FROM kubernetes_evidence_scopes WHERE scope_key=$1 FOR UPDATE`, key).Scan(&raw); err != nil {
		return err
	}
	var checkpoint EvidenceCheckpoint
	if err = json.Unmarshal(raw, &checkpoint); err != nil {
		return err
	}
	if checkpoint.Generation == ^uint64(0) {
		return ErrEvidenceLimit
	}
	for _, table := range []string{"kubernetes_evidence_observations_retired", "kubernetes_evidence_events_retired"} {
		var exists bool
		if err = tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
			return err
		}
		if exists {
			if _, err = tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE scope_key=$1", key); err != nil {
				return err
			}
		}
	}
	for _, table := range []string{"kubernetes_evidence_occurrence_observations", "kubernetes_evidence_occurrence_read_versions", "kubernetes_evidence_occurrence_versions", "kubernetes_evidence_event_heads", "kubernetes_evidence_events", "kubernetes_evidence_issues", "kubernetes_evidence_captures"} {
		if _, err = tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE scope_key=$1", key); err != nil {
			return err
		}
	}
	raw, err = json.Marshal(EvidenceCheckpoint{Generation: checkpoint.Generation + 1, CommitRevision: max(checkpoint.CommitRevision, checkpoint.OccurrenceRevision) + 1})
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE kubernetes_evidence_scopes SET checkpoint=$2,high_sequence=0,event_counts='{}',read_model_ready=TRUE,backfill_sequence=0,backfill_occurrence='',heads_backfill=NULL,gap_reach=NULL,observed_lag='0',observed_lag_scan=NULL WHERE scope_key=$1`, key, raw); err != nil {
		return err
	}
	return tx.Commit()
}

func nullEvidenceTime(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return value
}

type evidenceCountSnapshot struct {
	Total          int
	Counts         map[string]int
	Buckets        []int
	BucketsCounted int
	Expires        time.Time
}

func cloneEvidenceCounts(counts map[string]int) map[string]int {
	copy := make(map[string]int, len(counts))
	for kind, count := range counts {
		copy[kind] = count
	}
	return copy
}

// evidenceCountSnapshotFor returns the kept count of key, its intervals
// included, as evidenceCounts does.
func (p *postgresProvider) evidenceCountSnapshotFor(key string, generations ...uint64) (evidenceCountSnapshot, bool) {
	p.evidenceQueryMu.Lock()
	defer p.evidenceQueryMu.Unlock()
	if p.evidenceDeleting > 0 || len(generations) > 0 && generations[0] != p.evidenceQueryGeneration {
		return evidenceCountSnapshot{}, false
	}
	snapshot, found := p.evidenceQueries[key]
	if !found || !snapshot.Expires.After(time.Now()) {
		if found {
			delete(p.evidenceQueries, key)
		}
		return evidenceCountSnapshot{}, false
	}
	snapshot.Counts = cloneEvidenceCounts(snapshot.Counts)
	snapshot.Buckets = append([]int(nil), snapshot.Buckets...)
	return snapshot, true
}

// rememberEvidenceCountSnapshot keeps a count with its intervals, as
// rememberEvidenceCounts keeps a count.
func (p *postgresProvider) rememberEvidenceCountSnapshot(key string, snapshot evidenceCountSnapshot, generations ...uint64) {
	p.rememberEvidenceCounts(key, snapshot.Total, snapshot.Counts, generations...)
	p.evidenceQueryMu.Lock()
	defer p.evidenceQueryMu.Unlock()
	if kept, found := p.evidenceQueries[key]; found {
		kept.Buckets, kept.BucketsCounted = append([]int(nil), snapshot.Buckets...), snapshot.BucketsCounted
		p.evidenceQueries[key] = kept
	}
}

func (p *postgresProvider) evidenceCounts(key string, generations ...uint64) (int, map[string]int, bool) {
	p.evidenceQueryMu.Lock()
	defer p.evidenceQueryMu.Unlock()
	if p.evidenceDeleting > 0 || len(generations) > 0 && generations[0] != p.evidenceQueryGeneration {
		return 0, nil, false
	}
	snapshot, found := p.evidenceQueries[key]
	if !found || !snapshot.Expires.After(time.Now()) {
		if found {
			delete(p.evidenceQueries, key)
		}
		return 0, nil, false
	}
	return snapshot.Total, cloneEvidenceCounts(snapshot.Counts), true
}

// This bounded cache avoids recounting an unchanged indexed prefix on every
// page. Its lifetime limits query work only; it never expires retained rows.
func (p *postgresProvider) rememberEvidenceCounts(key string, total int, counts map[string]int, generations ...uint64) {
	p.evidenceQueryMu.Lock()
	defer p.evidenceQueryMu.Unlock()
	if p.evidenceDeleting > 0 || len(generations) > 0 && generations[0] != p.evidenceQueryGeneration {
		return
	}
	now := time.Now()
	if p.evidenceQueries == nil {
		p.evidenceQueries = map[string]evidenceCountSnapshot{}
	}
	oldestKey := ""
	oldest := time.Time{}
	for candidate, snapshot := range p.evidenceQueries {
		if !snapshot.Expires.After(now) {
			delete(p.evidenceQueries, candidate)
			continue
		}
		if oldest.IsZero() || snapshot.Expires.Before(oldest) {
			oldestKey, oldest = candidate, snapshot.Expires
		}
	}
	if len(p.evidenceQueries) >= 128 {
		delete(p.evidenceQueries, oldestKey)
	}
	p.evidenceQueries[key] = evidenceCountSnapshot{Total: total, Counts: cloneEvidenceCounts(counts), Expires: now.Add(10 * time.Minute)}
}

func (p *postgresProvider) evidenceCountGeneration() uint64 {
	p.evidenceQueryMu.Lock()
	defer p.evidenceQueryMu.Unlock()
	return p.evidenceQueryGeneration
}
func (p *postgresProvider) beginEvidenceDeletion() func() {
	p.evidenceQueryMu.Lock()
	p.evidenceQueryGeneration++
	p.evidenceDeleting++
	p.evidenceQueries = nil
	p.evidenceQueryMu.Unlock()
	return func() {
		p.evidenceQueryMu.Lock()
		p.evidenceQueryGeneration++
		p.evidenceDeleting--
		p.evidenceQueries = nil
		p.evidenceQueryMu.Unlock()
	}
}
