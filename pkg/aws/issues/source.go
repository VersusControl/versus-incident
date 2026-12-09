package issues

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// Source gives the evaluator the accounts to evaluate and a view of each.
// It reads stores only; it never calls AWS.
type Source interface {
	Accounts(ctx context.Context) ([]string, error)
	View(ctx context.Context, account string) (View, error)
}

// SnapshotReader is the part of the snapshot store a SnapshotSource reads.
type SnapshotReader interface {
	Accounts() ([]string, error)
	Resources(ctx context.Context, query snapshot.Query) (snapshot.ResourcesResult, error)
	Health(ctx context.Context, query snapshot.Query) (snapshot.HealthResult, error)
	Sync(ctx context.Context, query snapshot.Query) ([]snapshot.UnitStatus, error)
}

// ChangesReader is a SnapshotReader that also reads the change feed; a
// view's changes come from it when the store is one.
type ChangesReader interface {
	RuleChangesRead(ctx context.Context, account string, names []string, since, until time.Time) (snapshot.RuleRead, error)
}

// ActivityEvents are the events the rules judge from the change feed; a
// view reads only these, and every failed attempt.
var ActivityEvents = []string{
	"StopLogging", "StartLogging", "DeleteTrail", "UpdateTrail", "PutEventSelectors",
	"DeleteDetector", "UpdateDetector", "DisableSecurityHub", "DeleteAnalyzer",
	"StopConfigurationRecorder", "DeleteConfigurationRecorder", "ScheduleKeyDeletion", "CancelKeyDeletion",
	"CreateLoginProfile", "UpdateLoginProfile", "CreateAccessKey", "UpdateAssumeRolePolicy",
	"AttachUserPolicy", "AttachRolePolicy", "PutUserPolicy", "PutRolePolicy",
	"AuthorizeSecurityGroupIngress", "DeleteBucketPublicAccessBlock", "ModifySnapshotAttribute", "ModifyImageAttribute",
	"AddPermission20150331v2", "AddPermission20150331", "AddPermission",
}

// Labeler labels the accounts a view's relations name, the way the
// topology does. It is read once per view.
type Labeler func(ctx context.Context) (func(account string) AccountLabel, error)

// SnapshotSource reads views from the collectors' snapshot store.
type SnapshotSource struct {
	store   SnapshotReader
	labeler Labeler
	savings SavingsReader
}

// SavingsReader reads the monthly savings, in micros, FinOps found for
// deleting an account's resources, by resource ID.
type SavingsReader func(ctx context.Context, account string) (map[string]int64, error)

// WithSavings sets where a view's FinOps savings come from. Without one,
// or when it fails, a view carries none and every saving reads not known.
func WithSavings(savings SavingsReader) SourceOption {
	return func(source *SnapshotSource) { source.savings = savings }
}

// SourceOption adjusts a SnapshotSource.
type SourceOption func(*SnapshotSource)

// WithLabeler sets how the accounts a view's relations name are labelled.
// Without one, or when it fails, a view carries no labels and a rule that
// needs them is not assessed.
func WithLabeler(labeler Labeler) SourceOption {
	return func(source *SnapshotSource) { source.labeler = labeler }
}

// NewSnapshotSource returns a source over the snapshot store.
func NewSnapshotSource(store SnapshotReader, options ...SourceOption) *SnapshotSource {
	source := &SnapshotSource{store: store}
	for _, option := range options {
		option(source)
	}
	return source
}

// CollectionReader is a Source that also says how far each account's first
// collection has come, from the collectors' stored unit states. The alert
// path holds the first-read summary while an account is still in it.
type CollectionReader interface {
	Collection(ctx context.Context) ([]AccountCollection, error)
}

// AccountCollection is how far one account's first collection has come.
type AccountCollection struct {
	Account string
	// Pending is set while a unit of the account has never finished a
	// read. A read that ended denied, capped or not offered is finished.
	Pending bool
	// StartedAt is when the account's first read started: the earliest
	// time any of its units was attempted or committed. Zero when none
	// has been.
	StartedAt time.Time
	// ConnectedAt is when the account was connected, or first seen
	// connected when that is not stored. An account whose first read has
	// not started is pending for at most FirstReadHoldAtMost after it.
	ConnectedAt time.Time
}

// Collection reads every account's unit states in one read.
func (source *SnapshotSource) Collection(ctx context.Context) ([]AccountCollection, error) {
	units, err := source.store.Sync(ctx, snapshot.Query{})
	if err != nil {
		return nil, err
	}
	return CollectionOf(units), nil
}

