import { useEffect, useRef, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { AlertTriangle } from "lucide-react";
import { useAnchoredPopover } from "@/lib/useAnchoredPopover";

/**
 * One thing the page wants the reader to know about its data: partial reads,
 * gaps, a lost connection. `attrs` carries the item's data hooks.
 */
export interface PageWarning {
  key: string;
  text: ReactNode;
  /** More about it under the line, such as the list of gaps. */
  details?: ReactNode;
  /** Links or buttons that act on it, such as Details › to the coverage view. */
  actions?: ReactNode;
  attrs?: Record<`data-${string}`, string>;
}

/** How long the panel waits for the pointer to cross from the icon into it. */
const HOVER_GRACE_MS = 200;

/**
 * The page's warnings behind one amber icon in the top bar, next to the title.
 * Hovering, focusing or pressing the icon opens a panel listing each warning
 * with its links; Escape closes it and returns focus to the icon. With no
 * warning there is no icon.
 */
export function PageWarnings({ warnings }: { warnings: readonly PageWarning[] }) {
  const { open, setOpen, triggerProps, panelProps } = useAnchoredPopover({ width: 380, bridgeFocus: true, align: "start" });
  const leaving = useRef<ReturnType<typeof setTimeout>>();
  const stay = () => clearTimeout(leaving.current);
  useEffect(() => stay, []);
  if (warnings.length === 0) return null;
  const name = `${warnings.length} ${warnings.length === 1 ? "warning" : "warnings"}`;
  return (
    <>
      <button
        {...triggerProps}
        type="button"
        aria-label={name}
        onMouseEnter={() => {
          stay();
          triggerProps.onMouseEnter();
        }}
        onMouseLeave={() => {
          // The pointer may be on its way into the panel; a focused icon keeps it open.
          stay();
          leaving.current = setTimeout(() => {
            if (document.activeElement !== triggerProps.ref.current) setOpen(false);
          }, HOVER_GRACE_MS);
        }}
        className="inline-flex size-7 shrink-0 items-center justify-center rounded-control text-sev-warn hover:bg-ink-700 focus:outline-none focus-visible:ring-2 focus-visible:ring-accent"
        data-page-warnings={warnings.length}
      >
        <AlertTriangle size={16} aria-hidden="true" />
      </button>
      {open &&
        createPortal(
          <div
            {...panelProps}
            role="region"
            aria-label="Warnings"
            onMouseEnter={stay}
            className="fixed overflow-auto rounded-control border border-ink-500 bg-surface-raised p-3 text-xs text-ink-100 shadow-overlay"
            data-page-warnings-panel
          >
            <ul className="space-y-3">
              {warnings.map((w) => (
                <li key={w.key} className="space-y-1.5 [&+li]:border-t [&+li]:border-ink-500/40 [&+li]:pt-3" {...w.attrs}>
                  <p className="flex items-start gap-2">
                    <AlertTriangle size={14} aria-hidden="true" className="mt-px shrink-0 text-sev-warn" />
                    <span className="min-w-0">{w.text}</span>
                  </p>
                  {w.details && <div className="pl-[1.375rem]">{w.details}</div>}
                  {w.actions && <div className="flex flex-wrap items-center gap-x-4 gap-y-1 pl-[1.375rem]">{w.actions}</div>}
                </li>
              ))}
            </ul>
          </div>,
          document.body,
        )}
    </>
  );
}
