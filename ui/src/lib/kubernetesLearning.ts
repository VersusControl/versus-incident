import type { KubernetesLearningCluster, KubernetesLearningFindingValue, KubernetesLearningLane, KubernetesLearningSetting, KubernetesLearningStatus, KubernetesLearningWarning } from "./api";
import { codeText, isBareCode, readableLabel, sentenceFor, serverText } from "./plainText";

/** The guide for running the learning worker and tuning anomaly detection. */
export const kubernetesAnomalyGuideUrl = "https://docs.versusincident.com/#/agent/kubernetes/agent-learning";
/** The guide section on how to turn on alerts for findings. */
export const kubernetesFindingAlertsUrl = `${kubernetesAnomalyGuideUrl}?id=to-start-alerting`;

/** How often the status is read again while the Agent tab is on screen. */
export const kubernetesLearningStatusPollMs = 30_000;

export type LearningHeadlineKind = "needs_enterprise" | "needs_postgres" | "off" | "not_running" | "no_owner" | "owner_unknown" | "stale" | "starting" | "not_learning" | "running";

export interface LearningHeadline {
  kind: LearningHeadlineKind;
  title: string;
  detail?: string;
  /** The cluster's record, shown only when kind is "running", "starting" or "not_learning". */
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
  const reason = serverText(status.reason, "") || undefined;
  if (status.state === "needs_enterprise") return { kind: "needs_enterprise", title: "Needs Enterprise", detail: reason };
  if (status.state === "needs_postgres") return { kind: "needs_postgres", title: "Needs a Postgres database", detail: reason };
  if (!anyLaneOn) return { kind: "off", title: "Anomaly detection is off" };
  if (status.state === "not_running") return { kind: "not_running", title: "Learning is not running", detail: reason };
  const entry = learningClusterEntry(status, cluster);
  if (entry?.stale) return { kind: "stale", title: "Status is out of date" };
  if (entry?.owner === null) return { kind: "owner_unknown", title: "Status unknown", detail: reason };
  if (!entry || !entry.owner) return { kind: "no_owner", title: "Waiting for a learning worker", detail: reason };
  if (status.state === "not_learning") {
    if (stillStarting(status, entry)) return { kind: "starting", title: "Starting", entry };
    return { kind: "not_learning", title: "Not learning", detail: reason, entry };
  }
  return { kind: "running", title: "Running", entry };
}

const startingStates: ReadonlySet<string> = new Set(["starting", "waiting for the first read", "waiting for inventory"]);

/**
 * Whether a cluster that learns nothing is only starting: every kind of
 * learning waits for its first data. A cluster that stopped on an error can
 * report the same states, and then its reason is one of the warnings.
 */
function stillStarting(status: KubernetesLearningStatus, entry: KubernetesLearningCluster): boolean {
  const lanes = entry.lanes ?? [];
  return lanes.length > 0 && lanes.every((lane) => !lane.paused && startingStates.has(lane.state))
    && !(status.reason && learningWarnings(status.warnings).some((warning) => warning.text === serverText(status.reason)));
}

/** A label from a code map, read from the map's own keys only, so "constructor" or "__proto__" is not a known code. */
export function ownLabel(labels: Readonly<Record<string, string>>, code: string): string | undefined {
  return Object.hasOwn(labels, code) ? labels[code] : undefined;
}

const laneNames: Record<string, string> = { logs: "Logs", metrics: "Metrics", traces: "Traces", events: "Events" };
const laneStates: Record<string, string> = {
  learning: "Learning", detecting: "Detecting", off: "Off", paused: "Paused", starting: "Starting", unavailable: "Unavailable",
  "waiting for inventory": "Waiting for workloads", "waiting for the first read": "Waiting for first read",
  "map stale": "Out of date", "inputs not available in this version": "Versions differ",
};

export function laneName(lane: string): string {
  return ownLabel(laneNames, lane) ?? readableLabel(lane);
}

export function laneState(lane: KubernetesLearningLane): string {
  if (lane.paused) return "Paused";
  return ownLabel(laneStates, lane.state) ?? readableLabel(lane.state);
}

/** Why a kind of learning is in its state, as the worker's own sentence; undefined when it gives none. */
export function laneReason(lane: KubernetesLearningLane): string | undefined {
  return serverText(lane.reason, lane.reason && lane.paused ? "Learning is paused. Check the Versus server log for the cause." : "") || undefined;
}

/** The layers whose alerts a setting turns on, by the value written in the config file. */
const alertLayerValues: readonly string[] = ["sibling", "version", "baseline", "trend"];

