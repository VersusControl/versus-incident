// @vitest-environment jsdom
import { describe, it, expect, afterEach, beforeEach, vi } from "vitest";
import { render, screen, cleanup, fireEvent, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Routes, Route, useLocation } from "react-router-dom";
import { AnalysesListPage } from "./AnalysesListPage";
import { api, type AnalysisRecord, type AnalysisIndex } from "@/lib/api";

// The analyses table rows do NOT navigate — only the per-row eye opens a peek,
// whose footer button links to the analysis detail page.
vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      listAllAnalysesIndex: vi.fn(),
      listAnalyses: vi.fn(),
      listIncidents: vi.fn(),
    },
  };
});

afterEach(cleanup);

function rec(overrides: Partial<AnalysisRecord> = {}): AnalysisRecord {
  return {
    id: "a1",
    incident_id: "inc1",
    requested_at: new Date().toISOString(),
    status: "ok",
    finding: { Title: "Root cause found" },
    ...overrides,
  };
}

// idx builds a single-page AnalysisIndex response (server-shaped), used to
// stub the paged /analyses endpoint the page now calls.
function idx(
  analyses: AnalysisRecord[],
  overrides: Partial<AnalysisIndex> = {},
): AnalysisIndex {
  return {
    analyses,
    total: analyses.length,
    offset: 0,
    next_offset: null,
    ...overrides,
  };
}

function LocationProbe() {
  const loc = useLocation();
  return (
    <>
      <div data-testid="path">{loc.pathname}</div>
      <div data-testid="search">{loc.search}</div>
    </>
  );
}

