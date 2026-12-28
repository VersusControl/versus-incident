import { Link, useParams } from "react-router-dom";
import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Brain,
  CheckCircle2,
  ChevronRight,
  Clock,
  Info,
  PhoneCall,
  Sparkles,
  UserPlus,
  XCircle,
} from "lucide-react";
import clsx from "clsx";
import { ApiError, api } from "@/lib/api";
import { alertService, alertServiceWords, confidenceLabel, fmtAbs, fmtRel, incidentTitle } from "@/lib/format";
import { usePermission } from "@/lib/usePermission";
import { incidentSeverity } from "@/lib/severity";
import {
  channelName,
  deliveryErrorLabel,
  deliveryErrorText,
  deliveryReason,
  deliveryStatusLabel,
  hasDeliveryError,
  incidentSourceLabel,
  isLearningFinding,
  isMadeByVersus,
  isSloIncident,
  learningFindingHref,
  notifiedCardView,
  notifyStatusDisplay,
  onCallView,
  isKubernetesIssueIncident,
  kubernetesIssueLinks,
} from "@/lib/incidentPresentation";
import { TopBar } from "@/components/TopBar";
import { PageHeader } from "@/components/PageHeader";
import { SeverityBadge } from "@/components/SeverityBadge";
import { Pill, SourceBadge, VerdictPill } from "@/components/Pill";
import { PatternLink } from "@/components/PatternLink";
import { patternPlace } from "@/lib/decisionLabels";
import { ChannelIcon } from "@/components/ChannelIcon";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { AssignDialog } from "@/components/AssignDialog";
import { AnalysisCard } from "@/components/AnalysisCard";
import { SkCard } from "@/components/Skeleton";
import { RetryableError } from "@/components/RetryableError";
import { useToast } from "@/components/toastContext";
import { RunAnalysisButton } from "@/components/RunAnalysisButton";
import { categoryLabel, errorSentence } from "@/lib/plainText";

// Stable keys written into Incident.content by the backend. Agent-emitted
// incidents (services.CreateIncidentFromFinding) set most of these; manual
// API callers may also include any subset.
type Content = Record<string, unknown>;

function pickString(c: Content, ...keys: string[]): string {
  for (const k of keys) {
    const v = c[k];
    if (typeof v === "string" && v.length > 0) return v;
  }
  return "";
}

function pickNumber(c: Content, ...keys: string[]): number | undefined {
  for (const k of keys) {
    const v = c[k];
    if (typeof v === "number" && Number.isFinite(v)) return v;
  }
  return undefined;
}

function pickList(c: Content, ...keys: string[]): string[] {
  for (const k of keys) {
    const v = c[k];
    if (Array.isArray(v)) {
      return v.filter((x): x is string => typeof x === "string" && x.length > 0);
    }
  }
  return [];
}

