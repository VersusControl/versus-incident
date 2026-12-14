import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { ApiError } from "./api";
import { overviewCount } from "./kubernetesEvidence";
import { inventoryWarmingRetryMs, kubernetesConnectorRetrying, kubernetesFailureBackoffDelay, kubernetesFailureRefetchInterval, kubernetesRetryAfterPending, kubernetesWarmingRetryInterval, retryAfterCeilingMs } from "./kubernetesFailureBackoff";
import { answerGeneration, overviewChangeWindow } from "./useKubernetesCluster";

const warming = (retryAfterMs?: number) => {
  const error = new ApiError(503, "inventory not ready", { code: "inventory_not_ready", retryable: true });
  error.retryAfterMs = retryAfterMs;
  return error;
};

describe("Overview change window", () => {
  it("rounds the start down and the end up to whole minutes", () => {
    expect(overviewChangeWindow(Date.parse("2026-12-04T16:17:40.123Z"))).toEqual({ since: "2026-12-04T15:17:00.000Z", until: "2026-12-04T16:18:00.000Z" });
  });

  it("keeps an exact hour on a minute boundary", () => {
    expect(overviewChangeWindow(Date.parse("2026-12-04T16:17:00.000Z"))).toEqual({ since: "2026-12-04T15:17:00.000Z", until: "2026-12-04T16:17:00.000Z" });
  });

  it("asks the same window for every poll in one minute, and includes a change seen this minute", () => {
    const first = overviewChangeWindow(Date.parse("2026-12-04T16:17:01Z"));
    expect(overviewChangeWindow(Date.parse("2026-12-04T16:17:59Z"))).toEqual(first);
    expect(Date.parse(first.until)).toBeGreaterThanOrEqual(Date.parse("2026-12-04T16:17:59Z"));
  });
});

describe("Overview counts", () => {
  it("groups digits and shows a capped count as 1,000+", () => {
    expect(overviewCount(38)).toBe("38");
    expect(overviewCount(1038)).toBe("1,038");
    expect(overviewCount(1001, true)).toBe("1,000+");
    expect(overviewCount(0, true)).toBe("0+");
  });
});

describe("Warming reads", () => {
  it("asks again at the server's Retry-After", () => {
    expect(kubernetesWarmingRetryInterval(warming(1_500))).toBe(1_500);
  });

  it("uses a short step when the server names no wait, and never waits longer than it", () => {
    expect(kubernetesWarmingRetryInterval(warming())).toBe(inventoryWarmingRetryMs);
    expect(inventoryWarmingRetryMs).toBe(2_000);
    expect(kubernetesWarmingRetryInterval(warming(30_000))).toBe(2_000);
    expect(kubernetesWarmingRetryInterval(warming(24 * 60 * 60_000))).toBe(2_000);
  });

  it("leaves a long Retry-After on any other answer alone", () => {
    const busy = new ApiError(503, "busy", { code: "history_store_unavailable", retryable: true });
    busy.retryAfterMs = 30_000;
    const query = { state: { status: "error" as const, error: busy, errorUpdatedAt: 10_000, data: undefined, dataUpdatedAt: 0, dataUpdateCount: 0, errorUpdateCount: 1, failureCount: 1, failureReason: null, fetchFailureCount: 0, fetchFailureReason: null, fetchMeta: null, isInvalidated: false, fetchStatus: "idle" as const } };
    expect(kubernetesRetryAfterPending(query, 39_000)).toBe(true);
    expect(kubernetesFailureBackoffDelay(1, 30_000, () => 0)).toBe(30_000);
    expect(retryAfterCeilingMs).toBeGreaterThan(30_000);
  });

  it("gives no interval to an answer that is not a warming answer", () => {
    expect(kubernetesWarmingRetryInterval(undefined)).toBeUndefined();
    expect(kubernetesWarmingRetryInterval(new ApiError(503, "down", { code: "history_store_unavailable", retryable: true }))).toBeUndefined();
  });

  it("holds a read only until its Retry-After has passed", () => {
    const query = { state: { status: "error" as const, error: warming(1_000), errorUpdatedAt: 10_000, data: undefined, dataUpdatedAt: 0, dataUpdateCount: 0, errorUpdateCount: 1, failureCount: 1, failureReason: null, fetchFailureCount: 0, fetchFailureReason: null, fetchMeta: null, isInvalidated: false, fetchStatus: "idle" as const } };
    expect(kubernetesRetryAfterPending(query, 10_500)).toBe(true);
    expect(kubernetesRetryAfterPending(query, 11_000)).toBe(false);
  });
});

describe("Answer generation", () => {
  it("reads the generation only when both numbers are present", () => {
    expect(answerGeneration({ revision: 7, evidence_sequence: 12 })).toBe("7:12");
    expect(answerGeneration({ revision: 7 })).toBeUndefined();
    expect(answerGeneration({ revision: "7", evidence_sequence: 12 })).toBeUndefined();
    expect(answerGeneration(undefined)).toBeUndefined();
  });
});

