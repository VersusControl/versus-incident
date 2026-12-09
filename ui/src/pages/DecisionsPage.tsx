import { useEffect, useMemo, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import {
  useMutation,
  useQuery,
  useQueryClient,
  type UseQueryResult,
} from "@tanstack/react-query";
import {
  AlertTriangle,
  Database,
  Eraser,
  Eye,
  EyeOff,
  Send,
  Timer,
} from "lucide-react";
import clsx from "clsx";
import {
  api,
  type DetectEvent,
  type DetectStats,
  type ShadowEvent,
} from "@/lib/api";
import { fmtAbs, fmtRel, truncate } from "@/lib/format";
import { useTableKeys } from "@/lib/hooks";
import { buildSpikeRows, type SpikeRow } from "@/lib/spikeRows";
import { useBulkSelection } from "@/lib/useBulkSelection";
import { TopBar } from "@/components/TopBar";
import { Pill, VerdictPill } from "@/components/Pill";
import { SeverityBadge } from "@/components/SeverityBadge";
import { SegmentedControl } from "@/components/SegmentedControl";
import { FilterBar } from "@/components/FilterBar";
import { FilterPanel } from "@/components/FilterPanel";
import { SkRows } from "@/components/Skeleton";
import { RetryableError } from "@/components/RetryableError";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Pagination } from "@/components/Pagination";
import { PeekPanel, PeekField } from "@/components/PeekPanel";
import { SortHeader } from "@/components/SortHeader";
import { tsValue, useSortableRows } from "@/lib/sortRows";
import {
  BulkActionBar,
  RowSelectCheckbox,
  SelectAllCheckbox,
} from "@/components/BulkActionBar";
import { usePagination } from "@/lib/pagination";
import { useToast } from "@/components/toastContext";
import { EmptyState, EmptyValue } from "@/components/feedback";

type Tab = "detect" | "shadow" | "spike";

// Decisions — Detect + Shadow + Spike as TABS of one page (UX_REDESIGN §2.1).
// One mental model: what the agent decided (detect) / would have decided
// (shadow) / the log templates that surged past baseline (spike). The active
// tab lives in ?tab= so every view is shareable; legacy /detect and /shadow
// land here via App.tsx redirects with ?tab=.
export function DecisionsPage() {
  const [params] = useSearchParams();
  const [outcomeFilter, setOutcomeFilter] = useState<OutcomeFilter>("all");
  const raw = params.get("tab");
  const tab: Tab =
    raw === "shadow" ? "shadow" : raw === "spike" ? "spike" : "detect";

  useEffect(() => {
    if (tab !== "detect") setOutcomeFilter("all");
  }, [tab]);

  const detectStats = useQuery({
    queryKey: ["detect-stats"],
    queryFn: api.detectStats,
  });
  const shadowStats = useQuery({
    queryKey: ["shadow-stats"],
    queryFn: api.shadowStats,
  });

  // Spike count spans BOTH logs: shadow-mode "would have alerted" spikes AND
  // the detect-mode spikes the agent acted on (verdict_spike in detect stats).
  // The badge/subtitle wait until both stat queries settle so they never show
  // a partial (shadow-only) count.
  const spikeReady = shadowStats.data != null && detectStats.data != null;
  const spikeCount =
    (shadowStats.data?.verdict_spike ?? 0) +
    (detectStats.data?.["verdict_spike"] ?? 0);
  // Detect decisions are counted neutrally: with AI off the agent emits
  // templated alerts and makes no model call, so "AI calls" would overstate.
  const subtitle =
    tab === "detect"
      ? detectStats.data
        ? `${detectStats.data.events ?? 0} decisions audited`
        : undefined
      : tab === "spike"
        ? spikeReady
          ? `${spikeCount} spikes detected`
          : undefined
        : shadowStats.data
          ? `${shadowStats.data.events} entries · ${shadowStats.data.total_signals} signals`
          : undefined;

  return (
    <>
      <TopBar
        title="Decisions"
        subtitle={subtitle}
      />

      <main className="flex-1 overflow-auto p-6">
        <FilterBar
          tabs={
            <SegmentedControl
              param="tab"
              defaultValue="detect"
              aria-label="Decision log"
              options={[
                {
                  value: "detect",
                  label: "Detect",
                  badge: detectStats.data?.events,
                },
                {
                  value: "shadow",
                  label: "Shadow",
                  badge: shadowStats.data?.events,
                },
                {
                  value: "spike",
                  label: "Spike",
                  badge: spikeReady ? spikeCount : undefined,
                },
              ]}
            />
          }
          actions={
            tab === "detect" ? (
              <>
                <FilterPanel
                  facets={[]}
                  activeCount={outcomeFilter === "all" ? 0 : 1}
                  onToggle={() => {}}
                  onClear={() => setOutcomeFilter("all")}
                  controls={
                    <div
                      role="group"
                      aria-label="Outcome filter"
                      className="inline-flex flex-wrap gap-0.5 rounded-control border border-ink-500 bg-surface-raised p-0.5 text-xs"
                    >
                      {OUTCOMES.map((filter) => {
                        const count = detectStats.data
                          ? filter === "all"
                            ? (detectStats.data.events ?? 0)
                            : (detectStats.data[`outcome_${filter}`] ?? 0)
                          : undefined;
                        return (
                          <button
                            key={filter}
                            onClick={() => setOutcomeFilter(filter)}
                            aria-pressed={outcomeFilter === filter}
                            className={clsx(
                              "rounded px-3 py-1 transition-colors",
                              outcomeFilter === filter
                                ? "bg-accent-subtle text-ink-50"
                                : "text-ink-300 hover:text-ink-100",
                            )}
                          >
                            {OUTCOME_LABELS[filter]}
                            {count !== undefined && (
                              <span className="ml-1 text-2xs opacity-70">
                                ({count})
                              </span>
                            )}
                          </button>
                        );
                      })}
                    </div>
                  }
                />
                <LogActions key={tab} tab={tab} />
              </>
            ) : tab !== "spike" ? (
              // key={tab} resets confirm/mutation state when the tab flips so a
              // pending Clear dialog can never target the other log.
              <LogActions key={tab} tab={tab} />
            ) : undefined
          }
        />

        {tab === "detect" ? (
          <DetectTab
            filter={outcomeFilter}
            stats={detectStats}
          />
        ) : tab === "spike" ? (
          <SpikeTab />
        ) : (
          <ShadowTab />
        )}
      </main>
    </>
  );
}

