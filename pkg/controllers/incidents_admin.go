package controllers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/agent"
	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/httpserver"
	"github.com/VersusControl/versus-incident/pkg/incidentcounts"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/pkg/utils"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

// IncidentAdminController exposes read endpoints for the persisted
// incident history. Same X-Gateway-Secret guard as the agent admin
// surface — see AgentController.authMiddleware.
type IncidentAdminController struct{}

// NewIncidentAdminController returns a controller. No state of its own;
// the storage provider is read lazily via services.Storage().
func NewIncidentAdminController() *IncidentAdminController {
	return &IncidentAdminController{}
}

func incidentStorageError(c *fiber.Ctx, operation string, err error) error {
	log.Printf("incident admin storage failure: operation=%q error=%v", operation, utils.SafeErrorText(err))
	if errors.Is(err, storage.ErrListTimeout) {
		c.Set(fiber.HeaderRetryAfter, incidentListRetryAfter)
		return refusal{fiber.StatusServiceUnavailable, "timeout", "This is taking too long to load. Try again in a moment."}.
			sendWith(c, fiber.Map{"retryable": true})
	}
	return answerInternal.send(c)
}

// incidentListRetryAfter is the Retry-After a timed-out list page answers
// with: about one list limit, after which a passing stall has likely ended.
const incidentListRetryAfter = "5"

// incidentListTimedOut answers a list or search page read that ran out of
// time with a retryable 503. No page is served: a partial or empty page would
// read as the complete list.
func incidentListTimedOut(c *fiber.Ctx) error {
	c.Set(fiber.HeaderRetryAfter, incidentListRetryAfter)
	return refusal{fiber.StatusServiceUnavailable, "timeout", "The incident list is taking too long to load. Try again in a moment."}.
		sendWith(c, fiber.Map{"retryable": true})
}

// Register attaches the admin endpoints under /api/admin/incidents.
//
//	GET  /api/admin/incidents                 list (newest first; ?limit=NN)
//	GET  /api/admin/incidents/search          full-text search (?q=&limit=NN)
//	GET  /api/admin/incidents/counts          cheap per-origin × per-status tally
//	GET  /api/admin/incidents/intake-settings  read intake settings
//	PUT  /api/admin/incidents/intake-settings  update intake settings
//	GET  /api/admin/incidents/:id             single record
//	POST /api/admin/incidents/:id/resolve     mark resolved (idempotent)
func (i *IncidentAdminController) Register(router fiber.Router) {
	// Capabilities probe — lets the UI enable/disable search depending on
	// whether the active storage backend implements storage.Searcher.
	router.Group("/admin/capabilities", adminGatewayGuard).Get("/", i.capabilities)

	g := router.Group("/admin/incidents", adminGatewayGuard)
	g.Get("/", httpserver.LargeRead(httpserver.ListMemory), i.list)
	// /search MUST be registered before /:id so the literal path is not
	// swallowed by the :id parameter route.
	g.Get("/search", httpserver.SlowRead(httpserver.ListMemory), i.search)
	// /counts is the cheap, rows-free per-origin × per-status tally the Now
	// page and header badge read; like /search it MUST precede /:id so the
	// literal path is not captured as an incident id.
	g.Get("/counts", i.counts)
	// /intake-settings likewise MUST precede /:id so the literal settings
	// path is not captured as an incident id.
	g.Get("/intake-settings", i.getIntakeSettings)
	g.Put("/intake-settings", i.putIntakeSettings)
	g.Get("/:id", httpserver.LargeRead(httpserver.RecordMemory), i.get)
	g.Post("/:id/resolve", i.resolve)
	g.Post("/:id/analyze", i.analyze)
	g.Post("/:id/analyze/stream", i.analyzeStream)
	g.Get("/:id/analyses", httpserver.LargeRead(httpserver.RecordMemory), i.listAnalyses)

	a := router.Group("/admin/analyses", adminGatewayGuard)
	a.Get("/", httpserver.LargeRead(httpserver.RecordMemory), i.listAllAnalyses)
	a.Get("/:analysis_id", httpserver.LargeRead(httpserver.RecordMemory), i.getAnalysis)
	a.Delete("/:analysis_id", i.deleteAnalysis)
}

func (i *IncidentAdminController) list(c *fiber.Ctx) error {
	store := services.Storage()
	countWindow := resolveCountWindow(store)
	if store == nil {
		return c.JSON(fiber.Map{"incidents": []any{}, "counts": originCounts(nil), "count_window": countWindow.window, "total": 0})
	}
	origin := c.Query("origin")
	// Preferred path: the backend implements the pager capability, so we
	// render a page from ONE bounded query plus ONE cheap count query and
	// never load the whole table. Postgres (unbounded history) and the
	// file/memory backends (already capped) all implement it.
	if pager, ok := store.(storage.IncidentPager); ok {
		counts := cachedStatusCounts(c, store, countWindow)
		size := parsePageSize(c.Query("page_size"))
		offset, page := pageOffset(c.Query("page"), c.Query("offset"), size)
		recs, err := storage.ListIncidentsPageContext(c.UserContext(), pager, origin, offset, size)
		if errors.Is(err, storage.ErrListTimeout) {
			return incidentListTimedOut(c)
		}
		if err != nil {
			return incidentStorageError(c, "list incidents page", err)
		}
		return c.JSON(pagedIncidentResponse(recs, counts, origin, offset, size, page, countWindow.window))
	}
	// Fallback for backends without the pager capability (the redis stub):
	// the legacy full-window read + in-memory pagination. Correct but
	// unbounded — only reached by a backend that has no bounded read.
	recs, err := store.ListIncidents(0)
	if err != nil {
		return incidentStorageError(c, "list incidents", err)
	}
	return c.JSON(incidentListResponse(recs, origin, c.Query("page"), c.Query("page_size"), parseLimit(c.Query("limit")), countWindow))
}

