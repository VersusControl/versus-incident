import { useEffect, useMemo, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  type InfiniteData,
} from "@tanstack/react-query";
import {
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  Eye,
  Info,
  Loader2,
  UserPlus,
} from "lucide-react";
import { api, type IncidentIndex, type IncidentSummary, type IntakeSettings, type OriginCounts } from "@/lib/api";
import { channelName, deliveryErrorLabel, deliveryErrorText, deliveryNotes, deliveryStatusLabel, hasDeliveryError, notifyStatusDisplay } from "@/lib/incidentPresentation";
import { countWindowLabel } from "@/lib/countWindow";
import { countsUnavailable, staleCountHint } from "@/lib/incidentCounts";
import { alertService, alertServiceWords, fmtAbs, fmtRel, incidentTitle, truncate } from "@/lib/format";
import { incidentSeverity } from "@/lib/severity";
import { useTableKeys } from "@/lib/hooks";
import {
  INCIDENT_STATUS_VALUES,
  filterIncidentsByText,
  incidentResetKey,
  matchesStatus,
  normalizeOrigin,
  originLabel,
  type IncidentStatusFilter,
} from "@/lib/incidentList";
import { usePagination } from "@/lib/pagination";
import { usePermission } from "@/lib/usePermission";
import { useBulkSelection } from "@/lib/useBulkSelection";
import { SortHeader } from "@/components/SortHeader";
import { tsValue, useSortableRows } from "@/lib/sortRows";
import { TopBar } from "@/components/TopBar";
import { Pill, SourceBadge } from "@/components/Pill";
import { EmptyState, EmptyValue } from "@/components/feedback";
import { AssignDialog } from "@/components/AssignDialog";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Pagination } from "@/components/Pagination";
import { PeekPanel, PeekField } from "@/components/PeekPanel";
import {
  BulkActionBar,
  RowSelectCheckbox,
  SelectAllCheckbox,
} from "@/components/BulkActionBar";
import { SegmentedControl } from "@/components/SegmentedControl";
import { FilterBar } from "@/components/FilterBar";
import { SearchInput } from "@/components/SearchInput";
import { SeverityBadge } from "@/components/SeverityBadge";
import { SkLine, SkRows } from "@/components/Skeleton";
import { RetryableError } from "@/components/RetryableError";
import { RefreshButton, REFRESH_FAILED_TEXT } from "@/components/RefreshButton";
import { ReportsButton } from "@/components/ReportsDialog";
import { RunAnalysisButton } from "@/components/RunAnalysisButton";
import { useToast } from "@/components/toastContext";
import { errorSentence } from "@/lib/plainText";

type StatusFilter = IncidentStatusFilter;

const STATUS_VALUES = INCIDENT_STATUS_VALUES;

// Column count for colSpan cells (skeleton / empty / notify-error rows):
// select · service · sev · when · title · channels · assigned · notify · status · id · actions
// Without the select column there is one fewer.
const COLS = 11;

// useDebounced returns a value that only updates after `delay` ms of no
// change — keeps server-side search from firing on every keystroke.
function useDebounced<T>(value: T, delay = 300): T {
  const [debounced, setDebounced] = useState(value);
  useEffect(() => {
    const t = setTimeout(() => setDebounced(value), delay);
    return () => clearTimeout(t);
  }, [value, delay]);
  return debounced;
}

// useIncidentIndex fetches the incident list one BOUNDED page at a time and
// accumulates the loaded pages into a single IncidentIndex. The server sends
// only the most-recent page plus the true whole-set counts, so
// the first render is fast on a 100k+ history; further chunks load on demand
// via the returned listQuery.fetchNextPage (wired to next_offset). Counts and
// total come from the first page — the true totals, never `incidents.length`.
function useIncidentIndex(
  useServerSearch: boolean,
  trimmed: string,
  origin: string,
) {
  const listQuery = useInfiniteQuery({
    queryKey: useServerSearch
      ? ["incident-index", "search", trimmed, origin]
      : ["incident-index", origin],
    queryFn: ({ pageParam }) =>
      useServerSearch
        ? api.searchIncidentsIndex(trimmed, { origin, offset: pageParam })
        : api.listIncidentsIndex({ origin, offset: pageParam }),
    initialPageParam: 0,
    // next_offset is the resume cursor; null/undefined means no more rows.
    getNextPageParam: (last) => last.next_offset ?? undefined,
  });

  // Flatten the loaded pages into the single-index shape the page already
  // consumes; counts/total come from the first page (the whole-set totals).
  const data = useMemo<IncidentIndex | undefined>(() => {
    const pages = listQuery.data?.pages;
    if (!pages || pages.length === 0) return undefined;
    const first = pages[0];
    return {
      incidents: pages.flatMap((p) => p.incidents),
      counts: first.counts,
      count_window: first.count_window,
      total: first.total,
    };
  }, [listQuery.data]);

  return {
    data,
    isLoading: listQuery.isLoading,
    isError: listQuery.isError,
    error: listQuery.error,
    refetch: listQuery.refetch,
    isRefetching: listQuery.isRefetching,
    listQuery,
  };
}