// ---------------------------------------------------------------------------
// Clear for the ACTIVE tab's log. The audit found the mutation failing
// silently — every outcome now lands a toast, and Clear keeps its
// confirmation (on the accessible ConfirmDialog, no window.confirm).
// ---------------------------------------------------------------------------
function LogActions({ tab }: { tab: "detect" | "shadow" }) {
  const qc = useQueryClient();
  const toast = useToast();
  const [confirmClear, setConfirmClear] = useState(false);
  const name = tab === "detect" ? "Detect" : "Shadow";

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: [tab] });
    qc.invalidateQueries({ queryKey: [`${tab}-stats`] });
  };

  const clear = useMutation({
    mutationFn: tab === "detect" ? api.clearDetect : api.clearShadow,
    onSuccess: (r) => {
      invalidate();
      setConfirmClear(false);
      toast.push({
        tone: "ok",
        title: `${name} log cleared`,
        description: `${r.cleared} events removed from disk.`,
      });
    },
    onError: (err) => {
      // The dialog stays open with the inline error; the toast makes the
      // failure visible even if the operator already closed it.
      toast.push({
        tone: "error",
        title: `Couldn't clear the ${tab} log`,
        description: err instanceof Error ? err.message : String(err),
      });
    },
  });

  return (
    <>
      <button
        className="btn btn-danger"
        onClick={() => {
          clear.reset();
          setConfirmClear(true);
        }}
        disabled={clear.isPending}
      >
        <Eraser size={12} aria-hidden /> Clear
      </button>
      {confirmClear && (
        <ConfirmDialog
          title={`Clear ${tab} log`}
          message={
            <>
              This permanently removes every {tab} event from disk — the audit
              trail of what the agent{" "}
              {tab === "detect" ? "decided" : "would have decided"} is lost.
              This cannot be undone.
            </>
          }
          confirmLabel="Clear"
          tone="danger"
          busy={clear.isPending}
          error={clear.error instanceof Error ? clear.error : null}
          onConfirm={() => clear.mutate()}
          onClose={() => setConfirmClear(false)}
        />
      )}
    </>
  );
}

// ---------------------------------------------------------------------------
// Detect tab — the existing DetectPage table moved in: columns, outcome
// filter strip (counts double as the stats strip) and empty copy preserved.
// ---------------------------------------------------------------------------

const OUTCOMES = [
  "all",
  "emitted",
  "cached",
  "dry",
  "quota",
  "ai_error",
  "send_error",
] as const;
type OutcomeFilter = (typeof OUTCOMES)[number];

// Filter labels are humanized; the raw snake_case key stays the API value.
const OUTCOME_LABELS: Record<OutcomeFilter, string> = {
  all: "All",
  emitted: "Emitted",
  cached: "Cached",
  dry: "Dry",
  quota: "Quota",
  ai_error: "AI error",
  send_error: "Send error",
};

const DETECT_COLS = 11;

