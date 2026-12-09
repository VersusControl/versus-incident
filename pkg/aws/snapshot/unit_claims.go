package snapshot

import (
	"context"
	"encoding/json"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// UnitClaim asks to read one unit now: on its interval (Every), whatever
// its interval (Force), or for a change noticed Changed ago that no
// committed whole read since has read. KeepHealth marks a unit whose
// outcome says nothing of whether the replica reaches the account.
type UnitClaim struct {
	Unit       model.Unit
	Every      time.Duration
	Force      bool
	Changed    time.Duration
	KeepHealth bool
}

// UnitClaimResult is the answer for one unit: Granted to read it now; Held
// while another replica's claim runs; otherwise it is not due, and ReadAge
// is how long ago its last committed whole read started, on the store's
// clock. Retry is set while an attempt failed since: RetryIn is how long
// until the backoff of the failure streak ends, negative once it has.
// Failure is the unit's run of failed attempts, by any replica. Probe is
// set when the asker is sick and the grant is its recovery probe.
type UnitClaimResult struct {
	Unit    model.Unit
	Granted bool
	Held    bool
	Read    bool
	ReadAge time.Duration
	Retry   bool
	RetryIn time.Duration
	Failure storage.AWSUnitFailure
	Probe   bool
}

// UnitRelease ends one claim with what the read did: Read when a whole
// read committed, Committed when a read of named resources did (the unit's
// failures stay as they are), RetryAfter when the attempt failed (one more
// failure in the unit's streak, by holder, whose backoff ends that long
// after; a failed recovery probe (Probe) counts only against holder),
// ChangedAgo for a change noticed that long ago that the read did not
// commit, and State, when set, what the unit's reads measured. The outcome
// counts toward holder's health on the account unless KeepHealth is set.
type UnitRelease struct {
	Unit       model.Unit
	Read       bool
	Committed  bool
	RetryAfter time.Duration
	Probe      bool
	KeepHealth bool
	ChangedAgo time.Duration
	State      json.RawMessage
}

// UnitRecord is one unit's shared record as every replica sees it: its
// last committed whole read, a pending retry, a change no committed whole
// read covers yet, and what its reads measured.
type UnitRecord struct {
	Unit       model.Unit
	Read       bool
	ReadAge    time.Duration
	Retry      bool
	RetryIn    time.Duration
	Failure    storage.AWSUnitFailure
	Changed    bool
	ChangedAge time.Duration
	State      json.RawMessage
	StateAge   time.Duration
}

// SharesUnits reports whether the store shares unit claims with other
// replicas (a database several processes use). A store that does not
// serves one process, whose scheduler decides alone.
func (store *Store) SharesUnits() bool {
	_, ok := store.unitClaims()
	return ok
}

func (store *Store) unitClaims() (storage.AWSUnitClaimStore, bool) {
	if store == nil || store.provider == nil {
		return nil, false
	}
	return storage.AWSUnitClaims(store.provider)
}

// claimTime is the store time a claim is judged at: zero for the
// database's clock, or the clock a test gave the store.
func (store *Store) claimTime() time.Time {
	if store.storeClock != nil {
		return store.storeClock()
	}
	if store.clockSet {
		return store.now()
	}
	return time.Time{}
}

// AccountEpoch is the account's purge epoch, to guard the claims of a pass
// that starts now: a purge after it refuses them.
func (store *Store) AccountEpoch(ctx context.Context, account string) (uint64, error) {
	if !store.ready() {
		return 0, ErrNoStorage
	}
	return store.inventory.AWSAccountEpoch(ctx, store.scope, account)
}

// ClaimUnits takes holder's claims on the account's units that are due,
// each for lease. yield is how long after another replica's one failed
// attempt of a unit holder may retry it, and live how recently a replica
// must have been seen to count as running (zero for the store's default).
// guard, when set, is the account's epoch when the asking pass started:
// after a purge of the account or one of its Regions the claims are
// refused with storage.ErrAWSInventoryFenced. Without shared claims every
// unit is granted.
func (store *Store) ClaimUnits(ctx context.Context, account, holder string, lease, yield, live time.Duration, guard *uint64, claims []UnitClaim) ([]UnitClaimResult, error) {
	shared, ok := store.unitClaims()
	if !ok {
		out := make([]UnitClaimResult, 0, len(claims))
		for _, claim := range claims {
			out = append(out, UnitClaimResult{Unit: claim.Unit, Granted: true})
		}
		return out, nil
	}
	request := storage.AWSUnitClaim{Account: account, Holder: holder, Lease: lease, At: store.claimTime(), Guard: guard, Yield: yield, Live: live}
	for _, claim := range claims {
		request.Units = append(request.Units, storage.AWSUnitClaimRequest{Region: claim.Unit.Region, Service: claim.Unit.Service, Every: claim.Every,
			Force: claim.Force, Changed: claim.Changed, KeepHealth: claim.KeepHealth})
	}
	results, err := shared.ClaimAWSUnits(ctx, store.writeScope(), request)
	if err != nil {
		return nil, err
	}
	out := make([]UnitClaimResult, 0, len(results))
	for _, result := range results {
		out = append(out, UnitClaimResult{Unit: model.Unit{Account: account, Region: result.Region, Service: result.Service}, Granted: result.Granted,
			Held: result.Held, Read: result.Read, ReadAge: result.ReadAge, Retry: result.Retry, RetryIn: result.RetryIn, Failure: result.Failure, Probe: result.Probe})
	}
	return out, nil
}

// RenewUnitClaims extends holder's live claims on units to lease from now
// and reports how many it extended. Without shared claims every unit
// counts as renewed.
func (store *Store) RenewUnitClaims(ctx context.Context, account, holder string, lease time.Duration, units []model.Unit) (int, error) {
	shared, ok := store.unitClaims()
	if !ok {
		return len(units), nil
	}
	request := storage.AWSUnitClaimRenew{Account: account, Holder: holder, Lease: lease, At: store.claimTime()}
	for _, unit := range units {
		request.Units = append(request.Units, storage.AWSUnitKey{Region: unit.Region, Service: unit.Service})
	}
	renewed, err := shared.RenewAWSUnitClaims(ctx, store.writeScope(), request)
	return int(renewed), err
}

// ReleaseUnits ends holder's claims on the account's units.
func (store *Store) ReleaseUnits(ctx context.Context, account, holder string, released []UnitRelease) error {
	shared, ok := store.unitClaims()
	if !ok || len(released) == 0 {
		return nil
	}
	request := storage.AWSUnitClaimRelease{Account: account, Holder: holder, At: store.claimTime()}
	for _, unit := range released {
		request.Units = append(request.Units, storage.AWSUnitReleased{Region: unit.Unit.Region, Service: unit.Unit.Service, Read: unit.Read,
			Committed: unit.Committed, RetryAfter: unit.RetryAfter, Probe: unit.Probe, KeepHealth: unit.KeepHealth, ChangedAgo: unit.ChangedAgo, State: unit.State})
	}
	return shared.ReleaseAWSUnitClaims(ctx, store.writeScope(), request)
}

// MarkUnitsChanged shares changes this replica noticed on units it cannot
// read now, each noticed the given time before now, so another replica
// reads them. Without shared claims it does nothing.
func (store *Store) MarkUnitsChanged(ctx context.Context, account string, changed map[model.Unit]time.Duration) error {
	shared, ok := store.unitClaims()
	if !ok || len(changed) == 0 {
		return nil
	}
	mark := storage.AWSUnitChangeMark{Account: account, At: store.claimTime()}
	for unit, ago := range changed {
		mark.Units = append(mark.Units, storage.AWSUnitChanged{Region: unit.Region, Service: unit.Service, ChangedAgo: ago})
	}
	return shared.MarkAWSUnitsChanged(ctx, store.writeScope(), mark)
}

// SeeHolder records that holder is running now, so the replicas' health
// counts it as running, and with pass that its pass of the account starts
// now. Without shared claims it does nothing.
func (store *Store) SeeHolder(ctx context.Context, account, holder string, pass bool) error {
	shared, ok := store.unitClaims()
	if !ok {
		return nil
	}
	return shared.SeeAWSClaimHolder(ctx, store.writeScope(), storage.AWSClaimHolderSeen{Account: account, Holder: holder, At: store.claimTime(), Pass: pass})
}

// UnitRecords reads the account's shared unit records; nil without shared
// claims.
func (store *Store) UnitRecords(ctx context.Context, account string) ([]UnitRecord, error) {
	shared, ok := store.unitClaims()
	if !ok {
		return nil, nil
	}
	records, err := shared.AWSUnitClaimStates(ctx, store.writeScope(), storage.AWSUnitClaimQuery{Account: account, At: store.claimTime()})
	if err != nil {
		return nil, err
	}
	out := make([]UnitRecord, 0, len(records))
	for _, record := range records {
		out = append(out, UnitRecord{Unit: model.Unit{Account: account, Region: record.Region, Service: record.Service}, Read: record.Read,
			ReadAge: record.ReadAge, Retry: record.Retry, RetryIn: record.RetryIn, Failure: record.Failure, Changed: record.Changed, ChangedAge: record.ChangedAge,
			State: record.State, StateAge: record.StateAge})
	}
	return out, nil
}
