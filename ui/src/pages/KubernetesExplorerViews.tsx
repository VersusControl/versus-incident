import { incompleteKubernetesSnapshot, kubernetesAccessLost, kubernetesFailureCode, kubernetesInventoryNotReady } from "@/lib/kubernetesContinuity";
import { useKubernetesCluster, useKubernetesCrashes, useKubernetesCursorReset, useKubernetesFirstReady, useKubernetesQuery as useQuery, useOverviewChanges, type OverviewChangesPage } from "@/lib/useKubernetesCluster";
import { KubernetesIssueAlerts } from "@/pages/KubernetesIssueAlerts";
import { NamespaceSelect } from "@/components/NamespaceSelect";
import { ResourceLogsButton } from "@/components/ResourceLogsButton";
import { KubernetesFilterField, filterFieldControlClass, filterRowClass } from "@/components/KubernetesFilterField";
import { isZeroTime } from "@/lib/kubernetesSyncHealth";
import { kubernetesTimelineWindow } from "@/lib/kubernetesTime";
import { changePageCount, counted, historyCount, overviewCount } from "@/lib/kubernetesEvidence";
import { busyButtonProps } from "@/lib/busyButton";
import { Activity, AlertTriangle, ArrowRight, Boxes, Cpu, GitBranch, History, Layers3, Loader2, Network, RotateCcw, Waypoints, X } from "lucide-react";
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useQueryClient, type Query } from "@tanstack/react-query";
import { Link, useLocation, useSearchParams } from "react-router-dom";
import { SegmentedControl } from "@/components/SegmentedControl";
import { KubernetesPreparingPanel } from "@/components/KubernetesPreparingPanel";
import { evidenceLoading } from "@/lib/kubernetesPending";
import { KubernetesPendingNote } from "@/components/KubernetesPendingNote";
import { KubernetesHistorySaveNotice } from "@/components/KubernetesHistorySaveNotice";
import { KubernetesHistoryOffNotice, KubernetesHelmAccessNotice, KubernetesMetricsServerNotice } from "@/components/KubernetesAccessNotices";
import { countsKnown, helmAccessDenial, historyOffFor, metricsApiMissing, metricsState, useKubernetesNamespaceAccess } from "@/lib/kubernetesNamespaceAccess";
import {
  ApiError,
  type KubernetesChange,
  type KubernetesChangesPage,
  type KubernetesCrashEvent,
  type KubernetesHelmRelease,
  type KubernetesIssue,
  type KubernetesIndexStatus,
  type KubernetesOverview,
  type KubernetesResource,
  type KubernetesTimelinePage,
  type KubernetesTopPage,
  type KubernetesTraffic,
  type KubernetesTrafficEdge,
} from "@/lib/api";
import { datedClock, fullClock, hourMinute, notToday } from "@/lib/kubernetesClock";
import { CursorPagination } from "@/components/Pagination";
import { ListChangedNotice } from "@/components/ListChangedNotice";
import { useCursorPagination } from "@/lib/pagination";
import { type KubernetesExplorerTab } from "./kubernetesExplorerTabs";
import { BreakRow, BreakTimelineLane, CrashJournal, TimelineCard } from "./KubernetesBreakTimeline";
import { KubernetesWarnings } from "./KubernetesWarnings";
import { breakHistoryUnavailable, failureWarnings, issueWarnings, savedBreakHistoryUnavailable } from "./kubernetesWarningItems";
import { KubernetesAgentTab } from "./KubernetesAgentTab";
import { BreakLogActionsSpace, KubernetesBreakLogs, KubernetesBreakLogsProvider } from "./KubernetesBreakLogs";
import { timestampNanos } from "@/lib/useKubernetesBreakLogs";
import { focusedChanges, type FocusedCoverage } from "@/lib/kubernetesFocusedHistory";
import { historyStoreDownMessage, kubernetesHistoryStoreDown, kubernetesReconnecting, reconnectingMessage } from "@/lib/kubernetesLiveFailure";
import { KubernetesTopology } from "./kubernetes/topology/KubernetesTopology";
import { OverviewTopologyMap } from "./kubernetes/topology/OverviewTopologyMap";

const virtualViewportHeight = 440;
const resourceRowHeight = 58;
const virtualOverscan = 6;
type ResourceSelection = (resource: KubernetesResource, drawerTab?: "timeline" | "logs") => void;

function resourceIdForKind(kind: string): string | null {
  const ids: Record<string, string> = {
    Pod: "core~v1~pods",
    Node: "core~v1~nodes",
    Namespace: "core~v1~namespaces",
    Service: "core~v1~services",
    ConfigMap: "core~v1~configmaps",
    Secret: "core~v1~secrets",
    PersistentVolumeClaim: "core~v1~persistentvolumeclaims",
    Deployment: "apps~v1~deployments",
    ReplicaSet: "apps~v1~replicasets",
    StatefulSet: "apps~v1~statefulsets",
    DaemonSet: "apps~v1~daemonsets",
    Job: "batch~v1~jobs",
    CronJob: "batch~v1~cronjobs",
    Event: "core~v1~events",
    Ingress: "networking.k8s.io~v1~ingresses",
    HorizontalPodAutoscaler: "autoscaling~v2~horizontalpodautoscalers",
    HTTPRoute: "gateway.networking.k8s.io~v1~httproutes",
    Gateway: "gateway.networking.k8s.io~v1~gateways",
  };
  return ids[kind] ?? null;
}

function issueResource(issue: KubernetesIssue): KubernetesResource | null {
  const resource_id = resourceIdForKind(issue.root.kind);
  if (!resource_id) return null;
  return {
    resource_id,
    api_version: issue.root.api_version,
    kind: issue.root.kind,
    namespace: issue.root.namespace,
    name: issue.root.name,
    uid: issue.root.uid,
  };
}

function asArray<T>(value: T[] | null | undefined): T[] {
  return Array.isArray(value) ? value : [];
}

function Quantity({ value, kind }: { value?: string; kind: "cpu" | "memory" }) {
  if (!value) return <>Unavailable</>;
  const number = quantityValue(value);
  if (number === null) return <>{value}</>;
  if (kind === "cpu") {
    if (Math.abs(number) < 1) return <>{(number * 1000).toLocaleString(undefined, { maximumFractionDigits: 3 })} mCPU</>;
    return <>{number.toLocaleString(undefined, { maximumFractionDigits: 3 })} {Math.abs(number) === 1 ? "core" : "cores"}</>;
  }
  if (kind === "memory") {
    const units = [["TiB", 2 ** 40], ["GiB", 2 ** 30], ["MiB", 2 ** 20], ["KiB", 2 ** 10], ["B", 1]] as const;
    const [unit, divisor] = units.find(([, factor]) => Math.abs(number) >= factor) ?? units[units.length - 1];
    return <>{(number / divisor).toLocaleString(undefined, { maximumFractionDigits: 2 })} {unit}</>;
  }
  return <>Unavailable</>;
}

const overviewTones = {
  accent: { rail: "from-accent/80", chip: "bg-accent/10 text-link" },
  critical: { rail: "from-sev-critical-solid/80", chip: "bg-sev-critical/10 text-sev-critical" },
  warn: { rail: "from-sev-warn-solid/80", chip: "bg-sev-warn/10 text-sev-warning" },
  ok: { rail: "from-sev-ok-solid/80", chip: "bg-sev-ok/10 text-sev-ok" },
} as const;


const quantityFactors: Record<string, number> = { "": 1, n: 1e-9, u: 1e-6, µ: 1e-6, m: 1e-3, k: 1e3, K: 1e3, M: 1e6, G: 1e9, T: 1e12, P: 1e15, E: 1e18, Ki: 2 ** 10, Mi: 2 ** 20, Gi: 2 ** 30, Ti: 2 ** 40, Pi: 2 ** 50, Ei: 2 ** 60 };

