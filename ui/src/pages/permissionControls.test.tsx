// @vitest-environment jsdom
import type { ReactElement } from "react";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ToastProvider } from "@/components/Toast";
import { CountSettingsControl } from "@/components/CountSettingsControl";
import { ReportSettingsControl } from "@/components/ReportSettingsControl";
import { RunAnalysisButton } from "@/components/RunAnalysisButton";
import { ShortcutOverlay } from "@/components/ShortcutOverlay";
import { SpikeSettingsControl } from "@/components/SpikeSettingsControl";
import { api, ApiError } from "@/lib/api";
import type { UserPermission } from "@/lib/usePermission";
import { AgentToolsPage } from "./AgentToolsPage";
import { AnalysisDetailPage } from "./AnalysisDetailPage";
import { ChatPage } from "./ChatPage";
import { DecisionsPage } from "./DecisionsPage";
import { IncidentDetailPage } from "./IncidentDetailPage";
import { IncidentsPage } from "./IncidentsPage";
import { PatternDetailPage } from "./PatternDetailPage";
import { PatternsPage } from "./PatternsPage";
import { RunbooksPage } from "./RunbooksPage";
import { ServicesPage } from "./ServicesPage";
import { SLORecommendationsPage } from "./SLORecommendationsPage";

// Every page is rendered against a fake server that answers by path, once per
// kind of user, so the controls are checked through the same session answer
// the real server sends.
const AT = "2026-11-01T10:00:00Z";
const VIEWER = ["incidents:view"];
const RESPONDER = [...VIEWER, "incidents:act", "infrastructure:view"];
const ADMIN = [...RESPONDER, "runtime:manage", "roles:manage", "sso:manage"];

// Session is what the session route answers: a permission list, "older" for a
// server that sends none, "loading" for one still working, "ended" for a
// gateway-secret sign-in. Null is a community server.
type Session = string[] | "older" | "loading" | "ended" | null;

const counts = { ai_detect: 1, webhook: 1, total: 2 };
const incident = {
  id: "inc-12345678", title: "Checkout failures", source: "agent:logs", origin: "ai_detect", service: "checkout",
  resolved: false, created_at: AT, channels_notified: [], notify_status: "failed", notify_error: "timed out",
  detection_episode_id: "ep-1", occurrence_count: 5, detection_last_seen: AT, content: {},
};
const pattern = {
  id: "pat-1", template: "login failed <*>", first_seen: AT, last_seen: AT, count: 12, baseline_frequency: 1,
  verdict: "known", rule_name: "default", source: "file", service: "checkout", tags: ["auth"],
  readiness: { ready: true, seen: 10, needed: 10, rate_per_min: 1 },
};
const sli = {
  name: "Checkout availability", type: "availability", signal: "http_requests_total", objective: 0.995,
  window_days: 30, rationale: "steady for two weeks", confidence: 0.5, good_events: "answered requests",
  valid_events: "all requests", observed: 0.9987, observed_p99_ms: 40, headroom_pp: 0.37,
  error_budget: { ratio: 0.005, minutes: 219, consumed_ratio: 0.62 },
  burn_alerts: ["fast", "slow"].map((name) => ({ name, long_window: "1h0m0s", short_window: "5m0s", burn_rate: 6, bad_ratio_threshold: 0.03, budget_pct_per_window: 5 })),
  evidence: { observations: 142, confident: true, incident_count: 3, window_days: 14, score: 0.8 },
  adoptable: true,
};
const toolset = {
  id: "kubernetes", section: "connector", display_name: "Kubernetes", description: "Inspect Kubernetes.", icon_key: "kubernetes",
  docs_url: "", visibility: "always", state: "available", reason: "Connected.", action: "", action_label: "", enabled: true, child_count: 9,
  requirement: { kind: "integration", integration: "kubernetes" },
};

