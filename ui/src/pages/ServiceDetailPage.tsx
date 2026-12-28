import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useParams } from "react-router-dom";
import { useState } from "react";
import {
  ArrowLeft,
  ArrowRight,
  Activity,
  Clock,
  Eye,
  LineChart,
  Lock,
  ScrollText,
  ShieldAlert,
} from "lucide-react";
import { api, ApiError, type ServiceIncidentRecent, type ServicePattern } from "@/lib/api";
import { displayService, fmtAbs, fmtRel, incidentTitle } from "@/lib/format";
import { firstSeen, traceQueryService, unnamedService } from "@/lib/serviceNames";
import { facetParam } from "@/lib/listFilters";
import { graceRemainingLabel } from "@/lib/serviceGrace";
import { GracePill } from "@/components/GracePill";
import { NoServiceHelp, TraceQueryHelp } from "@/components/NoServiceHelp";
import { tsValue, useSortableRows } from "@/lib/sortRows";
import {
  learnExcludeGate,
  metricExcluded,
  toggleMetricExclusion,
  type LearnExclusions,
} from "@/lib/learnExclude";
import { useEffectiveRole } from "@/lib/useEffectiveRole";
import { useServiceIntelQuery } from "@/lib/useServiceIntelQuery";
import { countWindowLabel } from "@/lib/countWindow";
import { useToast } from "@/components/toastContext";
import { TopBar } from "@/components/TopBar";
import { Pill, VerdictPill } from "@/components/Pill";
import { EmptyState, Spinner } from "@/components/feedback";
import { RetryableError } from "@/components/RetryableError";
import { SkCard } from "@/components/Skeleton";
import { PeekPanel, PeekField } from "@/components/PeekPanel";
import { PatternBaselines } from "@/components/PatternBaselines";
import { SortHeader } from "@/components/SortHeader";
import { errorSentence } from "@/lib/plainText";

// ServiceDetailPage — the per-service drill-down reached from the Services list.
// It stitches together four sections:
//   Overview        — first-seen + grace status (OSS)
//   Logs & patterns — the log-pattern catalog scoped to this service (OSS)
//   Incidents       — a bounded recent-incident summary (OSS)
//   Metrics & Traces — the Enterprise /intel half
//
// The Metrics & Traces section degrades PURELY off HTTP status: 403 (licensed
// but feature-off) or 404 (OSS binary — endpoint absent) renders the locked
// upsell card, never real data. No enterprise dependency lives here — the lock
// is driven by the status code alone, so OSS-only builds stay green.
//
// The Disable-Learn controls ride the SAME HTTP-status degrade: the
// "Ignore this service" toggle (Overview) and the per-metric "Ignore"
// checkboxes (Metrics section) render ONLY when the
// /intel probe returned 200 (licensed). Their editable/read-only split is the
// caller's RBAC runtime:manage role (admin/owner); a viewer sees the state
// read-only. In OSS / licensed-off they are absent entirely.

// LEARN_EXCLUSIONS_KEY is the single react-query key both Disable-Learn controls
// read, so the toggle and the per-metric checkboxes share ONE GET of the policy
// and one cache entry — a mutation in either refetches both.
const LEARN_EXCLUSIONS_KEY = ["learn-exclusions"] as const;

// useLearnExclusionsQuery reads the org's Disable-Learn policy — the state
// source for the toggle + checkboxes. It is enabled ONLY once the surface is
// known licensed (the /intel probe returned 200), and a community / wrong-role
// answer (401/403/404/503) is terminal, never retried.
function useLearnExclusionsQuery(enabled: boolean) {
  return useQuery({
    queryKey: LEARN_EXCLUSIONS_KEY,
    queryFn: () => api.getLearnExclusions(),
    enabled,
    retry: (count, err) => {
      if (
        err instanceof ApiError &&
        [401, 403, 404, 503].includes(err.status)
      )
        return false;
      return count < 1;
    },
  });
}

function sevTone(sev: string): "bad" | "warn" | "good" | "default" {
  switch (sev.toLowerCase()) {
    case "critical":
    case "high":
      return "bad";
    case "medium":
      return "warn";
    case "low":
      return "good";
    default:
      return "default";
  }
}