// CollectionOf folds unit states into each account's first-collection
// progress, in account order.
func CollectionOf(units []snapshot.UnitStatus) []AccountCollection {
	byAccount := map[string]*AccountCollection{}
	for _, status := range units {
		entry := byAccount[status.Unit.Account]
		if entry == nil {
			entry = &AccountCollection{Account: status.Unit.Account}
			byAccount[status.Unit.Account] = entry
		}
		if status.Sync.State == model.SyncPending || status.Sync.State == "" || neverRead(status) {
			entry.Pending = true
		}
		for _, at := range []time.Time{status.Sync.AttemptedAt, status.Sync.LastGoodAt, status.CommittedAt} {
			if !at.IsZero() && (entry.StartedAt.IsZero() || at.Before(entry.StartedAt)) {
				entry.StartedAt = at.UTC()
			}
		}
	}
	out := make([]AccountCollection, 0, len(byAccount))
	for _, entry := range byAccount {
		out = append(out, *entry)
	}
	slices.SortFunc(out, func(left, right AccountCollection) int { return strings.Compare(left.Account, right.Account) })
	return out
}

// neverRead reports a unit whose attempts have all failed for a reason
// that may clear by itself (a timeout, a network error, throttling) and
// that has never read: its first read has not happened yet, so the
// account's first collection is not over. A unit refused, off, not
// offered or capped has its answer, and counts as read.
func neverRead(status snapshot.UnitStatus) bool {
	if status.Sync.State != model.SyncFailed || status.HasData || !status.Sync.LastGoodAt.IsZero() {
		return false
	}
	switch model.GapReasonForCode(status.Sync.ErrorCode) {
	case model.GapNotChecked, model.GapThrottled:
		return true
	}
	return false
}

// Accounts lists the accounts the store holds data for.
func (source *SnapshotSource) Accounts(context.Context) ([]string, error) {
	return source.store.Accounts()
}

// View reads one account's current resources and resource-policy entries,
// health, gaps, the latest read of every unit service, and the labels of
// the accounts its relations name.
func (source *SnapshotSource) View(ctx context.Context, account string) (View, error) {
	query := snapshot.Query{Account: account}
	// The trails are in the view: the detection-off rule reads whether
	// they are logging.
	resources, err := source.store.Resources(ctx, snapshot.Query{Account: account, PolicyEntries: true, Trails: true})
	if err != nil {
		return View{}, err
	}
	var kept, entries []model.Resource
	for _, resource := range resources.Resources {
		if resource.Type == model.ResourcePolicyType {
			entries = append(entries, resource)
			continue
		}
		kept = append(kept, resource)
	}
	health, err := source.store.Health(ctx, query)
	if err != nil {
		return View{}, err
	}
	units, err := source.store.Sync(ctx, query)
	if err != nil {
		return View{}, err
	}
	asOf := AsOfUnits(units)
	reads := ReadsOf(units)
	read := source.changesOf(ctx, account, asOf)
	changes, complete := read.Changes, read.Complete
	if !complete {
		// A capped change read holds the newest events: the rules that
		// read the feed judge them in part, opening and raising from what
		// was read, while nothing they raised resolves. A failed read
		// judges nothing: those rules are not assessed this cycle.
		state := ReadNotRead
		if read.Capped {
			state = ReadCapped
		}
		for key := range reads {
			if key.Service == snapshot.ChangeService {
				reads[key] = state
			}
		}
	}
	return NewView(ViewData{
		Account: account, AsOf: asOf, Resources: kept, PolicyEntries: entries, Health: health.Health,
		Gaps: append(append([]model.Gap{}, resources.Gaps...), health.Gaps...), Reads: reads, ReadAt: ReadTimesOf(units), CheckedAt: CheckedTimesOf(units),
		Labels: source.labels(ctx, append(kept, entries...)), Savings: source.savingsOf(ctx, account),
		Changes: changes, ChangesComplete: complete, ChangesCapped: read.Capped, FailedChangesCapped: read.FailedCapped,
		DeniedCounts: read.DeniedCounts, DeniedCountsComplete: read.DeniedCountsComplete, FailureKeep: read.FailureKeep,
		ChangesSkipped: read.Skipped, FailedChangesSkipped: read.FailedSkipped, FailedUncounted: read.FailedUncounted,
		DeniedMinutes: read.DeniedMinutes, FailedCallersCapped: read.FailedCallersCapped, DeniedMinutesCapped: read.DeniedMinutesCapped,
	}), nil
}