const answers: Record<string, unknown> = {
  "/api/admin/incidents": { incidents: [incident], counts: { ...counts, by_status: { open: counts, acked: counts, resolved: counts, all: counts } }, count_window: "7d", total: 1, next_offset: null },
  "/api/admin/incidents/counts": { ...counts, count_window: "7d", by_status: { open: counts, acked: counts, resolved: counts, all: counts } },
  "/api/admin/incidents/inc-12345678": incident,
  "/api/admin/incidents/inc-12345678/analyses": { analyses: [] },
  "/api/admin/incidents/intake-settings": { auto_resolve_webhook: true },
  "/api/admin/analyses/an-1": { id: "an-1", incident_id: "inc-12345678", requested_at: AT, status: "ok" },
  "/api/admin/capabilities": { search: false, report: { enable: true, channels: ["slack"], default_channel: "slack", default_window: "7d" } },
  "/api/admin/teams": { teams: [] },
  "/api/admin/members": { members: [] },
  "/api/admin/config/agent": { enable: false, ai: { enable: true }, sources: [] },
  "/api/admin/chat/sessions": { sessions: [{ id: "s-1", status: "running", seeded: true, created_at: AT, updated_at: AT }] },
  "/api/admin/chat/sessions/s-1": { id: "s-1", status: "idle", seeded: true, created_at: AT, updated_at: AT, turns: [{ id: "t-1", role: "user", content: "What broke?", created_at: AT }] },
  "/api/agent/runbooks": { runbooks: [{ id: "db.md", title: "Database", services: [], tags: [], has_vector: true }], embeddings: true },
  "/api/admin/agent/count-settings": { window: "30d" },
  "/api/admin/agent/spike-settings": { baseline_mode: "average" },
  "/api/admin/reports/settings": { enable: true, title: "Weekly review", default_channel: "slack", default_window: "7d", include_chart: false, rate_per_minute: 4, schedule_enabled: true, send_time: "09:30", timezone: "UTC" },
  "/api/admin/agent/toolsets": [toolset, { ...toolset, id: "kubernetes-actions", display_name: "Kubernetes actions" }],
  "/api/agent/services": { services: { checkout: { first_seen: AT, manual: true, in_grace: true, grace_seconds_remaining: 60 } }, total: 1, next_offset: null },
  "/api/agent/service-overrides": { overrides: [{ id: "ov-1", source_type: "log", match: "pat-1", service: "payments", created_at: AT }] },
  "/api/agent/patterns": { patterns: [pattern], total: 1, next_offset: null },
  "/api/agent/patterns/pat-1": pattern,
  "/api/agent/detect": { events: [] },
  "/api/agent/detect/stats": { events: 0 },
  "/api/agent/shadow": { events: [] },
  "/api/agent/shadow/stats": { events: 3, total_signals: 9, total_occurrences: 9, verdict_spike: 0, verdict_unknown: 3 },
  "/api/agent/slo-recommendations": {
    count: 1, status: { enabled: true },
    recommendations: [{ service: "checkout", generated_at: AT, version: 1, summary: "", slis: [sli, { ...sli, name: "Tracked", adopted: true }] }],
  },
  "/enterprise/api/agent/slo-autodefine/config": { cadence: "24h0m0s", enabled: true, min_cadence: "1h0m0s", status: { enabled: true } },
};

const requests: Array<{ method: string; path: string }> = [];
let refuseChanges = false;

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
}

function serve(session: Session) {
  requests.length = 0;
  refuseChanges = false;
  // The client asks this once per page load, so each test answers it afresh.
  vi.spyOn(api, "getSSODeployment").mockImplementation(async () => {
    if (session === null) throw new ApiError(403, "community");
    return { org: "acme" } as Awaited<ReturnType<typeof api.getSSODeployment>>;
  });
  vi.stubGlobal("fetch", vi.fn(async (input: string, init: RequestInit = {}) => {
    const path = new URL(input, "http://versus.test").pathname;
    const method = init.method ?? "GET";
    if (path === "/enterprise/api/sso/acme/session") {
      if (session === "loading") return new Promise<Response>(() => {});
      if (session === "ended") return json({ error: "no session" }, 401);
      return json({ org: "acme", email: "a@acme.test", subject: "a", mfa: true, role: "viewer", issued_at: AT, expires_at: AT, ...(Array.isArray(session) ? { permissions: session } : {}) });
    }
    if (method !== "GET") {
      requests.push({ method, path });
      if (refuseChanges) return json({ error: "insufficient permissions", code: "permission_required", permission: "incidents:act" }, 403);
      return json({});
    }
    return path in answers ? json(answers[path]) : json({ error: "not found" }, 404);
  }));
}

async function show(element: ReactElement, url: string, route: string, session: Session) {
  serve(session);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <ToastProvider>
        <MemoryRouter initialEntries={[url]} future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
          <Routes><Route path={route} element={element} /></Routes>
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
  // Wait for the answer that decides the controls, so an absent control means
  // it was refused and a present one that it was kept.
  if (session !== "loading") {
    await waitFor(() => {
      const state = session === null ? client.getQueryState(["sso-deployment"]) : client.getQueryState(["sso-session-role", "acme"]);
      expect(state?.status).toBe(session === null || session === "ended" ? "error" : "success");
    });
  }
}

