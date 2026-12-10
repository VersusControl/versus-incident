import type { KubernetesResource } from "@/lib/api";
import { isOtherNamespaces, UNATTACHED_GROUP, type KubernetesTopologyCard, type KubernetesTopologyEdge } from "@/lib/kubernetesTopologyApi";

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
    .join(" · ");
}

/** A card's name; the namespace's group of unused config reads as what it holds. */
export function cardName(c: KubernetesTopologyCard): string {
  if (isOtherNamespaces(c)) return "Other namespaces (not readable)";
  return c.type === "group" && c.group === UNATTACHED_GROUP ? "Unattached config and volumes" : c.name;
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
  return c.kind || "Resource";
}

/** The links that touch a card, each counted as many times as it bundles. */
export function linkCount(id: string, edges: KubernetesTopologyEdge[]): number {
  return edges.reduce((n, e) => (e.from === id || e.to === id ? n + Math.max(1, e.count ?? 1) : n), 0);
}

/** The line under a card's name; `edges` gives the other-namespaces card its link count. */
export function cardSubtitle(c: KubernetesTopologyCard, edges: KubernetesTopologyEdge[] = []): string {
  if (isOtherNamespaces(c)) return `Links ${linkCount(c.id, edges).toLocaleString()}`;
  if (c.type === "not_read") return "Not read";
  if (c.type === "namespace" || c.type === "group") return countsLine(c.counts);
  const folded = Object.entries(c.collapsed?.kinds ?? {})
    .filter(([, n]) => n > 0)
    .sort((a, b) => (a[0] < b[0] ? -1 : 1))
    .map(([k, n]) => kindCount(k, n));
  return [c.kind ?? "", ...(c.external && c.namespace ? [c.namespace] : []), ...folded].filter(Boolean).join(" · ");
}

/** The worst health on a card, its folded Pods included. */
export function cardHealth(c: KubernetesTopologyCard): string | undefined {
  if (c.collapsed?.health === "critical" || c.health === "critical") return "critical";
  if (c.collapsed?.health === "warning" || c.health === "warning") return "warning";
  return c.health || undefined;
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
