import { describe, it, expect } from "vitest";
import {
  alertService,
  alertServiceWords,
  compactCount,
  fmtRel,
  fmtUntil,
  formatNormalValue,
  formatWiggle,
  humanSignal,
} from "@/lib/format";

// These tests pin the plain-language value rendering for the Metrics / Traces
// "what the agent knows" views. The two rules that matter to operators:
//   1. a genuinely-idle signal reads "≈ 0 req/s (idle)", a tiny one
//      "< 0.01 req/s" — never a bare, misleading "0".
//   2. the spread never renders "± 0"; below the smallest step it reads
//      "± <0.01 …". Together these kill the old "0 ± 0 looks broken" cell.

describe("the service of an alert", () => {
  it.each([
    ["checkout", "checkout", "checkout"],
    ["_unknown", "No service found", "No service found"],
    ["_custom_", "Your trace query", "Your trace query"],
    ["", "", "No service"],
    [undefined, "", "No service"],
  ])("%j reads %j in a cell and %j where a word is needed", (service, cell, words) => {
    expect(alertService(service)).toBe(cell);
    expect(alertServiceWords(service)).toBe(words);
  });
});

describe("formatNormalValue", () => {
  it("renders an everyday value at ~2 significant figures with its unit", () => {
    expect(formatNormalValue(0.4, "req/s")).toBe("≈ 0.4 req/s");
    expect(formatNormalValue(180, "ms")).toBe("≈ 180 ms");
    expect(formatNormalValue(0.456, "%")).toBe("≈ 0.46%");
  });

  it("hugs the percent sign and spaces every other unit", () => {
    expect(formatNormalValue(2, "%")).toBe("≈ 2%");
    expect(formatNormalValue(2, "ms")).toBe("≈ 2 ms");
  });

  it("renders a unit-less raw gauge as a bare number", () => {
    expect(formatNormalValue(0.4, "")).toBe("≈ 0.4");
  });

  it("reads a zero that isn't traffic as a plain zero", () => {
    expect(formatNormalValue(0, "%", "errors")).toBe("≈ 0%");
    expect(formatNormalValue(0, "%", "saturation")).toBe("≈ 0%");
  });

  it("marks a genuinely-idle (exactly zero) signal as idle, never bare 0", () => {
    expect(formatNormalValue(0, "req/s", "traffic")).toBe("≈ 0 req/s (idle)");
  });

  it("floors a tiny non-zero value to '< 0.01' instead of rounding to 0", () => {
    expect(formatNormalValue(0.004, "req/s")).toBe("< 0.01 req/s");
    expect(formatNormalValue(0.0001, "%")).toBe("< 0.01%");
  });

  it("renders a non-finite value as an em dash", () => {
    expect(formatNormalValue(NaN, "ms")).toBe("—");
    expect(formatNormalValue(Infinity, "ms")).toBe("—");
  });
});

describe("formatWiggle", () => {
  it("renders the spread with its unit", () => {
    expect(formatWiggle(0.1, "req/s")).toBe("± 0.1 req/s");
    expect(formatWiggle(12, "ms")).toBe("± 12 ms");
    expect(formatWiggle(5, "%")).toBe("± 5%");
  });

  it("never renders a bare '± 0' — a sub-step spread reads '± <0.01'", () => {
    expect(formatWiggle(0, "req/s")).toBe("± <0.01 req/s");
    expect(formatWiggle(0.004, "req/s")).toBe("± <0.01 req/s");
    expect(formatWiggle(0, "")).toBe("± <0.01");
    expect(formatWiggle(0, "")).not.toBe("± 0");
  });

  it("treats a non-finite spread as sub-step rather than NaN", () => {
    expect(formatWiggle(NaN, "ms")).toBe("± <0.01 ms");
  });
});

describe("idle signal never renders the broken '0 ± 0'", () => {
  it("combines to a readable idle value, not '0 ± 0'", () => {
    const value = formatNormalValue(0, "req/s", "traffic");
    const wiggle = formatWiggle(0, "req/s");
    const combined = `${value}, usually ${wiggle}`;
    expect(combined).not.toContain("0 ± 0");
    expect(combined).toBe("≈ 0 req/s (idle), usually ± <0.01 req/s");
  });
});

describe("humanSignal", () => {
  it("maps the golden-signal names to plain words", () => {
    expect(humanSignal("request_rate")).toBe("request rate");
    expect(humanSignal("error_rate")).toBe("error rate");
    expect(humanSignal("latency_p99")).toBe("p99 latency");
  });

  it("strips a namespace prefix and de-snakes the tail", () => {
    expect(humanSignal("saturation:cpu")).toBe("cpu");
    expect(humanSignal("gauge:mem_used")).toBe("mem used");
    expect(humanSignal("custom_thing")).toBe("custom thing");
  });

  it("renders an empty signal as an em dash", () => {
    expect(humanSignal("")).toBe("—");
  });
});

describe("compactCount", () => {
  it("keeps counts under 1,000 and shortens from 1,000 up, rounding down", () => {
    expect(compactCount(0)).toBe("0");
    expect(compactCount(999)).toBe("999");
    expect(compactCount(1000)).toBe("1k");
    expect(compactCount(1234)).toBe("1.2k");
    expect(compactCount(9999)).toBe("9.9k");
    expect(compactCount(10000)).toBe("10k");
    expect(compactCount(12345)).toBe("12k");
    expect(compactCount(999999)).toBe("999k");
    expect(compactCount(1_000_000)).toBe("1M");
    expect(compactCount(1_234_567)).toBe("1.2M");
  });
});

describe("fmtRel", () => {
  it("reads a past stamp as an age", () => {
    const past = new Date(Date.now() - 5 * 60_000).toISOString();
    expect(fmtRel(past)).toBe("5 minutes ago");
  });

  it("reads a stamp ahead of the browser clock as just now", () => {
    const ahead = new Date(Date.now() + 2 * 60_000).toISOString();
    expect(fmtRel(ahead)).toBe("just now");
  });

  it("shows a dash for a missing stamp", () => {
    expect(fmtRel(undefined)).toBe("—");
    expect(fmtRel("")).toBe("—");
  });
});

describe("fmtUntil", () => {
  it("reads a future stamp as time remaining", () => {
    const ahead = new Date(Date.now() + 5 * 60_000 + 5_000).toISOString();
    expect(fmtUntil(ahead)).toBe("in 5 minutes");
  });

  it("reads a stamp that has passed as now", () => {
    const past = new Date(Date.now() - 3 * 60_000).toISOString();
    expect(fmtUntil(past)).toBe("now");
  });

  it("shows a dash for a missing stamp", () => {
    expect(fmtUntil(undefined)).toBe("—");
    expect(fmtUntil("")).toBe("—");
  });
});
