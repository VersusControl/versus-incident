package collect

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// These tests run two collectors, each on its own Postgres provider (its own
// connection pool, as two replicas have), against one database. They prove
// the CloudTrail pair lock is a real cross-session lock: the replica without
// it neither calls LookupEvents nor writes the pair's state, and a session
// the server ends no longer counts as holding it. They skip unless
// TEST_POSTGRES_DSN names an isolated database (harness.sh pgtest).

// replicaOrg is an organization of one test's own, so its rows and its
// lock keys never meet another test's, or another package's run on the
// same database, and it starts from no data without emptying shared
// tables.
func replicaOrg() tenancy.OrgScope {
	return tenancy.NewOrgScope("collect-" + strconv.FormatInt(time.Now().UnixNano(), 36))
}

func postgresReplicaProvider(t *testing.T) storage.Provider {
	t.Helper()
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	return provider
}

// inFlight tracks LookupEvents requests in flight across every replica.
// The global stream and the us-east-1 pair both read CloudTrail in
// us-east-1, so they share one AWS rate bucket; most is the highest number
// in flight at once.
//
// A round arms it: the first LookupEvents of the round is then held until
// the polls have overlapped in time, either because a replica's sync
// returned while the request was held or because a second request entered.
// So the replica holding the pair is always mid-request while the other one
// polls, without a timed delay.
type inFlight struct {
	mu      sync.Mutex
	current int
	most    int
	release chan struct{}
}

// arm starts a round: the next LookupEvents waits for open.
func (f *inFlight) arm() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.release = make(chan struct{})
}

// open lets held requests of the round go on; it is safe to call twice.
func (f *inFlight) open() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.openLocked()
}

func (f *inFlight) openLocked() {
	if f.release == nil {
		return
	}
	select {
	case <-f.release:
	default:
		close(f.release)
	}
}

// enter counts one request in flight and returns what it must wait for. A
// second request in flight at once is the overlap the round looks for, so
// it opens the round.
func (f *inFlight) enter() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current++
	f.most = max(f.most, f.current)
	if f.current > 1 {
		f.openLocked()
	}
	return f.release
}

func (f *inFlight) leave() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current--
}

func (f *inFlight) peak() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.most
}

// lookupCounter counts the LookupEvents requests one replica sends and,
// with a shared tracker, holds them as the round asks, so two replicas'
// polls overlap in time.
type lookupCounter struct {
	next    http.RoundTripper
	shared  *inFlight
	lookups atomic.Int64
}

func (counter *lookupCounter) RoundTrip(request *http.Request) (*http.Response, error) {
	if strings.HasSuffix(request.Header.Get("X-Amz-Target"), ".LookupEvents") {
		counter.lookups.Add(1)
		if counter.shared != nil {
			hold := counter.shared.enter()
			defer counter.shared.leave()
			if hold != nil {
				<-hold
			}
		}
	}
	return counter.next.RoundTrip(request)
}

type pgReplica struct {
	provider  storage.Provider
	store     *snapshot.Store
	collector *Collector
	counter   *lookupCounter
}

func newPGReplica(t *testing.T, fake *fakeaws.Server, shared *inFlight, scope tenancy.OrgScope) *pgReplica {
	t.Helper()
	provider := postgresReplicaProvider(t)
	store := snapshot.New(provider, scope)
	counter := &lookupCounter{next: fake.HTTPClient().Transport, shared: shared}
	collector := New(store, limit.NewManager(1000), WithHTTPClient(&http.Client{Transport: counter}), WithSleep(noSleep), WithRetries(0))
	return &pgReplica{provider: provider, store: store, collector: collector, counter: counter}
}

func outcomeOf(t *testing.T, report Report, region string) Outcome {
	t.Helper()
	for _, unit := range report.Units {
		if unit.Unit.Region == region && unit.Unit.Service == snapshot.ChangeService {
			return unit.Outcome
		}
	}
	t.Fatalf("no change unit for %s in %+v", region, report.Units)
	return ""
}