function DetectTab({
  filter,
  stats,
}: {
  filter: OutcomeFilter;
  stats: UseQueryResult<DetectStats>;
}) {
  const events = useQuery({ queryKey: ["detect"], queryFn: api.listDetect });

  const [peekId, setPeekId] = useState<string | null>(null);

  const list = useMemo(() => {
    if (!events.data) return [];
    if (filter === "all") return events.data;
    return events.data.filter((e) => e.outcome === filter);
  }, [events.data, filter]);

  // Click-to-sort on When (by the real decision timestamp). Default: newest
  // first, matching the incoming order.
  const sorted = useSortableRows(
    list,
    { when: (e: DetectEvent) => tsValue(e.timestamp) },
    { key: "when", dir: "desc" },
  );

  const pg = usePagination(sorted.rows, {
    resetKey: `${filter}|${sorted.signature}`,
  });

  // Selection + bar — the same checkbox model the learned-signal tables use.
  // The detect log is a read-only audit trail (no per-row mutation), so the bar
  // carries no actions: it collapses to the selection count + Clear. The eye is
  // the real affordance here, opening a peek without leaving the audit list.
  const pageKeys = useMemo(() => pg.pageItems.map((e) => e.id), [pg.pageItems]);
  const bulk = useBulkSelection(pageKeys, `${filter}|${sorted.signature}|${pg.page}`);

  const keys = useTableKeys({
    size: pg.pageItems.length,
    onOpen: (i) => {
      const e = pg.pageItems[i];
      if (e) setPeekId(e.id);
    },
  });

  const peek = peekId ? events.data?.find((e) => e.id === peekId) : undefined;

  return (
    <>
      {events.isError && (
        <div className="mb-3">
          <RetryableError
            error={events.error}
            onRetry={() => events.refetch()}
            retrying={events.isRefetching}
            context="Couldn't load detect decisions"
          />
        </div>
      )}
      {stats.isError && (
        <div className="mb-3">
          <RetryableError
            error={stats.error}
            onRetry={() => stats.refetch()}
            retrying={stats.isRefetching}
            context="Couldn't load detect stats — filter counts hidden meanwhile"
          />
        </div>
      )}

      <div className="card overflow-hidden">
        {bulk.count > 0 && (
          <BulkActionBar
            count={bulk.count}
            actions={[]}
            onAction={() => {}}
            onClear={bulk.clear}
          />
        )}
        <div
          className="max-h-[calc(100vh-260px)] overflow-auto"
          aria-label="Detect decisions table — j/k to move, Enter to preview"
          {...keys.containerProps}
        >
          <table className="ddt">
            <thead>
              <tr>
                <th className="w-8">
                  <SelectAllCheckbox
                    state={bulk.headerState}
                    onChange={bulk.toggleAll}
                  />
                </th>
                <th className="w-12 text-right">
                  <span className="sr-only">Action</span>
                </th>
                <th className="w-32">Service</th>
                <SortHeader
                  className="w-32"
                  label="When"
                  {...sorted.headerProps("when")}
                />
                <th className="w-28">Outcome</th>
                <th className="w-24">Verdict</th>
                <th className="w-24">Severity</th>
                <th className="w-32">Pattern</th>
                <th>Title / Sample</th>
                <th className="w-16 text-right">Freq</th>
                <th className="w-16 text-right">ms</th>
              </tr>
            </thead>
            <tbody>
              {events.isLoading && <SkRows rows={6} cols={DETECT_COLS} />}
              {!events.isLoading && !events.isError && list.length === 0 && (
                <tr>
                  <td colSpan={DETECT_COLS}>
                    {/* Truly-empty vs filtered-empty: the detect-mode hint
                        and the settings CTA would mislead an operator whose
                        agent IS emitting events that just don't match the
                        selected outcome. */}
                    {(events.data?.length ?? 0) === 0 ? (
                      <EmptyState
                        title="No detect events yet"
                        hint="Switch the agent to detect mode and let it call the AI SRE."
                        action={
                          <Link to="/settings?section=agent-runtime" className="btn">
                            View agent settings
                          </Link>
                        }
                      />
                    ) : (
                      <EmptyState
                        title={`No ${OUTCOME_LABELS[filter].toLowerCase()} events`}
                        hint="Try a different outcome filter."
                      />
                    )}
                  </td>
                </tr>
              )}
              {pg.pageItems.map((e, i) => (
                <DetectRow
                  key={e.id}
                  e={e}
                  rowProps={keys.rowProps(i)}
                  selected={bulk.isSelected(e.id)}
                  onToggleSelect={() => bulk.toggle(e.id)}
                  onPeek={() => setPeekId(e.id)}
                />
              ))}
            </tbody>
          </table>
        </div>
        <Pagination state={pg} />
      </div>

      <PeekPanel
        open={!!peek}
        onClose={() => setPeekId(null)}
        title={peek ? peek.finding?.Title || peek.pattern_id : ""}
        footer={
          peek ? (
            <Link
              to={`/agent/decisions/detect/${encodeURIComponent(peek.id)}`}
              className="btn"
              onClick={() => setPeekId(null)}
            >
              Open full page ↗
            </Link>
          ) : undefined
        }
      >
        {peek && (
          <div className="space-y-4">
            <div className="flex flex-wrap items-center gap-2">
              <OutcomePill outcome={peek.outcome} />
              <VerdictPill verdict={peek.verdict} />
              <SeverityBadge severity={peek.finding?.Severity} />
            </div>
            <dl className="grid grid-cols-2 gap-x-4 gap-y-2 text-xs">
              <PeekField label="Service">
                {peek.service && peek.service !== "_unknown"
                  ? peek.service
                  : "—"}
              </PeekField>
              <PeekField label="When">
                <span title={fmtAbs(peek.timestamp)}>
                  {fmtRel(peek.timestamp)}
                </span>
              </PeekField>
              <PeekField label="Pattern">
                <Link
                  to={`/agent/logs/${encodeURIComponent(peek.pattern_id)}`}
                  className="font-mono text-2xs text-link hover:underline"
                  onClick={() => setPeekId(null)}
                >
                  {peek.pattern_id}
                </Link>
              </PeekField>
              <PeekField label="Frequency">
                <span className="tabular-nums">{peek.frequency}/s</span>
              </PeekField>
              <PeekField label="Baseline">
                <span className="tabular-nums">
                  {peek.baseline.toFixed(1)}/s
                  {peek.baseline_std !== undefined && (
                    <span className="text-ink-300">
                      {" "}
                      ± {peek.baseline_std.toFixed(1)}
                    </span>
                  )}
                </span>
              </PeekField>
              <PeekField label="Duration">
                {peek.duration_ms !== undefined
                  ? `${peek.duration_ms} ms`
                  : "—"}
              </PeekField>
            </dl>
            {peek.explanation && (
              <div className="min-w-0">
                <div className="mb-1 text-2xs uppercase tracking-wide text-ink-400">
                  Why it tripped
                </div>
                <p className="min-w-0 whitespace-pre-wrap [overflow-wrap:anywhere] font-mono text-2xs text-ink-100">
                  {peek.explanation}
                </p>
              </div>
            )}
            <div>
              <div className="mb-1 text-2xs uppercase tracking-wide text-ink-400">
                Sample
              </div>
              <pre className="max-w-full overflow-x-hidden overflow-y-auto whitespace-pre-wrap [overflow-wrap:anywhere] rounded-md border border-ink-600 bg-surface-sunken p-2 font-mono text-2xs leading-relaxed text-ink-100">
                {peek.samples?.[0] || peek.template || "—"}
              </pre>
            </div>
            {peek.error && (
              <div className="rounded-control border border-sev-critical/40 bg-sev-critical/5 p-2 text-2xs text-sev-critical">
                <span className="font-semibold">Error:</span> {peek.error}
              </div>
            )}
          </div>
        )}
      </PeekPanel>
    </>
  );
}

