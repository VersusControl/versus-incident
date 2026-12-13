import { curvePath, curvePoint, layered, routeBetween, type LayeredEdge, type Pt } from "./dagreLayout";
import { labelWidth, NODE_H, NODE_W, type Box, type Direction, type MapEdge, type MapLayout, type Sides } from "./viewport";

// Cards of one size in columns, and the lines between them: smooth curves
// from the right side of one card to the left side of the next, each with a
// count where several links share it and hover words placed clear of every
// card. Pure functions: the same input always draws the same map.

const NODESEP = 20;
const RANKSEP = 96;

/** Links between the same two cards, already merged into one line by the page. */
export interface LineBundle {
  key: string;
  from: string;
  to: string;
  label: string;
  title: string;
  kind: string;
  sides?: Sides;
  count: number;
}

/**
 * Distance from `root` over the links, ignoring direction. With `signed`,
 * what points at a node sits on the negative side, so callers of the root
 * stand left of it and what it calls stands right.
 */
export function hopDepth(ids: Set<string>, links: Array<{ from: string; to: string }>, root: string, signed = false): Map<string, number> {
  const depth = new Map<string, number>();
  if (!ids.has(root)) return depth;
  depth.set(root, 0);
  const queue = [root];
  while (queue.length > 0) {
    const at = queue.shift() as string;
    const d = depth.get(at) ?? 0;
    for (const l of links) {
      const out = l.from === at ? l.to : null;
      const back = l.to === at ? l.from : null;
      const next = out ?? back;
      if (!next || !ids.has(next) || depth.has(next)) continue;
      const step = !signed ? 1 : d > 0 ? 1 : d < 0 ? -1 : out ? 1 : -1;
      depth.set(next, signed ? d + step : d + 1);
      queue.push(next);
    }
  }
  return depth;
}

/** Order a line for ranking: lower depth on the left. */
function orient(b: LineBundle, depth: Map<string, number>): LayeredEdge {
  const df = depth.get(b.from);
  const dt = depth.get(b.to);
  if (df === undefined || dt === undefined || df === dt) return { key: b.key, from: b.from, to: b.to };
  return df < dt ? { key: b.key, from: b.from, to: b.to } : { key: b.key, from: b.to, to: b.from };
}

interface Routed {
  bundle: LineBundle;
  points: Pt[];
  loop: boolean;
}

const BADGE_R = 10;
const LABEL_H = 20;
/** Clear space kept between hover words and any card. */
const LABEL_MARGIN = 4;
/** Where along a line its count and words may sit, best first: the middle, then out toward the ends. */
const SPOTS = [0.5, 0.42, 0.58, 0.34, 0.66, 0.26, 0.74, 0.18, 0.82];

function hits(b: { x: number; y: number; w: number; h: number }, x0: number, y0: number, x1: number, y1: number): boolean {
  return x0 < b.x + b.w && x1 > b.x && y0 < b.y + b.h && y1 > b.y;
}

/**
 * Turn routed lines into drawn edges: the path, a count badge placed where
 * it covers no card, no other badge and no other line, and the hover words
 * placed where they cover no card. `across` swaps a label's width and
 * height, for a layout that is transposed afterwards (top to bottom).
 */
