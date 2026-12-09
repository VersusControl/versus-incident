package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// AWSUnitClaimStore shares the reading of an account's AWS units between
// the replicas of one deployment on one database. A replica reads a unit
// only while it holds the unit's claim; a claim lapses at the end of its
// lease, so a replica that stops mid-read leaves the unit to another one,
// late but not lost. When a unit is due is judged from the start of its last
// whole read, by any replica, on the store's own clock, so replicas whose
// clocks disagree still read each unit once per interval.
//
// It is an optional capability of a backend several processes share
// (Postgres). A backend that serves one process (memory, the local file
// tables) does not offer it, and its single scheduler decides alone.
type AWSUnitClaimStore interface {
	// ClaimAWSUnits takes, atomically and unit by unit, the claims the
	// request asks for, and answers for every requested unit whether it
	// was granted and, if not, why.
	ClaimAWSUnits(ctx context.Context, scope tenancy.OrgScope, claim AWSUnitClaim) ([]AWSUnitClaimResult, error)
	// RenewAWSUnitClaims extends the leases holder still holds on the
	// units named, while its read runs, and reports how many it extended:
	// fewer than named means a lease ran out and the claim may be
	// another replica's now.
	RenewAWSUnitClaims(ctx context.Context, scope tenancy.OrgScope, renew AWSUnitClaimRenew) (int64, error)
	// ReleaseAWSUnitClaims ends holder's claims on the units named,
	// recording the whole reads that committed, the attempts that failed
	// and what each measured. A claim another replica took over after its
	// lease is left alone.
	ReleaseAWSUnitClaims(ctx context.Context, scope tenancy.OrgScope, release AWSUnitClaimRelease) error
	// MarkAWSUnitsChanged records, without a claim, changes a replica
	// noticed on units it cannot read now (its own attempts are failing),
	// so another replica reads them: every replica takes each unit as
	// changed until a whole read that started after the change commits.
	MarkAWSUnitsChanged(ctx context.Context, scope tenancy.OrgScope, mark AWSUnitChangeMark) error
	// AWSUnitClaimStates reads what the account's units' last reads
	// recorded, by every replica, without claiming anything.
	AWSUnitClaimStates(ctx context.Context, scope tenancy.OrgScope, query AWSUnitClaimQuery) ([]AWSUnitClaimState, error)
	// SeeAWSClaimHolder records that a replica is running now, and with
	// Pass that its pass of the account starts now. A replica writes it on
	// every tick, however long its reads take; one not seen lately is gone:
	// its health no longer keeps a sick replica off the account's units.
	SeeAWSClaimHolder(ctx context.Context, scope tenancy.OrgScope, seen AWSClaimHolderSeen) error
}

// AWSUnitClaimSharer is implemented by a wrapper that forwards
// AWSUnitClaimStore to the backend it stands in front of: it reports
// whether that backend shares claims, so a wrapper over a one-process
// backend is not taken for a shared one.
type AWSUnitClaimSharer interface {
	SharesAWSUnitClaims() bool
}

// AWSUnitClaims returns the provider's unit claims, when it shares them.
func AWSUnitClaims(provider Provider) (AWSUnitClaimStore, bool) {
	claims, ok := provider.(AWSUnitClaimStore)
	if !ok {
		return nil, false
	}
	if sharer, wraps := provider.(AWSUnitClaimSharer); wraps && !sharer.SharesAWSUnitClaims() {
		return nil, false
	}
	return claims, true
}

// AWSUnitClaim asks for the claims of some of one account's units.
type AWSUnitClaim struct {
	Account string
	// Holder names the asking replica; Lease is how long a granted claim
	// lasts unless renewed.
	Holder string
	Lease  time.Duration
	// At is the store time to judge the claim at. Zero, the normal case,
	// is the database's own clock; a test that runs a simulated day sets
	// the shared clock every replica's store reads.
	At time.Time
	// Guard, when set, is the account's purge epoch the asker read when
	// its pass started: once the account or one of its Regions is purged
	// the claim is refused with ErrAWSInventoryFenced and leaves no row.
	// A claim for an account that was purged and holds no data since is
	// refused with ErrAWSAccountNotStored, guard or not, and leaves no row
	// either.
	Guard *uint64
	// Yield is how long after one failed attempt by another replica the
	// asker may retry the unit, before that attempt's backoff ends: a
	// healthy replica takes over from a failing one this soon.
	Yield time.Duration
	// Live is how recently a replica must have been seen
	// (SeeAWSClaimHolder) to count as running; zero is 30 s. ProbeEvery is
	// how often a sick replica may take one unit as a recovery probe while
	// a running replica that is not sick exists; zero is 5 min.
	Live       time.Duration
	ProbeEvery time.Duration
	Units      []AWSUnitClaimRequest
}

