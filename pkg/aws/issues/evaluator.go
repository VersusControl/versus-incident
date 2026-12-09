package issues

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// DefaultMinInterval is the least time between two evaluations of one
// process.
const DefaultMinInterval = time.Minute

// maxConflictRetries bounds how often one account is evaluated again after
// a user action changed one of its issues mid-evaluation.
const maxConflictRetries = 5

// failureLogEvery is how often a failure that continues is logged again.
const failureLogEvery = 10 * time.Minute

// Evaluator errors.
var (
	// ErrLockLost means the database ended the session that held the
	// replica lock during an evaluation; the evaluation stopped writing.
	ErrLockLost = errors.New("issues: the replica lock was lost")
	// ErrConnectedUnknown is a connected-accounts reader that has no list
	// to give (the connector is off). Nothing is resolved as disconnected,
	// and nothing is logged.
	ErrConnectedUnknown = errors.New("issues: the connected accounts are not known")
	// ErrNoStore is an evaluator over a provider without the issue tables.
	ErrNoStore = errors.New("issues: storage has no issue tables")
)

// AccountResult is what one evaluation wrote for one account.
type AccountResult struct {
	Account string
	// Partial says which capped reads of the account have not yet read
	// every item once ("100 of 300 database snapshots read so far …").
	Partial []string
	// Baselines are the rules first assessed in this evaluation, per
	// Region, each tagged with its first-read episode.
	Baselines []storage.AWSIssueBaseline
	// Episode is the first-read episode this evaluation opened for the
	// account, if any.
	Episode *storage.AWSIssueEpisode
	Changes []Change
	// Dropped counts issues the store would refuse (a rule's oversize
	// title, a malformed Region); each is left as it was.
	Dropped     int
	NotAssessed []NotAssessed
	// WaitsOnUser are the rules not assessed anywhere on the account for
	// a reason no later read changes on its own (RuleOutcome.waitsOnUser),
	// each with when the reads that wait were last tried.
	WaitsOnUser map[string]time.Time
	// Disconnected is set when the account is no longer connected and
	// its issues were resolved.
	Disconnected bool
}

// Report is what one evaluation did. Skipped is set when another replica
// held the evaluation lock.
type Report struct {
	At       time.Time
	Skipped  bool
	Accounts []AccountResult
	Pruned   int64
	// Collection is how far each connected account's first collection
	// has come; CollectionRead is set when it was read, and
	// CollectionFailed when the source can say but the read failed. The
	// alert path holds the first-read summary while an account is still
	// in it, and keeps a summary it already holds when the read failed.
	Collection       []AccountCollection
	CollectionRead   bool
	CollectionFailed bool
	// Assessed are, per rule, the accounts whose baseline for it is in
	// force after this evaluation: the accounts that have assessed it.
	Assessed map[string]map[string]bool
	// BaselineEpisode is the first-read episode each baseline in force
	// after this evaluation was taken in, by its start, keyed by account,
	// rule ID and Region ("" for the whole account). A baseline taken
	// before episodes existed has none.
	BaselineEpisode map[storage.AWSIssueBaselineKey]time.Time
	// Episodes are every account's first-read episodes after this
	// evaluation, read across the deployment's read scope.
	Episodes []storage.AWSIssueEpisode
	// WaitsOnUser are, per rule, the accounts evaluated now that can't
	// assess it until the user grants a permission or turns a setting or
	// feature on, each with when the reads that wait were last tried. An
	// episode's summary waits for no such account once those reads were
	// tried at or after the episode started.
	WaitsOnUser map[string]map[string]time.Time
}

// Evaluator runs the rules over every account and writes the issues. One
// replica evaluates at a time, under a session lock where the backend has
// one; memory and file storage serve one process and always evaluate.
// Every account is one transaction, and every issue is written under
// compare-and-swap, so a user's rejection that lands mid-evaluation wins:
// the account is read again and evaluated over it.
type Evaluator struct {
	provider  storage.Provider
	store     storage.AWSIssueStore
	scope     tenancy.OrgScope
	source    Source
	rules     *Registry
	now       func() time.Time
	logf      func(format string, args ...any)
	interval  time.Duration
	retention time.Duration
	after     []func(ctx context.Context, report Report)
	connected func(ctx context.Context) ([]ConnectedAccount, error)
	debugf    func(format string, args ...any)
	// cadence is how often a unit service is read; it sizes a transient
	// rule's confirm window.
	cadence func(service string) time.Duration
	// wait is the pace seam of the trigger loop.
	wait func(ctx context.Context, d time.Duration) bool
	// beforeWrite runs before each account's batch is written; tests use it
	// to land a user action mid-evaluation.
	beforeWrite func(ctx context.Context, account string)

	mu      sync.Mutex
	lastRun time.Time
	// seen is when each connected account with no stored connect time
	// was first seen connected by this process.
	seen map[string]time.Time

	trigger  chan struct{}
	stopped  chan struct{}
	once     sync.Once
	failures failureLog
}

// Option adjusts an Evaluator.
type Option func(*Evaluator)

// WithClock injects the clock.
func WithClock(now func() time.Time) Option {
	return func(e *Evaluator) {
		if now != nil {
			e.now = now
		}
	}
}

// WithLogger sets the log function for failures a user can act on.
func WithLogger(logf func(string, ...any)) Option {
	return func(e *Evaluator) {
		if logf != nil {
			e.logf = logf
		}
	}
}

// WithRules sets the rules; the default is Default.
func WithRules(rules *Registry) Option {
	return func(e *Evaluator) {
		if rules != nil {
			e.rules = rules
		}
	}
}

// WithCadence sets how often each unit service is read, so a transient
// rule's confirm window follows its confirming inputs' cadence.
func WithCadence(cadence func(service string) time.Duration) Option {
	return func(e *Evaluator) { e.cadence = cadence }
}

