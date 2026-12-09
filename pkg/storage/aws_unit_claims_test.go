package storage

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// claimsOrg is a scope of one test's own, so its claims never meet another
// test's on the shared database.
func claimsOrg() tenancy.OrgScope {
	return tenancy.NewOrgScope("claims-" + strconv.FormatInt(time.Now().UnixNano(), 36))
}

type claimSharer struct {
	*postgresProvider
	shares bool
}

func (wrapper claimSharer) SharesAWSUnitClaims() bool { return wrapper.shares }

// Only a store several processes share offers unit claims: memory and the
// local file tables serve one process, and a wrapper says whether the store
// behind it shares them.
func TestAWSUnitClaimsOnlyOnSharedStores(t *testing.T) {
	if _, ok := AWSUnitClaims(NewMemory()); ok {
		t.Error("the memory store offers unit claims")
	}
	file, err := NewFile(FileOptions{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	if _, ok := AWSUnitClaims(file); ok {
		t.Error("the local file store offers unit claims")
	}
	if _, ok := AWSUnitClaims(claimSharer{shares: false}); ok {
		t.Error("a wrapper over a one-process store offers unit claims")
	}
	if _, ok := AWSUnitClaims(claimSharer{shares: true}); !ok {
		t.Error("a wrapper over a shared store offers no unit claims")
	}
}

// On Postgres, one replica holds a unit's claim at a time; a whole read
// makes the unit due again only after its interval, on the store's clock;
// a change noticed before a whole read started is read by it; a claim from
// a replica that stopped is taken over once its lease ends, and that
// replica's late release changes nothing.
func TestAWSUnitClaimsOnPostgres(t *testing.T) {
	p := tablesPostgres(t)
	ctx := context.Background()
	scope := claimsOrg()
	const account, region, service = "111122223333", "us-east-1", "ec2"
	start := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	claim := func(holder string, at time.Time, request AWSUnitClaimRequest) AWSUnitClaimResult {
		t.Helper()
		request.Region, request.Service = region, service
		results, err := p.ClaimAWSUnits(ctx, scope, AWSUnitClaim{Account: account, Holder: holder, Lease: 2 * time.Minute, At: at, Units: []AWSUnitClaimRequest{request}})
		if err != nil || len(results) != 1 {
			t.Fatalf("claim by %s at %s: %+v, %v", holder, at.Sub(start), results, err)
		}
		return results[0]
	}
	release := func(holder string, at time.Time, read bool, state string) {
		t.Helper()
		if err := p.ReleaseAWSUnitClaims(ctx, scope, AWSUnitClaimRelease{Account: account, Holder: holder, At: at,
			Units: []AWSUnitReleased{{Region: region, Service: service, Read: read, State: json.RawMessage(state)}}}); err != nil {
			t.Fatal(err)
		}
	}
	every := AWSUnitClaimRequest{Every: 10 * time.Minute}

	if got := claim("a", start, every); !got.Granted || got.Read {
		t.Fatalf("a unit never read: %+v, want granted", got)
	}
	if got := claim("b", start, every); got.Granted || !got.Held {
		t.Fatalf("a unit replica a holds, asked by b: %+v, want held", got)
	}
	if got := claim("b", start, AWSUnitClaimRequest{Force: true}); got.Granted || !got.Held {
		t.Fatalf("a forced claim on a held unit: %+v, want held", got)
	}
	release("a", start.Add(30*time.Second), true, `{"calls":12}`)

	if got := claim("b", start.Add(time.Minute), every); got.Granted || got.Held || !got.Read || got.ReadAge != time.Minute {
		t.Fatalf("a minute after a's read: %+v, want not due, read a minute ago", got)
	}
	// A change b noticed two minutes ago is in a's read, which started a
	// minute ago; one noticed 30 seconds ago is not.
	if got := claim("b", start.Add(time.Minute), AWSUnitClaimRequest{Every: 10 * time.Minute, Changed: 2 * time.Minute}); got.Granted {
		t.Fatalf("a change read by a's whole read was claimed again: %+v", got)
	}
	if got := claim("b", start.Add(time.Minute), AWSUnitClaimRequest{Every: 10 * time.Minute, Changed: 30 * time.Second}); !got.Granted {
		t.Fatalf("a change noticed after a's read started: %+v, want granted", got)
	}
	release("b", start.Add(2*time.Minute), false, "")
	if got := claim("a", start.Add(9*time.Minute), every); got.Granted || got.ReadAge != 9*time.Minute {
		t.Fatalf("a named re-read moved the whole read, or the interval is short: %+v", got)
	}
	if got := claim("a", start.Add(10*time.Minute), every); !got.Granted {
		t.Fatalf("the interval after the last whole read: %+v, want granted", got)
	}

	// Replica a stops holding the claim. b waits for the lease, then takes
	// it; a's late release leaves b's claim and the read time alone.
	if got := claim("b", start.Add(10*time.Minute+119*time.Second), AWSUnitClaimRequest{Force: true}); got.Granted || !got.Held {
		t.Fatalf("before a's lease ends: %+v, want held", got)
	}
	if got := claim("b", start.Add(12*time.Minute), AWSUnitClaimRequest{Force: true}); !got.Granted {
		t.Fatalf("after a's lease ended: %+v, want granted", got)
	}
	release("a", start.Add(12*time.Minute), true, `{"calls":99}`)
	if got := claim("c", start.Add(12*time.Minute+time.Second), AWSUnitClaimRequest{Force: true}); got.Granted || !got.Held {
		t.Fatalf("a's late release ended b's claim: %+v", got)
	}
	// b renews: its lease runs two minutes from the renewal. a's renewal
	// of the claim it lost renews nothing.
	renew := func(holder string, at time.Time) int64 {
		t.Helper()
		renewed, err := p.RenewAWSUnitClaims(ctx, scope, AWSUnitClaimRenew{Account: account, Holder: holder, Lease: 2 * time.Minute, At: at,
			Units: []AWSUnitKey{{Region: region, Service: service}}})
		if err != nil {
			t.Fatal(err)
		}
		return renewed
	}
	if got := renew("b", start.Add(13*time.Minute)); got != 1 {
		t.Fatalf("b renewed %d claims, want 1", got)
	}
	if got := renew("a", start.Add(13*time.Minute)); got != 0 {
		t.Fatalf("a renewed %d claims it lost, want 0", got)
	}
	if got := claim("c", start.Add(14*time.Minute+time.Second), AWSUnitClaimRequest{Force: true}); got.Granted {
		t.Fatalf("b's renewed claim was taken: %+v", got)
	}
	release("b", start.Add(14*time.Minute+30*time.Second), true, `{"calls":14}`)

	records, err := p.AWSUnitClaimStates(ctx, scope, AWSUnitClaimQuery{Account: account, At: start.Add(15 * time.Minute)})
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %+v, %v", records, err)
	}
	record := records[0]
	// b's whole read started when it took the claim, at 12 minutes.
	if !record.Read || record.ReadAge != 3*time.Minute || record.StateAge != 30*time.Second || !strings.Contains(string(record.State), `"calls": 14`) && !strings.Contains(string(record.State), `"calls":14`) {
		t.Fatalf("record = read %v age %s state %s age %s; want read 3m ago, b's state 30s ago", record.Read, record.ReadAge, record.State, record.StateAge)
	}
	// A purge removes the account's claims.
	mustDo(t, p.PurgeAWSAccount(ctx, scope, account, ""))
	if records, err := p.AWSUnitClaimStates(ctx, scope, AWSUnitClaimQuery{Account: account, At: start.Add(15 * time.Minute)}); err != nil || len(records) != 0 {
		t.Fatalf("after a purge: %+v, %v", records, err)
	}
}

// Replicas claiming one due unit at the same moment, each on its own
// connections: exactly one gets it.
func TestAWSUnitClaimsConcurrentClaimsGrantOneOnPostgres(t *testing.T) {
	p := tablesPostgres(t)
	ctx := context.Background()
	scope := claimsOrg()
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	const replicas = 8
	for round := range 5 {
		var wg sync.WaitGroup
		var mu sync.Mutex
		granted := 0
		start := make(chan struct{})
		for replica := range replicas {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				results, err := p.ClaimAWSUnits(ctx, scope, AWSUnitClaim{Account: "111122223333", Holder: "replica-" + strconv.Itoa(replica), Lease: time.Minute, At: at,
					Units: []AWSUnitClaimRequest{{Region: "us-east-1", Service: "ec2", Every: time.Hour}, {Region: "us-east-1", Service: "rds", Every: time.Hour}}})
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				for _, result := range results {
					if result.Granted {
						granted++
					}
				}
			}()
		}
		close(start)
		wg.Wait()
		if granted != 2 {
			t.Fatalf("round %d: %d claims granted over two units, want one each", round, granted)
		}
		at = at.Add(2 * time.Hour)
	}
}