// capabilities reports which optional storage features the running
// backend supports, so the UI can hide controls that would 501. Today the
// only flag is full-text search (storage.Searcher), implemented by the
// Postgres backend; memory/file backends report false.
func (i *IncidentAdminController) capabilities(c *fiber.Ctx) error {
	store := services.Storage()
	_, searchable := store.(storage.Searcher)
	cfg := config.GetConfig()
	settings := services.LoadReportSettings(store)
	return c.JSON(fiber.Map{
		"search": searchable,
		// report tells the UI whether to show the incidents-analytics Reports
		// action, the default channel/window, and which enabled channels to
		// offer — so it never guesses. Sourced from the runtime settings store
		// (no YAML block anymore). public_host_set drives whether URL-capable
		// channel fallbacks can carry a link.
		"report": fiber.Map{
			"enable":          settings.Enable,
			"default_channel": settings.DefaultChannel,
			"default_window":  settings.DefaultWindow,
			"include_chart":   settings.IncludeChart,
			"channels":        i.reportChannels(c),
			// configured_disabled lists channels that are set up (a runtime
			// override exists) but currently turned OFF, so absent from
			// channels — lets the report UI hint "configured but disabled"
			// instead of silently dropping them. Always a non-null [].
			"configured_disabled": i.reportConfiguredDisabledChannels(c),
			"public_host_set":     strings.TrimSpace(cfg.PublicHost) != "",
		},
	})
}

// reportChannels returns the notification channels to offer in the report
// channel picker. When a ReportChannelLister is registered (enterprise) it lists
// the effective (hot-configured) enabled channels for the REQUEST org from the
// masked runtime-channel view — the SAME source the alert-fatigue picker uses —
// so the two pickers stay consistent. OSS registers none, so it falls back to
// the static enabled channels from the global config (single-tenant behaviour
// byte-for-byte unchanged).
func (i *IncidentAdminController) reportChannels(c *fiber.Ctx) []string {
	if l := reportChannelLister(); l != nil {
		if channels := l.EnabledAlertChannels(c.UserContext(), middleware.OrgFromContext(c)); channels != nil {
			return channels
		}
	}
	return enabledAlertChannels(config.EffectiveAlertConfig(c.UserContext()))
}

// reportConfiguredDisabledChannels returns the channels that are configured (a
// runtime override exists) but currently disabled for the REQUEST org, so they
// are absent from reportChannels. When a ReportChannelLister is registered
// (enterprise) it sources them from the masked runtime-channel view. OSS
// registers none — community mode has no runtime-override concept — so this is
// always an empty (non-nil) slice, serialized as [] not null.
func (i *IncidentAdminController) reportConfiguredDisabledChannels(c *fiber.Ctx) []string {
	if l := reportChannelLister(); l != nil {
		if names := l.ConfiguredDisabledChannels(c.UserContext(), middleware.OrgFromContext(c)); names != nil {
			return names
		}
	}
	return []string{}
}

// enabledAlertChannels lists the notification channels currently enabled in the
// EFFECTIVE channel config, in a stable order, for the report channel picker.
// It is handed the resolved config rather than the global one so the fallback
// path — a runtime channel resolver registered but no channel lister — still
// offers the channels the emission path will actually use. Returns an empty
// (non-nil) slice so it serializes as [] not null.
func enabledAlertChannels(alert config.AlertConfig) []string {
	out := []string{}
	if alert.Slack.Enable {
		out = append(out, "slack")
	}
	if alert.Telegram.Enable {
		out = append(out, "telegram")
	}
	if alert.Viber.Enable {
		out = append(out, "viber")
	}
	if alert.Email.Enable {
		out = append(out, "email")
	}
	if alert.MSTeams.Enable {
		out = append(out, "msteams")
	}
	if alert.Lark.Enable {
		out = append(out, "lark")
	}
	return out
}

// search runs server-side full-text search over stored incidents using
// the optional storage.Searcher capability. Backends that do not
// implement it (memory, file) return 501 so the UI can fall back to its
// in-page client-side filter.
func (i *IncidentAdminController) search(c *fiber.Ctx) error {
	store := services.Storage()
	if store == nil {
		return c.JSON(fiber.Map{"incidents": []any{}, "count_window": agent.CountWindowAll})
	}
	searcher, ok := store.(storage.Searcher)
	if !ok {
		return refusal{fiber.StatusNotImplemented, "search_needs_postgres", "Searching all incidents needs Postgres storage. Set it up in the Versus configuration to use this."}.
			sendWith(c, fiber.Map{"search": false})
	}
	query := c.Query("q")
	origin := c.Query("origin")
	// Preferred path: the backend implements the search pager, so a broad
	// query against a large history returns the first page from one bounded
	// query plus one count query — never the whole match set. Postgres
	// implements it; it is the only unbounded Searcher.
	if sp, ok := store.(storage.IncidentSearchPager); ok {
		counts, err := searchStatusCounts(sp, query)
		if err != nil {
			return incidentStorageError(c, "count incident search results", err)
		}
		size := parsePageSize(c.Query("page_size"))
		offset, page := pageOffset(c.Query("page"), c.Query("offset"), size)
		recs, err := storage.SearchIncidentsPageContext(c.UserContext(), sp, query, origin, offset, size)
		if errors.Is(err, storage.ErrListTimeout) {
			return incidentListTimedOut(c)
		}
		if err != nil {
			return incidentStorageError(c, "search incidents page", err)
		}
		return c.JSON(pagedIncidentResponse(recs, counts, origin, offset, size, page, agent.CountWindowAll))
	}
	// Fallback: a Searcher without the pager capability. Bound the read to
	// one page so it can never load the whole match set; counts are computed
	// over that bounded page.
	recs, err := searcher.SearchIncidents(query, maxIncidentPageSize)
	if err != nil {
		return incidentStorageError(c, "search incidents", err)
	}
	// Search is an explicit unbounded lookup — a row found by id must be
	// counted even when it predates the count window, and the pager search
	// path above is unbounded too, so pass no window here.
	return c.JSON(incidentListResponse(recs, origin, c.Query("page"), c.Query("page_size"), parseLimit(c.Query("limit")), countWindow{window: agent.CountWindowAll}))
}

// countWindow carries the effective sanitized setting together with the
// cutoff derived from it. Handlers resolve it once per request and pass it to
// count and response helpers, keeping settings I/O out of formatting code.
type countWindow struct {
	window string
	since  time.Time
}

func resolveCountWindow(store storage.Provider) countWindow {
	settings := services.CountSettings(store)
	return countWindow{
		window: settings.Window,
		since:  settings.Since(time.Now().UTC()),
	}
}

