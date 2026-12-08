import { useCallback, useMemo, type ReactNode } from "react";
import clsx from "clsx";
import { useStore } from "@xyflow/react";
import { Canvas, Legend } from "@/components/topology/Canvas";
import { NodeShell, Tag } from "@/components/topology/MapNode";
import { READABLE_ZOOM } from "@/components/topology/viewport";
import { isOtherNamespaces, type KubernetesTopologyCard, type KubernetesTopologyView } from "@/lib/kubernetesTopologyApi";
import { cardHealth, cardName, cardSubtitle, healthDot } from "./cardText";
import { cardIcon } from "./kindIcons";
import { GRID_FROM, gridLayout, layoutSignature, layoutView, type LayoutInput } from "./kubernetesLayout";
import { KUBERNETES_LEGEND, kubernetesLineStyle } from "./lineStyles";

// The map every Topology level draws: the kit's canvas with Kubernetes
// cards, line styles and key. Each level says what a card press does.

/**
 * A card button's name: first its visible words in the order they show
 * (name, tag, the line under it, the broken count), so the name a reader
 * hears holds what a sighted user reads, then what pressing it does and its
 * health.
 */
function cardLabel(name: string, tag: string, subtitle: string, broken: number, verb: string, dot: "critical" | "warn" | null): string {
  const shown = [name, tag, subtitle, broken ? `${broken} broken` : ""].filter(Boolean).join(" ");
  // The no-break spaces that keep "Kind N" on one line are layout only; the name reads them as plain spaces.
  return [shown, verb, dot === "critical" ? "critical" : dot === "warn" ? "warning" : ""].filter(Boolean).join(", ").replace(/\u00a0/g, " ");
}

/** Below this zoom a card's words are too small to read, so cards draw as plain tiles. */
export const TILE_ZOOM = 0.4;

/**
 * A card as a plain tile, for a zoomed-out map: an outline and nothing
 * else. A broken one is outlined red and keeps its name above it; any other
 * shows its name on hover or keyboard focus. The tag is scaled by one over
 * the zoom, so it reads at the same size however far out the map is.
 * A faint tile holds none of the kinds shown and draws as faint as its card.
 */
function Tile({ name, label, run, broken, warn, faint, attrs }: { name: string; label?: string; run?: () => void; broken: boolean; warn: boolean; faint: boolean; attrs: Record<string, string> }) {
  const cls = clsx(
    "group/tile relative block h-full w-full rounded-card border-2 bg-surface-raised focus:outline-none focus-visible:ring-4 focus-visible:ring-accent",
    broken ? "border-sev-critical" : warn ? "border-sev-warn" : "border-ink-500/70 hover:border-ink-300",
    faint && "opacity-60",
  );
  const tag = (
    <span
      className={clsx(
        "pointer-events-none absolute bottom-full left-1/2 mb-1 origin-bottom whitespace-nowrap rounded-control border bg-surface px-1.5 py-0.5 text-2xs font-semibold",
        broken ? "border-sev-critical text-sev-critical-text" : "hidden border-ink-500 text-ink-50 group-hover/tile:block group-focus-visible/tile:block",
      )}
      style={{ transform: "translateX(-50%) scale(var(--map-unzoom, 1))" }}
      data-tile-name
    >
      {name}
    </span>
  );
  const more = { ...attrs, ...(broken ? { "data-tile-broken": "" } : {}), ...(faint ? { "data-dimmed": "true" } : {}) };
  return run ? (
    <button type="button" className={cls} onClick={run} aria-label={label} title={name} data-tile {...more}>
      {tag}
    </button>
  ) : (
    <div className={cls} title={name} data-tile {...more}>
      {tag}
    </div>
  );
}

/** A card, or its tile when the map is zoomed out past reading. */
function MapCard({ tile, card }: { tile: ReactNode; card: ReactNode }) {
  const far = useStore((s) => s.transform[2] < TILE_ZOOM);
  return <>{far ? tile : card}</>;
}

export interface TopologyMapProps {
  view: KubernetesTopologyView;
  label: string;
  fileName: string;
  /** What pressing a card does, and the verb a screen reader hears after the card's own words ("open namespace"). */
  action: (c: KubernetesTopologyCard) => { verb: string; run: () => void } | null;
  active?: string | null;
  /** The card the map is about (Focus's resource): drawn as the hub. */
  hub?: string | null;
  drawerOpen?: boolean;
  toolbarStart?: ReactNode;
  /** Namespace and app cards that hold none of the kinds shown: drawn faint. */
  dimmed?: Set<string>;
}

