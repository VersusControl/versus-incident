import { useEffect, useRef } from "react";
import clsx from "clsx";
import { Eye, EyeOff, PanelLeftClose, PanelLeftOpen, RotateCcw } from "lucide-react";
import { isShown, type ShownKinds } from "./kindFilter";
import { busyButtonProps } from "@/lib/busyButton";

// The Filters panel beside the map: Show all, Hide all, Refresh, and one
// eye per kind with how many the current view holds. A kind this identity
// cannot read stays in its group, greyed, with no toggle.

export interface KindFilterPanelProps {
  groups: Array<{ label: string; kinds: string[] }>;
  counts: Record<string, number>;
  unread: string[];
  shown: ShownKinds;
  onShown: (shown: ShownKinds) => void;
  onRefresh: () => void;
  refreshing: boolean;
  open: boolean;
  onOpen: (open: boolean) => void;
  /** A map is drawn beside the panel: the panel then takes its height from the map and scrolls inside it. */
  besideMap?: boolean;
}

export function KindFilterPanel({ groups, counts, unread, shown, onShown, onRefresh, refreshing, open, onOpen, besideMap = false }: KindFilterPanelProps) {
  // Collapse and Expand are two buttons in two places: the one the reader pressed hands keyboard focus to the other.
  const fold = useRef<HTMLButtonElement>(null);
  const unfold = useRef<HTMLButtonElement>(null);
  const pressed = useRef(false);
  useEffect(() => {
    if (!pressed.current) return;
    pressed.current = false;
    (open ? fold : unfold).current?.focus();
  }, [open]);
  const toggleOpen = (next: boolean) => {
    pressed.current = true;
    onOpen(next);
  };
  if (!open) {
    return (
      <aside className="min-w-0 border-b border-ink-500/40 p-1.5 md:border-b-0 md:border-r" aria-label="Topology filters" data-filters="closed">
        <button ref={unfold} type="button" className="map-tool" aria-label="Expand filters" title="Show filters" aria-expanded={false} onClick={() => toggleOpen(true)}>
          <PanelLeftOpen size={15} aria-hidden="true" />
        </button>
      </aside>
    );
  }
  const blocked = new Set(unread);
  const listed = groups.flatMap((g) => g.kinds).filter((k) => !blocked.has(k));
  const toggle = (kind: string, on: boolean) => {
    const next = new Set(shown ?? listed);
    if (on) next.add(kind);
    else next.delete(kind);
    onShown([...next]);
  };
  return (
    // Beside a map the panel fills the row the map sets and scrolls inside itself, so a long list of kinds
    // never makes the map taller than the window. Beside a list, a notice or nothing, and stacked above
    // the map on a phone, it keeps its own height, so every kind stays in reach.
    <aside className="relative min-w-0 border-b border-ink-500/40 md:min-h-80 md:border-b-0 md:border-r" aria-label="Topology filters" data-filters="open">
      <div className={clsx("flex min-w-0 flex-col", besideMap && "md:absolute md:inset-0")} data-filters-frame>
        <div className="flex shrink-0 items-center justify-between border-b border-ink-500/40 py-2 pl-3 pr-2">
          <span className="text-xs font-semibold text-ink-100">Filters</span>
          <div className="flex gap-1">
            <button type="button" className="map-tool" aria-label="Show all" title="Show all kinds" aria-pressed={shown === null} onClick={() => onShown(null)}>
              <Eye size={15} aria-hidden="true" />
            </button>
            <button type="button" className="map-tool" aria-label="Hide all" title="Hide all kinds" aria-pressed={shown?.length === 0} onClick={() => onShown([])}>
              <EyeOff size={15} aria-hidden="true" />
            </button>
            <button ref={fold} type="button" className="map-tool" aria-label="Collapse filters" title="Hide filters" aria-expanded={true} onClick={() => toggleOpen(false)}>
              <PanelLeftClose size={15} aria-hidden="true" />
            </button>
          </div>
        </div>
        <div className="flex shrink-0 items-center gap-2 border-b border-ink-500/40 py-1.5 pl-3 pr-2 text-xs text-ink-200">
          <span className="flex-1">Refresh</span>
          <button type="button" className="map-tool" aria-label="Refresh topology" title="Refresh topology" {...busyButtonProps(refreshing, onRefresh)}>
            <RotateCcw size={15} aria-hidden="true" />
          </button>
        </div>
        <div className={clsx("min-w-0", besideMap && "md:min-h-0 md:flex-1 md:overflow-y-auto")} data-filters-scroll>
          {groups.map((group) => (
            <details key={group.label} open className="border-b border-ink-500/40 last:border-b-0">
              <summary className="cursor-pointer px-3 py-2 text-xs font-medium text-ink-100">{group.label}</summary>
              <ul className="px-1.5 pb-2">
                {group.kinds.map((kind) => {
                  if (blocked.has(kind)) {
                    return (
                      <li key={kind} className="flex min-h-7 min-w-0 items-center gap-2 px-1.5 text-2xs text-ink-300" data-kind-row={kind} data-no-access>
                        <span className="min-w-0 flex-1 break-words">{kind}</span>
                        <span>no access</span>
                        {/* Keeps the column of eyes lined up. */}
                        <span className="w-7 shrink-0" aria-hidden="true" />
                      </li>
                    );
                  }
                  const visible = isShown(shown, kind);
                  return (
                    <li key={kind} className="flex min-h-7 min-w-0 items-center gap-2 rounded px-1.5 text-2xs hover:bg-ink-600/40" data-kind-row={kind} data-shown={visible}>
                      <span className={clsx("min-w-0 flex-1 break-words", visible ? "text-ink-50" : "text-ink-200")}>{kind}</span>
                      <span className="tabular-nums text-ink-200" data-kind-count>
                        {(counts[kind] ?? 0).toLocaleString()}
                      </span>
                      {/* The name stays the kind; whether it is shown is the pressed state. */}
                      <button type="button" className="map-tool" aria-label={kind} title={`${visible ? "Hide" : "Show"} ${kind}`} aria-pressed={visible} onClick={() => toggle(kind, !visible)}>
                        {visible ? <Eye size={14} aria-hidden="true" /> : <EyeOff size={14} aria-hidden="true" />}
                      </button>
                    </li>
                  );
                })}
              </ul>
            </details>
          ))}
        </div>
      </div>
    </aside>
  );
}
