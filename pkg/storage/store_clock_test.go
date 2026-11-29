package storage

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeStoreClock answers with the store's time and moves the local clock by
// trip while it answers, as a round trip would.
type fakeStoreClock struct {
	local  *time.Time
	ahead  time.Duration
	trip   time.Duration
	answer error
}

func (clock fakeStoreClock) StoreNow(context.Context) (time.Time, error) {
	at := clock.local.Add(clock.trip / 2).Add(clock.ahead)
	*clock.local = clock.local.Add(clock.trip)
	return at, clock.answer
}

// The skew is measured against the middle of a short round trip; a slow
// answer or a failed one keeps the previous measure.
func TestStoreClockSkewMeasuresShortRoundTripsOnly(t *testing.T) {
	local := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	read := func() time.Time { return local }
	var skew StoreClockSkew
	storeNow, err := skew.Sample(t.Context(), fakeStoreClock{local: &local, ahead: 3 * time.Second, trip: 400 * time.Millisecond}, read)
	if err != nil || skew.Skew() != 3*time.Second || !storeNow.Equal(time.Date(2026, 11, 28, 12, 0, 3, 200_000_000, time.UTC)) {
		t.Fatalf("short round trip: skew %s, store time %s, %v", skew.Skew(), storeNow, err)
	}
	if _, err := skew.Sample(t.Context(), fakeStoreClock{local: &local, ahead: -time.Minute, trip: StoreClockSampleLimit + time.Millisecond}, read); err != nil || skew.Skew() != 3*time.Second {
		t.Fatalf("a slow answer changed the skew to %s (%v)", skew.Skew(), err)
	}
	failure := errors.New("database unavailable")
	if _, err := skew.Sample(t.Context(), fakeStoreClock{local: &local, ahead: -time.Minute, answer: failure}, read); !errors.Is(err, failure) || skew.Skew() != 3*time.Second {
		t.Fatalf("a failed answer: skew %s, %v", skew.Skew(), err)
	}
}
