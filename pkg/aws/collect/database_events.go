package collect

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// Kinds of database events the database rule opens on.
const (
	DBEventFailover   = "failover"
	DBEventRestart    = "restart"
	DBEventLowStorage = "low_storage"
)

// serviceDatabaseEvents is the unit that reads RDS events, hourly.
const serviceDatabaseEvents = "rds-events"

// DatabaseEventCategories are the RDS event categories the collector asks
// for: what shows a failover, a restart, a recovery or low storage, and
// what can explain one as planned (maintenance, a configuration change, a
// start after a stop). Backups, snapshots, creation and deletion, the bulk
// of a database's events, are filtered out by RDS.
var DatabaseEventCategories = []string{
	"availability", "configuration change", "failover", "failure", "low storage", "maintenance", "notification", "recovery",
}

// Database event read window and limits.
const (
	// databaseEventLookback is how far back events are read: the day the
	// rule opens on, plus the hour before its oldest event, where a
	// planned cause would be.
	databaseEventLookback = model.DatabaseEventWindow + plannedCauseWindow
	// databaseEventRecent is the newest stretch of the window, read first:
	// RDS pages events oldest first, so a read the page cap stops keeps
	// the newest hours, the ones still being judged.
	databaseEventRecent = 2 * time.Hour
	// maxDatabaseEventPages caps one run's event pages (100 events each).
	// Beyond it the run commits what it read with a capped gap, so the
	// rule can't confirm and never resolves.
	maxDatabaseEventPages = 20
	// trailSettleWait is how long an event waits for CloudTrail covering
	// the hour before it to settle; after it, the event is unproven.
	trailSettleWait = 2 * time.Hour
	// trailLateDelivery is how old an event must be before CloudTrail
	// around it is trusted: CloudTrail can deliver an event later than
	// the poller's overlap, so a just-settled window may still grow.
	trailLateDelivery = 30 * time.Minute
)

// plannedCauseWindow is how soon before a failover, restart or recovery a
// planned cause (maintenance, a configuration change, a user's reboot or
// modify) explains it.
const plannedCauseWindow = time.Hour

// plannedCauseSkew allows a user action CloudTrail records a little after
// the RDS event it caused.
const plannedCauseSkew = 5 * time.Minute

// userDatabaseActions are the CloudTrail events by which a user reboots,
// fails over, modifies or starts a database: what follows them is planned.
// A ModifyDBCluster marks every restart of the cluster's instances in the
// next hour as planned, whether or not the change needed one; accepted.
var userDatabaseActions = []string{
	"RebootDBInstance", "RebootDBCluster", "FailoverDBCluster", "FailoverGlobalCluster", "SwitchoverGlobalCluster",
	"ModifyDBInstance", "ModifyDBCluster", "StartDBInstance", "StartDBCluster", "PromoteReadReplica", "PromoteReadReplicaDBCluster",
	"DeleteDBInstance",
}

// memberRemovals are the actions on an instance that change its cluster:
// deleting the writer makes RDS fail the cluster over.
var memberRemovals = []string{"DeleteDBInstance"}

// databaseEvent is what one RDS event says, by AWS's event list
// (docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_Events.Messages.html).
// The DescribeEvents answer carries the category and message, not the event
// ID, so the message is matched; the IDs are in the comments.
type databaseEvent int

const (
	dbEventOther databaseEvent = iota
	dbEventFailover
	dbEventRestart
	dbEventRecovery
	dbEventLowStorage
	dbEventPlannedCause
)

