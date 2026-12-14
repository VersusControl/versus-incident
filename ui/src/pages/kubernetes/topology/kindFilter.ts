import { OTHER_NAMESPACES, type KubernetesTopologyCard, type KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";

// Which kinds the Topology map shows. The filter runs in the page on the
// answer already read, so a toggle redraws at once and never asks the server
// again. The choice is kept in the address only, so it holds while the reader
// moves between levels; a visit without it gets the default.

/** Shown until the reader picks: the entry points and what serves them. */
export const DEFAULT_KINDS = ["Ingress", "Gateway", "HTTPRoute", "Service", "Deployment", "Pod"];

/** The panel's groups; any other kind is listed under Other. */
export const KIND_GROUPS = [
  { label: "Networking", kinds: ["Ingress", "HTTPRoute", "Gateway", "Service"] },
  { label: "Workloads", kinds: ["Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Job", "CronJob", "HorizontalPodAutoscaler", "Pod"] },
  { label: "Configuration", kinds: ["ConfigMap", "Secret", "PersistentVolumeClaim"] },
];

/** The kinds shown; null shows every kind, those not yet seen included. */
export type ShownKinds = string[] | null;

const ALL = "all";
const NONE = "none";

/** The address value of a choice. */
export function shownParam(shown: ShownKinds): string {
  if (shown === null) return ALL;
  return shown.length === 0 ? NONE : shown.join(",");
}

/** The choice an address value names; nothing named, or nothing valid, is the default. */
export function parseShown(v: string | null | undefined): ShownKinds {
  if (v === null || v === undefined || v === "") return DEFAULT_KINDS;
  if (v === ALL) return null;
  if (v === NONE) return [];
  const kinds = v.split(",").filter((k) => /^[A-Za-z][A-Za-z0-9]*$/.test(k));
  return kinds.length > 0 ? kinds : DEFAULT_KINDS;
}

export function isShown(shown: ShownKinds, kind: string): boolean {
  return shown === null || shown.includes(kind);
}

/** Every kind a namespace, app or resource card holds, by count. */
function cardKinds(c: KubernetesTopologyCard): Record<string, number> | null {
  if ((c.type === "older_revisions" || c.type === "more") && c.kind) return { [c.kind]: c.count ?? 0 };
  if (c.type === "resource") {
    const kinds: Record<string, number> = { ...(c.collapsed?.kinds ?? {}) };
    if (c.kind) kinds[c.kind] = (kinds[c.kind] ?? 0) + 1;
    return kinds;
  }
  return c.counts ?? null;
}

/**
 * Resources in the view by kind: the server's count when it sends one,
 * otherwise a count of the cards, leaving out cards from other namespaces
 * and cards for what could not be read.
 */
export function viewKindCounts(view: Pick<KubernetesTopologyView, "cards" | "kind_counts">): Record<string, number> {
  if (view.kind_counts) return view.kind_counts;
  const counts: Record<string, number> = {};
  for (const c of view.cards) {
    if (c.type === "not_read" || c.external) continue;
    for (const [kind, n] of Object.entries(cardKinds(c) ?? {})) counts[kind] = (counts[kind] ?? 0) + n;
  }
  return counts;
}

/** The kinds this identity cannot read: the server's list, or the kinds its not-read entries name. */
export function unreadKinds(view: Pick<KubernetesTopologyView, "not_read" | "not_read_kinds">): string[] {
  if (view.not_read_kinds) return [...view.not_read_kinds];
  return (view.not_read ?? []).map((k) => k.kind).filter((k) => k && k !== OTHER_NAMESPACES);
}

/** The panel's groups for a view: the fixed three, then Other with any kind they leave out (omitted when empty). */
export function panelGroups(counts: Record<string, number>, unread: string[]): Array<{ label: string; kinds: string[] }> {
  const grouped = new Set(KIND_GROUPS.flatMap((g) => g.kinds));
  const other = [...new Set([...Object.keys(counts), ...unread])].filter((k) => !grouped.has(k)).sort();
  return other.length > 0 ? [...KIND_GROUPS, { label: "Other", kinds: other }] : KIND_GROUPS;
}

/** Resources in the whole view: the sum of the panel's counted rows, so kinds that cannot be read are left out. */
export function resourceTotal(counts: Record<string, number>, unread: string[]): number {
  const skip = new Set(unread);
  return Object.entries(counts).reduce((n, [kind, c]) => (skip.has(kind) ? n : n + c), 0);
}

/**
 * Resources inside the cards a filtered view draws: each resource card with
 * what it folds (Pods and ReplicaSets go with their Deployment), and each
 * namespace or app card's counts of the kinds shown. Outside cards and cards
 * for what could not be read hold none.
 */
export function drawnResources(view: Pick<KubernetesTopologyView, "cards">): number {
  let n = 0;
  for (const c of view.cards) {
    if (c.type === "not_read" || c.external) continue;
    for (const count of Object.values(cardKinds(c) ?? {})) n += count;
  }
  return n;
}

/** Kinds the server folds into the workload that owns them, so the next level draws them inside its card, not as cards. */
const FOLDED = new Set(["ReplicaSet", "Job", "Pod"]);
/** Folded kinds that still own Pods: a ReplicaSet or Job with no workload above it is a card of its own. */
const FOLDED_OWNERS = new Set(["ReplicaSet", "Job"]);

/**
 * The kinds of a namespace's or app's resources that the next level draws as
 * cards: every kind the server does not fold; or, for one made only of
 * folded kinds, its ReplicaSets and Jobs; or, with none of those, its Pods.
 */
function cardKindsInside(counts: Record<string, number>): string[] {
  const present = Object.keys(counts).filter((k) => counts[k] > 0);
  const own = present.filter((k) => !FOLDED.has(k));
  if (own.length > 0) return own;
  const owners = present.filter((k) => FOLDED_OWNERS.has(k));
  return owners.length > 0 ? owners : present;
}

/**
 * Whether pressing a card leads to at least one card under these kinds: the
 * one rule for every level. A namespace or app opens only when a shown kind
 * has a card at its next level: the server's `unit_counts` say how many of
 * each kind it draws (a bare Pod counts, a Pod folded into its DaemonSet
 * does not). So an app whose only workload is a hidden DaemonSet, and a
 * namespace made only of such apps, cannot be opened, while one that also
 * holds a bare Pod can. An answer without `unit_counts` falls back to the
 * kinds `counts` implies. A resource card always opens (Focus keeps its own
 * resource whatever its kind); the page decides which other cards act.
 */
export function opensSomething(c: KubernetesTopologyCard, shown: ShownKinds): boolean {
  if (c.type !== "namespace" && c.type !== "group") return true;
  if (c.unit_counts) return Object.entries(c.unit_counts).some(([k, n]) => n > 0 && isShown(shown, k));
  const kinds = cardKindsInside(c.counts ?? {});
  return kinds.some((k) => isShown(shown, k));
}

/**
 * The view with only the shown kinds, the one view the map, the list, the
 * counts and the clickable rule all read. A resource of a hidden kind is
 * left out with its lines, except `keep` (Focus's own resource); so are a
 * Focus chain's folded cards (older revisions, more Pods) of a hidden kind,
 * and shared configuration holding none of the shown kinds. A namespace or
 * app card stays, counting only the shown kinds, and is listed in
 * `disabled` when opening it would draw nothing (see `opensSomething`). An
 * app that stands for one resource of a hidden kind (configuration several
 * apps share) is left out like the resource. A card for a kind that could
 * not be read is drawn only in a Focus chain (the Pods this identity cannot
 * list), and only while its kind is shown; elsewhere that kind is a greyed
 * row in the panel. The card for links in from unreadable namespaces names
 * no kind and stays. A card listed twice is drawn once. An owns line that skips a card (`via`) is drawn only
 * while that card is not, so the chain runs Deployment, ReplicaSet, Pods
 * with ReplicaSet shown, and Deployment, Pods without it. A shared config
 * card's line counts the members the card shows.
 */
export function filterView(view: KubernetesTopologyView, shown: ShownKinds, keep?: string): { view: KubernetesTopologyView; disabled: Set<string> } {
  const disabled = new Set<string>();
  const on = shown === null ? null : new Set(shown);
  const showsKind = (kind: string) => on === null || on.has(kind);
  const pick = (kinds: Record<string, number>) => (on === null ? kinds : Object.fromEntries(Object.entries(kinds).filter(([k]) => on.has(k))));
  const holds = (kinds: Record<string, number>) => Object.values(kinds).some((n) => n > 0);
  const chain = new Set(view.edges.filter((e) => e.type === "owns").map((e) => e.to));
  const cards: KubernetesTopologyCard[] = [];
  const seen = new Set<string>();
  for (const c of view.cards) {
    // One card per resource: a focused Pod its owner's chain also names is drawn once.
    if (seen.has(c.id)) continue;
    seen.add(c.id);
    if (c.type === "resource") {
      if (c.id !== keep && c.kind && !showsKind(c.kind)) continue;
      cards.push(c.collapsed && on !== null ? { ...c, collapsed: { ...c.collapsed, kinds: pick(c.collapsed.kinds) } } : c);
    } else if (c.type === "namespace" || c.type === "group") {
      const counts = pick(c.counts ?? {});
      if (!holds(counts) && c.type === "group" && c.key_source === "self") continue;
      if (!opensSomething(c, shown)) disabled.add(c.id);
      cards.push(on === null || !c.counts ? c : { ...c, counts });
    } else if (c.type === "shared_config") {
      // Its number and its members are the shown kinds' only, as its line under the name is.
      const counts = pick(c.counts ?? {});
      if (!holds(counts)) continue;
      if (on === null) {
        cards.push(c);
        continue;
      }
      const members = c.members?.filter((m) => on.has(m.kind));
      const count = members ? members.length : Object.values(counts).reduce((n, k) => n + k, 0);
      cards.push({ ...c, counts, count, ...(members ? { members } : {}) });
    } else if (c.type === "older_revisions" || c.type === "more") {
      if (c.kind && !showsKind(c.kind)) continue;
      cards.push(c);
    } else if (c.type === "not_read" && c.kind) {
      if ((chain.has(c.id) || c.parent) && showsKind(c.kind)) cards.push(c);
    } else {
      cards.push(c);
    }
  }
  const present = new Set(cards.map((c) => c.id));
  // The shared config card's line counts what the card holds (its shown members), not every link of every folded ReplicaSet and Pod.
  const shared = new Map(cards.filter((c) => c.type === "shared_config" && c.count !== undefined).map((c) => [c.id, c.count as number]));
  let recounted = false;
  const edges = view.edges
    .filter((e) => present.has(e.from) && present.has(e.to) && !(e.via && present.has(e.via)))
    .map((e) => {
      const n = shared.get(e.from) ?? shared.get(e.to);
      if (n === undefined || e.count === n) return e;
      recounted = true;
      return { ...e, count: n };
    });
  if (on === null && !recounted && cards.length === view.cards.length && edges.length === view.edges.length) return { view, disabled };
  return { view: { ...view, cards, edges }, disabled };
}
