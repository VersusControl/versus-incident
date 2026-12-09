package storage

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// AWSDeniedCaller is one caller's denied calls over a read's window: a
// caller is the actor and, for a masked actor, its keyed hash. Session
// classes, Regions and error codes are summed. ActorClass is the caller's
// class as counted (the largest when it was counted under several).
type AWSDeniedCaller struct {
	Actor      string
	ActorKey   string
	ActorClass string
	Calls      int64
	APIs       int
}

// AWSDeniedCallMinute is one caller's denied calls to one API in one
// minute, summed over session classes, Regions and error codes.
type AWSDeniedCallMinute struct {
	Actor      string
	ActorKey   string
	ActorClass string
	EventName  string
	Minute     time.Time
	Calls      int64
}

// AWSDeniedCallerStore reads denied calls per caller, so no caller is read
// out of a budget other callers use up. AWSDeniedCallers reads one line
// per caller that could make a burst; AWSDeniedCallMinutes then reads
// those callers' per-minute, per-API counts, which a rule slides its
// window over. A store that does not implement it leaves a rule with the
// shared reads, a partial read.
type AWSDeniedCallerStore interface {
	// AWSDeniedCallers reads query.Account's callers whose counted minutes
	// fall between Since and Until with at least minCalls denied calls and
	// minAPIs distinct APIs, highest total first, at most RowLimit
	// callers; truncated says more were left out.
	AWSDeniedCallers(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery, minCalls int64, minAPIs int) (callers []AWSDeniedCaller, truncated bool, err error)
	// AWSDeniedCallMinutes reads, for each of callers, its per-minute,
	// per-API denied calls between Since and Until, newest minute first,
	// at most perCaller of them each; capped lists the callers that had
	// more.
	AWSDeniedCallMinutes(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery, callers []AWSDeniedCaller, perCaller int) (minutes []AWSDeniedCallMinute, capped []AWSDeniedCaller, err error)
}

// deniedCaller names one caller of a denied-call read.
type deniedCaller struct{ actor, key string }

func (caller AWSDeniedCaller) id() deniedCaller { return deniedCaller{caller.Actor, caller.ActorKey} }

// deniedCountsLocked is the account's denied failure counts in the query
// window, as the memory read sees them.
func (m *memoryTables) deniedCountsLocked(scope tenancy.OrgScope, query AWSChangeRowsQuery) []AWSChangeCount {
	var out []AWSChangeCount
	for count := range m.largestCountsLocked(scope, query.Inherited) {
		if count.Kind != AWSChangeCountFailure || !AWSDeniedErrorCode(count.ErrorCode) || count.Account != query.Account ||
			!query.Since.IsZero() && count.Minute.Before(query.Since) || !query.Until.IsZero() && !count.Minute.Before(query.Until) {
			continue
		}
		out = append(out, count)
	}
	return out
}

