import { describe, expect, it } from "vitest";
import { mergedLogGaps } from "./kubernetesBreakLogMerge";

describe("mergedLogGaps", () => {
  it("merges readable gaps and keeps unreadable ones unmerged at the end", () => {
    const unreadable = { from: "not a time", to: "2026-10-14T12:02:00Z" };
    const open = { from: "2026-10-14T12:04:00Z", to: "" };
    expect(mergedLogGaps([
      unreadable,
      { from: "2026-10-14T12:01:00Z", to: "2026-10-14T12:02:00Z" },
      open,
      { from: "2026-10-14T12:02:00Z", to: "2026-10-14T12:03:00Z" },
    ])).toEqual([
      { from: "2026-10-14T12:01:00Z", to: "2026-10-14T12:03:00Z" },
      unreadable,
      open,
    ]);
  });
});
