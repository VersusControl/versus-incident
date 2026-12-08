import type { KubernetesTopologyCard, KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";

// What the Overview's small map draws of an answer that may hold thousands of cards.

/** The most cards the picture draws; a larger answer draws its most telling cards and the count left out. */
export const MINI_MAP_LIMIT = 60;

function rank(c: KubernetesTopologyCard): number {
  const h = (c.health ?? "").toLowerCase();
  return c.broken > 0 || h === "critical" ? 0 : h === "warning" ? 1 : 2;
}

/**
 * At most `limit` cards of an answer, broken ones first, then warnings,
 * then by id, with only the lines between them; and how many were left out,
 * counting what the server itself left out of a cut answer.
 * An answer can hold thousands of cards, and the picture lays out what it
 * gets in one go.
 */
export function miniMapView(view: KubernetesTopologyView, limit = MINI_MAP_LIMIT): { view: KubernetesTopologyView; more: number } {
  if (view.cards.length <= limit) return { view, more: Math.max(0, (view.truncated?.total ?? 0) - view.cards.length) };
  const cards = [...view.cards].sort((a, b) => rank(a) - rank(b) || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0)).slice(0, limit);
  const kept = new Set(cards.map((c) => c.id));
  return { view: { ...view, cards, edges: view.edges.filter((e) => kept.has(e.from) && kept.has(e.to)) }, more: (view.truncated?.total ?? view.cards.length) - limit };
}