// classifyDatabaseEvent reads one event.
func classifyDatabaseEvent(categories []string, message string) databaseEvent {
	text := strings.ToLower(message)
	has := func(category string) bool { return slices.Contains(categories, category) }
	switch {
	case has("low storage"),
		// RDS-EVENT-0221 storage-full shutdown, 0222 free storage low.
		has("availability") && (strings.Contains(text, "storage-full threshold") || strings.Contains(text, "free storage capacity")):
		return dbEventLowStorage
	case has("failover"):
		switch {
		// RDS-EVENT-0034 a user's failover not attempted; RDS-EVENT-0069
		// a user's cluster failover that failed: nothing failed over.
		case strings.HasPrefix(text, "abandoning user requested failover"), strings.HasPrefix(text, "cluster failover failed"):
			return dbEventOther
		}
		// RDS-EVENT-0013, 0015, 0049, 0050, 0051, 0065; cluster 0070-0073.
		return dbEventFailover
	case has("availability") && (strings.Contains(text, "db instance restarted") || strings.Contains(text, "error restarting")):
		// RDS-EVENT-0006 restarted, 0022 error restarting.
		return dbEventRestart
	case has("recovery") && (strings.Contains(text, "recovery of the db instance has started") ||
		strings.Contains(text, "multi-az instance recovery started") || strings.Contains(text, "recovery of standby db instance has started")):
		// RDS-EVENT-0020, 0052, 0361.
		return dbEventRecovery
	case has("maintenance"):
		// Notices of work not done yet are no cause: an upgrade available
		// (RDS-EVENT-0155, 0156), an upgrade requirement (0287), staged
		// resources (0624-0627).
		for _, notice := range []string{"upgrade available", "requirement detected", "stage", "preparing"} {
			if strings.Contains(text, notice) {
				return dbEventOther
			}
		}
		return dbEventPlannedCause
	case has("configuration change"):
		// Storage changes, Multi-AZ conversion (RDS-EVENT-0024, 0025),
		// storage configuration upgrades, log volumes.
		return dbEventPlannedCause
	case has("notification") && (strings.HasPrefix(text, "db instance started") || strings.Contains(text, "is being started")):
		// RDS-EVENT-0088 started, 0154 started after seven days stopped.
		return dbEventPlannedCause
	}
	return dbEventOther
}

// inMaintenanceWindow reports whether at falls inside a weekly window as
// RDS writes it, in UTC: "sun:05:00-sun:05:30", possibly wrapping the week.
func inMaintenanceWindow(window string, at time.Time) bool {
	from, to, ok := strings.Cut(strings.ToLower(window), "-")
	if !ok {
		return false
	}
	start, okStart := weekMinute(from)
	end, okEnd := weekMinute(to)
	if !okStart || !okEnd {
		return false
	}
	at = at.UTC()
	minute := int(at.Weekday())*24*60 + at.Hour()*60 + at.Minute()
	if start <= end {
		return minute >= start && minute < end
	}
	return minute >= start || minute < end
}

// weekMinute reads "ddd:hh:mm" as minutes since Sunday 00:00.
func weekMinute(value string) (int, bool) {
	parts := strings.Split(value, ":")
	if len(parts) != 3 {
		return 0, false
	}
	day := slices.Index([]string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}, parts[0])
	at, err := time.Parse("15:04", parts[1]+":"+parts[2])
	if day < 0 || err != nil {
		return 0, false
	}
	return day*24*60 + at.Hour()*60 + at.Minute(), true
}

// trailState is what CloudTrail can say about the time around one event.
type trailState int

const (
	trailSettled trailState = iota
	trailUnsettled
	trailUnread
)

// trail is the stored CloudTrail coverage and the user actions on each
// database, as one Changes query over the event window returned it.
type trail struct {
	result snapshot.ChangesResult
	err    error
	// actions are the times a user rebooted, failed over, modified or
	// started each database, by lower-case ARN.
	actions map[string][]time.Time
	// removals are the times a user deleted an Aurora instance whose
	// cluster neither the change nor the inventory names: it may have been
	// any cluster's member, so a cluster event after it is not proven
	// either way.
	removals []time.Time
}

// databaseInventory is what the stored rds read says about the Region's
// databases, for judging their events.
type databaseInventory struct {
	// read is false when the rds read failed or is not current: windows,
	// membership and global databases are then not known.
	read bool
	// windows are the maintenance windows, by ARN.
	windows map[string]string
	// members are each cluster's instances, by cluster ARN.
	members map[string][]string
	// globals are the Region's clusters of each global database, by the
	// global database's ARN.
	globals map[string][]string
	// global marks the clusters and instances that belong to a global
	// database, whose failover a user may start in another Region.
	global map[string]bool
	// engines are the stored databases' engines, by lower-case ARN.
	engines map[string]string
}