// WebhookAutoResolveToggle is the single interactive control on the webhook
// origin tab: the auto-resolve toggle, backed by GET/PUT
// /api/admin/incidents/intake-settings. It saves on toggle (there is one
// boolean, so no explicit Save button) and mirrors the report settings save
// flow — a toast on success/failure. It is only mounted on the webhook tab, so
// the intake request never fires on the AI-detected tab.
function WebhookAutoResolveToggle() {
  const canManage = usePermission("runtime:manage");
  const qc = useQueryClient();
  const toast = useToast();

  const intake = useQuery({
    queryKey: ["intake-settings"],
    queryFn: api.getIntakeSettings,
    staleTime: 30_000,
  });

  const save = useMutation({
    mutationFn: (s: IntakeSettings) => api.updateIntakeSettings(s),
    onSuccess: (saved) => {
      qc.setQueryData(["intake-settings"], saved);
      toast.push({ tone: "ok", title: "Intake settings saved" });
    },
    onError: (err) => {
      toast.push({
        tone: "error",
        title: "Couldn't save intake settings",
        description: errorSentence(err),
      });
    },
  });

  // Defaults ON — the backend default — until the current value loads.
  const value = intake.data?.auto_resolve_webhook ?? true;
  const busy = intake.isLoading || save.isPending;
  const locked = busy || !canManage;

  return (
    <label
      className="flex items-center gap-1.5 whitespace-nowrap text-sm text-ink-100"
      title="Webhook incidents are stored as resolved on arrival — alerting and on-call still fire. Default on."
    >
      <input
        type="checkbox"
        data-testid="intake-auto-resolve"
        checked={value}
        disabled={locked}
        aria-disabled={locked}
        onChange={(e) => save.mutate({ auto_resolve_webhook: e.target.checked })}
      />
      Auto-resolve
      {save.isPending && (
        <Loader2 size={13} className="animate-spin text-ink-400" />
      )}
    </label>
  );
}

