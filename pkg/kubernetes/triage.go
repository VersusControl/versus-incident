package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	kubebreaks "github.com/VersusControl/versus-incident/pkg/kubernetes/breaks"
	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

type SyncStatus struct {
	State      string  `json:"state"`
	AgeSeconds float64 `json:"age_s"`
	Partial    bool    `json:"partial"`
	// Progress is present only during a cluster's first sync.
	Progress *SyncProgress `json:"progress,omitempty"`
	// Pending lists resource IDs this view needs that are still loading after
	// the core generation; PendingKinds counts all resource types still loading.
	Pending      []string `json:"pending,omitempty"`
	PendingKinds int      `json:"pending_kinds,omitempty"`
}

type IssueOptions struct {
	unpaged     bool
	captureOnly bool
	// itemsOnly reads stored issues without their totals; Totals and Broken
	// of the page are then not filled. For lookups by root only.
	itemsOnly      bool
	Since, Until   time.Time
	Namespace      string
	Severity       string
	Kind           string
	Limit          int
	Cursor         string
	Broken         bool
	IncludeChanges bool
	// IncludeCurrentTotals asks a live answer for CurrentTotals.
	IncludeCurrentTotals bool
	RootUID              string
	Context              string
	OccurrenceID         string
	Center               time.Time
	targetObject         *ObjectRef
	// stages, when set, times the read's stages for the debug log.
	stages *stageTimes
	// readsHistory marks an answer that reads saved history (its open
	// occurrences) and is stamped with the history generation.
	readsHistory bool
}

type Issue struct {
	OccurrenceID  string                    `json:"occurrence_id,omitempty"`
	State         string                    `json:"state,omitempty"`
	ClosedAt      *time.Time                `json:"closed_at,omitempty"`
	Root          ObjectRef                 `json:"root"`
	Rule          string                    `json:"rule"`
	Severity      string                    `json:"severity"`
	Count         int                       `json:"count"`
	Examples      []ObjectRef               `json:"examples,omitempty"`
	FirstSeen     time.Time                 `json:"first_seen,omitempty"`
	LastSeen      time.Time                 `json:"last_seen,omitempty"`
	Broken        bool                      `json:"broken,omitempty"`
	Of            int                       `json:"of,omitempty"`
	BrokeAt       *time.Time                `json:"broke_at,omitempty"`
	BrokeAtSource string                    `json:"broke_at_source,omitempty"`
	Evidence      *kubebreaks.Evidence      `json:"evidence,omitempty"`
	Changes       []kubebreaks.LinkedChange `json:"changes,omitempty"`
	MoreChanges   int                       `json:"more_changes,omitempty"`
	History       string                    `json:"history,omitempty"`
	Gaps          []kubechanges.Gap         `json:"gaps,omitempty"`
	Rebuilt       []string                  `json:"rebuilt,omitempty"`
	Untracked     []string                  `json:"untracked,omitempty"`
	Partial       bool                      `json:"partial,omitempty"`
	// ChangesPartial reports that the history read for this issue's changes
	// failed or ran out of time, so its changes may be missing; the issue
	// itself is still current.
	ChangesPartial bool `json:"changes_partial,omitempty"`
	// HistoryTruncated reports that the changes around this break exceeded the
	// bounded history read, so some earlier changes were not loaded.
	HistoryTruncated bool `json:"history_truncated,omitempty"`
	// Pending lists resource IDs whose evidence is still loading; History
	// and Changes may fill in once they are listed.
	Pending []string `json:"pending,omitempty"`
}

type BrokenTotals struct {
	Total      int            `json:"total"`
	BySeverity map[string]int `json:"by_severity"`
}

