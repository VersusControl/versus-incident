import {
  useEffect,
  useId,
  useLayoutEffect,
  useCallback,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
  type Ref,
  type ReactNode,
} from "react";
import { notifyManager, useQueries, useQuery, useQueryClient, type Query } from "@tanstack/react-query";
import { amountText } from "@/lib/kubernetesLearning";
import { scrollRailMask, useScrollRail } from "@/lib/useScrollRail";
import { Link, useLocation, useNavigate, useSearchParams } from "react-router-dom";
import { KubernetesFirstReadyContext, kubernetesCheckingAccess, useBrokenIssues, useKubernetesCluster, useKubernetesCursorReset, useKubernetesQuery, useKubernetesCommitEvents, useOverviewChanges } from "@/lib/useKubernetesCluster";
import { KubernetesClusterProvider } from "@/components/KubernetesClusterProvider";
import { KubernetesFleet } from "./KubernetesFleet";
import {
  Activity,
  AlertTriangle,
  Boxes,
  ChevronRight,
  ChevronDown,
  Cpu,
  Database,
  ExternalLink,
  GitBranch,
  History,
  Layers3,
  LayoutDashboard,
  Loader2,
  Network,
  RefreshCw,
  Search,
  Server,
  Settings,
  ShipWheel,
  Waypoints,
  X,
} from "lucide-react";
import { api, ApiError, type KubernetesChangesPage, type KubernetesCrashEvent, type KubernetesIndexStatus, type KubernetesOverview, type KubernetesSyncHealthReport, type KubernetesResource, type KubernetesUsage } from "@/lib/api";
import { kubernetesCatalogRefreshInterval } from "@/lib/kubernetesFirstSync";
import { pendingKindNames } from "@/lib/kubernetesPending";
import { PodLogViewer } from "@/components/PodLogViewer";
import { ResourceLogsButton } from "@/components/ResourceLogsButton";
import { canStreamLogs } from "@/lib/kubernetesLogTargets";
import { NamespaceSelect } from "@/components/NamespaceSelect";
import { CoverageMarker } from "@/components/CoverageMarker";
import { CursorPagination } from "@/components/Pagination";
import { ListChangedNotice } from "@/components/ListChangedNotice";
import { PeekPanel } from "@/components/PeekPanel";
import { RetryableError } from "@/components/RetryableError";
import { SkCard } from "@/components/Skeleton";
import { KubernetesSyncHealthSurface } from "@/components/KubernetesSyncHealth";
import { KubernetesPreparingPanel } from "@/components/KubernetesPreparingPanel";
import { KubernetesSyncStateIndicator } from "@/components/KubernetesSyncStateIndicator";
import { datedClockTime, dateTimeLabel } from "@/lib/kubernetesClock";
import { kubernetesReconnecting, listRefreshNote, reconnectingMessage, syncStatusRefreshNote, usageRefreshNote } from "@/lib/kubernetesLiveFailure";
import { kubernetesFailureRefetchInterval, kubernetesRetryAfterPending, kubernetesWarmingRetryInterval } from "@/lib/kubernetesFailureBackoff";
import { kubernetesAccessLost, kubernetesReadNeedsRecovery, kubernetesReportAuthorityLost, kubernetesQueryUsesKinds, kubernetesInventoryNotReady, kubernetesFailureCode } from "@/lib/kubernetesContinuity";
import { clusterSyncEnvelope, firstReadyAt, isZeroTime, reportSyncHealth, syncDataTime, syncFailureLabel, syncFailureReport, syncHealth, syncPollIntervalMs, syncReportPollIntervalMs, syncReportStaleAt, syncStatusUnloadedAfterMs } from "@/lib/kubernetesSyncHealth";
import { isNotConfiguredAnswer, reportProvesConfigured } from "@/lib/kubernetesConnector";
import { KubernetesMetricsServerNotice } from "@/components/KubernetesAccessNotices";
import { connectorSettingsDocsUrl, connectorSetupDetail, countsKnown, metricsApiMissing, metricsState, KubernetesNamespaceAccessContext, kubernetesQuickstartUrl, namespaceAccess, namespaceAccessLabel, notCollectedKinds } from "@/lib/kubernetesNamespaceAccess";
import { TopBar } from "@/components/TopBar";
import { useCursorPagination, type CursorPaginationState } from "@/lib/pagination";
import { ResourceEvents, ResourceFacts, ResourceHeader, ResourceRelations, ResourceTimeline, ResourceYaml } from "./KubernetesResourceDetail";
import { quantity as parseQuantity, resourceDetailTabs, type ResourceDetailTab } from "@/lib/kubernetesResourceDetail";
import { ResourceMetrics } from "./KubernetesResourceMetrics";
import "./KubernetesResourceDetail.css";
import { CrashLogNavigationContext } from "@/lib/useKubernetesBreakLogs";
import {
  KubernetesOverviewInsights,
  KubernetesOverviewTimeline,
  KubernetesExplorerTabContent,
  PartialFailuresDisclosure,
} from "./KubernetesExplorerViews";
import { kubernetesExplorerTabs, type KubernetesExplorerTab } from "./kubernetesExplorerTabs";
import { StateBadge, ToolIcon } from "./AgentToolsPage";
import { failureWarnings, timelineWarnings } from "./kubernetesWarningItems";
import { criticalPillText, overviewCount, warningPillText } from "@/lib/kubernetesEvidence";
import { busyButtonProps } from "@/lib/busyButton";
import { ActiveFilterChips } from "@/components/FilterPanel";
import { readableLabel } from "@/lib/plainText";

type KubernetesDrawerTab = ResourceDetailTab;

const drawerTabs = resourceDetailTabs;

function parseExplorerTab(value: string | null): KubernetesExplorerTab {
  return kubernetesExplorerTabs.some((item) => item.id === value)
    ? (value as KubernetesExplorerTab)
    : "overview";
}

function parseDrawerTab(value: string | null, resource: KubernetesResource | null): KubernetesDrawerTab {
  if (!resource) return "overview";
  return drawerTabs.some((item) => item.id === value)
    ? (value as KubernetesDrawerTab)
    : "overview";
}

function resourceSelectionKey(resource: KubernetesResource) {
  return `${resource.resource_id}/${resource.namespace ?? ""}/${resource.name}`;
}

function parseResourceSelection(search: string): KubernetesResource | null {
  const value = new URLSearchParams(search).get("r");
  if (!value) return null;
  const [resource_id, namespace, name] = value.split("/");
  if (!resource_id || !name) return null;
  const kind = ({
    "core~v1~pods": "Pod",
    "core~v1~nodes": "Node",
    "apps~v1~deployments": "Deployment",
    "apps~v1~statefulsets": "StatefulSet",
    "apps~v1~daemonsets": "DaemonSet",
    "batch~v1~jobs": "Job",
    "batch~v1~cronjobs": "CronJob",
  } as Record<string, string>)[resource_id] ?? "Resource";
  return { resource_id, kind, namespace: namespace || undefined, name };
}

type ExplorerLocation = {
  view?: KubernetesExplorerTab;
  resource?: KubernetesResource | null;
  drawerTab?: KubernetesDrawerTab;
};

// Builds the next explorer query from the router's current one. Writes go
// through React Router so every reader (useSearchParams, useLocation) sees
// the same URL.
function explorerSearch(search: string, options: ExplorerLocation) {
  const query = new URLSearchParams(search);
  if (options.view) {
    if (options.view !== "timeline") {
      query.delete("since"); query.delete("until");
      query.delete("logs_from"); query.delete("logs_to");
      query.delete("logs_mode"); query.delete("logs_pod"); query.delete("logs_container");
    }
    if (options.view !== "timeline" && query.has("root_uid")) {
      query.delete("root_uid");
      query.delete("center");
      query.delete("namespace");
    }
    if (options.view === "overview") query.delete("view");
    else query.set("view", options.view);
  }
  if (options.resource !== undefined) {
    if (options.resource) {
      query.set("r", resourceSelectionKey(options.resource));
    } else {
      query.delete("r");
      query.delete("tab");
    }
  }
  if (options.drawerTab && options.resource) {
    if (options.drawerTab === "overview") query.delete("tab");
    else query.set("tab", options.drawerTab);
  }
  const suffix = query.toString();
  return suffix ? `?${suffix}` : "";
}

const explorerTabIcons: Record<KubernetesExplorerTab, typeof Cpu> = {
  overview: LayoutDashboard,
  issues: AlertTriangle,
  timeline: History,
  topology: Network,
  resources: Boxes,
  nodes: Server,
  releases: Layers3,
  gitops: GitBranch,
  traffic: Waypoints,
  agent: Activity,
  settings: Settings,
};


const workloadKinds = new Set([
  "Deployment",
  "StatefulSet",
  "DaemonSet",
  "Job",
  "CronJob",
  "Pod",
]);
const workloadKindOptions = ["Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob", "Pod"];
const usageWindowMilliseconds = 15 * 60 * 1000;
const usagePollingMilliseconds = 15_000;
const usageSnapshotLimit = 61;
const usagePodSampleLimit = 500;

function asArray<T>(value: T[] | null | undefined): T[] {
  return Array.isArray(value) ? value : [];
}

// A resource opened from a row carries the list projection, which holds the
// identity and status fields but no container summary, so a Pod read from its
// row would start with no container chips at all. The describe answer for the
// same resource has them; adopt its container fields once it names that
// resource, and keep whatever the row already knew.
const logSummaryFields = [
  "log_containers",
  "log_container_states",
  "main_container",
] as const;

function logViewResource(
  selected: KubernetesResource,
  described?: KubernetesResource,
): KubernetesResource {
  if (
    !described ||
    described.resource_id !== selected.resource_id ||
    described.namespace !== selected.namespace ||
    described.name !== selected.name ||
    // A recreated Pod keeps its name and resource id but not its uid, so the
    // describe answer can belong to the Pod that replaced the row's instance.
    (selected.uid !== undefined && described.uid !== selected.uid)
  )
    return selected;
  const summary: Record<string, unknown> = { ...selected.summary };
  for (const field of logSummaryFields) {
    const value = described.summary?.[field];
    if (value !== undefined) summary[field] = value;
  }
  return { ...selected, uid: selected.uid ?? described.uid, summary };
}

function formatAmount(value: number, maximumFractionDigits = 2): string {
  return value.toLocaleString("en-US", { maximumFractionDigits });
}

function formatCPU(value: string | undefined): string {
  const cores = parseQuantity(value);
  return cores === null ? "Unavailable" : amountText(cores, "cores");
}

function formatMemory(value: string | undefined): string {
  const bytes = parseQuantity(value);
  if (bytes === null) return "Unavailable";
  const units = [
    ["TiB", 2 ** 40],
    ["GiB", 2 ** 30],
    ["MiB", 2 ** 20],
    ["KiB", 2 ** 10],
    ["B", 1],
  ] as const;
  const unit =
    units.find(([, divisor]) => Math.abs(bytes) >= divisor) ??
    units[units.length - 1];
  return `${formatAmount(bytes / unit[1], 2)} ${unit[0]}`;
}

function usageAggregate(usage?: KubernetesUsage, overview?: KubernetesOverview) {
  const source = [
    { name: "node_metrics" as const, metrics: usage?.node_metrics },
    { name: "pod_metrics" as const, metrics: usage?.pod_metrics },
  ].filter(({ metrics }) => metrics?.complete === true && metrics.availability !== "unavailable" && (metrics.cpu !== undefined || metrics.memory !== undefined))
    .sort((left, right) => {
      const quality = (metrics: typeof left.metrics) => metrics?.availability === "available" ? (metrics.fresh ? 2 : 1) : 0;
      const qualityDifference = quality(right.metrics) - quality(left.metrics);
      if (qualityDifference !== 0) return qualityDifference;
      const observedAt = (value?: string) => {
        const timestamp = Date.parse(value ?? "");
        return Number.isFinite(timestamp) ? timestamp : 0;
      };
      const observedDifference = observedAt(right.metrics?.observed_at) - observedAt(left.metrics?.observed_at);
      if (observedDifference !== 0) return observedDifference;
      return left.name === "node_metrics" ? -1 : 1;
    })[0];
  const overviewUsable = !source && overview?.usage_source && overview.usage_source !== "unavailable" && overview.metrics_status && overview.metrics_status !== "unavailable" && (overview.usage_cpu !== undefined || overview.usage_memory !== undefined);
  const availability = source?.metrics?.availability ?? (overviewUsable ? overview.metrics_status! : "unavailable");
  const incomplete = !source && Boolean([usage?.node_metrics, usage?.pod_metrics].some((metrics) => metrics && metrics.complete !== true));
  return {
    source: source?.name ?? (overviewUsable ? overview.usage_source! : undefined),
    availability,
    fresh: source ? Boolean(source.metrics?.fresh && availability === "available") : Boolean(overviewUsable && overview?.metrics_fresh && availability === "available"),
    incomplete,
    fromOverview: Boolean(overviewUsable),
    cpu: source?.metrics?.cpu ?? (overviewUsable ? overview?.usage_cpu : undefined),
    memory: source?.metrics?.memory ?? (overviewUsable ? overview?.usage_memory : undefined),
    observedAt: source?.metrics?.observed_at ?? (overviewUsable ? overview?.metrics_observed_at ?? overview?.observed_at : undefined),
  };
}

/**
 * The cadence the cluster sync report is read at; the cluster query wraps it in
 * the shared failure backoff. A denial or a missing route is not asked again
 * on its own. After a failure that carried Retry-After, the cadence is that
 * wait rather than the slower poll, so the backoff (never shorter than
 * Retry-After) asks again when "try again in Ns" says.
 */
function syncReportCadence(query: Query<KubernetesSyncHealthReport>): number | false {
  const error = query.state.error;
  if (isNotConfiguredAnswer(error) || error instanceof ApiError && [401, 403, 404].includes(error.status)) return false;
  const normal = syncReportPollIntervalMs(clusterSyncEnvelope(query.state.data));
  const hint = query.state.status === "error" && error instanceof ApiError ? error.retryAfterMs : undefined;
  return hint !== undefined && hint > 0 ? Math.min(normal, hint) : normal;
}

