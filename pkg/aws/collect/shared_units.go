package collect

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// When several replicas share one database they share one budget per
// account: each unit is read by one of them, under a claim in the shared
// store, when the store says it is due. What each read measured is stored
// with it, so every replica plans the account's day from the same figures.
// A store that serves one process (memory, the local file tables) has no
// claims, and the scheduler decides alone, as before.

// claimLease is how long a claim on a unit lasts unless renewed: a replica
// that stops mid-read leaves the unit to another replica this long after.
// claimRenewEvery is how often a replica renews the claims of the reads it
// is running. sharedRetryCap is the longest any replica waits to retry a
// unit after a failed attempt, whatever the failing replica's own backoff.
const (
	claimLease      = 2 * time.Minute
	claimRenewEvery = claimLease / 3
	sharedRetryCap  = 15 * time.Minute
)

// holderLiveTicks is how many ticks after its last heartbeat a replica
// still counts as running for the others: a replica that stopped no longer
// keeps a sick one off the account's units.
const holderLiveTicks = 3

// sharedReadSlack is how much later than this replica's own record of a
// unit's read the shared record must be to be another replica's newer read:
// the shared one is taken on the store's clock a moment after this
// replica's.
const sharedReadSlack = time.Second

// newHolder names one scheduler's claims.
func newHolder() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "scheduler-" + time.Now().UTC().Format("20060102T150405.000000000")
	}
	return "scheduler-" + hex.EncodeToString(raw[:])
}

// sharesUnits reports whether the scheduler's store shares unit claims.
func (scheduler *Scheduler) sharesUnits() bool {
	return scheduler.collector != nil && scheduler.collector.Store().SharesUnits()
}

// sharedTime is a time stored for other replicas as how long before the
// record was stored it was, so a reader on another clock places it on its
// own. Nil is the zero time.
type sharedTime *int64

func shareTime(at, stored time.Time) sharedTime {
	if at.IsZero() {
		return nil
	}
	ago := int64(stored.Sub(at) / time.Millisecond)
	return &ago
}

func placeTime(ago sharedTime, stored time.Time) time.Time {
	if ago == nil {
		return time.Time{}
	}
	return stored.Add(-time.Duration(*ago) * time.Millisecond)
}

// sharedSpan is a stretch of time, or one poll's calls at a time.
type sharedSpan struct {
	From    sharedTime `json:"from,omitempty"`
	To      sharedTime `json:"to,omitempty"`
	Calls   int        `json:"calls,omitempty"`
	EveryMS int64      `json:"every_ms,omitempty"`
	Cut     bool       `json:"cut,omitempty"`
	Paced   bool       `json:"paced,omitempty"`
	Events  int        `json:"events,omitempty"`
	Minutes float64    `json:"minutes,omitempty"`
	CutRate float64    `json:"cut_rate,omitempty"`
}

// sharedState is what one unit's reads measured, stored for every replica.
type sharedState struct {
	Calls           float64      `json:"calls,omitempty"`
	RecentCalls     float64      `json:"recent_calls,omitempty"`
	Measured        bool         `json:"measured,omitempty"`
	PartialCalls    float64      `json:"partial_calls,omitempty"`
	PartialMeasured bool         `json:"partial_measured,omitempty"`
	Workload        bool         `json:"workload,omitempty"`
	Committed       bool         `json:"committed,omitempty"`
	Off             bool         `json:"off,omitempty"`
	WholeReadAt     sharedTime   `json:"whole_read_at,omitempty"`
	HotSince        sharedTime   `json:"hot_since,omitempty"`
	HotUntil        sharedTime   `json:"hot_until,omitempty"`
	Spells          []sharedSpan `json:"spells,omitempty"`
	Polls           []sharedSpan `json:"polls,omitempty"`
	ReadEveryMS     int64        `json:"read_every_ms,omitempty"`
	OneTimeAt       sharedTime   `json:"one_time_at,omitempty"`
}