// A replica is sick for an account once this many of its passes in a row
// failed with none of their attempts committing: one passing fault does
// not make it sick. A replica not seen for holderForget is forgotten.
const (
	holderSickRun     = 2
	holderForget      = time.Hour
	defaultHolderLive = 30 * time.Second
	defaultProbeEvery = 5 * time.Minute
)

// AWSUnitClaimRequest is one unit a replica wants to read now, and why.
type AWSUnitClaimRequest struct {
	Region  string
	Service string
	// Every is the unit's interval: the claim is granted once its last
	// committed whole read started at least this long ago, or it never
	// read. After a failed attempt the unit's failure record decides
	// instead (see grantAWSUnitClaim).
	Every time.Duration
	// Force grants the claim whenever no other replica holds it: a read
	// the user asked for, or a recheck of an answer AWS was preparing.
	Force bool
	// Changed, when set, also grants the claim when no committed whole
	// read started within it: a change the asker noticed that long ago is
	// unread. While a retry is pending it is granted too (see
	// grantAWSUnitClaim).
	Changed time.Duration
	// KeepHealth is set for a unit whose outcome says nothing of whether
	// the replica reaches the account (the change feed, which another API
	// serves): its claim is never a recovery probe.
	KeepHealth bool
}

// AWSUnitClaimResult is the answer for one requested unit.
type AWSUnitClaimResult struct {
	Region  string
	Service string
	// Granted: the asker holds the claim and reads the unit now.
	Granted bool
	// Held: another replica holds a live claim on the unit.
	Held bool
	// Read is set once the unit had a committed whole read; ReadAge is
	// how long ago, on the store's clock, the last one started.
	Read    bool
	ReadAge time.Duration
	// Retry is set while an attempt failed since the last committed
	// read: RetryIn is how long until the backoff of the failure streak
	// ends, negative once it has.
	Retry   bool
	RetryIn time.Duration
	// Failure is the unit's run of failed attempts.
	Failure AWSUnitFailure
	// Probe: the asker is sick and the claim is its recovery probe. Its
	// release says whether the replica reads again; a failed probe leaves
	// the unit's failure record as it is.
	Probe bool
}

// AWSUnitFailure is a unit's run of failed whole attempts since its last
// committed whole read, by any replica: how many in a row (Streak), whose
// attempt failed last (By, a holder) and how long ago (Age). A committed
// whole read clears it.
type AWSUnitFailure struct {
	Streak int
	By     string
	Age    time.Duration
}

// AWSUnitClaimRenew extends holder's live leases on one account's units to
// Lease from At.
type AWSUnitClaimRenew struct {
	Account string
	Holder  string
	Lease   time.Duration
	At      time.Time
	Units   []AWSUnitKey
}

// AWSUnitKey names one unit of an account.
type AWSUnitKey struct {
	Region  string
	Service string
}

// AWSUnitClaimRelease ends holder's claims on one account's units.
type AWSUnitClaimRelease struct {
	Account string
	Holder  string
	At      time.Time
	Units   []AWSUnitReleased
}

// AWSUnitReleased is one released unit and what its read did. Read is set
// when a whole read committed, which then counts from when the claim was
// taken and clears the failure streak, any retry and any change it covers.
// Committed is set when a read of some named resources committed: it
// leaves the unit's failures as they are, the retry time included, as only
// a whole read shows the unit reads again. RetryAfter, when set, is a
// failed attempt: it adds one to the unit's failure streak, names the
// releasing holder as the one that failed, and the streak's backoff ends
// this long after the release (the asker works it out from the streak its
// claim reported). Probe is set when the claim was the holder's recovery
// probe: a failed probe leaves the unit's failure record alone. ChangedAgo,
// when set, is a change the reader noticed this long before the release
// that its read did not commit: every replica takes the unit as changed
// until a whole read that started after it commits. State, when set,
// replaces what the unit's reads measured.
//
// The outcome also counts toward the holder's health on the account: a
// committed whole read clears its run of failed passes, and a failed
// attempt adds one to it, once per pass. KeepHealth leaves the health
// alone, for an outcome that says nothing of whether the holder reaches
// the account (the change feed, a poll another replica made).
type AWSUnitReleased struct {
	Region     string
	Service    string
	Read       bool
	Committed  bool
	RetryAfter time.Duration
	Probe      bool
	KeepHealth bool
	ChangedAgo time.Duration
	State      json.RawMessage
}

// AWSUnitChangeMark shares changes noticed on some of one account's
// units: each unit's change was noticed ChangedAgo before At.
type AWSUnitChangeMark struct {
	Account string
	At      time.Time
	Units   []AWSUnitChanged
}