// IncidentsPage shows the persisted incident history pulled from the
// storage backend. Newest first, with a URL-synced status filter
// (?status=, default open — the URL is the state, so tiles and banners can
// deep-link) and a free-text search. When the backend supports server-side
// search (Postgres), the query runs on the server; otherwise it falls back
// to filtering the already-loaded page client-side.
export function IncidentsPage() {
  const qc = useQueryClient();
  const toast = useToast();
  const canAct = usePermission("incidents:act");
  const cols = canAct ? COLS : COLS - 1;
  const [q, setQ] = useState("");
  const [params] = useSearchParams();
  const rawStatus = params.get("status") ?? "open";
  const status: StatusFilter = STATUS_VALUES.includes(
    rawStatus as StatusFilter,
  )
    ? (rawStatus as StatusFilter)
    : "open";
  // Origin tab: AI-detected is the high-signal DEFAULT so a flood of
  // webhook incidents never buries it; webhook is one click away. The
  // rows are fetched per-origin so the AI tab never loads the firehose.
  const origin = normalizeOrigin(params.get("origin"));

  // Dialog state lives at page level so the table-level keyboard shortcuts
  // (a = assign, r = resolve) can open them for the active row.
  const [assignFor, setAssignFor] = useState<IncidentSummary | null>(null);
  const [resolveFor, setResolveFor] = useState<IncidentSummary | null>(null);
  const [expandedNotify, setExpandedNotify] = useState<Set<string>>(
    () => new Set(),
  );
  // Peek + bulk state. The eye opens a detail slide-out (peekId); the action
  // bar's Assign/Resolve capture the current selection into these when picked
  // (null = closed), so a single-row action is just a one-row selection.
  const [peekId, setPeekId] = useState<string | null>(null);
  const [bulkAssignIds, setBulkAssignIds] = useState<string[] | null>(null);
  const [bulkResolveIds, setBulkResolveIds] = useState<string[] | null>(null);

  // Probe backend capabilities once; default to no server search until
  // known. The probe degrades silently — when it fails the page simply
  // keeps the client-side filter, which always works.
  const { data: caps } = useQuery({
    queryKey: ["capabilities"],
    queryFn: () => api.capabilities(),
    staleTime: 5 * 60_000,
  });
  const searchSupported = caps?.search ?? false;

  const debouncedQ = useDebounced(q, 300);
  // Untitled incidents DISPLAY as "#f9b0dadc" (incidentTitle), so pasting
  // that handle back into search must work — strip the "#" the backend
  // and the raw id don't have.
  const trimmed = debouncedQ.trim().replace(/^#/, "");
  const useServerSearch = searchSupported && trimmed !== "";

  const { data, isLoading, isError, error, refetch, isRefetching, listQuery } =
    useIncidentIndex(useServerSearch, trimmed, origin);
  // Per-origin OPEN counts drive the origin-tab badges and the top-bar
  // summary: the useful number on this page is how much work is waiting, not
  // how much has ever arrived. It also matches the Now page and the header
  // badge, which already read the open bucket, so no two surfaces disagree.
  // by_status is the authoritative per-origin × per-status breakdown the
  // status-tab counts read.
  // countsUnknown: the server has no count right now, so every count badge
  // shows "—" and no number is read from the response. A client-side text
  // filter still counts its own loaded rows, so it keeps its status badges.
  const countsUnknown = countsUnavailable(data?.counts, isError);
  // A failed request with nothing loaded shows the full error in place of the
  // table. A failed refresh (a refocus refetch or a later chunk) keeps the
  // loaded list and only flags the header's refresh button.
  const loadFailed = isError && !data;
  const refreshFailed = isError && !!data;
  const countHint = staleCountHint(data?.counts, isError);
  const byStatus = countsUnknown ? undefined : data?.counts?.by_status;
  const originCounts = byStatus?.open;

  const windowLabel = data
    ? countWindowLabel(data.count_window, "short")
    : undefined;

  // Roster lookups are shared by every row — resolve them once here.
  const teamsQ = useQuery({ queryKey: ["teams"], queryFn: api.listTeams });
  const membersQ = useQuery({
    queryKey: ["members"],
    queryFn: api.listMembers,
  });
  const teamById = useMemo(() => {
    const m = new Map<string, string>();
    for (const t of teamsQ.data ?? []) m.set(t.id, t.name);
    return m;
  }, [teamsQ.data]);
  const memberById = useMemo(() => {
    const m = new Map<string, string>();
    for (const x of membersQ.data ?? []) m.set(x.id, x.name);
    return m;
  }, [membersQ.data]);
  const rosterLoading = teamsQ.isLoading || membersQ.isLoading;

  // Text filter first (drives the client-side pagination of the VISIBLE rows),
  // then status. The COUNTS are server-authoritative (see below) — this filter
  // only decides which loaded rows render.
  const textFiltered = useMemo(
    // When the server already ran the text search, don't re-filter on text
    // (it matches fields the client can't see, e.g. payload body).
    () => filterIncidentsByText(data?.incidents, q, useServerSearch),
    [data?.incidents, q, useServerSearch],
  );

  // The text filter runs CLIENT-SIDE only when the backend has no server
  // search and a query is present; then the loaded page IS the whole capped
  // set (memory/file), so counting the filtered rows is correct. Otherwise
  // every count comes from the server's per-origin × per-status breakdown.
  const clientFiltering = !useServerSearch && trimmed !== "";

  const counts = useMemo(() => {
    const pick = (c?: OriginCounts) =>
      origin === "webhook" ? c?.webhook ?? 0 : c?.ai_detect ?? 0;
    if (byStatus && !clientFiltering) {
      return {
        open: pick(byStatus.open),
        acked: pick(byStatus.acked),
        resolved: pick(byStatus.resolved),
        all: pick(byStatus.all),
      };
    }
    return {
      open: textFiltered.filter((i) => matchesStatus(i, "open")).length,
      acked: textFiltered.filter((i) => matchesStatus(i, "acked")).length,
      resolved: textFiltered.filter((i) => matchesStatus(i, "resolved")).length,
      all: textFiltered.length,
    };
  }, [byStatus, clientFiltering, textFiltered, origin]);

  // Status badges: hidden while loading; "—" when the server has no count
  // (a tally of the loaded page would undercount); otherwise the number, with
  // the "Counted at" hint when it came from a stale server count.
  // A failed first load has no counts at all, so it shows "—" too; that also
  // keeps the tab bar the same width as when it holds numbers.
  const statusBadge = (key: keyof typeof counts) => ({
    badge:
      countsUnknown && (!data || !clientFiltering)
        ? null
        : !data
          ? undefined
          : counts[key],
    badgeTitle: clientFiltering ? undefined : countHint,
  });

  const filtered = useMemo(
    () => textFiltered.filter((i) => matchesStatus(i, status)),
    [textFiltered, status],
  );

  // Click-to-sort on When (by the real created_at timestamp, not the "2m ago"
  // string). Default: newest first, matching the incoming server order.
  const sorted = useSortableRows(
    filtered,
    { when: (i: IncidentSummary) => tsValue(i.created_at) },
    { key: "when", dir: "desc" },
  );

  // Paginate at 100/page AFTER filter/search. Reset to page 1 whenever the
  // origin tab, status filter, search text, or sort changes so a filter never
  // strands the operator on a now-empty page.
  const pg = usePagination(sorted.rows, {
    resetKey: `${incidentResetKey(origin, status, trimmed)}|${sorted.signature}`,
  });

  // Load-more on demand: the server ships only the most-recent page, so when
  // the operator pages to the last loaded window and the backend has more
  // rows (next_offset present), fetch the next chunk. Client-side filters can
  // hide every loaded row of a matching origin, so this also keeps loading
  // until a status/text filter finds matches or the history is exhausted —
  // always a bounded page at a time, never the whole table up front.
  const { fetchNextPage, hasNextPage, isFetchingNextPage } = listQuery;
  // Server-known count of rows matching the active (origin, status). When the
  // counts come straight from the server's by_status breakdown (not a
  // client-side text tally), this is authoritative — so a status with ZERO
  // matches (e.g. webhook + open, all auto-resolved) stops the walk instead of
  // paging through the whole history into a blank list. undefined while we're
  // filtering client-side (no authoritative server count) → keep old behavior.
  const knownMatchCount =
    byStatus && !clientFiltering ? counts[status] : undefined;
  useEffect(() => {
    if (
      pg.page >= pg.pageCount &&
      hasNextPage &&
      !isFetchingNextPage &&
      (knownMatchCount === undefined || filtered.length < knownMatchCount)
    ) {
      fetchNextPage();
    }
  }, [
    pg.page,
    pg.pageCount,
    hasNextPage,
    isFetchingNextPage,
    fetchNextPage,
    knownMatchCount,
    filtered.length,
  ]);

  // ----- selection + action bar -------------------------------------------
  // The SAME checkbox model the learned-signal tables use: a select-all
  // checkbox in the header, a checkbox per row, and a bar that APPEARS on
  // selection surfacing the per-row actions (Assign / Resolve) as bulk actions.
  // Selection resets on origin / status / search / PAGE change.
  const pageKeys = useMemo(() => pg.pageItems.map((i) => i.id), [pg.pageItems]);
  const bulk = useBulkSelection(
    pageKeys,
    `${incidentResetKey(origin, status, trimmed)}|${sorted.signature}|${pg.page}`,
  );
  const bulkActions = [
    { id: "assign", label: "Assign" },
    { id: "resolve", label: "Resolve" },
  ];

  // Resolve is optimistic (§2.4): cache flips immediately, rollback +
  // error toast with Retry on failure, invalidate on settle.
  const resolveMut = useMutation({
    mutationFn: (i: IncidentSummary) => api.resolveIncident(i.id),
    onMutate: async (i) => {
      setResolveFor(null);
      await qc.cancelQueries({ queryKey: ["incidents"] });
      await qc.cancelQueries({ queryKey: ["incident-index"] });
      // Two cache shapes carry incidents: the plain arrays behind
      // ["incidents"] (TopBar/Sidebar/Now badges, analyses lookup) and
      // this page's origin index behind ["incident-index"], which is an
      // infinite query holding pages of IncidentIndex. Flip the resolved
      // row in both, snapshotting each for rollback.
      const prevArrays = qc.getQueriesData<IncidentSummary[]>({
        queryKey: ["incidents"],
      });
      const prevIndex = qc.getQueriesData<InfiniteData<IncidentIndex>>({
        queryKey: ["incident-index"],
      });
      const flip = (x: IncidentSummary) =>
        x.id === i.id
          ? { ...x, resolved: true, resolved_at: new Date().toISOString() }
          : x;
      // NOTE: a queryKey predicate is a PREFIX match, so ["incidents"] also
      // selects ["incidents","counts"], which holds a counts OBJECT, and
      // ["incidents","list"]. Only the array-shaped caches can be mapped —
      // calling .map on the counts object threw inside onMutate and surfaced
      // as "Resolve failed: <x>.map is not a function" before the request was
      // ever sent.
      qc.setQueriesData<IncidentSummary[]>({ queryKey: ["incidents"] }, (old) =>
        Array.isArray(old) ? old.map(flip) : old,
      );
      qc.setQueriesData<InfiniteData<IncidentIndex>>(
        { queryKey: ["incident-index"] },
        (old) =>
          old
            ? {
                ...old,
                pages: old.pages.map((p) => ({
                  ...p,
                  incidents: p.incidents.map(flip),
                })),
              }
            : old,
      );
      return { prevArrays, prevIndex };
    },
    onError: (err, i, ctx) => {
      ctx?.prevArrays.forEach(([key, snap]) => qc.setQueryData(key, snap));
      ctx?.prevIndex.forEach(([key, snap]) => qc.setQueryData(key, snap));
      toast.push({
        tone: "error",
        title: "Resolve failed",
        description: errorSentence(err),
        action: { label: "Retry", onClick: () => resolveMut.mutate(i) },
      });
    },
    onSuccess: (_data, i) => {
      toast.push({
        tone: "ok",
        title: "Incident resolved",
        description: truncate(incidentTitle(i), 60),
      });
      qc.invalidateQueries({ queryKey: ["incident", i.id] });
    },
    onSettled: () => {
      qc.invalidateQueries({ queryKey: ["incidents"] });
      qc.invalidateQueries({ queryKey: ["incident-index"] });
    },
  });

  // j/k move the active row; Enter opens the peek (the eye's action) — the
  // row itself is not a navigation control. a/r act on the active row (modals
  // trap focus, so these can't fire while a dialog is open). Scoped to the
  // rendered page so navigation stays bounded on a multi-thousand-row history.
  const { containerProps, rowProps } = useTableKeys({
    size: pg.pageItems.length,
    onOpen: (i) => {
      const row = pg.pageItems[i];
      if (row) setPeekId(row.id);
    },
    extra: (key, i) => {
      const row = pg.pageItems[i];
      if (!row || !canAct) return;
      if (key === "a") {
        setAssignFor(row);
        return true;
      }
      if (key === "r" && !row.resolved) {
        setResolveFor(row);
        return true;
      }
    },
  });

  const toggleNotify = (id: string) =>
    setExpandedNotify((cur) => {
      const next = new Set(cur);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });

  // Map an id back to its row for the selection actions + peek. The whole
  // loaded set is the source so the peek survives a page/filter change.
  const byId = useMemo(() => {
    const m = new Map<string, IncidentSummary>();
    for (const i of data?.incidents ?? []) m.set(i.id, i);
    return m;
  }, [data?.incidents]);

  const onBulkAction = (spec: { id: string }) => {
    const ids = bulk.selectedKeys;
    if (ids.length === 0) return;
    if (spec.id === "assign") {
      // Keep the selection until the dialog finishes (onDone clears it).
      setBulkAssignIds([...ids]);
      return;
    }
    if (spec.id === "resolve") {
      // Resolve only the ones not already resolved; a confirm gates the write.
      const unresolved = ids.filter((id) => !byId.get(id)?.resolved);
      setBulkResolveIds(unresolved);
    }
  };

  const peek = peekId ? byId.get(peekId) : undefined;

  return (
    <>
      <TopBar
        title="Incidents"
        subtitle={
          refreshFailed
            ? REFRESH_FAILED_TEXT
            : windowLabel
              ? `counts over ${windowLabel}`
              : undefined
        }
        showCountWindow={false}
        control={
          <RefreshButton
            onRefresh={() => void refetch()}
            refreshing={isRefetching}
            failed={refreshFailed}
          />
        }
      />

      <main className="flex-1 overflow-auto p-4 lg:p-6">
        <FilterBar
          tabs={
            <>
              {/* Origin is the primary split: AI-detected (default) vs the
                  inbound webhook/alert firehose, each with its whole-set
                  count so neither buries the other. Grouped with status so
                  every tab sits together, before the search. */}
              <SegmentedControl
                param="origin"
                defaultValue="ai_detect"
                aria-label="Filter incidents by origin"
                options={[
                  {
                    value: "ai_detect",
                    label: originLabel("ai_detect"),
                    badge: countsUnknown ? null : originCounts?.ai_detect,
                    badgeTitle: countHint,
                  },
                  {
                    value: "webhook",
                    label: originLabel("webhook"),
                    badge: countsUnknown ? null : originCounts?.webhook,
                    badgeTitle: countHint,
                  },
                ]}
              />
              <SegmentedControl
                param="status"
                defaultValue="open"
                aria-label="Filter incidents by status"
                options={[
                  // Badges stay undefined until the query settles — counts
                  // computed from [] mid-load would render a false "0 = all
                  // quiet" row of badges next to skeleton rows.
                  { value: "open", label: "Open", ...statusBadge("open") },
                  { value: "acked", label: "Acked", ...statusBadge("acked") },
                  { value: "resolved", label: "Resolved", ...statusBadge("resolved") },
                  { value: "all", label: "All", ...statusBadge("all") },
                ]}
              />
            </>
          }
          search={
            <SearchInput
              value={q}
              onChange={setQ}
              ariaLabel="Search incidents"
              placeholder={
                searchSupported
                  ? "Search incidents (title, service, content)…"
                  : "Filter loaded incidents by id, title or service…"
              }
            />
          }
          actions={
            <>
              {/* Window-scoped incidents-analytics report — spans both origins,
                  so it lives in the toolbar, not on any one incident/tab.
                  Auto-resolve is a webhook-origin concept only, mounted only on
                  the webhook tab so no intake request fires on the AI tab. */}
              {origin === "webhook" && <WebhookAutoResolveToggle />}
              <ReportsButton />
            </>
          }
        />

        {loadFailed ? (
          <RetryableError
            context="Couldn't load incidents"
            error={error}
            onRetry={() => refetch()}
            retrying={isRefetching}
          />
        ) : (
          <div className="card overflow-hidden">
            {canAct && bulk.count > 0 && (
              <BulkActionBar
                count={bulk.count}
                actions={bulkActions}
                onAction={onBulkAction}
                onClear={bulk.clear}
                busy={resolveMut.isPending}
              />
            )}
            <div
              {...containerProps}
              role="region"
              aria-label="Incidents table — j/k to move, Enter to open"
              className="max-h-[calc(100vh-240px)] overflow-auto focus:outline-none focus-visible:ring-2 focus-visible:ring-link"
            >
              <table className="ddt">
                <thead>
                  <tr>
                    {canAct && (
                      <th className="w-8">
                        <SelectAllCheckbox
                          state={bulk.headerState}
                          onChange={bulk.toggleAll}
                        />
                      </th>
                    )}
                    <th className={canAct ? "w-24" : "w-12"} />
                    <th className="w-28">Service</th>
                    <th className="w-24">Severity</th>
                    <SortHeader
                      className="w-32"
                      label="When"
                      {...sorted.headerProps("when")}
                    />
                    <th>Title</th>
                    <th className="w-32">Channels</th>
                    <th className="w-32">Assigned</th>
                    <th className="w-24">Notify</th>
                    <th className="w-24">Status</th>
                    <th className="w-28">ID</th>
                  </tr>
                </thead>
                <tbody>
                  {isLoading && <SkRows rows={8} cols={cols} />}
                  {!isLoading &&
                    pg.pageItems.map((i, idx) => (
                      <IncidentRow
                        key={i.id}
                        i={i}
                        rowProps={rowProps(idx)}
                        teamById={teamById}
                        memberById={memberById}
                        rosterLoading={rosterLoading}
                        selectable={canAct}
                        cols={cols}
                        selected={bulk.isSelected(i.id)}
                        onToggleSelect={() => bulk.toggle(i.id)}
                        onPeek={() => setPeekId(i.id)}
                        notifyExpanded={expandedNotify.has(i.id)}
                        onToggleNotify={() => toggleNotify(i.id)}
                      />
                    ))}
                </tbody>
              </table>
            </div>
            {/* Outside the table's scroll area, so the words fit the card on a phone
                instead of centring across the table's full width. */}
            {!isLoading && filtered.length === 0 && (
              <div className="border-t border-ink-600 px-4 text-center" data-testid="incidents-empty">
                <EmptyState
                  title={
                    status === "open"
                      ? "No open incidents"
                      : "No incidents"
                  }
                  hint={
                    q
                      ? "Try clearing the search."
                      : status === "open"
                        ? "Nothing needs attention right now."
                        : status !== "all"
                          ? "Try a different status filter."
                          : "Once an alert fires, it'll show up here."
                  }
                />
              </div>
            )}
            <Pagination state={pg} />
            {(isFetchingNextPage || hasNextPage) && (
              <div
                className="flex items-center justify-center gap-1.5 border-t border-ink-600 px-3 py-2 text-2xs text-ink-400"
                data-testid="incident-load-more"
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
                    {typeof data?.total === "number"
                      ? `Load more (${data.total.toLocaleString()} in ${windowLabel})`
                      : "Load more"}
                  </button>
                )}
              </div>
            )}
            <div
              data-testid="incident-shortcuts"
              className="hidden gap-4 border-t border-ink-600 px-3 py-1.5 text-2xs text-ink-400 md:flex"
            >
              <span>j/k navigate</span>
              <span>Enter open</span>
              {canAct && <span>a assign</span>}
              {canAct && <span>r resolve</span>}
              <span>/ search</span>
            </div>
          </div>
        )}
      </main>

      {assignFor && (
        <AssignDialog
          incidentID={assignFor.id}
          initialTeamID={assignFor.assigned_team_id}
          initialMemberIDs={assignFor.assigned_member_ids}
          onClose={() => setAssignFor(null)}
        />
      )}
      {resolveFor && (
        <ConfirmDialog
          title="Resolve incident"
          message={
            <>
              Mark{" "}
              <span className="font-medium text-ink-50">
                {incidentTitle(resolveFor)}
              </span>{" "}
              as resolved? This stamps a resolved-at timestamp and cannot be
              undone from the UI today.
            </>
          }
          confirmLabel="Resolve"
          busy={resolveMut.isPending}
          onConfirm={() => resolveMut.mutate(resolveFor)}
          onClose={() => {
            if (!resolveMut.isPending) setResolveFor(null);
          }}
        />
      )}

      {/* Bulk assign — one team/member set applied to every selected incident,
          via the shared AssignDialog. onDone clears the selection. */}
      {bulkAssignIds && (
        <AssignDialog
          incidentID={bulkAssignIds}
          onClose={() => setBulkAssignIds(null)}
          onDone={() => bulk.clear()}
        />
      )}

      {/* Bulk resolve — a single confirm gates resolving the selection; each
          not-yet-resolved incident is resolved through the same mutation. */}
      {bulkResolveIds && (
        <ConfirmDialog
          title="Resolve incidents"
          message={
            bulkResolveIds.length === 0 ? (
              <>All selected incidents are already resolved.</>
            ) : (
              <>
                Mark{" "}
                <span className="font-medium text-ink-50">
                  {bulkResolveIds.length}
                </span>{" "}
                {bulkResolveIds.length === 1 ? "incident" : "incidents"} as
                resolved? This stamps a resolved-at timestamp and cannot be
                undone from the UI today.
              </>
            )
          }
          confirmLabel="Resolve"
          busy={resolveMut.isPending}
          onConfirm={() => {
            for (const id of bulkResolveIds) {
              const inc = byId.get(id);
              if (inc && !inc.resolved) resolveMut.mutate(inc);
            }
            setBulkResolveIds(null);
            bulk.clear();
          }}
          onClose={() => {
            if (!resolveMut.isPending) setBulkResolveIds(null);
          }}
        />
      )}

      {/* Peek — inspect an incident without leaving the list; the footer link
          opens the full incident page. */}
      {peek && (
        <PeekPanel
          open
          onClose={() => setPeekId(null)}
          title={truncate(incidentTitle(peek), 60)}
          footer={
            <Link
              to={`/incidents/${peek.id}`}
              className="btn"
              onClick={() => setPeekId(null)}
            >
              Open full page ↗
            </Link>
          }
        >
          <IncidentPeekBody
            i={peek}
            teamById={teamById}
            memberById={memberById}
            canAct={canAct}
            onAssign={() => {
              setPeekId(null);
              setAssignFor(peek);
            }}
            onResolve={() => {
              setPeekId(null);
              setResolveFor(peek);
            }}
          />
        </PeekPanel>
      )}
    </>
  );
}