// shareState encodes what the unit's reads measured, at now.
func shareState(state *unitState, now time.Time) json.RawMessage {
	if state == nil {
		return nil
	}
	shared := sharedState{Calls: state.calls, RecentCalls: state.recentCalls, Measured: state.measured, PartialCalls: state.partialCalls, PartialMeasured: state.partialMeasured,
		Workload: state.workload, Committed: state.committed, Off: state.off, WholeReadAt: shareTime(state.wholeReadAt, now),
		HotSince: shareTime(state.hotSince, now), HotUntil: shareTime(state.hotUntil, now), ReadEveryMS: state.readEvery.Milliseconds(),
		OneTimeAt: shareTime(state.oneTimeAt, now)}
	for _, spell := range state.spells {
		shared.Spells = append(shared.Spells, sharedSpan{From: shareTime(spell.from, now), To: shareTime(spell.to, now)})
	}
	for _, poll := range state.polls {
		shared.Polls = append(shared.Polls, sharedSpan{From: shareTime(poll.at, now), Calls: poll.calls, EveryMS: poll.every.Milliseconds(), Cut: poll.cut, Paced: poll.paced,
			Events: poll.events, Minutes: poll.minutes, CutRate: poll.cutRate})
	}
	raw, err := json.Marshal(shared)
	if err != nil {
		return nil
	}
	return raw
}

// adoptState takes what another replica's reads of the unit measured,
// stored at stored on this replica's clock. A health spell this replica
// started from a change that is still running longer is kept.
func adoptState(state *unitState, raw json.RawMessage, stored time.Time) bool {
	var shared sharedState
	if len(raw) == 0 || json.Unmarshal(raw, &shared) != nil {
		return false
	}
	state.calls, state.recentCalls, state.measured = shared.Calls, shared.RecentCalls, shared.Measured
	state.partialCalls, state.partialMeasured = shared.PartialCalls, shared.PartialMeasured
	state.workload, state.committed, state.off = shared.Workload, shared.Committed, shared.Off
	state.readEvery = time.Duration(shared.ReadEveryMS) * time.Millisecond
	if at := placeTime(shared.WholeReadAt, stored); at.After(state.wholeReadAt) {
		state.wholeReadAt = at
	}
	if at := placeTime(shared.OneTimeAt, stored); at.After(state.oneTimeAt) {
		state.oneTimeAt = at
	}
	if until := placeTime(shared.HotUntil, stored); !until.Before(state.hotUntil) {
		state.hotSince, state.hotUntil = placeTime(shared.HotSince, stored), until
		state.spells = state.spells[:0]
		for _, spell := range shared.Spells {
			state.spells = append(state.spells, changeInterval{from: placeTime(spell.From, stored), to: placeTime(spell.To, stored)})
		}
	}
	state.polls = state.polls[:0]
	for _, poll := range shared.Polls {
		state.polls = append(state.polls, changeRead{at: placeTime(poll.From, stored), calls: poll.Calls, every: time.Duration(poll.EveryMS) * time.Millisecond, cut: poll.Cut, paced: poll.Paced,
			events: poll.Events, minutes: poll.Minutes, cutRate: poll.CutRate})
	}
	return true
}

