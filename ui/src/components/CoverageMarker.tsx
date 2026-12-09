import { type ReactNode } from "react";
import { createPortal } from "react-dom";
import { AlertCircle } from "lucide-react";
import { useAnchoredPopover } from "@/lib/useAnchoredPopover";

/** A single, keyboard- and touch-accessible disclosure for unreadable evidence. */
export function CoverageMarker({ reasons }: { reasons: ReactNode[] }) {
  const { open, triggerProps, panelProps } = useAnchoredPopover();
  const unique = [...new Set(reasons)].filter(Boolean);
  if (!unique.length) return null;
  return <>
    <button {...triggerProps} type="button" data-coverage-marker
      className="inline-flex min-h-7 shrink-0 items-center gap-1 whitespace-nowrap rounded-control px-1.5 text-xs text-ink-300 underline decoration-dotted underline-offset-2 hover:bg-ink-700 hover:text-ink-100 focus-visible:outline focus-visible:outline-2 focus-visible:outline-accent">
      <AlertCircle size={12} aria-hidden="true" className="shrink-0" />Incomplete data
    </button>
    {open && createPortal(<div {...panelProps} role="region" aria-label="Resource coverage details"
      className="fixed overflow-auto rounded-control border border-ink-600 bg-surface-raised p-3 text-xs text-ink-200 shadow-overlay">
      <p className="font-medium">Some data is incomplete</p>
      <ul tabIndex={unique.length > 6 ? 0 : undefined} aria-label="Coverage reasons" className="mt-2 space-y-1 break-words">{unique.map((reason, index) => <li key={typeof reason === "string" ? reason : index}>{reason}</li>)}</ul>
    </div>, document.body)}
  </>;
}