// IncidentPeekBody — the read-only detail shown in the slide-out, plus the same
// Assign / Resolve actions the row offers so the peek is a full stand-in for the
// row.
function IncidentPeekBody({
  i,
  teamById,
  memberById,
  canAct,
  onAssign,
  onResolve,
}: {
  i: IncidentSummary;
  teamById: Map<string, string>;
  memberById: Map<string, string>;
  canAct: boolean;
  onAssign: () => void;
  onResolve: () => void;
}) {
  const statusLabel = i.resolved ? "resolved" : i.acked_at ? "acked" : "open";
  const statusTone = i.resolved ? "good" : i.acked_at ? "accent" : "bad";
  const teamName = i.assigned_team_id
    ? teamById.get(i.assigned_team_id)
    : undefined;
  const memberNames = (i.assigned_member_ids ?? []).map(
    (id) => memberById.get(id) ?? id.slice(0, 8),
  );
  const hasAssignment =
    !!i.assigned_team_id || (i.assigned_member_ids ?? []).length > 0;

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <Pill tone={statusTone}>{statusLabel}</Pill>
        <SourceBadge source={i.source} />
      </div>

      <dl className="grid grid-cols-2 gap-x-4 gap-y-2 text-xs">
        <PeekField label="Service">
          {alertServiceWords(i.service)}
        </PeekField>
        <PeekField label="When">
          <span title={fmtAbs(i.created_at)}>{fmtRel(i.created_at)}</span>
        </PeekField>
        <PeekField label="Channels">
          {i.channels_notified && i.channels_notified.length > 0 ? (
            <span className="flex flex-wrap gap-1">
              {i.channels_notified.map((c) => (
                <Pill key={c}>{channelName(c)}</Pill>
              ))}
            </span>
          ) : (
            "—"
          )}
        </PeekField>
        <PeekField label="Assigned">
          {hasAssignment ? (
            <span className="flex flex-wrap gap-1">
              {teamName && <Pill tone="accent">{teamName}</Pill>}
              {memberNames.map((n, idx) => (
                <Pill key={idx}>{n}</Pill>
              ))}
            </span>
          ) : (
            "—"
          )}
        </PeekField>
        <PeekField label="Notify">{notifyStatusDisplay(i) ? deliveryStatusLabel(notifyStatusDisplay(i)) : "—"}</PeekField>
        <PeekField label="ID">
          <span className="font-mono text-2xs" title={i.id}>
            {i.id.slice(0, 8)}
          </span>
        </PeekField>
      </dl>

      {hasDeliveryError(i) && i.notify_error && (
        <div className="rounded-control border border-sev-critical/40 bg-sev-critical/5 p-2 text-2xs text-sev-critical">
          <span className="font-semibold">{deliveryErrorLabel(i.notify_status)}:</span> <span className="whitespace-pre-line">{deliveryErrorText(i.notify_error)}</span>
        </div>
      )}

      {i.notify_status === "pending" && i.notify_error && (
        <p className="whitespace-pre-line break-words rounded-control bg-sev-warn/10 p-2 text-2xs text-ink-200">{deliveryErrorText(i.notify_error)}</p>
      )}

      {deliveryNotes(i.notify_notes).map(({ channel, note }) => (
        <p key={channel} className="break-words rounded-control bg-surface-sunken p-2 text-2xs text-ink-300">
          <span className="font-semibold">{channelName(channel)}:</span> {note}
        </p>
      ))}

      {canAct && (
        <div className="flex flex-wrap gap-2 border-t border-ink-600 pt-3">
          <button
            className="btn"
            aria-label="Assign team or member"
            onClick={onAssign}
          >
            <UserPlus size={12} aria-hidden />{" "}
            {hasAssignment ? "Change assignment" : "Assign"}
          </button>
          {/* Run analysis mirrors the detail page's action so an operator can
              trigger it from the list without opening the incident. */}
          <RunAnalysisButton incidentID={i.id} />
          <button
            className="btn"
            aria-label="Mark incident resolved"
            disabled={i.resolved}
            onClick={onResolve}
          >
            <CheckCircle2 size={12} aria-hidden /> Resolve
          </button>
        </div>
      )}
    </div>
  );
}