/** Why a finding sent no alert, naming the layer whose alerts are off as its tile does; a code or layer the UI does not know gets the general sentence, never the raw code. */
export function noAlertReason(reason: string, layer?: string): string {
  if (reason === "layer_in_shadow" && layer && alertLayerValues.includes(layer)) return `Alerts are off for findings from ${layerName(layer)}.`;
  return sentenceFor("listedOnly", reason, codeText.listedOnly.other);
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

/** What a workload is compared with. */
const layerNames: Record<string, string> = { baseline: "Usual level", sibling: "Other Pods", version: "Last version", trend: "Trend", grouping: "Related findings", events: "Events", logs: "Logs", traces: "Traces" };

export function layerName(layer: string): string {
  return ownLabel(layerNames, layer) ?? readableLabel(layer);
}

const findingNumberFormat = new Intl.NumberFormat("en-US", { maximumSignificantDigits: 6 });

/** A finding's number without float noise: 217.10000000000002 is "217.1". */
export function findingNumber(value: number): string {
  return Number.isFinite(value) ? findingNumberFormat.format(value) : "Unknown";
}

/** What a finding measured. The server sends a label; an older one sends a code such as "cpu". */
export function valueName(name: string): string {
  return isBareCode(name) ? readableLabel(name) : name;
}

/** A value in cores when it was measured in millicores, so CPU reads in one unit everywhere. */
export function inCores(value: KubernetesLearningFindingValue): KubernetesLearningFindingValue {
  if (value.unit !== "m") return value;
  return { ...value, unit: "cores", value: value.value / 1000, against: typeof value.against === "number" ? value.against / 1000 : null };
}

/** The name before an amount; none for plain CPU, which its unit already names. */
export function amountLabel(value: KubernetesLearningFindingValue): string {
  const name = valueName(value.name);
  return name === "CPU" && (value.unit === "m" || value.unit === "cores") ? "" : name;
}

/** A value's unit where its name does not say it already: "Pods running" needs no second "Pods". */
export function shownUnit(value: KubernetesLearningFindingValue): string {
  return valueName(value.name).toLowerCase().split(/[^a-z]+/).includes(value.unit.toLowerCase()) ? "" : value.unit;
}

/** A unit in a title after "in": "CPU in cores". None for a unit that starts with its own "in" or "per". */
export function titleUnit(value: KubernetesLearningFindingValue): string {
  const unit = shownUnit(value);
  return /^(?:in|per) /.test(unit) ? ` ${unit}` : unit && ` in ${unitWord(unit)}`;
}

/** What a value is compared with, as it follows the number: "typical level of the other Pods". */
export function againstWhat(value: KubernetesLearningFindingValue): string {
  return serverWords(value.against_what) || "usual level";
}

function serverWords(text: string): string {
  return /_/.test(text) ? "" : text.trim();
}

/** "compared with 0.011 CPU cores (typical level of the other Pods)"; empty when there is no other side. */
export function comparedText(value: KubernetesLearningFindingValue): string {
  return typeof value.against === "number" ? `compared with ${amountText(value.against, shownUnit(value))} (${againstWhat(value)})` : "";
}

/**
 * One value of a finding in words:
 * "0.22 CPU cores, 20 times, compared with 0.011 CPU cores (typical level of the other Pods)".
 */
export function findingValueText(value: KubernetesLearningFindingValue): string {
  return [`${amountLabel(value)} ${amountText(value.value, shownUnit(value))}`.trim(), ratioText(value.ratio), comparedText(value)].filter(Boolean).join(", ");
}

export function deliveryLabel(delivery: string): string {
  if (delivery === "notified") return "Alerted";
  if (delivery === "shadow") return "Not alerted";
  return readableLabel(delivery);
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

/** What to write in connectors.yaml so findings of one layer can alert. */
export interface AlertLayerStep {
  /** The value to add. */
  value: string;
  /** The block to end up with, holding the values already in the list when they are known. */
  example: string;
  /** The values already in the list are known, so the example has them all. */
  complete: boolean;
  /** The cluster has its own list, which replaces the shared one. */
  ownList: boolean;
  /** The layer is in the list now: its alerts were off only when the finding was made. */
  on: boolean;
}

/**
 * How to turn on alerts for a layer; undefined for a layer no setting names.
 * `setting` is the list in force for the finding's cluster, when it is known.
 */
export function alertLayerStep(layer: string, cluster: string, setting?: KubernetesLearningSetting): AlertLayerStep | undefined {
  if (!alertLayerValues.includes(layer)) return undefined;
  const listed = /^\[(.*)\]$/.exec(setting?.value ?? "")?.[1].split(",").map((value) => value.trim()).filter(Boolean);
  const ownList = listed !== undefined && setting?.source === "cluster" && cluster !== "";
  const values = [...(listed ?? []).filter((value) => value !== layer), layer];
  const block = ["anomaly_detection:", `  alert_layers: [${values.join(", ")}]`];
  const lines = ownList
    ? ["connectors:", "  kubernetes:", "    clusters:", `      - cluster_id: ${cluster}`, ...block.map((line) => `        ${line}`)]
    : ["connectors:", "  kubernetes:", ...block.map((line) => `    ${line}`)];
  return { value: layer, example: lines.join("\n"), complete: listed !== undefined, ownList, on: listed?.includes(layer) ?? false };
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
    return [{ lane, text: serverText(warning.text) }];
  });
}