type IssuePage struct {
	Authority          string                `json:"authority,omitempty"`
	CountCapped        bool                  `json:"count_capped,omitempty"`
	SelectedOccurrence *Issue                `json:"selected_occurrence,omitempty"`
	SelectionStatus    string                `json:"selection_status,omitempty"`
	RootContext        *PersistedRootContext `json:"root_context,omitempty"`
	Items              []Issue               `json:"items"`
	Totals             map[string]int        `json:"totals"`
	// CurrentTotals counts every current issue by severity, broken or not,
	// in the namespaces this read may see. It is present only on a live
	// answer that asked for it (include=current_totals).
	CurrentTotals map[string]int   `json:"current_totals,omitempty"`
	Truncated     bool             `json:"truncated"`
	Next          string           `json:"next,omitempty"`
	Partial       []PartialFailure `json:"partial_failures,omitempty"`
	Sync          SyncStatus       `json:"sync"`
	Broken        BrokenTotals     `json:"broken"`
	// Total and Limit size the pager: Total counts every item the filters
	// match, and a non-zero Limit marks Total as present, except on a page
	// with CountUnknown: a saved-history cursor page is not recounted, so it
	// carries no Total, Totals or Broken and the client keeps the first page's.
	Total        int  `json:"total,omitempty"`
	Limit        int  `json:"limit,omitempty"`
	CountUnknown bool `json:"count_unknown,omitempty"`

	// Capture is present on pages served from saved history.
	Capture *CaptureStatus `json:"capture,omitempty"`
	// CapturedAt is when the inventory the page's issues were judged from was
	// observed. It is present on a first page answered from the issue set
	// kept for that inventory, so lists answered from one set show one time.
	CapturedAt *time.Time `json:"captured_at,omitempty"`
	// Revision and EvidenceSequence are the history generation the page's
	// changes and saved occurrences were read at: the pair the commit
	// stream's committed event carries. Zero when no history was read.
	Revision         uint64 `json:"revision,omitempty"`
	EvidenceSequence uint64 `json:"evidence_sequence,omitempty"`
	// resume mints cursors inside the page for callers that show fewer rows.
	resume snapshotResume
	// source names how the issues were found, for the debug log.
	source string
	// history is the checkpoint the page's history reads were made under, so
	// the occurrence lookup of the same read shares it.
	history *historyView
	// historyDown is set when the history store was slow or unavailable for
	// this answer's checkpoint read; its later history reads are skipped.
	historyDown error
}

// MarshalJSON leaves the totals out of a page that was not counted, so a
// client never reads zero totals over a list of occurrences.
func (page IssuePage) MarshalJSON() ([]byte, error) {
	type plain IssuePage
	if !page.CountUnknown {
		return json.Marshal(plain(page))
	}
	return json.Marshal(struct {
		plain
		Totals map[string]int `json:"totals,omitempty"`
		Broken *BrokenTotals  `json:"broken,omitempty"`
	}{plain: plain(page)})
}

// ResumeAfter returns the cursor that continues this list after the first
// shown rows of this page, for a caller that showed fewer rows than the page
// holds. It is empty when the page cannot be resumed that way.
func (page IssuePage) ResumeAfter(shown int) string { return page.resume.after(shown) }

// PersistedRootContext describes captured identity, not a live graph lookup.
type PersistedRootContext struct {
	Root       ObjectRef `json:"root"`
	Occurrence Issue     `json:"occurrence"`
	Retained   bool      `json:"retained"`
}

type TopOptions struct {
	Kind      string
	Namespace string
	Sort      string
	Limit     int
}

type TopItem struct {
	ResourceUsage
	RequestCPU    string     `json:"request_cpu,omitempty"`
	RequestMemory string     `json:"request_memory,omitempty"`
	Owner         *ObjectRef `json:"owner,omitempty"`
}

type TopPage struct {
	Items        []TopItem        `json:"items"`
	Total        int              `json:"total"`
	Truncated    bool             `json:"truncated"`
	Availability string           `json:"availability"`
	Fresh        bool             `json:"fresh"`
	Partial      []PartialFailure `json:"partial_failures,omitempty"`
	Sync         SyncStatus       `json:"sync"`
	// Metrics is the same one-word Metrics API state the usage answer carries.
	Metrics string `json:"metrics"`
}

