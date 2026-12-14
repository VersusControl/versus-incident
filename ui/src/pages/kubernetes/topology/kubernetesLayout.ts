import { curvePath, curvePoint, routeBetween } from "@/components/topology/dagreLayout";
import { hopDepth, layLines, type LineBundle } from "@/components/topology/lines";
import { NODE_H, NODE_W, type Box, type Direction, type MapEdge, type MapFrame, type MapLayout } from "@/components/topology/viewport";
import { resourceCardId, type KubernetesTopologyCard, type KubernetesTopologyEdge, type KubernetesTopologyLinkType, type KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { lineFamily, strongestFamily } from "./lineStyles";

// One Topology answer as a map. Cards and links are sorted by their stable
// ids first, so an answer that comes back in another order (a refresh) draws
// exactly the same map: dagre's placement depends on input order.

const VERB: Record<KubernetesTopologyLinkType, string> = {
  "routes-to": "Routes to",
  exposes: "Exposes",
  manages: "Manages",
  scales: "Scales",
  configures: "Configures",
  uses: "Uses",
  owns: "Owns",
};

const byText = (a: string, b: string) => (a < b ? -1 : a > b ? 1 : 0);

/** The answer's cards and links in a fixed order, links only between cards present. */
export function stableOrder<N extends Pick<KubernetesTopologyCard, "id">>(view: { cards: N[]; edges: KubernetesTopologyEdge[] }): { cards: N[]; edges: KubernetesTopologyEdge[] } {
  const cards = [...view.cards].sort((a, b) => byText(a.id, b.id));
  const present = new Set(cards.map((n) => n.id));
  const edges = view.edges
    .filter((e) => e.from !== e.to && present.has(e.from) && present.has(e.to))
    .sort((a, b) => byText(a.from, b.from) || byText(a.to, b.to) || byText(a.type, b.type));
  return { cards, edges };
}

/** The part of an answer the map is drawn from, in a fixed order. */
export interface LayoutInput {
  level: KubernetesTopologyView["level"];
  ref?: string;
  cards: Array<Pick<KubernetesTopologyCard, "id">>;
  edges: KubernetesTopologyEdge[];
}

/**
 * The layout input as text, which changes only when the drawn map would.
 * The page lays out again only when it changes, so a refresh that brings
 * the same cards (in any order, with new health or counts) keeps every
 * card where it was.
 */
export function layoutSignature(view: Pick<KubernetesTopologyView, "level" | "ref" | "cards" | "edges">): string {
  const { cards, edges } = stableOrder(view);
  const input: LayoutInput = {
    level: view.level,
    ref: view.level === "focus" ? view.ref : undefined,
    cards: cards.map((n) => ({ id: n.id })),
    edges: edges.map((e) => ({ from: e.from, to: e.to, type: e.type, count: e.count, not_read: e.not_read })),
  };
  return JSON.stringify(input);
}

/** The id prefix of a Pod's place under its owner in the Focus chain. */
const SLOT = "slot:";
/** The place of the "+N more Pods" card: after every Pod. */
const MORE_SLOT = "~more";

/** The id of place `n` (or the "more" card's place) under `parent`; ids sort in place order. */
export function slotId(parent: string, n: number | typeof MORE_SLOT): string {
  return `${SLOT}${parent}#${typeof n === "number" ? String(n).padStart(4, "0") : n}`;
}

/** The owner a place id names, or null for any other id. */
function slotParent(id: string): string | null {
  if (!id.startsWith(SLOT)) return null;
  const at = id.lastIndexOf("#");
  return at > SLOT.length ? id.slice(SLOT.length, at) : null;
}

/** Card ids by the place each holds: a Pod under its owner in the Focus chain. */
export type Slots = Map<string, string>;

/** A card that hangs in the chain's Pod grid: a Pod, or the card for the Pods past the bound. */
function isChainPod(c: Pick<KubernetesTopologyCard, "type" | "kind">): boolean {
  return (c.type === "resource" || c.type === "more" || c.type === "not_read") && c.kind === "Pod";
}

/**
 * A place for every Pod the Focus chain draws, under the card its drawn owns
 * line starts at. A Pod keeps the place it had in `previous` while it stays
 * under the same owner; a new one takes the first free place, broken first,
 * so a refresh that replaces one Pod draws the new one where the old one
 * stood and moves nothing else. The "+N more" card always comes last.
 * `hub` (a focused Pod) is never placed: it is the middle of the map.
 */
export function assignSlots(view: Pick<KubernetesTopologyView, "cards" | "edges">, hub: string, previous: Slots): Slots {
  const byId = new Map(view.cards.map((c) => [c.id, c]));
  const owner = new Map<string, string>();
  for (const e of [...view.edges].sort((a, b) => byText(a.from, b.from))) {
    const c = byId.get(e.to);
    if (e.type !== "owns" || !c || !byId.has(e.from) || e.to === hub || !isChainPod(c) || owner.has(e.to)) continue;
    owner.set(e.to, e.from);
  }
  const groups = new Map<string, KubernetesTopologyCard[]>();
  for (const [id, parent] of owner) groups.set(parent, [...(groups.get(parent) ?? []), byId.get(id) as KubernetesTopologyCard]);
  const slots: Slots = new Map();
  for (const [parent, members] of groups) {
    const taken = new Set<number>();
    const waiting: KubernetesTopologyCard[] = [];
    for (const c of [...members].sort((a, b) => byText(a.id, b.id))) {
      if (c.type === "more") {
        slots.set(c.id, slotId(parent, MORE_SLOT));
        continue;
      }
      const before = previous.get(c.id);
      const n = before && slotParent(before) === parent ? Number(before.slice(before.lastIndexOf("#") + 1)) : NaN;
      if (Number.isInteger(n) && !taken.has(n)) {
        taken.add(n);
        slots.set(c.id, slotId(parent, n));
      } else waiting.push(c);
    }
    waiting.sort((a, b) => (b.broken > 0 ? 1 : 0) - (a.broken > 0 ? 1 : 0) || byText(a.id, b.id));
    let next = 0;
    for (const c of waiting) {
      while (taken.has(next)) next++;
      taken.add(next);
      slots.set(c.id, slotId(parent, next));
    }
  }
  return slots;
}

/** The view with every placed Pod under its place's id, so the layout sees places, not Pods. */
export function placeView<V extends Pick<KubernetesTopologyView, "cards" | "edges">>(view: V, slots: Slots): V {
  if (slots.size === 0) return view;
  const to = (id: string) => slots.get(id) ?? id;
  return { ...view, cards: view.cards.map((c) => (slots.has(c.id) ? { ...c, id: to(c.id) } : c)), edges: view.edges.map((e) => ({ ...e, from: to(e.from), to: to(e.to) })) };
}

/** A layout of places turned back into one of cards: each place's box and lines carry the Pod that holds it. */
export function unplaceLayout(layout: MapLayout, slots: Slots): MapLayout {
  if (slots.size === 0) return layout;
  const back = new Map([...slots].map(([id, slot]) => [slot, id]));
  const to = (id: string) => back.get(id) ?? id;
  const boxes = new Map([...layout.boxes].map(([id, b]) => [to(id), { ...b, id: to(id) }]));
  const edges = layout.edges.map((e) => {
    const from = to(e.from);
    const end = to(e.to);
    return from === e.from && end === e.to ? e : { ...e, from, to: end, key: [from, end].sort(byText).join("\u0000") };
  });
  return { ...layout, boxes, edges };
}

/** From this many Pods under one owner, they stand in a framed grid with one line to the frame, not a line each. */
export const POD_FRAME_FROM = 7;
/** Columns of a Pod grid: four fill a desktop pane at the opening zoom. */
const FRAME_COLUMNS = 4;
const FRAME_PAD = 20;
/** Room above the grid for the frame's heading. */
const FRAME_TOP = 48;
const FRAME_GAP = 20;

interface PodFrame {
  id: string;
  parent: string;
  members: string[];
}

function frameColumns(n: number): number {
  return Math.max(1, Math.min(FRAME_COLUMNS, Math.ceil(Math.sqrt(n))));
}

function frameSize(n: number): { w: number; h: number } {
  const columns = frameColumns(n);
  const rows = Math.ceil(n / columns);
  return { w: FRAME_PAD * 2 + columns * NODE_W + (columns - 1) * FRAME_GAP, h: FRAME_TOP + FRAME_PAD + rows * NODE_H + (rows - 1) * FRAME_GAP };
}

/** Owners with `POD_FRAME_FROM` or more placed Pods whose only line is the one from that owner. */
function podFrames(ids: string[], edges: KubernetesTopologyEdge[]): PodFrame[] {
  const lines = new Map<string, number>();
  for (const e of edges) for (const id of [e.from, e.to]) lines.set(id, (lines.get(id) ?? 0) + 1);
  const groups = new Map<string, string[]>();
  for (const id of ids) {
    const parent = slotParent(id);
    if (parent === null || lines.get(id) !== 1 || !edges.some((e) => e.from === parent && e.to === id)) continue;
    groups.set(parent, [...(groups.get(parent) ?? []), id]);
  }
  return [...groups]
    .filter(([, members]) => members.length >= POD_FRAME_FROM)
    .map(([parent, members]) => ({ id: `frame:${parent}`, parent, members: members.sort(byText) }));
}

/** Each frame's Pods in its grid, place order, row by row; the frame drawn round them in place of the box laid out for it. */
function fillFrames(plan: MapLayout, framed: PodFrame[]): MapLayout {
  if (framed.length === 0) return plan;
  const boxes = new Map(plan.boxes);
  const frames: MapFrame[] = [...plan.frames];
  for (const f of framed) {
    const box = boxes.get(f.id);
    if (!box) continue;
    boxes.delete(f.id);
    const columns = frameColumns(f.members.length);
    f.members.forEach((id, i) => {
      boxes.set(id, { id, x: box.x + FRAME_PAD + (i % columns) * (NODE_W + FRAME_GAP), y: box.y + FRAME_TOP + Math.floor(i / columns) * (NODE_H + FRAME_GAP), w: NODE_W, h: NODE_H });
    });
    frames.push({ ...box, title: "Pods", heading: f.id });
  }
  return { ...plan, boxes, frames };
}

/** Links joining the same two cards, whichever way they point, as one line with a count. */
export function bundleEdges(edges: KubernetesTopologyEdge[]): LineBundle[] {
  const groups = new Map<string, KubernetesTopologyEdge[]>();
  for (const e of edges) {
    const key = [e.from, e.to].sort(byText).join("\u0000");
    groups.set(key, [...(groups.get(key) ?? []), e]);
  }
  return [...groups].map(([key, group]) => {
    const count = group.reduce((n, e) => n + Math.max(1, e.count ?? 1), 0);
    const words = [...new Set(group.map((e) => VERB[e.type] ?? e.type))];
    const base = words.length <= 2 ? words.join(", ") : `${words.length} kinds of link`;
    return {
      key,
      from: group[0].from,
      to: group[0].to,
      label: count > 1 ? `${base} · ${count}` : base,
      title: words.join(", "),
      kind: strongestFamily(group.map((e) => lineFamily(e.type, e.not_read))),
      count,
    };
  });
}

/** More lines than this on one card draw thin and faint, so a fan of them reads as one light spray, not a solid band. */
export const CROWDED_LINES = 12;

/** A bundled line, marked when one of its cards has more lines than `CROWDED_LINES`. */
export type KubernetesLine = LineBundle & { crowded?: boolean };

/** Mark every line of a card that has more than `CROWDED_LINES` of them. */
export function markCrowded(bundles: LineBundle[]): KubernetesLine[] {
  const lines = new Map<string, number>();
  for (const b of bundles) for (const id of [b.from, b.to]) lines.set(id, (lines.get(id) ?? 0) + 1);
  return bundles.map((b) => ((lines.get(b.from) ?? 0) > CROWDED_LINES || (lines.get(b.to) ?? 0) > CROWDED_LINES ? { ...b, crowded: true } : b));
}

/** Most columns the grid of cards with no line takes: five at the readable zoom fill a desktop pane. */
const WIDE_COLUMNS = 5;
const GRID_GAP = 20;

/**
 * Columns for the grid of cards with no line: at least `base`, and more for
 * a long grid (a kind filter's 143 Deployments), up to the near-square that
 * fills a wide pane instead of a tall strip down its left side.
 */
export function looseColumns(loose: number, base: number): number {
  const square = Math.ceil(Math.sqrt((loose * (NODE_H + GRID_GAP)) / (NODE_W + GRID_GAP)));
  return Math.max(base, Math.min(WIDE_COLUMNS, square));
}

/** The map for one level. Focus puts what points at the resource on its left and what it points at on its right. */
export function layoutView(view: LayoutInput, direction: Direction = "LR"): MapLayout {
  const { cards, edges } = stableOrder(view);
  const ids = cards.map((n) => n.id);
  if (view.level === "focus" && view.ref) {
    const root = resourceCardId(view.ref);
    const framed = podFrames(ids, edges);
    const inFrame = new Set(framed.flatMap((f) => f.members));
    const placed = [...ids.filter((id) => !inFrame.has(id)), ...framed.map((f) => f.id)];
    const lines = [...edges.filter((e) => !inFrame.has(e.from) && !inFrame.has(e.to)), ...framed.map((f): KubernetesTopologyEdge => ({ from: f.parent, to: f.id, type: "owns" }))];
    const bundles = markCrowded(bundleEdges(lines));
    const depth = hopDepth(new Set(placed), lines, root, true);
    const sizes = new Map(framed.map((f) => [f.id, frameSize(f.members.length)]));
    const plan = layLines(placed, bundles, depth, 3, direction, sizes);
    return { ...fillFrames(plan, framed), center: ids.includes(root) ? root : undefined };
  }
  const bundles = markCrowded(bundleEdges(edges));
  const linked = new Set(bundles.flatMap((b) => [b.from, b.to]));
  const loose = ids.filter((id) => !linked.has(id)).length;
  return layLines(ids, bundles, null, looseColumns(loose, view.level === "namespaces" ? 4 : 3), direction);
}

/**
 * From this many cards a level is laid out as a grid instead of by dagre:
 * dagre's placement slows down past a few hundred cards, and that many apps
 * read best as a field of tiles fitted to the view.
 */
export const GRID_FROM = 200;

const GRID_MARGIN = 24;
/** Space between two bands of the grid layout, for the lines that cross it. */
const BAND_GAP = 96;
/** A grid about this much wider than tall fills a desktop pane. */
const GRID_ASPECT = 1.6;

/** Columns of a grid of `n` cards about `GRID_ASPECT` times wider than tall. */
export function gridColumns(n: number): number {
  return Math.max(1, Math.ceil(Math.sqrt((n * GRID_ASPECT * (NODE_H + GRID_GAP)) / (NODE_W + GRID_GAP))));
}

/**
 * Focus's ids in bands by signed hop from `root`, left to right: what points
 * at the root on its left, what it points at on its right; cards no link
 * reaches come last. A breadth-first walk over links read once into a
 * neighbour list, so a few thousand cards band at once.
 */
export function hopBands(ids: string[], links: Array<{ from: string; to: string }>, root: string): string[][] {
  const present = new Set(ids);
  const next = new Map<string, Array<{ id: string; out: boolean }>>();
  const add = (at: string, id: string, out: boolean) => {
    const list = next.get(at);
    if (list) list.push({ id, out });
    else next.set(at, [{ id, out }]);
  };
  for (const l of links) {
    const { from, to } = l;
    if (!present.has(from) || !present.has(to)) continue;
    add(from, to, true);
    add(to, from, false);
  }
  const depth = new Map<string, number>();
  if (present.has(root)) {
    depth.set(root, 0);
    const queue = [root];
    for (let head = 0; head < queue.length; head++) {
      const at = queue[head];
      const d = depth.get(at) ?? 0;
      for (const n of next.get(at) ?? []) {
        if (depth.has(n.id)) continue;
        depth.set(n.id, d + (d > 0 ? 1 : d < 0 ? -1 : n.out ? 1 : -1));
        queue.push(n.id);
      }
    }
  }
  const byDepth = new Map<number, string[]>();
  for (const id of ids) {
    const d = depth.get(id) ?? Number.MAX_SAFE_INTEGER;
    const band = byDepth.get(d);
    if (band) band.push(id);
    else byDepth.set(d, [id]);
  }
  return [...byDepth].sort((a, b) => a[0] - b[0]).map(([, band]) => band);
}

/** The ids in bands, left to right: at Focus one band per hop, else the linked resources (entry points) then everything else. */
function gridBands(view: LayoutInput, ids: string[], bundles: LineBundle[]): string[][] {
  if (view.level === "focus" && view.ref) return hopBands(ids, bundles, resourceCardId(view.ref));
  const linked = new Set(bundles.flatMap((b) => [b.from, b.to]));
  const entries = ids.filter((id) => id.startsWith("res:") && linked.has(id));
  const taken = new Set(entries);
  return [entries, ids.filter((id) => !taken.has(id))].filter((band) => band.length > 0);
}

/**
 * A large level as bands of cards left to right, each band a grid about as
 * wide as tall, so the whole map fits a pane. Lines are plain curves between
 * the cards; their words follow the pointer. Every step is linear or close
 * to it, so a few thousand cards lay out at once.
 */
export function gridLayout(view: LayoutInput): MapLayout {
  const { cards, edges } = stableOrder(view);
  const ids = cards.map((n) => n.id);
  const bundles = markCrowded(bundleEdges(edges));
  const boxes = new Map<string, Box>();
  let x = GRID_MARGIN;
  let bottom = GRID_MARGIN;
  for (const band of gridBands(view, ids, bundles)) {
    const columns = gridColumns(band.length);
    band.forEach((id, i) => {
      const box = { id, x: x + (i % columns) * (NODE_W + GRID_GAP), y: GRID_MARGIN + Math.floor(i / columns) * (NODE_H + GRID_GAP), w: NODE_W, h: NODE_H };
      boxes.set(id, box);
      bottom = Math.max(bottom, box.y + NODE_H);
    });
    x += Math.min(columns, band.length) * (NODE_W + GRID_GAP) - GRID_GAP + BAND_GAP;
  }
  const lines: MapEdge[] = [];
  for (const b of bundles) {
    const from = boxes.get(b.from);
    const to = boxes.get(b.to);
    if (!from || !to) continue;
    const points = routeBetween(from, to, []);
    const loop = Math.abs(from.x - to.x) < NODE_W / 2;
    const [bx, by] = curvePoint(points, 0.5, loop);
    lines.push({ ...b, path: curvePath(points, loop), mid: null, badge: [Math.round(bx), Math.round(by)] });
  }
  const center = view.level === "focus" && view.ref && boxes.has(resourceCardId(view.ref)) ? resourceCardId(view.ref) : undefined;
  return { width: Math.max(GRID_MARGIN * 2, x - BAND_GAP + GRID_MARGIN), height: bottom + GRID_MARGIN, boxes, edges: lines, frames: [], center, direction: "LR" };
}