function DetectRow({
  e,
  rowProps,
  selected,
  onToggleSelect,
  onPeek,
}: {
  e: DetectEvent;
  rowProps: React.HTMLAttributes<HTMLTableRowElement>;
  selected: boolean;
  onToggleSelect: () => void;
  onPeek: () => void;
}) {
  const titleOrSample =
    e.finding?.Title ||
    (e.samples && e.samples[0]) ||
    e.template ||
    e.error ||
    "—";
  const href = `/agent/decisions/detect/${encodeURIComponent(e.id)}`;
  return (
    <tr {...rowProps}>
      <td className="w-8">
        <RowSelectCheckbox
          checked={selected}
          onChange={onToggleSelect}
          label={`Select detect event ${e.id}`}
        />
      </td>
      <td>
        <div className="flex items-center justify-end gap-1">
          <button
            type="button"
            className="btn p-1"
            aria-label={`View detect event ${e.id}`}
            title="View details"
            onClick={onPeek}
          >
            <Eye size={14} aria-hidden />
          </button>
        </div>
      </td>
      <td className="text-2xs text-ink-200">
        {e.service && e.service !== "_unknown" ? e.service : <EmptyValue label="Unknown" />}
      </td>
      <td className="text-2xs text-ink-300" title={fmtAbs(e.timestamp)}>
        {fmtRel(e.timestamp)}
      </td>
      <td>
        <OutcomePill outcome={e.outcome} />
      </td>
      <td>
        <VerdictPill verdict={e.verdict} />
      </td>
      <td>
        <SeverityBadge severity={e.finding?.Severity} />
      </td>
      <td className="font-mono text-2xs">
        <Link
          to={`/agent/logs/${encodeURIComponent(e.pattern_id)}`}
          className="text-link hover:underline"
          title={`Open pattern ${e.pattern_id}`}
        >
          {truncate(e.pattern_id, 14)}
        </Link>
      </td>
      <td className="font-mono text-2xs text-ink-200">
        <Link to={href} className="hover:text-link hover:underline">
          {truncate(titleOrSample, 120)}
        </Link>
      </td>
      <td className="text-right tabular-nums">{e.frequency}</td>
      <td className="text-right tabular-nums text-ink-400">
        {e.duration_ms ?? <EmptyValue />}
      </td>
    </tr>
  );
}

