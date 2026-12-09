import { describe, expect, it } from "vitest";
import type { AwsIssuesPage } from "@/lib/api";
import { issue, issuesPage } from "./issuesFixtures";
import { sameCounts, sameRows } from "./issuePages";

const ids = (...n: number[]) => n.map((i) => issue({ id: `i${i}`, title: `Issue ${i}` }));
const pageOf = (items: ReturnType<typeof ids>, next: string | null): AwsIssuesPage => issuesPage({ items, next_cursor: next });

describe("first page change", () => {
  const base = ids(0, 1, 2);
  it.each([
    ["the same rows", base, true],
    ["another order", [base[1], base[0], base[2]], false],
    ["a row gone", base.slice(0, 2), false],
    ["a row added", [...base, ...ids(3)], false],
    ["a new version", [base[0], { ...base[1], version: base[1].version + 1 }, base[2]], false],
  ])("%s", (_, items, same) => {
    expect(sameRows(pageOf(base, "x"), pageOf(items, "x"))).toBe(same);
  });
});

describe("first page counts", () => {
  const base = issuesPage();
  const with_ = (summary: Partial<NonNullable<AwsIssuesPage["summary"]>>, top: Partial<AwsIssuesPage> = {}) =>
    issuesPage({ ...top, summary: { ...base.summary!, ...summary } });
  it("is the same when no count moved", () => {
    expect(sameCounts(base, issuesPage(), "open")).toBe(true);
  });
  it.each(["open", "critical", "high", "worth_a_look"] as const)("differs when %s moves on the Open tab", (k) => {
    expect(sameCounts(base, with_({ [k]: base.summary![k] + 1 }), "open")).toBe(false);
  });
  it("differs when the rejected count moves, on either tab", () => {
    const fresh = issuesPage({ rejected_count: 4, summary: { ...base.summary!, rejected_count: 4 } });
    expect(sameCounts(base, fresh, "open")).toBe(false);
    expect(sameCounts(base, fresh, "rejected")).toBe(false);
  });
  it("on the Rejected tab looks only at the rejected count", () => {
    expect(sameCounts(base, with_({ open: 99, critical: 9 }), "rejected")).toBe(true);
  });
});
