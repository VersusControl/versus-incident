// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes, useLocation, useNavigate } from "react-router-dom";
import { AgentOverviewPage } from "./AgentOverviewPage";
import { ApiError, api, type AgentConfigView, type BaselineRow } from "@/lib/api";

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  // An OSS binary: the deployment probe answers 404 at once, so the shell knows the role.
  return { ...actual, api: { ...actual.api, getSSODeployment: vi.fn().mockRejectedValue(new actual.ApiError(404, "not found")), getAgentConfig: vi.fn(), status: vi.fn(), shadowStats: vi.fn(),
    detectStats: vi.fn(), listPatterns: vi.fn(), listShadow: vi.fn(), listServices: vi.fn(), listBaselines: vi.fn(), getServiceHealth: vi.fn() } };
});
afterEach(cleanup);

function setViewport(mobile: boolean) {
  Object.defineProperty(window, "matchMedia", {
    value: vi.fn(() => ({ matches: mobile, addEventListener: vi.fn(), removeEventListener: vi.fn() })),
    configurable: true,
  });
}

function renderPage(view = "services", mobile = false) {
  setViewport(mobile);
  return render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
    <MemoryRouter initialEntries={[`/agent?view=${view}`]}><AgentOverviewPage /></MemoryRouter>
  </QueryClientProvider>);
}

beforeEach(() => {
  vi.clearAllMocks();
  setViewport(false);
  vi.mocked(api.getAgentConfig).mockResolvedValue({ enable: true, mode: "detect", ai: { enable: false } } as AgentConfigView);
  vi.mocked(api.status).mockResolvedValue({ patterns: 7, dirty: false });
  vi.mocked(api.shadowStats).mockResolvedValue({ events: 8, total_signals: 20, total_occurrences: 8, verdict_spike: 8, verdict_unknown: 0 });
  vi.mocked(api.detectStats).mockResolvedValue({ outcome_emitted: 6, outcome_cached: 2, verdict_spike: 3, severity_high: 4 });
  vi.mocked(api.listPatterns).mockResolvedValue([]);
  vi.mocked(api.listShadow).mockResolvedValue([]);
  vi.mocked(api.listBaselines).mockRejectedValue(new ApiError(403, "community"));
  vi.mocked(api.getServiceHealth).mockResolvedValue({ snapshot_id: "", generated_at: "2026-09-10T12:00:00Z", latest_attempt: "", next_collection_at: "", settings_revision: 0, window_seconds: 300, services: [], domains: [], facets: {}, coverage: { total_services: 0, observed_services: 0, partial: false }, capabilities: [{ family: "logs", measures: { activity: { state: "not_configured" } } }] });
});

describe("Service Heatmap warning", () => {
  const partial = (reason_code: string, isPartial = true) => ({
    snapshot_id: "s", generated_at: "2026-12-24T12:00:00Z", latest_attempt: "", next_collection_at: "", settings_revision: 0, window_seconds: 300,
    services: [{
      org_id: "default", service: "checkout", domain: "shop", kind: "service", severity: "nominal", assessment_basis: "Logs + incidents", active_incidents: 0,
      logs: { service: "checkout", source_id: "loki", matched_logs: 12, unique_patterns: 3, new_patterns: 0, unknown_patterns: 0, spiking_patterns: 0, severity_counts: {}, estimated: true },
      availability: { logs: { state: isPartial ? "partial" : "ready", reason_code } },
    }],
    domains: [], facets: {}, coverage: { total_services: 1, observed_services: 1, partial: isPartial }, capabilities: [],
  }) as unknown as Awaited<ReturnType<typeof api.getServiceHealth>>;

  it.each([
    ["older_logs_dropped", "the oldest ones of this window are missing", true],
    ["pattern_cardinality_limited", "This doesn't change their log totals or states.", true],
    ["brand_new_reason", "Some of the data is missing", false],
  ])("explains %s behind the icon in the top bar", async (reason, sentence, readLess) => {
    vi.mocked(api.getServiceHealth).mockResolvedValue(partial(reason));
    renderPage();
    const icon = await within(screen.getByRole("banner")).findByRole("button", { name: "Incomplete data" });
    expect(within(screen.getByRole("tabpanel")).queryByText("Incomplete data")).toBeNull();
    // Said once per page, not on every tile.
    expect(within(screen.getByRole("tabpanel")).queryByText(/^(?:Oldest logs missing|Pattern counts too low)$/)).toBeNull();
    expect(document.body.textContent).not.toContain(sentence);
    fireEvent.click(icon);
    const details = await screen.findByRole("region", { name: "Service Heatmap data details" });
    expect(within(details).getAllByRole("listitem")).toHaveLength(1);
    expect(details.textContent).toContain(sentence);
    expect(within(details).queryByRole("link", { name: "Timing" })?.getAttribute("href") ?? null).toBe(readLess ? "/settings?section=service-health" : null);
    expect(details.textContent?.includes("narrow or turn off log sources")).toBe(readLess);
    expect(document.body.textContent).not.toContain(reason);
    expect(details.textContent).not.toMatch(/[·•∙]/);
  });

  it("shows no icon when nothing is missing, or on another tab", async () => {
    vi.mocked(api.getServiceHealth).mockResolvedValue(partial("", false));
    renderPage();
    await screen.findByTestId("service-health-coverage-summary");
    expect(screen.queryByRole("button", { name: "Incomplete data" })).toBeNull();
    cleanup();
    vi.mocked(api.getServiceHealth).mockResolvedValue(partial("older_logs_dropped"));
    renderPage();
    await screen.findByRole("button", { name: "Incomplete data" });
    fireEvent.click(screen.getByRole("tab", { name: "Activity" }));
    expect(screen.queryByRole("button", { name: "Incomplete data" })).toBeNull();
  });
});

