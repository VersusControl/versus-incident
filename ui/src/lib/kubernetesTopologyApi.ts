import { ApiError, AUTH_EXPIRED_EVENT, kubernetesClusterPath, type KubernetesSync } from "./api";
import { serverError, statusSentence } from "./plainText";

// The Kubernetes Topology map's reads: one level at a time (namespaces, the
// apps in one namespace, or one resource with what it links to directly and
// the chain of what it owns). An answer holds every card of its view, up to a bound; past the bound
// it holds the most relevant cards (broken first) and says how many there
// are. The page filters kinds itself, so a kind toggle never asks again. The
// server's contract is the comment at the top of
// pkg/kubernetes/topology_levels.go.

export type KubernetesTopologyLevel = "namespaces" | "groups" | "focus";

/** How two resources are linked, as the inventory graph names it. */
export type KubernetesTopologyLinkType = "routes-to" | "exposes" | "manages" | "scales" | "configures" | "uses" | "owns";

/** How an app key was chosen: a label, the top owner, a related workload, the namespace's unattached group, or the resource itself. */
export type KubernetesAppKeySource = "part-of" | "name" | "app" | "k8s-app" | "owner" | "related" | "unattached" | "self";

/** The app key that gathers a namespace's unused ConfigMaps, Secrets and claims. */
export const UNATTACHED_GROUP = "~unattached";

/**
 * What a card stands for. The last three are Focus only: configuration the
 * cluster injects or many workloads share (`shared_config`), a Deployment's
 * old ReplicaSets with no replicas (`older_revisions`), and the Pods or Jobs
 * past the chain's bound (`more`).
 */
export type KubernetesTopologyCardType = "namespace" | "group" | "resource" | "not_read" | "shared_config" | "older_revisions" | "more";

export interface KubernetesTopologyCard {
  /**
   * Stable across answers: `ns:<ns>`, `app:<ns>/<key>`, `res:<Kind>/<ns>/<name>`,
   * `notread:<ns>/<Kind>`, `shared:<ns>`, `older:<Kind>/<ns>/<name>` or
   * `more:<Kind>/<ns>/<name>/<Pod|Job>` (the last two name the workload they hang under).
   */
  id: string;
  type: KubernetesTopologyCardType;
  /** The resource's kind, or the kind not read; empty on namespace and group cards. */
  kind?: string;
  namespace?: string;
  name: string;
  /** `Kind/ns/name` on a resource card: what focus opens. */
  ref?: string;
  /** The app key of a group card, or of the app a resource card belongs to. */
  group?: string;
  key_source?: KubernetesAppKeySource;
  /** "ok", "warning" or "critical"; empty on not-read and outside cards. */
  health?: string;
  /** Broken workloads inside the card. */
  broken: number;
  /** Resources inside a namespace or group card, by kind. */
  counts?: Record<string, number>;
  /** On a namespace or group card: by kind, the cards the next level draws (`counts` without what folds into a workload). */
  unit_counts?: Record<string, number>;
  /** ReplicaSets, Pods and Jobs folded into a workload card. */
  collapsed?: { count: number; kinds: Record<string, number>; health: string };
  /** A resource in another namespace that a route or an ExternalName Service links to or from. */
  external?: boolean;
  /** Why a not-read card's kind was not read. */
  reason?: string;
  /**
   * Ready and desired replicas of a Deployment, StatefulSet, ReplicaSet or
   * DaemonSet card; on a Job, succeeded and completions, with its failed Pods.
   * A value the cluster does not report is 0.
   */
  replicas?: { ready: number; desired: number; failed?: number };
  /** A Pod's state: its first container's waiting reason, else its reason, else its phase. */
  status?: string;
  /** A Pod's restarts. */
  restarts?: number;
  /** On a chain card at Focus: the id of the card it hangs under. */
  parent?: string;
  /** The resources an `older_revisions`, `more` or `shared_config` card stands for. */
  count?: number;
  /** The ConfigMaps and Secrets a `shared_config` card holds, sorted by ref. */
  members?: Array<{ kind: string; name: string; ref: string }>;
}

export interface KubernetesTopologyEdge {
  /** `<from>><to>:<type>`. */
  id?: string;
  from: string;
  to: string;
  type: KubernetesTopologyLinkType;
  /** Resource links bundled into this line. */
  count?: number;
  /** One end is a kind that was not read. */
  not_read?: boolean;
  /**
   * On an `owns` line from a workload straight to a Pod: the ReplicaSet or
   * Job card it skips. Drawn only when that card is not; otherwise the two
   * lines through it are.
   */
  via?: string;
}

