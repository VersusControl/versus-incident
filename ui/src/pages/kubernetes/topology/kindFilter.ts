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

/**
 * The view with only the shown kinds. A resource of a hidden kind is left
 * out with its lines, except `keep` (Focus's own resource). A namespace or
 * app card stays, counting only the shown kinds; one that holds none of them
 * is listed in `dimmed`. An app that stands for one resource of a hidden
 * kind (configuration several apps share) is left out like the resource. A
 * card for a kind that could not be read is never drawn, with its lines,
 * whatever is shown: that kind is a greyed row in the panel. The card for
 * links in from unreadable namespaces names no kind and stays.
 */
export function filterView(view: KubernetesTopologyView, shown: ShownKinds, keep?: string): { view: KubernetesTopologyView; dimmed: Set<string> } {
  const dimmed = new Set<string>();
  const unreadCard = (c: KubernetesTopologyCard) => c.type === "not_read" && Boolean(c.kind);
  if (shown === null) {
    if (!view.cards.some(unreadCard)) return { view, dimmed };
    const cards = view.cards.filter((c) => !unreadCard(c));
    const present = new Set(cards.map((c) => c.id));
    return { view: { ...view, cards, edges: view.edges.filter((e) => present.has(e.from) && present.has(e.to)) }, dimmed };
  }
  const on = new Set(shown);
  const pick = (kinds: Record<string, number>) => Object.fromEntries(Object.entries(kinds).filter(([k]) => on.has(k)));
  const cards: KubernetesTopologyCard[] = [];
  for (const c of view.cards) {
    if (c.type === "resource") {
      if (c.id !== keep && c.kind && !on.has(c.kind)) continue;
      cards.push(c.collapsed ? { ...c, collapsed: { ...c.collapsed, kinds: pick(c.collapsed.kinds) } } : c);
    } else if ((c.type === "namespace" || c.type === "group") && c.counts) {
      const counts = pick(c.counts);
      const holds = Object.values(counts).some((n) => n > 0);
      if (!holds && c.type === "group" && c.key_source === "self") continue;
      if (!holds && Object.values(c.counts).some((n) => n > 0)) dimmed.add(c.id);
      cards.push({ ...c, counts });
    } else if (unreadCard(c)) {
      continue;
    } else {
      cards.push(c);
    }
  }
  const present = new Set(cards.map((c) => c.id));
  return { view: { ...view, cards, edges: view.edges.filter((e) => present.has(e.from) && present.has(e.to)) }, dimmed };
}
