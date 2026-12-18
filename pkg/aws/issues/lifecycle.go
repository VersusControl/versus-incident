package issues

import (
	"errors"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// EventKind is what happened to an issue.
type EventKind string

// Event kinds. An evaluator reopen of a rejected issue is a regress; a
// user's undo of a rejection is a reopen.
const (
	EventOpened       EventKind = storage.AWSIssueEventOpened
	EventAcknowledged EventKind = storage.AWSIssueEventAcknowledged
	EventRejected     EventKind = storage.AWSIssueEventRejected
	EventReopened     EventKind = storage.AWSIssueEventReopened
	EventResolved     EventKind = storage.AWSIssueEventResolved
	EventRegressed    EventKind = storage.AWSIssueEventRegressed
	EventAlerted      EventKind = storage.AWSIssueEventAlerted
	EventAlertGivenUp EventKind = storage.AWSIssueEventAlertGivenUp
	EventReread       EventKind = storage.AWSIssueEventReread
)

// EvaluatorActor is the actor of every event the evaluator writes.
const EvaluatorActor = "evaluator"

// Event is one thing that happened to an issue, and why.
type Event struct {
	IssueID string `json:"issue_id"`
	// Seq orders a stored issue's events as they were written; their times
	// come from each replica's clock and may disagree.
	Seq   int64     `json:"seq,omitempty"`
	At    time.Time `json:"at"`
	Kind  EventKind `json:"kind"`
	Actor string    `json:"actor,omitempty"`
	// Detail says why. For a rejection it is the user's reason.
	Detail string `json:"detail,omitempty"`
}

// Assessment is what one evaluation could say about one rule on one
// account.
type Assessment string

// Assessments.
const (
	// AssessComplete: every input was read, so a finding that is gone is
	// resolved.
	AssessComplete Assessment = "complete"
	// AssessPartial: an input was capped. What was found is real; what
	// was not found cannot be confirmed gone.
	AssessPartial Assessment = "partial"
	// AssessNotAssessed: an input is off in AWS or not read. The rule
	// opens nothing and resolves nothing.
	AssessNotAssessed Assessment = "not_assessed"
)

// Assess decides what one evaluation of rule can say about the whole
// account from the view's reads, for an account-wide issue, and names the
// inputs that were not read in full.
func Assess(rule Rule, view View) (Assessment, []string) {
	return AssessIn(rule, view, "")
}

// AssessIn decides what one evaluation of rule can say in one Region from
// that Region's reads (or the input's global read). A gap in another Region
// does not count. An empty region assesses the whole account.
func AssessIn(rule Rule, view View, region string) (Assessment, []string) {
	assessment, missing, _, _ := assessIn(rule, view, region)
	return assessment, missing
}

// assessIn is AssessIn with the inputs not read in full also named in
// words, as a noun phrase each ("the IAM credential report in
// eu-west-1"), for the Issues page's "needs ..." line. offOnly says every
// input that left the rule not assessed is off in AWS there: AWS answered
// that the service, or the Region itself, is not turned on, so there is
// nothing of it to read.
func assessIn(rule Rule, view View, region string) (assessment Assessment, missing, needs []string, offOnly bool) {
	assessment = AssessComplete
	unreadable := false
	where := ""
	if region != "" {
		where = " in " + region
	}
	if readsLabels(rule) && view.data.Labels == nil {
		missing = append(missing, "labels")
		needs = append(needs, InputName(labelsInput)+where)
		assessment = AssessNotAssessed
		unreadable = true
	}
	// A partial change read: what it shows is real, and what it does not
	// show cannot be confirmed gone.
	partial := func(what, need string) {
		missing = append(missing, snapshot.ChangeService+" "+what+where)
		needs = append(needs, need+where)
		if assessment == AssessComplete {
			assessment = AssessPartial
		}
	}
	if countsFailures(rule) {
		if view.data.FailedChangesCapped {
			partial("denied attempts capped", "all of the denied attempts in "+InputName(snapshot.ChangeService))
		}
		if view.data.FailedChangesSkipped {
			partial("denied attempts skipped", "the stretches of "+InputName(snapshot.ChangeService)+" the change feed skipped")
		}
		if view.data.FailedCallersCapped {
			partial("denied callers capped", "every caller's denied attempts in "+InputName(snapshot.ChangeService))
		}
		if len(view.data.DeniedMinutesCapped) > 0 {
			partial("denied minutes capped", "every minute of some callers' denied attempts in "+InputName(snapshot.ChangeService))
		}
		if view.data.FailedUncounted {
			partial("denied attempts uncounted", "counts of the denied attempts in "+InputName(snapshot.ChangeService)+" the change feed thinned")
		}
	} else if readsChanges(rule) && view.data.ChangesSkipped {
		partial("stretches skipped", "the stretches of "+InputName(snapshot.ChangeService)+" the change feed skipped")
	}
	for _, input := range rule.Inputs() {
		switch read := view.ReadIn(input.Service, region); read {
		case ReadOK, ReadNotOffered:
		case ReadCapped:
			missing = append(missing, input.Service+" capped"+where)
			needs = append(needs, "all of "+InputName(input.Service)+where)
			if assessment == AssessComplete {
				assessment = AssessPartial
			}
		case ReadOffInAWS:
			if judgesOff(rule) {
				continue
			}
			missing = append(missing, input.Service+" off in AWS"+where)
			needs = append(needs, InputName(input.Service)+" (off in AWS)"+where)
			assessment = AssessNotAssessed
		default:
			missing = append(missing, input.Service+" not read"+where)
			needs = append(needs, InputName(input.Service)+where)
			assessment = AssessNotAssessed
			unreadable = true
		}
	}
	return assessment, missing, needs, assessment == AssessNotAssessed && !unreadable
}

// Assessed is what one evaluation could say about a rule in one place.
type Assessed struct {
	Assessment Assessment
	// Missing names the inputs that were not read in full.
	Missing []string
	// Needs names the same inputs in words, a noun phrase each.
	Needs []string
	// Add lists the IAM actions whose denial left an input unread: the
	// rule is not assessed there until the read role allows them.
	Add []string
	// Fix says what to do when adding a permission is not enough: an
	// optional read needs its setting on as well, or the user to act.
	Fix string
	// Baseline marks the rule's first assessment there: what it finds
	// existed when first read.
	Baseline bool
	// AccountWide marks a Region assessed only through account-wide reads
	// (the bucket list): it takes the account's baseline, and the
	// configuration no longer reading the Region does not remove it.
	AccountWide bool
	// ObservedAt is when a transient rule's confirming inputs were last
	// read there; zero when none has a read time.
	ObservedAt time.Time
	// WaitsOnUser marks a place not assessed for a reason no later read
	// changes on its own: a denied read (which includes an optional read
	// whose setting is off), a service not on the support plan, or an
	// input off in AWS. A read not done yet or throttled leaves it unset.
	WaitsOnUser bool
	// WaitsSeenAt is when the read that waits on the user was last tried:
	// a later try may since have been allowed. Zero when it does not wait.
	WaitsSeenAt time.Time
	// nothingThere marks a place not assessed only because every input it
	// misses is off in AWS there (the service, or the Region, not turned
	// on): there is nothing of it to read, so the place is not listed as
	// not assessed. The account-wide answer still says so when an input
	// is off in every Region.
	nothingThere bool
}

// AssessWhere is AssessIn with the permissions to add: for each input not
// read because AWS denied the read, the IAM actions that allow it.
func AssessWhere(rule Rule, view View, region string) Assessed {
	assessment, missing, needs, offOnly := assessIn(rule, view, region)
	assessed := Assessed{Assessment: assessment, Missing: missing, Needs: needs, ObservedAt: view.ObservedAt(rule, region), nothingThere: offOnly}
	if assessment != AssessNotAssessed {
		return assessed
	}
	for _, unread := range UnreadOf(view, rule, region) {
		if optional, ok := catalog.OptionalReadFor(unread.Source, unread.Operation); ok && (unread.Reason == model.GapDenied || unread.Reason == model.GapOptionalOff) && assessed.Fix == "" {
			assessed.Fix = optional.Fix
		}
		for _, action := range unread.Fix {
			if !slices.Contains(assessed.Add, action) {
				assessed.Add = append(assessed.Add, action)
			}
		}
	}
	sort.Strings(assessed.Add)
	assessed.WaitsOnUser, assessed.WaitsSeenAt = waitsOnUser(rule, view, region)
	return assessed
}

// waitsOnUser reports whether an input of rule is not read in region for
// a reason only the user can change, and when that read was last tried.
func waitsOnUser(rule Rule, view View, region string) (bool, time.Time) {
	gaps := view.Gaps()
	for _, input := range rule.Inputs() {
		switch view.ReadIn(input.Service, region) {
		case ReadOffInAWS:
			if judgesOff(rule) {
				continue
			}
			return true, view.checkedAt(input.Service, region)
		case ReadNotRead:
		default:
			continue
		}
		for _, gap := range gaps {
			if gap.Service != input.Service || region != "" && gap.Region != region && gap.Region != model.GlobalRegion {
				continue
			}
			if gap.Reason == model.GapDenied || gap.Reason == model.GapNotOnPlan || gap.Reason == model.GapOptionalOff {
				return true, view.checkedAt(gap.Service, gap.Region)
			}
		}
	}
	return false, time.Time{}
}

// RuleOutcome is one rule's evaluation on one account.
type RuleOutcome struct {
	// Rule is the rule's current ID.
	Rule string
	// StableID is the ID its issues are keyed on; empty is Rule.
	StableID string
	// Names are every ID the rule's issues may carry (Rule and its old
	// IDs); empty is Rule.
	Names []string
	Kind  Kind
	// Assessment, Missing and Baseline are for the whole account: they
	// decide issues with no Region.
	Assessment Assessment
	Missing    []string
	Needs      []string
	Add        []string
	Fix        string
	Baseline   bool
	// WaitsOnUser and WaitsSeenAt are Assessed's for the whole account.
	WaitsOnUser bool
	WaitsSeenAt time.Time
	// ObservedAt is when the confirming inputs were last read anywhere;
	// zero when none has a read time.
	ObservedAt time.Time
	// ConfirmWindow is how long a pending mark waits for its confirming
	// read; below MinConfirmWindow it is MinConfirmWindow.
	ConfirmWindow time.Duration
	// Transient marks a rule whose findings open an issue only once a
	// second evaluation, ConfirmAfter or more later, finds them again.
	Transient bool
	// Regions decide issues in each Region. A Region missing from a
	// non-nil map was not read. A nil map applies the account's
	// assessment everywhere.
	Regions  map[string]Assessed
	Findings []Finding
}

// at is what the outcome says about an issue in region.
func (outcome RuleOutcome) at(region string) Assessed {
	if region == "" || outcome.Regions == nil {
		return Assessed{Assessment: outcome.Assessment, Missing: outcome.Missing, Needs: outcome.Needs, Add: outcome.Add, Fix: outcome.Fix, Baseline: outcome.Baseline,
			ObservedAt: outcome.ObservedAt, WaitsOnUser: outcome.WaitsOnUser, WaitsSeenAt: outcome.WaitsSeenAt}
	}
	if assessed, ok := outcome.Regions[region]; ok {
		return assessed
	}
	return Assessed{Assessment: AssessNotAssessed, Missing: []string{region + " not read"}}
}

// waitsOnUser reports whether the rule is not assessed anywhere on the
// account, and every place it is not assessed waits on the user: no later
// read assesses it until the user grants a permission or turns a setting
// or feature on. seen is the oldest last try among those reads: the
// account has shown it still waits only for reads tried since then.
func (outcome RuleOutcome) waitsOnUser() (waits bool, seen time.Time) {
	if outcome.Assessment != AssessNotAssessed || !outcome.WaitsOnUser {
		return false, time.Time{}
	}
	seen = outcome.WaitsSeenAt
	for _, assessed := range outcome.Regions {
		if assessed.Assessment != AssessNotAssessed || !assessed.WaitsOnUser {
			return false, time.Time{}
		}
		if assessed.WaitsSeenAt.Before(seen) {
			seen = assessed.WaitsSeenAt
		}
	}
	return true, seen
}

func (outcome RuleOutcome) stableID() string {
	if outcome.StableID != "" {
		return outcome.StableID
	}
	return outcome.Rule
}

func (outcome RuleOutcome) owns(issue Issue) bool {
	if issue.Rule == outcome.Rule {
		return true
	}
	return slices.Contains(outcome.Names, issue.Rule)
}

// OwnerKey is what an issue ID hashes for an owner on an account: an ARN
// as it is, since it names its account, and any other key scoped to the
// account, so "root" on two accounts is two issues.
func OwnerKey(account, owner string) string {
	if strings.HasPrefix(owner, "arn:") {
		return owner
	}
	return account + "/" + owner
}

// Cycle is the input of one evaluation of one account.
type Cycle struct {
	Account string
	Now     time.Time
	// Removed are Regions the configuration no longer reads. For a rule
	// that reads them on their own, their open issues resolve as no longer
	// read, their rejections are kept, and nothing opens there. A rule that
	// assesses a Region only through account-wide reads is not affected
	// (removedFor).
	Removed map[string]bool
	// Issues are the account's stored issues.
	Issues   []Issue
	Outcomes []RuleOutcome
	// Pending are the account's confirmation marks by issue ID.
	Pending map[string]PendingMark
}

// Change is one issue an evaluation writes, with the events that say why.
// Before is the issue as read, or nil for a new one.
type Change struct {
	Issue  Issue
	Before *Issue
	Events []Event
}

// NotAssessed is a rule that could not be assessed on an account, in one
// Region or (Region empty) account-wide. Missing names each input not read
// in full as a noun phrase ("the IAM credential report in eu-west-1"), so
// the page reads "needs" before it. Add, when set, says "not assessed, add
// this permission": the IAM actions whose denial left an input unread.
// Fix, when set, is what to do when a permission is not enough, such as
// turning an optional read on. Not assessed is never an issue and never
// clear.
type NotAssessed struct {
	Rule    string   `json:"rule"`
	Region  string   `json:"region,omitempty"`
	Missing []string `json:"missing"`
	Add     []string `json:"add,omitempty"`
	Fix     string   `json:"fix,omitempty"`
}

// PendingMark is the first sighting of a transient rule's finding, kept
// until a second evaluation confirms it.
type PendingMark struct {
	IssueID string
	// Rule is the stable ID of the rule that found it.
	Rule      string
	Region    string
	FirstAt   time.Time
	FirstRead bool
}

// Result is what one evaluation changes.
type Result struct {
	Changes     []Change
	NotAssessed []NotAssessed
	// Pend are new confirmation marks; Unpend the issue IDs whose mark is
	// dropped (confirmed, or no longer found in a complete read).
	Pend   []PendingMark
	Unpend []string
	// LateFirstRead is set when an issue opened as existed when first read
	// after the read that took its baseline: a capped read's first pass
	// found its item, or a later read confirmed what the first read saw.
	// Its summary goes out with the account's open episode, or a follow-up
	// one.
	LateFirstRead bool
}

// Advance applies one evaluation to an account's issues. It is a pure
// function of its input: the same cycle always gives the same result, and
// an issue that does not change is not in it.
//
// A finding with no issue opens one, unless its rule was not assessed
// where it is. An issue whose finding is gone resolves only when the rule
// was assessed in full where the issue is (its Region, or the account for
// an account-wide issue); otherwise it stays and cannot be confirmed. A
// resolved issue found again regresses. A rejected issue stays rejected
// through volatile changes and through a resolve; it regresses when its
// material digest changes, its severity rises above the severity it was
// rejected at, or its review date comes.
func Advance(cycle Cycle) Result {
	now := cycle.Now.UTC()
	byID := make(map[string]Issue, len(cycle.Issues))
	for _, issue := range cycle.Issues {
		byID[issue.ID] = issue
	}
	work := &advance{now: now, before: byID, after: map[string]Issue{}, events: map[string][]Event{}}
	for _, issue := range cycle.Issues {
		if cycle.removedFor(cycle.ownerOf(issue), issue.Region) && issue.State.Active() {
			issue.State, issue.Confirm, issue.ResolvedAt = StateResolved, Confirmed, now
			work.put(issue, EventResolved, "Region no longer read")
		}
	}
	var result Result
	for _, outcome := range cycle.Outcomes {
		result.NotAssessed = append(result.NotAssessed, notAssessed(outcome)...)
		found := map[string]bool{}
		findings := strongest(outcome.Findings)
		owners := make(map[string]bool, len(findings))
		for _, finding := range findings {
			owners[finding.Owner] = true
		}
		// A former owner's issue is kept by at most one finding: the one
		// that began earliest, and not after that issue was first seen.
		claimed := work.formerClaims(cycle.Account, outcome.stableID(), findings, owners)
		for _, finding := range findings {
			where := outcome.at(finding.Region)
			if where.Assessment == AssessNotAssessed || cycle.removedFor(&outcome, finding.Region) {
				continue
			}
			id := work.idOf(cycle.Account, outcome.stableID(), finding, claimed)
			found[id] = true
			issue, ok := work.current(id)
			confirmedLater := false
			if outcome.Transient && (!ok || issue.State == StateResolved) {
				// A transient finding with nothing open opens only once
				// confirmed: its confirming inputs read again ConfirmAfter
				// or more after the first sighting, within the confirm
				// window, with no complete read in between that missed
				// it. Times are the reads', not the evaluations', so one
				// read evaluated twice never confirms itself; with no read
				// time nothing is marked or confirmed.
				if where.ObservedAt.IsZero() {
					continue
				}
				observed := where.ObservedAt.UTC()
				window := max(outcome.ConfirmWindow, MinConfirmWindow)
				mark, held := cycle.Pending[id]
				if held && observed.Sub(mark.FirstAt) > window {
					// Stale: this sighting starts over.
					result.Unpend = append(result.Unpend, id)
					held = false
				}
				if !held {
					result.Pend = append(result.Pend, PendingMark{IssueID: id, Rule: outcome.stableID(), Region: finding.Region,
						FirstAt: observed, FirstRead: where.Baseline})
					continue
				}
				if observed.Sub(mark.FirstAt) < ConfirmAfter {
					continue
				}
				result.Unpend = append(result.Unpend, id)
				if mark.FirstRead && !where.Baseline {
					// First seen by the first read and confirmed now: it
					// existed when first read. It goes in that read's
					// summary while it is held, or in a follow-up one, and
					// pages nobody.
					where.Baseline, confirmedLater, result.LateFirstRead = true, true, true
				}
			}
			if !ok {
				baseline := where.Baseline
				if !baseline && finding.FirstPass && !newSince(finding, finding.PassStartedAt) {
					// Found by a capped read's first pass, and nothing says
					// it began after the account was connected: it existed
					// when first read, and pages nobody.
					baseline, result.LateFirstRead = true, true
				}
				work.open(cycle, outcome, baseline, id, finding)
			} else {
				work.match(outcome, where.Baseline, issue, finding)
			}
			if confirmedLater {
				work.confirmedLater(id)
			}
		}
		for _, existing := range cycle.Issues {
			if !outcome.owns(existing) || found[existing.ID] || cycle.removedFor(&outcome, existing.Region) {
				continue
			}
			issue, _ := work.current(existing.ID)
			work.unmatched(outcome.Rule, outcome.at(issue.Region), issue)
		}
		result.Unpend = append(result.Unpend, missedMarks(cycle, outcome, found)...)
	}
	for _, existing := range cycle.Issues {
		issue, _ := work.current(existing.ID)
		if issue.State == StateRejected && !cycle.removedFor(cycle.ownerOf(issue), issue.Region) && reviewDue(issue.Rejection, now) {
			work.regress(issue, "rejected issue reopened: its review date "+issue.Rejection.ReviewOn+" came")
		}
	}
	result.Changes = work.changes()
	return result
}

// newSince reports whether a finding's own time says it began after its
// read's first pass began: the item's creation time, or a raise from a
// change event (who opened it). With no pass start it is not first-pass
// at all, so it is judged as new.
func newSince(finding Finding, firstReadAt time.Time) bool {
	if firstReadAt.IsZero() {
		return true
	}
	if finding.SubjectAt.After(firstReadAt) {
		return true
	}
	for _, evidence := range finding.Evidence {
		if evidence.Raise && evidence.AsOf.After(firstReadAt) {
			return true
		}
	}
	return false
}

// ownerOf is the outcome of the rule that owns issue; nil when no rule
// this cycle evaluates owns it.
func (cycle Cycle) ownerOf(issue Issue) *RuleOutcome {
	for index := range cycle.Outcomes {
		if cycle.Outcomes[index].owns(issue) {
			return &cycle.Outcomes[index]
		}
	}
	return nil
}

// removedFor reports whether region no longer counts for outcome: the
// configuration stopped reading it, and outcome does not assess it only
// through account-wide reads. With no outcome, a removed Region is removed.
func (cycle Cycle) removedFor(outcome *RuleOutcome, region string) bool {
	if !cycle.Removed[region] {
		return false
	}
	if outcome == nil {
		return true
	}
	assessed, ok := outcome.Regions[region]
	return !ok || !assessed.AccountWide
}

// missedMarks lists the outcome's confirmation marks that a complete read
// no longer finds, or whose Region is no longer read, in ID order.
func missedMarks(cycle Cycle, outcome RuleOutcome, found map[string]bool) []string {
	var out []string
	for id, mark := range cycle.Pending {
		if mark.Rule != outcome.stableID() || found[id] {
			continue
		}
		if cycle.removedFor(&outcome, mark.Region) || outcome.at(mark.Region).Assessment == AssessComplete {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// notAssessed lists where an outcome could not be assessed, in Region
// order. A Region with nothing of the inputs to read (each one off in AWS
// there, or the Region not enabled) is not listed.
func notAssessed(outcome RuleOutcome) []NotAssessed {
	var out []NotAssessed
	if outcome.Assessment == AssessNotAssessed {
		out = append(out, NotAssessed{Rule: outcome.Rule, Missing: slices.Clone(outcome.Needs), Add: slices.Clone(outcome.Add), Fix: outcome.Fix})
	}
	regions := make([]string, 0, len(outcome.Regions))
	for region := range outcome.Regions {
		regions = append(regions, region)
	}
	sort.Strings(regions)
	for _, region := range regions {
		if assessed := outcome.Regions[region]; assessed.Assessment == AssessNotAssessed && !assessed.nothingThere {
			out = append(out, NotAssessed{Rule: outcome.Rule, Region: region, Missing: slices.Clone(assessed.Needs), Add: slices.Clone(assessed.Add), Fix: assessed.Fix})
		}
	}
	return out
}

// Disconnect resolves the issues of an account that is no longer
// connected: open, acknowledged and regressed issues resolve, whether or
// not they could be confirmed. Rejected issues, and resolved ones that keep
// a rejection, stay as they are, so reconnecting the account does not
// raise them again.
func Disconnect(account string, list []Issue, now time.Time) []Change {
	work := &advance{now: now.UTC(), before: map[string]Issue{}, after: map[string]Issue{}, events: map[string][]Event{}}
	for _, issue := range list {
		if issue.Account != account {
			continue
		}
		work.before[issue.ID] = issue
		if !issue.State.Active() {
			continue
		}
		issue.State, issue.Confirm, issue.ResolvedAt = StateResolved, Confirmed, work.now
		work.put(issue, EventResolved, "account no longer connected")
	}
	return work.changes()
}

// strongest keeps one finding per owner, the most severe, so a rule that
// reports an owner twice still raises one issue. The order is stable.
func strongest(findings []Finding) []Finding {
	index := map[string]int{}
	out := make([]Finding, 0, len(findings))
	for _, finding := range findings {
		if finding.Owner == "" || !finding.Severity.Valid() {
			continue
		}
		if at, ok := index[finding.Owner]; ok {
			if finding.Severity.Rank() > out[at].Severity.Rank() {
				out[at] = finding
			}
			continue
		}
		index[finding.Owner] = len(out)
		out = append(out, finding)
	}
	return out
}

// KeepChangeRaises keeps, on a cycle whose change read was partial, what
// the stored issues hold from change-feed events: each finding whose open
// issue carries raise evidence from an event still inside the
// ChangeWindow before asOf gets those links back, and its severity one
// step up, never above the issue's. The rules cannot see the event this
// cycle, and every replica reads the same stored issue, so all of them
// give the same severity, a fresh one included, and a rejected issue never
// reopens on a raise that only returned.
func KeepChangeRaises(account string, asOf time.Time, stored []Issue, outcomes []RuleOutcome) {
	held := map[string]Issue{}
	for _, issue := range stored {
		if issue.State != StateResolved && slices.ContainsFunc(issue.Evidence, func(evidence Evidence) bool { return evidence.Raise }) {
			held[issue.ID] = issue
		}
	}
	if len(held) == 0 {
		return
	}
	for index := range outcomes {
		outcome := &outcomes[index]
		for at := range outcome.Findings {
			finding := &outcome.Findings[at]
			issue, ok := held[IssueID(outcome.stableID(), OwnerKey(account, finding.Owner))]
			if !ok || slices.ContainsFunc(finding.Evidence, func(evidence Evidence) bool { return evidence.Raise }) {
				continue
			}
			// Only a raise whose event is still in the change window
			// counts, as it would on a complete read.
			var kept []Evidence
			for _, evidence := range issue.Evidence {
				if evidence.Raise && !evidence.AsOf.IsZero() && !evidence.AsOf.Before(asOf.Add(-ChangeWindow)) {
					kept = append(kept, evidence)
				}
			}
			if len(kept) == 0 {
				continue
			}
			finding.Evidence = append(slices.Clone(finding.Evidence), kept...)
			// The raise is one step over what the rule finds now, never
			// above the stored severity: a drop from anything else (a
			// patched host) still lowers the issue.
			floor := finding.Severity.OneStepUp()
			if floor.Rank() > issue.Severity.Rank() {
				floor = issue.Severity
			}
			if floor.Rank() > finding.Severity.Rank() {
				finding.Severity = floor
			}
		}
	}
}

// KeepOnPartialChanges keeps, for each rule whose part of the change
// read was read in part (changesPartialFor), what that read may show only
// as a lower bound, and only against a drop: the stored severity when the
// finding's is lower, and a BoundHolder's stored bound when the finding's
// is lower. Nothing else is held: new material on a partial read changes
// the digest and reopens a rejected issue as on any read. Issues it does
// not find again are kept by the partial assessment.
func KeepOnPartialChanges(account string, stored []Issue, outcomes []RuleOutcome, lookup func(id string) (Rule, bool), view View) {
	held := map[string]Issue{}
	for _, issue := range stored {
		if issue.State != StateResolved {
			held[issue.ID] = issue
		}
	}
	for index := range outcomes {
		outcome := &outcomes[index]
		rule, ok := lookup(outcome.Rule)
		if !ok || !changesPartialFor(rule, view) {
			continue
		}
		holder, _ := rule.(BoundHolder)
		for at := range outcome.Findings {
			finding := &outcome.Findings[at]
			issue, ok := held[IssueID(outcome.stableID(), OwnerKey(account, finding.Owner))]
			if !ok {
				continue
			}
			if issue.Severity.Rank() > finding.Severity.Rank() {
				finding.Severity = issue.Severity
			}
			if holder != nil {
				if kept, ok := holder.HoldBound(*finding, issue.Digest); ok {
					*finding = kept
				}
			}
		}
	}
}

// advance is the working set of one Advance call.
type advance struct {
	now    time.Time
	before map[string]Issue
	after  map[string]Issue
	events map[string][]Event
	order  []string
}

// idOf is the ID a finding's issue is kept under: its owner's, or its
// former owner's when formerClaims gave it that issue (it is this very
// finding, filed before under the account) and no issue is kept under its
// owner. The kept issue stays under its former ID until it resolves; it
// opens under the owner the next time.
func (work *advance) idOf(account, rule string, finding Finding, claimed map[string]string) string {
	id := IssueID(rule, OwnerKey(account, finding.Owner))
	if finding.FormerOwner == "" {
		return id
	}
	if _, ok := work.current(id); ok {
		return id
	}
	former := IssueID(rule, OwnerKey(account, finding.FormerOwner))
	if claimed[former] == finding.Owner {
		return former
	}
	return id
}

// formerClaims picks, for each former owner's issue, the one finding that
// keeps it: an issue open or rejected under the former owner, which no
// finding still holds, with the finding's material, that the finding had
// begun by when the issue was first seen; of those, the finding that began
// earliest. A finding that does not say when it began keeps none, and a
// sequence that began after the issue was first seen is a new one. It
// returns the owner each former issue goes to, by the issue's ID.
func (work *advance) formerClaims(account, rule string, findings []Finding, owners map[string]bool) map[string]string {
	claims := map[string]string{}
	since := map[string]time.Time{}
	for _, finding := range findings {
		if finding.FormerOwner == "" || owners[finding.FormerOwner] || finding.Since.IsZero() {
			continue
		}
		if _, ok := work.current(IssueID(rule, OwnerKey(account, finding.Owner))); ok {
			continue
		}
		former := IssueID(rule, OwnerKey(account, finding.FormerOwner))
		issue, ok := work.current(former)
		if !ok || !(issue.State.Active() || issue.State == StateRejected) || issue.Digest != finding.Material.Digest() ||
			finding.Since.After(issue.FirstSeen) {
			continue
		}
		if at, taken := since[former]; taken && !finding.Since.Before(at) {
			continue
		}
		claims[former], since[former] = finding.Owner, finding.Since
	}
	return claims
}

func (work *advance) current(id string) (Issue, bool) {
	if issue, ok := work.after[id]; ok {
		return issue, true
	}
	issue, ok := work.before[id]
	return issue, ok
}

func (work *advance) put(issue Issue, kind EventKind, detail string) {
	if _, ok := work.after[issue.ID]; !ok {
		work.order = append(work.order, issue.ID)
	}
	work.after[issue.ID] = issue
	if kind != "" {
		work.events[issue.ID] = append(work.events[issue.ID], Event{IssueID: issue.ID, At: work.now, Kind: kind, Actor: EvaluatorActor, Detail: detail})
	}
}

// apply copies a finding's current facts onto an issue.
func apply(issue *Issue, finding Finding) {
	issue.Severity = finding.Severity
	issue.Tier = finding.Tier
	if issue.Tier == "" {
		issue.Tier = TierFor(finding.Severity)
	}
	issue.Region = finding.Region
	issue.GroupID = finding.GroupID
	issue.Title = finding.Title
	issue.Evidence = slices.Clone(finding.Evidence)
	issue.Steps = slices.Clone(finding.Steps)
	issue.HygieneCount = finding.HygieneCount
	issue.Digest = finding.Material.Digest()
	redactIssueText(issue)
}

func (work *advance) open(cycle Cycle, outcome RuleOutcome, baseline bool, id string, finding Finding) {
	issue := Issue{
		ID: id, Rule: outcome.Rule, Kind: outcome.Kind, Account: cycle.Account, Owner: finding.Owner,
		State: StateOpen, Confirm: Confirmed, FirstSeen: work.now, OpenedAt: work.now,
	}
	apply(&issue, finding)
	detail := "found by rule " + outcome.Rule
	switch {
	case baseline:
		// The rule's first assessment here cannot tell when a problem
		// started.
		detail = "existed when first read"
	case !finding.Since.IsZero():
		issue.Since, issue.SinceKnown = finding.Since.UTC(), true
	default:
		issue.Since, issue.SinceKnown = work.now, true
	}
	work.put(issue, EventOpened, detail)
}

func (work *advance) match(outcome RuleOutcome, baseline bool, issue Issue, finding Finding) {
	issue.Rule = outcome.Rule
	wasCant := issue.Confirm == CantConfirm
	switch {
	case issue.State.Active():
		apply(&issue, finding)
		issue.Confirm = Confirmed
		if wasCant {
			work.put(issue, EventReread, "read again: still found")
			return
		}
		work.put(issue, "", "")
	case issue.State == StateRejected || issue.State == StateResolved && issue.Rejection != nil:
		reasons := reopenReasons(issue.Rejection, finding, work.now)
		wasResolved := issue.State == StateResolved
		apply(&issue, finding)
		issue.Confirm = Confirmed
		issue.ResolvedAt = time.Time{}
		if len(reasons) > 0 {
			issue.State, issue.Rejection = StateRegressed, nil
			issue.Since, issue.SinceKnown = work.now, true
			work.put(issue, EventRegressed, "rejected issue reopened: "+strings.Join(reasons, "; "))
			return
		}
		issue.State = StateRejected
		switch {
		case wasResolved:
			work.put(issue, EventReread, "found again with the same evidence: still rejected")
		case wasCant:
			work.put(issue, EventReread, "read again: still found, still rejected")
		default:
			work.put(issue, "", "")
		}
	case issue.State == StateResolved && baseline:
		// The first assessment after a reconnect, or after a Region is
		// read again, cannot tell a return from a problem that was there
		// all along: it opens again as first read, never as a regress.
		apply(&issue, finding)
		issue.State, issue.Confirm, issue.ResolvedAt = StateOpen, Confirmed, time.Time{}
		issue.OpenedAt, issue.Since, issue.SinceKnown = work.now, time.Time{}, false
		work.put(issue, EventOpened, "existed when first read")
	case issue.State == StateResolved:
		apply(&issue, finding)
		issue.State, issue.Confirm, issue.ResolvedAt = StateRegressed, Confirmed, time.Time{}
		// The problem started again now; FirstSeen keeps its first
		// occurrence.
		issue.Since, issue.SinceKnown = work.now, true
		work.put(issue, EventRegressed, "found again after it resolved")
	}
}

func (work *advance) unmatched(rule string, where Assessed, issue Issue) {
	if !issue.State.Active() && issue.State != StateRejected {
		return
	}
	issue.Rule = rule
	if where.Assessment == AssessComplete {
		issue.State, issue.Confirm, issue.ResolvedAt = StateResolved, Confirmed, work.now
		detail := "not found in a complete read"
		if issue.Rejection != nil {
			detail += "; the rejection is kept"
		}
		work.put(issue, EventResolved, detail)
		return
	}
	if issue.Confirm == CantConfirm {
		return
	}
	issue.Confirm = CantConfirm
	detail := "can't confirm"
	if len(where.Missing) > 0 {
		detail += ": " + strings.Join(where.Missing, ", ")
	}
	work.put(issue, EventReread, detail)
}

func (work *advance) regress(issue Issue, detail string) {
	issue.State, issue.Rejection = StateRegressed, nil
	issue.Since, issue.SinceKnown = work.now, true
	work.put(issue, EventRegressed, detail)
}

// confirmedLater words the opening of an issue a first read found and a
// later read confirmed. It is a first-read opening all the same: the alert
// path puts it in a first-read summary and pages nobody.
func (work *advance) confirmedLater(id string) {
	events := work.events[id]
	for index := range events {
		if events[index].Kind == EventOpened && events[index].Detail == firstReadDetail {
			events[index].Detail = confirmedLaterDetail
		}
	}
}

// changes returns every issue that changed, in the order first touched.
func (work *advance) changes() []Change {
	out := make([]Change, 0, len(work.order))
	for _, id := range work.order {
		issue := work.after[id]
		var before *Issue
		if previous, ok := work.before[id]; ok {
			copied := previous
			before = &copied
			if len(work.events[id]) == 0 && sameIssue(previous, issue) {
				continue
			}
			issue.Version = previous.Version + 1
		} else {
			issue.Version = 1
		}
		issue.UpdatedAt = work.now
		out = append(out, Change{Issue: issue, Before: before, Events: work.events[id]})
	}
	return out
}

// sameIssue compares two issues apart from their write bookkeeping.
func sameIssue(a, b Issue) bool {
	a.Version, b.Version = 0, 0
	a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	a.Org, b.Org = "", ""
	return reflect.DeepEqual(normalized(a), normalized(b))
}

// normalized treats an empty slice and a nil one alike.
func normalized(issue Issue) Issue {
	if len(issue.Evidence) == 0 {
		issue.Evidence = nil
	}
	if len(issue.Steps) == 0 {
		issue.Steps = nil
	}
	return issue
}

// reopenReasons lists why a rejection no longer holds for a finding.
func reopenReasons(rejection *Rejection, finding Finding, now time.Time) []string {
	if rejection == nil {
		return nil
	}
	var reasons []string
	if finding.Material.Digest() != rejection.Digest {
		reasons = append(reasons, "its material evidence changed")
	}
	if finding.Severity.Rank() > rejection.SeverityAtReject.Rank() {
		reasons = append(reasons, "its severity rose from "+string(rejection.SeverityAtReject)+" to "+string(finding.Severity))
	}
	if reviewDue(rejection, now) {
		reasons = append(reasons, "its review date "+rejection.ReviewOn+" came")
	}
	return reasons
}

// reviewDue reports whether a rejection's review date has come: from the
// start of that day in UTC.
func reviewDue(rejection *Rejection, now time.Time) bool {
	if rejection == nil || rejection.ReviewOn == "" {
		return false
	}
	day, err := time.Parse(time.DateOnly, rejection.ReviewOn)
	return err == nil && !now.Before(day)
}

// User action errors.
var (
	// ErrNotFound is an issue ID that is not stored.
	ErrNotFound = errors.New("issues: issue not found")
	// ErrAlreadyRejected is a reject of a rejected issue.
	ErrAlreadyRejected = errors.New("issues: issue is already rejected")
	// ErrNotRejected is a reopen of an issue that is not rejected.
	ErrNotRejected = errors.New("issues: issue is not rejected")
	// ErrNotActive is an acknowledge or reject of an issue that is not
	// open: resolved issues have nothing to act on.
	ErrNotActive = errors.New("issues: issue is not open")
	// ErrInvalidReviewDate is a review date that is not a day after today.
	ErrInvalidReviewDate = errors.New("issues: the review date must be a day after today, YYYY-MM-DD")
	// ErrInvalidReason is a reason that is not plain text of 3 to 500
	// characters.
	ErrInvalidReason = storage.ErrInvalidAWSIssueReason
	// ErrInvalidActor is an action with no actor.
	ErrInvalidActor = errors.New("issues: an action needs the user who made it")
)

// Acknowledge marks an open or regressed issue as seen. Acknowledging an
// acknowledged issue changes nothing.
func Acknowledge(issue Issue, actor string, now time.Time) (Issue, []Event, error) {
	if strings.TrimSpace(actor) == "" {
		return Issue{}, nil, ErrInvalidActor
	}
	switch issue.State {
	case StateAcknowledged:
		return issue, nil, nil
	case StateOpen, StateRegressed:
	default:
		return Issue{}, nil, ErrNotActive
	}
	issue.State = StateAcknowledged
	return issue, []Event{{IssueID: issue.ID, At: now.UTC(), Kind: EventAcknowledged, Actor: actor, Detail: "acknowledged"}}, nil
}

// Reject records a user's decision that an issue does not fit how the
// company works. The reason is required; reviewOn is an optional day after
// today, YYYY-MM-DD. The rejection holds the issue's current material
// digest and severity.
func Reject(issue Issue, actor, reason, reviewOn string, now time.Time) (Issue, []Event, error) {
	if strings.TrimSpace(actor) == "" {
		return Issue{}, nil, ErrInvalidActor
	}
	clean, err := storage.CleanAWSIssueReason(reason)
	if err != nil {
		return Issue{}, nil, err
	}
	if reviewOn != "" {
		day, err := time.Parse(time.DateOnly, reviewOn)
		if err != nil || day.Format(time.DateOnly) != reviewOn || !day.After(now.UTC()) {
			return Issue{}, nil, ErrInvalidReviewDate
		}
	}
	switch {
	case issue.State == StateRejected:
		return Issue{}, nil, ErrAlreadyRejected
	case !issue.State.Active():
		return Issue{}, nil, ErrNotActive
	}
	now = now.UTC()
	issue.State = StateRejected
	issue.Rejection = &Rejection{Reason: clean, By: actor, At: now, ReviewOn: reviewOn, Digest: issue.Digest, SeverityAtReject: issue.Severity}
	return issue, []Event{{IssueID: issue.ID, At: now, Kind: EventRejected, Actor: actor, Detail: clean}}, nil
}

// Reopen undoes a rejection. The reason is optional; when given it is held
// to the same rules as a rejection's.
func Reopen(issue Issue, actor, reason string, now time.Time) (Issue, []Event, error) {
	if strings.TrimSpace(actor) == "" {
		return Issue{}, nil, ErrInvalidActor
	}
	detail := "rejection undone"
	if strings.TrimSpace(reason) != "" {
		clean, err := storage.CleanAWSIssueReason(reason)
		if err != nil {
			return Issue{}, nil, err
		}
		detail = clean
	}
	if issue.State != StateRejected {
		return Issue{}, nil, ErrNotRejected
	}
	issue.State, issue.Rejection = StateOpen, nil
	return issue, []Event{{IssueID: issue.ID, At: now.UTC(), Kind: EventReopened, Actor: actor, Detail: detail}}, nil
}

// sortIssues orders issues by account, then ID.
func sortIssues(list []Issue) {
	sort.Slice(list, func(left, right int) bool {
		if list[left].Account != list[right].Account {
			return list[left].Account < list[right].Account
		}
		return list[left].ID < list[right].ID
	})
}
