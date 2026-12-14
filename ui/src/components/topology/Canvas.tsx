// Map kit contract. Every map in the app draws through these exports; later
// changes are additive only (new optional props with defaults).
//
//   Canvas.tsx       Canvas, CanvasProps, Legend, LegendKey
//   MapNode.tsx      NodeShell, NodeShellProps, NodeVariant, Tag, Icon
//   viewport.ts      Box, MapEdge, MapFrame, MapLayout, Direction, Sides,
//                    LineStyle, LineState, Viewport, Corner, plainLine, panProps,
//                    drawerViewport, PaneRect,
//                    openingViewport, freeCorner, revealViewport, pickLayout,
//                    canvasHeight, labelWidth, lineStates, besidePointer,
//                    bounds, NODE_W, NODE_H, FIT_PAD, DRAWER_WIDTH,
//                    MAP_TOOLBAR_HEIGHT, READABLE_ZOOM, MIN_FIT_ZOOM
//   lines.ts         layLines, hopDepth, LineBundle
//   dagreLayout.ts   layered, routeBetween, curvePath, curveMiddle,
//                    curvePoint, Pt, LayeredNode, LayeredEdge, LayeredBox,
//                    LayeredOptions, LayeredResult
//   exportMap.ts     mapSvg, downloadMap, readPalette, pngScale, fitText,
//                    esc, svgDataUrl, MapExportError, CardInfo, Palette,
//                    CANVAS_MAX_SIDE, CANVAS_MAX_AREA, PNG_MIN_SCALE
//   useMapView.ts    mapHeight
//   DetailsDrawer.tsx  DetailsDrawer
//   ListTable.tsx      ListTable, ListRow
//   MapListSwitch.tsx  MapListSwitch
//   flowTestEnv.ts   test-only: a ResizeObserver for jsdom
//
// The page injects what is its own: `lineStyle(edge)` for how each line is
// drawn, the `legend` keys under the map, and the icon each card shows.

import "@xyflow/react/dist/base.css";
import "./topology.css";
import { createContext, useCallback, useId, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type ReactNode } from "react";
import clsx from "clsx";
import {
  Background,
  BackgroundVariant,
  EdgeLabelRenderer,
  Handle,
  MiniMap,
  Position,
  ReactFlow,
  ReactFlowProvider,
  useReactFlow,
  useStore,
  type Edge,
  type EdgeProps,
  type Node,
  type NodeProps,
} from "@xyflow/react";
import { ArrowDown, ArrowLeft, ArrowRight, ArrowUp, Download, Map as MapIcon, Scan, ZoomIn, ZoomOut } from "lucide-react";
import { useToast } from "@/components/toastContext";
import { downloadMap, MapExportError, mapSvg, readPalette, type CardInfo } from "./exportMap";
import { canvasHeight, DRAWER_WIDTH, besidePointer, drawerViewport, freeCorner, labelWidth, lineStates, openingViewport, panProps, pickLayout, plainLine, revealViewport, type LineState, type LineStyle, type MapEdge, type MapFrame, type MapLayout, type Viewport } from "./viewport";
import { mapHeight } from "./useMapView";

// The drawing surface every map level shares, on React Flow: a dot grid,
// cards as real HTML (buttons and links stay keyboard reachable), smooth
// lines under them, and soft frames round sets of cards.
// The map opens fitted (or centred on the Focus resource); drag pans (or,
// with `wheel="pan"`, the wheel and two-finger scroll do, and drag only on a
// touch screen), pinch or Ctrl+wheel zooms, and a bar above the map zooms,
// fits, shows the overview and downloads the map, so no control ever covers
// a card. A line's words show on hover, or when one of its
// cards is hovered or selected, so the map is not covered in labels.

type CardNode = Node<Record<string, never>, "card">;
type FrameNode = Node<{ frame: MapFrame }, "frame">;
/** `cursor` is where the words sit beside the pointer, in map pixels, given only to a hovered line whose words have no clear spot. */
type LineEdge = Edge<{ edge: MapEdge; style: LineStyle; state: LineState; words: boolean; hovered: boolean; cursor: { x: number; y: number } | null }, "line">;

const RenderContext = createContext<(id: string) => ReactNode>(() => null);

/**
 * The ends lines attach to: once React Flow measures a card it reads its
 * handles from the page, so every card draws one on each side (invisible,
 * not connectable) or no line can find its end.
 */
function Ends({ source = true }: { source?: boolean }) {
  const cls = "!h-px !w-px !min-h-0 !min-w-0 !border-0 !bg-transparent !opacity-0";
  return (
    <>
      <Handle type="target" position={Position.Left} isConnectable={false} className={cls} />
      {source && <Handle type="source" position={Position.Right} isConnectable={false} className={cls} />}
    </>
  );
}

