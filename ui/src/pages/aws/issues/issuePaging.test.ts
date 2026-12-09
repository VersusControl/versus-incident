import { describe, expect, it } from "vitest";
import { issue, issuesPage } from "./issuesFixtures";
import {
  DEFAULT_ISSUE_PAGE_SIZE,
  ISSUE_PAGE_SIZE_KEY,
  firstPage,
  headRefresh,
  nextPage,
  pageCursor,
  pageIndex,
  pageRange,
  previousPage,
  readIssuePageSize,
  saveIssuePageSize,
  stackFor,
} from "./issuePaging";

function store(initial: Record<string, string> = {}) {
  const m = new Map(Object.entries(initial));
  return { getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => void m.set(k, v), m };
}

const refusing = {
  getItem: () => {
    throw new Error("storage off");
  },
  setItem: () => {
    throw new Error("quota");
  },
};

describe("page size memory", () => {
  it("reads 20 when nothing was kept, storage is off or the kept value is not a page size", () => {
    expect(readIssuePageSize(store())).toBe(DEFAULT_ISSUE_PAGE_SIZE);
    expect(DEFAULT_ISSUE_PAGE_SIZE).toBe(20);
    expect(readIssuePageSize(null)).toBe(20);
    expect(readIssuePageSize(refusing)).toBe(20);
    for (const bad of ["35", "0", "-50", "abc", "", "200"]) expect(readIssuePageSize(store({ [ISSUE_PAGE_SIZE_KEY]: bad }))).toBe(20);
  });

  it("keeps the chosen size and reads it back", () => {
    const s = store();
    for (const size of [50, 100, 20] as const) {
      saveIssuePageSize(size, s);
      expect(s.m.get(ISSUE_PAGE_SIZE_KEY)).toBe(String(size));
      expect(readIssuePageSize(s)).toBe(size);
    }
  });

  it("does not throw when storage refuses the write", () => {
    expect(() => saveIssuePageSize(50, refusing)).not.toThrow();
    expect(() => saveIssuePageSize(50, null)).not.toThrow();
  });
});

describe("cursor stack", () => {
  it("starts on page 1 with no cursor, pushes on Next and pops on Previous", () => {
    let s = firstPage("k");
    expect([pageIndex(s), pageCursor(s)]).toEqual([0, ""]);
    s = nextPage(s, "c2");
    s = nextPage(s, "c3");
    expect([pageIndex(s), pageCursor(s)]).toEqual([2, "c3"]);
    s = previousPage(s);
    expect([pageIndex(s), pageCursor(s)]).toEqual([1, "c2"]);
    s = previousPage(previousPage(s));
    expect([pageIndex(s), pageCursor(s)]).toEqual([0, ""]);
  });

  it("stays put on Next with no next cursor", () => {
    const s = nextPage(firstPage("k"), "c2");
    expect(nextPage(s, null)).toBe(s);
    expect(nextPage(s, undefined)).toBe(s);
    expect(nextPage(s, "")).toBe(s);
  });

  it("goes back to page 1 when the scope or page size key changes, and keeps the stack otherwise", () => {
    const s = nextPage(firstPage("open|20"), "c2");
    expect(stackFor(s, "open|20")).toBe(s);
    expect(stackFor(s, "open|50")).toEqual(firstPage("open|50"));
    expect(stackFor(s, '{"kind":"security"}|20')).toEqual(firstPage('{"kind":"security"}|20'));
  });
});

describe("range and total", () => {
  it.each([
    [0, 20, 20, 33, "1–20 of 33"],
    [1, 20, 13, 33, "21–33 of 33"],
    [0, 20, 20, null, "1–20"],
    [2, 50, 50, null, "101–150"],
    [49, 20, 20, 2000, "981–1,000 of 2,000"],
    [1, 20, 20, 40, "21–40 of 40"],
    // Issues closed since page 1 was read: the range stands alone rather than run past the total.
    [1, 20, 20, 33, "21–40"],
    [1, 20, 0, 33, ""],
  ])("page %i of %i with %i rows and total %s reads %s", (index, size, shown, total, want) => {
    expect(pageRange(index, size, shown, total)).toBe(want);
  });
});

describe("the minute's read of page 1", () => {
  const rows = [issue({ id: "a" }), issue({ id: "b" })];
  const base = issuesPage({ items: rows });

  it("replaces page 1 in place and never raises the bar there", () => {
    expect(headRefresh(0, base, issuesPage({ items: [rows[1]] }), "open")).toEqual({ replace: true, changed: false });
  });

  it("on a later page changes no row and raises the bar only when page 1 or its counts moved", () => {
    expect(headRefresh(1, base, issuesPage({ items: rows }), "open")).toEqual({ replace: false, changed: false });
    expect(headRefresh(1, base, issuesPage({ items: [rows[1], rows[0]] }), "open")).toEqual({ replace: false, changed: true });
    expect(headRefresh(3, base, issuesPage({ items: rows, summary: { ...base.summary!, high: base.summary!.high + 1 } }), "open").changed).toBe(true);
  });

  it("with no page 1 to compare, raises no bar", () => {
    expect(headRefresh(1, undefined, issuesPage(), "open")).toEqual({ replace: false, changed: false });
  });
});
