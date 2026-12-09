// Package optin keeps each account's Region opt-in status, as EC2
// DescribeRegions lists it, in one place. The settings health check and the
// collectors both need it: the health check to name the Regions that are
// not enabled and to pick the Regions an account with "regions: auto"
// reads, the collectors to tell a Region that is off from a refused call.
// Both ask one Resolver, so a status one of them read serves the other and
// the account is not asked twice.
package optin

import (
	"context"
	"strings"
	"sync"
	"time"
)

// NotOptedIn is the opt-in status of a Region the account has not enabled.
const NotOptedIn = "not-opted-in"

// Region is one Region's opt-in status as DescribeRegions lists it, in
// lower case ("opt-in-not-required", "opted-in", "not-opted-in").
type Region struct {
	Name   string
	Status string
}

// Enabled reports whether the account may use the Region.
func (region Region) Enabled() bool { return region.Status != NotOptedIn }

// Status is one successful read of an account's Regions and when it was
// made.
type Status struct {
	Regions []Region
	ReadAt  time.Time
}

// Off reports whether the status lists region as not opted in.
func (status Status) Off(region string) bool {
	for _, entry := range status.Regions {
		if entry.Name == region {
			return !entry.Enabled()
		}
	}
	return false
}

// ReadFunc reads an account's Regions from AWS.
type ReadFunc func(ctx context.Context) ([]Region, error)

// Resolver holds the last successful read per account. The zero value is
// not usable; build one with NewResolver.
type Resolver struct {
	mu       sync.Mutex
	accounts map[string]*account
}

type account struct {
	// turn is held by the one read in flight for the account: a caller
	// that finds it taken waits, then uses that read when it is recent
	// enough.
	turn   chan struct{}
	mu     sync.Mutex
	status Status
	known  bool
}

// NewResolver returns an empty resolver.
func NewResolver() *Resolver { return &Resolver{accounts: map[string]*account{}} }

func (resolver *Resolver) of(accountID string) *account {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	entry, ok := resolver.accounts[accountID]
	if !ok {
		entry = &account{turn: make(chan struct{}, 1)}
		resolver.accounts[accountID] = entry
	}
	return entry
}

// Last returns the account's last successful read; ok is false when none
// was made.
func (resolver *Resolver) Last(accountID string) (Status, bool) {
	entry := resolver.of(accountID)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return clone(entry.status), entry.known
}

// Read returns the account's status: the last read when it was made less
// than maxAge before now, otherwise a new read through read. Reads for one
// account run one at a time, so callers that ask together share one call.
// A read that fails returns its error and leaves the last status in place.
// readNow reports whether this call read AWS.
func (resolver *Resolver) Read(ctx context.Context, accountID string, now time.Time, maxAge time.Duration, read ReadFunc) (status Status, readNow bool, err error) {
	entry := resolver.of(accountID)
	select {
	case entry.turn <- struct{}{}:
	case <-ctx.Done():
		return Status{}, false, ctx.Err()
	}
	defer func() { <-entry.turn }()
	entry.mu.Lock()
	last, known := clone(entry.status), entry.known
	entry.mu.Unlock()
	if known && maxAge > 0 && now.Sub(last.ReadAt) < maxAge {
		return last, false, nil
	}
	regions, err := read(ctx)
	if err != nil {
		return Status{}, true, err
	}
	status = Status{Regions: normalize(regions), ReadAt: now}
	entry.mu.Lock()
	entry.status, entry.known = status, true
	entry.mu.Unlock()
	return clone(status), true, nil
}

func normalize(regions []Region) []Region {
	out := make([]Region, 0, len(regions))
	for _, region := range regions {
		if region.Name == "" {
			continue
		}
		out = append(out, Region{Name: region.Name, Status: strings.ToLower(region.Status)})
	}
	return out
}

func clone(status Status) Status {
	status.Regions = append([]Region(nil), status.Regions...)
	return status
}
