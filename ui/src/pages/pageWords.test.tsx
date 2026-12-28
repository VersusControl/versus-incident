// @vitest-environment jsdom
import type { ReactElement } from "react";
import ts from "typescript";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ToastProvider } from "@/components/Toast";
import { api } from "@/lib/api";
import { machineWords } from "@/lib/machineWords";
import { KubernetesClusterContext, kubernetesKey } from "@/lib/useKubernetesCluster";
import { AgentConfigSection } from "./AgentConfigPage";
import { AgentToolsPage } from "./AgentToolsPage";
import { DecisionsPage } from "./DecisionsPage";
import { IncidentsConfigSection } from "./IncidentsConfigPage";
import { IncidentsPage } from "./IncidentsPage";
import { KubernetesAgentTab } from "./KubernetesAgentTab";
import { PatternsPage } from "./PatternsPage";
import { RunbooksPage } from "./RunbooksPage";
import { ServicesPage } from "./ServicesPage";

const sources = import.meta.glob(["../**/*.{ts,tsx}", "!../**/*.test.{ts,tsx}"], { query: "?raw", import: "default", eager: true }) as Record<string, string>;

/** The props whose text a person reads or hears. */
const shownProps = new Set(["title", "label", "hint", "help", "text", "example", "description", "message", "subtitle", "context", "placeholder", "alt", "detail", "heading", "confirmLabel", "ariaLabel", "aria-label", "stateLabel"]);

/** Names a person sets or copies exactly as written, here and in the other tool. */
const copied = new Set(["VERSUS_ENTERPRISE_SECRET_KEY", "open_id", "union_id"]);

/** Every text written in a component, without what is inside a code or pre element. */
function writtenText(path: string, source: string): string[] {
  const texts: string[] = [];
  const file = ts.createSourceFile(path, source, ts.ScriptTarget.Latest, true, path.endsWith("x") ? ts.ScriptKind.TSX : ts.ScriptKind.TS);
  const literals = (node: ts.Node) => {
    if (ts.isStringLiteralLike(node) || ts.isTemplateHead(node) || ts.isTemplateMiddleOrTemplateTail(node)) texts.push(node.text);
    // An index, a call's arguments and a comparison are code, not text.
    if (ts.isElementAccessExpression(node) || ts.isCallExpression(node) || ts.isBinaryExpression(node) && /^(?:[!=]==?|in)$/.test(node.operatorToken.getText())) return;
    if (ts.isConditionalExpression(node)) { literals(node.whenTrue); literals(node.whenFalse); return; }
    if (ts.isJsxElement(node) || ts.isJsxSelfClosingElement(node) || ts.isJsxFragment(node)) return;
    ts.forEachChild(node, literals);
  };
  const visit = (node: ts.Node) => {
    if (ts.isJsxElement(node) && /^(?:code|pre)$/.test(node.openingElement.tagName.getText())) return;
    if (ts.isJsxText(node)) texts.push(node.text);
    if (ts.isJsxExpression(node) && !ts.isJsxAttribute(node.parent) && node.expression) literals(node.expression);
    const name = ts.isJsxAttribute(node) || ts.isPropertyAssignment(node) ? node.name.getText().replace(/"/g, "") : "";
    if (shownProps.has(name)) literals((node as ts.JsxAttribute | ts.PropertyAssignment).initializer ?? node);
    ts.forEachChild(node, visit);
  };
  visit(file);
  return texts;
}

describe("text written in the UI", () => {
  it("reads the text of a component but not its code samples", () => {
    const text = writtenText("a.tsx", 'const a = <p title="logs.streams">Hi {on ? "join_truncated" : `x ${n} off_now`}{t["skip_me"]}<code>keep.this_key</code></p>;');
    expect(text.flatMap(machineWords)).toEqual(expect.arrayContaining(["logs.streams", "join_truncated", "off_now"]));
    expect(text.join(" ")).not.toMatch(/skip_me|keep\.this_key/);
  });

  it("holds no setting key, code or dot separator, and nothing the product lacks", () => {
    const files = Object.entries(sources);
    expect(files.length).toBeGreaterThan(200);
    const found = files.flatMap(([path, source]) => writtenText(path, source).flatMap((text) => [
      ...machineWords(text).filter((word) => !copied.has(word)),
      ...text.match(/coming soon|not implemented|in development|not supported yet/gi) ?? [],
    ].map((word) => `${path}: ${word}`)));
    expect(found.join("\n")).toBe("");
  }, 60_000);
});

const AT = "2026-11-01T10:00:00Z";
const counts = { ai_detect: 1, webhook: 1, total: 2 };

// Each answer carries the codes the real server sends, so a page that showed
// one as it came would fail.
const answers: Record<string, unknown> = {
  "/api/admin/incidents": { incidents: [{ id: "inc-12345678", title: "Checkout failures", source: "agent:logs", origin: "ai_detect", service: "checkout", resolved: false, created_at: AT, channels_notified: [], notify_status: "send_blocked", notify_error: "", content: {} }], counts: { ...counts, by_status: { open: counts, acked: counts, resolved: counts, all: counts } }, count_window: "7d", total: 1, next_offset: null },
  "/api/admin/incidents/counts": { ...counts, count_window: "7d", by_status: { open: counts, acked: counts, resolved: counts, all: counts } },
  "/api/admin/config/agent": {
    enable: true, mode: "shadow", poll_interval: "30s", lookback: "5m", batch_max: 1000, signal_max_bytes: 8192, new_service_grace: "", sources_path: "",
    redaction: { enable: true, redact_ips: true, extra_pattern_count: 0 }, sources: [{ name: "logs", type: "file", enable: true, details: { index_pattern: "app-*", max_lines: 10 } }],
    ai: { enable: true, model: "", api_key: "set", temperature: 0, max_tokens: 10, max_calls_per_hour: 5, cache_ttl: "1h" },
    catalog: { persist_interval: "1m", auto_promote_after: 100, spike_multiplier: 5, spike_min_frequency: 10, spike_min_baseline_count: 20 },
    miner: { similarity_threshold: 0.4, tree_depth: 4, max_children: 100 }, regex: { default_pattern: "", rules: [] }, service_patterns: [],
  },
  "/api/admin/agent/toolsets": [{ id: "kubernetes", section: "connector", display_name: "Kubernetes", description: "Inspect Kubernetes.", icon_key: "kubernetes", docs_url: "", visibility: "always", state: "needs_capability", reason: "connector_not_ready", action: "", action_label: "", enabled: true, child_count: 9, requirement: { kind: "integration", integration: "kubernetes" } }],
  "/api/agent/services": { services: { checkout: { first_seen: AT, manual: false, in_grace: true, grace_seconds_remaining: 60 }, _unknown: { first_seen: AT, manual: false, in_grace: false } }, total: 2, next_offset: null },
  "/api/agent/service-overrides": { overrides: [] },
  "/api/agent/patterns": { patterns: [], total: 0, next_offset: null },
  "/api/agent/detect": { events: [{ id: "d-1", at: AT, pattern_id: "pat-1", template: "login failed", service: "checkout", source: "file", verdict: "spike", outcome: "held_by_policy", frequency: 3, baseline: 1 }] },
  "/api/agent/detect/stats": { events: 1, outcome_held_by_policy: 1 },
  "/api/agent/shadow/stats": { events: 0, total_signals: 0, total_occurrences: 0, verdict_spike: 0, verdict_unknown: 0 },
  "/api/agent/runbooks": { runbooks: [{ id: "database", title: "Database", services: [], tags: [], has_vector: false }], embeddings: false },
};

function serve(status?: { code: number; body: unknown }) {
  vi.stubGlobal("fetch", vi.fn(async (input: string) => {
    const path = new URL(input, "http://versus.test").pathname;
    const json = (body: unknown, code = 200) => new Response(JSON.stringify(body), { status: code, headers: { "Content-Type": "application/json" } });
    if (status) return json(status.body, status.code);
    return path in answers ? json(answers[path]) : json({ error: "not_found" }, 404);
  }));
}

function show(element: ReactElement) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  const cluster = { client: api, cluster: "east", multiple: true, clusters: [], key: (...parts: unknown[]) => kubernetesKey("east", ...parts as Parameters<typeof kubernetesKey>[1][]) };
  render(<QueryClientProvider client={client}><KubernetesClusterContext.Provider value={cluster}><ToastProvider>
    <MemoryRouter initialEntries={["/page"]}><Routes><Route path="/page" element={element} /></Routes></MemoryRouter>
  </ToastProvider></KubernetesClusterContext.Provider></QueryClientProvider>);
  return client;
}