// changesOf reads the account's ActivityEvents and denied attempts of the
// ChangeWindow up to asOf. Complete is false when the read was capped or
// failed, or the store reads no changes; Capped tells the first apart.
func (source *SnapshotSource) changesOf(ctx context.Context, account string, asOf time.Time) snapshot.RuleRead {
	reader, ok := source.store.(ChangesReader)
	if !ok || asOf.IsZero() {
		return snapshot.RuleRead{}
	}
	read, err := reader.RuleChangesRead(ctx, account, ActivityEvents, asOf.Add(-ChangeWindow), asOf.Add(time.Second))
	if err != nil {
		return snapshot.RuleRead{}
	}
	return read
}

// savingsOf reads the account's FinOps savings; nil when there is no
// reader or it fails, so every saving reads not known.
func (source *SnapshotSource) savingsOf(ctx context.Context, account string) map[string]int64 {
	if source.savings == nil {
		return nil
	}
	savings, err := source.savings(ctx, account)
	if err != nil {
		return nil
	}
	return savings
}

// labels labels every account the relations name; nil when there is no
// labeler or it fails, so no account reads as unknown on a failed read.
func (source *SnapshotSource) labels(ctx context.Context, resources []model.Resource) map[string]AccountLabel {
	if source.labeler == nil {
		return nil
	}
	label, err := source.labeler(ctx)
	if err != nil || label == nil {
		return nil
	}
	out := map[string]AccountLabel{}
	for _, account := range RelationAccounts(resources) {
		out[account] = label(account)
	}
	return out
}

// AsOfUnits is when the view's data was last read: the latest time a unit
// committed or confirmed its snapshot. It is zero only when no unit has.
func AsOfUnits(units []snapshot.UnitStatus) time.Time {
	var asOf time.Time
	for _, status := range units {
		for _, at := range []time.Time{status.CommittedAt, status.VerifiedAt} {
			if at.After(asOf) {
				asOf = at
			}
		}
	}
	return asOf.UTC()
}

// ReadTimesOf is when each service last committed or confirmed its data in
// each Region.
func ReadTimesOf(units []snapshot.UnitStatus) map[ReadKey]time.Time {
	out := map[ReadKey]time.Time{}
	for _, status := range units {
		key := ReadKey{Service: status.Unit.Service, Region: status.Unit.Region}
		for _, at := range []time.Time{status.CommittedAt, status.VerifiedAt} {
			if at.After(out[key]) {
				out[key] = at.UTC()
			}
		}
	}
	return out
}

// CheckedTimesOf is when each service was last tried in each Region,
// whether the read answered or was refused.
func CheckedTimesOf(units []snapshot.UnitStatus) map[ReadKey]time.Time {
	out := map[ReadKey]time.Time{}
	for _, status := range units {
		key := ReadKey{Service: status.Unit.Service, Region: status.Unit.Region}
		for _, at := range []time.Time{status.Sync.AttemptedAt, status.CommittedAt, status.VerifiedAt} {
			if at.After(out[key]) {
				out[key] = at.UTC()
			}
		}
	}
	return out
}

// ReadsOf folds unit statuses into the latest read of each service in each
// Region: a unit
// never attempted is not read, a unit with gaps (a failure, or a detail
// call inside a committed read) is read as its gaps, and any other
// committed unit is read.
func ReadsOf(units []snapshot.UnitStatus) map[ReadKey]Read {
	reads := map[ReadKey]Read{}
	for _, status := range units {
		var read Read
		switch status.Sync.State {
		case model.SyncOK, model.SyncFailed:
			read = readOfGaps(status.Sync.Gaps)
			if read == "" {
				read = ReadOK
				if status.Sync.State == model.SyncFailed {
					read = ReadFor(model.OutcomeForReason(model.GapReasonForCode(status.Sync.ErrorCode)))
				}
			}
		default:
			read = ReadNotRead
		}
		key := ReadKey{Service: status.Unit.Service, Region: status.Unit.Region}
		if kept, ok := reads[key]; ok {
			read = Combine(kept, read)
		}
		reads[key] = read
	}
	return reads
}

// readOfGaps folds one unit's gaps; a gap decides the unit's read, so a
// detector that is not enabled reads as off in AWS. No gaps is "".
func readOfGaps(gaps []model.Gap) Read {
	var read Read
	for index, gap := range gaps {
		if index == 0 {
			read = ReadFor(gap.Outcome())
			continue
		}
		read = Combine(read, ReadFor(gap.Outcome()))
	}
	return read
}