// WithMinInterval sets the least time between two evaluations.
func WithMinInterval(interval time.Duration) Option {
	return func(e *Evaluator) {
		if interval >= 0 {
			e.interval = interval
		}
	}
}

// WithRetention sets how long resolved issues and their events are kept.
func WithRetention(retention time.Duration) Option {
	return func(e *Evaluator) {
		if retention > 0 {
			e.retention = retention
		}
	}
}

// WithAfterEvaluate runs after every evaluation that wrote, with what it
// wrote. The alert pump and the likely-cause lookup hang here.
func WithAfterEvaluate(after func(ctx context.Context, report Report)) Option {
	return func(e *Evaluator) {
		if after != nil {
			e.after = append(e.after, after)
		}
	}
}

// ConnectedAccount is one account the connector configuration holds, with
// the Regions it reads. Nil Regions are not known, and no Region is then
// treated as removed.
type ConnectedAccount struct {
	Account string
	Regions []string
	// ConnectedAt is when the account was connected (added in the setup
	// wizard); zero when not stored, as for an account from the
	// configuration file.
	ConnectedAt time.Time
}

// WithConnectedAccounts reads the accounts and Regions the connector
// configuration holds. On a list read without error, an account that is not
// on it has its open issues resolved as no longer connected and its
// baselines reset, and a Region an account no longer reads is treated the
// same way; rejections are kept. A failed read changes nothing.
func WithConnectedAccounts(connected func(ctx context.Context) ([]ConnectedAccount, error)) Option {
	return func(e *Evaluator) { e.connected = connected }
}

// WithDebug sets the log function for detail: issues dropped because the
// store refuses them.
func WithDebug(debugf func(string, ...any)) Option {
	return func(e *Evaluator) {
		if debugf != nil {
			e.debugf = debugf
		}
	}
}

// NewEvaluator builds an evaluator over provider's issue store. It fails
// with ErrNoStore when the provider has no issue tables.
func NewEvaluator(provider storage.Provider, scope tenancy.OrgScope, source Source, options ...Option) (*Evaluator, error) {
	store, ok := storage.AWSIssuesOf(provider)
	if !ok {
		return nil, ErrNoStore
	}
	e := &Evaluator{
		provider: provider, store: store, scope: scope.Normalized(), source: source, rules: Default,
		now: time.Now, logf: func(string, ...any) {}, debugf: logging.Debugf, interval: DefaultMinInterval, retention: storage.DefaultAWSIssueRetention,
		wait: waitFor, trigger: make(chan struct{}, 1), stopped: make(chan struct{}),
	}
	for _, option := range options {
		option(e)
	}
	return e, nil
}

// Store is the issue store the evaluator writes.
func (e *Evaluator) Store() storage.AWSIssueStore { return e.store }

// Scope is the organization scope the evaluator reads and writes.
func (e *Evaluator) Scope() tenancy.OrgScope { return e.scope }

// Trigger asks for an evaluation. It never blocks; triggers that arrive
// while one is pending fold into it.
func (e *Evaluator) Trigger() {
	if e == nil {
		return
	}
	select {
	case e.trigger <- struct{}{}:
	default:
	}
}

// Due reports whether an evaluation was asked for and has not started.
func (e *Evaluator) Due() bool { return e != nil && len(e.trigger) > 0 }

// Start evaluates once, then after each trigger, at most once per
// interval, until ctx ends. Stopped closes when it has returned.
func (e *Evaluator) Start(ctx context.Context) {
	e.once.Do(func() {
		e.Trigger()
		go func() {
			defer close(e.stopped)
			for {
				select {
				case <-ctx.Done():
					return
				case <-e.trigger:
				}
				if wait := e.untilDue(); wait > 0 && !e.wait(ctx, wait) {
					return
				}
				_, _ = e.Evaluate(ctx)
			}
		}()
	})
}

// Stopped closes when the loop started by Start has returned.
func (e *Evaluator) Stopped() <-chan struct{} { return e.stopped }

// untilDue is how long the next evaluation must wait to keep the interval.
func (e *Evaluator) untilDue() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastRun.IsZero() {
		return 0
	}
	return e.interval - e.now().Sub(e.lastRun)
}

func waitFor(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// lockKey is the session lock key of the deployment's evaluation.
func (e *Evaluator) lockKey() int64 {
	hash := fnv.New64a()
	_, _ = hash.Write([]byte("aws-issues\x00" + e.scope.Write))
	return int64(hash.Sum64() & 0x7fffffffffffffff)
}

// lock takes the replica lock. A backend without session locks serves one
// process and always grants it. check answers ErrLockLost once the lock is
// no longer held.
func (e *Evaluator) lock(ctx context.Context) (unlock func(), check func(context.Context) error, acquired bool, err error) {
	none := func(context.Context) error { return nil }
	locker, ok := e.provider.(storage.SessionLocker)
	if !ok {
		return func() {}, none, true, nil
	}
	unlock, acquired, err = locker.TryLockSession(ctx, e.lockKey())
	if err != nil || !acquired {
		return nil, nil, false, err
	}
	verifier, ok := e.provider.(storage.SessionLockVerifier)
	if !ok {
		return unlock, none, true, nil
	}
	key := e.lockKey()
	return unlock, func(ctx context.Context) error {
		held, err := verifier.SessionLockHeld(ctx, key)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return fmt.Errorf("%w: %v", ErrLockLost, err)
		}
		if !held {
			return ErrLockLost
		}
		return nil
	}, true, nil
}

