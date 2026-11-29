package storage

import (
	"context"
	"sync/atomic"
	"time"
)

// StoreClockSampleLimit is the longest round trip to the store whose answer
// still measures how far the store's clock is from this process's. A slower
// answer keeps the last measure: most of its time was spent waiting, not
// telling the time.
const StoreClockSampleLimit = time.Second

// StoreClockSkew is the last measure of how far a store's clock is ahead of
// this process's clock. Leases written and judged in store time agree across
// replicas whose own clocks disagree. The zero value measures no skew.
type StoreClockSkew struct {
	nanos atomic.Int64
}

// Skew returns the last measure.
func (skew *StoreClockSkew) Skew() time.Duration {
	return time.Duration(skew.nanos.Load())
}

// Sample asks clock for the store's time and returns it. When the round trip,
// timed on local, is within StoreClockSampleLimit, the skew is measured
// against the middle of it, where the store read its clock; a slower answer
// keeps the previous measure. An error leaves the measure unchanged.
func (skew *StoreClockSkew) Sample(ctx context.Context, clock StoreClock, local func() time.Time) (time.Time, error) {
	if local == nil {
		local = time.Now
	}
	before := local()
	storeNow, err := clock.StoreNow(ctx)
	after := local()
	if err != nil {
		return time.Time{}, err
	}
	if trip := after.Sub(before); trip >= 0 && trip <= StoreClockSampleLimit {
		skew.nanos.Store(int64(storeNow.Sub(before.Add(trip / 2))))
	}
	return storeNow, nil
}