// cachedStatusCounts is the ONE count path every surface goes through, so the
// header badge, the Now tiles and the Incidents tabs can never disagree about
// either the numbers or the window they cover. Every open tab polls it, so it
// reads the process's count cache, keyed by the request's organization and
// the window's name: a poll never runs a count of its own, and at most one
// count per key runs at a time. Backends without the windowed capability
// tally their provider-bounded history with the same cutoff, so the response
// never labels an unbounded tally as bounded.
func cachedStatusCounts(c *fiber.Ctx, store storage.Provider, countWindow countWindow) incidentcounts.Result {
	key := incidentcounts.Key{Scope: middleware.OrgFromContext(c), Window: countWindow.window}
	return services.IncidentCounts().Get(c.UserContext(), key, func(ctx context.Context) (storage.IncidentStatusCounts, error) {
		return storage.CountIncidentsByStatusSinceContext(ctx, store, countWindow.since)
	})
}

// searchStatusCounts counts a user-typed search. It is not cached: the query
// changes with every keystroke. A count that runs out of time is served as
// unknown with the page, so a slow search still shows its rows.
func searchStatusCounts(sp storage.IncidentSearchPager, query string) (incidentcounts.Result, error) {
	counts, err := sp.CountIncidentsMatchingByStatus(query)
	if errors.Is(err, storage.ErrCountTimeout) {
		return incidentcounts.Result{Unknown: true}, nil
	}
	if err != nil {
		return incidentcounts.Result{}, err
	}
	return incidentcounts.Result{Counts: counts, CountedAt: time.Now().UTC()}, nil
}

// counts returns the per-origin × per-status incident tally for the active
// count window in one cheap, rows-free response, so the Now page and the header
// badge can show authoritative numbers WITHOUT loading a page of rows. The
// shape matches the list response's counts object (top-level unresolved +
// by_status), so both surfaces read one type.
func (i *IncidentAdminController) counts(c *fiber.Ctx) error {
	store := services.Storage()
	countWindow := resolveCountWindow(store)
	if store == nil {
		return c.JSON(countsResponse(incidentcounts.Result{}, countWindow.window))
	}
	return c.JSON(countsResponse(cachedStatusCounts(c, store, countWindow), countWindow.window))
}

func (i *IncidentAdminController) get(c *fiber.Ctx) error {
	store := services.Storage()
	if store == nil {
		return answerNoStorage.send(c)
	}
	rec, err := store.GetIncident(c.Params("id"))
	if errors.Is(err, storage.ErrNotFound) {
		return answerIncidentNotFound.send(c)
	}
	if err != nil {
		return incidentStorageError(c, "get incident", err)
	}
	return sendRecord(c, incidentDetail{
		IncidentRecord: storage.ShownIncident(rec),
		OnCallError:    rec.OnCallError,
		Severity:       services.ExtractSeverity(rec.Content),
	})
}

// sendRecord answers with the text of an alert as it is. c.JSON writes each <, >
// and & as six characters, which makes a large alert many times larger.
func sendRecord(c *fiber.Ctx, record any) error {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(record); err != nil {
		return err
	}
	c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	return c.Send(bytes.Clone(bytes.TrimSpace(body.Bytes())))
}

// incidentDetail is the single-record response. It always carries
// oncall_error (empty when the escalation did not fail): intake answers 201
// even when on-call fails, so the record is where a failed escalation shows.
// The outer field shadows the record's omitempty one when encoded. Severity
// is read from the content the same way list rows read it, so the detail
// page and the list agree.
type incidentDetail struct {
	*storage.IncidentRecord
	OnCallError string `json:"oncall_error"`
	Severity    string `json:"severity"`
}

// summarize renders one list row. It works on the content-free records list
// reads return.
func summarize(r *storage.IncidentRecord) fiber.Map {
	return fiber.Map{
		"id":                        r.ID,
		"team_id":                   r.TeamID,
		"title":                     r.Title,
		"source":                    r.Source,
		"origin":                    r.EffectiveOrigin(),
		"service":                   services.ServiceLabel(r),
		"severity":                  r.SeverityLabel(),
		"resolved":                  r.Resolved,
		"channels_enabled":          r.ChannelsEnabled,
		"channels_notified":         r.ChannelsNotified,
		"oncall_triggered":          r.OnCallTriggered,
		"oncall_error":              r.OnCallError,
		"notify_status":             r.NotifyStatus,
		"notify_error":              r.NotifyError,
		"notify_notes":              r.NotifyNotes,
		"created_at":                r.CreatedAt,
		"acked_at":                  r.AckedAt,
		"resolved_at":               r.ResolvedAt,
		"detection_fingerprint":     r.DetectionFingerprint,
		"detection_episode_id":      r.DetectionEpisodeID,
		"occurrence_count":          r.OccurrenceCount,
		"detection_first_seen":      r.DetectionFirstSeen,
		"detection_last_seen":       r.DetectionLastSeen,
		"highest_observed_severity": r.HighestObservedSeverity,
		"highest_notified_severity": r.HighestNotifiedSeverity,
		"assigned_team_id":          r.AssignedTeamID,
		"assigned_member_ids":       r.AssignedMemberIDs,
	}
}

// originCounts tallies incidents per coarse origin over the full result
// set. It is computed BEFORE any origin filter so the UI top-bar can show
// "AI: N · Webhook: M" regardless of which tab is active. Legacy records
// without an explicit Origin are classified from their Source via
// EffectiveOrigin so they are never dropped into an empty bucket.
func originCounts(recs []*storage.IncidentRecord) fiber.Map {
	var ai, webhook int
	for _, r := range recs {
		switch r.EffectiveOrigin() {
		case storage.OriginAIDetect:
			ai++
		default:
			webhook++
		}
	}
	return fiber.Map{
		"ai_detect": ai,
		"webhook":   webhook,
		"total":     len(recs),
	}
}