const button = (name: string | RegExp) => () => screen.queryAllByRole("button", { name });
const checkbox = (name: string | RegExp) => () => screen.queryAllByRole("checkbox", { name });
const enabled = (find: () => HTMLElement[]) => () => find().filter((element) => !element.hasAttribute("disabled"));

interface Page {
  name: string;
  needs: UserPermission;
  element: ReactElement;
  url?: string;
  route?: string;
  // ready resolves once the page shows its data, for every user.
  ready: () => Promise<unknown>;
  // controls finds each control the permission decides, by name.
  controls: Record<string, () => Element[]>;
  // keeps checks what a user without the permission must still see.
  keeps?: () => void;
}

const openIncident = async () => fireEvent.click(await screen.findByRole("button", { name: /View incident/ }));
const openPattern = async () => fireEvent.click(await screen.findByRole("button", { name: "View pattern pat-1" }));

const PAGES: Page[] = [
  {
    name: "IncidentsPage", needs: "incidents:act", element: <IncidentsPage />,
    ready: async () => { await screen.findByText("Checkout failures"); await openIncident(); },
    controls: {
      "select all": checkbox("Select all rows on this page"),
      "select row": checkbox(/Select incident/),
      assign: button("Assign team or member"),
      resolve: button("Mark incident resolved"),
      analyze: button("Run AI analysis"),
      "assign shortcut hint": () => screen.queryAllByText("a assign"),
      "resolve shortcut hint": () => screen.queryAllByText("r resolve"),
    },
    keeps: () => {
      expect(screen.getByText("j/k navigate")).toBeTruthy();
      fireEvent.click(screen.getByRole("button", { name: "Show notification failure detail" }));
      const width = document.querySelectorAll("thead th").length;
      expect(document.querySelectorAll("tbody tr:first-child td")).toHaveLength(width);
      expect(document.querySelector("tbody td[colspan]")?.getAttribute("colspan")).toBe(String(width));
    },
  },
  {
    name: "IncidentsPage auto-resolve", needs: "runtime:manage", element: <IncidentsPage />, url: "/page?origin=webhook",
    ready: () => waitFor(() => expect((screen.getByTestId("intake-auto-resolve") as HTMLInputElement).checked).toBe(true)),
    controls: { toggle: enabled(() => [screen.getByTestId("intake-auto-resolve")]) },
    keeps: () => expect((screen.getByTestId("intake-auto-resolve") as HTMLInputElement).checked).toBe(true),
  },
  {
    name: "ReportsDialog", needs: "runtime:manage", element: <IncidentsPage />,
    ready: async () => fireEvent.click(await screen.findByRole("button", { name: /incidents analytics report/ })),
    controls: { send: button("Send"), channel: () => screen.queryAllByLabelText("Channel") },
    keeps: () => {
      expect(screen.getByLabelText("Window")).toBeTruthy();
      expect(within(screen.getByRole("dialog")).getByText("Close")).toBeTruthy();
    },
  },
  {
    name: "IncidentDetailPage", needs: "incidents:act", element: <IncidentDetailPage />, url: "/page/inc-12345678", route: "/page/:id",
    ready: () => screen.findByText("Assigned"),
    controls: {
      // Two each: the header and the phone's bottom bar, plus the Assigned card.
      assign: () => { const all = button("Assign")(); return all.length === 3 ? all : all.length === 0 ? [] : fail(`${all.length} Assign buttons`); },
      analyze: () => { const all = button("Run AI analysis")(); return all.length === 2 ? all : all.length === 0 ? [] : fail(`${all.length} analysis buttons`); },
      resolve: () => { const all = button("Mark incident resolved")(); return all.length === 2 ? all : all.length === 0 ? [] : fail(`${all.length} Resolve buttons`); },
    },
    keeps: () => expect(screen.getByText("Timeline")).toBeTruthy(),
  },
  {
    name: "RunAnalysisButton", needs: "incidents:act", element: <><p>ready</p><RunAnalysisButton incidentID="inc-12345678" /></>,
    ready: () => screen.findByText("ready"),
    controls: { analyze: button("Run AI analysis") },
  },
  {
    name: "AnalysisDetailPage", needs: "incidents:act", element: <AnalysisDetailPage />, url: "/page/inc-12345678/an-1", route: "/page/:id/:analysisId",
    ready: () => screen.findByRole("link", { name: "Incident" }),
    controls: { delete: button("Delete this analysis") },
  },
  {
    name: "ChatPage", needs: "incidents:act", element: <ChatPage />,
    ready: async () => {
      await screen.findByText("Versus DevOps Chat");
      fireEvent.click(screen.getByRole("button", { name: "Open chat history" }));
      await screen.findByText("running");
    },
    controls: {
      message: () => screen.queryAllByLabelText("Message"),
      send: button("Send"),
      suggestions: button("Which services have the highest error rate?"),
      "new thread": button("New thread"),
      delete: button("Delete thread"),
    },
    keeps: () => {
      expect(screen.getByText("Read only")).toBeTruthy();
      fireEvent.click(screen.getByRole("button", { name: /^Chat / }));
    },
  },
  {
    name: "RunbooksPage", needs: "incidents:act", element: <RunbooksPage />,
    ready: () => screen.findByText("Database"),
    controls: {
      upload: button("Upload .md"),
      "file input": () => [...document.querySelectorAll("input[type=file]")],
      delete: button('Delete runbook "Database"'),
    },
    keeps: () => expect(screen.getByRole("button", { name: 'View runbook "Database"' })).toBeTruthy(),
  },
  {
    name: "CountSettingsControl", needs: "incidents:act", element: <CountSettingsControl />,
    ready: () => screen.findByText("Count window"),
    controls: { window: () => screen.queryAllByRole("combobox"), save: button("Save") },
    keeps: () => { expect(screen.getByText("Read only")).toBeTruthy(); expect(screen.getByText(/30 days/)).toBeTruthy(); },
  },
  {
    name: "SpikeSettingsControl", needs: "runtime:manage", element: <SpikeSettingsControl />,
    ready: () => screen.findByText("Compare log volume with"),
    controls: { mode: () => screen.queryAllByRole("combobox"), save: button("Save") },
    keeps: () => { expect(screen.getByText("Read only")).toBeTruthy(); expect(screen.getByText("All-time average")).toBeTruthy(); },
  },
  {
    name: "ReportSettingsControl", needs: "runtime:manage", element: <ReportSettingsControl />,
    ready: () => screen.findByText("Report title"),
    controls: {
      fields: () => [...document.querySelectorAll("input, select")],
      save: button("Save"),
    },
    keeps: () => { for (const text of ["Read only", "Weekly review", "slack", "4 per minute", "09:30", "UTC"]) expect(screen.getByText(text)).toBeTruthy(); },
  },
  {
    name: "AgentToolsPage", needs: "runtime:manage", element: <AgentToolsPage />,
    ready: async () => fireEvent.click(await screen.findByRole("button", { name: "Kubernetes settings" })),
    controls: {
      toolset: enabled(() => screen.getAllByRole("switch", { name: "Enable Kubernetes for chat" })),
      actions: enabled(() => screen.getAllByRole("switch", { name: "Enable Kubernetes actions for chat" })),
    },
    keeps: () => {
      expect(screen.getAllByText("Read only")).toHaveLength(2);
      for (const item of screen.getAllByRole("switch")) expect(item.getAttribute("aria-checked")).toBe("true");
    },
  },
  {
    name: "ServicesPage", needs: "runtime:manage", element: <ServicesPage />,
    ready: () => screen.findByText("checkout"),
    controls: {
      add: button("Add service"),
      clear: button("Clear all services"),
      "select all": checkbox("Select all rows on this page"),
      "select row": checkbox("Select service checkout"),
    },
    keeps: () => {
      expect(screen.getByRole("button", { name: "View service checkout" })).toBeTruthy();
      expect(document.querySelectorAll("tbody tr:first-child td")).toHaveLength(document.querySelectorAll("thead th").length);
    },
  },
  {
    name: "PatternsPage", needs: "runtime:manage", element: <PatternsPage />, url: "/page?group=flat",
    ready: openPattern,
    controls: {
      clear: button("Clear all patterns"),
      "select all": checkbox("Select all rows on this page"),
      "select row": checkbox("Select pattern pat-1"),
      "mark known": button("Mark pattern pat-1 as known"),
      "clear verdict": button("Clear verdict for pattern pat-1"),
    },
    keeps: () => expect(screen.getByRole("dialog", { name: "Details panel" })).toBeTruthy(),
  },
  {
    name: "PatternDetailPage", needs: "runtime:manage", element: <PatternDetailPage />, url: "/page/pat-1", route: "/page/:id",
    ready: () => screen.findByText(/payments/),
    controls: {
      fields: () => [...document.querySelectorAll("main input, main select")],
      "clear override": button("Clear"),
      save: button("Save"),
      delete: button("Delete"),
    },
    keeps: () => { for (const text of ["Read only", "auth", "payments"]) expect(screen.getByText(text)).toBeTruthy(); },
  },
  {
    name: "DecisionsPage detect", needs: "runtime:manage", element: <DecisionsPage />,
    ready: () => screen.findByText("No Detect events yet"),
    controls: { clear: button("Clear") },
  },
  {
    name: "DecisionsPage shadow", needs: "runtime:manage", element: <DecisionsPage />, url: "/page?tab=shadow",
    ready: () => screen.findByText("3 entries, 9 signals"),
    controls: { clear: button("Clear") },
  },
  {
    name: "SLORecommendationsPage", needs: "runtime:manage", element: <SLORecommendationsPage />,
    ready: async () => { await screen.findByTestId("slo-cadence-control"); await screen.findAllByTestId("slo-sli-block"); },
    controls: {
      enable: enabled(() => [screen.getByTestId("slo-enable-toggle")]),
      cadence: () => screen.queryAllByLabelText("Cadence"),
      save: button("Save"),
      adopt: button("Adopt"),
      revert: button("Use the automatic target"),
    },
    keeps: () => {
      expect(screen.getByTestId("slo-enable-toggle").getAttribute("aria-checked")).toBe("true");
      expect(screen.getByText("24h")).toBeTruthy();
      expect(screen.getByText("Read only")).toBeTruthy();
      expect(screen.getByTestId("slo-adopted")).toBeTruthy();
    },
  },
  {
    name: "ShortcutOverlay", needs: "runtime:manage", element: <ShortcutOverlay onClose={() => {}} />,
    ready: () => screen.findByText("Tables"),
    controls: { "mark known": () => screen.queryAllByText("Mark known") },
  },
];