// newTrail reads the trail answer: the user actions on each database. An
// action on a cluster is an action on each of its member instances too,
// and an action on a global database (a failover or switchover) one on
// each of its clusters here and their instances, so an Aurora cluster
// reboot, failover or switchover explains the restarts it causes.
func newTrail(result snapshot.ChangesResult, err error, inventory databaseInventory) trail {
	out := trail{result: result, err: err, actions: map[string][]time.Time{}}
	if err != nil {
		return out
	}
	members := map[string][]string{}
	for cluster, instances := range inventory.members {
		members[strings.ToLower(cluster)] = instances
	}
	clusters := map[string][]string{}
	for global, list := range inventory.globals {
		clusters[strings.ToLower(global)] = list
	}
	add := func(arn string, at time.Time) {
		key := strings.ToLower(arn)
		out.actions[key] = append(out.actions[key], at)
		for _, instance := range members[key] {
			out.actions[strings.ToLower(instance)] = append(out.actions[strings.ToLower(instance)], at)
		}
	}
	for _, change := range result.Changes {
		if change.ErrorCode != "" || !slices.Contains(userDatabaseActions, change.EventName) {
			continue
		}
		for _, arn := range change.Resources {
			add(arn, change.Time)
			for _, cluster := range clusters[strings.ToLower(arn)] {
				add(cluster, change.Time)
			}
		}
		if slices.Contains(memberRemovals, change.EventName) {
			// Removing a member is a cause of its cluster's failover and its
			// other members' restarts. The cluster comes from the change
			// itself (CloudTrail's response names an Aurora member's
			// cluster, kept as a resource) or from the inventory; never
			// guessed from a name.
			named := false
			for _, arn := range change.Resources {
				if strings.Contains(strings.ToLower(arn), ":cluster:") {
					named = true
				} else if cluster := inventory.clusterOf(arn); cluster != "" {
					add(cluster, change.Time)
					named = true
				}
			}
			if !named && inventory.auroraDeletion(change) {
				out.removals = append(out.removals, change.Time)
			}
		}
	}
	return out
}

// auroraDeletion reports whether a deletion removed an Aurora instance:
// by the engine CloudTrail's response carries, or else by the instance's
// stored inventory record. Only an Aurora instance can belong to a
// cluster; any other deletion, and one whose engine is not known, says
// nothing about a cluster.
func (inventory databaseInventory) auroraDeletion(change model.Change) bool {
	engine := change.Fields["engine"]
	if engine == "" {
		for _, arn := range change.Resources {
			if found := inventory.engines[strings.ToLower(arn)]; found != "" {
				engine = found
			}
		}
	}
	return strings.HasPrefix(strings.ToLower(engine), "aurora")
}

// removedNearby reports whether a user deleted an Aurora instance of
// unknown cluster in [from, to).
func (trail trail) removedNearby(from, to time.Time) bool {
	for _, at := range trail.removals {
		if !at.Before(from) && at.Before(to) {
			return true
		}
	}
	return false
}

// clusterOf is the cluster an instance belongs to by the inventory's
// membership; "" when no cluster lists it.
func (inventory databaseInventory) clusterOf(instance string) string {
	for cluster, instances := range inventory.members {
		for _, member := range instances {
			if strings.EqualFold(member, instance) {
				return cluster
			}
		}
	}
	return ""
}

// state is whether CloudTrail over [from, to) has settled: read to the end
// and past the poller's overlap, with no gap. A gap that can clear on its
// own (not checked yet, throttled, a timeout or server error) is
// unsettled; a denied or switched-off trail, a capped answer or a failed
// query is unread.
func (trail trail) state(from, to time.Time) trailState {
	if trail.err != nil || trail.result.Truncated {
		return trailUnread
	}
	settled := true
	for _, gap := range trail.result.Gaps {
		// RDS calls are regional: the global stream, which holds only
		// global services' events, never records one.
		if gap.Region == model.GlobalRegion || !gap.From.Before(to) || !gap.To.After(from) {
			continue
		}
		switch gap.Reason {
		case model.GapDenied, model.GapNotEnabled, model.GapNotOnPlan, model.GapCapped:
			return trailUnread
		}
		settled = false
	}
	if !settled || !trail.result.Complete && len(trail.result.Gaps) == 0 {
		// Gaps not checked yet, or no change poll at all.
		return trailUnsettled
	}
	return trailSettled
}

// planned reports whether a user's action in [from, to) explains an event
// on arn.
func (trail trail) planned(arn string, from, to time.Time) bool {
	for _, at := range trail.actions[strings.ToLower(arn)] {
		if !at.Before(from) && at.Before(to) {
			return true
		}
	}
	return false
}