// IncidentDetailPage — the triage workhorse (UX_REDESIGN §2.3b). Sticky
// PageHeader carries identity (severity, title, status) and the three
// actions (Assign / Run analysis / Resolve). The body is a two-column grid
// on lg; on mobile the right-rail STATE strip leads, ordered with flex
// `order-*` utilities: STATE → SUMMARY → SUGGESTIONS → AI → NOTIFIED →
// TIMELINE → SAMPLE LOG → PAYLOAD.
export function IncidentDetailPage() {
  const { id = "" } = useParams<{ id: string }>();
  // justRan flips true only after the operator runs a fresh analysis in
  // this page session. It is intentionally NOT persisted: on reload we
  // fall back to a link to the analyses list instead of re-rendering the
  // full result inline.
  const [justRan, setJustRan] = useState(false);
  const canAct = usePermission("incidents:act");
  const [assignOpen, setAssignOpen] = useState(false);
  const { data, isLoading, isError, error, refetch, isFetching } = useQuery({
    queryKey: ["incident", id],
    queryFn: () => api.getIncident(id),
    enabled: !!id,
  });

  const content: Content = (data?.content ?? {}) as Content;

  const alertName = pickString(content, "AlertName", "alertname", "alert_name");
  const summary = pickString(content, "Summary", "summary", "description");
  const severity = incidentSeverity(
    content,
    data?.highest_observed_severity,
    data?.highest_notified_severity,
    data?.severity,
  );
  // A sender can use these field names too. Its values show only in the alert as received.
  const made = isMadeByVersus(data);
  const agentContent: Content = made ? content : {};
  const category = pickString(agentContent, "Category", "category");
  const confidence = confidenceLabel(pickNumber(agentContent, "Confidence", "confidence"));
  const suggestions = pickList(agentContent, "Suggestions", "suggestions");
  const logs = pickString(content, "Logs", "logs", "message");
  const contentStatus = pickString(content, "Status", "status");

  const patternID = pickString(agentContent, "PatternID", "pattern_id");
  const isKubernetesIssue = isKubernetesIssueIncident(data, pickString(content, "AlertKind"));
  const issueLinks = isKubernetesIssue ? kubernetesIssueLinks(data?.source ?? "", pickString(content, "TimelineURL"), pickString(content, "AgentURL")) : [];
  const isKubernetesRule = isKubernetesIssue || patternID.startsWith("kubernetes:");
  const patternTemplate = pickString(agentContent, "PatternTemplate", "pattern_template");
  const frequency = pickNumber(agentContent, "Frequency", "frequency");
  const occurrenceCount = data?.occurrence_count ?? frequency;
  const baseline = pickNumber(agentContent, "Baseline", "baseline");
  const verdict = pickString(agentContent, "Verdict", "verdict");
  const serviceName = pickString(content, "ServiceName", "Service", "service");

  const findingSource = made && isLearningFinding(data?.source) ? data?.source : undefined;
  const isSlo = made && isSloIncident(data?.source);
  const isAgent = !!patternID || (data?.source ?? "").startsWith("agent:");

  const sloMetric = isSlo && patternID ? patternPlace(patternID) : null;

  const notified = notifiedCardView(data ?? {});
  const onCall = onCallView(data ?? {});

  const statusPill = data ? (
    data.resolved ? (
      <Pill tone="good">resolved</Pill>
    ) : data.acked_at ? (
      <Pill tone="accent">acknowledged</Pill>
    ) : (
      <Pill tone="bad">open</Pill>
    )
  ) : null;

  return (
    <>
      {/* Same "#short-id" fallback as the list rows — the entity must not
          change its displayed identity mid-navigation. */}
      <TopBar
        title="Incident"
        subtitle={data ? incidentTitle(data) : incidentTitle({ id })}
      />

      {isLoading && (
        // Full-page skeleton mirroring the real layout — header strip +
        // two card stacks. Never a lone spinner (§2.4).
        <>
          <div
            aria-hidden
            className="shrink-0 border-b border-ink-600 bg-surface-sunken/95 px-4 py-3 lg:px-6"
          >
            <div className="sk h-3 w-20" />
            <div className="sk mt-2 h-5 w-72 max-w-full" />
            <div className="sk mt-2 h-3 w-44" />
          </div>
          <main className="flex-1 overflow-auto p-4 lg:p-6">
            <div className="flex flex-col gap-4 lg:grid lg:grid-cols-[minmax(0,1fr),320px] lg:items-start">
              <div className="flex min-w-0 flex-col gap-4">
                <SkCard lines={4} />
                <SkCard lines={3} />
                <SkCard lines={3} />
              </div>
              <div className="flex flex-col gap-4">
                <SkCard lines={2} />
                <SkCard lines={2} />
                <SkCard lines={2} />
                <SkCard lines={2} />
              </div>
            </div>
          </main>
        </>
      )}

      {isError && (
        <main className="flex-1 overflow-auto p-4 lg:p-6">
          <RetryableError
            context="Couldn't load incident"
            error={error instanceof ApiError && error.status === 404 ? new Error(notFoundText) : error}
            onRetry={() => refetch()}
            retrying={isFetching}
          />
        </main>
      )}

      {data && (
        <>
          <PageHeader
            back={{ to: "/incidents", label: "Incidents" }}
            title={alertName || incidentTitle(data)}
            meta={
              <>
                <SeverityBadge severity={severity} />
                {statusPill}
              </>
            }
            subtitle={
              <span className="flex flex-wrap items-center gap-x-3 gap-y-0.5">
                {data.service && <span>{alertService(data.service)}</span>}
                <span>via {data.source ? incidentSourceLabel(data.source) : "unknown"}</span>
                <span title={fmtAbs(data.created_at)}>
                  {fmtRel(data.created_at)}
                </span>
              </span>
            }
            actions={
              canAct && (
                <>
                  <button className="btn" onClick={() => setAssignOpen(true)}>
                    <UserPlus size={12} />
                    Assign
                  </button>
                  <RunAnalysisButton
                    incidentID={id}
                    onRan={() => setJustRan(true)}
                  />
                  {!data.resolved && <ResolveButton incidentID={data.id} />}
                </>
              )
            }
          />

          <main className="flex-1 overflow-auto p-4 lg:p-6">
            {/* Mobile-first interleave: both column wrappers are
                display:contents below lg so every card participates in the
                outer flex column and is sequenced by its order-N class; at
                lg they become real flex columns inside the 2-col grid. */}
            <div className="flex flex-col gap-4 lg:grid lg:grid-cols-[minmax(0,1fr),320px] lg:items-start">
              {/* ---------- LEFT column (lg) ---------- */}
              <div className="contents lg:flex lg:min-w-0 lg:flex-col lg:gap-4">
                {/* SUMMARY — first thing an operator reads */}
                <div className="card order-2">
                  <div className="card-header gap-2">
                    <span className="card-title">Summary</span>
                    <div className="flex flex-wrap items-center justify-end gap-1.5">
                      {category && <Pill tone="accent">{categoryLabel(category)}</Pill>}
                      {contentStatus && <Pill>{contentStatus}</Pill>}
                    </div>
                  </div>
                  <div className="card-body space-y-3 text-xs text-ink-100">
                    {summary ? (
                      <p className="whitespace-pre-wrap leading-relaxed">
                        {summary}
                      </p>
                    ) : !isKubernetesIssue ? (
                      <p className="text-ink-400">No summary provided.</p>
                    ) : null}
                    {findingSource && (
                      <Link to={learningFindingHref(findingSource)} className="inline-block text-link hover:underline">
                        See this cluster's findings
                      </Link>
                    )}
                    {isSlo && (
                      <Link to={sloMetric && !sloMetric.isLog ? sloMetric.to : "/agent/slo"} className="inline-block text-link hover:underline">
                        {sloMetric && !sloMetric.isLog ? "See this service's metrics" : "See the targets"}
                      </Link>
                    )}
                    {isKubernetesIssue && (
                      <div className="space-y-3 break-words">
                        <dl className="grid grid-cols-2 gap-3">
                          {["Cluster", "Namespace", "Workload", "Affected"].map((key) => (
                            <Fact key={key} k={key} v={pickString(content, key) || "—"} />
                          ))}
                        </dl>
                        {["Evidence", "Changes"].map((key) => (
                          <section key={key} aria-label={key}>
                            <h3 className="font-semibold">{key}</h3>
                            <ul className="list-inside list-disc space-y-1">
                              {pickList(content, key).map((line, index) => <li key={index}>{line}</li>)}
                            </ul>
                            {pickList(content, key).length === 0 && <p className="text-ink-400">None recorded.</p>}
                          </section>
                        ))}
                        {content.HistoryIncomplete === true && <p className="text-sev-warn">Change history is incomplete.</p>}
                        <nav aria-label="Kubernetes issue links" className="flex flex-wrap gap-3">
                          {issueLinks.map(({ label, to }) => <Link key={label} to={to} className="text-link hover:underline">{label}</Link>)}
                        </nav>
                      </div>
                    )}
                    {(confidence !== undefined || serviceName) && (
                      <div className="flex flex-wrap items-center gap-x-4 gap-y-1 border-t border-ink-600 pt-3 text-2xs text-ink-300">
                        {serviceName && (
                          <span>
                            Service{" "}
                            <span className="font-mono text-ink-100">
                              {serviceName}
                            </span>
                          </span>
                        )}
                        {confidence !== undefined && (
                          <span>
                            Confidence{" "}
                            <span className="font-mono text-ink-100">
                              {confidence}
                            </span>
                          </span>
                        )}
                      </div>
                    )}
                  </div>
                </div>

                {/* SUGGESTIONS — agent incidents carry AI remediation hints.
                    Webhook incidents never have them, so an empty card here
                    was permanent noise — render only when there's content. */}
                {suggestions.length > 0 && (
                  <div className="card order-3">
                    <div className="card-header">
                      <span className="card-title flex items-center gap-1.5">
                        <Sparkles size={12} className="text-link" />
                        Suggested next steps
                      </span>
                    </div>
                    <div className="card-body">
                      <ol className="list-decimal space-y-1.5 pl-5 text-xs leading-relaxed text-ink-100">
                        {suggestions.map((s, i) => (
                          <li key={i}>{s}</li>
                        ))}
                      </ol>
                    </div>
                  </div>
                )}

                {/* AI ANALYSIS — existing AnalysisPanel mechanics; loading
                    renders a SkCard so the slot never pops in. */}
                <AnalysisPanel
                  incidentID={id}
                  justRan={justRan}
                  className="order-4"
                />

                {/* TIMELINE */}
                <div className="card order-6">
                  <div className="card-header">
                    <span className="card-title">Timeline</span>
                  </div>
                  {/* Connector lives on a wrapper div, not inside the <ol> —
                      an <ol> only permits <li> children, and a span in the
                      first-child slot also fed space-y an extra margin. */}
                  <div className="card-body relative">
                    {/* Through the icon column: card-body p-4 (16px) + time
                        w-20 (80px) + gap-2.5 (10px) + half a 12px glyph
                        = 112px = left-28. */}
                    <span
                      aria-hidden
                      className="absolute bottom-7 left-28 top-7 w-px -translate-x-1/2 bg-ink-600"
                    />
                  <ol className="space-y-1.5">
                    <TimelineRow
                      at={data.created_at}
                      icon={<Clock size={12} className="text-ink-300" />}
                      label={
                        <>
                          created
                          {data.source ? (
                            <span className="text-ink-300"> ({incidentSourceLabel(data.source)})</span>
                          ) : null}
                        </>
                      }
                    />
                    {notified.rows
                      .filter((row) => row.outcome === "sent")
                      .map((row) => (
                        <TimelineRow
                          key={row.channel}
                          icon={<CheckCircle2 size={12} className="text-sev-ok" />}
                          label={`notified ${channelName(row.channel)}`}
                        />
                      ))}
                    {hasDeliveryError(data) && (
                      <TimelineRow
                        icon={<XCircle size={12} className="text-sev-critical" />}
                        label={deliveryErrorLabel(data.notify_status)}
                        detail={data.notify_error ? deliveryErrorText(data.notify_error) : undefined}
                      />
                    )}
                    <TimelineRow
                      at={data.acked_at ?? undefined}
                      icon={
                        data.acked_at ? (
                          <CheckCircle2 size={12} className="text-sev-info" />
                        ) : (
                          <Clock size={12} className="text-ink-400" />
                        )
                      }
                      label={
                        <span className={data.acked_at ? undefined : "text-ink-300"}>
                          acked
                        </span>
                      }
                    />
                    <TimelineRow
                      at={data.resolved_at ?? undefined}
                      icon={
                        data.resolved ? (
                          <CheckCircle2 size={12} className="text-sev-ok" />
                        ) : (
                          <Clock size={12} className="text-ink-400" />
                        )
                      }
                      label={
                        <span className={data.resolved ? undefined : "text-ink-300"}>
                          resolved
                        </span>
                      }
                    />
                  </ol>
                  </div>
                </div>

                {/* SAMPLE LOG — collapsed, 0px until asked */}
                {(logs || !(findingSource || isSlo)) && <details className="card group order-7">
                  <summary className="flex cursor-pointer select-none list-none items-center gap-1.5 px-4 py-3 text-sm font-semibold text-ink-50 [&::-webkit-details-marker]:hidden">
                    <ChevronRight
                      size={14}
                      className="text-ink-400 transition-transform group-open:rotate-90"
                      aria-hidden
                    />
                    Sample log
                  </summary>
                  <div className="border-t border-ink-600 p-4">
                    {logs ? (
                      <pre className="max-h-48 overflow-auto whitespace-pre-wrap break-words rounded-md bg-surface-sunken p-3 font-mono text-2xs leading-snug text-ink-100">
                        {logs}
                      </pre>
                    ) : (
                      <p className="text-xs text-ink-400">
                        This alert came without a log line.
                      </p>
                    )}
                  </div>
                </details>}

                {/* RAW PAYLOAD — collapsed, always last */}
                <details className="card group order-8">
                  <summary className="flex cursor-pointer select-none list-none items-center gap-1.5 px-4 py-3 text-sm font-semibold text-ink-50 [&::-webkit-details-marker]:hidden">
                    <ChevronRight
                      size={14}
                      className="text-ink-400 transition-transform group-open:rotate-90"
                      aria-hidden
                    />
                    Alert as received
                  </summary>
                  <div className="border-t border-ink-600 p-4">
                    <pre className="max-h-96 overflow-auto whitespace-pre-wrap break-words rounded-md bg-surface-sunken p-3 font-mono text-xs leading-snug text-ink-100">
                      {JSON.stringify(content, null, 2)}
                    </pre>
                  </div>
                </details>
              </div>

              {/* ---------- RIGHT column (lg); STATE leads on mobile ---------- */}
              <div className="contents lg:flex lg:flex-col lg:gap-4">
                {/* STATE — first card on mobile (order-1) */}
                <div className="card order-1">
                  <div className="card-header">
                    {/* Resolve lives in the TopBar (desktop) and the mobile
                        action bar — one primary CTA per screen, not three. */}
                    <span className="card-title">State</span>
                  </div>
                  <div className="card-body space-y-2.5 text-xs">
                    <div className="flex flex-wrap items-center gap-2">
                      {statusPill}
                      {!data.resolved && !data.acked_at && (
                        <span className="text-2xs text-ink-400">not acked</span>
                      )}
                      {!data.resolved && data.acked_at && (
                        <span
                          className="text-2xs text-ink-400"
                          title={fmtAbs(data.acked_at)}
                        >
                          acked {fmtRel(data.acked_at)}
                        </span>
                      )}
                    </div>
                    <dl className="space-y-1.5">
                      <StateRow label="Created">
                        <span title={fmtAbs(data.created_at)}>
                          {fmtRel(data.created_at)}
                        </span>
                      </StateRow>
                      {data.detection_last_seen && (
                        <StateRow label="Last seen">
                          <span title={fmtAbs(data.detection_last_seen)}>
                            {fmtRel(data.detection_last_seen)}
                          </span>
                        </StateRow>
                      )}
                      <StateRow label="Notified">
                        {notifyStatusDisplay(data) === "nothing sent" ? (
                          <span className="text-ink-400">nothing sent</span>
                        ) : data.notify_status === "sent" ? (
                          <span className="inline-flex items-center gap-1 text-sev-ok">
                            <CheckCircle2 size={11} aria-hidden /> sent
                          </span>
                        ) : data.notify_status === "failed" ? (
                          <span className="inline-flex items-center gap-1 text-sev-critical">
                            <XCircle size={11} aria-hidden /> failed
                          </span>
                        ) : data.notify_status ? (
                          <Pill>{deliveryStatusLabel(data.notify_status)}</Pill>
                        ) : (
                          "—"
                        )}
                      </StateRow>
                      <StateRow label="Acked">
                        {data.acked_at ? (
                          <span title={fmtAbs(data.acked_at)}>
                            {fmtRel(data.acked_at)}
                          </span>
                        ) : (
                          "—"
                        )}
                      </StateRow>
                      <StateRow label="Resolved">
                        {data.resolved_at ? (
                          <span title={fmtAbs(data.resolved_at)}>
                            {fmtRel(data.resolved_at)}
                          </span>
                        ) : data.resolved ? (
                          "yes"
                        ) : (
                          "—"
                        )}
                      </StateRow>
                    </dl>
                  </div>
                </div>

                {/* NOTIFIED — per channel, failure reason inline (never
                    tooltip-only) */}
                <div className="card order-5">
                  <div className="card-header">
                    <span className="card-title">Notified</span>
                  </div>
                  <div className="card-body">
                    {notified.empty && (
                      <p className="text-xs text-ink-400">{notified.empty}</p>
                    )}
                    <ul className="space-y-1.5">
                      {notified.rows.map((row) => (
                        <li key={row.channel} className="text-xs text-ink-100">
                          <div className="flex items-center gap-2">
                            <ChannelIcon id={row.channel} size={13} />
                            <span className="min-w-0 flex-1 truncate">{channelName(row.channel)}</span>
                            {row.outcome === "failed" ? (
                              <span className="inline-flex items-center gap-1 text-sev-critical">
                                <XCircle size={12} aria-hidden /> failed
                              </span>
                            ) : row.outcome === "sent" ? (
                              <span className="inline-flex items-center gap-1 text-sev-ok">
                                <CheckCircle2 size={12} aria-hidden /> sent
                              </span>
                            ) : (
                              <Pill>waiting</Pill>
                            )}
                          </div>
                          {row.reason && (
                            <p className="mt-1 break-words rounded-md bg-sev-critical/10 p-2 text-2xs leading-snug text-sev-critical">
                              {deliveryReason(row.reason)}
                            </p>
                          )}
                          {row.note && (
                            <p className="mt-1 flex items-start gap-1.5 rounded-md bg-surface-sunken p-2 text-2xs leading-snug text-ink-300">
                              <Info size={12} className="mt-px shrink-0" aria-hidden />
                              <span className="min-w-0 break-words">{row.note}</span>
                            </p>
                          )}
                        </li>
                      ))}
                    </ul>
                    {notified.unattributedError && (
                      <p className="mt-2 whitespace-pre-line break-words rounded-md bg-sev-critical/10 p-2 text-2xs leading-snug text-sev-critical">
                        {deliveryErrorText(notified.unattributedError)}
                      </p>
                    )}
                    {notified.waiting && (
                      <p className="mt-2 whitespace-pre-line break-words rounded-md bg-sev-warn/10 p-2 text-2xs leading-snug text-ink-200">
                        {deliveryErrorText(notified.waiting)}
                      </p>
                    )}
                  </div>
                </div>

                {/* ON-CALL */}
                <div className="card order-9">
                  <div className="card-header">
                    <span className="card-title">On-call</span>
                  </div>
                  <div className="card-body text-xs">
                    {onCall.label && (
                      <span className={clsx("mb-2 flex items-center gap-1.5", onCall.outcome === "failed" ? "text-sev-critical" : "text-sev-warn")}>
                        {onCall.outcome === "failed" ? <XCircle size={12} aria-hidden /> : <PhoneCall size={12} aria-hidden />}
                        {onCall.label}
                      </span>
                    )}
                    <p className={clsx("break-words",
                      onCall.outcome === "failed" ? "rounded-md bg-sev-critical/10 p-2 text-2xs leading-snug text-sev-critical"
                        : onCall.outcome === "unsure" ? "rounded-md bg-sev-warn/10 p-2 text-2xs leading-snug text-ink-200" : "text-ink-400")}>
                      {onCall.text}
                    </p>
                  </div>
                </div>

                {/* ASSIGNED */}
                <AssignedCard
                  className="order-10"
                  teamID={data.assigned_team_id}
                  memberIDs={data.assigned_member_ids}
                  onEdit={canAct ? () => setAssignOpen(true) : undefined}
                />

                {/* FACTS */}
                <div className="card order-11">
                  <div className="card-header">
                    <span className="card-title">Facts</span>
                  </div>
                  <div className="card-body grid grid-cols-2 gap-x-4 gap-y-3 text-xs">
                    <Fact
                      k="ID"
                      v={<span className="break-all font-mono">{data.id}</span>}
                    />
                    <Fact k="Service" v={alertServiceWords(data.service)} />
                    <Fact
                      k="Source"
                      v={data.source ? <SourceBadge source={data.source} /> : "—"}
                    />
                    <Fact k="Team" v={data.team_id || "—"} />
                  </div>
                </div>

                {/* Agent context — for incidents Versus made. A Kubernetes
                    learning finding and a missed target have none of these. */}
                {made && !findingSource && !isSlo && <div className="card order-12">
                  <div className="card-header">
                    <span className="card-title">Agent context</span>
                    {isAgent && <Pill tone="accent">agent</Pill>}
                  </div>
                  <div className="card-body grid grid-cols-2 gap-x-4 gap-y-3 text-xs">
                    <Fact
                      k={isKubernetesRule ? "Rule" : "Pattern"}
                      v={
                        patternID && isKubernetesRule ? (
                          <span className="break-all font-mono">{patternID}</span>
                        ) : patternID ? (
                          <PatternLink id={patternID} max={13} />
                        ) : (
                          "—"
                        )
                      }
                    />
                    <Fact
                      k="Verdict"
                      v={verdict ? <VerdictPill verdict={verdict} /> : "—"}
                    />
                    <Fact
                      k="Frequency"
                      v={
                        occurrenceCount !== undefined ? (
                          <span className="font-mono">{occurrenceCount}</span>
                        ) : (
                          "—"
                        )
                      }
                    />
                    <Fact
                      k="Baseline"
                      v={
                        baseline !== undefined ? (
                          <span className="font-mono">{baseline}</span>
                        ) : (
                          "—"
                        )
                      }
                    />
                    <div className="col-span-2">
                      <div className="text-2xs uppercase tracking-wider text-ink-400">
                        Template
                      </div>
                      {patternTemplate ? (
                        <pre className="mt-1 max-h-32 overflow-auto whitespace-pre-wrap break-words rounded-md bg-surface-sunken p-2 font-mono text-2xs leading-snug text-ink-100">
                          {patternTemplate}
                        </pre>
                      ) : (
                        <p className="mt-1 text-ink-400">—</p>
                      )}
                    </div>
                  </div>
                </div>}
              </div>
            </div>
          </main>

          {/* Mobile bottom action bar — 44px+ targets, safe-area padded;
              same flows as the header actions. */}
          {canAct && (
            <div className="flex shrink-0 items-center gap-2 border-t border-ink-600 bg-surface-sunken px-4 pb-[max(8px,env(safe-area-inset-bottom))] pt-2 lg:hidden">
              <button
                className="btn min-h-11 flex-1 justify-center"
                onClick={() => setAssignOpen(true)}
              >
                <UserPlus size={12} />
                Assign
              </button>
              <RunAnalysisButton
                incidentID={id}
                onRan={() => setJustRan(true)}
                className="min-h-11 flex-1 justify-center"
              />
              {!data.resolved && (
                <ResolveButton
                  incidentID={data.id}
                  className="min-h-11 flex-1 justify-center"
                />
              )}
            </div>
          )}

          {assignOpen && (
            <AssignDialog
              incidentID={data.id}
              initialTeamID={data.assigned_team_id}
              initialMemberIDs={data.assigned_member_ids}
              onClose={() => setAssignOpen(false)}
            />
          )}
        </>
      )}
    </>
  );
}