// AWSUnitChanged is one unit with a change noticed ChangedAgo before the
// mark's time.
type AWSUnitChanged struct {
	Region     string
	Service    string
	ChangedAgo time.Duration
}

// AWSUnitClaimQuery selects one account's unit records.
type AWSUnitClaimQuery struct {
	Account string
	At      time.Time
}

// AWSClaimHolderSeen is one replica (Holder) seen running, for an
// account, at At on the store's clock (zero for the database's own). Pass
// is set when its pass of the account starts then: the failed attempts it
// makes from then on add one to its run of failed passes between them.
type AWSClaimHolderSeen struct {
	Account string
	Holder  string
	At      time.Time
	Pass    bool
}

// AWSUnitClaimState is one unit's shared record: when its last committed
// whole read started, whether an attempt failed since and when any replica
// may retry it, whether a change no committed whole read covers is
// pending and since when, and what its reads measured, with how long ago
// that was stored.
type AWSUnitClaimState struct {
	Region     string
	Service    string
	Read       bool
	ReadAge    time.Duration
	Retry      bool
	RetryIn    time.Duration
	Failure    AWSUnitFailure
	Changed    bool
	ChangedAge time.Duration
	State      json.RawMessage
	StateAge   time.Duration
}

// ErrInvalidAWSUnitClaim is a claim request a store refuses.
var ErrInvalidAWSUnitClaim = errors.New("storage: invalid aws unit claim")

func (claim AWSUnitClaim) valid() bool {
	if !validTableKey(claim.Account) || !validTableKey(claim.Holder) || claim.Lease <= 0 || claim.Yield < 0 || claim.Live < 0 || claim.ProbeEvery < 0 {
		return false
	}
	for _, unit := range claim.Units {
		if !validTableKey(unit.Region) || !validTableKey(unit.Service) || unit.Every < 0 || unit.Changed < 0 {
			return false
		}
	}
	return true
}

// unitClaimRow is what a claim reads of a unit's row.
type unitClaimRow struct {
	holder                      string
	leaseUntil, readAt, retryAt time.Time
	failure                     AWSUnitFailure
	failedAt                    time.Time
}

// grantAWSUnitClaim decides one claim from the unit's row at now: never
// while another replica's lease runs; otherwise when forced. Without a
// pending retry, when the unit never read, its last committed whole read
// started at least every ago, or for a change noticed changed ago that no
// committed whole read since covers. After a failed attempt (a retry is
// pending) it depends on whether every running replica is sick (allSick):
//   - when one is not, by the failure streak. After one failure the replica
//     that failed waits for the retry time, and for a change yield after
//     its failure; any other may claim yield after the failure, and a
//     change at once, so a healthy replica takes over from a failing one.
//     After two or more every replica waits for the retry time, and for a
//     change yield after the last failure: a unit that fails for every
//     replica is not tried on every pass while its change stays unread.
//     A replica whose last pass did not fail (clean) claims yield after the
//     last failure too, so replicas that are failing but not sick yet do
//     not keep a healthy one off the unit at every retry time; when every
//     replica fails none of them is clean, and the backoff holds;
//   - when every running replica is sick, every replica waits for the
//     retry time, so replicas that all fail make one extra attempt between
//     them, not one each. Only a change noticed after the last failed
//     attempt is granted before it: an older one is what the retry is for.
//
// A sick replica beside a running one that is not sick claims nothing but
// its recovery probe: one unit (probeDue, which the caller clears once it
// is granted), never one whose outcome says nothing of its reach.
func grantAWSUnitClaim(request AWSUnitClaimRequest, holder string, yield time.Duration, row unitClaimRow, now time.Time, health claimHealth, probeDue bool) claimGrant {
	granted, held := grantByFailures(request, holder, yield, row, now, health.sick && !health.healthyPeer, health.clean)
	if !granted || !health.sick || !health.healthyPeer {
		return claimGrant{granted: granted, held: held}
	}
	if !probeDue || request.KeepHealth {
		return claimGrant{}
	}
	return claimGrant{granted: true, probe: true}
}

// claimGrant is the answer to one unit's claim: granted, refused because
// another replica's lease runs (held), or granted as the asker's recovery
// probe.
type claimGrant struct {
	granted, held, probe bool
}

