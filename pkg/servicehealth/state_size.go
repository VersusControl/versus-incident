package servicehealth

import (
	"cmp"
	"encoding/json"
	"slices"
	"time"
)

// reasonOlderLogsDropped marks a result that misses logs of its window.
const reasonOlderLogsDropped = "older_logs_dropped"

// compareUse orders buckets by how much they are missed when dropped: older
// minutes come first, within a minute those without trouble, then those with
// fewer logs.
func compareUse(a, b bucketRecord) int {
	return cmp.Or(
		a.Start.Compare(b.Start),
		cmp.Compare(trouble(a), trouble(b)),
		cmp.Compare(a.MatchedLogs, b.MatchedLogs),
		cmp.Compare(a.Service, b.Service),
		cmp.Compare(a.SourceID, b.SourceID),
	)
}

func trouble(bucket bucketRecord) int {
	if len(bucket.SpikingPatternIDs) > 0 || len(bucket.UnknownPatternIDs) > 0 || bucket.SeverityCounts["critical"] > 0 || bucket.SeverityCounts["error"] > 0 {
		return 1
	}
	return 0
}

// fitState drops detail until the state fits in MaxStateBytes, the least
// missed first: minutes before the window shown, then which ordinary patterns
// the oldest minutes had, then the oldest minutes themselves. What it takes
// from the window is marked, so the result is shown as partial. The buckets
// are in compareUse order. It replaces slices, never changes them: the
// observations waiting for a retry share them.
func fitState(state *persistedState, windowStart time.Time) error {
	buckets, latestDropped := state.Buckets, state.LatestDropped
	size, err := jsonSize(persistedState{Buckets: []bucketRecord{}, Sources: state.Sources, LatestDropped: windowStart.Truncate(BucketDuration)})
	if err != nil {
		return err
	}
	sizes := make([]int, len(buckets))
	for index := range buckets {
		if sizes[index], err = jsonSize(buckets[index]); err != nil {
			return err
		}
		sizes[index]++ // the comma
		size += sizes[index]
	}
	first := 0
	drop := func() {
		size -= sizes[first]
		latestDropped = buckets[first].Start
		first++
	}
	for size > MaxStateBytes && first < len(buckets) && buckets[first].Start.Before(windowStart) {
		drop()
	}
	for index := first; size > MaxStateBytes && index < len(buckets); index++ {
		if !dropOrdinaryPatterns(&buckets[index]) {
			continue
		}
		smaller, err := jsonSize(buckets[index])
		if err != nil {
			return err
		}
		size -= sizes[index] - smaller - 1
		sizes[index] = smaller + 1
	}
	for size > MaxStateBytes && first < len(buckets) {
		drop()
	}
	state.Buckets = buckets[first:]
	if latestDropped.After(state.LatestDropped) {
		state.LatestDropped = latestDropped
	}
	return nil
}

// dropOrdinaryPatterns forgets which patterns a bucket had, except the new,
// unknown and spiking ones. It reports whether there was something to forget.
func dropOrdinaryPatterns(bucket *bucketRecord) bool {
	kept := []string{}
	for _, id := range bucket.PatternIDs {
		if slices.Contains(bucket.NewPatternIDs, id) || slices.Contains(bucket.UnknownPatternIDs, id) || slices.Contains(bucket.SpikingPatternIDs, id) {
			kept = append(kept, id)
		}
	}
	if len(kept) == len(bucket.PatternIDs) {
		return false
	}
	bucket.PatternIDs, bucket.PatternsTruncated = kept, true
	return true
}

func jsonSize(value any) (int, error) {
	data, err := json.Marshal(value)
	return len(data), err
}
