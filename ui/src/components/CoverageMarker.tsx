import { type ReactNode } from "react";
import { createPortal } from "react-dom";
import { AlertCircle } from "lucide-react";
import { useAnchoredPopover } from "@/lib/useAnchoredPopover";

/**
 * A single, keyboard- and touch-accessible disclosure for unreadable evidence
 * or a page's warnings. Nothing renders when there is nothing to say.
 */
export function CoverageMarker({ reasons, label = "Incomplete data", heading = "Some data is incomplete", regionLabel = "Resource coverage details", listLabel = "Coverage reasons" }: { reasons: ReactNode[]; label?: ReactNode; heading?: string | null; regionLabel?: string; listLabel?: string }) {
  const { open, triggerProps, panelProps } = useAnchoredPopover();
  const unique = [...new Set(reasons)].filter(Boolean);
  if (!unique.length) return null;
  return <>
    <button {...triggerProps} type="button" data-coverage-marker
      className="inline-flex min-h-7 shrink-0 items-center gap-1 whitespace-nowrap rounded-control px-1.5 text-xs text-ink-300 underline decoration-dotted underline-offset-2 hover:bg-ink-700 hover:text-ink-100 focus-visible:outline focus-visible:outline-2 focus-visible:outline-link">
      <AlertCircle size={12} aria-hidden="true" className="shrink-0" />{label}
    </button>
    {open && createPortal(<div {...panelProps} role="region" aria-label={regionLabel}
      className="fixed overflow-auto rounded-control border border-ink-600 bg-surface-raised p-3 text-xs text-ink-200 shadow-overlay">
      {heading && <p className="mb-2 font-medium">{heading}</p>}
      <ul tabIndex={unique.length > 6 ? 0 : undefined} aria-label={listLabel} className="space-y-1 break-words">{unique.map((reason, index) => <li key={typeof reason === "string" ? reason : index}>{reason}</li>)}</ul>
    </div>, document.body)}
  </>;
}