function CardView({ id }: NodeProps<CardNode>) {
  const render = useContext(RenderContext);
  return (
    <>
      <Ends />
      {render(id)}
    </>
  );
}

function FrameView({ data }: NodeProps<FrameNode>) {
  const f = data.frame;
  return (
    <div className="pointer-events-none h-full w-full rounded-[12px] border border-ink-500/50 bg-ink-600/25" data-frame={f.heading}>
      <Ends source={false} />
      <p className="px-5 pt-4 text-2xs font-medium uppercase tracking-widest text-ink-200" data-heading={f.heading}>
        {f.title}
      </p>
    </div>
  );
}

function LineView({ data }: EdgeProps<LineEdge>) {
  if (!data) return null;
  const hover = data.hovered;
  const e = data.edge;
  const s = data.style;
  // The layout puts the words where they cover no card, so a selected card's lines can show theirs.
  // A line with no clear spot shows its words only on hover, as a tooltip beside the pointer.
  const show = e.mid ? hover || (data.state === "active" && data.words) : hover && data.cursor !== null;
  const place = e.mid
    ? `translate(-50%, -50%) translate(${e.mid[0]}px, ${e.mid[1]}px)`
    : data.cursor && `translate(${data.cursor.x}px, ${data.cursor.y}px)`;
  return (
    <>
      <g
        className={clsx(s.tone === "warn" ? "text-sev-warn" : "text-ink-400", s.tone === "muted" && "opacity-50", data.state === "dim" && "opacity-40", "transition-opacity")}
        data-link={`${e.from}>${e.to}`}
        data-kind={e.kind}
        data-sides={e.sides}
        data-tone={s.tone}
        data-dash={s.dash}
        data-label={e.label}
        data-count={e.count}
      >
        <title>{`${e.title}, ${s.name}`}</title>
        <path d={e.path} fill="none" stroke="currentColor" strokeWidth={(show ? 2.25 : 1.5) - (s.thin ? 0.5 : 0)} strokeDasharray={s.dash} strokeLinecap="round" />
        {/* A wider invisible stroke, so the line is easy to hover. */}
        <path d={e.path} fill="none" stroke="transparent" strokeWidth={14} />
        {e.count > 1 && (
          <g transform={`translate(${e.badge[0]} ${e.badge[1]})`} data-count-badge>
            <circle r="9" className="fill-surface" stroke="currentColor" strokeWidth="1" />
            <text textAnchor="middle" dy="3.5" fontSize="10" fontWeight="600" className="fill-ink-100">
              {e.count}
            </text>
          </g>
        )}
      </g>
      {show && place && e.label && (
        <EdgeLabelRenderer>
          <div
            className="pointer-events-none absolute z-10 whitespace-nowrap rounded-full border border-ink-500 bg-surface-raised px-2 py-0.5 text-2xs font-medium text-ink-100 shadow-card"
            style={{ transform: place }}
            data-edge-label={`${e.from}>${e.to}`}
            data-edge-label-at={e.mid ? "line" : "pointer"}
          >
            {e.label}
          </div>
        </EdgeLabelRenderer>
      )}
    </>
  );
}

const nodeTypes = { card: CardView, frame: FrameView };
const edgeTypes = { line: LineView };

function toNodes(layout: MapLayout): Array<CardNode | FrameNode> {
  const frames: FrameNode[] = layout.frames.map((f) => ({
    id: f.id,
    type: "frame",
    position: { x: f.x, y: f.y },
    width: f.w,
    height: f.h,
    data: { frame: f },
    zIndex: -1,
    draggable: false,
    selectable: false,
    connectable: false,
    focusable: false,
    // React Flow's own node style gives every node pointer events; a frame takes none, so lines and the pane under it stay reachable.
    style: { pointerEvents: "none" },
    handles: [{ type: "target", position: Position.Left, x: 0, y: f.h / 2, width: 1, height: 1 }],
  }));
  const cards: CardNode[] = [...layout.boxes.values()].map((b) => ({
    id: b.id,
    type: "card",
    position: { x: b.x, y: b.y },
    width: b.w,
    height: b.h,
    data: {},
    draggable: false,
    selectable: false,
    connectable: false,
    focusable: false,
    handles: [
      { type: "target", position: Position.Left, x: 0, y: b.h / 2, width: 1, height: 1 },
      { type: "source", position: Position.Right, x: b.w, y: b.h / 2, width: 1, height: 1 },
    ],
  }));
  return [...frames, ...cards];
}

/** The most lines of one card whose words show at once. */
const MAX_LIT_WORDS = 4;
/** Beside the drawer, the whole map is fitted in when it reads at this zoom or more. */
const DRAWER_FIT_ZOOM = 0.5;

