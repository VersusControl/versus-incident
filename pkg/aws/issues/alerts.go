package issues

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// AlertKind is why an alert is sent.
type AlertKind string

// Alert kinds.
const (
	// AlertOpened: a critical or high issue opened.
	AlertOpened AlertKind = "opened"
	// AlertRegressed: a critical or high issue came back after it
	// resolved, or a rejection no longer holds.
	AlertRegressed AlertKind = "regressed"
	// AlertCoverage: an input of an open critical or high issue is no
	// longer read, so the issue can't be confirmed.
	AlertCoverage AlertKind = "coverage"
	// AlertFirstRead: an issue found by a first read (an account's first
	// evaluation, a rule or Region assessed for the first time, a
	// reconnect). It goes out only in the account's first-read summary,
	// which pages nobody.
	AlertFirstRead AlertKind = "first_read"
)

// FirstReadHoldAtMost bounds how long the first-read summary is held while
// a connected account is still in its first collection: it goes out this
// long after the oldest pending account started its first read, or after
// the oldest issue it holds was found, whichever is earlier, even if that
// account never finishes. An account still pending after this long no
// longer holds a summary back.
const FirstReadHoldAtMost = 30 * time.Minute

// FirstReadSettle is how long the first-read summary waits for the other
// connected accounts to assess a rule that one account assessed for the
// first time: a permission granted on every account is picked up by each
// in its own evaluation, and goes out in one summary. It is counted from
// the oldest issue the summary holds; the summary goes out earlier once
// every connected account has assessed each rule it holds.
const FirstReadSettle = 15 * time.Minute

// firstReadUnsent is the group of a first-read alert recorded and not yet
// put in a summary. Every such alert due when the summary goes out is put
// in that one summary, whose group key then names its issues.
const firstReadUnsent = "first-read"

// DefaultCriticalPageCap is how many critical alerts one evaluation sends
// on their own, each paging on-call; the rest go out in one critical
// digest with one page.
const DefaultCriticalPageCap = 5

// High issues are batched into one digest when more than DigestOver open
// within DigestWindow.
const (
	DigestWindow = time.Hour
	DigestOver   = 3
)

// Delivery of a recorded alert: a send that fails is tried again on a later
// pump, first after RetryAfter, then twice as long each time up to
// RetryAtMost, and given up GiveUpAfter after it was recorded.
const (
	RetryAfter  = time.Minute
	RetryAtMost = time.Hour
	GiveUpAfter = 24 * time.Hour
)

// Details of the alerted events. The alert path tells a coverage notice
// from an alert on the issue's opening or regress by them.
const (
	alertedOpened         = "alert recorded: opened"
	alertedRegressed      = "alert recorded: regressed"
	alertedDigest         = "alert recorded: in a digest of high issues"
	alertedCriticalDigest = "alert recorded: in a digest of critical issues"
	alertedCoverage       = "alert recorded: coverage notice"
	// alertedFirstRead is followed by " at <severity>": the severity the
	// summary showed, so a later rise above it still alerts.
	alertedFirstRead = "alert recorded: in a first-read summary"
)

// firstReadDetail is the detail of an opening by a first read.
const firstReadDetail = "existed when first read"

// confirmedLaterDetail is the detail of an opening by a first read that a
// later read confirmed (a finding that needs a second read to open).
const confirmedLaterDetail = firstReadDetail + "; confirmed by the next read"

// firstReadOpening reports an opening by a first read.
func firstReadOpening(event Event) bool {
	return event.Kind == EventOpened && (event.Detail == firstReadDetail || event.Detail == confirmedLaterDetail)
}

// AlertMark is what the alert path last recorded on an issue.
type AlertMark struct {
	// Version is the issue version the alert path wrote. While the issue
	// is still at it, nothing has happened since and its events need no
	// read.
	Version int64 `json:"version"`
	// At is when the latest alert on the issue's opening or regress was
	// recorded; zero when none was.
	At time.Time `json:"at,omitzero"`
	// Noticed is when the coverage notice since that opening or regress
	// was recorded; zero when none was.
	Noticed time.Time `json:"noticed,omitzero"`
	// Pending are the alerts recorded and not yet delivered.
	Pending []PendingAlert `json:"pending,omitempty"`
}

// PendingAlert is one alert recorded on an issue and not yet delivered. It
// keeps everything a later send needs, so every attempt sends the same
// message under the same key, and the alert path drops a repeat.
type PendingAlert struct {
	Kind   AlertKind `json:"kind"`
	Key    string    `json:"key"`
	Detail string    `json:"detail,omitempty"`
	// Group names the digest the alert goes out in; empty sends it alone.
	Group      string    `json:"group,omitempty"`
	Unread     []Unread  `json:"unread,omitempty"`
	RecordedAt time.Time `json:"recorded_at"`
	// Attempts counts the sends that failed; NextAt is when the next is
	// due.
	Attempts int       `json:"attempts,omitempty"`
	NextAt   time.Time `json:"next_at"`
	// LastError is the redacted reason the latest send failed.
	LastError string `json:"last_error,omitempty"`
}

// Unread is one input of an issue that is not read.
type Unread struct {
	// Source is the collector unit service; Operation the detail call,
	// empty when the whole unit did not read.
	Source     string          `json:"source"`
	Operation  string          `json:"operation,omitempty"`
	Reason     model.GapReason `json:"reason,omitempty"`
	LastGoodAt time.Time       `json:"last_good_at,omitzero"`
	// Fix lists the IAM actions that allow the read again, for a denial.
	Fix []string `json:"fix,omitempty"`
}

// Alert is one message about one issue.
type Alert struct {
	Kind  AlertKind
	Issue Issue
	// Detail says why a regressed issue came back.
	Detail string
	// Key names the transition the alert is for: every attempt to send
	// the same alert carries the same key.
	Key string
	// AccountName is the account's display name; empty uses its ID.
	AccountName string
	// Unread are the inputs a coverage notice is about.
	Unread []Unread
	// Group names the digest the alert goes out in; every alert of one
	// digest carries it, on every attempt.
	Group string
	// Partial, on a first-read alert, says which capped reads of the
	// issue's account have not yet read every item once.
	Partial []string
}

// AlertSink sends alerts through the deployment's alert path.
type AlertSink interface {
	Send(ctx context.Context, alert Alert) error
	// SendDigest sends high issues, or the critical issues over the page
	// cap, as one message with one page.
	SendDigest(ctx context.Context, alerts []Alert) error
	// SendFirstRead sends one account's first-read summary: one message
	// to the channels that pages nobody.
	SendFirstRead(ctx context.Context, alerts []Alert) error
}

// UnreadFinder names the inputs of an issue that are not read now.
type UnreadFinder func(ctx context.Context, issue Issue) ([]Unread, error)