// Issues returns bounded findings from projected cluster resources.
func (service *Service) Issues(ctx context.Context, options IssueOptions) (IssuePage, error) {
	if options.Context != "" {
		if options.Context != "persisted" || options.RootUID == "" || !safeSegment(options.RootUID) || options.Namespace != "" && !safeSegment(options.Namespace) || !options.Since.IsZero() || !options.Until.IsZero() || options.Cursor != "" || options.Kind != "" || options.Severity != "" || options.Broken {
			return IssuePage{}, ErrInvalidArguments
		}
		if options.OccurrenceID != "" && (!safeSegment(options.OccurrenceID) || len(options.OccurrenceID) > 253) || !options.Center.IsZero() && (options.Center.Before(time.Unix(1, 0)) || options.Center.After(time.Now())) {
			return IssuePage{}, ErrInvalidArguments
		}
		if err := service.authorizeStoredRead(ctx); err != nil {
			return IssuePage{}, err
		}
		return service.persistedRootContext(ctx, options)
	}
	if options.OccurrenceID != "" || !options.Center.IsZero() {
		return IssuePage{}, ErrInvalidArguments
	}
	currentCursor := options.Cursor != "" && isSnapshotCursor(options.Cursor)
	if !options.Since.IsZero() || !options.Until.IsZero() || options.Cursor != "" && !currentCursor {
		if options.Severity != "" && options.Severity != "critical" && options.Severity != "warning" && options.Severity != "info" {
			return IssuePage{}, ErrInvalidArguments
		}
		if options.Namespace != "" && !safeSegment(options.Namespace) || options.Kind != "" && !safeSegment(options.Kind) || options.RootUID != "" && !safeSegment(options.RootUID) {
			return IssuePage{}, ErrInvalidArguments
		}
		if options.Until.IsZero() && options.Cursor == "" {
			options.Until = time.Now().UTC()
		}
		if options.Since.IsZero() && options.Cursor == "" || !options.Since.IsZero() && !options.Until.IsZero() && options.Since.After(options.Until) {
			return IssuePage{}, ErrInvalidArguments
		}
		if err := service.authorizeStoredRead(ctx); err != nil {
			return IssuePage{}, err
		}
		return service.historicalIssues(ctx, options)
	}
	options.stages = startStages()
	options.readsHistory = service.evidenceStore() != nil
	page, err := service.issuesSnapshot(ctx, options)
	if err == nil && !options.captureOnly {
		if err = service.pinOpenOccurrences(ctx, &page); err != nil {
			if !service.historyOffForNamespaceAccess(ctx, err) {
				return IssuePage{}, err
			}
			// No history is kept for an identity that reads only inside
			// namespaces, so there is no saved occurrence to pin; the live
			// issues stand on their own.
			err = nil
		}
		options.stages.mark("occurrences")
		logging.Debugf("kubernetes: cluster %q issues answered source=%s broken=%t limit=%d items=%d total=%d %s", service.scope.ClusterID, page.source, options.Broken, normalizePageLimit(options.Limit), len(page.Items), page.Total, options.stages)
	}
	return page, err
}