// judgeDatabaseEvents finds, per database ARN, the newest failover,
// restart (a recovery counts as one) and low-storage event of the day
// before now, and its class. A failover, restart or recovery is planned,
// and left out, when it falls inside the database's maintenance window
// (windows, by ARN) or within plannedCauseWindow after a maintenance,
// configuration-change or start event of the same database. Otherwise
// CloudTrail decides: a user's reboot, failover, modify or start in that
// hour makes it planned, none makes it unplanned, but only once the event
// is trailLateDelivery old and the trail over [event - 1 h, event + 5 min]
// has settled. An unsettled trail waits up to trailSettleWait; a trail
// that can't be read, or is still unsettled then, makes the event
// unproven, never unplanned. Low storage is never planned.
//
// An event on a member of a global database is judged on the trail of every
// Region of the account (all), since its failover or switchover may have
// been started in another Region; any other on its own Region's (local).
// The caller judges only on a current inventory and a readable trail
// (collectDatabaseEvents keeps the last judgement otherwise).
func judgeDatabaseEvents(events []rdstypes.Event, inventory databaseInventory, local, all trail, now time.Time) map[string][]model.DatabaseEventFact {
	windows := inventory.windows
	causes := map[string][]time.Time{}
	for _, event := range events {
		if classifyDatabaseEvent(event.EventCategories, deref(event.Message)) == dbEventPlannedCause {
			arn := deref(event.SourceArn)
			causes[arn] = append(causes[arn], derefTime(event.Date))
		}
	}
	// An Aurora member is maintained with its cluster: the cluster's
	// window and its maintenance or configuration events explain the
	// member's restarts, whatever the instance's own window says.
	clusterOf := map[string]string{}
	for cluster, instances := range inventory.members {
		for _, instance := range instances {
			clusterOf[instance] = cluster
		}
	}
	plannedInRDS := func(arn string, at time.Time) bool {
		for _, source := range []string{arn, clusterOf[arn]} {
			if source == "" {
				continue
			}
			if inMaintenanceWindow(windows[source], at) {
				return true
			}
			for _, cause := range causes[source] {
				if !cause.After(at.Add(plannedCauseSkew)) && at.Sub(cause) <= plannedCauseWindow {
					return true
				}
			}
		}
		return false
	}
	rank := map[string]int{model.DatabaseEventUnproven: 1, model.DatabaseEventUnplanned: 2}
	newest := map[string]map[string]model.DatabaseEventFact{}
	note := func(arn, kind, class string, at time.Time) {
		if newest[arn] == nil {
			newest[arn] = map[string]model.DatabaseEventFact{}
		}
		held, ok := newest[arn][kind]
		if !ok || rank[class] > rank[held.Class] || rank[class] == rank[held.Class] && at.After(held.At) {
			newest[arn][kind] = model.DatabaseEventFact{Kind: kind, Class: class, At: at}
		}
	}
	for _, event := range events {
		arn, at := deref(event.SourceArn), derefTime(event.Date)
		if arn == "" || at.IsZero() || now.Sub(at) > model.DatabaseEventWindow {
			continue
		}
		kind := ""
		switch classifyDatabaseEvent(event.EventCategories, deref(event.Message)) {
		case dbEventLowStorage:
			note(arn, DBEventLowStorage, model.DatabaseEventUnplanned, at)
			continue
		case dbEventFailover:
			kind = DBEventFailover
		case dbEventRestart, dbEventRecovery:
			kind = DBEventRestart
		default:
			continue
		}
		from, to := at.Add(-plannedCauseWindow), at.Add(plannedCauseSkew)
		trail := local
		if inventory.global[strings.ToLower(arn)] {
			trail = all
		}
		// A cause found is a cause: whatever gaps remain elsewhere, a
		// planned action read in the trail makes the event planned. Gaps
		// decide only when none was found.
		if plannedInRDS(arn, at) || local.planned(arn, from, to) || trail.planned(arn, from, to) || now.Sub(at) < trailLateDelivery {
			// Planned, or too new to trust the trail around it yet.
			continue
		}
		// A cluster or cluster member's event after a user deleted an
		// instance of unknown cluster: that deletion may be its cause.
		inCluster := strings.Contains(strings.ToLower(arn), ":cluster:") || clusterOf[arn] != ""
		switch state := trail.state(from, to); {
		case state == trailSettled && inCluster && (trail.removedNearby(from, to) || local.removedNearby(from, to)):
			note(arn, kind, model.DatabaseEventUnproven, at)
		case state == trailSettled:
			note(arn, kind, model.DatabaseEventUnplanned, at)
		case state == trailUnsettled:
			if now.Sub(at) >= trailSettleWait {
				note(arn, kind, model.DatabaseEventUnproven, at)
			}
		default:
			note(arn, kind, model.DatabaseEventUnproven, at)
		}
	}
	out := map[string][]model.DatabaseEventFact{}
	for arn, kinds := range newest {
		for _, kind := range []string{DBEventFailover, DBEventLowStorage, DBEventRestart} {
			if fact, ok := kinds[kind]; ok {
				out[arn] = append(out[arn], fact)
			}
		}
	}
	return out
}