/**
 * The selected card's lines whose words show: at most MAX_LIT_WORDS, each
 * where it covers no other shown words and no line's count.
 */
function shownWords(edges: MapEdge[], active: string | null): Set<string> {
  const shown = new Set<string>();
  if (!active) return shown;
  const taken: Array<{ x: number; y: number; w: number; h: number }> = edges.filter((e) => e.count > 1).map((e) => ({ x: e.badge[0] - 10, y: e.badge[1] - 10, w: 20, h: 20 }));
  for (const e of edges) {
    if (shown.size >= MAX_LIT_WORDS) break;
    if ((e.from !== active && e.to !== active) || !e.mid || !e.label) continue;
    const w = labelWidth(e.label);
    const r = { x: e.mid[0] - w / 2, y: e.mid[1] - 10, w, h: 20 };
    if (taken.some((t) => r.x < t.x + t.w && t.x < r.x + r.w && r.y < t.y + t.h && t.y < r.y + r.h)) continue;
    taken.push(r);
    shown.add(e.key);
  }
  return shown;
}
/** Large maps draw only what is in view; below this many cards every card is in the page. */
const VISIBLE_ONLY_FROM = 150;
/** The minimap helps only once the map is bigger than the view. */
const MINIMAP_FROM = 25;
const MINIMAP_SIZE = { w: 168, h: 112 };
const FALLBACK_WIDTH = 960;

export interface CanvasProps {
  layout: MapLayout;
  /** The same map laid out the other way; drawn instead when it opens clearly larger in this view. */
  alternative?: MapLayout;
  /** Prefer whichever layout opens whole at this zoom or more; otherwise the alternative wins only when clearly larger. */
  wholeZoom?: number;
  label: string;
  /** The card drawn at a node. */
  renderNode: (id: string) => ReactNode;
  /** A node's name and line, for the downloaded picture. */
  describe: (id: string) => CardInfo | undefined;
  /** The selected card: its lines stay lit with their words. */
  active?: string | null;
  /** The file name, without extension, for Download. */
  fileName: string;
  /**
   * The smallest zoom the map opens at, so card text stays readable; a
   * larger map opens at this zoom from its top-left. Left out, the map
   * always opens with every card in view (Focus, the issue page).
   */
  readable?: number;
  /** The details drawer is open over the map's right side: the minimap folds away and `reveal` is panned clear of the drawer. */
  drawerOpen?: boolean;
  /** The card the drawer shows: it is panned into the part of the map the drawer leaves visible. */
  reveal?: string | null;
  /** The level's own words or controls (the shown count), at the start of the map's toolbar. */
  toolbarStart?: ReactNode;
  /** How each line is drawn; solid and plain when left out. */
  lineStyle?: (edge: MapEdge) => LineStyle;
  /** Pan arrows before the zoom buttons, and the zoom as a percentage between them. */
  navigation?: boolean;
  /**
   * What the wheel does over the map. "page" (the default) scrolls the page
   * and drag pans the map. "pan" moves the map with the wheel and a
   * trackpad's two-finger scroll, and drag no longer pans, except on a
   * touch screen, which has no wheel. Pinch or Ctrl + wheel zooms either way.
   */
  wheel?: "page" | "pan";
  /**
   * The map opens fitted again only when this changes (or the width does),
   * so a refresh that brings a new layout of the same place keeps the
   * reader's view. Left out, every new layout opens fitted.
   */
  fitKey?: string;
  /**
   * Whether the answer drawn is complete. When an incomplete one (a sync
   * still running) gives way to a complete one, the map fits again once,
   * unless the reader has moved it since it last opened fitted.
   */
  settled?: boolean;
  /**
   * On a screen wide enough for a side panel, the pane is never shorter than
   * the window has room for below the page's header (up to the tallest a map
   * gets), however small the map.
   */
  tall?: boolean;
}

/** A touch screen's pointer: no wheel, so drag has to pan. */
function isCoarsePointer(): boolean {
  return typeof window !== "undefined" && typeof window.matchMedia === "function" && window.matchMedia("(pointer: coarse)").matches;
}

/** Wide enough for a side panel beside the map (Tailwind's `md`). */
function isWideScreen(): boolean {
  return typeof window !== "undefined" && typeof window.matchMedia === "function" && window.matchMedia("(min-width: 768px)").matches;
}

/** What sits under a tall pane before the window's edge: the line key, the panel's border and the page's bottom padding. */
const BELOW_TALL_PANE = 80;
/** The shortest a tall pane gets, however little room the window has. */
const TALL_PANE_MIN = 320;

/** A tall pane's floor: the window's room below the pane's top, between `TALL_PANE_MIN` and the tallest a map gets. */
function tallPaneHeight(windowHeight: number, paneTop: number): number {
  return Math.min(mapHeight(windowHeight), Math.max(TALL_PANE_MIN, Math.round(windowHeight - paneTop - BELOW_TALL_PANE)));
}

