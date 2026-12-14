import { useEffect, useRef, type CSSProperties, type ReactNode } from "react";
import { X } from "lucide-react";
import { DRAWER_WIDTH } from "./viewport";

/**
 * A card's details in a drawer over the right side of the map: it opens
 * when a card is chosen and closes with its button or Escape (unless the
 * key belongs to a field or a list inside it), and the map keeps its width.
 * `top` keeps the map's toolbar above it reachable. Key it by the card, so
 * choosing another card moves focus into its details and back on close.
 */
export function DetailsDrawer({ title, top, onClose, children }: { title: string; top: number; onClose: () => void; children: ReactNode }) {
  const close = useRef<HTMLButtonElement>(null);
  // Opening moves focus into the drawer; closing returns it to the card (or row) that opened it.
  useEffect(() => {
    const opener = document.activeElement instanceof HTMLElement && document.activeElement !== document.body ? document.activeElement : null;
    close.current?.focus();
    return () => {
      if (opener?.isConnected) opener.focus();
    };
  }, []);
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape" || e.defaultPrevented) return;
      const t = e.target as HTMLElement | null;
      if (t?.closest("input, textarea, select, [role=listbox], [aria-expanded=true]")) return;
      onClose();
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [onClose]);
  return (
    // A phone gets a bottom sheet over the lower 60% of the map, so the chosen card stays visible above it;
    // a wider view a drawer on the right, below the bar of map controls.
    <div
      className="pointer-events-none absolute inset-x-0 bottom-0 z-overlay flex h-[60%] items-end p-2 sm:left-auto sm:right-0 sm:top-[var(--drawer-top)] sm:h-auto sm:w-full sm:max-w-[var(--drawer-width)] sm:items-start sm:justify-end sm:p-3"
      style={{ "--drawer-top": `${top}px`, "--drawer-width": `${DRAWER_WIDTH}px` } as CSSProperties}
      data-drawer
    >
      <div role="dialog" aria-modal="false" aria-label={title} className="pointer-events-auto relative max-h-full w-full overflow-y-auto rounded-card shadow-overlay" data-drawer-panel>
        <button ref={close} type="button" className="map-tool absolute right-2 top-2 z-10" aria-label="Close details" title="Close (Esc)" onClick={onClose}>
          <X size={14} aria-hidden="true" />
        </button>
        {children}
      </div>
    </div>
  );
}