// OutcomePill — icon + tone pairs so the outcome is never conveyed by color
// alone (§2.1): emitted=accent/Send, cached=neutral/Database, dry=neutral,
// noise_filtered=warn/EyeOff, rate_limited|quota=warn/Timer,
// ai_error|send_error=bad/AlertTriangle. Also consumed by DetectDetailPage.
// Labels share PILL_LABELS with the filter strip — a row chipped
// "ai_error" under a filter reading "AI error" is the same enum twice.
const PILL_LABELS: Record<string, string> = {
  emitted: "Emitted",
  cached: "Cached",
  dry: "Dry",
  quota: "Quota",
  noise_filtered: "Noise filtered",
  rate_limited: "Rate limited",
  ai_error: "AI error",
  send_error: "Send error",
};

export function OutcomePill({ outcome }: { outcome: string }) {
  const o = (outcome || "").toLowerCase();
  const label = PILL_LABELS[o] ?? outcome;
  if (o === "emitted")
    return (
      <Pill tone="accent">
        <Send size={11} aria-hidden /> {label}
      </Pill>
    );
  if (o === "cached")
    return (
      <Pill>
        <Database size={11} aria-hidden /> {label}
      </Pill>
    );
  if (o === "dry") return <Pill>{label}</Pill>;
  if (o === "noise_filtered")
    return (
      <Pill tone="warn">
        <EyeOff size={11} aria-hidden /> {label}
      </Pill>
    );
  if (o === "rate_limited" || o === "quota")
    return (
      <Pill tone="warn">
        <Timer size={11} aria-hidden /> {label}
      </Pill>
    );
  if (o === "ai_error" || o === "send_error")
    return (
      <Pill tone="bad">
        <AlertTriangle size={11} aria-hidden /> {label}
      </Pill>
    );
  return <Pill>{outcome || "—"}</Pill>;
}

// ---------------------------------------------------------------------------
// Shadow tab — the existing ShadowPage table moved in: columns, verdict
// filter strip and empty copy preserved.
// ---------------------------------------------------------------------------

const VERDICT_FILTERS = ["all", "spike", "unknown"] as const;
type VerdictFilter = (typeof VERDICT_FILTERS)[number];

const SHADOW_COLS = 11;

// shadowKey is the stable per-row key: a shadow event is one coalesced pattern,
// keyed on pattern id + first-seen so two windows of the same pattern stay
// distinct.
function shadowKey(e: ShadowEvent): string {
  return `${e.pattern_id}-${e.first_seen}`;
}