function fail(message: string): never {
  throw new Error(message);
}

const USERS: Array<{ user: string; session: Session }> = [
  { user: "a viewer", session: VIEWER },
  { user: "a responder", session: RESPONDER },
  { user: "an admin", session: ADMIN },
  { user: "a community user", session: null },
];

beforeEach(() => {
  vi.stubGlobal("matchMedia", vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })));
  Object.defineProperty(URL, "createObjectURL", { value: () => "blob:x", configurable: true });
  Object.defineProperty(URL, "revokeObjectURL", { value: () => {}, configurable: true });
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe.each(PAGES)("$name", (page) => {
  it.each(USERS)("offers $user what the server allows", async ({ session }) => {
    await show(page.element, page.url ?? "/page", page.route ?? "/page", session);
    await page.ready();
    const allowed = !Array.isArray(session) || session.includes(page.needs);
    for (const [name, find] of Object.entries(page.controls)) {
      await waitFor(() => expect(find().length > 0, name).toBe(allowed));
    }
    if (!allowed) page.keeps?.();
    // The top bar's own counts are not part of the page.
    for (const bar of document.querySelectorAll('header [title*="open in"]')) bar.remove();
    expect(document.body.textContent).not.toMatch(/[·•∙]/);
  });
});

describe("incident shortcuts", () => {
  const press = async (session: Session) => {
    await show(<IncidentsPage />, "/page", "/page", session);
    await screen.findByText("Checkout failures");
    const table = screen.getByRole("region", { name: /Incidents table/ });
    fireEvent.keyDown(table, { key: "j" });
    return table;
  };

  it("a and r do nothing for a viewer, and Enter still opens the row", async () => {
    const table = await press(VIEWER);
    fireEvent.keyDown(table, { key: "a" });
    fireEvent.keyDown(table, { key: "r" });
    expect(screen.queryByRole("dialog")).toBeNull();
    fireEvent.keyDown(table, { key: "Enter" });
    expect(screen.getByRole("dialog", { name: "Details panel" })).toBeTruthy();
  });

  it.each([["a", "Assign incident"], ["r", "Resolve incident"]])("%s opens %s for a responder", async (key, title) => {
    const table = await press(RESPONDER);
    fireEvent.keyDown(table, { key });
    expect(await screen.findByRole("dialog", { name: title })).toBeTruthy();
  });
});

