import dagre from "@dagrejs/dagre";

// Left-to-right layered placement by dagre. dagre ranks the cards into
// columns, orders each column to cut crossings, and gives a line that skips
// columns a waypoint in the gap of every column it passes, so it never runs
// under a card. We keep those waypoints and draw smooth curves through them
// (see curvePath). Cards with no line are not handed to dagre (it would
// stack them all in one column): they stand in a grid under the graph.

export type Pt = [number, number];

export interface LayeredNode {
  id: string;
  w: number;
  h: number;
}

export interface LayeredEdge {
  key: string;
  /** The left end: dagre ranks `from` before `to`. */
  from: string;
  to: string;
  /**
   * The two ends belong in one column (two spokes of a hub). The line is
   * left out of the ranking and drawn as a loop on the column's right side.
   */
  sameRank?: boolean;
  /** Only a ranking constraint (keeps `to` right of `from`); never drawn. */
  hidden?: boolean;
}

export interface LayeredBox {
  id: string;
  x: number;
  y: number;
  w: number;
  h: number;
}

export interface LayeredOptions {
  nodesep: number;
  ranksep: number;
  /** Space kept clear round the graph, for frames and their titles. */
  marginx?: number;
  marginy?: number;
  /** Columns of the grid that holds cards with no line. */
  looseColumns?: number;
  /** dagre's ranker; "longest-path" keeps every card as far left as its links allow. */
  ranker?: "network-simplex" | "tight-tree" | "longest-path";
}

export interface LayeredResult {
  width: number;
  height: number;
  boxes: Map<string, LayeredBox>;
  /** Each drawn line's waypoints between its ends, left to right; empty for a line between neighbouring columns. */
  waypoints: Map<string, Pt[]>;
}

const MARGIN = 24;
const LOOSE_GAP = 20;

export function layered(nodes: LayeredNode[], edges: LayeredEdge[], opts: LayeredOptions): LayeredResult {
  const marginx = opts.marginx ?? MARGIN;
  const marginy = opts.marginy ?? MARGIN;
  const ranked = edges.filter((e) => !e.sameRank && e.from !== e.to);
  // A card counts as linked by a drawn line only; a ranking-only line never pulls a loose card into the graph.
  const linked = new Set(edges.filter((e) => !e.hidden).flatMap((e) => [e.from, e.to]));
  const placed = nodes.filter((n) => linked.has(n.id));
  const loose = nodes.filter((n) => !linked.has(n.id));
  const placedIds = new Set(placed.map((n) => n.id));

  const boxes = new Map<string, LayeredBox>();
  const waypoints = new Map<string, Pt[]>();
  let width = 0;
  let height = 0;
  if (placed.length > 0) {
    const g = new dagre.graphlib.Graph({ multigraph: true });
    g.setGraph({ rankdir: "LR", nodesep: opts.nodesep, ranksep: opts.ranksep, edgesep: 12, marginx, marginy, ranker: opts.ranker ?? "network-simplex" });
    g.setDefaultEdgeLabel(() => ({}));
    for (const n of placed) g.setNode(n.id, { width: n.w, height: n.h });
    for (const e of ranked) {
      if (!placedIds.has(e.from) || !placedIds.has(e.to)) continue;
      g.setEdge(e.from, e.to, { weight: e.hidden ? 0 : 1, minlen: 1 }, e.key);
    }
    dagre.layout(g);
    for (const n of placed) {
      const v = g.node(n.id);
      boxes.set(n.id, { id: n.id, x: Math.round(v.x - n.w / 2), y: Math.round(v.y - n.h / 2), w: n.w, h: n.h });
    }
    // dagre also puts points half way between ranks (it doubles ranks to make room for labels);
    // only those in a column of cards are waypoints, where the line must pass between two cards.
    const columns = [...new Set([...boxes.values()].map((b) => b.x + b.w / 2))];
    for (const e of ranked) {
      if (e.hidden) continue;
      const v = g.edge({ v: e.from, w: e.to, name: e.key });
      const a = boxes.get(e.from);
      const b = boxes.get(e.to);
      if (!v || !a || !b) continue;
      // dagre's ends sit on the card borders; only the waypoints in the
      // columns between the two cards matter.
      const [left, right] = a.x <= b.x ? [a, b] : [b, a];
      const pts = ((v.points ?? []) as Array<{ x: number; y: number }>)
        .map((p): Pt => [Math.round(p.x), Math.round(p.y)])
        .filter(([x]) => x > left.x + left.w && x < right.x && columns.some((c) => Math.abs(c - x) < 2))
        .sort((p, q) => p[0] - q[0]);
      waypoints.set(e.key, pts);
    }
    const size = g.graph();
    width = Math.ceil(size.width ?? 0);
    height = Math.ceil(size.height ?? 0);
  }
  for (const e of edges) if (e.sameRank && !e.hidden) waypoints.set(e.key, []);

  if (loose.length > 0) {
    const cols = Math.max(1, Math.min(opts.looseColumns ?? 3, loose.length));
    const colW = Math.max(...loose.map((n) => n.w));
    const rowH = Math.max(...loose.map((n) => n.h));
    const top = placed.length > 0 ? height - marginy + LOOSE_GAP * 2 : marginy;
    loose.forEach((n, i) => {
      boxes.set(n.id, { id: n.id, x: marginx + (i % cols) * (colW + LOOSE_GAP), y: top + Math.floor(i / cols) * (rowH + LOOSE_GAP), w: n.w, h: n.h });
    });
    const rows = Math.ceil(loose.length / cols);
    height = top + rows * (rowH + LOOSE_GAP) - LOOSE_GAP + marginy;
    width = Math.max(width, marginx * 2 + cols * (colW + LOOSE_GAP) - LOOSE_GAP);
  }
  return { width, height, boxes, waypoints };
}