// Evaluate runs every rule over every account once, under the replica
// lock. It is what Start runs; a caller may also run it directly.
func (e *Evaluator) Evaluate(ctx context.Context) (Report, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// This evaluation reads after every trigger that came before it, so
	// those need no evaluation of their own.
	select {
	case <-e.trigger:
	default:
	}
	now := e.now().UTC()
	report := Report{At: now}
	// A replica that finds the lock held waits the interval too.
	e.lastRun = now
	unlock, check, acquired, err := e.lock(ctx)
	if err != nil {
		e.failures.fail(e, "lock", err, now)
		return report, err
	}
	e.failures.clear("lock")
	if !acquired {
		report.Skipped = true
		return report, nil
	}
	defer unlock()
	accounts, err := e.source.Accounts(ctx)
	if err != nil {
		err = fmt.Errorf("%w: %w", errInventory, err)
		e.failures.fail(e, "accounts", err, now)
		return report, err
	}
	e.failures.clear("accounts")
	baselines, err := e.store.AWSIssueBaselines(ctx, e.scope, "")
	if err != nil {
		e.failures.fail(e, "accounts", err, now)
		return report, err
	}
	known := baselinesByAccount(baselines)
	episodes, err := e.store.AWSIssueEpisodes(ctx, e.scope, "")
	if err != nil {
		e.failures.fail(e, "accounts", err, now)
		return report, err
	}
	var firstErr error
	scope, err := e.connectedScope(ctx, accounts, known)
	switch {
	case errors.Is(err, ErrConnectedUnknown):
		e.failures.clear("connected accounts")
	case err != nil:
		// The configuration could not be read: evaluate what the store
		// holds and resolve nothing as removed.
		e.failures.fail(e, "connected accounts", fmt.Errorf("%w: %w", errConnected, err), now)
		firstErr = err
	default:
		e.failures.clear("connected accounts")
	}
	// The collectors' progress says when each account's first read
	// began, which starts its initial episode.
	report.Collection, report.CollectionRead, report.CollectionFailed = e.collection(ctx, scope, now)
	firstRead := map[string]time.Time{}
	for _, entry := range report.Collection {
		firstRead[entry.Account] = cmp.Or(entry.StartedAt, entry.ConnectedAt)
	}
	stop := func(err error) bool {
		return errors.Is(err, ErrLockLost) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	}
	for _, account := range scope.gone {
		result, err := e.disconnect(ctx, account, now, check)
		if stop(err) {
			return report, err
		}
		if err != nil {
			e.failures.fail(e, "account "+account, err, now)
			firstErr = cmp.Or(firstErr, err)
			continue
		}
		e.failures.clear("account " + account)
		if len(result.Changes) > 0 {
			report.Accounts = append(report.Accounts, result)
		}
	}
	for _, account := range scope.evaluate {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		place := episodePlace{held: known[account], episodes: episodesOf(episodes, account), firstRead: firstRead[account]}
		result, err := e.evaluateAccount(ctx, account, scope.regions[account], place, now, check)
		if stop(err) {
			// Another replica may hold the lock now; stop without writing.
			return report, err
		}
		if err != nil {
			e.failures.fail(e, "account "+account, err, now)
			firstErr = cmp.Or(firstErr, err)
			continue
		}
		e.failures.clear("account " + account)
		report.Accounts = append(report.Accounts, result)
		if result.Episode != nil {
			episodes = append(episodes, *result.Episode)
		}
	}
	if err := check(ctx); err != nil {
		return report, err
	}
	pruned, err := e.store.PruneAWSIssues(ctx, e.scope, now.Add(-e.retention))
	if err != nil {
		firstErr = cmp.Or(firstErr, err)
	}
	report.Pruned = pruned
	report.Episodes = episodes
	report.Assessed, report.BaselineEpisode = e.assessed(baselines, report.Accounts)
	report.WaitsOnUser = waitingOnUser(report.Accounts)
	for _, after := range e.after {
		after(ctx, report)
	}
	return report, firstErr
}

// collection reads how far each account's first collection has come, when
// the source can say. With the connected accounts known, only they count,
// and one with no unit recorded yet is still pending. A pending account
// whose first read has not started carries its connect time: the stored
// one, or else when this process first saw it connected, so an account
// that never starts holds the summary for a bounded time. A failed read
// holds back no new summary, and keeps the one the alert path already
// holds.
func (e *Evaluator) collection(ctx context.Context, scope connectedScope, now time.Time) (progress []AccountCollection, read, failed bool) {
	connected := scope.connected
	reader, ok := e.source.(CollectionReader)
	if !ok {
		return nil, false, false
	}
	progress, err := reader.Collection(ctx)
	if err != nil {
		e.debugf("aws issues: collection progress not read, a first-read summary already held stays held: %v", err)
		return nil, false, true
	}
	if connected == nil {
		for index := range progress {
			progress[index].ConnectedAt = e.connectedSince(progress[index], nil, now)
		}
		return progress, true, false
	}
	byAccount := make(map[string]AccountCollection, len(progress))
	for _, entry := range progress {
		byAccount[entry.Account] = entry
	}
	out := make([]AccountCollection, 0, len(connected))
	for _, account := range connected {
		entry, ok := byAccount[account]
		if !ok {
			entry = AccountCollection{Account: account, Pending: true}
		}
		entry.ConnectedAt = e.connectedSince(entry, scope.connectedAt, now)
		out = append(out, entry)
	}
	slices.SortFunc(out, func(left, right AccountCollection) int { return strings.Compare(left.Account, right.Account) })
	return out, true, false
}

// connectedSince is the connect time of a pending account whose first
// read has not started: the stored one, or when this process first saw it
// so. Zero for any other account. A process that restarts, or another
// replica, counts afresh from when it first sees the account, so the hold
// stays bounded either way. It runs inside Evaluate, which holds e.mu.
func (e *Evaluator) connectedSince(entry AccountCollection, stored map[string]time.Time, now time.Time) time.Time {
	if at := stored[entry.Account]; !at.IsZero() {
		return at
	}
	if !entry.Pending || !entry.StartedAt.IsZero() {
		delete(e.seen, entry.Account)
		return time.Time{}
	}
	if e.seen == nil {
		e.seen = map[string]time.Time{}
	}
	at, ok := e.seen[entry.Account]
	if !ok {
		at = now.UTC()
		e.seen[entry.Account] = at
	}
	return at
}