// An alert can arrive in a channel before its incident is saved.
const notFoundText = "This incident was deleted, or it still waits to be saved. If you just got its alert, try again in a moment.";

function Fact({ k, v }: { k: string; v: React.ReactNode }) {
  return (
    <div className="min-w-0">
      <div className="text-2xs uppercase tracking-wider text-ink-400">{k}</div>
      <div className="min-w-0 [overflow-wrap:anywhere] text-ink-100">{v}</div>
    </div>
  );
}

// StateRow — one compact label/value line in the STATE card.
function StateRow({
  label,
  children,
}: {
  label: string;
  children: React.ReactNode;
}) {
  return (
    <div className="flex min-w-0 items-center justify-between gap-3">
      <dt className="text-2xs uppercase tracking-wider text-ink-400">{label}</dt>
      <dd className="min-w-0 [overflow-wrap:anywhere] text-right text-ink-100">
        {children}
      </dd>
    </div>
  );
}

// TimelineRow — time (fmtRel + fmtAbs title, "—" when missing) + icon +
// label; failure detail renders inline, never tooltip-only.
function TimelineRow({
  at,
  icon,
  label,
  detail,
}: {
  at?: string;
  icon: React.ReactNode;
  label: React.ReactNode;
  detail?: string;
}) {
  return (
    <li className="flex items-start gap-2.5 py-1 text-xs">
      <span
        className="w-20 shrink-0 pt-px text-right font-mono text-2xs text-ink-300"
        title={at ? fmtAbs(at) : undefined}
      >
        {at ? fmtRel(at) : "—"}
      </span>
      {/* bg-surface ring so the timeline connector ends at the glyph edge
          instead of running through the stroke icons. p-0.5/-ml-0.5 cancel
          out, keeping the glyph center on the connector's 112px line. */}
      <span
        aria-hidden
        className="relative -ml-0.5 mt-0.5 shrink-0 rounded-full bg-surface p-0.5"
      >
        {icon}
      </span>
      <span className="min-w-0 flex-1 text-ink-100">
        {label}
        {detail && (
          <span className="mt-0.5 block whitespace-pre-line break-words text-2xs leading-snug text-sev-critical">
            {detail}
          </span>
        )}
      </span>
    </li>
  );
}