const layerStateNames: Record<string, string> = {
  learning: "Learning", learned: "Learned", too_few_replicas: "Too few Pods", not_comparable: "Can't compare",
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

/** The layers a workload is judged by, in tile order. */
export const learningLayers = ["baseline", "sibling", "version", "trend"] as const;

/** Where a piece of evidence comes from: a finding's layer by its label on the Agent tab, a tool's code in words, the incident the AI was given, anything else as sent. */
export function evidenceSource(source: string): string {
  if (/^(incident[ _-]?)?snapshot$/i.test(source.trim())) return "This incident";
  return ownLabel(layerNames, source.toLowerCase()) ?? (isBareCode(source) ? readableLabel(source) : source);
}

const unitWords: Record<string, string> = { cores: "cores", MiB: "MiB", pods: "Pods" };

/** A unit in words for a scale title: "pods" is "Pods". */
export function unitWord(unit: string): string {
  return ownLabel(unitWords, unit) ?? unit;
}

const coreFormat = new Intl.NumberFormat("en-US", { maximumSignificantDigits: 2 });

/** A number of CPU cores without its unit: two digits below one core, two decimals above. */
export function coresNumber(cores: number): string {
  return Math.abs(cores) < 1 ? coreFormat.format(cores) : findingNumber(Math.round(cores * 100) / 100);
}

/** A number with its unit: "0.22 CPU cores", "612 MiB", "12%", "4". Millicores read as cores; no unit adds none. */
export function amountText(value: number | null | undefined, unit: string): string {
  if (typeof value !== "number" || !Number.isFinite(value)) return "Unknown";
  if (unit === "m" || unit === "cores") {
    const text = coresNumber(unit === "m" ? value / 1000 : value);
    return `${text} CPU ${text === "1" ? "core" : "cores"}`;
  }
  const number = findingNumber(value);
  if (!unit) return number;
  return unit === "%" ? `${number}%` : `${number} ${unit}`;
}

/**
 * A ratio in the words and the rounding of the finding's own sentence:
 * "3.8 times", "20 times", "40% below"; undefined when there is none.
 */
export function ratioText(ratio: number | null | undefined): string | undefined {
  if (typeof ratio !== "number" || !Number.isFinite(ratio) || ratio < 0) return undefined;
  if (ratio >= 10) return `${findingNumber(Math.round(ratio))} times`;
  if (ratio >= 1.05) return `${findingNumber(Math.round(ratio * 10) / 10)} times`;
  if (ratio > 0.95) return "About the same";
  return `${Math.max(1, Math.min(99, Math.round((1 - ratio) * 100)))}% below`;
}

/** What a lane's progress counts, by lane. */
const learnedNouns: Record<string, string> = { events: "warning events", traces: "operations" };

/** "24 of 310 workloads"; Traces counts service operations and Events counts warning events. */
export function learnedText(lane: string, learned: number, target: number): string {
  return `${learned} of ${target} ${ownLabel(learnedNouns, lane) ?? "workloads"}`;
}

/** The new Pod counts of a rollout; null is a count the server did not send. */
export interface RolloutPods { ready: number | null; wanted: number | null; notScheduled: number | null }

function podCount(values: KubernetesLearningFindingValue[], code: string): number | null {
  const found = values.find((value) => value?.unit === "pods" && (value.code ?? value.name) === code);
  return typeof found?.value === "number" && Number.isFinite(found.value) ? found.value : null;
}

/**
 * The new Pod counts of a rollout finding, read by stable code. A StatefulSet or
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
