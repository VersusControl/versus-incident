// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { ToastProvider } from "@/components/Toast";
import { api, type DetectEvent, type ShadowEvent } from "@/lib/api";
import { DecisionsPage } from "./DecisionsPage";

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      detectStats: vi.fn().mockResolvedValue({ events: 12, outcome_emitted: 7 }),
      shadowStats: vi.fn().mockResolvedValue({
        events: 0,
        total_signals: 0,
        total_occurrences: 0,
        verdict_spike: 0,
        verdict_unknown: 0,
      }),
      listDetect: vi.fn().mockResolvedValue([]),
      listShadow: vi.fn().mockResolvedValue([]),
    },
  };
});

afterEach(cleanup);

function renderAt(path: string) {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={queryClient}>
      <ToastProvider>
        <MemoryRouter
          initialEntries={[path]}
          future={{ v7_startTransition: true, v7_relativeSplatPath: true }}
        >
          <DecisionsPage />
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

const detectSpike: DetectEvent = {
  id: "d1",
  timestamp: "2026-07-04T10:00:00Z",
  source: "logs",
  pattern_id: "p-detect",
  template: "tmpl",
  verdict: "spike",
  frequency: 12,
  baseline: 2,
  outcome: "emitted",
  samples: ["detect spike line"],
};

function shadowEvent(over: Partial<ShadowEvent>): ShadowEvent {
  return {
    pattern_id: "p-shadow",
    template: "tmpl",
    source: "logs",
    verdict: "spike",
    sample_message: "shadow spike line",
    count: 7,
    occurrences: 3,
    first_seen: "2026-07-04T09:00:00Z",
    last_seen: "2026-07-04T09:30:00Z",
    ...over,
  };
}

// The stats endpoints return a flat map (verdict_spike / verdict_unknown at
// the top level). These fixtures use exactly that shape, so a page reading a
// nested `verdicts` object shows zeros and fails here.
function mockOneSpikePerLog() {
  vi.mocked(api.detectStats).mockResolvedValue({
    events: 1,
    outcome_emitted: 1,
    verdict_spike: 1,
  });
  vi.mocked(api.shadowStats).mockResolvedValue({
    events: 2,
    total_signals: 9,
    total_occurrences: 4,
    verdict_spike: 1,
    verdict_unknown: 1,
  });
  vi.mocked(api.listDetect).mockResolvedValue([detectSpike]);
  vi.mocked(api.listShadow).mockResolvedValue([
    shadowEvent({}),
    shadowEvent({
      pattern_id: "p-unknown",
      verdict: "unknown",
      sample_message: "unknown line",
    }),
  ]);
}

describe("DecisionsPage verdict counts", () => {
  // Restore the module-level defaults so later suites see the shared mocks.
  afterEach(() => {
    vi.mocked(api.detectStats).mockResolvedValue({ events: 12, outcome_emitted: 7 });
    vi.mocked(api.shadowStats).mockResolvedValue({
      events: 0,
      total_signals: 0,
      total_occurrences: 0,
      verdict_spike: 0,
      verdict_unknown: 0,
    });
    vi.mocked(api.listDetect).mockResolvedValue([]);
    vi.mocked(api.listShadow).mockResolvedValue([]);
  });

  it("shows shadow Spike and New filter counts from the flat stats fields", async () => {
    mockOneSpikePerLog();
    renderAt("/agent/decisions?tab=shadow");

    expect(
      await screen.findByRole("button", { name: "Spikes (1)" }),
    ).toBeTruthy();
    expect(screen.getByRole("button", { name: "New (1)" })).toBeTruthy();
  });

  it("Spike tab badge and subtitle count spikes across both logs and match the rows", async () => {
    mockOneSpikePerLog();
    renderAt("/agent/decisions?tab=spike");

    expect(await screen.findByText("2 spikes detected")).toBeTruthy();
    expect(screen.getByRole("tab", { name: /^Spike\s*2$/ })).toBeTruthy();

    await screen.findByText("shadow spike line");
    expect(screen.getByText("detect spike line")).toBeTruthy();
    expect(screen.queryByText("unknown line")).toBeNull();
  });
});

describe("DecisionsPage detect subtitle", () => {
  it("counts decisions without claiming AI calls", async () => {
    renderAt("/agent/decisions?tab=detect");
    expect(await screen.findByText("12 decisions audited")).toBeTruthy();
    expect(screen.queryByText(/AI calls/)).toBeNull();
  });
});

describe("DecisionsPage outcome filter panel", () => {
  it("places Filters beside the tabs in a wrapping row", () => {
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <ToastProvider>
          <MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
            <DecisionsPage />
          </MemoryRouter>
        </ToastProvider>
      </QueryClientProvider>,
    );

    const filterButton = screen.getByRole("button", { name: /^Filters/ });
    const tabs = screen.getByRole("tab", { name: "Detect" });
    const row = filterButton.closest(".mb-3.flex");

    expect(row).toBeTruthy();
    expect(row?.className).toContain("flex-wrap");
    expect(tabs.closest(".mb-3.flex")).toBe(row);
  });

  it("keeps outcome counts, applies a status, and clears to All", async () => {
    vi.mocked(api.listDetect).mockResolvedValue([detectSpike, { ...detectSpike, id: "d2", outcome: "send_error" }]);
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <ToastProvider>
          <MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
            <DecisionsPage />
          </MemoryRouter>
        </ToastProvider>
      </QueryClientProvider>,
    );

    fireEvent.click(screen.getByRole("button", { name: /^Filters/ }));
    const panel = screen.getByRole("dialog", { name: "Filters" });
    const emitted = await within(panel).findByRole("button", { name: /Alert sent.*1/ });
    fireEvent.click(emitted);
    expect(emitted.getAttribute("aria-pressed")).toBe("true");

    fireEvent.click(within(panel).getByRole("button", { name: "Clear all" }));
    expect(within(panel).getByRole("button", { name: /^All.*2/ }).getAttribute("aria-pressed")).toBe("true");
    expect(within(panel).getByRole("button", { name: /Alert sent.*1/ }).getAttribute("aria-pressed")).toBe("false");
    expect(api.listDetect).toHaveBeenCalled();
  });
});
describe("DecisionsPage unattributed service cells", () => {
  afterEach(() => {
    vi.mocked(api.listDetect).mockResolvedValue([]);
    vi.mocked(api.listShadow).mockResolvedValue([]);
  });

  it.each([
    ["detect", "detect spike line"],
    ["shadow", "shadow spike line"],
    ["spike", "shadow spike line"],
  ])("says that no service was found on the %s tab", async (tab, text) => {
    vi.mocked(api.listDetect).mockResolvedValue([{ ...detectSpike, service: "_unknown" }]);
    vi.mocked(api.listShadow).mockResolvedValue([shadowEvent({ service: "_unknown" })]);
    renderAt(`/agent/decisions?tab=${tab}`);
    const row = (await screen.findByText(text)).closest("tr")!;
    expect(row.textContent).toContain("No service found");
    expect(row.textContent).not.toContain("_unknown");
  });
});