// filterByOrigin keeps only records whose EffectiveOrigin matches origin.
// An empty or unrecognized origin returns the input unchanged (all
// origins), so existing callers that pass no origin are unaffected. The
// result is a fresh slice — the input is never aliased or mutated.
func filterByOrigin(recs []*storage.IncidentRecord, origin string) []*storage.IncidentRecord {
	if origin != storage.OriginAIDetect && origin != storage.OriginWebhook {
		return recs
	}
	out := make([]*storage.IncidentRecord, 0, len(recs))
	for _, r := range recs {
		if r.EffectiveOrigin() == origin {
			out = append(out, r)
		}
	}
	return out
}

// defaultIncidentPageSize mirrors the UI's PAGE_SIZE (100): the incidents
// list paginates in 100-row windows so a 10k+ webhook history never ships
// to the browser in one response.
const defaultIncidentPageSize = 100

// maxIncidentPageSize is the largest page of incidents and of analyses, and the
// one a caller gets that asks for no size. next_offset leads to the rest.
const maxIncidentPageSize = 200

const (
	// A page of analyses is loaded in steps, first a few and then as many as
	// their size allows. Each has the output of every tool the agent used.
	firstAnalysisStep   = 4
	largestAnalysisStep = 50
	// maxAnalysisPageBytes ends a page of analyses early.
	maxAnalysisPageBytes = 2 << 20
)

// parseLimit parses a positive integer limit query param, returning 0 (no
// limit) for a missing, empty, non-numeric, or non-positive value.
func parseLimit(v string) int {
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return n
	}
	return 0
}

// parseNonNegInt parses a non-negative integer query param (offset/cursor),
// returning 0 for anything missing, non-numeric, or negative.
func parseNonNegInt(v string) int {
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return n
	}
	return 0
}

// parsePageSize resolves the requested page size of a list or search: the
// largest page unless the caller asks for a smaller one.
func parsePageSize(v string) int {
	n := parseLimit(v)
	if n == 0 {
		return maxIncidentPageSize
	}
	return min(n, maxIncidentPageSize)
}

// pageOffset resolves the starting row offset and the 1-based page number for
// a bounded list/search read from the two accepted params. An explicit
// zero-based offset cursor (what the UI's infinite scroll sends via
// next_offset) takes precedence; otherwise a 1-based page number is converted
// to an offset. When neither is set the read starts at the first page. size is
// the resolved page size (always > 0, from parsePageSize).
func pageOffset(pageParam, offsetParam string, size int) (offset, page int) {
	if offsetParam != "" {
		offset = parseNonNegInt(offsetParam)
		page = offset/size + 1
		return offset, page
	}
	page = 1
	if n, err := strconv.Atoi(pageParam); err == nil && n > 1 {
		page = n
	}
	offset = (page - 1) * size
	return offset, page
}

// originCountsMap renders a storage.IncidentCounts into the {ai_detect,
// webhook, total} shape the UI top-bar reads — the same shape originCounts
// produces from a materialized slice, so the paged and fallback paths return
// an identical counts object. The counts are unresolved-only (open work).
func originCountsMap(c storage.IncidentCounts) fiber.Map {
	return fiber.Map{
		"ai_detect": c.AIDetect,
		"webhook":   c.Webhook,
		"total":     c.Total,
	}
}

// perOriginMap renders one status bucket across origins into the {ai_detect,
// webhook, total} shape the UI reads for a single status row.
func perOriginMap(ai, webhook, total int) fiber.Map {
	return fiber.Map{"ai_detect": ai, "webhook": webhook, "total": total}
}

// statusCountsMap renders the whole-set per-origin × per-status tally into the
// nested by_status shape the UI consumes: one {ai_detect, webhook, total}
// object per status bucket (open / acked / resolved / all). It is additive to
// the existing {ai_detect, webhook, total} counts object — consumers that read
// only the top-level unresolved counts are unaffected.
func statusCountsMap(c storage.IncidentStatusCounts) fiber.Map {
	return fiber.Map{
		"open":     perOriginMap(c.AIDetect.Open, c.Webhook.Open, c.Total.Open),
		"acked":    perOriginMap(c.AIDetect.Acked, c.Webhook.Acked, c.Total.Acked),
		"resolved": perOriginMap(c.AIDetect.Resolved, c.Webhook.Resolved, c.Total.Resolved),
		"all":      perOriginMap(c.AIDetect.Total, c.Webhook.Total, c.Total.Total),
	}
}

// unresolvedCounts derives the open-work (unresolved = open + acked) per-origin
// tally from the full per-status breakdown, so the back-compat top-level counts
// object stays identical to what CountIncidents returned while the whole
// response is built from ONE by-status count.
func unresolvedCounts(c storage.IncidentStatusCounts) storage.IncidentCounts {
	return storage.IncidentCounts{
		AIDetect: c.AIDetect.Open + c.AIDetect.Acked,
		Webhook:  c.Webhook.Open + c.Webhook.Acked,
		Total:    c.Total.Open + c.Total.Acked,
	}
}

// countsMap renders the full count object the list / search / counts responses
// carry: the back-compat top-level unresolved (open-work) per-origin tally PLUS
// the additive by_status breakdown, both from ONE per-status count. Existing
// consumers read ai_detect/webhook/total unchanged; the count surfaces read
// by_status for the authoritative per-origin × per-status numbers.
func countsMap(c storage.IncidentStatusCounts) fiber.Map {
	m := originCountsMap(unresolvedCounts(c))
	m["by_status"] = statusCountsMap(c)
	return m
}

// servedCountsMap renders a served count. It adds counted_at (RFC 3339) when
// the count's time is known, and stale: true when it is older than
// incidentcounts.StaleAfter. With no good count it keeps every number field
// but sets it to null and adds count_unknown: true, so no page can read an
// unknown count as zero incidents.
func servedCountsMap(r incidentcounts.Result) fiber.Map {
	if r.Unknown {
		return fiber.Map{"ai_detect": nil, "webhook": nil, "total": nil, "by_status": nil, "count_unknown": true}
	}
	m := countsMap(r.Counts)
	if !r.CountedAt.IsZero() {
		m["counted_at"] = r.CountedAt.UTC().Format(time.RFC3339)
	}
	if r.Stale {
		m["stale"] = true
	}
	return m
}

func countsResponse(r incidentcounts.Result, countWindow string) fiber.Map {
	m := servedCountsMap(r)
	m["count_window"] = countWindow
	return m
}