// A failed attempt is not the unit's read. Its failure is kept in the
// unit's row, not by a replica: after one failure the replica that failed
// waits for the retry time while any other may claim a yield after the
// failure, and a change re-read is granted at once, to the replica that
// failed only after the yield; after two in a row every replica waits for
// the retry time, and for a change the yield after the last failure, while
// none of them is sick; a replica whose last pass did not fail claims the
// yield after the last failure. A committed whole read clears the streak. A change the failed read did not commit is
// shared, until a whole read that started after it commits.
func TestAWSUnitClaimsAfterAFailedAttemptOnPostgres(t *testing.T) {
	p := tablesPostgres(t)
	ctx := context.Background()
	scope := claimsOrg()
	const account, region, service = "111122223333", "us-east-1", "ec2"
	const yield = 20 * time.Second
	start := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	claim := func(holder string, at time.Time, request AWSUnitClaimRequest) AWSUnitClaimResult {
		t.Helper()
		request.Region, request.Service = region, service
		results, err := p.ClaimAWSUnits(ctx, scope, AWSUnitClaim{Account: account, Holder: holder, Lease: 2 * time.Minute, At: at, Yield: yield,
			Units: []AWSUnitClaimRequest{request}})
		if err != nil || len(results) != 1 {
			t.Fatalf("claim by %s at %s: %+v, %v", holder, at.Sub(start), results, err)
		}
		return results[0]
	}
	release := func(holder string, at time.Time, unit AWSUnitReleased) {
		t.Helper()
		unit.Region, unit.Service = region, service
		// Each release ends a pass the replica marked running.
		mustDo(t, p.SeeAWSClaimHolder(ctx, scope, AWSClaimHolderSeen{Account: account, Holder: holder, At: at, Pass: true}))
		if err := p.ReleaseAWSUnitClaims(ctx, scope, AWSUnitClaimRelease{Account: account, Holder: holder, At: at, Units: []AWSUnitReleased{unit}}); err != nil {
			t.Fatal(err)
		}
	}
	record := func(at time.Time) AWSUnitClaimState {
		t.Helper()
		records, err := p.AWSUnitClaimStates(ctx, scope, AWSUnitClaimQuery{Account: account, At: at})
		if err != nil || len(records) != 1 {
			t.Fatalf("records = %+v, %v", records, err)
		}
		return records[0]
	}
	every := AWSUnitClaimRequest{Every: 10 * time.Minute}
	changed := func(ago time.Duration) AWSUnitClaimRequest {
		return AWSUnitClaimRequest{Every: 10 * time.Minute, Changed: ago}
	}
	at := func(offset time.Duration) time.Time { return start.Add(offset) }

	if got := claim("a", start, every); !got.Granted {
		t.Fatalf("first claim: %+v", got)
	}
	release("a", at(time.Minute), AWSUnitReleased{Read: true})
	// At 10 minutes b's whole attempt fails, with a change b noticed at 9
	// minutes that its read was to fetch.
	if got := claim("b", at(10*time.Minute), every); !got.Granted {
		t.Fatalf("due on the interval: %+v", got)
	}
	release("b", at(11*time.Minute), AWSUnitReleased{RetryAfter: 15 * time.Minute, ChangedAgo: 2 * time.Minute})
	got := record(at(12 * time.Minute))
	if !got.Read || got.ReadAge != 12*time.Minute {
		t.Fatalf("after b's failed attempt the read is %v %s ago; want a's committed read, 12m ago", got.Read, got.ReadAge)
	}
	if !got.Retry || got.RetryIn != 14*time.Minute {
		t.Fatalf("after b's failed attempt: retry %v in %s; want in 14m", got.Retry, got.RetryIn)
	}
	if want := (AWSUnitFailure{Streak: 1, By: "b", Age: time.Minute}); got.Failure != want {
		t.Fatalf("after b's failed attempt the failure is %+v; want %+v", got.Failure, want)
	}
	if !got.Changed || got.ChangedAge != 3*time.Minute {
		t.Fatalf("the change b's failed read was to fetch: changed %v %s ago; want 3m ago", got.Changed, got.ChangedAge)
	}
	// One failure: b, which failed, waits for the retry time on the
	// interval, and the yield for a change.
	if got := claim("b", at(12*time.Minute), every); got.Granted || !got.Retry || got.Failure.Streak != 1 || got.Failure.By != "b" {
		t.Fatalf("b's claim after its own failure, before the retry time: %+v; want refused, its failure reported", got)
	}
	if got := claim("b", at(11*time.Minute+10*time.Second), changed(2*time.Minute+10*time.Second)); got.Granted {
		t.Fatalf("b's change re-read within the yield after its own failure: %+v; want refused", got)
	}
	// Any other replica may claim once the yield after the failure has
	// passed, long before the retry time, and a change re-read at once.
	if got := claim("a", at(11*time.Minute+10*time.Second), every); got.Granted {
		t.Fatalf("a's claim within the yield after b's failure: %+v; want refused", got)
	}
	if got := claim("a", at(11*time.Minute+10*time.Second), changed(2*time.Minute+10*time.Second)); !got.Granted {
		t.Fatalf("a's change re-read within the yield after b's failure: %+v; want granted", got)
	}
	// a's lease runs out without a release; b may then re-read the change.
	if got := claim("b", at(13*time.Minute+20*time.Second), changed(4*time.Minute+20*time.Second)); !got.Granted {
		t.Fatalf("b's change re-read after the yield after its own failure: %+v; want granted", got)
	}
	release("b", at(13*time.Minute+20*time.Second), AWSUnitReleased{})
	if got := claim("a", at(14*time.Minute), every); !got.Granted {
		t.Fatalf("a's claim a yield after b's one failure: %+v; want granted", got)
	}
	// a's attempt fails too: two in a row, and now every replica waits.
	release("a", at(14*time.Minute), AWSUnitReleased{RetryAfter: 10 * time.Minute})
	if got := record(at(15 * time.Minute)); got.Failure.Streak != 2 || got.Failure.By != "a" || got.RetryIn != 9*time.Minute {
		t.Fatalf("after a second failed attempt: %+v; want streak 2 by a, retry in 9m", got)
	}
	for _, holder := range []string{"a", "b", "c"} {
		if got := claim(holder, at(14*time.Minute+10*time.Second), changed(5*time.Minute+10*time.Second)); got.Granted {
			t.Fatalf("%s's change re-read within the yield after the second failure: %+v; want refused", holder, got)
		}
		if got := claim(holder, at(14*time.Minute+10*time.Second), every); got.Granted {
			t.Fatalf("%s's claim within the yield after the second failure: %+v; want refused", holder, got)
		}
	}
	// a and b each failed their last pass: they wait for the retry time.
	// c has no failed pass: it claims a yield after the last failure.
	for _, holder := range []string{"a", "b"} {
		if got := claim(holder, at(15*time.Minute), every); got.Granted {
			t.Fatalf("%s's claim after its own failed pass, two failures in a row, before the retry time: %+v; want refused", holder, got)
		}
	}
	if got := claim("c", at(15*time.Minute), every); !got.Granted {
		t.Fatalf("c's claim with no failed pass, a yield after the second failure: %+v; want granted", got)
	}
	release("c", at(15*time.Minute), AWSUnitReleased{})
	// Neither replica is sick: a yield after the last failure the change
	// is re-read, by the replica that failed last too.
	if got := claim("a", at(15*time.Minute), changed(6*time.Minute)); !got.Granted {
		t.Fatalf("a's re-read of the change a yield after its own failure: %+v; want granted", got)
	}
	release("a", at(15*time.Minute), AWSUnitReleased{})
	if got := claim("b", at(15*time.Minute), changed(10*time.Second)); !got.Granted {
		t.Fatalf("a change noticed after the last failure, two failures in a row: %+v; want granted", got)
	}
	// b's whole read commits: the streak, the retry and the change it
	// covers are cleared.
	release("b", at(15*time.Minute+30*time.Second), AWSUnitReleased{Read: true})
	got = record(at(16 * time.Minute))
	if got.Retry || got.Changed || got.Failure != (AWSUnitFailure{}) || got.ReadAge != time.Minute {
		t.Fatalf("after b's committed whole read: %+v; want no retry, no failure, no change pending, read 1m ago", got)
	}
	// A change noticed before that read is refused: the read covers it.
	if got := claim("a", at(17*time.Minute), changed(3*time.Minute)); got.Granted {
		t.Fatalf("a change b's committed read covers: %+v; want refused", got)
	}

	// After one failure, the replica that failed waits the yield before a
	// change noticed since, so a healthy replica gets it first.
	if got := claim("b", at(30*time.Minute), every); !got.Granted {
		t.Fatalf("on the interval: %+v", got)
	}
	release("b", at(30*time.Minute), AWSUnitReleased{RetryAfter: 5 * time.Minute})
	if got := claim("b", at(30*time.Minute+10*time.Second), changed(5*time.Second)); got.Granted {
		t.Fatalf("b's claim of a change it noticed after its one failure, within the yield: %+v; want refused", got)
	}
	if got := claim("a", at(30*time.Minute+10*time.Second), changed(5*time.Second)); !got.Granted {
		t.Fatalf("a's claim of a change noticed after b's one failure: %+v; want granted at once", got)
	}
	// a's lease runs out without a release; b may then read the change.
	if got := claim("b", at(30*time.Minute+10*time.Second+2*time.Minute), changed(2*time.Minute+5*time.Second)); !got.Granted {
		t.Fatalf("b's claim of a change it noticed after its one failure, after the yield: %+v; want granted", got)
	}
	// A re-read of named resources that commits leaves the failure as it
	// is, the retry time included; the whole read stays where it was.
	release("b", at(32*time.Minute+30*time.Second), AWSUnitReleased{Committed: true})
	if got := record(at(33 * time.Minute)); !got.Retry || got.RetryIn != 2*time.Minute || got.Failure.Streak != 1 || got.Failure.By != "b" || got.ReadAge != 18*time.Minute {
		t.Fatalf("after b's committed named re-read: %+v; want b's one failure kept, retry in 2m, the whole read 18m ago", got)
	}
	// So does another replica's: b still waits for its retry time.
	if got := claim("a", at(33*time.Minute), changed(10*time.Second)); !got.Granted {
		t.Fatalf("a's change re-read after b's one failure: %+v; want granted", got)
	}
	release("a", at(33*time.Minute+10*time.Second), AWSUnitReleased{Committed: true})
	if got := record(at(33*time.Minute + 20*time.Second)); !got.Retry || got.Failure.Streak != 1 || got.Failure.By != "b" {
		t.Fatalf("after a's committed named re-read: %+v; want b's one failure and its retry kept", got)
	}
	if got := claim("b", at(33*time.Minute+20*time.Second), every); got.Granted {
		t.Fatalf("b's claim after a's committed named re-read, before b's retry time: %+v; want refused", got)
	}
	if got := claim("b", at(35*time.Minute), every); !got.Granted {
		t.Fatalf("b's claim at its retry time: %+v; want granted", got)
	}
	release("b", at(35*time.Minute), AWSUnitReleased{})
	// A replica that waits to retry shares a change it noticed, without a
	// claim; every replica then takes the unit as changed.
	if err := p.MarkAWSUnitsChanged(ctx, scope, AWSUnitChangeMark{Account: account, At: at(37 * time.Minute),
		Units: []AWSUnitChanged{{Region: region, Service: service, ChangedAgo: time.Minute}}}); err != nil {
		t.Fatal(err)
	}
	if got := record(at(38 * time.Minute)); !got.Changed || got.ChangedAge != 2*time.Minute {
		t.Fatalf("after a shared change: %+v; want changed 2m ago", got)
	}
}