// refreshShared takes every replica's newest record of the account's units
// into this scheduler: when each unit last read whole, and what its reads
// measured. A unit another replica read since this one last did is not due
// here again before its interval, and the projected day prices it by that
// replica's figures. It also notes when the account's change feed was last
// polled, by any replica, so this replica reads what that poll stored.
// Only the units the account reads now are taken: a Region no longer read
// keeps its records but is not priced. It records whether the records
// were read: the first scan after a start waits for them.
func (scheduler *Scheduler) refreshShared(ctx context.Context, target Target) {
	account := target.AccountID
	read := scheduler.unitRecords
	if read == nil {
		read = func(ctx context.Context, account string) ([]snapshot.UnitRecord, error) {
			return scheduler.collector.Store().UnitRecords(ctx, account)
		}
	}
	records, err := read(ctx, account)
	if err != nil {
		logging.Debugf("aws collect: account=%s shared unit records unavailable: %v", account, err)
		return
	}
	planned := map[string]bool{}
	for _, unit := range Plan(account, target.Regions) {
		planned[unit.Key()] = true
	}
	now := scheduler.now()
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	scheduler.sharedRead[account] = true
	for _, record := range records {
		key := record.Unit.Key()
		if !planned[key] {
			continue
		}
		state := scheduler.units[key]
		if state == nil {
			state = &unitState{}
			scheduler.units[key] = state
		}
		if record.Read {
			readAt := now.Add(-record.ReadAge)
			if state.last.IsZero() || readAt.After(state.last.Add(sharedReadSlack)) {
				// Another replica's whole read committed since this one
				// read: its cadence counts from that read.
				state.last = readAt
			}
			if readAt.After(state.wholeReadAt) {
				// A change older than the last committed whole read is in
				// what it read.
				state.wholeReadAt = readAt
			}
			if record.Unit.Service == snapshot.ChangeService && readAt.After(scheduler.feedReadAt[account]) {
				scheduler.feedReadAt[account] = readAt
			}
		}
		// The unit's failed attempts since its last committed whole
		// read, by any replica, decide when this replica retries it.
		state.shared = scheduler.sharedFailureOf(record.Retry, record.RetryIn, record.Failure, now)
		if record.Changed {
			// A change a failed read did not commit: this replica reads
			// the whole unit too, until a whole read that started after
			// the change commits.
			markedAt := now.Add(-record.ChangedAge)
			state.changed = true
			state.stale.add(nil, false)
			if markedAt.After(state.markedAt) {
				state.markedAt = markedAt
			}
		}
		if len(record.State) > 0 {
			stored := now.Add(-record.StateAge)
			if state.stateAt.IsZero() || stored.After(state.stateAt.Add(sharedReadSlack)) {
				if adoptState(state, record.State, stored) {
					state.stateAt = stored
				}
			}
		}
	}
}

// sharedFailureOf is a unit's failure record from the store's answer at
// now: whether a retry is pending and in how long, and the streak.
func (scheduler *Scheduler) sharedFailureOf(retry bool, retryIn time.Duration, failure storage.AWSUnitFailure, now time.Time) sharedFailure {
	out := sharedFailure{streak: failure.Streak, mine: failure.Streak > 0 && failure.By == scheduler.holder}
	if failure.Streak > 0 {
		out.failedAt = now.Add(-failure.Age)
	}
	if retry {
		out.retryAt = now.Add(retryIn)
	}
	return out
}

// feedMoved reports whether another replica polled the account's change
// feed since this replica last read it.
func (scheduler *Scheduler) feedMoved(account string) bool {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	polled := scheduler.feedReadAt[account]
	return !polled.IsZero() && polled.After(scheduler.scanned[account])
}

// claimWhy is why a unit is due on this replica; probe is set once the
// store granted it as this replica's recovery probe.
type claimWhy struct {
	every   time.Duration
	force   bool
	changed time.Duration
	probe   bool
}

// seeHolder records that this replica is running, so the others count it
// in the replicas' health, and with pass that its pass of the account
// starts now. A write the store takes ends this replica's holds after
// releases it did not store.
func (scheduler *Scheduler) seeHolder(ctx context.Context, account string, pass bool) {
	see := scheduler.seeHolderAt
	if see == nil {
		see = func(ctx context.Context, account string, pass bool) error {
			return scheduler.collector.Store().SeeHolder(ctx, account, scheduler.holder, pass)
		}
	}
	if err := see(ctx, account, pass); err != nil {
		logging.Debugf("aws collect: account=%s replica not marked running: %v", account, err)
		return
	}
	scheduler.storeWrote(account)
}

// beatAccounts sets the accounts the heartbeat marks: those of the pass
// starting, when the store shares claims.
func (scheduler *Scheduler) beatAccounts(targets []Target) {
	var accounts []string
	if scheduler.sharesUnits() {
		for _, target := range targets {
			accounts = append(accounts, target.AccountID)
		}
	}
	scheduler.mu.Lock()
	scheduler.beating = accounts
	scheduler.mu.Unlock()
}

// beatLoop runs the heartbeat on every tick until ctx ends.
func (scheduler *Scheduler) beatLoop(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			scheduler.heartbeat(ctx)
		}
	}
}

