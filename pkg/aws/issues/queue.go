package issues

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// MaxReportRows bounds the rows of one report; beyond it the report says
// ReportCappedText.
const MaxReportRows = 1000

// ReportCappedText is what a capped report says.
const ReportCappedText = "more than 1,000, not all included"

// Filter is what the Issues page and its report select. Every empty field
// matches all. An empty State lists the open issues: open, acknowledged
// and regressed.
type Filter struct {
	Kind     string `json:"kind,omitempty"`
	Severity string `json:"severity,omitempty"`
	Account  string `json:"account,omitempty"`
	State    string `json:"state,omitempty"`
	Group    string `json:"group,omitempty"`
	// Region keeps the issues in one Region and the account-wide ones.
	Region string `json:"region,omitempty"`
	// Tier keeps the issues of one queue tier: act_now or worth_a_look.
	Tier string `json:"tier,omitempty"`
	// Query keeps the issues whose title, owner or account name holds it,
	// ignoring case. The summary is counted without it.
	Query string `json:"q,omitempty"`
	// Owner keeps the issues on one resource, by its exact ARN: those it
	// owns and the EKS insights on it, as the per-resource counts tally
	// them.
	Owner string `json:"owner,omitempty"`
	// OwnerGiven says the request named an owner, so an empty Owner is
	// refused rather than read as no owner filter.
	OwnerGiven bool `json:"-"`
}

// ErrInvalidFilter is a filter value that is not one the store knows.
var ErrInvalidFilter = errors.New("issues: invalid filter")

// ErrInvalidOwner is an owner filter the store does not take: empty
// after the parameter was given, over storage.MaxAWSIssueOwnerBytes, or
// holding a character no stored owner holds. It is an ErrInvalidFilter.
var ErrInvalidOwner = fmt.Errorf("%w: owner", ErrInvalidFilter)

// CoverageRead is the coverage read the summary and the report show: how
// many accounts were read, and every source that was not.
type CoverageRead struct {
	AccountsRead  int
	AccountsTotal int
	// NotRead lists every source that was not read.
	NotRead []snapshot.CoverageRow
}

// Warning is the summary card's warning line; nil when every source read.
func (coverage CoverageRead) Warning() *snapshot.WarningLine {
	if len(coverage.NotRead) == 0 {
		return nil
	}
	return &snapshot.WarningLine{NotRead: len(coverage.NotRead)}
}

// CoverageFromView is the coverage read of a stored coverage view: the
// accounts read and every source not read. The Issues page, Overview and
// Topology all read it this way, so their counts and warning agree.
func CoverageFromView(view snapshot.CoverageView) CoverageRead {
	return CoverageRead{AccountsRead: view.Summary.AccountsRead, AccountsTotal: view.Summary.AccountsTotal, NotRead: view.NotRead}
}

// Page is the Issues page: the summary every reader shows, the warning
// line, one page of the issues the filter lists and the rejected count.
// Total is how many issues the filter lists over every page: every filter
// applied, state and search included, whatever the cursor. NextCursor
// reads the next page; nil on the last one.
type Page struct {
	Summary       Summary               `json:"summary"`
	Warning       *snapshot.WarningLine `json:"warning"`
	Items         []Issue               `json:"items"`
	Total         int                   `json:"total"`
	RejectedCount int                   `json:"rejected_count"`
	NextCursor    *string               `json:"next_cursor"`
	// Regions are the Region picker's choices: the Regions holding at
	// least one issue, in any state, of the accounts the caller may read,
	// whatever the filters, and the Region the filter selects. An issue
	// with no Region is in none; "global" is listed when it holds one.
	// Sorted, never null.
	Regions []string `json:"regions"`
}

// Issues list paging: a page holds DefaultPageLimit issues unless the
// request asks for between 1 and MaxPageLimit.
const (
	DefaultPageLimit = 50
	MaxPageLimit     = 200
)

// Paging is one page request: how many issues, and the cursor of the page
// before (empty for the first).
type Paging struct {
	Limit  int
	Cursor string
}

