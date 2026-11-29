package storage

import "time"

// catchUpReadStartedKey marks, in a save's context, whether its catch-up read
// has started.
type catchUpReadStartedKey struct{}

// catchUpReadUnfinished is the catch-up count of a final that ran out of time
// during its catch-up read.
const catchUpReadUnfinished = -2

const (
	// startCatchUpBatch is the catch-up batch a scope's saves start with in
	// a new process: a quarter of the most, so the first save after a start,
	// which reads a cold disk, stays well inside its time limit.
	startCatchUpBatch = 500
	// minCatchUpBatch is the smallest catch-up batch. At one save a minute it
	// still drains 6,000 waiting issues an hour, oldest first.
	minCatchUpBatch = 100
	// ceilingLiftSaves is how many saves in a row, each inside a quarter of
	// the time limit, lift a ceiling a timeout set on a scope whose backlog
	// has not drained.
	ceilingLiftSaves = 8
	// timedOutSizeMemory is how long a scope remembers the smallest catch-up
	// batch that timed out when no save of it times out again. A scope
	// whose backlog never drains forgets it after this long and may grow
	// back to that size.
	timedOutSizeMemory = time.Hour
)

// catchUpLimit is the most catch-up resolutions the batch's save may apply:
// the batch's own limit when a store set one, MaxCatchUpResolutionsPerSave
// otherwise.
func (batch EvidenceBatch) catchUpLimit() int {
	if batch.catchUpBatch > 0 {
		return min(batch.catchUpBatch, MaxCatchUpResolutionsPerSave)
	}
	return MaxCatchUpResolutionsPerSave
}

// catchUpDrainedBy reports whether a committed save that read read catch-up
// candidates found the scope's backlog empty: the read stops one past the
// most the save may apply, so fewer than that means nothing else waits. A
// save without a capture interval may read more; it is never taken for a
// drain it cannot show.
func (batch EvidenceBatch) catchUpDrainedBy(read int) bool {
	budget := batch.ChangeLimit
	if budget <= 0 {
		budget = DefaultEvidenceChangeLimit
	}
	return read < min(batch.catchUpLimit(), budget)+1
}

// catchUpState is one scope's catch-up batch in this process: the batch, the
// fast saves in a row since it last changed, whether a save of the scope has
// timed out, the ceiling the batch may not grow past until the scope's
// backlog drains (zero when there is none), the saves in a row inside a
// quarter of the time limit since the ceiling was set or last lifted, the
// smallest batch that timed out since the backlog last drained (zero when
// none, or when it is forgotten), and when a save of the scope last timed
// out.
type catchUpState struct {
	batch     int
	fast      int
	timedOut  bool
	ceiling   int
	quick     int
	failedAt  int
	lastTimed time.Time
}

// catchUpBatchFor is the catch-up batch the next save of a scope applies.
// Each scope keeps its own, in this process only: a slow scope never shrinks
// another's, and a process that starts, or takes a scope over from another
// replica, starts it again at startCatchUpBatch.
func (p *postgresProvider) catchUpBatchFor(key string) int {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return p.catchUpStateLocked(key).batch
}

func (p *postgresProvider) catchUpStateLocked(key string) catchUpState {
	if state, ok := p.catchUpBatches[key]; ok {
		return state
	}
	if p.catchUpStart > 0 {
		return catchUpState{batch: p.catchUpStart}
	}
	return catchUpState{batch: startCatchUpBatch}
}

// noteCatchUpRead records what a committed save that started at started
// learned from its catch-up read of read candidates. A save whose catch-up
// read ran and found none drained the scope's backlog, which lifts the
// ceiling a timeout set, but its time says nothing about the cost of catching
// up, so the batch stays. A save that read none (read is -1) says nothing.
func (p *postgresProvider) noteCatchUpRead(key string, batch EvidenceBatch, read int, started time.Time) {
	switch {
	case read > 0:
		now := p.evidenceSaveNow()
		p.noteCatchUpSaved(key, now, now.Sub(started), batch.catchUpDrainedBy(read))
	case read == 0:
		p.noteCatchUpDrained(key)
	}
}

// noteCatchUpDrained lifts the scope's ceiling, and forgets the sizes that
// timed out, after a save found nothing left to catch up.
func (p *postgresProvider) noteCatchUpDrained(key string) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	state, ok := p.catchUpBatches[key]
	if !ok || state.ceiling == 0 && state.failedAt == 0 {
		return
	}
	state.ceiling, state.quick, state.failedAt = 0, 0, 0
	p.setCatchUpStateLocked(key, state)
}