// heartbeat marks this replica running on each account of its latest pass,
// whatever that pass is doing: a replica whose reads are slow is still
// running, and its health keeps a sick replica off the account's units.
// It marks nothing while collection is off.
func (scheduler *Scheduler) heartbeat(ctx context.Context) {
	if scheduler.enabled != nil && !scheduler.enabled() {
		return
	}
	scheduler.mu.Lock()
	accounts := append([]string(nil), scheduler.beating...)
	scheduler.mu.Unlock()
	for _, account := range accounts {
		if ctx.Err() != nil {
			return
		}
		scheduler.seeHolder(ctx, account, false)
	}
}

// storeWrote ends the holds this replica keeps on the account's units after
// failed attempts the store did not record: the store takes this
// replica's own records again (its pass, a release, a shared change), so
// the next failure is recorded there.
func (scheduler *Scheduler) storeWrote(account string) {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	prefix := account + "/"
	for key, state := range scheduler.units {
		if strings.HasPrefix(key, prefix) {
			state.unstoredUntil = time.Time{}
		}
	}
}

// guardPass reads the account's purge epoch at the start of its pass, to
// guard the pass's claims. Without it the pass claims nothing.
func (scheduler *Scheduler) guardPass(ctx context.Context, account string) {
	epoch, err := scheduler.collector.Store().AccountEpoch(ctx, account)
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	if err != nil {
		logging.Debugf("aws collect: account=%s purge epoch unavailable: %v", account, err)
		delete(scheduler.guards, account)
		return
	}
	scheduler.guards[account] = &epoch
}

// claimDue takes the claims of the units this replica found due and drops
// the ones it did not get. A unit another replica read within its interval
// takes that read as its own last; a change a committed whole read started
// after is dropped; a failed attempt's retry time is kept to. It returns
// the units claimed.
func (scheduler *Scheduler) claimDue(ctx context.Context, account string, due map[string]bool, why map[string]claimWhy, now time.Time) map[string]model.Unit {
	claims := make([]snapshot.UnitClaim, 0, len(due))
	units := map[string]model.Unit{}
	for key := range due {
		unit, ok := unitOfKey(key)
		if !ok {
			delete(due, key)
			continue
		}
		reason := why[key]
		// The change feed is read through another API than the account's
		// units: whether it reads says nothing of this replica's reach.
		claims = append(claims, snapshot.UnitClaim{Unit: unit, Every: reason.every, Force: reason.force, Changed: reason.changed,
			KeepHealth: unit.Service == snapshot.ChangeService})
		units[key] = unit
	}
	if len(claims) == 0 {
		return nil
	}
	scheduler.mu.Lock()
	guard := scheduler.guards[account]
	scheduler.mu.Unlock()
	var results []snapshot.UnitClaimResult
	err := errNoGuard
	if guard != nil {
		store := scheduler.collector.Store()
		results, err = store.ClaimUnits(ctx, account, scheduler.holder, claimLease, scheduler.yield(), scheduler.live(), guard, claims)
		if errors.Is(err, storage.ErrAWSAccountNotStored) {
			// The account was purged and this replica reads it again (it
			// was connected again, or this replica's account list is
			// behind): its units are stored as pending first, under the
			// pass's epoch, so the purge of the account sees every claim
			// row this pass writes.
			pending := make([]model.Unit, 0, len(units))
			for _, unit := range units {
				pending = append(pending, unit)
			}
			if err = store.WriterAt(account, *guard).RecordPending(pending); err == nil {
				results, err = store.ClaimUnits(ctx, account, scheduler.holder, claimLease, scheduler.yield(), scheduler.live(), guard, claims)
			}
		}
	}
	if err != nil {
		// Without the claims no replica can tell which one reads: nothing
		// is read on this pass, and the next pass asks again. A claim the
		// store refuses after a purge of the account or one of its
		// Regions lands here too.
		logging.Debugf("aws collect: account=%s unit claims unavailable: %v", account, err)
		for key := range due {
			delete(due, key)
		}
		return nil
	}
	claimed := map[string]model.Unit{}
	// unread are changes this replica noticed on units it was refused, a
	// sick replica's above all: they are shared, so another replica reads
	// them.
	unread := map[model.Unit]time.Duration{}
	scheduler.mu.Lock()
	for _, result := range results {
		key := result.Unit.Key()
		state := scheduler.units[key]
		if state == nil && KindOf(result.Unit.Service) != KindPolicy {
			state = &unitState{}
			scheduler.units[key] = state
		}
		if state != nil {
			// The unit's failed attempts, by any replica, as the store
			// holds them now: a granted read that fails adds one to
			// this streak.
			state.shared = scheduler.sharedFailureOf(result.Retry, result.RetryIn, result.Failure, now)
		}
		if result.Granted {
			claimed[key] = units[key]
			if result.Probe {
				reason := why[key]
				reason.probe = true
				why[key] = reason
			}
			continue
		}
		delete(due, key)
		changed := why[key].changed
		if !result.Held && state != nil && changed > 0 && state.changed && state.markedAt.After(state.markShared) &&
			(!result.Read || result.ReadAge > changed) {
			unread[units[key]] = max(now.Sub(state.markedAt), time.Millisecond)
		}
		if result.Held || !result.Read || state == nil {
			// Held: another replica is reading it now, and it stays due
			// here until that read is recorded or its claim runs out.
			continue
		}
		readAt := now.Add(-result.ReadAge)
		if readAt.After(state.last) {
			state.last = readAt
		}
		if why[key].changed > 0 && result.ReadAge <= why[key].changed {
			// A committed whole read that started after the change was
			// noticed has read it: only such a read refuses a change.
			state.changed, state.stale = false, staleItems{}
		}
	}
	scheduler.mu.Unlock()
	if len(unread) > 0 {
		scheduler.shareUnread(ctx, account, unread, now)
	}
	return claimed
}