it("says how to get Detect decisions without asking for AI", async () => {
  renderAt("/agent/decisions?tab=detect");
  expect(await screen.findByText("Switch the agent to Detect mode. Each problem it finds is listed here, with or without AI.")).toBeTruthy();
});

describe("DecisionsPage wording", () => {
  const outcomes = ["emitted", "cached", "emitted_basic", "emitted_basic_quota", "emitted_basic_error", "send_error", "brand_new_result"];

  afterEach(() => {
    vi.mocked(api.detectStats).mockResolvedValue({ events: 12, outcome_emitted: 7 });
    vi.mocked(api.listDetect).mockResolvedValue([]);
    vi.mocked(api.listShadow).mockResolvedValue([]);
  });

  function mockOutcomes() {
    vi.mocked(api.detectStats).mockResolvedValue({ events: 7 });
    vi.mocked(api.listDetect).mockResolvedValue(outcomes.map((outcome, index) => ({
      ...detectSpike, id: `d${index}`, outcome, verdict: ["spike", "unknown", "known"][index % 3], samples: [`line ${index}`],
    })));
  }

  const noCodes = (text: string) => {
    expect(text).not.toMatch(/emitted|send_error|brand.new|_/);
    expect(text).not.toMatch(/[\u00b7\u2022\u2219]/);
  };

  it("names every result and verdict in words", async () => {
    mockOutcomes();
    renderAt("/agent/decisions?tab=detect");
    const table = (await screen.findByText("line 0")).closest("table")!;
    for (const label of ["Alert sent", "Alert sent, answer reused", "Alert sent, AI off or not set up", "Alert sent, AI limit reached", "Alert sent, AI failed", "Alert not sent", "Other result", "Spike", "New", "Known"]) {
      expect(within(table).getAllByText(label, { exact: true }).length).toBeGreaterThan(0);
    }
    for (const raw of ["spike", "unknown", "known"]) expect(within(table).queryByText(raw, { exact: true })).toBeNull();
    noCodes(table.textContent ?? "");
  });

  it("keeps every sent alert under Alert sent, written with AI or without", async () => {
    mockOutcomes();
    renderAt("/agent/decisions?tab=detect");
    await screen.findByText("line 0");
    const shown = () => outcomes.map((_, index) => index).filter((index) => screen.queryByText(`line ${index}`));
    fireEvent.click(screen.getByRole("button", { name: /^Filters/ }));
    fireEvent.click(screen.getByRole("button", { name: "Alert sent (5)" }));
    expect(shown()).toEqual([0, 1, 2, 3, 4]);
    fireEvent.click(screen.getByRole("button", { name: "Sent without AI (3)" }));
    expect(shown()).toEqual([2, 3, 4]);
    fireEvent.click(screen.getByRole("button", { name: "Alert not sent (1)" }));
    expect(shown()).toEqual([5]);
  });

  it("does not call a repeat of an open incident an alert", async () => {
    vi.mocked(api.listDetect).mockResolvedValue([
      { ...detectSpike, id: "new", samples: ["first line"], notification_outcome: "sent" },
      { ...detectSpike, id: "again", samples: ["repeat line"], outcome: "emitted_basic", notification_outcome: "not_applicable" },
    ]);
    renderAt("/agent/decisions?tab=detect");
    const row = (await screen.findByText("repeat line")).closest("tr")!;
    expect(within(row).getByText("Added to an open incident")).toBeTruthy();
    expect(row.textContent).not.toContain("Alert sent");
    fireEvent.click(within(row).getByRole("button", { name: "View Detect event again" }));
    expect((await screen.findByRole("dialog")).textContent).toContain("This problem already has an open incident, so no new alert was sent.");
    fireEvent.keyDown(document, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    fireEvent.click(screen.getByRole("button", { name: /^Filters/ }));
    fireEvent.click(screen.getByRole("button", { name: "Alert sent (1)" }));
    expect(screen.queryByText("repeat line")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Added to an open incident (1)" }));
    expect(screen.queryByText("first line")).toBeNull();
    expect(screen.getAllByText("repeat line").length).toBeGreaterThan(0);
  });

  it.each(["detect", "shadow", "spike"])("links a metric to the Metrics page on the %s tab", async (tab) => {
    const pattern_id = "checkout\u001flatency_p99";
    vi.mocked(api.listDetect).mockResolvedValue([{ ...detectSpike, pattern_id }]);
    vi.mocked(api.listShadow).mockResolvedValue([shadowEvent({ pattern_id })]);
    renderAt(`/agent/decisions?tab=${tab}`);
    for (const link of await screen.findAllByRole("link", { name: "p99 latency" })) expect(link.getAttribute("href")).toBe("/agent/metrics?f.service=checkout");
    expect(document.querySelector('a[href^="/agent/logs/"]')).toBeNull();
    expect(document.body.textContent).not.toContain("\u001f");
  });

  it("counts lines for logs and readings for a metric in the side panel", async () => {
    vi.mocked(api.listDetect).mockResolvedValue([
      { ...detectSpike, id: "log", frequency: 60, baseline: 1.5, baseline_std: 0.3, outcome: "emitted_basic_quota" },
      { ...detectSpike, id: "metric", pattern_id: "checkout\u001flatency", frequency: 1, baseline: 251.37, samples: ["metric line"] },
    ]);
    renderAt("/agent/decisions?tab=detect");
    fireEvent.click(await screen.findByRole("button", { name: "View Detect event log" }));
    const panel = await screen.findByRole("dialog");
    expect(panel.textContent).toContain("Seen60 times");
    expect(panel.textContent).toContain("Usual rate1.5/s ± 0.3");
    expect(panel.textContent).toContain("because AI reached its limit of requests for the hour.");
    expect(panel.textContent).not.toContain("60/s");
    noCodes(panel.textContent ?? "");
    fireEvent.click(screen.getByRole("button", { name: "View Detect event metric" }));
    expect(screen.getByRole("dialog").textContent).toContain("Seen1 reading");
    expect(screen.getByRole("dialog").textContent).toContain("Usual value251.4");
  });

  it("says in how many checks Shadow mode saw a pattern", async () => {
    vi.mocked(api.listShadow).mockResolvedValue([shadowEvent({ verdict: "unknown" })]);
    renderAt("/agent/decisions?tab=shadow");
    const table = (await screen.findByText("shadow spike line")).closest("table")!;
    expect(within(table).getByText("3 checks")).toBeTruthy();
    expect(within(table).getByText("New", { exact: true })).toBeTruthy();
    expect(table.textContent).not.toMatch(/tick|unknown/);
  });

  it.each([
    "Seen 6 times a second, usually 0.4 times a second (15 times as often), in 3 checks in a row.",
    "6.0/s = 15.0\u03c3 above 1.5/s \u00b1 0.3",
  ])("shows why a spike tripped as the server wrote it, today or in an older version (%#)", async (explanation) => {
    vi.mocked(api.listDetect).mockResolvedValue([{ ...detectSpike, explanation }]);
    renderAt("/agent/decisions?tab=detect");
    fireEvent.click(await screen.findByRole("button", { name: "View Detect event d1" }));
    expect((await screen.findByText("Why it tripped")).nextElementSibling?.textContent).toBe(explanation);
  });

  it("says how long the AI took, with its unit", async () => {
    vi.mocked(api.listDetect).mockResolvedValue([{ ...detectSpike, duration_ms: 1240 }]);
    renderAt("/agent/decisions?tab=detect");
    const table = (await screen.findByText("detect spike line")).closest("table")!;
    expect(within(table).getByRole("columnheader", { name: "AI time" })).toBeTruthy();
    expect(within(table).queryByRole("columnheader", { name: "ms" })).toBeNull();
    expect(within(table).getByText("1.2s")).toBeTruthy();
  });

  it("labels a spike by the mode that found it", async () => {
    vi.mocked(api.listDetect).mockResolvedValue([{ ...detectSpike, outcome: "emitted_basic" }]);
    vi.mocked(api.listShadow).mockResolvedValue([shadowEvent({})]);
    renderAt("/agent/decisions?tab=spike");
    const table = (await screen.findByText("detect spike line")).closest("table")!;
    expect(within(table).getByText("Detect", { exact: true })).toBeTruthy();
    expect(within(table).getByText("Shadow", { exact: true })).toBeTruthy();
    expect(screen.getByText("Spikes the agent found in Detect mode and in Shadow mode.")).toBeTruthy();
    expect(document.body.textContent).not.toMatch(/AI-detect|shadow-mode/);
  });
});

describe("DecisionsPage SLO alerts", () => {
  const slo = { source: "intel:slo", pattern_id: "checkout\u001fbad_ratio", rule_name: "" };

  it.each([
    ["shadow", /^View Shadow event/],
    ["spike", /^View spike/],
    ["detect", /^View/],
  ])("names the source in words on the %s tab, and leaves the rule empty", async (tab, view) => {
    vi.mocked(api.listShadow).mockResolvedValue(tab === "detect" ? [] : [shadowEvent(slo)]);
    vi.mocked(api.listDetect).mockResolvedValue(tab === "detect" ? [{ ...detectSpike, ...slo }] : []);
    renderAt(`/agent/decisions?tab=${tab}`);
    const button = (await screen.findAllByRole("button", { name: view }))[0];
    if (tab !== "detect") expect(within(button.closest("tr")!).getByText("SLO alert")).toBeTruthy();
    fireEvent.click(button);
    await screen.findByRole("dialog");
    expect(document.body.textContent).not.toContain("intel:");
    expect(document.body.textContent).not.toContain("No rule");
  });

  it("keeps the name a person gave a source", async () => {
    vi.mocked(api.listShadow).mockResolvedValue([shadowEvent({ source: "loki-prod" })]);
    vi.mocked(api.listDetect).mockResolvedValue([]);
    renderAt("/agent/decisions?tab=shadow");
    expect(await screen.findByText("loki-prod")).toBeTruthy();
  });
});