// filteredTotal returns the unresolved count that matches the active origin
// filter, derived from the whole-set breakdown so the badge for the active
// tab shows that tab's open count, while the counts object stays the full
// both-feeds breakdown. This is the badge total, NOT the pagination total:
// counts are unresolved-only, so "load more" is driven off page-fullness (a
// full page implies another page) rather than this number.
func filteredTotal(c storage.IncidentCounts, origin string) int {
	switch origin {
	case storage.OriginAIDetect:
		return c.AIDetect
	case storage.OriginWebhook:
		return c.Webhook
	default:
		return c.Total
	}
}

// pagedIncidentResponse builds the list/search response from the CHEAP count
// (the unresolved whole-set breakdown + the filtered open total) and ONE
// bounded page of rows. It preserves the existing shape — counts / total /
// incidents / page / page_size — and adds offset-based continuation: offset is
// where this page started and next_offset is where the caller resumes to load
// more, so the UI shows the open counts, renders the first page, and fetches
// the next chunk only on demand.
//
// Because counts are unresolved-only they cannot bound the list (the list is
// all-incidents so resolved rows stay reachable). "Has more" is therefore
// driven off PAGE-FULLNESS: a full page (len == size) implies at least one
// more page, an underfull page is the last one. This lets the operator page
// past the unresolved count — and past the first page — through the entire history.
func pagedIncidentResponse(recs []*storage.IncidentRecord, counts incidentcounts.Result, origin string, offset, size, page int, countWindow string) fiber.Map {
	var total any
	if !counts.Unknown {
		total = filteredTotal(unresolvedCounts(counts.Counts), origin)
	}
	out := make([]fiber.Map, 0, len(recs))
	for _, r := range recs {
		out = append(out, summarize(r))
	}
	resp := fiber.Map{
		"counts":       servedCountsMap(counts),
		"count_window": countWindow,
		"total":        total,
		"incidents":    out,
		"offset":       offset,
		"page":         page,
		"page_size":    size,
	}
	// A full page implies the backend may hold more rows; the caller resumes
	// from the row just past this page. An underfull page is the last one.
	if len(recs) == size {
		resp["next_offset"] = offset + len(recs)
	} else {
		resp["next_offset"] = nil
	}
	return resp
}

// pagedAnalysisResponse builds the analyses list response from the CHEAP total
// count and ONE bounded page of rows. It preserves the existing `analyses`
// array and adds total + offset-based continuation (offset / next_offset /
// page / page_size), mirroring pagedIncidentResponse: the UI shows the true
// total, renders the first page, and fetches the next chunk only on demand.
// more says whether another page may follow.
func pagedAnalysisResponse(recs []*storage.AnalysisRecord, more bool, total, offset, size, page int) fiber.Map {
	resp := fiber.Map{
		"analyses":  recs,
		"total":     total,
		"offset":    offset,
		"page":      page,
		"page_size": size,
	}
	if more {
		resp["next_offset"] = offset + len(recs)
	} else {
		resp["next_offset"] = nil
	}
	return resp
}

// incidentListResponse builds the shared response shape for the list and
// search endpoints. It computes per-origin counts over the FULL result
// set (so the top-bar shows both feeds regardless of the active tab),
// applies the optional origin filter, then paginates. pageParam /
// pageSizeParam are the raw query strings; when pageParam is empty the
// endpoint returns the first rows of the origin-filtered window, at most limit
// and at most one page — the back-compat shape existing callers depend on. countWindow bounds the
// by_status tally and carries the matching response metadata; search passes
// the explicit unbounded "all" value with a zero cutoff.
func incidentListResponse(recs []*storage.IncidentRecord, origin, pageParam, pageSizeParam string, limit int, countWindow countWindow) fiber.Map {
	counts := originCounts(recs)
	// by_status is the authoritative per-origin × per-status breakdown; on this
	// fallback path (a backend with no bounded pager) it is tallied over the
	// materialized window, bounded by the same operator-configured count window
	// the pager path applies so the two never report different numbers.
	counts["by_status"] = statusCountsMap(storage.StatusCountsSince(recs, countWindow.since))
	recs = filterByOrigin(recs, origin)
	total := len(recs)

	resp := fiber.Map{"counts": counts, "count_window": countWindow.window, "total": total}

	if pageParam != "" {
		page := 1
		if n, err := strconv.Atoi(pageParam); err == nil && n > 1 {
			page = n
		}
		size := defaultIncidentPageSize
		if n := parseLimit(pageSizeParam); n > 0 {
			size = min(n, maxIncidentPageSize)
		}
		start := (page - 1) * size
		if start > total {
			start = total
		}
		end := start + size
		if end > total {
			end = total
		}
		recs = recs[start:end]
		resp["page"] = page
		resp["page_size"] = size
	} else {
		if limit <= 0 || limit > maxIncidentPageSize {
			limit = maxIncidentPageSize
		}
		recs = recs[:min(limit, len(recs))]
	}

	// Strip the (potentially large) Content blob from list responses; the
	// UI fetches the detail endpoint to see it.
	out := make([]fiber.Map, 0, len(recs))
	for _, r := range recs {
		out = append(out, summarize(r))
	}
	resp["incidents"] = out
	return resp
}

// resolve marks an incident as resolved. Re-resolving preserves the original
// timestamp and retries idempotent detection-episode closure.
func (i *IncidentAdminController) resolve(c *fiber.Ctx) error {
	store := services.Storage()
	if store == nil {
		return answerNoStorage.send(c)
	}
	rec, err := store.GetIncident(c.Params("id"))
	if errors.Is(err, storage.ErrNotFound) {
		return answerIncidentNotFound.send(c)
	}
	if err != nil {
		return incidentStorageError(c, "get incident for resolve", err)
	}
	if checker, ok := store.(storage.IncidentMutationChecker); ok {
		if err := checker.CheckIncidentMutable(rec.ID); errors.Is(err, storage.ErrNotFound) {
			return answerIncidentNotFound.send(c)
		} else if errors.Is(err, storage.ErrReadOnlyIncident) {
			return answerReadOnlyIncident.send(c)
		} else if err != nil {
			return incidentStorageError(c, "check incident mutable for resolve", err)
		}
	}
	now := time.Now().UTC()
	if !rec.Resolved {
		rec.Resolved = true
		rec.ResolvedAt = &now
		if err := services.ResolveIncident(store, rec.ID, now); err != nil {
			if errors.Is(err, storage.ErrReadOnlyIncident) {
				return answerReadOnlyIncident.send(c)
			}
			return incidentStorageError(c, "save resolved incident", err)
		}
		services.MarkIncidentCountsStale()
	}
	closedAt := now
	if rec.ResolvedAt != nil {
		closedAt = rec.ResolvedAt.UTC()
	}
	if episodes, ok := store.(storage.DetectionEpisodeStore); ok {
		if err := episodes.CloseDetectionEpisodeByIncident(rec.ID, closedAt); err != nil &&
			!errors.Is(err, storage.ErrNotFound) && !errors.Is(err, storage.ErrUnsupported) {
			return incidentStorageError(c, "close detection episode", err)
		}
	}
	return c.JSON(fiber.Map{
		"id":          rec.ID,
		"resolved":    rec.Resolved,
		"resolved_at": rec.ResolvedAt,
	})
}