// grantByFailures is the rule above for a replica that may claim as any
// other: allSick when every running replica is sick, clean when the
// asker's last pass did not fail.
func grantByFailures(request AWSUnitClaimRequest, holder string, yield time.Duration, row unitClaimRow, now time.Time, allSick, clean bool) (granted, held bool) {
	if row.holder != "" && row.holder != holder && row.leaseUntil.After(now) {
		return false, true
	}
	if request.Force {
		return true, false
	}
	changed := request.Changed > 0 && (row.readAt.IsZero() || now.Sub(row.readAt) > request.Changed)
	if row.retryAt.IsZero() {
		return changed || row.readAt.IsZero() || now.Sub(row.readAt) >= request.Every, false
	}
	yielded := !now.Before(row.failedAt.Add(yield))
	retry := !now.Before(row.retryAt)
	switch {
	case allSick:
		fresh := changed && now.Add(-request.Changed).After(row.failedAt)
		return fresh || retry, false
	case row.failure.Streak <= 1 && row.failure.By == holder:
		return changed && yielded || retry, false
	case row.failure.Streak <= 1:
		return changed || yielded, false
	default:
		return (changed || clean) && yielded || retry, false
	}
}

// claimHealth is what a claim reads of the replicas' health on the
// account: whether the asker is sick, or clean (no failed pass since its
// last committed whole read, or none at all), when its last failure or
// probe was, and whether a running replica that is not sick exists
// besides it.
type claimHealth struct {
	sick, clean, healthyPeer bool
	failedAt                 time.Time
}

// probeDue reports whether a sick replica's next recovery probe is due at
// now: every after its last failure or probe.
func (health claimHealth) probeDue(now time.Time, every time.Duration) bool {
	return health.failedAt.IsZero() || !now.Before(health.failedAt.Add(every))
}

// readClaimHealth reads the replicas' health on the account at now. A
// replica counts as running when it was seen within live.
func (t *sqlTables) readClaimHealth(ctx context.Context, tx *sql.Tx, org, account, holder string, now time.Time, live time.Duration) (claimHealth, error) {
	rows, err := tx.QueryContext(ctx, t.q(`SELECT holder, seen_at, failed_at, fail_run FROM aws_claim_holders WHERE org_id = ? AND account = ?`), org, account)
	if err != nil {
		return claimHealth{}, err
	}
	defer rows.Close()
	out := claimHealth{clean: true}
	for rows.Next() {
		var name string
		var seenAt, failedAt tableTimeValue
		var failRun int
		if err := rows.Scan(&name, &seenAt, &failedAt, &failRun); err != nil {
			return claimHealth{}, err
		}
		switch {
		case name == holder:
			out.sick, out.clean, out.failedAt = failRun >= holderSickRun, failRun == 0, failedAt.Time
		case failRun < holderSickRun && !seenAt.Time.Before(now.Add(-live)):
			out.healthyPeer = true
		}
	}
	return out, rows.Err()
}

// holderUpsert writes one replica's row, created seen and its pass started
// at now when it has none, with update (where each ? is now).
func (t *sqlTables) holderUpsert(ctx context.Context, tx *sql.Tx, org, account, holder string, now time.Time, update string) error {
	if _, err := tx.ExecContext(ctx, t.q(`INSERT INTO aws_claim_holders (org_id, account, holder, seen_at, pass_at) VALUES (?, ?, ?, ?, ?)
 ON CONFLICT (org_id, account, holder) DO NOTHING`), org, account, holder, t.at(now), t.at(now)); err != nil {
		return err
	}
	args := make([]any, 0, 8)
	for range strings.Count(update, "?") {
		args = append(args, t.at(now))
	}
	args = append(args, org, account, holder)
	_, err := tx.ExecContext(ctx, t.q(`UPDATE aws_claim_holders SET `+update+` WHERE org_id = ? AND account = ? AND holder = ?`), args...)
	return err
}

// forgetHolders deletes the org's replicas not seen for holderForget. A
// transaction runs it once, before it locks any unit's claim, so it never
// waits on a unit lock while holding replicas' rows another transaction
// that holds that lock wants.
func (t *sqlTables) forgetHolders(ctx context.Context, tx *sql.Tx, org string, now time.Time) error {
	_, err := tx.ExecContext(ctx, t.q(`DELETE FROM aws_claim_holders WHERE org_id = ? AND seen_at < ?`), org, t.at(now.Add(-holderForget)))
	return err
}

// Updates of a replica's health, each ? being now. The heartbeat marks it
// running; the start of a pass marks it running too. A failed attempt adds
// one to its run only on the first failure of a pass that committed
// nothing yet (since the pass started), so one pass counts once. A
// probe marks its start as the replica's last failure, so the next is
// due ProbeEvery later, and a failed probe always adds one. A committed
// whole read clears the run.
const (
	holderSeen     = `seen_at = ?`
	holderPassed   = `seen_at = ?, pass_at = ?`
	holderOK       = `ok_at = ?, fail_run = 0`
	holderFailed   = `fail_run = CASE WHEN (failed_at IS NULL OR failed_at < pass_at) AND (ok_at IS NULL OR ok_at < pass_at) THEN fail_run + 1 ELSE fail_run END, failed_at = ?`
	holderProbed   = `failed_at = ?`
	holderProbeBad = `fail_run = fail_run + 1, failed_at = ?`
)