// pinOpenOccurrences makes live broken items carry the identity and break time
// of their persisted open occurrence, so a selection built from the live list
// keeps resolving after the live condition time moves.
//
// A history store that is slow or unavailable does not fail the page: the
// live items stay, unpinned and marked partial, and the page carries one
// historical_evidence_unavailable entry. After the first such lookup the rest
// are skipped, so many slow roots cost about one lookup timeout. A caller whose
// own context ended still gets that error, and authority denials keep failing
// the page for the caller to decide.
func (service *Service) pinOpenOccurrences(ctx context.Context, page *IssuePage) error {
	if service.evidenceStore() == nil {
		return nil
	}
	need := map[string][]int{}
	for position, issue := range page.Items {
		if issue.Broken && issue.Root.UID != "" {
			need[issue.Root.UID] = append(need[issue.Root.UID], position)
		}
	}
	reported, storeDown := false, false
	// unreadable and beyondLimit count the live items left without their
	// saved occurrence, by why the stored page was incomplete. unread counts
	// those whose occurrence is shown under a kind the connector never reads.
	unreadable, beyondLimit := 0, 0
	unread := map[string]int{}
	markPartial := func() {
		page.Sync.Partial = true
		if !reported {
			reported = true
			page.Partial = append(page.Partial, PartialFailure{ResourceID: "kubernetes.history", Class: "historical_evidence_unavailable"})
		}
	}
	// Unavailable history cannot authorize a live condition time as an
	// occurrence selector. Only a decoded open record can.
	unpin := func(positions []int) {
		for _, position := range positions {
			live := &page.Items[position]
			live.OccurrenceID, live.BrokeAt, live.BrokeAtSource = "", nil, ""
			live.Partial = true
		}
	}
	// Every root is looked up in one history read, each as its own read of
	// the last window would answer it.
	roots := make([]string, 0, len(need))
	for rootUID := range need {
		roots = append(roots, rootUID)
	}
	sort.Strings(roots)
	subjects := make([]storage.EvidenceSubject, len(roots))
	for i, rootUID := range roots {
		subjects[i] = storage.EvidenceSubject{RootUID: rootUID, Namespace: page.Items[need[rootUID][0]].Root.Namespace}
	}
	var pages []IssuePage
	var failures []error
	var readErr error
	// outOfTime is set when the lookup's own bound ran out before the read
	// finished. That says nothing about the store: the time may have gone to
	// waiting for a connection in this process.
	outOfTime := false
	if len(roots) > 0 {
		lookup, stop := context.WithTimeout(ctx, openOccurrenceLookupTimeout)
		now := time.Now().UTC()
		// The lookup is kept for the checkpoint it was read under: while the
		// stored history and its authority are unchanged, the next read of
		// the same roots in the same minute costs one checkpoint read. The
		// page's change reads share that checkpoint read.
		view := page.history
		if view == nil && page.historyDown != nil {
			// The store did not answer this answer's checkpoint read: the
			// live issues stand without saved occurrences, with no second wait.
			readErr, outOfTime = page.historyDown, true
		} else if view == nil {
			if read, err := service.readHistoryView(lookup); err == nil {
				view = &read
				// Read after the inventory: used for the lookup, never as
				// the answer's stamp.
				page.history = view
			}
		}
		key, stamp := "", ""
		if view != nil {
			parts := []string{"open_occurrences", now.Truncate(time.Minute).Format(time.RFC3339)}
			for _, subject := range subjects {
				parts = append(parts, subject.Namespace+"/"+subject.RootUID)
			}
			key, stamp = service.historyAnswerKey(parts...), view.stamp
		}
		if readErr != nil {
			// Answered above without a read.
		} else if kept, found := service.historyAnswers().find(key, stamp); found {
			pages, failures = kept.([]IssuePage), make([]error, len(roots))
		} else {
			pages, failures, readErr = service.historicalOpenIssues(lookup, subjects, now.Add(-breaklogs.Retention), now, 100)
			complete := readErr == nil
			for _, failure := range failures {
				complete = complete && failure == nil
			}
			if complete {
				service.historyAnswers().keep(key, stamp, pages)
			}
		}
		outOfTime = outOfTime || errors.Is(lookup.Err(), context.DeadlineExceeded)
		stop()
	}
	for index, rootUID := range roots {
		positions := need[rootUID]
		if err := ctx.Err(); err != nil {
			return err
		}
		if storeDown {
			unpin(positions)
			continue
		}
		err := readErr
		var stored IssuePage
		if err == nil {
			stored, err = pages[index], failures[index]
		}
		if err != nil {
			if callerErr := ctx.Err(); callerErr != nil {
				return callerErr
			}
			if historyNotYetEstablished(err) {
				// No collection has been saved for this root's namespace yet,
				// so no saved occurrence exists to pin: the live issues stand
				// unpinned, and a live condition time is never offered as an
				// occurrence selector. On a first start no history exists at
				// all and the answer is complete as it is. Where other
				// history is already saved, the answer says it is missing
				// some, as any other incomplete lookup does.
				if page.history != nil {
					markPartial()
				}
				unpin(positions)
				continue
			}
			ranOut := outOfTime && (errors.Is(err, context.DeadlineExceeded) || occurrenceLookupUnavailable(err))
			if !ranOut && !occurrenceLookupUnavailable(err) {
				return err
			}
			storeDown = true
			if ranOut {
				// The live issues stand without their saved occurrences for
				// this page; only a fault the store reported is a warning.
				logging.Debugf("kubernetes: cluster %q occurrence lookup ran out of time after %s; live issues listed without their saved occurrences", service.scope.ClusterID, openOccurrenceLookupTimeout)
			} else {
				service.logOccurrenceLookupUnavailable()
			}
			markPartial()
			unpin(positions)
			continue
		}
		// The root's stored page may be incomplete for reasons that have
		// nothing to do with the live rule: an occurrence of another rule
		// the reader may not see, or more occurrences than one lookup reads.
		// A decoded open occurrence of the live rule still pins it; only a
		// live item whose occurrence was not found in an incomplete page is
		// unpinned and makes the answer partial.
		incomplete := stored.Sync.Partial || stored.Next != ""
		for _, position := range positions {
			live := &page.Items[position]
			found := false
			for _, item := range stored.Items {
				if item.Rule == live.Rule && item.Broken && item.ClosedAt == nil && item.BrokeAt != nil && item.OccurrenceID != "" {
					at := *item.BrokeAt
					live.OccurrenceID, live.BrokeAt = item.OccurrenceID, &at
					if item.BrokeAtSource != "" {
						live.BrokeAtSource = item.BrokeAtSource
					}
					found = true
					break
				}
			}
			if !found && incomplete && !readsKind(issueAuthorizationKind(*live)) {
				// The occurrence is saved under a kind the connector never
				// lists, a custom resource that owns a Job for example, so no
				// credential can ever prove it readable. That is a limit of
				// this row, not a failed history read: the row stays listed
				// without its saved occurrence and names the kind it cannot
				// track, and the answer and its counts stay complete.
				kind := issueAuthorizationKind(*live)
				unpin([]int{position})
				if !containsString(live.Untracked, kind) {
					live.Untracked = append(live.Untracked, kind)
					sort.Strings(live.Untracked)
				}
				unread[kind]++
				continue
			}
			if !found && incomplete {
				markPartial()
				unpin([]int{position})
				if stored.Sync.Partial {
					unreadable++
				} else {
					beyondLimit++
				}
			}
		}
	}
	if len(need) > 0 && !storeDown {
		problems().Clear(problemKey(service.scope.OrgID, service.scope.ClusterID, "issue_occurrence_lookup"), "kubernetes: cluster %q saved occurrence lookups answer again", service.scope.ClusterID)
		service.logOccurrencesIncomplete(unreadable, beyondLimit)
		service.logOccurrencesOfUnreadKinds(unread)
	}
	return nil
}