// noteCatchUpSaved records a committed save that read catch-up candidates,
// committed at now and took elapsed, and whether it drained the scope's
// backlog.
//
// A save inside half its time limit is fast. Until a save of the scope has
// timed out, one fast save doubles the batch, up to the most: doubled, a batch
// that took under half the limit takes under the whole of it. Once one has
// timed out, that estimate proved wrong for this scope, so the batch doubles
// only after two fast saves in a row, or after one inside a quarter of the
// limit; a scope therefore does not swing between a fast batch and a doubled
// one that times out. A slower save keeps the batch.
//
// The batch never grows past the ceiling a timeout set until the backlog
// drains: on a cold or throttled disk the same batch takes anywhere from a
// few seconds to the whole limit, so fast saves at half the size do not show
// that the size that timed out now fits. The save that drains the backlog
// lifts the ceiling. A scope whose backlog never drains, because new issues
// keep joining it, would otherwise stay under the ceiling for the life of the
// process: after ceilingLiftSaves saves in a row each inside a quarter of the
// limit, the ceiling doubles, up to the most. A single fast save never lifts
// it.
//
// Quick saves at one size say little about a size twice as large, so a lift
// never takes the ceiling to, or past, the smallest batch that timed out
// since the backlog last drained: a doubled ceiling that would reach it
// stays where it is, and the count of quick saves goes on. The scope forgets
// that size when its backlog drains, or after timedOutSizeMemory with no
// timeout, so a scope that never drains can still grow again.
func (p *postgresProvider) noteCatchUpSaved(key string, now time.Time, elapsed time.Duration, drained bool) {
	limit := p.evidenceSaveLimit()
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	state := p.catchUpStateLocked(key)
	if state.failedAt > 0 && now.Sub(state.lastTimed) >= timedOutSizeMemory {
		state.failedAt = 0
	}
	switch {
	case drained:
		state.ceiling, state.quick, state.failedAt = 0, 0, 0
	case state.ceiling > 0 && elapsed <= limit/4:
		state.quick++
		lifted := min(MaxCatchUpResolutionsPerSave, 2*state.ceiling)
		if state.quick >= ceilingLiftSaves && (state.failedAt == 0 || lifted < state.failedAt) {
			state.ceiling, state.quick = lifted, 0
		}
	default:
		state.quick = 0
	}
	most := MaxCatchUpResolutionsPerSave
	if state.ceiling > 0 {
		most = min(most, state.ceiling)
	}
	switch {
	case elapsed > limit/2:
		state.fast = 0
	case !state.timedOut || elapsed <= limit/4 || state.fast >= 1:
		state.batch, state.fast = max(state.batch, min(most, 2*state.batch)), 0
	default:
		state.fast++
	}
	p.setCatchUpStateLocked(key, state)
}

// shrinkCatchUpBatch halves the scope's batch after a save that started at
// started timed out while catching up with a batch of size, down to
// minCatchUpBatch, and returns the new batch. The halved batch is also the
// most the scope's batch may grow to until its backlog drains, and the scope
// remembers size if it is the smallest that timed out.
func (p *postgresProvider) shrinkCatchUpBatch(key string, size int, started time.Time) int {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	state := p.catchUpStateLocked(key)
	if state.failedAt == 0 || size < state.failedAt {
		state.failedAt = size
	}
	state.lastTimed = started
	state.batch, state.fast, state.timedOut = max(minCatchUpBatch, state.batch/2), 0, true
	state.ceiling, state.quick = state.batch, 0
	p.setCatchUpStateLocked(key, state)
	return state.batch
}

func (p *postgresProvider) setCatchUpStateLocked(key string, state catchUpState) {
	if p.catchUpBatches == nil {
		p.catchUpBatches = map[string]catchUpState{}
	}
	p.catchUpBatches[key] = state
}

// evidenceSaveLimit is the time limit of one save transaction.
func (p *postgresProvider) evidenceSaveLimit() time.Duration {
	if p.evidenceSaveTimeout <= 0 {
		return defaultEvidenceSaveTimeout
	}
	return p.evidenceSaveTimeout
}

// evidenceSaveNow is the clock that times saves.
func (p *postgresProvider) evidenceSaveNow() time.Time {
	if p.evidenceSaveClock != nil {
		return p.evidenceSaveClock()
	}
	return time.Now()
}