// shareUnread shares changes this replica noticed on units it waits to
// retry, so another replica reads them. A share that fails is tried again
// on the next pass.
func (scheduler *Scheduler) shareUnread(ctx context.Context, account string, unread map[model.Unit]time.Duration, now time.Time) {
	if err := scheduler.collector.Store().MarkUnitsChanged(ctx, account, unread); err != nil {
		logging.Debugf("aws collect: account=%s unit changes not shared: %v", account, err)
		return
	}
	scheduler.storeWrote(account)
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	for unit, ago := range unread {
		if state := scheduler.units[unit.Key()]; state != nil {
			state.markShared = now.Add(-ago)
		}
	}
}

// releaseClaims ends the claims of a pass. Only a whole read that committed
// counts as the unit's read, and only it clears the unit's failures; a
// committed read of some named resources leaves them as they are. A failed
// attempt adds one to the unit's shared failure streak, and its retry time
// is the backoff for that streak, capped at sharedRetryCap and the unit's
// interval (why); a change the attempt was to read stays marked for every
// replica. A failed recovery probe counts only against this replica's
// health. What the unit's reads measured is stored for every replica. When
// the store does not record a failed attempt, this replica keeps off the
// unit for the capped backoff of one failure, or until its next write to
// the store succeeds: the store holds no failure to make it wait.
func (scheduler *Scheduler) releaseClaims(account string, claimed map[string]model.Unit, why map[string]claimWhy, intervals Intervals, report Report) {
	if len(claimed) == 0 {
		return
	}
	now := scheduler.now()
	runs := map[string]UnitReport{}
	for _, unit := range report.Units {
		runs[unit.Unit.Key()] = unit
	}
	released := make([]snapshot.UnitRelease, 0, len(claimed))
	// unstored is, per failed attempt, how long this replica keeps off the
	// unit should the store not record the failure.
	unstored := map[string]time.Duration{}
	scheduler.mu.Lock()
	for key, unit := range claimed {
		run, ran := runs[key]
		ran = ran && !run.Busy && !run.Deferred
		release := snapshot.UnitRelease{Unit: unit}
		state := scheduler.units[key]
		if ran && run.Waiting {
			// A Region read more slowly that was polled less than its
			// interval ago: the claim ends, and the unit's record, its last
			// read and what its reads measured stay as that poll left them.
			released = append(released, snapshot.UnitRelease{Unit: unit, KeepHealth: true})
			continue
		}
		if ran {
			// A Region that is not turned on, or a poll another replica
			// made, is the unit's answer, as a commit is.
			done := run.Outcome == OutcomeCommitted || run.Outcome == OutcomeSkipped || state != nil && state.off
			// A poll another replica made, a Region that is not turned on,
			// the change feed and a commit that called no AWS API (a
			// feature known to be off) say nothing of whether this replica
			// reaches the account.
			release.KeepHealth = run.Outcome == OutcomeSkipped || state != nil && state.off || unit.Service == snapshot.ChangeService ||
				run.Outcome == OutcomeCommitted && run.Calls == 0
			switch {
			case done && run.Named == 0:
				release.Read = true
				if state != nil {
					state.shared = sharedFailure{}
				}
			case done:
				// A committed read of named resources: the unit's failures,
				// its retry time included, stay as they are.
				release.Committed = true
			case state != nil && KindOf(unit.Service) != KindPolicy && why[key].probe:
				// A failed recovery probe: this replica is still sick, and
				// the unit's failure record stays as it is.
				release.Probe, release.RetryAfter = true, time.Millisecond
				if state.changed {
					release.ChangedAgo = max(now.Sub(state.markedAt), time.Millisecond)
				}
			case state != nil && KindOf(unit.Service) != KindPolicy:
				// The attempt failed: one more in the unit's streak, by
				// any replica, which the claim reported.
				streak := state.shared.streak + 1
				every := why[key].every
				if every <= 0 {
					every = cadenceOf(unit, state, intervals, 1, now).Interval
				}
				wait := min(retryBackoff(unit, streak, intervals, every, run.NeverRead), sharedRetryCap, every)
				release.RetryAfter = max(wait, time.Millisecond)
				unstored[key] = min(sharedRetryCap, every)
				state.shared = sharedFailure{streak: streak, mine: true, failedAt: now, retryAt: now.Add(release.RetryAfter)}
				if state.changed {
					release.ChangedAgo = max(now.Sub(state.markedAt), time.Millisecond)
				}
			}
		}
		if ran && state != nil {
			release.State = shareState(state, now)
			state.stateAt = now
		}
		released = append(released, release)
	}
	scheduler.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), ledgerFlushTimeout)
	defer cancel()
	release := scheduler.releaseUnits
	if release == nil {
		release = func(ctx context.Context, account string, released []snapshot.UnitRelease) error {
			return scheduler.collector.Store().ReleaseUnits(ctx, account, scheduler.holder, released)
		}
	}
	if err := release(ctx, account, released); err != nil {
		// The claims run out on their own after claimLease.
		logging.Debugf("aws collect: account=%s unit claims not released: %v", account, err)
		scheduler.mu.Lock()
		defer scheduler.mu.Unlock()
		for key, hold := range unstored {
			if state := scheduler.units[key]; state != nil {
				state.unstoredUntil = now.Add(hold)
			}
		}
		return
	}
	scheduler.storeWrote(account)
}