/** The page's visible text and every tooltip and accessible name, one line each, without code samples. */
function shownText(): string {
  const copy = document.body.cloneNode(true) as HTMLElement;
  copy.querySelectorAll("code, pre, style, script").forEach((node) => node.remove());
  const lines: string[] = [];
  const walk = document.createTreeWalker(copy, NodeFilter.SHOW_TEXT);
  while (walk.nextNode()) lines.push(walk.currentNode.textContent ?? "");
  copy.querySelectorAll("[title], [aria-label], [placeholder]").forEach((node) => ["title", "aria-label", "placeholder"].forEach((name) => lines.push(node.getAttribute(name) ?? "")));
  return lines.join("\n");
}

const pages: Array<[string, ReactElement, string | RegExp]> = [
  ["Incidents", <IncidentsPage />, "Checkout failures"],
  ["Services", <ServicesPage />, "checkout"],
  ["Log patterns", <PatternsPage />, /No patterns learned yet/],
  ["Decisions", <DecisionsPage />, /^Other result$/],
  ["Tools", <AgentToolsPage />, "Kubernetes"],
  ["Runbooks", <RunbooksPage />, "Database"],
  ["Agent settings", <AgentConfigSection part="runtime" />, "Reads every"],
  ["Data sources", <AgentConfigSection part="sources" />, "Index pattern"],
  ["Learning settings", <AgentConfigSection part="patterns" />, "Pattern grouping"],
];

describe("text shown on the main pages", () => {
  afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });

  it.each(pages)("%s shows no code the server sent", async (_, element, ready) => {
    serve();
    show(element);
    expect((await screen.findAllByText(ready)).length).toBeGreaterThan(0);
    expect(machineWords(shownText())).toEqual([]);
  });

  it("leaves a data source without details empty", async () => {
    const config = answers["/api/admin/config/agent"] as object;
    serve();
    answers["/api/admin/config/agent"] = { ...config, sources: [{ name: "main-loki", type: "loki", enable: true }] };
    try {
      show(<AgentConfigSection part="sources" />);
      expect(await screen.findByText("main-loki")).toBeTruthy();
      expect(shownText()).not.toContain("No details");
    } finally {
      answers["/api/admin/config/agent"] = config;
    }
  });

  it("says what a refused read means, for a code and for no reason at all", async () => {
    for (const body of [{ error: "storage_unavailable" }, { error: { code: "queue_full" } }, "upstream error"]) {
      serve({ code: 503, body });
      const client = show(<><ServicesPage /><IncidentsConfigSection part="server" /><KubernetesAgentTab /></>);
      await waitFor(() => { expect(screen.getAllByRole("alert").length).toBeGreaterThan(1); expect(client.isFetching()).toBe(0); });
      expect(machineWords(shownText())).toEqual([]);
      cleanup();
    }
  });
});
