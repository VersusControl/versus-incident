package storage

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/tenancy"

	// pgx stdlib driver — registers "pgx" with database/sql.
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// PostgresOptions configures the Postgres backend. The DSN may be left
// empty in code when the factory will fall back to the POSTGRES_DSN
// environment variable.
type PostgresOptions struct {
	DSN                    string // postgres connection string or DSN URL
	MaxOpenConns           int
	HistoryReadConcurrency int
	ObservationHeartbeat   string
	EvidenceRetention      string
	// EvidenceSaveChunk is the most journal records one save transaction
	// writes (1..1024, default 500). A larger capture is saved in several
	// transactions of at most this many records.
	EvidenceSaveChunk int
}

type postgresProvider struct {
	*sqlTables
	evidenceQueryMu         sync.Mutex
	evidenceQueries         map[string]evidenceCountSnapshot
	evidenceQueryGeneration uint64
	evidenceDeleting        int
	db                      *sql.DB
	historyDB               *sql.DB
	// historySaveDB holds the connections history saves and their
	// maintenance use, carved out of the configured total; nil when the
	// total is too small to split, and they share db.
	historySaveDB     *sql.DB
	maintenanceCancel context.CancelFunc
	maintenanceDone   chan struct{}
	// evidenceSingleStep reads the journal in one statement instead of a walk
	// over months; tests compare the two.
	evidenceSingleStep bool
	// evidenceMonthsListed, when set, runs after a journal read has listed
	// the months and before it reads any; tests change the months there.
	evidenceMonthsListed func()
	// evidenceCountRows counts the candidates history page counts have
	// read; tests check that a kept count reads none.
	evidenceCountRows atomic.Uint64
	// kubernetesPruneBeforeHeads, when set, runs after a cluster prune has
	// judged the blobs and before it deletes the row heads; tests change the
	// heads there.
	kubernetesPruneBeforeHeads func()
	// maintenanceLogMu guards the times maintenance last logged progress.
	maintenanceLogMu sync.Mutex
	headsLoggedAt    time.Time
	swapWaitLoggedAt time.Time
	// compactionLockedAt is when compaction last held the partition lock and
	// compactionWaitedAt when it last waited for it; compactionStalled
	// throttles the warning that retention is behind. maintenanceFailingSince
	// is when the background steps started failing, zero while they succeed,
	// and maintenanceStalled throttles the warning that they keep failing.
	// Guarded by maintenanceLogMu.
	compactionLockedAt      time.Time
	compactionWaitedAt      time.Time
	compactionStalled       *logging.Throttle
	maintenanceFailingSince time.Time
	maintenanceStalled      *logging.Throttle
	// evidenceClock, when set, replaces time.Now for maintenance's lock and
	// log bookkeeping; tests move it forward.
	evidenceClock        func() time.Time
	observationHeartbeat time.Duration
	writeMu              sync.Mutex
	amplifiedWrites      int
	evidenceRetention    time.Duration
	// thinning tracks observation thinning passes that ran out of time.
	thinning observationThinning
	// evidenceSaveChunk and evidenceSaveTimeout bound each save transaction.
	evidenceSaveChunk   int
	evidenceSaveTimeout time.Duration
	// incidentCountTimeout, when set, replaces IncidentCountTimeout as the
	// database limit for one incident count; tests shorten it.
	incidentCountTimeout time.Duration
	// incidentListTimeout, when set, replaces IncidentListTimeout; tests
	// shorten it.
	incidentListTimeout time.Duration
	// evidenceChunkFault lets in-package tests act inside one save
	// transaction, before it writes, for example to fail or delay it.
	evidenceChunkFault func(ctx context.Context, tx *sql.Tx, part, size int) error
	// catchUpBatches is, per scope key, the catch-up batch the scope's next
	// save applies, and catchUpStart, when set, the one a scope starts with;
	// guarded by writeMu.
	// inventoryReads joins overlapping page reads of one scope's inventory.
	inventoryReads inventoryReadMerge
	catchUpBatches map[string]catchUpState
	catchUpStart   int
	// evidenceSaveClock, when set, replaces time.Now for how long a save
	// took; tests choose the time each save takes.
	evidenceSaveClock func() time.Time
	// issueRead is what the last evidence save read, and how often saves
	// read issue payloads again after applying a capture; guarded by writeMu.
	issueRead evidenceIssueRead
	// sessionLocks counts the connections pinned by held session locks.
	sessionLocks sessionLockPool
	// incidentWrites holds one slot per incident write holding a shared
	// connection; nil leaves them unbounded.
	incidentWrites chan struct{}
}

var (
	_ ScopedIncidentPager                = (*postgresProvider)(nil)
	_ ScopedIncidentWindowCounter        = (*postgresProvider)(nil)
	_ ScopedIncidentServiceCounter       = (*postgresProvider)(nil)
	_ ScopedIncidentServiceSummaryReader = (*postgresProvider)(nil)
	_ ScopedAnalysisPager                = (*postgresProvider)(nil)
	_ ScopedAnalysisSearchPager          = (*postgresProvider)(nil)
	_ ScopedIncidentSearchPager          = (*postgresProvider)(nil)
	_ ScopedSearcher                     = (*postgresProvider)(nil)
	_ ScopedRangeLister                  = (*postgresProvider)(nil)
)

// DB implements the optional storage.SQLAccessor capability: it
// exposes the pooled *sql.DB so the enterprise module and the OSS Postgres
// catalog store can run their own migrations and typed queries on the same
// pool. The pool is owned by this provider — callers MUST NOT Close it.
func (p *postgresProvider) DB() *sql.DB { return p.db }

// tablesRead returns the table statements bound to the read pool, so an
// inventory read never takes a write connection and every statement sees a
// committed transaction only. Writes keep using the primary pool.
func (p *postgresProvider) tablesRead() *sqlTables {
	if p.historyDB == nil {
		return p.sqlTables
	}
	return &sqlTables{postgres: true, db: p.historyDB, rollupsReady: p.sqlTables.rollupsReady}
}

func (p *postgresProvider) AWSUnits(ctx context.Context, scope tenancy.OrgScope, query AWSUnitQuery) ([]AWSUnitStatus, error) {
	return p.tablesRead().AWSUnits(ctx, scope, query)
}

func (p *postgresProvider) AWSAccountView(ctx context.Context, scope tenancy.OrgScope, account string, asOf time.Time) (AWSSnapshotView, error) {
	return p.tablesRead().AWSAccountView(ctx, scope, account, asOf)
}

func (p *postgresProvider) AWSResources(ctx context.Context, scope tenancy.OrgScope, query AWSResourceQuery) ([]AWSResource, error) {
	return p.tablesRead().AWSResources(ctx, scope, query)
}

func (p *postgresProvider) AWSHealth(ctx context.Context, scope tenancy.OrgScope, query AWSHealthQuery) ([]AWSHealth, error) {
	return p.tablesRead().AWSHealth(ctx, scope, query)
}

func (p *postgresProvider) AWSSecurityFlags(ctx context.Context, scope tenancy.OrgScope, query AWSFlagQuery) ([]AWSSecurityFlag, error) {
	return p.tablesRead().AWSSecurityFlags(ctx, scope, query)
}

func (p *postgresProvider) AWSChanges(ctx context.Context, scope tenancy.OrgScope, query AWSChangeQuery) ([]AWSChange, error) {
	return p.tablesRead().AWSChanges(ctx, scope, query)
}

func (p *postgresProvider) AWSChangeCoverage(ctx context.Context, scope tenancy.OrgScope, account, region string) ([]AWSPairCoverage, error) {
	return p.tablesRead().AWSChangeCoverage(ctx, scope, account, region)
}

func (p *postgresProvider) AWSPairs(ctx context.Context, scope tenancy.OrgScope) ([]AWSPair, error) {
	return p.tablesRead().AWSPairs(ctx, scope)
}

func (p *postgresProvider) AWSChangeFeed(ctx context.Context, scope tenancy.OrgScope, query AWSChangeFeedQuery) (AWSChangeFeed, error) {
	return p.tablesRead().AWSChangeFeed(ctx, scope, query)
}

func (p *postgresProvider) AWSChangesByID(ctx context.Context, scope tenancy.OrgScope, ids []string) ([]AWSChange, error) {
	return p.tablesRead().AWSChangesByID(ctx, scope, ids)
}

func (p *postgresProvider) FinOpsCostLines(ctx context.Context, scope tenancy.OrgScope, query FinOpsCostQuery) ([]FinOpsCostLine, error) {
	return p.tablesRead().FinOpsCostLines(ctx, scope, query)
}

func (p *postgresProvider) FinOpsCostTotals(ctx context.Context, scope tenancy.OrgScope, query FinOpsCostQuery, groupBy ...FinOpsDimension) ([]FinOpsCostTotal, error) {
	return p.tablesRead().FinOpsCostTotals(ctx, scope, query, groupBy...)
}

func (p *postgresProvider) FinOpsIncreases(ctx context.Context, scope tenancy.OrgScope, query FinOpsIncreaseQuery) ([]FinOpsIncrease, error) {
	return p.tablesRead().FinOpsIncreases(ctx, scope, query)
}

func (p *postgresProvider) FinOpsSavingDecisions(ctx context.Context, scope tenancy.OrgScope) ([]FinOpsSavingDecision, error) {
	return p.tablesRead().FinOpsSavingDecisions(ctx, scope)
}

func (p *postgresProvider) FinOpsReport(ctx context.Context, scope tenancy.OrgScope, month string) (FinOpsReport, bool, error) {
	return p.tablesRead().FinOpsReport(ctx, scope, month)
}

func (p *postgresProvider) FinOpsReports(ctx context.Context, scope tenancy.OrgScope) ([]FinOpsReport, error) {
	return p.tablesRead().FinOpsReports(ctx, scope)
}

// defaultConnectBudget bounds the total time NewPostgres will spend retrying
// the initial Postgres reachability check before giving up. It is overridable
// per deployment via the POSTGRES_CONNECT_TIMEOUT env var.
const defaultConnectBudget = 60 * time.Second

// perPingTimeout bounds a single reachability probe so a black-holed host
// (dropped packets, wrong host, firewall) can never block on the OS TCP
// connect timeout — the probe fails fast and the retry loop logs and backs off.
const perPingTimeout = 5 * time.Second

const (
	defaultPostgresMaxOpenConns = 20
	defaultPostgresMaxIdleConns = 5
)

// connectBudget resolves the total connect budget from POSTGRES_CONNECT_TIMEOUT
// (a Go duration string such as "90s"), falling back to defaultConnectBudget
// when the var is unset, unparseable, or non-positive.
func connectBudget() time.Duration {
	raw := strings.TrimSpace(os.Getenv("POSTGRES_CONNECT_TIMEOUT"))
	if raw == "" {
		return defaultConnectBudget
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return defaultConnectBudget
	}
	return d
}

// redactDSN returns a safe "host:port/dbname" summary of a Postgres DSN for
// logs and errors. It NEVER returns the password: URL-form userinfo is stripped
// of its password and keyword-form drops the password= token entirely. If the
// DSN cannot be understood it returns the constant "postgres" rather than
// risk leaking any raw connection string.
func redactDSN(dsn string) string {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return "postgres"
	}
	// URL form: postgres://user:pass@host:5432/db?...
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil || u.Host == "" {
			return "postgres"
		}
		hostPort := u.Host
		db := strings.TrimPrefix(u.Path, "/")
		summary := hostPort
		if db != "" {
			summary = hostPort + "/" + db
		}
		if u.User != nil {
			if name := u.User.Username(); name != "" {
				summary = name + "@" + summary
			}
		}
		return summary
	}
	// Keyword form: host=... port=... dbname=... password=...
	var host, port, dbname string
	for _, field := range strings.Fields(dsn) {
		kv := strings.SplitN(field, "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch strings.ToLower(kv[0]) {
		case "host":
			host = kv[1]
		case "port":
			port = kv[1]
		case "dbname":
			dbname = kv[1]
		}
	}
	if host == "" {
		return "postgres"
	}
	summary := host
	if port != "" {
		summary = host + ":" + port
	}
	if dbname != "" {
		summary = summary + "/" + dbname
	}
	return summary
}