// Alerter sends each issue alert once. After every evaluation it pumps:
// it finds the critical and high issues whose opening, regress or loss of
// coverage has no alert yet, records the alert on the issue as pending
// under compare-and-swap, and then sends what is pending. A send that
// fails, or that a crash cut off, stays pending and is sent again on a
// later pump under the same key, which the alert path deduplicates; after
// GiveUpAfter it is given up with one warning. A restart or a second
// replica never records one transition twice. Medium and low issues and
// rejected issues are never sent. It also looks up the likely cause of
// every issue that opened or regressed.
type Alerter struct {
	store  storage.AWSIssueStore
	scope  tenancy.OrgScope
	sink   AlertSink
	cause  CauseFinder
	unread UnreadFinder
	names  func(ctx context.Context) map[string]string
	// pageCap is how many critical alerts one pump sends on their own.
	pageCap func() int
	now     func() time.Time
	logf    func(format string, args ...any)
	debugf  func(format string, args ...any)

	mu       sync.Mutex
	failures failureLog
}

// AlerterOption adjusts an Alerter.
type AlerterOption func(*Alerter)

// WithCauseFinder sets the likely-cause lookup.
func WithCauseFinder(cause CauseFinder) AlerterOption {
	return func(a *Alerter) { a.cause = cause }
}

// WithUnreadFinder sets how a coverage notice names what is not read. With
// it, a notice goes out only when an input is not read; an input that is
// only capped sends none.
func WithUnreadFinder(unread UnreadFinder) AlerterOption {
	return func(a *Alerter) { a.unread = unread }
}

// WithAccountNames sets the account display names alerts show.
func WithAccountNames(names func(ctx context.Context) map[string]string) AlerterOption {
	return func(a *Alerter) { a.names = names }
}

// WithCriticalPageCap sets how many critical alerts one evaluation sends
// on their own, read on every pump; the rest go out in one critical digest.
// A value below 1 uses DefaultCriticalPageCap.
func WithCriticalPageCap(limit func() int) AlerterOption {
	return func(a *Alerter) {
		if limit != nil {
			a.pageCap = limit
		}
	}
}

// WithAlertClock injects the clock.
func WithAlertClock(now func() time.Time) AlerterOption {
	return func(a *Alerter) {
		if now != nil {
			a.now = now
		}
	}
}

// WithAlertLogger sets the log function for failures a user can act on.
func WithAlertLogger(logf func(string, ...any)) AlerterOption {
	return func(a *Alerter) {
		if logf != nil {
			a.logf = logf
		}
	}
}

// NewAlerter builds the alert pump over provider's issue store.
func NewAlerter(provider storage.Provider, scope tenancy.OrgScope, sink AlertSink, options ...AlerterOption) (*Alerter, error) {
	store, ok := storage.AWSIssuesOf(provider)
	if !ok {
		return nil, ErrNoStore
	}
	if sink == nil {
		return nil, errors.New("issues: an alerter needs a sink")
	}
	a := &Alerter{store: store, scope: scope.Normalized(), sink: sink, now: time.Now, logf: func(string, ...any) {}, debugf: logging.Debugf,
		pageCap: func() int { return DefaultCriticalPageCap }}
	for _, option := range options {
		option(a)
	}
	return a, nil
}

// plan is what one pump does for one issue.
type plan struct {
	issue Issue
	// transition is the issue's latest opened or regressed event.
	transition Event
	alert      bool
	coverage   bool
	cause      bool
	// firstRead puts the issue in its account's first-read summary
	// instead of alerting on it.
	firstRead bool
	// summarized is the severity the issue's first-read entry was last
	// recorded at; empty when none was.
	summarized Severity
	unread     []Unread
	group      string
}

// Pump records the alerts due after an evaluation, then delivers every
// recorded alert whose send is due. report names the issues that opened
// or regressed in it, whose likely cause is looked up whatever their
// severity; every critical and high issue in the store is checked as well,
// so an alert a restart cut off is still recorded, and so is every open
// issue the alert path has never looked at, so a first-read opening whose
// pump a restart cut off still goes in a summary. An alert is recorded on
// its issue as pending before it is sent, and stays pending until a send
// succeeds: a failed send or a crash between the record and the send is
// sent again on a later pump under the same key.
func (a *Alerter) Pump(ctx context.Context, report Report) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now().UTC()
	list, err := a.list(ctx)
	if err != nil {
		a.fail("read", fmt.Errorf("%w: %w", errAlertRead, err), now)
		return err
	}
	a.failures.clear("read")
	moved := map[string]bool{}
	for _, account := range report.Accounts {
		for _, change := range account.Changes {
			for _, event := range change.Events {
				if event.Kind == EventOpened || event.Kind == EventRegressed {
					moved[change.Issue.ID] = true
				}
			}
		}
	}
	var plans []*plan
	for _, issue := range list {
		stale := issue.Alerted == nil || issue.Alerted.Version != issue.Version
		// An issue that can't be confirmed and has had no coverage notice
		// is looked at on every pump: an input that was capped may since
		// have stopped being read, which changes nothing on the issue.
		unnoticed := issue.Confirm == CantConfirm && issue.Alerted != nil && issue.Alerted.Noticed.IsZero()
		// An open issue the alert path has never looked at was opened by an
		// evaluation whose pump did not run (its process stopped after the
		// write): whatever its severity, it may belong in a first-read
		// summary.
		unseen := issue.Alerted == nil && issue.State.Active()
		if !moved[issue.ID] && !unseen && !(alertable(issue) && (stale || unnoticed)) {
			continue
		}
		records, err := a.store.AWSIssueEvents(ctx, a.scope, issue.ID)
		if err != nil {
			a.fail("read", fmt.Errorf("%w: %w", errAlertRead, err), now)
			return err
		}
		events := make([]Event, 0, len(records))
		for _, record := range records {
			events = append(events, EventFromRecord(record))
		}
		if p := decide(issue, events); p != nil {
			plans = append(plans, p)
		}
	}
	holdOf(report, list, now).apply(plans)
	a.findUnread(ctx, plans)
	a.groupHighs(list, plans, now)
	a.groupCriticals(plans)
	byID := make(map[string]Issue, len(list))
	for _, issue := range list {
		byID[issue.ID] = issue
	}
	for _, recorded := range a.record(ctx, plans, now) {
		byID[recorded.ID] = recorded
	}
	// The summary's hold is decided again over the issues as recorded, so
	// the first-read alerts this pump recorded count towards it.
	recorded := make([]Issue, 0, len(byID))
	for _, issue := range byID {
		recorded = append(recorded, issue)
	}
	hold := holdOf(report, recorded, now)
	for key, wait := range hold.waits {
		a.debugf("aws issues: first-read summary of account %s, begun %s, waits for %s", key.AccountID, key.StartedAt.Format(time.RFC3339), wait)
	}
	partial := map[string][]string{}
	for _, account := range report.Accounts {
		partial[account.Account] = account.Partial
	}
	err = a.deliver(ctx, byID, func(issue Issue, entry PendingAlert) bool { return hold.holds(issue, entry, now) }, partial, now)
	a.closeEpisodes(ctx, hold, report, now)
	return err
}

