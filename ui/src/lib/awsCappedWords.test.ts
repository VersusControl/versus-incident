import { describe, expect, it } from "vitest";
import type { AwsGap } from "@/lib/api";
import { gapWords, syncProgress } from "@/lib/awsSettings";

// Counts the server may send for a capped read, including the missing and
// malformed ones a stored unit from an older build can carry. The rule: a
// count that was sent reads as a lower bound ("0+ read", "28+ read");
// "Not all read" only when no usable count was sent.
const NO_COUNT: AwsGap[] = [
  { reason: "capped" },
  { reason: "capped", seen: -3 },
  { reason: "capped", seen: Number.NaN },
  { reason: "capped", seen: null as unknown as number },
  { reason: "capped", total: 140 },
];
const ZERO_COUNT: AwsGap[] = [
  { reason: "capped", seen: 0 },
  { reason: "capped", seen: 0, total: 0 },
  { reason: "capped", seen: 0, total: 140 },
];
const CAPPED: AwsGap[] = [...NO_COUNT, ...ZERO_COUNT];

describe("capped read wording", () => {
  it("says Not all read only when no usable count was sent", () => {
    for (const gap of [...NO_COUNT, "capped"] as Array<string | AwsGap>) {
      expect(gapWords(gap), JSON.stringify(gap)).toBe("Not all read");
    }
  });

  it("reads a sent zero as a lower bound, never an exact zero or a bad number", () => {
    for (const gap of ZERO_COUNT) {
      const words = gapWords(gap);
      expect(words, JSON.stringify(gap)).toBe("0+ read");
      expect(words).not.toMatch(/(-|NaN|null|undefined)\+/);
    }
  });

  it("prints the count read when there is one, as N+, never the old words", () => {
    expect(gapWords({ reason: "capped", seen: 1 })).toBe("1+ read");
    expect(gapWords({ reason: "capped", seen: 100, total: 0 })).toBe("100+ read");
    expect(gapWords({ reason: "capped", seen: 100 })).toBe("100+ read");
    expect(gapWords({ reason: "capped", seen: 100, total: Number.NaN })).toBe("100+ read");
    expect(gapWords({ reason: "capped", seen: 3000 })).toBe("3,000+ read");
    expect(gapWords({ reason: "capped", seen: 3000 })).not.toMatch(/more than|not all read/i);
  });

  it("prints the count read out of the total when both are known", () => {
    expect(gapWords({ reason: "capped", seen: 28, total: 35 })).toBe("28 of 35 read");
    expect(gapWords({ reason: "capped", seen: 1, total: 1 })).toBe("1 of 1 read");
  });

  it("keeps a capped service with no count a neutral Read row, never Ready", () => {
    const progress = syncProgress({
      state: "ok",
      synced_at: null,
      first_sync: true,
      units_done: CAPPED.length,
      units_total: CAPPED.length,
      services: CAPPED.map((gap, index) => ({
        service: `svc${index}`,
        state: "ok" as const,
        units_done: 1,
        units_total: 1,
        last_good_at: null,
        gaps: [gap],
      })),
    });
    for (const row of progress.rows) {
      expect(row).toMatchObject({ kind: "read", word: "Read" });
      expect(row.gaps).toHaveLength(1);
      expect(row.gaps[0]).toMatch(/^(Not all read|0\+ read)$/);
    }
    expect(progress.label).toBe(`${CAPPED.length} of ${CAPPED.length} ready`);
  });
});
