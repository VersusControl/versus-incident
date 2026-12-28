package storage

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// The longest text a list read returns for one field, in characters. An alert
// chooses these values itself, and a page holds up to thousands of rows. The
// incident's own page still shows the full text.
const (
	listedTitleChars    = 500
	listedLabelChars    = 256
	listedErrorChars    = 1000
	listedSeverityChars = 64
)

// IncidentWalkTimeout is the longest one walk over an incident window may run
// in the database.
const IncidentWalkTimeout = 60 * time.Second

// ListedIncident returns the copy of rec that list reads hand out: every field
// but Content, with the title, service, severity and verdict read from Content
// where the record itself has none.
func ListedIncident(rec *IncidentRecord) *IncidentRecord {
	if rec == nil {
		return nil
	}
	shown := *rec
	shown.Content = nil
	shown.TeamID = firstChars(rec.TeamID, listedLabelChars)
	shown.Title = firstChars(rec.titleLabel(), listedTitleChars)
	shown.Source = firstChars(rec.Source, listedLabelChars)
	shown.Service = firstChars(rec.ServiceLabel(), listedLabelChars)
	shown.OnCallError = firstChars(rec.OnCallError, listedErrorChars)
	shown.NotifyError = firstChars(rec.NotifyError, listedErrorChars)
	shown.Severity = listedSeverity(rec)
	shown.Verdict = listedVerdict(rec)
	return CloneIncidentRecord(&shown)
}

// ackLinkField holds the acknowledge link in the content of an incident.
// Whoever has the link can acknowledge the incident, so it is only for the
// messages that Versus sends.
const ackLinkField = "AckURL"

// ShownIncident returns the copy of rec that an answer or an AI model gets:
// everything but the acknowledge link. Every reader of a full record that hands
// it on uses it. The stored record keeps the link.
func ShownIncident(rec *IncidentRecord) *IncidentRecord {
	if rec == nil {
		return nil
	}
	shown := *rec
	shown.Content = ShownContent(rec.Content)
	return &shown
}

// ShownContent returns the content of an incident without its acknowledge link,
// however the name is written. The map is a copy, because a storage in memory
// hands out its own.
func ShownContent(content map[string]interface{}) map[string]interface{} {
	shown := maps.Clone(content)
	maps.DeleteFunc(shown, func(name string, _ interface{}) bool { return strings.EqualFold(name, ackLinkField) })
	return shown
}

func listedSeverity(rec *IncidentRecord) string {
	return firstChars(rec.SeverityLabel(), listedSeverityChars)
}

func listedVerdict(rec *IncidentRecord) string {
	return firstChars(rec.VerdictLabel(), listedSeverityChars)
}

// titleLabel returns the record's title, else the one its content names.
func (r *IncidentRecord) titleLabel() string {
	if r.Title != "" {
		return r.Title
	}
	return utils.ExtractTitle(r.Content)
}

// SeverityLabel returns the severity as the alert wrote it: the value a list
// read filled in, else the one in the content. Callers that show or count a
// severity use it, so a list row and a full record give the same answer.
func (r *IncidentRecord) SeverityLabel() string {
	if r == nil {
		return ""
	}
	if r.Severity != "" {
		return r.Severity
	}
	return utils.ExtractSeverity(r.Content)
}

// VerdictLabel returns the agent verdict the same way SeverityLabel returns
// the severity.
func (r *IncidentRecord) VerdictLabel() string {
	if r == nil {
		return ""
	}
	if r.Verdict != "" {
		return r.Verdict
	}
	return utils.PayloadString(r.Content, "Verdict", "verdict")
}

// firstChars cuts s to at most limit characters. The result never keeps a
// longer s in memory.
func firstChars(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	count := 0
	for at := range s {
		if count == limit {
			return string([]byte(s[:at]))
		}
		count++
	}
	return s
}

// OpenIncidentServiceCounter is an optional capability: the unresolved
// incidents of one organization counted per service inside the store, without
// returning a row per incident.
type OpenIncidentServiceCounter interface {
	// CountOpenIncidentsByServiceContext returns the count of each service
	// that has unresolved incidents, for at most maxServices of them: the
	// services named in first, then the busiest others. more reports that
	// some were left out. While first names at most maxServices services,
	// none of those is ever left out, so one missing from counts has no
	// unresolved incident. Incidents without a service are not counted.
	CountOpenIncidentsByServiceContext(ctx context.Context, orgID string, first []string, maxServices int) (counts map[string]int, more bool, err error)
}