// collectDatabaseEvents reads the Region's RDS events of the last
// databaseEventLookback, in DatabaseEventCategories only, newest stretch
// first, and keeps each database's judged failovers, restarts and
// low-storage events of the last day as health items. It reads the
// databases' maintenance windows and the CloudTrail changes from the
// store: no other AWS call.
func collectDatabaseEvents(ctx context.Context, c *call) (result, error) {
	var out result
	endpoint, client, stack, err := c.env.endpoint("rds", c.endpointRegion)
	if err != nil {
		return out, err
	}
	api := rds.NewFromConfig(c.env.config(c.endpointRegion), func(options *rds.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	})
	recent, oldest := c.now.Add(-databaseEventRecent), c.now.Add(-databaseEventLookback)
	var events []rdstypes.Event
	pages := 0
	for _, window := range [][2]time.Time{{recent, c.now}, {oldest, recent}} {
		start, end := window[0], window[1]
		var marker *string
		for {
			if pages == maxDatabaseEventPages {
				out.gaps = append(out.gaps, c.capGap("DescribeEvents", pages, 0))
				break
			}
			pages++
			page, err := api.DescribeEvents(ctx, &rds.DescribeEventsInput{StartTime: &start, EndTime: &end,
				EventCategories: DatabaseEventCategories, MaxRecords: aws.Int32(100), Marker: marker})
			if err != nil {
				return out, err
			}
			events = append(events, page.Events...)
			if marker = page.Marker; deref(marker) == "" {
				break
			}
		}
		if pages == maxDatabaseEventPages && len(out.gaps) > 0 {
			break
		}
	}
	inventory := c.databaseInventory(ctx)
	local, all := newTrail(snapshot.ChangesResult{}, errNoTrail, inventory), newTrail(snapshot.ChangesResult{}, errNoTrail, inventory)
	if c.changes != nil {
		since, until := oldest.Add(-plannedCauseWindow), c.now.Add(time.Minute)
		result, err := c.changes(ctx, snapshot.Query{Account: c.unit.Account, Region: c.unit.Region, Service: "rds"}, since, until)
		local = newTrail(result, err, inventory)
		// A global database's failover or switchover is recorded in the
		// Region it was started from: read every Region of the account.
		result, err = c.changes(ctx, snapshot.Query{Account: c.unit.Account, Service: "rds"}, since, until)
		all = newTrail(result, err, inventory)
	}
	if !inventory.read || c.changes != nil && (local.err != nil || all.err != nil) {
		// The databases' windows and membership, or the stored trail,
		// can't be read now: judging would change what earlier runs
		// judged on complete reads. The run keeps the last judgement as
		// its current facts, so the rule sees the same events and changes
		// nothing until a complete read judges again.
		because := snapshot.KeptInventoryNotCurrent
		if inventory.read {
			because = snapshot.KeptChangesNotRead
		}
		return c.keepDatabaseJudgement(ctx, out, because)
	}
	judged := judgeDatabaseEvents(events, inventory, local, all, c.now)
	arns := make([]string, 0, len(judged))
	for arn := range judged {
		arns = append(arns, arn)
	}
	slices.Sort(arns)
	for _, arn := range arns {
		for _, fact := range judged[arn] {
			out.health = append(out.health, fact.Health(c.unit.Account, c.unit.Region, arn, databaseEventSummary(fact)))
		}
	}
	return out, nil
}

