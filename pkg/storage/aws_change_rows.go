package storage

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// AWSChangeRowsQuery is a lean read of one account's stored changes: only
// the named events and, with Failed, the attempts AWS denied, in a time
// range, newest first, with their detail and no aggregate.
type AWSChangeRowsQuery struct {
	Account    string
	EventNames []string
	// Failed adds the denied attempts (AWSDeniedErrorCode). Other failed
	// writes (already exists, validation, throttling) are not read, so a
	// noisy pipeline never fills the cap.
	Failed bool
	Since  time.Time
	Until  time.Time
	// RowLimit caps the rows (DefaultAWSChangeReadCap when zero); a read
	// with more rows is truncated.
	RowLimit int
	// Inherited limits what the read takes from the organizations the
	// scope inherits, as for AWSChangeFeed.
	Inherited *AWSInheritedLimit
}

// AWSChangeRowStore reads changes without the change list's aggregates.
// A store that does not implement it is read through AWSChangeFeed.
type AWSChangeRowStore interface {
	AWSChangeRows(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery) (rows []AWSChange, truncated bool, err error)
}

func (query AWSChangeRowsQuery) limit() int {
	if query.RowLimit <= 0 {
		return DefaultAWSChangeReadCap
	}
	return query.RowLimit
}

// awsDeniedPrefix and awsDeniedCodes are the error codes AWS answers a
// call its caller may not make with.
const awsDeniedPrefix = "AccessDenied"

var awsDeniedCodes = []string{"UnauthorizedOperation", "Client.UnauthorizedOperation"}

// AWSDeniedErrorCode reports whether an AWS error code says the caller
// may not make the call: AccessDenied and its variants, and EC2's
// UnauthorizedOperation.
func AWSDeniedErrorCode(code string) bool {
	return strings.HasPrefix(code, awsDeniedPrefix) || slices.Contains(awsDeniedCodes, code)
}

// deniedCodeCondition is AWSDeniedErrorCode as SQL over column. SUBSTR
// keeps the prefix match case-sensitive on every SQL backend.
func deniedCodeCondition(column string) (string, []any) {
	return "(SUBSTR(" + column + ", 1, " + strconv.Itoa(len(awsDeniedPrefix)) + ") = ? OR " + column + " IN (" + placeholders(len(awsDeniedCodes)) + "))",
		append([]any{awsDeniedPrefix}, stringArgs(awsDeniedCodes)...)
}

// AWSDeniedCallGroup is one caller's denied calls to one API with one
// error code in one clock hour, summed from the feed's per-minute counts
// over Regions and session classes. First and Last are the first and the
// last counted minute.
type AWSDeniedCallGroup struct {
	Actor string
	// ActorKey is the caller's keyed hash when Actor is masked, empty
	// otherwise (and for a masked caller counted with no hash loaded).
	ActorKey    string
	ActorClass  string
	EventName   string
	ErrorCode   string
	Hour        time.Time
	First, Last time.Time
	Calls       int64
}

// AWSDeniedCallStore reads the denied calls per caller. The feed keeps
// only the first few failed attempts per principal, error code, event
// and hour as rows; its per-minute counts hold every one, for each minute
// it read in full. Summed per caller, API and hour in the store, one
// caller's flood takes one group per API and hour and never pushes
// another caller out of the read. A store that does not implement it
// leaves a rule with the rows alone, a lower bound.
type AWSDeniedCallStore interface {
	// AWSDeniedCallGroups reads query.Account's denied-call groups whose
	// minutes fall between Since and Until, newest hour first, at most
	// RowLimit groups; truncated says more were left out.
	AWSDeniedCallGroups(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery) (groups []AWSDeniedCallGroup, truncated bool, err error)
}

// AWSChangeSkipStore reads the stretches the change feed recorded as not
// read (too busy, throttled, denied, the collector down), so a rule never
// takes a stretch it skipped for one with nothing in it. A stored label
// is cleared once its stretch is read.
type AWSChangeSkipStore interface {
	// AWSChangeSkips reads query.Account's labels overlapping Since to
	// Until, in every Region.
	AWSChangeSkips(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery) ([]AWSChangeGapReason, error)
}

// rowWanted reports whether a change row is one the lean read asks for.
func (query AWSChangeRowsQuery) rowWanted(eventName, errorCode string) bool {
	return slices.Contains(query.EventNames, eventName) || (query.Failed && AWSDeniedErrorCode(errorCode))
}