// dsnDBName extracts just the database name from a Postgres DSN (URL form
// postgres://…/dbname or keyword form dbname=…), returning "" when it cannot
// be determined. It shares the URL/keyword shapes with redactDSN but yields
// only the dbname so pgSetupHint can name the real database in its guide
// without ever touching the password.
func dsnDBName(dsn string) string {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return ""
	}
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return ""
		}
		return strings.TrimPrefix(u.Path, "/")
	}
	for _, field := range strings.Fields(dsn) {
		kv := strings.SplitN(field, "=", 2)
		if len(kv) == 2 && strings.ToLower(kv[0]) == "dbname" {
			return kv[1]
		}
	}
	return ""
}

// pgSetupHint returns an actionable, operator-facing provisioning guide when
// err is a Postgres login/permission failure, or "" for anything else. It
// inspects for the SQLSTATEs an operator hits when the role can't log in
// (28P01/28000), the database is missing (3D000), or the role lacks the
// GRANTs needed to migrate (42501/3F000 — the PostgreSQL 15+ "permission
// denied for schema public" case). The guide is STATIC text plus dbName only,
// so it can never leak a password or the DSN. dbName falls back to
// "versus_enterprise" when the connection string didn't name a database.
func pgSetupHint(err error, dbName string) string {
	if err == nil {
		return ""
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return ""
	}
	switch pgErr.Code {
	case "28P01", "28000", // auth failed: invalid_password / invalid_authorization
		"3D000",          // database does not exist: invalid_catalog_name
		"42501", "3F000": // missing GRANTs: insufficient_privilege / invalid_schema_name
	default:
		return ""
	}
	if strings.TrimSpace(dbName) == "" {
		dbName = "versus_enterprise"
	}
	return fmt.Sprintf(`postgres rejected the connection: the role/database may be missing or lack privileges.
Provision it once as a superuser (psql), substituting your own db / user / password:

  CREATE DATABASE %[1]s;
  CREATE USER versus WITH PASSWORD 'your_strong_password';
  GRANT ALL PRIVILEGES ON DATABASE %[1]s TO versus;
  \c %[1]s
  GRANT ALL ON SCHEMA public TO versus;   -- required on PostgreSQL 15+

On PostgreSQL 15+ the public schema no longer allows CREATE by default, so the
final grant (run while connected to %[1]s) is the usual fix for
"permission denied for schema public" during migration.`, dbName)
}

// NewPostgres opens a connection to Postgres, runs idempotent migrations,
// and returns a ready Provider. Callers must call Close when done.
// The shared pool is bounded to 20 open and 5 idle connections.
//
// The initial reachability check is bounded, retried, and logged so an
// unreachable or slow-to-start database can never turn into a silent restart
// loop: each probe is capped at perPingTimeout, the loop retries with backoff
// until the connectBudget is exhausted, and every attempt logs to stderr
// (captured by `docker logs`) using a redacted host:port/dbname target that
// never contains the password.
func NewPostgres(opts PostgresOptions) (Provider, error) {
	if opts.DSN == "" {
		return nil, fmt.Errorf("storage: postgres DSN is required (set POSTGRES_DSN)")
	}
	heartbeat := 5 * time.Minute
	rawHeartbeat := opts.ObservationHeartbeat
	if env := os.Getenv("KUBERNETES_EVIDENCE_OBSERVATION_HEARTBEAT"); env != "" {
		rawHeartbeat = env
	}
	if rawHeartbeat != "" {
		parsed, parseErr := time.ParseDuration(rawHeartbeat)
		if parseErr != nil || parsed < time.Second || parsed > 24*time.Hour {
			return nil, fmt.Errorf("storage: evidence observation heartbeat must be between 1s and 24h")
		}
		heartbeat = parsed
	}
	retention, err := evidenceRetentionOption(opts.EvidenceRetention)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("pgx", opts.DSN)
	if err != nil {
		return nil, fmt.Errorf("storage: open postgres: %w", err)
	}
	maxOpen := postgresPositiveOption(opts.MaxOpenConns, "POSTGRES_MAX_OPEN_CONNS", defaultPostgresMaxOpenConns)
	readConcurrency := postgresPositiveOption(opts.HistoryReadConcurrency, "POSTGRES_HISTORY_READ_CONCURRENCY", 8)
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(defaultPostgresMaxIdleConns)

	redacted := redactDSN(opts.DSN)
	dbName := dsnDBName(opts.DSN)
	budget := connectBudget()
	deadline := time.Now().Add(budget)

	log.Printf("storage: connecting to postgres at %s", redacted)

	var lastErr error
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), perPingTimeout)
		lastErr = db.PingContext(ctx)
		cancel()
		if lastErr == nil {
			log.Printf("storage: connected to postgres at %s", redacted)
			break
		}
		// Backoff grows linearly from ~1s and is capped at ~5s, but never
		// past the remaining budget.
		backoff := time.Duration(attempt) * time.Second
		if backoff > 5*time.Second {
			backoff = 5 * time.Second
		}
		if time.Now().Add(backoff).After(deadline) {
			if hint := pgSetupHint(lastErr, dbName); hint != "" {
				log.Printf("%s", hint)
			}
			_ = db.Close()
			return nil, fmt.Errorf("storage: cannot reach postgres at %s after %s: %w", redacted, budget, lastErr)
		}
		log.Printf("storage: cannot reach postgres at %s (attempt %d): %v; retrying in %s", redacted, attempt, lastErr, backoff)
		time.Sleep(backoff)
	}

	// Values outside 1..1024 fall back to the default.
	saveChunk := postgresPositiveOption(opts.EvidenceSaveChunk, "KUBERNETES_EVIDENCE_SAVE_CHUNK", defaultEvidenceSaveChunk)
	p := &postgresProvider{sqlTables: newPostgresTables(db), db: db, observationHeartbeat: heartbeat, evidenceRetention: retention, evidenceSaveChunk: saveChunk, evidenceSaveTimeout: defaultEvidenceSaveTimeout}
	if err := p.migrate(); err != nil {
		if hint := pgSetupHint(err, dbName); hint != "" {
			log.Printf("%s", hint)
		}
		_ = db.Close()
		return nil, fmt.Errorf("storage: postgres migrate: %w", err)
	}
	if err := assertTableSchema(context.Background(), db, true); err != nil {
		_ = db.Close()
		return nil, err
	}
	// History saves get connections of their own, taken from the configured
	// total so the database sees no more connections than before. Incident
	// writes wait on the incident table without a time limit by design, so a
	// stalled incident table holds their connections for as long as it
	// lasts; saves must keep committing then.
	shared := maxOpen
	if saves := historySaveConnections(maxOpen); saves > 0 {
		shared = maxOpen - saves
		p.historySaveDB, err = sql.Open("pgx", opts.DSN)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		p.historySaveDB.SetMaxOpenConns(saves)
		p.historySaveDB.SetMaxIdleConns(saves)
		db.SetMaxOpenConns(maxOpen - saves)
		db.SetMaxIdleConns(min(defaultPostgresMaxIdleConns, maxOpen-saves))
	}
	// For the same reason incident writes hold at most part of the shared
	// pool, so the rest stays free for the work that shares it.
	p.incidentWrites = make(chan struct{}, IncidentWriteConnections(shared))
	p.historyDB, err = sql.Open("pgx", opts.DSN)
	if err != nil {
		p.closeHistorySaveDB()
		_ = db.Close()
		return nil, err
	}
	p.historyDB.SetMaxOpenConns(readConcurrency)
	// Every history connection stays open: a reused plan is per connection,
	// and a new connection plans each statement again for every month.
	p.historyDB.SetMaxIdleConns(readConcurrency)
	if err := p.completeEvidenceBackfill(context.Background(), evidenceStartupBudget); err != nil {
		log.Printf("storage: evidence read-model conversion continues in background")
	}
	p.startEvidenceMaintenance()
	return p, nil
}

// historySaveConnections is how many of the total configured connections
// history saves and their maintenance get: a fifth, and at least two, so one
// save and one maintenance step never wait on each other. A cluster saves one
// capture at a time and a save holds its connection for well under a second
// a minute, so the default four serve many clusters; the shared pool keeps
// the other four fifths. A total under four is not split.
func historySaveConnections(total int) int {
	if total < 4 {
		return 0
	}
	return max(2, total/5)
}

// IncidentWriteConnections is how many connections of a shared pool of
// shared connections incident writes may hold at once: half, and at least
// one. An incident write waits on the incident table without a time limit,
// so on a stalled table, unbounded, they would take every shared connection
// and the reads other work makes under a deadline (scheduled jobs' settings,
// leases, counts) would time out waiting for one.
func IncidentWriteConnections(shared int) int {
	return max(1, shared/2)
}

// holdIncidentWrite waits for a free incident write slot and returns its
// release. The wait has no time limit, as the write itself has none: a
// caller is answered only once its row is written or the write failed.
func (p *postgresProvider) holdIncidentWrite() func() {
	if p.incidentWrites == nil {
		return func() {}
	}
	p.incidentWrites <- struct{}{}
	return func() { <-p.incidentWrites }
}

// evidenceSaveDB is the pool history saves and their maintenance use.
func (p *postgresProvider) evidenceSaveDB() *sql.DB {
	if p.historySaveDB != nil {
		return p.historySaveDB
	}
	return p.db
}

func (p *postgresProvider) closeHistorySaveDB() error {
	if p.historySaveDB == nil {
		return nil
	}
	return p.historySaveDB.Close()
}

// defaultEvidenceRetention is how long Kubernetes history is kept when no
// retention is configured. A retention of "0" keeps everything.
const defaultEvidenceRetention = 7 * 24 * time.Hour

// evidenceRetentionOption resolves the history retention: the environment
// overrides the configured value, and an empty value means the default.
func evidenceRetentionOption(configured string) (time.Duration, error) {
	raw := configured
	if env := os.Getenv("KUBERNETES_EVIDENCE_RETENTION"); env != "" {
		raw = env
	}
	if raw == "" {
		return defaultEvidenceRetention, nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed < 0 {
		return 0, fmt.Errorf("storage: invalid evidence retention duration")
	}
	return parsed, nil
}

func postgresPositiveOption(value int, env string, fallback int) int {
	if raw := os.Getenv(env); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 && parsed <= 1024 {
			return parsed
		}
	}
	if value > 0 && value <= 1024 {
		return value
	}
	return fallback
}

// evidenceHeadsWriter declares, for the rest of a transaction, that its
// journal writes keep the heads table current. A journal or heads write
// without it, such as one from a replica of an earlier release or a
// data-only restore, makes the database mark the scope's heads incomplete
// (migration 029), so saves look events up in the journal again until the
// background pass has given every current row its head.
const evidenceHeadsWriter = `SET LOCAL versus.evidence_heads='maintained'`

// evidenceReadPlanCacheMode makes history reads plan each statement for its
// values, so a statement over the partitioned observations covers only the
// months its bound values reach. A plan kept for reuse would cover every
// month, and a statistics refresh of any month, which autovacuum does
// regularly for the current one, would make every connection plan it again.
// Journal reads are the exception once the journal is partitioned: every one,
// ranged or not, walks the months in steps that name their partitions and
// keep their plans (journalWalkSettings), so a statistics refresh re-plans
// only the steps naming that month. History reads also never compile to
// machine code: a read returns a page, and compiling costs more than it saves.
const evidenceReadPlanCacheMode = "force_custom_plan"

