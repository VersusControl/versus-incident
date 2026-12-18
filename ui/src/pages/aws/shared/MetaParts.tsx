import clsx from "clsx";

/**
 * A row's muted detail line. Each part is its own element, set apart by spacing
 * alone, and truncates on its own with the full text in a tooltip.
 */
export function MetaParts({ parts, className = "text-xs" }: { parts: (string | null | undefined | false)[]; className?: string }) {
  const shown = parts.filter((p): p is string => Boolean(p));
  return (
    <span className={clsx("flex min-w-0 flex-wrap gap-x-3 text-ink-300", className)} data-meta>
      {shown.map((p, i) => (
        <span key={i} className="min-w-0 max-w-full truncate" title={p}>
          {p}
        </span>
      ))}
    </span>
  );
}