// yield is how long after another replica's one failed attempt of a unit
// this replica may retry it: two passes, so a healthy replica takes the
// unit from a failing one at once, yet not on the failure's own pass.
func (scheduler *Scheduler) yield() time.Duration { return 2 * scheduler.tick }

// live is how recently another replica must have run a pass to count as
// running.
func (scheduler *Scheduler) live() time.Duration { return holderLiveTicks * scheduler.tick }

// errNoGuard stands for a pass whose account epoch could not be read.
var errNoGuard = errors.New("aws collect: account purge epoch unavailable")

// Why a read's claims were lost: another replica holds one now, or no
// renewal got through before the lease ran out.
var (
	errClaimTaken      = errors.New("claims taken over by another replica after their lease ran out")
	errClaimNotRenewed = errors.New("claims could not be renewed before their lease ran out")
)

// claimKeeper renews a read's claims while it runs. ctx is the read's
// context: it ends when the claims are lost, so the read stops before it
// commits anything more.
type claimKeeper struct {
	ctx     context.Context
	once    sync.Once
	stopped func() error
}

// stop ends the renewals, once, and reports why the claims were lost, nil
// when they were kept.
func (keeper *claimKeeper) stop() error {
	if keeper.stopped == nil {
		return nil
	}
	var lost error
	keeper.once.Do(func() { lost = keeper.stopped() })
	return lost
}