// A claim for an account or Region purged since the asker read the
// account's epoch is refused and leaves no row the purge would have to
// find. So is a claim on the epoch read after the purge while the account
// holds no data: the purge of a removed account would never see its row.
// Once the account's units are stored again the claim is granted.
func TestAWSUnitClaimsRefusedAfterAPurgeOnPostgres(t *testing.T) {
	p := tablesPostgres(t)
	ctx := context.Background()
	scope := claimsOrg()
	const account = "111122223333"
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	for _, region := range []string{"", "eu-west-1"} {
		epoch, err := p.AWSAccountEpoch(ctx, scope, account)
		if err != nil {
			t.Fatal(err)
		}
		mustDo(t, p.PurgeAWSAccount(ctx, scope, account, region))
		_, err = p.ClaimAWSUnits(ctx, scope, AWSUnitClaim{Account: account, Holder: "late", Lease: time.Minute, At: at, Guard: &epoch,
			Units: []AWSUnitClaimRequest{{Region: "eu-west-1", Service: "ec2", Every: time.Hour}}})
		if !errors.Is(err, ErrAWSInventoryFenced) {
			t.Fatalf("a claim after a purge of %q: %v; want refused as fenced", region, err)
		}
		if records, err := p.AWSUnitClaimStates(ctx, scope, AWSUnitClaimQuery{Account: account, At: at}); err != nil || len(records) != 0 {
			t.Fatalf("after the refused claim: %+v, %v", records, err)
		}
		var rows int
		if err := p.db.QueryRowContext(ctx, `SELECT count(*) FROM aws_unit_claims WHERE org_id = $1 AND account = $2`, scope.Write, account).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 0 {
			t.Fatalf("a refused claim after a purge of %q left %d rows", region, rows)
		}
		epoch, err = p.AWSAccountEpoch(ctx, scope, account)
		if err != nil {
			t.Fatal(err)
		}
		claim := AWSUnitClaim{Account: account, Holder: "next", Lease: time.Minute, At: at, Guard: &epoch,
			Units: []AWSUnitClaimRequest{{Region: "eu-west-1", Service: "ec2", Every: time.Hour}}}
		for _, guarded := range []bool{true, false} {
			attempt := claim
			if !guarded {
				attempt.Guard = nil
			}
			if _, err := p.ClaimAWSUnits(ctx, scope, attempt); !errors.Is(err, ErrAWSAccountNotStored) {
				t.Fatalf("a claim (guarded %v) on the epoch after a purge of %q, with nothing stored since: %v; want refused as not stored", guarded, region, err)
			}
			if err := p.db.QueryRowContext(ctx, `SELECT count(*) FROM aws_unit_claims WHERE org_id = $1 AND account = $2`, scope.Write, account).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if rows != 0 {
				t.Fatalf("a claim for an account not stored since a purge of %q left %d rows", region, rows)
			}
		}
		// Stored again (connected again), the account is claimed.
		mustDo(t, p.RegisterAWSPending(ctx, scope, []AWSUnit{{Account: account, Region: "eu-west-1", Service: "ec2"}}, &epoch))
		results, err := p.ClaimAWSUnits(ctx, scope, claim)
		if err != nil || len(results) != 1 || !results[0].Granted {
			t.Fatalf("a claim on the current epoch: %+v, %v", results, err)
		}
		mustDo(t, p.PurgeAWSAccount(ctx, scope, account, ""))
	}
}

