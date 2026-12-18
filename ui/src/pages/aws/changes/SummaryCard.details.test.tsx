// @vitest-environment jsdom
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { cleanup, render } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { ToastProvider } from "@/components/Toast";
import { PageWarnings } from "@/components/PageWarnings";
import { openPageWarnings } from "@/test-utils/pageWarnings";
import { ChangesSummaryCard } from "./SummaryCard";
import { changesWarning } from "./changesWarning";
import { amendmentStates, browserPassStates, changesStates, NOW } from "./changesFixtures";

// The Changes warning, behind the top-bar warnings icon, links to Coverage
// like every other warning, except while the first read is still running:
// that is not a gap. The summary card itself carries no warning line.

beforeAll(() => {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(new Date(NOW));
});
afterAll(() => vi.useRealTimers());

const states = { ...changesStates(), ...amendmentStates(), ...browserPassStates() };

describe("Changes warning", () => {
  const renderWarning = (name: string) => {
    const warning = changesWarning(states[name].view, "24h", false);
    render(
      <ToastProvider>
        <MemoryRouter>
          <PageWarnings warnings={warning ? [warning] : []} />
        </MemoryRouter>
      </ToastProvider>,
    );
    return openPageWarnings();
  };

  it.each(Object.keys(states))("%s: Details opens Coverage on a gap, and only there", (name) => {
    const panel = renderWarning(name);
    const lines = panel?.querySelectorAll("[data-warning-line]") ?? [];
    expect(lines.length).toBeLessThanOrEqual(1);
    const details = panel?.querySelectorAll('a[href="/aws/coverage"]') ?? [];
    const line = lines[0];
    if (!line || line.textContent?.includes("Reading")) {
      expect(details).toHaveLength(0);
    } else {
      expect(details).toHaveLength(1);
      expect(line.contains(details[0])).toBe(true);
      expect(details[0].textContent).toBe("Details ›");
    }
    cleanup();
  });

  it.each(Object.keys(states))("%s: the summary card draws no warning line under its numbers", (name) => {
    const { container } = render(
      <ToastProvider>
        <MemoryRouter>
          <ChangesSummaryCard view={states[name].view} window="24h" custom={false} locked={false} onWindow={() => {}} onShow={() => {}} />
        </MemoryRouter>
      </ToastProvider>,
    );
    expect(container.querySelector("[data-warning-line], [data-warning-text]")).toBeNull();
    cleanup();
  });

  it("covers both kinds of warning in the fixtures", () => {
    const kinds = new Set<string>();
    for (const name of Object.keys(states)) {
      const line = renderWarning(name)?.querySelector("[data-warning-line]");
      if (line) kinds.add(line.textContent?.includes("Reading") ? "reading" : "gap");
      cleanup();
    }
    expect([...kinds].sort()).toEqual(["gap", "reading"]);
  });
});
