import { readableLabel } from "@/lib/plainText";
import type { KubernetesResource } from "@/lib/api";
import { isOtherNamespaces, UNATTACHED_GROUP, type KubernetesTopologyCard, type KubernetesTopologyEdge, type KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";

// The few words a Topology card or list row shows, and what a card opens.

/** "critical" for a red dot, "warn" for amber; ok and unknown draw none. */
export function healthDot(health?: string): "critical" | "warn" | null {
  const h = (health ?? "").toLowerCase();
  if (h === "critical") return "critical";
  if (h === "warning") return "warn";
  return null;
}

/** A kind and its number joined by a no-break space, so a line that wraps never parts them. */
function kindCount(kind: string, n: number): string {
  return `${kind}\u00a0${n.toLocaleString()}`;
}

/** The biggest kinds inside a namespace or app, number after kind: "Pod 12 · Deployment 4". */
export function countsLine(counts?: Record<string, number> | null, max = 3): string {
  return Object.entries(counts ?? {})
    .filter(([, n]) => n > 0)
    .sort((a, b) => b[1] - a[1] || (a[0] < b[0] ? -1 : 1))
    .slice(0, max)
    .map(([k, n]) => kindCount(k, n))
    .join(", ");
}

/** "Pods" or "Jobs": the kind a `more` card counts, in the plural. */
function plural(kind: string | undefined, n: number): string {
  const k = kind || "resource";
  return n === 1 ? k : `${k}s`;
}

/**
 * A card's whole name: the namespace's group of unused config reads as what
 * it holds, and the Focus chain's folded cards as how many they stand for.
 */
export function cardName(c: KubernetesTopologyCard): string {
  if (isOtherNamespaces(c)) return "Other namespaces (not readable)";
  const n = c.count ?? 0;
  if (c.type === "shared_config") return `Shared config (${n.toLocaleString()})`;
  if (c.type === "older_revisions") return `${n.toLocaleString()} older ${n === 1 ? "revision" : "revisions"}`;
  if (c.type === "more") return `+${n.toLocaleString()} more ${plural(c.kind, n)}`;
  return c.type === "group" && c.group === UNATTACHED_GROUP ? "Unattached config and volumes" : c.name;
}

/** Kinds a chain card names by the part after its workload's name: a Pod's or ReplicaSet's own suffix. */
const SHORT_NAMED = new Set(["Pod", "ReplicaSet"]);

/** A card's id read as `Kind/ns/name`, for an owner the answer names but does not draw. */
function nameOfId(id: string): string | null {
  if (!id.startsWith("res:")) return null;
  const parts = id.slice(4).split("/");
  return parts.length === 3 ? parts[2] : null;
}

/**
 * The owners of each card along the Focus chain, from each card's `parent`
 * and the `owns` lines: a Pod's ReplicaSet and Deployment, a ReplicaSet's
 * Deployment.
 */
export function chainOwners(view: Pick<KubernetesTopologyView, "cards" | "edges">): Map<string, string[]> {
  const owners = new Map<string, string[]>();
  const add = (owned: string, owner: string) => {
    const list = owners.get(owned);
    if (!list) owners.set(owned, [owner]);
    else if (!list.includes(owner)) list.push(owner);
  };
  for (const c of view.cards) if (c.parent) add(c.id, c.parent);
  for (const e of view.edges) if (e.type === "owns") add(e.to, e.from);
  return owners;
}

/**
 * What a Pod or ReplicaSet card shows as its name: the part after its
 * workload's name ("7d9f6c8b5-x2k4p" under the Deployment "web"), so a
 * column of them reads apart. The workload is the owner with the shortest
 * name the card's name starts with; any other card shows its whole name.
 */
export function shortName(c: KubernetesTopologyCard, owners: Map<string, string[]>, byId: Map<string, KubernetesTopologyCard>): string {
  const name = cardName(c);
  if (c.type !== "resource" || !c.kind || !SHORT_NAMED.has(c.kind)) return name;
  const seen = new Set<string>([c.id]);
  const queue = [...(owners.get(c.id) ?? [])];
  let best: string | null = null;
  while (queue.length > 0) {
    const id = queue.shift() as string;
    if (seen.has(id)) continue;
    seen.add(id);
    const owner = byId.get(id)?.name ?? nameOfId(id);
    if (owner && c.name.length > owner.length + 1 && c.name.startsWith(`${owner}-`) && (best === null || owner.length < best.length)) best = owner;
    queue.push(...(owners.get(id) ?? []));
  }
  return best === null ? name : c.name.slice(best.length + 1);
}

const CONFIG_KINDS = new Set(["ConfigMap", "Secret"]);

/**
 * The one kind inside a group card that stands for a single resource rather
 * than an app: the server keys such a card by the resource itself
 * (`key_source: self`), as it does for configuration several apps share.
 */
export function soleKind(c: KubernetesTopologyCard): string | null {
  if (c.type !== "group" || c.key_source !== "self") return null;
  const kinds = Object.entries(c.counts ?? {}).filter(([, n]) => n > 0);
  return kinds.length === 1 ? kinds[0][0] : null;
}

/** What a card is, in one or two words: the kind for a resource, "Namespace", "App", or "Shared config" for configuration several apps use. */
export function cardKind(c: KubernetesTopologyCard): string {
  if (isOtherNamespaces(c)) return "Not read";
  if (c.type === "namespace") return "Namespace";
  if (c.type === "group") {
    const kind = soleKind(c);
    if (!kind) return "App";
    return CONFIG_KINDS.has(kind) ? "Shared config" : kind;
  }
  if (c.type === "shared_config") return "Shared config";
  return c.kind || "Resource";
}

/** The links that touch a card, each counted as many times as it bundles. */
export function linkCount(id: string, edges: KubernetesTopologyEdge[]): number {
  return edges.reduce((n, e) => (e.from === id || e.to === id ? n + Math.max(1, e.count ?? 1) : n), 0);
}

/** Workload kinds whose card reads its ready and desired replicas instead of what it folds. */
const REPLICA_KINDS = new Set(["Deployment", "StatefulSet", "ReplicaSet", "DaemonSet", "Job"]);

/**
 * A workload card's replicas, "3/3 ready", in red (`alert`) while fewer are
 * ready than wanted. A Job reads "1/3 done", or "2 done" with no
 * completions set, and is red only once it has failed Pods: a running Job
 * is not. A count the cluster does not report reads 0. Null for any other
 * card.
 */
export function replicaText(c: KubernetesTopologyCard): { text: string; alert: boolean } | null {
  if (c.type !== "resource" || !c.kind || !REPLICA_KINDS.has(c.kind)) return null;
  const ready = c.replicas?.ready ?? 0;
  const desired = c.replicas?.desired ?? 0;
  if (c.kind === "Job") return { text: desired > 0 ? `${ready.toLocaleString()}/${desired.toLocaleString()} done` : `${ready.toLocaleString()} done`, alert: (c.replicas?.failed ?? 0) > 0 };
  return { text: `${ready.toLocaleString()}/${desired.toLocaleString()} ready`, alert: ready < desired };
}

/** A Pod card's line after its kind: its state and its restarts. */
function podText(c: KubernetesTopologyCard): string[] {
  const restarts = c.restarts ?? 0;
  return [c.status ?? "", `${restarts.toLocaleString()} ${restarts === 1 ? "restart" : "restarts"}`];
}

/** The line under a card's name; `edges` gives the other-namespaces card its link count. */
export function cardSubtitle(c: KubernetesTopologyCard, edges: KubernetesTopologyEdge[] = []): string {
  if (isOtherNamespaces(c)) return `Links ${linkCount(c.id, edges).toLocaleString()}`;
  if (c.type === "not_read") return "Not read";
  if (c.type === "namespace" || c.type === "group" || c.type === "shared_config") return countsLine(c.counts);
  if (c.type === "older_revisions") return `${c.kind || "ReplicaSet"}, 0 replicas`;
  if (c.type === "more") return "";
  const where = c.external && c.namespace ? [c.namespace] : [];
  const replicas = replicaText(c);
  if (replicas) return [c.kind ?? "", ...where, replicas.text].join(", ");
  if (c.kind === "Pod") return [c.kind, ...where, ...podText(c)].filter(Boolean).join(", ");
  const folded = Object.entries(c.collapsed?.kinds ?? {})
    .filter(([, n]) => n > 0)
    .sort((a, b) => (a[0] < b[0] ? -1 : 1))
    .map(([k, n]) => kindCount(k, n));
  return [c.kind ?? "", ...where, ...folded].filter(Boolean).join(", ");
}

/** A Focus card that stands for several resources the chain folds or the cluster shares: drawn muted. */
export function isMutedCard(c: KubernetesTopologyCard): boolean {
  return c.type === "shared_config" || c.type === "older_revisions" || c.type === "more";
}

/** The worst health on a card, its folded Pods included. */
export function cardHealth(c: KubernetesTopologyCard): string | undefined {
  if (c.collapsed?.health === "critical" || c.health === "critical") return "critical";
  if (c.collapsed?.health === "warning" || c.health === "warning") return "warning";
  return c.health || undefined;
}

/** A card's health as a word. */
export function healthText(health: string | undefined): string {
  return health === "ok" ? "Healthy" : health ? readableLabel(health) : "";
}

const RESOURCE_TYPE_IDS: Record<string, string> = {
  Pod: "core~v1~pods",
  Service: "core~v1~services",
  ConfigMap: "core~v1~configmaps",
  Secret: "core~v1~secrets",
  PersistentVolumeClaim: "core~v1~persistentvolumeclaims",
  ServiceAccount: "core~v1~serviceaccounts",
  Deployment: "apps~v1~deployments",
  ReplicaSet: "apps~v1~replicasets",
  StatefulSet: "apps~v1~statefulsets",
  DaemonSet: "apps~v1~daemonsets",
  Job: "batch~v1~jobs",
  CronJob: "batch~v1~cronjobs",
  Ingress: "networking.k8s.io~v1~ingresses",
  NetworkPolicy: "networking.k8s.io~v1~networkpolicies",
  HorizontalPodAutoscaler: "autoscaling~v2~horizontalpodautoscalers",
  Gateway: "gateway.networking.k8s.io~v1~gateways",
  HTTPRoute: "gateway.networking.k8s.io~v1~httproutes",
};

/** The resource a card opens in the details panel; null for a kind the panel cannot open. */
export function cardResource(c: KubernetesTopologyCard): KubernetesResource | null {
  const id = c.type === "resource" && c.kind ? RESOURCE_TYPE_IDS[c.kind] : undefined;
  return id ? { resource_id: id, kind: c.kind as string, namespace: c.namespace, name: c.name } : null;
}