describe("Agent Overview workspace", () => {
  it.each([false, true])("orders the tabs Activity, Services, Learning and shows Activity by default (phone %s)", async (mobile) => {
    setViewport(mobile);
    render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MemoryRouter initialEntries={["/agent"]}><AgentOverviewPage /></MemoryRouter>
    </QueryClientProvider>);
    const tablist = screen.getByRole("tablist", { name: "Overview views" });
    const tabs = within(tablist).getAllByRole("tab");
    expect(tabs.map((tab) => tab.textContent)).toEqual(["Activity", "Services", "Learning"]);
    expect(tabs.map((tab) => tab.getAttribute("aria-selected"))).toEqual(["true", "false", "false"]);
    const panel = screen.getByRole("tabpanel");
    expect(panel.getAttribute("aria-labelledby")).toBe(tabs[0].id);
    expect(tabs[0].getAttribute("aria-controls")).toBe(panel.id);
    expect(await within(panel).findByRole("heading", { name: "Agent Activity" })).toBeTruthy();
    expect(screen.queryByRole("heading", { name: "Service Heatmap" })).toBeNull();
    expect(screen.queryByRole("heading", { name: "Learning" })).toBeNull();
    expect(api.getServiceHealth).not.toHaveBeenCalled();
  });

  it.each([["services", "Services", "Service Heatmap"], ["activity", "Activity", "Agent Activity"], ["learning", "Learning", "Learning"], ["unknown", "Activity", "Agent Activity"]])(
    "opens ?view=%s on the %s tab", async (view, name, heading) => {
      renderPage(view);
      expect(screen.getAllByRole("tab", { selected: true }).map((tab) => tab.textContent)).toEqual([name]);
      expect(await within(screen.getByRole("tabpanel")).findByRole("heading", { name: heading, exact: true })).toBeTruthy();
    });

  it("does not start the queries of a tab that is not shown", async () => {
    renderPage();
    expect(await screen.findByRole("heading", { name: "Service Heatmap" })).toBeTruthy();
    expect(api.getServiceHealth).toHaveBeenCalled();
    // The top bar reads status for its own pulse; the Learning tab's status read is keyed "status".
    const learningStatusReads = () => vi.mocked(api.status).mock.calls.filter(([context]) => (context as unknown as { queryKey?: unknown[] })?.queryKey?.[0] === "status");
    for (const query of [api.detectStats, api.shadowStats, api.listShadow, api.listPatterns, api.listBaselines]) expect(query).not.toHaveBeenCalled();
    expect(learningStatusReads()).toHaveLength(0);

    fireEvent.click(screen.getByRole("tab", { name: "Activity" }));
    expect(await screen.findByRole("heading", { name: "Agent Activity" })).toBeTruthy();
    expect(api.detectStats).toHaveBeenCalled();
    for (const query of [api.listPatterns, api.listBaselines]) expect(query).not.toHaveBeenCalled();
    expect(learningStatusReads()).toHaveLength(0);
    expect(screen.queryByRole("heading", { name: "Service Heatmap" })).toBeNull();
  });

  it("stops watching a tab's queries once another tab is shown, so a hidden tab never polls", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(<QueryClientProvider client={client}><MemoryRouter initialEntries={["/agent?view=services"]}><AgentOverviewPage /></MemoryRouter></QueryClientProvider>);
    // A query with no observer has no refetch interval running; one still observed by a hidden panel keeps polling.
    const watchers = (key: string) => client.getQueryCache().find({ queryKey: [key], exact: true })?.getObserversCount() ?? 0;
    expect(await screen.findByRole("heading", { name: "Service Heatmap" })).toBeTruthy();
    expect(watchers("service-health")).toBeGreaterThan(0);

    fireEvent.click(screen.getByRole("tab", { name: "Activity" }));
    expect(await screen.findByRole("heading", { name: "Agent Activity" })).toBeTruthy();
    expect(watchers("service-health")).toBe(0);
    expect(screen.queryByRole("heading", { name: "Service Heatmap", hidden: true })).toBeNull();
    for (const key of ["detect-stats", "shadow-stats", "shadow"]) expect(watchers(key)).toBeGreaterThan(0);

    fireEvent.click(screen.getByRole("tab", { name: "Services" }));
    expect(await screen.findByRole("heading", { name: "Service Heatmap" })).toBeTruthy();
    expect(watchers("service-health")).toBeGreaterThan(0);
    for (const key of ["detect-stats", "shadow-stats", "shadow"]) expect(watchers(key)).toBe(0);
  });

  it("moves between tabs with the arrow keys, Home and End", async () => {
    renderPage("activity");
    const tab = (name: string) => screen.getByRole("tab", { name });
    expect(tab("Activity").getAttribute("aria-selected")).toBe("true");
    expect(tab("Activity").tabIndex).toBe(0);
    expect(tab("Services").tabIndex).toBe(-1);
    const keys: Array<[string, string, string]> = [["ArrowRight", "Services", "Service Heatmap"], ["ArrowRight", "Learning", "Learning"], ["ArrowRight", "Activity", "Agent Activity"], ["ArrowLeft", "Learning", "Learning"], ["Home", "Activity", "Agent Activity"], ["End", "Learning", "Learning"], ["ArrowLeft", "Services", "Service Heatmap"]];
    for (const [key, name, heading] of keys) {
      fireEvent.keyDown(document.activeElement === document.body ? tab("Activity") : document.activeElement!, { key });
      expect(tab(name).getAttribute("aria-selected")).toBe("true");
      expect(document.activeElement).toBe(tab(name));
      expect(tab(name).tabIndex).toBe(0);
      expect(screen.getAllByRole("tab", { selected: true })).toHaveLength(1);
      expect(await screen.findByRole("heading", { name: heading, exact: true })).toBeTruthy();
    }
  });

  it("keeps the default tab out of the URL and switches tabs without adding history entries, so Back leaves the page", async () => {
    function Back() { const navigate = useNavigate(); return <button type="button" onClick={() => navigate(-1)}>Back</button>; }
    function Where() { const location = useLocation(); return <output aria-label="Location">{location.pathname}{location.search}</output>; }
    render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MemoryRouter initialEntries={["/incidents", "/agent"]} initialIndex={1}><Back /><Where /><Routes>
        <Route path="/agent" element={<AgentOverviewPage />} /><Route path="/incidents" element={<p>Incidents</p>} />
      </Routes></MemoryRouter>
    </QueryClientProvider>);
    const location = () => screen.getByLabelText("Location").textContent;
    fireEvent.click(screen.getByRole("tab", { name: "Activity" }));
    expect(location()).toBe("/agent");
    fireEvent.click(screen.getByRole("tab", { name: "Services" }));
    expect(location()).toBe("/agent?view=services");
    fireEvent.keyDown(screen.getByRole("tab", { name: "Services" }), { key: "ArrowRight" });
    expect(location()).toBe("/agent?view=learning");
    fireEvent.click(screen.getByRole("tab", { name: "Activity" }));
    expect(location()).toBe("/agent");
    fireEvent.click(screen.getByRole("button", { name: "Back" }));
    expect(screen.getByLabelText("Location").textContent).toBe("/incidents");
  });

  it("leads each section title with its own icon", async () => {
    for (const [view, name] of [["services", "Service Heatmap"], ["activity", "Agent Activity"], ["learning", "Learning"]]) {
      const { unmount } = renderPage(view);
      expect((await screen.findByRole("heading", { name, exact: true })).querySelector("svg")).toBeTruthy();
      unmount();
    }
  });

  it("lists the six latest preview events as table rows with their links", async () => {
    vi.mocked(api.listShadow).mockResolvedValue(Array.from({ length: 8 }, (_, index) => ({
      pattern_id: `pattern-${index}`, template: "t", source: "loki", service: index === 1 ? "_unknown" : `svc-${index}`, verdict: index === 2 ? "unknown" : "spike",
      sample_message: `message ${index} ${"x".repeat(200)}`, count: 1, occurrences: 1, first_seen: `2026-09-0${index + 1}T00:00:00Z`, last_seen: "2026-09-10T11:58:00Z",
    })));
    renderPage("activity");
    const region = await screen.findByRole("region", { name: "Recent preview events" });
    const table = await within(region).findByRole("table");
    expect(within(table).getAllByRole("columnheader").map((cell) => cell.textContent)).toEqual(["Message", "Type", "Service", "Last seen"]);
    const rows = within(table).getAllByRole("row").slice(1);
    expect(rows).toHaveLength(6);
    const first = within(rows[0]).getByRole("link");
    expect(first.getAttribute("href")).toBe("/agent/decisions/shadow/pattern-0");
    expect(first.getAttribute("title")).toBe(`message 0 ${"x".repeat(200)}`);
    expect(rows[0].textContent).toContain("Spike");
    expect(within(rows[0]).getByText("svc-0").title).toBe("svc-0");
    expect(within(rows[0]).getByText("svc-0").className).toContain("truncate");
    expect(rows[1].textContent).toContain("No service found");
    expect(rows[2].textContent).toContain("New");
    expect(rows[0].querySelector("time")?.getAttribute("dateTime")).toBe("2026-09-10T11:58:00Z");
    expect(within(region).getByRole("link", { name: /View all/ }).getAttribute("href")).toBe("/agent/decisions?tab=shadow");
  });

  it("shows independent learning counts without comparing different signal units", async () => {
    vi.mocked(api.listBaselines).mockResolvedValue({ baselines: [{ type: "metric", confident: true } as BaselineRow, { type: "trace", confident: false } as BaselineRow] });
    renderPage("learning");
    expect(await screen.findByText("7")).toBeTruthy();
    expect(await screen.findByText("No log patterns learned yet")).toBeTruthy();
    expect(screen.getByText("Metrics learned")).toBeTruthy();
    expect(screen.getByText("Traces learned")).toBeTruthy();
    expect(screen.queryByRole("progressbar")).toBeNull();
  });

  it("keeps Enterprise restrictions distinct from failed baseline reads", async () => {
    const { unmount } = renderPage("learning");
    expect(await screen.findAllByText("Enterprise")).toHaveLength(2);
    unmount();
    vi.mocked(api.listBaselines).mockRejectedValue(new ApiError(503, "unavailable"));
    renderPage("learning");
    expect(await screen.findByText("Couldn't load what the agent learned")).toBeTruthy();
    expect(screen.queryByText("Enterprise")).toBeNull();
  });

  it("leaves agent status to the top bar without a duplicate settings action", async () => {
    vi.mocked(api.getAgentConfig).mockResolvedValue({ enable: false } as AgentConfigView);
    renderPage();
    expect(await screen.findByText("Agent off")).toBeTruthy();
    expect(await screen.findByRole("heading", { name: "Service Heatmap" })).toBeTruthy();
    expect(screen.queryByRole("link", { name: "Agent settings" })).toBeNull();
    expect(screen.getAllByRole("link", { name: "Service Health Timing settings" })).toHaveLength(1);
  });

  it("renders activity loading and failure without a false zero", async () => {
    vi.mocked(api.detectStats).mockReturnValue(new Promise(() => {}));
    const { unmount } = renderPage("activity");
    expect(screen.getByLabelText("Loading Detection results")).toBeTruthy();
    unmount();
    vi.mocked(api.detectStats).mockRejectedValue(new ApiError(503, "unavailable"));
    renderPage("activity");
    expect(await screen.findByText("Couldn't load decisions")).toBeTruthy();
    expect(screen.getAllByText("Unavailable").length).toBeGreaterThan(0);
  });
});