// logOccurrencesOfUnreadKinds notes, at debug and throttled, the live broken
// issues listed without their saved occurrence because they are saved under a
// kind the connector does not read. Nothing is wrong and nothing can be
// granted to change it, so it never reaches the default log.
func (service *Service) logOccurrencesOfUnreadKinds(unread map[string]int) {
	key := problemKey(service.scope.OrgID, service.scope.ClusterID, "issue_occurrence_unread_kind")
	if len(unread) == 0 {
		problems().Clear(key, "kubernetes: cluster %q lists no broken issue of an unread owner kind", service.scope.ClusterID)
		return
	}
	kinds, total := make([]string, 0, len(unread)), 0
	for kind, count := range unread {
		kinds = append(kinds, kind)
		total += count
	}
	sort.Strings(kinds)
	// A kind comes from an owner reference anyone who can create a Job
	// writes, so each is quoted to keep it on this one line.
	for position, kind := range kinds {
		kinds[position] = strconv.Quote(kind)
	}
	problems().Fail(slog.LevelDebug, key, "owner kind not read", "kubernetes: cluster %q lists %d broken issues without their saved occurrence (owner kind not read): their owners are of kinds the connector does not read (%s); the rows are marked partial and untracked, the answer stays complete", service.scope.ClusterID, total, strings.Join(kinds, ", "))
}