/** How far below the top of its page the element starts, the same however far the page is scrolled. */
function pageTop(el: HTMLElement): number {
  let top = el.getBoundingClientRect().top + (typeof window !== "undefined" ? window.scrollY : 0);
  for (let p = el.parentElement; p; p = p.parentElement) top += p.scrollTop;
  return top;
}

export function Canvas(props: CanvasProps) {
  return (
    <ReactFlowProvider>
      <Surface {...props} />
    </ReactFlowProvider>
  );
}

function Surface({ layout: primary, alternative, wholeZoom = 0, label, renderNode, describe, active = null, fileName, readable, drawerOpen = false, reveal = null, toolbarStart, lineStyle = plainLine, navigation = false, tall = false, wheel = "page", fitKey, settled = true }: CanvasProps) {
  const wrap = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(0);
  // The pane's drawn height: taller than the map needs when its parent stretches it (beside a tall Filters panel).
  const [paneHeight, setPaneHeight] = useState(0);
  // The window's height, kept as state so a resize that changes only the height moves the pane's floor at once.
  const [windowHeight, setWindowHeight] = useState(() => (typeof window !== "undefined" ? window.innerHeight : 0));
  // Where the pane starts on its page: the header, tabs and path above it take that much of the window.
  const [paneTop, setPaneTop] = useState(0);
  const [miniChoice, setMiniChoice] = useState<boolean | null>(null);
  const [hover, setHover] = useState<string | null>(null);
  const [hoverLine, setHoverLine] = useState<string | null>(null);
  const [cursor, setCursor] = useState<{ x: number; y: number } | null>(null);
  const flow = useReactFlow();
  const zoom = useStore((s) => s.transform[2]);
  // Read once: a pointer does not change kind while the map is open.
  const [coarse] = useState(isCoarsePointer);
  const pans = panProps(wheel, coarse);

  useLayoutEffect(() => {
    const el = wrap.current;
    if (!el) return;
    const measure = () => {
      setWidth(el.clientWidth);
      setPaneHeight(el.clientHeight);
      setWindowHeight(window.innerHeight);
      setPaneTop(pageTop(el));
    };
    measure();
    window.addEventListener("resize", measure);
    const watcher = typeof ResizeObserver !== "undefined" ? new ResizeObserver(measure) : null;
    watcher?.observe(el);
    // Content above the pane that grows or shrinks (a wrapped path, a notice, a late banner) resizes an
    // ancestor without resizing the pane; watching them measures the pane's top again.
    for (let p = el.parentElement; p && p !== document.body; p = p.parentElement) watcher?.observe(p);
    return () => {
      window.removeEventListener("resize", measure);
      watcher?.disconnect();
    };
  }, []);

  const tallest = mapHeight(windowHeight);
  // A narrow view (the side panel open, a phone) can fit a top-to-bottom map larger than a wide one.
  const layout = useMemo(
    () => (alternative ? pickLayout([primary, alternative], { width: width || FALLBACK_WIDTH, height: tallest }, wholeZoom) : primary),
    [primary, alternative, width, wholeZoom, tallest],
  );
  const floor = readable;
  const height = tall && isWideScreen() ? tallPaneHeight(windowHeight, paneTop) : canvasHeight(layout, width, tallest, floor);
  const fitWidth = width || FALLBACK_WIDTH;
  // The automatic fits run again for a new map or a new width, not a new height, so a pane or window that
  // only grows or shrinks keeps the user's view. They read the height when they run: the pane's floor from
  // this render, and the pane as drawn (reading it lays the page out, so a new map's height counts).
  const floorNow = useRef(height);
  useLayoutEffect(() => {
    floorNow.current = height;
  });
  const heightNow = () => Math.max(floorNow.current, wrap.current?.clientHeight ?? 0);
  // Fitting uses the pane as drawn, so a stretched pane centres the map in all of it.
  const size = useMemo(() => ({ width: fitWidth, height: Math.max(height, paneHeight) }), [fitWidth, height, paneHeight]);
  const opening = useMemo(() => openingViewport(layout, size, { readable: floor }), [layout, size, floor]);
  // Fit shows every card, however large the map.
  const whole = useMemo(() => openingViewport(layout, size), [layout, size]);
  const minZoom = Math.min(0.1, whole.zoom);
  const partial = opening.zoom > whole.zoom;
  // The minimap shows where it covers no card at the opening view, and folds away while the drawer is open;
  // the Overview button shows or hides it by hand.
  const corner = useMemo(() => freeCorner(layout, opening, size, MINIMAP_SIZE), [layout, opening, size]);
  const miniShown = !drawerOpen && (miniChoice ?? ((partial || layout.boxes.size >= MINIMAP_FROM) && corner !== null));

  // With the drawer open, the map fits whole in a part the drawer leaves
  // visible (left of it, or below a short drawer) when its cards stay
  // readable there; otherwise only the card the drawer shows is brought whole
  // into the part left of it. Closing the drawer returns
  // the view it had before, unless the map itself changed meanwhile.
  const beforeDrawer = useRef<{ layout: MapLayout; viewport: Viewport } | null>(null);
  useEffect(() => {
    if (!drawerOpen) {
      const saved = beforeDrawer.current;
      beforeDrawer.current = null;
      if (saved && saved.layout === layout) void flow.setViewport(saved.viewport);
      return;
    }
    if (!reveal) return;
    const box = layout.boxes.get(reveal);
    if (!box) return;
    const pane = wrap.current?.getBoundingClientRect();
    const drawer = document.querySelector("[data-drawer-panel]")?.getBoundingClientRect();
    const measured = Boolean(pane && drawer && pane.width > 0);
    // A drawer across the whole width is a phone's bottom sheet: it covers the bottom, not the right.
    const sheet = measured && drawer!.left <= pane!.left + 24;
    const coveredRight = !measured ? DRAWER_WIDTH : sheet ? 0 : Math.max(0, pane!.right - drawer!.left);
    const coveredBottom = sheet ? Math.max(0, pane!.bottom - drawer!.top) : 0;
    const size = { width: fitWidth, height: heightNow() };
    // The part of the pane the drawer covers: as measured, or, unmeasured, a column the drawer's width down the right side.
    const covered = measured
      ? { x: Math.max(0, drawer!.left - pane!.left), y: Math.max(0, drawer!.top - pane!.top), w: Math.min(drawer!.width, size.width), h: Math.min(drawer!.height, size.height) }
      : { x: Math.max(0, size.width - DRAWER_WIDTH), y: 0, w: DRAWER_WIDTH, h: size.height };
    const current = flow.getViewport();
    if (!beforeDrawer.current) beforeDrawer.current = { layout, viewport: current };
    const next = drawerViewport(layout, current, size, covered, DRAWER_FIT_ZOOM) ?? revealViewport(box, current, size, coveredRight, 16, coveredBottom);
    if (next) void flow.setViewport(next);
  }, [drawerOpen, reveal, layout, flow, fitWidth]);

  // Open fitted, again for a new answer (or a new `fitKey`) and when the map area changes width (the side panel opens or closes).
  const layoutNow = useRef(layout);
  useLayoutEffect(() => {
    layoutNow.current = layout;
  });
  const fitOn = fitKey ?? layout;
  // Whether the reader has moved the map (wheel, drag, pinch or the bar's buttons) since it last opened fitted.
  const moved = useRef(false);
  useEffect(() => {
    moved.current = false;
    void flow.setViewport(openingViewport(layoutNow.current, { width: fitWidth, height: heightNow() }, { readable: floor }));
  }, [flow, fitOn, fitWidth, floor]);
  // An incomplete answer replaced by a complete one for the same place fits once more, unless the reader moved the map
  // or the details drawer is open: the drawer's own reveal keeps the card it shows clear of it, and a refit would undo that.
  const settledBefore = useRef(settled);
  useEffect(() => {
    const was = settledBefore.current;
    settledBefore.current = settled;
    if (!settled || was || moved.current || drawerOpen) return;
    void flow.setViewport(openingViewport(layoutNow.current, { width: fitWidth, height: heightNow() }, { readable: floor }));
  }, [flow, settled, fitWidth, floor, drawerOpen]);

  const nodes = useMemo(() => toNodes(layout), [layout]);
  const lit = hover ?? active;
  const edges = useMemo<LineEdge[]>(() => {
    const states = lineStates(layout.edges, lit);
    // Only the selected card's lines show their words unasked, and only where they overlap nothing; a hovered line always shows its own.
    const words = shownWords(layout.edges, active);
    return layout.edges.map((e) => ({
      id: e.key,
      source: e.from,
      target: e.to,
      type: "line",
      data: { edge: e, style: lineStyle(e), state: states.get(e.key) ?? "idle", words: words.has(e.key), hovered: hoverLine === e.key, cursor: hoverLine === e.key && !e.mid ? cursor : null },
      selectable: false,
      focusable: false,
    }));
  }, [layout, lit, active, hoverLine, cursor, lineStyle]);
  // Only a line whose words have no clear spot follows the pointer, so other lines do not re-render on every move.
  const track = useCallback(
    (ev: { clientX: number; clientY: number }, id: string) => {
      const line = layout.edges.find((e) => e.key === id);
      if (!line || line.mid) return;
      setCursor(besidePointer(flow.screenToFlowPosition({ x: ev.clientX, y: ev.clientY }), labelWidth(line.label), [...layout.boxes.values()]));
    },
    [flow, layout],
  );

  const [menu, setMenu] = useState(false);
  const menuId = useId();
  const menuButton = useRef<HTMLButtonElement>(null);
  const firstChoice = useRef<HTMLButtonElement>(null);
  const toast = useToast();
  const download = useCallback(
    (format: "svg" | "png") => {
      setMenu(false);
      menuButton.current?.focus();
      // Any failure, drawing the SVG or the PNG, says so: never a silent nothing.
      const fail = (e: unknown) =>
        toast.push({
          tone: "error",
          title: "Couldn't download the map",
          description: e instanceof MapExportError && e.trySvg ? `${e.message} Download the SVG instead.` : "Try again.",
        });
      try {
        const svg = mapSvg(layout, describe, readPalette(wrap.current ?? document.documentElement), lineStyle);
        downloadMap(svg, { width: layout.width, height: layout.height }, fileName, format).catch(fail);
      } catch (e) {
        fail(e);
      }
    },
    [layout, describe, fileName, toast, lineStyle],
  );
  // Opening the choices moves focus to the first, so Tab and Enter (or the arrows) pick one.
  useEffect(() => {
    if (menu) firstChoice.current?.focus();
  }, [menu]);

  // How the last focus came: a press of the pointer, or the keyboard. Browsers
  // already keep :focus-visible off a clicked button; this also covers those
  // that match it for any focus.
  const pointerFocus = useRef(false);
  useEffect(() => {
    const pointer = () => (pointerFocus.current = true);
    const keyboard = () => (pointerFocus.current = false);
    document.addEventListener("pointerdown", pointer, true);
    document.addEventListener("mousedown", pointer, true);
    document.addEventListener("keydown", keyboard, true);
    return () => {
      document.removeEventListener("pointerdown", pointer, true);
      document.removeEventListener("mousedown", pointer, true);
      document.removeEventListener("keydown", keyboard, true);
    };
  }, []);

  /**
   * A card reached from the keyboard while out of view is brought into the
   * middle of the view, at the same zoom. A card pressed with the pointer
   * never moves: panning on mousedown would pull it from under the click.
   */
  const revealFocused = useCallback(
    (target: EventTarget) => {
      const el = target as Element;
      if (pointerFocus.current || !el.matches?.(":focus-visible")) return;
      const id = el.closest?.(".react-flow__node")?.getAttribute("data-id");
      const b = id ? layout.boxes.get(id) : undefined;
      if (!b) return;
      const v = flow.getViewport();
      const left = b.x * v.zoom + v.x;
      const top = b.y * v.zoom + v.y;
      const inView = left >= 0 && top >= 0 && left + b.w * v.zoom <= size.width && top + b.h * v.zoom <= size.height;
      // Centred in this map's own size (React Flow's setCenter uses its own measure, which may lag).
      if (!inView) void flow.setViewport({ zoom: v.zoom, x: Math.round(size.width / 2 - (b.x + b.w / 2) * v.zoom), y: Math.round(size.height / 2 - (b.y + b.h / 2) * v.zoom) });
    },
    [flow, layout, size],
  );

  // The height belongs to the map's pane alone; the bar of controls sits above it.
  const pan = (dx: number, dy: number) => {
    moved.current = true;
    const v = flow.getViewport();
    void flow.setViewport({ ...v, x: v.x - dx, y: v.y - dy });
  };
  const style = {
    // One over the zoom: a name tag scaled by it reads at the same size at any zoom.
    "--map-unzoom": String(1 / Math.max(zoom, 0.01)),
    "--xy-minimap-background-color": "rgb(var(--surface))",
    "--xy-minimap-mask-background-color": "rgb(var(--ink-600) / 0.55)",
    "--xy-minimap-node-background-color": "rgb(var(--ink-500))",
  } as CSSProperties;

  const tool = "map-tool";
  return (
    <div
      className="flex min-w-0 flex-1 flex-col"
      style={style}
      data-canvas
      data-direction={layout.direction ?? "LR"}
      data-scale={Math.round(zoom * 100) / 100}
      role="group"
      aria-label={label}
    >
      {/* The map's controls sit in a bar above it, never over a card; the details drawer opens below this bar. */}
      <div className="flex min-h-11 flex-wrap items-center gap-x-3 gap-y-1 border-b border-ink-500/40 px-3 py-1.5" data-map-toolbar>
        <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-4 gap-y-1 text-xs text-ink-200">{toolbarStart}</div>
        <div className="flex items-center gap-1.5">
          {navigation && (
            <div role="group" aria-label="Pan" className="flex items-center rounded-control border border-ink-500/60 bg-surface-raised p-0.5" data-pan>
              <button type="button" className={tool} aria-label="Pan topology left" title="Pan left" onClick={() => pan(-240, 0)}>
                <ArrowLeft size={15} aria-hidden="true" />
              </button>
              <button type="button" className={tool} aria-label="Pan topology up" title="Pan up" onClick={() => pan(0, -180)}>
                <ArrowUp size={15} aria-hidden="true" />
              </button>
              <button type="button" className={tool} aria-label="Pan topology down" title="Pan down" onClick={() => pan(0, 180)}>
                <ArrowDown size={15} aria-hidden="true" />
              </button>
              <button type="button" className={tool} aria-label="Pan topology right" title="Pan right" onClick={() => pan(240, 0)}>
                <ArrowRight size={15} aria-hidden="true" />
              </button>
            </div>
          )}
          <div role="group" aria-label="Zoom" className="flex items-center rounded-control border border-ink-500/60 bg-surface-raised p-0.5" data-zoom>
            <button type="button" className={tool} aria-label="Zoom out" title="Zoom out" disabled={zoom <= minZoom + 0.001} onClick={() => {
                moved.current = true;
                void flow.zoomOut({ duration: 0 });
              }}>
              <ZoomOut size={15} aria-hidden="true" />
            </button>
            {navigation && (
              <span className="min-w-[3.25rem] text-center text-2xs tabular-nums text-ink-200" data-zoom-percent>
                {Math.round(zoom * 100)}%
              </span>
            )}
            <button type="button" className={tool} aria-label="Zoom in" title="Zoom in" disabled={zoom >= 2} onClick={() => {
                moved.current = true;
                void flow.zoomIn({ duration: 0 });
              }}>
              <ZoomIn size={15} aria-hidden="true" />
            </button>
            <button type="button" className={tool} aria-label="Fit all cards in view" title="Fit all" onClick={() => {
                moved.current = true;
                void flow.setViewport(whole);
              }}>
              <Scan size={15} aria-hidden="true" />
            </button>
          </div>
          <button
            type="button"
            className={clsx(tool, "hidden rounded-control border border-ink-500/60 bg-surface-raised sm:inline-flex", miniShown && "border-accent text-ink-50")}
            aria-label="Overview map"
            title={drawerOpen ? "Overview map (hidden while the details are open)" : "Overview map"}
            aria-pressed={miniShown}
            disabled={drawerOpen}
            onClick={() => setMiniChoice(!miniShown)}
          >
            <MapIcon size={15} aria-hidden="true" />
          </button>
          <div
            className="relative"
            // The menu closes when focus leaves it, as well as on Escape.
            onBlur={(e) => {
              if (!e.currentTarget.contains(e.relatedTarget as Element | null)) setMenu(false);
            }}
          >
            {/* A disclosure of two buttons, not an ARIA menu: Tab moves through them, arrows too. */}
            <button
              ref={menuButton}
              type="button"
              className={clsx(tool, "rounded-control border border-ink-500/60 bg-surface-raised")}
              aria-label="Download the map"
              title="Download"
              aria-expanded={menu}
              aria-controls={menuId}
              onClick={() => setMenu((m) => !m)}
              onKeyDown={(e) => {
                // Escape closes only the menu, not the details drawer.
                if (e.key === "Escape" && menu) {
                  e.preventDefault();
                  setMenu(false);
                }
              }}
            >
              <Download size={15} aria-hidden="true" />
            </button>
            {menu && (
              <div
                id={menuId}
                role="group"
                aria-label="Download as"
                // Above the details drawer, which lies over the map just below this bar.
                className="absolute right-0 top-full z-modal mt-1 w-36 rounded-card border border-ink-500/60 bg-surface-raised py-1 shadow-overlay"
                onKeyDown={(e) => {
                  if (e.key === "Escape") {
                    e.preventDefault();
                    setMenu(false);
                    menuButton.current?.focus();
                  } else if (e.key === "ArrowDown" || e.key === "ArrowUp") {
                    e.preventDefault();
                    const items = [...e.currentTarget.querySelectorAll("button")];
                    const at = items.indexOf(document.activeElement as HTMLButtonElement);
                    items[(at + (e.key === "ArrowDown" ? 1 : items.length - 1)) % items.length]?.focus();
                  }
                }}
              >
                {(["png", "svg"] as const).map((f, i) => (
                  <button
                    key={f}
                    ref={i === 0 ? firstChoice : undefined}
                    type="button"
                    className="block w-full px-3 py-1.5 text-left text-xs text-ink-100 hover:bg-ink-600/50 focus:bg-ink-600/50 focus:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-link"
                    onClick={() => download(f)}
                  >
                    {f === "png" ? "PNG image" : "SVG image"}
                  </button>
                ))}
              </div>
            )}
          </div>
        </div>
      </div>
      <div ref={wrap} className="relative min-w-0 flex-1 overflow-hidden" style={{ minHeight: height }} data-map-pane onFocusCapture={(e) => revealFocused(e.target)}>
        <RenderContext.Provider value={renderNode}>
          <ReactFlow
            nodes={nodes}
            edges={edges}
            nodeTypes={nodeTypes}
            edgeTypes={edgeTypes}
            defaultViewport={opening}
            minZoom={minZoom}
            maxZoom={2}
            nodesDraggable={false}
            nodesConnectable={false}
            nodesFocusable={false}
            edgesFocusable={false}
            elementsSelectable={false}
            // The wheel scrolls the page or pans the map (`wheel`); pinch or Ctrl+wheel zooms the map.
            {...pans}
            zoomOnDoubleClick={false}
            onlyRenderVisibleElements={layout.boxes.size >= VISIBLE_ONLY_FROM}
            // A move with an event is the reader's own (a programmatic fit has none).
            onMoveStart={(event) => {
              if (event) moved.current = true;
            }}
            onNodeMouseEnter={(_, n) => n.type === "card" && setHover(n.id)}
            onNodeMouseLeave={() => setHover(null)}
            onEdgeMouseEnter={(ev, e) => {
              setHoverLine(e.id);
              track(ev, e.id);
            }}
            onEdgeMouseMove={(ev, e) => track(ev, e.id)}
            onEdgeMouseLeave={() => setHoverLine(null)}
            // A tap shows a line's words on touch screens. A click handler also keeps React Flow
            // from marking lines inactive (pointer-events: none), which would make them unhoverable.
            onEdgeClick={(ev, e) => {
              track(ev, e.id);
              setHoverLine((cur) => (cur === e.id ? null : e.id));
            }}
            proOptions={{ hideAttribution: true }}
            // A pane not yet measured (zero size) is expected before layout; every other warning is kept.
            onError={(id, message) => {
              if (id !== "004") console.warn(message);
            }}
          >
            <Background variant={BackgroundVariant.Dots} gap={18} size={1.2} color="rgb(var(--ink-400) / 0.45)" bgColor="transparent" />
            {miniShown && (
              <MiniMap
                pannable
                zoomable
                position={corner ?? "bottom-right"}
                style={{ width: MINIMAP_SIZE.w, height: MINIMAP_SIZE.h }}
                className="!m-3 hidden overflow-hidden rounded-card border border-ink-500/60 sm:block"
                ariaLabel="Overview of the whole map"
                nodeBorderRadius={6}
              />
            )}
          </ReactFlow>
        </RenderContext.Provider>
      </div>
    </div>
  );
}