// One replica holds the us-east-1 pair: the other skips that pair and the
// account's global stream (which reads us-east-1 CloudTrail too, so it
// shares the lock), sends no LookupEvents and writes nothing for either.
// Once released, the other replica polls both. When the database ends the
// holder's session, the holder no longer counts as holding the lock and the
// other replica can take it.
func TestPostgresPairLockSkipsTheOtherReplica(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	scope := replicaOrg()
	holder := newPGReplica(t, fake, nil, scope)
	other := newPGReplica(t, fake, nil, scope)
	ctx := context.Background()

	unlock, acquired, err := holder.store.LockChangePair(ctx, productionAccount, testRegion)
	if err != nil || !acquired {
		t.Fatalf("holder lock = %v, %v", acquired, err)
	}
	if again, got, err := other.store.LockChangePair(ctx, productionAccount, testRegion); err != nil || got {
		if again != nil {
			again()
		}
		t.Fatalf("second replica took a held pair lock: acquired=%v err=%v", got, err)
	}
	if !holder.store.ChangePairLockHeld(ctx, productionAccount, testRegion) {
		t.Fatal("holder does not see its own lock")
	}
	if other.store.ChangePairLockHeld(ctx, productionAccount, testRegion) {
		t.Fatal("non-holder reports the lock as held")
	}

	report, err := other.collector.Sync(ctx, target(productionAccount), KindChanges)
	if err != nil {
		t.Fatal(err)
	}
	if got := outcomeOf(t, report, testRegion); got != OutcomeSkipped {
		t.Fatalf("held us-east-1 pair outcome = %s, want skipped", got)
	}
	if got := outcomeOf(t, report, model.GlobalRegion); got != OutcomeSkipped {
		t.Fatalf("global stream outcome = %s while us-east-1 is held, want skipped (same CloudTrail rate)", got)
	}
	checkpoint, err := other.store.Checkpoint(productionAccount, testRegion)
	if err != nil {
		t.Fatal(err)
	}
	if !checkpoint.LastAttemptAt.IsZero() || len(checkpoint.Covered) != 0 {
		t.Fatalf("replica without the lock wrote the pair's state: %+v", checkpoint)
	}
	globalLookups := other.counter.lookups.Load()
	if globalLookups != 0 {
		t.Fatalf("replica without the lock sent %d LookupEvents", globalLookups)
	}

	unlock()
	report, err = other.collector.Sync(ctx, target(productionAccount), KindChanges)
	if err != nil {
		t.Fatal(err)
	}
	if got := outcomeOf(t, report, testRegion); got != OutcomeCommitted {
		t.Fatalf("released us-east-1 pair outcome = %s, want committed", got)
	}
	// The us-east-1 poll read the global stream too.
	if global, err := holder.store.Checkpoint(productionAccount, model.GlobalRegion); err != nil || len(global.Covered) == 0 {
		t.Fatalf("global stream after the us-east-1 poll = %+v, %v; want covered", global, err)
	}
	if other.counter.lookups.Load() <= globalLookups {
		t.Fatal("the released pair sent no LookupEvents")
	}
	checkpoint, err = holder.store.Checkpoint(productionAccount, testRegion)
	if err != nil || len(checkpoint.Covered) == 0 || checkpoint.LastAttemptAt.IsZero() {
		t.Fatalf("pair state after the poll, read by the other replica = %+v, %v", checkpoint, err)
	}

	// The server ends the holder's session: the lock is gone with it.
	unlock, acquired, err = holder.store.LockChangePair(ctx, productionAccount, testRegion)
	if err != nil || !acquired {
		t.Fatalf("holder relock = %v, %v", acquired, err)
	}
	defer unlock()
	admin, err := sql.Open("pgx", os.Getenv("TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	// Only the session holding this test's pair lock, in this database,
	// is ended: never another test's or another package's.
	key := holder.store.ChangeLockKey(productionAccount, testRegion)
	var ended int
	if err := admin.QueryRow(`SELECT COUNT(*) FROM (SELECT pg_terminate_backend(l.pid) FROM pg_locks l
 JOIN pg_database d ON d.oid = l.database
 WHERE l.locktype = 'advisory' AND l.granted AND d.datname = current_database() AND l.objsubid = 1
 AND l.classid::bigint = ($1::bigint >> 32) AND l.objid::bigint = ($1::bigint & 4294967295) AND l.pid <> pg_backend_pid()) ended`, key).Scan(&ended); err != nil {
		t.Fatal(err)
	}
	if ended != 1 {
		t.Fatalf("ended %d sessions holding the pair lock; want exactly the holder's", ended)
	}
	eventually(t, "the holder to stop reporting the lock after its session ended", func() bool {
		return !holder.store.ChangePairLockHeld(ctx, productionAccount, testRegion)
	})
	taken, acquired, err := other.store.LockChangePair(ctx, productionAccount, testRegion)
	if err != nil || !acquired {
		t.Fatalf("lock after the holder's session ended = %v, %v", acquired, err)
	}
	taken()
}

// Two replicas start their change polls at the same moment, round after
// round, with the first LookupEvents answer held until the polls overlap, as two
// replicas booted by one rollout do. One poller per pair means: each pair
// is polled by one replica per round and skipped by the other, the two
// replicas never have LookupEvents in flight against the same account and
// Region at once (the global stream reads us-east-1 too), and every pair's
// stored sync state stays ok.
func TestPostgresReplicasStartingTogetherPollEachPairOnce(t *testing.T) {
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	shared := &inFlight{}
	scope := replicaOrg()
	first := newPGReplica(t, fake, shared, scope)
	second := newPGReplica(t, fake, shared, scope)
	ctx := context.Background()
	const rounds = 6
	for round := range rounds {
		var wg sync.WaitGroup
		reports := make([]Report, 2)
		errs := make([]error, 2)
		start := make(chan struct{})
		shared.arm()
		for index, replica := range []*pgReplica{first, second} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				reports[index], errs[index] = replica.collector.Sync(ctx, target(productionAccount), KindChanges)
				// A finished sync ends the overlap: let a held poll go on.
				shared.open()
			}()
		}
		close(start)
		synced := make(chan struct{})
		go func() { wg.Wait(); close(synced) }()
		waitFor(t, synced, fmt.Sprintf("round %d: both replicas' syncs to return", round))
		for index, err := range errs {
			if err != nil {
				t.Fatalf("round %d replica %d: %v", round, index, err)
			}
		}
		// The us-east-1 poll reads the global stream too: one replica
		// polls it, and the global stream's unit reads nothing on either.
		committed, skipped := 0, 0
		for _, report := range reports {
			switch outcomeOf(t, report, testRegion) {
			case OutcomeCommitted:
				committed++
			case OutcomeSkipped:
				skipped++
			}
			if got := outcomeOf(t, report, model.GlobalRegion); got != OutcomeSkipped {
				t.Errorf("round %d: the global stream unit = %s; want read by the us-east-1 poll", round, got)
			}
		}
		if committed != 1 || skipped != 1 {
			t.Errorf("round %d us-east-1 poll: committed=%d skipped=%d, want exactly one poller", round, committed, skipped)
		}
		statuses, err := first.store.Sync(ctx, snapshot.Query{Account: productionAccount})
		if err != nil {
			t.Fatal(err)
		}
		for _, status := range statuses {
			if status.Unit.Service == snapshot.ChangeService && status.Sync.State != model.SyncOK {
				t.Errorf("round %d: change unit %s sync state %s (%s)", round, status.Unit.Key(), status.Sync.State, status.Sync.ErrorCode)
			}
		}
	}
	t.Logf("LookupEvents over %d concurrent rounds: first=%d second=%d; most in flight at once against us-east-1: %d",
		rounds, first.counter.lookups.Load(), second.counter.lookups.Load(), shared.peak())
	if shared.peak() > 1 {
		t.Errorf("two replicas had %d LookupEvents in flight at once against account %s us-east-1 (the us-east-1 pair and the global stream share its CloudTrail rate)",
			shared.peak(), productionAccount)
	}

	// Polls that do not overlap in time are not excluded by the lock: each
	// replica polls on its own schedule. Record what that costs.
	before := first.counter.lookups.Load() + second.counter.lookups.Load()
	if _, err := first.collector.Sync(ctx, target(productionAccount), KindChanges); err != nil {
		t.Fatal(err)
	}
	one := first.counter.lookups.Load() + second.counter.lookups.Load() - before
	if _, err := second.collector.Sync(ctx, target(productionAccount), KindChanges); err != nil {
		t.Fatal(err)
	}
	both := first.counter.lookups.Load() + second.counter.lookups.Load() - before
	t.Logf("back-to-back polls: one replica %d LookupEvents, then the other adds %d (the lock serialises, it does not deduplicate)", one, both-one)
}