// logOccurrencesIncomplete warns, throttled, when live broken issues are
// listed without their saved occurrence because the stored history of their
// root could not be read whole, naming why and what to check, and clears the
// warning once every lookup is whole again.
func (service *Service) logOccurrencesIncomplete(unreadable, beyondLimit int) {
	key := problemKey(service.scope.OrgID, service.scope.ClusterID, "issue_occurrence_incomplete")
	switch {
	case unreadable > 0:
		problems().Fail(slog.LevelWarn, key, "history not authorized", "kubernetes: cluster %q lists %d broken issues without their saved occurrence (history not authorized): some saved records of these resources are of a kind or namespace the connector has not proved it may read; check that the connector identity can list the kinds these issues are about, and that the last capture read them", service.scope.ClusterID, unreadable)
	case beyondLimit > 0:
		problems().Fail(slog.LevelWarn, key, "history too long", "kubernetes: cluster %q lists %d broken issues without their saved occurrence (history too long): these resources have more saved occurrences in the retention window than one lookup reads; check for resources that break and recover repeatedly", service.scope.ClusterID, beyondLimit)
	default:
		problems().Clear(key, "kubernetes: cluster %q saved occurrences are complete again", service.scope.ClusterID)
	}
}

// occurrenceLookupUnavailable reports whether a failed open-occurrence lookup
// means the history store could not answer in time (slow, unreachable, or
// converting its read models), the same store failures issue alerts pause on.
// An authority denial or an unestablished history is not an availability
// failure and keeps failing the lookup.
func occurrenceLookupUnavailable(err error) bool {
	if errors.Is(err, errHistoryAuthority) || errors.Is(err, errHistoryNotEstablished) || errors.Is(err, errHistoryMismatch) || errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthorized) {
		return false
	}
	return isHistoryStoreError(err)
}

// historyNotYetEstablished reports whether a history read failed only because
// no authorized collection has been saved yet: a state every new install passes
// through on its first start, not a store failure and not a denial. A recorded
// denial, a mismatched occurrence or a refused credential is never read as
// this state.
func historyNotYetEstablished(err error) bool {
	if errors.Is(err, errHistoryAuthority) || errors.Is(err, errHistoryMismatch) || errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthorized) {
		return false
	}
	return errors.Is(err, errHistoryNotEstablished)
}

// logOccurrenceLookupUnavailable warns, at most once per throttle window, that
// live issues are listed without their saved occurrences. A slow, unreachable
// or converting store shares one cause, so a store flipping between them does
// not log again at each flip.
func (service *Service) logOccurrenceLookupUnavailable() {
	problems().Fail(slog.LevelWarn, problemKey(service.scope.OrgID, service.scope.ClusterID, "issue_occurrence_lookup"), "storage unavailable", "kubernetes: cluster %q live issues are listed without their saved occurrences (storage unavailable); check that the history storage backend is reachable and answering quickly", service.scope.ClusterID)
}