describe("pattern shortcut", () => {
  it.each([["a responder", RESPONDER, 0], ["an admin", ADMIN, 1]] as const)("K from %s changes the pattern only when allowed", async (_user, session, sent) => {
    await show(<PatternsPage />, "/page?group=flat", "/page", [...session]);
    const row = (await screen.findByRole("button", { name: "View pattern pat-1" })).closest("tr") as HTMLElement;
    const table = row.closest("[tabindex='0']") as HTMLElement;
    fireEvent.keyDown(table, { key: "j" });
    await act(async () => { fireEvent.keyDown(table, { key: "K" }); });
    expect(requests).toHaveLength(sent);
  });
});

describe("a selection made before the permissions arrive", () => {
  it.each([
    ["incidents", <IncidentsPage />, "/page", "Checkout failures", /Select incident/],
    ["services", <ServicesPage />, "/page", "checkout", "Select service checkout"],
  ] as const)("does not keep the %s action bar", async (_name, element, url, text, label) => {
    serve(VIEWER);
    let release: (response: Response) => void = () => {};
    const answer = globalThis.fetch;
    vi.stubGlobal("fetch", vi.fn((input: string, init?: RequestInit) =>
      input.endsWith("/session") ? new Promise<Response>((resolve) => { release = resolve; }) : answer(input, init)));
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <ToastProvider><MemoryRouter initialEntries={[url]}>{element}</MemoryRouter></ToastProvider>
      </QueryClientProvider>,
    );
    await screen.findByText(text);
    fireEvent.click(screen.getByRole("checkbox", { name: label }));
    expect(screen.getByRole("region", { name: "Bulk actions" })).toBeTruthy();
    release(await answer("/enterprise/api/sso/acme/session"));
    await waitFor(() => expect(screen.queryByRole("region", { name: "Bulk actions" })).toBeNull());
  });
});