// getIntakeSettings returns the current runtime intake settings (or the
// built-in defaults — auto-resolve ON — when none are stored). Same
// X-Gateway-Secret guard as the other admin settings routes (the group's
// authMiddleware).
func (i *IncidentAdminController) getIntakeSettings(c *fiber.Ctx) error {
	settings, err := services.LoadIntakeSettings(services.Storage())
	if err != nil {
		return incidentStorageError(c, "read intake settings", err)
	}
	return c.JSON(settings)
}

// putIntakeSettings persists updated runtime intake settings. The whole
// settings object is replaced (idempotent). 503 when no storage backend is
// configured, mirroring the report settings PUT.
func (i *IncidentAdminController) putIntakeSettings(c *fiber.Ctx) error {
	var s services.IntakeSettings
	if err := c.BodyParser(&s); err != nil {
		return answerBadBody.send(c)
	}
	if err := services.SaveIntakeSettings(services.Storage(), s); err != nil {
		if errors.Is(err, services.ErrIntakeNoStorage) {
			return answerNoStorage.send(c)
		}
		return incidentStorageError(c, "save intake settings", err)
	}
	// The whole object was replaced, so this is what counts now.
	return c.JSON(s)
}

// ---------------------------------------------------------------------------
// Analyze
// ---------------------------------------------------------------------------

// analyzeRequest is the optional body for POST /:id/analyze. Empty is
// fine — every field has a sensible default.
type analyzeRequest struct {
	RequestedBy string `json:"requested_by"`
}

var answerAnalysisOff = refusal{fiber.StatusServiceUnavailable, "analysis_disabled", "AI analysis is off. Turn on the agent and its AI in the Versus configuration, then restart Versus. If they are on, check the server log."}

// analyze runs the analyze-kind AI agent against one stored incident
// and persists the resulting AnalysisRecord. Returns 503 when either
// storage or the analyze agent is not configured, and 409 without calling the
// model when AI is off at runtime.
func (i *IncidentAdminController) analyze(c *fiber.Ctx) error {
	store := services.Storage()
	if store == nil {
		return answerNoStorage.send(c)
	}
	ag := services.AnalyzeAgent()
	if ag == nil {
		return answerAnalysisOff.send(c)
	}

	rec, err := store.GetIncident(c.Params("id"))
	if errors.Is(err, storage.ErrNotFound) {
		return answerIncidentNotFound.send(c)
	}
	if err != nil {
		return incidentStorageError(c, "get incident for analysis", err)
	}
	requestOrg := storage.NormalizeOrgID(middleware.OrgFromContext(c))
	requestScope := tenancy.ScopeForWrite(store, requestOrg)
	if !requestScope.Contains(rec.OrgID) {
		return answerIncidentNotFound.send(c)
	}

	var body analyzeRequest
	// Body is optional; tolerate parse errors as "no body".
	_ = c.BodyParser(&body)

	// Hard ceiling so a stuck tool loop cannot pin a request open
	// forever. The agent has its own iteration cap on top of this.
	ctx, cancel := context.WithTimeout(callerContext(c, c.UserContext()), analyzeRunTimeout)
	defer cancel()
	ctx = agent.DecorateAIContext(ctx, requestScope)
	if !analyzeAIEnabled(ctx) {
		return aiOffResponse(c)
	}

	analysis, runErr, saveErr := runAndPersistAnalysis(ctx, rec, body.RequestedBy)
	if saveErr != nil {
		return incidentStorageError(c, "save analysis", saveErr)
	}

	status := fiber.StatusOK
	if runErr != nil {
		status = fiber.StatusBadGateway
	}
	return c.Status(status).JSON(analysis)
}

// analyzeAIEnabled applies the detect worker's runtime AI decision to an
// on-demand analysis: AI turned off at runtime, or enabled with no API key
// for a provider that needs one and no configured base_url, stops the analyze
// endpoints from calling the model. With AI disabled in OSS config no analyze
// agent is built, and the handlers answer 503 before reaching this check.
func analyzeAIEnabled(ctx context.Context) bool {
	var static config.AgentAIConfig
	if cfg := config.GetConfigOrNil(); cfg != nil {
		static = cfg.Agent.AI
	}
	return agent.EffectiveAIEnabled(ctx, static)
}

// aiOffResponse answers an analyze request while AI is off. Nothing is run
// and no analysis record is written.
func aiOffResponse(c *fiber.Ctx) error {
	return withTurnOnHelp(answerAIOff).send(c)
}

// withTurnOnHelp adds why AI is off and what turns it on here.
func withTurnOnHelp(r refusal) refusal {
	r.text = agent.HowToTurnOnAI()
	return r
}

// analyzeRunTimeout is the hard ceiling on one analyze run, shared by the
// synchronous and streaming paths so they cannot drift apart.
const analyzeRunTimeout = 2 * time.Minute