describe("Overview card text contrast", () => {
  // The token values the Overview's two cards use, read from the theme file,
  // checked against WCAG AA (4.5:1) for 11 px text on the fills they sit on.
  const css = readFileSync(fileURLToPath(new URL("../index.css", import.meta.url)), "utf8");
  const block = (selector: string) => {
    const start = css.indexOf(selector);
    return css.slice(start, css.indexOf("}", start));
  };
  const theme = (text: string) => Object.fromEntries([...text.matchAll(/--([a-z0-9-]+):\s*(\d+) (\d+) (\d+);/g)].map((match) => [match[1], [Number(match[2]), Number(match[3]), Number(match[4])] as const]));
  const dark = theme(block(":root,"));
  const light = { ...dark, ...theme(block('[data-theme="light"] {')) };
  type Rgb = readonly [number, number, number];
  const luminance = (rgb: Rgb) => {
    const [r, g, b] = rgb.map((value) => { const channel = value / 255; return channel <= 0.03928 ? channel / 12.92 : ((channel + 0.055) / 1.055) ** 2.4; });
    return 0.2126 * r + 0.7152 * g + 0.0722 * b;
  };
  const ratio = (a: Rgb, b: Rgb) => { const [high, low] = [luminance(a), luminance(b)].sort((x, y) => y - x); return (high + 0.05) / (low + 0.05); };
  const tint = (fill: Rgb, under: Rgb, alpha: number): Rgb => [0, 1, 2].map((index) => fill[index] * alpha + under[index] * (1 - alpha)) as unknown as Rgb;
  const white: Rgb = [255, 255, 255];

  it.each([["dark", dark], ["light", light]] as const)("clears 4.5:1 in the %s theme", (_name, t) => {
    const raisedTile = tint(t["surface-raised"], t.surface, 0.6);
    const checks: Array<[string, number]> = [
      ["secondary text on the card", ratio(t["ink-300"], t.surface)],
      ["tile labels on the raised tile", ratio(t["ink-200"], raisedTile)],
      ["neutral pill text", ratio(t["ink-200"], t["ink-600"])],
      ["warning pill text", ratio(t["sev-warn-text"], tint(t["sev-warn"], t.surface, 0.15))],
      ["healthy pill text", ratio(t["sev-ok-text"], tint(t["sev-ok"], t.surface, 0.15))],
      ["critical pill text", ratio(t === light ? t["sev-critical-text"] : t["ink-100"], tint(t["sev-critical"], raisedTile, 0.15))],
      // White on the primary blue in both themes.
      ["primary row action", ratio(white, t.accent)],
      ["primary hover", ratio(white, t["accent-hover"])],
    ];
    for (const [what, value] of checks) expect({ what, clears: value >= 4.5 }).toEqual({ what, clears: true });
  });
});

describe("Unreachable cluster retries", () => {
  const unreachable = (retryAfterMs?: number) => {
    const error = new ApiError(503, "The cluster did not respond.", { code: "connector_unreachable", action: "Versus asks again in a second.", retryable: true });
    error.retryAfterMs = retryAfterMs;
    return error;
  };
  // One cached read failing again and again, a second apart.
  const failingRead = (error: ApiError) => {
    const query = { state: { status: "error" as const, error, errorUpdatedAt: 0, data: undefined, dataUpdatedAt: 0, dataUpdateCount: 0, errorUpdateCount: 0, failureCount: 1, failureReason: null, fetchFailureCount: 0, fetchFailureReason: null, fetchMeta: null, isInvalidated: false, fetchStatus: "idle" as const } };
    return (at: number) => { query.state = { ...query.state, errorUpdatedAt: at }; return query; };
  };

  it("asks again at the server's hint, capped at 2 s, for ten answers in a row, then backs off", () => {
    const fail = failingRead(unreachable(1_000));
    const intervals = Array.from({ length: 12 }, (_, index) => {
      const query = fail(1_000 * (index + 1));
      return [kubernetesFailureRefetchInterval(query, 5_000), kubernetesConnectorRetrying(query)] as const;
    });
    expect(intervals.slice(0, 10)).toEqual(Array.from({ length: 10 }, () => [1_000, true]));
    for (const [interval, retrying] of intervals.slice(10)) {
      expect(interval).toBeGreaterThanOrEqual(5_000);
      expect(retrying).toBe(false);
    }
    const capped = failingRead(unreachable(30_000));
    expect(kubernetesFailureRefetchInterval(capped(1), 5_000)).toBe(2_000);
  });

  it("keeps the ordinary backoff when the answer names no wait", () => {
    const fail = failingRead(unreachable());
    const query = fail(1);
    expect(kubernetesFailureRefetchInterval(query, 5_000)).toBe(5_000);
    expect(kubernetesConnectorRetrying(query)).toBe(false);
  });
});
