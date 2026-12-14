import { useMemo, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import {
  keepPreviousData,
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  type InfiniteData,
} from "@tanstack/react-query";
import { Check, Eye, Loader2, Trash2 } from "lucide-react";
import { api, type Pattern, type PatternIndex } from "@/lib/api";
import { displayService, fmtAbs, fmtRel } from "@/lib/format";
import { useTableKeys } from "@/lib/hooks";
import { TopBar } from "@/components/TopBar";
import { Pill, VerdictPill } from "@/components/Pill";
import { InfoHint } from "@/components/InfoHint";
import { ReadinessProgress } from "@/components/ReadinessProgress";
import { AutoRefreshControl } from "@/components/AutoRefreshControl";
import { useAutoRefresh } from "@/lib/useAutoRefresh";
import { EmptyState } from "@/components/feedback";
import { SegmentedControl } from "@/components/SegmentedControl";
import { FilterBar } from "@/components/FilterBar";
import { SearchInput } from "@/components/SearchInput";
import { PeekPanel } from "@/components/PeekPanel";
import { PatternBaselines } from "@/components/PatternBaselines";
import { SkRows } from "@/components/Skeleton";
import { RetryableError } from "@/components/RetryableError";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { ReassignModal, ServiceCell } from "@/components/ServiceCell";
import {
  BulkActionBar,
  RowSelectCheckbox,
  SelectAllCheckbox,
} from "@/components/BulkActionBar";
import {
  useIntelLicensed,
  useLearnExclusions,
} from "@/lib/useLearnExclusions";
import {
  countExcluded,
  filterByScope,
  isExclusionScope,
  SCOPE_PARAM,
} from "@/lib/rowActions";
import { buildLogsBulkActions } from "@/lib/bulkSelect";
import { useBulkSelection } from "@/lib/useBulkSelection";
import { Pagination } from "@/components/Pagination";
import { usePagination } from "@/lib/pagination";
import { SortHeader } from "@/components/SortHeader";
import { nextSort, sortSignature, type SortState } from "@/lib/sortRows";
import { useToast } from "@/components/toastContext";
import { ActiveFilterChips, FilterPanel } from "@/components/FilterPanel";
import { ServiceGroupedRows } from "@/components/ServiceGroupRows";
import {
  applyFacets,
  facetChips,
  facetViews,
  type FacetDef,
  withoutFacets,
} from "@/lib/listFilters";
import { useFacetFilters } from "@/lib/useFacetFilters";
import { GROUP_BY_SERVICE, GROUP_PARAM } from "@/lib/serviceGroups";
import { useServiceGrouping } from "@/lib/useServiceGrouping";
import { scrollRailMask, useScrollEdges } from "@/lib/useScrollRail";

const LOG_FACETS: readonly FacetDef<Pattern>[] = [
  { id: "service", label: "Service", values: (p) => p.service ?? "", format: displayService },
  { id: "rule", label: "Rule", values: (p) => p.rule_name ?? "", format: (v) => v || "No rule" },
  { id: "source", label: "Source", values: (p) => p.source ?? "", format: (v) => v || "Unknown" },
  { id: "tag", label: "Tag", values: (p) => p.tags ?? [] },
];

const logService = (p: Pattern) => p.service ?? "";

// The list is paged on the server, so both sortable columns sort the whole set
// there; the browser keeps the order it receives.
type LogSortKey = "count" | "last_seen";
const DEFAULT_LOG_SORT: SortState<LogSortKey> = { key: "count", dir: "desc" };

// Data columns after the optional checkbox: Action, Service, Template, Count,
// Last seen, Normal, Verdict. The empty, skeleton and group rows span them.
const LOG_DATA_COLUMNS = 7;

// uniqueById joins the loaded pages and drops a row already seen on an earlier
// page. A refetch re-reads every page while counts and last-seen stamps move,
// so one pattern can land on two pages; the first (earlier) copy wins.
function uniqueById(pages: readonly PatternIndex[]): Pattern[] {
  const seen = new Set<string>();
  const out: Pattern[] = [];
  for (const page of pages) {
    for (const p of page.patterns) {
      if (seen.has(p.id)) continue;
      seen.add(p.id);
      out.push(p);
    }
  }
  return out;
}

// Verdict filter is URL-synced via SegmentedControl. "uncurated" is a real
// sentinel value mapping to verdict === "" — never an <option value="">
// duplicate (the old select had two empty options fighting).
const VERDICT_PARAM = "verdict";

function matchesVerdict(p: Pattern, v: string): boolean {
  switch (v) {
    case "uncurated":
      return p.verdict === "";
    case "known":
      return p.verdict === "known";
    case "spike":
      return p.verdict === "spike";
    default:
      return true; // "all"
  }
}

type VerdictVars = { id: string; verdict: string };

// noPatternsHint explains an empty log catalog without claiming logs are being
// catalogued: the agent learns only the lines that match its learning pattern
// and skips the rest, so a healthy service can read logs and learn nothing.
function noPatternsHint(pattern: string): string {
  const which = pattern
    ? `the learning pattern ${pattern} (agent.regex.default_pattern)`
    : "the learning pattern (agent.regex.default_pattern)";
  return `The agent learns only log lines that match ${which}; other lines are read and skipped. If logs are flowing but nothing appears, they may not match it.`;
}

export function PatternsPage() {
  // The table's own sideways scroller: its hidden edge fades on a phone.
  const tableScroll = useScrollEdges<HTMLDivElement>();
  const tableMask = scrollRailMask(tableScroll.edges);
  const qc = useQueryClient();
  const toast = useToast();
  const [params, setParams] = useSearchParams();
  const verdictFilter = params.get(VERDICT_PARAM) ?? "all";
  const scope = isExclusionScope(params.get(SCOPE_PARAM));

  const refresh = useAutoRefresh();
  // The pattern list is served as bounded pages (a cheap total + one page of
  // learned patterns) instead of the whole catalog, mirroring the analyses
  // list. The sort is part of the query key, so changing it refetches from
  // offset 0 in the new server order; the filter/search below operates over
  // what is loaded, and "Load more" pulls the next page on demand.
  // The configured learning pattern explains an empty catalog: only matching
  // lines are learned. Shares the ["agent-config"] cache with the shell.
  const agentConfigQ = useQuery({
    queryKey: ["agent-config"],
    queryFn: api.getAgentConfig,
    staleTime: 60_000,
    retry: 1,
  });
  const learningPattern = agentConfigQ.data?.regex?.default_pattern?.trim() || "";

  const [sort, setSort] = useState<SortState<LogSortKey>>(DEFAULT_LOG_SORT);
  const patternsKey = ["patterns-all", sort.key, sort.dir] as const;
  const patternsQ = useInfiniteQuery({
    queryKey: patternsKey,
    queryFn: ({ pageParam }) =>
      api.listPatternsIndex({ offset: pageParam, sort: sort.key, dir: sort.dir }),
    initialPageParam: 0,
    // next_offset is the resume cursor; null/undefined means no more rows.
    getNextPageParam: (last) => last.next_offset ?? undefined,
    refetchInterval: refresh.refetchInterval,
    // A sort change keeps the previous order on screen (marked busy) until
    // page 1 of the new order lands, so the total and actions do not blink.
    placeholderData: keepPreviousData,
  });
  const {
    isLoading,
    isError,
    error,
    refetch,
    isRefetching,
    fetchNextPage,
    hasNextPage,
    isFetchingNextPage,
    isPlaceholderData,
  } = patternsQ;

  // Accumulate the loaded pages into a single list; total comes from the first
  // page (the true whole-set count, never data.length). The server ships only
  // one bounded page up front, so a large learned catalog never loads whole.
  const data = useMemo<Pattern[] | undefined>(() => {
    const pages = patternsQ.data?.pages;
    if (!pages || pages.length === 0) return undefined;
    return uniqueById(pages);
  }, [patternsQ.data]);
  const total = patternsQ.data?.pages[0]?.total;

  const [q, setQ] = useState("");
  const [peekId, setPeekId] = useState<string | null>(null);
  // Bulk reassign: the selected pattern ids captured when "Assign to service"
  // is picked in the action bar (null = modal closed). Reassign is one flow for
  // one row or many — a single-row correction is just a one-row selection.
  const [reassignMatches, setReassignMatches] = useState<string[] | null>(null);
  const [confirmReset, setConfirmReset] = useState(false);

  // Disable-Learn control. Log learning is OSS, so listPatterns
  // succeeds regardless of license — an explicit enterprise probe decides
  // whether the surface is licensed. Exclusion here is at the per-PATTERN grain:
  // ignoring one log pattern holds out ONLY that pattern, keyed on its
  // stable id — the log analogue of the metric/trace per-signal exclusion
  // (whole-service exclusion still lives on the service detail page). The action
  // lives in the checkbox action bar (Ignore/Resume) and renders only for a
  // licensed admin (runtime:manage); it is absent on community / OSS and hidden
  // from a viewer (excl.visible).
  const licensed = useIntelLicensed();
  const excl = useLearnExclusions(licensed);

  // ----- inline verdict mutation: optimistic with rollback + Undo ---------
  const verdictMutation = useMutation<
    Pattern,
    Error,
    VerdictVars,
    { key: readonly unknown[]; prev?: InfiniteData<PatternIndex> }
  >({
    mutationFn: ({ id, verdict }) => api.updatePattern(id, { verdict }),
    onMutate: async ({ id, verdict }) => {
      // Patch the list the operator is looking at (the active sort's cache).
      const key = patternsKey;
      await qc.cancelQueries({ queryKey: ["patterns-all"] });
      const prev = qc.getQueryData<InfiniteData<PatternIndex>>(key);
      qc.setQueryData<InfiniteData<PatternIndex>>(key, (old) =>
        old
          ? {
              ...old,
              pages: old.pages.map((page) => ({
                ...page,
                patterns: page.patterns.map((p) =>
                  p.id === id ? { ...p, verdict } : p,
                ),
              })),
            }
          : old,
      );
      return { key, prev };
    },
    onError: (err, vars, ctx) => {
      if (ctx?.prev) qc.setQueryData(ctx.key, ctx.prev);
      toast.push({
        tone: "error",
        title: "Verdict update failed",
        description: err.message,
        action: { label: "Retry", onClick: () => verdictMutation.mutate(vars) },
      });
    },
    onSuccess: (_data, vars, ctx) => {
      const prevVerdict =
        ctx?.prev?.pages
          .flatMap((p) => p.patterns)
          .find((p) => p.id === vars.id)?.verdict ?? "";
      toast.push({
        tone: "ok",
        title:
          vars.verdict === "known"
            ? "Marked known"
            : vars.verdict === "spike"
              ? "Marked spike"
              : "Verdict cleared",
        action: {
          label: "Undo",
          onClick: () =>
            verdictMutation.mutate({ id: vars.id, verdict: prevVerdict }),
        },
      });
    },
    onSettled: () => {
      qc.invalidateQueries({ queryKey: ["patterns-all"] });
      // Keep the overview/detail readers of the bounded ["patterns"] query in
      // sync with the verdict change made here.
      qc.invalidateQueries({ queryKey: ["patterns"] });
    },
  });

  // ----- clear all logs: destructive reset of every learned log pattern -----
  const reset = useMutation({
    mutationFn: api.clearPatterns,
    onSuccess: (res) => {
      qc.invalidateQueries({ queryKey: ["patterns-all"] });
      qc.invalidateQueries({ queryKey: ["patterns"] });
      setConfirmReset(false);
      toast.push({
        tone: "ok",
        title: "Learned log patterns cleared",
        description: `${res.patterns} patterns removed — the agent relearns log patterns from scratch`,
      });
    },
    onError: (err) => {
      toast.push({
        tone: "error",
        title: "Clear all logs failed",
        description: err.message,
        action: { label: "Retry", onClick: () => reset.mutate() },
      });
    },
  });

  // ----- filtering ---------------------------------------------------------
  const facets = useFacetFilters(LOG_FACETS);
  const filtered = useMemo(() => {
    if (!data) return [];
    const needle = q.trim().toLowerCase();
    return applyFacets(data, LOG_FACETS, facets.selection).filter((p) => {
      if (!matchesVerdict(p, verdictFilter)) return false;
      if (!needle) return true;
      return (
        p.template.toLowerCase().includes(needle) ||
        (p.service ?? "").toLowerCase().includes(needle) ||
        p.id.toLowerCase().includes(needle) ||
        (p.rule_name ?? "").toLowerCase().includes(needle)
      );
    });
  }, [data, q, verdictFilter, facets.selection]);

  const counts = useMemo(() => {
    if (!data) return null;
    return {
      uncurated: data.filter((p) => p.verdict === "").length,
      known: data.filter((p) => p.verdict === "known").length,
      spike: data.filter((p) => p.verdict === "spike").length,
      all: data.length,
    };
  }, [data]);

  // ----- Active | Ignored scope --------------------------------------
  // A log row is "ignored" when its PATTERN is held out of learning (keyed
  // on the pattern's stable id). The scope control is gated on excl.visible —
  // absent for community / viewers, so scope stays "active" and nothing is
  // partitioned out. The server stays authority: this only re-partitions what
  // the loaded policy already reports.
  const isRowExcluded = (p: Pattern) => excl.isPatternExcluded(p.id);
  const scopeCounts = useMemo(
    () => ({
      active: filtered.length - countExcluded(filtered, isRowExcluded),
      ignored: countExcluded(filtered, isRowExcluded),
    }),
    // isRowExcluded closes over excl; recompute when the policy or list changes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [filtered, excl],
  );
  const scoped = useMemo(
    () =>
      excl.visible ? filterByScope(filtered, scope, isRowExcluded) : filtered,
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [filtered, scope, excl],
  );

  // Click-to-sort on the server: a fresh column starts descending, a second
  // click flips it. The rows stay in the order the server sent.
  const sortHeaderProps = (key: LogSortKey) => ({
    active: sort.key === key,
    dir: sort.key === key ? sort.dir : ("desc" as const),
    onSort: () => setSort((cur) => nextSort(cur, key)),
  });

  // ----- pagination (100/page) — resets to page 1 when the verdict filter,
  // scope tab, search, or sort changes so a filter never strands the operator
  // on an empty page.
  const listKey = `${verdictFilter}|${scope}|${q}|${facets.signature}|${sortSignature(sort)}`;
  const pg = usePagination(scoped, { resetKey: listKey });
  const grouping = useServiceGrouping(scoped, logService, listKey);
  // The rows actually on screen, in display order, for selection and j/k.
  const visibleRows = grouping.grouped ? grouping.visibleRows : pg.pageItems;

  // ----- selection + action bar -------------------------------------------
  // The checkbox selection is the ONE row-action model: a select-all checkbox
  // in the header, a checkbox per row, and an action bar that APPEARS when rows
  // are selected (no per-row ⋯ menu). Logs actions = relabel (Mark known / Clear
  // verdict, ungated) + Ignore/Resume (gated on the exclude surface) +
  // Assign-to-service (always — log attribution override is OSS). Selection
  // resets on verdict / scope / search / PAGE change.
  const bulkActions = buildLogsBulkActions({ scope, excludeVisible: excl.visible });
  const bulkEnabled = bulkActions.length > 0;
  const pageKeys = useMemo(() => visibleRows.map((p) => p.id), [visibleRows]);
  const bulk = useBulkSelection(
    pageKeys,
    `${listKey}|${grouping.grouped}|${pg.page}|${grouping.pagination.page}`,
  );

  const onBulkAction = (spec: { id: string }) => {
    const ids = bulk.selectedKeys;
    switch (spec.id) {
      case "reassign":
        // Open the picker for the selection; keep the selection until the modal
        // finishes (onDone clears it). Every other action fires immediately.
        setReassignMatches([...ids]);
        return;
      case "mark-known":
        ids.forEach((id) => verdictMutation.mutate({ id, verdict: "known" }));
        break;
      case "clear-verdict":
        ids.forEach((id) => verdictMutation.mutate({ id, verdict: "" }));
        break;
      case "ignore":
        excl.togglePatterns(ids, true);
        break;
      case "resume":
        excl.togglePatterns(ids, false);
        break;
    }
    bulk.clear();
  };

  const cols = LOG_DATA_COLUMNS + (bulkEnabled ? 1 : 0);

  // ----- keyboard: j/k rows · Enter view · K known -------------------------
  const keys = useTableKeys({
    size: visibleRows.length,
    onOpen: (i) => {
      const row = visibleRows[i];
      if (row) setPeekId(row.id);
    },
    extra: (key, index) => {
      const row = visibleRows[index];
      if (!row) return false;
      if (key === "K") {
        verdictMutation.mutate({ id: row.id, verdict: "known" });
        return true;
      }
      return false;
    },
  });

  // The PeekPanel owns Escape while open (document capture + stopPropagation).
  const onTableKeyDown = (e: React.KeyboardEvent) => {
    keys.containerProps.onKeyDown(e);
  };

  const peek = peekId ? (data ?? []).find((p) => p.id === peekId) : undefined;

  // The list endpoint strips `samples` and (on the Postgres backend) can carry
  // a leaner baseline set than the full record. So the peek fetches the SAME
  // detail the full page reads — the complete, correct pattern incl. samples,
  // every baseline, and the seasonal grid — keyed on the open pattern. The list
  // row is the graceful fallback for the header fields while the detail loads.
  const peekDetail = useQuery({
    queryKey: ["pattern", peekId],
    queryFn: () => api.getPattern(peekId as string),
    enabled: !!peekId,
  });
  const detail = peekDetail.data;

  return (
    <>
      <TopBar
        title="What the agent knows right now"
        subtitle={total != null ? `${total.toLocaleString()} log templates learned` : "The agent learns recurring message templates from your logs so it can spot new or unusual ones."}
        actions={
          <button
            className="btn btn-danger"
            disabled={reset.isPending || !data?.length}
            onClick={() => setConfirmReset(true)}
          >
            <Trash2 size={12} />
            Clear all logs
          </button>
        }
      />

      <main className="flex-1 overflow-auto p-4 lg:p-6">
        <FilterBar
          tabs={
            <SegmentedControl
              param={VERDICT_PARAM}
              defaultValue="all"
              aria-label="Verdict filter"
              options={[
                { value: "all", label: "All", badge: counts?.all },
                {
                  value: "uncurated",
                  label: "Still learning",
                  badge: counts?.uncurated,
                },
                { value: "known", label: "Known", badge: counts?.known },
              ]}
            />
          }
          search={
            <>
              <SearchInput
                value={q}
                onChange={setQ}
                className="w-full max-w-md sm:w-auto sm:flex-1"
                placeholder="Search template, service, id, or rule…"
              />
              <FilterPanel
                facets={facetViews(data ?? [], LOG_FACETS, facets.selection)}
                activeCount={facets.activeCount + (excl.visible && scope === "ignored" ? 1 : 0)}
                onToggle={facets.toggle}
                onClear={() =>
                  setParams(
                    (prev) => {
                      const next = withoutFacets(prev, LOG_FACETS);
                      if (excl.visible) next.delete(SCOPE_PARAM);
                      return next;
                    },
                    { replace: true },
                  )
                }
                controls={
                  excl.visible ? (
                    <SegmentedControl
                      param={SCOPE_PARAM}
                      defaultValue="active"
                      aria-label="Learning scope"
                      options={[
                        { value: "active", label: "Active", badge: scopeCounts.active },
                        { value: "ignored", label: "Ignored", badge: scopeCounts.ignored },
                      ]}
                    />
                  ) : undefined
                }
              />
            </>
          }
          actions={
            <>
              <SegmentedControl
                param={GROUP_PARAM}
                defaultValue={GROUP_BY_SERVICE}
                aria-label="List view"
                options={[
                  { value: GROUP_BY_SERVICE, label: "By service" },
                  { value: "flat", label: "Flat" },
                ]}
              />
              <AutoRefreshControl state={refresh} />
            </>
          }
        />
        <ActiveFilterChips
          chips={facetChips(LOG_FACETS, facets.selection)}
          onRemove={facets.toggle}
          onClear={facets.clear}
        />

        {isError ? (
          <RetryableError
            error={error}
            onRetry={() => refetch()}
            retrying={isRefetching}
            context="Couldn't load the pattern catalog"
          />
        ) : (
          <div className="card overflow-hidden">
            {bulkEnabled && bulk.count > 0 && (
              <BulkActionBar
                count={bulk.count}
                actions={bulkActions}
                onAction={onBulkAction}
                onClear={bulk.clear}
                busy={excl.busy || verdictMutation.isPending}
              />
            )}
            {/* On a phone the table scrolls sideways inside this box; the
                hidden side fades so the Count, Last seen and later columns
                read as reachable. On a desktop the table fits and nothing
                fades. */}
            <div
              ref={tableScroll.setRef}
              tabIndex={0}
              onKeyDown={onTableKeyDown}
              data-overflow-start={tableScroll.edges.start || undefined}
              data-overflow-end={tableScroll.edges.end || undefined}
              style={tableMask ? { maskImage: tableMask, WebkitMaskImage: tableMask } : undefined}
              className="max-h-[calc(100vh-180px)] overflow-auto"
            >
              <table
                className={`ddt transition-opacity motion-reduce:transition-none ${isPlaceholderData ? "opacity-60" : ""}`}
                aria-busy={isPlaceholderData}
              >
                <thead>
                  <tr>
                    {bulkEnabled && (
                      <th className="w-8">
                        <SelectAllCheckbox
                          state={bulk.headerState}
                          onChange={bulk.toggleAll}
                        />
                      </th>
                    )}
                    <th className="w-12 text-right">
                      <span className="sr-only">Action</span>
                    </th>
                    <th className="w-36">Service</th>
                    <th className="whitespace-nowrap">
                      Template
                      <InfoHint
                        label="About the Template"
                        text="A recurring log message the agent has learned. The parts that change from line to line — numbers, IDs, timestamps — are blanked out, so many similar lines group into one template instead of thousands of separate messages."
                        example="The lines 'user 8471 login failed' and 'user 22 login failed' both become the template 'user <*> login failed'."
                      />
                    </th>
                    <SortHeader
                      className="w-20 whitespace-nowrap text-right"
                      align="right"
                      label="Count"
                      hint={
                        <InfoHint
                          label="About the Count"
                          text="The total number of times the agent has seen this exact message shape since it started learning — a running lifetime total, not a per-check number."
                          example="12,480 means this template has matched 12,480 log lines so far."
                        />
                      }
                      {...sortHeaderProps("count")}
                    />
                    <SortHeader
                      className="w-28 whitespace-nowrap"
                      label="Last seen"
                      hint={
                        <InfoHint
                          label="About the Last seen"
                          text="When the agent last matched a log line to this pattern."
                        />
                      }
                      {...sortHeaderProps("last_seen")}
                    />
                    <th className="w-24 whitespace-nowrap text-right">
                      Normal
                      <InfoHint
                        label="About the Normal"
                        text="How often this message normally appears, as a per-second rate the agent learns from history (so it stays the same no matter how often the agent polls). 'Normal' is a small range, not an exact number. A tick that runs far above this learned range — several standard deviations — gets flagged as a possible spike."
                        example="'payment failed' normally runs ~1.3/s; if it suddenly jumps to ~40/s, that's many standard deviations above normal and the agent flags it as a spike."
                      />
                    </th>
                    <th className="w-24 whitespace-nowrap">
                      Verdict
                      <InfoHint
                        label="About the Verdict"
                        text="The agent's current label for this template. 'Still learning' = not reviewed yet, the agent is still working out what's normal — the count next to it (e.g. 40 / 100) shows how close it is to being treated as known automatically. 'Known' = an operator marked it as normal, so it won't raise an alert. 'Spike' = it recently showed up far more often than its usual range."
                        example="A login-error template shows 'Still learning 40 / 100' — 40 of the ~100 sightings it needs; once you're sure it's harmless you mark it 'Known' and it stops alerting, but if it later floods in it flips to 'Spike'."
                      />
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {isLoading && <SkRows rows={8} cols={cols} />}
                  {!isLoading && scoped.length === 0 && (
                    <tr>
                      <td colSpan={cols}>
                        {data && data.length === 0 ? (
                          <EmptyState
                            title="No patterns learned yet"
                            hint={noPatternsHint(learningPattern)}
                            action={
                              <Link className="btn" to="/agent/metrics">
                                Learning metrics or traces? See Metrics
                              </Link>
                            }
                          />
                        ) : scope === "ignored" ? (
                          <EmptyState
                            title="No patterns ignored"
                            hint="Select a noisy pattern and choose Ignore from the action bar and it moves here, held out of learning until you resume it."
                          />
                        ) : verdictFilter === "uncurated" && !q.trim() ? (
                          <EmptyState title="No patterns still learning — the catalog is fully labeled." />
                        ) : (
                          <EmptyState
                            title="No patterns match your filters"
                            hint="Try clearing the search or switching the verdict filter."
                          />
                        )}
                      </td>
                    </tr>
                  )}
                  <ServiceGroupedRows
                    grouped={grouping.grouped}
                    views={grouping.views}
                    flatRows={pg.pageItems}
                    colSpan={cols}
                    onToggle={grouping.toggle}
                    onShowMore={grouping.showMore}
                    renderRow={(p, i) => (
                    <tr key={p.id} {...keys.rowProps(i)}>
                      {bulkEnabled && (
                        <td className="w-8">
                          <RowSelectCheckbox
                            checked={bulk.isSelected(p.id)}
                            onChange={() => bulk.toggle(p.id)}
                            label={`Select pattern ${p.id}`}
                          />
                        </td>
                      )}
                      <td>
                        <div className="flex items-center justify-end gap-1">
                          <button
                            type="button"
                            className="btn p-1"
                            aria-label={`View pattern ${p.id}`}
                            title="View details"
                            onClick={() => setPeekId(p.id)}
                          >
                            <Eye size={14} aria-hidden />
                          </button>
                        </div>
                      </td>
                      <td className="font-mono text-2xs text-ink-300">
                        <ServiceCell
                          service={p.service}
                          sourceType="log"
                          match={p.id}
                        />
                      </td>
                      <td className="max-w-0">
                        <div
                          className="truncate font-mono text-2xs text-ink-200"
                          title={p.template}
                        >
                          {p.template}
                        </div>
                      </td>
                      <td className="text-right tabular-nums text-ink-100">
                        {p.count}
                      </td>
                      <td
                        className="whitespace-nowrap text-ink-300"
                        title={fmtAbs(p.last_seen)}
                      >
                        {fmtRel(p.last_seen)}
                      </td>
                      <td className="text-right tabular-nums text-ink-300">
                        ≈ {p.baseline_frequency.toFixed(1)}/s
                      </td>
                      <td>
                        <div className="flex items-center gap-2">
                          <VerdictPill verdict={p.verdict} />
                          {p.verdict === "" &&
                            p.readiness &&
                            !p.readiness.ready &&
                            p.readiness.needed > 0 && (
                              <span
                                className="inline-flex items-center gap-1.5"
                                title={`Seen ${p.readiness.seen} of ${p.readiness.needed} sightings needed before the agent treats this pattern as known`}
                              >
                                <span
                                  className="h-1 w-12 overflow-hidden rounded-full bg-ink-700"
                                  role="progressbar"
                                  aria-valuenow={p.readiness.seen}
                                  aria-valuemin={0}
                                  aria-valuemax={p.readiness.needed}
                                >
                                  <span
                                    className="block h-full rounded-full bg-accent transition-[width]"
                                    style={{
                                      width: `${Math.min(100, Math.round((p.readiness.seen / p.readiness.needed) * 100))}%`,
                                    }}
                                  />
                                </span>
                                <span className="text-2xs tabular-nums text-ink-400">
                                  {p.readiness.seen}
                                  <span className="text-ink-600">/</span>
                                  {p.readiness.needed}
                                </span>
                              </span>
                            )}
                        </div>
                      </td>
                    </tr>
                    )}
                  />
                </tbody>
              </table>
            </div>
            {grouping.grouped ? (
              <Pagination state={grouping.pagination} noun="services" />
            ) : (
              <Pagination state={pg} />
            )}
            {!isPlaceholderData && (isFetchingNextPage || hasNextPage) && (
              <div
                className="flex items-center justify-center gap-1.5 border-t border-ink-600 px-3 py-2 text-2xs text-ink-400"
                data-testid="pattern-load-more"
              >
                {isFetchingNextPage ? (
                  <>
                    <Loader2 size={12} className="animate-spin" />
                    Loading more…
                  </>
                ) : (
                  <button
                    type="button"
                    className="text-brand-300 hover:underline"
                    onClick={() => fetchNextPage()}
                  >
                    Load more ({total?.toLocaleString() ?? ""} total)
                  </button>
                )}
              </div>
            )}
          </div>
        )}
      </main>

      {/* Peek panel — inspect without losing list position. No sparkline:
          the API exposes no bucketed counts (UX_REDESIGN §3.5 ask #6), so the
          current count vs the learned-normal count tells the story. */}
      {peek && (
        <PeekPanel
          open
          onClose={() => setPeekId(null)}
          title={<span className="font-mono">{peek.id}</span>}
          footer={
            <Link
              to={`/agent/logs/${peek.id}`}
              className="btn"
              onClick={() => setPeekId(null)}
            >
              Open full page ↗
            </Link>
          }
        >
          <div className="space-y-4">
            <div className="flex items-center gap-2">
              <VerdictPill verdict={peek.verdict} />
              <span className="text-2xs text-ink-400">{peek.rule_name || "no rule"}</span>
            </div>

            <pre className="whitespace-pre-wrap break-words rounded-md border border-ink-600 bg-surface-sunken p-3 font-mono text-2xs leading-relaxed text-ink-100">
              {peek.template}
            </pre>

            <dl className="grid grid-cols-2 gap-x-4 gap-y-2 text-xs">
              <PeekFact label="Count">
                <span className="tabular-nums">{peek.count}</span>
              </PeekFact>
              <PeekFact label="To known">
                <ReadinessProgress readiness={peek.readiness} />
              </PeekFact>
              <PeekFact label="First seen">
                <span title={fmtAbs(peek.first_seen)}>
                  {fmtRel(peek.first_seen)}
                </span>
              </PeekFact>
              <PeekFact label="Last seen">
                <span title={fmtAbs(peek.last_seen)}>
                  {fmtRel(peek.last_seen)}
                </span>
              </PeekFact>
              <PeekFact label="Service">{displayService(peek.service)}</PeekFact>
              <PeekFact label="Rule">{peek.rule_name || "—"}</PeekFact>
              <PeekFact label="Source">{peek.source || "—"}</PeekFact>
              <PeekFact label="Tags">
                {peek.tags && peek.tags.length > 0 ? (
                  <span className="flex flex-wrap gap-1">
                    {peek.tags.map((t) => (
                      <Pill key={t} tone="accent">
                        {t}
                      </Pill>
                    ))}
                  </span>
                ) : (
                  "—"
                )}
              </PeekFact>
            </dl>

            <div className="border-t border-ink-600 pt-3">
              <div className="mb-2 text-2xs uppercase tracking-wider text-ink-400">
                What's normal
              </div>
              {peekDetail.isLoading ? (
                <p className="text-2xs text-ink-400">Loading baselines…</p>
              ) : (
                <PatternBaselines
                  frequency={
                    detail?.baseline_frequency ?? peek.baseline_frequency
                  }
                  variance={detail?.baseline_variance ?? peek.baseline_variance}
                  avg={detail?.baseline_avg ?? peek.baseline_avg}
                  seasonal={detail?.seasonal ?? peek.seasonal}
                />
              )}
            </div>

            <div className="border-t border-ink-600 pt-3">
              <div className="mb-1 text-2xs uppercase tracking-wider text-ink-400">
                Example log line
              </div>
              {peekDetail.isLoading ? (
                <p className="text-2xs text-ink-400">Loading example…</p>
              ) : detail?.samples && detail.samples.length > 0 ? (
                <pre className="overflow-auto whitespace-pre-wrap break-words rounded-md border border-ink-600 bg-surface-sunken p-3 font-mono text-2xs leading-relaxed text-ink-100">
                  {detail.samples[detail.samples.length - 1]}
                </pre>
              ) : (
                <p className="text-xs text-ink-400">No example captured yet</p>
              )}
            </div>

            <div className="flex flex-wrap gap-2 border-t border-ink-600 pt-3">
              <button
                aria-label={`Mark pattern ${peek.id} as known`}
                className="btn"
                disabled={peek.verdict === "known"}
                onClick={() =>
                  verdictMutation.mutate({ id: peek.id, verdict: "known" })
                }
              >
                <Check size={12} /> Mark known
              </button>
              <button
                aria-label={`Clear verdict for pattern ${peek.id}`}
                className="btn"
                disabled={peek.verdict === ""}
                onClick={() =>
                  verdictMutation.mutate({ id: peek.id, verdict: "" })
                }
              >
                Clear verdict
              </button>
            </div>
          </div>
        </PeekPanel>
      )}

      {confirmReset && (
        <ConfirmDialog
          title="Clear all learned log patterns"
          message="This removes ALL learned log patterns and resets the miner, so the agent relearns log patterns from scratch on the next tick. Discovered services are left untouched. This cannot be undone."
          confirmLabel="Clear all logs"
          tone="danger"
          busy={reset.isPending}
          error={reset.error}
          onConfirm={() => reset.mutate()}
          onClose={() => setConfirmReset(false)}
        />
      )}

      {/* Reassign picker — opened from the "Assign to service" action in the
          checkbox action bar; reassigns the selected pattern(s). */}
      {reassignMatches && (
        <ReassignModal
          sourceType="log"
          matches={reassignMatches}
          invalidateKeys={[["patterns-all"], ["patterns"]]}
          onClose={() => setReassignMatches(null)}
          onDone={() => bulk.clear()}
        />
      )}
    </>
  );
}

function PeekFact({
  label,
  children,
}: {
  label: string;
  children: React.ReactNode;
}) {
  return (
    <div className="min-w-0">
      <dt className="text-2xs uppercase tracking-wider text-ink-400">
        {label}
      </dt>
      <dd className="mt-0.5 min-w-0 [overflow-wrap:anywhere] font-mono text-xs text-ink-100">
        {children}
      </dd>
    </div>
  );
}