// AnalysisPanel decides what the AI ANALYSIS slot shows:
//   - loading: a SkCard placeholder (no layout pop-in).
//   - just after a run in this session (justRan): the newest analysis
//     rendered in full, one time, plus a link to the full history.
//   - on a fresh load when prior analyses exist: only a link card (the
//     full result is NOT re-rendered).
//   - nothing at all when no analysis has ever been run.
function AnalysisPanel({
  incidentID,
  justRan,
  className,
}: {
  incidentID: string;
  justRan: boolean;
  className?: string;
}) {
  const {
    data: analyses,
    isLoading,
    isError,
    error,
    refetch,
    isFetching,
  } = useQuery({
    queryKey: ["analyses", incidentID],
    queryFn: () => api.listAnalyses(incidentID),
    enabled: !!incidentID,
  });

  if (isLoading) return <SkCard lines={2} className={className} />;
  if (isError) {
    return (
      <div className={className}>
        <RetryableError
          context="Couldn't load analyses"
          error={error}
          onRetry={() => refetch()}
          retrying={isFetching}
        />
      </div>
    );
  }

  const list = analyses?.analyses ?? [];
  const more = analyses?.more === true;
  if (list.length === 0) return null;

  // Backend returns newest first.
  const latest = list[0];

  if (!justRan) {
    // Reload / first visit: surface a link to the analyses list instead
    // of the full inline result.
    return (
      <Link
        to={`/analyses?incident=${incidentID}`}
        className={clsx(
          "card flex items-center justify-between gap-3 p-3 text-xs hover:border-accent/40",
          className,
        )}
      >
        <span className="flex items-center gap-2">
          <Brain size={14} className="text-link" />
          <span className="text-ink-100">
            {more
              ? `More than ${list.length} analyses available`
              : list.length === 1
                ? "1 analysis available"
                : `${list.length} analyses available`}
          </span>
          <span className="text-2xs text-ink-400" title={fmtAbs(latest.requested_at)}>
            latest {fmtRel(latest.requested_at)}
          </span>
        </span>
        <span className="flex items-center gap-1.5 text-link">
          View analysis
          <ChevronRight size={13} />
        </span>
      </Link>
    );
  }

  // Immediately after a fresh run: show the result once, plus a link to
  // the full history.
  return (
    <div className={clsx("space-y-3", className)}>
      <AnalysisCard rec={latest} title="Latest analysis" />
      <Link
        to={`/analyses?incident=${incidentID}`}
        className="inline-flex items-center gap-1.5 text-xs text-link hover:underline"
      >
        View all analyses ({more ? `more than ${list.length}` : list.length})
        <ChevronRight size={12} />
      </Link>
    </div>
  );
}