// storeNow is the claim's store time: the test's shared clock when set,
// else the database's.
func (t *sqlTables) storeNow(ctx context.Context, tx *sql.Tx, at time.Time) (time.Time, error) {
	if !at.IsZero() {
		return tableTime(at), nil
	}
	var now tableTimeValue
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, err
	}
	return now.Time, nil
}

func (t *sqlTables) claimAWSUnits(ctx context.Context, scope tenancy.OrgScope, claim AWSUnitClaim) ([]AWSUnitClaimResult, error) {
	if !claim.valid() {
		return nil, ErrInvalidAWSUnitClaim
	}
	org := inventoryScope(scope).Write
	// Units are locked in one order, so two replicas claiming overlapping
	// sets never wait on each other in a cycle.
	units := sortUnitKeys(claim.Units, func(unit AWSUnitClaimRequest) (string, string) { return unit.Region, unit.Service })
	var out []AWSUnitClaimResult
	err := t.write(ctx, func(tx *sql.Tx) error {
		out = out[:0]
		if claim.Guard != nil {
			// The account's epoch row is held shared, so a purge either
			// waits for this claim or is seen by it.
			if err := t.lockAccount(ctx, tx, org, claim.Account, claim.Guard, false); err != nil {
				return err
			}
		}
		if err := t.requireStoredAccount(ctx, tx, org, claim.Account); err != nil {
			return err
		}
		now, err := t.storeNow(ctx, tx, claim.At)
		if err != nil {
			return err
		}
		live, probeEvery := claim.Live, claim.ProbeEvery
		if live == 0 {
			live = defaultHolderLive
		}
		if probeEvery == 0 {
			probeEvery = defaultProbeEvery
		}
		health, err := t.readClaimHealth(ctx, tx, org, claim.Account, claim.Holder, now, live)
		if err != nil {
			return err
		}
		// A sick replica beside a running one that is not sick claims only
		// its recovery probe: one unit, ProbeEvery after its last failure
		// or probe. Recording it writes the replica's row, so the replicas
		// not seen lately are forgotten first, before any unit is locked.
		probeDue := health.probeDue(now, probeEvery)
		if health.sick && health.healthyPeer && probeDue {
			if err := t.forgetHolders(ctx, tx, org, now); err != nil {
				return err
			}
		}
		for _, unit := range units {
			key := []any{org, claim.Account, unit.Region, unit.Service}
			if _, err := tx.ExecContext(ctx, t.q(`INSERT INTO aws_unit_claims (org_id, account, region, service) VALUES (?, ?, ?, ?)
 ON CONFLICT (org_id, account, region, service) DO NOTHING`), key...); err != nil {
				return err
			}
			var row unitClaimRow
			var leaseUntil, readAt, retryAt, failedAt tableTimeValue
			if err := tx.QueryRowContext(ctx, t.q(`SELECT holder, lease_until, read_at, retry_at, failed_by, fail_streak, failed_at FROM aws_unit_claims WHERE `+
				unitMatch+t.lockClause(true)), key...).
				Scan(&row.holder, &leaseUntil, &readAt, &retryAt, &row.failure.By, &row.failure.Streak, &failedAt); err != nil {
				return err
			}
			row.leaseUntil, row.readAt, row.retryAt, row.failedAt = leaseUntil.Time, readAt.Time, retryAt.Time, failedAt.Time
			grant := grantAWSUnitClaim(unit, claim.Holder, claim.Yield, row, now, health, probeDue)
			if grant.probe {
				probeDue = false
				if err := t.holderUpsert(ctx, tx, org, claim.Account, claim.Holder, now, holderProbed); err != nil {
					return err
				}
			}
			granted := grant.granted
			result := AWSUnitClaimResult{Region: unit.Region, Service: unit.Service, Granted: granted, Held: grant.held, Read: !row.readAt.IsZero(),
				Retry: !row.retryAt.IsZero(), Failure: failureOf(row.failure, row.failedAt, now), Probe: grant.probe}
			if result.Read {
				result.ReadAge = max(now.Sub(row.readAt), 0)
			}
			if result.Retry {
				result.RetryIn = row.retryAt.Sub(now)
			}
			if granted {
				if _, err := tx.ExecContext(ctx, t.q(`UPDATE aws_unit_claims SET holder = ?, claimed_at = ?, lease_until = ? WHERE `+unitMatch),
					append([]any{claim.Holder, t.at(now), t.at(now.Add(claim.Lease))}, key...)...); err != nil {
					return err
				}
			}
			out = append(out, result)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("storage: claim aws units: %w", err)
	}
	return out, nil
}

// failureOf is a row's failure streak as an answer at now: none once a
// committed whole read cleared it.
func failureOf(failure AWSUnitFailure, failedAt, now time.Time) AWSUnitFailure {
	if failure.Streak <= 0 {
		return AWSUnitFailure{}
	}
	if !failedAt.IsZero() {
		failure.Age = max(now.Sub(failedAt), 0)
	}
	return failure
}

// requireStoredAccount refuses a claim for an account that was purged
// (its epoch moved) and holds no data since: the purge of a removed
// account finds the accounts that hold sync or change rows, so a claim row
// of an account with neither would be left behind for good. An account
// never purged, a new one, is claimed as before.
func (t *sqlTables) requireStoredAccount(ctx context.Context, tx *sql.Tx, org, account string) error {
	var gone bool
	if err := tx.QueryRowContext(ctx, t.q(`SELECT EXISTS (SELECT 1 FROM aws_account_epochs WHERE org_id = ? AND account = ? AND epoch > 0)
 AND NOT EXISTS (SELECT 1 FROM aws_sync_units WHERE org_id = ? AND account = ?)
 AND NOT EXISTS (SELECT 1 FROM aws_change_coverage WHERE org_id = ? AND account = ?)`), org, account, org, account, org, account).Scan(&gone); err != nil {
		return err
	}
	if gone {
		return ErrAWSAccountNotStored
	}
	return nil
}

// sortUnitKeys orders units the way every claim statement locks them, so
// a claim, a renewal and a release over overlapping units never wait on
// each other in a cycle.
func sortUnitKeys[T any](units []T, key func(T) (string, string)) []T {
	out := append([]T(nil), units...)
	sort.Slice(out, func(i, j int) bool {
		ri, si := key(out[i])
		rj, sj := key(out[j])
		if ri != rj {
			return ri < rj
		}
		return si < sj
	})
	return out
}

func (t *sqlTables) renewAWSUnitClaims(ctx context.Context, scope tenancy.OrgScope, renew AWSUnitClaimRenew) (int64, error) {
	if !validTableKey(renew.Account) || !validTableKey(renew.Holder) || renew.Lease <= 0 {
		return 0, ErrInvalidAWSUnitClaim
	}
	for _, unit := range renew.Units {
		if !validTableKey(unit.Region) || !validTableKey(unit.Service) {
			return 0, ErrInvalidAWSUnitClaim
		}
	}
	org := inventoryScope(scope).Write
	units := sortUnitKeys(renew.Units, func(unit AWSUnitKey) (string, string) { return unit.Region, unit.Service })
	var renewed int64
	err := t.write(ctx, func(tx *sql.Tx) error {
		renewed = 0
		now, err := t.storeNow(ctx, tx, renew.At)
		if err != nil {
			return err
		}
		for _, unit := range units {
			result, err := tx.ExecContext(ctx, t.q(`UPDATE aws_unit_claims SET lease_until = ? WHERE `+unitMatch+` AND holder = ? AND lease_until > ?`),
				t.at(now.Add(renew.Lease)), org, renew.Account, unit.Region, unit.Service, renew.Holder, t.at(now))
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			renewed += count
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("storage: renew aws unit claims: %w", err)
	}
	return renewed, nil
}

func (t *sqlTables) releaseAWSUnitClaims(ctx context.Context, scope tenancy.OrgScope, release AWSUnitClaimRelease) error {
	if !validTableKey(release.Account) || !validTableKey(release.Holder) {
		return ErrInvalidAWSUnitClaim
	}
	for _, unit := range release.Units {
		if !validTableKey(unit.Region) || !validTableKey(unit.Service) {
			return ErrInvalidAWSUnitClaim
		}
	}
	org := inventoryScope(scope).Write
	units := sortUnitKeys(release.Units, func(unit AWSUnitReleased) (string, string) { return unit.Region, unit.Service })
	err := t.write(ctx, func(tx *sql.Tx) error {
		now, err := t.storeNow(ctx, tx, release.At)
		if err != nil {
			return err
		}
		// A release that changes the holder's health writes its row: the
		// replicas not seen lately are forgotten first, before any unit is
		// locked.
		for _, unit := range units {
			if holderUpdate(unit) != "" {
				if err := t.forgetHolders(ctx, tx, org, now); err != nil {
					return err
				}
				break
			}
		}
		for _, unit := range units {
			key := []any{org, release.Account, unit.Region, unit.Service}
			statement := `UPDATE aws_unit_claims SET holder = '', lease_until = NULL`
			var args []any
			// A committed read of some named resources (unit.Committed)
			// changes no failure state: only a whole read shows the unit
			// reads again.
			switch {
			case unit.Read:
				// A committed whole read: it counts from when the claim was
				// taken, and covers every change noticed before then.
				statement += `, read_at = claimed_at, retry_at = NULL, fail_streak = 0, failed_by = '', failed_at = NULL,` +
					` changed_at = CASE WHEN changed_at <= claimed_at THEN NULL ELSE changed_at END`
			case unit.RetryAfter > 0 && !unit.Probe:
				// One more failed attempt in a row, by this holder. A
				// failed recovery probe counts only against the holder.
				statement += `, retry_at = ?, fail_streak = fail_streak + 1, failed_by = ?, failed_at = ?`
				args = append(args, t.at(now.Add(unit.RetryAfter)), release.Holder, t.at(now))
			}
			if unit.ChangedAgo > 0 && !unit.Read {
				marked := t.at(now.Add(-unit.ChangedAgo))
				statement += `, changed_at = CASE WHEN changed_at IS NULL OR changed_at < ? THEN ? ELSE changed_at END`
				args = append(args, marked, marked)
			}
			if !emptyJSON(unit.State) {
				statement += `, state = ?, released_at = ?`
				args = append(args, jsonParam(unit.State), t.at(now))
			}
			args = append(append(args, key...), release.Holder)
			// Another replica that took the claim over leaves this release
			// matching nothing: its read decides the unit.
			if _, err := tx.ExecContext(ctx, t.q(statement+` WHERE `+unitMatch+` AND holder = ?`), args...); err != nil {
				return err
			}
			// What the holder's own attempt did is its health either way.
			if update := holderUpdate(unit); update != "" {
				if err := t.holderUpsert(ctx, tx, org, release.Account, release.Holder, now, update); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("storage: release aws unit claims: %w", err)
	}
	return nil
}

// holderUpdate is how a released unit changes its holder's health: none
// for an outcome that says nothing of the holder's reach.
func holderUpdate(unit AWSUnitReleased) string {
	switch {
	case unit.KeepHealth:
		return ""
	case unit.Read:
		return holderOK
	case unit.RetryAfter > 0 && unit.Probe:
		return holderProbeBad
	case unit.RetryAfter > 0:
		return holderFailed
	}
	return ""
}

func (t *sqlTables) markAWSUnitsChanged(ctx context.Context, scope tenancy.OrgScope, mark AWSUnitChangeMark) error {
	if !validTableKey(mark.Account) {
		return ErrInvalidAWSUnitClaim
	}
	for _, unit := range mark.Units {
		if !validTableKey(unit.Region) || !validTableKey(unit.Service) || unit.ChangedAgo < 0 {
			return ErrInvalidAWSUnitClaim
		}
	}
	org := inventoryScope(scope).Write
	units := sortUnitKeys(mark.Units, func(unit AWSUnitChanged) (string, string) { return unit.Region, unit.Service })
	err := t.write(ctx, func(tx *sql.Tx) error {
		now, err := t.storeNow(ctx, tx, mark.At)
		if err != nil {
			return err
		}
		for _, unit := range units {
			// Only a unit with a record is marked: one never read is due
			// for every replica anyway.
			marked := t.at(now.Add(-unit.ChangedAgo))
			if _, err := tx.ExecContext(ctx, t.q(`UPDATE aws_unit_claims SET changed_at = CASE WHEN changed_at IS NULL OR changed_at < ? THEN ? ELSE changed_at END WHERE `+unitMatch),
				marked, marked, org, mark.Account, unit.Region, unit.Service); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("storage: mark aws units changed: %w", err)
	}
	return nil
}

func (t *sqlTables) awsUnitClaimStates(ctx context.Context, scope tenancy.OrgScope, query AWSUnitClaimQuery) ([]AWSUnitClaimState, error) {
	if !validTableKey(query.Account) {
		return nil, ErrInvalidAWSUnitClaim
	}
	db, err := t.tablesDB()
	if err != nil {
		return nil, err
	}
	org := inventoryScope(scope).Write
	now := tableTime(query.At)
	clock := `clock_timestamp()`
	args := []any{org, query.Account}
	if !now.IsZero() {
		clock = `CAST(? AS TIMESTAMPTZ)`
		args = append([]any{t.at(now)}, args...)
	}
	rows, err := db.QueryContext(ctx, t.q(`SELECT region, service, read_at, retry_at, failed_by, fail_streak, failed_at, changed_at, state, released_at, `+clock+` FROM aws_unit_claims
 WHERE org_id = ? AND account = ? AND (read_at IS NOT NULL OR retry_at IS NOT NULL OR changed_at IS NOT NULL OR state IS NOT NULL) ORDER BY region, service`), args...)
	if err != nil {
		return nil, fmt.Errorf("storage: read aws unit claims: %w", err)
	}
	defer rows.Close()
	var out []AWSUnitClaimState
	for rows.Next() {
		var record AWSUnitClaimState
		var readAt, retryAt, failedAt, changedAt, releasedAt, at tableTimeValue
		var failure AWSUnitFailure
		var state []byte
		if err := rows.Scan(&record.Region, &record.Service, &readAt, &retryAt, &failure.By, &failure.Streak, &failedAt, &changedAt, &state, &releasedAt, &at); err != nil {
			return nil, fmt.Errorf("storage: read aws unit claims: %w", err)
		}
		if !readAt.Time.IsZero() {
			record.Read, record.ReadAge = true, max(at.Time.Sub(readAt.Time), 0)
		}
		if !retryAt.Time.IsZero() {
			record.Retry, record.RetryIn = true, retryAt.Time.Sub(at.Time)
		}
		record.Failure = failureOf(failure, failedAt.Time, at.Time)
		if !changedAt.Time.IsZero() && (readAt.Time.IsZero() || changedAt.Time.After(readAt.Time)) {
			record.Changed, record.ChangedAge = true, max(at.Time.Sub(changedAt.Time), 0)
		}
		if !emptyJSON(state) {
			record.State = scannedJSON(state)
			record.StateAge = max(at.Time.Sub(releasedAt.Time), 0)
		}
		out = append(out, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: read aws unit claims: %w", err)
	}
	return out, nil
}

func (t *sqlTables) seeAWSClaimHolder(ctx context.Context, scope tenancy.OrgScope, seen AWSClaimHolderSeen) error {
	if !validTableKey(seen.Account) || !validTableKey(seen.Holder) {
		return ErrInvalidAWSUnitClaim
	}
	org := inventoryScope(scope).Write
	err := t.write(ctx, func(tx *sql.Tx) error {
		// The account's epoch row is held shared, as a guarded claim holds
		// it, so a purge either waits for this row to commit and deletes
		// it, or commits first and is seen below. Without it, a heartbeat
		// that checked the account before a purge committed would write
		// its row after the purge and leave it behind.
		if _, err := t.holdAccountEpoch(ctx, tx, org, seen.Account, false); err != nil {
			return err
		}
		// An account purged since, with no data, gets no row the purge
		// would have to find; it is forgotten within holderForget anyway.
		if err := t.requireStoredAccount(ctx, tx, org, seen.Account); err != nil {
			if errors.Is(err, ErrAWSAccountNotStored) {
				return nil
			}
			return err
		}
		now, err := t.storeNow(ctx, tx, seen.At)
		if err != nil {
			return err
		}
		if err := t.forgetHolders(ctx, tx, org, now); err != nil {
			return err
		}
		update := holderSeen
		if seen.Pass {
			update = holderPassed
		}
		return t.holderUpsert(ctx, tx, org, seen.Account, seen.Holder, now, update)
	})
	if err != nil {
		return fmt.Errorf("storage: mark aws replica running: %w", err)
	}
	return nil
}

// The claims are shared only by Postgres: the replicas of a deployment
// share its database. The local file tables serve one process.
var _ AWSUnitClaimStore = (*postgresProvider)(nil)

func (p *postgresProvider) ClaimAWSUnits(ctx context.Context, scope tenancy.OrgScope, claim AWSUnitClaim) ([]AWSUnitClaimResult, error) {
	return p.sqlTables.claimAWSUnits(ctx, scope, claim)
}

func (p *postgresProvider) RenewAWSUnitClaims(ctx context.Context, scope tenancy.OrgScope, renew AWSUnitClaimRenew) (int64, error) {
	return p.sqlTables.renewAWSUnitClaims(ctx, scope, renew)
}

func (p *postgresProvider) ReleaseAWSUnitClaims(ctx context.Context, scope tenancy.OrgScope, release AWSUnitClaimRelease) error {
	return p.sqlTables.releaseAWSUnitClaims(ctx, scope, release)
}

func (p *postgresProvider) MarkAWSUnitsChanged(ctx context.Context, scope tenancy.OrgScope, mark AWSUnitChangeMark) error {
	return p.sqlTables.markAWSUnitsChanged(ctx, scope, mark)
}

func (p *postgresProvider) AWSUnitClaimStates(ctx context.Context, scope tenancy.OrgScope, query AWSUnitClaimQuery) ([]AWSUnitClaimState, error) {
	return p.sqlTables.awsUnitClaimStates(ctx, scope, query)
}

func (p *postgresProvider) SeeAWSClaimHolder(ctx context.Context, scope tenancy.OrgScope, seen AWSClaimHolderSeen) error {
	return p.sqlTables.seeAWSClaimHolder(ctx, scope, seen)
}
