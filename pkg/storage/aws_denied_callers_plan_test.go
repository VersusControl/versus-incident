package storage

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// TestPostgresDeniedCallerReadsUseTheCallerIndex seeds the feed's 14 days
// of denied counts for 50 callers in each of 20 accounts, one row every 30
// minutes, and plans the two reads the probing rule makes over 25 hours of
// one account (a small slice of the table, as in a real deployment): the caller read and the per-minute read of 50 candidates.
// The planner is left free (no forced index). Neither scans
// aws_change_counts, and the per-minute read reaches it through
// aws_change_counts_caller. The statements are built from the same
// condition (deniedCountWhere) and text as AWSDeniedCallers and
// AWSDeniedCallMinutes. The test has a database of its own, so the table
// holds exactly the seeded rows and their statistics when it plans: another
// test emptying or filling the table between the ANALYZE and the plan
// would change the planner's choice.
func TestPostgresDeniedCallerReadsUseTheCallerIndex(t *testing.T) {
	defer failOnPanic(t)
	provider, err := NewPostgres(PostgresOptions{DSN: worstCaseDatabase(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	p := provider.(*postgresProvider)
	ctx := context.Background()
	scope := inventoryScope(tenancy.DefaultOrgScope())
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	if _, err := p.db.ExecContext(ctx, `INSERT INTO aws_change_counts (org_id, account, region, kind, event_name, actor, actor_key, session_class,
		error_code, minute, service, event_source, actor_class, events)
		SELECT $1, '1000000000' || lpad(a::text, 2, '0'), 'global', 'failure', 'Api' || (m % 6), 'arn:aws:iam::555500007777:role/caller-' || c, '',
			'other', 'AccessDenied', $2::timestamptz - (m * interval '30 minutes'), 'iam', 'iam.amazonaws.com', 'person', 1
		FROM generate_series(0, 19) a, generate_series(1, 50) c, generate_series(0, 671) m ON CONFLICT DO NOTHING`, scope.Write, now); err != nil {
		t.Fatal(err)
	}
	if _, err := p.db.ExecContext(ctx, `ANALYZE aws_change_counts`); err != nil {
		t.Fatal(err)
	}
	query := AWSChangeRowsQuery{Account: "100000000003", Since: now.Add(-25 * time.Hour), Until: now}

	where := p.deniedCountWhere(scope, query)
	callers := p.q(`SELECT n.actor, n.actor_key, MAX(n.actor_class), SUM(n.events), COUNT(DISTINCT n.event_name)
 FROM aws_change_counts n WHERE ` + where.String() + ` GROUP BY n.actor, n.actor_key
 HAVING SUM(n.events) >= ? AND COUNT(DISTINCT n.event_name) >= ?
 ORDER BY SUM(n.events) DESC, n.actor, n.actor_key LIMIT ?`)
	callersPlan := explainTables(t, p, callers, append(append([]any{}, where.args...), int64(20), 5, DefaultAWSChangeReadCap+1), false)
	t.Logf("caller read over 25 hours:\n%s", callersPlan)

	values := make([]string, 0, 50)
	args := make([]any, 0, 100)
	for c := 1; c <= 50; c++ {
		values = append(values, "(?, ?)")
		args = append(args, "arn:aws:iam::555500007777:role/caller-"+strconv.Itoa(c), "")
	}
	where = p.deniedCountWhere(scope, query)
	minutes := p.q(`SELECT actor, actor_key, actor_class, event_name, minute, calls FROM (
 SELECT n.actor, n.actor_key, MAX(n.actor_class) AS actor_class, n.event_name, n.minute, SUM(n.events) AS calls,
  ROW_NUMBER() OVER (PARTITION BY n.actor, n.actor_key ORDER BY n.minute DESC, n.event_name) AS place
 FROM (VALUES ` + strings.Join(values, ", ") + `) wanted CROSS JOIN aws_change_counts n
 WHERE n.actor = wanted.column1 AND n.actor_key = wanted.column2 AND ` + where.String() + ` GROUP BY n.actor, n.actor_key, n.event_name, n.minute
) ranked WHERE place <= ? ORDER BY actor, actor_key, minute DESC, event_name`)
	minutesPlan := explainTables(t, p, minutes, append(append(args, where.args...), DefaultAWSChangeReadCap+1), false)
	t.Logf("per-minute read of 50 callers over 25 hours:\n%s", minutesPlan)

	for name, plan := range map[string]string{"caller read": callersPlan, "per-minute read": minutesPlan} {
		if strings.Contains(plan, "Seq Scan on aws_change_counts") {
			t.Errorf("the %s scans aws_change_counts:\n%s", name, plan)
		}
	}
	if !strings.Contains(minutesPlan, "aws_change_counts_caller") {
		t.Errorf("the per-minute read does not use aws_change_counts_caller:\n%s", minutesPlan)
	}
}
