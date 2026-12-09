import type { RelationKind, TopologyLink, TopologyNode } from "@/lib/awsEstate";
import { accountDisplay, fmtNumber, linkLabel, linkSides } from "@/lib/awsEstate";
import { curvePath, curvePoint, layered, routeBetween, type LayeredEdge, type Pt } from "./dagreLayout";

// The three Topology levels as a left-to-right map: cards of one size in
// columns, smooth lines from the right side of one card to the left side of
// the next. Links between the same two cards are one line with a count.
// Pure functions of the answer: the same answer always draws the same map,
// and the page lays it out once per answer, not on every render.

export interface Box {
  id: string;
  x: number;
  y: number;
  w: number;
  h: number;
}

/** Line style: how a link is known and who saw it. One side wins over kind. */
export type Sides = "both" | "one";

export function linkStyle(kind: RelationKind, sides: Sides): { tone: "plain" | "warn"; dash?: string; name: string } {
  if (sides === "one") return { tone: "warn", dash: "6 4", name: "seen from one side" };
  if (kind === "may_access") return { tone: "plain", dash: "2 4", name: "may access" };
  if (kind === "inferred") return { tone: "plain", dash: "6 4", name: "inferred" };
  return { tone: "plain", name: "configured" };
}

export interface MapEdge {
  key: string;
  /** The ends as the server named the first link; drawing may run either way. */
  from: string;
  to: string;
  /** The words shown on hover or selection; `title` holds every kind. */
  label: string;
  title: string;
  kind: RelationKind;
  sides: Sides;
  /** Links bundled into this line (or accounts reached, for a line to Other accounts). */
  count: number;
  /** SVG path data, in map pixels. */
  path: string;
  /**
   * Where the words sit on hover: on the line, clear of every card. Null when
   * no spot along the line is clear; the words then follow the pointer.
   */
  mid: Pt | null;
  /** Where the count sits: on the line, clear of cards, other counts and other lines. */
  badge: Pt;
}

export interface MapFrame extends Box {
  title: string;
  heading: "organization" | "other-accounts";
}

export interface MapLayout {
  width: number;
  height: number;
  boxes: Map<string, Box>;
  edges: MapEdge[];
  frames: MapFrame[];
  /** The card the map opens centred on (Focus). */
  center?: string;
  /** Left to right, or top to bottom when that fits a narrow view better. */
  direction?: Direction;
}

/** The way ranks run: columns left to right, or rows top to bottom. */
export type Direction = "LR" | "TB";

/** Every card is one size, so columns line up and names truncate the same way. */
export const NODE_W = 288;
export const NODE_H = 88;
const NODESEP = 20;
const RANKSEP = 96;

interface Bundle {
  key: string;
  from: string;
  to: string;
  label: string;
  title: string;
  kind: RelationKind;
  sides: Sides;
  count: number;
}

/**
 * A link's words on the map: the kind, then its count after a dot ("In
 * subnet · 3"); a count the read capped reads as a lower bound ("Security
 * group · 2+" for "more than 1"). A link read by several calls keeps each
 * call's count ("KMS key 2, ECR repository 1").
 */
export function mapWords(l: TopologyLink, style: "summary" | "detail", fromType = ""): string {
  if (Object.values(l.sources ?? {}).filter((n) => n > 0).length > 1) return linkLabel(l, style, fromType);
  const base = linkLabel({ ...l, count: 1, count_capped: false }, style, fromType);
  if (l.count_capped) return `${base} · ${fmtNumber(l.count + 1)}+`;
  return l.count > 1 ? `${base} · ${fmtNumber(l.count)}` : base;
}

/**
 * Links joining the same two cards become one line that names its kinds, so
 * lines never stack: "Resource share · Transit gateway", or "5 kinds of link"
 * with every kind in the hover title, and the number of links as its count.
 */