// runAndPersistAnalysis runs the agent against one incident and saves the
// record. The two errors are separate on purpose: a failed RUN is still a
// persisted record the operator should see (502), while a failed SAVE means
// there is nothing to show (500).
func runAndPersistAnalysis(
	ctx context.Context,
	rec *storage.IncidentRecord,
	requestedBy string,
) (analysis *storage.AnalysisRecord, runErr error, saveErr error) {
	store := services.Storage()
	ag := services.AnalyzeAgent()

	snap := snapshotFromIncident(rec, requestedBy)
	task := core.AnalyzeTask{Snapshot: snap}

	startedAt := time.Now().UTC()
	result, runErr := ag.Run(ctx, task)

	analysis = &storage.AnalysisRecord{
		ID:          uuid.NewString(),
		OrgID:       rec.OrgID,
		IncidentID:  rec.ID,
		RequestedAt: startedAt,
		RequestedBy: requestedBy,
		Status:      "ok",
	}
	if result != nil {
		analysis.DurationMs = result.DurationMs
		analysis.Model = result.Model
		analysis.RawResponse = result.RawResponse
		analysis.Finding = result.Finding
		analysis.ToolCalls = toolCallsFromCore(result.ToolCalls)
	}
	if runErr != nil {
		analysis.Status = "error"
		analysis.Error = analysisFailure(runErr)
		logFailure("finish an incident analysis", runErr)
	}

	saveErr = store.SaveAnalysis(analysis)
	return analysis, runErr, saveErr
}

// streamObserver forwards analyze events to the SSE writer. Sends are
// NON-BLOCKING by design: the observer is called from inside the agent's tool
// callbacks, so a slow or vanished browser must never stall the model run.
// A dropped event is recoverable — the terminal event carries the analysis id
// and the persisted record holds the complete trace.
type streamObserver struct{ ch chan core.AnalyzeEvent }

const terminalEventSendTimeout = 5 * time.Second

func (o streamObserver) OnAnalyzeEvent(ev core.AnalyzeEvent) {
	select {
	case o.ch <- ev:
	default:
	}
}

func sendTerminalAnalyzeEvent(ctx context.Context, ch chan<- core.AnalyzeEvent, ev core.AnalyzeEvent) {
	timer := time.NewTimer(terminalEventSendTimeout)
	defer timer.Stop()
	select {
	case ch <- ev:
	case <-ctx.Done():
	case <-timer.C:
	}
}

// analyzeStream is the live view of the same work /analyze does: it streams
// each tool call as Server-Sent Events, then a terminal event carrying the
// persisted analysis id.
//
// The run is deliberately detached from the request context. Closing the tab
// cancels the STREAM, never the analysis — an AI run is expensive and its
// record still belongs to the incident.
func (i *IncidentAdminController) analyzeStream(c *fiber.Ctx) error {
	store := services.Storage()
	if store == nil {
		return answerNoStorage.send(c)
	}
	if services.AnalyzeAgent() == nil {
		return answerAnalysisOff.send(c)
	}

	rec, err := store.GetIncident(c.Params("id"))
	if errors.Is(err, storage.ErrNotFound) {
		return answerIncidentNotFound.send(c)
	}
	if err != nil {
		return incidentStorageError(c, "get incident for analysis stream", err)
	}
	requestOrg := storage.NormalizeOrgID(middleware.OrgFromContext(c))
	requestScope := tenancy.ScopeForWrite(store, requestOrg)
	if !requestScope.Contains(rec.OrgID) {
		return answerIncidentNotFound.send(c)
	}

	var body analyzeRequest
	_ = c.BodyParser(&body)
	requestedBy := body.RequestedBy

	events := make(chan core.AnalyzeEvent, 256)

	runCtx, cancel := context.WithTimeout(callerContext(c, context.Background()), analyzeRunTimeout)
	runCtx = agent.DecorateAIContext(runCtx, requestScope)
	if !analyzeAIEnabled(runCtx) {
		cancel()
		return aiOffResponse(c)
	}
	safego.Go("incident analysis", func() {
		defer cancel()
		defer close(events)

		obsCtx := core.WithAnalyzeObserver(runCtx, streamObserver{ch: events})
		var analysis *storage.AnalysisRecord
		var saveErr error
		runErr := safego.Call("incident analysis", func() (err error) {
			analysis, err, saveErr = runAndPersistAnalysis(obsCtx, rec, requestedBy)
			return err
		})

		term := core.AnalyzeEvent{At: time.Now().UTC(), Kind: core.AnalyzeEventRunFinished}
		if analysis != nil {
			term.AnalysisID = analysis.ID
			term.DurationMs = analysis.DurationMs
		}
		switch {
		case saveErr != nil:
			log.Printf("incident admin storage failure: operation=%q error=%v", "save streamed analysis", utils.SafeErrorText(saveErr))
			term.Kind = core.AnalyzeEventRunFailed
			term.Error = internalServerErrorMessage
		case runErr != nil:
			term.Kind = core.AnalyzeEventRunFailed
			term.Error = analysisFailure(runErr)
		}
		sendTerminalAnalyzeEvent(runCtx, events, term)
	})

	c.Set(fiber.HeaderContentType, "text/event-stream")
	c.Set(fiber.HeaderCacheControl, "no-cache")
	c.Set(fiber.HeaderConnection, "keep-alive")
	// nginx and friends buffer proxied responses by default, which would hold
	// the whole stream until the run ends and defeat the point.
	c.Set("X-Accel-Buffering", "no")

	c.Context().SetBodyStreamWriter(safego.Stream("incident analysis stream", func(w *bufio.Writer) {
		for ev := range events {
			b, mErr := json.Marshal(ev)
			if mErr != nil {
				continue
			}
			if _, wErr := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Kind, b); wErr != nil {
				break
			}
			if fErr := w.Flush(); fErr != nil {
				break
			}
		}
		// Keep draining after a write failure so the producing goroutine is
		// never left blocked on a channel nobody reads.
		for range events {
		}
	}))
	return nil
}

func (i *IncidentAdminController) listAnalyses(c *fiber.Ctx) error {
	store := services.Storage()
	if store == nil {
		return c.JSON(fiber.Map{"analyses": []any{}})
	}
	id := c.Params("id")
	recs, more, err := readAnalyses(parsePageSize(c.Query("limit")), func(from, count int) ([]*storage.AnalysisRecord, error) {
		recs, err := store.ListAnalysesByIncident(id, from+count)
		return recs[min(from, len(recs)):], err
	})
	if err != nil {
		return incidentStorageError(c, "list incident analyses", err)
	}
	return sendRecord(c, fiber.Map{"analyses": recs, "more": more})
}

