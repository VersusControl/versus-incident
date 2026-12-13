import type { ReactNode } from "react";
import clsx from "clsx";

export interface ListRow {
  key: string;
  cells: ReactNode[];
  onClick?: () => void;
  /** A row the map draws dashed: not read, or outside what the map covers. */
  dashed?: boolean;
  /** A row with nothing to open, as the map greys its card: faint, marked disabled, no action and no button. */
  disabled?: boolean;
}

/**
 * The List view of a map. On a phone the second column moves under the name
 * instead of running off the card, and a long name truncates rather than
 * pushing the last column past the card's edge; from the small breakpoint up it is a
 * column of its own. A row with an action opens it by its name's button, so
 * the keyboard reaches every row; a disabled row is faint and takes no action.
 */
export function ListTable({ head, rows }: { head: string[]; rows: ListRow[] }) {
  return (
    <div className="overflow-x-auto" data-list>
      <table className="w-full text-sm sm:min-w-[32rem]">
        <thead>
          <tr className="text-2xs uppercase tracking-wider text-ink-200">
            {head.map((h, i) => (
              <th key={h} className={clsx("px-4 py-2 font-medium", i === 0 ? "text-left" : "text-right", i === 1 && "hidden sm:table-cell")}>
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => {
            const open = r.disabled ? undefined : r.onClick;
            return (
              <tr
                key={r.key}
                className={clsx("border-t border-ink-500/40", open && "cursor-pointer hover:bg-ink-600/30", r.dashed && "text-ink-200", r.disabled && "opacity-60")}
                onClick={open}
                aria-disabled={r.disabled || undefined}
                data-dimmed={r.disabled || undefined}
              >
                {r.cells.map((c, i) => (
                  <td
                    key={i}
                    className={clsx(
                      "px-4 py-2",
                      // On a phone the name column takes only the width left over and truncates, so the last column keeps its padding inside the card.
                      i === 0 ? "w-full max-w-0 text-left text-ink-50 sm:w-auto sm:max-w-[18rem]" : "max-w-[18rem] truncate whitespace-nowrap text-right font-mono text-xs tabular-nums text-ink-100",
                      i === 1 && "hidden sm:table-cell",
                    )}
                  >
                    {i === 0 ? (
                      <>
                        {open ? (
                          <button
                            type="button"
                            className="block max-w-full truncate text-left focus:outline-none focus-visible:ring-2 focus-visible:ring-link"
                            onClick={(e) => {
                              e.stopPropagation();
                              open();
                            }}
                          >
                            {c}
                          </button>
                        ) : (
                          <span className="block truncate">{c}</span>
                        )}
                        {r.cells.length > 1 && (
                          <span className="block truncate text-xs text-ink-200 sm:hidden" data-list-second>
                            {r.cells[1]}
                          </span>
                        )}
                      </>
                    ) : (
                      c
                    )}
                  </td>
                ))}
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
