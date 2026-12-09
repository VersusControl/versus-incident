import type { AwsIssuesPage } from "@/lib/api";
import { fmtNumber } from "@/lib/awsEstate";
import { sameCounts, sameRows } from "./issuePages";

// How the queue pages: a fixed number of rows per page on the server's
// keyset cursor, Previous by a stack of the cursors that led here, the
// page size the viewer chose kept in this browser, and the "1–20 of 33"
// range against the total the server counts with the page.

export const ISSUE_PAGE_SIZES = [20, 50, 100] as const;
export type IssuePageSize = (typeof ISSUE_PAGE_SIZES)[number];
export const DEFAULT_ISSUE_PAGE_SIZE: IssuePageSize = 20;
/** Where the viewer's page size is kept in this browser. */
export const ISSUE_PAGE_SIZE_KEY = "versus.aws.issues.pageSize";

type SizeStore = Pick<Storage, "getItem" | "setItem">;

function browserStore(): SizeStore | null {
  try {
    return typeof window === "undefined" ? null : window.localStorage;
  } catch {
    return null;
  }
}

export function isIssuePageSize(n: number): n is IssuePageSize {
  return (ISSUE_PAGE_SIZES as readonly number[]).includes(n);
}

/** The page size this viewer chose before; the default when none, or storage is off. */
export function readIssuePageSize(store: SizeStore | null = browserStore()): IssuePageSize {
  try {
    const n = Number(store?.getItem(ISSUE_PAGE_SIZE_KEY));
    return isIssuePageSize(n) ? n : DEFAULT_ISSUE_PAGE_SIZE;
  } catch {
    return DEFAULT_ISSUE_PAGE_SIZE;
  }
}

/** Keeps the page size for next time. Storage that refuses it is not an error: the size holds for this visit. */
export function saveIssuePageSize(size: IssuePageSize, store: SizeStore | null = browserStore()): void {
  try {
    store?.setItem(ISSUE_PAGE_SIZE_KEY, String(size));
  } catch {
    // Private mode or a full quota: nothing to keep.
  }
}

/**
 * The cursors that led to the shown page, first page first. The first
 * page's cursor is empty. `key` names the scope and page size the cursors
 * belong to; another key starts again from page 1.
 */
export interface PageStack {
  key: string;
  cursors: string[];
}

export function firstPage(key: string): PageStack {
  return { key, cursors: [""] };
}

/** The stack for `key`: the same one, or page 1 when the scope or page size changed. */
export function stackFor(stack: PageStack, key: string): PageStack {
  return stack.key === key ? stack : firstPage(key);
}

/** The next page after the shown one. No cursor means there is none: the stack stays. */
export function nextPage(stack: PageStack, next: string | null | undefined): PageStack {
  if (!next) return stack;
  return { ...stack, cursors: [...stack.cursors, next] };
}

/** The page before the shown one; page 1 stays page 1. */
export function previousPage(stack: PageStack): PageStack {
  return stack.cursors.length <= 1 ? stack : { ...stack, cursors: stack.cursors.slice(0, -1) };
}

/** The shown page, counted from 0. */
export function pageIndex(stack: PageStack): number {
  return stack.cursors.length - 1;
}

/** The cursor the shown page is read with; empty for page 1. */
export function pageCursor(stack: PageStack): string {
  return stack.cursors[stack.cursors.length - 1] ?? "";
}

/**
 * The shown rows' range, "21–40 of 33" style, against the total the server
 * counted in the same read as the page. A page with no rows has no range.
 * The range alone shows only when there is no total (an older server) or
 * when issues closed since the earlier pages were read, so the range runs
 * past the total and "1,001–1,030 of 1,029" would contradict itself.
 */
export function pageRange(index: number, size: number, shown: number, total: number | null | undefined): string {
  if (shown <= 0) return "";
  const from = index * size + 1;
  const to = index * size + shown;
  const of = typeof total === "number" && Number.isFinite(total) && total >= to ? ` of ${fmtNumber(total)}` : "";
  return `${fmtNumber(from)}–${fmtNumber(to)}${of}`;
}

/**
 * What the minute's read of page 1 does. On page 1 it replaces the rows in
 * place. On a later page it never moves a row: it only says whether page 1
 * or the counts differ from page 1 as it was when the viewer left it.
 */
export function headRefresh(
  index: number,
  baseline: AwsIssuesPage | undefined,
  head: AwsIssuesPage,
  tab: "open" | "rejected",
): { replace: boolean; changed: boolean } {
  if (index === 0) return { replace: true, changed: false };
  if (!baseline) return { replace: false, changed: false };
  return { replace: false, changed: !sameRows(baseline, head) || !sameCounts(baseline, head, tab) };
}
