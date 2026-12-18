// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { PageWarnings } from "@/components/PageWarnings";
import { openPageWarnings } from "@/test-utils/pageWarnings";
import { SummaryCard, SummaryNumber } from "./SummaryCard";
import { coverageWarning, pageWarnings } from "./coverageWarning";

afterEach(cleanup);

const wrap = (ui: React.ReactElement) => render(<MemoryRouter>{ui}</MemoryRouter>);

describe("Shared summary card", () => {
  it("opens coverage from the warning's Details link behind the top-bar icon", () => {
    wrap(<PageWarnings warnings={pageWarnings(coverageWarning({ not_read: 2 }))} />);
    const panel = openPageWarnings() as HTMLElement;
    expect(panel.querySelector("[data-warning-line] [data-warning-text]")?.textContent).toBe("Data not complete: 2 sources not read");
    expect(screen.getByRole("link", { name: "Details ›" }).getAttribute("href")).toBe("/aws/coverage");
  });

  it("has no warning when nothing is missing", () => {
    expect(coverageWarning({ not_read: 0 })).toBeNull();
    expect(coverageWarning(null)).toBeNull();
  });

  it("links a number to its page, but never a number that was not read", () => {
    wrap(
      <SummaryCard>
        <dl>
          <SummaryNumber k="a" label="Act now" words={{ value: "3", state: "read" }} to="/aws/issues" />
          <SummaryNumber k="b" label="Worth a look" words={{ value: "—", state: "not_read" }} to="/aws/issues" />
        </dl>
      </SummaryCard>,
    );
    expect(screen.getByRole("link", { name: "3" }).getAttribute("href")).toBe("/aws/issues");
    expect(document.querySelector('[data-number="b"] a')).toBeNull();
    expect(document.querySelector('[data-number="b"] dd')?.className).toContain("text-ink-300");
  });

  it("draws a lower bound as a plain bright figure named in full for screen readers", () => {
    wrap(
      <dl>
        <SummaryNumber k="c" label="Changes by people" words={{ value: "14+", label: "at least 14", state: "capped" }} to="/aws/changes" />
      </dl>,
    );
    const dd = document.querySelector('[data-number="c"] dd') as HTMLElement;
    expect(dd.querySelector('[aria-hidden="true"]')?.textContent).toBe("14+");
    expect(dd.className).toContain("text-2xl");
    expect(dd.className).toContain("text-ink-50");
    expect(dd.textContent).not.toMatch(/more than|not all read/);
    expect(screen.getByRole("link", { name: "at least 14" }).getAttribute("href")).toBe("/aws/changes");
    expect(screen.getByTitle("at least 14")).toBeTruthy();
  });
});