export function KubernetesPage() {
  const [params, setParams] = useSearchParams();
  const [notice, setNotice] = useState("");
  const catalog = useQuery({ queryKey: ["kubernetes-clusters"], queryFn: api.kubernetesClusters, retry: false, refetchInterval: (query) => kubernetesCatalogRefreshInterval(query.state.data), refetchIntervalInBackground: false });
  const cluster = params.get("cluster") || undefined;
  const missing = Boolean(catalog.data?.multiple && cluster && !catalog.data.clusters.some((entry) => entry.id === cluster));
  // The fleet lists several clusters at once, so each row's sync state has to
  // come from that cluster's own complete report rather than the catalog's
  // eight-kind envelope. Only the fleet needs these reads.
  const fleetClusters = useMemo(
    () => catalog.data?.multiple && (!cluster || missing) ? catalog.data.clusters : [],
    [catalog.data, cluster, missing],
  );
  const fleetReports = useQueries({
    queries: fleetClusters.map((entry) => ({
      queryKey: ["kubernetes-sync-health", entry.id],
      queryFn: () => api.kubernetesClusterSyncHealth(entry.id),
      retry: false,
      refetchInterval: (query: { state: { data?: KubernetesSyncHealthReport } }) => syncReportPollIntervalMs(clusterSyncEnvelope(query.state.data)),
    })),
  });
  const reports = useMemo(
    () => Object.fromEntries(fleetClusters.map((entry, index) => [entry.id, fleetReports[index]?.data])),
    [fleetClusters, fleetReports],
  );
  useEffect(() => {
    if (!missing) return;
    setNotice("This cluster is no longer available.");
    setParams({}, { replace: true });
  }, [missing, setParams]);
  if (catalog.isPending) return <main className="min-w-0 flex-1 p-4"><SkCard lines={5} /></main>;
  if (catalog.isError) {
    // A reader who may not list clusters has nothing to be shown. Every other
    // catalog failure — no connector configured, a connector whose credential
    // died, an unreachable registry — is answered by the dashboard, which asks
    // the cluster's own report and names the state it finds. Replacing the page
    // with a generic error would hide exactly the failure an operator needs to
    // see, because a dead credential fails this list and every other read alike.
    if (catalog.error instanceof ApiError && [401, 403].includes(catalog.error.status)) return <main className="min-w-0 flex-1"><TopBar title="Kubernetes" /><div className="p-4"><RetryableError error={catalog.error} onRetry={() => catalog.refetch()} retrying={catalog.isFetching} context="Couldn't load Kubernetes overview" /></div></main>;
    return <KubernetesDashboard />;
  }
  if (catalog.data.multiple && (!cluster || missing)) return <KubernetesFleet
    clusters={catalog.data.clusters}
    reports={reports}
    notice={notice || (params.get("notice") === "unavailable" ? "This cluster is no longer available." : undefined)}
    retry={() => { void catalog.refetch(); for (const report of fleetReports) void report.refetch(); }}
    retrying={catalog.isFetching}
  />;
  const activeCluster = catalog.data.multiple ? cluster : undefined;
  return <KubernetesClusterProvider catalog={catalog.data} cluster={activeCluster}><KubernetesDashboard key={activeCluster ?? "_"} /></KubernetesClusterProvider>;
}