describe("without a permission list", () => {
  it.each(["older", "loading", "ended"] as const)("%s keeps the control, and a refusal says what to do", async (session) => {
    await show(<CountSettingsControl />, "/page", "/page", session);
    const select = await screen.findByRole("combobox");
    refuseChanges = true;
    fireEvent.change(select, { target: { value: "7d" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("Your role doesn't allow this. Ask an admin for access.")).toBeTruthy();
  });

  it("asks once and explains a refused analysis", async () => {
    await show(<RunAnalysisButton incidentID="inc-12345678" />, "/page", "/page", "older");
    refuseChanges = true;
    const run = screen.getByRole("button", { name: "Run AI analysis" });
    await waitFor(() => expect(run.hasAttribute("disabled")).toBe(false));
    fireEvent.click(run);
    expect(await screen.findByText("Your role doesn't allow this. Ask an admin for access.")).toBeTruthy();
    expect(requests.map((request) => request.path)).toEqual(["/api/admin/incidents/inc-12345678/analyze/stream"]);
  });

  it("explains a refused chat message", async () => {
    await show(<ChatPage />, "/page?session=s-1", "/page", "older");
    refuseChanges = true;
    fireEvent.change(await screen.findByLabelText("Message"), { target: { value: "Hello" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    expect(await screen.findByText("Your role doesn't allow this. Ask an admin for access.")).toBeTruthy();
  });

  it("explains a refused runbook upload", async () => {
    await show(<RunbooksPage />, "/page", "/page", "older");
    await screen.findByText("Database");
    refuseChanges = true;
    fireEvent.change(document.querySelector("input[type=file]") as HTMLInputElement, { target: { files: [new File(["# x"], "x.md")] } });
    expect(await screen.findByText("Your role doesn't allow this. Ask an admin for access.")).toBeTruthy();
  });
});

describe("an empty list for a viewer", () => {
  const services = answers["/api/agent/services"];
  const runbooks = answers["/api/agent/runbooks"];
  afterEach(() => {
    answers["/api/agent/services"] = services;
    answers["/api/agent/runbooks"] = runbooks;
  });

  it("spans the services table without the select column", async () => {
    answers["/api/agent/services"] = { services: {}, total: 0, next_offset: null };
    await show(<ServicesPage />, "/page", "/page", VIEWER);
    const cell = await waitFor(() => {
      const found = document.querySelector("tbody td[colspan]");
      expect(found).toBeTruthy();
      return found as Element;
    });
    expect(cell.getAttribute("colspan")).toBe(String(document.querySelectorAll("thead th").length));
  });

  it("does not tell a viewer to upload runbooks", async () => {
    answers["/api/agent/runbooks"] = { runbooks: [], embeddings: true };
    await show(<RunbooksPage />, "/page", "/page", VIEWER);
    await screen.findByText("No runbooks yet");
    expect(screen.queryByText(/Upload one or more/)).toBeNull();
  });
});