// Two replicas each poll on their own schedule, one interval apart, offset
// from each other by part of an interval, on a shared clock. With the
// interval set, a pair any replica polled within half an interval is left
// alone, so across several intervals each pair is read about once per
// interval, not once per replica per interval.
func TestPostgresReplicasPollEachPairOncePerInterval(t *testing.T) {
	const interval = 5 * time.Minute
	const intervals = 8
	for _, offset := range []float64{0.1, 0.3, 0.6, 0.9} {
		t.Run(fmt.Sprintf("offset_%.1f", offset), func(t *testing.T) {
			fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
			var mu sync.Mutex
			now := time.Now().UTC().Truncate(time.Minute)
			clock := func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			}
			fake.SetClock(clock)
			replicas := make([]*pgReplica, 2)
			scope := replicaOrg()
			for index := range replicas {
				provider := postgresReplicaProvider(t)
				// One clock for the store and the collector, as in a server.
				store := snapshot.New(provider, scope, snapshot.WithClock(clock))
				counter := &lookupCounter{next: fake.HTTPClient().Transport}
				collector := New(store, limit.NewManager(1000), WithHTTPClient(&http.Client{Transport: counter}), WithSleep(noSleep), WithRetries(0),
					WithClock(clock), WithOptions(func() Options { return Options{ChangesInterval: interval} }))
				replicas[index] = &pgReplica{provider: provider, store: store, collector: collector, counter: counter}
			}
			start := clock()
			type event struct {
				at      time.Duration
				replica int
			}
			var schedule []event
			for step := range intervals {
				schedule = append(schedule, event{time.Duration(step) * interval, 0},
					event{time.Duration(float64(interval) * (float64(step) + offset)), 1})
			}
			committed := map[string]int{}
			for _, item := range schedule {
				mu.Lock()
				now = start.Add(item.at)
				mu.Unlock()
				report, err := replicas[item.replica].collector.Sync(context.Background(), target(productionAccount), KindChanges)
				if err != nil {
					t.Fatal(err)
				}
				if outcomeOf(t, report, testRegion) == OutcomeCommitted {
					committed[testRegion]++
				}
			}
			lookups := replicas[0].counter.lookups.Load() + replicas[1].counter.lookups.Load()
			t.Logf("offset %.1f: polls per pair over %d intervals = %v; LookupEvents a=%d b=%d", offset, intervals, committed,
				replicas[0].counter.lookups.Load(), replicas[1].counter.lookups.Load())
			// The us-east-1 poll reads the global stream too.
			if got := committed[testRegion]; got < intervals || got > intervals+1 {
				t.Errorf("us-east-1 (with the global stream) polled %d times over %d intervals by two replicas, want %d or %d", got, intervals, intervals, intervals+1)
			}
			if lookups == 0 {
				t.Error("no LookupEvents were sent; the schedule proves nothing")
			}
		})
	}
}