// firstReadHold is the hold on the first-read summary in one pump.
type firstReadHold struct {
	// collecting is set while an account's first collection holds the
	// summary.
	collecting bool
	// episodes are the first-read episodes, by account and start.
	episodes map[storage.AWSIssueEpisodeKey]storage.AWSIssueEpisode
	// ready are the open episodes whose summary may go out: settled, or
	// past their cap. An open episode not in it still holds its issues
	// and takes the openings of its rules and Regions.
	ready map[storage.AWSIssueEpisodeKey]bool
	// waits says, for each open episode not ready, what it waits for.
	waits map[storage.AWSIssueEpisodeKey]string
	// holding are the open episodes with issues waiting in the summary.
	holding map[storage.AWSIssueEpisodeKey]bool
	// followUps are, by account, the latest open later episode, and
	// followUp the episodes holding entries of issues whose own episode
	// has been sent: a capped read's first-pass follow-up.
	followUps map[string]storage.AWSIssueEpisode
	followUp  map[storage.AWSIssueEpisodeKey]bool
	// settled are the open episodes whose own account has settled (or
	// that are past their cap): they no longer fold new openings, though
	// their summary may still wait for other accounts.
	settled map[storage.AWSIssueEpisodeKey]bool
	// baselineEpisode is the episode each baseline was taken in.
	baselineEpisode map[storage.AWSIssueBaselineKey]time.Time
}

// holdOf decides what the first-read summary holds back. Everything is held
// while a connected account is still in its first collection, at most
// FirstReadHoldAtMost after the oldest such account started its first read
// or the oldest issue the summary holds was found. Besides that, each open
// first-read episode holds its own issues until it is ready (episodeReady),
// so an episode that is ready goes out even while another is still open.
// Everything it reads is stored (the collectors' unit states, the episodes
// and the alerts recorded on the issues), so a restart or another replica
// decides the same. A source that can't say how far collection has come
// holds nothing. When it can but the read failed, a summary already held
// stays held, within the same bound, since nothing new is known about the
// accounts it waits for; each episode then waits only for its cap.
func holdOf(report Report, list []Issue, now time.Time) firstReadHold {
	hold := firstReadHold{episodes: map[storage.AWSIssueEpisodeKey]storage.AWSIssueEpisode{}, ready: map[storage.AWSIssueEpisodeKey]bool{},
		waits: map[storage.AWSIssueEpisodeKey]string{}, holding: map[storage.AWSIssueEpisodeKey]bool{},
		followUps: map[string]storage.AWSIssueEpisode{}, followUp: map[storage.AWSIssueEpisodeKey]bool{},
		settled: map[storage.AWSIssueEpisodeKey]bool{}, baselineEpisode: report.BaselineEpisode}
	for _, episode := range report.Episodes {
		hold.episodes[episode.Key()] = episode
		if episode.Kind == storage.AWSIssueEpisodeLater && episode.SummarySentAt.IsZero() &&
			episode.StartedAt.After(hold.followUps[episode.AccountID].StartedAt) {
			hold.followUps[episode.AccountID] = episode
		}
	}
	if !report.CollectionRead && !report.CollectionFailed {
		for key := range hold.episodes {
			hold.ready[key], hold.settled[key] = true, true
		}
		return hold
	}
	var oldest time.Time
	earlier := func(at time.Time) {
		if !at.IsZero() && (oldest.IsZero() || at.Before(oldest)) {
			oldest = at
		}
	}
	pending := false
	window := map[string]bool{}
	collecting := map[string]bool{}
	for _, account := range report.Collection {
		// An account whose first read has not started counts from when it
		// was connected, so one that never starts stops holding.
		started := cmp.Or(account.StartedAt, account.ConnectedAt)
		if !account.Pending || !started.IsZero() && now.Sub(started) >= FirstReadHoldAtMost {
			continue
		}
		pending = true
		window[account.Account], collecting[account.Account] = true, true
		earlier(started)
	}
	held := map[storage.AWSIssueEpisodeKey][]Issue{}
	oldestIn := map[storage.AWSIssueEpisodeKey]time.Time{}
	for _, issue := range list {
		if issue.Alerted == nil {
			continue
		}
		for _, entry := range issue.Alerted.Pending {
			if entry.Kind != AlertFirstRead || entry.Group != firstReadUnsent {
				continue
			}
			window[issue.Account] = true
			earlier(entry.RecordedAt)
			if episode, ok := hold.entryEpisode(issue, entry); ok && episode.SummarySentAt.IsZero() {
				key := episode.Key()
				held[key] = append(held[key], issue)
				if own, found := hold.episodeOf(issue); !found || own.Key() != key {
					hold.followUp[key] = true
				}
				if at := oldestIn[key]; at.IsZero() || entry.RecordedAt.Before(at) {
					oldestIn[key] = entry.RecordedAt
				}
			}
		}
	}
	if report.CollectionFailed {
		pending = len(window) > 0
	}
	hold.collecting = pending && (oldest.IsZero() || now.Sub(oldest) < FirstReadHoldAtMost)
	for key, episode := range hold.episodes {
		if !episode.SummarySentAt.IsZero() {
			continue
		}
		hold.holding[key] = len(held[key]) > 0
		if pastCap(episode, oldestIn[key], now) {
			hold.ready[key], hold.settled[key] = true, true
			continue
		}
		wait := "the collection progress, which could not be read"
		own := wait
		if report.CollectionRead {
			wait = episodeWait(report, episode, held[key], collecting[episode.AccountID], "")
			own = episodeWait(report, episode, held[key], collecting[episode.AccountID], episode.AccountID)
		}
		if hold.followUp[key] {
			// A follow-up of a capped read's first pass goes out at its
			// settle, with whatever more the pass finds by then. Whether
			// the account has settled for other rules does not change:
			// the first-pass decision is per item.
			wait = "its settle, as a follow-up of a capped first read"
		}
		hold.ready[key], hold.waits[key] = wait == "", wait
		hold.settled[key] = own == ""
	}
	return hold
}

// pastCap reports whether an open episode has reached its cap. An initial
// episode is capped only FirstReadHoldAtMost after it began: a slow first
// collection of a large estate keeps finding what existed when it was
// connected. A later episode is capped FirstReadSettle after it began or
// after the oldest issue it holds.
func pastCap(episode storage.AWSIssueEpisode, oldest, now time.Time) bool {
	if episode.Kind == storage.AWSIssueEpisodeInitial {
		return now.Sub(episode.StartedAt) >= FirstReadHoldAtMost
	}
	return now.Sub(episode.StartedAt) >= FirstReadSettle || !oldest.IsZero() && now.Sub(oldest) >= FirstReadSettle
}

