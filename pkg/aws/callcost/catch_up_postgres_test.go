package callcost

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// Two replicas, each with its own connection pool on one Postgres
// database, write the same account's catch-up and steady rows into the same
// hours, so the ledger adds them on conflict. Either replica's steady
// totals leave every catch-up call out, its totals and the cost card keep
// them all, and the floor stretches nothing. Skips unless TEST_POSTGRES_DSN
// names an isolated database (harness.sh pgtest).
func TestPostgresCatchUpFromTwoReplicasStaysOutOfSteadyTotals(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	scope := tenancy.NewOrgScope("callcost-" + strconv.FormatInt(time.Now().UnixNano(), 36))
	now := time.Now().UTC()
	var ledgers []storage.AWSCallCountStore
	for range 2 {
		provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		ledger, ok := storage.AWSCallCountsOf(provider)
		if !ok {
			t.Fatal("the Postgres provider keeps no call ledger")
		}
		ledgers = append(ledgers, ledger)
	}
	write := func(ledger storage.AWSCallCountStore, source string, hoursAgo int, calls int64) {
		t.Helper()
		if err := ledger.AddAWSCallCounts(context.Background(), scope, []storage.AWSCallCount{{
			AccountID: busyAccount, Region: "ap-southeast-5", Source: source,
			Hour: now.Add(-time.Duration(hoursAgo) * time.Hour).Truncate(time.Hour), Calls: calls, Runs: 1, Peak: calls,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	// Day one: both replicas catch up the same hours (17,000 calls) and
	// poll steadily (15,000 calls), the rows meeting on the same keys.
	for index, ledger := range ledgers {
		write(ledger, collect.CatchUpSource, 3, int64(4500-500*index))
		write(ledger, collect.CatchUpSource, 2, int64(4500-500*index))
		write(ledger, "cloudtrail", 3, 3000)
		write(ledger, "elbv2", 2, 4500)
	}
	for index, ledger := range ledgers {
		steady, err := SteadyTotals(context.Background(), ledger, scope, now)
		if err != nil {
			t.Fatal(err)
		}
		all, err := Totals(context.Background(), ledger, scope, now)
		if err != nil {
			t.Fatal(err)
		}
		if steady[busyAccount] != 15000 || all[busyAccount] != 32000 {
			t.Fatalf("replica %d reads steady %d of %d calls; want 15,000 of 32,000", index, steady[busyAccount], all[busyAccount])
		}
		if factor := collect.StretchFactor(steady[busyAccount], 20000); factor != 1 {
			t.Fatalf("replica %d: the floor from the steady calls stretches by %d; want nothing", index, factor)
		}
		view, err := Read(context.Background(), Inputs{Ledger: ledger, Scope: scope, Accounts: []string{busyAccount},
			Budgets: collect.DefaultCallBudgets(), CallsPerDay: 20000, Now: now,
			Stretched: func() map[string]int { return map[string]int{} }})
		if err != nil {
			t.Fatal(err)
		}
		var changes int64
		for _, row := range view.ByAccountSource {
			if row.Account == busyAccount && row.Source == collect.SourceChanges {
				changes += row.Calls
			}
		}
		if view.Calls24h != 32000 || changes != 23000 || view.StretchedAccounts != 0 {
			t.Fatalf("replica %d's cost card: %d calls, %d change calls, %d stretched accounts; want 32,000, 23,000 and none",
				index, view.Calls24h, changes, view.StretchedAccounts)
		}
	}
}
