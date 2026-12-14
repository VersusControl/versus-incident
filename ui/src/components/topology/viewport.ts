import type { Pt } from "./dagreLayout";

// The shapes every map is drawn from, and how a map opens in its view: the
// zoom and pan it starts at, where the minimap can sit, and how a card is
// brought clear of the details drawer. Pure functions of the layout and the
// view's size, so the same answer always opens the same way.

export interface Box {
  id: string;
  x: number;
  y: number;
  w: number;
  h: number;
}

/** Who saw a link: both of its ends, or only one. */
export type Sides = "both" | "one";

export interface MapEdge {
  key: string;
  /** The ends as the server named the first link; drawing may run either way. */
  from: string;
  to: string;
  /** The words shown on hover or selection; `title` holds every kind. */
  label: string;
  title: string;
  /** What the line means; the page's `lineStyle` turns it into a stroke. */
  kind: string;
  sides?: Sides;
  /** Links bundled into this line. */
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

/** A soft frame round a set of cards, with a heading. */
export interface MapFrame extends Box {
  title: string;
  heading: string;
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

/** How a line is drawn: its colour, dash, thickness, and the words its hover title adds. */
export interface LineStyle {
  tone: "plain" | "warn" | "muted";
  dash?: string;
  /** A thinner stroke, for lines that say who owns what rather than where traffic goes. */
  thin?: boolean;
  name: string;
}

/** The style a page gives a line when it names none: solid and plain. */
export function plainLine(): LineStyle {
  return { tone: "plain", name: "linked" };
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

/** The bounding box of boxes. */
export function bounds(boxes: Box[], id = "bounds"): Box | undefined {
  if (boxes.length === 0) return undefined;
  const x0 = Math.min(...boxes.map((b) => b.x));
  const y0 = Math.min(...boxes.map((b) => b.y));
  const x1 = Math.max(...boxes.map((b) => b.x + b.w));
  const y1 = Math.max(...boxes.map((b) => b.y + b.h));
  return { id, x: x0, y: y0, w: x1 - x0, h: y1 - y0 };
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

export type LineState = "active" | "dim" | "idle";

/** Lines touching `lit` are active and the others dim; with nothing lit every line is idle. */
export function lineStates(edges: MapEdge[], lit: string | null): Map<string, LineState> {
  return new Map(edges.map((e) => [e.key, !lit ? "idle" : e.from === lit || e.to === lit ? "active" : "dim"]));
}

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

/** A rectangle of the pane, in pane pixels. */
export interface PaneRect {
  x: number;
  y: number;
  w: number;
  h: number;
}

/**
 * Where the map goes when the details drawer opens over `covered`, so that
 * no card sits under it: the whole map fitted into a part of the pane the
 * drawer leaves free, at `floor` zoom or more (or the current zoom, if that
 * is smaller). The part left of the drawer is tried first, as it always
 * was; a drawer shorter than the pane also leaves the strip below it (and a
 * phone's bottom sheet the strip above it), and the larger of those fits is
 * taken when the left part would read too small. Null when no part fits the
 * map at that zoom: the caller then brings only the chosen card clear.
 */
export function drawerViewport(layout: Pick<MapLayout, "width" | "height">, current: Viewport, size: { width: number; height: number }, covered: PaneRect, floor: number): Viewport | null {
  const min = Math.min(current.zoom, floor);
  const fitIn = (r: PaneRect): Viewport | null => {
    // Too small a part for the padding round a map holds nothing readable.
    if (r.w <= FIT_PAD.left + FIT_PAD.right || r.h <= FIT_PAD.top + FIT_PAD.bottom) return null;
    const v = openingViewport(layout, { width: r.w, height: r.h });
    return v.zoom >= min ? { zoom: v.zoom, x: v.x + r.x, y: v.y + r.y } : null;
  };
  const left = fitIn({ x: 0, y: 0, w: covered.x, h: size.height });
  if (left) return left;
  const bottom = covered.y + covered.h;
  const others = [fitIn({ x: 0, y: bottom, w: size.width, h: size.height - bottom }), fitIn({ x: 0, y: 0, w: size.width, h: covered.y })].filter((v): v is Viewport => v !== null);
  return others.reduce<Viewport | null>((best, v) => (best === null || v.zoom > best.zoom ? v : best), null);
}

/** The smallest zoom a map opens or fits at. */
export const MIN_FIT_ZOOM = 0.01;

/**
 * How a map opens in a view of `size`: every card in view, as large as fits
 * up to full size, centred in the space the controls leave free. A map with
 * a `center` that is too large to read whole opens on that card.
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
    if (centre) {
      // As near the middle as the map allows: no empty band beyond the map's own edge on either side.
      const clamp = (v: number, size: number, free: number, pad: number) => (size * z <= free ? pad + (free - size * z) / 2 : Math.min(pad, Math.max(pad + free - size * z, v)));
      let y = clamp(FIT_PAD.top + freeH / 2 - (centre.y + centre.h / 2) * z, layout.height, freeH, FIT_PAD.top);
      // A map taller than the view opens with no card cut by the top edge: the edge moves to the top of
      // the card it would cut, in the column holding the most cards (the one a reader scans), so it falls
      // in the gap above that card.
      const boxes = [...(layout.boxes?.values() ?? [])];
      const cut = boxes.filter((b) => b.y * z + y < 0 && (b.y + b.h) * z + y > 0);
      if (cut.length > 0) {
        const column = (b: Box) => boxes.filter((o) => o.x === b.x).length;
        const scanned = cut.reduce((a, b) => (column(b) > column(a) ? b : a));
        y = Math.ceil(-scanned.y * z);
      }
      return {
        zoom: z,
        x: Math.round(clamp(FIT_PAD.left + freeW / 2 - (centre.x + centre.w / 2) * z, layout.width, freeW, FIT_PAD.left)),
        y: Math.round(y),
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

/**
 * React Flow's pan and scroll settings for a map's `wheel` mode and the
 * pointer. "page": the wheel scrolls the page and drag pans. "pan": the
 * wheel and two-finger scroll pan, the map keeps the wheel from the page,
 * and drag pans only for a coarse pointer (a touch screen has no wheel).
 * Pinch, or Ctrl + wheel, zooms in both.
 */
export function panProps(wheel: "page" | "pan", coarse: boolean): { panOnScroll: boolean; preventScrolling: boolean; panOnDrag: boolean; zoomOnScroll: boolean; zoomOnPinch: boolean } {
  if (wheel === "page") return { panOnScroll: false, preventScrolling: false, panOnDrag: true, zoomOnScroll: false, zoomOnPinch: true };
  return { panOnScroll: true, preventScrolling: true, panOnDrag: coarse, zoomOnScroll: false, zoomOnPinch: true };
}