function renderPage(entry = "/analyses") {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter
        initialEntries={[entry]}
        future={{ v7_startTransition: true, v7_relativeSplatPath: true }}
      >
        <LocationProbe />
        <Routes>
          <Route path="/analyses" element={<AnalysesListPage />} />
          <Route
            path="/incidents/:incidentId/analyses/:analysisId"
            element={<div>analysis detail</div>}
          />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe("AnalysesListPage row actions", () => {
  beforeEach(() => {
    vi.mocked(api.listAllAnalysesIndex).mockResolvedValue(idx([rec()]));
    vi.mocked(api.listIncidents).mockResolvedValue([]);
  });

  it("does not navigate on a plain row click", async () => {
    renderPage();
    const eye = await screen.findByLabelText("View analysis a1");
    const row = eye.closest("tr") as HTMLTableRowElement;
    fireEvent.click(row);
    expect(screen.getByTestId("path").textContent).toBe("/analyses");
  });

  it("opens a peek from the eye without navigating", async () => {
    renderPage();
    fireEvent.click(await screen.findByLabelText("View analysis a1"));
    expect(screen.getByTestId("path").textContent).toBe("/analyses");
    expect(
      screen.getByRole("link", { name: /Open full page/ }),
    ).toBeTruthy();
  });
});

describe("AnalysesListPage server pagination", () => {
  beforeEach(() => {
    vi.mocked(api.listIncidents).mockResolvedValue([]);
  });

  it("shows the whole-set total, not just the loaded page, and loads more", async () => {
    // First page: 2 of 5 rows, resume cursor at offset 2. The second page
    // carries the remaining 3 and closes the cursor (next_offset null).
    // Drive the stub off the requested offset so it is robust to how many
    // times react-query invokes the query function.
    vi.mocked(api.listAllAnalysesIndex).mockImplementation((opts) => {
      if ((opts?.offset ?? 0) >= 2) {
        return Promise.resolve(
          idx([rec({ id: "a3" }), rec({ id: "a4" }), rec({ id: "a5" })], {
            total: 5,
            offset: 2,
            next_offset: null,
            page_size: 2,
          }),
        );
      }
      return Promise.resolve(
        idx([rec({ id: "a1" }), rec({ id: "a2" })], {
          total: 5,
          offset: 0,
          next_offset: 2,
          page_size: 2,
        }),
      );
    });

    renderPage();

    // The subtitle reflects the true total (5), not the two rows loaded.
    expect(await screen.findByText("5 stored")).toBeTruthy();
    // Only the first bounded page is on screen up front.
    expect(await screen.findByLabelText("View analysis a1")).toBeTruthy();
    expect(screen.queryByLabelText("View analysis a3")).toBeNull();

    // The load-more control names the total; clicking it pulls the next page.
    const more = await screen.findByTestId("analysis-load-more");
    const btn = more.querySelector("button") as HTMLButtonElement;
    expect(btn.textContent).toContain("5");
    fireEvent.click(btn);

    expect(await screen.findByLabelText("View analysis a5")).toBeTruthy();
    // The second page was requested from the server's resume cursor (offset 2),
    // proving the client asked for a bounded next chunk rather than everything.
    const calls = vi.mocked(api.listAllAnalysesIndex).mock.calls;
    expect(calls[0][0]).toEqual({ offset: 0 });
    expect(calls.some((c) => c[0]?.offset === 2)).toBe(true);
  });
});

describe("AnalysesListPage for one incident", () => {
  it("asks for the analyses of that incident, however old they are", async () => {
    vi.mocked(api.listIncidents).mockResolvedValue([]);
    vi.mocked(api.listAllAnalysesIndex).mockReset();
    vi.mocked(api.listAnalyses).mockResolvedValue({ analyses: [rec({ id: "old", incident_id: "inc-7" })], more: false });
    renderPage("/analyses?incident=inc-7");
    expect(await screen.findByLabelText("View analysis old")).toBeTruthy();
    expect(screen.getByText("1 of this incident")).toBeTruthy();
    expect(vi.mocked(api.listAnalyses)).toHaveBeenCalledWith("inc-7");
    expect(vi.mocked(api.listAllAnalysesIndex)).not.toHaveBeenCalled();
  });

  it("says that these are the newest ones when there are more", async () => {
    vi.mocked(api.listAnalyses).mockResolvedValue({ analyses: [rec({ id: "new", incident_id: "inc-7" })], more: true });
    renderPage("/analyses?incident=inc-7");
    expect(await screen.findByText("The newest 1 of this incident")).toBeTruthy();
  });
});

describe("AnalysesListPage status filter panel", () => {
  beforeEach(() => {
    vi.mocked(api.listIncidents).mockResolvedValue([]);
    vi.mocked(api.listAllAnalysesIndex).mockResolvedValue(
      idx([rec({ id: "ok", status: "ok" }), rec({ id: "error", status: "error" })]),
    );
  });

  it("places Filters beside the tabs in a wrapping row", () => {
    renderPage("/analyses");
    const filterButton = screen.getByRole("button", { name: /^Filters/ });
    const tabs = screen.getByRole("tab", { name: "Analyses" });
    const row = filterButton.closest(".mb-3.flex");

    expect(row).toBeTruthy();
    expect(row?.className).toContain("flex-wrap");
    expect(tabs.closest(".mb-3.flex")).toBe(row);
  });

  it("moves All/OK/Error into Filters and clears only status", async () => {
    renderPage("/analyses?status=error&q=keep");
    fireEvent.click(screen.getByRole("button", { name: /^Filters/ }));

    const panel = screen.getByRole("dialog", { name: "Filters" });
    expect(within(panel).getByRole("tab", { name: "Error" }).getAttribute("aria-selected")).toBe("true");
    fireEvent.click(within(panel).getByRole("button", { name: "Clear all" }));
    expect(screen.getByTestId("search").textContent).toBe("?q=keep");
  });

  it("treats an unknown status as the default All filter", async () => {
    renderPage("/analyses?status=unknown");
    fireEvent.click(screen.getByRole("button", { name: /^Filters/ }));

    const panel = screen.getByRole("dialog", { name: "Filters" });
    expect(within(panel).getByRole("tab", { name: "All" }).getAttribute("aria-selected")).toBe("true");
    expect(within(panel).getByText("No filters applied")).toBeTruthy();
    expect(
      (within(panel).getByRole("button", { name: "Clear all" }) as HTMLButtonElement)
        .disabled,
    ).toBe(true);
  });
});