// episodeWait reports whether an open episode within its cap is settled:
// its account's first collection is over, and every connected account has
// assessed each rule it holds an issue of. An account that can't assess the
// rule until the user acts (a denied read, an optional setting off) is not
// waited for when that read was tried inside the episode (refusalCounts).
// A refusal from before a later episode, such as one a permission granted
// since has lifted, waits for the account's next read.
// It answers what the episode still waits for, or "" when it is settled.
//
// With only set, it judges that one account alone: whether the episode's
// own account has settled, which ends its folding.
func episodeWait(report Report, episode storage.AWSIssueEpisode, issues []Issue, collecting bool, only string) string {
	if collecting {
		return "its account's first collection"
	}
	for _, issue := range issues {
		for _, account := range report.Collection {
			if only != "" && account.Account != only {
				continue
			}
			if report.Assessed[issue.Rule][account.Account] {
				continue
			}
			seen, waits := report.WaitsOnUser[issue.Rule][account.Account]
			if !waits {
				return "account " + account.Account + " to assess rule " + issue.Rule
			}
			if from := refusalsFrom(report.Episodes, episode, account.Account); seen.Before(from) {
				return "account " + account.Account + " to try again its refused read for rule " + issue.Rule + ", last tried " +
					seen.UTC().Format(time.RFC3339) + ", before " + from.UTC().Format(time.RFC3339)
			}
		}
	}
	return ""
}

// refusalsFrom is the earliest try of another account's refused read that
// settles an episode. For a later episode (a grant, a Region or a rule
// added) it is the episode's start: a refusal tried before it may be one
// the user has since lifted. For an initial episode it is also the start
// of the other account's own initial episode when that began earlier:
// accounts connected one after another under one reader policy refuse
// their reads in their own first collections, before a later account's
// episode began, and nothing a user did since lifts them. An account with
// no initial episode on record (pruned, or connected before episodes
// existed) has every refusal counted unless it has an open later episode.
func refusalsFrom(episodes []storage.AWSIssueEpisode, episode storage.AWSIssueEpisode, account string) time.Time {
	from := episode.StartedAt
	if episode.Kind != storage.AWSIssueEpisodeInitial {
		return from
	}
	var initial time.Time
	laterOpen := false
	for _, other := range episodes {
		if other.AccountID != account {
			continue
		}
		if other.Kind == storage.AWSIssueEpisodeInitial && other.StartedAt.After(initial) {
			initial = other.StartedAt
		}
		laterOpen = laterOpen || other.Kind == storage.AWSIssueEpisodeLater && other.SummarySentAt.IsZero()
	}
	switch {
	case initial.IsZero() && !laterOpen:
		return time.Time{}
	case !initial.IsZero() && initial.Before(from):
		return initial
	}
	return from
}

// holds reports whether one issue's first-read entry stays out of the
// summary in this pump: while a first collection holds everything, or
// while the episode it belongs to is open and not ready. Nothing is held
// once its entry has waited FirstReadHoldAtMost, and an entry with no
// episode (recorded before episodes existed) waits only for a collection.
func (hold firstReadHold) holds(issue Issue, entry PendingAlert, now time.Time) bool {
	if now.Sub(entry.RecordedAt) >= FirstReadHoldAtMost {
		return false
	}
	if hold.collecting {
		return true
	}
	episode, ok := hold.entryEpisode(issue, entry)
	return ok && episode.SummarySentAt.IsZero() && !hold.ready[episode.Key()]
}

// entryEpisode is the episode a first-read entry goes out with: its
// issue's own episode while that is unsent, otherwise the account's open
// later episode begun by the time the entry was recorded. A capped read's
// first pass finds items after the account's summary went out; they go in
// that follow-up.
func (hold firstReadHold) entryEpisode(issue Issue, entry PendingAlert) (storage.AWSIssueEpisode, bool) {
	episode, ok := hold.episodeOf(issue)
	if ok && episode.SummarySentAt.IsZero() {
		return episode, true
	}
	if later, found := hold.followUps[issue.Account]; found && !entry.RecordedAt.Before(later.StartedAt) {
		return later, true
	}
	return episode, ok
}

// folds reports whether an episode takes the openings of its rules and
// Regions: open, and its own account not yet settled nor the episode past
// its cap. Once its account has settled a new opening there alerts, even
// while its summary still waits for other accounts. Settled is read from
// stored state (unit states, baselines), so every replica, a restarted one
// too, decides the same.
func (hold firstReadHold) folds(episode storage.AWSIssueEpisode) bool {
	return episode.SummarySentAt.IsZero() && !hold.settled[episode.Key()]
}

// episodeOf is the first-read episode the issue's rule and Region were
// first assessed in. A Region assessed only through account-wide reads has
// no baseline of its own and takes the account's. None for a baseline
// taken before episodes existed, which counts as sent.
func (hold firstReadHold) episodeOf(issue Issue) (storage.AWSIssueEpisode, bool) {
	key := storage.AWSIssueBaselineKey{AccountID: issue.Account, Rule: issue.Rule, Region: issue.Region}
	started, ok := hold.baselineEpisode[key]
	if !ok {
		key.Region = ""
		started, ok = hold.baselineEpisode[key]
	}
	if !ok {
		return storage.AWSIssueEpisode{}, false
	}
	episode, ok := hold.episodes[storage.AWSIssueEpisodeKey{AccountID: issue.Account, StartedAt: started.UTC()}]
	return episode, ok
}

// apply folds an issue that opens into the first-read summary when the
// episode its rule and Region were first assessed in still holds its
// issues: open, not settled and within its cap. It was there when first
// read; it goes in the summary, and nobody is alerted or paged. Any other
// opening alerts and pages as usual, under the critical cap, whatever else
// the summary holds: the decision is per rule and Region, so one Region's
// first read never quiets another, and an episode past its cap quiets
// nothing.
func (hold firstReadHold) apply(plans []*plan) {
	for _, p := range plans {
		if !p.alert || p.transition.Kind != EventOpened {
			continue
		}
		if episode, ok := hold.episodeOf(p.issue); ok && hold.folds(episode) {
			p.alert, p.firstRead = false, p.issue.State.Active()
		}
	}
}

// closeEpisodes records each open episode that is ready as sent: its
// issues were released in this pump, or it had none. Each is ready on its
// own, whatever other episodes still hold, but one whose issues another
// account's first collection still holds is not recorded as sent until
// they go: its summary has not gone out, and the first reads of its
// account that come in meanwhile still join it. A later first read opens
// a new episode. A failed write is retried on the next pump, which finds
// the episode still open and ready.
func (a *Alerter) closeEpisodes(ctx context.Context, hold firstReadHold, report Report, now time.Time) {
	for _, episode := range report.Episodes {
		if !episode.SummarySentAt.IsZero() || !hold.ready[episode.Key()] || hold.collecting && hold.holding[episode.Key()] {
			continue
		}
		episode.SummarySentAt = now
		batch := storage.AWSIssueBatch{AccountID: episode.AccountID, Episodes: []storage.AWSIssueEpisode{episode}}
		if err := a.store.WriteAWSIssues(ctx, a.scope, batch); err != nil {
			a.fail("record", fmt.Errorf("%w: %w", errAlertRecord, err), now)
			return
		}
	}
}

