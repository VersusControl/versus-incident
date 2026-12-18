import type { ReactNode } from "react";
import clsx from "clsx";

export type ListFit = "viewport" | "content";
export type DataAttrs = Record<`data-${string}`, string | undefined>;

/**
 * The card a list lives in: an optional toolbar, the scroll body, an
 * optional footer (the pager).
 *
 * `fit="viewport"`: the card takes the height its parent gives it (a flex
 * column or a stretched grid row that ends at the window's bottom) and the
 * body scrolls inside it, both ways, so the pager below stays in view. The
 * card never sets a height from the window itself. Scroll padding keeps a
 * row brought into view (by focus or a link) clear of the sticky header.
 * Below `lg` it sets no height and the page scrolls (a phone reads a list
 * as a page).
 * `fit="content"`: a small summary table; no inner scroll.
 */
export function ListCard({
  label,
  toolbar,
  footer,
  fit = "viewport",
  busy,
  className,
  data,
  children,
}: {
  label: string;
  toolbar?: ReactNode;
  footer?: ReactNode;
  fit?: ListFit;
  busy?: boolean;
  className?: string;
  /** Hooks for tests and styles on the card, e.g. { "data-resource-table": "" }. */
  data?: DataAttrs;
  children: ReactNode;
}) {
  return (
    <section
      aria-label={label}
      aria-busy={busy || undefined}
      className={clsx("card flex min-w-0 flex-col overflow-hidden", fit === "viewport" && "lg:min-h-[18rem] lg:flex-1", className)}
      data-list-card={fit}
      {...data}
    >
      {toolbar && <div className="shrink-0">{toolbar}</div>}
      <div className={clsx("min-w-0", fit === "viewport" ? "min-h-0 flex-1 scroll-pt-10 overflow-auto" : "overflow-x-auto")} data-list-scroll>
        {children}
      </div>
      {footer && <div className="shrink-0">{footer}</div>}
    </section>
  );
}