// databaseInventory reads the Region's databases from the store: their
// maintenance windows, cluster membership and global databases. It is read
// only when the rds read is current: committed, with no error and no gap.
func (c *call) databaseInventory(ctx context.Context) databaseInventory {
	out := databaseInventory{windows: map[string]string{}, members: map[string][]string{}, globals: map[string][]string{}, global: map[string]bool{},
		engines: map[string]string{}}
	if c.inventory == nil {
		return out
	}
	databases, err := c.inventory(ctx, snapshot.Query{Account: c.unit.Account, Region: c.unit.Region, Service: "rds"})
	if err != nil {
		return out
	}
	for _, status := range databases.Units {
		if status.Unit.Service == "rds" && status.Unit.Region == c.unit.Region {
			out.read = status.Sync.State == model.SyncOK && status.Sync.ErrorCode == "" && len(status.Sync.Gaps) == 0
		}
	}
	for _, gap := range databases.Gaps {
		if gap.Service == "rds" {
			out.read = false
		}
	}
	if !out.read {
		return out
	}
	globalOf := map[string]string{}
	for _, database := range databases.Resources {
		out.windows[database.ARN] = database.Attributes[model.AttrMaintenanceWindow]
		out.engines[strings.ToLower(database.ARN)] = database.Attributes[model.AttrEngine]
		if global := database.Attributes[model.AttrGlobalCluster]; database.Type == "db-cluster" && global != "" {
			arn := "arn:" + model.PartitionForRegion(c.unit.Region) + ":rds::" + c.unit.Account + ":global-cluster:" + strings.ToLower(global)
			out.globals[arn] = append(out.globals[arn], database.ARN)
			globalOf[strings.ToLower(database.ARN)] = arn
			out.global[strings.ToLower(database.ARN)] = true
		}
		for _, relation := range database.Relations {
			if database.Type == "db-instance" && relation.Type == model.RelationMemberOf {
				out.members[relation.Target] = append(out.members[relation.Target], database.ARN)
			}
		}
	}
	for cluster, instances := range out.members {
		if globalOf[strings.ToLower(cluster)] != "" {
			for _, instance := range instances {
				out.global[strings.ToLower(instance)] = true
			}
		}
	}
	return out
}

// keepDatabaseJudgement commits the unit's last judged events again as its
// current facts, each marked with the time it was judged and why it was
// not judged again. The events read itself succeeded, so the run names no
// gap: the rule reads the same facts and opens, resolves and changes
// nothing, and the Coverage page shows the source as read, with a note
// that the judgement was kept. A store that can't be read fails the run,
// which keeps the last good generation all the same.
func (c *call) keepDatabaseJudgement(ctx context.Context, out result, because string) (result, error) {
	if c.storedHealth == nil {
		return out, errNoTrail
	}
	last, err := c.storedHealth(ctx, snapshot.Query{Account: c.unit.Account, Region: c.unit.Region})
	if err != nil {
		return out, err
	}
	// The facts were judged on the unit's last good run, unless an earlier
	// run kept them already: they then say when.
	var judgedAt time.Time
	for _, status := range last.Units {
		if status.Unit.Service == c.unit.Service && status.Unit.Region == c.unit.Region {
			judgedAt = status.Sync.LastGoodAt
		}
	}
	if judgedAt.IsZero() {
		judgedAt = c.now
	}
	for _, item := range last.Health {
		if _, ok := model.DatabaseEventFactOf(item); ok && item.Region == c.unit.Region {
			out.health = append(out.health, snapshot.KeepJudgement(item, c.unit.Service, judgedAt, because))
		}
	}
	return out, nil
}

// errNoTrail stands for a collector with no change store: CloudTrail is
// not read.
var errNoTrail = errors.New("no change store")

// databaseEventSummary is the health line of one judged event.
func databaseEventSummary(fact model.DatabaseEventFact) string {
	what := map[string]string{DBEventFailover: "Failed over", DBEventRestart: "Restarted", DBEventLowStorage: "Low on storage"}[fact.Kind]
	if fact.Class == model.DatabaseEventUnproven {
		return what + "; cause not proven (CloudTrail not read)"
	}
	if fact.Kind == DBEventLowStorage {
		return what
	}
	return what + " with no planned cause"
}
