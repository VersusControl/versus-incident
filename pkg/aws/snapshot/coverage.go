package snapshot

import (
	"context"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// regionDisabledCode is the unit error code for a Region the account has not
// turned on. Its unit-level gap is a Region that is off, not a service.
const regionDisabledCode = "region_disabled"

// CoverageScope narrows the coverage read. Account and Region filter the
// units; a Region filter keeps the global units, which serve every Region.
//
// Expected is the configured accounts with their Regions, from settings,
// and ExpectedKnown says it was read. When known, it is the scope: units of
// an account no longer configured, or in a Region the account no longer
// selects, are left out (global units always stay), and a configured
// account with nothing read, or failing as a whole, is a Not read row.
// Unknown reads the stored units alone.
type CoverageScope struct {
	Account       string
	Region        string
	Expected      []ScopeAccount
	ExpectedKnown bool
}

// AccountSource is the source of a row about a whole account rather than
// one service: the account is configured but nothing could be read from it.
const AccountSource = "account"

// Details of an account row: no read has finished in the account yet, or
// the account's own failure (account_disconnected, credentials_invalid,
// assume_role_failed, account_mismatch) from settings.
const AccountNotReadYet = "not_read_yet"

// AccountFirstReadInProgress is the detail of an account row while the
// account's first read runs: some units committed, others never attempted
// yet. Its counts are lower bounds until every unit has read once.
const AccountFirstReadInProgress = "first_read_in_progress"

// CoverageRow is one source and operation that did not read in full,
// across every account it affects.
type CoverageRow struct {
	// Source is the unit service, or AccountSource for a whole account;
	// Operation the detail call, empty when the whole unit did not read.
	Source    string            `json:"source"`
	Operation string            `json:"operation,omitempty"`
	Outcome   model.ReadOutcome `json:"outcome"`
	Reason    model.GapReason   `json:"reason"`
	// Detail names why an account row is not read; empty on other rows.
	Detail   string   `json:"detail,omitempty"`
	Accounts []string `json:"accounts"`
	// Seen and Total add up the per-item counts of every account: "28 of
	// 35 functions". They are set only when every gap behind the row was
	// counted. A capped row with Total zero reads "more than Seen".
	Seen  int `json:"seen,omitempty"`
	Total int `json:"total,omitempty"`
	// LastGoodAt is the oldest last good read among the affected gaps.
	// NeverRead says one of the affected units has never read at all. Both
	// empty means the last good read is not known: a detail call that
	// failed on a unit which otherwise committed, whose earlier detail
	// reads the store does not date.
	LastGoodAt time.Time `json:"last_good_at,omitzero"`
	NeverRead  bool      `json:"never_read,omitempty"`
	// Fix is the IAM actions that allow the denied read: the detail
	// call's own action, or the source's when the whole unit was denied.
	// Empty for any other reason.
	Fix     []string `json:"fix,omitempty"`
	Hides   string   `json:"hides,omitempty"`
	CantRun string   `json:"cant_run,omitempty"`
	// OffIn, on an Off in AWS row, are the Regions where the service is
	// off, and OnIn those of the same accounts where it read on; Regions
	// counts the distinct Regions of both. A service on in any Region is
	// never off for the whole account: the row reads "off in 16 of 18
	// Regions, on in 2". Across the row's accounts a Region is on when it
	// is on in any of them, and off only when it is off in every account
	// that read it.
	OffIn   []string `json:"off_in,omitempty"`
	OnIn    []string `json:"on_in,omitempty"`
	Regions int      `json:"regions,omitempty"`
	// Causes, on a capped row, say in plain words what fills the reads the
	// cap stopped, one sentence per Region where it is known.
	Causes []string `json:"causes,omitempty"`
	// Budget, on a capped row, says the deployment's daily call budget
	// limits its reads: CoverageBudgetFloors when the budget is too small
	// for the health and change-feed reads alone, else CoverageBudget.
	Budget string `json:"budget,omitempty"`
}

// Budget codes of a capped Coverage row, and the cause sentences that
// carry them: the collector writes these words, and the row's code is read
// from them, so the two never disagree.
const (
	CoverageBudget       = "daily_call_budget"
	CoverageBudgetFloors = "daily_call_budget_floors"

	// BudgetLimitsCause is what a cause adds while the daily call budget
	// limits the reads; BudgetReachedCause while the budget's backstop
	// holds them; BudgetFloorsCause when the budget is too small for the
	// reads that are never held.
	BudgetLimitsCause  = "the daily call budget limits its reads"
	BudgetReachedCause = "daily call budget reached; reads resume as older calls age out"
	BudgetFloorsCause  = "daily call budget too small for the health and change-feed reads alone"
)

// budgetOf is the budget code the causes carry, the floors' first.
func budgetOf(causes []string) string {
	code := ""
	for _, cause := range causes {
		switch {
		case strings.Contains(cause, BudgetFloorsCause):
			return CoverageBudgetFloors
		case strings.Contains(cause, BudgetLimitsCause), strings.Contains(cause, BudgetReachedCause):
			code = CoverageBudget
		}
	}
	return code
}

// CoverageSummary is the summary card of the coverage page.
type CoverageSummary struct {
	AccountsRead  int `json:"accounts_read"`
	AccountsTotal int `json:"accounts_total"`
	NotRead       int `json:"not_read"`
	Capped        int `json:"capped"`
	OffInAWS      int `json:"off_in_aws"`
	// ResourcesNotRead counts the resources whose detail a call budget
	// skipped on their last read: their flags, grants and target health
	// are not read, never clear.
	ResourcesNotRead int `json:"resources_not_read"`
}

// CoverageNotGaps counts answers that leave nothing missing: services AWS
// does not offer in a Region (each service and Region once) and Regions
// the accounts have not turned on (each Region once).
//
// NotSet counts the settings AWS answered as not set (no bucket policy, no
// public access block, no tag set) on the last read of every unit in scope
// that has read. It is null when that is not known: no unit has read yet,
// or one has not recorded its count since it last read. A known zero is 0.
type CoverageNotGaps struct {
	ServicesNotOffered int  `json:"services_not_offered"`
	RegionsNotEnabled  int  `json:"regions_not_enabled"`
	NotSet             *int `json:"not_set"`
}

// Account read states: every page that shows an account says one of
// these, from the coverage read.
const (
	// AccountRead: every source of the account read.
	AccountRead = "read"
	// AccountPartial: the account read, but some sources did not, were
	// capped, or have not had their first read yet; its counts are lower
	// bounds.
	AccountPartial = "partial"
	// AccountNotRead: nothing was read from the account.
	AccountNotRead = "not_read"
)

// CoverageAccount is one account's read state. Reason says why it is not
// read (an outage detail, not_read_yet, or the cause class of its first
// source that failed), and why a partial account is partial while its
// first read runs.
type CoverageAccount struct {
	Account string `json:"account"`
	Read    string `json:"read"`
	Reason  string `json:"reason,omitempty"`
}

// CoverageView is what the stored reads cover: the gaps grouped by outcome
// and the answers that are not gaps. Accounts are the read states of the
// accounts in scope and Regions the Regions the scope reads, so every page
// counts accounts and Regions alike. Notes are about sources that read in
// full: they are not gaps and raise no warning.
type CoverageView struct {
	Accounts []CoverageAccount `json:"accounts"`
	Regions  []string          `json:"regions"`
	Summary  CoverageSummary   `json:"summary"`
	NotRead  []CoverageRow     `json:"not_read"`
	Capped   []CoverageRow     `json:"capped"`
	OffInAWS []CoverageRow     `json:"off_in_aws"`
	Notes    []CoverageNote    `json:"notes"`
	NotGaps  CoverageNotGaps   `json:"not_gaps"`
}

// Why a source kept its last judgement instead of judging again.
const (
	// KeptInventoryNotCurrent: the inventory the judging rests on did not
	// read in full on its last run.
	KeptInventoryNotCurrent = "inventory_not_current"
	// KeptChangesNotRead: the stored CloudTrail changes could not be read.
	KeptChangesNotRead = "changes_not_read"
)

// keptReasonWords are the plain words of each reason a judgement was kept.
var keptReasonWords = map[string]string{
	KeptInventoryNotCurrent: "database inventory not current",
	KeptChangesNotRead:      "CloudTrail changes could not be read",
}

// Query keys a kept health item carries in its Ref, next to its own.
const (
	keptFromKey    = "kept_from"
	keptBecauseKey = "kept_because"
	keptSourceKey  = "kept_source"
)

// KeepJudgement marks a health item a source committed again unchanged,
// judged at from, because it could not judge again now. Readers of the
// item see it as before; the coverage read shows the source as read with
// a note saying the judgement was kept. An item already kept keeps its
// first time and reason.
func KeepJudgement(item model.Health, source string, from time.Time, because string) model.Health {
	values, err := url.ParseQuery(item.Ref)
	if err != nil {
		return item
	}
	if values.Get(keptFromKey) == "" {
		values.Set(keptFromKey, from.UTC().Format(time.RFC3339))
		values.Set(keptBecauseKey, because)
		values.Set(keptSourceKey, source)
	}
	item.Ref = values.Encode()
	return item
}

// KeptFrom reads the time a kept health item was judged; ok is false for
// an item judged on its own run.
func KeptFrom(item model.Health) (time.Time, bool) {
	from, _, _, ok := keptOf(item)
	return from, ok
}

func keptOf(item model.Health) (from time.Time, because, source string, ok bool) {
	values, err := url.ParseQuery(item.Ref)
	if err != nil || values.Get(keptFromKey) == "" {
		return time.Time{}, "", "", false
	}
	from, err = time.Parse(time.RFC3339, values.Get(keptFromKey))
	if err != nil {
		return time.Time{}, "", "", false
	}
	return from, values.Get(keptBecauseKey), values.Get(keptSourceKey), true
}

// CoverageNote is a source that read, whose last judgement was kept
// because something it rests on is not current. KeptFrom is the oldest
// judgement kept across the accounts; Note says it in plain words.
type CoverageNote struct {
	Source   string    `json:"source"`
	Accounts []string  `json:"accounts"`
	KeptFrom time.Time `json:"kept_from"`
	Because  string    `json:"because"`
	Note     string    `json:"note"`
}

// WarningLine is the one line a summary card adds when data is incomplete:
// how many sources were not read.
type WarningLine struct {
	NotRead int `json:"not_read"`
}

// Coverage reads the stored unit states, never AWS, and groups every gap
// per source, operation and reason across accounts, so one denial in four
// accounts is one row naming four accounts. A unit that has never been
// attempted is still on its first read and is not listed on its own; an
// account with nothing attempted yet is one account row.
func (store *Store) Coverage(ctx context.Context, scope CoverageScope) (CoverageView, error) {
	view := CoverageView{NotRead: []CoverageRow{}, Capped: []CoverageRow{}, OffInAWS: []CoverageRow{}, Notes: []CoverageNote{},
		Accounts: []CoverageAccount{}, Regions: []string{}}
	filter := store.inherited(ctx)
	units, err := store.units(filter, scope.Account, "", "", time.Time{})
	if err != nil {
		return view, err
	}

	type rowKey struct {
		source, operation, detail string
		reason                    model.GapReason
	}
	type group struct {
		row       CoverageRow
		accounts  map[string]bool
		causes    map[string]bool
		neverRead bool
		// undated counts gaps with no last good time on a unit that has
		// read; counted and uncounted count gaps with and without Seen or
		// Total; totalKnown is false when a counted gap had no total.
		undated, counted, uncounted int
		totalKnown                  bool
	}
	groups := make(map[rowKey]*group)
	add := func(key rowKey, outcome model.ReadOutcome) *group {
		entry := groups[key]
		if entry == nil {
			entry = &group{
				row:        CoverageRow{Source: key.source, Operation: key.operation, Detail: key.detail, Outcome: outcome, Reason: key.reason},
				accounts:   make(map[string]bool),
				totalKnown: true,
			}
			groups[key] = entry
		}
		return entry
	}
	accounts := make(map[string]bool)
	readAccounts := make(map[string]bool)
	attempted := make(map[string]bool)
	// everRead holds the accounts with a unit that read, whatever their
	// account rows say.
	everRead := make(map[string]bool)
	// pending holds the accounts with a unit never attempted yet.
	pending := make(map[string]bool)
	notOffered := make(map[string]bool)
	regionsOff := make(map[string]bool)
	expected := make(map[string]ScopeAccount)
	configuredRegions := make(map[string]map[string]bool)
	// notSet adds up the units' not-set counts; notSetUnknown is set when
	// a unit that has read has no count.
	notSet, notSetCounted, notSetUnknown := 0, 0, false
	// regional are the Regional units whose latest read succeeded, with
	// the operations each found off in AWS ("" for the whole service): an
	// Off in AWS row names where it is off and where it is on.
	type regionalUnit struct {
		account, source, region string
		off                     map[string]bool
	}
	var regional []regionalUnit

	for _, entry := range scope.Expected {
		if scope.Account != "" && entry.Account != scope.Account {
			continue
		}
		accounts[entry.Account] = true
		expected[entry.Account] = entry
		if len(entry.Regions)+len(entry.NotEnabled) > 0 {
			regions := make(map[string]bool, len(entry.Regions)+len(entry.NotEnabled))
			for _, region := range entry.Regions {
				regions[region] = true
			}
			for _, region := range entry.NotEnabled {
				regions[region] = true
			}
			configuredRegions[entry.Account] = regions
		}
		for _, region := range entry.NotEnabled {
			if scope.Region == "" || region == scope.Region {
				regionsOff[region] = true
			}
		}
	}

	for _, unit := range units {
		status, gaps := statusAt(unit, time.Time{})
		account, unitRegion := status.Unit.Account, status.Unit.Region
		if scope.Region != "" && unitRegion != scope.Region && unitRegion != model.GlobalRegion {
			continue
		}
		if scope.ExpectedKnown {
			if _, ok := expected[account]; !ok {
				continue
			}
			if regions, ok := configuredRegions[account]; ok && unitRegion != model.GlobalRegion && !regions[unitRegion] {
				continue
			}
		}
		accounts[account] = true
		unitRead := !status.Sync.LastGoodAt.IsZero() || status.HasData
		if unitRead {
			readAccounts[account] = true
			everRead[account] = true
		}
		if status.Sync.State == model.SyncPending || status.Sync.State == "" {
			pending[account] = true
			continue
		}
		attempted[account] = true
		if unitRead {
			if status.Sync.NotSet == nil {
				notSetUnknown = true
			} else {
				notSet += *status.Sync.NotSet
				notSetCounted++
			}
		}
		var off map[string]bool
		if status.Sync.State == model.SyncOK && unitRegion != model.GlobalRegion {
			off = map[string]bool{}
			regional = append(regional, regionalUnit{account: account, source: status.Unit.Service, region: unitRegion, off: off})
		}
		for _, gap := range gaps {
			if gap.Reason == model.GapNotEnabled && gap.Operation == "" && status.Sync.ErrorCode == regionDisabledCode {
				regionsOff[unitRegion] = true
				continue
			}
			outcome := gap.Outcome()
			if outcome == model.OutcomeOffInAWS && off != nil {
				off[gap.Operation] = true
			}
			if outcome == model.OutcomeNotOffered {
				notOffered[status.Unit.Service+"/"+unitRegion] = true
				continue
			}
			entry := add(rowKey{source: status.Unit.Service, operation: gap.Operation, reason: gap.Reason}, outcome)
			entry.accounts[account] = true
			if gap.Cause != "" {
				if entry.causes == nil {
					entry.causes = map[string]bool{}
				}
				entry.causes[gap.Cause] = true
			}
			if gap.Seen > 0 || gap.Total > 0 {
				entry.counted++
				entry.row.Seen += gap.Seen
				entry.row.Total += gap.Total
				if gap.Total == 0 {
					entry.totalKnown = false
				}
			} else {
				entry.uncounted++
			}
			switch last := gap.LastGoodAt; {
			case !last.IsZero():
				if entry.row.LastGoodAt.IsZero() || last.Before(entry.row.LastGoodAt) {
					entry.row.LastGoodAt = last
				}
			case unitRead:
				entry.undated++
			default:
				entry.neverRead = true
			}
		}
	}

	// A configured account that is failing as a whole, or has nothing
	// attempted yet in a Region it can read, is not read, whatever its
	// units say.
	if scope.ExpectedKnown {
		for account, entry := range expected {
			detail := ""
			switch {
			case entry.Outage != "":
				detail = string(entry.Outage)
			case entry.Disconnected:
				detail = string(GapAccountDisconnected)
			case !attempted[account] && len(entry.Regions) == 0 && len(entry.NotEnabled) > 0:
				// Every selected Region is off, so nothing is read there:
				// Regions that are off are not gaps.
				continue
			case !attempted[account]:
				detail = AccountNotReadYet
			case pending[account]:
				// The first read runs: what it committed is read, the
				// rest is not yet, so the account still counts as read
				// and the row raises the warning.
				group := add(rowKey{source: AccountSource, detail: AccountFirstReadInProgress, reason: model.GapNotChecked}, model.OutcomeNotRead)
				group.accounts[account] = true
				group.uncounted++
				group.undated++
				continue
			default:
				continue
			}
			group := add(rowKey{source: AccountSource, detail: detail, reason: model.GapNotChecked}, model.OutcomeNotRead)
			group.accounts[account] = true
			group.uncounted++
			if readAccounts[account] {
				group.undated++
			} else {
				group.neverRead = true
			}
			delete(readAccounts, account)
		}
	}

	for _, entry := range groups {
		row := entry.row
		switch {
		case entry.neverRead:
			row.LastGoodAt, row.NeverRead = time.Time{}, true
		case entry.undated > 0:
			row.LastGoodAt = time.Time{}
		}
		// A count covers the row only when every gap behind it was counted.
		if entry.uncounted > 0 {
			row.Seen, row.Total = 0, 0
		} else if !entry.totalKnown {
			row.Total = 0
		}
		row.Accounts = make([]string, 0, len(entry.accounts))
		for account := range entry.accounts {
			row.Accounts = append(row.Accounts, account)
		}
		sort.Strings(row.Accounts)
		row.Causes = sortedKeys(entry.causes)
		row.Budget = budgetOf(row.Causes)
		if len(row.Causes) == 0 {
			row.Causes = nil
		}
		impact := catalog.ImpactFor(row.Source, row.Operation)
		switch row.Outcome {
		case model.OutcomeOffInAWS:
			row.CantRun = impact.CantRun
			offIn, onIn := map[string]bool{}, map[string]bool{}
			for _, unit := range regional {
				if unit.source != row.Source || !entry.accounts[unit.account] {
					continue
				}
				if unit.off[row.Operation] {
					offIn[unit.region] = true
				} else {
					onIn[unit.region] = true
				}
			}
			// Across accounts a Region is on where it is on in any of them,
			// and off only where it is off in all that read it.
			for region := range onIn {
				delete(offIn, region)
			}
			row.OffIn, row.OnIn = sortedKeys(offIn), sortedKeys(onIn)
			row.Regions = len(row.OffIn) + len(row.OnIn)
		default:
			row.Hides = impact.Hides
		}
		if row.Reason == model.GapDenied {
			row.Fix = catalog.FixFor(row.Source, row.Operation)
		}
		switch row.Outcome {
		case model.OutcomeCapped:
			view.Capped = append(view.Capped, row)
		case model.OutcomeOffInAWS:
			view.OffInAWS = append(view.OffInAWS, row)
		default:
			view.NotRead = append(view.NotRead, row)
		}
	}
	for _, rows := range [][]CoverageRow{view.NotRead, view.Capped, view.OffInAWS} {
		sortCoverageRows(rows)
	}

	for account := range readAccounts {
		if accounts[account] {
			view.Summary.AccountsRead++
		}
	}
	view.Accounts = accountStates(accounts, everRead, view)
	view.Regions = scopeRegions(scope)
	view.Summary.AccountsTotal = len(accounts)
	view.Summary.NotRead = len(view.NotRead)
	view.Summary.Capped = len(view.Capped)
	view.Summary.OffInAWS = len(view.OffInAWS)
	resources, err := store.resources(filter, Query{Account: scope.Account, Region: scope.Region, PolicyEntries: true}, false)
	if err != nil {
		return view, err
	}
	for _, resource := range resources.Resources {
		if len(model.NotReadOperations(resource)) > 0 {
			view.Summary.ResourcesNotRead++
		}
	}
	view.NotGaps.ServicesNotOffered = len(notOffered)
	view.NotGaps.RegionsNotEnabled = len(regionsOff)
	if notSetCounted > 0 && !notSetUnknown {
		view.NotGaps.NotSet = &notSet
	}
	notes, err := store.keptNotes(filter, scope, expected, configuredRegions)
	if err != nil {
		return view, err
	}
	view.Notes = notes
	return view, nil
}

// keptNotes groups the kept judgements in scope per source and reason,
// with the oldest judgement kept, across accounts. Only a source whose
// latest read succeeded has a note.
func (store *Store) keptNotes(filter inheritedFilter, scope CoverageScope, expected map[string]ScopeAccount,
	configuredRegions map[string]map[string]bool) ([]CoverageNote, error) {
	views, err := store.accountViews(filter, Query{Account: scope.Account})
	if err != nil {
		return nil, err
	}
	type noteKey struct{ source, because string }
	groups := map[noteKey]*CoverageNote{}
	accounts := map[noteKey]map[string]bool{}
	for _, view := range views {
		// A note stands only while the source's latest read succeeded; a
		// failed read is its Not read row alone.
		current := map[string]bool{}
		for _, status := range view.units {
			if status.Sync.State == model.SyncOK {
				current[status.Unit.Service+"/"+status.Unit.Region] = true
			}
		}
		for _, item := range view.health {
			from, because, source, ok := keptOf(item)
			if !ok || source == "" || !current[source+"/"+item.Region] ||
				scope.Region != "" && item.Region != scope.Region && item.Region != model.GlobalRegion {
				continue
			}
			if scope.ExpectedKnown {
				if _, ok := expected[item.Account]; !ok {
					continue
				}
				if regions, ok := configuredRegions[item.Account]; ok && item.Region != model.GlobalRegion && !regions[item.Region] {
					continue
				}
			}
			key := noteKey{source, because}
			note := groups[key]
			if note == nil {
				note = &CoverageNote{Source: source, Because: because, KeptFrom: from}
				groups[key], accounts[key] = note, map[string]bool{}
			}
			if from.Before(note.KeptFrom) {
				note.KeptFrom = from
			}
			accounts[key][item.Account] = true
		}
	}
	out := make([]CoverageNote, 0, len(groups))
	for key, note := range groups {
		for account := range accounts[key] {
			note.Accounts = append(note.Accounts, account)
		}
		sort.Strings(note.Accounts)
		words := keptReasonWords[note.Because]
		if words == "" {
			words = "what it rests on is not current"
		}
		note.Note = "Judgement kept from " + note.KeptFrom.UTC().Format("2006-01-02 15:04 UTC") + ": " + words + "."
		out = append(out, *note)
	}
	sort.Slice(out, func(left, right int) bool {
		if out[left].Source != out[right].Source {
			return out[left].Source < out[right].Source
		}
		return out[left].Because < out[right].Because
	})
	return out, nil
}

// Warning is the summary-card warning line for the scope: nil when every
// source read, otherwise how many sources were not read. Capped and Off in
// AWS rows do not raise it.
func (store *Store) Warning(ctx context.Context, scope CoverageScope) (*WarningLine, error) {
	view, err := store.Coverage(ctx, scope)
	if err != nil {
		return nil, err
	}
	if view.Summary.NotRead == 0 {
		return nil, nil
	}
	return &WarningLine{NotRead: view.Summary.NotRead}, nil
}

// sortCoverageRows puts the widest gaps first, then orders by source,
// operation and reason so the page is stable.
func sortCoverageRows(rows []CoverageRow) {
	sort.Slice(rows, func(left, right int) bool {
		a, b := rows[left], rows[right]
		if len(a.Accounts) != len(b.Accounts) {
			return len(a.Accounts) > len(b.Accounts)
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.Operation != b.Operation {
			return a.Operation < b.Operation
		}
		if a.Detail != b.Detail {
			return a.Detail < b.Detail
		}
		return a.Reason < b.Reason
	})
}

// accountStates is each account's read state from one coverage read.
func accountStates(accounts, everRead map[string]bool, view CoverageView) []CoverageAccount {
	detail := map[string]string{}
	failedAs := map[string]string{}
	partial := map[string]bool{}
	for _, rows := range [][]CoverageRow{view.NotRead, view.Capped} {
		for _, row := range rows {
			for _, account := range row.Accounts {
				partial[account] = true
				if row.Source == AccountSource {
					detail[account] = row.Detail
				} else if _, ok := failedAs[account]; !ok && row.Reason != "" {
					failedAs[account] = string(row.Reason)
				}
			}
		}
	}
	ids := make([]string, 0, len(accounts))
	for account := range accounts {
		ids = append(ids, account)
	}
	sort.Strings(ids)
	out := make([]CoverageAccount, 0, len(ids))
	for _, account := range ids {
		state := CoverageAccount{Account: account, Read: AccountRead}
		switch {
		case !everRead[account]:
			state.Read, state.Reason = AccountNotRead, AccountNotReadYet
			switch {
			case detail[account] != "" && detail[account] != AccountNotReadYet:
				state.Reason = detail[account]
			case failedAs[account] != "":
				state.Reason = failedAs[account]
			}
		case partial[account]:
			state.Read = AccountPartial
			if detail[account] == AccountFirstReadInProgress {
				state.Reason = AccountFirstReadInProgress
			}
		}
		out = append(out, state)
	}
	return out
}

// scopeRegions lists the Regions the scope reads: each expected account's
// selected Regions, those AWS reports as not enabled included, within the
// Region filter. The global Region is not one.
func scopeRegions(scope CoverageScope) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, entry := range scope.Expected {
		if scope.Account != "" && entry.Account != scope.Account {
			continue
		}
		for _, list := range [][]string{entry.Regions, entry.NotEnabled} {
			for _, region := range list {
				if region == model.GlobalRegion || seen[region] || scope.Region != "" && region != scope.Region {
					continue
				}
				seen[region] = true
				out = append(out, region)
			}
		}
	}
	sort.Strings(out)
	return out
}