export function bundleLinks(links: TopologyLink[], present: Set<string>, style: "summary" | "detail", typeOf: (id: string) => string = () => ""): Bundle[] {
  const groups = new Map<string, TopologyLink[]>();
  for (const l of links) {
    if (l.from === l.to || !present.has(l.from) || !present.has(l.to)) continue;
    const key = [l.from, l.to].sort().join("\u0000");
    groups.set(key, [...(groups.get(key) ?? []), l]);
  }
  return [...groups].map(([key, group]) => {
    const words = group.map((l) => mapWords(l, style, typeOf(l.from)));
    const kinds = new Set(group.map((l) => l.kind));
    return {
      key,
      from: group[0].from,
      to: group[0].to,
      label: words.length <= 2 ? words.join(", ") : `${words.length} kinds of link`,
      title: words.join(", "),
      kind: kinds.size === 1 ? group[0].kind : "configured",
      sides: group.some((l) => linkSides(l) === "one") ? "one" : "both",
      count: group.length,
    };
  });
}

/**
 * Distance from `root` over the links, ignoring direction. With `signed`,
 * what points at a node sits on the negative side, so callers of the root
 * stand left of it and what it calls stands right.
 */
export function hopDepth(ids: Set<string>, links: TopologyLink[], root: string, signed = false): Map<string, number> {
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
function orient(b: Bundle, depth: Map<string, number>, sameColumn = false): LayeredEdge {
  const df = depth.get(b.from);
  const dt = depth.get(b.to);
  if (df === undefined || dt === undefined) return { key: b.key, from: b.from, to: b.to };
  // Equal depth. In Focus (a subnet and its VPC) the link's own direction
  // ranks them, so it runs left to right between columns. On Accounts the
  // spokes of one hub stay in one column (`sameColumn`), so the overview
  // stays narrow enough to read whole; their links are short arcs beside it.
  if (df === dt) return sameColumn ? { key: b.key, from: b.from, to: b.to, sameRank: true } : { key: b.key, from: b.from, to: b.to };
  return df < dt ? { key: b.key, from: b.from, to: b.to } : { key: b.key, from: b.to, to: b.from };
}

interface Routed {
  bundle: Bundle;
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
 * Where words that follow the pointer sit (their top-left, in map pixels):
 * below and right of the pointer, else the first other corner, a little
 * further out each round, that covers no card. Nothing clear nearby keeps
 * the first spot.
 */
export function besidePointer(p: { x: number; y: number }, w: number, boxes: { x: number; y: number; w: number; h: number }[]): { x: number; y: number } {
  const h = 20;
  const spots = [0, 24, 48, 96].flatMap((d) => [
    { x: p.x + 12, y: p.y + 16 + d },
    { x: p.x + 12, y: p.y - 16 - h - d },
    { x: p.x - 12 - w, y: p.y + 16 + d },
    { x: p.x - 12 - w, y: p.y - 16 - h - d },
  ]);
  const clear = (s: { x: number; y: number }) => !boxes.some((b) => s.x < b.x + b.w && s.x + w > b.x && s.y < b.y + b.h && s.y + h > b.y);
  return spots.find(clear) ?? spots[0];
}

/** The label's width in map pixels at the 11 px pill size. */
export function labelWidth(text: string): number {
  return Math.ceil(text.length * 6) + 18;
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
    // A card's whole box, its links included, is off-limits, with a small margin round it.
    const m = LABEL_MARGIN;
    const free = (c: Pt) => !cards.some((b) => hits(b, c[0] - w / 2 - m, c[1] - h / 2 - m, c[0] + w / 2 + m, c[1] + h / 2 + m));
    const spots = SPOTS.map(at);
    // The words avoid the count: they sit beside it when both would share the middle.
    // Words too wide for the gap between two columns sit just above or below the line instead,
    // still clear of every card (and of its links, such as "Open ›").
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

/** The bounding box of boxes. */
export function bounds(boxes: Box[], id = "bounds"): Box | undefined {
  if (boxes.length === 0) return undefined;
  const x0 = Math.min(...boxes.map((b) => b.x));
  const y0 = Math.min(...boxes.map((b) => b.y));
  const x1 = Math.max(...boxes.map((b) => b.x + b.w));
  const y1 = Math.max(...boxes.map((b) => b.y + b.h));
  return { id, x: x0, y: y0, w: x1 - x0, h: y1 - y0 };
}

/** Lay out cards of one size and their bundled lines. */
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
 * Lay out cards of one size and their bundled lines. Top to bottom is the
 * left-to-right layout of the same graph with x and y swapped: cards keep
 * their size, lines leave the bottom of one card and enter the top of the
 * next, and the grid of cards with no line moves beside the graph.
 */
function layLines(ids: string[], bundles: Bundle[], depth: Map<string, number> | null, looseColumns: number, direction: Direction = "LR"): MapLayout {
  const tb = direction === "TB";
  const ranked = bundles.map((b) => (depth ? orient(b, depth) : { key: b.key, from: b.from, to: b.to }));
  const [w, h] = tb ? [NODE_H, NODE_W] : [NODE_W, NODE_H];
  const r = layered(
    ids.map((id) => ({ id, w, h })),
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

/**
 * Of laid-out candidates, the one that opens largest in `size`: the first
 * (left to right) unless another opens clearly larger. With `whole`, a
 * candidate that would open below that zoom gives way to any that opens
 * larger, so the map opens whole at a readable size when one layout can.
 */
export function pickLayout<T extends MapLayout>(candidates: T[], size: { width: number; height: number }, whole = 0): T {
  const zoom = (c: T) => openingViewport(c, size).zoom;
  return candidates.reduce((best, c) => {
    const [b, z] = [zoom(best), zoom(c)];
    return z > b * 1.15 || (b < whole && z > b) ? c : best;
  });
}

// ---------- Accounts ----------

export const ORG_FRAME = "frame:organization";
/** Accounts opens whole at this zoom or more whenever one of its layouts can. */
export const ACCOUNTS_WHOLE_ZOOM = 0.6;
/** The Other accounts column, a frame its accounts stand in; outward lines end at its side. */
export const OTHER_COLUMN = "column:other-accounts";
const FRAME_PAD = 20;
const FRAME_TITLE = 36;
const FRAME_GAP = 120;
/** The space between the organization frame and Other accounts placed under it. */
const BELOW_GAP = 64;
const COLUMN_GAP = 16;

export interface AccountsLayout extends MapLayout {
  /** Accounts inside the organization frame: connected, or of the same organization. */
  inside: TopologyNode[];
  /** Other accounts and what the reads cannot see, in the column right of the frame. */
  outside: TopologyNode[];
}

/**
 * Connected accounts and those of the same organization sit inside the
 * organization's frame, the hub in the first column and its spokes after
 * it. Every other account stands in the Other accounts column on the right;
 * an account's links to them are one line to that column, counted by how
 * many accounts it reaches, with each account and link in its hover title.
 */
export function layoutAccounts(nodes: TopologyNode[], links: TopologyLink[], placement: "right" | "below" = "right"): AccountsLayout {
  const isInside = (n: TopologyNode) => n.kind === "account" && (n.label === "connected" || n.label === "same_org");
  const inside = nodes.filter(isInside);
  const insideIds = new Set(inside.map((n) => n.id));
  const reach = new Map<string, number>();
  for (const l of links) for (const end of [l.from, l.to]) if (!insideIds.has(end)) reach.set(end, (reach.get(end) ?? 0) + 1);
  // Linked accounts first, then by name, so the column reads the same every time.
  const outside = nodes.filter((n) => !isInside(n)).sort((p, q) => (reach.get(q.id) ?? 0) - (reach.get(p.id) ?? 0) || p.id.localeCompare(q.id));

  // The hub takes the first column and its spokes the next: lines point away from it.
  const degree = new Map<string, number>();
  for (const l of links) if (insideIds.has(l.from) && insideIds.has(l.to)) for (const e of [l.from, l.to]) degree.set(e, (degree.get(e) ?? 0) + 1);
  const hub = inside.find((n) => n.role === "hub")?.id ?? [...degree].sort((p, q) => q[1] - p[1] || p[0].localeCompare(q[0]))[0]?.[0];
  const depth = hub ? hopDepth(insideIds, links.filter((l) => insideIds.has(l.from) && insideIds.has(l.to)), hub) : new Map<string, number>();
  const own = bundleLinks(links, insideIds, "summary");

  const outward = new Map<string, TopologyLink[]>();
  for (const l of links) {
    const fromIn = insideIds.has(l.from);
    const toIn = insideIds.has(l.to);
    if (fromIn === toIn) continue;
    const mine = fromIn ? l.from : l.to;
    outward.set(mine, [...(outward.get(mine) ?? []), l]);
  }
  const nameOf = new Map(nodes.map((n) => [n.id, n.kind === "account" ? accountDisplay({ id: n.account ?? n.id, name: n.name }) : n.description || n.name]));
  const merged: Bundle[] = [...outward].map(([mine, group]) => {
    const far = [...new Set(group.map((l) => (l.from === mine ? l.to : l.from)))];
    const kinds = new Set(group.map((l) => l.kind));
    const detail = far.map((id) => {
      const words = group.filter((l) => l.from === id || l.to === id).map((l) => mapWords(l, "summary"));
      return `${nameOf.get(id) ?? id}: ${words.join(", ")}`;
    });
    return {
      key: `${mine}\u0000${OTHER_COLUMN}`,
      from: mine,
      to: OTHER_COLUMN,
      label: far.length === 1 ? "To 1 other account" : `To ${far.length} other accounts`,
      title: detail.join("; "),
      kind: kinds.size === 1 ? group[0].kind : "configured",
      sides: group.some((l) => linkSides(l) === "one") ? "one" : "both",
      count: far.length,
    };
  });

  // The column goes to dagre as one small sink after every linked account,
  // so an outward line from the hub gets waypoints through the spokes'
  // column gaps; the column itself is placed right of the frame afterwards.
  const ranked: LayeredEdge[] = own.map((b) => orient(b, depth, true));
  const sink = merged.length > 0;
  if (sink) {
    ranked.push(...merged.map((b) => ({ key: b.key, from: b.from, to: OTHER_COLUMN })));
    const linkedInside = new Set(ranked.flatMap((e) => [e.from, e.to]).filter((id) => insideIds.has(id)));
    for (const id of linkedInside) ranked.push({ key: `rank\u0000${id}`, from: id, to: OTHER_COLUMN, hidden: true });
  }
  const loose = inside.filter((n) => !ranked.some((e) => !e.hidden && (e.from === n.id || e.to === n.id)));
  const ranks = new Set(inside.filter((n) => !loose.includes(n)).map((n) => depth.get(n.id) ?? 0)).size;
  const r = layered(
    [...inside.map((n) => ({ id: n.id, w: NODE_W, h: NODE_H })), ...(sink ? [{ id: OTHER_COLUMN, w: NODE_W, h: NODE_H }] : [])],
    ranked,
    {
      nodesep: NODESEP + 4,
      ranksep: RANKSEP,
      marginx: 24 + FRAME_PAD,
      marginy: 24 + FRAME_PAD + FRAME_TITLE,
      // Accounts with no line share the frame in a grid as wide as the linked part.
      looseColumns: Math.max(ranks, Math.min(4, Math.ceil(Math.sqrt(loose.length)))),
    },
  );
  // One column per hop from the hub: the hub first, all its spokes in the
  // next column, and so on. dagre orders each column (its y order); the
  // columns are then set side by side and their cards spaced evenly, and the
  // accounts with no line go in a grid under them.
  const boxes = new Map<string, Box>();
  const looseIds = new Set(loose.map((n) => n.id));
  const linkedInside = inside.filter((n) => !looseIds.has(n.id) && r.boxes.has(n.id));
  const maxDepth = Math.max(0, ...linkedInside.map((n) => depth.get(n.id) ?? 0));
  const columnOf = (id: string) => depth.get(id) ?? Math.min(1, maxDepth);
  const left = 24 + FRAME_PAD;
  const top0 = 24 + FRAME_PAD + FRAME_TITLE;
  const columns = new Map<number, Box[]>();
  for (const n of linkedInside) {
    const d = columnOf(n.id);
    columns.set(d, [...(columns.get(d) ?? []), { ...(r.boxes.get(n.id) as Box) }]);
  }
  const tallest = Math.max(0, ...[...columns.values()].map((c) => c.length * NODE_H + (c.length - 1) * (NODESEP + 4)));
  for (const [d, col] of columns) {
    col.sort((p, q) => p.y - q.y);
    const height = col.length * NODE_H + (col.length - 1) * (NODESEP + 4);
    // Each column centred on the tallest one, so the hub sits level with the middle of its spokes.
    let y = top0 + (tallest - height) / 2;
    for (const b of col) {
      boxes.set(b.id, { ...b, x: left + d * (NODE_W + RANKSEP), y: Math.round(y) });
      y += NODE_H + NODESEP + 4;
    }
  }
  if (loose.length > 0) {
    const cols = Math.max(1, Math.min(Math.max(columns.size, Math.min(4, Math.ceil(Math.sqrt(loose.length)))), loose.length));
    const gridTop = columns.size > 0 ? top0 + tallest + 40 : top0;
    loose.forEach((n, i) => {
      boxes.set(n.id, { id: n.id, x: left + (i % cols) * (NODE_W + 20), y: gridTop + Math.floor(i / cols) * (NODE_H + 20), w: NODE_W, h: NODE_H });
    });
  }
  /** Waypoints through the columns strictly between x0 and x1: in each, the gap between two cards nearest the line's height. */
  const through = (x0: number, x1: number, y0: number, y1: number): Pt[] => {
    const out: Pt[] = [];
    for (const [d, col] of [...columns].sort((p, q) => p[0] - q[0])) {
      const cx = left + d * (NODE_W + RANKSEP) + NODE_W / 2;
      if (cx <= x0 || cx >= x1) continue;
      const want = y0 + ((y1 - y0) * (cx - x0)) / Math.max(1, x1 - x0);
      const placed = col.map((b) => boxes.get(b.id) as Box).sort((p, q) => p.y - q.y);
      const gaps = [placed[0].y - 12, ...placed.slice(1).map((b, i) => (placed[i].y + placed[i].h + b.y) / 2), placed[placed.length - 1].y + NODE_H + 12];
      const y = gaps.reduce((best, g) => (Math.abs(g - want) < Math.abs(best - want) ? g : best), gaps[0]);
      out.push([cx, Math.round(y)]);
    }
    return out;
  };
  const inner = bounds([...boxes.values()]);
  const frames: MapFrame[] = [];
  let right = 0;
  let bottom = 0;
  const frame = inner
    ? {
        id: ORG_FRAME,
        x: inner.x - FRAME_PAD,
        y: inner.y - FRAME_PAD - FRAME_TITLE,
        w: inner.w + FRAME_PAD * 2,
        h: inner.h + FRAME_PAD * 2 + FRAME_TITLE,
        title: inside.some((n) => n.label === "same_org") ? "Organization" : "Connected accounts",
        heading: "organization" as const,
      }
    : undefined;
  if (frame) {
    frames.push(frame);
    right = frame.x + frame.w;
    bottom = frame.y + frame.h;
  }
  let column: MapFrame | undefined;
  const below = placement === "below" && frame !== undefined;
  if (outside.length > 0) {
    // Right of the frame: one column (two past six accounts). Below it: as many
    // columns as the frame is wide, so a wide view keeps the whole estate readable.
    const cols = below ? Math.max(1, Math.floor((frame!.w - FRAME_PAD * 2 + COLUMN_GAP) / (NODE_W + COLUMN_GAP))) : outside.length > 6 ? 2 : 1;
    const rows = Math.ceil(outside.length / cols);
    column = {
      id: OTHER_COLUMN,
      x: below ? frame!.x : frame ? right + FRAME_GAP : 24,
      y: below ? frame!.y + frame!.h + BELOW_GAP : frame ? frame.y : 24,
      w: below ? frame!.w : cols * NODE_W + (cols - 1) * COLUMN_GAP + FRAME_PAD * 2,
      h: FRAME_TITLE + FRAME_PAD * 2 + rows * NODE_H + (rows - 1) * COLUMN_GAP,
      title: "Other accounts",
      heading: "other-accounts",
    };
    frames.push(column);
    outside.forEach((n, i) => {
      boxes.set(n.id, {
        id: n.id,
        x: column!.x + FRAME_PAD + (i % cols) * (NODE_W + COLUMN_GAP),
        y: column!.y + FRAME_TITLE + FRAME_PAD + Math.floor(i / cols) * (NODE_H + COLUMN_GAP),
        w: NODE_W,
        h: NODE_H,
      });
    });
    right = Math.max(right, column.x + column.w);
    bottom = Math.max(bottom, column.y + column.h);
  }

  const routed: Routed[] = [];
  own.forEach((b) => {
    const a = boxes.get(b.from);
    const c = boxes.get(b.to);
    if (!a || !c) return;
    const [l, rr] = a.x <= c.x ? [a, c] : [c, a];
    const via = through(l.x + l.w, rr.x, l.y + l.h / 2, rr.y + rr.h / 2);
    routed.push({ bundle: b, points: routeBetween(a, c, via), loop: Math.abs(a.x - c.x) < NODE_W / 2 });
  });
  if (column && below) {
    // Below the frame: each account's line leaves its right side, runs down
    // the gap right of its column (no card is there), out under the frame,
    // and into the top of Other accounts at its own point, fanned out in the
    // order the accounts stand.
    const outgoing = merged.map((b) => ({ b, a: boxes.get(b.from) })).filter((m): m is { b: Bundle; a: Box } => Boolean(m.a));
    outgoing.sort((p, q) => p.a.x - q.a.x || p.a.y - q.a.y);
    const lanes = new Map<number, number>();
    const frameRight = frame!.x + frame!.w;
    outgoing.forEach(({ b, a }, i) => {
      const lane = lanes.get(a.x) ?? 0;
      lanes.set(a.x, lane + 1);
      const gapX = Math.min(a.x + a.w + RANKSEP / 2, frameRight - 6) + lane * 6;
      const tx = Math.round(column!.x + FRAME_PAD + ((column!.w - FRAME_PAD * 2) * (i + 0.5)) / outgoing.length);
      const under = frame!.y + frame!.h + BELOW_GAP / 2;
      routed.push({
        bundle: b,
        points: [
          [a.x + a.w, a.y + a.h / 2],
          [gapX, a.y + a.h / 2 + 24],
          [gapX, under - 12],
          [tx, column!.y],
        ],
        loop: false,
      });
    });
  } else if (column) {
    // Each account's line ends at its own point on the column's side, fanned
    // out in the order the accounts stand, so no two lines share a trunk or cross.
    const outgoing = merged.map((b) => ({ b, a: boxes.get(b.from) })).filter((m): m is { b: Bundle; a: Box } => Boolean(m.a));
    outgoing.sort((p, q) => p.a.y - q.a.y || p.a.x - q.a.x);
    const top = column.y + FRAME_TITLE + FRAME_PAD;
    const span = column.h - FRAME_TITLE - FRAME_PAD * 2;
    outgoing.forEach(({ b, a }, i) => {
      const y = Math.round(top + (span * (i + 0.5)) / outgoing.length);
      // Through each column it crosses level, like every other line, and bends only in the gaps.
      const via = through(a.x + a.w, frame ? frame.x + frame.w : column.x, a.y + a.h / 2, y)
        .flatMap(([x, wy]): Pt[] => [
          [x - NODE_W / 2, wy],
          [x + NODE_W / 2, wy],
        ]);
      routed.push({ bundle: b, points: [[a.x + a.w, a.y + a.h / 2], ...via, [column.x, y]], loop: false });
    });
  }
  const { edges } = withMarks(routed, boxes);
  return { width: right + 24, height: bottom + 24, boxes, edges, frames, inside, outside };
}

// ---------- Groups, and the members of one group ----------

export interface GroupsLayout extends MapLayout {
  /** The account's groups, or the opened group's members. */
  cards: TopologyNode[];
  /** Ends outside them (other accounts, other groups, what cannot be seen). */
  pills: TopologyNode[];
}

/** Groups and the ends they link to, left to right; groups with no line in a grid under them. */
export function layoutGroups(nodes: TopologyNode[], links: TopologyLink[], isCard: (n: TopologyNode) => boolean, columns = 3, direction: Direction = "LR"): GroupsLayout {
  const cards = nodes.filter(isCard);
  const pills = nodes.filter((n) => !isCard(n));
  const present = new Set(nodes.map((n) => n.id));
  const plan = layLines(
    [...cards, ...pills].map((n) => n.id),
    bundleLinks(links, present, "summary"),
    null,
    columns,
    direction,
  );
  return { ...plan, cards, pills };
}

// ---------- Focus ----------

/**
 * One resource and what is up to three hops from it: what points at it on
 * its left, what it points at on its right, so the map reads like a request.
 * `depth` is each node's signed distance from the resource.
 */
export function layoutFocus(nodes: TopologyNode[], links: TopologyLink[], ref: string, direction: Direction = "LR"): MapLayout & { depth: Map<string, number> } {
  const ids = new Set(nodes.map((n) => n.id));
  const depth = hopDepth(ids, links, ref, true);
  const types = new Map(nodes.map((n) => [n.id, n.type ?? ""]));
  const plan = layLines(
    nodes.map((n) => n.id),
    bundleLinks(links, ids, "detail", (id) => types.get(id) ?? ""),
    depth,
    3,
    direction,
  );
  return { ...plan, depth, center: ids.has(ref) ? ref : undefined };
}

export type LineState = "active" | "dim" | "idle";

/** Lines touching `lit` are active and the others dim; with nothing lit every line is idle. */
export function lineStates(edges: MapEdge[], lit: string | null): Map<string, LineState> {
  return new Map(edges.map((e) => [e.key, !lit ? "idle" : e.from === lit || e.to === lit ? "active" : "dim"]));
}

// ---------- Opening view ----------

export interface Viewport {
  x: number;
  y: number;
  zoom: number;
}

/** Clear space round a fitted map. The zoom and download controls sit outside the map's pane, so no side needs more. */
export const FIT_PAD = { left: 24, right: 24, top: 24, bottom: 24 };
/** The width the details drawer takes over the map, in pixels; the map keeps its controls clear of it. */
export const DRAWER_WIDTH = 384;
/** The height of the bar of map controls above a map; the drawer opens below it, so the controls stay reachable. */
export const MAP_TOOLBAR_HEIGHT = 45;

/** No map opens smaller than this: 14 px names read at about 10 px. A larger map opens at this zoom and Fit all shows every card. */
export const READABLE_ZOOM = 0.7;
/** Accounts is the overview: it opens showing every account down to this zoom. */
export const ACCOUNTS_READABLE_ZOOM = 0.55;

export type Corner = "top-left" | "top-right" | "bottom-left" | "bottom-right";

/**
 * A corner of the pane where a `mini`-sized overlay (the minimap) covers no
 * card at viewport `v`, keeping `margin` from the pane's edges; null when
 * every corner would cover one. Bottom-right first, as the reader expects it.
 */
export function freeCorner(layout: Pick<MapLayout, "boxes">, v: Viewport, size: { width: number; height: number }, mini: { w: number; h: number }, margin = 12): Corner | null {
  const corners: Array<[Corner, number, number]> = [
    ["bottom-right", size.width - margin - mini.w, size.height - margin - mini.h],
    ["bottom-left", margin, size.height - margin - mini.h],
    ["top-left", margin, margin],
    ["top-right", size.width - margin - mini.w, margin],
  ];
  const onScreen = [...layout.boxes.values()].map((b) => ({ x: b.x * v.zoom + v.x, y: b.y * v.zoom + v.y, w: b.w * v.zoom, h: b.h * v.zoom }));
  for (const [name, x, y] of corners) {
    const r = { x: x - 4, y: y - 4, w: mini.w + 8, h: mini.h + 8 };
    if (!onScreen.some((b) => b.x < r.x + r.w && r.x < b.x + b.w && b.y < r.y + r.h && r.y < b.y + b.h)) return name;
  }
  return null;
}

/**
 * The viewport that brings a card into the part of the pane a drawer leaves
 * free (`coveredRight` pixels on the right under a side drawer, or
 * `coveredBottom` under a phone's bottom sheet), at the same zoom; null when
 * the card is already fully there.
 */
export function revealViewport(box: Box, v: Viewport, size: { width: number; height: number }, coveredRight: number, margin = 16, coveredBottom = 0): Viewport | null {
  const left = box.x * v.zoom + v.x;
  const top = box.y * v.zoom + v.y;
  const w = box.w * v.zoom;
  const h = box.h * v.zoom;
  const right = size.width - coveredRight - margin;
  const bottom = size.height - coveredBottom - margin;
  // A card wider than the free part sits at its left edge, so its name shows.
  const insideX = left >= margin && left + w <= right;
  const insideY = top >= margin && top + h <= bottom;
  if (insideX && insideY) return null;
  const x = insideX ? v.x : w > right - margin ? Math.round(margin - box.x * v.zoom) : Math.round((margin + right) / 2 - (box.x + box.w / 2) * v.zoom);
  const y = insideY ? v.y : Math.round((margin + bottom) / 2 - (box.y + box.h / 2) * v.zoom);
  return { zoom: v.zoom, x, y };
}
/** The smallest zoom a map opens or fits at. */
export const MIN_FIT_ZOOM = 0.01;

/**
 * How a map opens in a view of `size`: every card in view, as large as fits
 * up to full size, centred in the space the controls leave free. Focus
 * opens the same way: its layout already puts the resource in the middle
 * of what it reaches, and a map with cards outside the view hides hops
 * the user asked for.
 */
export function openingViewport(
  layout: Pick<MapLayout, "width" | "height"> & Partial<Pick<MapLayout, "boxes" | "center">>,
  size: { width: number; height: number },
  opts: { minZoom?: number; readable?: number } = {},
): Viewport {
  const freeW = Math.max(1, size.width - FIT_PAD.left - FIT_PAD.right);
  const freeH = Math.max(1, size.height - FIT_PAD.top - FIT_PAD.bottom);
  const fit = Math.min(freeW / Math.max(1, layout.width), freeH / Math.max(1, layout.height));
  // A level that asks for readable cards opens no smaller than `readable`,
  // from the map's top-left (its headings and first cards); the rest is a
  // pan away, and the minimap shows where.
  if (opts.readable !== undefined && fit < opts.readable) {
    const z = opts.readable;
    const centre = layout.center ? layout.boxes?.get(layout.center) : undefined;
    // Focus opens on its resource, as near the middle of the space the controls leave as the map's edges allow.
    if (centre) {
      // As near the middle as the map allows: no empty band beyond the map's own edge on either side.
      const clamp = (v: number, size: number, free: number, pad: number) => (size * z <= free ? pad + (free - size * z) / 2 : Math.min(pad, Math.max(pad + free - size * z, v)));
      return {
        zoom: z,
        x: Math.round(clamp(FIT_PAD.left + freeW / 2 - (centre.x + centre.w / 2) * z, layout.width, freeW, FIT_PAD.left)),
        y: Math.round(clamp(FIT_PAD.top + freeH / 2 - (centre.y + centre.h / 2) * z, layout.height, freeH, FIT_PAD.top)),
      };
    }
    return { zoom: z, x: FIT_PAD.left, y: FIT_PAD.top };
  }
  const zoom = Math.max(MIN_FIT_ZOOM, Math.min(1, Math.max(opts.minZoom ?? MIN_FIT_ZOOM, Math.floor(fit * 1000) / 1000)));
  return {
    zoom,
    x: Math.round(FIT_PAD.left + (freeW - layout.width * zoom) / 2),
    y: Math.round(FIT_PAD.top + (freeH - layout.height * zoom) / 2),
  };
}

/** The map's height in a view `width` wide: the map fitted to that width (no smaller than `readable`), between 320 px and `max`. */
export function canvasHeight(layout: Pick<MapLayout, "width" | "height">, width: number, max: number, readable = 0): number {
  const zoom = width > 0 ? Math.min(1, Math.max(readable, (width - FIT_PAD.left - FIT_PAD.right) / Math.max(1, layout.width))) : 1;
  return Math.round(Math.min(max, Math.max(320, layout.height * zoom + FIT_PAD.top + FIT_PAD.bottom)));
}