const NO_DIMMED = new Set<string>();

export function TopologyMap({ view, label, fileName, action, active = null, hub = null, drawerOpen = false, toolbarStart, dimmed = NO_DIMMED }: TopologyMapProps) {
  // The signature walks every card and line, so it is worked out once per answer, not on every render.
  const signature = useMemo(() => layoutSignature(view), [view]);
  // A crowded view is a grid fitted to the pane; a smaller one is laid out by its lines.
  const grid = view.cards.length >= GRID_FROM;
  // Laid out from the signature alone, so only a change to the cards or links moves anything.
  const layout = useMemo(() => (grid ? gridLayout : layoutView)(JSON.parse(signature) as LayoutInput), [signature, grid]);
  const alternative = useMemo(() => (grid ? undefined : layoutView(JSON.parse(signature) as LayoutInput, "TB")), [signature, grid]);
  const byId = useMemo(() => new Map(view.cards.map((c) => [c.id, c])), [view.cards]);

  const renderNode = useCallback(
    (id: string) => {
      const c = byId.get(id);
      if (!c) return null;
      const act = action(c);
      const dot = healthDot(cardHealth(c));
      const faint = dimmed.has(id);
      const subtitle = faint ? "No shown kinds" : cardSubtitle(c, view.edges);
      const name = cardName(c);
      const label = act ? cardLabel(name, c.external ? "Outside" : "", subtitle, c.broken, act.verb, dot) : undefined;
      const attrs = { "data-card": id, "data-type": c.type };
      const card = (
        <NodeShell
          as={act ? "button" : "div"}
          onClick={act?.run}
          icon={cardIcon(c)}
          title={name}
          titleText={c.type === "not_read" && c.reason ? `${name}: ${c.reason}` : name}
          tag={c.external ? <Tag>Outside</Tag> : undefined}
          subtitle={subtitle || undefined}
          subtitleText={subtitle}
          dot={dot}
          dotLabel={dot === "critical" ? "Critical" : dot === "warn" ? "Warning" : undefined}
          aside={c.broken ? <span className="rounded-full bg-sev-critical/15 px-1.5 text-2xs font-semibold tabular-nums text-sev-critical-text" title={`${c.broken} broken`} aria-hidden="true">{c.broken.toLocaleString()}</span> : undefined}
          variant={c.type === "not_read" ? "not_connected" : c.external ? "outside" : id === hub ? "hub" : "default"}
          className={isOtherNamespaces(c) ? "opacity-70" : faint ? "opacity-60" : undefined}
          selected={id === active}
          attrs={{ "aria-label": label, ...attrs, ...(faint ? { "data-dimmed": true } : {}) }}
        />
      );
      const tile = <Tile name={name} label={label} run={act?.run} broken={c.broken > 0 || dot === "critical"} warn={dot === "warn"} faint={faint} attrs={attrs} />;
      return <MapCard tile={tile} card={card} />;
    },
    [byId, action, active, hub, view.edges, dimmed],
  );

  const describe = useCallback(
    (id: string) => {
      const c = byId.get(id);
      return c ? { title: cardName(c), subtitle: cardSubtitle(c, view.edges), dashed: c.type === "not_read" || c.external, accent: id === hub || id === active } : undefined;
    },
    [byId, hub, active, view.edges],
  );

  const keys = useMemo(() => {
    const drawn = new Set(layout.edges.map((e) => e.kind));
    if (view.cards.some((c) => c.type === "not_read") && !drawn.has("unread")) drawn.add("unread-card");
    return [...drawn];
  }, [layout, view.cards]);

  return (
    <>
      <Canvas
        layout={layout}
        alternative={alternative}
        label={label}
        renderNode={renderNode}
        describe={describe}
        active={active}
        fileName={fileName}
        readable={grid ? undefined : READABLE_ZOOM}
        navigation
        drawerOpen={drawerOpen}
        reveal={active}
        toolbarStart={toolbarStart}
        lineStyle={kubernetesLineStyle}
        tall
      />
      <Legend keys={keys} legend={KUBERNETES_LEGEND} />
    </>
  );
}