// A renewal and a claim over the same units, each given them in its own
// order, never wait on each other in a cycle: every statement locks the
// units in one sorted order.
func TestAWSUnitClaimsRenewAndClaimNeverDeadlockOnPostgres(t *testing.T) {
	p := tablesPostgres(t)
	// Statements caught in a cycle of locks wait until this hang guard
	// ends them; a passing run takes about a second.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	scope := claimsOrg()
	const account = "111122223333"
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	services := []string{"ec2", "ecs", "eks", "elbv2", "iam", "lambda", "rds", "s3"}
	var forward, backward []AWSUnitClaimRequest
	var keys []AWSUnitKey
	for _, service := range services {
		forward = append(forward, AWSUnitClaimRequest{Region: "us-east-1", Service: service, Every: time.Hour})
		keys = append(keys, AWSUnitKey{Region: "us-east-1", Service: service})
	}
	for index := len(forward) - 1; index >= 0; index-- {
		backward = append(backward, forward[index])
	}
	slices.Reverse(keys)
	results, err := p.ClaimAWSUnits(ctx, scope, AWSUnitClaim{Account: account, Holder: "holder", Lease: time.Hour, At: at, Units: forward})
	if err != nil || len(results) != len(services) {
		t.Fatalf("first claim: %+v, %v", results, err)
	}
	const rounds = 150
	var wg sync.WaitGroup
	errs := make(chan error, 3*rounds)
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range rounds {
			if _, err := p.RenewAWSUnitClaims(ctx, scope, AWSUnitClaimRenew{Account: account, Holder: "holder", Lease: time.Hour, At: at, Units: keys}); err != nil {
				errs <- err
				return
			}
		}
	}()
	for _, units := range [][]AWSUnitClaimRequest{forward, backward} {
		go func() {
			defer wg.Done()
			for range rounds {
				if _, err := p.ClaimAWSUnits(ctx, scope, AWSUnitClaim{Account: account, Holder: "other", Lease: time.Hour, At: at, Units: units}); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a renewal and claims over the same units: %v", err)
	}
}

// claimHolders is one test's view of the replicas' health rows of an
// account: each holder's run of failed passes.
func claimHolders(t *testing.T, p *postgresProvider, scope tenancy.OrgScope, account string) map[string]int {
	t.Helper()
	rows, err := p.db.QueryContext(context.Background(), `SELECT holder, fail_run FROM aws_claim_holders WHERE org_id = $1 AND account = $2`, scope.Write, account)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var holder string
		var run int
		if err := rows.Scan(&holder, &run); err != nil {
			t.Fatal(err)
		}
		out[holder] = run
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A replica's health on an account counts its passes, not its attempts: a
// pass whose attempts all fail adds one to its run, however many units
// failed, and a pass with a committed whole read clears it. The change feed
// and a poll another replica made leave it alone. From two failed passes in
// a row the replica is sick: while a replica seen within Live is not sick,
// the sick one claims nothing but one recovery probe per ProbeEvery,
// never on a unit whose outcome says nothing of its reach, and its failed
// probe leaves the unit's failure record alone. A probe that commits
// heals it. With no running replica that is not sick, the sick one claims
// by the shared backoff.
func TestAWSUnitClaimsSickReplicaOnPostgres(t *testing.T) {
	p := tablesPostgres(t)
	ctx := context.Background()
	scope := claimsOrg()
	const account, region = "111122223333", "us-east-1"
	const yield, live, probeEvery = 20 * time.Second, 30 * time.Second, 5 * time.Minute
	start := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	at := func(offset time.Duration) time.Time { return start.Add(offset) }
	claim := func(holder string, offset time.Duration, requests ...AWSUnitClaimRequest) []AWSUnitClaimResult {
		t.Helper()
		for index := range requests {
			requests[index].Region = region
		}
		results, err := p.ClaimAWSUnits(ctx, scope, AWSUnitClaim{Account: account, Holder: holder, Lease: 2 * time.Minute, At: at(offset), Yield: yield,
			Live: live, ProbeEvery: probeEvery, Units: requests})
		if err != nil || len(results) != len(requests) {
			t.Fatalf("claim by %s at %s: %+v, %v", holder, offset, results, err)
		}
		return results
	}
	release := func(holder string, offset time.Duration, units ...AWSUnitReleased) {
		t.Helper()
		for index := range units {
			units[index].Region = region
		}
		if err := p.ReleaseAWSUnitClaims(ctx, scope, AWSUnitClaimRelease{Account: account, Holder: holder, At: at(offset), Units: units}); err != nil {
			t.Fatal(err)
		}
	}
	see := func(offset time.Duration, holders ...string) {
		t.Helper()
		for _, holder := range holders {
			mustDo(t, p.SeeAWSClaimHolder(ctx, scope, AWSClaimHolderSeen{Account: account, Holder: holder, At: at(offset), Pass: true}))
		}
	}
	record := func(service string, offset time.Duration) AWSUnitClaimState {
		t.Helper()
		records, err := p.AWSUnitClaimStates(ctx, scope, AWSUnitClaimQuery{Account: account, At: at(offset)})
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range records {
			if record.Service == service {
				return record
			}
		}
		return AWSUnitClaimState{Region: region, Service: service}
	}
	due := func(service string) AWSUnitClaimRequest {
		return AWSUnitClaimRequest{Service: service, Every: time.Hour}
	}
	failed := func(service string) AWSUnitReleased {
		return AWSUnitReleased{Service: service, RetryAfter: 4 * time.Minute}
	}
	mustDo(t, p.RegisterAWSPending(ctx, scope, []AWSUnit{{Account: account, Region: region, Service: "ec2"}}, nil))

	// Both replicas read every unit once.
	see(0, "a", "b")
	claim("a", 0, due("ec2"), due("elb"), due("rds"))
	release("a", 0, AWSUnitReleased{Service: "ec2", Read: true}, AWSUnitReleased{Service: "elb", Read: true}, AWSUnitReleased{Service: "rds", Read: true})
	// b's first failed pass: three units fail, and its run is one.
	see(time.Hour, "a", "b")
	for _, result := range claim("b", time.Hour, due("ec2"), due("elb"), due("rds")) {
		if !result.Granted || result.Probe {
			t.Fatalf("b's claim on its first failing pass: %+v; want granted, not a probe", result)
		}
	}
	release("b", time.Hour, failed("ec2"), failed("elb"))
	release("b", time.Hour, failed("rds"))
	if got := claimHolders(t, p, scope, account); got["b"] != 1 || got["a"] != 0 {
		t.Fatalf("after b's one failed pass of three units: %v; want b 1, a 0", got)
	}
	// The change feed and a poll another replica made do not heal it.
	release("b", time.Hour, AWSUnitReleased{Service: "cloudtrail", Read: true, KeepHealth: true})
	if got := claimHolders(t, p, scope, account); got["b"] != 1 {
		t.Fatalf("after b's read of the change feed: %v; want b still 1", got)
	}
	// One failed pass does not make it sick: it claims as before.
	see(time.Hour+10*time.Second, "a", "b")
	if got := claim("b", time.Hour+10*time.Second, AWSUnitClaimRequest{Service: "ec2", Force: true})[0]; !got.Granted || got.Probe {
		t.Fatalf("b's forced claim after one failed pass: %+v; want granted, not a probe", got)
	}
	release("b", time.Hour+10*time.Second, failed("ec2"))
	if got := claimHolders(t, p, scope, account); got["b"] != 2 {
		t.Fatalf("after b's second failed pass: %v; want b 2", got)
	}
	ec2 := record("ec2", time.Hour+20*time.Second)

	// b is sick and a, seen within Live, is not: b claims nothing, forced
	// or due, until ProbeEvery after its last failure.
	see(time.Hour+4*time.Minute, "a", "b")
	for _, result := range claim("b", time.Hour+4*time.Minute, AWSUnitClaimRequest{Service: "s3", Force: true}, due("iam")) {
		if result.Granted || result.Probe {
			t.Fatalf("sick b's claim beside a healthy a, within the probe wait: %+v; want refused", result)
		}
	}
	// At ProbeEvery one unit is its probe; the change feed never is.
	see(time.Hour+5*time.Minute+10*time.Second, "a", "b")
	results := claim("b", time.Hour+5*time.Minute+10*time.Second, AWSUnitClaimRequest{Service: "cloudtrail", Every: time.Hour, KeepHealth: true}, due("iam"), due("s3"))
	if results[0].Granted || !results[1].Granted || !results[1].Probe || results[2].Granted {
		t.Fatalf("sick b's claims at its probe time (change feed, iam, s3): %+v; want only iam, as a probe", results)
	}
	// The probe fails: b's run grows, the unit's record does not.
	release("b", time.Hour+5*time.Minute+10*time.Second, AWSUnitReleased{Service: "iam", RetryAfter: time.Millisecond, Probe: true})
	if got := claimHolders(t, p, scope, account); got["b"] != 3 {
		t.Fatalf("after b's failed probe: %v; want b 3", got)
	}
	if got := record("iam", time.Hour+5*time.Minute+20*time.Second); got.Retry || got.Failure.Streak != 0 {
		t.Fatalf("the unit of b's failed probe: %+v; want no retry, no streak", got)
	}
	if got := claim("a", time.Hour+5*time.Minute+20*time.Second, due("iam"))[0]; !got.Granted {
		t.Fatalf("a's claim on the unit b failed to probe: %+v; want granted", got)
	}
	release("a", time.Hour+5*time.Minute+20*time.Second, AWSUnitReleased{Service: "iam", Read: true})
	// The next probe is ProbeEvery after that one.
	see(time.Hour+9*time.Minute, "a", "b")
	if got := claim("b", time.Hour+9*time.Minute, due("s3"))[0]; got.Granted {
		t.Fatalf("sick b's claim within ProbeEvery after its last probe: %+v; want refused", got)
	}

	// a stops: once it was last seen more than Live ago every running
	// replica is sick, and b claims by the shared backoff: not before the
	// retry time, but for a change noticed after the last failure.
	see(time.Hour+9*time.Minute+40*time.Second, "b")
	if got := claim("b", time.Hour+9*time.Minute+40*time.Second, due("s3"))[0]; !got.Granted || got.Probe {
		t.Fatalf("sick b's claim with a gone: %+v; want granted, not a probe", got)
	}
	release("b", time.Hour+9*time.Minute+40*time.Second, failed("s3"))
	if got := claim("b", time.Hour+10*time.Minute, AWSUnitClaimRequest{Service: "s3", Every: time.Hour, Changed: 2 * time.Minute})[0]; got.Granted {
		t.Fatalf("sick b's re-read of a change older than the last failure, before the retry time: %+v; want refused", got)
	}
	if got := claim("b", time.Hour+10*time.Minute, AWSUnitClaimRequest{Service: "s3", Every: time.Hour, Changed: 5 * time.Second})[0]; !got.Granted {
		t.Fatalf("sick b's re-read of a change newer than the last failure: %+v; want granted", got)
	}
	release("b", time.Hour+10*time.Minute, AWSUnitReleased{Service: "s3", Committed: true})
	if got := claim("b", time.Hour+13*time.Minute+40*time.Second, due("s3"))[0]; !got.Granted {
		t.Fatalf("sick b's claim at the retry time with a gone: %+v; want granted", got)
	}
	release("b", time.Hour+13*time.Minute+40*time.Second, failed("s3"))
	if got := record("ec2", time.Hour+20*time.Second); got.Failure != ec2.Failure {
		t.Fatalf("ec2's failure moved: %+v; want %+v", got.Failure, ec2.Failure)
	}

	// a is back and healthy; b's probe commits a whole read, and b claims
	// as any healthy replica again.
	see(time.Hour+20*time.Minute, "a", "b")
	if got := claim("b", time.Hour+20*time.Minute, due("ecs"))[0]; !got.Granted || !got.Probe {
		t.Fatalf("sick b's probe: %+v; want granted as a probe", got)
	}
	release("b", time.Hour+20*time.Minute, AWSUnitReleased{Service: "ecs", Read: true})
	if got := claimHolders(t, p, scope, account); got["b"] != 0 {
		t.Fatalf("after b's probe committed: %v; want b 0", got)
	}
	see(time.Hour+20*time.Minute+10*time.Second, "a", "b")
	if got := claim("b", time.Hour+20*time.Minute+10*time.Second, AWSUnitClaimRequest{Service: "ecs", Force: true}, due("lambda")); !got[0].Granted || got[0].Probe || !got[1].Granted || got[1].Probe {
		t.Fatalf("healed b's claims: %+v; want both granted, not probes", got)
	}
}

// A replica's heartbeat keeps it running however long its pass takes, and
// does not start a pass: two failed attempts of one long pass, with
// heartbeats between them, count once toward its run of failed passes, and
// only the next pass's failure makes it sick. A replica that only beats is
// running, so a sick one beside it claims nothing but its probe; once its
// heartbeat stops it ages out within Live, and the sick one claims by the
// shared backoff.
func TestAWSClaimHoldersHeartbeatOnPostgres(t *testing.T) {
	p := tablesPostgres(t)
	ctx := context.Background()
	scope := claimsOrg()
	const account, region = "111122223333", "us-east-1"
	const live = 30 * time.Second
	start := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	at := func(offset time.Duration) time.Time { return start.Add(offset) }
	mark := func(offset time.Duration, holder string, pass bool) {
		t.Helper()
		mustDo(t, p.SeeAWSClaimHolder(ctx, scope, AWSClaimHolderSeen{Account: account, Holder: holder, At: at(offset), Pass: pass}))
	}
	claim := func(holder string, offset time.Duration, request AWSUnitClaimRequest) AWSUnitClaimResult {
		t.Helper()
		request.Region = region
		results, err := p.ClaimAWSUnits(ctx, scope, AWSUnitClaim{Account: account, Holder: holder, Lease: 2 * time.Minute, At: at(offset), Yield: 20 * time.Second,
			Live: live, ProbeEvery: 5 * time.Minute, Units: []AWSUnitClaimRequest{request}})
		if err != nil || len(results) != 1 {
			t.Fatalf("claim by %s at %s: %+v, %v", holder, offset, results, err)
		}
		return results[0]
	}
	fail := func(holder string, offset time.Duration, service string) {
		t.Helper()
		if !claim(holder, offset, AWSUnitClaimRequest{Service: service, Force: true}).Granted {
			t.Fatalf("%s's forced claim of %s at %s was refused", holder, service, offset)
		}
		mustDo(t, p.ReleaseAWSUnitClaims(ctx, scope, AWSUnitClaimRelease{Account: account, Holder: holder, At: at(offset),
			Units: []AWSUnitReleased{{Region: region, Service: service, RetryAfter: time.Minute}}}))
	}
	mustDo(t, p.RegisterAWSPending(ctx, scope, []AWSUnit{{Account: account, Region: region, Service: "ec2"}}, nil))

	// b's pass starts and fails twice, 40 s apart, with heartbeats between.
	mark(0, "a", true)
	mark(0, "b", true)
	fail("b", 5*time.Second, "ec2")
	for offset := 10 * time.Second; offset <= 40*time.Second; offset += 10 * time.Second {
		mark(offset, "a", false)
		mark(offset, "b", false)
	}
	fail("b", 45*time.Second, "elb")
	if got := claimHolders(t, p, scope, account); got["b"] != 1 {
		t.Fatalf("b's run after two failures of one pass with heartbeats between: %v; want 1", got)
	}
	// b's next pass fails: it is sick. a has only beaten since its pass
	// 50 s ago, and is still running: b claims nothing but its probe.
	mark(50*time.Second, "a", false)
	mark(50*time.Second, "b", true)
	fail("b", 55*time.Second, "rds")
	if got := claimHolders(t, p, scope, account); got["b"] != 2 {
		t.Fatalf("b's run after a failure of its second pass: %v; want 2", got)
	}
	mark(time.Minute, "a", false)
	if got := claim("b", time.Minute, AWSUnitClaimRequest{Service: "s3", Every: time.Hour}); got.Granted {
		t.Fatalf("sick b's claim beside a, which only beat since its pass: %+v; want refused", got)
	}
	// a stops beating: Live later it is not running, and b, the only
	// running replica, claims by the shared backoff.
	if got := claim("b", time.Minute+live, AWSUnitClaimRequest{Service: "s3", Every: time.Hour}); got.Granted {
		t.Fatalf("sick b's claim Live after a's last heartbeat: %+v; want refused", got)
	}
	if got := claim("b", time.Minute+live+time.Second, AWSUnitClaimRequest{Service: "s3", Every: time.Hour}); !got.Granted || got.Probe {
		t.Fatalf("sick b's claim once a stopped beating: %+v; want granted, not a probe", got)
	}
}

// A replica not seen for an hour is forgotten by the next write of any
// replica of the org, and a purge of the account or one of its Regions
// starts every replica's health afresh, in that org only. A replica's
// pass of an account purged since, with no data, leaves no row.
func TestAWSClaimHoldersForgottenAndPurgedOnPostgres(t *testing.T) {
	p := tablesPostgres(t)
	ctx := context.Background()
	scope, other := claimsOrg(), tenancy.NewOrgScope("claims-other-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	const account, region = "111122223333", "us-east-1"
	start := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	see := func(scope tenancy.OrgScope, holder string, at time.Time) {
		t.Helper()
		mustDo(t, p.SeeAWSClaimHolder(ctx, scope, AWSClaimHolderSeen{Account: account, Holder: holder, At: at}))
	}
	for _, org := range []tenancy.OrgScope{scope, other} {
		mustDo(t, p.RegisterAWSPending(ctx, org, []AWSUnit{{Account: account, Region: region, Service: "ec2"}}, nil))
	}
	see(scope, "gone", start)
	see(scope, "running", start.Add(30*time.Minute))
	see(other, "elsewhere", start)
	if got := claimHolders(t, p, scope, account); len(got) != 2 {
		t.Fatalf("replicas after two passes: %v; want gone and running", got)
	}
	see(scope, "running", start.Add(time.Hour+time.Second))
	if got := claimHolders(t, p, scope, account); len(got) != 1 || len(claimHolders(t, p, other, account)) != 1 {
		t.Fatalf("replicas once gone was not seen for an hour: %v, other org %v; want running only, the other org's kept", got, claimHolders(t, p, other, account))
	}
	mustDo(t, p.PurgeAWSAccount(ctx, scope, account, region))
	if got := claimHolders(t, p, scope, account); len(got) != 0 {
		t.Fatalf("replicas after a purge of a Region: %v; want none", got)
	}
	if got := claimHolders(t, p, other, account); len(got) != 1 {
		t.Fatalf("the other org's replicas after this org's purge: %v; want kept", got)
	}
	mustDo(t, p.PurgeAWSAccount(ctx, scope, account, ""))
	see(scope, "after", start.Add(2*time.Hour))
	if got := claimHolders(t, p, scope, account); len(got) != 0 {
		t.Fatalf("a pass of an account purged since, with no data: %v; want no row", got)
	}
	mustDo(t, p.PurgeAWSAccount(ctx, other, account, ""))
	if got := claimHolders(t, p, other, account); len(got) != 0 {
		t.Fatalf("replicas after a purge of the account: %v; want none", got)
	}
}

// A heartbeat that has checked its account, and is still writing when a
// purge of that account starts, leaves no replica row behind: the purge
// waits for the heartbeat and then deletes its row. A test transaction
// holds the row of a replica of another account, not seen for two hours,
// that the heartbeat forgets first, which stops the heartbeat after its
// account check and before its own row is written.
func TestAWSClaimHolderHeartbeatRacingAPurgeLeavesNoRowOnPostgres(t *testing.T) {
	p := tablesPostgres(t)
	watch := newLockWatch(t)
	ctx := t.Context()
	scope := claimsOrg()
	const account, other, region = "111122223333", "444455556666", "us-east-1"
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	mustDo(t, p.RegisterAWSPending(ctx, scope, []AWSUnit{{Account: account, Region: region, Service: "ec2"}, {Account: other, Region: region, Service: "ec2"}}, nil))
	mustDo(t, p.SeeAWSClaimHolder(ctx, scope, AWSClaimHolderSeen{Account: other, Holder: "stale", At: at.Add(-2 * time.Hour)}))
	t.Cleanup(func() {
		for _, purged := range []string{account, other} {
			_ = p.PurgeAWSAccount(context.Background(), scope, purged, "")
		}
	})
	hold, holdPID := watch.hold(t)
	if _, err := hold.ExecContext(ctx, `SELECT 1 FROM aws_claim_holders WHERE org_id = $1 AND account = $2 FOR UPDATE`, scope.Write, other); err != nil {
		t.Fatal(err)
	}

	beat := make(chan error, 1)
	go func() {
		beat <- p.SeeAWSClaimHolder(ctx, scope, AWSClaimHolderSeen{Account: account, Holder: "racer", At: at})
	}()
	eventually(t, "the heartbeat to wait on the stale replica's row the test holds", func() bool {
		return watch.waiting(t, holdPID, false) > 0
	})
	purged := make(chan error, 1)
	go func() { purged <- p.PurgeAWSAccount(ctx, scope, account, "") }()
	// The purge either waits on the heartbeat or, if the heartbeat holds
	// nothing of the account, commits at once.
	var purgeErr error
	purgeDone := false
	eventually(t, "the purge to wait on the heartbeat or finish", func() bool {
		select {
		case purgeErr = <-purged:
			purgeDone = true
			return true
		default:
		}
		return watch.waiting(t, holdPID, true) > 0
	})
	if err := hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := waitFor(t, beat, "the heartbeat to finish once the stale row was let go"); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if !purgeDone {
		purgeErr = waitFor(t, purged, "the purge to finish once the heartbeat committed")
	}
	if purgeErr != nil {
		t.Fatalf("purge: %v", purgeErr)
	}
	if got := claimHolders(t, p, scope, account); len(got) != 0 {
		t.Fatalf("replica rows of the account after a purge that raced a heartbeat: %v; want none", got)
	}
}
