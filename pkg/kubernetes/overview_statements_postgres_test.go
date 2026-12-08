package kubernetes

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// overviewStatementsKey marks the context of the reads whose statements a
// test counts.
type overviewStatementsKey struct{}

// overviewStatements records the data statements run under a marked context:
// transaction control and session settings are not counted.
type overviewStatements struct {
	mu   sync.Mutex
	list []string
}

type overviewStatementTracer struct{}

func (overviewStatementTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	counted, ok := ctx.Value(overviewStatementsKey{}).(*overviewStatements)
	if !ok {
		return ctx
	}
	statement := strings.ToUpper(strings.TrimSpace(data.SQL))
	for _, control := range []string{"BEGIN", "COMMIT", "ROLLBACK", "SET ", "SAVEPOINT", "RELEASE"} {
		if strings.HasPrefix(statement, control) {
			return ctx
		}
	}
	counted.mu.Lock()
	counted.list = append(counted.list, strings.Join(strings.Fields(data.SQL), " "))
	counted.mu.Unlock()
	return ctx
}

func (overviewStatementTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// One warm Overview load on Postgres (the overview, the sync report, the
// broken-issue answer with the changes of its five rows and the 60-minute
// change page) costs at most six SQL statements: each answer reads the history
// checkpoint once, and the kept issue set, change windows, occurrences and
// change page answer from it.
func TestPostgresWarmOverviewLoadCostsAtMostSixStatements(t *testing.T) {
	dsn := worstHistoryDatabase(t)
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.Tracer = overviewStatementTracer{}
	name := stdlib.RegisterConnConfig(config)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(name) })
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: name, ObservationHeartbeat: "5m"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	service, _, scope := reviewHistoryService(t)
	service.SetChangeStorage(provider)
	store := reviewProvedHistoryStore{EvidenceStore: provider.(storage.EvidenceStore), t: t, service: service, reads: &atomic.Int32{}}
	reviewHistoryCycle(t, service)
	// One fixed instant in the middle of a past minute, so the change page
	// asks for the same minute window on every load.
	now := time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Second)
	namespaces := []string{"alpha", "bravo", "charlie", "delta", "echo"}
	saveChanges(t, store, scope, "fleet-postgres", "before", now.Add(-10*time.Minute), namespaces...)
	fleet := map[string]int{}
	for _, namespace := range namespaces {
		fleet[namespace] = 1
	}
	ctx := brokenFleet(t.Context(), "fleet-postgres", now, fleet)
	load := func() []string {
		t.Helper()
		counted := &overviewStatements{}
		marked := context.WithValue(ctx, overviewStatementsKey{}, counted)
		if _, err := service.Overview(marked); err != nil {
			t.Fatal(err)
		}
		if _, err := service.SyncHealth(marked); err != nil {
			t.Fatal(err)
		}
		issues, err := service.Issues(marked, IssueOptions{Broken: true, Limit: 5, IncludeChanges: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(issues.Items) != 5 || issues.Total != 5 {
			t.Fatalf("issues: %d rows of %d", len(issues.Items), issues.Total)
		}
		for _, item := range issues.Items {
			if len(item.Changes) == 0 || item.ChangesPartial {
				t.Fatalf("%s/%s: %d changes, changes_partial=%t", item.Root.Namespace, item.Root.Name, len(item.Changes), item.ChangesPartial)
			}
		}
		changes, err := service.Changes(marked, ChangeQuery{Since: now.Add(-time.Hour), Until: now, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		if changes.Total < 5 || len(changes.Items) != 5 {
			t.Fatalf("change page: total=%d items=%d", changes.Total, len(changes.Items))
		}
		counted.mu.Lock()
		defer counted.mu.Unlock()
		return append([]string(nil), counted.list...)
	}
	cold := load()
	reader := load()
	t.Logf("statements per Overview load on a replica that runs no collection: cold %d, warm %d:\n%s", len(cold), len(reader), strings.Join(reader, "\n"))
	if len(cold) == 0 {
		t.Fatal("no statement was counted; the tracer is not on the history connections")
	}
	// The replica that runs the cluster's collection holds the history scope
	// of its published generation, so no answer looks the scope up.
	service.changes.mu.Lock()
	service.changes.inventories[service.indexScope()] = &inventoryCache{generation: inventoryGeneration{EvidenceScope: scope}}
	service.changes.mu.Unlock()
	owner := load()
	t.Logf("warm statements per Overview load on the collecting replica: %d:\n%s", len(owner), strings.Join(owner, "\n"))
	if len(owner) > 6 {
		t.Fatalf("a warm Overview load on the collecting replica ran %d statements, want at most 6:\n%s", len(owner), strings.Join(owner, "\n"))
	}
	// A new commit invalidates every kept answer. The load after it reads
	// the five rows' change windows together, in one transaction with one
	// setup, rather than one window after another: one gap-reach read for the
	// windows and one for the change page.
	saveChanges(t, store, scope, "fleet-postgres", "after", now, "alpha")
	committed := load()
	setups := 0
	for _, statement := range committed {
		if strings.Contains(statement, "MIN(gap_reach)") {
			setups++
		}
	}
	t.Logf("statements of the first Overview load after a new commit on the collecting replica: %d (%d history read setups):\n%s", len(committed), setups, strings.Join(committed, "\n"))
	if setups > 2 {
		t.Fatalf("the first load after a commit set up %d history reads, want the windows read together and the change page: 2", setups)
	}
}

// On Postgres, which keeps times to the microsecond, changes found by
// comparing captures (a capture instant with nanoseconds) are listed by the
// Changes list and the Timeline like changes from Events, and the Overview
// card counts and buckets exactly what they list.
func TestPostgresOverviewChangeCountMatchesTheListForCaptureTimedChanges(t *testing.T) {
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: worstHistoryDatabase(t), ObservationHeartbeat: "5m"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	service, _, scope := reviewHistoryService(t)
	service.SetChangeStorage(provider)
	store := reviewProvedHistoryStore{EvidenceStore: provider.(storage.EvidenceStore), t: t, service: service, reads: &atomic.Int32{}}
	reviewHistoryCycle(t, service)
	until := time.Now().UTC().Truncate(time.Minute).Add(-time.Minute)
	changes := captureAndEventTimedChanges(until)
	saveTimedChanges(t, store, scope, "timed-postgres", until, changes, false)
	overviewChangeAgreement(t, service, until.Add(-time.Hour), until, len(changes))
}
