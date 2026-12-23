import type { KubernetesLearningCluster, KubernetesLearningFindingValue, KubernetesLearningLane, KubernetesLearningStatus, KubernetesLearningWarning } from "./api";

/** The guide for running the learning worker and tuning anomaly detection. */
export const kubernetesAnomalyGuideUrl = "https://docs.versusincident.com/#/agent/kubernetes/agent-learning";

/** How often the status is read again while the Agent tab is on screen. */
export const kubernetesLearningStatusPollMs = 30_000;

/** The chart value that runs the learning worker. */
export const learningWorkerChartValue = "learningWorker.enabled";

export type LearningHeadlineKind = "needs_enterprise" | "needs_postgres" | "off" | "not_running" | "no_owner" | "owner_unknown" | "stale" | "running";

export interface LearningHeadline {
  kind: LearningHeadlineKind;
  title: string;
  detail?: string;
  /** The cluster's record, shown as live only when kind is "running". */
  entry?: KubernetesLearningCluster;
}

/**
 * The record for this cluster. A single-cluster deployment does not name its
 * cluster, so its only record is the one.
 */
export function learningClusterEntry(status: KubernetesLearningStatus, cluster?: string): KubernetesLearningCluster | undefined {
  const clusters = status.clusters ?? [];
  if (cluster) return clusters.find((entry) => entry.cluster === cluster);
  return clusters.length === 1 ? clusters[0] : undefined;
}

/**
 * The one status line for a cluster. A stale record is never read as live:
 * the server marks it stale from the database clock, and its lanes are then
 * withheld.
 */
export function learningHeadline(status: KubernetesLearningStatus, anyLaneOn: boolean, cluster?: string): LearningHeadline {
  const reason = status.reason || undefined;
  if (status.state === "needs_enterprise") return { kind: "needs_enterprise", title: "Needs Enterprise", detail: reason };
  if (status.state === "needs_postgres") return { kind: "needs_postgres", title: "Needs Postgres main storage", detail: reason };
  if (!anyLaneOn) return { kind: "off", title: "Anomaly detection is off" };
  if (status.state === "not_running") return { kind: "not_running", title: "Learning worker is not running", detail: reason };
  const entry = learningClusterEntry(status, cluster);
  if (entry?.stale) return { kind: "stale", title: "Status is stale" };
  if (entry?.owner === null) return { kind: "owner_unknown", title: "Owner unknown", detail: reason };
  if (!entry || !entry.owner) return { kind: "no_owner", title: "No worker owns this cluster", detail: reason };
  return { kind: "running", title: "Running", entry };
}

/** A label from a code map, read from the map's own keys only, so "constructor" or "__proto__" is not a known code. */
export function ownLabel(labels: Readonly<Record<string, string>>, code: string): string | undefined {
  return Object.hasOwn(labels, code) ? labels[code] : undefined;
}

const laneNames: Record<string, string> = { logs: "Logs", metrics: "Metrics", traces: "Traces", events: "Events" };
const laneStates: Record<string, string> = {
  learning: "Learning", detecting: "Detecting", off: "Off", paused: "Paused", starting: "Starting", unavailable: "Unavailable",
  "waiting for inventory": "Waiting for inventory", "waiting for the first read": "Waiting for first read",
  "map stale": "Inventory stale", "inputs not available in this version": "Not in this version",
};

export function laneName(lane: string): string {
  return ownLabel(laneNames, lane) ?? lane;
}

export function laneState(lane: KubernetesLearningLane): string {
  if (lane.paused) return "Paused";
  return ownLabel(laneStates, lane.state) ?? lane.state;
}

const unlinkedTraceBackend = /^tracing backend (.+) found in (\S+): link it as a trace data source$/;
const noTraceSource = "no trace data source is linked to this cluster: link one with kubernetes_cluster";

/** Why a lane is paused, as what to do when that is known; any other reason keeps the server's words. */
export function pausedReason(reason: string): string {
  const backend = unlinkedTraceBackend.exec(reason);
  if (backend) return `Link ${backend[1]} in ${backend[2]} as a trace data source`;
  if (reason === noTraceSource) return "Link a trace data source to this cluster with kubernetes_cluster";
  return reason;
}

const shadowReasons: Record<string, string> = {
  agent_mode: "Agent in shadow mode",
  layer_in_shadow: "Layer in shadow",
  first_grace: "First grace",
  covered_by_data_source: "Covered by a data source",
  notify_pending: "Waiting to notify",
  other: "Other reason",
};

/** Why a finding stayed shadow, in words; a code the UI does not know reads as "Other reason", never as the raw code. */
export function shadowReason(reason: string): string {
  return ownLabel(shadowReasons, reason) ?? shadowReasons.other;
}

