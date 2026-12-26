// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/lib/api";
import { RetryableError } from "./RetryableError";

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
