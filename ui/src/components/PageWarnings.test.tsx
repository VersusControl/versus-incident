// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { Link, MemoryRouter, Route, Routes } from "react-router-dom";
import { PageWarnings, type PageWarning } from "./PageWarnings";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

const warnings: PageWarning[] = [
  {
    key: "partial",
    text: "eu-south-2 not read in full",
    actions: (
      <Link to="/aws/coverage" data-details>
        Details ›
      </Link>
    ),
    attrs: { "data-partial": "" },
  },
  { key: "issues", text: "Partial issue counts: platform", attrs: { "data-issues-partial": "" } },
];

function renderWarnings(list: PageWarning[] = warnings) {
  return render(
    <MemoryRouter initialEntries={["/aws/resources"]}>
      <Routes>
        <Route
          path="/aws/resources"
          element={
            <header data-bar>
              <h1>Resources</h1>
              <PageWarnings warnings={list} />
            </header>
          }
        />
        <Route path="/aws/coverage" element={<p data-coverage>Coverage</p>} />
      </Routes>
    </MemoryRouter>,
  );
}

const panel = () => document.querySelector<HTMLElement>("[data-page-warnings-panel]");

describe("Page warnings icon", () => {
  it("shows no icon when the page has no warning", () => {
    renderWarnings([]);
    expect(screen.queryByRole("button", { name: /warning/ })).toBeNull();
    expect(document.querySelector("[data-page-warnings]")).toBeNull();
  });

  it("is one button named for the count, closed until hovered", () => {
    renderWarnings();
    const button = screen.getByRole("button", { name: "2 warnings" });
    expect(button.getAttribute("aria-expanded")).toBe("false");
    expect(panel()).toBeNull();
    // No warning text sits on the page itself.
    expect(document.querySelector("[data-bar]")?.textContent).toBe("Resources");
    renderWarnings([warnings[0]]);
    expect(screen.getByRole("button", { name: "1 warning" })).toBeTruthy();
  });

  it("opens on hover a portalled panel that lists each warning with its hooks, and its link works", () => {
    renderWarnings();
    const button = screen.getByRole("button", { name: "2 warnings" });
    fireEvent.mouseEnter(button);
    const open = panel() as HTMLElement;
    expect(button.getAttribute("aria-expanded")).toBe("true");
    expect(button.getAttribute("aria-controls")).toBe(open.id);
    expect(open.parentElement).toBe(document.body);
    expect(open.getAttribute("role")).toBe("region");
    expect(open.querySelector("[data-partial]")?.textContent).toContain("eu-south-2 not read in full");
    expect(open.querySelector("[data-issues-partial]")?.textContent).toBe("Partial issue counts: platform");
    expect(open.textContent).not.toMatch(/[·•∙]/);
    fireEvent.click(screen.getByRole("link", { name: "Details ›" }));
    expect(document.querySelector("[data-coverage]")).not.toBeNull();
  });

  it("opens on keyboard focus and closes on Escape, returning focus to the icon", () => {
    renderWarnings();
    const button = screen.getByRole("button", { name: "2 warnings" });
    act(() => button.focus());
    expect(panel()).not.toBeNull();
    fireEvent.keyDown(document, { key: "Escape" });
    expect(panel()).toBeNull();
    expect(document.activeElement).toBe(button);
  });

  it("stays open while the pointer moves from the icon into the panel, and closes when it leaves", () => {
    vi.useFakeTimers();
    renderWarnings();
    const button = screen.getByRole("button", { name: "2 warnings" });
    fireEvent.mouseEnter(button);
    fireEvent.mouseLeave(button);
    fireEvent.mouseEnter(panel() as HTMLElement);
    act(() => vi.advanceTimersByTime(1000));
    expect(panel()).not.toBeNull();
    fireEvent.mouseLeave(panel() as HTMLElement);
    expect(panel()).toBeNull();
    // Leaving the icon for elsewhere closes it after the short grace.
    fireEvent.mouseEnter(button);
    fireEvent.mouseLeave(button);
    act(() => vi.advanceTimersByTime(1000));
    expect(panel()).toBeNull();
  });
});