function KubernetesDashboard() {
  const { client: api, key, cluster, multiple, clusters } = useKubernetesCluster();
  const useQuery = useKubernetesQuery;
  const navigate = useNavigate();
  const location = useLocation();
  // The URL is the only source of truth for the explorer view, the selected
  // resource identity (r) and the drawer tab. Everything below is derived
  // from the router location; each user action is exactly one navigate.
  const urlQuery = useMemo(() => new URLSearchParams(location.search), [location.search]);
  const view = parseExplorerTab(urlQuery.get("view"));
  const selectionKey = urlQuery.get("r");
  const urlResource = useMemo(() => parseResourceSelection(location.search), [location.search]);
  // Only a cache of the full resource object (uid, summary) for the r the
  // URL names; it is ignored unless the URL currently selects that key.
  const [resourceCache, setResourceCache] = useState<{ key: string; resource: KubernetesResource } | null>(null);
  const selected = useMemo(() => urlResource && selectionKey
    ? resourceCache?.key === selectionKey ? resourceCache.resource : urlResource
    : null, [urlResource, selectionKey, resourceCache]);
  const drawerTab = parseDrawerTab(urlQuery.get("tab"), selected);
  const writeExplorerLocation = useCallback((options: ExplorerLocation) => {
    navigate({ pathname: location.pathname, search: explorerSearch(location.search, options) });
  }, [navigate, location.pathname, location.search]);
  const queryClient = useQueryClient();
  const [name, setName] = useState("");
  const [workloadNamespace, setWorkloadNamespace] = useState("All");
  const [paletteOpen, setPaletteOpen] = useState(false);
  const [paletteQuery, setPaletteQuery] = useState("");
  const [debouncedPaletteQuery, setDebouncedPaletteQuery] = useState("");
  const [recentResources, setRecentResources] = useState<string[]>(() => {
    try {
      const value: unknown = JSON.parse(localStorage.getItem(cluster ? `versus.k8s.recent.${cluster}` : "versus.k8s.recent") ?? "[]");
      return Array.isArray(value) ? value.filter((item): item is string => typeof item === "string").slice(0, 8) : [];
    } catch {
      return [];
    }
  });
  const resourceFilterRef = useRef<HTMLInputElement>(null);
  const paletteInputRef = useRef<HTMLInputElement>(null);
  const gShortcutPending = useRef(false);
  const [selectedNode, setSelectedNode] = useState<KubernetesResource | null>(
    null,
  );
  const [workloadKind, setWorkloadKind] = useState("All");
  // `Kind/name` of the workload whose Pods the list shows (the Topology's "+N more Pods"); empty for none. It needs a namespace.
  const [workloadOwner, setWorkloadOwner] = useState("");
  const owner = workloadNamespace !== "All" ? workloadOwner : "";
  const [usageHistory, setUsageHistory] = useState<{
    namespace: string;
    snapshots: UsageSnapshot[];
  }>({ namespace: "", snapshots: [] });
  // The overview decides whether its answer is a publication from what the
  // sync report says about this cluster, so a cluster that has published
  // before shows its overview from the first answer, even mid-failure.
  const reportState = queryClient.getQueryState<KubernetesSyncHealthReport>(key("kubernetes-sync-health"));
  const overviewPublishedAt = firstReadyAt(reportState?.data)
    ?? (reportState?.error instanceof ApiError ? syncFailureReport(reportState.error.body).firstReadyAt : undefined);
  const overview = useQuery({
    queryKey: ["kubernetes-overview"],
    queryFn: api.kubernetesOverview,
    enabled: !kubernetesReportAuthorityLost(queryClient.getQueryData(key("kubernetes-sync-health")))
      && !kubernetesAccessLost(queryClient.getQueryState(key("kubernetes-sync-health"))?.error),
    retry: false,
    // Follow the first sync closely, and keep asking while the sync cannot
    // finish so the blocking surface and its Retry clear on their own. A
    // failing read backs off from this cadence (see useKubernetesQuery).
    refetchInterval: (query) => {
      const error = query.state.error;
      if (isNotConfiguredAnswer(error) || error instanceof ApiError && [401, 403, 404].includes(error.status)) return false;
      // While the server checks access to stored data after a start, it says
      // when to ask again; that hint replaces the fixed failure cadence.
      return query.state.status === "error" ? kubernetesWarmingRetryInterval(error) ?? 5000 : syncPollIntervalMs(query.state.data?.sync);
    },
  }, overviewPublishedAt);
  const overviewWarming = kubernetesInventoryNotReady(overview.error);
  const overviewNotConfigured = isNotConfiguredAnswer(overview.error);
  const overviewAccessDenied = overview.error instanceof ApiError && [401, 403].includes(overview.error.status);
  const clusterUnavailable = multiple && overview.error instanceof ApiError && overview.error.status === 404;
  /**
   * The one authority for the blocking gate: every kind the index knows for
   * this cluster, each with its own state. The per-view `sync` envelope only
   * covers the kinds a view asked for, so a failing kind outside that set would
   * otherwise neither block the views nor be named in the surface.
   *
   * It is also asked whenever the overview says "not configured", because this
   * is the one route that answers for a cluster whose credential died: a
   * deployment with no connector never gets a report, so a report is the
   * positive evidence that separates the two answers worded the same way.
   */
  const syncReport = useQuery({
    queryKey: ["kubernetes-sync-health"],
    queryFn: api.kubernetesSyncHealth,
    // An upstream cycle denial must leave the authority report reachable even
    // when the concurrently fetched overview is forbidden. Inventory stays fenced.
    enabled: (query) => !clusterUnavailable && (!overviewAccessDenied || kubernetesReportAuthorityLost(query.state.data)),
    retry: false,
    refetchInterval: syncReportCadence,
  });
  /**
   * A cluster is configured when its report answers. So the setup card is owed
   * only to an answer that says nothing is configured *and* a report route that
   * agrees nothing is configured: a dead credential fails the overview with the
   * same words but still answers the report, and that cluster shows its failure
   * instead of setup instructions for a product nobody connected.
   */
  const connectorConfigured = reportProvesConfigured(syncReport);
  const connectorMissing = overviewNotConfigured && !connectorConfigured && !syncReport.isPending;
  // The overview calls it not configured and the report has not spoken yet.
  // Neither screen is honest until it does.
  const connectorUndecided = overviewNotConfigured && syncReport.isPending;
  const clusterReachable = !overview.isPending && !connectorMissing && !connectorUndecided && (!multiple || !overviewAccessDenied) && !clusterUnavailable;
  // One classification for the whole explorer. The blocking surface, the top
  // bar and every cluster query read it, so no view can render partial data.
  /**
   * What a failed report still knows about the cluster. A cached report is never
   * preferred over a failing one: it keeps saying ready while every read answers
   * 502, which leaves the indicator green and the strip empty. The failure body
   * carries the durable facts instead, so the failure can be named over the data
   * that is on screen rather than the screen going blank.
   */
  const reportFailure = useMemo(
    () => syncFailureReport(syncReport.isError && syncReport.error instanceof ApiError ? syncReport.error.body : undefined),
    [syncReport.isError, syncReport.error],
  );
  // A report route that answers "reconnecting" has not learned anything new
  // about the sync: the last report it gave stays the authority meanwhile.
  const reportReconnecting = kubernetesReconnecting(syncReport.error);
  // A status read that timed out, or found the history database silent, says
  // nothing about the cluster sync: the last report stays the authority and a
  // neutral line says why it is not newer. Only a report that says the sync
  // failed shows a failed sync.
  // The note's "try again in Ns" is the wait the status read is scheduled for.
  const statusQuery = queryClient.getQueryCache().find<KubernetesSyncHealthReport>({ queryKey: key("kubernetes-sync-health"), exact: true });
  const statusWait = statusQuery ? kubernetesFailureRefetchInterval(statusQuery, syncReportCadence(statusQuery)) : undefined;
  const reportRefresh = syncReport.isError ? syncStatusRefreshNote(syncReport.error) : undefined;
  const reportPassing = Boolean(reportRefresh);
  // The countdown runs to the read the backoff has scheduled.
  const statusRetryAt = reportRefresh?.retries && statusQuery && typeof statusWait === "number" ? statusQuery.state.errorUpdatedAt + statusWait : undefined;
  // How long status reads have been failing with no report to fall back on.
  const statusFailingSince = useRef<number | undefined>(undefined);
  if (!syncReport.isError || syncReport.data) statusFailingSince.current = undefined;
  else statusFailingSince.current ??= syncReport.errorUpdatedAt || Date.now();
  // The last report stays in charge until the moment it said its first kind
  // would go stale, counted from when it was received. Only failing status
  // reads can get there; a report that names no such moment never does.
  const reportStaleAt = reportPassing ? syncReportStaleAt(syncReport.data, syncReport.dataUpdatedAt) : undefined;
  const unloadedAt = reportPassing && !syncReport.data && statusFailingSince.current !== undefined ? statusFailingSince.current + syncStatusUnloadedAfterMs : undefined;
  // Either moment can pass between reads, which back off to a minute; one
  // render is scheduled for it.
  const [, setStatusClock] = useState(0);
  useEffect(() => {
    const at = Math.min(reportStaleAt ?? Infinity, unloadedAt ?? Infinity);
    if (!Number.isFinite(at) || at <= Date.now()) return;
    const timer = window.setTimeout(() => setStatusClock((tick) => tick + 1), at - Date.now());
    return () => window.clearTimeout(timer);
  }, [reportStaleAt, unloadedAt]);
  const grownAge = reportPassing && syncReport.data ? syncReport.data.age_s + Math.max(0, (Date.now() - syncReport.dataUpdatedAt) / 1000) : undefined;
  // The age the status names is the snapshot the page shows, the one Cluster
  // health dates, so the top bar and the card never give two ages at once. It
  // grows by itself while reads fail. The report's age (its oldest
  // observation) is used only when no snapshot time is on screen.
  const shownObservedAt = overview.data && !isZeroTime(overview.data.observed_at) ? Date.parse(overview.data.observed_at) : NaN;
  const snapshotAge = Number.isFinite(shownObservedAt) ? Math.max(0, (Date.now() - shownObservedAt) / 1000) : undefined;
  const statusStaleSeconds = reportStaleAt !== undefined && Date.now() >= reportStaleAt ? snapshotAge ?? grownAge : undefined;
  const statusUnavailable = unloadedAt !== undefined && Date.now() >= unloadedAt;
  const classifiedHealth = useMemo(
    () => {
      if (syncReport.isError && !reportPassing && !(reportReconnecting && syncReport.data)) {
        const age = reportFailure.ageSeconds ?? syncReport.data?.age_s ?? 0;
        return syncHealth({
          sync: { state: "error", age_s: age, partial: true },
          kinds: reportFailure.class ? { Cluster: { state: "error", partial: true, records: 0, error: reportFailure.class } } : null,
          firstReadyAt: reportFailure.firstReadyAt ?? firstReadyAt(syncReport.data),
        });
      }
      const envelope = clusterSyncEnvelope(syncReport.data);
      if (!envelope) {
        // Sync health has exactly one authority. While it is unknown the cluster
        // stays closed: a view-scoped envelope can read healthy while a kind
        // outside that view is failing, which is the failure this gate exists to
        // prevent.
        return syncHealth({ sync: clusterReachable ? { state: "syncing", age_s: 0, partial: false } : undefined, kinds: null });
      }
      // Read progress and aggregate readiness from the same authoritative report.
      return reportSyncHealth(syncReport.data);
    },
    [clusterReachable, reportFailure, reportPassing, reportReconnecting, syncReport.data, syncReport.isError],
  );
  // Which namespaces the identity reads. The report decides; the overview
  // carries the same fact for the moment before the report answers.
  const scopeKey = JSON.stringify(namespaceAccess(syncReport.isError && !reportPassing ? undefined : syncReport.data, overview.data));
  const readerScope = useMemo(() => JSON.parse(scopeKey) as ReturnType<typeof namespaceAccess>, [scopeKey]);
  const connectorDetail = connectorSetupDetail(syncReport.error, overview.error);
  // History reads that answered "off" are not refreshed on their own, so a
  // change of reader scope asks them again.
  const priorScope = useRef(scopeKey);
  useEffect(() => {
    if (priorScope.current === scopeKey) return;
    priorScope.current = scopeKey;
    for (const family of ["kubernetes-changes", "kubernetes-timeline", "kubernetes-crashes", "resource-detail-timeline"]) {
      void queryClient.invalidateQueries({ queryKey: key(family) }, { cancelRefetch: false });
    }
  }, [scopeKey, key, queryClient]);
  const published = useRef<string | undefined>(undefined);
  published.current = classifiedHealth.firstReadyAt ?? published.current;
  const health = { ...classifiedHealth, firstReadyAt: published.current };
  const authorityLost = kubernetesAccessLost(overview.error) || kubernetesAccessLost(syncReport.error)
    || kubernetesReportAuthorityLost(syncReport.data);
  // A report can announce narrower Kubernetes permissions before view refetches.
  const authorityScope = JSON.stringify(syncReport.data?.unreadable?.map((row) => row.kind).sort() ?? []);
  const [acceptedAuthority, setAcceptedAuthority] = useState(authorityScope);
  const scopeChanged = acceptedAuthority !== authorityScope;
  const authorityFenced = useRef(false);
  useLayoutEffect(() => {
    if (!authorityLost && !scopeChanged) {
      if (syncReport.isSuccess) authorityFenced.current = false;
      return;
    }
    if (authorityLost && authorityFenced.current && !scopeChanged) return;
    const deniedKinds = new Set<string>(JSON.parse(authorityScope) as string[]);
    const filters = {
      queryKey: key(),
      predicate: (query: Query) => query.queryKey[2] !== "kubernetes-sync-health"
        && (authorityLost || kubernetesQueryUsesKinds(query.queryKey.slice(2), query.state.fetchStatus === "fetching" ? undefined : query.state.data, deniedKinds)),
    };
    // Cancellation fences the query's retryer before eviction, even when its
    // transport ignores AbortSignal and resolves after reauthorization.
    void queryClient.cancelQueries(filters);
    queryClient.removeQueries({ ...filters, predicate: query => query.queryKey[2] !== "kubernetes-overview" && filters.predicate(query) });
    if (authorityLost) {
      authorityFenced.current = true;
      setResourceCache(null);
      setSelectedNode(null);
      setUsageHistory({ namespace: "", snapshots: [] });
      setRecentResources([]);
      setPaletteOpen(false);
      try { localStorage.removeItem(cluster ? `versus.k8s.recent.${cluster}` : "versus.k8s.recent"); } catch { /* Storage may be disabled. */ }
      if (selected) writeExplorerLocation({ resource: null });
      // Preserve the neutral actionable failure, never its protected data.
      // A successful old overview is reset while disabled until reauthorization.
      if (overview.isError) queryClient.getQueryCache().find({ queryKey: key("kubernetes-overview"), exact: true })?.setState({ data: undefined });
      else void queryClient.resetQueries({ queryKey: key("kubernetes-overview"), exact: true });
    } else if (selected && deniedKinds.has(selected.kind)) {
      setResourceCache(null);
      writeExplorerLocation({ resource: null });
    }
    if (scopeChanged) setAcceptedAuthority(authorityScope);
  }, [authorityLost, scopeChanged, authorityScope, cluster, key, queryClient, syncReport.isSuccess, selected, writeExplorerLocation, overview.isError]);
  /**
   * The gate opens on the first publication, not on the current state. Before
   * this cluster has ever published, a non-ready report closes every view
   * because there is nothing to show; afterwards a background resync, a partial
   * cycle or a stale snapshot keeps the last data on screen. Only failures and
   * degraded data need a strip; routine syncing uses the existing top bar.
   */
  const clusterQueriesEnabled = !authorityLost && clusterReachable && (health.state === "ready" || health.firstReadyAt !== undefined);
  const [exhaustedReads, setExhaustedReads] = useState<ReadonlySet<string>>(new Set());
  useEffect(() => {
    setExhaustedReads(new Set());
    if (!clusterQueriesEnabled || !health.firstReadyAt) return;
    // A pre-publication response may finish after readiness, even as a malformed
    // empty success or typed not-ready error. Recheck only those scoped reads at
    // most once a second; settled data, faults and denials do not keep polling.
    const attempts = new WeakMap<Query, number>();
    const filters = {
      queryKey: key(),
      predicate: (query: Query) => query.isActive() && query.state.fetchStatus === "idle"
        && !["kubernetes-overview", "kubernetes-sync-health"].includes(String(query.queryKey[2]))
        && kubernetesReadNeedsRecovery(query.state.data, query.state.error)
        // A read the server asked to wait is asked again by its own interval.
        && !kubernetesRetryAfterPending(query)
        && (attempts.get(query) ?? 0) < 5,
    };
    const retryEligible = () => {
      const admitted = new Set(queryClient.getQueryCache().findAll(filters));
      for (const query of admitted) attempts.set(query, (attempts.get(query) ?? 0) + 1);
      void queryClient.invalidateQueries({ ...filters, predicate: query => admitted.has(query) }, { cancelRefetch: false });
    };
    let timer: ReturnType<typeof setTimeout> | undefined;
    const schedule = () => {
      const exhausted = new Set(queryClient.getQueryCache().findAll({ queryKey: key(),
        predicate: query => query.isActive() && query.state.fetchStatus === "idle"
          && (attempts.get(query) ?? 0) >= 5 && kubernetesReadNeedsRecovery(query.state.data, query.state.error),
      }).map(query => JSON.stringify(query.queryKey)));
      setExhaustedReads(previous => previous.size === exhausted.size && [...previous].every(value => exhausted.has(value)) ? previous : exhausted);
      if (!queryClient.getQueryCache().findAll(filters).length) {
        clearTimeout(timer);
        timer = undefined;
      } else if (timer === undefined) {
        timer = setTimeout(() => {
          timer = undefined;
          retryEligible();
          schedule();
        }, 1_000);
      }
    };
    retryEligible();
    // Query observers can update the cache during a child render. Defer the
    // exhaustion state update until that render finishes, and fence unmounts.
    let disposed = false;
    let scheduled = false;
    const unsubscribe = queryClient.getQueryCache().subscribe(() => {
      if (scheduled) return;
      scheduled = true;
      queueMicrotask(() => {
        scheduled = false;
        if (!disposed) schedule();
      });
    });
    schedule();
    return () => {
      disposed = true;
      unsubscribe();
      clearTimeout(timer);
    };
  }, [clusterQueriesEnabled, health.firstReadyAt, key, queryClient]);
  // Page-level warnings a view reports for the top bar (the Issues view's
  // saved-history notice), shown alongside the overview's own warnings.
  const [issuesPageWarnings, setIssuesPageWarnings] = useState<string[]>([]);
  // The Overview's issue and change reads start with the overview and the
  // sync report instead of after them: each answers for itself, and the
  // server says "inventory not ready" when it truly is not. What still holds
  // them back is a known reason the cluster cannot be read (lost access, no
  // connector, a missing cluster) or a report that says the cluster has never
  // published anything yet.
  // The cluster is known once the catalog lists it, so a deployment with a
  // connector starts at once; one the catalog does not list (nothing
  // connected yet) waits for the overview to say whether anything is there.
  // A listed cluster still on its first sync has nothing stored to read yet.
  const clusterListed = (multiple ? clusters.filter((entry) => entry.id === cluster) : clusters).some((entry) => entry.health !== "syncing");
  const neverPublished = overview.unpublished
    || !syncReport.isPending && health.state !== "ready" && health.firstReadyAt === undefined;
  const overviewReadsEnabled = view === "overview" && (clusterListed || !overview.isPending)
    && !authorityLost && !overviewAccessDenied
    && !connectorMissing && !connectorUndecided && !clusterUnavailable && !neverPublished;
  const brokenIssues = useBrokenIssues(overviewReadsEnabled);
  useOverviewChanges(overviewReadsEnabled);
  const overviewChangesKey = useMemo(() => key("kubernetes-changes", "overview"), [key]);
  const subscribeOverviewChanges = useCallback((notify: () => void) => {
    let active = true;
    // Query construction in a child render also emits cache events. Match
    // query observers' deferred notifications instead of updating the parent
    // synchronously, and retire queued notifications when unsubscribing.
    const notifyAfterRender = notifyManager.batchCalls(() => { if (active) notify(); });
    const unsubscribe = queryClient.getQueryCache().subscribe(notifyAfterRender);
    return () => {
      active = false;
      unsubscribe();
    };
  }, [queryClient]);
  const getOverviewChanges = useCallback(() => queryClient.getQueryData<KubernetesChangesPage>(overviewChangesKey), [queryClient, overviewChangesKey]);
  const overviewChanges = useSyncExternalStore(subscribeOverviewChanges, getOverviewChanges, getOverviewChanges);
  // Whether the open view (other than Overview) has loaded anything of its
  // own. Reads the page makes for every view, and the namespace list a view
  // offers as a filter, are not that view's content.
  const getViewDataOnScreen = useCallback(() => view !== "overview" && queryClient.getQueryCache().findAll({
    queryKey: key(),
    predicate: query => {
      const family = String(query.queryKey[2]);
      if (["kubernetes-overview", "kubernetes-sync-health", "kubernetes-usage", "kubernetes-namespaces", "issue-alerts", "kubernetes-authority-fence"].includes(family)) return false;
      if (family === "kubernetes-workloads" && view !== "resources" || family === "kubernetes-nodes" && view !== "nodes") return false;
      return query.isActive() && query.state.data !== undefined && !kubernetesAccessLost(query.state.error);
    },
  }).length > 0, [queryClient, key, view]);
  const viewDataOnScreen = useSyncExternalStore(subscribeOverviewChanges, getViewDataOnScreen, getViewDataOnScreen);

  useEffect(() => {
    if (!clusterUnavailable) return;
    void queryClient.cancelQueries({ queryKey: key() });
    queryClient.removeQueries({ queryKey: key() });
    void queryClient.invalidateQueries({ queryKey: ["kubernetes-clusters"] });
    navigate("/agent/kubernetes?notice=unavailable", { replace: true });
  }, [clusterUnavailable, navigate, queryClient, key]);

  const usage = useQuery({
    queryKey: ["kubernetes-usage"],
    queryFn: () => api.kubernetesUsage(),
    enabled: clusterQueriesEnabled,
    retry: false,
    refetchInterval: usagePollingMilliseconds,
    refetchIntervalInBackground: false,
  });
  const workloadPaging = useCursorPagination(`workloads:${workloadNamespace}:${name.trim()}:${workloadKind}:${owner}`);
  const workloads = useQuery({
    // The owner joins the key only when set, so every other list keeps the key it always had.
    queryKey: ["kubernetes-workloads", workloadNamespace, name.trim(), workloadKind, workloadPaging.cursor, ...(owner ? [owner] : [])],
    queryFn: ({ signal }) => api.kubernetesWorkloads({
      namespace: workloadNamespace === "All" ? undefined : workloadNamespace,
      kind: workloadKind === "All" ? undefined : workloadKind,
      q: name.trim() || undefined,
      owner: owner || undefined,
      limit: 20,
      cursor: workloadPaging.cursor,
    }, signal),
    enabled: clusterQueriesEnabled,
    retry: false,
  }, syncReport.isSuccess && !authorityLost && !scopeChanged
    && !syncReport.data?.unreadable?.some(row => workloadKindOptions.includes(row.kind))
    ? firstReadyAt(syncReport.data) : undefined);
  const nodePaging = useCursorPagination("nodes");
  const nodes = useQuery({
    queryKey: ["kubernetes-nodes", nodePaging.cursor],
    queryFn: () => api.kubernetesNodes(nodePaging.cursor),
    enabled: clusterQueriesEnabled,
    retry: false,
  });
  const nodePodPaging = useCursorPagination(`node-pods:${selectedNode?.name ?? ""}`);
  const nodePods = useQuery({
    queryKey: ["kubernetes-node-pods", selectedNode?.name, nodePodPaging.cursor],
    queryFn: () => api.kubernetesNodePods(selectedNode!.name, nodePodPaging.cursor),
    enabled: clusterQueriesEnabled && selectedNode !== null,
    retry: false,
  });
  const workloadCursorReset = useKubernetesCursorReset(workloadPaging, workloads);
  const nodeCursorReset = useKubernetesCursorReset(nodePaging, nodes);
  const nodePodCursorReset = useKubernetesCursorReset(nodePodPaging, nodePods);
  const detail = useQuery({
    queryKey: [
      "kubernetes-detail",
      selected?.resource_id,
      selected?.namespace,
      selected?.name,
    ],
    queryFn: () =>
      api.kubernetesDescribe(
        selected!.resource_id,
        selected?.namespace ?? "",
        selected!.name,
      ),
    enabled: clusterQueriesEnabled && selected !== null,
    retry: false,
  });
  // The drawer only renders panels for a resource it actually has. A describe
  // answer without a resource, or a plain 404, means the object is gone
  // (deleted, or replaced by a new instance). A 404 the server labels
  // resource_unavailable can be a deleted object or a kind this connector does
  // not read, so it is worded as unavailable. A refusal (401, 403, or the
  // cluster not being visible to the caller) is an access problem, not a
  // missing object. None of these is retried.
  const detailResource = detail.isError ? undefined : detail.data?.resource ?? undefined;
  const detailFailure = detail.error instanceof ApiError ? { status: detail.error.status, code: kubernetesFailureCode(detail.error) } : undefined;
  const detailDenied = Boolean(detailFailure && ([401, 403].includes(detailFailure.status) || detailFailure.code === "cluster_not_found"));
  const detailUnavailable = !detailDenied && detailFailure?.status === 404 && detailFailure.code === "resource_unavailable";
  const detailGone = !detailDenied && !detailUnavailable && (detailFailure?.status === 404 || detail.isSuccess && !detail.data?.resource);
  const detailMissing = detailDenied || detailUnavailable || detailGone;
  const workloadDetailEnabled =
    clusterQueriesEnabled && selected !== null && workloadKinds.has(selected.kind);
  const workloadDetail = useQuery({
    queryKey: [
      "kubernetes-workload",
      selected?.kind,
      selected?.namespace,
      selected?.name,
    ],
    queryFn: () =>
      api.kubernetesWorkload(
        selected!.kind,
        selected?.namespace ?? "",
        selected!.name,
      ),
    enabled: workloadDetailEnabled,
    retry: false,
  });
  const [previousLogRequest, setPreviousLogRequest] = useState<{ id: string; container: string; podUID?: string }>();
  const crashLogNavigation = useRef<((event: KubernetesCrashEvent) => boolean) | null>(null);
  const openCrashLogs = (crash: KubernetesCrashEvent) => {
    // The timeline's own URL write removes r and tab, which closes the drawer.
    if (crashLogNavigation.current?.(crash)) { setPreviousLogRequest(undefined); return; }
    if (selected?.kind !== "Pod" && !["Deployment", "StatefulSet"].includes(selected?.kind ?? "")) {
      selectResource({ resource_id: "core~v1~pods", kind: "Pod", namespace: crash.namespace, name: crash.pod, uid: crash.pod_uid }, "logs");
      setPreviousLogRequest({ id: crash.id, container: crash.container, podUID: crash.pod_uid });
      return;
    }
    setPreviousLogRequest({ id: crash.id, container: crash.container, podUID: crash.pod_uid });
    selectDrawerTab("logs");
  };
  const paletteResults = useQuery({
    queryKey: ["kubernetes-palette", debouncedPaletteQuery],
    queryFn: () => api.kubernetesSearch("", debouncedPaletteQuery, 20),
    enabled: clusterQueriesEnabled && paletteOpen && debouncedPaletteQuery.trim().length > 0,
    retry: false,
  });

  useEffect(() => {
    const timer = window.setTimeout(() => setDebouncedPaletteQuery(paletteQuery.trim()), 200);
    return () => window.clearTimeout(timer);
  }, [paletteQuery]);

  // Drop a drawer tab the URL cannot honour (no resource, or an obsolete
  // tab). Validity comes only from the r and tab in this same URL.
  useEffect(() => {
    const query = new URLSearchParams(location.search);
    const requested = query.get("tab");
    if (!requested || parseDrawerTab(requested, parseResourceSelection(location.search)) !== "overview") return;
    query.delete("tab");
    const suffix = query.toString();
    navigate({ pathname: location.pathname, search: suffix ? `?${suffix}` : "", hash: location.hash }, { replace: true });
  }, [location.pathname, location.search, location.hash, navigate]);

  useEffect(() => {
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        setPaletteOpen(true);
        return;
      }
      const target = event.target;
      const editing = target instanceof HTMLElement && (target.isContentEditable || ["INPUT", "SELECT", "TEXTAREA"].includes(target.tagName));
      if (editing) return;
      if (event.key === "/") {
        event.preventDefault();
        writeExplorerLocation({ view: "resources" });
        window.requestAnimationFrame(() => resourceFilterRef.current?.focus());
        return;
      }
      if (gShortcutPending.current) {
        const tabs: Record<string, KubernetesExplorerTab> = { o: "overview", i: "issues", t: "timeline", p: "topology" };
        const next = tabs[event.key.toLowerCase()];
        if (next) {
          event.preventDefault();
          writeExplorerLocation({ view: next });
        }
        gShortcutPending.current = false;
      } else if (event.key.toLowerCase() === "g") {
        gShortcutPending.current = true;
        window.setTimeout(() => { gShortcutPending.current = false; }, 800);
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [writeExplorerLocation]);

  useEffect(() => {
    if (paletteOpen) window.requestAnimationFrame(() => paletteInputRef.current?.focus());
  }, [paletteOpen]);

  useEffect(() => {
    if (!paletteOpen) return;
    const dismiss = (event: globalThis.KeyboardEvent) => {
      if (event.key === "Escape") {
        event.stopPropagation();
        setPaletteOpen(false);
      }
    };
    window.addEventListener("keydown", dismiss, true);
    return () => window.removeEventListener("keydown", dismiss, true);
  }, [paletteOpen]);

  const { streamState, sync: commitSync } = useKubernetesCommitEvents(
    // The feed waits for the report, which says whether this identity reads
    // only inside namespaces and so whether a refused feed is by design.
    clusterReachable && !authorityLost && !syncReport.isPending,
    !readerScope.clusterWide,
  );
  const reportedSyncReason = syncReport.isError ? kubernetesFailureCode(syncReport.error) ?? reportFailure.class
    ?? (syncReport.error instanceof ApiError && syncReport.error.status === 504 ? "request_timeout" : undefined)
    : health.state === "failed" || health.state === "degraded" ? health.problems.map(problem => problem.error).join(" ") || syncReport.data?.class
      : commitSync?.reason;
  const indexStatus: KubernetesIndexStatus | null = syncReport.data ? {
    state: syncReport.data.state, age_s: syncReport.data.age_s,
    partial: syncReport.data.partial,
    kinds: syncReport.data.kinds,
  } : null;

  const selectResource = (resource: KubernetesResource, initialTab?: "timeline" | "logs") => {
    setPreviousLogRequest(undefined);
    setResourceCache({ key: resourceSelectionKey(resource), resource });
    writeExplorerLocation({ resource, drawerTab: initialTab ?? "overview" });
    const recent = `${resource.kind}:${resource.namespace ? `${resource.namespace}/` : ""}${resource.name}`;
    setRecentResources((current) => {
      const next = [recent, ...current.filter((item) => item !== recent)].slice(0, 8);
      try { localStorage.setItem(cluster ? `versus.k8s.recent.${cluster}` : "versus.k8s.recent", JSON.stringify(next)); } catch { /* storage is optional */ }
      return next;
    });
    setPaletteOpen(false);
  };
  // The Topology's "+N more Pods" card: the Workloads list with its own filters set to that workload's Pods.
  const openWorkloads = (filter: { namespace?: string; kind: string; owner: string }) => {
    setWorkloadNamespace(filter.namespace || "All");
    setWorkloadKind(workloadKindOptions.includes(filter.kind) ? filter.kind : "All");
    setWorkloadOwner(filter.owner);
    setName("");
    writeExplorerLocation({ view: "resources" });
  };
  const closeResource = () => {
    setPreviousLogRequest(undefined);
    writeExplorerLocation({ resource: null });
  };
  const selectView = (next: KubernetesExplorerTab) => {
    writeExplorerLocation({ view: next });
  };
  const selectDrawerTab = (next: KubernetesDrawerTab) => {
    if (selected) writeExplorerLocation({ resource: selected, drawerTab: parseDrawerTab(next, selected) });
  };
  const visibleDrawerTabs = drawerTabs;
  const visibleResources = asArray(workloads.data?.items);
  const nodeItems = asArray(nodes.data?.items);
  const selectedNodePods = asArray(nodePods.data?.items);
  const pendingWorkloadKinds = pendingKindNames(workloads.data?.sync?.pending);
  const unknownWorkloadCounts = workloadKindOptions.filter(kind =>
    typeof workloads.data?.counts?.[kind] !== "number"
    || pendingWorkloadKinds.has(kind)
    ||
    syncReport.data?.unreadable?.some(row => row.kind === kind)
    || workloads.data?.partial_failures?.some(failure =>
      ["forbidden", "unauthorized", "namespace_scope", "credential_unavailable"].includes(failure.class)
      && (!failure.resource_id || kubernetesQueryUsesKinds([failure.resource_id], undefined, new Set([kind])))));
  const workloadCounts = Object.fromEntries(Object.entries(workloads.data?.counts ?? {}).filter(([kind]) => !unknownWorkloadCounts.includes(kind)));
  const workloadRecoveryExhausted = exhaustedReads.has(JSON.stringify(key("kubernetes-workloads", workloadNamespace, name.trim(), workloadKind, workloadPaging.cursor, ...(owner ? [owner] : []))));
  const workloadWarming = !workloadRecoveryExhausted && (workloads.unpublished || kubernetesReadNeedsRecovery(workloads.data, workloads.error));
  const workloadCursorExpired = !workloadCursorReset && Boolean(workloadPaging.cursor && workloads.error instanceof ApiError && workloads.error.status === 400);
  const workloadTotal = workloadKindOptions.reduce((sum, kind) => sum + (workloadCounts[kind] ?? 0), 0);

  useEffect(() => {
    if (!usage.data) return;
    const parsedObservedAt = Date.parse(usage.data.observed_at);
    const snapshot: UsageSnapshot = {
      key: Number.isFinite(parsedObservedAt)
        ? usage.data.observed_at
        : String(usage.dataUpdatedAt),
      observedAt: usage.dataUpdatedAt,
      pods: asArray(usage.data.pods)
        .slice(0, usagePodSampleLimit)
        .map((pod) => ({
          namespace: pod.namespace,
          name: pod.name,
          cpu: pod.cpu,
          memory: pod.memory,
        })),
    };
    setUsageHistory((current) => {
      const snapshots = current.namespace === "" ? current.snapshots : [];
      const cutoff = usage.dataUpdatedAt - usageWindowMilliseconds;
      const retained = snapshots.filter(
        (item) => item.observedAt >= cutoff && item.key !== snapshot.key,
      );
      const next =
        snapshot.observedAt >= cutoff ? [...retained, snapshot] : retained;
      return {
        namespace: "",
        snapshots: next
          .sort((left, right) => left.observedAt - right.observedAt)
          .slice(-usageSnapshotLimit),
      };
    });
  }, [usage.data, usage.dataUpdatedAt]);

  const historyNow = usage.dataUpdatedAt || Date.now();
  const liveMetrics = useMemo(
    () =>
      workloadDetail.data
        ? workloadMetricSamples(
            usageHistory.namespace === "" ? usageHistory.snapshots : [],
            workloadDetail.data,
            selected,
            historyNow,
          )
        : [],
    [
      historyNow,
      selected,
      usageHistory,
      workloadDetail.data,
    ],
  );
  const refreshAll = () => {
    overview.refetch();
    syncReport.refetch();
    if (!clusterQueriesEnabled) return;
    usage.refetch();
    workloads.refetch();
    nodes.refetch();
    if (selectedNode) nodePods.refetch();
    for (const queryKey of ["kubernetes-issues", "kubernetes-top", "kubernetes-graph", "kubernetes-namespaces", "kubernetes-releases", "kubernetes-traffic", "kubernetes-changes"]) {
      void queryClient.invalidateQueries({ queryKey: key(queryKey) });
    }
  };
  const podsUnavailable = overview.data
    ? categoryUnavailable(overview.data, ["core~v1~pods"])
    : false;
  const nodesUnavailable = overview.data
    ? categoryUnavailable(overview.data, ["core~v1~nodes"])
    : false;
  // When the reader may not list nodes, say so instead of blaming the nodes.
  const allocatableReason = nodesUnavailable && asArray(overview.data?.partial_failures).some((failure) => failure.resource_id === "core~v1~nodes" && ["forbidden", "unauthorized"].includes(failure.class))
    ? nodeAccessReason
    : undefined;
  const usageAccessDenied = usage.error instanceof ApiError && [401, 403].includes(usage.error.status);
  const workloadsAccessDenied = overviewAccessDenied || workloads.error instanceof ApiError && [401, 403].includes(workloads.error.status);
  const workloadsRefreshFailed = Boolean(workloads.data) && workloads.isError && !workloadsAccessDenied && !workloadCursorExpired && !workloadCursorReset;
  const nodesAccessDenied = overviewAccessDenied || nodes.error instanceof ApiError && [401, 403].includes(nodes.error.status);
  const aggregateUsage = usageAggregate(usageAccessDenied ? undefined : usage.data, overview.data);
  const metricsMissing = !usage.isError && metricsApiMissing(usage.data);
  const metricsSyncing = !usage.isError && metricsState(usage.data) === "syncing";
  // A connector that may not read the Metrics API is a permission gap like any
  // other kind, named calmly in the top-bar details.
  const metricsRefused = !usage.isError && metricsState(usage.data) === "forbidden"
    ? [{ kind: "CPU and memory usage", error: "forbidden", reason: "permission denied" }] : [];
  // The top-bar sync status dates the data in front of the reader. A cold
  // reload has none — every read fails at once — so the page says whether
  // anything was actually loaded for that date to be about.
  const dataOnScreen = !authorityLost && overview.data !== undefined;
  // A published cluster with nothing on screen once the reads have settled —
  // access lost, or the overview answered with nothing — gets the full failure
  // panel in place of the overview skeleton, which would otherwise never end.
  // Any other view reads its own data and names its own failures, so a failed
  // overview read never replaces what that view has loaded.
  const syncPanelDataOnScreen = !authorityLost
    && (overview.isPending || overview.data !== undefined || clusterQueriesEnabled && viewDataOnScreen);
  // A reconnect in progress keeps the page as it is and says so calmly.
  const reconnecting = kubernetesReconnecting(overview.error) || reportReconnecting;
  // The Topology tab reads its own answer, which says itself when the
  // inventory is still warming; it starts as soon as the cluster is known,
  // beside the overview read rather than after it.
  const topologyEarly = view === "topology" && !authorityLost && !connectorMissing && !connectorUndecided && !clusterUnavailable && (!multiple || !overviewAccessDenied);
  const syncPanelShown = !syncReport.isPending && !reconnecting && (health.state === "failed" || health.state === "degraded")
    && (health.firstReadyAt === undefined || !syncPanelDataOnScreen);
  // The coverage marker explains data that is on screen. While the sync is not
  // healthy nothing is on screen, and the blocking surface names the failures.
  // A refused broken-issues read degrades only the broken count. Cluster-wide
  // denial is the overview's own failure and keeps its blocking state.
  const brokenIssuesDenial = !overviewAccessDenied && brokenIssues.error instanceof ApiError && [401, 403].includes(brokenIssues.error.status)
    ? [{ scope: "Broken issues", class: brokenIssues.error.status === 401 ? "unauthorized" : "forbidden", message: brokenIssues.error.status === 401 ? "Broken issues could not be read because the cluster rejected the connector's credential." : "Broken issues are not readable with this connector's permissions." }]
    : [];
  const notCollected = notCollectedKinds(syncReport.isError && !reportPassing ? undefined : syncReport.data?.not_collected);
  const notCollectedKey = notCollected.join("\u0000");
  const partialByDesign = !readerScope.clusterWide || Boolean(health.namespaceScoped?.length);
  // What the views read about this identity's reach: the namespaces, whether a
  // partial answer is by design, and the kinds never collected.
  const readerView = useMemo(() => ({ ...readerScope, partialByDesign, notCollected: notCollectedKey ? notCollectedKey.split("\u0000") : [] }), [readerScope, partialByDesign, notCollectedKey]);
  const overviewWarningMessages = view === "overview" && clusterQueriesEnabled ? [
    ...failureWarnings(overview.data?.partial_failures).map((warning) => warning.content),
    ...timelineWarnings(overviewAccessDenied ? undefined : brokenIssues.data, overviewAccessDenied ? undefined : overviewChanges).map((warning) => warning.content),
    ...failureWarnings(brokenIssuesDenial).map((warning) => warning.content),
  ] : view === "issues" && clusterQueriesEnabled ? issuesPageWarnings : [];
  if (clusterUnavailable) return <p role="status" className="p-4 text-sm text-sev-warning">This cluster is no longer available.</p>;
  if (connectorUndecided) {
    return (
      <main className="min-w-0 flex-1 overflow-auto">
        <TopBar title="Kubernetes" />
        <div aria-label="Checking whether a connector is configured" className="mx-auto max-w-7xl p-4 sm:p-6"><SkCard lines={4} /></div>
      </main>
    );
  }
  if (connectorMissing) {
    return (
      <main className="min-w-0 flex-1 overflow-auto">
        <TopBar title="Kubernetes" />
        <div className="mx-auto max-w-7xl p-4 sm:p-6">
          <article aria-labelledby="kubernetes-connector-title" className="card flex max-w-xl flex-wrap items-start gap-4 p-4 sm:p-6">
            <div className="flex size-12 shrink-0 items-center justify-center rounded-control border border-ink-600 bg-ink-800"><ToolIcon iconKey="kubernetes" /></div>
            <div className="min-w-0 flex-1">
              <h1 id="kubernetes-connector-title" className="text-base font-semibold text-ink-50">Kubernetes connector</h1>
              <StateBadge state="needs_integration" />
              {connectorDetail
                ? <div data-connector-detail={connectorDetail.code} className="mt-3 space-y-1 text-sm">
                  <p className="text-ink-200">{connectorDetail.message}</p>
                  {connectorDetail.action && <p className="text-ink-300">{connectorDetail.action}</p>}
                  <a className="inline-flex items-center gap-1 text-link" href={connectorSettingsDocsUrl} target="_blank" rel="noopener noreferrer">Connector settings guide <ExternalLink size={12} aria-hidden="true" /></a>
                </div>
                : <p className="mt-3 text-sm text-ink-300">Connect a Kubernetes cluster to see it here.</p>}
              <div className="mt-4 flex flex-wrap gap-2">
                <a className="btn" href={kubernetesQuickstartUrl} target="_blank" rel="noopener noreferrer">Quickstart <ExternalLink size={13} aria-hidden="true" /></a>
                <a className="btn" href="https://docs.versusincident.com/#/agent/connectors/kubernetes" target="_blank" rel="noopener noreferrer">Documentation <ExternalLink size={13} aria-hidden="true" /></a>
                <button type="button" className="btn" {...busyButtonProps(overview.isFetching, refreshAll)}><RefreshCw size={13} aria-hidden="true" className={overview.isFetching ? "animate-spin" : undefined} />Check connection</button>
              </div>
            </div>
          </article>
        </div>
      </main>
    );
  }
  return (
    <KubernetesFirstReadyContext.Provider value={health.firstReadyAt}>
    <KubernetesNamespaceAccessContext.Provider value={readerView}>
    <CrashLogNavigationContext.Provider value={crashLogNavigation}>
    <main className="relative min-h-0 min-w-0 flex-1 overflow-x-hidden overflow-y-auto">
      <TopBar
        title="Kubernetes"
        actions={
          // Below sm the top bar stacks its actions on their own row. This
          // group takes the room the row has left instead of its text width,
          // so a long sync status truncates in place and never pushes the
          // theme button to another line or moves the page.
          <div data-kubernetes-topbar-status className="flex min-w-0 flex-1 basis-0 items-center justify-end gap-1 sm:flex-none sm:basis-auto">
            {multiple && <><Link to="/agent/kubernetes" className="btn">Clusters</Link><select aria-label="Cluster" className="input h-8 w-32 min-w-0 py-0 text-xs sm:w-48" value={cluster} onChange={(event) => {
              const next = new URLSearchParams(window.location.search);
              next.set("cluster", event.target.value);
              for (const parameter of ["r", "tab", "namespace", "root_uid", "occurrence_id", "crash_id", "center"]) next.delete(parameter);
              navigate(`/agent/kubernetes?${next}`);
            }}>{clusters.map((entry) => <option key={entry.id} value={entry.id}>{entry.display_name || entry.id}</option>)}</select></>}
            <KubernetesSyncStateIndicator
              state={syncReport.isPending ? "loading" : health.state}
              firstReadyAt={health.firstReadyAt}
              streamState={streamState}
              syncReason={reportedSyncReason}
              syncState={commitSync?.state}
              ageSeconds={snapshotAge ?? grownAge ?? (syncReport.isError ? reportFailure.ageSeconds : indexStatus?.age_s)}
              refreshNote={reportRefresh?.text}
              refreshRetryAt={statusRetryAt}
              statusStaleSeconds={statusStaleSeconds}
              statusUnavailable={statusUnavailable}
              lastSyncedAt={overview.data?.observed_at}
              dataOnScreen={dataOnScreen}
              problems={health.problems}
              staleSeconds={health.staleSeconds}
              onRetry={refreshAll}
              retrying={overview.isRefetching}
              readableNamespaces={health.readableNamespaces}
              unreadable={syncReport.isPending ? [] : [...health.unreadable, ...metricsRefused]}
              notCollected={notCollected}
              namespaceScoped={syncReport.isPending ? [] : health.namespaceScoped}
              title={syncReport.data && !syncReport.isError ? `Cluster sync: ${syncReport.data.total_kinds} resource ${syncReport.data.total_kinds === 1 ? "type" : "types"}` : "Cluster sync status unavailable"}
            />
            <CoverageMarker reasons={overviewWarningMessages} />
            <button
              type="button"
              {...busyButtonProps(overview.isRefetching, refreshAll)}
              aria-label="Refresh Kubernetes data"
              title="Refresh Kubernetes data"
              className="inline-flex size-9 shrink-0 items-center justify-center rounded-control text-ink-300 hover:bg-ink-700 hover:text-ink-100 disabled:opacity-50 aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
            >
              <RefreshCw
                size={15}
                className={overview.isRefetching ? "animate-spin" : undefined}
              />
            </button>
          </div>
        }
      />
      {/* Clip, not hidden: a hidden overflow makes this box a scroll container, and a sticky bar inside it (the Agent tab's Save bar) would then pin to this box instead of the window. */}
      <div className="kubernetes-explorer-content mx-auto min-w-0 max-w-7xl space-y-3 overflow-x-clip p-3 sm:space-y-5 sm:p-6" data-drawer={clusterReachable && selected !== null ? "open" : undefined}>
        {multiple && <nav aria-label="Cluster breadcrumb" className="flex min-w-0 items-center gap-2 text-xs text-ink-400"><Link to="/agent/kubernetes" className="text-link">Clusters</Link><ChevronRight size={12} className="shrink-0" /><span className="truncate text-ink-200">{clusters.find((entry) => entry.id === cluster)?.display_name || cluster}</span></nav>}
        <KubernetesViewTabs view={view} onSelect={selectView} />
        <div role="tabpanel" id="kubernetes-view-panel" aria-labelledby={`kubernetes-tab-${view}`} className="space-y-3 sm:space-y-5">
        {view !== "topology" && !syncPanelShown && (overview.isPending || overviewWarming && !overview.data && Boolean(health.firstReadyAt)) && (
          <div aria-label="Loading Kubernetes overview" className="space-y-2">
            {overviewWarming && <p role="status" data-checking-access className="text-xs text-ink-300">Checking access to stored data…</p>}
            <SkCard lines={4} />
          </div>
        )}
        {/* The sync state is named on every view and on every failure, with or
            without an overview: a read that cannot answer must never leave the
            tab blank. */}
        {!overview.isPending && syncReport.isPending && <div role="status" aria-label="Loading cluster sync status"><SkCard lines={4} /></div>}
        {(!overview.isPending || authorityLost || syncPanelShown) && !syncReport.isPending && <KubernetesSyncHealthSurface
          health={health}
          onRetry={refreshAll}
          retrying={overview.isRefetching}
          dataOnScreen={syncPanelDataOnScreen || reconnecting}
          connectorDetail={connectorDetail}
          cluster={clusters.find((entry) => entry.id === cluster)?.display_name || cluster || overview.data?.cluster_id}
        />}
        {reconnecting && <p role="status" data-kubernetes-reconnecting className="flex items-center gap-2 rounded-card border border-ink-600 bg-ink-800/60 px-3 py-2 text-xs text-ink-300">
          <RefreshCw size={12} aria-hidden="true" className="animate-spin motion-reduce:animate-none" />{reconnectingMessage}
        </p>}
        {view === "overview" && !syncPanelShown && !reconnecting && overview.isError && !overviewWarming && (!overview.data || overviewAccessDenied) && (
          <RetryableError
            error={overview.error}
            onRetry={() => overview.refetch()}
            retrying={overview.isRefetching}
            context="Couldn't load Kubernetes overview"
            narrowingApplies={false}
          />
        )}

        {view === "overview" && clusterQueriesEnabled && overview.data && (
          <>
            <section
              aria-label="Cluster health"
              className="rise-in relative overflow-hidden rounded-card border border-ink-500/60 bg-surface shadow-card"
            >
              <span aria-hidden="true" className="pointer-events-none absolute inset-x-0 top-0 h-0.5 bg-gradient-to-r from-accent-bright via-accent-bright/40 to-transparent" />
              <ClusterHealthHeader
                overview={overview.data}
                broken={countsKnown(readerView, brokenIssues.data) ? brokenIssues.data?.broken?.total : brokenIssues.data?.items.length ? brokenIssues.data.broken?.total : undefined}
                brokenLoading={!brokenIssues.data && (brokenIssues.isPending || brokenIssues.isFetching || brokenIssues.retrying || brokenIssues.unpublished || kubernetesCheckingAccess(brokenIssues.error))}
                readableNamespaces={readerScope.clusterWide ? undefined : readerScope.namespaces}
                countCapped={brokenIssues.data?.count_capped}
                issueWarnings={brokenIssues.data?.current_totals && (brokenIssues.data.items.length > 0 || countsKnown(readerView, brokenIssues.data, brokenIssues.isError)) ? brokenIssues.data.current_totals.warning ?? 0 : undefined}
                sync={{ state: health.state, age_s: health.ageSeconds ?? NaN, partial: health.state !== "ready" }}
                onOpenIssues={() => selectView("issues")}
              />
            </section>

            {clusterQueriesEnabled && <KubernetesOverviewTimeline overview={overview.data} onSelectResource={selectResource} onSelectView={selectView} />}

            <div className="grid gap-4 lg:grid-cols-2">
              <CapacityPanel
                icon={Cpu}
                title="CPU capacity"
                formatter={formatCPU}
                meters={capacityMeters(
                  "CPU",
                  aggregateUsage.cpu,
                  podsUnavailable ? undefined : overview.data.requested_cpu,
                  nodesUnavailable ? undefined : overview.data.allocatable_cpu,
                  allocatableReason,
                )}
                unavailable={allocatableReason ? { Allocatable: allocatableReason } : undefined}
                values={[
                  [
                    "Requested",
                    podsUnavailable ? undefined : overview.data.requested_cpu,
                  ],
                  [
                    "Limited",
                    podsUnavailable ? undefined : overview.data.limited_cpu,
                  ],
                  [
                    "Allocatable",
                    nodesUnavailable ? undefined : overview.data.allocatable_cpu,
                  ],
                  ["Usage", aggregateUsage.cpu],
                ]}
              />
              <CapacityPanel
                icon={Database}
                title="Memory capacity"
                formatter={formatMemory}
                meters={capacityMeters(
                  "Memory",
                  aggregateUsage.memory,
                  podsUnavailable ? undefined : overview.data.requested_memory,
                  nodesUnavailable ? undefined : overview.data.allocatable_memory,
                  allocatableReason,
                )}
                unavailable={allocatableReason ? { Allocatable: allocatableReason } : undefined}
                values={[
                  [
                    "Requested",
                    podsUnavailable
                      ? undefined
                      : overview.data.requested_memory,
                  ],
                  [
                    "Limited",
                    podsUnavailable ? undefined : overview.data.limited_memory,
                  ],
                  [
                    "Allocatable",
                    nodesUnavailable
                      ? undefined
                      : overview.data.allocatable_memory,
                  ],
                  ["Usage", aggregateUsage.memory],
                ]}
              />
            </div>

            {/* A cluster with no Metrics API gets one calm setup line in place
                of a strip of "unavailable" values. */}
            {metricsMissing
              ? <div className="rounded-card border border-ink-500/50 bg-surface/70 px-4 py-2.5"><KubernetesMetricsServerNotice /></div>
              : <div className="flex flex-wrap items-center gap-x-4 gap-y-2 rounded-card border border-ink-500/50 bg-surface/70 px-4 py-2.5 text-xs text-ink-300">
              <span className="inline-flex items-center gap-1.5">
                <Activity size={13} className={aggregateUsage.fresh ? "text-sev-ok" : "text-ink-400"} aria-hidden="true" />
                Metrics {aggregateUsage.availability}
              </span>
              <span>
                From{" "}
                {aggregateUsage.source ? readableLabel(aggregateUsage.source) : "an unknown source"}
              </span>
              <span>CPU in use: {formatCPU(aggregateUsage.cpu).replace(" CPU ", " ")}, memory in use: {formatMemory(aggregateUsage.memory)}</span>
              <span role="status">
                {usage.isPending || metricsSyncing
                  ? "Loading CPU and memory usage"
                  : usage.isError
                    ? usageRefreshNote(usage.error, { kept: Boolean(usage.data) && !usageAccessDenied, fromOverview: Boolean(aggregateUsage.fromOverview) })
                    : `Usage ${aggregateUsage.availability === "unavailable" ? "unavailable" : aggregateUsage.fresh ? "up to date" : "out of date"}; read from ${usage.data?.pod_metrics?.complete === true ? usage.data.pod_metrics.total : "an unknown number of"} Pods and ${usage.data?.node_metrics?.complete === true ? usage.data.node_metrics.total : "an unknown number of"} Nodes${usage.data?.truncated ? "; some values are missing" : ""}${aggregateUsage.incomplete ? aggregateUsage.fromOverview ? "; some values are missing, so the last saved figures are shown" : "; some values are missing, so there is no total" : ""}`}
              </span>
              {aggregateUsage.observedAt && (
                <span>
                  Sampled{" "}
                  {dateTimeLabel(aggregateUsage.observedAt)}
                </span>
              )}
            </div>}

          </>
        )}

        {view === "overview" && clusterQueriesEnabled && <>
        {overview.data && <KubernetesOverviewInsights overview={overview.data} indexStatus={indexStatus} unavailable={overviewAccessDenied} onSelectView={selectView} />}
        </>}
        {view === "resources" && clusterQueriesEnabled && (
        <div className="min-w-0 w-full">
          <SectionFrame
            title="Workloads"
            icon={<Boxes size={16} />}
            trailing={
              workloadsRefreshFailed
                // A failed refresh is named in place of the total, on the
                // header's one line, so the list below never moves.
                ? <span role="status" data-workloads-refresh-note title={listRefreshNote(workloads.error)} className="min-w-0 truncate text-xs text-ink-300">{listRefreshNote(workloads.error)}</span>
                : <span className="text-xs text-ink-400">
                {workloadsAccessDenied ? "Resources unavailable" : !workloads.data ? workloads.isPending || workloadWarming ? "Loading resources" : "Resources unavailable" : workloads.data.counts && !unknownWorkloadCounts.length ? `${workloadTotal} total` : "Count unavailable"}
              </span>
            }
          >
            <div className="kubernetes-list-toolbar grid gap-2 border-b border-ink-700 p-3">
              <div className="relative min-w-0 flex-1">
                <Search
                  size={14}
                  className="pointer-events-none absolute left-3 top-2.5 text-ink-400"
                  aria-hidden="true"
                />
                <input
                  ref={resourceFilterRef}
                  aria-label="Resource name"
                  className="w-full rounded-control border border-ink-600 bg-ink-900 py-2 pl-9 pr-3 text-sm text-ink-50"
                  value={name}
                  onChange={(event) => setName(event.target.value)}
                  placeholder="Search resource names"
                />
              </div>
              <label className="text-2xs text-ink-400">
                <span className="sr-only">Workload namespace</span>
                <NamespaceSelect label="Workload namespace" value={workloadNamespace === "All" ? "" : workloadNamespace} onChange={(namespace) => {
                  setWorkloadNamespace(namespace || "All");
                  setWorkloadOwner("");
                }} />
              </label>
            </div>
            {owner && (
              <div className="px-3 pt-3" data-workload-owner>
                <ActiveFilterChips chips={[{ facetId: "owner", value: owner, label: `Owner: ${owner}` }]} onRemove={() => setWorkloadOwner("")} onClear={() => setWorkloadOwner("")} />
              </div>
            )}
            <KindTabs label="Workload kind" kinds={workloadKindOptions} counts={workloadsAccessDenied ? {} : workloadCounts} allKnown={!unknownWorkloadCounts.length} selected={workloadKind} onSelect={setWorkloadKind} />
            {workloadCursorExpired && <p role="status" className="px-4 py-2 text-xs text-sev-warning">This list changed since you opened it.<button type="button" className="ml-2 text-link" onClick={workloadPaging.resetPage}>Back to the first page</button></p>}
            {workloadCursorReset === "notice" && <ListChangedNotice onBack={workloadPaging.resetPage} />}
            {(workloads.isPending || workloadWarming && !workloads.data) && (
              <div className="p-4">
                <SkCard lines={4} />
              </div>
            )}
            {workloads.data?.sync?.state === "syncing" && !health.firstReadyAt && (
              <div className="p-3">
                <KubernetesPreparingPanel progress={workloads.data.sync.progress} />
              </div>
            )}
            {(workloadsAccessDenied || !workloads.data && !workloads.isPending && !workloadWarming && !workloadCursorExpired && !workloadCursorReset) && (
              <p role="status" className="p-4 text-sm text-sev-warning">
                Could not load the resources.
                {workloadRecoveryExhausted && <button type="button" className="ml-2 text-link" onClick={() => void workloads.refetch()}>Retry</button>}
              </p>
            )}
            {/* The rows already in hand survive a background resync: once this
                cluster has published, only a cluster that never has anything to
                show is replaced by the preparing surface. */}
            {workloads.data && (Boolean(health.firstReadyAt) || workloads.data.sync?.state !== "syncing") && !workloadsAccessDenied && (
                <div className="overflow-hidden">
                  <div
                    role="list"
                    className="max-h-[min(45vh,32rem)] divide-y divide-ink-700 overflow-y-auto"
                  >
                  {visibleResources.length > 0 && (
                    <div className="kubernetes-workload-head kubernetes-workload-shell sticky top-0 z-10 border-b border-ink-700 bg-surface-raised text-2xs font-medium uppercase text-ink-300">
                    <div className="kubernetes-list-head px-4 py-2">
                      <span>Name</span>
                      <span>Namespace</span>
                      <span>Kind</span>
                      <span>Readiness / status</span>
                      <span className="sr-only">Select</span>
                    </div>
                    <span aria-hidden="true" />
                    </div>
                  )}
                    {visibleResources.map((item) => (
                      <ResourceRow
                        key={`${item.resource_id}:${item.namespace}:${item.name}`}
                        item={item}
                        selected={
                          selected?.resource_id === item.resource_id &&
                          selected?.namespace === item.namespace &&
                          selected?.name === item.name
                        }
                        onSelect={() => selectResource(item)}
                        onLogs={selectResource}
                      />
                    ))}
                  </div>
                  {visibleResources.length === 0 && (
                    <EmptyState>
                      {name.trim() || owner ? "No matching workloads." : workloadNamespace !== "All" ? "No workloads in this namespace." : workloadKind !== "All" ? `No ${workloadKind} resources in this scope.` : "No workloads in this scope."}
                    </EmptyState>
                  )}
                  <CursorPagination state={workloadPaging} next={workloads.data?.next} total={workloads.data?.total} limit={workloads.data?.limit} count={workloads.data?.items.length} />
                </div>
              )}
            <PartialFailuresDisclosure failures={workloadsAccessDenied ? undefined : workloads.data?.partial_failures} />
          </SectionFrame>

        </div>
        )}
        {view === "nodes" && clusterQueriesEnabled && (
        <SectionFrame
          title="Nodes"
          icon={<Server size={16} />}
          trailing={
            nodes.data && !nodesAccessDenied ? (
              <span className="text-xs text-ink-400">
                {nodeItems.length} nodes
              </span>
            ) : undefined
          }
        >
          {selectedNode && !nodesAccessDenied ? (
            <NodePods
              node={selectedNode}
              isPending={nodePods.isPending}
              isError={nodePods.isError && !nodePodCursorReset}
              listChanged={nodePodCursorReset === "notice" ? nodePodPaging.resetPage : undefined}
              truncated={Boolean(nodePods.data?.truncated)}
              partialFailures={nodePods.data?.partial_failures}
              items={selectedNodePods}
              pagination={nodePodPaging}
              next={nodePods.data?.continue}
              total={nodePods.data?.total}
              limit={nodePods.data?.limit}
              onClose={() => setSelectedNode(null)}
              onLogs={selectResource}
            />
          ) : (
            <>
              {nodes.isPending && !nodes.data && (
                <div className="p-4">
                  <SkCard lines={3} />
                </div>
              )}
              {(nodesAccessDenied || nodes.isError && !nodes.data && !nodeCursorReset) && (
                <p role="status" className="p-4 text-sm text-sev-warning">
                  Could not load the Nodes.
                </p>
              )}
              {nodeCursorReset === "notice" && !nodesAccessDenied && <ListChangedNotice onBack={nodePaging.resetPage} />}
              {nodes.data && !nodesAccessDenied && (
                <div className="min-w-0 overflow-hidden">
                  <div role="list" className="max-h-[min(55vh,32rem)] divide-y divide-ink-700 overflow-y-auto">
                    {nodeItems.map((node) => (
                      <NodeRow
                        node={node}
                        onSelect={() => setSelectedNode(node)}
                        key={node.name}
                      />
                    ))}
                  </div>
                  {nodeItems.length === 0 && (
                    <EmptyState>No nodes in this cluster.</EmptyState>
                  )}
                  <CursorPagination state={nodePaging} next={nodes.data.continue} total={nodes.data.total} limit={nodes.data.limit} count={nodeItems.length} />
                </div>
              )}
              <PartialFailuresDisclosure failures={nodesAccessDenied ? undefined : asArray(nodes.data?.partial_failures)} />
            </>
          )}
        </SectionFrame>
        )}
        {!["overview", "resources", "nodes"].includes(view) && (clusterQueriesEnabled || topologyEarly && !syncPanelShown) && (
          <KubernetesExplorerTabContent tab={view} onSelectResource={selectResource} clusterId={overview.data?.cluster_id} onPageWarnings={setIssuesPageWarnings} onOpenWorkloads={openWorkloads} />
        )}
        </div>
      </div>

      <PeekPanel
        open={clusterReachable && !authorityLost && selected !== null}
        onClose={closeResource}
        size="wide"
        appearance="resource"
        expandable
        headingLabel={selected ? `${selected.kind} ${selected.namespace ? `${selected.namespace}/` : ""}${selected.name}` : undefined}
        headerActions={clusterQueriesEnabled && selected && !detailMissing && (
          <button type="button" aria-label="Investigate" title="Investigate" className="btn btn-primary" onClick={() => {
            if (!selected) return;
            const query = new URLSearchParams({ provider: "kubernetes", cluster: cluster ?? overview.data?.cluster_id ?? "", resource_id: selected.resource_id, name: selected.name, include_changes: "true" });
            if (selected.namespace) query.set("namespace", selected.namespace);
            const uid = detailResource?.uid ?? selected.uid;
            if (uid) query.set("uid", uid);
            navigate(`/agent/chat?${query}`);
          }}>
            <Activity size={14} aria-hidden="true" /><span className="hidden sm:inline">Investigate</span>
          </button>
        )}
        title={
          selected && clusterQueriesEnabled
            ? <ResourceHeader resource={detailResource || selected} workload={!workloadDetail.isError ? workloadDetail.data : undefined} />
            : "Resource detail"
        }
      >
        {!clusterQueriesEnabled && !syncReport.isPending && selected && <div className="p-3"><KubernetesSyncHealthSurface
          health={health}
          onRetry={refreshAll}
          retrying={overview.isRefetching}
          dataOnScreen={syncPanelDataOnScreen || reconnecting}
          connectorDetail={connectorDetail}
          cluster={clusters.find((entry) => entry.id === cluster)?.display_name || cluster || overview.data?.cluster_id}
        /></div>}
        {clusterQueriesEnabled && selected && <div className="resource-detail-content" data-workload={["Deployment", "StatefulSet"].includes(selected.kind)}>
          <div className="resource-navigation">
          <div role="tablist" aria-label="Resource detail views" className="resource-tabs flex min-w-0 gap-0 overflow-x-auto border-b border-ink-700" onKeyDown={(event) => {
            if (!["ArrowRight", "ArrowLeft", "Home", "End"].includes(event.key)) return;
            event.preventDefault();
            const focused = event.target instanceof HTMLElement ? event.target.closest('[role="tab"]')?.id : undefined;
            const keyboardTabs = window.matchMedia?.("(max-width: 639px)").matches && ["Deployment", "StatefulSet"].includes(selected.kind) ? visibleDrawerTabs.slice(0, 3) : visibleDrawerTabs;
            const current = keyboardTabs.findIndex((item) => focused ? focused === `kubernetes-drawer-tab-${item.id}` : item.id === drawerTab);
            const offset = event.key === "ArrowRight" ? 1 : -1;
            const next = keyboardTabs[event.key === "Home" ? 0 : event.key === "End" ? keyboardTabs.length - 1 : (current + offset + keyboardTabs.length) % keyboardTabs.length];
            selectDrawerTab(next.id);
            window.requestAnimationFrame(() => document.getElementById(`kubernetes-drawer-tab-${next.id}`)?.focus());
          }}>
            {visibleDrawerTabs.map((item) => <button type="button" id={`kubernetes-drawer-tab-${item.id}`} role="tab" aria-controls="kubernetes-drawer-panel" aria-selected={drawerTab === item.id} tabIndex={drawerTab === item.id ? 0 : -1} onClick={() => selectDrawerTab(item.id)} className={`min-w-0 border-b-2 px-2 py-2 text-xs sm:shrink-0 sm:px-2.5 ${drawerTab === item.id ? "border-accent text-ink-50" : "border-transparent text-ink-300 hover:text-ink-100"}`} key={item.id}>{item.label}</button>)}
          </div>
          {["Deployment", "StatefulSet"].includes(selected.kind) && <details className="resource-more-tabs"><summary aria-label="More resource tabs" aria-haspopup="menu" className={["yaml", "related", "timeline"].includes(drawerTab) ? "text-link" : ""}>More tabs <ChevronDown size={12} aria-hidden="true" /></summary><div role="menu" aria-label="More resource views" onKeyDown={(event) => {
            if (event.key === "Escape") { event.preventDefault(); const details = event.currentTarget.closest("details"); details?.removeAttribute("open"); details?.querySelector("summary")?.focus(); return; }
            if (!["ArrowDown", "ArrowUp", "Home", "End"].includes(event.key)) return;
            event.preventDefault();
            const items = [...event.currentTarget.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')];
            const index = items.findIndex((item) => item === document.activeElement);
            const next = event.key === "Home" ? 0 : event.key === "End" ? items.length - 1 : (index + (event.key === "ArrowUp" ? -1 : 1) + items.length) % items.length;
            items[next]?.focus();
          }}>{visibleDrawerTabs.slice(3).map((item) => <button type="button" role="menuitem" key={item.id} onClick={(event) => { selectDrawerTab(item.id); const details = event.currentTarget.closest("details"); details?.removeAttribute("open"); details?.querySelector("summary")?.focus(); }}>{item.label}</button>)}</div></details>}
          </div>
          <div role="tabpanel" className="resource-tabpanel" data-view={drawerTab} id="kubernetes-drawer-panel" aria-labelledby={`kubernetes-drawer-tab-${drawerTab}`}>
          {(detail.isPending || (workloadDetailEnabled && workloadDetail.isPending)) && <ResourcePreparing resource={selected} readingRelated={!detail.isPending} />}
          {detailGone && <p role="status" className="p-4 text-sm text-ink-300">This {selected.kind} no longer exists in the cluster. It may have been deleted or replaced.</p>}
          {detailUnavailable && <p role="status" className="p-4 text-sm text-ink-300">This {selected.kind} could not be read. It may have been deleted, or the connector may not read this resource type.</p>}
          {detailDenied && <p role="status" className="p-4 text-sm text-ink-300">This {selected.kind} can't be read with the current access to this cluster.</p>}
          {detail.isError && !detailMissing && <RetryableError error={detail.error} onRetry={() => detail.refetch()} retrying={detail.isRefetching} context="Couldn't load resource detail" />}
          {detail.data && detailResource && <>
            <div hidden={drawerTab !== "overview"} className="resource-overview space-y-4">
              <ResourceMetrics resource={detailResource} workload={workloadDetail.isError ? undefined : workloadDetail.data} liveSamples={liveMetrics} onCrash={openCrashLogs} />
              <ResourceFacts resource={detailResource} workload={workloadDetail.isError ? undefined : workloadDetail.data} onOpen={selectResource} />
            </div>
            {drawerTab === "events" && <ResourceEvents events={detail.data.events ?? []} />}
            {drawerTab === "yaml" && <ResourceYaml resource={detailResource} />}
            {drawerTab === "related" && <ResourceRelations resource={detailResource} related={detail.data.related_resources} onOpen={selectResource} />}
            {drawerTab === "timeline" && <ResourceTimeline resource={detailResource} onCrash={openCrashLogs} />}
          </>}
          {/* Logs read straight from the list row, so the tab paints without
              waiting for the describe call to finish. */}
          {!detailMissing && (canStreamLogs(selected) ? <div hidden={drawerTab !== "overview" && drawerTab !== "logs"} className="resource-log-slot" data-full={drawerTab === "logs"}><PodLogViewer key={`${cluster}:${selected.resource_id}/${selected.namespace}/${selected.name}/${selected.uid ?? ""}`} resource={logViewResource(selected, detailResource)} compact={drawerTab !== "logs"} onOpenFull={() => selectDrawerTab("logs")} previousRequest={previousLogRequest} resourcePending={detail.isLoading} /></div> : drawerTab === "logs" && <p className="text-xs text-ink-400">Live logs are available for Pods, Deployments and StatefulSets.</p>)}
          </div>
        </div>}
      </PeekPanel>
      {clusterQueriesEnabled && paletteOpen && <CommandPalette
        inputRef={paletteInputRef}
        query={paletteQuery}
        onQueryChange={setPaletteQuery}
        results={asArray(paletteResults.data?.items)}
        loading={paletteResults.isPending && debouncedPaletteQuery.length > 0}
        partial={Boolean(paletteResults.data?.truncated || paletteResults.data?.partial_failures?.length)}
        recent={recentResources}
        onRecent={(item) => setPaletteQuery(item.slice(item.lastIndexOf("/") + 1))}
        onSelectResource={selectResource}
        onSelectView={(next) => { selectView(next); setPaletteOpen(false); }}
        onClose={() => setPaletteOpen(false)}
      />}
    </main>
    </CrashLogNavigationContext.Provider>
    </KubernetesNamespaceAccessContext.Provider>
    </KubernetesFirstReadyContext.Provider>
  );
}

/**
 * The explorer's view tabs. On a narrow screen the rail scrolls sideways: the
 * active tab is kept in view and an edge that still hides tabs fades out, so a
 * label cut by the edge always reads as "more this way".
 */
function KubernetesViewTabs({ view, onSelect }: { view: KubernetesExplorerTab; onSelect: (next: KubernetesExplorerTab) => void }) {
  const rail = useScrollRail<HTMLElement>(view);
  const mask = scrollRailMask(rail.edges);
  const frame = useRef<HTMLDivElement>(null);
  // The tooltip of an icon-only tab sits under the frame, not inside the
  // scrolling rail, which would clip it; its right edge follows the tab.
  const [tip, setTip] = useState<{ id: KubernetesExplorerTab; right: number; hover: boolean; focus: boolean } | null>(null);
  const tipID = useId();
  const showTip = (id: KubernetesExplorerTab, target: HTMLElement, change: { hover?: boolean; focus?: boolean }) => {
    const right = Math.max(0, (frame.current?.getBoundingClientRect().right ?? 0) - target.getBoundingClientRect().right);
    setTip((current) => ({ id, right, hover: false, focus: false, ...(current?.id === id ? current : {}), ...change }));
  };
  const hideTip = (change: { hover?: boolean; focus?: boolean }) => setTip((current) => {
    if (!current) return null;
    const next = { ...current, ...change };
    return next.hover || next.focus ? next : null;
  });
  const tipTab = tip && kubernetesExplorerTabs.find((item) => item.id === tip.id);
  return <div ref={frame} className="relative min-w-0 rounded-card border border-ink-500/60 bg-surface shadow-card">
    <nav ref={rail.ref} role="tablist" aria-label="Kubernetes views" data-overflow-start={rail.edges.start || undefined} data-overflow-end={rail.edges.end || undefined} className="flex min-w-0 gap-1 overflow-x-auto p-1" style={mask ? { maskImage: mask, WebkitMaskImage: mask } : undefined} onKeyDown={(event) => {
      if (event.key === "Escape") { setTip(null); return; }
      if (event.key !== "ArrowRight" && event.key !== "ArrowLeft") return;
      event.preventDefault();
      const current = kubernetesExplorerTabs.findIndex((item) => item.id === view);
      const offset = event.key === "ArrowRight" ? 1 : -1;
      const next = kubernetesExplorerTabs[(current + offset + kubernetesExplorerTabs.length) % kubernetesExplorerTabs.length];
      onSelect(next.id);
      window.requestAnimationFrame(() => document.getElementById(`kubernetes-tab-${next.id}`)?.focus());
    }}>
      {kubernetesExplorerTabs.map((item) => {
        const TabIcon = explorerTabIcons[item.id];
        const active = view === item.id;
        const tone = active ? "bg-accent-subtle text-ink-50 shadow-card ring-1 ring-inset ring-accent/40" : "text-ink-300 hover:bg-ink-600/50 hover:text-ink-100";
        if (item.iconOnly) return (
          <button type="button" id={`kubernetes-tab-${item.id}`} role="tab" aria-controls="kubernetes-view-panel" aria-selected={active} aria-label={item.name ?? item.label} tabIndex={active ? 0 : -1} key={item.id}
            onClick={() => { hideTip({ focus: false }); onSelect(item.id); }}
            onMouseEnter={(event) => showTip(item.id, event.currentTarget, { hover: true })} onMouseLeave={() => hideTip({ hover: false })}
            onFocus={(event) => showTip(item.id, event.currentTarget, { focus: true })} onBlur={() => hideTip({ focus: false })}
            className={`group ml-auto inline-flex min-h-7 shrink-0 items-center justify-center rounded-control px-2.5 py-1.5 transition-colors duration-150 ${tone}`}>
            <TabIcon size={13} aria-hidden="true" className={active ? "text-link" : "text-ink-400 group-hover:text-ink-100 group-focus-visible:text-ink-100"} />
          </button>
        );
        return (
          <button type="button" id={`kubernetes-tab-${item.id}`} role="tab" aria-controls="kubernetes-view-panel" aria-selected={active} tabIndex={active ? 0 : -1} onClick={() => onSelect(item.id)} key={item.id} className={`inline-flex shrink-0 items-center gap-1.5 rounded-control px-3 py-1.5 text-xs font-medium transition-colors duration-150 ${tone}`}>
            <TabIcon size={13} aria-hidden="true" className={active ? "text-link" : "text-ink-400"} />
            {item.label}
          </button>
        );
      })}
    </nav>
    {tip && tipTab && <span id={tipID} role="tooltip" style={{ right: tip.right }} className="pointer-events-none absolute top-full z-20 mt-1.5 whitespace-nowrap rounded-control border border-ink-600 bg-surface-raised px-2 py-1 text-xs text-ink-200 shadow-overlay">{tipTab.label}</span>}
  </div>;
}

function CommandPalette({
  inputRef,
  query,
  onQueryChange,
  results,
  loading,
  recent,
  onRecent,
  onSelectResource,
  onSelectView,
  onClose,
}: {
  inputRef: Ref<HTMLInputElement>;
  query: string;
  onQueryChange: (value: string) => void;
  results: KubernetesResource[];
  loading: boolean;
  partial: boolean;
  recent: string[];
  onRecent: (value: string) => void;
  onSelectResource: (resource: KubernetesResource) => void;
  onSelectView: (tab: KubernetesExplorerTab) => void;
  onClose: () => void;
}) {
  const matchingTabs = kubernetesExplorerTabs.filter((tab) => tab.label.toLocaleLowerCase().includes(query.trim().toLocaleLowerCase()));
  return <div className="fixed inset-0 z-overlay flex items-start justify-center bg-black/60 px-3 pt-[10vh]" role="dialog" aria-modal="true" aria-label="Kubernetes command palette" onMouseDown={(event) => { if (event.target === event.currentTarget) onClose(); }}>
    <section className="card w-full max-w-2xl overflow-hidden shadow-overlay">
      <div className="flex items-center gap-3 border-b border-ink-700 px-4 py-3"><Search size={16} className="shrink-0 text-ink-400"/><input ref={inputRef} role="combobox" aria-label="Search Kubernetes resources and views" aria-expanded="true" aria-controls="kubernetes-palette-results" className="min-w-0 flex-1 bg-transparent text-sm text-ink-50 outline-none placeholder:text-ink-400" value={query} onChange={(event) => onQueryChange(event.target.value)} placeholder="Search resources or views"/><button type="button" className="btn-icon" aria-label="Close command palette" title="Close command palette" onClick={onClose}><X size={14}/></button></div>
      <div id="kubernetes-palette-results" role="listbox" className="max-h-[65vh] overflow-y-auto">
        {matchingTabs.length > 0 && <div className="border-b border-ink-700 p-2"><p className="px-2 py-1 text-2xs uppercase text-ink-400">Views</p>{matchingTabs.map((tab) => <button type="button" role="option" aria-selected="false" className="block w-full rounded-control px-3 py-2 text-left text-sm text-ink-200 hover:bg-ink-800" onClick={() => onSelectView(tab.id)} key={tab.id}>{tab.label}</button>)}</div>}
        {!query.trim() && recent.length > 0 && <div className="border-b border-ink-700 p-2"><p className="px-2 py-1 text-2xs uppercase text-ink-400">Recent resources</p>{recent.map((item) => <button type="button" role="option" aria-selected="false" className="block w-full truncate rounded-control px-3 py-2 text-left text-xs text-ink-200 hover:bg-ink-800" onClick={() => onRecent(item)} key={item}>{item}</button>)}</div>}
        {loading && <p role="status" className="p-4 text-xs text-ink-300">Searching resources.</p>}
        {results.map((resource) => <button type="button" role="option" aria-selected="false" className="flex w-full items-center justify-between gap-3 border-b border-ink-700 px-4 py-3 text-left hover:bg-ink-800" onClick={() => onSelectResource(resource)} key={`${resource.resource_id}:${resource.namespace}:${resource.name}`}><span className="min-w-0"><span className="block truncate text-sm text-ink-100">{resource.name}</span><span className="block truncate text-2xs text-ink-400">{resource.kind} {resource.namespace || "Cluster scope"}</span></span><span className="pill">Open</span></button>)}
        {query.trim() && !loading && results.length === 0 && <p role="status" className="p-4 text-xs text-ink-300">No matching resources found.</p>}
      </div>
      <p className="border-t border-ink-700 px-4 py-2 text-2xs text-ink-400">Searches resource names and labels.</p>
    </section>
  </div>;
}

  function SectionFrame({
  title,
  icon,
  trailing,
  children,
}: {
  title: string;
  icon: ReactNode;
  trailing?: ReactNode;
  children: ReactNode;
}) {
  return (
    <section className="rise-in card kubernetes-list-surface min-w-0 overflow-hidden" aria-label={title}>
      <header className="card-header min-w-0">
        <h2 className="card-title flex min-w-0 items-center gap-2">
          <span className="inline-flex size-7 shrink-0 items-center justify-center rounded-control bg-accent/10 text-link [&>svg]:size-3.5">
            {icon}
          </span>
          <span>{title}</span>
        </h2>
        {trailing}
      </header>
      {children}
    </section>
  );
}

function KindTabs({
  label,
  kinds,
  counts = {},
  selected,
  onSelect,
  allKnown = true,
}: {
  label: string;
  kinds: string[];
  counts?: Record<string, number>;
  selected: string;
  onSelect: (kind: string) => void;
  allKnown?: boolean;
}) {
  const options = ["All", ...kinds];
  return (
    <div className="border-b border-ink-700 px-3 py-2">
      <label className="block text-2xs text-ink-400 sm:hidden">
        {label}
        <select
          aria-label={label}
          className="input mt-1 w-full"
          value={selected}
          onChange={(event) => onSelect(event.target.value)}
        >
          {options.map((kind) => (
            <option value={kind} key={kind}>
              {kind}{counts[kind] === undefined ? "" : ` (${counts[kind]})`}
            </option>
          ))}
        </select>
      </label>
      <div
        role="tablist"
        aria-label={label}
        className="hidden flex-wrap gap-1 sm:flex"
      >
        {options.map((kind) => {
          const active = selected === kind;
          return (
            <button
              type="button"
              role="tab"
              aria-selected={active}
              className={`rounded-control px-3 py-1.5 text-xs font-medium ${active ? "bg-accent-subtle text-ink-50" : "text-ink-300 hover:bg-ink-800 hover:text-ink-100"}`}
              onClick={() => onSelect(kind)}
              key={kind}
            >
              {kind}
              {(kind === "All" ? allKnown && Object.keys(counts).length > 0 : counts[kind] !== undefined) && <span aria-hidden="true" className={`ml-1 tabular-nums ${active ? "text-ink-300" : "text-ink-400"}`}>{kind === "All" ? kinds.reduce((sum, item) => sum + (counts[item] ?? 0), 0) : counts[kind]}</span>}
            </button>
          );
        })}
      </div>
    </div>
  );
}

function categoryUnavailable(
  overview: {
    omitted_categories?: string[] | null;
    partial_failures?: Array<{ resource_id?: string }> | null;
  },
  resourceIDs: readonly string[],
): boolean {
  return (
    resourceIDs.some((resourceID) =>
      asArray(overview.omitted_categories).includes(resourceID),
    ) ||
    asArray(overview.partial_failures).some(
      (failure) =>
        failure.resource_id !== undefined &&
        resourceIDs.includes(failure.resource_id),
    )
  );
}

type CapacityMeterValue = {
  label: string;
  name: string;
  percent: number | null;
  missing: string;
};

function capacityPercent(
  value: string | undefined,
  allocatable: string | undefined,
): number | null {
  const amount = parseQuantity(value);
  const total = parseQuantity(allocatable);
  if (amount === null || amount < 0 || total === null || total <= 0) return null;
  const percent = (amount / total) * 100;
  return Number.isFinite(percent) ? percent : null;
}

const nodeAccessReason = "Needs node read access (list nodes)";

function capacityMeters(
  resource: "CPU" | "Memory",
  usage: string | undefined,
  requested: string | undefined,
  allocatable: string | undefined,
  allocatableReason?: string,
): CapacityMeterValue[] {
  const total = parseQuantity(allocatable);
  const allocatableMissing = total === null || total <= 0;
  const noAllocatable = allocatableReason ?? "Needs allocatable capacity";
  return [
    {
      label: "In use",
      name: `${resource} in use`,
      percent: capacityPercent(usage, allocatable),
      missing: allocatableMissing ? noAllocatable : "Needs usage metrics",
    },
    {
      label: "Reserved by requests",
      name: `${resource} reserved by requests`,
      percent: capacityPercent(requested, allocatable),
      missing: allocatableMissing ? noAllocatable : "Needs pod requests",
    },
  ];
}

function CapacityMeter({ meter }: { meter: CapacityMeterValue }) {
  const { percent } = meter;
  const shown = percent === null ? null : `${formatAmount(percent, percent < 10 ? 1 : 0)}% of allocatable`;
  const tone =
    percent === null
      ? ""
      : percent >= 90
        ? "bg-sev-critical-solid"
        : percent >= 70
          ? "bg-sev-warn-solid"
          : "bg-gradient-to-r from-accent to-link";
  return (
    <div className="min-w-0">
      <div className="flex items-baseline justify-between gap-3 text-2xs">
        <span className="text-ink-300">{meter.label}</span>
        <span className={percent === null ? "text-ink-400" : "font-semibold tabular-nums text-ink-100"}>
          {shown ?? meter.missing}
        </span>
      </div>
      {percent === null ? (
        <div aria-hidden="true" className="mt-1.5 h-2 rounded-full bg-ink-600/70 [background-image:repeating-linear-gradient(135deg,transparent_0_6px,rgb(var(--ink-500)/0.5)_6px_8px)]" />
      ) : (
        <div
          role="meter"
          aria-label={meter.name}
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={Math.min(100, Math.round(percent))}
          aria-valuetext={shown ?? undefined}
          className="mt-1.5 h-2 overflow-hidden rounded-full bg-ink-600"
        >
          <div
            className={`h-full rounded-full transition-[width] duration-700 ease-out ${tone}`}
            style={{ width: `${Math.min(100, Math.max(percent > 0 ? 2 : 0, percent))}%` }}
          />
        </div>
      )}
    </div>
  );
}

function ClusterHealthHeader({
  overview,
  broken,
  brokenLoading = false,
  countCapped,
  sync,
  onOpenIssues,
  readableNamespaces,
  issueWarnings,
}: {
  overview: {
    observed_at: string;
    nodes: number;
    ready_nodes: number;
    warnings: number;
    truncated: boolean;
    omitted_categories?: string[] | null;
    partial_failures?: Array<{ resource_id?: string; scope?: string; class: string }> | null;
  };
  onOpenIssues: () => void;
  broken?: number;
  /** The broken count has not been answered yet; a skeleton stands in for it. */
  brokenLoading?: boolean;
  countCapped?: boolean;
  sync?: { state: string; age_s: number; partial: boolean };
  /** Present for a namespace-only identity: the namespaces this overview covers. */
  readableNamespaces?: string[];
  /** Warning issues as the Issues view counts them; undefined while loading or unknown. */
  issueWarnings?: number;
}) {
  const namespaceOnly = readableNamespaces !== undefined;
  // A namespace-only identity cannot read cluster-scoped kinds by design, so
  // that gap alone does not mark the overview as partial.
  const partial = Boolean(failureWarnings(overview.partial_failures?.filter((failure) => !namespaceOnly || !["namespace_scope", "forbidden"].includes(failure.class))).length) || Boolean(sync?.partial);
  const syncLabel = sync?.state === "failed" || sync?.state === "degraded" ? syncFailureLabel(sync.state === "failed" ? "failed" : "degraded", { onScreen: true, time: syncDataTime(overview.observed_at, sync.age_s) }) : namespaceOnly ? namespaceAccessLabel(readableNamespaces) : !isZeroTime(overview.observed_at) ? `Updated ${Math.max(0, Math.round((Date.now() - Date.parse(overview.observed_at)) / 1000))} s ago` : "No data yet";
  const observed = Date.parse(overview.observed_at);
  return (
    <header className="relative grid grid-cols-[minmax(0,1fr)_auto] items-center gap-2 px-3 py-2 sm:flex sm:flex-wrap sm:justify-between sm:px-4 sm:py-3">
      <div className="flex min-w-0 items-center gap-3">
        <span className="hidden size-9 shrink-0 items-center justify-center rounded-card bg-accent/15 text-link ring-1 ring-inset ring-accent/30 sm:inline-flex">
          <ShipWheel size={18} aria-hidden="true" />
        </span>
        <div className="min-w-0">
          <h2 className="flex min-w-0 items-center gap-1 text-xs font-semibold text-ink-50 sm:gap-2 sm:text-sm">
            <span className="shrink-0">Cluster health</span>
            {/* One line at every width: a long state truncates, with the full
                words in its title, instead of wrapping and moving the cards. */}
            <span data-cluster-health-state title={syncLabel} className={`pill min-w-0 max-w-full ${!partial && sync?.state === "ready" ? "pill-good text-sev-ok-text" : "text-ink-200"}`}>
              <span className="truncate">{syncLabel}</span>
            </span>
          </h2>
          <p className="mt-0.5 text-2xs text-ink-300">
            {Number.isFinite(observed)
              ? isZeroTime(overview.observed_at) ? "No data yet" : `Updated ${datedClockTime(new Date(observed), Date.now(), { hourCycle: "h23" })}`
              : "Update time unknown"}
          </p>
        </div>
      </div>
      <div className="grid grid-cols-[auto_auto] items-center gap-x-2 gap-y-1 sm:flex sm:flex-wrap sm:gap-2">
      {/* A namespace-only identity has no cluster-wide count to call unknown:
          its count covers the namespaces it reads, or is left out. */}
      {/* Until the issue answer lands both chips are shimmering stand-ins of
          the same size, so nothing moves and nothing says "unknown" early. */}
      {broken === undefined && brokenLoading ? <>
        <span data-count-state="loading" className="pill sk"><span aria-hidden="true" className="invisible">00 broken</span><span className="sr-only">Broken: Loading</span></span>
        <span data-count-state="loading" className="pill sk col-start-1 row-start-2"><span aria-hidden="true" className="invisible">00 warnings</span><span className="sr-only">Warnings: Loading</span></span>
      </> : <>
        {(broken !== undefined || !namespaceOnly) && <button type="button" className={`pill ${broken ? `pill-bad ${criticalPillText}` : ""}`} onClick={onOpenIssues}>{broken === undefined ? "Broken unknown" : `${overviewCount(broken, countCapped)} broken`}</button>}
        {issueWarnings !== undefined ? <button type="button" data-warnings-chip className={`pill col-start-1 row-start-2 ${issueWarnings > 0 ? `pill-warn ${warningPillText}` : ""}`} onClick={onOpenIssues}>{issueWarnings.toLocaleString("en-US")} {issueWarnings === 1 ? "warning" : "warnings"}</button>
          : !namespaceOnly && <button type="button" data-warnings-chip className="pill col-start-1 row-start-2" onClick={onOpenIssues}>Warnings unknown</button>}
      </>}
      <button type="button" className="col-start-2 row-span-2 row-start-1 inline-flex size-8 items-center justify-center rounded-control hover:bg-ink-600 focus-visible:outline focus-visible:outline-2 focus-visible:outline-link sm:btn sm:w-auto" aria-label="Review issues" title="Review issues" onClick={onOpenIssues}>
        <AlertTriangle size={13} aria-hidden="true" className={issueWarnings || broken ? "text-sev-warning" : "text-ink-400"} />
        <span className="hidden sm:inline">Review issues</span>
        <ChevronRight size={13} aria-hidden="true" className="hidden sm:block" />
      </button>
      </div>
    </header>
  );
}

function CapacityPanel({
  icon: Icon,
  title,
  values,
  meters,
  formatter,
  unavailable,
}: {
  icon: typeof Cpu;
  title: string;
  values: Array<[string, string | undefined]>;
  meters: CapacityMeterValue[];
  formatter: (value: string | undefined) => string;
  unavailable?: Record<string, string>;
}) {
  return (
    <section className="rise-in card relative overflow-hidden transition-colors duration-200 hover:border-ink-400/60">
      <span aria-hidden="true" className="pointer-events-none absolute inset-x-0 top-0 h-0.5 bg-gradient-to-r from-accent-bright/80 to-transparent" />
      <header className="card-header">
        <h2 className="card-title flex items-center gap-2">
          <span className="inline-flex size-7 items-center justify-center rounded-control bg-accent/10 text-link">
            <Icon size={14} aria-hidden="true" />
          </span>
          {title}
        </h2>
      </header>
      <div className="space-y-3 border-b border-ink-500/40 px-4 py-3.5">
        {meters.map((meter) => (
          <CapacityMeter meter={meter} key={meter.label} />
        ))}
      </div>
      <dl className="grid grid-cols-2 divide-x divide-y divide-ink-700 sm:grid-cols-4 sm:divide-y-0">
        {values.map(([label, value]) => {
          const formatted = value === undefined && unavailable?.[label] ? unavailable[label] : formatter(value);
          const missing = formatted === "Unavailable" || formatted === unavailable?.[label];
          return (
            <div className="min-w-0 p-3" key={label}>
              <dt className="text-2xs uppercase tracking-wider text-ink-300">{label}</dt>
              <dd
                className={`mt-1 truncate text-sm font-semibold tabular-nums ${missing ? "text-ink-300" : "text-ink-100"}`}
                title={formatted}
              >
                {formatted}
              </dd>
            </div>
          );
        })}
      </dl>
    </section>
  );
}

// The drawer's own waiting state: it names what is being read from the list row
// instead of showing a bare skeleton, and only appears once the read has taken
// long enough to be worth reporting.
function ResourcePreparing({ resource, readingRelated }: { resource: KubernetesResource; readingRelated: boolean }) {
  const [visible, setVisible] = useState(false);
  const [seconds, setSeconds] = useState(0);
  useEffect(() => {
    const reveal = setTimeout(() => setVisible(true), 300);
    const tick = setInterval(() => setSeconds((value) => value + 1), 1000);
    return () => { clearTimeout(reveal); clearInterval(tick); };
  }, []);
  if (!visible) return null;
  const step = readingRelated ? "Reading related resources" : "Reading resource";
  return (
    <section data-resource-preparing aria-label={`Preparing ${resource.kind} ${resource.name}`} className="card p-4">
      <div className="flex min-w-0 items-center gap-3">
        <Loader2 size={16} aria-hidden="true" className="shrink-0 animate-spin text-link motion-reduce:animate-none" />
        <div className="min-w-0">
          <p className="truncate text-sm font-medium text-ink-100" title={resource.name}>{resource.name}</p>
          <p className="truncate text-2xs text-ink-400">{resource.kind}{resource.namespace ? ` in ${resource.namespace}` : ""}</p>
        </div>
      </div>
      <p role="status" className="mt-3 flex flex-wrap items-center gap-x-2 text-xs text-ink-300">
        <span>{step}</span>
        {seconds >= 2 && <span className="tabular-nums text-ink-400">{seconds}s</span>}
      </p>
    </section>
  );
}

function ResourceRow({
  item,
  selected,
  onSelect,
  onLogs,
}: {
  item: KubernetesResource;
  selected: boolean;
  onSelect: () => void;
  onLogs?: (resource: KubernetesResource, tab: "logs") => void;
}) {
  const condition = asArray(item.conditions).find(
    (entry) => entry.type === "Ready" || entry.status === "False",
  );
  const unhealthy = condition?.status === "False";
  const status = workloadStatus(item);
  const namespace = item.namespace || "cluster scope";
  return (
    <div role="listitem" className="kubernetes-workload-shell min-w-0 items-center">
      <button
        type="button"
        onClick={onSelect}
        // The name repeats the visible cells in reading order, so speech input
        // can say what the row shows. The spaces between cells keep their text
        // apart in the button's text (grid ignores them for layout).
        aria-label={`${item.name}, ${namespace}, ${item.kind}, ${status}`}
        className={`kubernetes-list-row kubernetes-list-row--workload w-full min-w-0 flex-1 px-4 py-3 text-left hover:bg-ink-800/60 ${selected ? "bg-ink-800" : ""}`}
      >
        <div className="min-w-0">
          <span className="block truncate text-sm font-medium text-ink-50">
            {item.name}
          </span>{" "}
          <p className="kubernetes-list-inline-meta mt-1 truncate text-2xs text-ink-400">
            {namespace}
          </p>
        </div>{" "}
        <span className="kubernetes-list-namespace truncate text-xs text-ink-300">
          {namespace}
        </span>{" "}
        <span className="pill w-fit">{item.kind}</span>{" "}
        <span
          className={`kubernetes-list-status flex min-w-0 items-center gap-1.5 text-xs ${unhealthy ? "text-sev-warning" : "text-ink-300"}`}
        >
          {unhealthy && (
            <AlertTriangle size={13} className="shrink-0" aria-hidden="true" />
          )}
          <span className="truncate">{status}</span>
        </span>
        <ChevronRight
          size={14}
          className="kubernetes-list-chevron text-ink-500"
          aria-hidden="true"
        />
      </button>
      <div className="flex min-w-0 justify-center">{onLogs && <ResourceLogsButton resource={item} onSelect={onLogs} />}</div>
    </div>
  );
}

function workloadStatus(item: KubernetesResource): string {
  const ready = asArray(item.conditions).find(
    (entry) => entry.type === "Ready",
  );
  if (ready)
    return ready.status === "True" ? "Ready" : ready.reason || "Not ready";
  const failed = asArray(item.conditions).find(
    (entry) => entry.status === "False",
  );
  if (failed) return failed.reason || `Not ${readableLabel(failed.type)}`;
  const summary = item.summary ?? {};
  if (typeof summary.phase === "string" && summary.phase) return summary.phase;
  const count = (...keys: string[]) => {
    for (const key of keys) {
      const value = Number(summary[key]);
      if (summary[key] !== undefined && summary[key] !== "" && Number.isFinite(value)) return value;
    }
    return null;
  };
  const readyCount = count("ready_replicas", "readyReplicas", "numberReady");
  const desiredCount = count("desired_replicas", "replicas", "desiredNumberScheduled");
  if (readyCount !== null && desiredCount !== null)
    return `${readyCount}/${desiredCount} ready`;
  return "Unknown";
}

function EmptyState({
  icon,
  children,
}: {
  icon?: ReactNode;
  children: ReactNode;
}) {
  return (
    <div className="flex min-h-28 flex-col items-center justify-center gap-2 p-5 text-center text-sm text-ink-400">
      {icon}
      {children}
    </div>
  );
}

function NodeRow({
  node,
  onSelect,
}: {
  node: KubernetesResource;
  onSelect: () => void;
}) {
  const summary = node.summary ?? {};
  const ready = asArray(node.conditions).find(
    (condition) => condition.type === "Ready",
  );
  const status =
    ready?.status === "True" ? "Ready" : ready?.reason || "Not ready";
  return (
    <div role="listitem">
      <button
        type="button"
        aria-label={`View pods on ${node.name}`}
        onClick={onSelect}
        className="kubernetes-list-row kubernetes-list-row--nodes w-full min-w-0 px-4 py-3 text-left hover:bg-ink-800/60"
      >
        <span
          className="truncate text-sm font-medium text-ink-50"
          title={node.name}
        >
          {node.name}
        </span>
        <span
          className={
            ready?.status === "True"
              ? "text-xs text-sev-ok"
              : "text-xs text-sev-warning"
          }
        >
          {status}
        </span>
        <span className="kubernetes-list-metric truncate text-xs text-ink-300">
          {formatCPU(
            typeof summary.allocatable_cpu === "string"
              ? summary.allocatable_cpu
              : undefined,
          )}
        </span>
        <span className="kubernetes-list-metric truncate text-xs text-ink-300">
          {formatMemory(
            typeof summary.allocatable_memory === "string"
              ? summary.allocatable_memory
              : undefined,
          )}
        </span>
        <ChevronRight size={14} className="kubernetes-list-chevron text-ink-500" aria-hidden="true" />
      </button>
    </div>
  );
}

function NodePods({
  node,
  isPending,
  isError,
  listChanged,
  partialFailures,
  items,
  pagination,
  next,
  total,
  limit,
  onClose,
  onLogs,
}: {
  node: KubernetesResource;
  isPending: boolean;
  isError: boolean;
  /** Set when a refresh found the list changed; goes back to page 1. */
  listChanged?: () => void;
  truncated: boolean;
  partialFailures?: Array<{ resource_id?: string; class: string }> | null;
  items: KubernetesResource[];
  pagination: CursorPaginationState;
  next?: string;
  total?: number;
  limit?: number;
  onClose: () => void;
  onLogs: (resource: KubernetesResource, tab: "logs") => void;
}) {
  return (
    <div className="min-w-0">
      <div className="flex min-w-0 items-center justify-between gap-3 border-b border-ink-700 px-4 py-3">
        <div className="min-w-0">
          <p
            className="truncate text-sm font-medium text-ink-100"
            title={node.name}
          >
            {node.name}
          </p>
          <p className="text-2xs text-ink-400">
            Scheduled pods across all namespaces
          </p>
        </div>
        <button type="button" className="btn shrink-0" onClick={onClose}>
          All nodes
        </button>
      </div>
      {isPending && (
        <div className="p-4">
          <SkCard lines={3} />
        </div>
      )}
      {isError && (
        <p role="status" className="p-4 text-sm text-sev-warning">
          Could not load the Pods on this Node.
        </p>
      )}
      {listChanged && <ListChangedNotice onBack={listChanged} />}
      {!isPending && !isError && (
        <>
          <div
            role="list"
            aria-label={`Pods on ${node.name}`}
            className="max-h-[min(45vh,32rem)] divide-y divide-ink-700 overflow-y-auto"
          >
            {items.map((pod) => (
              <NodePodRow
                pod={pod}
                key={`${pod.namespace ?? ""}:${pod.name}`}
                onLogs={onLogs}
              />
            ))}
          </div>
          {items.length === 0 && (
            <EmptyState>No pods are scheduled to this node.</EmptyState>
          )}
          <CursorPagination state={pagination} next={next} total={total} limit={limit} count={items.length} />
        </>
      )}
      <PartialFailuresDisclosure failures={asArray(partialFailures)} />
    </div>
  );
}

function NodePodRow({ pod, onLogs }: { pod: KubernetesResource; onLogs: (resource: KubernetesResource, tab: "logs") => void }) {
  const summary = pod.summary ?? {};
  const phase =
    typeof summary.phase === "string" ? summary.phase : workloadStatus(pod);
  const restarts =
    typeof summary.restart_count === "number"
      ? summary.restart_count
      : "Unavailable";
  return (
    <div
      role="listitem"
      className="flex min-w-0 items-center"
    >
      <div className="kubernetes-list-row kubernetes-list-row--pods min-w-0 flex-1 px-4 py-3 text-xs">
        <span
          className="truncate text-ink-300"
          title={pod.namespace || "cluster scope"}
        >
          {pod.namespace || "cluster scope"}
        </span>
        <span className="truncate font-medium text-ink-100" title={pod.name}>
          {pod.name}
        </span>
        <span className="text-ink-300">{phase}</span>
        <span className="text-right tabular-nums text-ink-300">{restarts}</span>
      </div>
      <div className="px-2"><ResourceLogsButton resource={pod} onSelect={onLogs} /></div>
    </div>
  );
}

type Workload = Awaited<ReturnType<typeof api.kubernetesWorkload>>;
type LiveMetricSample = {
  observedAt: number;
  cpu: number | null;
  memory: number | null;
};
type UsagePodSample = {
  namespace?: string;
  name: string;
  cpu?: string;
  memory?: string;
};
type UsageSnapshot = {
  key: string;
  observedAt: number;
  pods: UsagePodSample[];
};

function workloadMetricSamples(
  snapshots: UsageSnapshot[],
  workload: Workload,
  selected: KubernetesResource | null,
  now: number,
): LiveMetricSample[] {
  const podNames = new Set(asArray(workload.pods).map((pod) => pod.name));
  if (selected?.kind === "Pod") podNames.add(selected.name);
  if (podNames.size === 0) return [];
  return snapshots
    .filter(
      (snapshot) =>
        snapshot.observedAt >= now - usageWindowMilliseconds &&
        snapshot.observedAt <= now,
    )
    .flatMap((snapshot) => {
      let cpu = 0;
      let memory = 0;
      let cpuSamples = 0;
      let memorySamples = 0;
      const matchedPodNames = new Set<string>();
      for (const pod of snapshot.pods) {
        if (
          !podNames.has(pod.name) ||
          (workload.namespace ?? "") !== (pod.namespace ?? "")
        )
          continue;
        matchedPodNames.add(pod.name);
        const podCPU = parseQuantity(pod.cpu);
        const podMemory = parseQuantity(pod.memory);
        if (podCPU !== null) {
          cpu += podCPU;
          cpuSamples++;
        }
        if (podMemory !== null) {
          memory += podMemory;
          memorySamples++;
        }
      }
      if (matchedPodNames.size !== podNames.size) return [];
      const sample = {
        observedAt: snapshot.observedAt,
        cpu: cpuSamples === podNames.size ? cpu : null,
        memory: memorySamples === podNames.size ? memory : null,
      };
      return sample.cpu !== null || sample.memory !== null ? [sample] : [];
    });
}