// Top returns the highest-usage pods or nodes from the Metrics API.
func (service *Service) Top(ctx context.Context, options TopOptions) (TopPage, error) {
	if options.Sort == "" {
		options.Sort = "cpu"
	}
	if options.Kind != "pod" && options.Kind != "node" || options.Namespace != "" && !safeSegment(options.Namespace) || options.Sort != "cpu" && options.Sort != "memory" {
		return TopPage{}, ErrInvalidArguments
	}
	if options.Kind == "node" && options.Namespace != "" {
		return TopPage{}, ErrInvalidArguments
	}
	if options.Limit <= 0 || options.Limit > 50 {
		options.Limit = 20
	}
	usage, err := service.cachedUsage(ctx, options.Namespace, true)
	if err != nil {
		return TopPage{}, err
	}
	items := usage.Pods
	status := usage.PodMetrics
	if options.Kind == "node" {
		items = usage.Nodes
		status = usage.NodeMetrics
	}
	result := TopPage{Availability: status.Availability, Fresh: status.Fresh, Partial: append([]PartialFailure(nil), usage.Partial...), Sync: SyncStatus{State: "direct", Partial: !status.Fresh || len(usage.Partial) > 0}, Metrics: usage.Metrics}
	if usage.Availability == "syncing" {
		result.Availability, result.Sync = "syncing", service.withSyncProgress(SyncStatus{State: "syncing"})
		return result, nil
	}
	result.Total = len(items)
	for _, item := range items {
		result.Items = append(result.Items, TopItem{ResourceUsage: item})
	}
	if options.Kind == "pod" && len(result.Items) > 0 {
		pods, listErr := service.cachedList(ctx, ListOptions{ResourceID: "core~v1~pods", Namespace: options.Namespace})
		if listErr != nil {
			result.Partial = append(result.Partial, PartialFailure{ResourceID: "core~v1~pods", Class: errorClass(listErr)})
			result.Sync.Partial = true
		} else {
			lookup := make(map[string]ProjectedResource, len(pods.Items))
			for _, pod := range pods.Items {
				lookup[pod.Namespace+"/"+pod.Name] = pod
			}
			for index := range result.Items {
				pod, exists := lookup[result.Items[index].Namespace+"/"+result.Items[index].Name]
				if !exists {
					continue
				}
				result.Items[index].RequestCPU = summaryString(pod.Summary, "requested_cpu")
				result.Items[index].RequestMemory = summaryString(pod.Summary, "requested_memory")
				if len(pod.Owners) > 0 {
					owner := pod.Owners[0]
					owner.Namespace = pod.Namespace
					result.Items[index].Owner = &owner
				}
			}
			result.Partial = append(result.Partial, pods.Partial...)
			result.Sync.Partial = result.Sync.Partial || pods.Truncated || len(pods.Partial) > 0
		}
	}
	sort.SliceStable(result.Items, func(i, j int) bool {
		left := triageQuantity(result.Items[i].CPU)
		right := triageQuantity(result.Items[j].CPU)
		if options.Sort == "memory" {
			left = triageQuantity(result.Items[i].Memory)
			right = triageQuantity(result.Items[j].Memory)
		}
		if left == nil {
			left = new(big.Rat)
		}
		if right == nil {
			right = new(big.Rat)
		}
		return left.Cmp(right) > 0
	})
	if len(result.Items) > options.Limit {
		result.Items = result.Items[:options.Limit]
		result.Truncated = true
	}
	result.Truncated = result.Truncated || usage.Truncated
	return result, nil
}

func triageQuantity(value string) *big.Rat {
	if quantity, ok := new(big.Rat).SetString(value); ok {
		return quantity
	}
	quantity, err := ParseQuantity(value)
	if err != nil {
		return nil
	}
	return quantity
}

type issueFinding struct {
	root     ObjectRef
	example  ObjectRef
	rule     string
	severity string
	count    int
	at       time.Time
}