function ShadowEventsTable({
  list,
  isLoading,
  resetKey,
  empty,
}: {
  list: ShadowEvent[];
  isLoading: boolean;
  resetKey: string;
  empty: React.ReactNode;
}) {
  // Click-to-sort on Last seen (by the real last_seen timestamp). Default:
  // most-recently-seen first, matching the incoming order.
  const sorted = useSortableRows(
    list,
    { last_seen: (e: ShadowEvent) => tsValue(e.last_seen) },
    { key: "last_seen", dir: "desc" },
  );
  const pg = usePagination(sorted.rows, {
    resetKey: `${resetKey}|${sorted.signature}`,
  });
  const [peekKey, setPeekKey] = useState<string | null>(null);

  // Selection + bar — same model as the other tables; the shadow log is
  // read-only so the bar collapses to count + Clear, and the eye opens a peek.
  const pageKeys = useMemo(
    () => pg.pageItems.map(shadowKey),
    [pg.pageItems],
  );
  const bulk = useBulkSelection(
    pageKeys,
    `${resetKey}|${sorted.signature}|${pg.page}`,
  );
  const keys = useTableKeys({
    size: pg.pageItems.length,
    onOpen: (i) => {
      const e = pg.pageItems[i];
      if (e) setPeekKey(shadowKey(e));
    },
  });

  const peek = peekKey ? list.find((e) => shadowKey(e) === peekKey) : undefined;

  return (
    <div className="card overflow-hidden">
      {bulk.count > 0 && (
        <BulkActionBar
          count={bulk.count}
          actions={[]}
          onAction={() => {}}
          onClear={bulk.clear}
        />
      )}
      <div
        className="max-h-[calc(100vh-260px)] overflow-auto"
        aria-label="Shadow decisions table — j/k to move, Enter to preview"
        {...keys.containerProps}
      >
        <table className="ddt">
          <thead>
            <tr>
              <th className="w-8">
                <SelectAllCheckbox
                  state={bulk.headerState}
                  onChange={bulk.toggleAll}
                />
              </th>
              <th className="w-12 text-right">
                <span className="sr-only">Action</span>
              </th>
              <th className="w-28">Service</th>
              <th className="w-28">Verdict</th>
              <th className="w-32">Pattern</th>
              <th className="w-28">Source</th>
              <th className="w-24">Rule</th>
              <th className="w-20 text-right">Signals</th>
              <th className="w-20 text-right">Ticks</th>
              <th>Sample</th>
              <SortHeader
                className="w-32"
                label="Last seen"
                {...sorted.headerProps("last_seen")}
              />
            </tr>
          </thead>
          <tbody>
            {isLoading && <SkRows rows={6} cols={SHADOW_COLS} />}
            {!isLoading && list.length === 0 && (
              <tr>
                <td colSpan={SHADOW_COLS}>{empty}</td>
              </tr>
            )}
            {pg.pageItems.map((e, i) => {
              const href = `/agent/decisions/shadow/${encodeURIComponent(e.pattern_id)}`;
              const key = shadowKey(e);
              return (
                <tr key={key} {...keys.rowProps(i)}>
                  <td className="w-8">
                    <RowSelectCheckbox
                      checked={bulk.isSelected(key)}
                      onChange={() => bulk.toggle(key)}
                      label={`Select shadow event ${e.pattern_id}`}
                    />
                  </td>
                  <td>
                    <div className="flex items-center justify-end gap-1">
                      <button
                        type="button"
                        className="btn p-1"
                        aria-label={`View shadow event ${e.pattern_id}`}
                        title="View details"
                        onClick={() => setPeekKey(key)}
                      >
                        <Eye size={14} aria-hidden />
                      </button>
                    </div>
                  </td>
                  <td className="text-2xs text-ink-200">
                    {e.service && e.service !== "_unknown" ? (
                      e.service
                    ) : (
                      <EmptyValue label="Unknown" />
                    )}
                  </td>
                  <td>
                    <VerdictPill verdict={e.verdict} />
                  </td>
                  <td className="font-mono text-2xs">
                    <Link
                      to={`/agent/logs/${encodeURIComponent(e.pattern_id)}`}
                      className="text-link hover:underline"
                      title={`Open pattern ${e.pattern_id}`}
                    >
                      {e.pattern_id}
                    </Link>
                  </td>
                  <td className="text-2xs text-ink-200">{e.source}</td>
                  <td className="text-2xs text-ink-200">
                    {e.rule_name ? e.rule_name : <EmptyValue />}
                  </td>
                  <td className="text-right tabular-nums">{e.count}</td>
                  <td className="text-right tabular-nums">{e.occurrences}</td>
                  <td className="font-mono text-2xs text-ink-200">
                    <Link
                      to={href}
                      className="hover:text-link hover:underline"
                    >
                      {truncate(e.sample_message, 120)}
                    </Link>
                  </td>
                  <td
                    className="text-2xs text-ink-300"
                    title={fmtAbs(e.last_seen)}
                  >
                    {fmtRel(e.last_seen)}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
      <Pagination state={pg} />

      <PeekPanel
        open={!!peek}
        onClose={() => setPeekKey(null)}
        title={peek ? peek.pattern_id : ""}
        footer={
          peek ? (
            <Link
              to={`/agent/decisions/shadow/${encodeURIComponent(peek.pattern_id)}`}
              className="btn"
              onClick={() => setPeekKey(null)}
            >
              Open full page ↗
            </Link>
          ) : undefined
        }
      >
        {peek && (
          <div className="space-y-4">
            <div className="flex flex-wrap items-center gap-2">
              <VerdictPill verdict={peek.verdict} />
              <span className="text-2xs text-ink-400">
                {peek.rule_name || "no rule"}
              </span>
            </div>
            <dl className="grid grid-cols-2 gap-x-4 gap-y-2 text-xs">
              <PeekField label="Service">
                {peek.service && peek.service !== "_unknown"
                  ? peek.service
                  : "—"}
              </PeekField>
              <PeekField label="Source">{peek.source || "—"}</PeekField>
              <PeekField label="Signals">
                <span className="tabular-nums">{peek.count}</span>
              </PeekField>
              <PeekField label="Ticks">
                <span className="tabular-nums">{peek.occurrences}</span>
              </PeekField>
              <PeekField label="First seen">
                <span title={fmtAbs(peek.first_seen)}>
                  {fmtRel(peek.first_seen)}
                </span>
              </PeekField>
              <PeekField label="Last seen">
                <span title={fmtAbs(peek.last_seen)}>
                  {fmtRel(peek.last_seen)}
                </span>
              </PeekField>
            </dl>
            <div>
              <div className="mb-1 text-2xs uppercase tracking-wide text-ink-400">
                Sample
              </div>
              <pre className="max-w-full overflow-x-hidden overflow-y-auto whitespace-pre-wrap [overflow-wrap:anywhere] rounded-md border border-ink-600 bg-surface-sunken p-2 font-mono text-2xs leading-relaxed text-ink-100">
                {peek.sample_message || peek.template || "—"}
              </pre>
            </div>
          </div>
        )}
      </PeekPanel>
    </div>
  );
}

function ShadowTab() {
  const events = useQuery({ queryKey: ["shadow"], queryFn: api.listShadow });
  const stats = useQuery({
    queryKey: ["shadow-stats"],
    queryFn: api.shadowStats,
  });

  const [filter, setFilter] = useState<VerdictFilter>("all");

  const list = useMemo(() => {
    if (!events.data) return [];
    if (filter === "all") return events.data;
    return events.data.filter((e) => e.verdict === filter);
  }, [events.data, filter]);

  const verdictCount = (v: "spike" | "unknown") =>
    stats.data ? ` (${stats.data[`verdict_${v}`] ?? 0})` : "";

  return (
    <>
      <div
        role="group"
        aria-label="Verdict filter"
        className="mb-3 inline-flex flex-wrap gap-0.5 rounded-control border border-ink-500 bg-surface-raised p-0.5 text-xs"
      >
        {VERDICT_FILTERS.map((f) => (
          <button
            key={f}
            onClick={() => setFilter(f)}
            aria-pressed={filter === f}
            className={clsx(
              "rounded px-3 py-1 transition-colors",
              filter === f
                ? "bg-accent-subtle text-ink-50"
                : "text-ink-300 hover:text-ink-100",
            )}
          >
            {f === "all"
              ? "All"
              : f === "spike"
                ? `Spikes${verdictCount("spike")}`
                : `Unknown${verdictCount("unknown")}`}
          </button>
        ))}
      </div>

      {events.isError && (
        <div className="mb-3">
          <RetryableError
            error={events.error}
            onRetry={() => events.refetch()}
            retrying={events.isRefetching}
            context="Couldn't load shadow decisions"
          />
        </div>
      )}
      {stats.isError && (
        <div className="mb-3">
          <RetryableError
            error={stats.error}
            onRetry={() => stats.refetch()}
            retrying={stats.isRefetching}
            context="Couldn't load shadow stats — filter counts hidden meanwhile"
          />
        </div>
      )}

      <ShadowEventsTable
        list={list}
        isLoading={events.isLoading}
        resetKey={filter}
        empty={
          <EmptyState
            title="No shadow events match this filter."
            hint="Switch to shadow mode and inject some traffic."
          />
        }
      />
    </>
  );
}

// Spike tab — every spike the agent flagged, from BOTH decision logs: the
// detect-mode spikes it acted on (which fire incidents) and the shadow-mode
// "would have alerted" surges. Merging them here is the fix for a spike
// AI-detect incident being invisible on Decisions: detect spikes live in the
// detect log, so a shadow-only Spike view hid them (and showed nothing at all
// while the agent ran in detect mode). Read-only — no clear action.
function SpikeTab() {
  const detect = useQuery({ queryKey: ["detect"], queryFn: api.listDetect });
  const shadow = useQuery({ queryKey: ["shadow"], queryFn: api.listShadow });

  const rows = useMemo(
    () => buildSpikeRows(detect.data, shadow.data),
    [detect.data, shadow.data],
  );

  const isLoading = detect.isLoading || shadow.isLoading;
  const failed = detect.isError ? detect : shadow.isError ? shadow : null;

  return (
    <>
      <p className="mb-3 max-w-3xl text-xs text-ink-300">
        Every spike the agent flagged — the AI-detect events it acted on and the
        shadow-mode “would have alerted” surges, in one place. Open one to see
        the pattern and why it tripped.
      </p>

      {failed && (
        <div className="mb-3">
          <RetryableError
            error={failed.error}
            onRetry={() => failed.refetch()}
            retrying={failed.isRefetching}
            context="Couldn't load spike signals"
          />
        </div>
      )}

      <SpikeTable rows={rows} isLoading={isLoading} />
    </>
  );
}

const SPIKE_COLS = 9;

// SpikeKindPill labels which decision log a spike came from — AI-detect (the
// agent acted) vs Shadow (would have alerted). Text, never color alone.
function SpikeKindPill({ kind }: { kind: SpikeRow["kind"] }) {
  return kind === "detect" ? (
    <Pill tone="accent">AI-detect</Pill>
  ) : (
    <Pill tone="warn">Shadow</Pill>
  );
}

function SpikeTable({
  rows,
  isLoading,
}: {
  rows: SpikeRow[];
  isLoading: boolean;
}) {
  // Click-to-sort on When (by the real spike timestamp). Default: newest first,
  // matching the merged newest-first order.
  const sorted = useSortableRows(
    rows,
    { when: (r: SpikeRow) => tsValue(r.when) },
    { key: "when", dir: "desc" },
  );
  const pg = usePagination(sorted.rows, {
    resetKey: `spike|${sorted.signature}`,
  });
  const [peekKey, setPeekKey] = useState<string | null>(null);

  // Selection + bar — same model as the other tables; the spike view is a
  // read-only merge of two logs, so the bar is count + Clear and the eye opens
  // a peek.
  const pageKeys = useMemo(() => pg.pageItems.map((r) => r.key), [pg.pageItems]);
  const bulk = useBulkSelection(pageKeys, `spike|${sorted.signature}|${pg.page}`);

  const keys = useTableKeys({
    size: pg.pageItems.length,
    onOpen: (i) => {
      const r = pg.pageItems[i];
      if (r) setPeekKey(r.key);
    },
  });

  const peek = peekKey ? rows.find((r) => r.key === peekKey) : undefined;

  return (
    <div className="card overflow-hidden">
      {bulk.count > 0 && (
        <BulkActionBar
          count={bulk.count}
          actions={[]}
          onAction={() => {}}
          onClear={bulk.clear}
        />
      )}
      <div
        className="max-h-[calc(100vh-260px)] overflow-auto"
        aria-label="Spike signals table — j/k to move, Enter to preview"
        {...keys.containerProps}
      >
        <table className="ddt">
          <thead>
            <tr>
              <th className="w-8">
                <SelectAllCheckbox
                  state={bulk.headerState}
                  onChange={bulk.toggleAll}
                />
              </th>
              <th className="w-12 text-right">
                <span className="sr-only">Action</span>
              </th>
              <th className="w-28">Service</th>
              <th className="w-24">Kind</th>
              <th className="w-32">Pattern</th>
              <th className="w-28">Source</th>
              <th>Sample</th>
              <th className="w-20 text-right">Signals</th>
              <SortHeader
                className="w-32"
                label="When"
                {...sorted.headerProps("when")}
              />
            </tr>
          </thead>
          <tbody>
            {isLoading && <SkRows rows={6} cols={SPIKE_COLS} />}
            {!isLoading && rows.length === 0 && (
              <tr>
                <td colSpan={SPIKE_COLS}>
                  <EmptyState
                    title="No spikes yet"
                    hint="When a pattern surges past its baseline in shadow or detect mode, it shows up here."
                  />
                </td>
              </tr>
            )}
            {pg.pageItems.map((r, i) => (
              <tr key={r.key} {...keys.rowProps(i)}>
                <td className="w-8">
                  <RowSelectCheckbox
                    checked={bulk.isSelected(r.key)}
                    onChange={() => bulk.toggle(r.key)}
                    label={`Select spike ${r.patternId}`}
                  />
                </td>
                <td>
                  <div className="flex items-center justify-end gap-1">
                    <button
                      type="button"
                      className="btn p-1"
                      aria-label={`View spike ${r.patternId}`}
                      title="View details"
                      onClick={() => setPeekKey(r.key)}
                    >
                      <Eye size={14} aria-hidden />
                    </button>
                  </div>
                </td>
                <td className="text-2xs text-ink-200">
                  {r.service && r.service !== "_unknown" ? (
                    r.service
                  ) : (
                    <EmptyValue label="Unknown" />
                  )}
                </td>
                <td>
                  <SpikeKindPill kind={r.kind} />
                </td>
                <td className="font-mono text-2xs">
                  <Link
                    to={`/agent/logs/${encodeURIComponent(r.patternId)}`}
                    className="text-link hover:underline"
                    title={`Open pattern ${r.patternId}`}
                  >
                    {truncate(r.patternId, 14)}
                  </Link>
                </td>
                <td className="text-2xs text-ink-200">{r.source}</td>
                <td className="font-mono text-2xs text-ink-200">
                  <Link to={r.href} className="hover:text-link hover:underline">
                    {r.sample ? truncate(r.sample, 120) : <EmptyValue />}
                  </Link>
                </td>
                <td className="text-right tabular-nums">{r.count}</td>
                <td className="text-2xs text-ink-300" title={fmtAbs(r.when)}>
                  {fmtRel(r.when)}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <Pagination state={pg} />

      <PeekPanel
        open={!!peek}
        onClose={() => setPeekKey(null)}
        title={peek ? peek.patternId : ""}
        footer={
          peek ? (
            <Link
              to={peek.href}
              className="btn"
              onClick={() => setPeekKey(null)}
            >
              Open full page ↗
            </Link>
          ) : undefined
        }
      >
        {peek && (
          <div className="space-y-4">
            <div className="flex flex-wrap items-center gap-2">
              <SpikeKindPill kind={peek.kind} />
            </div>
            <dl className="grid grid-cols-2 gap-x-4 gap-y-2 text-xs">
              <PeekField label="Service">
                {peek.service && peek.service !== "_unknown"
                  ? peek.service
                  : "—"}
              </PeekField>
              <PeekField label="Source">{peek.source || "—"}</PeekField>
              <PeekField label="Signals">
                <span className="tabular-nums">{peek.count}</span>
              </PeekField>
              <PeekField label="When">
                <span title={fmtAbs(peek.when)}>{fmtRel(peek.when)}</span>
              </PeekField>
            </dl>
            <div>
              <div className="mb-1 text-2xs uppercase tracking-wide text-ink-400">
                Sample
              </div>
              <pre className="max-w-full overflow-x-hidden overflow-y-auto whitespace-pre-wrap [overflow-wrap:anywhere] rounded-md border border-ink-600 bg-surface-sunken p-2 font-mono text-2xs leading-relaxed text-ink-100">
                {peek.sample || "—"}
              </pre>
            </div>
          </div>
        )}
      </PeekPanel>
    </div>
  );
}