func (i *IncidentAdminController) listAllAnalyses(c *fiber.Ctx) error {
	store := services.Storage()
	if store == nil {
		return c.JSON(fiber.Map{"analyses": []any{}, "total": 0})
	}
	// Preferred path: the backend implements the pager capability, so we render
	// a page from ONE bounded query plus ONE cheap count query and never load
	// the whole vs_analyses table. Postgres (unbounded) and the file/memory
	// backends (already capped) all implement it.
	if pager, ok := store.(storage.AnalysisPager); ok {
		total, err := pager.CountAnalyses()
		if err != nil {
			return incidentStorageError(c, "count analyses", err)
		}
		size := parsePageSize(c.Query("page_size"))
		offset, page := pageOffset(c.Query("page"), c.Query("offset"), size)
		recs, more, err := readAnalyses(size, func(from, count int) ([]*storage.AnalysisRecord, error) {
			return pager.ListAnalysesPage(offset+from, count)
		})
		if err != nil {
			return incidentStorageError(c, "list analyses page", err)
		}
		return sendRecord(c, pagedAnalysisResponse(recs, more, total, offset, size, page))
	}
	// Fallback for backends without the pager capability (the redis stub): a
	// BOUNDED read so it can never load the whole table. Legacy shape (just
	// analyses) — the caller-supplied limit is clamped to one page.
	recs, _, err := readAnalyses(parsePageSize(c.Query("limit")), func(from, count int) ([]*storage.AnalysisRecord, error) {
		recs, err := store.ListAnalyses(from + count)
		return recs[min(from, len(recs)):], err
	})
	if err != nil {
		return incidentStorageError(c, "list analyses", err)
	}
	return sendRecord(c, fiber.Map{"analyses": recs, "total": len(recs)})
}

// readAnalyses loads one page of at most size analyses, a few at a time, and
// ends it early when it has enough bytes. more reports that others may follow.
func readAnalyses(size int, read func(from, count int) ([]*storage.AnalysisRecord, error)) (page []*storage.AnalysisRecord, more bool, err error) {
	page = []*storage.AnalysisRecord{}
	for used := 0; len(page) < size; {
		step := firstAnalysisStep
		if len(page) > 0 {
			step = min(max((maxAnalysisPageBytes-used)/(used/len(page)), 1), largestAnalysisStep)
		}
		step = min(step, size-len(page))
		recs, err := read(len(page), step)
		if err != nil {
			return nil, false, err
		}
		for _, rec := range recs {
			if used += analysisBytes(rec); used > maxAnalysisPageBytes && len(page) > 0 {
				return page, true, nil
			}
			page = append(page, rec)
		}
		if len(recs) < step {
			return page, false, nil
		}
	}
	return page, true, nil
}

// analysisBytes is about the size of an analysis in an answer. The finding is
// taken from the response, so it is counted as another one.
func analysisBytes(rec *storage.AnalysisRecord) int {
	size := 1<<10 + 2*len(rec.RawResponse)
	for _, call := range rec.ToolCalls {
		size += len(call.Args) + len(call.Output)
	}
	return size
}

func (i *IncidentAdminController) getAnalysis(c *fiber.Ctx) error {
	store := services.Storage()
	if store == nil {
		return answerNoStorage.send(c)
	}
	rec, err := store.GetAnalysis(c.Params("analysis_id"))
	if errors.Is(err, storage.ErrNotFound) {
		return answerAnalysisNotFound.send(c)
	}
	if err != nil {
		return incidentStorageError(c, "get analysis", err)
	}
	return sendRecord(c, rec)
}

func (i *IncidentAdminController) deleteAnalysis(c *fiber.Ctx) error {
	store := services.Storage()
	if store == nil {
		return answerNoStorage.send(c)
	}
	if err := store.DeleteAnalysis(c.Params("analysis_id")); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return answerAnalysisNotFound.send(c)
		}
		if errors.Is(err, storage.ErrReadOnlyAnalysis) {
			return refusal{fiber.StatusConflict, "read_only", "This analysis belongs to an earlier installation and can't be changed."}.send(c)
		}
		return incidentStorageError(c, "delete analysis", err)
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// snapshotFromIncident flattens a stored IncidentRecord into the
// analyze agent's input contract, without the acknowledge link. Service and severity go through the shared
// extraction so the snapshot matches what the list and the detail show.
func snapshotFromIncident(rec *storage.IncidentRecord, requestedBy string) core.AnalyzeIncidentSnapshot {
	return core.AnalyzeIncidentSnapshot{
		IncidentID:  rec.ID,
		Title:       rec.Title,
		Service:     services.ServiceLabel(rec),
		Source:      rec.Source,
		Severity:    services.ExtractSeverity(rec.Content),
		Resolved:    rec.Resolved,
		CreatedAt:   rec.CreatedAt,
		AckedAt:     rec.AckedAt,
		ResolvedAt:  rec.ResolvedAt,
		Content:     storage.ShownContent(rec.Content),
		RequestedBy: requestedBy,
	}
}

// rawJSONOrString adapts a tool's captured text to a json.RawMessage field.
//
// RawMessage validates on marshal, so a non-JSON value here fails the marshal
// of the ENTIRE analysis record and the run is lost at save. Two real sources
// of non-JSON: capOutput truncates an oversized envelope mid-structure, and a
// tool may simply return plain text. Neither is worth discarding an expensive
// analysis over, so anything unparseable is stored as a JSON string instead.
func rawJSONOrString(s string) json.RawMessage {
	if s == "" {
		return nil
	}
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	b, err := json.Marshal(s)
	if err != nil {
		return nil
	}
	return json.RawMessage(b)
}

func toolCallsFromCore(traces []core.ToolCallTrace) []storage.AnalysisToolCall {
	if len(traces) == 0 {
		return nil
	}
	out := make([]storage.AnalysisToolCall, 0, len(traces))
	for _, t := range traces {
		out = append(out, storage.AnalysisToolCall{
			Name:       t.Name,
			Args:       rawJSONOrString(t.Args),
			Output:     rawJSONOrString(t.Output),
			DurationMs: t.DurationMs,
			Error:      t.Error,
		})
	}
	return out
}