function IncidentRow({
  i,
  rowProps,
  teamById,
  memberById,
  rosterLoading,
  selectable,
  cols,
  selected,
  onToggleSelect,
  onPeek,
  notifyExpanded,
  onToggleNotify,
}: {
  i: IncidentSummary;
  rowProps: Record<string, unknown>;
  teamById: Map<string, string>;
  memberById: Map<string, string>;
  rosterLoading: boolean;
  selectable: boolean;
  cols: number;
  selected: boolean;
  onToggleSelect: () => void;
  onPeek: () => void;
  notifyExpanded: boolean;
  onToggleNotify: () => void;
}) {
  const status = i.resolved
    ? { label: "resolved", tone: "good" as const }
    : i.acked_at
      ? { label: "acked", tone: "accent" as const }
      : { label: "open", tone: "bad" as const };
  const teamName = i.assigned_team_id
    ? teamById.get(i.assigned_team_id)
    : undefined;
  const memberNames = (i.assigned_member_ids ?? []).map(
    (id) => memberById.get(id) ?? id.slice(0, 8),
  );
  const hasAssignment =
    !!i.assigned_team_id || (i.assigned_member_ids ?? []).length > 0;
  const notifyFailed = hasDeliveryError(i);
  const notes = deliveryNotes(i.notify_notes).map(({ channel, note }) => `${channelName(channel)}: ${note}`).join("\n");

  return (
    <>
      <tr {...rowProps}>
        {selectable && (
          <td className="w-8">
            <RowSelectCheckbox
              checked={selected}
              onChange={onToggleSelect}
              label={`Select incident ${i.id.slice(0, 8)}`}
            />
          </td>
        )}
        <td>
          <div className="flex justify-end gap-1">
            <button
              className="btn p-2"
              aria-label={`View incident ${i.id.slice(0, 8)}`}
              title="View details"
              onClick={onPeek}
            >
              <Eye size={12} aria-hidden />
            </button>
          </div>
        </td>
        <td>
          <span className="text-ink-200">{alertService(i.service)}</span>
        </td>
        <td>
          <SeverityBadge
            severity={incidentSeverity(
              null,
              i.highest_observed_severity,
              i.highest_notified_severity,
              i.severity,
            )}
          />
        </td>
        <td title={fmtAbs(i.created_at)}>{fmtRel(i.created_at)}</td>
        <td>
          {/* Origin is already split by the top tabs (AI-detected vs
              Webhook), so the per-row source chip is redundant here — the
              title stands alone. */}
          <div className="flex min-w-0 flex-col gap-0.5">
            <Link
              to={`/incidents/${i.id}`}
              className="truncate font-medium text-ink-50 hover:text-link hover:underline"
            >
              {truncate(incidentTitle(i), 80)}
            </Link>
            {!!i.detection_episode_id && (
              <span className="flex flex-wrap gap-x-3 text-2xs text-ink-400">
                <span>{(i.occurrence_count ?? 1).toLocaleString()} occurrences</span>
                {i.detection_last_seen && (
                  <span>last seen {fmtRel(i.detection_last_seen)}</span>
                )}
              </span>
            )}
          </div>
        </td>
        <td>
          <div className="flex flex-wrap gap-1">
            {(i.channels_notified ?? []).map((c) => (
              <Pill key={c}>{channelName(c)}</Pill>
            ))}
            {!i.channels_notified?.length && <EmptyValue label="None" />}
          </div>
        </td>
        <td>
          {hasAssignment ? (
            rosterLoading ? (
              <SkLine className="w-16" />
            ) : (
              <div className="flex flex-wrap gap-1">
                {teamName && <Pill tone="accent">{teamName}</Pill>}
                {memberNames.map((n, idx) => (
                  <Pill key={idx}>{n}</Pill>
                ))}
              </div>
            )
          ) : (
            <EmptyValue />
          )}
        </td>
        <td>
          {notifyFailed ? (
            <button
              aria-expanded={notifyExpanded}
              aria-controls={`notify-err-${i.id}`}
              aria-label={
                notifyExpanded
                  ? "Hide notification failure detail"
                  : "Show notification failure detail"
              }
              className="-m-1.5 rounded p-1.5"
              onClick={onToggleNotify}
            >
              <Pill tone="bad" className="gap-0.5 whitespace-nowrap">
                {deliveryStatusLabel(i.notify_status || "failed")}
                {notifyExpanded ? (
                  <ChevronUp size={10} aria-hidden />
                ) : !i.notify_status ? (
                  <EmptyValue />
                ) : i.notify_status === "sent" ? (
                  <Pill tone="good">sent</Pill>
                ) : (
                  <ChevronDown size={10} aria-hidden />
                )}
              </Pill>
            </button>
          ) : notifyStatusDisplay(i) === "nothing sent" ? (
            <span className="text-2xs text-ink-400">nothing sent</span>
          ) : i.notify_status ? (
            <span className="inline-flex items-center gap-1">
              <Pill tone="accent" className="whitespace-nowrap">{deliveryStatusLabel(i.notify_status)}</Pill>
              {notes && <span role="img" aria-label={notes} title={notes} className="text-ink-300"><Info size={12} aria-hidden /></span>}
            </span>
          ) : (
            <EmptyValue />
          )}
        </td>
        <td>
          <Pill tone={status.tone}>{status.label}</Pill>
        </td>
        <td className="font-mono text-2xs text-ink-400" title={i.id}>
          {i.id.slice(0, 8)}
        </td>
      </tr>
      {notifyFailed && notifyExpanded && (
        <tr id={`notify-err-${i.id}`}>
          <td
            colSpan={cols}
            className="bg-sev-critical/5 px-3 py-2 text-2xs text-sev-critical"
          >
            <span className="font-semibold">{deliveryErrorLabel(i.notify_status)}:</span>{" "}
            {i.notify_error ? <span className="whitespace-pre-line">{deliveryErrorText(i.notify_error)}</span> : "The reason was not recorded."}
          </td>
        </tr>
      )}
    </>
  );
}