func (p *postgresProvider) beginEvidenceRead(ctx context.Context) (*sql.Tx, error) {
	db := p.historyDB
	if db == nil {
		db = p.db
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `SET LOCAL statement_timeout='2s'; SET LOCAL jit=off; SET LOCAL plan_cache_mode=`+evidenceReadPlanCacheMode); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// migrationAdvisoryLockKey is the fixed 64-bit key dedicated to serializing
// Versus schema-migration runs across every process sharing one Postgres. The
// value is ASCII "VERSUSM1" (Versus schema Migration, v1) and MUST stay
// constant forever: every Versus migrator — the OSS runner here and any
// caller of WithMigrationLock — locks on this same key, so exactly one
// migrates at a time and the rest wait. Changing it would silently let two
// migrators run concurrently again.
const migrationAdvisoryLockKey int64 = 0x5645525355534D31

var migrationPools = struct {
	sync.Mutex
	locks map[*sql.DB]*migrationPoolLock
}{locks: map[*sql.DB]*migrationPoolLock{}}

type migrationPoolLock struct {
	sync.Mutex
	users int
}

// WithMigrationLock serializes a schema-migration run across every process
// that shares db's Postgres. It pins one pooled connection, takes a
// session-level pg_advisory_lock on the dedicated migrationAdvisoryLockKey,
// runs fn, then releases the lock — even if fn errors. When N replicas boot
// at once against a fresh database, exactly one acquires the lock and runs
// the DDL while the rest poll for the lock; once it releases, the losers
// proceed and find every table already present (the migrations are
// idempotent), so concurrent first-boot is deterministic and never hits the
// pg_type / pg_class catalog races that bare `CREATE TABLE IF NOT EXISTS`
// suffers under concurrency.
//
// The lock is released two ways for safety: an explicit pg_advisory_unlock and
// `defer conn.Close()` — closing the session drops every session-level
// advisory lock it held, so the lock is freed even if the unlock call itself
// errors. A subsequent (sequential) call therefore always acquires cleanly and
// never deadlocks. The helper is generic OSS storage hardening: it carries no
// tier or migration-set knowledge, so an enterprise migration runner sharing
// the same pool can wrap its own run in the same WithMigrationLock(db, …) call
// and serialize against the OSS run on this one key.
func WithMigrationLock(db *sql.DB, fn func() error) error {
	if db == nil {
		return fmt.Errorf("storage: migration lock: nil pool")
	}
	migrationPools.Lock()
	entry := migrationPools.locks[db]
	if entry == nil {
		entry = &migrationPoolLock{}
		migrationPools.locks[db] = entry
	}
	entry.users++
	migrationPools.Unlock()
	entry.Lock()
	defer func() {
		entry.Unlock()
		migrationPools.Lock()
		entry.users--
		if entry.users == 0 {
			delete(migrationPools.locks, db)
		}
		migrationPools.Unlock()
	}()
	// The advisory session is additional migration headroom, not the runtime
	// writer budget. Serialize reservation/restoration for this pool.
	limit := db.Stats().MaxOpenConnections
	if limit == 1 {
		db.SetMaxOpenConns(2)
		defer db.SetMaxOpenConns(1)
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("storage: migration lock: acquire connection: %w", err)
	}
	// Closing the pinned session releases any session-level advisory lock it
	// still holds, so the lock can never leak past this function.
	defer func() { _ = conn.Close() }()

	// Poll instead of blocking inside pg_advisory_lock: a waiting statement
	// holds a snapshot, and the holder's CREATE INDEX CONCURRENTLY waits for
	// every such snapshot, so blocked waiters would stall the holder forever.
	for {
		var acquired bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", migrationAdvisoryLockKey).Scan(&acquired); err != nil {
			return fmt.Errorf("storage: migration lock: acquire: %w", err)
		}
		if acquired {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer func() {
		_, _ = conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", migrationAdvisoryLockKey)
	}()
	// Online indexes may cover both the active parent and its copy target.
	// Freeze layout names across those statements without blocking writers,
	// which acquire the same shared layout lock.
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock_shared(6216456209771226)"); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(ctx, "SELECT pg_advisory_unlock_shared(6216456209771226)") }()

	return fn()
}

// ossMigrationLedger is the table RunSQLMigrations records applied OSS
// migration filenames in, so each file runs exactly once. It is a Go
// constant (never caller input), distinct from the enterprise ledger
// (versus_enterprise_schema_migrations) so the two migration sets track
// independently on the same pool.
const ossMigrationLedger = "versus_schema_migrations"

// migrate runs the OSS schema migrations under the shared migration advisory
// lock so concurrent first-boot replicas serialize instead of racing the
// Postgres catalog. The files are applied once each and tracked in the
// ledger by RunSQLMigrations, so a re-run is a no-op — which is REQUIRED now
// that migration 003 drops the whole-blob catalog table (an un-ledgered
// re-run would drop the typed tables on every boot).
func (p *postgresProvider) migrate() error {
	return WithMigrationLock(p.db, func() error {
		return RunSQLMigrations(p.db, migrationFiles, "migrations", ossMigrationLedger)
	})
}

// ---------------------------------------------------------------------------
// Blobs
//
// Each agent JSON document gets its own table so the schema mirrors the
// file backend's one-file-per-document layout (patterns.json → vs_patterns,
// shadow.json → vs_shadow, …). Any name without a dedicated table falls
// back to the shared vs_blobs table (e.g. the runtime AI cache). The table
// is always chosen from blobTables — a fixed allowlist — so it is never
// derived from caller input.
// ---------------------------------------------------------------------------

// blobTables maps a blob name to its dedicated Postgres table. Names not
// present here are stored in the shared vs_blobs table.
//
// "patterns" is deliberately ABSENT: the log-pattern catalog no longer
// rides a whole-blob table on Postgres. Migration 003 drops the old
// whole-blob vs_patterns and replaces it with the typed signal tables
// (vs_patterns root + vs_logs + vs_services); the Postgres catalog store
// (agent.NewPostgresCatalogStore) reads/writes those typed tables instead.
// Any residual whole-blob write under the "patterns" name (e.g. the file
// backend's inline path exercised on a Postgres deployment that has not
// installed the catalog store) falls back to vs_blobs, so nothing crashes.
var blobTables = map[string]string{
	"shadow":  "vs_shadow",
	"detect":  "vs_detect",
	"members": "vs_members",
	"teams":   "vs_teams",
}

// historyBlobPrefixes name the blobs the Kubernetes inventory and history
// save path writes: the inventory lease (also the saves' guard), the capture
// lease and the break-log settle admission, the first-publication marker,
// the namespace candidates a cycle probes, the capture state, the scope
// pointer each committed save confirms, and the note of a capture the store
// refused. History pages read the last two. The inventory and the break logs
// are in their own tables, written on the same pool
// (postgres_kubernetes_inventory.go, postgres_kubernetes_break_logs.go).
var historyBlobPrefixes = []string{"kubernetes/inventory-lease/", "kubernetes/capture-lease/", "kubernetes/break-settle-admission", "kubernetes/first-publication/", "kubernetes/namespace-candidates/", "kubernetes/capture-state/", "kubernetes/history-scope/", "kubernetes/history-save/"}

// blobDB returns the pool for a blob name or listing prefix: the history save
// pool for historyBlobPrefixes, after an optional "org/<org>/" namespace, and
// the shared pool for every other blob. A save is queued only after a
// publication succeeds and renews its lease while it runs, so those blobs
// share the saves' pool; on the shared pool, incident writes waiting on a
// stalled incident table could hold every connection and stop history.
func (p *postgresProvider) blobDB(name string) *sql.DB {
	rest := name
	if org, ok := strings.CutPrefix(rest, "org/"); ok {
		if _, after, found := strings.Cut(org, "/"); found {
			rest = after
		}
	}
	for _, prefix := range historyBlobPrefixes {
		if strings.HasPrefix(rest, prefix) {
			return p.evidenceSaveDB()
		}
	}
	return p.db
}

// blobTable returns the table backing name. The result is always one of
// the constant table names above (or "vs_blobs"), so callers may safely
// interpolate it into a query.
func blobTable(name string) string {
	if t, ok := blobTables[name]; ok {
		return t
	}
	return "vs_blobs"
}

func (p *postgresProvider) ReadBlob(name string) ([]byte, error) {
	return p.ReadBlobContext(context.Background(), name)
}

// ReadBlobContext reads a blob and stops when ctx ends or the blob operation
// bound passes, so a database that does not answer never holds the caller.
func (p *postgresProvider) ReadBlobContext(parent context.Context, name string) ([]byte, error) {
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	var data []byte
	q := fmt.Sprintf(`SELECT data FROM %s WHERE name = $1`, blobTable(name))
	err := p.blobDB(name).QueryRowContext(ctx, q, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // missing blob → nil,nil per Provider contract
	}
	if err != nil {
		return nil, fmt.Errorf("storage: read blob %q: %w", name, err)
	}
	return data, nil
}

func (p *postgresProvider) WriteBlob(name string, data []byte) error {
	return p.WriteBlobContext(context.Background(), name, data)
}

// WriteBlobContext writes a blob and stops when ctx ends or the blob operation
// bound passes.
func (p *postgresProvider) WriteBlobContext(parent context.Context, name string, data []byte) error {
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	q := fmt.Sprintf(`
		INSERT INTO %s (name, data, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (name) DO UPDATE
		SET data = EXCLUDED.data, updated_at = NOW()
	`, blobTable(name))
	if _, err := p.blobDB(name).ExecContext(ctx, q, name, data); err != nil {
		return fmt.Errorf("storage: write blob %q: %w", name, err)
	}
	return nil
}

// CreateBlobIfAbsent implements the optional storage.BlobCreator capability
// on the shared, multi-writer Postgres backend — the HA substrate.
// It is the atomic single-writer election: `INSERT … ON CONFLICT DO NOTHING`
// inserts only when the row is absent, so among N replicas racing to
// generate the same secret exactly one INSERT affects a row (written==true)
// and the rest no-op (written==false). The read-after-write confirms the
// authoritative row is durably present before returning, so the loser of the
// race can immediately ReadBlob(name) and adopt the winner's bytes. The table
// is chosen from the fixed blobTables allowlist (never caller input) and the
// name/data are bound as parameters, matching the package's parameterized-SQL
// convention.
func (p *postgresProvider) CreateBlobIfAbsent(name string, data []byte) (bool, error) {
	ins := fmt.Sprintf(`
		INSERT INTO %s (name, data, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (name) DO NOTHING
	`, blobTable(name))
	res, err := p.blobDB(name).Exec(ins, name, data)
	if err != nil {
		return false, fmt.Errorf("storage: create blob %q: %w", name, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: create blob %q rows: %w", name, err)
	}
	written := n == 1

	// Read-after-write: the authoritative row MUST exist now (we either
	// inserted it or a concurrent writer did). Confirming it before returning
	// guarantees the post-condition that ReadBlob(name) observes the one
	// surviving value for every caller.
	sel := fmt.Sprintf(`SELECT 1 FROM %s WHERE name = $1`, blobTable(name))
	var present int
	if err := p.blobDB(name).QueryRow(sel, name).Scan(&present); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("storage: create blob %q: row absent after write", name)
		}
		return false, fmt.Errorf("storage: create blob %q read-after-write: %w", name, err)
	}
	return written, nil
}

func (p *postgresProvider) CompareAndSwapBlob(name string, expected, replacement []byte) (bool, error) {
	return p.CompareAndSwapBlobContext(context.Background(), name, expected, replacement)
}

// CompareAndSwapBlobContext is CompareAndSwapBlob that stops when ctx ends or
// the blob operation bound passes.
func (p *postgresProvider) CompareAndSwapBlobContext(parent context.Context, name string, expected, replacement []byte) (bool, error) {
	ctx, cancel := blobOperationContext(parent)
	defer cancel()
	table := blobTable(name)
	if expected == nil {
		if replacement == nil {
			return false, nil
		}
		query := fmt.Sprintf(`
			INSERT INTO %s (name, data, updated_at)
			VALUES ($1, $2, NOW())
			ON CONFLICT (name) DO NOTHING
		`, table)
		result, err := p.blobDB(name).ExecContext(ctx, query, name, replacement)
		if err != nil {
			return false, fmt.Errorf("storage: compare-and-swap blob %q: %w", name, err)
		}
		rows, err := result.RowsAffected()
		return rows == 1, err
	}
	if replacement == nil {
		query := fmt.Sprintf(`DELETE FROM %s WHERE name = $1 AND data = $2`, table)
		result, err := p.blobDB(name).ExecContext(ctx, query, name, expected)
		if err != nil {
			return false, fmt.Errorf("storage: compare-and-swap blob %q: %w", name, err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return false, fmt.Errorf("storage: compare-and-swap blob %q rows: %w", name, err)
		}
		return rows == 1, nil
	}
	query := fmt.Sprintf(`
		UPDATE %s SET data = $3, updated_at = NOW()
		WHERE name = $1 AND data = $2
	`, table)
	result, err := p.blobDB(name).ExecContext(ctx, query, name, expected, replacement)
	if err != nil {
		return false, fmt.Errorf("storage: compare-and-swap blob %q: %w", name, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: compare-and-swap blob %q rows: %w", name, err)
	}
	return rows == 1, nil
}

// ListBlobs returns every blob whose name begins with prefix. A model-state
// namespace (models/<org>/<agent>/…) falls back to vs_blobs, but the scan
// spans every physical blob table so the enumeration is correct for any
// prefix. LIKE wildcards in the prefix are escaped so a literal '%' or '_'
// in a blob name (e.g. an org id) matches literally.
func (p *postgresProvider) ListBlobs(prefix string) ([]Blob, error) {
	like := escapeLike(prefix) + "%"
	var out []Blob
	for _, table := range allBlobTables() {
		q := fmt.Sprintf(`SELECT name, data FROM %s WHERE name LIKE $1 ESCAPE '\'`, table)
		rows, err := p.blobDB(prefix).Query(q, like)
		if err != nil {
			return nil, fmt.Errorf("storage: list blobs %s: %w", table, err)
		}
		for rows.Next() {
			var name string
			var data []byte
			if err := rows.Scan(&name, &data); err != nil {
				rows.Close()
				return nil, fmt.Errorf("storage: scan blob in %s: %w", table, err)
			}
			out = append(out, Blob{Name: name, Data: data})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("storage: list blobs %s: %w", table, err)
		}
	}
	return out, nil
}

func (p *postgresProvider) ListBlobsPage(ctx context.Context, prefix, cursor string, limit int) ([]Blob, error) {
	page, err := p.ListBlobsPageBounded(ctx, prefix, cursor, limit)
	return page.Blobs, err
}

func (p *postgresProvider) ListBlobsPageBounded(ctx context.Context, prefix, cursor string, limit int) (BlobPage, error) {
	if err := ctx.Err(); err != nil {
		return BlobPage{}, err
	}
	if limit <= 0 {
		return BlobPage{Done: true}, nil
	}
	like := escapeLike(prefix) + "%"
	parts := make([]string, 0, len(allBlobTables()))
	for _, table := range allBlobTables() {
		parts = append(parts, fmt.Sprintf(`SELECT name, data FROM %s WHERE name LIKE $1 ESCAPE '\' AND name > $2`, table))
	}
	query := `SELECT name, data FROM (` + strings.Join(parts, ` UNION ALL `) + `) AS blobs ORDER BY name LIMIT $3`
	rows, err := p.blobDB(prefix).QueryContext(ctx, query, like, cursor, limit)
	if err != nil {
		return BlobPage{}, fmt.Errorf("storage: page blobs: %w", err)
	}
	defer rows.Close()
	out := make([]Blob, 0, limit)
	var bytesRead int64
	for rows.Next() {
		var blob Blob
		if err := rows.Scan(&blob.Name, &blob.Data); err != nil {
			return BlobPage{}, fmt.Errorf("storage: scan blob page: %w", err)
		}
		bytesRead += int64(len(blob.Data))
		out = append(out, blob)
	}
	if err := rows.Err(); err != nil {
		return BlobPage{}, fmt.Errorf("storage: page blob rows: %w", err)
	}
	next := cursor
	if len(out) > 0 {
		next = out[len(out)-1].Name
	}
	return BlobPage{Blobs: out, Next: next, Scanned: len(out), Bytes: bytesRead, Done: len(out) < limit}, nil
}

// escapeLike escapes the SQL LIKE metacharacters in s so it is matched as a
// literal prefix. Pairs with the `ESCAPE '\'` clause in ListBlobs.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// ---------------------------------------------------------------------------
// Incidents
//
// Every IncidentRecord property is persisted in its own typed column on
// vs_incidents — the legacy `data` JSONB blob is neither read nor written by
// this backend. The write path is a full-column upsert; every read selects the
// explicit columns and scans them back into the record. String slices are
// stored in native TEXT[] columns and the arbitrary Content map in a JSONB
// column.
// ---------------------------------------------------------------------------

// incidentColumns is the SELECT list every incident read uses. The two array
// columns are wrapped in to_jsonb(...) so the pgx stdlib driver returns them as
// JSON bytes we unmarshal into []string (the driver otherwise surfaces a
// TEXT[] as its raw Postgres text form). Content is already JSONB. The order
// here MUST match the Scan order in scanIncidentRow.
const incidentColumns = `id, created_at, acked_at, org_id, team_id, title,
	source, service, origin, resolved,
	to_jsonb(channels_enabled)    AS channels_enabled,
	to_jsonb(channels_notified)   AS channels_notified,
	oncall_triggered, oncall_error, notify_status, notify_error,
	resolved_at, content, assigned_team_id,
	to_jsonb(assigned_member_ids) AS assigned_member_ids,
	detection_fingerprint, detection_episode_id, occurrence_count,
	detection_first_seen, detection_last_seen,
	highest_observed_severity, highest_notified_severity`

// rowScanner is satisfied by both *sql.Row and *sql.Rows, so scanIncidentRow
// serves the single-row GetIncident path and the multi-row list/search paths
// without duplication.
type rowScanner interface {
	Scan(dest ...any) error
}

// utcPtr returns a UTC copy of t, or nil when t is nil, so a nil *time.Time
// binds as SQL NULL and a set one binds as a normalized timestamptz.
func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// textArrayParam prepares a string slice for binding to a TEXT[] column. An
// empty or nil slice binds as SQL NULL (via an untyped nil) so it round-trips
// back to a nil slice; a non-empty slice is passed straight through and the
// pgx driver encodes it as a Postgres array.
func textArrayParam(s []string) any {
	if len(s) == 0 {
		return nil
	}
	return s
}

// marshalIncidentContent renders the Content map for the JSONB column. An
// empty or nil map binds as SQL NULL so it reads back as a nil map.
func marshalIncidentContent(m map[string]interface{}) (any, error) {
	if len(m) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// jsonStringSlice decodes a to_jsonb(TEXT[]) column back into a string slice.
// A NULL column (raw is empty) yields a nil slice.
func jsonStringSlice(raw []byte) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// unmarshalIncidentContent decodes the JSONB content column. A NULL column or
// a JSON null yields a nil map.
func unmarshalIncidentContent(raw []byte) (map[string]interface{}, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out map[string]interface{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *postgresProvider) SaveIncident(rec *IncidentRecord) error {
	if rec == nil || rec.ID == "" {
		return fmt.Errorf("storage: SaveIncident: missing id")
	}
	rec.OrgID = NormalizeOrgID(rec.OrgID)
	rec.Service = rec.ServiceLabel()
	content, err := marshalIncidentContent(rec.Content)
	if err != nil {
		return fmt.Errorf("storage: marshal incident content: %w", err)
	}
	release := p.holdIncidentWrite()
	defer release()
	// Full-column upsert: this is the one incident write path (create, resolve,
	// and ack all funnel through it), so every column is (re)written from the
	// record ON CONFLICT and the row never drifts. Origin is persisted as the
	// EffectiveOrigin so a legacy-derived origin is stamped explicitly.
	_, err = p.db.Exec(`
		INSERT INTO vs_incidents (
			id, created_at, acked_at, org_id, team_id, title, source, service,
			origin, resolved, channels_enabled, channels_notified,
			oncall_triggered, oncall_error, notify_status, notify_error,
			resolved_at, content, assigned_team_id, assigned_member_ids,
			detection_fingerprint, detection_episode_id, occurrence_count,
			detection_first_seen, detection_last_seen,
			highest_observed_severity, highest_notified_severity
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8,
			$9, $10, $11, $12,
			$13, $14, $15, $16,
			$17, $18, $19, $20,
			NULLIF($21, ''), NULLIF($22, ''), $23, $24, $25, $26, $27
		)
		ON CONFLICT (id) DO UPDATE SET
			created_at          = EXCLUDED.created_at,
			acked_at            = EXCLUDED.acked_at,
			org_id              = EXCLUDED.org_id,
			team_id             = EXCLUDED.team_id,
			title               = EXCLUDED.title,
			source              = EXCLUDED.source,
			service             = EXCLUDED.service,
			origin              = EXCLUDED.origin,
			resolved            = EXCLUDED.resolved,
			channels_enabled    = CASE WHEN vs_incidents.detection_episode_id = EXCLUDED.detection_episode_id
				THEN vs_incidents.channels_enabled ELSE EXCLUDED.channels_enabled END,
			channels_notified   = CASE WHEN vs_incidents.detection_episode_id = EXCLUDED.detection_episode_id
				THEN vs_incidents.channels_notified ELSE EXCLUDED.channels_notified END,
			oncall_triggered    = CASE WHEN vs_incidents.detection_episode_id = EXCLUDED.detection_episode_id
				THEN vs_incidents.oncall_triggered ELSE EXCLUDED.oncall_triggered END,
			oncall_error        = CASE WHEN vs_incidents.detection_episode_id = EXCLUDED.detection_episode_id
				THEN vs_incidents.oncall_error ELSE EXCLUDED.oncall_error END,
			notify_status       = CASE WHEN vs_incidents.detection_episode_id = EXCLUDED.detection_episode_id
				THEN vs_incidents.notify_status ELSE EXCLUDED.notify_status END,
			notify_error        = CASE WHEN vs_incidents.detection_episode_id = EXCLUDED.detection_episode_id
				THEN vs_incidents.notify_error ELSE EXCLUDED.notify_error END,
			resolved_at         = EXCLUDED.resolved_at,
			content             = CASE
				WHEN vs_incidents.detection_episode_id = EXCLUDED.detection_episode_id
				THEN jsonb_set(COALESCE(vs_incidents.content, '{}'::jsonb), '{Frequency}',
					to_jsonb(GREATEST(COALESCE(vs_incidents.occurrence_count, 0), COALESCE(EXCLUDED.occurrence_count, 0))), true)
				ELSE EXCLUDED.content
			END,
			assigned_team_id    = EXCLUDED.assigned_team_id,
			assigned_member_ids = EXCLUDED.assigned_member_ids,
			detection_fingerprint = EXCLUDED.detection_fingerprint,
			detection_episode_id = EXCLUDED.detection_episode_id,
			occurrence_count = CASE WHEN vs_incidents.detection_episode_id = EXCLUDED.detection_episode_id
				THEN GREATEST(COALESCE(vs_incidents.occurrence_count, 0), COALESCE(EXCLUDED.occurrence_count, 0))
				ELSE EXCLUDED.occurrence_count END,
			detection_first_seen = CASE WHEN vs_incidents.detection_episode_id = EXCLUDED.detection_episode_id
				THEN LEAST(vs_incidents.detection_first_seen, EXCLUDED.detection_first_seen)
				ELSE EXCLUDED.detection_first_seen END,
			detection_last_seen = CASE WHEN vs_incidents.detection_episode_id = EXCLUDED.detection_episode_id
				THEN GREATEST(vs_incidents.detection_last_seen, EXCLUDED.detection_last_seen)
				ELSE EXCLUDED.detection_last_seen END,
			highest_observed_severity = CASE
				WHEN vs_incidents.detection_episode_id = EXCLUDED.detection_episode_id AND
					(CASE vs_incidents.highest_observed_severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END) >
					(CASE EXCLUDED.highest_observed_severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END)
				THEN vs_incidents.highest_observed_severity ELSE EXCLUDED.highest_observed_severity END,
			highest_notified_severity = CASE
				WHEN vs_incidents.detection_episode_id = EXCLUDED.detection_episode_id AND
					(CASE vs_incidents.highest_notified_severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END) >
					(CASE EXCLUDED.highest_notified_severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END)
				THEN vs_incidents.highest_notified_severity ELSE EXCLUDED.highest_notified_severity END
	`,
		rec.ID, rec.CreatedAt.UTC(), utcPtr(rec.AckedAt), rec.OrgID, rec.TeamID,
		rec.Title, rec.Source, rec.Service, rec.EffectiveOrigin(), rec.Resolved,
		textArrayParam(rec.ChannelsEnabled), textArrayParam(rec.ChannelsNotified),
		rec.OnCallTriggered, rec.OnCallError, rec.NotifyStatus, rec.NotifyError,
		utcPtr(rec.ResolvedAt), content, rec.AssignedTeamID,
		textArrayParam(rec.AssignedMemberIDs),
		rec.DetectionFingerprint, rec.DetectionEpisodeID, rec.OccurrenceCount,
		utcPtr(rec.DetectionFirstSeen), utcPtr(rec.DetectionLastSeen),
		rec.HighestObservedSeverity, rec.HighestNotifiedSeverity,
	)
	if err != nil {
		return fmt.Errorf("storage: save incident: %w", err)
	}
	// The database keeps incident history unbounded; retention is a
	// deliberate policy applied through the storage.Lifecycle purge
	// primitive rather than an implicit drop on every save.
	return nil
}

func (p *postgresProvider) SaveDetectionIncident(rec *IncidentRecord) error {
	if rec == nil || rec.ID == "" {
		return fmt.Errorf("storage: SaveDetectionIncident: missing id")
	}
	rec.OrgID = NormalizeOrgID(rec.OrgID)
	rec.Service = rec.ServiceLabel()
	content, err := marshalIncidentContent(rec.Content)
	if err != nil {
		return fmt.Errorf("storage: marshal detection incident content: %w", err)
	}
	release := p.holdIncidentWrite()
	defer release()
	_, err = p.db.Exec(`
		INSERT INTO vs_incidents (
			id, created_at, acked_at, org_id, team_id, title, source, service,
			origin, resolved, channels_enabled, channels_notified,
			oncall_triggered, oncall_error, notify_status, notify_error,
			resolved_at, content, assigned_team_id, assigned_member_ids,
			detection_fingerprint, detection_episode_id, occurrence_count,
			detection_first_seen, detection_last_seen,
			highest_observed_severity, highest_notified_severity
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8,
			$9, $10, $11, $12, $13, $14, $15, $16,
			$17, $18, $19, $20, NULLIF($21, ''), NULLIF($22, ''), $23,
			$24, $25, $26, $27
		)
		ON CONFLICT (id) DO UPDATE SET
			title = EXCLUDED.title,
			source = EXCLUDED.source,
			service = EXCLUDED.service,
			origin = EXCLUDED.origin,
			channels_enabled = CASE WHEN EXCLUDED.notify_status = '' THEN vs_incidents.channels_enabled ELSE EXCLUDED.channels_enabled END,
			channels_notified = CASE WHEN EXCLUDED.notify_status = '' THEN vs_incidents.channels_notified ELSE EXCLUDED.channels_notified END,
			oncall_triggered = CASE WHEN EXCLUDED.notify_status = '' THEN vs_incidents.oncall_triggered ELSE EXCLUDED.oncall_triggered END,
			oncall_error = CASE WHEN EXCLUDED.notify_status = '' THEN vs_incidents.oncall_error ELSE EXCLUDED.oncall_error END,
			notify_status = CASE WHEN EXCLUDED.notify_status = '' THEN vs_incidents.notify_status ELSE EXCLUDED.notify_status END,
			notify_error = CASE WHEN EXCLUDED.notify_status = '' THEN vs_incidents.notify_error ELSE EXCLUDED.notify_error END,
			content = COALESCE(vs_incidents.content, '{}'::jsonb) || COALESCE(EXCLUDED.content, '{}'::jsonb) ||
				CASE GREATEST(
					CASE vs_incidents.highest_observed_severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END,
					CASE vs_incidents.highest_notified_severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END,
					CASE EXCLUDED.highest_observed_severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END,
					CASE EXCLUDED.highest_notified_severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END
				)
					WHEN 4 THEN jsonb_build_object('Severity', 'critical')
					WHEN 3 THEN jsonb_build_object('Severity', 'high')
					WHEN 2 THEN jsonb_build_object('Severity', 'medium')
					WHEN 1 THEN jsonb_build_object('Severity', 'low')
					ELSE '{}'::jsonb
				END,
			detection_fingerprint = EXCLUDED.detection_fingerprint,
			detection_episode_id = EXCLUDED.detection_episode_id,
			occurrence_count = GREATEST(COALESCE(vs_incidents.occurrence_count, 0), COALESCE(EXCLUDED.occurrence_count, 0)),
			detection_first_seen = LEAST(vs_incidents.detection_first_seen, EXCLUDED.detection_first_seen),
			detection_last_seen = GREATEST(vs_incidents.detection_last_seen, EXCLUDED.detection_last_seen),
			highest_observed_severity = CASE
				WHEN (CASE vs_incidents.highest_observed_severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END) >
					(CASE EXCLUDED.highest_observed_severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END)
				THEN vs_incidents.highest_observed_severity ELSE EXCLUDED.highest_observed_severity END,
			highest_notified_severity = CASE
				WHEN (CASE vs_incidents.highest_notified_severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END) >
					(CASE EXCLUDED.highest_notified_severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END)
				THEN vs_incidents.highest_notified_severity ELSE EXCLUDED.highest_notified_severity END
	`, rec.ID, rec.CreatedAt.UTC(), utcPtr(rec.AckedAt), rec.OrgID, rec.TeamID,
		rec.Title, rec.Source, rec.Service, rec.EffectiveOrigin(), rec.Resolved,
		textArrayParam(rec.ChannelsEnabled), textArrayParam(rec.ChannelsNotified),
		rec.OnCallTriggered, rec.OnCallError, rec.NotifyStatus, rec.NotifyError,
		utcPtr(rec.ResolvedAt), content, rec.AssignedTeamID, textArrayParam(rec.AssignedMemberIDs),
		rec.DetectionFingerprint, rec.DetectionEpisodeID, rec.OccurrenceCount,
		utcPtr(rec.DetectionFirstSeen), utcPtr(rec.DetectionLastSeen),
		rec.HighestObservedSeverity, rec.HighestNotifiedSeverity)
	if err != nil {
		return fmt.Errorf("storage: save detection incident: %w", err)
	}
	return nil
}

func (p *postgresProvider) UpdateIncidentAck(id string, ackedAt time.Time) error {
	t := ackedAt.UTC()
	release := p.holdIncidentWrite()
	defer release()
	res, err := p.db.Exec(
		`UPDATE vs_incidents SET acked_at = $2 WHERE id = $1`, id, t,
	)
	if err != nil {
		return fmt.Errorf("storage: ack update: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *postgresProvider) GetIncident(id string) (*IncidentRecord, error) {
	row := p.db.QueryRow(
		`SELECT `+incidentColumns+` FROM vs_incidents WHERE id = $1`, id,
	)
	rec, err := scanIncidentRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("storage: get incident: %w", err)
	}
	return rec, nil
}

func (p *postgresProvider) ListIncidents(limit int) ([]*IncidentRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if limit > 0 {
		rows, err = p.db.Query(
			`SELECT `+incidentColumns+` FROM vs_incidents ORDER BY created_at DESC LIMIT $1`, limit,
		)
	} else {
		rows, err = p.db.Query(
			`SELECT ` + incidentColumns + ` FROM vs_incidents ORDER BY created_at DESC`,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("storage: list incidents: %w", err)
	}
	defer rows.Close()
	return scanIncidentRows(rows)
}

func (p *postgresProvider) listIncidentsForScope(scope tenancy.OrgScope, limit int) ([]*IncidentRecord, error) {
	base := `SELECT ` + incidentColumns + ` FROM vs_incidents
		WHERE org_id = ANY($1) ORDER BY created_at DESC`
	var (
		rows *sql.Rows
		err  error
	)
	if limit > 0 {
		rows, err = p.db.Query(base+` LIMIT $2`, scope.OrgIDs(), limit)
	} else {
		rows, err = p.db.Query(base, scope.OrgIDs())
	}
	if err != nil {
		return nil, fmt.Errorf("storage: list scoped incidents: %w", err)
	}
	defer rows.Close()
	return scanIncidentRows(rows)
}

// ListIncidentsInRange returns the default organization window.
func (p *postgresProvider) ListIncidentsInRange(start, end time.Time, limit int) ([]*IncidentRecord, error) {
	return p.ListIncidentsInRangeForScope(tenancy.DefaultOrgScope(), start, end, limit)
}

// ListIncidentsInRangeForScope pushes the organization and [start,end) bounds
// into Postgres. A zero end leaves the upper bound open.
func (p *postgresProvider) ListIncidentsInRangeForScope(scope tenancy.OrgScope, start, end time.Time, limit int) ([]*IncidentRecord, error) {
	var upperBound any
	if !end.IsZero() {
		upperBound = end.UTC()
	}
	rows, err := p.db.Query(`SELECT `+incidentColumns+` FROM vs_incidents
		WHERE org_id = ANY($1) AND created_at >= $2
		  AND ($3::timestamptz IS NULL OR created_at < $3)
		ORDER BY created_at DESC
		LIMIT NULLIF($4, 0)`, scope.OrgIDs(), start.UTC(), upperBound, max(limit, 0))
	if err != nil {
		return nil, fmt.Errorf("storage: list incidents in scoped range: %w", err)
	}
	defer rows.Close()
	return scanIncidentRows(rows)
}

// scanIncidentRow reads one row selected via incidentColumns into an
// IncidentRecord. Nullable columns scan through sql.Null* / []byte holders so
// a NULL becomes the field's zero value (empty string, nil slice, nil map).
func scanIncidentRow(sc rowScanner) (*IncidentRecord, error) {
	var (
		rec                  IncidentRecord
		ackedAt              sql.NullTime
		resolvedAt           sql.NullTime
		teamID               sql.NullString
		title                sql.NullString
		source               sql.NullString
		service              sql.NullString
		origin               sql.NullString
		oncallTrig           sql.NullBool
		oncallErr            sql.NullString
		notifyStat           sql.NullString
		notifyErr            sql.NullString
		assignTeam           sql.NullString
		chEnabled            []byte
		chNotified           []byte
		assignedIDs          []byte
		content              []byte
		detectionFingerprint sql.NullString
		detectionEpisodeID   sql.NullString
		occurrenceCount      sql.NullInt64
		detectionFirstSeen   sql.NullTime
		detectionLastSeen    sql.NullTime
		highestObserved      sql.NullString
		highestNotified      sql.NullString
	)
	if err := sc.Scan(
		&rec.ID, &rec.CreatedAt, &ackedAt, &rec.OrgID, &teamID, &title,
		&source, &service, &origin, &rec.Resolved,
		&chEnabled, &chNotified,
		&oncallTrig, &oncallErr, &notifyStat, &notifyErr,
		&resolvedAt, &content, &assignTeam, &assignedIDs,
		&detectionFingerprint, &detectionEpisodeID, &occurrenceCount,
		&detectionFirstSeen, &detectionLastSeen, &highestObserved, &highestNotified,
	); err != nil {
		return nil, err
	}
	rec.CreatedAt = rec.CreatedAt.UTC()
	if ackedAt.Valid {
		t := ackedAt.Time.UTC()
		rec.AckedAt = &t
	}
	if resolvedAt.Valid {
		t := resolvedAt.Time.UTC()
		rec.ResolvedAt = &t
	}
	rec.TeamID = teamID.String
	rec.Title = title.String
	rec.Source = source.String
	rec.Service = service.String
	rec.Origin = origin.String
	rec.OnCallTriggered = oncallTrig.Bool
	rec.OnCallError = oncallErr.String
	rec.NotifyStatus = notifyStat.String
	rec.NotifyError = notifyErr.String
	rec.AssignedTeamID = assignTeam.String
	rec.DetectionFingerprint = detectionFingerprint.String
	rec.DetectionEpisodeID = detectionEpisodeID.String
	rec.OccurrenceCount = occurrenceCount.Int64
	rec.HighestObservedSeverity = highestObserved.String
	rec.HighestNotifiedSeverity = highestNotified.String
	if detectionFirstSeen.Valid {
		t := detectionFirstSeen.Time.UTC()
		rec.DetectionFirstSeen = &t
	}
	if detectionLastSeen.Valid {
		t := detectionLastSeen.Time.UTC()
		rec.DetectionLastSeen = &t
	}

	var err error
	if rec.ChannelsEnabled, err = jsonStringSlice(chEnabled); err != nil {
		return nil, fmt.Errorf("decode channels_enabled: %w", err)
	}
	if rec.ChannelsNotified, err = jsonStringSlice(chNotified); err != nil {
		return nil, fmt.Errorf("decode channels_notified: %w", err)
	}
	if rec.AssignedMemberIDs, err = jsonStringSlice(assignedIDs); err != nil {
		return nil, fmt.Errorf("decode assigned_member_ids: %w", err)
	}
	if rec.Content, err = unmarshalIncidentContent(content); err != nil {
		return nil, fmt.Errorf("decode content: %w", err)
	}
	return &rec, nil
}

func scanIncidentRows(rows *sql.Rows) ([]*IncidentRecord, error) {
	var out []*IncidentRecord
	for rows.Next() {
		rec, err := scanIncidentRow(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan incident row: %w", err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// CountIncidents implements the optional storage.IncidentPager capability:
// the per-origin tally and grand total of UNRESOLVED (open) incidents in one
// COUNT query, without shipping a single row to Go. Counts reflect open work,
// so resolved incidents are excluded (WHERE resolved = false); the badge shows
// the backlog, not the full history. The per-origin split reads the promoted
// origin column, and the unresolved predicate is served by the partial
// unresolved index so the count stays index-backed on a large history.
func (p *postgresProvider) CountIncidents() (IncidentCounts, error) {
	return p.CountIncidentsForScope(tenancy.DefaultOrgScope())
}

// CountIncidentsForScope counts unresolved incidents in the ordered read scope.
func (p *postgresProvider) CountIncidentsForScope(scope tenancy.OrgScope) (IncidentCounts, error) {
	const q = `
		SELECT
			COUNT(*) FILTER (WHERE origin = 'ai_detect') AS ai,
			COUNT(*) FILTER (WHERE origin = 'webhook')   AS webhook,
			COUNT(*)                                      AS total
		FROM vs_incidents
		WHERE org_id = ANY($1) AND resolved = false`
	var c IncidentCounts
	if err := p.withCountDeadline(context.Background(), "count incidents", func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, q, scope.OrgIDs()).Scan(&c.AIDetect, &c.Webhook, &c.Total)
	}); err != nil {
		return IncidentCounts{}, err
	}
	return c, nil
}

// CountIncidentsByStatus implements the optional storage.IncidentPager
// capability: the whole-set per-origin × per-status tally in ONE COUNT query,
// without shipping a single row to Go. The per-status buckets read the
// promoted resolved / acked_at columns and the per-origin split reads the
// promoted origin column, so the whole query is index-friendly. Only the
// whole-set totals and the ai_detect slice are counted in SQL; webhook is
// derived as (total − ai_detect) by AssembleStatusCounts so a legacy row with
// an empty origin — which classifies as webhook via EffectiveOrigin — is
// counted as webhook here too, keeping AIDetect + Webhook == Total.
func (p *postgresProvider) CountIncidentsByStatus() (IncidentStatusCounts, error) {
	return p.CountIncidentsByStatusForScope(tenancy.DefaultOrgScope())
}

// CountIncidentsByStatusForScope counts each status across the read scope.
func (p *postgresProvider) CountIncidentsByStatusForScope(scope tenancy.OrgScope) (IncidentStatusCounts, error) {
	return p.CountIncidentsByStatusSinceForScopeContext(context.Background(), scope, time.Time{})
}

// CountIncidentsByStatusSince implements storage.IncidentWindowCounter: the
// same single COUNT/FILTER pass bounded to a recent window. A zero since is
// unbounded and delegates, so the two can never disagree.
func (p *postgresProvider) CountIncidentsByStatusSince(since time.Time) (IncidentStatusCounts, error) {
	return p.CountIncidentsByStatusSinceForScope(tenancy.DefaultOrgScope(), since)
}

// CountIncidentsByStatusSinceForScope applies the same scope to a recent window.
func (p *postgresProvider) CountIncidentsByStatusSinceForScope(scope tenancy.OrgScope, since time.Time) (IncidentStatusCounts, error) {
	return p.CountIncidentsByStatusSinceForScopeContext(context.Background(), scope, since)
}

func (p *postgresProvider) CountIncidentsByServiceSince(orgID, service string, since time.Time) (int, map[string]int, error) {
	return p.CountIncidentsByServiceSinceForScope(tenancy.NewOrgScope(orgID), service, since)
}

// CountIncidentsByServiceSinceForScope counts a logical service across the scope.
func (p *postgresProvider) CountIncidentsByServiceSinceForScope(scope tenancy.OrgScope, service string, since time.Time) (int, map[string]int, error) {
	const q = `
		SELECT COALESCE(severity, ''), COUNT(*)
		FROM (
			SELECT COALESCE(
				jsonb_path_query_first(content, '$.keyvalue() ? (@.key like_regex "^(Severity|severity|level|priority)$" flag "i").value') #>> '{}',
				jsonb_path_query_first(content, '$.keyvalue() ? (@.key like_regex "^(labels|commonLabels)$" flag "i").value.keyvalue() ? (@.key like_regex "^(Severity|severity|level|priority)$" flag "i").value', '{}', true) #>> '{}',
				jsonb_path_query_first(content, '$ ? ((@.keyvalue() ? (@.key like_regex "^alerts$" flag "i")).value.type() == "array" && (!exists(@.keyvalue() ? (@.key like_regex "^commonLabels$" flag "i" && @.value.type() == "object")) || (@.keyvalue() ? (@.key like_regex "^alerts$" flag "i")).value.size() == 1)).keyvalue() ? (@.key like_regex "^alerts$" flag "i").value[0] ? (@.type() == "object").keyvalue() ? (@.key like_regex "^labels$" flag "i").value.keyvalue() ? (@.key like_regex "^(Severity|severity|level|priority)$" flag "i").value', '{}', true) #>> '{}',
				jsonb_path_query_first(content, '$.keyvalue() ? (@.key like_regex "^Trigger$" flag "i").value.keyvalue() ? (@.key like_regex "^Dimensions$" flag "i").value[*] ? (@.keyvalue() ? (@.key like_regex "^Name$" flag "i").value like_regex "^(Severity|severity|level|priority)$" flag "i").keyvalue() ? (@.key like_regex "^Value$" flag "i").value', '{}', true) #>> '{}'
			) AS severity
			FROM vs_incidents
			WHERE org_id = ANY($1) AND service = $2 AND created_at >= $3
		) scoped
		GROUP BY severity`
	var count int
	var severities map[string]int
	err := p.withCountDeadline(context.Background(), "count incidents by service since", func(ctx context.Context, tx *sql.Tx) error {
		count, severities = 0, make(map[string]int)
		rows, err := tx.QueryContext(ctx, q, scope.OrgIDs(), service, since.UTC())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var severity string
			var n int
			if err := rows.Scan(&severity, &n); err != nil {
				return fmt.Errorf("scan service severity count: %w", err)
			}
			severities[severity] += n
			count += n
		}
		return rows.Err()
	})
	if err != nil {
		return 0, nil, err
	}
	return count, severities, nil
}

// CountIncidentsByServicesSinceForScope returns all requested service counts
// in one grouped query, avoiding one database round-trip per catalog row.
func (p *postgresProvider) CountIncidentsByServicesSinceForScope(scope tenancy.OrgScope, services []string, since time.Time) (map[string]int, error) {
	return p.CountIncidentsByServicesInRangeForScope(scope, services, since, time.Time{})
}

// CountIncidentsByServicesInRangeForScope returns all requested service counts
// in one grouped query over the half-open [start,end) window.
func (p *postgresProvider) CountIncidentsByServicesInRangeForScope(scope tenancy.OrgScope, services []string, start, end time.Time) (map[string]int, error) {
	out := make(map[string]int, len(services))
	if len(services) == 0 {
		return out, nil
	}
	for _, service := range services {
		out[service] = 0
	}
	var upperBound any
	if !end.IsZero() {
		upperBound = end.UTC()
	}
	err := p.withCountDeadline(context.Background(), "count incidents by services in range", func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
		SELECT service, COUNT(*)
		FROM vs_incidents
		WHERE org_id = ANY($1) AND service = ANY($2) AND created_at >= $3
		  AND ($4::timestamptz IS NULL OR created_at < $4)
		GROUP BY service`, scope.Normalized().OrgIDs(), services, start.UTC(), upperBound)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var service string
			var count int
			if err := rows.Scan(&service, &count); err != nil {
				return fmt.Errorf("scan ranged service incident count: %w", err)
			}
			out[service] = count
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (p *postgresProvider) ListIncidentsByServiceSince(orgID, service string, since time.Time, limit int) ([]*IncidentRecord, error) {
	return p.ListIncidentsByServiceSinceForScope(tenancy.NewOrgScope(orgID), service, since, limit)
}

// ListIncidentsByServiceSinceForScope returns a bounded scoped service history.
func (p *postgresProvider) ListIncidentsByServiceSinceForScope(scope tenancy.OrgScope, service string, since time.Time, limit int) ([]*IncidentRecord, error) {
	if limit <= 0 {
		limit = DefaultIncidentPageSize
	}
	rows, err := p.db.Query(`
		SELECT `+incidentColumns+` FROM vs_incidents
		WHERE org_id = ANY($1) AND service = $2 AND created_at >= $3
		ORDER BY created_at DESC
		LIMIT $4`, scope.OrgIDs(), service, since.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list incidents by service since: %w", err)
	}
	defer rows.Close()
	recs, err := scanIncidentRows(rows)
	if err != nil {
		return nil, err
	}
	return recs, nil
}

// ListIncidentsPage implements the optional storage.IncidentPager
// capability: one bounded, newest-first page pushed entirely into SQL
// (ORDER BY created_at DESC LIMIT/OFFSET). When origin is one of the known
// values the promoted origin column filters the page in SQL so a filtered
// page is bounded too — it never fetches the whole feed to filter in Go. The
// page lists ALL incidents (resolved and open alike) so resolved incidents
// remain reachable; only the counts are unresolved-only.
func (p *postgresProvider) ListIncidentsPage(origin string, offset, limit int) ([]*IncidentRecord, error) {
	return p.ListIncidentsPageForScope(tenancy.DefaultOrgScope(), origin, offset, limit)
}

// ListIncidentsPageForScope returns one globally ordered page from the scope.
func (p *postgresProvider) ListIncidentsPageForScope(scope tenancy.OrgScope, origin string, offset, limit int) ([]*IncidentRecord, error) {
	return p.ListIncidentsPageForScopeContext(context.Background(), scope, origin, offset, limit)
}

// ListIncidentsPageContext implements ContextIncidentPager.
func (p *postgresProvider) ListIncidentsPageContext(ctx context.Context, origin string, offset, limit int) ([]*IncidentRecord, error) {
	return p.ListIncidentsPageForScopeContext(ctx, tenancy.DefaultOrgScope(), origin, offset, limit)
}

// ListIncidentsPageForScopeContext reads one scoped page, newest first, and
// never runs in the database past the list limit.
func (p *postgresProvider) ListIncidentsPageForScopeContext(ctx context.Context, scope tenancy.OrgScope, origin string, offset, limit int) ([]*IncidentRecord, error) {
	if limit <= 0 {
		limit = DefaultIncidentPageSize
	}
	if offset < 0 {
		offset = 0
	}
	q := `SELECT ` + incidentColumns + ` FROM vs_incidents WHERE org_id = ANY($1) ORDER BY created_at DESC LIMIT $2 OFFSET $3`
	args := []any{scope.OrgIDs(), limit, offset}
	if origin == OriginAIDetect || origin == OriginWebhook {
		q = `
			SELECT ` + incidentColumns + ` FROM vs_incidents
			WHERE org_id = ANY($1) AND origin = $2
			ORDER BY created_at DESC
			LIMIT $3 OFFSET $4`
		args = []any{scope.OrgIDs(), origin, limit, offset}
	}
	var out []*IncidentRecord
	err := p.withListDeadline(ctx, "list incidents page", func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		out, err = scanIncidentRows(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Analyses
// ---------------------------------------------------------------------------

func (p *postgresProvider) SaveAnalysis(rec *AnalysisRecord) error {
	if rec == nil || rec.ID == "" {
		return fmt.Errorf("storage: SaveAnalysis: missing id")
	}
	rec.OrgID = NormalizeOrgID(rec.OrgID)
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("storage: marshal analysis: %w", err)
	}
	_, err = p.db.Exec(`
		INSERT INTO vs_analyses (id, incident_id, data, requested_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (id) DO UPDATE
		SET data         = EXCLUDED.data,
		    incident_id  = EXCLUDED.incident_id,
		    requested_at = EXCLUDED.requested_at
	`, rec.ID, rec.IncidentID, data, rec.RequestedAt.UTC())
	if err != nil {
		return fmt.Errorf("storage: save analysis: %w", err)
	}
	return nil
}

func (p *postgresProvider) GetAnalysis(id string) (*AnalysisRecord, error) {
	var raw []byte
	err := p.db.QueryRow(
		`SELECT data FROM vs_analyses WHERE id = $1`, id,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("storage: get analysis: %w", err)
	}
	var rec AnalysisRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("storage: unmarshal analysis: %w", err)
	}
	return &rec, nil
}

func (p *postgresProvider) ListAnalysesByIncident(incidentID string, limit int) ([]*AnalysisRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if limit > 0 {
		rows, err = p.db.Query(
			`SELECT data FROM vs_analyses
			 WHERE incident_id = $1
			 ORDER BY requested_at DESC
			 LIMIT $2`,
			incidentID, limit,
		)
	} else {
		rows, err = p.db.Query(
			`SELECT data FROM vs_analyses
			 WHERE incident_id = $1
			 ORDER BY requested_at DESC`,
			incidentID,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("storage: list analyses by incident: %w", err)
	}
	defer rows.Close()
	return scanAnalysisRows(rows)
}

func (p *postgresProvider) ListAnalyses(limit int) ([]*AnalysisRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if limit > 0 {
		rows, err = p.db.Query(
			`SELECT data FROM vs_analyses ORDER BY requested_at DESC LIMIT $1`, limit,
		)
	} else {
		rows, err = p.db.Query(
			`SELECT data FROM vs_analyses ORDER BY requested_at DESC`,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("storage: list analyses: %w", err)
	}
	defer rows.Close()
	return scanAnalysisRows(rows)
}

func (p *postgresProvider) listAnalysesForScope(scope tenancy.OrgScope, limit int) ([]*AnalysisRecord, error) {
	base := `SELECT data FROM vs_analyses
		WHERE COALESCE(NULLIF(data->>'org_id', ''), 'default') = ANY($1)
		ORDER BY requested_at DESC`
	var (
		rows *sql.Rows
		err  error
	)
	if limit > 0 {
		rows, err = p.db.Query(base+` LIMIT $2`, scope.OrgIDs(), limit)
	} else {
		rows, err = p.db.Query(base, scope.OrgIDs())
	}
	if err != nil {
		return nil, fmt.Errorf("storage: list scoped analyses: %w", err)
	}
	defer rows.Close()
	return scanAnalysisRows(rows)
}

// CountAnalyses implements the optional storage.AnalysisPager capability: the
// total number of stored analyses in one COUNT query, without shipping a row
// to Go so a large vs_analyses never has to be loaded to render a count.
func (p *postgresProvider) CountAnalyses() (int, error) {
	return p.CountAnalysesForScope(tenancy.DefaultOrgScope())
}

// CountAnalysesForScope counts analysis records whose embedded org belongs to scope.
func (p *postgresProvider) CountAnalysesForScope(scope tenancy.OrgScope) (int, error) {
	var n int
	if err := p.db.QueryRow(`SELECT COUNT(*) FROM vs_analyses
		WHERE COALESCE(NULLIF(data->>'org_id', ''), 'default') = ANY($1)`, scope.OrgIDs()).Scan(&n); err != nil {
		return 0, fmt.Errorf("storage: count analyses: %w", err)
	}
	return n, nil
}

// ListAnalysesPage implements the optional storage.AnalysisPager capability:
// one bounded, newest-first page pushed entirely into SQL (ORDER BY
// requested_at DESC LIMIT/OFFSET), so a large vs_analyses is never fetched
// whole to render one page.
func (p *postgresProvider) ListAnalysesPage(offset, limit int) ([]*AnalysisRecord, error) {
	return p.ListAnalysesPageForScope(tenancy.DefaultOrgScope(), offset, limit)
}

// ListAnalysesPageForScope returns one bounded, globally ordered scoped page.
func (p *postgresProvider) ListAnalysesPageForScope(scope tenancy.OrgScope, offset, limit int) ([]*AnalysisRecord, error) {
	if limit <= 0 {
		limit = DefaultAnalysisPageSize
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := p.db.Query(
		`SELECT data FROM vs_analyses
		 WHERE COALESCE(NULLIF(data->>'org_id', ''), 'default') = ANY($1)
		 ORDER BY requested_at DESC LIMIT $2 OFFSET $3`,
		scope.OrgIDs(), limit, offset,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: list analyses page: %w", err)
	}
	defer rows.Close()
	return scanAnalysisRows(rows)
}

// SearchAnalysesPageForScope returns an exact filtered total and one bounded,
// newest-first page. Service filtering joins only incidents in the same scope.
func (p *postgresProvider) SearchAnalysesPageForScope(scope tenancy.OrgScope, opts AnalysisSearchOptions) ([]*AnalysisRecord, int, error) {
	if opts.Limit <= 0 {
		opts.Limit = DefaultAnalysisPageSize
	}
	if opts.Offset < 0 {
		opts.Offset = 0
	}
	orgIDs := scope.Normalized().OrgIDs()
	incidentID := strings.TrimSpace(opts.IncidentID)
	service := strings.TrimSpace(opts.Service)
	query := escapeLikePattern(strings.TrimSpace(opts.Query))
	filtered := analysisSearchFilteredSQL()
	var total int
	if err := p.db.QueryRow(`SELECT COUNT(*) `+filtered, orgIDs, incidentID, service, query).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("storage: count matching analyses: %w", err)
	}
	rows, err := p.db.Query(`SELECT a.data `+filtered+`
		ORDER BY a.requested_at DESC LIMIT $5 OFFSET $6`, orgIDs, incidentID, service, query, opts.Limit, opts.Offset)
	if err != nil {
		return nil, 0, fmt.Errorf("storage: search analyses page: %w", err)
	}
	defer rows.Close()
	records, err := scanAnalysisRows(rows)
	if err != nil {
		return nil, 0, err
	}
	return records, total, nil
}

func analysisSearchFilteredSQL() string {
	return `
		FROM vs_analyses a
		LEFT JOIN vs_incidents i
		  ON i.id = a.incident_id
		 AND i.org_id = ANY($1)
		WHERE COALESCE(NULLIF(a.data->>'org_id', ''), 'default') = ANY($1)
		  AND ($2 = '' OR a.incident_id = $2)
		  AND ($3 = '' OR i.service = $3)
		  AND ($4 = '' OR a.data::text ILIKE '%' || $4 || '%' ESCAPE '\')`
}

func scanAnalysisRows(rows *sql.Rows) ([]*AnalysisRecord, error) {
	var out []*AnalysisRecord
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("storage: scan analysis row: %w", err)
		}
		var rec AnalysisRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return nil, fmt.Errorf("storage: unmarshal analysis row: %w", err)
		}
		out = append(out, &rec)
	}
	return out, rows.Err()
}

func (p *postgresProvider) DeleteAnalysis(id string) error {
	res, err := p.db.Exec(`DELETE FROM vs_analyses WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("storage: delete analysis: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------------------
// Search (implements the optional storage.Searcher capability)
// ---------------------------------------------------------------------------

// SearchIncidents matches the query (case-insensitive) against the
// title/service/source columns and, as a fallback, the content JSON body.
// An empty query degrades to ListIncidents. Results are newest first.
func (p *postgresProvider) SearchIncidents(query string, limit int) ([]*IncidentRecord, error) {
	return p.SearchIncidentsForScope(tenancy.DefaultOrgScope(), query, limit)
}

// SearchIncidentsForScope searches only incidents in the ordered read scope.
func (p *postgresProvider) SearchIncidentsForScope(scope tenancy.OrgScope, query string, limit int) ([]*IncidentRecord, error) {
	if query == "" {
		return p.listIncidentsForScope(scope, limit)
	}
	pattern := "%" + escapeLikePattern(query) + "%"
	base := `
		SELECT ` + incidentColumns + ` FROM vs_incidents
		WHERE org_id = ANY($1) AND (` + scopedSearchIncidentsWhereSQL + `)
		ORDER BY created_at DESC`
	var (
		rows *sql.Rows
		err  error
	)
	if limit > 0 {
		rows, err = p.db.Query(base+` LIMIT $3`, scope.OrgIDs(), pattern, limit)
	} else {
		rows, err = p.db.Query(base, scope.OrgIDs(), pattern)
	}
	if err != nil {
		return nil, fmt.Errorf("storage: search incidents: %w", err)
	}
	defer rows.Close()
	return scanIncidentRows(rows)
}

const scopedSearchIncidentsWhereSQL = `title      ILIKE $2 ESCAPE '\'
		   OR service    ILIKE $2 ESCAPE '\'
		   OR source     ILIKE $2 ESCAPE '\'
		   OR content::text ILIKE $2 ESCAPE '\'`

func escapeLikePattern(value string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
}

// CountIncidentsMatching implements the optional storage.IncidentSearchPager
// capability: the per-origin tally and total of UNRESOLVED (open) search
// matches in one COUNT query, without materializing rows. Counts are
// unresolved-only (WHERE resolved = false) to match CountIncidents, so the
// badge over a filtered feed still reflects open work. An empty query degrades
// to counting every unresolved incident, matching CountIncidents.
func (p *postgresProvider) CountIncidentsMatching(query string) (IncidentCounts, error) {
	return p.CountIncidentsMatchingForScope(tenancy.DefaultOrgScope(), query)
}

// CountIncidentsMatchingForScope counts unresolved scoped search matches.
func (p *postgresProvider) CountIncidentsMatchingForScope(scope tenancy.OrgScope, query string) (IncidentCounts, error) {
	if query == "" {
		return p.CountIncidentsForScope(scope)
	}
	pattern := "%" + escapeLikePattern(query) + "%"
	q := fmt.Sprintf(`
		SELECT
			COUNT(*) FILTER (WHERE origin = 'ai_detect') AS ai,
			COUNT(*) FILTER (WHERE origin = 'webhook')   AS webhook,
			COUNT(*)                                      AS total
		FROM vs_incidents
		WHERE org_id = ANY($1)
		  AND (%[1]s)
		  AND resolved = false`, scopedSearchIncidentsWhereSQL)
	var c IncidentCounts
	if err := p.withCountDeadline(context.Background(), "count matching incidents", func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, q, scope.OrgIDs(), pattern).Scan(&c.AIDetect, &c.Webhook, &c.Total)
	}); err != nil {
		return IncidentCounts{}, err
	}
	return c, nil
}

// CountIncidentsMatchingByStatus implements the optional
// storage.IncidentSearchPager capability: the per-origin × per-status tally of
// search matches in ONE COUNT query — the search-path twin of
// CountIncidentsByStatus. An empty query degrades to counting every incident,
// matching CountIncidentsByStatus. Like the plain count only the whole-match
// totals and the ai_detect slice are counted; webhook is the complement so
// AIDetect + Webhook == Total holds over the match set too.
func (p *postgresProvider) CountIncidentsMatchingByStatus(query string) (IncidentStatusCounts, error) {
	return p.CountIncidentsMatchingByStatusForScope(tenancy.DefaultOrgScope(), query)
}

// CountIncidentsMatchingByStatusForScope counts scoped matches by status.
func (p *postgresProvider) CountIncidentsMatchingByStatusForScope(scope tenancy.OrgScope, query string) (IncidentStatusCounts, error) {
	if query == "" {
		return p.CountIncidentsByStatusForScope(scope)
	}
	pattern := "%" + escapeLikePattern(query) + "%"
	q := fmt.Sprintf(`
		SELECT
			COUNT(*) FILTER (WHERE resolved = false AND acked_at IS NULL)     AS open_total,
			COUNT(*) FILTER (WHERE resolved = false AND acked_at IS NOT NULL) AS acked_total,
			COUNT(*) FILTER (WHERE resolved = true)                           AS resolved_total,
			COUNT(*)                                                          AS all_total,
			COUNT(*) FILTER (WHERE origin = 'ai_detect' AND resolved = false AND acked_at IS NULL)     AS open_ai,
			COUNT(*) FILTER (WHERE origin = 'ai_detect' AND resolved = false AND acked_at IS NOT NULL) AS acked_ai,
			COUNT(*) FILTER (WHERE origin = 'ai_detect' AND resolved = true)                           AS resolved_ai,
			COUNT(*) FILTER (WHERE origin = 'ai_detect')                                               AS all_ai
		FROM vs_incidents
		WHERE org_id = ANY($1) AND (%[1]s)`, scopedSearchIncidentsWhereSQL)
	var total, ai StatusCounts
	if err := p.withCountDeadline(context.Background(), "count matching incidents by status", func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, q, scope.OrgIDs(), pattern).Scan(
			&total.Open, &total.Acked, &total.Resolved, &total.Total,
			&ai.Open, &ai.Acked, &ai.Resolved, &ai.Total,
		)
	}); err != nil {
		return IncidentStatusCounts{}, err
	}
	return AssembleStatusCounts(total, ai), nil
}

// SearchIncidentsPage implements the optional storage.IncidentSearchPager
// capability: one bounded, newest-first page of search matches, with the
// query, the origin filter, the ordering, and the LIMIT/OFFSET all pushed
// into SQL so a broad query over a large history never loads the whole match
// set. The page lists ALL matching incidents (resolved and open alike); only
// the counts are unresolved-only. An empty query degrades to ListIncidentsPage.
func (p *postgresProvider) SearchIncidentsPage(query, origin string, offset, limit int) ([]*IncidentRecord, error) {
	return p.SearchIncidentsPageForScope(tenancy.DefaultOrgScope(), query, origin, offset, limit)
}

// SearchIncidentsPageForScope returns one bounded scoped search page.
func (p *postgresProvider) SearchIncidentsPageForScope(scope tenancy.OrgScope, query, origin string, offset, limit int) ([]*IncidentRecord, error) {
	return p.SearchIncidentsPageForScopeContext(context.Background(), scope, query, origin, offset, limit)
}

// SearchIncidentsPageContext implements ContextIncidentSearchPager.
func (p *postgresProvider) SearchIncidentsPageContext(ctx context.Context, query, origin string, offset, limit int) ([]*IncidentRecord, error) {
	return p.SearchIncidentsPageForScopeContext(ctx, tenancy.DefaultOrgScope(), query, origin, offset, limit)
}

// SearchIncidentsPageForScopeContext reads one scoped search page, newest
// first, and never runs in the database past the list limit.
func (p *postgresProvider) SearchIncidentsPageForScopeContext(ctx context.Context, scope tenancy.OrgScope, query, origin string, offset, limit int) ([]*IncidentRecord, error) {
	if query == "" {
		return p.ListIncidentsPageForScopeContext(ctx, scope, origin, offset, limit)
	}
	if limit <= 0 {
		limit = DefaultIncidentPageSize
	}
	if offset < 0 {
		offset = 0
	}
	pattern := "%" + escapeLikePattern(query) + "%"
	q := fmt.Sprintf(`
		SELECT %[2]s FROM vs_incidents
		WHERE org_id = ANY($1) AND (%[1]s)
		ORDER BY created_at DESC
		LIMIT $3 OFFSET $4`, scopedSearchIncidentsWhereSQL, incidentColumns)
	args := []any{scope.OrgIDs(), pattern, limit, offset}
	if origin == OriginAIDetect || origin == OriginWebhook {
		q = fmt.Sprintf(`
			SELECT %[2]s FROM vs_incidents
			WHERE org_id = ANY($1)
			  AND (%[1]s)
			  AND origin = $3
			ORDER BY created_at DESC
			LIMIT $4 OFFSET $5`, scopedSearchIncidentsWhereSQL, incidentColumns)
		args = []any{scope.OrgIDs(), pattern, origin, limit, offset}
	}
	var out []*IncidentRecord
	err := p.withListDeadline(ctx, "search incidents page", func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		out, err = scanIncidentRows(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SearchAnalyses matches the query (case-insensitive) against the whole
// analysis JSON body, newest first.
func (p *postgresProvider) SearchAnalyses(query string, limit int) ([]*AnalysisRecord, error) {
	return p.SearchAnalysesForScope(tenancy.DefaultOrgScope(), query, limit)
}

// SearchAnalysesForScope searches analysis JSON only within scope.
func (p *postgresProvider) SearchAnalysesForScope(scope tenancy.OrgScope, query string, limit int) ([]*AnalysisRecord, error) {
	if query == "" {
		return p.listAnalysesForScope(scope, limit)
	}
	pattern := "%" + escapeLikePattern(query) + "%"
	base := `
		SELECT data FROM vs_analyses
		WHERE COALESCE(NULLIF(data->>'org_id', ''), 'default') = ANY($1)
		  AND data::text ILIKE $2 ESCAPE '\'
		ORDER BY requested_at DESC`
	var (
		rows *sql.Rows
		err  error
	)
	if limit > 0 {
		rows, err = p.db.Query(base+` LIMIT $3`, scope.OrgIDs(), pattern, limit)
	} else {
		rows, err = p.db.Query(base, scope.OrgIDs(), pattern)
	}
	if err != nil {
		return nil, fmt.Errorf("storage: search analyses: %w", err)
	}
	defer rows.Close()
	return scanAnalysisRows(rows)
}

func (p *postgresProvider) Close() error {
	if p.maintenanceCancel != nil {
		p.maintenanceCancel()
		<-p.maintenanceDone
	}
	var readErr error
	if p.historyDB != nil {
		readErr = p.historyDB.Close()
	}
	return errors.Join(readErr, p.closeHistorySaveDB(), p.db.Close())
}

// ---------------------------------------------------------------------------
// Lifecycle (implements the optional storage.Lifecycle capability)
//
// A mechanical delete primitive with no org/policy concept. The blob
// domain spans every physical blob table (the fixed allowlist + vs_blobs),
// so model-state artifacts under the models/ namespace (which fall back to
// vs_blobs) purge here too.
// ---------------------------------------------------------------------------

// allBlobTables returns the fixed set of physical blob tables: the shared
// vs_blobs plus every dedicated table in the blobTables allowlist. The
// result is a constant set (never derived from caller input), so each name
// is safe to interpolate into a query.
func allBlobTables() []string {
	tables := []string{"vs_blobs"}
	seen := map[string]bool{"vs_blobs": true}
	for _, t := range blobTables {
		if !seen[t] {
			tables = append(tables, t)
			seen[t] = true
		}
	}
	return tables
}

func (p *postgresProvider) PurgeOlderThan(domain string, cutoff time.Time) (int, error) {
	cut := cutoff.UTC()
	switch domain {
	case DomainIncidents:
		release := p.holdIncidentWrite()
		res, err := p.db.Exec(`DELETE FROM vs_incidents WHERE created_at < $1`, cut)
		release()
		if err != nil {
			return 0, fmt.Errorf("storage: purge incidents: %w", err)
		}
		n, _ := res.RowsAffected()
		return int(n), nil
	case DomainAnalyses:
		res, err := p.db.Exec(`DELETE FROM vs_analyses WHERE requested_at < $1`, cut)
		if err != nil {
			return 0, fmt.Errorf("storage: purge analyses: %w", err)
		}
		n, _ := res.RowsAffected()
		return int(n), nil
	case DomainBlobs:
		total := 0
		for _, table := range allBlobTables() {
			res, err := p.db.Exec(
				fmt.Sprintf(`DELETE FROM %s WHERE updated_at < $1`, table), cut,
			)
			if err != nil {
				return total, fmt.Errorf("storage: purge blobs %s: %w", table, err)
			}
			n, _ := res.RowsAffected()
			total += int(n)
		}
		return total, nil
	default:
		return 0, ErrUnknownDomain
	}
}

func (p *postgresProvider) DeleteByID(domain, id string) error {
	var (
		res sql.Result
		err error
	)
	switch domain {
	case DomainIncidents:
		release := p.holdIncidentWrite()
		res, err = p.db.Exec(`DELETE FROM vs_incidents WHERE id = $1`, id)
		release()
	case DomainAnalyses:
		res, err = p.db.Exec(`DELETE FROM vs_analyses WHERE id = $1`, id)
	case DomainBlobs:
		// The table is chosen from the fixed allowlist by name, so it is
		// safe to interpolate; the name itself is bound as a parameter.
		res, err = p.db.Exec(
			fmt.Sprintf(`DELETE FROM %s WHERE name = $1`, blobTable(id)), id,
		)
	default:
		return ErrUnknownDomain
	}
	if err != nil {
		return fmt.Errorf("storage: delete %s %q: %w", domain, id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
