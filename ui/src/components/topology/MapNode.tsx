import type { ComponentType, ReactNode } from "react";
import type { LucideProps } from "lucide-react";
import clsx from "clsx";

// One card shape for every Topology map: an icon in a small tile, a name,
// one muted line under it, a status dot on the tile and room for a badge
// and actions on the right. Variants say what the card is: the hub, an end
// we cannot read (dashed), an end outside what the map covers (dashed), a
// card standing for several resources folded together (muted: flat, with a
// quieter name).
// Text never overflows: the name and the line under it each wrap to two lines; anything cut ends with an ellipsis and is whole in the hover title.

/** A line icon, as the page passes it in. */
export type Icon = ComponentType<LucideProps>;

export type NodeVariant = "default" | "hub" | "outside" | "not_connected" | "muted";

export interface NodeShellProps {
  /** A button when the whole card is one action; a div when it holds its own buttons. */
  as?: "button" | "div";
  onClick?: () => void;
  icon: Icon;
  title: ReactNode;
  /** The whole name, for the hover title when the card cuts it. */
  titleText: string;
  /** A small pill after the name: a short word, or the grouping rule. */
  tag?: ReactNode;
  subtitle?: ReactNode;
  subtitleText?: string;
  /** Right-hand side: a count badge, actions. */
  aside?: ReactNode;
  /** A small dot on the icon tile: red for critical, amber for a warning. */
  dot?: "critical" | "warn" | null;
  dotLabel?: string;
  variant?: NodeVariant;
  selected?: boolean;
  /** A thick amber bar on the left: the likely cause, or a recent change. */
  marked?: boolean;
  pressed?: boolean;
  className?: string;
  attrs?: Record<string, string | boolean | undefined>;
  children?: ReactNode;
}

export function NodeShell({
  as = "div",
  onClick,
  icon: IconC,
  title,
  titleText,
  tag,
  subtitle,
  subtitleText,
  aside,
  dot,
  dotLabel,
  variant = "default",
  selected = false,
  marked = false,
  pressed,
  className,
  attrs,
  children,
}: NodeShellProps) {
  const dashed = variant === "not_connected" || variant === "outside";
  const cls = clsx(
    "group/node relative flex h-full w-full min-w-0 items-center gap-3 rounded-card border px-3 text-left transition-colors",
    "focus:outline-none focus-visible:ring-2 focus-visible:ring-link focus-visible:ring-offset-1 focus-visible:ring-offset-surface",
    dashed ? "border-dashed border-ink-400 bg-surface" : variant === "muted" ? "border-ink-500/90 bg-surface" : "border-ink-500/70 bg-surface-raised shadow-card",
    selected && "border-solid border-accent-bright ring-1 ring-accent-bright",
    !selected && as === "button" && "hover:border-ink-400",
    marked && "border-l-4 border-l-sev-warn",
    className,
  );
  const body = (
    <>
      <span
        className={clsx(
          "relative grid h-9 w-9 shrink-0 place-items-center rounded-control border",
          variant === "hub" ? "border-accent/50 bg-accent-subtle text-link" : "border-ink-500/60 bg-surface text-ink-200",
        )}
        aria-hidden={dot ? undefined : true}
      >
        <IconC size={18} strokeWidth={1.6} aria-hidden="true" />
        {dot && (
          <span
            className={clsx("absolute -right-1 -top-1 h-2.5 w-2.5 rounded-full ring-2 ring-surface-raised", dot === "critical" ? "bg-sev-critical" : "bg-sev-warn")}
            role="img"
            aria-label={dotLabel}
            data-problem
          />
        )}
      </span>
      <span className="flex min-w-0 flex-1 flex-col">
        <span className="flex min-w-0 items-start gap-1.5">
          {/* A name wraps to a second line before it is cut; the whole name is in the hover title. */}
          <span className={clsx("line-clamp-2 min-w-0 flex-1 text-sm font-semibold leading-snug [overflow-wrap:anywhere]", variant === "muted" ? "text-ink-200" : "text-ink-50")} title={titleText}>
            {title}
          </span>
          {/* A space between each piece of text, so the card's text reads as words (name, tag, line) to assistive tech; flex layout draws none. */}
          {tag !== undefined && " "}
          {tag}
        </span>
        {subtitle !== undefined && " "}
        {subtitle !== undefined && (
          <span className="mt-0.5 line-clamp-2 min-w-0 text-xs leading-4 text-ink-200 [overflow-wrap:anywhere]" title={subtitleText}>
            {subtitle}
          </span>
        )}
      </span>
      {aside && " "}
      {aside && <span className="flex shrink-0 items-center gap-1.5">{aside}</span>}
      {children}
    </>
  );
  if (as === "button") {
    return (
      <button type="button" onClick={onClick} aria-pressed={pressed} className={cls} title={titleText} {...attrs}>
        {body}
      </button>
    );
  }
  return (
    <div className={cls} {...attrs}>
      {body}
    </div>
  );
}

/** A small pill after a card's name. */
export function Tag({ children, title, attrs, long = false }: { children: ReactNode; title?: string; attrs?: Record<string, string | boolean | undefined>; long?: boolean }) {
  // A short word is never cut; free text (a grouping rule) may be, with its whole text in the title.
  return (
    <span
      className={clsx("mt-0.5 shrink-0 whitespace-nowrap rounded-full border border-ink-500 px-1.5 text-2xs leading-4 text-ink-200", long && "max-w-[40%] truncate")}
      title={title}
      {...attrs}
    >
      {children}
    </span>
  );
}
