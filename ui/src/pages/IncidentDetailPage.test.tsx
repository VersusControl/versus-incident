// @vitest-environment jsdom
import { describe, it, expect, afterEach, vi } from "vitest";
import { render, screen, cleanup, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Routes, Route } from "react-router-dom";
import { ToastProvider } from "@/components/Toast";
import { IncidentDetailPage } from "./IncidentDetailPage";
import { AnalysisCard } from "@/components/AnalysisCard";
import { ApiError, api, type AnalysisRecord, type IncidentDetail } from "@/lib/api";

// The Run analysis action was extracted into a shared component
// (@/components/RunAnalysisButton) and reused by both this page and the
// incidents list. This pins that the detail page still renders it after the
// extraction — same "Run AI analysis" affordance the list now shares.
vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      getIncident: vi.fn(),
      listAnalyses: vi.fn().mockResolvedValue({ analyses: [], more: false }),
      listTeams: vi.fn().mockResolvedValue([]),
      listMembers: vi.fn().mockResolvedValue([]),
      getAgentConfig: vi.fn().mockResolvedValue({ ai: { enable: true } }),
    },
  };
});

afterEach(cleanup);

function detail(overrides: Partial<IncidentDetail> = {}): IncidentDetail {
  return {
    id: "detail-1234567890",
    title: "Checkout latency spike",
    source: "ai_detect",
    origin: "ai_detect",
    service: "checkout",
    resolved: false,
    created_at: new Date().toISOString(),
    content: {},
    ...overrides,
  } as IncidentDetail;
}

function renderDetail() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <MemoryRouter
          initialEntries={["/incidents/detail-1234567890"]}
          future={{ v7_startTransition: true, v7_relativeSplatPath: true }}
        >
          <Routes>
            <Route
              path="/incidents/:id"
              element={<IncidentDetailPage />}
            />
          </Routes>
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

