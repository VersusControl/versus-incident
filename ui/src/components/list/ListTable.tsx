import type { KeyboardEvent, MouseEvent, ReactNode } from "react";
import clsx from "clsx";
import { EmptyValue } from "@/components/feedback";
import { SkRows } from "@/components/Skeleton";
import { SortHeader } from "@/components/SortHeader";
import { ListCard, type DataAttrs, type ListFit } from "./ListCard";

type Align = "left" | "right";

export interface ListColumn<T> {
  key: string;
  /** Sentence case; the head uppercases it. */
  header: ReactNode;
  /** The col class, e.g. "w-[18%]" or "w-[8.5rem]". */
  width: string;
  align?: Align;
  /** Drives font, truncation and tooltip. */
  kind?: "text" | "id" | "number" | "chip" | "action";
  /** Present: the header sorts. */
  sortKey?: string;
  hideBelow?: "sm" | "md";
  /** Null or undefined: a known-empty value, drawn as a muted dash. */
  cell: (row: T) => ReactNode;
  /** Full text of a cut cell; the cell's own string by default. */
  tip?: (row: T) => string | undefined;
  /** Hidden words read for the dash. */
  emptyLabel?: string;
}

export interface ListGroup<T> {
  key: string;
  header: ReactNode;
  rows: T[];
  footer?: ReactNode;
}

export interface ListTableProps<T> {
  label: string;
  columns: ListColumn<T>[];
  rows?: T[];
  groups?: ListGroup<T>[];
  rowKey: (row: T) => string;
  rowData?: (row: T) => DataAttrs;
  onOpen?: (row: T) => void;
  activeKey?: string;
  selection?: { selected: ReadonlySet<string>; onChange: (next: Set<string>) => void; label: (row: T) => string };
  sort?: { key: string; dir: "asc" | "desc"; onSort: (key: string) => void };
  status: "loading" | "error" | "ready";
  busy?: boolean;
  error?: ReactNode;
  empty: { title: string; action?: ReactNode; data?: DataAttrs };
  toolbar?: ReactNode;
  pager?: ReactNode;
  minWidth?: string;
  fit?: ListFit;
  /** Placeholder rows on the first load. */
  loadingRows?: number;
  className?: string;
  data?: DataAttrs;
}

const HIDE: Record<"sm" | "md", string> = { sm: "hidden sm:table-cell", md: "hidden md:table-cell" };
const HIDE_COL: Record<"sm" | "md", string> = { sm: "hidden sm:table-column", md: "hidden md:table-column" };
const INTERACTIVE = "a, button, input, label, select, textarea, summary, [role='button']";

function pad(i: number, n: number, selectable: boolean) {
  if (i === 0 && !selectable) return "pl-4 pr-2";
  if (i === n - 1) return "pl-2 pr-4";
  return "px-2";
}

function isEmpty(v: ReactNode) {
  return v === null || v === undefined || v === false || v === "";
}

/**
 * A list as a real table inside a ListCard: fixed column widths, a header
 * that stays at the top of the scroll body, one line per cell (cut, the full
 * value in the tooltip), the dash for a known-empty value, and the first
 * load, error and empty states in place of the rows with the header kept.
 */