func classifyIssue(resource ProjectedResource) []issueFinding {
	ref := ObjectRef{APIVersion: resource.APIVersion, Kind: resource.Kind, Namespace: resource.Namespace, Name: resource.Name, UID: resource.UID}
	root := ref
	if len(resource.Owners) > 0 {
		root = resource.Owners[0]
		if root.Namespace == "" {
			root.Namespace = resource.Namespace
		}
	}
	var findings []issueFinding
	add := func(rule, severity string, count int, at time.Time) {
		findings = append(findings, issueFinding{root: root, example: ref, rule: rule, severity: severity, count: count, at: at})
	}
	switch resource.Kind {
	case "Pod":
		phase := summaryString(resource.Summary, "phase")
		switch phase {
		case "Failed":
			add("pod.failed", "critical", 1, resourceTime(resource.Summary))
		case "Pending":
			add("pod.pending", "warning", 1, resourceTime(resource.Summary))
		}
	case "Deployment", "StatefulSet", "DaemonSet":
		desiredKeys := []string{"desired_replicas", "replicas"}
		if resource.Kind == "DaemonSet" {
			desiredKeys = []string{"desiredNumberScheduled", "desired_number_scheduled"}
		}
		desired, desiredKnown := triageSummaryInt(resource.Summary, desiredKeys...)
		available, availableKnown := triageSummaryInt(resource.Summary, "availableReplicas", "available_replicas", "numberReady", "number_ready", "readyReplicas", "ready_replicas")
		if desiredKnown && availableKnown && available >= 0 && available < desired {
			add("workload.unavailable", "warning", triageIssueCount(desired-available), resourceTime(resource.Summary))
		}
	case "Job":
		if failed := triageSummaryIntValue(resource.Summary, "failed"); failed > 0 {
			add("job.failed", "critical", triageIssueCount(failed), resourceTime(resource.Summary))
		}
	case "Node":
		ready := false
		for _, condition := range resource.Conditions {
			if condition.Type == "Ready" && condition.Status == "True" {
				ready = true
			}
			if strings.HasSuffix(condition.Type, "Pressure") && condition.Status == "True" {
				add("node.pressure", "warning", 1, time.Time{})
			}
		}
		if !ready {
			add("node.not_ready", "critical", 1, time.Time{})
		}
	case "Event":
		if summaryString(resource.Summary, "type") == "Warning" {
			if involved, ok := resource.Summary["involved_object"].(ObjectRef); ok && involved.Name != "" {
				root = involved
				if root.Namespace == "" {
					root.Namespace = resource.Namespace
				}
			}
			count := triageIssueCount(triageSummaryIntValue(resource.Summary, "count"))
			if count <= 0 {
				count = 1
			}
			add("event.warning", "warning", count, resourceTime(resource.Summary))
		}
	}
	for index := range findings {
		findings[index].root = root
	}
	return findings
}

func triageIssueCount(value int64) int {
	if value <= 0 {
		return 0
	}
	if value > math.MaxInt {
		return math.MaxInt
	}
	return int(value)
}

func triageSummaryIntValue(summary map[string]any, keys ...string) int64 {
	value, _ := triageSummaryInt(summary, keys...)
	return value
}

func triageSummaryInt(summary map[string]any, keys ...string) (int64, bool) {
	for _, key := range keys {
		switch value := summary[key].(type) {
		case float64:
			return int64(value), true
		case int64:
			return value, true
		case int:
			return int64(value), true
		}
	}
	return 0, false
}

func resourceTime(summary map[string]any) time.Time {
	for _, key := range []string{"lastTimestamp", "created_at", "firstTimestamp"} {
		if value := summaryString(summary, key); value != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
				return parsed
			}
		}
	}
	return time.Time{}
}

func severityRank(severity string) int {
	switch severity {
	case "critical":
		return 0
	case "warning":
		return 1
	default:
		return 2
	}
}