// ResolveButton posts to /api/admin/incidents/:id/resolve and refreshes
// both the detail view and the incidents list. Uses ConfirmDialog (not
// window.confirm); outcomes confirm via toast as well as the dialog.
function ResolveButton({
  incidentID,
  className,
}: {
  incidentID: string;
  className?: string;
}) {
  const qc = useQueryClient();
  const toast = useToast();
  const [open, setOpen] = useState(false);
  const m = useMutation({
    mutationFn: () => api.resolveIncident(incidentID),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["incident", incidentID] });
      qc.invalidateQueries({ queryKey: ["incidents"] });
      toast.push({ tone: "ok", title: "Incident resolved" });
      setOpen(false);
    },
    onError: (err) => {
      toast.push({
        tone: "error",
        title: "Resolve failed",
        description: errorSentence(err),
      });
    },
  });
  return (
    <>
      <button
        className={clsx("btn", className)}
        aria-label="Mark incident resolved"
        title="Mark this incident as resolved"
        disabled={m.isPending}
        onClick={() => setOpen(true)}
      >
        <CheckCircle2 size={11} />
        {m.isPending ? "Resolving…" : "Resolve"}
      </button>
      {open && (
        <ConfirmDialog
          title="Resolve incident"
          message={
            <>
              Mark this incident as resolved? This stamps a resolved-at
              timestamp and cannot be undone from the UI today.
            </>
          }
          confirmLabel="Resolve"
          busy={m.isPending}
          error={m.isError ? m.error : undefined}
          onConfirm={() => m.mutate()}
          onClose={() => {
            if (!m.isPending) setOpen(false);
          }}
        />
      )}
    </>
  );
}