/** One entry of the line key under a map. */
export interface LegendKey {
  id: string;
  label: string;
  dash?: string;
  warn?: boolean;
  /** Drawn faint: a line the map could not read. */
  muted?: boolean;
  /** A thinner line. */
  thin?: boolean;
  /** A dashed box instead of a line: a card the map could not read. */
  box?: boolean;
}

/** The hint at the end of the line key when the wheel pans the map. */
export const SCROLL_HINT = "Scroll to move, pinch or Ctrl + scroll to zoom";
const DRAG_HINT = "Drag to move, pinch or Ctrl + scroll to zoom";

/** The line key under a map; each level names only the styles it draws (`keys`) out of the page's `legend`. `wheel` matches the map's, for the hint. */
export function Legend({ keys, legend, wheel = "page" }: { keys: string[]; legend: LegendKey[]; wheel?: "page" | "pan" }) {
  // A touch screen still drags the map, so it keeps the drag hint.
  const [coarse] = useState(isCoarsePointer);
  return (
    <ul className="flex flex-wrap items-center gap-x-5 gap-y-1.5 border-t border-ink-500/40 px-4 py-2.5 text-2xs text-ink-200" aria-label="Line key" data-legend>
      {legend.filter((k) => keys.includes(k.id)).map((k) => (
        <li key={k.id} className="inline-flex items-center gap-1.5" data-key={k.id}>
          {k.box ? (
            <span className="inline-block h-3 w-4 rounded-sm border border-dashed border-ink-300" aria-hidden="true" />
          ) : (
            <svg width="22" height="4" aria-hidden="true" className={clsx(k.warn ? "text-sev-warn" : "text-ink-200", k.muted && "opacity-50")}>
              <line x1="0" y1="2" x2="22" y2="2" stroke="currentColor" strokeWidth={k.thin ? 1 : 1.5} strokeDasharray={k.dash} />
            </svg>
          )}
          {k.label}
        </li>
      ))}
      <li className="ml-auto hidden md:block" data-map-hint>
        {wheel === "pan" && !coarse ? SCROLL_HINT : DRAG_HINT}
      </li>
    </ul>
  );
}