function withMarks(routed: Routed[], boxes: Map<string, Box>, across = false): { edges: MapEdge[]; extent: { x1: number; y1: number } } {
  const cards = [...boxes.values()];
  const samples = routed.map((r) => Array.from({ length: 25 }, (_, i) => curvePoint(r.points, i / 24, r.loop)));
  let x1 = 0;
  let y1 = 0;
  for (const line of samples) for (const [x, y] of line) {
    x1 = Math.max(x1, x);
    y1 = Math.max(y1, y);
  }
  const badges: Pt[] = [];
  const edges = routed.map((r, i) => {
    const at = (t: number) => curvePoint(r.points, t, r.loop);
    let badge = at(0.5);
    if (r.bundle.count > 1) {
      const clear = (c: Pt) =>
        !cards.some((b) => hits(b, c[0] - BADGE_R, c[1] - BADGE_R, c[0] + BADGE_R, c[1] + BADGE_R)) &&
        !badges.some((o) => Math.hypot(o[0] - c[0], o[1] - c[1]) < BADGE_R * 2 + 4) &&
        !samples.some((line, j) => j !== i && line.some(([x, y]) => Math.hypot(x - c[0], y - c[1]) < BADGE_R + 2));
      badge = SPOTS.map(at).find(clear) ?? SPOTS.map(at).find((c) => !cards.some((b) => hits(b, c[0] - BADGE_R, c[1] - BADGE_R, c[0] + BADGE_R, c[1] + BADGE_R))) ?? badge;
      badges.push(badge);
    }
    const [w, h] = across ? [LABEL_H, labelWidth(r.bundle.label)] : [labelWidth(r.bundle.label), LABEL_H];
    const m = LABEL_MARGIN;
    const free = (c: Pt) => !cards.some((b) => hits(b, c[0] - w / 2 - m, c[1] - h / 2 - m, c[0] + w / 2 + m, c[1] + h / 2 + m));
    const spots = SPOTS.map(at);
    // The words avoid the count, and sit just above or below the line when the gap is too narrow.
    const nudged = [0, -14, 14, -28, 28, -42, 42].flatMap((dy) => spots.map((c): Pt => (across ? [c[0] + dy, c[1]] : [c[0], c[1] + dy])));
    const mid =
      nudged.find((c) => free(c) && (r.bundle.count <= 1 || Math.hypot(c[0] - badge[0], c[1] - badge[1]) > BADGE_R + LABEL_H)) ??
      nudged.find(free) ??
      null;
    const round = (p: Pt): Pt => [Math.round(p[0]), Math.round(p[1])];
    return { ...r.bundle, path: curvePath(r.points, r.loop), mid: mid && round(mid), badge: round(badge) };
  });
  return { edges, extent: { x1, y1 } };
}

/** Swap x and y in every coordinate pair of an SVG path made of M and C commands. */
function transposePath(d: string): string {
  const parts = d.split(" ");
  const out: string[] = [];
  for (let i = 0; i < parts.length; i++) {
    if (/^[A-Z]$/.test(parts[i])) {
      out.push(parts[i]);
      continue;
    }
    out.push(parts[i + 1], parts[i]);
    i++;
  }
  return out.join(" ");
}

/**
 * Lay out cards of one size and their bundled lines. With `depth`, a lower
 * depth stands left. Top to bottom is the left-to-right layout of the same
 * graph with x and y swapped: cards keep their size, lines leave the bottom
 * of one card and enter the top of the next, and the grid of cards with no
 * line moves beside the graph. `sizes` gives a box of another size (a frame
 * the page fills with cards itself), as drawn whichever way the map runs.
 */
export function layLines(ids: string[], bundles: LineBundle[], depth: Map<string, number> | null, looseColumns: number, direction: Direction = "LR", sizes?: Map<string, { w: number; h: number }>): MapLayout {
  const tb = direction === "TB";
  const ranked = bundles.map((b) => (depth ? orient(b, depth) : { key: b.key, from: b.from, to: b.to }));
  const [w, h] = tb ? [NODE_H, NODE_W] : [NODE_W, NODE_H];
  const sized = (id: string) => {
    const s = sizes?.get(id);
    if (!s) return { id, w, h };
    return tb ? { id, w: s.h, h: s.w } : { id, w: s.w, h: s.h };
  };
  const r = layered(
    ids.map(sized),
    ranked,
    // Top to bottom, a rank gap is between rows: as tall as the gap between columns needs.
    { nodesep: tb ? NODESEP * 2 : NODESEP, ranksep: RANKSEP, looseColumns },
  );
  const routed: Routed[] = [];
  bundles.forEach((b) => {
    const a = r.boxes.get(b.from);
    const c = r.boxes.get(b.to);
    if (!a || !c) return;
    routed.push({ bundle: b, points: routeBetween(a, c, r.waypoints.get(b.key) ?? []), loop: Math.abs(a.x - c.x) < w / 2 });
  });
  const marked = withMarks(routed, r.boxes, tb);
  // A line never leaves the map: the map grows to hold its furthest bend.
  const width = Math.max(r.width, Math.ceil(marked.extent.x1) + 24);
  const height = Math.max(r.height, Math.ceil(marked.extent.y1) + 24);
  if (!tb) return { width, height, boxes: r.boxes, edges: marked.edges, frames: [], direction };
  const edges = marked.edges.map((e) => ({ ...e, path: transposePath(e.path), mid: e.mid && ([e.mid[1], e.mid[0]] as Pt), badge: [e.badge[1], e.badge[0]] as Pt }));
  const boxes = new Map([...r.boxes].map(([id, b]) => [id, { id, x: b.y, y: b.x, w: b.h, h: b.w }]));
  return { width: height, height: width, boxes, edges, frames: [], direction };
}