// On Postgres too, with us-east-1 read, one batch reads its CloudTrail
// pages once, in the us-east-1 poll, which records both pairs.
func TestPostgresGlobalStreamReadsUSEast1ForBothPairs(t *testing.T) {
	provider := postgresReplicaProvider(t)
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	store := snapshot.New(refusalSignal{feedProvider: provider.(feedProvider), refused: func() {}}, replicaOrg())
	collector := New(store, h.limiter, WithHTTPClient(h.fake.HTTPClient()), WithSleep(noSleep), WithRetries(0), WithUnitWorkers(4))
	report, err := collector.Sync(context.Background(), target(productionAccount, "us-east-1"), KindChanges)
	if err != nil {
		t.Fatal(err)
	}
	if got := outcomeOf(t, report, "us-east-1"); got != OutcomeCommitted {
		t.Errorf("us-east-1 poll = %s; want read", got)
	}
	if got := outcomeOf(t, report, model.GlobalRegion); got != OutcomeSkipped {
		t.Errorf("global stream unit = %s; want read by the us-east-1 poll", got)
	}
	for _, region := range []string{model.GlobalRegion, "us-east-1"} {
		statuses, err := store.Sync(context.Background(), snapshot.Query{Account: productionAccount, Region: region, Service: snapshot.ChangeService})
		if err != nil || len(statuses) != 1 || statuses[0].Sync.AttemptedAt.IsZero() || statuses[0].Sync.ErrorCode != "" {
			t.Fatalf("%s change state = %+v, %v; want read in this batch", region, statuses, err)
		}
	}
}

// refusalSignal passes a Postgres provider's session locks through and
// calls refused when one is refused.
type refusalSignal struct {
	feedProvider
	refused func()
}

func (locks refusalSignal) TryLockSession(ctx context.Context, key int64) (func(), bool, error) {
	unlock, acquired, err := locks.feedProvider.(storage.SessionLocker).TryLockSession(ctx, key)
	if err == nil && !acquired {
		locks.refused()
	}
	return unlock, acquired, err
}

func (locks refusalSignal) SessionLockHeld(ctx context.Context, key int64) (bool, error) {
	return locks.feedProvider.(storage.SessionLockVerifier).SessionLockHeld(ctx, key)
}