export interface KubernetesTopologyView {
  level: KubernetesTopologyLevel;
  namespace?: string;
  group?: string;
  ref?: string;
  /** Sorted by id. */
  cards: KubernetesTopologyCard[];
  edges: KubernetesTopologyEdge[];
  /** Past the bound of cards per view: how many cards came, of how many there are. */
  truncated?: { shown: number; total: number } | null;
  /** Resources in the whole view by kind, kinds the page hides included. */
  kind_counts?: Record<string, number> | null;
  /** The kinds this identity cannot read. */
  not_read_kinds?: string[] | null;
  /**
   * Kinds this identity cannot read, named once for the page. An entry with
   * kind `~other-namespaces` is not a kind: the read of links in from other
   * namespaces failed (its reason is the error code), and `sync.partial` is set.
   */
  not_read?: Array<{ kind: string; reason: string }> | null;
  /** Whether this identity reads every namespace. Sent on the namespaces level only. */
  cluster_wide?: boolean;
  /** The namespaces a namespace-only identity reads. Namespaces level only, and only when `cluster_wide` is false. */
  readable_namespaces?: string[] | null;
  sync?: KubernetesSync;
}

export interface KubernetesTopologyQuery {
  level: KubernetesTopologyLevel;
  namespace?: string;
  group?: string;
  /** `Kind/ns/name`. */
  ref?: string;
}

export interface KubernetesTopologySearchHit {
  /** `Kind/ns/name`: what focus opens. */
  ref: string;
  kind: string;
  namespace: string;
  name: string;
}

export interface KubernetesTopologySearch {
  items: KubernetesTopologySearchHit[];
  truncated: boolean;
  sync?: KubernetesSync;
}

/** The key of the one card per namespace that stands for links in from namespaces this reader cannot read. */
export const OTHER_NAMESPACES = "~other-namespaces";

/** Links in from namespaces this reader cannot read: no names from there, only how many links. */
export function isOtherNamespaces(c: Pick<KubernetesTopologyCard, "id" | "type">): boolean {
  return c.type === "not_read" && c.id.endsWith(`/${OTHER_NAMESPACES}`);
}

/** The card id of a resource ref. */
export function resourceCardId(ref: string): string {
  return `res:${ref}`;
}

/** The namespace a `Kind/ns/name` ref names. */
export function refNamespace(ref: string): string {
  return ref.split("/")[1] ?? "";
}

const API_BASE = import.meta.env.VITE_API_BASE_URL || "";

async function getJson<T>(path: string, signal?: AbortSignal): Promise<T> {
  const res = await fetch(`${API_BASE}${path}`, { credentials: "same-origin", cache: "no-store", signal });
  const text = await res.text();
  let body: unknown = null;
  if (text) {
    try {
      body = JSON.parse(text);
    } catch {
      body = text;
    }
  }
  if (!res.ok) {
    if (res.status === 401) window.dispatchEvent(new Event(AUTH_EXPIRED_EVENT));
    const payload = body && typeof body === "object" && "error" in body ? (body as { error: unknown }).error : null;
    const message = typeof payload === "string" ? payload : payload && typeof payload === "object" && "message" in payload ? String((payload as { message: unknown }).message) : "";
    const failure = new ApiError(res.status, serverError(message, statusSentence(res.status)), body);
    const retryAfter = res.headers?.get("Retry-After");
    if (retryAfter && /^\d+$/.test(retryAfter)) failure.retryAfterMs = Number(retryAfter) * 1000;
    throw failure;
  }
  return body as T;
}

/** The query string for one level; parameters a level does not take are left out. */
export function kubernetesTopologySearch(q: KubernetesTopologyQuery): string {
  const params = new URLSearchParams({ level: q.level });
  if (q.namespace && q.level !== "namespaces") params.set("namespace", q.namespace);
  if (q.group && q.level === "groups") params.set("group", q.group);
  if (q.ref && q.level === "focus") params.set("ref", q.ref);
  return params.toString();
}

/** The topology reads of one cluster (or of the only one). */
export function createKubernetesTopologyApi(cluster?: string) {
  return {
    topology: (q: KubernetesTopologyQuery, signal?: AbortSignal) =>
      getJson<KubernetesTopologyView>(kubernetesClusterPath(`/api/admin/kubernetes/topology?${kubernetesTopologySearch(q)}`, cluster), signal),
    search: (text: string, signal?: AbortSignal) =>
      getJson<KubernetesTopologySearch>(kubernetesClusterPath(`/api/admin/kubernetes/topology/search?${new URLSearchParams({ q: text })}`, cluster), signal),
  };
}