// assessed lists, per rule, the accounts that hold a baseline in force for
// it anywhere, and the first-read episode each baseline in force was taken
// in, keyed by rule ID: the stored baselines with the ones this evaluation
// took.
func (e *Evaluator) assessed(stored []storage.AWSIssueBaseline, results []AccountResult) (map[string]map[string]bool, map[storage.AWSIssueBaselineKey]time.Time) {
	rows := slices.Clone(stored)
	for _, result := range results {
		rows = append(rows, result.Baselines...)
	}
	byAccount := baselinesByAccount(rows)
	out := map[string]map[string]bool{}
	in := map[storage.AWSIssueBaselineKey]time.Time{}
	for _, rule := range e.rules.Rules() {
		stable := e.rules.StableID(rule.ID())
		for account, held := range byAccount {
			for key := range held.taken {
				if key.Rule != stable || !held.valid(key) {
					continue
				}
				if out[rule.ID()] == nil {
					out[rule.ID()] = map[string]bool{}
				}
				out[rule.ID()][account] = true
				if episode := held.episode[key]; !episode.IsZero() {
					in[storage.AWSIssueBaselineKey{AccountID: account, Rule: rule.ID(), Region: key.Region}] = episode
				}
			}
		}
	}
	return out, in
}

// waitingOnUser lists, per rule, the accounts whose result says the rule
// waits on the user.
func waitingOnUser(results []AccountResult) map[string]map[string]time.Time {
	out := map[string]map[string]time.Time{}
	for _, result := range results {
		for rule, seen := range result.WaitsOnUser {
			if out[rule] == nil {
				out[rule] = map[string]time.Time{}
			}
			out[rule][result.Account] = seen
		}
	}
	return out
}

// baselines are one account's baselines and resets.
type baselines struct {
	taken  map[storage.AWSIssueBaselineKey]time.Time
	resets map[string]time.Time
	// episode is the first-read episode each baseline was taken in.
	episode map[storage.AWSIssueBaselineKey]time.Time
}

func baselinesByAccount(rows []storage.AWSIssueBaseline) map[string]*baselines {
	out := map[string]*baselines{}
	for _, row := range rows {
		account := out[row.AccountID]
		if account == nil {
			account = &baselines{taken: map[storage.AWSIssueBaselineKey]time.Time{}, resets: map[string]time.Time{},
				episode: map[storage.AWSIssueBaselineKey]time.Time{}}
			out[row.AccountID] = account
		}
		if row.Rule == "" {
			account.resets[row.Region] = row.FirstAssessedAt
			continue
		}
		account.taken[row.Key()] = row.FirstAssessedAt
		account.episode[row.Key()] = row.Episode
	}
	return out
}

// valid reports whether a baseline was taken for key and no reset of the
// account, or of its Region, came after it.
func (b *baselines) valid(key storage.AWSIssueBaselineKey) bool {
	if b == nil {
		return false
	}
	at, ok := b.taken[key]
	if !ok || !at.After(b.resets[""]) {
		return false
	}
	return key.Region == "" || at.After(b.resets[key.Region])
}

// regionsWithBaselines lists the Regions that hold a baseline still in
// force.
func (b *baselines) regionsWithBaselines() map[string]bool {
	out := map[string]bool{}
	if b == nil {
		return out
	}
	for key := range b.taken {
		if b.valid(key) {
			out[key.Region] = true
		}
	}
	return out
}

// connectedScope is what the connector configuration says to evaluate:
// the accounts to evaluate with the Regions each reads (nil when not
// known), and the accounts no longer connected that still hold an open
// issue or a baseline in force.
type connectedScope struct {
	evaluate []string
	regions  map[string]map[string]bool
	gone     []string
	// connected are the connected accounts; nil when not known.
	connected []string
	// connectedAt are the stored connect times of the connected accounts.
	connectedAt map[string]time.Time
}

// connectedScope reads the configuration. Without a reader, or when it
// fails, every account the store holds is evaluated and nothing is
// removed.
func (e *Evaluator) connectedScope(ctx context.Context, accounts []string, known map[string]*baselines) (connectedScope, error) {
	scope := connectedScope{evaluate: accounts, regions: map[string]map[string]bool{}}
	if e.connected == nil {
		return scope, nil
	}
	connected, err := e.connected(ctx)
	if err != nil {
		return scope, err
	}
	keep := map[string]bool{}
	scope.connected = []string{}
	scope.connectedAt = map[string]time.Time{}
	for _, account := range connected {
		keep[account.Account] = true
		scope.connected = append(scope.connected, account.Account)
		if !account.ConnectedAt.IsZero() {
			scope.connectedAt[account.Account] = account.ConnectedAt.UTC()
		}
		if account.Regions != nil {
			regions := map[string]bool{}
			for _, region := range account.Regions {
				regions[region] = true
			}
			scope.regions[account.Account] = regions
		}
	}
	records, err := e.store.AWSIssues(ctx, e.scope, storage.AWSIssueQuery{})
	if err != nil {
		return scope, err
	}
	scope.evaluate = scope.evaluate[:0:0]
	for _, account := range accounts {
		if keep[account] {
			scope.evaluate = append(scope.evaluate, account)
		}
	}
	gone := map[string]bool{}
	for _, record := range records {
		if !keep[record.AccountID] && State(record.State).Active() {
			gone[record.AccountID] = true
		}
	}
	for account, held := range known {
		if !keep[account] && len(held.regionsWithBaselines()) > 0 {
			gone[account] = true
		}
	}
	for account := range gone {
		scope.gone = append(scope.gone, account)
	}
	sort.Strings(scope.gone)
	return scope, nil
}

