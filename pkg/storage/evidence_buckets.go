package storage

import "time"

// evidenceBucketTally counts rows into equal intervals of a query window,
// oldest first, and remembers the oldest row counted, so a capped count can
// say which intervals it counted in full.
type evidenceBucketTally struct {
	since  time.Time
	width  time.Duration
	counts []int
	oldest time.Time
}

// newEvidenceBucketTally returns a tally for the intervals q asks for, or nil
// when it asks for none.
func newEvidenceBucketTally(q EvidenceQuery) *evidenceBucketTally {
	if q.Buckets <= 0 || q.Buckets > 288 || !q.Until.After(q.Since) {
		return nil
	}
	width, since := q.Until.Sub(q.Since)/time.Duration(q.Buckets), q.Since
	if q.BucketWidth > 0 {
		width, since = q.BucketWidth, q.Until.Add(-time.Duration(q.Buckets)*q.BucketWidth)
	}
	if width <= 0 {
		return nil
	}
	return &evidenceBucketTally{since: since, width: width, counts: make([]int, q.Buckets)}
}

// index is the interval at lies in, -1 before the first; the window's end
// belongs to the last.
func (tally *evidenceBucketTally) index(at time.Time) int {
	if at.Before(tally.since) {
		return -1
	}
	return min(int(at.Sub(tally.since)/tally.width), len(tally.counts)-1)
}

// addAt counts n rows into interval index, the oldest of which is at.
func (tally *evidenceBucketTally) addAt(index int, at time.Time, n int) {
	if tally == nil || n <= 0 {
		return
	}
	if index >= 0 {
		tally.counts[min(index, len(tally.counts)-1)] += n
	}
	if tally.oldest.IsZero() || at.Before(tally.oldest) {
		tally.oldest = at
	}
}

// add counts n rows at the interval of at, the oldest of which is at.
func (tally *evidenceBucketTally) add(at time.Time, n int) {
	if tally == nil || n <= 0 {
		return
	}
	if index := tally.index(at); index >= 0 {
		tally.counts[index] += n
	}
	if tally.oldest.IsZero() || at.Before(tally.oldest) {
		tally.oldest = at
	}
}

// finish returns the counts and how many of the newest intervals were
// counted in full. A count that reached its cap counted, newest first, every
// row after its oldest counted row: the intervals that start after that row
// are complete, the one holding it and every older one are not.
func (tally *evidenceBucketTally) finish(capped bool) ([]int, int) {
	if tally == nil {
		return nil, 0
	}
	if !capped || tally.oldest.IsZero() {
		return tally.counts, len(tally.counts)
	}
	counted := 0
	for i := len(tally.counts) - 1; i >= 0; i-- {
		start := tally.since.Add(time.Duration(i) * tally.width)
		if !start.After(tally.oldest) {
			break
		}
		counted++
	}
	return tally.counts, counted
}