function quantityValue(value?: string): number | null {
  const input = value?.trim();
  if (!input) return null;
  const rational = input.match(/^([+-]?\d+)\/([+-]?\d+)$/);
  if (rational) {
    const denominator = Number(rational[2]);
    const result = Number(rational[1]) / denominator;
    return denominator !== 0 && Number.isFinite(result) ? result : null;
  }
  const match = input.match(/^([+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?)(n|u|µ|m|k|K|M|G|T|P|E|Ki|Mi|Gi|Ti|Pi|Ei)?$/);
  if (!match) return null;
  const result = Number(match[1]) * quantityFactors[match[2] ?? ""];
  return Number.isFinite(result) ? result : null;
}

function formatUsageWindow(value?: string): string {
  if (!value) return "sample";
  const duration = value.match(/^(?:(\d+(?:\.\d+)?)h)?(?:(\d+(?:\.\d+)?)m)?(?:(\d+(?:\.\d+)?)s)?$/);
  if (!duration || !duration[0]) return value;
  const seconds = Number(duration[1] ?? 0) * 3600 + Number(duration[2] ?? 0) * 60 + Number(duration[3] ?? 0);
  return `${Math.round(seconds)} s`;
}

export function PartialFailuresDisclosure({ failures }: { failures?: Array<{ resource_id?: string; scope?: string; class: string }> | null }) {
  const { cluster } = useKubernetesCluster();
  return <KubernetesWarnings warnings={failureWarnings(failures)} scope={JSON.stringify([cluster])} />;
}


function OverviewCard({ title, icon, tone = "accent", meta, action, className = "", delay = 0, children }: {
  title: string;
  icon: ReactNode;
  tone?: keyof typeof overviewTones;
  meta?: ReactNode;
  action?: { label: string; onClick: () => void };
  className?: string;
  delay?: number;
  children: ReactNode;
}) {
  const palette = overviewTones[tone];
  return (
    <article className={`rise-in card group relative flex h-full min-w-0 flex-col overflow-hidden transition-[border-color,box-shadow] duration-200 hover:border-ink-400/70 hover:shadow-overlay ${className}`} style={{ animationDelay: `${delay}ms` }}>
      <span aria-hidden="true" className={`pointer-events-none absolute inset-x-0 top-0 h-0.5 bg-gradient-to-r ${palette.rail} to-transparent`} />
      <header className="card-header gap-3">
        <h2 className="card-title flex min-w-0 items-center gap-2">
          <span className={`inline-flex size-7 shrink-0 items-center justify-center rounded-control ${palette.chip}`}>{icon}</span>
          <span className="truncate">{title}</span>
        </h2>
        {meta}
      </header>
      <div className="min-w-0 flex-1">{children}</div>
      {action && (
        <button type="button" onClick={action.onClick} className="flex w-full items-center justify-between gap-2 border-t border-ink-500/40 px-4 py-2.5 text-left text-xs font-medium text-link transition-colors duration-150 hover:bg-ink-600/30">
          {action.label}
          <ArrowRight size={14} aria-hidden="true" className="transition-transform duration-200 group-hover:translate-x-0.5" />
        </button>
      )}
    </article>
  );
}

function CardSkeleton({ label, rows = 3 }: { label: string; rows?: number }) {
  return (
    <div role="status" aria-label={label} className="space-y-2.5 p-4">
      {Array.from({ length: rows }, (_, index) => <div key={index} className="sk h-4" style={{ width: `${88 - index * 14}%` }} />)}
    </div>
  );
}

function CardNote({ children, tone = "muted" }: { children: ReactNode; tone?: "muted" | "warn" }) {
  return <p role="status" className={`p-4 text-xs ${tone === "warn" ? "text-sev-warning" : "text-ink-300"}`}>{children}</p>;
}

function ExplorerHeader({ icon, title, description, trailing, controlRow = false }: { icon: ReactNode; title: string; description?: string; trailing?: ReactNode; controlRow?: boolean }) {
  return <header className={`card-header gap-3 ${controlRow ? "flex-col items-stretch sm:flex-row sm:items-center sm:flex-nowrap" : "flex-wrap"}`}>
    <div className="flex min-w-0 items-center gap-3">
      <span aria-hidden="true" className="inline-flex size-8 shrink-0 items-center justify-center rounded-control bg-accent/10 text-link">{icon}</span>
      <div className="min-w-0"><h2 className="card-title">{title}</h2>{description && <p className="mt-1 text-2xs text-ink-300">{description}</p>}</div>
    </div>
    {trailing}
  </header>;
}

function statusTone(value: string): string {
  const normalized = value.toLowerCase().replaceAll("_", " ");
    if (/healthy|ready|synced|fresh|succeeded|completed|available|deployed|current/.test(normalized)) return "pill-good";
    if (/failed|degraded|unhealthy|stale|error|missing|out.?of.?sync/.test(normalized)) return "pill-bad";
  if (/warning|progress|pending|suspend/.test(normalized)) return "pill-warn";
  return "pill-accent";
}

function severityTone(value: string): string {
  return value === "critical" ? "pill-bad" : value === "warning" ? "pill-warn" : "pill-accent";
}

function resourceKindTone(kind: string): string {
  if (["Ingress", "HTTPRoute", "Gateway"].includes(kind)) return "text-link";
  if (kind === "Service") return "text-sev-info";
  if (["Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Job", "CronJob", "HorizontalPodAutoscaler"].includes(kind)) return "text-accent-300";
  if (["ConfigMap", "Secret", "PersistentVolumeClaim"].includes(kind)) return "text-sev-warning";
  return "text-sev-ok";
}

/** The most resource kinds the Overview's Topology card lists. */
const overviewTopologyKinds = 6;

/** The Topology card's kind order; kinds not named here keep their base order after these. */
const overviewTopologyPriority = ["Namespace", "Node", "Deployment", "StatefulSet", "DaemonSet", "Service", "Ingress", "Gateway", "HTTPRoute", "Pod", "Job", "CronJob"];
const topologyKindRank = (kind: string) => {
  const rank = overviewTopologyPriority.indexOf(kind);
  return rank < 0 ? overviewTopologyPriority.length : rank;
};

function OverviewTopology({ overview, indexStatus, unavailable, onFullTopology }: { overview: KubernetesOverview; indexStatus: KubernetesIndexStatus | null; unavailable: boolean; onFullTopology: () => void }) {
  const overviewFields = { Node: "nodes", Pod: "pods", Namespace: "namespaces" } as const;
  // A kind the configuration excludes is never read, so it has no count at all.
  const notCollected = new Set(useKubernetesNamespaceAccess().notCollected ?? []);
  const kinds = [...new Set(["Namespace", "Node", "Ingress", "Gateway", "HTTPRoute", "Service", "Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Job", "CronJob", "Pod", "HorizontalPodAutoscaler", "ConfigMap", "Secret", "PersistentVolumeClaim", "Event", ...Object.keys(indexStatus?.kinds ?? {})])].filter((kind) => !notCollected.has(kind));
  const missingCount = { display: "0", reported: false };
  const countFor = (kind: string) => {
    if (unavailable) return missingCount;
    const indexed = indexStatus?.kinds?.[kind];
    if (indexed) {
      if (!Number.isSafeInteger(indexed.records) || indexed.records < 0 || !["ready", "stale", "partial"].includes(indexed.state) || indexed.error) return missingCount;
      return { display: indexed.records.toLocaleString(), reported: true };
    }
    const field = overviewFields[kind as keyof typeof overviewFields];
    if (!field) return missingCount;
    const resourceId = resourceIdForKind(kind);
    if (overview.partial_failures?.some((failure) => !failure.resource_id || failure.resource_id === resourceId) || overview.omitted_categories?.some((category) => category === kind || category === resourceId || category === field)) return missingCount;
    const count = overview[field];
    return Number.isSafeInteger(count) && count >= 0 ? { display: count.toLocaleString(), reported: true } : missingCount;
  };
  const workloadKinds = ["Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Job", "CronJob"];
  const showWorkloads = workloadKinds.some((kind) => !countFor(kind).reported || /partial|stale/.test(countFor(kind).display));
  const workloadUnavailable = unavailable || !Number.isSafeInteger(overview.workloads) || overview.workloads < 0 || overview.partial_failures?.some((failure) => !failure.resource_id || workloadKinds.some((kind) => failure.resource_id === resourceIdForKind(kind))) || overview.omitted_categories?.some((category) => category === "workloads" || workloadKinds.some((kind) => category === kind || category === resourceIdForKind(kind)));
  const counts = kinds.map((kind) => ({ kind, ...countFor(kind) }));
  if (showWorkloads) counts.push({ kind: "Workloads (aggregate)", display: workloadUnavailable ? "0" : overview.workloads.toLocaleString(), reported: !workloadUnavailable });
  // The card lists a few kinds so it stays as short as its neighbours in the
  // row, the ones that say most about the cluster's shape first; any other
  // kind follows in the base order. The rest are one line that opens the
  // Topology tab.
  const reportedCounts = counts.filter((count) => count.reported).sort((left, right) => topologyKindRank(left.kind) - topologyKindRank(right.kind));
  const shownCounts = reportedCounts.slice(0, overviewTopologyKinds);
  const moreKinds = reportedCounts.length - shownCounts.length;
  const unreportedKinds = counts.length - reportedCounts.length;
  const resourceColor = (kind: string) => kind === "Ingress" || kind === "Gateway" || kind === "HTTPRoute" ? "text-accent" : kind === "Service" || kind === "Node" ? "text-sev-info" : kind === "ConfigMap" || kind === "Secret" || kind === "PersistentVolumeClaim" ? "text-sev-warning" : "text-sev-ok";
  return <section aria-label="Overview topology" className="min-w-0">
    <OverviewCard title="Topology" icon={<Network size={15} aria-hidden="true" />} tone="ok" meta={<button type="button" className="btn shrink-0" onClick={onFullTopology}><Network size={14} aria-hidden="true" />Full topology</button>}>
      <div className="min-w-0 space-y-4 p-4 sm:p-5">
        <OverviewTopologyMap onOpen={onFullTopology} />
        <div aria-label="Cluster resource counts" className="min-w-0 space-y-4">
          {shownCounts.length > 0 && <div>
            <h3 className="mb-2 text-2xs font-medium uppercase tracking-wider text-ink-400">Reported resources</h3>
            <dl aria-label="Reported resource counts" className="grid grid-cols-1 gap-x-5 gap-y-1">
              {shownCounts.map(({ kind, display }) => <div key={kind} className="grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-3 py-1">
                <dt title={kind} className="flex min-w-0 items-center gap-2.5 text-xs text-ink-200"><span aria-hidden="true" className={`size-2 shrink-0 rounded-full bg-current ${resourceColor(kind)}`} /><span className="truncate">{kind}</span>{indexStatus?.kinds?.[kind]?.error && <span aria-label={`${kind} could not be read`} className="size-1.5 shrink-0 rounded-full bg-ink-400" />}</dt>
                <dd className="shrink-0 text-sm font-semibold tabular-nums text-ink-100">{display}</dd>
              </div>)}
            </dl>
            {moreKinds > 0 && <button type="button" data-more-kinds className="-ml-1.5 mt-1 inline-flex min-h-11 items-center rounded-control px-1.5 text-2xs sm:min-h-6 text-ink-300 hover:text-link hover:underline focus:outline-none focus-visible:ring-2 focus-visible:ring-accent" onClick={onFullTopology}>+{counted(moreKinds, "more kind")}</button>}
          </div>}
          {unreportedKinds > 0 && <p className="text-2xs text-ink-300">+{counted(unreportedKinds, "kind")} not reported</p>}
        </div>
      </div>
    </OverviewCard>
  </section>;
}

export function KubernetesOverviewTimeline({ overview, onSelectResource, onSelectView }: { overview: KubernetesOverview; onSelectResource: ResourceSelection; onSelectView: (tab: KubernetesExplorerTab) => void }) {
  // The page starts this read with the overview; this card shares it.
  const changes = useOverviewChanges();
  const { refetch: refetchChanges } = changes;
  // No history is kept for a namespace-only identity, so asking again every
  // 30 s could never fill the card; the window stops sliding with it.
  const access = useKubernetesNamespaceAccess();
  const historyIsOff = historyOffFor(access, changes.data, changes.error);
  useEffect(() => {
    if (historyIsOff) return;
    const timer = window.setInterval(() => {
      void refetchChanges();
    }, 30_000);
    return () => window.clearInterval(timer);
  }, [refetchChanges, historyIsOff]);

  const denied = changes.error instanceof ApiError && [401, 403].includes(changes.error.status);
  const warming = kubernetesInventoryNotReady(changes.error);
  // Loading until the first answer: a read in flight, or a server still
  // checking access to stored data. Only an answer or a real failure ends it.
  const changesLoading = !changes.data && !historyIsOff && (warming || changes.isPending);
  const windowEnd = Date.parse(changes.data?.requested_window?.until ?? "");
  const [, setParams] = useSearchParams();
  // The change count opens the Timeline on the window it counted, so the page shows the same number.
  const countedWindow = changes.data?.requested_window;
  const openChanges = countedWindow ? () => setParams((current) => {
    const query = new URLSearchParams(current);
    // Only the card's window: no filter or focus left over from an earlier Timeline visit narrows what it counted.
    for (const field of ["breaks", "namespace", "kind", "center", "root_uid", "occurrence_id", "crash_id", "logs_from", "logs_to", "logs_mode", "logs_pod", "logs_container"]) query.delete(field);
    query.set("view", "timeline");
    query.set("since", countedWindow.since);
    query.set("until", countedWindow.until);
    return query;
  }) : undefined;
  return <><TimelineCard onOpenChanges={openChanges} changes={denied || historyIsOff ? undefined : changes.data} changesLoading={changesLoading} historyOff={historyIsOff} changesAsOf={changes.isError && !warming && changes.data && !historyIsOff ? changes.dataUpdatedAt : undefined} changesError={changes.error} onRetryChanges={() => void refetchChanges()} windowEnd={Number.isFinite(windowEnd) ? windowEnd : changes.dataUpdatedAt || Date.now()} clusterId={overview.cluster_id} onSelectResource={onSelectResource} onSelectView={onSelectView} resourceFor={issueResource} warningsOwned />{changes.isError && !warming && !historyIsOff && <p role="status" className="text-xs text-sev-warning">Recent change history unavailable.<button type="button" className="ml-2 text-link underline" onClick={() => void changes.refetch()}>Retry</button></p>}</>;
}

export function KubernetesOverviewInsights({ overview, indexStatus, unavailable, onSelectView }: { overview: KubernetesOverview; indexStatus: KubernetesIndexStatus | null; unavailable: boolean; onSelectView: (tab: KubernetesExplorerTab) => void }) {
  const { client: api } = useKubernetesCluster();
  const top = useQuery({ queryKey: ["kubernetes-top", "pod", "cpu", 5], queryFn: () => api.kubernetesTop({ kind: "pod", sort: "cpu", limit: 5 }), retry: false });
  const releases = useQuery({ queryKey: ["kubernetes-releases", "overview"], queryFn: () => api.kubernetesReleases({ limit: 5 }), retry: false });
  const traffic = useQuery({ queryKey: ["kubernetes-traffic", "", "15m"], queryFn: () => api.kubernetesTraffic({ window: "15m" }), retry: false });
  // An empty list from a connector that may not list Secrets is not "no
  // releases": Helm keeps them in Secrets, so the server's reason is shown.
  const helmDenied = helmAccessDenial(releases.data, releases.error);
  const releaseList = helmDenied ? [] : asArray(releases.data?.items);
  const unhealthyReleases = releaseList.filter((release) => release.health !== "healthy");
  const trafficEdges = traffic.data?.available ? [...asArray(traffic.data.edges)].sort((left, right) => (right.rate_per_sec ?? 0) - (left.rate_per_sec ?? 0)) : [];

  // Cards in a row stretch to the tallest; the Topology card's kind cap keeps that height bounded.
  return (
    <section aria-label="Triage summary" className="grid min-w-0 gap-4 md:grid-cols-2 xl:grid-cols-3">
      <OverviewCard
        title="Top pod usage"
        icon={<Cpu size={14} aria-hidden="true" />}
        meta={top.data && !metricsApiMissing(top.data) && <span className={`pill ${top.data.fresh ? "pill-good" : ""}`}>{top.data.fresh ? "Fresh" : top.data.availability}</span>}
        delay={40}
      >
        {(top.isPending && !top.data || metricsState(top.data) === "syncing") && <CardSkeleton label="Loading usage ranking" rows={4} />}
        {top.isError && (!top.data || top.error instanceof ApiError && [401, 403].includes(top.error.status)) && <CardNote>Usage ranking unavailable.</CardNote>}
        {top.data && metricsState(top.data) === "forbidden" && <CardNote>Usage metrics are not readable with this access.</CardNote>}
        {top.data && !["syncing", "forbidden"].includes(metricsState(top.data) ?? "") && !(top.error instanceof ApiError && [401, 403].includes(top.error.status)) && (metricsApiMissing(top.data) ? <KubernetesMetricsServerNotice className="p-4" /> : <TopUsageRows data={top.data} compact />)}
      </OverviewCard>

      <OverviewCard
        title="Helm releases"
        icon={<Layers3 size={14} aria-hidden="true" />}
        tone={unhealthyReleases.length > 0 ? "warn" : "accent"}
        meta={releaseList.length > 0 && <span className={`pill ${unhealthyReleases.length > 0 ? "pill-warn" : "pill-good"}`}>{releaseList.length - unhealthyReleases.length}/{releaseList.length} healthy</span>}
        action={{ label: "View all releases", onClick: () => onSelectView("releases") }}
        delay={160}
      >
        {releases.isPending && !releases.data && <CardSkeleton label="Loading release summary" />}
        {helmDenied && <KubernetesHelmAccessNotice access={helmDenied} className="p-4 !text-xs" />}
        {!helmDenied && releases.isError && (!releases.data || releases.error instanceof ApiError && [401, 403].includes(releases.error.status)) && <CardNote>Release summary unavailable.</CardNote>}
        {!helmDenied && releases.data && !(releases.error instanceof ApiError && [401, 403].includes(releases.error.status)) && (releaseList.length === 0 ? <CardNote>No Helm release labels were found.</CardNote> : (
          <ul className="divide-y divide-ink-700">
            {[...unhealthyReleases, ...releaseList.filter((release) => release.health === "healthy")].slice(0, 4).map((release) => (
              <li key={`${release.namespace}:${release.name}`} className="flex items-center gap-3 px-4 py-2.5">
                <span className="min-w-0 flex-1"><span className="block truncate text-xs font-medium text-ink-100">{release.name}</span><span className="block truncate text-2xs text-ink-300">{release.namespace} <span aria-hidden="true">|</span> Revision {release.current.revision}</span></span>
                <span className={`pill ${release.health === "healthy" ? "pill-good" : "pill-warn"}`}>{release.health}</span>
              </li>
            ))}
          </ul>
        ))}
      </OverviewCard>

      <OverviewTopology overview={overview} indexStatus={indexStatus} unavailable={unavailable} onFullTopology={() => onSelectView("topology")} />

      <OverviewCard
        title="Service traffic"
        icon={<Waypoints size={14} aria-hidden="true" />}
        meta={traffic.data?.available ? <span className="pill">{trafficFreshness(traffic.data).label}</span> : traffic.data ? <span className="pill">{trafficUnavailableLabel(traffic.data.reason) === "License required" ? "License required" : "Not connected"}</span> : undefined}
        action={{ label: "View all traffic", onClick: () => onSelectView("traffic") }}
        className="md:col-span-2 xl:col-span-3"
        delay={200}
      >
        {traffic.isPending && !traffic.data && <CardSkeleton label="Loading traffic summary" />}
        {traffic.isError && (!traffic.data || traffic.error instanceof ApiError && [401, 403].includes(traffic.error.status)) && <CardNote>Traffic status not reported.</CardNote>}
        {traffic.data && !(traffic.error instanceof ApiError && [401, 403].includes(traffic.error.status)) && !traffic.data.available && (
          <div className="flex items-start gap-3 p-4">
            <span aria-hidden="true" className="mt-0.5 inline-flex size-8 shrink-0 items-center justify-center rounded-full border border-dashed border-ink-500 text-ink-400"><Waypoints size={14} /></span>
            <p className="text-xs leading-5 text-ink-300">{trafficUnavailableLabel(traffic.data.reason) === "License required" ? "Service-to-service flows need a licensed telemetry source." : "Connect a flow source to see service-to-service request rates, errors, and latency."}</p>
          </div>
        )}
        {traffic.data?.available && !(traffic.error instanceof ApiError && [401, 403].includes(traffic.error.status)) && (trafficEdges.length === 0 ? <CardNote>No service flows were observed in this window.</CardNote> : (
          <ul className="divide-y divide-ink-700">
            {trafficEdges.slice(0, 4).map((edge, index) => (
              <li key={`${trafficWorkloadLabel(edge.from)}:${trafficWorkloadLabel(edge.to)}:${index}`} className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-3 px-4 py-2.5 text-xs">
                <span className="flex min-w-0 items-center gap-2"><span className="truncate text-ink-100">{edge.from.name}</span><ArrowRight size={12} aria-label="to" className="shrink-0 text-ink-400" /><span className="truncate text-ink-100">{edge.to.name}</span></span>
                <span className="tabular-nums text-ink-300">{trafficMetric(edge.rate_per_sec, 2, " req/s")}</span>
              </li>
            ))}
          </ul>
        ))}
      </OverviewCard>
    </section>
  );
}

function TopUsageRows({ data, compact = false }: { data: KubernetesTopPage; compact?: boolean }) {
  const [sort, setSort] = useState<"cpu" | "memory">("cpu");
  const rows = compact ? data.items.slice(0, 5) : data.items;
  const peak = Math.max(0, ...rows.map((row) => quantityValue(sort === "cpu" ? row.cpu : row.memory) ?? 0));
  return (
    <>
      {!compact && <div className="flex items-center justify-between border-b border-ink-700 px-4 py-2"><p className="text-xs text-ink-400">{data.availability} <span aria-hidden="true">|</span> {data.fresh ? "fresh sample" : "sample may be stale"}</p><div role="group" aria-label="Usage sort" className="flex gap-1">{(["cpu", "memory"] as const).map((field) => <button type="button" aria-pressed={sort === field} onClick={() => setSort(field)} className={`rounded-control px-2 py-1 text-xs ${sort === field ? "bg-accent-subtle text-ink-50" : "text-ink-300 hover:bg-ink-800"}`} key={field}>{field === "cpu" ? "CPU" : "Memory"}</button>)}</div></div>}
      {!data.items_available ? <p role="status" className="p-4 text-xs text-ink-300">Usage ranking unavailable; no list was returned.</p> : rows.length === 0 ? <p role="status" className="p-4 text-xs text-ink-300">Usage metrics are {data.availability}.</p> : <div className="divide-y divide-ink-700">{rows.map((row) => {
        const amount = quantityValue(sort === "cpu" ? row.cpu : row.memory);
        return <div key={`${row.namespace}:${row.name}`} className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1.5 px-4 py-3"><span className="min-w-0"><span className="block truncate text-xs font-medium text-ink-100">{row.namespace ? `${row.namespace}/` : ""}{row.name}</span><span className="block truncate text-2xs text-ink-300">{row.owner ? `${row.owner.kind} ` : ""}{formatUsageWindow(row.window)}</span></span><span className="text-right text-xs tabular-nums text-ink-200">{compact ? <><span className="block">CPU <Quantity value={row.cpu} kind="cpu" /></span><span className="block text-2xs text-ink-300">Memory <Quantity value={row.memory} kind="memory" /></span></> : <><span className="block"><Quantity value={sort === "cpu" ? row.cpu : row.memory} kind={sort} /></span><span className="block text-2xs text-ink-300">request <Quantity value={sort === "cpu" ? row.request_cpu : row.request_memory} kind={sort} /></span></> }</span>{compact && amount !== null && peak > 0 && <span aria-hidden="true" className="col-span-2 h-1 overflow-hidden rounded-full bg-ink-600"><span className="block h-full rounded-full bg-gradient-to-r from-accent to-link transition-[width] duration-500" style={{ width: `${Math.max(3, (amount / peak) * 100)}%` }} /></span>}</div>;
      })}</div>}
      {!compact && <PartialFailuresDisclosure failures={data.partial_failures} />}
    </>
  );
}

export function KubernetesExplorerTabContent({ tab, onSelectResource, clusterId, onPageWarnings }: { tab: KubernetesExplorerTab; onSelectResource: ResourceSelection; clusterId?: string; onPageWarnings?: (warnings: string[]) => void }) {
  switch (tab) {
    case "overview": return null;
    case "nodes": return null;
    case "issues": return <IssuesView onSelectResource={onSelectResource} clusterId={clusterId} onPageWarnings={onPageWarnings} />;
    case "resources": return <ResourcesView onSelectResource={onSelectResource} />;
    case "releases": return <ReleasesView />;
    case "gitops": return <GitOpsView />;
    case "timeline": return <TimelineView onSelectResource={onSelectResource} />;
    case "topology": return <KubernetesTopology onSelectResource={onSelectResource} />;
    case "traffic": return <KubernetesTrafficView />;
    case "agent": return <KubernetesAgentTab clusterName={clusterId} />;
  }
}

const trafficWindowMilliseconds = { "5m": 5 * 60_000, "15m": 15 * 60_000, "1h": 60 * 60_000 } as const;

function trafficFreshness(data: KubernetesTraffic) {
  const observedAt = isZeroTime(data.observed_at) ? Number.NaN : Date.parse(data.observed_at ?? "");
  if (!Number.isFinite(observedAt)) return { label: "Freshness unknown", observed: "Observation time unavailable" };
  const age = Math.max(0, Date.now() - observedAt);
  const stale = age > (trafficWindowMilliseconds[data.window as keyof typeof trafficWindowMilliseconds] ?? trafficWindowMilliseconds["15m"]);
  return {
    label: stale ? "Stale" : "Fresh",
    observed: `Observed ${new Date(observedAt).toLocaleString()}`,
  };
}

function trafficUnavailableLabel(reason?: string) {
  return /licen[cs]e|entitlement/i.test(reason ?? "") ? "License required" : "Unavailable";
}

function trafficWorkloadLabel(workload: KubernetesTrafficEdge["from"]) {
  return `${workload.kind} ${workload.namespace ? `${workload.namespace}/` : ""}${workload.name}`;
}

function trafficMetric(value: number | null | undefined, maximumFractionDigits: number, suffix: string, multiplier = 1) {
  if (value == null || !Number.isFinite(value)) return "Unavailable";
  return `${(value * multiplier).toLocaleString(undefined, { maximumFractionDigits })}${suffix}`;
}

function KubernetesTrafficView() {
  const { client: api } = useKubernetesCluster();
  const [namespace, setNamespace] = useState("");
  const [window, setWindow] = useState<"5m" | "15m" | "1h">("15m");
  const traffic = useQuery({
    queryKey: ["kubernetes-traffic", namespace, window],
    queryFn: () => api.kubernetesTraffic({ namespace: namespace.trim() || undefined, window }),
    retry: false,
    refetchInterval: 30_000,
  });
  const data = traffic.data;
  const freshness = data?.available ? trafficFreshness(data) : null;
  const errorIsAccessGate = traffic.error instanceof ApiError && [402, 403].includes(traffic.error.status);

  return <section className="card min-w-0 overflow-hidden transition-[border-color,box-shadow] duration-200 motion-reduce:transition-none" aria-label="Kubernetes traffic flows">
    <ExplorerHeader icon={<Activity size={15} />} title="Service traffic" description="Observed service-to-service flows" trailing={<div className="flex flex-wrap items-center gap-2">
        <label className="sr-only" htmlFor="kubernetes-traffic-namespace">Traffic namespace</label>
        <NamespaceSelect id="kubernetes-traffic-namespace" label="Traffic namespace" value={namespace} onChange={setNamespace} />
        <label className="sr-only" htmlFor="kubernetes-traffic-window">Traffic window</label>
        <select id="kubernetes-traffic-window" className="input w-28" value={window} onChange={(event) => setWindow(event.target.value as typeof window)}>
          <option value="5m">5 minutes</option><option value="15m">15 minutes</option><option value="1h">1 hour</option>
        </select>
        <button type="button" className="btn-icon" aria-label="Refresh traffic" title="Refresh traffic" onClick={() => void traffic.refetch()}><RotateCcw size={14} /></button>
      </div>} />
    {traffic.isPending && <CardSkeleton label="Loading observed traffic flows" rows={5} />}
    {traffic.isError && <div role="status" className="p-4"><p className="text-sm font-medium text-sev-warning">{errorIsAccessGate ? "License or access required" : "Traffic unavailable"}</p><p className="mt-1 break-words text-xs text-ink-400">{traffic.error instanceof Error ? traffic.error.message : "The traffic source could not be queried."}</p></div>}
    {data && !data.available && <div role="status" className="p-5"><span className="pill">{trafficUnavailableLabel(data.reason)}</span><p className="mt-3 max-w-3xl break-words text-sm leading-6 text-ink-200">{data.reason || "No supported traffic source is connected."}</p></div>}
    {data?.available && <>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-2 border-b border-ink-700 px-4 py-3 text-xs">
        <span className={`pill ${statusTone(freshness?.label ?? "unknown")}`}>{freshness?.label}</span>
        <span className="text-ink-300">Source: {data.source || "not reported"}</span>
        <span className="text-ink-400">{data.window} window</span><span className="text-ink-400">{freshness?.observed}</span>
      </div>
      {data.edges?.length ? <div className="max-h-[min(55vh,36rem)] max-w-full overflow-auto">
        <table className="w-full min-w-[760px] text-left text-xs">
          <thead className="border-b border-ink-700 text-2xs uppercase text-ink-400"><tr><th scope="col" className="px-4 py-2">From</th><th scope="col" className="px-4 py-2">To</th><th scope="col" className="px-4 py-2 text-right">Rate</th><th scope="col" className="px-4 py-2 text-right">Errors</th><th scope="col" className="px-4 py-2 text-right">P95</th><th scope="col" className="px-4 py-2 text-right">Bytes/s</th></tr></thead>
          <tbody className="divide-y divide-ink-700">{data.edges.map((edge, index) => <tr key={`${edge.from.namespace}/${edge.from.name}:${edge.to.namespace}/${edge.to.name}:${index}`}><th scope="row" className="max-w-64 truncate px-4 py-3 font-medium text-ink-100">{trafficWorkloadLabel(edge.from)}</th><td className="max-w-64 truncate px-4 py-3 text-ink-200">{trafficWorkloadLabel(edge.to)}</td><td className="px-4 py-3 text-right tabular-nums text-ink-200">{trafficMetric(edge.rate_per_sec, 2, " req/s")}</td><td className="px-4 py-3 text-right tabular-nums text-ink-200">{trafficMetric(edge.error_rate, 2, "%", 100)}</td><td className="px-4 py-3 text-right tabular-nums text-ink-200">{trafficMetric(edge.p95_ms, 1, " ms")}</td><td className="px-4 py-3 text-right tabular-nums text-ink-200">{trafficMetric(edge.bytes_per_sec, 1, "")}</td></tr>)}</tbody>
        </table>
      </div> : <p role="status" className="p-5 text-sm text-ink-300">No service flows were observed in this window.</p>}
      <footer className="flex flex-wrap gap-x-5 gap-y-2 border-t border-ink-700 px-4 py-3 text-2xs text-ink-300">
        <span>{data.unmapped} unmapped flows</span>
        {data.external?.length ? <span>External destinations: {data.external.join(", ")}</span> : null}
        {data.truncated && <span className="text-sev-warning">Flow results are truncated.</span>}
      </footer>
    </>}
  </section>;
}

function IssuesView({ onSelectResource, clusterId, onPageWarnings }: { onSelectResource: ResourceSelection; clusterId?: string; onPageWarnings?: (warnings: string[]) => void }) {
  const { client: api } = useKubernetesCluster();
  const firstReadyAt = useKubernetesFirstReady();
  const [severity, setSeverity] = useState("");
  const [namespace, setNamespace] = useState("");
  const [params] = useSearchParams();
  const since = params.get("since") || undefined;
  const until = params.get("until") || undefined;
  const historical = Boolean(since || until);
  const paging = useCursorPagination(JSON.stringify(["issues", namespace, severity, since, until]));
  const { key } = useKubernetesCluster();
  const issues = useQuery({
    queryKey: ["kubernetes-issues", namespace, severity, since, until, paging.cursor],
    queryFn: ({ signal }) => api.kubernetesIssues({ namespace, severity, since, until, limit: 20, cursor: paging.cursor }, signal),
    placeholderData: (previous, query) => JSON.stringify(query?.queryKey.slice(0, 5)) === JSON.stringify(key("kubernetes-issues", namespace, severity)) ? previous : undefined,
    retry: false,
  });
  const issuesReset = useKubernetesCursorReset(paging, issues);
  const issuesFault = issues.isError && !issuesReset;
  const active = useQuery({ queryKey: ["kubernetes-issues", "current-counts", namespace, severity], queryFn: () => api.kubernetesIssues({ namespace, severity, limit: 1 }), enabled: historical, retry: false });
  const denied = issues.error instanceof ApiError && [401, 403].includes(issues.error.status);
  const current = historical ? active.data : issues.data;
  const currentFault = historical ? active.isError : issuesFault;
  // The server only reports severities it matched, so a missing key in a
  // trusted response means zero. Counts are unknown only when there is no
  // response, or a fault or incomplete snapshot returned no items.
  const access = useKubernetesNamespaceAccess();
  // A page that says its count is unknown, or carries no totals (a later page
  // whose first page is not at hand), never shows zeros.
  const totalsKnown = Boolean(current && !current.count_unknown && current.totals && (current.items.length > 0 || countsKnown(access, current, currentFault)));
  const totals = totalsKnown && current?.totals ? current.totals : {};
  // Live issues listed while saved break history did not answer: the page
  // warning goes to the top bar with the page's other warnings, and the card
  // shows no "ready" state for a page that is not complete.
  const historyMissing = Boolean(issues.data && breakHistoryUnavailable(issues.data.partial_failures));
  const historyWarning = historyMissing ? savedBreakHistoryUnavailable : "";
  useEffect(() => { onPageWarnings?.(historyWarning ? [historyWarning] : []); }, [historyWarning, onPageWarnings]);
  useEffect(() => () => onPageWarnings?.([]), [onPageWarnings]);
  return (
    <section className="card overflow-hidden transition-[border-color,box-shadow] duration-200 motion-reduce:transition-none" aria-label="Kubernetes issues">
      <ExplorerHeader icon={<AlertTriangle size={15} />} title="Issues" trailing={!denied && issues.data && (issuesFault || !historyMissing) && <span className={`pill ${statusTone(issuesFault ? "error" : issues.data.sync.state)}`}>{issuesFault ? "unavailable" : issues.data.sync.state}</span>} />
      <KubernetesIssueAlerts />
      <div className={`${filterRowClass} border-b border-ink-700 p-3`}>
        <KubernetesFilterField label="Severity"><select aria-label="Issue severity" className={filterFieldControlClass} value={severity} onChange={(event) => setSeverity(event.target.value)}><option value="">All severities</option><option value="critical">Critical</option><option value="warning">Warning</option><option value="info">Info</option></select></KubernetesFilterField>
        <KubernetesFilterField label="Namespace"><NamespaceSelect label="Issue namespace" value={namespace} onChange={setNamespace} className={filterFieldControlClass} /></KubernetesFilterField>
      </div>
      {issues.isPending && <CardSkeleton label="Loading grouped issues" rows={5} />}
      {(issues.unpublished || issues.data?.sync.state === "syncing") && !firstReadyAt && <div className="p-3"><KubernetesPreparingPanel progress={issues.data?.sync.progress} /></div>}
      {issuesFault && <p role="status" className="p-4 text-sm text-ink-300">Grouped issues are unavailable.</p>}
      {issuesReset === "notice" && <ListChangedNotice onBack={paging.resetPage} className="border-b border-ink-700" />}
      {/* A resync after the first publication keeps the grouped issues on
          screen; only a cluster that has never published has nothing to keep. */}
      {!denied && issues.data && (Boolean(firstReadyAt) || issues.data.sync.state !== "syncing") && <>
        <KubernetesHistorySaveNotice pages={[issues.data]} className="border-b border-ink-700 px-4 py-2" />
        <div className="flex flex-wrap gap-2 border-b border-ink-700 px-4 py-3">{(severity ? [severity] : ["critical", "warning", "info"]).map((key) => <span className={`pill inline-flex gap-1.5 ${severityTone(key)}`} key={key}><span>{key}</span><span aria-label={`${key} count`}>{totalsKnown ? historyCount(totals[key] ?? 0, current?.count_capped) : "Unknown"}</span></span>)}</div>
        {current?.count_capped && <p className="px-4 py-2 text-xs text-ink-300">Counts are lower bounds from a bounded sample.</p>}
        <div className="max-h-[min(55vh,36rem)] divide-y divide-ink-700 overflow-y-auto">{issues.data.items.map((issue, index) => <BreakRow key={`${issue.rule}:${issue.root.uid ?? issue.root.name}:${index}`} issue={issue} resource={issueResource(issue)} onSelectResource={onSelectResource} clusterId={clusterId} warningScope={JSON.stringify([namespace, severity, paging.cursor])} sourceSync={issuesFault ? undefined : issues.data?.sync} sourceFailures={issues.data?.partial_failures} collapsed />)}</div>
        {issues.data.items.length === 0 && !issues.data.next && !incompleteKubernetesSnapshot(issues.data) && !issuesFault && <p className="p-6 text-center text-sm text-ink-400">No issues match these filters.</p>}
        <PartialFailuresDisclosure failures={issues.data.partial_failures?.filter((failure) => !breakHistoryUnavailable([failure]))} />
        <CursorPagination state={paging} next={issues.data.next} total={issues.data.count_unknown ? undefined : issues.data.total} limit={issues.data.limit} capped={issues.data.count_capped} count={issues.data.items.length} />
      </>}
    </section>
  );
}

function ResourcesView({ onSelectResource }: { onSelectResource: ResourceSelection }) {
  const { client: api } = useKubernetesCluster();
  const [query, setQuery] = useState("");
  const [kind, setKind] = useState("All");
  const paging = useCursorPagination(`resources:${query}:${kind}`);
  const inventory = useQuery({ queryKey: ["kubernetes-resources-view", query, kind, paging.cursor], queryFn: () => api.kubernetesWorkloads({ q: query.trim() || undefined, kind: kind === "All" ? undefined : kind, limit: 20, cursor: paging.cursor }), retry: false });
  const inventoryReset = useKubernetesCursorReset(paging, inventory);
  const resources = asArray(inventory.data?.items);
  const kinds = ["Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob", "Pod"];
  return <section className="card overflow-hidden transition-[border-color,box-shadow] duration-200 motion-reduce:transition-none" aria-label="Kubernetes resources">
    <ExplorerHeader icon={<Boxes size={15} />} title="Resource inventory" />
    <div className="grid gap-2 border-b border-ink-700 p-3 sm:grid-cols-[minmax(0,1fr)_14rem]"><input aria-label="Filter resources" className="input w-full" value={query} onChange={(event) => setQuery(event.target.value)} placeholder="Filter resource names"/><select aria-label="Resource kind" className="input w-full" value={kind} onChange={(event) => setKind(event.target.value)}><option>All</option>{kinds.map((value) => <option key={value}>{value}</option>)}</select></div>
    {inventory.isPending && <CardSkeleton label="Loading Kubernetes resources" rows={5} />}
    {inventory.isError && !inventoryReset && <CardNote>Resource inventory is unavailable.</CardNote>}
    {inventoryReset === "notice" && <ListChangedNotice onBack={paging.resetPage} />}
    {inventory.data && <><VirtualList ariaLabel="Virtualized Kubernetes resources" items={resources} itemHeight={resourceRowHeight} renderItem={(item) => <div className="flex h-full min-w-0 items-center border-b border-ink-700"><button type="button" onClick={() => onSelectResource(item)} className="grid h-full w-full min-w-0 flex-1 grid-cols-[minmax(0,1fr)_auto] items-center gap-3 px-4 text-left transition-colors duration-150 motion-reduce:transition-none hover:bg-ink-800/60 sm:grid-cols-[minmax(0,1fr)_minmax(0,0.7fr)_9rem]"><span className="min-w-0"><span className="block truncate text-xs font-medium text-ink-100">{item.name}</span><span className="block truncate text-2xs text-ink-300 sm:hidden">{item.namespace || "Cluster scope"}</span></span><span className="hidden truncate text-xs text-ink-300 sm:block">{item.namespace || "Cluster scope"}</span><span className={`pill ${resourceKindTone(item.kind)}`}>{item.kind}</span></button><div className="px-2"><ResourceLogsButton resource={item} onSelect={onSelectResource} /></div></div>} />
    {resources.length === 0 && <p role="status" className="p-6 text-center text-sm text-ink-300">No resources match these filters.</p>}
    <CursorPagination state={paging} next={inventory.data.next} total={inventory.data.total} limit={inventory.data.limit} count={resources.length} />
    <PartialFailuresDisclosure failures={inventory.data.partial_failures} />
    </>}
  </section>;
}

function VirtualList<T>({ ariaLabel, items, itemHeight, renderItem, itemKey }: { ariaLabel: string; items: T[]; itemHeight: number; renderItem: (item: T, index: number) => ReactNode; itemKey?: (item: T) => string }) {
  const [scrollTop, setScrollTop] = useState(0);
  const visibleCount = Math.ceil(virtualViewportHeight / itemHeight) + virtualOverscan * 2;
  const start = Math.max(0, Math.min(Math.floor(scrollTop / itemHeight) - virtualOverscan, items.length - visibleCount));
  const end = Math.min(items.length, start + visibleCount);
  return <div role="list" aria-label={ariaLabel} className="max-h-[27.5rem] overflow-y-auto" onScroll={(event) => setScrollTop(event.currentTarget.scrollTop)}>
    <div style={{ height: start * itemHeight }} aria-hidden="true" />
    {items.slice(start, end).map((item, offset) => <div role="listitem" style={{ height: itemHeight }} key={itemKey ? itemKey(item) : offset + start}>{renderItem(item, offset + start)}</div>)}
    <div style={{ height: Math.max(0, (items.length - end) * itemHeight) }} aria-hidden="true" />
  </div>;
}

function ReleasesView() {
  const { client: api } = useKubernetesCluster();
  const paging = useCursorPagination("helm-releases");
  const releases = useQuery({ queryKey: ["kubernetes-releases", paging.cursor], queryFn: () => api.kubernetesReleases({ limit: 20, cursor: paging.cursor }), retry: false });
  const releasesReset = useKubernetesCursorReset(paging, releases);
  const helmDenied = helmAccessDenial(releases.data, releases.error);
  return <section className="card overflow-hidden transition-[border-color,box-shadow] duration-200 motion-reduce:transition-none" aria-label="Helm releases"><ExplorerHeader icon={<Layers3 size={15} />} title="Helm releases" trailing={<span className="text-xs text-ink-400">Label metadata only</span>} />
    {releases.isPending && <CardSkeleton label="Loading release metadata" rows={5} />}
    {helmDenied ? <KubernetesHelmAccessNotice access={helmDenied} /> : <>
    {releases.isError && !releasesReset && <p role="status" className="p-4 text-sm text-ink-300">Release metadata is unavailable.</p>}{releasesReset === "notice" && <ListChangedNotice onBack={paging.resetPage} />}
    {releases.data && <><div className="max-h-[min(55vh,36rem)] divide-y divide-ink-700 overflow-y-auto">{releases.data.items.map((release) => <ReleaseRow release={release} key={`${release.namespace}:${release.name}`} />)}</div>{releases.data.items.length === 0 && <p className="p-6 text-center text-sm text-ink-400">No Helm release labels were found.</p>}<CursorPagination state={paging} next={releases.data.next} total={releases.data.total} limit={releases.data.limit} count={releases.data.items.length}/><PartialFailuresDisclosure failures={releases.data.partial_failures}/></>}
    </>}
  </section>;
}

function ReleaseRow({ release }: { release: KubernetesHelmRelease }) {
  const [expanded, setExpanded] = useState(false);
  return <article className="border-b border-ink-700/70"><button type="button" aria-expanded={expanded} onClick={() => setExpanded((value) => !value)} className="grid w-full grid-cols-[minmax(0,1fr)_auto] items-center gap-3 px-4 py-3 text-left transition-colors duration-150 motion-reduce:transition-none hover:bg-ink-800/60 sm:grid-cols-[minmax(0,1fr)_minmax(0,0.7fr)_8rem_7rem]"><span className="min-w-0"><span className="block truncate text-sm font-medium text-ink-100">{release.name}</span><span className="block text-2xs text-ink-300">{release.namespace}</span></span><span className={`pill w-fit justify-self-start ${statusTone(release.current.status || "unknown")}`}>{release.current.status || "unknown"}</span><span className="hidden text-xs text-ink-300 sm:block">Revision {release.current.revision}</span><span className={`pill w-fit justify-self-start ${statusTone(release.health)}`}>{release.health}</span></button>{expanded && <ol className="divide-y divide-ink-700 border-t border-ink-700 bg-ink-900/30 px-4">{release.history.map((revision) => <li className="flex justify-between gap-3 py-2 text-xs" key={revision.revision}><span className="text-ink-200">Revision {revision.revision}</span><span className={`pill ${statusTone(revision.status)}`}>{revision.status}</span><time className="text-ink-400">{revision.created ? new Date(revision.created).toLocaleString() : "Time unavailable"}</time></li>)}</ol>}</article>;
}

/** A failure class that says what the identity may read, not that a read broke. */
function capabilityGap(failureClass: string): boolean {
  return ["forbidden", "unauthorized", "namespace_scope"].includes(failureClass);
}

function GitOpsView() {
  const { client: api } = useKubernetesCluster();
  const appsPaging = useCursorPagination("gitops-apps");
  const apps = useQuery({ queryKey: ["kubernetes-gitops-apps", appsPaging.cursor], queryFn: () => api.kubernetesGitOpsApps({ limit: 20, cursor: appsPaging.cursor }), retry: false });
  const rolloutsPaging = useCursorPagination("gitops-rollouts");
  const rollouts = useQuery({ queryKey: ["kubernetes-rollouts", rolloutsPaging.cursor], queryFn: () => api.kubernetesRollouts({ limit: 20, cursor: rolloutsPaging.cursor }), retry: false });
  const appsReset = useKubernetesCursorReset(appsPaging, apps);
  const rolloutsReset = useKubernetesCursorReset(rolloutsPaging, rollouts);
  // An empty list the connector was refused is not "none returned": the kinds
  // are installed but this access cannot list them. The server says so with
  // `access: "not_readable"` and a sentence; a refused partial failure from an
  // older server reads the same way.
  const refusedMessage = (page: { items: unknown[]; access?: string; access_message?: string; partial_failures?: Array<{ class: string }> } | undefined, fallback: string) => {
    if (!page || page.items.length) return undefined;
    if (page.access === "not_readable") return page.access_message?.trim() || fallback;
    return page.partial_failures?.some((failure) => capabilityGap(failure.class)) ? fallback : undefined;
  };
  const appsRefused = refusedMessage(apps.data, "GitOps applications are not readable with this access.");
  const rolloutsRefused = refusedMessage(rollouts.data, "Rollouts are not readable with this access.");
  return <div className="space-y-4"><PartialFailuresDisclosure failures={[...(apps.data?.partial_failures ?? []), ...(rollouts.data?.partial_failures ?? [])]} /><section className="card overflow-hidden transition-[border-color,box-shadow] duration-200 motion-reduce:transition-none" aria-label="GitOps applications"><ExplorerHeader icon={<GitBranch size={15} />} title="GitOps applications" trailing={apps.data && <span className={`pill ${appsRefused ? "" : apps.data.available ? "pill-good" : "pill-warn"}`}>{appsRefused ? "Not readable" : apps.data.available ? "Detected" : "Not detected"}</span>} />
    {apps.isPending && <CardSkeleton label="Loading GitOps applications" rows={5} />}{apps.isError && !appsReset && <p role="status" className="p-4 text-sm text-sev-warning">GitOps status is unavailable.</p>}{appsReset === "notice" && <ListChangedNotice onBack={appsPaging.resetPage} />}{apps.data && <>{!apps.data.available && !appsRefused && <p role="status" className="p-4 text-sm text-ink-300">{apps.data.reason || "No GitOps APIs detected."}</p>}<div className="max-h-[min(55vh,36rem)] divide-y divide-ink-700 overflow-y-auto">{apps.data.items.map((app) => <article className="grid gap-2 px-4 py-3 sm:grid-cols-[minmax(0,1fr)_8rem_8rem_8rem]" key={`${app.tool}:${app.namespace}:${app.name}`}><span className="min-w-0"><span className="block truncate text-sm font-medium text-ink-100">{app.name}</span><span className="flex flex-wrap gap-x-2 text-2xs text-ink-300"><span>{app.namespace}</span><span>{app.tool}</span><span>{app.kind}</span></span></span><span className="pill w-fit">{app.sync}</span><span className="pill w-fit">{app.health}</span><span className="truncate text-xs text-ink-400" title={app.revision}>{app.revision || "Revision unavailable"}</span>{app.message && <p className="break-words text-xs text-ink-300 sm:col-span-4">{app.message}</p>}</article>)}</div>{apps.data.items.length === 0 && (apps.data.available || appsRefused) && <p role="status" data-gitops-refused={appsRefused ? "" : undefined} className="p-6 text-center text-sm text-ink-400">{appsRefused ?? "No GitOps applications were returned."}</p>}<CursorPagination state={appsPaging} next={apps.data.next} total={apps.data.total} limit={apps.data.limit} count={apps.data.items.length}/></>}</section>
    <section className="card overflow-hidden transition-[border-color,box-shadow] duration-200 motion-reduce:transition-none" aria-label="Argo Rollouts"><ExplorerHeader icon={<RotateCcw size={15} />} title="Argo Rollouts" />
      {rollouts.isPending && <CardSkeleton label="Loading Argo Rollouts" rows={5} />}{rollouts.isError && !rolloutsReset && <p role="status" className="p-4 text-sm text-sev-warning">Rollout inventory is unavailable.</p>}{rolloutsReset === "notice" && <ListChangedNotice onBack={rolloutsPaging.resetPage} />}{rollouts.data && <>{!rollouts.data.available && !rolloutsRefused && <p role="status" className="p-4 text-sm text-ink-300">{rollouts.data.reason || "Argo Rollouts are not available."}</p>}<div className="max-h-[min(55vh,36rem)] divide-y divide-ink-700 overflow-y-auto">{rollouts.data.items.map((rollout) => <article className="space-y-2 px-4 py-3" key={`${rollout.namespace}:${rollout.name}`}><div className="flex flex-wrap items-center gap-2"><h3 className="min-w-0 flex-1 break-all text-sm font-medium text-ink-100">{rollout.namespace}/{rollout.name}</h3><span className="pill">{rollout.phase}</span></div><dl className="grid gap-2 text-xs sm:grid-cols-2"><div><dt className="text-ink-400">Strategy</dt><dd className="mt-1 text-ink-200">{rollout.strategy || "Unavailable"}</dd></div><div><dt className="text-ink-400">Step</dt><dd className="mt-1 text-ink-200">{rollout.total_steps > 0 ? `${rollout.step} of ${rollout.total_steps}` : "Unavailable"}</dd></div><div><dt className="text-ink-400">Canary weight</dt><dd className="mt-1 text-ink-200">{rollout.weight === undefined ? "Unavailable" : `${rollout.weight}%`}</dd></div><div><dt className="text-ink-400">Stable and canary ReplicaSets</dt><dd className="mt-1 break-words text-ink-200">{rollout.stable_rs || "Unavailable"} / {rollout.canary_rs || "Unavailable"}</dd></div></dl>{rollout.message && <p className="break-words text-xs text-ink-300">{rollout.message}</p>}</article>)}</div>{rollouts.data.items.length === 0 && (rollouts.data.available || rolloutsRefused) && <p role="status" className="p-6 text-center text-sm text-ink-300">{rolloutsRefused ?? "No Rollouts were returned."}</p>}<CursorPagination state={rolloutsPaging} next={rollouts.data.next}/></>}
    </section>
  </div>;
}

type TimelineMinutes = 0 | 15 | 60 | 360 | 1440 | 10080 | 43200 | 129600;
const timelineRanges: ReadonlyArray<readonly [TimelineMinutes, string]> = [[15, "15m"], [60, "1h"], [360, "6h"], [1440, "24h"], [10080, "7d"], [43200, "30d"], [129600, "90d"], [0, "All retained"]];

function TimelineRangeControl({ minutes, onChange, loading, compact = false }: { minutes: TimelineMinutes; onChange: (minutes: TimelineMinutes) => void; loading: boolean; compact?: boolean }) {
  return <div role="group" aria-label="Timeline window" aria-busy={loading} className={`flex min-w-0 max-w-full flex-wrap items-center ${compact ? "rounded-control border border-ink-500 bg-surface" : "gap-1"}`}>
    {timelineRanges.map(([value, label]) => <button type="button" aria-pressed={minutes === value} onClick={() => onChange(value)} className={`shrink-0 whitespace-nowrap rounded-control px-3 text-xs transition-colors duration-150 motion-reduce:transition-none ${compact ? "py-1" : "py-1.5"} ${minutes === value ? "bg-accent-subtle text-ink-50" : "text-ink-300 hover:bg-ink-800"}`} key={value}>{label}</button>)}
    <span data-range-spinner className="inline-flex size-6 shrink-0 items-center justify-center text-ink-300">{loading && <Loader2 size={13} role="status" aria-label="Loading timeline range" className="animate-spin motion-reduce:animate-none" />}</span>
  </div>;
}

function TimelineView({ onSelectResource }: { onSelectResource: ResourceSelection }) {
  const { cluster } = useKubernetesCluster();
  const { search } = useLocation();
  const focus = new URLSearchParams(search);
  const rootUID = focus.get("root_uid");
  const access = useKubernetesNamespaceAccess();
  // A focused break timeline is read from saved history, which is not kept for
  // a namespace-only identity; say so instead of failing every read.
  if (rootUID && !access.clusterWide) return <RootTimelineHistoryOff focus={focus} rootUID={rootUID} />;
  return rootUID ? <RootTimelineView key={JSON.stringify([cluster, rootUID, focus.get("occurrence_id"), focus.get("crash_id"), focus.get("center"), focus.get("namespace"), focus.get("kind")])} rootUID={rootUID} focus={focus} onSelectResource={onSelectResource} /> : <UnfocusedTimelineView onSelectResource={onSelectResource} />;
}

function RootTimelineHistoryOff({ rootUID, focus }: { rootUID: string; focus: URLSearchParams }) {
  const unfocused = new URLSearchParams(focus);
  for (const name of ["root_uid", "occurrence_id", "crash_id", "center", "logs_from", "logs_to", "logs_mode", "logs_pod", "logs_container"]) unfocused.delete(name);
  return <section className="card overflow-clip" aria-label="Kubernetes change timeline">
    <div className="flex min-w-0 flex-wrap items-center gap-2 border-b border-ink-700 px-4 py-2 text-xs"><span className="text-ink-300">Filtered</span><span className="pill max-w-full"><span className="truncate" title={rootUID}>{rootUID}</span><Link to={`?${unfocused}`} className="ml-2" aria-label="Clear root filter" title="Clear root filter"><X size={12} aria-hidden="true" /></Link></span></div>
    <KubernetesHistoryOffNotice />
  </section>;
}

function RootTimelineView({ rootUID, focus, onSelectResource }: { rootUID: string; focus: URLSearchParams; onSelectResource: ResourceSelection }) {
  const { client: api, cluster, key } = useKubernetesCluster();
  const center = focus.get("center");
  const occurrenceID = focus.get("occurrence_id") || undefined;
  const crashID = focus.get("crash_id") || undefined;
  const centerTime = center ? Date.parse(center) : NaN;
  const centered = Number.isFinite(centerTime);
  const [minutes, setMinutes] = useState<TimelineMinutes>(60);
  const namespace = focus.get("namespace") ?? "";
  const kind = focus.get("kind") ?? "";
  const [windowEnd] = useState(() => centered ? centerTime : Date.now());
  const [journalCeiling] = useState(Date.now);
  const { since, until } = kubernetesTimelineWindow(windowEnd, minutes, centered);
  const cache = useQueryClient();
  const seedKey = key("break-seed", rootUID, namespace, occurrenceID, center || undefined);
  const seed = cache.getQueryData<KubernetesIssue>(seedKey);
  const [authorityHeld, setAuthorityHeld] = useState(false);
  const [checkingContext, setCheckingContext] = useState(false);
  const [awaitingWindowProof, setAwaitingWindowProof] = useState(false);
  const [logAuthorityError, setLogAuthorityError] = useState<Error | null>(null);
  const rootContext = useQuery({
    queryKey: ["kubernetes-issues", "timeline-root-context", rootUID, namespace, occurrenceID, center],
    queryFn: async ({ signal }) => {
      const page = await api.kubernetesIssues({ root_uid: rootUID, namespace: namespace || undefined, context: "persisted", occurrence_id: occurrenceID, center: centered ? center! : undefined }, signal);
      const context = page.root_context;
      if (context && (context.retained !== true || !context.root.kind || !context.root.name || context.root.uid !== rootUID || context.occurrence.root.uid !== rootUID
        || namespace && (context.root.namespace !== namespace || context.occurrence.root.namespace !== namespace)
        || context.root.kind !== context.occurrence.root.kind || context.root.name !== context.occurrence.root.name
        || context.root.namespace !== context.occurrence.root.namespace)) {
        throw new ApiError(502, "Retained root context does not match this selection", { code: "root_context_mismatch" });
      }
      const selected = page.selected_occurrence;
      if (selected && (!context || page.selection_status !== "resolved" || selected.root.uid !== rootUID
        || selected.root.namespace !== context.root.namespace || selected.root.kind !== context.root.kind || selected.root.name !== context.root.name
        || occurrenceID && selected.occurrence_id !== occurrenceID)) {
        throw new ApiError(502, "Selected occurrence does not match this selection", { code: "root_context_mismatch" });
      }
      // A fallback center selects an exact instant, not the nearest recurrence.
      // Keep authorized retained identity for historical views even when that
      // occurrence cannot supply a verified break time. Crash IDs are pinned
      // separately to their journal observation.
      if (selected && !occurrenceID && !crashID && centered
        && (timestampNanos(center!) === undefined || timestampNanos(selected.broke_at ?? "") !== timestampNanos(center!))) {
        if (seed) throw new ApiError(403, "Stored break time does not match this selection", { code: "root_context_mismatch" });
        return { ...page, selected_occurrence: undefined, selection_status: "not_found" as const };
      }
      return page;
    },
    retry: false,
    refetchInterval: false,
  });
  const contextBlocked = kubernetesAccessLost(rootContext.error) || kubernetesFailureCode(rootContext.error) === "root_context_mismatch";
  const context = useMemo(() => !contextBlocked ? rootContext.data?.root_context
    ?? (seed && !authorityHeld ? { root: seed.root, occurrence: seed, retained: true } : undefined) : undefined,
  [contextBlocked, rootContext.data?.root_context, seed, authorityHeld]);
  // Preserve query/cursor scope while identity data is scrubbed; this never
  // enables a protected read without a newly authorized context.
  const knownNamespace = useRef<string | undefined>(undefined);
  if (context) knownNamespace.current = context.root.namespace;
  const rootNamespace = context ? context.root.namespace : namespace || knownNamespace.current;
  const windowReadsEnabled = !contextBlocked && (!authorityHeld || awaitingWindowProof);
  const breaks = useQuery({
    queryKey: ["kubernetes-issues", "timeline-root", rootUID, rootNamespace ?? "", since, until],
    enabled: windowReadsEnabled,
    queryFn: ({ signal }) => api.kubernetesIssues({ root_uid: rootUID, include: "changes", namespace: rootNamespace, since, until }, signal),
    // A new window must not briefly erase the root and change its dependent query keys.
    // Reuse only this cluster/root/namespace; authoritative denials still hide the data.
    placeholderData: (previous, query) => {
      const scope = key("kubernetes-issues", "timeline-root", rootUID, rootNamespace ?? "");
      return JSON.stringify(query?.queryKey.slice(0, scope.length)) === JSON.stringify(scope) ? previous : undefined;
    },
    retry: false,
    refetchInterval: false,
  });
  const crashes = useKubernetesCrashes({ root_uid: rootUID, namespace: rootNamespace, since, until: new Date(Math.min(journalCeiling, Date.parse(until))).toISOString() }, windowReadsEnabled && !kubernetesAccessLost(breaks.error), true, true);
  const historicalIssue = breaks.data?.items.find(item => item.root.uid === rootUID && item.root.namespace === context?.root.namespace);
  const changes = useQuery<KubernetesChangesPage & FocusedCoverage>({
    queryKey: ["kubernetes-changes", "timeline-root", rootUID, rootNamespace, since, until, kind],
    enabled: windowReadsEnabled && !kubernetesAccessLost(breaks.error) && !kubernetesAccessLost(crashes.error),
    retry: false,
    // Keep the previous range on screen while a new range or page loads, so
    // the chart dims and swaps in place instead of collapsing to a skeleton.
    placeholderData: (previous, query) => {
      const prior = query?.queryKey;
      const scope = key("kubernetes-changes", "timeline-root", rootUID, rootNamespace);
      return prior && JSON.stringify(prior.slice(0, scope.length)) === JSON.stringify(scope) && prior[scope.length + 2] === kind ? previous : undefined;
    },
    queryFn: ({ signal }) => focusedChanges(cursor => api.kubernetesChanges({ root_uid: rootUID, since, until, namespace: rootNamespace, kind: kind || undefined, limit: 100, cursor }, signal, "single"), signal),
  });
  const rootAuthorityLost = contextBlocked || kubernetesAccessLost(breaks.error) || kubernetesAccessLost(changes.error) || kubernetesAccessLost(crashes.error) || kubernetesAccessLost(logAuthorityError);
  const fenced = useRef<Array<Error | null>>([]);
  useLayoutEffect(() => {
    if (!rootAuthorityLost) { fenced.current = []; return; }
    const errors = [rootContext.error, breaks.error, changes.error, crashes.error, logAuthorityError];
    if (errors.every((error, index) => error === fenced.current[index])) return;
    cache.removeQueries({ queryKey: key("break-seed", rootUID) });
    fenced.current = errors;
    setAuthorityHeld(true);
    setAwaitingWindowProof(false);
    const filters = {
      queryKey: key(),
      predicate: (query: Query) => {
        const parts = query.queryKey.slice(2);
        if (["kubernetes-issues", "kubernetes-changes", "kubernetes-graph"].includes(String(parts[0]))) return ["timeline-root", "timeline-root-context"].includes(String(parts[1])) && parts[2] === rootUID;
        const options = parts[1] as { root_uid?: string } | undefined;
        return ["kubernetes-crashes", "kubernetes-break-logs"].includes(String(parts[0])) && options?.root_uid === rootUID;
      },
    };
    // Retire old reads before eviction, including ignored-abort log/history reads.
    void cache.cancelQueries(filters);
    cache.removeQueries({ ...filters, predicate: query => filters.predicate(query)
      && query.queryKey[3] !== "timeline-root-context" && !kubernetesAccessLost(query.state.error) });
    cache.getQueryCache().find({ queryKey: key("kubernetes-issues", "timeline-root-context", rootUID, namespace, occurrenceID, center), exact: true })?.setState({ data: undefined });
  }, [rootAuthorityLost, rootContext.error, breaks.error, changes.error, crashes.error, logAuthorityError, cache, key, rootUID, namespace, occurrenceID, center]);
  useEffect(() => {
    if (!awaitingWindowProof) return;
    if (breaks.isError || changes.isError || crashes.isError) { setAwaitingWindowProof(false); return; }
    if (context && !rootAuthorityLost && breaks.data && changes.data && crashes.data
      && !breaks.isFetching && !changes.isFetching && !crashes.isFetching
      && !breaks.isPlaceholderData && !changes.isPlaceholderData && !crashes.isPlaceholderData) {
      setAuthorityHeld(false);
      setAwaitingWindowProof(false);
    }
  }, [awaitingWindowProof, context, rootAuthorityLost, breaks.data, changes.data, crashes.data, breaks.isError, changes.isError, crashes.isError, breaks.isFetching, changes.isFetching, crashes.isFetching, breaks.isPlaceholderData, changes.isPlaceholderData, crashes.isPlaceholderData]);
  const retryRootContext = async () => {
    if (checkingContext || awaitingWindowProof) return;
    setCheckingContext(true);
    try {
      const recovering = authorityHeld || rootAuthorityLost;
      const result = await rootContext.refetch();
      const fresh = result.data?.root_context;
      if (!recovering || result.isError || !fresh) return;
      const freshNamespace = fresh.root.namespace;
      setLogAuthorityError(null);
      // A current date-free context proof precedes fresh selected-window reads.
      // Reset errors/data only; never change the user's range, kind or cursors.
      await Promise.all([
        key("kubernetes-issues", "timeline-root", rootUID, freshNamespace ?? "", since, until),
        key("kubernetes-changes", "timeline-root", rootUID, freshNamespace, since, until, kind),
        key("kubernetes-crashes", { root_uid: rootUID, namespace: freshNamespace, since, until: new Date(Math.min(journalCeiling, Date.parse(until))).toISOString() }, crashes.paging.cursor, "focused"),
      ].map(queryKey => cache.resetQueries({ queryKey, exact: true })));
      setAwaitingWindowProof(true);
    } finally { setCheckingContext(false); }
  };
  const selectedOccurrence = rootContext.data?.selection_status === "resolved" ? rootContext.data.selected_occurrence : seed;
  const pinnedCrash = useRef<KubernetesCrashEvent | undefined>(undefined);
  if (rootAuthorityLost || authorityHeld || !context) pinnedCrash.current = undefined;
  else if (crashID && !pinnedCrash.current) pinnedCrash.current = crashes.data?.items.find(event => event.id === crashID
    && event.root_uid === rootUID && event.namespace === context.root.namespace && (!cluster || event.cluster === cluster)
    && Number.isFinite(Date.parse(event.at)) && !isZeroTime(event.at));
  const selection: KubernetesIssue | undefined = crashID ? pinnedCrash.current && {
    root: context!.root, rule: "container.termination", severity: "warning", count: 1, state: "observed",
    broke_at: pinnedCrash.current.at, broke_at_source: pinnedCrash.current.time_source,
  } : selectedOccurrence;
  const verifiedTime = selection?.broke_at && !isZeroTime(selection.broke_at)
    && Number.isFinite(Date.parse(selection.broke_at)) ? selection.broke_at : undefined;
  const issue = !rootAuthorityLost && !authorityHeld && context ? { ...(selection ?? context.occurrence), broke_at: verifiedTime, root: context.root, changes: [] } : undefined;
  const data = issue && changes.data ? { ...changes.data, items: changes.data.items.filter((change) => (!cluster || change.cluster === cluster) && (!rootNamespace || change.namespace === rootNamespace || change.kind === "Node")) } : undefined;
  const gaps = [...(data?.gaps ?? []), ...(historicalIssue?.gaps ?? [])];
  const failures = rootAuthorityLost ? [] : [...(rootContext.data?.partial_failures ?? []), ...(breaks.data?.partial_failures ?? []), ...(data?.partial_failures ?? [])];
  const warnings: Array<{ id: string; content: ReactNode }> = [...issueWarnings(selection ? { ...selection, gaps: [] } : undefined), ...failureWarnings(failures)];
  if ([rootContext.data?.sync.state, breaks.data?.sync.state, data?.sync.state].includes("stale")) warnings.push({ id: "snapshot-stale", content: "Timeline evidence includes stale snapshots." });
  if (gaps.length) warnings.push({ id: "history-gaps", content: "Change capture does not cover the whole range" });
  const unfocusedQuery = new URLSearchParams(focus);
  for (const name of ["root_uid", "occurrence_id", "crash_id", "center", "namespace", "kind"]) unfocusedQuery.delete(name);
  if (namespace) unfocusedQuery.set("namespace", namespace);
  if (kind) unfocusedQuery.set("kind", kind);
  for (const name of ["logs_from", "logs_to", "logs_mode", "logs_pod", "logs_container"]) unfocusedQuery.delete(name);
  const rangeLoading = Boolean(data && (breaks.isPlaceholderData || changes.isPlaceholderData || crashes.isPlaceholderData));
  const loadingHistory = !issue && rootContext.isPending;
  const noMarkers = issue && data && !data.items.length && !data.next && crashes.data && !crashes.data.items.length && !crashes.data.next
    && !breaks.isError && !changes.isError && !crashes.isError && !changes.isFetching && !crashes.isFetching && !rangeLoading
    && !incompleteKubernetesSnapshot(data) && !incompleteKubernetesSnapshot(crashes.data);
  const selectedOffRange = verifiedTime && (Date.parse(verifiedTime) < Date.parse(since) || Date.parse(verifiedTime) > Date.parse(until));
  return <KubernetesBreakLogsProvider issue={issue} onSelectResource={onSelectResource} onAccessLost={setLogAuthorityError}><section className="card overflow-clip" aria-label="Kubernetes change timeline">
    <div className="flex min-w-0 flex-wrap items-center justify-between gap-2 border-b border-ink-700 px-4 py-2">
      <div className="flex min-w-0 flex-wrap items-center gap-2 text-xs"><span className="text-ink-300">Filtered</span><span className="pill max-w-full"><span className="truncate" title={rootUID}>{issue ? `${issue.root.kind} ${issue.root.namespace ? `${issue.root.namespace}/` : ""}${issue.root.name}` : rootUID}</span><Link to={`?${unfocusedQuery}`} className="ml-2" aria-label="Clear root filter" title="Clear root filter"><X size={12} aria-hidden="true" /></Link></span>{centered && <time className="pill pill-accent font-mono" dateTime={new Date(centerTime).toISOString()}>centred {datedClock(centerTime, fullClock)}</time>}</div>
      <TimelineRangeControl minutes={minutes} onChange={setMinutes} loading={rangeLoading} compact />
    </div>
    {!rootAuthorityLost && !breaks.isError && evidenceLoading(historicalIssue?.pending, breaks.data?.sync.pending) && <div className="border-b border-ink-700 px-2"><KubernetesPendingNote label="Evidence loading" /></div>}
    {!rootAuthorityLost && !authorityHeld && <KubernetesHistorySaveNotice pages={[rootContext.data, breaks.data, changes.data, crashes.data]} className="border-b border-ink-700 px-4 py-2" />}
    <div data-timeline-chart-area aria-busy={loadingHistory || rangeLoading} className={`min-h-60 transition-opacity duration-150 motion-reduce:transition-none ${rangeLoading ? "opacity-60" : ""}`}>
    {loadingHistory && <CardSkeleton label="Loading related root change history" rows={5} />}
    {issue && rootContext.isError && <p role="status" className="p-4 text-sm text-sev-warning">Couldn't refresh — showing stored break evidence{rootContext.dataUpdatedAt ? ` from ${datedClock(rootContext.dataUpdatedAt)}` : ""}.<button type="button" className="ml-2 text-link aria-disabled:cursor-not-allowed" {...busyButtonProps(checkingContext || awaitingWindowProof || rootContext.isFetching, () => void retryRootContext())}>Retry root context</button></p>}
    {(!issue && rootContext.isError || rootAuthorityLost || authorityHeld) && <p role="status" className="p-4 text-sm text-sev-warning">Retained root context is unavailable.<button type="button" className="ml-2 text-link aria-disabled:cursor-not-allowed" {...busyButtonProps(checkingContext || awaitingWindowProof || rootContext.isFetching, () => void retryRootContext())}>Retry root context</button></p>}
    {rootContext.data && !rootContext.isError && !context && <p role="status" className="p-4 text-sm text-ink-300">{incompleteKubernetesSnapshot(rootContext.data) ? "Retained root context is incomplete." : "No retained root context for this selection."}{incompleteKubernetesSnapshot(rootContext.data) && <button type="button" className="ml-2 text-link aria-disabled:cursor-not-allowed" {...busyButtonProps(checkingContext || rootContext.isFetching, () => void retryRootContext())}>Retry root context</button>}</p>}
    {(breaks.isError || breaks.unpublished) && <p role="status" className="p-4 text-sm text-sev-warning">Root history unavailable.</p>}
    {changes.isError && <p role="status" className="p-4 text-sm text-sev-warning">Related change history is unavailable.<button type="button" className="ml-2 text-link" disabled={checkingContext || awaitingWindowProof} onClick={() => void (rootAuthorityLost || authorityHeld ? retryRootContext() : changes.refetch())}>Retry</button></p>}
    {issue && <>
      <BreakTimelineLane scope={JSON.stringify([cluster, rootUID, minutes, namespace, kind, occurrenceID, center])} warningsOwned issue={{ ...issue, changes: [] }} crashes={crashes.isError ? [] : crashes.data?.items ?? []} changes={data?.items ?? []} since={since} until={until} onSelectChange={(change) => { const resource_id = resourceIdForKind(change.kind); if (resource_id) onSelectResource({ resource_id, kind: change.kind, namespace: change.namespace, name: change.name, uid: change.uid }, "timeline"); }} />
      {data?.incomplete_range && <p role="status" className="p-4 text-sm text-sev-warning">Change evidence is incomplete for this range. Narrow the timeline window to inspect more evidence.</p>}
      {selectedOffRange && <p role="status" className="px-4 py-2 text-xs text-ink-300">The selected break time is outside this timeline range. Its log window remains selected.</p>}
      {noMarkers && <p role="status" className="p-4 text-sm text-ink-300">No captured markers in this range.</p>}
    </>}
    </div>
    <KubernetesBreakLogs mounted={Boolean(context) && !rootAuthorityLost && !authorityHeld} pending={!context && rootContext.isPending || Boolean(crashID && !pinnedCrash.current && crashes.isPending)} />
    {issue && <CrashJournal journal={crashes} reasons={warnings.map((warning) => warning.content)} />}
  </section><BreakLogActionsSpace /></KubernetesBreakLogsProvider>;
}

interface TimelineHeaderCount { unknown: boolean; total: number; crashes: number; breaks: number; capped: boolean; /** Absent from a server that counts no kinds. */ changes?: number }

/**
 * The count a first Timeline page states for its whole window. A count the
 * store could not verify is unknown, and so is a zero total over a page that
 * lists rows: a header never claims fewer events than are on screen.
 */
function headerCount(page: KubernetesTimelinePage | undefined): TimelineHeaderCount | undefined {
  if (!page) return undefined;
  const capped = Boolean(page.count_capped);
  const total = page.total ?? 0;
  const breaks = page.counts?.break ?? total;
  const shown = page.items.length;
  const unknown = Boolean(page.count_unknown) || (!capped && total < shown) || (page.breaks_only === true && !capped && breaks < shown);
  return { unknown, total, crashes: page.crash_count ?? 0, breaks, capped, changes: page.counts?.change };
}

/**
 * The header's count, by what each row is: "7 changes, 34 crashes and 15
 * breaks". Changes always show, so the Overview's change count is on the page
 * it opens; crashes and breaks only when there are some.
 */
function kindCountText(count: TimelineHeaderCount & { changes: number }): string {
  const parts = [counted(count.changes, "change", count.capped)];
  if (count.crashes > 0) parts.push(counted(count.crashes, "crash", count.capped));
  if (count.breaks > 0) parts.push(counted(count.breaks, "break", count.capped));
  return parts.length === 1 ? parts[0] : `${parts.slice(0, -1).join(", ")} and ${parts[parts.length - 1]}`;
}

/** A window the address fixes (`since` and `until`, as the Overview's change count opens it), or none. */
function fixedTimelineWindow(params: URLSearchParams): { since: string; until: string } | undefined {
  const since = params.get("since");
  const until = params.get("until");
  if (!since || !until) return undefined;
  const from = Date.parse(since);
  const to = Date.parse(until);
  return Number.isFinite(from) && Number.isFinite(to) && from < to ? { since: new Date(from).toISOString(), until: new Date(to).toISOString() } : undefined;
}

function UnfocusedTimelineView({ onSelectResource }: { onSelectResource: ResourceSelection }) {
  const { client: api, cluster, key } = useKubernetesCluster();
  const cache = useQueryClient();
  const cacheSeed = (issue: KubernetesIssue, at: string) => cache.setQueryData(key("break-seed", issue.root.uid, issue.root.namespace ?? "", issue.occurrence_id, at), issue);
  const firstReadyAt = useKubernetesFirstReady();
  const focus = new URLSearchParams(window.location.search);
  const center = focus.get("center");
  const centerTime = center ? Date.parse(center) : NaN;
  const [minutes, setMinutes] = useState<TimelineMinutes>(60);
  const [namespace, setNamespace] = useState(focus.get("namespace") ?? "");
  const [kind, setKind] = useState(focus.get("kind") ?? "");
  const [params, setParams] = useSearchParams();
  const breaksOnly = params.get("breaks") === "1";
  const centered = Number.isFinite(centerTime);
  // Opened from the Overview's change count: that count's own window, held
  // still, until the reader picks a range.
  const fixed = centered ? undefined : fixedTimelineWindow(params);
  const fixedKey = fixed ? `${fixed.since}/${fixed.until}` : "";
  const chooseMinutes = (next: TimelineMinutes) => {
    setMinutes(next);
    if (fixed) setParams((current) => { const query = new URLSearchParams(current); query.delete("since"); query.delete("until"); return query; }, { replace: true });
  };
  const [windowEnd, setWindowEnd] = useState(() => centered ? centerTime : Date.now());
  const [historyCeiling] = useState(Date.now);
  const [generation, setGeneration] = useState(0);
  const paging = useCursorPagination(`timeline:${minutes}:${namespace}:${kind}:${breaksOnly}:${generation}:${fixedKey}`);
  // Every cursor in a page chain uses the same bounds; only a first-page
  // background refresh advances the window.
  const pageWindow = useRef(kubernetesTimelineWindow(windowEnd, minutes, centered, historyCeiling));
  const timeline = useQuery({
    // The cursor stays last: the commit refresh finds it there.
    queryKey: ["kubernetes-timeline", "list", namespace, kind, breaksOnly, generation, minutes, center, fixedKey, paging.cursor],
    queryFn: ({ signal }) => {
      if (!paging.cursor) pageWindow.current = fixed ?? kubernetesTimelineWindow(centered ? centerTime : Date.now(), minutes, centered, centered ? historyCeiling : Date.now());
      return api.kubernetesTimeline({ ...pageWindow.current, namespace, kind, breaks: breaksOnly ? 1 : undefined, limit: 100, cursor: paging.cursor }, signal);
    },
    // A new range or page keeps the current rows on screen, dimmed, until the
    // next page lands; a different filter starts from a clean list.
    placeholderData: (previous, query) => JSON.stringify(query?.queryKey.slice(0, 7)) === JSON.stringify(key("kubernetes-timeline", "list", namespace, kind, breaksOnly)) ? previous : undefined,
    retry: false,
    refetchInterval: false,
  });
  // An expired page link returns to page 1 instead of showing page 1's
  // events under a later page number.
  const timelineReset = useKubernetesCursorReset(paging, timeline);
  const timelineFault = timeline.isError && !timelineReset;
  // A reconnect or a history store that is briefly away is named as such, with
  // whatever rows were already loaded kept on screen.
  const timelinePassing = !timelineFault ? undefined
    : kubernetesReconnecting(timeline.error) ? reconnectingMessage
      : kubernetesHistoryStoreDown(timeline.error) ? `${historyStoreDownMessage}.` : undefined;
  const { refetch: refetchTimeline } = timeline;
  // History is not kept for a namespace-only identity: the page is empty by
  // design, so it is neither retried nor refreshed every 30 s.
  const access = useKubernetesNamespaceAccess();
  const historyIsOff = historyOffFor(access, timeline.data, timeline.error);
  // Opened from the change card, the header states the card's own change
  // count: the same read, of the same window. The card's answer is reused
  // when it counted exactly this window.
  const cardWindow = Boolean(fixed) && !namespace && !kind;
  const cardChanges = cache.getQueryData<OverviewChangesPage>(key("kubernetes-changes", "overview"));
  const cardAnswer = fixed && cardChanges?.requested_window?.since === fixed.since && cardChanges.requested_window.until === fixed.until ? cardChanges : undefined;
  const windowChanges = useQuery<KubernetesChangesPage>({
    queryKey: ["kubernetes-changes", "window", fixedKey],
    queryFn: ({ signal }) => api.kubernetesChanges({ ...fixed, limit: 100 }, signal, "single"),
    enabled: cardWindow && !breaksOnly && !historyIsOff,
    initialData: cardAnswer,
    initialDataUpdatedAt: cardAnswer ? cache.getQueryState(key("kubernetes-changes", "overview"))?.dataUpdatedAt : undefined,
    staleTime: Infinity,
    retry: false,
    refetchInterval: false,
  });
  // The card counts the whole cluster: a namespace or kind filter narrows the
  // events to a part its count does not describe. The card's own answer, when
  // it counted this window, is never older than the read made for it here.
  const windowAnswer = cardAnswer ?? windowChanges.data;
  const fixedChangeCount = cardWindow && windowAnswer ? changePageCount(windowAnswer) : undefined;
  useEffect(() => {
    if (centered || fixedKey || paging.page > 1 || historyIsOff) return;
    const timer = window.setInterval(() => { setWindowEnd(Date.now()); void refetchTimeline({ cancelRefetch: false }); }, 30_000);
    return () => window.clearInterval(timer);
  }, [centered, fixedKey, paging.page, refetchTimeline, historyIsOff]);
  const data = timeline.data;
  const chain = `${minutes}:${namespace}:${kind}:${breaksOnly}:${generation}:${fixedKey}`;
  const [firstPageCount, setFirstPageCount] = useState<{ chain: string; count: TimelineHeaderCount | undefined }>();
  if (!paging.cursor && data && !timeline.isPlaceholderData) {
    const count = headerCount(data);
    if (firstPageCount?.chain !== chain || JSON.stringify(firstPageCount.count) !== JSON.stringify(count)) setFirstPageCount({ chain, count });
  }
  const { since, until } = data ?? pageWindow.current;
  // The window slides forward every 30 s on its own; only a range the user
  // picked dims the list and spins the range control.
  const [shownMinutes, setShownMinutes] = useState(minutes);
  if (data && !timeline.isPlaceholderData && shownMinutes !== minutes) setShownMinutes(minutes);
  const rangeLoading = Boolean(data) && timeline.isPlaceholderData && shownMinutes !== minutes;
  const warnings = failureWarnings(data?.partial_failures);
  if (timelineFault && data && !timelinePassing) warnings.push({ id: "refresh-failed", content: `Couldn't refresh — showing data from ${datedClock(timeline.dataUpdatedAt)}` });
  if (data?.sync.state === "stale") warnings.push({ id: "timeline-stale", content: "Timeline evidence includes stale snapshots." });
  if (data?.gaps?.length) warnings.push({ id: "history-gaps", content: "History capture does not cover the whole range" });
  if (timelineFault && !timelinePassing || ["error", "partial"].includes(data?.sync.state ?? "")) warnings.push({ id: "history-unavailable", content: "Some history could not be read" });
  const openChange = (change: KubernetesChange) => {
    const resource_id = resourceIdForKind(change.kind);
    if (!resource_id) return;
    onSelectResource({ resource_id, kind: change.kind, namespace: change.namespace, name: change.name, uid: change.uid }, "timeline");
  };
  const focusedLink = (uid: string, at: string, ns?: string, occurrenceID?: string, crashID?: string) => {
    const query = new URLSearchParams(focus);
    query.set("view", "timeline");
    query.set("root_uid", uid);
    query.set("center", at);
    if (occurrenceID) query.set("occurrence_id", occurrenceID); else query.delete("occurrence_id");
    if (crashID) query.set("crash_id", crashID); else query.delete("crash_id");
    for (const field of ["logs_from", "logs_to", "logs_mode", "logs_pod", "logs_container"]) query.delete(field);
    if (ns) query.set("namespace", ns); else query.delete("namespace");
    return `?${query}`;
  };
  const rows = (data?.items ?? []).map((entry) => {
    const description = `timeline-row-${entry.id}`;
    if (entry.type === "change") {
      const change = entry.change;
      return { ...entry, kind: change.kind, name: change.name, namespace: change.namespace, summary: change.type.replaceAll("_", " "),
        content: <button type="button" aria-describedby={description} className="block h-full w-full text-left" onClick={() => openChange(change)}>Open change details</button> };
    }
    if (entry.type === "break") {
      const issue = entry.issue;
      const center = issue.broke_at && !isZeroTime(issue.broke_at) ? issue.broke_at : entry.at;
      return { ...entry, kind: issue.root.kind, name: issue.root.name, namespace: issue.root.namespace, summary: issue.rule.replaceAll(/[._]/g, " "),
        content: <Link aria-describedby={description} className="block h-full w-full" onClick={() => cacheSeed(issue, center)} to={focusedLink(issue.root.uid ?? "", center, issue.root.namespace, issue.occurrence_id)}>Open break details</Link> };
    }
    const crash = entry.crash;
    return { ...entry, kind: crash.root_kind || "Pod", name: crash.root_name || crash.pod, namespace: crash.namespace, summary: `${crash.container}: ${crash.reason || "Terminated"}, exit ${crash.exit_code}`,
      content: <Link aria-describedby={description} className="block h-full w-full" to={focusedLink(crash.root_uid || crash.pod_uid, entry.at, crash.namespace, undefined, crash.id)}>Open crash details</Link> };
  });
  // A row from another day carries its date, so the time column widens for
  // the whole list only when one does.
  const now = Date.now();
  const datedRows = rows.some((row) => notToday(row.at, now));
  // The header keeps the first page's count for the whole walk: later pages
  // count nothing, and their zero placeholders are never shown as a total.
  const firstPage = paging.cursor ? firstPageCount?.chain === chain ? firstPageCount.count : undefined : headerCount(data);
  // A capped count is a bounded sample of every row, so it is never split by
  // kind: it shows the capped total, written as the Overview card writes it.
  // Opened from the change card, the card's own change count leads it.
  const countText = !firstPage || firstPage.unknown ? "Count unknown"
    : breaksOnly ? `${counted(firstPage.breaks, "break", firstPage.capped)} in ${timelineRanges.find(([value]) => value === minutes)?.[1]}`
      : firstPage.capped ? fixedChangeCount ? `${fixedChangeCount.text} change${fixedChangeCount.count === 1 && !fixedChangeCount.text.endsWith("+") ? "" : "s"} · ${overviewCount(firstPage.total, true)} events in this window` : `${overviewCount(firstPage.total, true)} events`
      : firstPage.changes !== undefined ? kindCountText({ ...firstPage, changes: firstPage.changes })
        : `${counted(firstPage.total, "event", firstPage.capped)} and ${counted(firstPage.crashes, "crash", firstPage.capped)}`;
  return <section className="card overflow-clip transition-[border-color,box-shadow] duration-200 motion-reduce:transition-none" aria-label="Kubernetes change timeline">
    <ExplorerHeader icon={<History size={15} />} title="Breaks and changes" trailing={<span className="flex flex-wrap items-center gap-2">{data && !historyIsOff && (data.items.length > 0 || !timelineFault && !incompleteKubernetesSnapshot(data)) && <span data-timeline-count className="text-2xs text-ink-300">{countText}</span>}<SegmentedControl param="breaks" aria-label="Timeline events" defaultValue="all" options={[{ value: "all", label: "All" }, { value: "1", label: "Breaks only" }]} /></span>} />
    {data?.count_capped && <p className="px-4 py-2 text-xs text-ink-300">Counts are lower bounds from a bounded sample.</p>}
    <div className="flex flex-wrap items-end justify-between gap-3 border-b border-ink-700 p-3">
      <TimelineRangeControl minutes={minutes} onChange={chooseMinutes} loading={rangeLoading} />
      <div className={filterRowClass}><KubernetesFilterField label="Namespace"><NamespaceSelect label="Timeline namespace" value={namespace} onChange={setNamespace} className={filterFieldControlClass} /></KubernetesFilterField><KubernetesFilterField label="Kind"><select aria-label="Timeline kind" className={filterFieldControlClass} value={kind} onChange={(event) => setKind(event.target.value)}><option value="">All kinds</option>{["Pod", "Deployment", "StatefulSet", "DaemonSet", "Job", "Node"].map((value) => <option key={value}>{value}</option>)}</select></KubernetesFilterField></div>
    </div>
    {timeline.isPending && <CardSkeleton label="Loading projected change history" rows={5} />}
    {historyIsOff ? <KubernetesHistoryOffNotice /> : <>
    {(timeline.unpublished || data?.sync.state === "syncing") && !firstReadyAt && <div className="p-3"><KubernetesPreparingPanel progress={data?.sync.progress} /></div>}
    {!data && !timeline.isPending && !timelineFault && (firstReadyAt || !timeline.unpublished) && <p role="status" className="p-4 text-sm text-ink-300">Timeline unavailable.</p>}
    {timelineReset === "notice" && <ListChangedNotice onBack={paging.resetPage} className="border-b border-ink-700" />}
    {timelineFault && timelinePassing && <p role="status" data-calm-failure className="p-4 text-sm text-ink-300">{timelinePassing} <button type="button" className="text-link" onClick={() => void refetchTimeline()}>Retry Timeline</button></p>}
    {timelineFault && !timelinePassing && <p role="status" className="p-4 text-sm text-ink-300">Timeline unavailable. <button type="button" className="text-link" onClick={() => { paging.resetPage(); setGeneration((value) => value + 1); }}>{paging.cursor && timeline.error instanceof ApiError && timeline.error.status === 400 ? "Restart Timeline" : "Retry Timeline"}</button></p>}
    <KubernetesHistorySaveNotice pages={[data]} className="border-b border-ink-700 px-4 py-2" />
    <div aria-busy={timeline.isFetching} data-timeline-list className={`transition-opacity duration-150 motion-reduce:transition-none ${rangeLoading ? "opacity-60" : ""}`}>
      <VirtualList ariaLabel="Breaks and changes" items={rows} itemKey={(row) => row.id} itemHeight={resourceRowHeight} renderItem={(row) => <article className={`relative grid h-full ${datedRows ? "grid-cols-[7.5rem_minmax(0,1fr)]" : "grid-cols-[5rem_minmax(0,1fr)]"} items-center gap-3 border-b border-ink-700 px-4 text-xs`}>
        <time dateTime={row.at} title={new Date(row.at).toLocaleString()} className="whitespace-nowrap tabular-nums text-ink-300">{datedClock(row.at, hourMinute, now) ?? "Time unavailable"}</time>
        <div id={`timeline-row-${row.id}`} className="min-w-0"><p className="truncate" title={`${row.kind} ${row.namespace ? `${row.namespace}/` : ""}${row.name}`}><span className="text-ink-400">{row.kind}</span> {row.name}</p><p className="truncate text-ink-400">{row.summary}</p></div>
        <div className="absolute inset-0 rounded-control text-transparent hover:bg-ink-500/10 focus-within:ring-2 focus-within:ring-inset focus-within:ring-accent">{row.content}</div>
      </article>} />
      {!rows.length && data && !data.next && !data.gaps?.length && !timelineFault && !incompleteKubernetesSnapshot(data) && <p className="p-4 text-xs text-ink-400">{breaksOnly ? "No breaks in this range." : "No changes or crashes in this range."}</p>}
      <nav aria-label="Timeline pages"><CursorPagination state={paging} busy={timeline.isFetching} next={data?.next} total={paging.cursor || data?.count_unknown ? undefined : data?.total} limit={data?.limit} capped={data?.count_capped} count={data?.items.length} /></nav>
    </div>
    <div className="px-2"><KubernetesWarnings warnings={warnings} scope={JSON.stringify([cluster, namespace, kind, breaksOnly, since, until, paging.cursor])} /></div>
    </>}
  </section>;
}