// readIssues reads an account's stored issues.
func (e *Evaluator) readIssues(ctx context.Context, account string) ([]Issue, error) {
	records, err := e.store.AWSIssues(ctx, e.scope, storage.AWSIssueQuery{AccountID: account})
	if err != nil {
		return nil, err
	}
	stored := make([]Issue, 0, len(records))
	for _, record := range records {
		issue, err := FromRecord(record)
		if err != nil {
			return nil, err
		}
		stored = append(stored, issue)
	}
	return stored, nil
}

// readPending reads an account's confirmation marks by issue ID.
func (e *Evaluator) readPending(ctx context.Context, account string) (map[string]PendingMark, error) {
	records, err := e.store.AWSIssuePending(ctx, e.scope, account)
	if err != nil {
		return nil, err
	}
	out := make(map[string]PendingMark, len(records))
	for _, record := range records {
		out[record.IssueID] = PendingMark{IssueID: record.IssueID, Rule: record.Rule, Region: record.Region, FirstAt: record.FirstAt.UTC(),
			FirstRead: record.FirstRead}
	}
	return out, nil
}

// pendingRecords encodes new confirmation marks for the store.
func pendingRecords(account string, marks []PendingMark) []storage.AWSIssuePending {
	out := make([]storage.AWSIssuePending, 0, len(marks))
	for _, mark := range marks {
		out = append(out, storage.AWSIssuePending{AccountID: account, IssueID: mark.IssueID, Rule: mark.Rule, Region: mark.Region,
			FirstAt: mark.FirstAt, FirstRead: mark.FirstRead})
	}
	return out
}

// disconnect resolves the issues of an account that is no longer
// connected and resets its baselines, in one transaction, reading again on
// a conflict. Rejections are kept.
func (e *Evaluator) disconnect(ctx context.Context, account string, now time.Time, check func(context.Context) error) (AccountResult, error) {
	reset := []storage.AWSIssueBaseline{{AccountID: account, FirstAssessedAt: now}}
	for attempt := 0; ; attempt++ {
		stored, err := e.readIssues(ctx, account)
		if err != nil {
			return AccountResult{}, err
		}
		changes := Disconnect(account, stored, now)
		batch, kept, _, err := e.batchOf(account, changes, reset)
		if err != nil {
			return AccountResult{}, err
		}
		pending, err := e.readPending(ctx, account)
		if err != nil {
			return AccountResult{}, err
		}
		for id := range pending {
			batch.Unpend = append(batch.Unpend, id)
		}
		sort.Strings(batch.Unpend)
		err = e.write(ctx, batch, check)
		if errors.Is(err, storage.ErrAWSIssueConflict) && attempt < maxConflictRetries {
			continue
		}
		if err != nil {
			return AccountResult{}, err
		}
		return AccountResult{Account: account, Changes: kept, Disconnected: true}, nil
	}
}