// AssignedCard renders the team + members currently assigned to the
// incident; the edit flow lives in the shared AssignDialog (opened from
// here or from the page header). Team and member references that no
// longer exist in the roster fall back to their raw id so we don't lie
// to the operator about who is on the hook.
function AssignedCard({
  teamID,
  memberIDs,
  onEdit,
  className,
}: {
  teamID?: string;
  memberIDs?: string[];
  // onEdit is absent for a user who may not change the assignment.
  onEdit?: () => void;
  className?: string;
}) {
  const teamsQ = useQuery({ queryKey: ["teams"], queryFn: api.listTeams });
  const membersQ = useQuery({
    queryKey: ["members"],
    queryFn: api.listMembers,
  });

  const memberById = new Map(
    (membersQ.data ?? []).map((m) => [m.id, m.name] as const),
  );
  const teamName = teamID
    ? ((teamsQ.data ?? []).find((t) => t.id === teamID)?.name ?? teamID)
    : null;

  const hasAssignment = !!teamID || (memberIDs ?? []).length > 0;
  const loading = teamsQ.isLoading || membersQ.isLoading;
  const failed = teamsQ.isError || membersQ.isError;

  return (
    <div className={clsx("card", className)}>
      <div className="card-header">
        <span className="card-title">Assigned</span>
        {onEdit && (
          <button className="btn" onClick={onEdit}>
            <UserPlus size={11} />
            {hasAssignment ? "Change" : "Assign"}
          </button>
        )}
      </div>
      <div className="card-body space-y-2 text-xs">
        {loading ? (
          <div aria-hidden className="space-y-2">
            <div className="sk h-3 w-1/2" />
            <div className="sk h-3 w-2/3" />
          </div>
        ) : failed ? (
          <RetryableError
            context="Couldn't load roster"
            error={teamsQ.error ?? membersQ.error}
            onRetry={() => {
              if (teamsQ.isError) teamsQ.refetch();
              if (membersQ.isError) membersQ.refetch();
            }}
            retrying={teamsQ.isFetching || membersQ.isFetching}
          />
        ) : (
          <>
            <div>
              <div className="text-2xs uppercase tracking-wider text-ink-400">
                Team
              </div>
              <div className="mt-1">
                {teamID ? (
                  <Pill tone="accent">{teamName}</Pill>
                ) : (
                  <span className="text-ink-400">—</span>
                )}
              </div>
            </div>
            <div>
              <div className="text-2xs uppercase tracking-wider text-ink-400">
                Members
              </div>
              <div className="mt-1 flex flex-wrap gap-1">
                {(memberIDs ?? []).length === 0 && (
                  <span className="text-ink-400">—</span>
                )}
                {(memberIDs ?? []).map((id) => (
                  <Pill key={id}>{memberById.get(id) ?? id.slice(0, 8)}</Pill>
                ))}
              </div>
            </div>
          </>
        )}
      </div>
    </div>
  );
}
