import { useLayoutEffect, useRef, useState } from "react";
import { Copy } from "lucide-react";
import { idCharsThatFit, middleCut } from "@/lib/awsResources";

/** Characters an ID keeps when its column has room for them. */
export const ID_MAX = 26;

/**
 * An ID in a fixed-width font: a long one is cut once, in the middle (start
 * and end kept), never again at its end. The cut follows the cell's width,
 * so a narrow column keeps fewer characters rather than clipping the end.
 * The full ID is in the tooltip and in hidden text for screen readers. The
 * copy button shows on row hover and on focus, beside the ID, never over it:
 * the gap before it is wider than its focus ring reaches.
 */
export function IdText({
  id,
  tip,
  max = ID_MAX,
  onCopy,
  copyLabel,
  copyTitle = "Copy",
}: {
  id: string;
  /** Tooltip text; the ID itself when not given. */
  tip?: string;
  max?: number;
  onCopy?: () => void;
  /** Accessible name of the copy button, e.g. "Copy ARN arn:aws:…". */
  copyLabel?: string;
  copyTitle?: string;
}) {
  const box = useRef<HTMLSpanElement>(null);
  const [fit, setFit] = useState(max);

  useLayoutEffect(() => {
    const el = box.current;
    if (!el) return;
    const measure = () => {
      const shown = el.querySelector<HTMLElement>("[data-id] > [aria-hidden]");
      const chars = shown?.textContent?.length ?? 0;
      if (!shown || chars === 0) return;
      const button = el.querySelector("[data-copy]")?.getBoundingClientRect().width ?? 0;
      const gap = parseFloat(getComputedStyle(el).columnGap) || 0;
      setFit(idCharsThatFit({ cell: el.clientWidth, char: shown.getBoundingClientRect().width / chars, button, gap, max }));
    };
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, [id, max]);

  return (
    <span ref={box} className="flex min-w-0 items-center gap-2">
      <span className="min-w-0 truncate font-mono text-xs text-ink-100" title={tip ?? id} data-id>
        <span aria-hidden="true">{middleCut(id, fit)}</span>
        <span className="sr-only">{id}</span>
      </span>
      {onCopy && (
        <button
          type="button"
          className="btn-icon h-6 w-6 shrink-0 opacity-0 focus:opacity-100 group-hover:opacity-100"
          aria-label={copyLabel ?? `Copy ${id}`}
          title={copyTitle}
          onClick={onCopy}
          data-copy
        >
          <Copy size={12} aria-hidden="true" />
        </button>
      )}
    </span>
  );
}
