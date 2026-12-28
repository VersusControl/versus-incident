// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/lib/api";
import { RetryableError } from "./RetryableError";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";

const css = readFileSync(resolve(process.cwd(), "src/index.css"), "utf8");

afterEach(() => { cleanup(); vi.useRealTimers(); });

describe("RetryableError for passing Kubernetes answers", () => {
  const answer = (code: string) => new ApiError(503, "server words", { code, error: "server words", action: "Restore or rotate the connector credential, then retry.", retryable: true });

  it.each([
    ["connector_reconnecting", "Reconnecting to the cluster…"],
    ["history_store_unavailable", "Saved history could not be read right now."],
    ["history_store_timeout", "Saved history could not be read right now."],
  ])("reads %s calmly, without the failure lead-in or the server's remedy", (code, text) => {
    vi.useFakeTimers();
    const retry = vi.fn();
    render(<RetryableError error={answer(code)} onRetry={retry} context="Couldn't load issues" />);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.getByRole("status").textContent).toContain(text);
    expect(document.body.textContent).not.toMatch(/rotate|credential|Couldn't load/i);
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(retry).toHaveBeenCalledOnce();
  });

  it("keeps a real failure as an alert with its remedy", () => {
    vi.useFakeTimers();
    render(<RetryableError error={answer("connector_credential_unresolved")} onRetry={vi.fn()} />);
    expect(screen.getByRole("alert").textContent).toContain("rotate");
  });
});

// The token values of one theme block in index.css, as RGB triples.
function tokens(block: string): Record<string, number[]> {
  const out: Record<string, number[]> = {};
  for (const m of block.matchAll(/--([a-z0-9-]+):\s*(\d+) (\d+) (\d+);/g)) out[m[1]] = [Number(m[2]), Number(m[3]), Number(m[4])];
  return out;
}

function luminance([r, g, b]: number[]): number {
  const lin = (c: number) => ((c /= 255) <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4);
  return 0.2126 * lin(r) + 0.7152 * lin(g) + 0.0722 * lin(b);
}

function contrast(a: number[], b: number[]): number {
  const [x, y] = [luminance(a), luminance(b)].sort((p, q) => q - p);
  return (x + 0.05) / (y + 0.05);
}

describe("RetryableError detail line", () => {
  it("uses the readable critical text token", () => {
    render(<RetryableError error={new Error("boom: upstream refused")} onRetry={vi.fn()} context="Couldn't load issues" />);
    const detail = screen.getByText("Boom: upstream refused");
    expect(detail.className.split(" ")).toContain("text-sev-critical-text");
    expect(detail.className.split(" ")).not.toContain("text-sev-critical");
    expect(screen.getByRole("alert").className.split(" ")).toContain("bg-sev-critical/5");
  });

  it.each([
    ["dark", css.slice(css.indexOf(":root"), css.indexOf("[data-theme=\"light\"] {"))],
    ["light", css.slice(css.indexOf("[data-theme=\"light\"] {"))],
  ])("reads at 4.5:1 or more on the alert's tinted background in %s", (_theme, block) => {
    const t = tokens(block);
    // The alert is bg-sev-critical/5 over a page, card or raised surface (a modal).
    for (const under of ["surface-sunken", "surface", "surface-raised"]) {
      const bg = t[under].map((c, i) => c * 0.95 + t["sev-critical"][i] * 0.05);
      expect(contrast(t["sev-critical-text"], bg), under).toBeGreaterThanOrEqual(4.5);
    }
  });
});

describe("RetryableError for a read that ran out of its budget", () => {
  const spent = () => new ApiError(504, "The Kubernetes read reached its safety budget.", { code: "operation_budget_exhausted", action: "Narrow the namespace, resource category, search query, or requested result limits.", retryable: true });

  it("keeps the advice to narrow on a list the reader can narrow", () => {
    render(<RetryableError error={spent()} onRetry={vi.fn()} context="Couldn't load workloads" />);
    expect(screen.getByRole("alert").textContent).toContain("Narrow the namespace");
  });

  it("reads calmly, with no advice to narrow, where there is nothing to narrow", () => {
    render(<RetryableError error={spent()} onRetry={vi.fn()} context="Couldn't load Kubernetes overview" narrowingApplies={false} />);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.getByRole("status").textContent).toContain("The cluster read is busy right now. Trying again shortly.");
    expect(screen.getByRole("status").textContent).not.toContain("Narrow");
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
  });
});

describe("RetryableError for a cluster that did not respond", () => {
  const unreachable = (retryAfterMs?: number) => { const error = new ApiError(503, "The cluster did not respond.", { code: "connector_unreachable", action: "Versus asks again in a second.", retryable: true }); error.retryAfterMs = retryAfterMs; return error; };

  it("reads calmly on the Overview while it is asked again soon", () => {
    render(<RetryableError error={unreachable(1_000)} onRetry={vi.fn()} context="Couldn't load Kubernetes overview" narrowingApplies={false} />);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.getByRole("status").textContent).toContain("The cluster did not respond. Trying again…");
  });

  it("keeps today's failure when the answer names no wait", () => {
    render(<RetryableError error={unreachable()} onRetry={vi.fn()} context="Couldn't load Kubernetes overview" narrowingApplies={false} />);
    expect(screen.getByRole("alert").textContent).toContain("The cluster did not respond.");
  });
});