// write writes one batch unless the evaluation was cancelled or lost its
// lock.
func (e *Evaluator) write(ctx context.Context, batch storage.AWSIssueBatch, check func(context.Context) error) error {
	if e.beforeWrite != nil {
		e.beforeWrite(ctx, batch.AccountID)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := check(ctx); err != nil {
		return err
	}
	return e.store.WriteAWSIssues(ctx, e.scope, batch)
}

// removedRegions lists the Regions an account no longer reads that still
// hold an issue or a baseline in force. Nil configured Regions remove
// nothing.
func removedRegions(configured map[string]bool, issues []Issue, held *baselines) map[string]bool {
	removed := map[string]bool{}
	if configured == nil {
		return removed
	}
	consider := func(region string) {
		if region != "" && region != model.GlobalRegion && !configured[region] {
			removed[region] = true
		}
	}
	for _, issue := range issues {
		consider(issue.Region)
	}
	for region := range held.regionsWithBaselines() {
		consider(region)
	}
	return removed
}

// evaluateAccount evaluates one account and writes it in one transaction,
// reading the account again when an issue changed since it was read.
func (e *Evaluator) evaluateAccount(ctx context.Context, account string, configured map[string]bool, place episodePlace, now time.Time, check func(context.Context) error) (AccountResult, error) {
	held := place.held
	view, err := e.source.View(ctx, account)
	if err != nil {
		return AccountResult{}, fmt.Errorf("%w: %w", errInventory, err)
	}
	for attempt := 0; ; attempt++ {
		issues, err := e.readIssues(ctx, account)
		if err != nil {
			return AccountResult{}, err
		}
		pending, err := e.readPending(ctx, account)
		if err != nil {
			return AccountResult{}, err
		}
		removed := removedRegions(configured, issues, held)
		outcomes, taken := e.outcomes(view, held, removed, now)
		if !view.ChangesComplete() || view.ChangesSkipped() {
			KeepChangeRaises(account, view.AsOf(), issues, outcomes)
		}
		KeepOnPartialChanges(account, issues, outcomes, e.rules.Lookup, view)
		result := Advance(Cycle{Account: account, Now: now, Removed: removed, Issues: issues, Outcomes: outcomes, Pending: pending})
		resets := make([]storage.AWSIssueBaseline, 0, len(removed))
		for region := range held.regionsWithBaselines() {
			if removed[region] {
				resets = append(resets, storage.AWSIssueBaseline{AccountID: account, Region: region, FirstAssessedAt: now})
			}
		}
		episode, opened, tagged := place.episodeFor(account, len(taken) > 0 || result.LateFirstRead, now)
		if tagged {
			for index := range taken {
				taken[index].Episode = episode.StartedAt
			}
		}
		batch, kept, dropped, err := e.batchOf(account, result.Changes, append(taken, resets...))
		if err != nil {
			return AccountResult{}, err
		}
		batch.Pending, batch.Unpend = pendingRecords(account, result.Pend), result.Unpend
		if opened {
			batch.Episodes = []storage.AWSIssueEpisode{episode}
		}
		err = e.write(ctx, batch, check)
		if errors.Is(err, storage.ErrAWSIssueConflict) && attempt < maxConflictRetries {
			continue
		}
		if err != nil {
			return AccountResult{}, err
		}
		e.reportDrops(account, dropped, now)
		var baselined []storage.AWSIssueBaseline
		for _, baseline := range batch.Baselines {
			if baseline.Rule != "" {
				baselined = append(baselined, baseline)
			}
		}
		waits := map[string]time.Time{}
		for _, outcome := range outcomes {
			if ok, seen := outcome.waitsOnUser(); ok {
				waits[outcome.Rule] = seen
			}
		}
		out := AccountResult{Account: account, Partial: partialReads(view), Baselines: baselined, Changes: kept, Dropped: len(result.Changes) - len(kept),
			NotAssessed: result.NotAssessed, WaitsOnUser: waits}
		if opened {
			out.Episode = &episode
		}
		return out, nil
	}
}

// episodePlace is what decides which first-read episode an account's new
// baselines are taken in: its baselines, its episodes and when its first
// read began.
type episodePlace struct {
	held      *baselines
	episodes  []storage.AWSIssueEpisode
	firstRead time.Time
}

// firstPassNouns name what each capped read goes through, in words.
var firstPassNouns = map[string]string{
	"rds-snapshots":    "database snapshots",
	"lambda-urls":      "functions (for a URL)",
	"api-gateway-auth": "APIs (for their authorization)",
}

// partialReads are the account's capped reads whose first pass is not
// complete, each as one line, from their stored first-pass records.
func partialReads(view View) []string {
	var out []string
	for _, record := range view.Resources() {
		if record.Type != model.SettingType || record.Attributes[model.AttrKind] != model.FirstPassKind || record.State != "partial" {
			continue
		}
		noun := firstPassNouns[record.Name]
		if noun == "" {
			noun = "items of " + record.Name
		}
		where := ""
		if record.Region != "" && record.Region != model.GlobalRegion {
			where = " in " + record.Region
		}
		out = append(out, record.Attributes[model.AttrPassRead]+" of "+record.Attributes[model.AttrPassTotal]+" "+noun+" read so far"+where+
			"; items that existed before are reported the same way, without paging; anything new still pages")
	}
	sort.Strings(out)
	return out
}

// episodesOf lists one account's episodes.
func episodesOf(all []storage.AWSIssueEpisode, account string) []storage.AWSIssueEpisode {
	var out []storage.AWSIssueEpisode
	for _, episode := range all {
		if episode.AccountID == account {
			out = append(out, episode)
		}
	}
	return out
}

// episodeFor is the episode an account's new baselines are taken in, and
// whether this evaluation opens it. The account's open episode, whose
// summary has not gone out, takes them. Otherwise an account with no
// baseline in force and no episode since it was (re)connected opens its
// initial episode, from when its first read began, even before anything
// is assessed: a first read that only met refusals is still the initial
// one. Any other new baseline opens a later episode starting now: a
// permission granted, a Region or a rule added. tagged is false when there
// is nothing to tag and nothing to open.
func (place episodePlace) episodeFor(account string, baselining bool, now time.Time) (episode storage.AWSIssueEpisode, opened, tagged bool) {
	now = now.UTC().Truncate(time.Microsecond)
	var since time.Time
	if place.held != nil {
		since = place.held.resets[""]
	}
	begun := false
	for _, one := range place.episodes {
		if one.SummarySentAt.IsZero() && (!tagged || one.StartedAt.After(episode.StartedAt)) {
			episode, tagged = one, true
		}
		if one.StartedAt.After(since) {
			begun = true
		}
	}
	if tagged {
		return episode, false, true
	}
	if !begun && len(place.held.regionsWithBaselines()) == 0 {
		started := place.firstRead.UTC().Truncate(time.Microsecond)
		if started.IsZero() || !started.After(since) || started.After(now) {
			started = now
		}
		return storage.AWSIssueEpisode{AccountID: account, StartedAt: started, Kind: storage.AWSIssueEpisodeInitial}, true, true
	}
	if !baselining {
		return storage.AWSIssueEpisode{}, false, false
	}
	return storage.AWSIssueEpisode{AccountID: account, StartedAt: now, Kind: storage.AWSIssueEpisodeLater}, true, true
}

// outcomes runs every rule over the view and assesses it for the whole
// account and in each Region the view read or a finding names, except the
// Regions no longer read. A rule is run even where it cannot be assessed:
// Advance opens and resolves only where it can. A place is a baseline
// when it is assessed and no baseline in force is held for it; those are
// returned to be written.
func (e *Evaluator) outcomes(view View, held *baselines, removed map[string]bool, now time.Time) ([]RuleOutcome, []storage.AWSIssueBaseline) {
	rules := e.rules.Rules()
	out := make([]RuleOutcome, 0, len(rules))
	var taken []storage.AWSIssueBaseline
	first := func(stable, region string, assessment Assessment) bool {
		key := storage.AWSIssueBaselineKey{AccountID: view.Account(), Rule: stable, Region: region}
		if assessment == AssessNotAssessed || held.valid(key) {
			return false
		}
		taken = append(taken, storage.AWSIssueBaseline{AccountID: view.Account(), Rule: stable, Region: region, FirstAssessedAt: now})
		return true
	}
	for _, rule := range rules {
		stable := e.rules.StableID(rule.ID())
		whole := AssessWhere(rule, view, "")
		outcome := RuleOutcome{
			Rule: rule.ID(), StableID: stable, Names: e.rules.names(rule.ID()),
			Kind: rule.Kind(), Assessment: whole.Assessment, Missing: whole.Missing, Needs: whole.Needs, Add: whole.Add, Fix: whole.Fix, WaitsOnUser: whole.WaitsOnUser, WaitsSeenAt: whole.WaitsSeenAt, ObservedAt: whole.ObservedAt,
			Regions:   map[string]Assessed{},
			Transient: isTransient(rule), ConfirmWindow: ConfirmWindowFor(rule, e.cadence), Findings: rule.Evaluate(view),
		}
		outcome.Baseline = first(stable, "", whole.Assessment)
		// A Region the configuration no longer reads still counts for a
		// rule assessed there only through account-wide reads: no read of
		// its own was removed.
		kept := func(region string) bool { return !removed[region] || globalIn(rule, view, region) }
		var regions []string
		for _, region := range view.Regions() {
			if kept(region) {
				regions = append(regions, region)
			}
		}
		for _, finding := range outcome.Findings {
			if finding.Region != "" && kept(finding.Region) && !slices.Contains(regions, finding.Region) {
				regions = append(regions, finding.Region)
			}
		}
		if readsChanges(rule) && whole.Assessment != AssessNotAssessed && !slices.Contains(regions, model.GlobalRegion) {
			// The change feed is the account's, so a rule judging it
			// assesses the global pseudo-Region its issues live in on
			// every evaluation it can assess, finding or not: a complete
			// read resolves what it no longer finds, a capped one holds
			// it.
			regions = append(regions, model.GlobalRegion)
		}
		sort.Strings(regions)
		for _, region := range regions {
			assessed := AssessWhere(rule, view, region)
			if region == model.GlobalRegion && readsChanges(rule) {
				assessed = noStronger(assessed, whole)
			}
			account := storage.AWSIssueBaselineKey{AccountID: view.Account(), Rule: stable}
			own := storage.AWSIssueBaselineKey{AccountID: view.Account(), Rule: stable, Region: region}
			if region == model.GlobalRegion && !held.valid(own) && (outcome.Baseline || held.valid(account)) {
				// The global pseudo-Region (the change feed's who and
				// when) is the account's once the account has a baseline:
				// a finding there after the account's first read is new,
				// never a first read of its own. Before that (the
				// account-wide stream read while a Region still pends) it
				// takes its own, so the feed's history stays in the first
				// read.
				assessed.Baseline, assessed.AccountWide = outcome.Baseline, true
			} else if globalIn(rule, view, region) {
				// Assessed only through account-wide reads: the account's
				// baseline is the one in force here, so a finding that
				// first appears in this Region after the account's first
				// read is new, not first read.
				assessed.Baseline, assessed.AccountWide = outcome.Baseline, true
			} else {
				assessed.Baseline = first(stable, region, assessed.Assessment)
			}
			outcome.Regions[region] = assessed
		}
		out = append(out, outcome)
	}
	return out, taken
}

// globalIn reports whether rule is assessed in region only through
// account-wide reads: every input it reads has a global read and none of
// its own in region, as for the bucket list. Such a place takes the
// account's baseline rather than one of its own.
func globalIn(rule Rule, view View, region string) bool {
	inputs := rule.Inputs()
	if len(inputs) == 0 || readsLabels(rule) {
		return false
	}
	for _, input := range inputs {
		if _, ok := view.data.Reads[ReadKey{Service: input.Service, Region: region}]; ok {
			return false
		}
		if _, ok := view.data.Reads[ReadKey{Service: input.Service, Region: model.GlobalRegion}]; !ok {
			return false
		}
	}
	return true
}

// drop is one issue left out of a batch because the store refuses it.
type drop struct {
	rule, owner, why string
}

// batchOf encodes one account's changes as one transaction. A change the
// store would refuse is dropped, its issue left as it was, so one bad
// finding never stalls the rest of the account. No baseline is written for
// the rule and Region of a dropped change, so a finding that shrinks into
// the store later still reads as existed when first read.
func (e *Evaluator) batchOf(account string, changes []Change, baselines []storage.AWSIssueBaseline) (storage.AWSIssueBatch, []Change, []drop, error) {
	batch := storage.AWSIssueBatch{AccountID: account}
	kept := make([]Change, 0, len(changes))
	var dropped []drop
	held := map[storage.AWSIssueBaselineKey]bool{}
	for _, change := range changes {
		write, err := writeOf(change)
		if err == nil {
			err = storage.CheckAWSIssueRecord(write.Issue)
		}
		if errors.Is(err, storage.ErrInvalidAWSIssue) {
			why := strings.TrimPrefix(err.Error(), storage.ErrInvalidAWSIssue.Error()+": ")
			e.debugf("aws issues: account %s: rule %s on %s left out: %s", account, change.Issue.Rule, change.Issue.Owner, why)
			dropped = append(dropped, drop{rule: change.Issue.Rule, owner: change.Issue.Owner, why: why})
			held[storage.AWSIssueBaselineKey{AccountID: account, Rule: e.rules.StableID(change.Issue.Rule), Region: change.Issue.Region}] = true
			continue
		}
		if err != nil {
			return storage.AWSIssueBatch{}, nil, nil, err
		}
		batch.Writes = append(batch.Writes, write)
		kept = append(kept, change)
	}
	for _, baseline := range baselines {
		if baseline.Rule != "" && held[baseline.Key()] {
			continue
		}
		batch.Baselines = append(batch.Baselines, baseline)
	}
	return batch, kept, dropped, nil
}

// reportDrops warns, per account and rule, about issues left out because
// the store refuses them, throttled like any continuing failure, and
// clears the warning of a rule that no longer drops any.
func (e *Evaluator) reportDrops(account string, dropped []drop, now time.Time) {
	byRule := map[string][]drop{}
	for _, one := range dropped {
		byRule[one.rule] = append(byRule[one.rule], one)
	}
	for _, rule := range e.rules.Rules() {
		key := "account " + account + " rule " + rule.ID()
		drops := byRule[rule.ID()]
		if len(drops) == 0 {
			e.failures.clear(key)
			continue
		}
		e.failures.report(e.logf, key, "dropped "+drops[0].why, now, fmt.Sprintf(
			"aws issues: account %s, rule %s: %d findings left out (%s); the rest of the account is up to date; check the rule's evidence size and fields, LOG_LEVEL=debug names each owner",
			account, rule.ID(), len(drops), drops[0].why))
	}
}

func writeOf(change Change) (storage.AWSIssueWrite, error) {
	record, err := Record(change.Issue)
	if err != nil {
		return storage.AWSIssueWrite{}, err
	}
	write := storage.AWSIssueWrite{Issue: record, Events: eventRecords(change.Events)}
	if change.Before != nil {
		write.Read, write.ReadOrg = change.Before.Version, change.Before.Org
	}
	return write, nil
}

// failureLog keeps a continuing failure to one line when it starts or its
// cause changes, then one line per failureLogEvery with a count.
type failureLog struct {
	mu   sync.Mutex
	seen map[string]*failureState
}

type failureState struct {
	cause   string
	since   time.Time
	logged  time.Time
	repeats int
}

// errInventory marks a failure to read the snapshot store.
var errInventory = errors.New("inventory unreadable")

// errConnected marks a failure to read the connector's account list.
var errConnected = errors.New("connector account list unreadable")

// failureLine is the default-level line for a failure: what failed, the
// cause class, the error, and what to check.
func failureLine(key string, err error) (cause, line string) {
	text := utils.RedactSecrets(utils.SafeErrorText(err))
	for _, marker := range []error{errInventory, errConnected} {
		text = strings.TrimPrefix(text, marker.Error()+": ")
	}
	switch {
	case errors.Is(err, errConnected):
		return "connector account list unreadable", "aws issues: connector account list unreadable: " + text +
			"; evaluation continues, but accounts and Regions removed from the connector are not resolved until it is read; check the AWS connector settings and their storage"
	case errors.Is(err, storage.ErrAWSIssueConflict):
		cause = "issues kept changing during the evaluation"
		return cause, "aws issues: cannot evaluate " + key + " (" + cause + "): " + text +
			"; issues keep their last state; it is retried on the next evaluation; check for a script or replica writing issues in a loop"
	case errors.Is(err, storage.ErrInvalidAWSIssue):
		cause = "the store refused the issue data"
		return cause, "aws issues: cannot evaluate " + key + " (" + cause + "): " + text +
			"; issues keep their last state; report it with the rule named in the debug log (LOG_LEVEL=debug)"
	case errors.Is(err, errInventory):
		cause = "inventory unreadable"
		return cause, "aws issues: cannot evaluate " + key + " (" + cause + "): " + text +
			"; issues keep their last state; check the AWS inventory storage"
	case errors.Is(err, ErrLockLost):
		cause = "replica lock lost"
		return cause, "aws issues: cannot evaluate " + key + " (" + cause + "): " + text +
			"; issues keep their last state; check the database connection"
	}
	cause = "storage unavailable"
	return cause, "aws issues: cannot evaluate " + key + " (" + cause + "): " + text +
		"; issues keep their last state; check the database connection and the storage settings"
}

// fail reports a failure of one step under key.
func (log *failureLog) fail(e *Evaluator, key string, err error, now time.Time) {
	cause, line := failureLine(key, err)
	log.report(e.logf, key, cause, now, line)
}

// report logs line when the failure under key starts or its cause
// changes, then at most once per failureLogEvery while it continues, with
// a count and the same text, so the repeat keeps the error and what to
// check.
func (log *failureLog) report(logf func(string, ...any), key, cause string, now time.Time, line string) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.seen == nil {
		log.seen = map[string]*failureState{}
	}
	state, ok := log.seen[key]
	switch {
	case !ok || state.cause != cause:
		log.seen[key] = &failureState{cause: cause, since: now, logged: now, repeats: 1}
		logf("%s", line)
	case now.Sub(state.logged) >= failureLogEvery:
		state.repeats++
		state.logged = now
		logf("%s (still failing, %d times since %s)", line, state.repeats, state.since.Format(time.RFC3339))
	default:
		state.repeats++
	}
}