const subjectKinds: Record<string, string> = {
  pod: "Pod", rollout: "Rollout", workload: "Workload", deployment: "Deployment", statefulset: "StatefulSet", daemonset: "DaemonSet",
  replicaset: "ReplicaSet", job: "Job", cronjob: "CronJob", node: "Node", namespace: "Namespace", service: "Service", container: "Container", cluster: "Cluster",
};

/** A subject kind as the rest of the UI writes it: "pod" is "Pod", "statefulset" is "StatefulSet". */
export function subjectKindLabel(kind: string): string {
  const known = ownLabel(subjectKinds, kind.toLowerCase());
  if (known) return known;
  return kind ? kind[0].toUpperCase() + kind.slice(1) : kind;
}

/**
 * The name a findings row shows. A rollout's subject carries its revision
 * hash, so the row shows the finding's workload ("namespace/name") when it
 * has one; every other kind names its own subject, a Pod by its Pod name.
 */
export function findingWorkloadLabel(finding: { subject_kind: string; subject: string; workload?: string | null }): string {
  if (finding.subject_kind.toLowerCase() === "rollout" && typeof finding.workload === "string" && finding.workload.trim()) return finding.workload;
  return finding.subject;
}

/**
 * A findings tab's count: the number listed, with "+" when more pages are
 * left to read. Undefined when the list is not known, so no number shows
 * rather than a 0 that was never read.
 */
export function findingsCountText(items: readonly unknown[] | undefined, hasMore: boolean): string | undefined {
  if (!items) return undefined;
  return hasMore ? `${items.length}+` : String(items.length);
}

const layerNames: Record<string, string> = { sibling: "Sibling", version: "Version", baseline: "Baseline", trend: "Trend", grouping: "Grouping", events: "Events", logs: "Logs", traces: "Traces" };

export function layerName(layer: string): string {
  return ownLabel(layerNames, layer) ?? layer;
}

const findingNumberFormat = new Intl.NumberFormat("en-US", { maximumSignificantDigits: 6 });

/** A finding's number without float noise: 217.10000000000002 is "217.1". */
export function findingNumber(value: number): string {
  return Number.isFinite(value) ? findingNumberFormat.format(value) : "Unknown";
}

/**
 * One value of a finding in words:
 * "cpu 217 m against 10.9 m, median of the other Pods, 19.9×".
 */
export function findingValueText(value: KubernetesLearningFindingValue): string {
  const unit = value.unit ? ` ${value.unit}` : "";
  let text = `${value.name} ${typeof value.value === "number" ? findingNumber(value.value) : "Unknown"}${unit}`;
  if (typeof value.against === "number") {
    text += ` against ${findingNumber(value.against)}${unit}`;
    if (value.against_what) text += `, ${value.against_what}`;
  }
  if (typeof value.ratio === "number") text += `, ${findingNumber(value.ratio)}×`;
  return text;
}

export function deliveryLabel(delivery: string): string {
  if (delivery === "notified") return "Notified";
  if (delivery === "shadow") return "Shadow";
  return delivery;
}

/**
 * A copyable `anomaly_detection` block for connectors.yaml: under the named
 * cluster when the deployment has several, at the connector level otherwise.
 */
export function anomalySettingsExample(cluster?: string): string {
  const block = ["anomaly_detection:", "  first_grace: 24h", "  alert_layers: []"];
  if (!cluster) return ["connectors:", "  kubernetes:", ...block.map((line) => `    ${line}`)].join("\n");
  return ["connectors:", "  kubernetes:", "    clusters:", `      - cluster_id: ${cluster}`, ...block.map((line) => `        ${line}`)].join("\n");
}

/** Lane order on the learning card; lanes the UI does not know follow by name. */
export const laneOrder = ["logs", "events", "metrics", "traces"] as const;

/**
 * Warnings as {lane, text}. An empty lane and a lane the UI does not know
 * both belong to no lane, so they still list, under the general heading.
 */
export function learningWarnings(warnings: ReadonlyArray<KubernetesLearningWarning> | null | undefined): Array<{ lane: string; text: string }> {
  if (!Array.isArray(warnings)) return [];
  return warnings.flatMap((warning) => {
    if (!warning || typeof warning.text !== "string" || !warning.text) return [];
    const lane = typeof warning.lane === "string" && (laneOrder as readonly string[]).includes(warning.lane) ? warning.lane : "";
    return [{ lane, text: warning.text }];
  });
}

const layerStateNames: Record<string, string> = {
  learning: "Learning", learned: "Learned", too_few_replicas: "Too few replicas", not_comparable: "Not comparable",
  watching_rollout: "Watching rollout", no_rollout: "No rollout", unknown: "Unknown",
};

/** A layer state in words; a state outside the closed set reads as Unknown. */
export function layerStateLabel(state: string | null | undefined): string {
  return (state && ownLabel(layerStateNames, state)) || "Unknown";
}

/** The pill tone of a layer state. */
export function layerStateTone(state: string | null | undefined): string {
  if (state === "learned") return "pill-good";
  if (state === "learning") return "pill-accent";
  if (state === "watching_rollout") return "pill-warn";
  return "";
}