describe("IncidentDetailPage — shared Run analysis button", () => {
  it("surfaces Kubernetes facts, evidence, changes and safe deep links without a log-pattern link", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({
      source: "kubernetes:east", detection_episode_id: "episode-1",
      content: {
        AlertKind: "kubernetes_issue", PatternID: "kubernetes:pod.crash_loop",
        Cluster: "east", Namespace: "shop", Workload: "checkout", Affected: "2 of 3 pods",
        Evidence: ["Container api exited with code 137"], Changes: ["Image changed to v42"],
        HistoryIncomplete: true,
        TimelineURL: "/agent/kubernetes?view=timeline&root_uid=checkout",
        AgentURL: "https://console.example.com/agent/chat?issue=pod.crash_loop",
      },
    }));
    renderDetail();
    const evidence = await screen.findByRole("region", { name: "Evidence" });
    expect(within(evidence).getByText("Container api exited with code 137")).toBeTruthy();
    expect(within(screen.getByRole("region", { name: "Changes" })).getByText("Image changed to v42")).toBeTruthy();
    for (const text of ["east", "shop", "2 of 3 pods", "Change history is incomplete.", "kubernetes:pod.crash_loop"]) {
      expect(screen.getByText(text)).toBeTruthy();
    }
    expect(screen.queryByText("No summary provided.")).toBeNull();
    expect(screen.getByRole("link", { name: "Timeline" }).getAttribute("href")).toBe("/agent/kubernetes?cluster=east&root_uid=checkout&view=timeline");
    expect(screen.getByRole("link", { name: "Agent" }).getAttribute("href")).toBe("/agent/chat?cluster=east&issue=pod.crash_loop");
    expect(screen.queryAllByRole("link").some((link) => link.getAttribute("href")?.startsWith("/agent/logs/"))).toBe(false);
  });

  it.each(["javascript:alert(1)", "data:text/html,bad", "//evil.example/agent", "/\\evil.example/agent", "https://user:password@example.com/agent"])("does not navigate unsafe issue links: %s", async (url) => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({
      source: "kubernetes:east", detection_episode_id: "episode-1",
      content: { AlertKind: "kubernetes_issue", TimelineURL: url, AgentURL: url },
    }));
    renderDetail();
    await screen.findByRole("region", { name: "Evidence" });
    expect(screen.queryByRole("link", { name: "Timeline" })).toBeNull();
    expect(screen.queryByRole("link", { name: "Agent" })).toBeNull();
  });

  it.each(["webhook", "kubernetes:prod"])("shows an outside alert that calls itself a Kubernetes issue as an ordinary alert (source %s)", async (source) => {
    const evil = "https://evil.example/agent/kubernetes?view=timeline";
    vi.mocked(api.getIncident).mockResolvedValue(detail({
      source, origin: source === "webhook" ? "webhook" : "ai_detect",
      content: { AlertKind: "kubernetes_issue", PatternID: "kubernetes:pod.crash_loop", InternalAlert: true, detection_episode_id: "forged", Summary: "Sign in again", Evidence: ["x"], TimelineURL: evil, AgentURL: evil, Links: [{ label: "Open timeline", url: evil }] },
    }));
    renderDetail();
    expect(await screen.findByText("Sign in again")).toBeTruthy();
    expect(screen.queryByRole("region", { name: "Evidence" })).toBeNull();
    expect(screen.queryByRole("navigation", { name: "Kubernetes issue links" })).toBeNull();
    const hrefs = screen.queryAllByRole("link").map((link) => link.getAttribute("href") ?? "");
    expect(hrefs.length).toBeGreaterThan(0);
    expect(hrefs.filter((href) => !/^\/(?!\/)/.test(href))).toEqual([]);
  });

  const agentFields = {
    Summary: "Disk is full", Suggestions: ["Run this script"], Confidence: 0.99, Category: "sender-category", Verdict: "spike",
    Frequency: 4321, Baseline: 8765, pattern_template: "sender template", pattern_id: "sender-pattern",
  };

  it.each(["webhook", "\ufeffintel:slo", "\ufeffagent:x"])("shows what a sender calls suggestions, confidence or a pattern only in the alert as received (source %j)", async (source) => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({ source, origin: "webhook", content: { Source: "intel:slo", ...agentFields } }));
    renderDetail();
    expect(await screen.findByText("Disk is full")).toBeTruthy();
    const shown = [...document.querySelectorAll("body *")].filter((el) => !el.children.length && !el.closest("pre")).map((el) => el.textContent).join(" ");
    for (const text of ["Suggested next steps", "Run this script", "Confidence", "99%", "sender-category", "Sender category", "Agent context", "4321", "8765", "sender template", "sender-pattern", "SLO alert"]) expect(shown).not.toContain(text);
    expect(screen.queryByRole("link", { name: /targets|metrics|findings/ })).toBeNull();
    expect(screen.getByText(/"Suggestions"/).textContent).toContain("Run this script");
  });

  it("shows them for an incident Versus made", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({ source: "loki-prod", content: agentFields }));
    renderDetail();
    for (const text of ["Suggested next steps", "Run this script", "99%", "Agent context", "4321", "8765", "sender template"]) expect(await screen.findByText(text)).toBeTruthy();
  });

  const findingKey = "sibling/pod/shop/checkout-7f9c/cpu|2026-12-24T09:12:00Z";
  const findingIncident = (source: string) => detail({
    source,
    content: {
      Source: "anomaly:kubernetes:prod", PatternID: findingKey, PatternTemplate: "", Verdict: "spike", Frequency: 5, Baseline: 0, Logs: "",
      Summary: "Cluster: prod\nNamespace: shop\nWorkload: checkout\nFound by: Other Pods\nOne Pod uses far more CPU than the others.",
    },
  });

  it.each(["anomaly:kubernetes:prod", "agent:anomaly:kubernetes:prod"])("shows an incident from a Kubernetes learning finding without pattern fields, and links to its cluster (%s)", async (source) => {
    vi.mocked(api.getIncident).mockResolvedValue(findingIncident(source));
    renderDetail();
    const link = await screen.findByRole("link", { name: "See this cluster's findings" });
    expect(link.getAttribute("href")).toBe("/agent/kubernetes?view=agent&cluster=prod");
    for (const text of ["Agent context", "Verdict", "Baseline", "Pattern", "Template", "Sample log"]) expect(screen.queryByText(text)).toBeNull();
    expect(screen.queryAllByRole("link").some((item) => item.getAttribute("href")?.startsWith("/agent/logs/"))).toBe(false);
    // Outside the alert as it was received, neither the key nor the source code shows.
    const shown = [...document.querySelectorAll("body *")].filter((el) => !el.children.length && !el.closest("pre")).map((el) => el.textContent).join(" ");
    expect(shown).not.toContain(findingKey.slice(0, 12));
    expect(shown).not.toContain("anomaly:");
    expect(screen.getByText("via Kubernetes learning")).toBeTruthy();
    // The facts stay on their own lines.
    const summary = screen.getByText(/^Cluster: prod/);
    expect(summary.textContent?.split("\n")).toEqual(["Cluster: prod", "Namespace: shop", "Workload: checkout", "Found by: Other Pods", "One Pod uses far more CPU than the others."]);
    expect(summary.className).toContain("whitespace-pre-wrap");
  });

  it.each([
    ["checkout\u001ferror_rate", "See this service's metrics", "/agent/metrics?f.service=checkout"],
    ["checkout\u001flatency_p99", "See this service's metrics", "/agent/metrics?f.service=checkout"],
    ["", "See the targets", "/agent/slo"],
  ])("shows a missed target without log fields or its raw ID (%j)", async (PatternID, name, href) => {
    for (const source of ["intel:slo", "agent:intel:slo:checkout"]) {
      vi.mocked(api.getIncident).mockResolvedValue(detail({
        source,
        content: {
          Source: "intel:slo", PatternID, PatternTemplate: "", Verdict: "spike", Frequency: 1, Baseline: 0, Logs: "",
          AlertName: "Too many failed requests on checkout",
          Summary: "31% of requests failed in the last hour, and 31% in the last 5 minutes. The target is 99%.",
        },
      }));
      renderDetail();
      expect((await screen.findByRole("link", { name })).getAttribute("href")).toBe(href);
      for (const text of ["Agent context", "Verdict", "Baseline", "Pattern", "Template", "Sample log", "AI"]) expect(screen.queryByText(text)).toBeNull();
      expect(screen.queryAllByRole("link").some((item) => item.getAttribute("href")?.startsWith("/agent/logs/"))).toBe(false);
      const shown = [...document.querySelectorAll("body *")].filter((el) => !el.children.length && !el.closest("pre")).map((el) => `${el.textContent} ${el.getAttribute("title") ?? ""}`).join(" ");
      expect(shown).not.toContain("\u001f");
      expect(shown).not.toMatch(/error_rate|latency_p99|intel:|[·•∙]/);
      expect(screen.getByText("via SLO alert")).toBeTruthy();
      cleanup();
    }
  });

  it.each(["loki-prod", "prometheus", "tempo"])("keeps the pattern fields of a detection from %s", async (source) => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({ source, content: { Source: source, PatternID: "real-log-pattern-123", Verdict: "spike", Frequency: 40, Baseline: 2 } }));
    renderDetail();
    expect((await screen.findByRole("link", { name: "real-log-pat…" })).getAttribute("href")).toBe("/agent/logs/real-log-pattern-123");
    for (const text of ["Agent context", "Verdict", "Baseline", "Sample log", `via ${source}`]) expect(screen.getByText(text)).toBeTruthy();
    expect(screen.queryByRole("link", { name: "See this cluster's findings" })).toBeNull();
  });

  it.each([[0, null], [undefined, null], [0.82, "82%"]])("shows the confidence %s only when there is one", async (Confidence, shown) => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({ content: { Summary: "Errors rose.", Confidence, ServiceName: "checkout" } }));
    renderDetail();
    await screen.findByText("Errors rose.");
    expect(screen.queryByText(/^Confidence/)?.textContent ?? null).toBe(shown && `Confidence ${shown}`);
    cleanup();
    render(<MemoryRouter><AnalysisCard title="Analysis" rec={{ id: "a-12345678", status: "ok", incident_id: "i", requested_at: "2026-12-24T09:12:00Z", finding: { Confidence, root_cause_hypotheses: [{ hypothesis: "A bad deploy", confidence: Confidence }] } } as unknown as AnalysisRecord} /></MemoryRouter>);
    expect(screen.queryByText(/confident$/)?.textContent ?? null).toBe(shown && `${shown} confident`);
    expect(screen.queryByText(/^\d+%$/)?.textContent ?? null).toBe(shown);
  });

  it("lists an analysis's log patterns without a learning finding's key", async () => {
    render(<MemoryRouter><AnalysisCard title="Analysis" rec={{ id: "a-12345678", status: "ok", incident_id: "i", requested_at: "2026-12-24T09:12:00Z", finding: { related_pattern_ids: [findingKey, "sha256:0a1b2c", "real-log-pattern-123"] } } as unknown as AnalysisRecord} /></MemoryRouter>);
    expect(screen.getAllByRole("link").map((item) => item.getAttribute("href"))).toEqual(["/agent/logs/real-log-pattern-123"]);
  });

  it("preserves real log-agent pattern navigation", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({
      content: { PatternID: "real-log-pattern-123" },
    }));
    renderDetail();
    expect((await screen.findByRole("link", { name: "real-log-pat…" })).getAttribute("href")).toBe("/agent/logs/real-log-pattern-123");
  });

  it("shows partial errors in Timeline and Notified while successful channels are sent", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({
      notify_status: "partial", channels_notified: ["email", "lark"],
      notify_error: "msteams: MS Teams API returned 500 status code",
    }));
    renderDetail();
    expect(await screen.findByText("Microsoft Teams: The channel's service had a problem. Try again later.")).toBeTruthy();
    const notified = screen.getByText("Notified", { selector: ".card-title" }).closest<HTMLElement>(".card")!;
    expect(within(notified).getAllByText("sent").length).toBe(2);
    expect(within(notified).getByText("Microsoft Teams")).toBeTruthy();
    expect(within(notified).getByText("failed")).toBeTruthy();
    expect(within(notified).getByText("The channel's service had a problem. Try again later.")).toBeTruthy();
    expect(within(notified).queryByText("partial")).toBeNull();
    expect(screen.getByText("Partial delivery")).toBeTruthy();
  });

  it("shows a channel's note as plain information beside its result", async () => {
    const note = "Sent as a short version, because the message template could not show this alert. <b>x</b>";
    vi.mocked(api.getIncident).mockResolvedValue(detail({ notify_status: "sent", channels_notified: ["lark"], notify_notes: { lark: note } }));
    renderDetail();
    const text = await screen.findByText(note);
    const row = text.closest("li")!;
    expect(within(row).getByText("Lark")).toBeTruthy();
    expect(within(row).getByText("sent")).toBeTruthy();
    expect(row.querySelector("b")).toBeNull();
    expect(row.querySelector('[class*="sev-critical"]')).toBeNull();
    expect(screen.queryByText("Notify failed")).toBeNull();
  });

  it("says that a missing incident may still wait to be saved", async () => {
    vi.mocked(api.getIncident).mockRejectedValue(new ApiError(404, "incident not found"));
    renderDetail();
    expect(await screen.findByText(/it still waits to be saved/)).toBeTruthy();
  });

  it("lists a failed channel with its reason instead of saying none was enabled", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({
      notify_status: "failed",
      notify_error: "slack: failed to post standard message: invalid_auth",
    }));
    renderDetail();
    const title = await screen.findByText("Notified", { selector: ".card-title" });
    const notified = title.closest<HTMLElement>(".card")!;
    expect(within(notified).getByText("Slack")).toBeTruthy();
    expect(within(notified).getByText("failed")).toBeTruthy();
    expect(within(notified).getByText("The channel refused the token. Check the token in Alert channels.")).toBeTruthy();
    expect(within(notified).queryByText(/None enabled/)).toBeNull();
  });

  it("lists enabled channels that did not succeed as failed, each with its reason", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({
      notify_status: "partial",
      channels_enabled: ["slack", "email", "telegram"],
      channels_notified: ["email"],
      notify_error: "slack: invalid_auth",
    }));
    renderDetail();
    const title = await screen.findByText("Notified", { selector: ".card-title" });
    const notified = title.closest<HTMLElement>(".card")!;
    expect(within(notified).getByText("Email")).toBeTruthy();
    expect(within(notified).getByText("Telegram")).toBeTruthy();
    expect(within(notified).getAllByText("failed").length).toBe(2);
    expect(within(notified).getByText("The channel refused the token. Check the token in Alert channels.")).toBeTruthy();
  });

  it("says nothing was sent when no channel was enabled", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({ notify_status: "none" }));
    renderDetail();
    const title = await screen.findByText("Notified", { selector: ".card-title" });
    const notified = title.closest<HTMLElement>(".card")!;
    expect(within(notified).getByText("No alert channel was on at the time, so nothing was sent. Turn one on to get the next alerts.")).toBeTruthy();
    expect(screen.getByText("nothing sent")).toBeTruthy();
    expect(screen.queryByText("none", { exact: true })).toBeNull();
  });

  it("does not claim a delivery when the status is sent but no channel received it", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({ notify_status: "sent" }));
    renderDetail();
    const title = await screen.findByText("Notified", { selector: ".card-title" });
    const notified = title.closest<HTMLElement>(".card")!;
    expect(within(notified).getByText("No alert channel was on at the time, so nothing was sent. Turn one on to get the next alerts.")).toBeTruthy();
    expect(screen.getByText("nothing sent")).toBeTruthy();
    expect(screen.queryByText("sent", { exact: true })).toBeNull();
  });

  it("still renders the Run analysis action after the extraction", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail());
    renderDetail();

    // The shared RunAnalysisButton renders its accessible label; the detail
    // page mounts it in the sticky header (and mobile footer), so at least one
    // is present once the incident loads.
    const buttons = await screen.findAllByRole("button", {
      name: "Run AI analysis",
    });
    expect(buttons.length).toBeGreaterThanOrEqual(1);
  });

  it("shows cumulative episode count and last seen", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({
      detection_episode_id: "episode-1",
      occurrence_count: 500,
      detection_last_seen: new Date().toISOString(),
    }));
    renderDetail();
    expect(await screen.findByText("500")).toBeTruthy();
    expect(screen.getByText("Last seen")).toBeTruthy();
  });

  it("shows a failed escalation with its error instead of not triggered", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({
      oncall_triggered: false,
      oncall_error: "PagerDuty API returned non-success status: 400",
    }));
    renderDetail();
    const title = await screen.findByText("On-call", { selector: ".card-title" });
    const card = title.closest<HTMLElement>(".card")!;
    expect(within(card).getByText("Not paged")).toBeTruthy();
    expect(within(card).getByText("Nobody was paged, because PagerDuty refused the request. Check its routing key in config.yaml, then restart Versus.")).toBeTruthy();
    expect(within(card).queryByText("On-call was not started for this incident.")).toBeNull();
  });

  it("reads not triggered when escalation was never attempted", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail());
    renderDetail();
    const title = await screen.findByText("On-call", { selector: ".card-title" });
    const card = title.closest<HTMLElement>(".card")!;
    expect(within(card).getByText("On-call was not started for this incident.")).toBeTruthy();
  });

  it("uses the server-reported severity the list shows", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({
      severity: "critical",
      content: { Trigger: { Dimensions: [{ name: "Env", value: "prod" }] } },
    }));
    renderDetail();
    expect(await screen.findByText("CRITICAL")).toBeTruthy();
  });

  it("prefers cumulative typed severity over stale content", async () => {
    vi.mocked(api.getIncident).mockResolvedValue(detail({
      highest_observed_severity: "critical",
      highest_notified_severity: "critical",
      content: { Severity: "low" },
    }));
    renderDetail();
    expect(await screen.findByText("CRITICAL")).toBeTruthy();
  });
});