// clear forgets the failure under key once its step succeeds, so the next
// failure logs at once.
func (log *failureLog) clear(key string) {
	log.mu.Lock()
	defer log.mu.Unlock()
	delete(log.seen, key)
}

// readsChanges reports whether rule judges the change feed: it lists it as
// an input or counts denied attempts.
func readsChanges(rule Rule) bool {
	return countsFailures(rule) || slices.ContainsFunc(rule.Inputs(), func(input Input) bool { return input.Service == snapshot.ChangeService })
}

// noStronger is assessed no stronger than whole. A rule judging the
// change feed reads the global pseudo-Region only through the account's
// global stream, while its feed is read in every Region: a Region whose
// feed was not read, or was read in part, holds the global issues too.
func noStronger(assessed, whole Assessed) Assessed {
	if whole.Assessment == AssessNotAssessed {
		whole.Baseline, whole.AccountWide, whole.ObservedAt = assessed.Baseline, assessed.AccountWide, assessed.ObservedAt
		return whole
	}
	if whole.Assessment == AssessPartial && assessed.Assessment == AssessComplete {
		assessed.Assessment = AssessPartial
		assessed.Missing = append(slices.Clone(assessed.Missing), whole.Missing...)
		assessed.Needs = append(slices.Clone(assessed.Needs), whole.Needs...)
	}
	return assessed
}