// AWSChangeRows is the lean read over the memory tables.
func (m *memoryTables) AWSChangeRows(_ context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery) ([]AWSChange, bool, error) {
	scope = inventoryScope(scope)
	m.mu.RLock()
	defer m.mu.RUnlock()
	window := AWSChangeFeedQuery{Account: query.Account, Since: query.Since, Until: query.Until}
	var rows []AWSChange
	for change := range m.firstChangeCopiesLocked(scope, time.Time{}, query.Inherited) {
		if !query.rowWanted(change.EventName, change.ErrorCode) || !m.rowMatches(window, change) {
			continue
		}
		change.Fields = cloneTableMap(change.Fields)
		change.Detail = cloneTableJSON(change.Detail)
		rows = append(rows, change)
	}
	slices.SortFunc(rows, func(left, right AWSChange) int {
		if !left.EventTime.Equal(right.EventTime) {
			return right.EventTime.Compare(left.EventTime)
		}
		if left.EventID > right.EventID {
			return -1
		}
		if left.EventID < right.EventID {
			return 1
		}
		return 0
	})
	if limit := query.limit(); len(rows) > limit {
		return rows[:limit], true, nil
	}
	return rows, false, nil
}

// AWSChangeRows is the lean read over the SQL tables: one indexed query on
// the account, event name and time, newest first, capped.
func (t *sqlTables) AWSChangeRows(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery) ([]AWSChange, bool, error) {
	db, err := t.tablesDB()
	if err != nil {
		return nil, false, err
	}
	scope = inventoryScope(scope)
	where := t.rowWhere(scope, AWSChangeFeedQuery{Account: query.Account, Since: query.Since, Until: query.Until, Inherited: query.Inherited})
	names := "c.event_name IN (" + placeholders(max(len(query.EventNames), 1)) + ")"
	args := stringArgs(query.EventNames)
	if len(query.EventNames) == 0 {
		args = []any{""}
	}
	if query.Failed {
		denied, deniedArgs := deniedCodeCondition("c.error_code")
		names = "(" + names + " OR " + denied + ")"
		args = append(args, deniedArgs...)
	}
	where.add(names, args...)
	limit := query.limit()
	rows, err := db.QueryContext(ctx, t.q(`SELECT `+feedRowColumns+`, c.detail FROM aws_changes c WHERE `+where.String()+
		` ORDER BY c.event_time DESC, c.event_id DESC LIMIT ?`), append(where.args, limit+1)...)
	if err != nil {
		return nil, false, err
	}
	out, err := t.scanFeedRows(rows, true)
	if err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// AWSChangeRows reads the lean change rows.
func (p *postgresProvider) AWSChangeRows(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery) ([]AWSChange, bool, error) {
	return p.tablesRead().AWSChangeRows(ctx, scope, query)
}

// AWSDeniedCallGroups is the denied-call read over the memory tables.
func (m *memoryTables) AWSDeniedCallGroups(_ context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery) ([]AWSDeniedCallGroup, bool, error) {
	scope = inventoryScope(scope)
	m.mu.RLock()
	defer m.mu.RUnlock()
	type key struct {
		actor, actorKey, class, name, code string
		hour                               time.Time
	}
	groups := map[key]*AWSDeniedCallGroup{}
	for count := range m.largestCountsLocked(scope, query.Inherited) {
		if count.Kind != AWSChangeCountFailure || !AWSDeniedErrorCode(count.ErrorCode) || count.Account != query.Account ||
			!query.Since.IsZero() && count.Minute.Before(query.Since) || !query.Until.IsZero() && !count.Minute.Before(query.Until) {
			continue
		}
		at := key{count.Actor, count.ActorKey, count.ActorClass, count.EventName, count.ErrorCode, count.Minute.UTC().Truncate(time.Hour)}
		group := groups[at]
		if group == nil {
			group = &AWSDeniedCallGroup{Actor: at.actor, ActorKey: at.actorKey, ActorClass: at.class, EventName: at.name, ErrorCode: at.code, Hour: at.hour, First: count.Minute, Last: count.Minute}
			groups[at] = group
		}
		group.Calls += count.Events
		if count.Minute.Before(group.First) {
			group.First = count.Minute
		}
		if count.Minute.After(group.Last) {
			group.Last = count.Minute
		}
	}
	out := make([]AWSDeniedCallGroup, 0, len(groups))
	for _, group := range groups {
		out = append(out, *group)
	}
	slices.SortFunc(out, func(left, right AWSDeniedCallGroup) int {
		if !left.Hour.Equal(right.Hour) {
			return right.Hour.Compare(left.Hour)
		}
		return strings.Compare(left.Actor+"\x00"+left.ActorKey+"\x00"+left.ActorClass+"\x00"+left.EventName+"\x00"+left.ErrorCode,
			right.Actor+"\x00"+right.ActorKey+"\x00"+right.ActorClass+"\x00"+right.EventName+"\x00"+right.ErrorCode)
	})
	if limit := query.limit(); len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// AWSDeniedCallGroups is the denied-call read over the SQL tables: the
// per-minute counts summed per caller, API, error code and clock hour in
// the query, newest hour first, capped by groups.
func (t *sqlTables) AWSDeniedCallGroups(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery) ([]AWSDeniedCallGroup, bool, error) {
	db, err := t.tablesDB()
	if err != nil {
		return nil, false, err
	}
	scope = inventoryScope(scope)
	feedQuery := AWSChangeFeedQuery{Account: query.Account, Since: query.Since, Until: query.Until, Inherited: query.Inherited}
	condition, args := largestCount(scope.Read, "n", scope.Write, query.Inherited)
	where := t.feedWhere(condition, args, "n", "minute", feedQuery)
	if condition, args, ok := query.Inherited.inheritedCondition(scope.Write, "n", "account"); ok {
		where.add(condition, args...)
	}
	where.add("n.kind = ?", AWSChangeCountFailure)
	denied, deniedArgs := deniedCodeCondition("n.error_code")
	where.add(denied, deniedArgs...)
	// The clock hour of a minute, in UTC on both backends: SQLite keeps
	// fixed-width UTC text, Postgres a timestamptz read as epoch seconds.
	hour := `SUBSTR(n.minute, 1, 13) || ':00:00.000000Z'`
	if t.postgres {
		hour = `to_timestamp(floor(extract(epoch FROM n.minute) / 3600) * 3600)`
	}
	limit := query.limit()
	rows, err := db.QueryContext(ctx, t.q(`SELECT n.actor, n.actor_key, n.actor_class, n.event_name, n.error_code, `+hour+` AS call_hour, MIN(n.minute), MAX(n.minute), SUM(n.events)
 FROM aws_change_counts n WHERE `+where.String()+` GROUP BY n.actor, n.actor_key, n.actor_class, n.event_name, n.error_code, `+hour+`
 ORDER BY call_hour DESC, n.actor, n.actor_key, n.actor_class, n.event_name, n.error_code LIMIT ?`), append(where.args, limit+1)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]AWSDeniedCallGroup, 0)
	for rows.Next() {
		var group AWSDeniedCallGroup
		var at, first, last tableTimeValue
		if err := rows.Scan(&group.Actor, &group.ActorKey, &group.ActorClass, &group.EventName, &group.ErrorCode, &at, &first, &last, &group.Calls); err != nil {
			return nil, false, err
		}
		group.Hour, group.First, group.Last = at.Time.UTC(), first.Time, last.Time
		out = append(out, group)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// AWSDeniedCallGroups reads the denied calls per caller.
func (p *postgresProvider) AWSDeniedCallGroups(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery) ([]AWSDeniedCallGroup, bool, error) {
	return p.tablesRead().AWSDeniedCallGroups(ctx, scope, query)
}

// AWSChangeSkips is the skip read over the memory tables.
func (m *memoryTables) AWSChangeSkips(_ context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery) ([]AWSChangeGapReason, error) {
	scope = inventoryScope(scope)
	m.mu.RLock()
	defer m.mu.RUnlock()
	since, until := tableTime(query.Since), tableTime(query.Until)
	var out []AWSChangeGapReason
	for key, labels := range m.gapLabels {
		if !scope.Contains(key.org) || !query.Inherited.keeps(scope.Write, key.org, key.account) || key.account != query.Account {
			continue
		}
		for _, label := range labels {
			if !since.IsZero() && !label.To.After(since) || !until.IsZero() && !label.From.Before(until) {
				continue
			}
			label.Account, label.Region = key.account, key.region
			out = append(out, label)
		}
	}
	slices.SortFunc(out, func(left, right AWSChangeGapReason) int {
		if left.Region != right.Region {
			return strings.Compare(left.Region, right.Region)
		}
		return left.From.Compare(right.From)
	})
	return out, nil
}

// AWSChangeSkips is the skip read over the SQL tables: the gap labels
// alone.
func (t *sqlTables) AWSChangeSkips(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery) ([]AWSChangeGapReason, error) {
	db, err := t.tablesDB()
	if err != nil {
		return nil, err
	}
	return t.feedGapReasons(ctx, db, inventoryScope(scope), AWSChangeFeedQuery{Account: query.Account, Since: query.Since, Until: query.Until, Inherited: query.Inherited})
}

// AWSChangeSkips reads the change feed's skipped stretches.
func (p *postgresProvider) AWSChangeSkips(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery) ([]AWSChangeGapReason, error) {
	return p.tablesRead().AWSChangeSkips(ctx, scope, query)
}