/** The three layers a workload is judged by, in tile order. */
export const learningLayers = ["baseline", "sibling", "version"] as const;

const unitWords: Record<string, string> = { m: "millicores", cores: "cores", MiB: "MiB", pods: "Pods" };

/** A unit in words for a scale title: "m" is "millicores". */
export function unitWord(unit: string): string {
  return ownLabel(unitWords, unit) ?? unit;
}

/** A number with its unit: "217m", "0.42 cores", "612 MiB", "4". Millicores join the number; no unit adds none. */
export function amountText(value: number | null | undefined, unit: string): string {
  if (typeof value !== "number" || !Number.isFinite(value)) return "Unknown";
  const number = findingNumber(value);
  if (!unit) return number;
  return unit === "m" ? `${number}m` : `${number} ${unit}`;
}

/** A ratio as "3.8×"; undefined when there is none. */
export function ratioText(ratio: number | null | undefined): string | undefined {
  return typeof ratio === "number" && Number.isFinite(ratio) ? `${findingNumber(ratio)}×` : undefined;
}

/** The new Pod counts of a rollout; null is a count the server did not send. */
export interface RolloutPods { ready: number | null; wanted: number | null; notScheduled: number | null }

function podCount(values: KubernetesLearningFindingValue[], name: string): number | null {
  const found = values.find((value) => value?.unit === "pods" && value.name === name);
  return typeof found?.value === "number" && Number.isFinite(found.value) ? found.value : null;
}

/**
 * The new Pod counts of a rollout finding, read by name. A StatefulSet or
 * DaemonSet rollout has no wanted count, so each count the server leaves out
 * stays unknown rather than zero; with no count at all there is nothing to draw.
 */
export function rolloutPods(values: KubernetesLearningFindingValue[] | null | undefined): RolloutPods | undefined {
  if (!Array.isArray(values)) return undefined;
  const pods = { ready: podCount(values, "new_pods_ready"), wanted: podCount(values, "new_pods_wanted"), notScheduled: podCount(values, "new_pods_not_scheduled") };
  return pods.ready === null && pods.wanted === null && pods.notScheduled === null ? undefined : pods;
}

/** New Pods known not to be Ready: wanted less Ready, or the not-scheduled ones when either is unknown. */
export function notReadyPods(pods: RolloutPods): number {
  if (pods.ready !== null && pods.wanted !== null) return Math.max(0, pods.wanted - pods.ready);
  return pods.notScheduled ?? 0;
}

/** "Pod" for one, "Pods" otherwise. */
export function podNoun(count: number): string {
  return count === 1 ? "Pod" : "Pods";
}

/** The values a finding shows as measured numbers, without the rollout's Pod counts. */
export function measuredValues(values: KubernetesLearningFindingValue[] | null | undefined): KubernetesLearningFindingValue[] {
  if (!Array.isArray(values)) return [];
  return values.filter((value) => value && typeof value === "object" && typeof value.name === "string" && value.unit !== "pods");
}

/** The top of a bar scale: a round number a little above the largest value. */
export function scaleMax(largest: number): number {
  if (!Number.isFinite(largest) || largest <= 0) return 1;
  const target = largest * 1.15;
  const power = 10 ** Math.floor(Math.log10(target));
  for (const step of [1, 2, 2.5, 5, 10]) if (step * power >= target) return step * power;
  return 10 * power;
}

const months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

function validDate(iso: string | null | undefined): Date | undefined {
  if (!iso) return undefined;
  const date = new Date(iso);
  return Number.isNaN(date.getTime()) ? undefined : date;
}

/** "17:54" in UTC. */
export function utcClock(iso: string | null | undefined): string | undefined {
  return validDate(iso)?.toISOString().slice(11, 16);
}

/** "Dec 19" in UTC. */
export function utcDay(iso: string | null | undefined): string | undefined {
  const date = validDate(iso);
  return date ? `${months[date.getUTCMonth()]} ${date.getUTCDate()}` : undefined;
}

/** "17:54 UTC" on the day of `now`, "Dec 17 17:54 UTC" on any other day. */
export function seenText(iso: string | null | undefined, now: number): string {
  const date = validDate(iso);
  if (!date) return "Unknown";
  const sameDay = new Date(now).toISOString().slice(0, 10) === date.toISOString().slice(0, 10);
  return `${sameDay ? "" : `${utcDay(iso)} `}${utcClock(iso)} UTC`;
}

/** Milliseconds of an ISO time, or undefined. */
export function timeMs(iso: string | null | undefined): number | undefined {
  return validDate(iso)?.getTime();
}

/** Whether a time is known and after `now`. */
export function isFuture(iso: string | null | undefined, now: number): boolean {
  const ms = timeMs(iso);
  return ms !== undefined && ms > now;
}
