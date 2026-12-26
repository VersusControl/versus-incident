// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { PatternBaselines } from "@/components/PatternBaselines";
import { api, type SeasonalBucket } from "@/lib/api";

const may = vi.hoisted(() => ({ change: true }));
vi.mock("@/lib/usePermission", () => ({ usePermission: () => may.change }));

afterEach(cleanup);
beforeEach(() => {
  may.change = true;
  vi.restoreAllMocks();
  vi.spyOn(api, "getSpikeSettings").mockResolvedValue({ baseline_mode: "default" });
});

const seasonal: SeasonalBucket[] = Array.from({ length: 24 }, (_, h) =>
  h === 0 ? { mean: 1.5, variance: 0.25, count: 3 } : { mean: 0, variance: 0, count: 0 });

function show(props: Parameters<typeof PatternBaselines>[0] = { frequency: 12, variance: 4, avg: 5, seasonal }) {
  return render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MemoryRouter><PatternBaselines {...props} /></MemoryRouter>
    </QueryClientProvider>,
  );
}
const block = (id: string) => document.querySelector(`[data-rate="${id}"]`)?.textContent ?? "";

describe("PatternBaselines", () => {
  it("says what each rate is, in plain words", async () => {
    const { container } = show();
    await screen.findByText("In use");
    expect(block("default")).toBe("Usual rateIn useThe rate lately. The newest checks count most.≈ 12.0/s, usually ± 2.0/s");
    expect(block("average")).toBe("All-time averageThe average since the agent first saw this pattern. Every check counts the same.≈ 5.0/s");
    expect(block("time_of_day")).toContain("Time of dayThe usual rate for each hour, in UTC. An hour with fewer than 5 checks uses the usual rate above.");
    expect(container.textContent).not.toMatch(/mean|decay|hour-of-day|mode|_|[·•σ]/);
  });

  it.each([["default"], ["average"], ["time_of_day"]])("marks the rate in use when the setting is %s, and links to it", async (mode) => {
    vi.mocked(api.getSpikeSettings).mockResolvedValue({ baseline_mode: mode });
    show();
    const mark = await screen.findByText("In use");
    expect(mark.closest("[data-rate]")?.getAttribute("data-rate")).toBe(mode);
    expect(screen.getByRole("link", { name: "Change it in Settings" }).getAttribute("href")).toBe("/settings?section=spike");
  });

  it("offers no change to someone who can't make it", async () => {
    may.change = false;
    show();
    await screen.findByText("In use");
    expect(screen.queryByRole("link")).toBeNull();
  });

  it("follows the pattern's own choice over the setting", async () => {
    show({ frequency: 12, ownMode: "average" });
    expect((await screen.findByText("In use")).closest("[data-rate]")?.getAttribute("data-rate")).toBe("average");
    expect(api.getSpikeSettings).not.toHaveBeenCalled();
    expect(screen.queryByRole("link")).toBeNull();
  });

  it("marks none when the setting can't be read", async () => {
    vi.mocked(api.getSpikeSettings).mockRejectedValue(new Error("down"));
    show();
    await waitFor(() => expect(api.getSpikeSettings).toHaveBeenCalled());
    expect(screen.queryByText("In use")).toBeNull();
    expect(block("default")).toContain("≈ 12.0/s");
  });

  it("shows 24 hours, with the detail of a learned one on hover", () => {
    show();
    expect(screen.getAllByRole("listitem")).toHaveLength(24);
    expect(screen.getByText("1.5").closest("li")?.title).toBe("≈ 1.5/s, usually ± 0.5/s, from 3 checks");
    expect(screen.getAllByTitle("No data for this hour")).toHaveLength(23);
  });

  it("never shows a missing or tiny rate as zero", () => {
    show({});
    expect(screen.getAllByText("—")).toHaveLength(26);
    cleanup();
    show({ frequency: 0.01 });
    expect(block("default")).toContain("<0.1/s");
  });
});