// keepClaims renews the read's claims on claimed every renewEvery until
// stop. A renewal that extends fewer claims than the read holds means one
// was taken over; renewals that fail until the lease would have run out
// mean the claims may be anyone's. Either way the read's context ends.
func (scheduler *Scheduler) keepClaims(ctx context.Context, account string, claimed map[string]model.Unit) *claimKeeper {
	units := make([]model.Unit, 0, len(claimed))
	for _, unit := range claimed {
		units = append(units, unit)
	}
	renew := scheduler.renewClaims
	if renew == nil {
		renew = func(ctx context.Context, account string, units []model.Unit) (int, error) {
			return scheduler.collector.Store().RenewUnitClaims(ctx, account, scheduler.holder, claimLease, units)
		}
	}
	every := scheduler.renewEvery
	if every <= 0 {
		every = claimRenewEvery
	}
	readCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	finished := make(chan struct{})
	var lost error
	// The claims were taken just now: their lease runs from here.
	kept := scheduler.now()
	go func() {
		defer close(finished)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-readCtx.Done():
				return
			case <-ticker.C:
				renewCtx, stop := context.WithTimeout(readCtx, claimRenewEvery)
				renewed, err := renew(renewCtx, account, units)
				stop()
				now := scheduler.now()
				switch {
				case err == nil && renewed >= len(units):
					kept = now
				case err == nil:
					lost = errClaimTaken
				case now.Sub(kept) >= claimLease:
					lost = fmt.Errorf("%w (%s)", errClaimNotRenewed, utils.SafeErrorText(err))
				default:
					logging.Debugf("aws collect: account=%s unit claims not renewed: %v", account, err)
				}
				if lost != nil {
					cancel(lost)
					return
				}
			}
		}
	}()
	return &claimKeeper{ctx: readCtx, stopped: func() error {
		close(done)
		<-finished
		cancel(nil)
		return lost
	}}
}

// committedOnly keeps the units of a report that committed before its
// read's claims were lost.
func committedOnly(report Report) Report {
	kept := Report{}
	for _, unit := range report.Units {
		if unit.Outcome == OutcomeCommitted {
			kept.Units = append(kept.Units, unit)
		}
	}
	return kept
}

// claimWarning throttles the warning of an account whose reads lose their
// claims: when it starts, when its cause changes, then at most once per
// logging.DefaultThrottleWindow with a count.
type claimWarning struct {
	cause  error
	logged time.Time
	since  time.Time
	count  int
}

// warnLostClaims logs a read of units stopped because its claims were lost.
func (scheduler *Scheduler) warnLostClaims(account string, units int, lost error) {
	now := scheduler.now()
	cause := errClaimNotRenewed
	if errors.Is(lost, errClaimTaken) {
		cause = errClaimTaken
	}
	scheduler.mu.Lock()
	warning := scheduler.claimWarnings[account]
	if warning == nil || warning.cause != cause {
		warning = &claimWarning{cause: cause, since: now}
		scheduler.claimWarnings[account] = warning
	}
	warning.count++
	repeat := !warning.logged.IsZero()
	if repeat && now.Sub(warning.logged) < logging.DefaultThrottleWindow {
		scheduler.mu.Unlock()
		return
	}
	warning.logged = now
	count, since := warning.count, warning.since
	scheduler.mu.Unlock()
	line := fmt.Sprintf("aws collect: account=%s read of %d units stopped before storing it: %v; nothing it had not stored is recorded and the units are read again; "+
		"check that this replica reaches the database without long stalls", account, units, lost)
	if repeat {
		line += fmt.Sprintf(" (still failing, %d times since %s)", count, since.Format("15:04"))
	}
	scheduler.warnf("%s", line)
}

// unitOfKey is the unit a scheduler key names ("account/region/service").
func unitOfKey(key string) (model.Unit, bool) {
	account, rest, ok := strings.Cut(key, "/")
	if !ok {
		return model.Unit{}, false
	}
	region, service, ok := strings.Cut(rest, "/")
	if !ok {
		return model.Unit{}, false
	}
	return model.Unit{Account: account, Region: region, Service: service}, true
}