// unsentFirstRead reports an issue still waiting in a first-read summary
// that has not been sent.
func unsentFirstRead(issue Issue) bool {
	return issue.Alerted != nil && slices.ContainsFunc(issue.Alerted.Pending, func(entry PendingAlert) bool {
		return entry.Kind == AlertFirstRead && entry.Group == firstReadUnsent
	})
}

// alertable is an issue the alert path sends: open and critical or high.
func alertable(issue Issue) bool {
	return issue.State.Active() && issue.Severity.Rank() >= SeverityHigh.Rank()
}

// disconnectDetails are the details of a resolve that only says the
// account or Region is no longer read.
var disconnectDetails = map[string]bool{"account no longer connected": true, "Region no longer read": true}

// decide reads an issue's events in the order they were written: what its
// latest opening or regress still needs. Nil when nothing is to be
// written. An opening after a disconnect resolved an issue that was
// alerted (the account or Region was connected again) needs no alert: the
// problem never went away, the reads did.
func decide(issue Issue, events []Event) *plan {
	events = slices.Clone(events)
	sort.SliceStable(events, func(left, right int) bool { return events[left].Seq < events[right].Seq })
	last := -1
	for index, event := range events {
		if event.Kind == EventOpened || event.Kind == EventRegressed {
			last = index
		}
	}
	p := &plan{issue: issue}
	if last >= 0 {
		p.transition = events[last]
		alerted, noticed := false, false
		var summarized Severity
		for _, event := range events[last+1:] {
			if event.Kind != EventAlerted {
				continue
			}
			switch {
			case event.Detail == alertedCoverage:
				noticed = true
			case strings.HasPrefix(event.Detail, alertedFirstRead):
				_, severity, _ := strings.Cut(event.Detail, " at ")
				p.summarized = Severity(severity)
				if at := Severity(severity); at.Rank() > summarized.Rank() {
					summarized = at
				}
				if summarized == "" {
					summarized = SeverityCritical
				}
			default:
				alerted = true
			}
		}
		if !alerted && p.transition.Kind == EventOpened && alertedBeforeDisconnect(events[:last]) {
			alerted = true
		}
		switch {
		case alerted:
		case summarized != "" && unsentFirstRead(issue):
			// Its first-read summary has not gone out yet: the summary
			// shows it at the severity it has when it is sent, so a rise
			// before then is part of the first read and alerts nobody.
			p.firstRead = issue.State.Active()
		case summarized != "":
			// A first-read summary showed it; it alerts only once its
			// severity rises above what the summary showed.
			p.alert = alertable(issue) && issue.Severity.Rank() > summarized.Rank()
		case firstReadOpening(p.transition):
			p.firstRead = issue.State.Active()
		default:
			p.alert = alertable(issue)
		}
		p.coverage = alertable(issue) && issue.Confirm == CantConfirm && !noticed
		p.cause = issue.Cause == nil || issue.Cause.Checked.Before(p.transition.At)
	}
	if !p.alert && !p.coverage && !p.cause && !p.firstRead && issue.Alerted != nil && issue.Alerted.Version == issue.Version {
		return nil
	}
	return p
}

// alertedBeforeDisconnect reports whether the latest resolve in events was
// a disconnect, and the opening or regress before it was alerted.
func alertedBeforeDisconnect(events []Event) bool {
	resolve := -1
	for index, event := range events {
		if event.Kind == EventResolved {
			resolve = index
		}
	}
	if resolve < 0 || !disconnectDetails[events[resolve].Detail] {
		return false
	}
	for index := resolve - 1; index >= 0; index-- {
		switch events[index].Kind {
		case EventAlerted:
			if events[index].Detail != alertedCoverage {
				return true
			}
		case EventOpened, EventRegressed:
			return false
		}
	}
	return false
}

// findUnread names what each coverage notice is about. A notice with no
// input that is not read (only capped) is not sent.
func (a *Alerter) findUnread(ctx context.Context, plans []*plan) {
	if a.unread == nil {
		return
	}
	for _, p := range plans {
		if !p.coverage {
			continue
		}
		unread, err := a.unread(ctx, p.issue)
		if err != nil {
			a.debugf("aws issues: issue %s: inputs not read could not be listed: %v", p.issue.ID, err)
		}
		p.unread = unread
		p.coverage = len(unread) > 0
	}
}

// groupHighs batches the high alerts of this pump into one digest when
// two or more are due and, with the high alerts recorded in the last
// DigestWindow, more than DigestOver opened. A lone high alert always goes
// out on its own. The digest's group key names its alerts, so every
// attempt to send it carries the same key.
func (a *Alerter) groupHighs(list []Issue, plans []*plan, now time.Time) {
	pending := map[string]bool{}
	var highs []*plan
	for _, p := range plans {
		if p.alert && p.issue.Severity == SeverityHigh {
			pending[p.issue.ID] = true
			highs = append(highs, p)
		}
	}
	recent := 0
	for _, issue := range list {
		if !pending[issue.ID] && issue.Severity == SeverityHigh && issue.State.Active() && issue.Alerted != nil &&
			!issue.Alerted.At.IsZero() && now.Sub(issue.Alerted.At) < DigestWindow {
			recent++
		}
	}
	if len(highs) < 2 || len(highs)+recent <= DigestOver {
		return
	}
	keys := make([]string, 0, len(highs))
	for _, p := range highs {
		keys = append(keys, p.issue.ID+":"+transitionKey(p.transition))
	}
	sort.Strings(keys)
	sum := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	group := "digest:" + hex.EncodeToString(sum[:16])
	for _, p := range highs {
		p.group = group
	}
}

// groupCriticals keeps at most the page cap of this pump's critical alerts
// on their own, in account and issue order, and batches the rest into one
// critical digest that pages once.
func (a *Alerter) groupCriticals(plans []*plan) {
	limit := a.pageCap()
	if limit < 1 {
		limit = DefaultCriticalPageCap
	}
	var criticals []*plan
	for _, p := range plans {
		if p.alert && p.group == "" && p.issue.Severity == SeverityCritical {
			criticals = append(criticals, p)
		}
	}
	if len(criticals) <= limit {
		return
	}
	rest := criticals[limit:]
	keys := make([]string, 0, len(rest))
	for _, p := range rest {
		keys = append(keys, p.issue.ID+":"+transitionKey(p.transition))
	}
	sort.Strings(keys)
	sum := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	group := "critical-digest:" + hex.EncodeToString(sum[:16])
	for _, p := range rest {
		p.group = group
	}
}

// firstReadKey names an issue's place in a first-read summary, apart from
// any later alert on the same opening (a severity rise), so each is
// claimed and settled on its own.
func firstReadKey(transition Event) string {
	return "first-read:" + transitionKey(transition)
}

// transitionKey names an opening or regress: every alert about it carries
// the same key.
func transitionKey(transition Event) string {
	return string(transition.Kind) + ":" + strconv.FormatInt(transition.At.UTC().UnixNano(), 10)
}