// CountOpenIncidentsByService counts orgID's unresolved incidents per service
// in the store when it can, and otherwise over its bounded history.
func CountOpenIncidentsByService(ctx context.Context, store Provider, orgID string, first []string, maxServices int) (map[string]int, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if counter, ok := store.(OpenIncidentServiceCounter); ok {
		return counter.CountOpenIncidentsByServiceContext(ctx, orgID, first, maxServices)
	}
	records, err := store.ListIncidents(0)
	if err != nil {
		return nil, false, err
	}
	orgID = NormalizeOrgID(orgID)
	counts := map[string]int{}
	for _, rec := range records {
		service := rec.ServiceLabel()
		if NormalizeOrgID(rec.OrgID) != orgID || service == "" || rec.Resolved {
			continue
		}
		counts[service]++
	}
	if len(counts) <= maxServices {
		return counts, false, nil
	}
	named := make(map[string]bool, len(first))
	for _, service := range first {
		named[service] = true
	}
	services := slices.SortedFunc(maps.Keys(counts), func(a, b string) int {
		if named[a] != named[b] {
			if named[a] {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(a, b))
	})
	for _, service := range services[maxServices:] {
		delete(counts, service)
	}
	return counts, true, nil
}

// IncidentRangeWalker is an optional capability: it hands the incidents of a
// window to visit one by one, newest first and without Content, so a caller
// that only tallies them never holds the whole window. A zero end leaves the
// window open. An error from visit ends the walk and is returned.
type IncidentRangeWalker interface {
	WalkIncidentsInRange(ctx context.Context, start, end time.Time, visit func(*IncidentRecord) error) error
}

// ScopedIncidentRangeWalker is the organization-aware IncidentRangeWalker.
type ScopedIncidentRangeWalker interface {
	WalkIncidentsInRangeForScope(ctx context.Context, scope tenancy.OrgScope, start, end time.Time, visit func(*IncidentRecord) error) error
}

// WalkIncidentsInRange walks the window with the store's own walk when it has
// one, else over its range read, else over its bounded history.
func WalkIncidentsInRange(ctx context.Context, store Provider, start, end time.Time, visit func(*IncidentRecord) error) error {
	if walker, ok := store.(IncidentRangeWalker); ok {
		return walker.WalkIncidentsInRange(ctx, start, end, visit)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if lister, ok := store.(RangeLister); ok {
		records, err := lister.ListIncidentsInRange(start, end, 0)
		if err != nil {
			return err
		}
		return visitIncidents(ctx, records, nil, start, end, visit)
	}
	records, err := store.ListIncidents(0)
	if err != nil {
		return err
	}
	return visitIncidents(ctx, records, nil, start, end, visit)
}

// WalkIncidentsInRangeForScope is WalkIncidentsInRange over the organizations
// scope may read.
func WalkIncidentsInRangeForScope(ctx context.Context, store Provider, scope tenancy.OrgScope, start, end time.Time, visit func(*IncidentRecord) error) error {
	scope = scope.Normalized()
	if walker, ok := store.(ScopedIncidentRangeWalker); ok {
		return walker.WalkIncidentsInRangeForScope(ctx, scope, start, end, visit)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	allowed := make(map[string]struct{}, len(scope.OrgIDs()))
	for _, orgID := range scope.OrgIDs() {
		allowed[orgID] = struct{}{}
	}
	var records []*IncidentRecord
	var err error
	if lister, ok := store.(ScopedRangeLister); ok {
		records, err = lister.ListIncidentsInRangeForScope(scope, start, end, 0)
	} else {
		records, err = store.ListIncidents(0)
	}
	if err != nil {
		return err
	}
	return visitIncidents(ctx, records, allowed, start, end, visit)
}

func visitIncidents(ctx context.Context, records []*IncidentRecord, allowed map[string]struct{}, start, end time.Time, visit func(*IncidentRecord) error) error {
	for _, rec := range records {
		if err := ctx.Err(); err != nil {
			return err
		}
		if rec == nil || rec.CreatedAt.Before(start) || (!end.IsZero() && !rec.CreatedAt.Before(end)) {
			continue
		}
		if allowed != nil {
			if _, ok := allowed[NormalizeOrgID(rec.OrgID)]; !ok {
				continue
			}
		}
		if err := visit(rec); err != nil {
			return err
		}
	}
	return nil
}