export function ListTable<T>({
  label,
  columns,
  rows,
  groups,
  rowKey,
  rowData,
  onOpen,
  activeKey,
  selection,
  sort,
  status,
  busy,
  error,
  empty,
  toolbar,
  pager,
  minWidth = "min-w-[52rem]",
  fit = "viewport",
  loadingRows = 10,
  className,
  data,
}: ListTableProps<T>) {
  const selectable = Boolean(selection);
  const span = columns.length + (selectable ? 1 : 0);
  const all = groups ? groups.flatMap((g) => g.rows) : (rows ?? []);
  const hasRows = all.length > 0;
  const allKeys = all.map(rowKey);
  const allTicked = selectable && hasRows && allKeys.every((k) => selection!.selected.has(k));

  const open = (row: T) => (e: MouseEvent<HTMLTableRowElement>) => {
    if (!onOpen) return;
    const t = e.target as Element;
    if (t.closest(INTERACTIVE) && e.currentTarget.contains(t.closest(INTERACTIVE))) return;
    onOpen(row);
  };
  const openKey = (row: T) => (e: KeyboardEvent<HTMLTableRowElement>) => {
    if (!onOpen || e.key !== "Enter" || e.target !== e.currentTarget) return;
    e.preventDefault();
    onOpen(row);
  };
  const tick = (key: string) => {
    const next = new Set(selection!.selected);
    if (next.has(key)) next.delete(key);
    else next.add(key);
    selection!.onChange(next);
  };

  const renderRow = (row: T) => {
    const key = rowKey(row);
    const active = activeKey !== undefined && activeKey === key;
    return (
      <tr
        key={key}
        className={clsx(
          "group border-b border-ink-500/40 last:border-b-0",
          onOpen && "cursor-pointer hover:bg-ink-600/30 focus-visible:outline focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-link",
          active && "bg-accent-subtle/60",
        )}
        tabIndex={onOpen ? 0 : undefined}
        onClick={onOpen ? open(row) : undefined}
        onKeyDown={onOpen ? openKey(row) : undefined}
        aria-current={active || undefined}
        {...rowData?.(row)}
      >
        {selectable && (
          <td className={clsx("h-10 w-10 py-2 pl-4 pr-2", active && "shadow-[inset_2px_0_0_rgb(var(--accent-bright))]")}>
            <input type="checkbox" aria-label={selection!.label(row)} checked={selection!.selected.has(key)} onChange={() => tick(key)} />
          </td>
        )}
        {columns.map((c, i) => {
          const value = c.cell(row);
          const blank = isEmpty(value);
          const kind = c.kind ?? "text";
          const tip = blank ? undefined : (c.tip?.(row) ?? (typeof value === "string" ? value : undefined));
          return (
            <td
              key={c.key}
              className={clsx(
                "h-10 py-2",
                pad(i, columns.length, selectable),
                c.align === "right" && "text-right",
                kind === "text" && "truncate",
                kind === "text" && (i === 0 ? "text-ink-50" : "text-ink-200"),
                kind === "number" && "truncate font-mono text-xs tabular-nums",
                c.hideBelow && HIDE[c.hideBelow],
                i === 0 && !selectable && active && "shadow-[inset_2px_0_0_rgb(var(--accent-bright))]",
              )}
              title={kind === "text" || kind === "number" ? tip : undefined}
            >
              {blank ? <EmptyValue label={c.emptyLabel ?? "None"} /> : value}
            </td>
          );
        })}
      </tr>
    );
  };

  let body: ReactNode = null;
  let below: ReactNode = null;
  if (status === "loading" && !hasRows) {
    body = (
      <tbody>
        <SkRows rows={loadingRows} cols={span} />
      </tbody>
    );
  } else if (status === "error" && !hasRows) {
    below = (
      <div className="px-4 py-8" data-list-error>
        {error}
      </div>
    );
  } else if (!hasRows) {
    below = (
      <div className="flex flex-col items-center gap-3 px-4 py-12 text-center" data-list-empty {...empty.data}>
        <p className="text-sm text-ink-100">{empty.title}</p>
        {empty.action}
      </div>
    );
  } else if (groups) {
    body = groups.map((g) => (
      <tbody key={g.key} className={clsx(busy && "opacity-60")}>
        <tr className="border-b border-ink-500/40 bg-surface-sunken/40 font-semibold text-ink-50" data-list-group={g.key}>
          <th scope="rowgroup" colSpan={span} className="h-10 py-2 pl-4 pr-4 text-left">
            {g.header}
          </th>
        </tr>
        {g.rows.map(renderRow)}
        {g.footer && (
          <tr>
            <td colSpan={span} className="px-4 py-2 text-xs">
              {g.footer}
            </td>
          </tr>
        )}
      </tbody>
    ));
  } else {
    body = <tbody className={clsx(busy && "opacity-60")}>{all.map(renderRow)}</tbody>;
  }

  return (
    <ListCard label={label} toolbar={toolbar} footer={pager} fit={fit} busy={busy || status === "loading"} className={className} data={data}>
      <table className={clsx("w-full table-fixed text-sm", minWidth)}>
        <caption className="sr-only">{label}</caption>
        <colgroup>
          {selectable && <col className="w-10" />}
          {columns.map((c) => (
            <col key={c.key} className={clsx(c.width, c.hideBelow && HIDE_COL[c.hideBelow])} />
          ))}
        </colgroup>
        <thead>
          <tr className="text-2xs uppercase tracking-wider text-ink-300 [&_button]:uppercase [&_button]:tracking-wider [&_th]:sticky [&_th]:top-0 [&_th]:z-sticky [&_th]:bg-surface-raised [&_th]:shadow-[inset_0_-1px_0_rgb(var(--ink-500)/0.4)]">
            {selectable && (
              <th scope="col" className="py-2 pl-4 pr-2 text-left font-medium">
                <input
                  type="checkbox"
                  aria-label="Select all"
                  checked={allTicked}
                  disabled={!hasRows}
                  onChange={() => selection!.onChange(allTicked ? new Set() : new Set(allKeys))}
                />
              </th>
            )}
            {columns.map((c, i) => {
              const cls = clsx("py-2 font-medium", pad(i, columns.length, selectable), c.align === "right" ? "text-right" : "text-left", c.hideBelow && HIDE[c.hideBelow]);
              return c.sortKey && sort ? (
                <SortHeader
                  key={c.key}
                  label={c.header}
                  active={sort.key === c.sortKey}
                  dir={sort.dir}
                  onSort={() => sort.onSort(c.sortKey!)}
                  className={cls}
                  align={c.align}
                />
              ) : (
                <th key={c.key} scope="col" className={cls}>
                  {c.header}
                </th>
              );
            })}
          </tr>
        </thead>
        {body}
      </table>
      {below}
    </ListCard>
  );
}