// Paging errors.
var (
	ErrInvalidLimit  = errors.New("issues: limit must be between 1 and 200")
	ErrInvalidCursor = errors.New("issues: the cursor is not one this list gave")
)

// cursorVersion starts every cursor, so a later format can tell its own.
const cursorVersion = "1"

// EncodeCursor is the cursor after an issue in queue order: its severity,
// when it opened and its ID, bound to the filter that listed it.
func EncodeCursor(filter Filter, issue Issue) string {
	text := strings.Join([]string{cursorVersion, filterPrint(filter), string(issue.Severity), strconv.FormatInt(issue.OpenedAt.UTC().UnixMicro(), 10), issue.ID}, "|")
	return base64.RawURLEncoding.EncodeToString([]byte(text))
}

// filterPrint names a filter in a cursor, so a cursor read with other
// filters or another search is refused instead of skipping issues.
func filterPrint(filter Filter) string {
	filter.Query = strings.ToLower(strings.TrimSpace(filter.Query))
	sum := sha256.Sum256([]byte(strings.Join([]string{filter.Kind, filter.Severity, filter.Account, filter.State, filter.Group, filter.Region,
		filter.Tier, filter.Query, filter.Owner}, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// decodeCursor reads a cursor given with filter; empty is the first page.
func decodeCursor(filter Filter, cursor string) (*storage.AWSIssueCursor, error) {
	if cursor == "" {
		return nil, nil
	}
	if len(cursor) > 256 {
		return nil, ErrInvalidCursor
	}
	data, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, ErrInvalidCursor
	}
	parts := strings.Split(string(data), "|")
	if len(parts) != 5 || parts[0] != cursorVersion || parts[1] != filterPrint(filter) || !Severity(parts[2]).Valid() {
		return nil, ErrInvalidCursor
	}
	micros, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil || micros <= 0 {
		return nil, ErrInvalidCursor
	}
	after := &storage.AWSIssueCursor{Severity: parts[2], OpenedAt: time.UnixMicro(micros).UTC(), ID: parts[4]}
	if !storage.ValidAWSIssueQuery(storage.AWSIssueQuery{QueueOrder: true, After: after}) {
		return nil, ErrInvalidCursor
	}
	return after, nil
}

// ValidPaging refuses a limit, or a cursor that this filter's list did not
// give, before anything is read. A zero limit is the default.
func ValidPaging(filter Filter, paging Paging) error {
	if paging.Limit < 0 || paging.Limit > MaxPageLimit {
		return ErrInvalidLimit
	}
	_, err := decodeCursor(filter, paging.Cursor)
	return err
}

// Selected reads the issues a filter selects, State aside: the set the
// summary counts. The state filter then picks the listed rows from it, so
// the page, the summary and the report count the same issues.
func (a *Actions) Selected(ctx context.Context, filter Filter) ([]Issue, error) {
	query, err := a.readQuery(ctx, filter)
	if err != nil {
		return nil, err
	}
	list, err := a.List(ctx, query)
	if errors.Is(err, storage.ErrInvalidAWSIssue) {
		return nil, ErrInvalidFilter
	}
	return list, err
}

// filterQuery is the store query of a filter, its state aside. A search
// matches titles and owners here; readQuery adds the accounts it matches
// by name.
func filterQuery(filter Filter) (storage.AWSIssueQuery, error) {
	if filter.State != "" && !validState(filter.State) {
		return storage.AWSIssueQuery{}, ErrInvalidFilter
	}
	if filter.Region != "" && !regionPattern.MatchString(filter.Region) {
		return storage.AWSIssueQuery{}, ErrInvalidFilter
	}
	query := storage.AWSIssueQuery{Kind: filter.Kind, Severity: filter.Severity, AccountID: filter.Account, GroupID: filter.Group, Region: filter.Region,
		Tier: filter.Tier, Search: strings.TrimSpace(filter.Query)}
	if filter.Owner != "" || filter.OwnerGiven {
		query.Owners = []string{filter.Owner}
		if !storage.ValidAWSIssueQuery(storage.AWSIssueQuery{Owners: query.Owners}) {
			return storage.AWSIssueQuery{}, ErrInvalidOwner
		}
	}
	return query, nil
}

// regionPattern is an AWS Region name, or the global pseudo-Region.
var regionPattern = regexp.MustCompile(`^([a-z]{2}(-gov|-iso[a-z]*)?-[a-z]+-[0-9]|global)$`)

// readQuery is the store query of a filter, its state aside, limited to
// the accounts connected now when the Actions know them: an issue of an
// account removed from settings is counted and listed nowhere, even before
// the evaluator resolves it.
func (a *Actions) readQuery(ctx context.Context, filter Filter) (storage.AWSIssueQuery, error) {
	query, err := filterQuery(filter)
	if err != nil {
		return query, err
	}
	if query.Search != "" && a.names != nil {
		needle := strings.ToLower(query.Search)
		for account, name := range a.names(ctx) {
			if name != "" && strings.Contains(strings.ToLower(name), needle) {
				query.SearchAccounts = append(query.SearchAccounts, account)
			}
		}
		sort.Strings(query.SearchAccounts)
	}
	if a.connected == nil {
		return query, nil
	}
	set, ok := a.connected(ctx)
	if !ok {
		return query, nil
	}
	query.Accounts = make([]string, 0, len(set))
	for account, connected := range set {
		if connected {
			query.Accounts = append(query.Accounts, account)
		}
	}
	sort.Strings(query.Accounts)
	return query, nil
}

// ValidFilter refuses a filter value the store does not know, before
// anything is read.
func ValidFilter(filter Filter) error {
	query, err := filterQuery(filter)
	if err != nil {
		return err
	}
	if !storage.ValidAWSIssueQuery(query) {
		return ErrInvalidFilter
	}
	return nil
}

// regionChoices are the Regions holding at least one issue the page can
// list, in any state, of the connected accounts the caller may read,
// counted in the store with no filter, and the selected Region.
func (a *Actions) regionChoices(ctx context.Context, selected string) ([]string, error) {
	query, err := a.readQuery(ctx, Filter{})
	if err != nil {
		return nil, err
	}
	if allowed := core.CallerAccountScope(ctx); allowed != nil {
		if query.Accounts == nil {
			query.Accounts = append([]string{}, allowed.IDs...)
		} else {
			kept := []string{}
			for _, account := range query.Accounts {
				if slices.Contains(allowed.IDs, account) {
					kept = append(kept, account)
				}
			}
			query.Accounts = kept
		}
	}
	query.ByRegion = true
	counts, err := a.counts(ctx, query)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []string{}
	add := func(region string) {
		if region != "" && !seen[region] {
			seen[region] = true
			out = append(out, region)
		}
	}
	for _, count := range counts {
		if count.Count > 0 {
			add(count.Region)
		}
	}
	add(selected)
	sort.Strings(out)
	return out, nil
}

// listedStates are the states a state filter lists: the open ones when it
// is empty.
func listedStates(state string) []string {
	if state == "" {
		return []string{string(StateOpen), string(StateAcknowledged), string(StateRegressed)}
	}
	return []string{state}
}

// summaryOf counts, in the store, the issues a filter selects, its state
// aside: the summary every reader shows, without reading the issues.
func (a *Actions) summaryOf(ctx context.Context, query storage.AWSIssueQuery, coverage CoverageRead) (Summary, error) {
	query.Search, query.SearchAccounts = "", nil
	counts, err := a.counts(ctx, query)
	if err != nil {
		return Summary{}, err
	}
	return SummarizeCounts(counts, Coverage{AccountsRead: coverage.AccountsRead, AccountsTotal: coverage.AccountsTotal}), nil
}

// counts counts, in the store, the issues a query selects per state,
// severity and tier.
func (a *Actions) counts(ctx context.Context, query storage.AWSIssueQuery) ([]storage.AWSIssueCount, error) {
	counts, err := a.store.AWSIssueCounts(ctx, a.scope, query)
	if errors.Is(err, storage.ErrInvalidAWSIssue) {
		return nil, ErrInvalidFilter
	}
	return counts, err
}

// listedCount adds up the counts in the states a state filter lists.
func listedCount(counts []storage.AWSIssueCount, state string) int {
	states, total := listedStates(state), 0
	for _, count := range counts {
		if slices.Contains(states, count.State) {
			total += count.Count
		}
	}
	return total
}

// Summary counts, in the store, the issues a filter selects, its state
// aside: the same summary the Issues page shows for that filter.
func (a *Actions) Summary(ctx context.Context, filter Filter, coverage CoverageRead) (Summary, error) {
	query, err := a.readQuery(ctx, filter)
	if err != nil {
		return Summary{}, err
	}
	return a.summaryOf(ctx, query, coverage)
}

// Queue reads at most limit open issues (open, acknowledged, regressed) a
// filter selects, in queue order, state aside. A limit of zero or less
// reads every one.
func (a *Actions) Queue(ctx context.Context, filter Filter, limit int) ([]Issue, error) {
	return a.queueIn(ctx, filter, "", limit)
}

// Attention reads at most limit open issues a filter selects, Act now
// first: every Act now issue in queue order, then Worth a look issues to
// fill the rest. However many Worth a look issues rank above them by
// severity, the Act now issues are never pushed out.
func (a *Actions) Attention(ctx context.Context, filter Filter, limit int) ([]Issue, error) {
	out, err := a.queueIn(ctx, filter, TierActNow, limit)
	if err != nil || len(out) >= limit {
		return out, err
	}
	rest, err := a.queueIn(ctx, filter, TierWorthALook, limit-len(out))
	if err != nil {
		return nil, err
	}
	return append(out, rest...), nil
}

// queueIn reads open issues in queue order, of one tier when tier is set.
func (a *Actions) queueIn(ctx context.Context, filter Filter, tier Tier, limit int) ([]Issue, error) {
	query, err := a.readQuery(ctx, filter)
	if err != nil {
		return nil, err
	}
	query.States, query.Tier, query.Limit = listedStates(""), string(tier), max(limit, 0)
	return a.queued(ctx, query)
}

// queued reads the issues a query selects in queue order.
func (a *Actions) queued(ctx context.Context, query storage.AWSIssueQuery) ([]Issue, error) {
	query.QueueOrder = true
	records, err := a.store.AWSIssues(ctx, a.scope, query)
	if errors.Is(err, storage.ErrInvalidAWSIssue) {
		return nil, ErrInvalidFilter
	}
	if err != nil {
		return nil, err
	}
	out := make([]Issue, 0, len(records))
	for _, record := range records {
		issue, err := FromRecord(record)
		if err != nil {
			return nil, err
		}
		out = append(out, issue)
	}
	sortQueue(out)
	return out, nil
}

// Page reads one page of the Issues page: the summary is counted in the
// store over everything the filter selects, and only one page of the
// issues the state filter lists is read, in queue order, after the
// paging's cursor. Every state pages, resolved included.
func (a *Actions) Page(ctx context.Context, filter Filter, coverage CoverageRead, paging Paging) (Page, error) {
	if err := ValidPaging(filter, paging); err != nil {
		return Page{}, err
	}
	after, _ := decodeCursor(filter, paging.Cursor)
	limit := paging.Limit
	if limit == 0 {
		limit = DefaultPageLimit
	}
	query, err := a.readQuery(ctx, filter)
	if err != nil {
		return Page{}, err
	}
	// The summary counts every state with no search, so without a search
	// the same counts give the total; a search counts once more, over the
	// listed states with the list's own filters.
	unsearched := query
	unsearched.Search, unsearched.SearchAccounts = "", nil
	counts, err := a.counts(ctx, unsearched)
	if err != nil {
		return Page{}, err
	}
	summary := SummarizeCounts(counts, Coverage{AccountsRead: coverage.AccountsRead, AccountsTotal: coverage.AccountsTotal})
	query.States = listedStates(filter.State)
	total := listedCount(counts, filter.State)
	if query.Search != "" {
		searched, err := a.counts(ctx, query)
		if err != nil {
			return Page{}, err
		}
		total = listedCount(searched, filter.State)
	}
	query.After, query.Limit = after, limit+1
	items, err := a.queued(ctx, query)
	if err != nil {
		return Page{}, err
	}
	regions, err := a.regionChoices(ctx, filter.Region)
	if err != nil {
		return Page{}, err
	}
	page := Page{Summary: summary, Warning: coverage.Warning(), Items: items, Total: total, RejectedCount: summary.RejectedCount, Regions: regions}
	if len(items) > limit {
		page.Items = items[:limit]
		next := EncodeCursor(filter, page.Items[limit-1])
		page.NextCursor = &next
	}
	return page, nil
}

// Report reads the report: the summary and the row count are counted in
// the store, and at most MaxReportRows+1 issues are read, in section
// order, so a report over more than MaxReportRows still says so.
func (a *Actions) Report(ctx context.Context, filter Filter, coverage CoverageRead, asOf time.Time) (IssueReport, error) {
	if err := ValidReportFilter(filter); err != nil {
		return IssueReport{}, err
	}
	query, err := a.readQuery(ctx, filter)
	if err != nil {
		return IssueReport{}, err
	}
	counts, err := a.store.AWSIssueCounts(ctx, a.scope, query)
	if errors.Is(err, storage.ErrInvalidAWSIssue) {
		return IssueReport{}, ErrInvalidFilter
	}
	if err != nil {
		return IssueReport{}, err
	}
	summary := SummarizeCounts(counts, Coverage{AccountsRead: coverage.AccountsRead, AccountsTotal: coverage.AccountsTotal})
	if query.Search != "" {
		// The search narrows the rows, not the summary every reader shows.
		if summary, err = a.summaryOf(ctx, query, coverage); err != nil {
			return IssueReport{}, err
		}
	}
	rows := 0
	for _, count := range counts {
		state := State(count.State)
		if (state.Active() || state == StateRejected) && (filter.State == "" || count.State == filter.State) {
			rows += count.Count
		}
	}
	budget := MaxReportRows + 1
	var open, rejected []Issue
	if filter.State == "" || State(filter.State).Active() {
		read := query
		read.States, read.Limit = listedStates(filter.State), budget
		if open, err = a.queued(ctx, read); err != nil {
			return IssueReport{}, err
		}
		budget -= len(open)
	}
	if (filter.State == "" || State(filter.State) == StateRejected) && budget > 0 {
		read := query
		read.States, read.Limit = []string{string(StateRejected)}, budget
		if rejected, err = a.queued(ctx, read); err != nil {
			return IssueReport{}, err
		}
	}
	return buildReport(summary, max(rows, len(open)+len(rejected)), open, rejected, filter, coverage, asOf), nil
}

// ValidReportFilter refuses a state the report has no section for: the
// report lists open, acknowledged, regressed and rejected issues only, so
// any other state would print an empty report that looks complete.
func ValidReportFilter(filter Filter) error {
	switch State(filter.State) {
	case "", StateOpen, StateAcknowledged, StateRegressed, StateRejected:
		return nil
	}
	return ErrInvalidFilter
}

func validState(state string) bool {
	switch State(state) {
	case StateOpen, StateAcknowledged, StateRejected, StateResolved, StateRegressed:
		return true
	}
	return false
}

// Listed is the rows a state picks: the open issues when it is empty.
func Listed(selected []Issue, state string) []Issue {
	out := []Issue{}
	for _, issue := range selected {
		if state == "" && issue.State.Active() || state != "" && string(issue.State) == state {
			out = append(out, issue)
		}
	}
	sortQueue(out)
	return out
}

// BuildPage is the Issues page over the selected issues.
func BuildPage(selected []Issue, filter Filter, coverage CoverageRead) Page {
	summary := Summarize(selected, Coverage{AccountsRead: coverage.AccountsRead, AccountsTotal: coverage.AccountsTotal})
	items := Listed(selected, filter.State)
	return Page{Summary: summary, Warning: coverage.Warning(), Items: items, Total: len(items), RejectedCount: summary.RejectedCount}
}

// sortQueue orders the queue: most severe first, then the newest problem,
// then by ID so the order is stable.
func sortQueue(list []Issue) {
	sort.SliceStable(list, func(left, right int) bool {
		a, b := list[left], list[right]
		if a.Severity.Rank() != b.Severity.Rank() {
			return a.Severity.Rank() > b.Severity.Rank()
		}
		if !a.OpenedAt.Equal(b.OpenedAt) {
			return a.OpenedAt.After(b.OpenedAt)
		}
		return a.ID < b.ID
	})
}

// ReportRow is one issue in the report.
type ReportRow struct {
	ID       string   `json:"id"`
	Severity Severity `json:"severity"`
	Kind     Kind     `json:"kind"`
	Title    string   `json:"title"`
	// Where is the account, Region and owner.
	Account string  `json:"account"`
	Region  string  `json:"region,omitempty"`
	Owner   string  `json:"owner"`
	State   State   `json:"state"`
	Confirm Confirm `json:"confirm"`
	// Since is when the problem started; SinceText says it in words, also
	// when it existed when first read.
	Since     time.Time `json:"since,omitzero"`
	SinceText string    `json:"since_text"`
	// LikelyCause is set only when a change was found.
	LikelyCause string `json:"likely_cause,omitempty"`
	// Steps say what to do (Act now and Worth a look rows).
	Steps []Step `json:"steps,omitempty"`
	// Rejection is the reason, who and when (Rejected rows). The reason
	// is user-written plain text.
	Rejection *Rejection `json:"rejection,omitempty"`
	// Where and AccountName place the row as the list does; set by the
	// caller that can read the estate.
	Where       string `json:"where,omitempty"`
	AccountName string `json:"account_name,omitempty"`
}

// ReportSections are the report's three sections.
type ReportSections struct {
	ActNow     []ReportRow `json:"act_now"`
	WorthALook []ReportRow `json:"worth_a_look"`
	Rejected   []ReportRow `json:"rejected"`
}

// IssueReport is the data of the PDF report: the scope and filters, the as-of
// time, the summary, the warning line, every source not read, and the
// rows in three sections, at most MaxReportRows of them.
type IssueReport struct {
	Filters Filter                `json:"filters"`
	AsOf    time.Time             `json:"as_of"`
	Summary Summary               `json:"summary"`
	Warning *snapshot.WarningLine `json:"warning"`
	// NotRead lists every source that was not read.
	NotRead  []snapshot.CoverageRow `json:"not_read"`
	Sections ReportSections         `json:"sections"`
	// Rows is how many rows the filters select; Included how many the
	// report holds. Capped says CappedText when not all are included.
	Rows       int    `json:"rows"`
	Included   int    `json:"included"`
	Capped     bool   `json:"capped"`
	CappedText string `json:"capped_text,omitempty"`
}

// BuildReport is the report over the selected issues: Act now and Worth a
// look hold the open issues, Rejected the rejected ones, each section
// limited to the state filter when one is set. Rows are taken in section
// order up to MaxReportRows.
func BuildReport(selected []Issue, filter Filter, coverage CoverageRead, asOf time.Time) IssueReport {
	summary := Summarize(selected, Coverage{AccountsRead: coverage.AccountsRead, AccountsTotal: coverage.AccountsTotal})
	var open, rejected []Issue
	for _, issue := range selected {
		if filter.State != "" && string(issue.State) != filter.State {
			continue
		}
		switch {
		case issue.State.Active():
			open = append(open, issue)
		case issue.State == StateRejected:
			rejected = append(rejected, issue)
		}
	}
	sortQueue(open)
	sortQueue(rejected)
	return buildReport(summary, len(open)+len(rejected), open, rejected, filter, coverage, asOf)
}

// buildReport lays out a report of rows issues, of which open and
// rejected, each in queue order, are the first read.
func buildReport(summary Summary, rows int, open, rejected []Issue, filter Filter, coverage CoverageRead, asOf time.Time) IssueReport {
	report := IssueReport{Filters: filter, AsOf: asOf.UTC(), Summary: summary, Warning: coverage.Warning(), NotRead: coverage.NotRead,
		Sections: ReportSections{ActNow: []ReportRow{}, WorthALook: []ReportRow{}, Rejected: []ReportRow{}}}
	if report.NotRead == nil {
		report.NotRead = []snapshot.CoverageRow{}
	}
	report.Rows = rows
	room := MaxReportRows
	for _, issue := range open {
		if room == 0 {
			break
		}
		room--
		row := reportRow(issue)
		row.Steps = issue.Steps
		if issue.Tier == TierWorthALook {
			report.Sections.WorthALook = append(report.Sections.WorthALook, row)
		} else {
			report.Sections.ActNow = append(report.Sections.ActNow, row)
		}
	}
	for _, issue := range rejected {
		if room == 0 {
			break
		}
		room--
		row := reportRow(issue)
		row.Rejection = issue.Rejection
		report.Sections.Rejected = append(report.Sections.Rejected, row)
	}
	report.Included = MaxReportRows - room
	if report.Included < report.Rows {
		report.Capped, report.CappedText = true, ReportCappedText
	}
	return report
}

func reportRow(issue Issue) ReportRow {
	row := ReportRow{ID: issue.ID, Severity: issue.Severity, Kind: issue.Kind, Title: issue.Title, Account: issue.Account,
		Region: issue.Region, Owner: issue.Owner, State: issue.State, Confirm: issue.Confirm, SinceText: "existed when first read"}
	if issue.SinceKnown && !issue.Since.IsZero() {
		row.Since = issue.Since.UTC()
		row.SinceText = "since " + row.Since.Format("2006-01-02 15:04 UTC")
	}
	if issue.Cause.Found() {
		row.LikelyCause = issue.Cause.Text
	}
	return row
}

// AccountNotAssessed is what could not be assessed on one account.
type AccountNotAssessed struct {
	Account     string        `json:"account"`
	NotAssessed []NotAssessed `json:"not_assessed"`
	// Notes are what assessed rules left unjudged on purpose, one line
	// each (Noter). They name no permission to add.
	Notes []RuleNote `json:"notes,omitempty"`
}

// RuleNote is one line a rule says about items it does not judge.
type RuleNote struct {
	Rule string `json:"rule"`
	Note string `json:"note"`
}

// NotAssessedNow says, at read time, which rules cannot be assessed where:
// a rule whose input is off in AWS or not read, for the whole account and
// in each Region the account was read in. It reads the same views and
// rules as the evaluator, so every replica gives the same answer. Accounts
// with nothing missing are left out; an empty accounts list reads every
// account the source has.
func NotAssessedNow(ctx context.Context, source Source, rules *Registry, accounts []string) ([]AccountNotAssessed, error) {
	if rules == nil {
		rules = Default
	}
	if len(accounts) == 0 {
		all, err := source.Accounts(ctx)
		if err != nil {
			return nil, err
		}
		accounts = all
	}
	accounts = append([]string(nil), accounts...)
	sort.Strings(accounts)
	out := []AccountNotAssessed{}
	for _, account := range accounts {
		view, err := source.View(ctx, account)
		if err != nil {
			return nil, err
		}
		missing := []NotAssessed{}
		var notes []RuleNote
		for _, rule := range rules.Rules() {
			whole := AssessWhere(rule, view, "")
			outcome := RuleOutcome{Rule: rule.ID(), Assessment: whole.Assessment, Missing: whole.Missing, Needs: whole.Needs, Add: whole.Add, Fix: whole.Fix,
				Regions: map[string]Assessed{}}
			for _, region := range view.Regions() {
				outcome.Regions[region] = AssessWhere(rule, view, region)
			}
			missing = append(missing, notAssessed(outcome)...)
			if noter, ok := rule.(Noter); ok && whole.Assessment != AssessNotAssessed {
				for _, note := range noter.Notes(view) {
					notes = append(notes, RuleNote{Rule: rule.ID(), Note: note})
				}
			}
		}
		if len(missing) > 0 || len(notes) > 0 {
			out = append(out, AccountNotAssessed{Account: account, NotAssessed: missing, Notes: notes})
		}
	}
	return out, nil
}

// Place is where an issue is, in the words Overview uses: Where is the
// short place ("cluster ci-eks", "group checkout", "the account") and
// AccountName the account's display name when one is known.
type Place struct {
	Where       string `json:"where"`
	AccountName string `json:"account_name,omitempty"`
}
