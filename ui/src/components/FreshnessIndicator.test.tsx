// @vitest-environment jsdom
import { cleanup, render } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { FreshnessIndicator } from "./FreshnessIndicator";

afterEach(cleanup);

function words(container: HTMLElement) {
  return container.querySelector("[data-freshness-state]")?.textContent;
}

describe("FreshnessIndicator", () => {
  it("writes the live state with its age", () => {
    const { container } = render(<FreshnessIndicator state="live" ageSeconds={12} />);
    expect(words(container)).toBe("Live (12s)");
    expect(container.querySelector("[role='status']")).toBeTruthy();
  });

  it("says a stale reading is retrying instead of implying freshness", () => {
    const { container } = render(<FreshnessIndicator state="stale" ageSeconds={360} />);
    expect(words(container)).toBe("Updated 6 min ago, retrying");
  });

  it("names the disconnected state without an age claim", () => {
    const { container } = render(<FreshnessIndicator state="disconnected" ageSeconds={9} />);
    expect(words(container)).toBe("Disconnected");
  });

  // The words sit on the page background, so they use the status-text tones
  // that keep 4.5:1 there in the light theme; the plain tones fall short.
  it("tones each state with the page-surface status text and keeps the dot decorative", () => {
    const { container, rerender } = render(<FreshnessIndicator state="live" ageSeconds={3} />);
    const tokens = () => (container.querySelector("[data-freshness-state]")?.className ?? "").split(/\s+/);
    expect(tokens()).toContain("text-sev-ok-text");
    expect(tokens()).not.toContain("text-sev-ok");
    expect(container.querySelector("[aria-hidden='true']")?.className).toContain("bg-sev-ok");

    rerender(<FreshnessIndicator state="stale" ageSeconds={90} />);
    expect(tokens()).toContain("text-sev-warning-text");
    expect(tokens()).not.toContain("text-sev-warn");

    rerender(<FreshnessIndicator state="disconnected" />);
    expect(tokens()).toContain("text-sev-critical-text");
    expect(tokens()).not.toContain("text-sev-critical");
  });

  it("never leaves the dot alone when the age is unknown", () => {
    const { container } = render(<FreshnessIndicator state="live" />);
    expect(words(container)).toBe("Live");
    expect(container.querySelector("[data-freshness-state]")?.className).not.toContain("hidden");
  });
});