const severityOrder = ["critical", "high", "medium", "low", "unknown"];

function RecentIncidentRow({ inc }: { inc: ServiceIncidentRecent }) {
  return (
    <tr>
      <td>
        <Link className="link font-mono text-2xs" to={`/incidents/${inc.id}`}>
          {incidentTitle(inc)}
        </Link>
      </td>
      <td className="w-28">
        <Pill tone={sevTone(inc.severity)}>{inc.severity}</Pill>
      </td>
      <td
        className="w-48 text-2xs text-ink-300"
        title={fmtAbs(inc.created_at)}
      >
        {fmtRel(inc.created_at)}
      </td>
    </tr>
  );
}

// ServiceLearnToggle is the Overview "Ignore this service" switch.
// It shares the /intel probe (licensed?) and the policy GET (current
// state) with the Metrics section. It renders nothing on an unlicensed surface,
// read-only (disabled) without runtime:manage, and live for an admin/owner —
// toggling POSTs/DELETEs the one service and refetches the shared policy.
function ServiceLearnToggle({ name }: { name: string }) {
  const qc = useQueryClient();
  const toast = useToast();
  const access = useEffectiveRole();
  const intel = useServiceIntelQuery(name);
  const licensed = intel.isSuccess;
  const gate = learnExcludeGate({ licensed, canManage: access.isAdmin });

  const ex = useLearnExclusionsQuery(licensed);

  const toggle = useMutation({
    mutationFn: (excluded: boolean) =>
      api.setServiceLearnExclusion(name, excluded),
    onSuccess: (data) => {
      // Adopt the authoritative post-change lists, then refetch so any other
      // mounted control reflects the new state (takes effect next worker tick).
      qc.setQueryData(LEARN_EXCLUSIONS_KEY, data);
      qc.invalidateQueries({ queryKey: LEARN_EXCLUSIONS_KEY });
    },
    onError: (err) =>
      toast.push({
        title: "Couldn't update learning policy",
        description: errorSentence(err),
        tone: "error",
      }),
  });

  // Unlicensed (OSS / feature-off) → no control at all, same as the Metrics card.
  if (gate === "absent") return null;

  const readOnly = gate === "readonly";
  const excluded = ex.data?.services.includes(name) ?? false;
  const disabled = readOnly || ex.isPending || toggle.isPending;

  return (
    <div className="mt-3 flex flex-wrap items-start gap-3 border-t border-ink-700 pt-3">
      <button
        type="button"
        role="switch"
        aria-checked={excluded}
        aria-label="Ignore this service"
        disabled={disabled}
        onClick={() => toggle.mutate(!excluded)}
        className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full transition ${
          excluded ? "bg-link" : "bg-ink-600"
        } ${disabled ? "cursor-not-allowed opacity-50" : ""}`}
      >
        <span
          className={`inline-block h-4 w-4 transform rounded-full bg-white transition ${
            excluded ? "translate-x-4" : "translate-x-0.5"
          }`}
        />
      </button>
      <div className="min-w-0">
        <div className="text-xs font-semibold text-ink-100">
          Ignore this service
        </div>
        <div className="text-2xs text-ink-400">
          {excluded
            ? "The agent learns nothing from this service and sends no alerts about it, in every mode."
            : "When on, the agent learns nothing from this service and sends no alerts about it, in every mode."}
          {readOnly && " Ask an admin to change this."}
        </div>
      </div>
    </div>
  );
}

// MetricsTracesSection isolates the Enterprise /intel fetch so its locked /
// loading / error states never block the OSS sections above it.
function MetricsTracesSection({ name }: { name: string }) {
  const qc = useQueryClient();
  const toast = useToast();
  const access = useEffectiveRole();
  const { data, isLoading, isError, error, refetch, isRefetching } =
    useServiceIntelQuery(name);

  const locked =
    isError &&
    error instanceof ApiError &&
    (error.status === 403 || error.status === 404);

  // The per-metric exclude checkboxes share the policy GET with the Overview
  // toggle; both are gated identically. Once `data` is present the surface is
  // licensed, so the gate only ever resolves to read-only / editable here.
  const licensed = !!data && !locked;
  const gate = learnExcludeGate({ licensed, canManage: access.isAdmin });
  const ex = useLearnExclusionsQuery(licensed);

  const putEx = useMutation({
    mutationFn: (input: LearnExclusions) => api.setLearnExclusions(input),
    onSuccess: (next) => {
      qc.setQueryData(LEARN_EXCLUSIONS_KEY, next);
      qc.invalidateQueries({ queryKey: LEARN_EXCLUSIONS_KEY });
    },
    onError: (err) =>
      toast.push({
        title: "Couldn't update learning policy",
        description: errorSentence(err),
        tone: "error",
      }),
  });

  const excludeDisabled =
    gate !== "editable" || ex.isPending || putEx.isPending || !ex.data;

  const lockedState = (kind: "Metrics" | "Traces") => (
    <div className="mx-auto flex max-w-md flex-col items-center gap-3 py-6 text-center">
      <div className="rounded-full bg-accent-subtle p-3 text-link">
        <Lock size={20} />
      </div>
      <h3 className="text-sm font-semibold text-ink-50">
        {kind} learning is an Enterprise capability
      </h3>
      <p className="text-xs text-ink-300">
        The agent learns normal {kind.toLowerCase()} behavior for this service
        so it can catch problems automatically in Versus Enterprise.
      </p>
      <a
        className="btn btn-primary mt-1"
        href="https://versusincident.com/enterprise"
        target="_blank"
        rel="noreferrer"
      >
        Learn about Enterprise
      </a>
    </div>
  );

  return (
    <>
      <section className="card p-4">
        <div className="mb-3 flex items-center gap-2">
          <LineChart size={14} className="text-ink-300" />
          <h2 className="text-sm font-semibold text-ink-50">Metrics</h2>
          {data && <Pill className="ml-1">{data.metrics?.length ?? 0}</Pill>}
        </div>
        {isLoading && <div className="flex items-center gap-2 text-2xs text-ink-400"><Spinner /> Loading metrics…</div>}
        {locked && lockedState("Metrics")}
        {isError && !locked && (
          <RetryableError error={error} onRetry={() => refetch()} retrying={isRefetching} context="Couldn't load metrics" />
        )}
        {data && !locked && (
          <div className="flex flex-col gap-3 text-xs text-ink-200">
            {data.metrics && data.metrics.length > 0 ? (
              <table className="ddt">
                <thead>
                  <tr>
                    <th>Metric signal</th>
                    <th className="w-24">Kind</th>
                    <th className="w-44">Ignore</th>
                  </tr>
                </thead>
                <tbody>
                  {data.metrics.map((metric) => {
                    const checked = metricExcluded(metric.signal, ex.data?.metrics);
                    return (
                      <tr key={`${metric.signal}:${metric.kind}`}>
                        <td className="font-mono text-2xs text-ink-100" title={metric.signal}>{metric.signal}</td>
                        <td className="text-2xs text-ink-300">{metric.kind}</td>
                        <td>
                          <label className="inline-flex items-center gap-2 text-2xs text-ink-300">
                            <input
                              type="checkbox"
                              checked={checked}
                              disabled={excludeDisabled}
                              aria-label={`Ignore ${metric.signal}`}
                              onChange={(event) => putEx.mutate({
                                services: ex.data?.services ?? [],
                                metrics: toggleMetricExclusion(ex.data?.metrics ?? [], metric.signal, event.target.checked),
                                patterns: ex.data?.patterns ?? [],
                              })}
                            />
                            {checked ? "Ignored" : "Active"}
                          </label>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            ) : (
              <EmptyState title="No learned metrics for this service yet." />
            )}
            {gate === "readonly" && (
              <p className="text-2xs text-ink-400">
                Ask an admin to change this.
              </p>
            )}
            <Link className="link inline-flex items-center gap-1" to="/agent/metrics">
              Open metrics <ArrowRight size={12} />
            </Link>
          </div>
        )}
      </section>

      <section className="card p-4">
        <div className="mb-3 flex items-center gap-2">
          <Activity size={14} className="text-ink-300" />
          <h2 className="text-sm font-semibold text-ink-50">Traces</h2>
          {data && <Pill className="ml-1">{data.traces?.length ?? 0}</Pill>}
        </div>
        {isLoading && <div className="flex items-center gap-2 text-2xs text-ink-400"><Spinner /> Loading traces…</div>}
        {locked && lockedState("Traces")}
        {isError && !locked && (
          <RetryableError error={error} onRetry={() => refetch()} retrying={isRefetching} context="Couldn't load traces" />
        )}
        {data && !locked && (
          <div className="flex flex-col gap-3 text-xs text-ink-200">
            {data.traces && data.traces.length > 0 ? (
              <table className="ddt">
                <thead>
                  <tr>
                    <th>Trace signal</th>
                    <th className="w-24">Kind</th>
                  </tr>
                </thead>
                <tbody>
                  {data.traces.map((trace) => (
                    <tr key={`${trace.signal}:${trace.kind}`}>
                      <td className="font-mono text-2xs text-ink-100" title={trace.signal}>{trace.signal}</td>
                      <td className="text-2xs text-ink-300">{trace.kind}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            ) : (
              <EmptyState title="No learned traces for this service yet." />
            )}
            <Link className="link inline-flex items-center gap-1" to="/agent/traces">
              Open traces <ArrowRight size={12} />
            </Link>
          </div>
        )}
      </section>
    </>
  );
}

export function ServiceDetailPage() {
  const { name = "" } = useParams();
  const { data, isLoading, isError, error, refetch, isRefetching } = useQuery({
    queryKey: ["service-detail", name],
    queryFn: () => api.getServiceDetail(name),
    enabled: !!name,
    retry: (count, err) => {
      // Unknown service (404) is terminal — show the not-found state.
      if (err instanceof ApiError && err.status === 404) return false;
      return count < 1;
    },
  });

  // Peek state for the Logs & patterns table — the eye opens a slide-out with
  // the redacted sample lines and the learned baselines, without leaving the
  // service page. The row's link to the full pattern page stays.
  const [peekPattern, setPeekPattern] = useState<ServicePattern | null>(null);

  // Click-to-sort on the two time columns: the patterns table's Last seen and
  // the incidents table's Created, both by the real timestamp (not the "2m ago"
  // string) and defaulting to most-recent-first.
  const patternSort = useSortableRows(
    data?.patterns ?? [],
    { last_seen: (p: ServicePattern) => tsValue(p.last_seen) },
    { key: "last_seen", dir: "desc" },
  );
  const incidentSort = useSortableRows(
    data?.incidents.recent ?? [],
    { created_at: (inc: ServiceIncidentRecent) => tsValue(inc.created_at) },
    { key: "created_at", dir: "desc" },
  );

  const notFound =
    isError && error instanceof ApiError && error.status === 404;

  return (
    <>
      <TopBar
        title="Services"
        subtitle={displayService(name)}
        actions={
          <Link className="btn" to="/agent/services">
            <ArrowLeft size={12} /> All services
          </Link>
        }
      />

      <main className="flex-1 overflow-auto p-4 lg:p-6">
        {isLoading && <SkCard lines={5} />}

        {notFound && (
          <div className="card p-6">
            {name === unnamedService ? (
              <EmptyState
                title="No details to show"
                hint="Log lines without a service name have their patterns in Logs."
                action={<Link className="btn" to={`/agent/logs?${new URLSearchParams({ [facetParam("service")]: unnamedService })}`}>Open Logs</Link>}
              />
            ) : (
              <EmptyState
                title={`No service named "${displayService(name)}"`}
                hint="Check the name. A service appears once the agent finds its name in a log line."
              />
            )}
          </div>
        )}

        {isError && !notFound && (
          <RetryableError
            error={error}
            onRetry={() => refetch()}
            retrying={isRefetching}
            context="Couldn't load this service"
          />
        )}

        {data && (
          <div className="flex flex-col gap-4">
            {/* Overview ------------------------------------------------ */}
            <section className="card p-4">
              <div className="mb-3 flex items-center gap-2">
                <Clock size={14} className="text-ink-300" />
                <h2 className="text-sm font-semibold text-ink-50">Overview</h2>
              </div>
              <dl className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                <div>
                  <dt className="text-2xs uppercase tracking-wide text-ink-400">
                    First seen
                  </dt>
                  <dd className="text-xs text-ink-100" title={firstSeen(data.first_seen).title}>
                    {firstSeen(data.first_seen).when}{" "}
                    {firstSeen(data.first_seen).ago && <span className="text-ink-400">({firstSeen(data.first_seen).ago})</span>}
                  </dd>
                </div>
                <div>
                  <dt className="text-2xs uppercase tracking-wide text-ink-400">
                    Status
                  </dt>
                  <dd className="text-xs">
                    <GracePill inGrace={data.in_grace} />
                  </dd>
                </div>
                {data.in_grace && (
                  <div>
                    <dt className="text-2xs uppercase tracking-wide text-ink-400">
                      Grace left
                    </dt>
                    <dd className="text-xs text-ink-100">
                      {graceRemainingLabel(data.in_grace, data.grace_seconds_remaining)}
                    </dd>
                  </div>
                )}
              </dl>
              {(name === unnamedService || name === traceQueryService) && (
                <div className="mt-3 border-t border-ink-700 pt-3">
                  {name === unnamedService ? <NoServiceHelp /> : <TraceQueryHelp />}
                </div>
              )}
              {/* Disable-Learn toggle (Enterprise) — absent on an
                  unlicensed/OSS binary, read-only without runtime:manage. */}
              {name && <ServiceLearnToggle name={name} />}
            </section>

            {/* Logs & patterns ----------------------------------------- */}
            <section className="card overflow-hidden">
              <div className="flex items-center gap-2 p-4 pb-3">
                <ScrollText size={14} className="text-ink-300" />
                <h2 className="text-sm font-semibold text-ink-50">
                  Logs & patterns
                </h2>
                <Pill className="ml-1">{data.counts.patterns.toLocaleString("en-US")}</Pill>
              </div>
              <table className="ddt">
                <thead>
                  <tr>
                    <th className="w-12 text-right">
                      <span className="sr-only">Action</span>
                    </th>
                    <th>Pattern</th>
                    <th className="w-20">Count</th>
                    <th className="w-28">Verdict</th>
                    <th className="w-40">Source</th>
                    <SortHeader
                      className="w-44"
                      label="Last seen"
                      {...patternSort.headerProps("last_seen")}
                    />
                  </tr>
                </thead>
                <tbody>
                  {data.patterns.length === 0 && (
                    <tr>
                      <td colSpan={6}>
                        <EmptyState
                          title="No log patterns for this service yet."
                          hint="Patterns appear once the agent reads this service's logs."
                        />
                      </td>
                    </tr>
                  )}
                  {patternSort.rows.map((p) => (
                    <tr key={p.id}>
                      <td>
                        <div className="flex items-center justify-end gap-1">
                          <button
                            type="button"
                            className="btn p-1"
                            aria-label={`View pattern ${p.id}`}
                            title="View details"
                            onClick={() => setPeekPattern(p)}
                          >
                            <Eye size={14} aria-hidden />
                          </button>
                        </div>
                      </td>
                      <td>
                        <Link
                          className="link font-mono text-2xs"
                          to={`/agent/logs/${p.id}`}
                          title={p.template}
                        >
                          {p.template || p.id}
                        </Link>
                      </td>
                      <td className="tabular-nums">{p.count.toLocaleString("en-US")}</td>
                      <td>
                        <VerdictPill verdict={p.verdict} />
                      </td>
                      <td className="font-mono text-2xs text-ink-300">
                        {p.source}
                      </td>
                      <td
                        className="text-2xs text-ink-300"
                        title={fmtAbs(p.last_seen)}
                      >
                        {fmtRel(p.last_seen)}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </section>

            {/* Incidents ----------------------------------------------- */}
            <section className="card overflow-hidden">
              <div className="flex flex-wrap items-center gap-2 p-4 pb-3">
                <ShieldAlert size={14} className="text-ink-300" />
                <h2 className="text-sm font-semibold text-ink-50">Incidents</h2>
                <Pill className="ml-1">{data.incidents.count.toLocaleString("en-US")}</Pill>
                <span className="text-2xs text-ink-400">
                  {countWindowLabel(data.incidents.count_window, "short")}
                </span>
                {data.incidents.count > data.incidents.recent.length && (
                  <span className="text-2xs text-ink-400">
                    showing latest {data.incidents.recent.length}
                  </span>
                )}
                <div className="ml-auto flex flex-wrap gap-1">
                  {Object.entries(data.incidents.severities).sort(
                    ([left], [right]) =>
                      severityOrder.indexOf(left) - severityOrder.indexOf(right),
                  ).map(
                    ([sev, n]) => (
                      <Pill key={sev} tone={sevTone(sev)}>
                        {sev} {n}
                      </Pill>
                    ),
                  )}
                </div>
              </div>
              <table className="ddt">
                <thead>
                  <tr>
                    <th>Incident</th>
                    <th className="w-28">Severity</th>
                    <SortHeader
                      className="w-48"
                      label="Created"
                      {...incidentSort.headerProps("created_at")}
                    />
                  </tr>
                </thead>
                <tbody>
                  {data.incidents.recent.length === 0 && (
                    <tr>
                      <td colSpan={3}>
                        <EmptyState
                          title="No recent incidents for this service."
                          hint={`Window: ${countWindowLabel(data.incidents.count_window, "long")}.`}
                        />
                      </td>
                    </tr>
                  )}
                  {incidentSort.rows.map((inc) => (
                    <RecentIncidentRow key={inc.id} inc={inc} />
                  ))}
                </tbody>
              </table>
            </section>

            {/* Metrics & Traces (Enterprise) --------------------------- */}
            {name && <MetricsTracesSection name={name} />}
          </div>
        )}

        {isLoading && (
          <div className="mt-4 flex items-center gap-2 text-2xs text-ink-400">
            <Spinner /> Loading service detail…
          </div>
        )}
      </main>

      <PeekPanel
        open={!!peekPattern}
        onClose={() => setPeekPattern(null)}
        title={
          peekPattern ? (
            <span className="font-mono">{peekPattern.id}</span>
          ) : (
            ""
          )
        }
        footer={
          peekPattern ? (
            <Link
              to={`/agent/logs/${peekPattern.id}`}
              className="btn"
              onClick={() => setPeekPattern(null)}
            >
              Open full page ↗
            </Link>
          ) : undefined
        }
      >
        {peekPattern && (
          <div className="space-y-4">
            <div className="flex items-center gap-2">
              <VerdictPill verdict={peekPattern.verdict} />
              <span className="text-2xs text-ink-400">
                {peekPattern.source || "No source"}
              </span>
            </div>

            <pre className="overflow-auto rounded-md border border-ink-600 bg-surface-sunken p-3 font-mono text-2xs leading-relaxed text-ink-100">
              {peekPattern.template || peekPattern.id}
            </pre>

            <dl className="grid grid-cols-2 gap-x-4 gap-y-2 text-xs">
              <PeekField label="Count">
                <span className="tabular-nums">{peekPattern.count.toLocaleString("en-US")}</span>
              </PeekField>
              <PeekField label="Last seen">
                <span title={fmtAbs(peekPattern.last_seen)}>
                  {fmtRel(peekPattern.last_seen)}
                </span>
              </PeekField>
            </dl>

            <div className="border-t border-ink-600 pt-3">
              <div className="mb-1 text-2xs uppercase tracking-wider text-ink-400">
                Sample log lines
              </div>
              {peekPattern.samples && peekPattern.samples.length > 0 ? (
                <div className="space-y-1.5">
                  {[...peekPattern.samples].reverse().map((s, i) => (
                    <pre
                      key={i}
                      className="overflow-auto whitespace-pre-wrap break-words rounded-md border border-ink-600 bg-surface-sunken p-2 font-mono text-2xs leading-relaxed text-ink-100"
                    >
                      {s}
                    </pre>
                  ))}
                </div>
              ) : (
                <p className="text-xs text-ink-400">No samples captured yet</p>
              )}
            </div>

            <div className="border-t border-ink-600 pt-3">
              <div className="mb-2 text-2xs uppercase tracking-wider text-ink-400">
                What's normal
              </div>
              <PatternBaselines
                frequency={peekPattern.baseline_frequency}
                variance={peekPattern.baseline_variance}
                avg={peekPattern.baseline_avg}
                seasonal={peekPattern.seasonal}
              />
            </div>
          </div>
        )}
      </PeekPanel>
    </>
  );
}