/**
 * A smooth line from the right side of the left card to the left side of
 * the right card. A waypoint stands in a gap of a column the line crosses:
 * the line runs level through that column (from its left edge to its right
 * edge at the waypoint's height) and bends only in the open space between
 * columns, so a bend never sweeps across a card.
 */
export function routeBetween(a: LayeredBox, b: LayeredBox, waypoints: Pt[]): Pt[] {
  const [left, right] = a.x <= b.x ? [a, b] : [b, a];
  if (right.x < left.x + left.w) {
    // One column (or overlapping): a loop out of the right side of both.
    return [
      [left.x + left.w, left.y + left.h / 2],
      [right.x + right.w, right.y + right.h / 2],
    ];
  }
  // Columns are as wide as the cards in them; every card is one size.
  const half = left.w / 2;
  const through = waypoints.flatMap(([x, y]): Pt[] => [
    [x - half, y],
    [x + half, y],
  ]);
  return [[left.x + left.w, left.y + left.h / 2], ...through, [right.x, right.y + right.h / 2]];
}

/** How far a loop between two cards of one column reaches past their right side: inside the gap to the next column. */
function loopReach(dy: number): number {
  return Math.min(56, 28 + Math.abs(dy) * 0.15);
}

/** SVG path data through the points; a loop when `loop` (both ends on one column's right side). */
export function curvePath(points: Pt[], loop = false): string {
  if (points.length < 2) return "";
  const [s, t] = [points[0], points[points.length - 1]];
  if (loop) {
    const x = Math.max(s[0], t[0]) + loopReach(t[1] - s[1]);
    return `M ${s[0]} ${s[1]} C ${x} ${s[1]} ${x} ${t[1]} ${t[0]} ${t[1]}`;
  }
  let d = `M ${points[0][0]} ${points[0][1]}`;
  for (let i = 1; i < points.length; i++) {
    const p = points[i - 1];
    const q = points[i];
    // A run straight down a gap is drawn straight; every other step leaves and arrives level.
    if (Math.abs(q[0] - p[0]) < 1) {
      d += ` C ${p[0]} ${p[1]} ${q[0]} ${q[1]} ${q[0]} ${q[1]}`;
      continue;
    }
    const dx = Math.max(24, (q[0] - p[0]) / 2);
    d += ` C ${p[0] + dx} ${p[1]} ${q[0] - dx} ${q[1]} ${q[0]} ${q[1]}`;
  }
  return d;
}

/** Where a line's label and count sit: the middle of the middle step, or the loop's far point. */
export function curveMiddle(points: Pt[], loop = false): Pt {
  if (points.length < 2) return points[0] ?? [0, 0];
  const [s, t] = [points[0], points[points.length - 1]];
  if (loop) {
    // A cubic whose two handles reach x sits at three quarters of x at t = 0.5.
    return [Math.round(Math.max(s[0], t[0]) + loopReach(t[1] - s[1]) * 0.75), Math.round((s[1] + t[1]) / 2)];
  }
  const steps = points.length - 1;
  if (steps % 2 === 0) return points[steps / 2];
  const p = points[(steps - 1) / 2];
  const q = points[(steps + 1) / 2];
  // A cubic with level ends is at the halfway point of its two ends at t = 0.5.
  return [Math.round((p[0] + q[0]) / 2), Math.round((p[1] + q[1]) / 2)];
}

/** The point at `t` (0 to 1, spread evenly over the steps) along the curve `curvePath` draws through the points. */
export function curvePoint(points: Pt[], t: number, loop = false): Pt {
  if (points.length < 2) return points[0] ?? [0, 0];
  const cubic = (p: Pt, c1: Pt, c2: Pt, q: Pt, u: number): Pt => {
    const v = 1 - u;
    return [
      v * v * v * p[0] + 3 * v * v * u * c1[0] + 3 * v * u * u * c2[0] + u * u * u * q[0],
      v * v * v * p[1] + 3 * v * v * u * c1[1] + 3 * v * u * u * c2[1] + u * u * u * q[1],
    ];
  };
  const [s, e] = [points[0], points[points.length - 1]];
  if (loop) {
    const x = Math.max(s[0], e[0]) + loopReach(e[1] - s[1]);
    return cubic(s, [x, s[1]], [x, e[1]], e, t);
  }
  const steps = points.length - 1;
  const at = Math.min(steps - 1e-9, Math.max(0, t * steps));
  const i = Math.floor(at);
  const p = points[i];
  const q = points[i + 1];
  if (Math.abs(q[0] - p[0]) < 1) return cubic(p, p, q, q, at - i);
  const dx = Math.max(24, (q[0] - p[0]) / 2);
  return cubic(p, [p[0] + dx, p[1]], [q[0] - dx, q[1]], q, at - i);
}
