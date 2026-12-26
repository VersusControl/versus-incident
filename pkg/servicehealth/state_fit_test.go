package servicehealth

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// The state shares its slices with the observations that wait for a retry when
// the write fails, so making it fit must not change them.
func TestFittingTheStateLeavesTheObservationsAlone(t *testing.T) {
	start := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	var state persistedState
	for service := range 1000 {
		bucket := bucketRecord{Service: fmt.Sprintf("service-%04d", service), SourceID: "loki", Start: start, MatchedLogs: 200}
		for pattern := range 200 {
			bucket.PatternIDs = append(bucket.PatternIDs, patternIdentity(fmt.Sprint(pattern)))
		}
		bucket.SpikingPatternIDs = slices.Clone(bucket.PatternIDs[199:])
		state.Buckets = append(state.Buckets, bucket)
	}
	waiting := slices.Clone(state.Buckets)
	if err := fitState(&state, start); err != nil {
		t.Fatal(err)
	}
	if size, err := jsonSize(state); err != nil || size > MaxStateBytes || size < MaxStateBytes*9/10 {
		t.Errorf("size = %d, %v; want it just within %d", size, err, MaxStateBytes)
	}
	if len(state.Buckets) != 1000 || !slices.Equal(state.Buckets[0].PatternIDs, waiting[0].SpikingPatternIDs) {
		t.Errorf("%d services, the first has %d patterns; want all of them, and only the spike of the first", len(state.Buckets), len(state.Buckets[0].PatternIDs))
	}
	if last := state.Buckets[999]; !state.Buckets[0].PatternsTruncated || last.PatternsTruncated || len(last.PatternIDs) != 200 {
		t.Error("the buckets that lost patterns are not marked, or the last one lost some")
	}
	for _, bucket := range waiting {
		if len(bucket.PatternIDs) != 200 || bucket.PatternIDs[0] != patternIdentity("0") {
			t.Fatalf("the waiting observations of %s changed", bucket.Service)
		}
	}
}

// With the whole window dropped there is no row left to carry the mark.
func TestSnapshotWithoutAnyRowSaysThatLogsWereDropped(t *testing.T) {
	manager := NewManager(storage.NewMemory())
	collector := NewCollector(CollectorOptions{Manager: manager, Store: manager.store})
	for _, dropped := range []bool{false, true} {
		snapshot := collector.build(t.Context(), "org-a", DefaultSettings(), time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC), nil, nil, dropped)
		if snapshot.Coverage.Partial != dropped {
			t.Errorf("dropped %t: partial = %t", dropped, snapshot.Coverage.Partial)
		}
	}
}

// A late log of an old minute can be dropped after a newer minute was. The
// newer one still misses logs.
func TestLatestDroppedMinuteNeverGoesBack(t *testing.T) {
	start := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	newer := start.Add(10 * time.Minute)
	state := persistedState{LatestDropped: newer}
	for service := range 60000 {
		state.Buckets = append(state.Buckets, bucketRecord{Service: fmt.Sprintf("service-%05d", service), SourceID: "loki", Start: start, MatchedLogs: 1})
	}
	if err := fitState(&state, newer); err != nil {
		t.Fatal(err)
	}
	if len(state.Buckets) == 60000 || !state.LatestDropped.Equal(newer) {
		t.Errorf("%d buckets kept, latest dropped %v; want some dropped and %v", len(state.Buckets), state.LatestDropped, newer)
	}
}

// Pruning goes over the whole buffer, so it runs when the minute changes, not
// for every service that is new in it.
func TestBufferIsPrunedOnceAMinute(t *testing.T) {
	manager := NewManager(nil)
	now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	record := func(service string, at time.Time) {
		t.Helper()
		if err := manager.RecordLogHealth(t.Context(), core.LogHealthObservation{OrgID: "org-a", SourceID: "loki", Service: service, PatternID: "p", ObservedAt: at, Frequency: 1}); err != nil {
			t.Fatal(err)
		}
	}
	record("first", now)
	record("expired", now.Add(-2*MaxLogRetention)) // shows whether a pruning ran
	record("second", now.Add(30*time.Second))
	if got := len(manager.pending["org-a"].buckets); got != 3 {
		t.Errorf("%d buckets after a second service in the same minute, want 3: it pruned again", got)
	}
	record("first", now.Add(time.Minute))
	if got := len(manager.pending["org-a"].buckets); got != 3 {
		t.Errorf("%d buckets in the next minute, want 3: the expired one is gone", got)
	}
}

// Old buckets leave the buffer while no collection takes them out.
func TestBufferForgetsOldMinutesWithoutACollection(t *testing.T) {
	manager := NewManager(nil)
	start := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	for minute := range 300 {
		if err := manager.RecordLogHealth(t.Context(), core.LogHealthObservation{OrgID: "org-a", SourceID: "loki", Service: "api", PatternID: "p", ObservedAt: start.Add(time.Duration(minute) * time.Minute), Frequency: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if got, most := len(manager.pending["org-a"].buckets), int(MaxLogRetention/BucketDuration)+1; got != most {
		t.Errorf("%d minutes wait, want %d", got, most)
	}
}