// record writes each plan on its issue under compare-and-swap: the likely
// cause, the alerted events, and each alert as pending. It returns the
// issues as written. An issue that changed since it was read is left for
// the next pump.
func (a *Alerter) record(ctx context.Context, plans []*plan, now time.Time) []Issue {
	var out []Issue
	for _, p := range plans {
		before := p.issue
		after := before
		looked := false
		if p.cause && a.cause != nil {
			cause, err := a.cause(ctx, before)
			if err != nil {
				a.debugf("aws issues: issue %s: likely cause not looked up: %v", before.ID, err)
			} else {
				after.Cause, looked = cause, true
			}
		}
		current := before.Alerted != nil && before.Alerted.Version == before.Version
		if !p.alert && !p.coverage && !p.firstRead && !looked && current {
			// Nothing to record, and the mark is up to date.
			continue
		}
		after.Version, after.UpdatedAt = before.Version+1, now
		mark := AlertMark{Version: after.Version}
		if before.Alerted != nil {
			mark.At, mark.Noticed = before.Alerted.At, before.Alerted.Noticed
			mark.Pending = slices.Clone(before.Alerted.Pending)
		}
		var events []Event
		if p.alert {
			mark.At, mark.Noticed = now, time.Time{}
			detail := alertedOpened
			switch {
			case strings.HasPrefix(p.group, "critical-digest:"):
				detail = alertedCriticalDigest
			case p.group != "":
				detail = alertedDigest
			case p.transition.Kind == EventRegressed:
				detail = alertedRegressed
			}
			events = append(events, Event{IssueID: before.ID, At: now, Kind: EventAlerted, Actor: EvaluatorActor, Detail: detail})
			entry := PendingAlert{Kind: AlertOpened, Key: transitionKey(p.transition), Group: p.group, RecordedAt: now, NextAt: now}
			if p.transition.Kind == EventRegressed {
				entry.Kind, entry.Detail = AlertRegressed, p.transition.Detail
			}
			mark.Pending = append(mark.Pending, entry)
		}
		if p.firstRead {
			key := firstReadKey(p.transition)
			waiting := slices.ContainsFunc(mark.Pending, func(entry PendingAlert) bool { return entry.Key == key })
			// The event says when the issue joined the held summary, and at
			// what severity: an issue still waiting at the same severity
			// records nothing more, however often it is read.
			if !waiting || before.Severity != p.summarized {
				events = append(events, Event{IssueID: before.ID, At: now, Kind: EventAlerted, Actor: EvaluatorActor,
					Detail: alertedFirstRead + " at " + string(before.Severity)})
			}
			// An issue already waiting in the held summary is in it once,
			// at the severity it shows when the summary goes out.
			if !waiting {
				mark.Pending = append(mark.Pending, PendingAlert{Kind: AlertFirstRead, Key: key, Group: firstReadUnsent,
					RecordedAt: now, NextAt: now})
			}
		}
		if p.coverage {
			mark.Noticed = now
			events = append(events, Event{IssueID: before.ID, At: now, Kind: EventAlerted, Actor: EvaluatorActor, Detail: alertedCoverage})
			mark.Pending = append(mark.Pending, PendingAlert{Kind: AlertCoverage, Key: "coverage:" + strconv.FormatInt(p.transition.At.UTC().UnixNano(), 10),
				Unread: p.unread, RecordedAt: now, NextAt: now})
		}
		after.Alerted = &mark
		if err := a.write(ctx, before, after, events); err != nil {
			if !errors.Is(err, storage.ErrAWSIssueConflict) {
				a.fail("record", fmt.Errorf("%w: %w", errAlertRecord, err), now)
			}
			continue
		}
		a.failures.clear("record")
		out = append(out, after)
	}
	return out
}

func (a *Alerter) write(ctx context.Context, before, after Issue, events []Event) error {
	write, err := writeOf(Change{Issue: after, Before: &before, Events: events})
	if err != nil {
		return err
	}
	return a.store.WriteAWSIssues(ctx, a.scope, storage.AWSIssueBatch{AccountID: before.Account, Writes: []storage.AWSIssueWrite{write}})
}

// sending is one pending alert being delivered in this pump.
type sending struct {
	issue string
	key   string
	alert Alert
	err   error
}