// AWSDeniedCallers is the caller read over the memory tables.
func (m *memoryTables) AWSDeniedCallers(_ context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery, minCalls int64, minAPIs int) ([]AWSDeniedCaller, bool, error) {
	scope = inventoryScope(scope)
	m.mu.RLock()
	callers := map[deniedCaller]*AWSDeniedCaller{}
	apis := map[deniedCaller]map[string]bool{}
	for _, count := range m.deniedCountsLocked(scope, query) {
		id := deniedCaller{count.Actor, count.ActorKey}
		caller := callers[id]
		if caller == nil {
			caller = &AWSDeniedCaller{Actor: id.actor, ActorKey: id.key}
			callers[id], apis[id] = caller, map[string]bool{}
		}
		caller.Calls += count.Events
		caller.ActorClass = max(caller.ActorClass, count.ActorClass)
		apis[id][count.EventName] = true
	}
	m.mu.RUnlock()
	out := make([]AWSDeniedCaller, 0, len(callers))
	for id, caller := range callers {
		caller.APIs = len(apis[id])
		if caller.Calls >= minCalls && caller.APIs >= minAPIs {
			out = append(out, *caller)
		}
	}
	slices.SortFunc(out, func(left, right AWSDeniedCaller) int {
		if left.Calls != right.Calls {
			if left.Calls > right.Calls {
				return -1
			}
			return 1
		}
		return strings.Compare(left.Actor+"\x00"+left.ActorKey, right.Actor+"\x00"+right.ActorKey)
	})
	if limit := query.limit(); len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// AWSDeniedCallMinutes is the per-minute read over the memory tables.
func (m *memoryTables) AWSDeniedCallMinutes(_ context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery, callers []AWSDeniedCaller, perCaller int) ([]AWSDeniedCallMinute, []AWSDeniedCaller, error) {
	scope = inventoryScope(scope)
	wanted := map[deniedCaller]AWSDeniedCaller{}
	for _, caller := range callers {
		wanted[caller.id()] = caller
	}
	type cell struct {
		caller deniedCaller
		name   string
		minute time.Time
	}
	m.mu.RLock()
	sums := map[cell]*AWSDeniedCallMinute{}
	for _, count := range m.deniedCountsLocked(scope, query) {
		id := deniedCaller{count.Actor, count.ActorKey}
		if _, ok := wanted[id]; !ok {
			continue
		}
		at := cell{id, count.EventName, count.Minute.UTC()}
		minute := sums[at]
		if minute == nil {
			minute = &AWSDeniedCallMinute{Actor: id.actor, ActorKey: id.key, EventName: at.name, Minute: at.minute}
			sums[at] = minute
		}
		minute.Calls += count.Events
		minute.ActorClass = max(minute.ActorClass, count.ActorClass)
	}
	m.mu.RUnlock()
	byCaller := map[deniedCaller][]AWSDeniedCallMinute{}
	for at, minute := range sums {
		byCaller[at.caller] = append(byCaller[at.caller], *minute)
	}
	var out []AWSDeniedCallMinute
	var capped []AWSDeniedCaller
	for _, caller := range callers {
		list := byCaller[caller.id()]
		slices.SortFunc(list, func(left, right AWSDeniedCallMinute) int {
			if !left.Minute.Equal(right.Minute) {
				return right.Minute.Compare(left.Minute)
			}
			return strings.Compare(left.EventName, right.EventName)
		})
		if perCaller > 0 && len(list) > perCaller {
			list = list[:perCaller]
			capped = append(capped, caller)
		}
		out = append(out, list...)
	}
	return out, capped, nil
}

// deniedCountWhere is the denied failure counts of the query window over
// the SQL tables, organizations merged as for the feed.
func (t *sqlTables) deniedCountWhere(scope tenancy.OrgScope, query AWSChangeRowsQuery) sqlWhere {
	feedQuery := AWSChangeFeedQuery{Account: query.Account, Since: query.Since, Until: query.Until, Inherited: query.Inherited}
	condition, args := largestCount(scope.Read, "n", scope.Write, query.Inherited)
	where := t.feedWhere(condition, args, "n", "minute", feedQuery)
	if condition, args, ok := query.Inherited.inheritedCondition(scope.Write, "n", "account"); ok {
		where.add(condition, args...)
	}
	where.add("n.kind = ?", AWSChangeCountFailure)
	denied, deniedArgs := deniedCodeCondition("n.error_code")
	where.add(denied, deniedArgs...)
	return where
}

// AWSDeniedCallers is the caller read over the SQL tables: one line per
// caller, filtered to callers that could make a burst, highest first.
func (t *sqlTables) AWSDeniedCallers(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery, minCalls int64, minAPIs int) ([]AWSDeniedCaller, bool, error) {
	db, err := t.tablesDB()
	if err != nil {
		return nil, false, err
	}
	scope = inventoryScope(scope)
	where := t.deniedCountWhere(scope, query)
	limit := query.limit()
	rows, err := db.QueryContext(ctx, t.q(`SELECT n.actor, n.actor_key, MAX(n.actor_class), SUM(n.events), COUNT(DISTINCT n.event_name)
 FROM aws_change_counts n WHERE `+where.String()+` GROUP BY n.actor, n.actor_key
 HAVING SUM(n.events) >= ? AND COUNT(DISTINCT n.event_name) >= ?
 ORDER BY SUM(n.events) DESC, n.actor, n.actor_key LIMIT ?`), append(where.args, minCalls, minAPIs, limit+1)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]AWSDeniedCaller, 0)
	for rows.Next() {
		var caller AWSDeniedCaller
		if err := rows.Scan(&caller.Actor, &caller.ActorKey, &caller.ActorClass, &caller.Calls, &caller.APIs); err != nil {
			return nil, false, err
		}
		out = append(out, caller)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// deniedMinuteChunk is how many callers one per-minute query names.
const deniedMinuteChunk = 200

// AWSDeniedCallMinutes is the per-minute read over the SQL tables, a few
// hundred callers per query, each caller's newest perCaller minutes.
func (t *sqlTables) AWSDeniedCallMinutes(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery, callers []AWSDeniedCaller, perCaller int) ([]AWSDeniedCallMinute, []AWSDeniedCaller, error) {
	db, err := t.tablesDB()
	if err != nil {
		return nil, nil, err
	}
	scope = inventoryScope(scope)
	byID := map[deniedCaller]AWSDeniedCaller{}
	for _, caller := range callers {
		byID[caller.id()] = caller
	}
	limit := perCaller
	if limit <= 0 {
		limit = DefaultAWSChangeReadCap
	}
	var out []AWSDeniedCallMinute
	var capped []AWSDeniedCaller
	for start := 0; start < len(callers); start += deniedMinuteChunk {
		chunk := callers[start:min(start+deniedMinuteChunk, len(callers))]
		// The callers lead the join (CROSS JOIN keeps SQLite's order), so
		// each is looked up by the caller index rather than every count of
		// the day tested against all of them.
		values := make([]string, 0, len(chunk))
		args := make([]any, 0, 2*len(chunk))
		for _, caller := range chunk {
			values = append(values, "(?, ?)")
			args = append(args, caller.Actor, caller.ActorKey)
		}
		where := t.deniedCountWhere(scope, query)
		rows, err := db.QueryContext(ctx, t.q(`SELECT actor, actor_key, actor_class, event_name, minute, calls FROM (
 SELECT n.actor, n.actor_key, MAX(n.actor_class) AS actor_class, n.event_name, n.minute, SUM(n.events) AS calls,
  ROW_NUMBER() OVER (PARTITION BY n.actor, n.actor_key ORDER BY n.minute DESC, n.event_name) AS place
 FROM (VALUES `+strings.Join(values, ", ")+`) wanted CROSS JOIN aws_change_counts n
 WHERE n.actor = wanted.column1 AND n.actor_key = wanted.column2 AND `+where.String()+` GROUP BY n.actor, n.actor_key, n.event_name, n.minute
) ranked WHERE place <= ? ORDER BY actor, actor_key, minute DESC, event_name`), append(append(args, where.args...), limit+1)...)
		if err != nil {
			return nil, nil, err
		}
		taken := map[deniedCaller]int{}
		for rows.Next() {
			var minute AWSDeniedCallMinute
			var at tableTimeValue
			if err := rows.Scan(&minute.Actor, &minute.ActorKey, &minute.ActorClass, &minute.EventName, &at, &minute.Calls); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			id := deniedCaller{minute.Actor, minute.ActorKey}
			if taken[id]++; taken[id] > limit {
				continue
			}
			minute.Minute = at.Time.UTC()
			out = append(out, minute)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, nil, err
		}
		for _, caller := range chunk {
			if taken[caller.id()] > limit {
				capped = append(capped, byID[caller.id()])
			}
		}
	}
	return out, capped, nil
}

// AWSDeniedCallers reads the callers that could make a burst.
func (p *postgresProvider) AWSDeniedCallers(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery, minCalls int64, minAPIs int) ([]AWSDeniedCaller, bool, error) {
	return p.tablesRead().AWSDeniedCallers(ctx, scope, query, minCalls, minAPIs)
}

// AWSDeniedCallMinutes reads the callers' per-minute, per-API denied calls.
func (p *postgresProvider) AWSDeniedCallMinutes(ctx context.Context, scope tenancy.OrgScope, query AWSChangeRowsQuery, callers []AWSDeniedCaller, perCaller int) ([]AWSDeniedCallMinute, []AWSDeniedCaller, error) {
	return p.tablesRead().AWSDeniedCallMinutes(ctx, scope, query, callers, perCaller)
}
