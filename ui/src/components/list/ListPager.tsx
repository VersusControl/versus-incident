import { useId } from "react";
import { ChevronLeft, ChevronRight } from "lucide-react";

export interface ListPagerProps {
  /** 1-based; end < start means no rows on this page. */
  start: number;
  end: number;
  total?: number;
  /** The total is a floor: shown as "1,000+". */
  capped?: boolean;
  page: number;
  /** Unknown: no "Page x of y". */
  pageCount?: number;
  canPrevious: boolean;
  canNext: boolean;
  busy?: boolean;
  onPrevious: () => void;
  onNext: () => void;
  pageSize?: { value: number; options: number[]; onChange: (n: number) => void };
  /** The next page failed: one alert line; the rows stay. */
  error?: string;
}

const fmt = (n: number) => n.toLocaleString("en-US");

/** The range a pager shows: "51–100 of 1,234", "+" on a capped total. */
function pagerRangeText({ start, end, total, capped }: Pick<ListPagerProps, "start" | "end" | "total" | "capped">): string {
  const plus = capped ? "+" : "";
  if (end < start) return total != null ? `0 of ${fmt(total)}${plus}` : "0";
  const range = `${fmt(start)}–${fmt(end)}`;
  return total != null ? `${range} of ${fmt(total)}${plus}` : range;
}

/**
 * The one pager under a list: the range on the left; rows per page, "Page x
 * of y" (only when there is more than one page and the count is known),
 * Previous and Next on the right. The buttons stay focusable at an end or
 * while a page loads (aria-disabled, not disabled), so focus is not lost.
 */
export function ListPager({ start, end, total, capped, page, pageCount, canPrevious, canNext, busy, onPrevious, onNext, pageSize, error }: ListPagerProps) {
  const sizeId = useId();
  const prevOff = !canPrevious || Boolean(busy);
  const nextOff = !canNext || Boolean(busy);
  const plus = capped ? "+" : "";
  return (
    <nav className="border-t border-ink-500/40 px-4 py-2.5 text-xs text-ink-300" aria-label="Pages" data-pager>
      <div className="flex flex-wrap items-center justify-between gap-x-6 gap-y-2">
        <span className="tabular-nums" data-range>
          {pagerRangeText({ start, end, total, capped })}
        </span>
        <span className="flex flex-wrap items-center gap-x-6 gap-y-2">
          {pageSize && (
            <span className="flex items-center gap-2">
              <label htmlFor={sizeId}>Rows per page</label>
              <select
                id={sizeId}
                className="rounded-control border border-ink-500 bg-surface px-1.5 py-0.5 text-xs text-ink-100"
                value={pageSize.value}
                onChange={(e) => pageSize.onChange(Number(e.target.value))}
                data-page-size
              >
                {pageSize.options.map((n) => (
                  <option key={n} value={n}>
                    {n}
                  </option>
                ))}
              </select>
            </span>
          )}
          {pageCount != null && pageCount > 1 && (
            <span className="tabular-nums" data-pages>
              Page {fmt(page)} of {fmt(pageCount)}
              {plus}
            </span>
          )}
          <span className="flex gap-2">
            <button type="button" className="btn" aria-disabled={prevOff || undefined} onClick={() => !prevOff && onPrevious()} data-prev>
              <ChevronLeft size={12} aria-hidden="true" />
              Previous
            </button>
            <button type="button" className="btn" aria-disabled={nextOff || undefined} onClick={() => !nextOff && onNext()} data-next>
              Next
              <ChevronRight size={12} aria-hidden="true" />
            </button>
          </span>
        </span>
      </div>
      {error && (
        <p role="alert" className="mt-2 text-sev-critical" data-pager-error>
          {error}
        </p>
      )}
    </nav>
  );
}