// deliver sends every pending alert whose send is due: alone, or with the
// rest of its digest. Every first-read alert not yet in a summary goes in
// one summary, unless the summary is held. A send that succeeds takes the alert off the issue;
// one that fails is tried again after a backoff; one recorded more than
// GiveUpAfter ago is given up with one warning. A rejected issue's pending
// alerts are dropped unsent.
func (a *Alerter) deliver(ctx context.Context, byID map[string]Issue, holds func(Issue, PendingAlert) bool, partial map[string][]string, now time.Time) error {
	var names map[string]string
	var due []*sending
	dropped := map[string]bool{}
	gaveUp := 0
	var gaveUpError string
	ids := make([]string, 0, len(byID))
	for id, issue := range byID {
		if issue.Alerted != nil && len(issue.Alerted.Pending) > 0 {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		issue := byID[id]
		if issue.State == StateRejected {
			dropped[id] = true
			continue
		}
		for _, entry := range issue.Alerted.Pending {
			switch {
			case now.Sub(entry.RecordedAt) >= GiveUpAfter:
				dropped[id] = true
				gaveUp++
				gaveUpError = cmpOr(entry.LastError, gaveUpError)
			case entry.Kind == AlertFirstRead && entry.Group == firstReadUnsent && holds(issue, entry):
			case !entry.NextAt.After(now):
				if names == nil && a.names != nil {
					names = a.names(ctx)
				}
				alert := Alert{Kind: entry.Kind, Issue: issue, Detail: entry.Detail, Key: entry.Key, AccountName: names[issue.Account],
					Unread: entry.Unread, Group: entry.Group}
				if entry.Kind == AlertFirstRead {
					alert.Partial = partial[issue.Account]
				}
				due = append(due, &sending{issue: id, key: entry.Key, alert: alert})
			}
		}
	}
	summarize(due)
	due = a.claim(ctx, byID, due, now)
	var firstErr error
	groups := map[string][]*sending{}
	var order []string
	for _, item := range due {
		if item.alert.Group == "" {
			item.err = a.sink.Send(ctx, item.alert)
			firstErr = cmp.Or(firstErr, item.err)
			continue
		}
		if _, ok := groups[item.alert.Group]; !ok {
			order = append(order, item.alert.Group)
		}
		groups[item.alert.Group] = append(groups[item.alert.Group], item)
	}
	for _, group := range order {
		members := groups[group]
		alerts := make([]Alert, 0, len(members))
		for _, item := range members {
			alerts = append(alerts, item.alert)
		}
		sort.Slice(alerts, func(left, right int) bool { return alerts[left].Issue.ID < alerts[right].Issue.ID })
		send := a.sink.SendDigest
		if alerts[0].Kind == AlertFirstRead {
			send = a.sink.SendFirstRead
		}
		err := send(ctx, alerts)
		firstErr = cmp.Or(firstErr, err)
		for _, item := range members {
			item.err = err
		}
	}
	outcomes := map[string]map[string]error{}
	for _, item := range due {
		if outcomes[item.issue] == nil {
			outcomes[item.issue] = map[string]error{}
		}
		outcomes[item.issue][item.key] = item.err
	}
	for _, id := range ids {
		if outcomes[id] == nil && !dropped[id] {
			continue
		}
		a.settle(ctx, byID[id], outcomes[id], now)
	}
	if gaveUp > 0 {
		a.logf("aws issues: %d issue alerts given up after %s of failed sends (last error: %s); they will not be sent; check the alert channel settings and that their hosts are reachable",
			gaveUp, GiveUpAfter, cmpOr(gaveUpError, "unknown"))
	}
	if firstErr != nil {
		a.fail("send", fmt.Errorf("%w: %w", errAlertSend, firstErr), now)
		return firstErr
	}
	if len(due) > 0 {
		a.failures.clear("send")
	}
	return nil
}

// summarize puts every due first-read alert not yet in a summary in one
// summary, whose group key names its issues: every account whose first
// read finished in the window goes out in one message.
func summarize(due []*sending) {
	var keys []string
	for _, item := range due {
		if item.alert.Kind == AlertFirstRead && item.alert.Group == firstReadUnsent {
			keys = append(keys, item.issue+":"+item.key)
		}
	}
	if len(keys) == 0 {
		return
	}
	sort.Strings(keys)
	sum := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	group := firstReadUnsent + ":" + hex.EncodeToString(sum[:16])
	for _, item := range due {
		if item.alert.Kind == AlertFirstRead && item.alert.Group == firstReadUnsent {
			item.alert.Group = group
		}
	}
}

// claim takes the due alerts of each issue for this pump before any is
// sent: it moves their next try a RetryAfter ahead under
// compare-and-swap, and stores the summary a first-read alert went into,
// so a retry sends the same summary under the same key. Only the writer that wins sends, so two pumps that
// see the same pending alert never both send it; a crash after the claim
// leaves it pending for the next try.
func (a *Alerter) claim(ctx context.Context, byID map[string]Issue, due []*sending, now time.Time) []*sending {
	keys := map[string]map[string]string{}
	for _, item := range due {
		if keys[item.issue] == nil {
			keys[item.issue] = map[string]string{}
		}
		keys[item.issue][item.key] = item.alert.Group
	}
	won := map[string]bool{}
	for id, claimed := range keys {
		before := byID[id]
		after := before
		mark := *before.Alerted
		mark.Pending = slices.Clone(before.Alerted.Pending)
		for index := range mark.Pending {
			if group, ok := claimed[mark.Pending[index].Key]; ok {
				mark.Pending[index].NextAt, mark.Pending[index].Group = now.Add(RetryAfter), group
			}
		}
		after.Version, after.UpdatedAt = before.Version+1, now
		mark.Version = after.Version
		after.Alerted = &mark
		err := a.write(ctx, before, after, nil)
		if err != nil {
			if !errors.Is(err, storage.ErrAWSIssueConflict) {
				a.fail("record", fmt.Errorf("%w: %w", errAlertRecord, err), now)
			}
			continue
		}
		won[id] = true
		byID[id] = after
	}
	out := due[:0]
	for _, item := range due {
		if won[item.issue] {
			item.alert.Issue = byID[item.issue]
			out = append(out, item)
		}
	}
	return out
}

// settle writes the outcome of this pump's sends on an issue: delivered
// and given-up alerts leave it, a given-up one with an alert_given_up
// event in the same write, failed ones wait longer. A write that
// loses to another writer reads the issue again and applies the outcome
// to it, by key; if it keeps losing, the alerts stay pending and the
// alert path drops the repeat by its key.
func (a *Alerter) settle(ctx context.Context, issue Issue, outcomes map[string]error, now time.Time) {
	for range maxActionRetries {
		after := issue
		mark := *issue.Alerted
		mark.Pending = nil
		var events []Event
		for _, entry := range issue.Alerted.Pending {
			err, sent := outcomes[entry.Key]
			switch {
			case issue.State == StateRejected:
				continue
			case now.Sub(entry.RecordedAt) >= GiveUpAfter:
				// Given up: the issue says so in the same write that drops
				// the alert, so its events never claim it was sent.
				events = append(events, Event{IssueID: issue.ID, At: now, Kind: EventAlertGivenUp, Actor: EvaluatorActor, Detail: givenUpDetail(entry)})
				continue
			case sent && err == nil:
				continue
			case sent:
				entry.Attempts++
				entry.NextAt = now.Add(retryDelay(entry.Attempts))
				entry.LastError = cutText(utils.RedactSecrets(utils.SafeErrorText(err)), 256)
			}
			mark.Pending = append(mark.Pending, entry)
		}
		after.Version, after.UpdatedAt = issue.Version+1, now
		mark.Version = after.Version
		after.Alerted = &mark
		err := a.write(ctx, issue, after, events)
		if err == nil {
			return
		}
		if !errors.Is(err, storage.ErrAWSIssueConflict) {
			a.fail("record", fmt.Errorf("%w: %w", errAlertRecord, err), now)
			return
		}
		records, err := a.store.AWSIssues(ctx, a.scope, storage.AWSIssueQuery{IDs: []string{issue.ID}})
		if err != nil || len(records) != 1 {
			return
		}
		if issue, err = FromRecord(records[0]); err != nil || issue.Alerted == nil {
			return
		}
	}
}

// givenUpDetail says which alert was given up, after how many failed
// sends, and the last channel error, redacted.
func givenUpDetail(entry PendingAlert) string {
	detail := fmt.Sprintf("%s alert not sent: given up after %.0f hours and %d failed sends", entry.Kind, GiveUpAfter.Hours(), entry.Attempts)
	if entry.LastError != "" {
		detail += "; last error: " + cutText(utils.RedactSecrets(entry.LastError), 512)
	}
	return detail
}

// retryDelay is how long to wait after the given number of failed sends.
func retryDelay(attempts int) time.Duration {
	delay := RetryAfter
	for range attempts - 1 {
		if delay >= RetryAtMost {
			break
		}
		delay *= 2
	}
	return min(delay, RetryAtMost)
}

// cutText bounds text to limit bytes on a rune boundary.
func cutText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

func (a *Alerter) list(ctx context.Context) ([]Issue, error) {
	records, err := a.store.AWSIssues(ctx, a.scope, storage.AWSIssueQuery{})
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
	sortIssues(out)
	return out, nil
}

// Alert failure classes.
var (
	errAlertRead   = errors.New("issues could not be read")
	errAlertRecord = errors.New("alerts could not be recorded")
	errAlertSend   = errors.New("alerts could not be sent")
)

// fail logs an alert failure when it starts or its cause changes, then at
// most once per failureLogEvery while it continues.
func (a *Alerter) fail(key string, err error, now time.Time) {
	cause, line := alertFailureLine(err)
	a.failures.report(a.logf, "alerts "+key, cause, now, line)
}

// alertFailureLine is the default-level line for an alert failure: what
// failed, why, and what to check.
func alertFailureLine(err error) (string, string) {
	text := utils.RedactSecrets(utils.SafeErrorText(err))
	if errors.Is(err, errAlertSend) {
		return "alert channels failed", "aws issues: issue alerts not delivered (alert channels failed): " + text +
			"; each is sent again with a growing wait for 24 h; check the alert channel settings and that their hosts are reachable"
	}
	return "issue storage unavailable", "aws issues: issue alerts not recorded (issue storage unavailable): " + text +
		"; they are sent after the next evaluation; check the database connection"
}

// UnreadOf names the inputs of an issue's rule that are not read now, in
// the issue's Region (or the account, for an account-wide issue), with
// the gap that says why and the IAM actions that fix a denial.
func UnreadOf(view View, rule Rule, region string) []Unread {
	var out []Unread
	gaps := view.Gaps()
	for _, input := range rule.Inputs() {
		if view.ReadIn(input.Service, region) != ReadNotRead {
			continue
		}
		unread := Unread{Source: input.Service}
		for _, gap := range gaps {
			if gap.Service != input.Service || region != "" && gap.Region != region && gap.Region != model.GlobalRegion {
				continue
			}
			if gap.Outcome() != model.OutcomeNotRead {
				continue
			}
			unread.Operation, unread.Reason, unread.LastGoodAt = gap.Operation, gap.Reason, gap.LastGoodAt.UTC()
			break
		}
		if unread.Reason == model.GapDenied {
			unread.Fix = catalog.FixFor(unread.Source, unread.Operation)
		}
		out = append(out, unread)
	}
	return out
}

// NewUnreadFinder names an issue's inputs that are not read from the same
// views and rules the evaluator reads.
func NewUnreadFinder(source Source, rules *Registry) UnreadFinder {
	if rules == nil {
		rules = Default
	}
	return func(ctx context.Context, issue Issue) ([]Unread, error) {
		rule, ok := rules.Lookup(issue.Rule)
		if !ok {
			return nil, ErrUnknownRule
		}
		view, err := source.View(ctx, issue.Account)
		if err != nil {
			return nil, err
		}
		return UnreadOf(view, rule, issue.Region), nil
	}
}

// AlertWhere is the alert's "where" line: account, Region, owner and
// since.
func AlertWhere(alert Alert) string {
	issue := alert.Issue
	parts := []string{cmpOr(alert.AccountName, issue.Account)}
	if issue.Region != "" {
		parts = append(parts, issue.Region)
	}
	if owner := OwnerLabel(issue.Owner); owner != "" {
		parts = append(parts, owner)
	}
	if issue.SinceKnown && !issue.Since.IsZero() {
		parts = append(parts, "since "+issue.Since.UTC().Format("2006-01-02 15:04 UTC"))
	} else {
		parts = append(parts, "existed when first read")
	}
	return strings.Join(parts, " · ")
}

// insightOwnerSep joins an EKS cluster's ARN and an insight ID in the
// owner key of an insight issue.
const insightOwnerSep = storage.AWSIssueInsightOwnerSep

// OwnerResource is the resource an owner key is on: the cluster for an EKS
// insight, whose key is the cluster's ARN and the insight's ID; the owner
// itself otherwise.
func OwnerResource(owner string) string {
	if cluster, _, ok := strings.Cut(owner, insightOwnerSep); ok && strings.HasPrefix(cluster, "arn:") {
		return cluster
	}
	return owner
}

// QuotaLabel names a service quota owner ("quota L-F678F1CE"): its key is a
// Service Quotas ARN of the account, the Region and the quota code, and the
// account and Region are shown beside it.
func QuotaLabel(owner string) (string, bool) {
	parts := strings.SplitN(owner, ":", 6)
	if len(parts) < 6 || parts[0] != "arn" || parts[2] != "servicequotas" {
		return "", false
	}
	_, code, ok := strings.Cut(parts[5], "/")
	if !ok || code == "" {
		return "", false
	}
	return "quota " + code, true
}

// BucketLabel names an S3 bucket owner ("bucket <name>"). A bucket's ARN
// (arn:<partition>:s3:::<name>) holds no Region, account or type: the
// resource part is the name itself, kept whole, so a name holding "/",
// "//" or ":" is quoted exactly.
func BucketLabel(owner string) (string, bool) {
	parts := strings.SplitN(owner, ":", 6)
	if len(parts) < 6 || parts[0] != "arn" || parts[2] != "s3" || parts[3] != "" || parts[4] != "" || parts[5] == "" {
		return "", false
	}
	return "bucket " + parts[5], true
}

// OwnerLabel names an owner the way the pages do: the resource type and
// name of an ARN ("cluster ci-eks"), a bucket by its whole name, the
// cluster of an EKS insight, the code of a service quota, or the key
// itself.
func OwnerLabel(owner string) string {
	owner = OwnerResource(owner)
	if label, ok := QuotaLabel(owner); ok {
		return label
	}
	if label, ok := BucketLabel(owner); ok {
		return label
	}
	if !strings.HasPrefix(owner, "arn:") {
		return owner
	}
	parts := strings.SplitN(owner, ":", 6)
	if len(parts) < 6 {
		return owner
	}
	resource := parts[5]
	if kind, name, found := strings.Cut(resource, "/"); found {
		return kind + " " + name
	}
	if kind, name, found := strings.Cut(resource, ":"); found {
		return kind + " " + name
	}
	return resource
}

// EvidenceWord is how an evidence status reads on an alert and the
// report.
func EvidenceWord(status EvidenceStatus) string {
	switch status {
	case EvidenceProven:
		return "Proven"
	case EvidenceAssumed:
		return "Assumed"
	case EvidenceNotRead:
		return "Not read"
	}
	return "Assumed"
}

// UnreadWords say why a source is not read and what fixes it, for a
// coverage notice. Only a denied base read reads as a permission removed,
// to be added back: an optional read whose setting is off or whose
// optional permission was never granted gives the catalog's cause and fix.
// fix is empty when there is nothing for the user to do.
func UnreadWords(unread Unread) (cause, fix string) {
	if optional, ok := catalog.OptionalReadFor(unread.Source, unread.Operation); ok && (unread.Reason == model.GapDenied || unread.Reason == model.GapOptionalOff) {
		return optional.Cause, "To fix: " + optional.Fix
	}
	cause = ReasonWords(unread.Reason)
	if unread.Reason == model.GapDenied && len(unread.Fix) > 0 {
		fix = "Add " + strings.Join(unread.Fix, ", ") + " back to the Versus read role"
	}
	return cause, fix
}

// ReasonWords say why a source is not read, for a coverage notice.
func ReasonWords(reason model.GapReason) string {
	switch reason {
	case model.GapDenied:
		return "permission removed"
	case model.GapThrottled:
		return "AWS throttled the reads"
	case model.GapNotOnPlan:
		return "not on the account's support plan"
	case model.GapOptionalOff:
		return "optional data off"
	case "":
		return "not read"
	}
	return strings.ReplaceAll(string(reason), "_", " ")
}

func cmpOr(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
