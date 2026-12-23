import { expect, test, type Locator, type Page, type Route } from "@playwright/test";
import { openApp } from "./helpers";
import { capturePath } from "./support/capture";
import { AXE_MISSING, axeScript, seriousAxeFindings } from "./support/axe";
import type { KubernetesAgentSettings, KubernetesLearningFinding, KubernetesLearningLane, KubernetesLearningStatus, KubernetesLearningWorkload } from "../../src/lib/api";

// The Agent tab's learning card, findings table and panel, workload lookup,
// traces toggle and save bar, driven like a user against route-intercepted
// answers. Fixture evidence only: the shapes follow the server contract, the
// numbers are synthetic.

const viewports = [{ name: "desktop", width: 1440, height: 900 }, { name: "mobile", width: 390, height: 844 }] as const;
const themes = ["dark", "light"] as const;
const dotSeparator = /[·•∙]| \. /;
const updateTime = /Updated|Last update/i;
const surface = "kubernetes-agent-learning";

type Reply = { status?: number; json: unknown } | "hold";

interface Fixture {
  settings: KubernetesAgentSettings;
  status: () => Reply;
  findings: (state: string, cursor: string | null) => Reply;
  workload: (namespace: string, workload: string) => Reply;
  save: () => Reply;
  /** The settings read; answers with `settings` when absent. */
  read?: () => Reply;
  writes: Array<{ path: string; body: unknown }>;
  release: () => void;
}

const switchNames = ["Logs learning", "Events learning", "Metrics learning", "Traces learning"];

const minutesAgo = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();
const hoursAhead = (hours: number) => new Date(Date.now() + hours * 3_600_000).toISOString();

function baseSettings(overrides: Partial<KubernetesAgentSettings["detected"]> = {}, traces = false): KubernetesAgentSettings {
  const fields = { namespace: "namespace", pod: "pod", container: "container" };
  return {
    learning: { logs: true, events: true, metrics: true, traces, scope: { include: [], exclude: ["kube-system"] } },
    break_logs: { linked_source: "", fields: { loki: fields, elasticsearch: fields, cloudwatchlogs: fields, graylog: fields, splunk: fields, signoz: fields } },
    sources: [],
    detected: {
      metrics_server: true, workloads: 331, namespaces: 24, traces: { kind: "tempo", namespace: "monitoring" },
      trace_detection: { state: "store_found", trace_store_found: true, matches: [{ kind: "tempo", namespace: "monitoring", object_kind: "Service", object: "tempo", matched_on: "app.kubernetes.io/name", store: true }, { kind: "otel-collector", namespace: "observability", object_kind: "DaemonSet", object: "otel-collector", matched_on: "app.kubernetes.io/component", store: false }], checked: ["Service", "Deployment"], searched_for: ["tempo", "jaeger", "otel-collector"] },
      trace_toggle: { state: "enabled", reason: "trace_store_found", message: "tracing backend tempo found in monitoring" },
      metrics_toggle: { state: "enabled", reason: "served", message: "metrics-server found" },
      ...overrides,
    },
    can_write: true, linked_source_missing: false,
  };
}

const notServed = { state: "disabled", reason: "not_served", message: "metrics-server not found in this cluster" } as const;

const running = (): KubernetesLearningStatus => ({
  state: "running", reason: "", workers: 1, observed_at: minutesAgo(0),
  clusters: [{ cluster: "east", owner: "versus-learning-worker-7c9f6-2xkq8", stale: false, updated_at: minutesAgo(0.5), first_grace_ends_at: hoursAhead(15), findings_today: { total: 7, shadow: 6, notified: 1 }, lanes: [
    { lane: "logs", state: "learning", reason: "24 at a time: stream budget 32, 8 kept for comparisons", paused: false, learned: 24, target: 310 },
    { lane: "events", state: "learning", reason: "", paused: false, learned: null, target: null },
    { lane: "metrics", state: "learning", reason: "metrics-server not answering since 17:52 UTC", paused: true, learned: 301, target: 310 },
  ] }],
  warnings: [{ lane: "metrics", text: "metrics-server not answering since 17:52 UTC" }, { lane: "logs", text: "log source not answering" }, { lane: "", text: "workers have different settings" }],
  effective_settings: { first_grace: { value: "24h", source: "default" } },
});

const fluentBit = (): KubernetesLearningFinding => ({
  cluster: "east", key: "sibling/pod/logging/fluent-bit-hs4cf/cpu", state: "open", layer: "sibling", subject_kind: "pod", subject: "logging/fluent-bit-hs4cf", workload: "logging/fluent-bit",
  verdict: "CPU busy Pod compared with the other fluent-bit Pods", delivery: "shadow", end_reason: "", incident_id: "", first_seen: minutesAgo(11), last_seen: minutesAgo(2), repeats: 5,
  values: [{ name: "cpu", unit: "m", value: 217, against: 10.9, against_what: "median of the other Pods", ratio: 19.9 }],
  churn: "", shadow_reason: "layer_in_shadow",
});
const paymentRollout = (): KubernetesLearningFinding => ({
  cluster: "east", key: "version/rollout/payments/payment-service-7f9c8d6b5", state: "open", layer: "version", subject_kind: "rollout", subject: "payments/payment-service-7f9c8d6b5", workload: "payments/payment-service",
  verdict: "Rollout stalled: progress deadline exceeded; 1 new Pod not scheduled (Unschedulable); new Pods not Ready since 17:29 UTC", delivery: "shadow", end_reason: "", incident_id: "",
  first_seen: minutesAgo(34), last_seen: minutesAgo(2), repeats: 20, churn: "", shadow_reason: "first_grace",
  values: [{ name: "new_pods_ready", unit: "pods", value: 0, against: null, against_what: "", ratio: null }, { name: "new_pods_wanted", unit: "pods", value: 1, against: null, against_what: "", ratio: null }, { name: "new_pods_not_scheduled", unit: "pods", value: 1, against: null, against_what: "", ratio: null }],
});
const checkoutCpu = (): KubernetesLearningFinding => ({
  cluster: "east", key: "baseline/workload/checkout/checkout-api/cpu", state: "open", layer: "baseline", subject_kind: "workload", subject: "checkout/checkout-api", workload: "checkout/checkout-api",
  verdict: "CPU above its usual level", delivery: "notified", end_reason: "", incident_id: "inc-4821", first_seen: minutesAgo(41), last_seen: minutesAgo(2), repeats: 8, churn: "", shadow_reason: "",
  values: [{ name: "cpu", unit: "cores", value: 0.42, against: 0.11, against_what: "usual", ratio: 3.8 }],
});

// A StatefulSet has no wanted count for its new Pods: the panel shows Wanted Unknown.
const postgresRollout = (): KubernetesLearningFinding => ({
  cluster: "east", key: "version/rollout/data/postgres-6c8d9f7b4", state: "open", layer: "version", subject_kind: "rollout", subject: "data/postgres-6c8d9f7b4", workload: "data/postgres",
  verdict: "Rollout stalled: 1 new Pod not scheduled (Unschedulable); new Pods not Ready since 17:41 UTC", delivery: "shadow", end_reason: "", incident_id: "",
  first_seen: minutesAgo(22), last_seen: minutesAgo(1), repeats: 12, churn: "", shadow_reason: "first_grace",
  values: [{ name: "new_pods_ready", unit: "pods", value: 0, against: null, against_what: "", ratio: null }, { name: "new_pods_not_scheduled", unit: "pods", value: 1, against: null, against_what: "", ratio: null }],
});
const endedMemory = (): KubernetesLearningFinding => ({
  cluster: "east", key: "baseline/workload/search/search-indexer/memory", state: "ended", layer: "baseline", subject_kind: "workload", subject: "search/search-indexer", workload: "search/search-indexer",
  verdict: "Memory above its usual level", delivery: "shadow", end_reason: "back to its usual level", incident_id: "", first_seen: minutesAgo(190), last_seen: minutesAgo(130), repeats: 14, churn: "", shadow_reason: "first_grace",
  values: [{ name: "memory", unit: "MiB", value: 1840, against: 760, against_what: "usual", ratio: 2.4 }],
});
const endedRestarts = (): KubernetesLearningFinding => ({
  cluster: "east", key: "sibling/pod/orders/orders-worker-5d7c9-x2b8k/restarts", state: "ended", layer: "sibling", subject_kind: "pod", subject: "orders/orders-worker-5d7c9-x2b8k", workload: "orders/orders-worker",
  verdict: "Restarting more than the other orders-worker Pods", delivery: "notified", end_reason: "Pod deleted", incident_id: "inc-4790", first_seen: minutesAgo(300), last_seen: minutesAgo(250), repeats: 3, churn: "", shadow_reason: "",
  values: [{ name: "restarts", unit: "", value: 6, against: 0, against_what: "median of the other Pods", ratio: null }],
});

const paymentsWorkload = (namespace: string, workload: string): KubernetesLearningWorkload => ({
  cluster: "east", namespace, workload, state: "known", open_findings: 1, updated_at: minutesAgo(1),
  layer_states: [{ layer: "baseline", state: "learning", reason: "" }, { layer: "sibling", state: "too_few_replicas", reason: "One replica: nothing to compare with" }, { layer: "version", state: "watching_rollout", reason: "" }],
});

async function install(page: Page, fixture: Fixture) {
  const held: Array<() => void> = [];
  fixture.release = () => { for (const go of held.splice(0)) go(); };
  const sync = { state: "ready", age_s: 0, partial: false };
  await page.route("**/api/**", async (route: Route) => {
    const request = route.request();
    const url = new URL(request.url());
    const path = url.pathname;
    const send = async (reply: Reply) => {
      if (reply === "hold") { await new Promise<void>((go) => held.push(go)); return route.fulfill({ status: 503, json: { error: "unavailable" } }).catch(() => undefined); }
      return route.fulfill({ status: reply.status ?? 200, json: reply.json });
    };
    if (request.method() !== "GET") fixture.writes.push({ path, body: request.postDataJSON() });
    if (path === "/api/admin/kubernetes/learning/status") return send(fixture.status());
    if (path === "/api/admin/kubernetes/learning/findings") return send(fixture.findings(url.searchParams.get("state") ?? "", url.searchParams.get("cursor")));
    if (path === "/api/admin/kubernetes/learning/workloads") return send(fixture.workload(url.searchParams.get("namespace") ?? "", url.searchParams.get("workload") ?? ""));
    if (path === "/api/admin/kubernetes/agent-settings" && request.method() === "PUT") return send(fixture.save());
    if (path === "/api/admin/kubernetes/agent-settings") return send(fixture.read?.() ?? { json: fixture.settings });
    if (path === "/api/admin/config/agent") return route.fulfill({ json: { enable: false, mode: "detect", ai: { enable: false }, sources: [] } });
    if (path.includes("/deployment") || path.includes("/sso/")) return route.fulfill({ status: 403, json: { error: "Community" } });
    if (path === "/api/admin/kubernetes/clusters") return route.fulfill({ json: { multiple: false, clusters: [] } });
    if (path === "/api/admin/kubernetes/sync") return route.fulfill({ json: { ...sync, first_ready_at: minutesAgo(600), kinds: {}, total_kinds: 1, ready_kinds: 1, failing_kinds: 0, pending_kinds: 0, truncated: false } });
    if (path === "/api/admin/kubernetes/overview") return route.fulfill({ json: { connector: "kubernetes", cluster_id: "east", observed_at: minutesAgo(0), nodes: 6, ready_nodes: 6, pods: 120, running_pods: 118, namespaces: 24, active_namespaces: 20, workloads: 331, warnings: 0, truncated: false, sync } });
    if (path === "/api/admin/kubernetes/issues") return route.fulfill({ json: { items: [], broken: { total: 0, by_severity: {} }, totals: {}, truncated: false, sync } });
    if (path === "/api/admin/kubernetes/stream") return route.fulfill({ contentType: "text/event-stream", body: "event: heartbeat\ndata: {}\n\n" });
    if (path === "/api/admin/kubernetes/issue-alerts") return route.fulfill({ json: { enabled: false, level: "critical", available: false, can_write: false, reason: "read_only" } });
    if (path.startsWith("/api/admin/kubernetes/")) return route.fulfill({ json: { items: [], nodes: [], edges: [], omitted: {}, truncated: false, available: false, gaps: [], sync } });
    return route.fulfill({ json: { items: [], incidents: [], total: 0, by_origin: {}, enable: false } });
  });
}

function fixtureWith(partial: Partial<Fixture> = {}): Fixture {
  const fixture: Fixture = {
    settings: baseSettings(),
    status: () => ({ json: running() }),
    findings: (state) => ({ json: { items: state === "open" ? [fluentBit(), paymentRollout(), checkoutCpu()] : [], next_cursor: null } }),
    workload: (namespace, workload) => ({ json: paymentsWorkload(namespace, workload) }),
    save: () => ({ json: fixture.settings }),
    writes: [],
    release: () => undefined,
    ...partial,
  };
  return fixture;
}

async function open(page: Page, viewport: (typeof viewports)[number], theme: (typeof themes)[number], fixture: Fixture) {
  await page.setViewportSize({ width: viewport.width, height: viewport.height });
  await page.emulateMedia({ colorScheme: theme });
  await page.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
  await install(page, fixture);
  await page.goto("/agent/kubernetes?view=agent");
  const agent = page.getByRole("region", { name: "Kubernetes Agent", exact: true });
  await expect(agent).toBeVisible();
  return agent;
}

/** Opens the cluster settings from the gear at the end of the tab bar. */
async function openSettings(page: Page) {
  await page.getByRole("tab", { name: "Cluster settings" }).click();
  const settings = page.getByRole("region", { name: "Cluster settings", exact: true });
  await expect(settings).toBeVisible();
  await expect(page).toHaveURL(/[?&]view=settings(&|$)/);
  return settings;
}

/** No page-level horizontal scroll, no dot separators, no update time, the right theme. */
async function layoutChecks(page: Page, region: Locator, theme: string) {
  expect.soft(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), "no horizontal page overflow").toBe(true);
  const text = await region.innerText();
  expect.soft(text, "no dot separators in the rendered text").not.toMatch(dotSeparator);
  expect.soft(text, "no update time on the tab").not.toMatch(updateTime);
  expect.soft(text, "no ellipsis").not.toContain("…");
  expect(await page.locator("html").getAttribute("data-theme")).toBe(theme === "light" ? "light" : null);
  // Text that is cut by its own box (clipped, not wrapped). The verdict cell
  // fades on purpose and shows its full text on hover and focus.
  const clipped = await region.evaluate((root) => [...root.querySelectorAll<HTMLElement>("p, li, dd, td, th, span, code, button, label, summary")]
    .filter((el) => !el.closest("[data-verdict]") && !el.classList.contains("sr-only") && el.offsetParent !== null && el.scrollWidth > el.clientWidth + 1 && getComputedStyle(el).overflowX !== "visible")
    .map((el) => (el.textContent ?? "").slice(0, 60)));
  expect.soft(clipped, "no clipped text").toEqual([]);
}

async function shot(page: Page, target: Locator | null, viewport: string, theme: string, state: string) {
  const file = capturePath(surface, viewport, theme, state);
  if (target) await target.screenshot({ path: file, animations: "disabled" });
  else await page.screenshot({ path: file, fullPage: true, animations: "disabled" });
}

/** True when the floating full-verdict box lies wholly inside the window. */
async function verdictFullInWindow(page: Page) {
  return page.locator("[data-verdict-full]").evaluate((el) => {
    const r = el.getBoundingClientRect();
    return r.top >= 0 && r.left >= 0 && r.bottom <= window.innerHeight && r.right <= window.innerWidth;
  });
}

async function axe(page: Page, scope: string) {
  if (!axeScript()) { test.info().annotations.push({ type: "skip", description: AXE_MISSING }); return; }
  const findings = await seriousAxeFindings(page, scope);
  await test.info().attach(`axe-${scope}`, { body: JSON.stringify(findings, null, 2), contentType: "application/json" });
  expect.soft(findings, `serious or critical axe findings in ${scope}`).toEqual([]);
}

/** Grows the viewport to the content height, because the page body scrolls inside <main>. */
async function fitViewportToContent(page: Page, width: number) {
  const height = await page.evaluate(() => {
    const main = document.querySelector("main");
    const extra = main ? main.scrollHeight - main.clientHeight : 0;
    return Math.max(900, Math.ceil(document.documentElement.clientHeight + Math.max(0, extra)));
  });
  await page.setViewportSize({ width, height });
}

test.describe("Kubernetes agent learning UI", () => {
  test.skip(process.env.E2E_UI_FIXTURES !== "1", "route-intercepted UI fixture only");
  test.use({ deviceScaleFactor: 2 });

  for (const theme of themes) {
    const viewport = viewports[0];
    const tag = `${viewport.name} ${theme}`;

    test(`full page, hover and focus, ended, empty and StatefulSet panel ${tag}`, async ({ page }) => {
      const errors: string[] = [];
      page.on("pageerror", (error) => errors.push(error.message));
      // The fixture answers the edition probes with 403 on purpose; the browser logs those as network errors.
      page.on("console", (message) => { if (message.type() === "error" && !/status of 403/.test(message.text())) errors.push(message.text()); });
      let openItems: KubernetesLearningFinding[] = [fluentBit(), paymentRollout(), checkoutCpu()];
      const fixture = fixtureWith({
        findings: (state) => ({ json: { items: state === "open" ? openItems : state === "ended" ? [endedMemory(), endedRestarts()] : [], next_cursor: null } }),
        workload: (namespace, workload) => ({ json: namespace === "payments" ? paymentsWorkload(namespace, workload)
          : namespace === "data" ? { cluster: "east", namespace, workload, state: "known", open_findings: 1, updated_at: minutesAgo(1), layer_states: [{ layer: "baseline", state: "learned", reason: "" }, { layer: "sibling", state: "not_comparable", reason: "Pods of a StatefulSet hold different data" }, { layer: "version", state: "watching_rollout", reason: "" }] }
            : { cluster: "east", namespace, workload, state: "unknown", layer_states: [{ layer: "baseline", state: "unknown", reason: "" }, { layer: "sibling", state: "unknown", reason: "" }, { layer: "version", state: "unknown", reason: "" }], open_findings: null, updated_at: null } satisfies KubernetesLearningWorkload }),
      });
      const agent = await open(page, viewport, theme, fixture);
      const findings = agent.getByRole("region", { name: "Findings", exact: true });
      const table = findings.getByRole("table", { name: "Open findings" });
      await expect(table.locator("tbody tr")).toHaveCount(3);
      await expect(agent.getByRole("region", { name: "Agent learning", exact: true }).getByText("Running", { exact: true })).toBeVisible();
      // The whole tab, top to bottom.
      await page.mouse.move(0, 0);
      await layoutChecks(page, agent, theme);
      expect.soft(await agent.innerText(), "one Pod is never \"1 Pods\"").not.toMatch(/\b1 Pods\b/);
      await expect(table.getByRole("columnheader", { name: "Layer" })).toHaveCount(0);
      await fitViewportToContent(page, viewport.width);
      await shot(page, null, viewport.name, theme, "full-page");
      await page.setViewportSize({ width: viewport.width, height: viewport.height });

      // Hover shows the full verdict; the cell itself fades, never "…".
      const verdict = table.locator("tbody tr").nth(1).locator("[data-verdict]");
      await verdict.scrollIntoViewIfNeeded();
      expect(await verdict.evaluate((el) => getComputedStyle(el).textOverflow)).not.toBe("ellipsis");
      await verdict.hover();
      await expect(page.locator("[data-verdict-full]")).toHaveText(paymentRollout().verdict);
      await shot(page, findings, viewport.name, theme, "verdict-hover");
      // The full verdict floats outside the card, so a window capture shows it whole.
      expect.soft(await verdictFullInWindow(page), "the hovered full verdict is wholly inside the window").toBe(true);
      await page.screenshot({ path: capturePath(surface, viewport.name, theme, "verdict-hover-window"), animations: "disabled" });
      await page.mouse.move(0, 0);
      await expect(page.locator("[data-verdict-full]")).toHaveCount(0);

      // Keyboard order through the rows: workload, then its verdict, row by row; each stop shows a focus ring.
      await findings.getByRole("tab", { name: "Look up" }).focus();
      const stops: string[] = [];
      for (let index = 0; index < 6; index++) {
        await page.keyboard.press("Tab");
        stops.push(await page.evaluate(() => {
          const el = document.activeElement as HTMLElement;
          const style = getComputedStyle(el);
          const ring = style.outlineStyle !== "none" && parseFloat(style.outlineWidth) > 0;
          return `${el.hasAttribute("data-verdict") ? "verdict" : el.tagName.toLowerCase()}:${(el.textContent ?? "").slice(0, 24)}:${ring ? "ring" : "no-ring"}`;
        }));
      }
      expect(stops).toEqual([
        `button:${fluentBit().subject.slice(0, 24)}:ring`, `verdict:${fluentBit().verdict.slice(0, 24)}:ring`,
        `button:${paymentRollout().subject.slice(0, 24)}:ring`, `verdict:${paymentRollout().verdict.slice(0, 24)}:ring`,
        `button:${checkoutCpu().subject.slice(0, 24)}:ring`, `verdict:${checkoutCpu().verdict.slice(0, 24)}:ring`,
      ]);
      await expect(page.locator("[data-verdict-full]")).toHaveText(checkoutCpu().verdict);
      // The last row's full verdict is not cut by the table's scroll box.
      const lastFull = await page.locator("[data-verdict-full]").evaluate((el) => {
        const box = el.getBoundingClientRect();
        let clip = el.parentElement;
        while (clip && getComputedStyle(clip).overflowY === "visible" && getComputedStyle(clip).overflowX === "visible") clip = clip.parentElement;
        const edge = clip ? clip.getBoundingClientRect().bottom : window.innerHeight;
        return { bottom: box.bottom, clipBottom: edge, clipped: box.bottom > edge + 1 };
      });
      await test.info().attach("last-verdict-box", { body: JSON.stringify(lastFull), contentType: "application/json" });
      await shot(page, findings, viewport.name, theme, "verdict-focus-last-row");
      expect.soft(lastFull.clipped, "the last row's full verdict is not clipped").toBe(false);
      expect.soft(await verdictFullInWindow(page), "the last row's full verdict is wholly inside the window").toBe(true);
      await page.screenshot({ path: capturePath(surface, viewport.name, theme, "verdict-focus-last-row-window"), animations: "disabled" });
      // In a shorter window whose bottom edge is just under the focused last row, the box flips above the cell and stays whole.
      const cellBottom = await page.evaluate(() => (document.activeElement as HTMLElement).getBoundingClientRect().bottom);
      await page.setViewportSize({ width: viewport.width, height: Math.ceil(cellBottom + 12) });
      await expect.poll(() => page.locator("[data-verdict-full]").evaluate((el) => {
        const box = el.getBoundingClientRect(), cell = (document.activeElement as HTMLElement).getBoundingClientRect();
        return box.bottom <= cell.top + 1 && box.top >= 0;
      }), { message: "the full verdict flips above a cell at the window bottom" }).toBe(true);
      expect.soft(await verdictFullInWindow(page), "the flipped full verdict is wholly inside the window").toBe(true);
      await page.screenshot({ path: capturePath(surface, viewport.name, theme, "verdict-last-row-at-window-bottom"), animations: "disabled" });
      await page.setViewportSize({ width: viewport.width, height: viewport.height });
      await page.keyboard.press("Shift+Tab");
      await shot(page, findings, viewport.name, theme, "row-focus");

      // Open the panel from the keyboard: focus lands on close, Tab stays inside, the close button and Escape both close it and focus returns.
      const trigger = table.getByRole("button", { name: paymentRollout().workload });
      await trigger.focus();
      await page.keyboard.press("Enter");
      const panel = page.getByRole("dialog", { name: "Finding details" });
      await expect(panel).toBeVisible();
      // The timeline's Now label reads on one line and stays inside its section.
      const nowBox = await panel.locator("span[aria-hidden]").filter({ hasText: /^Now$/ }).evaluate((el) => {
        const r = el.getBoundingClientRect(), section = el.closest("section")!.getBoundingClientRect();
        return { height: r.height, line: parseFloat(getComputedStyle(el).lineHeight) || 16, right: r.right, sectionRight: section.right };
      });
      await test.info().attach("now-label-box", { body: JSON.stringify(nowBox), contentType: "application/json" });
      expect.soft(nowBox.height, "the Now label stays on one line").toBeLessThanOrEqual(nowBox.line * 1.5);
      // The dashed Now line starts below the label, with a gap.
      const nowGap = await panel.locator("[data-now-line]").evaluate((line) => line.getBoundingClientRect().top - line.closest("div")!.querySelector("[data-now-label]")!.getBoundingClientRect().bottom);
      expect(nowGap, "gap between the Now label and its line").toBeGreaterThanOrEqual(2);
      await expect(panel.locator(":focus")).toHaveCount(1);
      for (let index = 0; index < 8; index++) { await page.keyboard.press("Tab"); await expect(panel.locator(":focus")).toHaveCount(1); }
      const why = panel.getByRole("button", { name: "Why shadow" });
      await why.focus();
      await expect(page.getByRole("tooltip")).toContainText("first grace", { ignoreCase: true });
      await shot(page, null, viewport.name, theme, "panel-rollout-tooltip");
      await panel.getByRole("button", { name: /^Close/ }).click();
      await expect(panel).toHaveCount(0);
      await expect(trigger).toBeFocused();
      await trigger.press("Enter");
      await expect(panel).toBeVisible();
      await page.keyboard.press("Escape");
      await expect(panel).toHaveCount(0);
      await expect(trigger).toBeFocused();

      // A stalled StatefulSet: Ready and Not scheduled counts, Wanted Unknown.
      openItems = [postgresRollout(), ...openItems];
      await page.reload();
      await expect(table.locator("tbody tr")).toHaveCount(4);
      await expect(table.locator("tbody tr").nth(0).getByRole("group", { name: "Values" })).toHaveText(/0\s*Ready\s*Not scheduled 1\s*Wanted Unknown/);
      await table.getByRole("button", { name: postgresRollout().workload }).click();
      await expect(panel).toContainText("Wanted Unknown");
      await expect(panel.getByRole("list", { name: "New Pod not Ready" }).getByRole("listitem")).toHaveText([/New Pod\s*Unschedulable/]);
      await expect(panel.getByRole("list", { name: "Layers" })).toContainText("Not comparable");
      await layoutChecks(page, panel, theme);
      await shot(page, null, viewport.name, theme, "panel-statefulset");
      await page.keyboard.press("Escape");

      // Ended findings, with rows.
      await findings.getByRole("tab", { name: "Ended" }).click();
      const ended = findings.getByRole("table", { name: "Ended findings" });
      await expect(ended.locator("tbody tr")).toHaveCount(2);
      await expect(findings.getByRole("tab", { name: "Ended 2" })).toHaveAttribute("aria-selected", "true");
      await layoutChecks(page, findings, theme);
      await findings.scrollIntoViewIfNeeded();
      await shot(page, findings, viewport.name, theme, "findings-ended");

      // Look up a workload the worker does not know, while the worker runs.
      await findings.getByRole("tab", { name: "Look up" }).click();
      const lookup = findings.getByRole("region", { name: "Workload lookup", exact: true });
      await lookup.getByLabel("Namespace").fill("payments-old");
      await lookup.getByLabel("Workload").fill("ledger");
      await lookup.getByRole("button", { name: "Look up" }).click();
      const result = lookup.getByRole("status", { name: "Workload state" });
      await expect(result).toContainText("Open findings unknown");
      await expect(result.getByText("Unknown", { exact: true })).toHaveCount(4);
      await layoutChecks(page, findings, theme);
      await shot(page, findings, viewport.name, theme, "lookup-unknown");

      // No open findings.
      openItems = [];
      await page.reload();
      await expect(findings.getByText("No open findings", { exact: true })).toBeVisible();
      await expect(findings.getByRole("button", { name: "See ended findings" })).toBeVisible();
      await layoutChecks(page, findings, theme);
      await shot(page, findings, viewport.name, theme, "findings-empty");
      expect(errors).toEqual([]);
    });

    test(`lane switches keyboard order, locked Metrics and Shadow tooltip after the grace ${tag}`, async ({ page }) => {
      let grace: string | null = hoursAhead(15);
      const fixture = fixtureWith({ status: () => ({ json: { ...running(), clusters: [{ ...running().clusters![0], first_grace_ends_at: grace }] } }) });
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      const lanes = learning.getByRole("table", { name: "Learning lanes" });
      await expect(learning.getByText("Running", { exact: true })).toBeVisible();
      // Tab from the first switch to the last control of the lanes table; each switch stop shows a focus ring on its track.
      const switchStops = async () => {
        await lanes.getByRole("switch", { name: switchNames[0] }).focus();
        const stops: string[] = [];
        for (let index = 0; index < 16; index++) {
          const stop = await page.evaluate(() => {
            const el = document.activeElement as HTMLElement;
            if (!el.closest('table[aria-label="Learning lanes"]')) return "outside";
            if (el.getAttribute("role") !== "switch") return "";
            const track = el.nextElementSibling as HTMLElement;
            const style = getComputedStyle(track);
            return `${el.getAttribute("aria-label")}:${style.outlineStyle !== "none" && parseFloat(style.outlineWidth) > 0 ? "ring" : "no-ring"}`;
          });
          if (stop === "outside") break;
          if (stop) stops.push(stop);
          await page.keyboard.press("Tab");
        }
        return stops;
      };
      // The first stop is focused from script, so move off and back with the keyboard to show its ring too.
      await lanes.getByRole("switch", { name: switchNames[0] }).focus();
      await page.keyboard.press("Tab");
      await page.keyboard.press("Shift+Tab");
      await expect(lanes.getByRole("switch", { name: switchNames[0] })).toBeFocused();
      expect(await switchStops()).toEqual(switchNames.map((name) => `${name}:ring`));
      await lanes.getByRole("switch", { name: "Metrics learning" }).focus();
      await page.keyboard.press("Shift+Tab");
      await page.keyboard.press("Tab");
      await expect(lanes.getByRole("switch", { name: "Metrics learning" })).toBeFocused();
      await learning.scrollIntoViewIfNeeded();
      await shot(page, learning, viewport.name, theme, "switch-focus-metrics");

      // No metrics-server and Metrics off: the switch is locked, the keyboard skips it, and it looks unlike a switch that is only off.
      fixture.settings = { ...baseSettings({ metrics_toggle: notServed }), learning: { ...baseSettings().learning, metrics: false } };
      await page.reload();
      await expect(learning.getByText("Running", { exact: true })).toBeVisible();
      const metrics = lanes.getByRole("switch", { name: "Metrics learning" });
      await expect(metrics).toBeDisabled();
      expect(await switchStops()).toEqual(["Logs learning:ring", "Events learning:ring", "Traces learning:ring"]);
      const look = (name: string) => lanes.getByRole("switch", { name }).evaluate((el) => {
        const track = el.nextElementSibling as HTMLElement;
        const rules: string[] = [];
        for (const sheet of [...document.styleSheets]) for (const rule of [...sheet.cssRules]) {
          const visit = (item: CSSRule) => {
            if (item instanceof CSSStyleRule) { if (item.style.cursor && el.matches(item.selectorText)) rules.push(`${item.selectorText} { cursor: ${item.style.cursor} }`); }
            else if ("cssRules" in item) for (const child of [...(item as CSSGroupingRule).cssRules]) visit(child);
          };
          visit(rule);
        }
        return { opacity: parseFloat(getComputedStyle(track).opacity), cursor: getComputedStyle(el).cursor, wrapperCursor: getComputedStyle(el.parentElement!).cursor, inputOpacity: parseFloat(getComputedStyle(el).opacity), inputWidth: el.getBoundingClientRect().width, wrapperWidth: el.parentElement!.getBoundingClientRect().width, rules };
      });
      const locked = await look("Metrics learning"), off = await look("Traces learning");
      await test.info().attach("locked-switch-look", { body: JSON.stringify({ locked, off }), contentType: "application/json" });
      expect.soft(locked.cursor, "a locked switch shows the not-allowed cursor").toBe("not-allowed");
      // The native input under the drawn switch stays invisible; drawn, it doubles the outline and the thumb.
      expect.soft(locked.inputOpacity, "a locked switch draws one track and one thumb").toBe(0);
      expect(locked.opacity, "a locked switch is dimmer than a switch that is off").toBeLessThan(off.opacity);
      await expect(lanes.locator('tr[data-lane="metrics"]')).toContainText(notServed.message);
      await expect(agent, "the Events row has no read-limit note").not.toContainText(/read limit|cut at/i);
      await page.mouse.move(0, 0);
      await learning.scrollIntoViewIfNeeded();
      await layoutChecks(page, learning, theme);
      await shot(page, learning, viewport.name, theme, "metrics-not-served-card");

      // The Shadow tag's tooltip: while the grace runs it says when it ends; once it has ended or is unknown it gives the reason only.
      const findings = agent.getByRole("region", { name: "Findings", exact: true });
      const table = findings.getByRole("table", { name: "Open findings" });
      const panel = page.getByRole("dialog", { name: "Finding details" });
      for (const [state, value] of [["grace-running", hoursAhead(15)], ["grace-ended", minutesAgo(90)], ["grace-unknown", null]] as const) {
        grace = value;
        await page.reload();
        await expect(learning.getByText("Running", { exact: true })).toBeVisible();
        await table.getByRole("button", { name: paymentRollout().workload }).click();
        await expect(panel).toBeVisible();
        await panel.getByRole("button", { name: "Why shadow" }).focus();
        const tip = page.getByRole("tooltip");
        await expect(tip).toContainText("First grace");
        const tipText = await tip.innerText();
        await test.info().attach(`shadow-tooltip-${state}`, { body: tipText, contentType: "text/plain" });
        if (state === "grace-running") expect.soft(tipText, "a running grace says when it ends").toMatch(/Ends .+ UTC/);
        else expect.soft(tipText, `the Shadow tooltip shows no grace time (${state})`).not.toMatch(/Ended|Ends|UTC/);
        await shot(page, null, viewport.name, theme, `panel-shadow-tooltip-${state}`);
        await page.keyboard.press("Escape");
        if (await panel.count()) await page.keyboard.press("Escape");
        await expect(panel).toHaveCount(0);
      }

      // A keyboard-focused verdict cell paints a ring: the strip just above its top edge changes colour when focus lands on it.
      // The floating full verdict opens below the cell and only adds a faint shadow there, so a pixel counts when it changes clearly.
      // The workload button before it is the control: its ring must register, or the measure proves nothing.
      const edgeStrip = async (target: Locator) => {
        const box = (await target.boundingBox())!;
        return page.screenshot({ clip: { x: Math.floor(box.x) - 3, y: Math.floor(box.y) - 3, width: 60, height: 4 }, animations: "disabled" });
      };
      const changedPixels = (before: Buffer, after: Buffer) => page.evaluate(async ([a, b]) => {
        const pixels = async (data: string) => {
          const bitmap = await createImageBitmap(await (await fetch(`data:image/png;base64,${data}`)).blob());
          const canvas = new OffscreenCanvas(bitmap.width, bitmap.height);
          const context = canvas.getContext("2d")!;
          context.drawImage(bitmap, 0, 0);
          return context.getImageData(0, 0, bitmap.width, bitmap.height).data;
        };
        const first = await pixels(a), second = await pixels(b);
        let count = 0;
        for (let index = 0; index < first.length; index += 4) if (Math.max(Math.abs(first[index] - second[index]), Math.abs(first[index + 1] - second[index + 1]), Math.abs(first[index + 2] - second[index + 2])) > 48) count++;
        return count;
      }, [before.toString("base64"), after.toString("base64")]);
      const trigger = table.getByRole("button", { name: fluentBit().workload });
      const verdict = table.locator("tbody tr").nth(0).locator("[data-verdict]");
      await trigger.scrollIntoViewIfNeeded();
      await findings.getByRole("tab", { name: "Look up" }).focus();
      const buttonBefore = await edgeStrip(trigger), verdictUnfocused = await edgeStrip(verdict);
      await page.keyboard.press("Tab");
      await expect(trigger).toBeFocused();
      const buttonAfter = await edgeStrip(trigger);
      await page.keyboard.press("Tab");
      await expect(verdict).toBeFocused();
      await expect(page.locator("[data-verdict-full]")).toHaveCount(1);
      const verdictFocused = await edgeStrip(verdict);
      const control = await changedPixels(buttonBefore, buttonAfter), changed = await changedPixels(verdictUnfocused, verdictFocused);
      await test.info().attach("verdict-focus-edge-before", { body: verdictUnfocused, contentType: "image/png" });
      await test.info().attach("verdict-focus-edge-after", { body: verdictFocused, contentType: "image/png" });
      await test.info().attach("focus-edge-changed-pixels", { body: JSON.stringify({ workloadButton: control, verdictCell: changed }), contentType: "application/json" });
      expect(control, "control: the workload button's focus ring registers on the measure").toBeGreaterThan(40);
      expect.soft(changed, "a focused verdict cell paints a focus ring on itself").toBeGreaterThan(40);
    });
  }

  for (const viewport of viewports) for (const theme of themes) {
    const tag = `${viewport.name} ${theme}`;

    test(`learning card, warnings, findings table, panels and lookup ${tag}`, async ({ page }) => {
      const errors: string[] = [];
      page.on("pageerror", (error) => errors.push(error.message));
      const fixture = fixtureWith();
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      await expect(learning.getByText("Running", { exact: true })).toBeVisible();
      const summary = learning.getByLabel("Learning summary");
      await expect(summary).toContainText("Findings today7");
      await expect(summary.getByText("6 shadow")).toBeVisible();
      // The grace is still running, so its cell is drawn with the other two.
      await expect(summary.getByText("First grace ends", { exact: true })).toBeVisible();
      await expect(summary.locator("dt")).toHaveCount(3);
      const lanes = learning.getByRole("table", { name: "Learning lanes" });
      await expect(lanes.locator("tr[data-lane]")).toHaveCount(4);
      expect(await lanes.locator("tr[data-lane]").evaluateAll((rows) => rows.map((row) => row.getAttribute("data-lane")))).toEqual(["logs", "events", "metrics", "traces"]);
      for (const name of switchNames) await expect(lanes.getByRole("switch", { name })).toHaveCount(1);
      await expect(lanes.getByRole("switch")).toHaveCount(4);
      await expect(lanes.locator('tr[data-lane="events"]').getByText("Learning", { exact: true })).toBeVisible();
      await expect(lanes.locator('tr[data-lane="metrics"]')).toContainText("301 of 310");
      await expect(lanes.locator('tr[data-lane="events"]')).toContainText("Unknown");
      // Warnings sit behind the one marker next to Agent, never as lines.
      await expect(agent).not.toContainText("workers have different settings");
      await learning.scrollIntoViewIfNeeded();
      await layoutChecks(page, learning, theme);
      await shot(page, learning, viewport.name, theme, "learning-card");
      const marker = agent.locator("header").getByRole("button", { name: "Warnings 3" });
      await expect(agent.getByRole("button", { name: /^Warnings/ })).toHaveCount(1);
      await marker.focus();
      const warningList = page.getByRole("list", { name: "Learning warnings" });
      await expect(warningList.getByRole("listitem")).toHaveCount(3);
      await expect(warningList.getByRole("listitem").nth(2)).toContainText("General");
      await shot(page, null, viewport.name, theme, "warnings-open");
      await page.keyboard.press("Escape");
      await expect(warningList).toHaveCount(0);
      await expect(marker).toBeFocused();
      const guideButton = learning.getByRole("button", { name: "Anomaly detection guide" });
      await guideButton.click();
      const guide = learning.getByRole("region", { name: "Anomaly detection guide" });
      await expect(guide.getByRole("table")).toHaveCount(0);
      await expect(guide.getByLabel("connectors.yaml example")).toContainText("anomaly_detection:");
      await guideButton.click();
      await axe(page, 'section[aria-label="Agent learning"]');

      const findings = agent.getByRole("region", { name: "Findings", exact: true });
      const table = findings.getByRole("table", { name: "Open findings" });
      await expect(table.locator("tbody tr")).toHaveCount(3);
      await expect(findings.getByRole("tab", { name: "Open 3" })).toHaveAttribute("aria-selected", "true");
      await expect(table.getByRole("columnheader")).toHaveText(["Kind", "Workload", "What happened", "Values", "Status", "First seen", "Times"]);
      await expect(table.locator("tbody tr").nth(0).getByRole("group", { name: "Values" })).toHaveText(/217m\s*usual 10.9m\s*19.9×/);
      await expect(table.locator("tbody tr").nth(1).getByRole("group", { name: "Values" })).toHaveText(/0 of 1\s*new Pod Ready/);
      await expect(table.locator("tbody tr").nth(2).getByText("Notified", { exact: true })).toBeVisible();
      // The long verdict fades and shows whole on keyboard focus.
      const verdict = table.locator("tbody tr").nth(1).locator("[data-verdict]");
      await verdict.focus();
      await expect(page.locator("[data-verdict-full]")).toContainText("new Pods not Ready since 17:29 UTC");
      await findings.scrollIntoViewIfNeeded();
      await layoutChecks(page, findings, theme);
      await shot(page, findings, viewport.name, theme, "findings-open");
      await page.keyboard.press("Tab");

      // Rollout panel: Pods Ready, a tile per new Pod not Ready, layers.
      await table.getByRole("button", { name: "payments/payment-service" }).click();
      const panel = page.getByRole("dialog", { name: "Finding details" });
      await expect(panel).toContainText("of 1 Ready");
      await expect(panel.getByRole("list", { name: "New Pod not Ready" }).getByRole("listitem")).toHaveText([/New Pod\s*Unschedulable/]);
      await expect(panel).toContainText("20 times");
      await expect(panel.getByRole("list", { name: "Layers" }).locator("[data-raised]")).toHaveAttribute("data-layer", "version");
      await expect(panel.getByRole("list", { name: "Layers" })).toContainText("Too few replicas");
      await layoutChecks(page, panel, theme);
      await shot(page, null, viewport.name, theme, "panel-rollout");
      await page.keyboard.press("Escape");
      await expect(panel).toHaveCount(0);

      // Value panel: two bars on one scale and the ratio from 1× usual.
      await table.getByRole("button", { name: "checkout/checkout-api" }).click();
      await expect(panel.getByRole("img", { name: "Value 0.42 cores" })).toBeVisible();
      await expect(panel.getByRole("img", { name: "Usual 0.11 cores" })).toBeVisible();
      await expect(panel.getByRole("img", { name: "3.8× usual" })).toBeVisible();
      await expect(panel.getByRole("link", { name: "Incident" })).toHaveAttribute("href", "/incidents/inc-4821");
      await layoutChecks(page, panel, theme);
      await shot(page, null, viewport.name, theme, "panel-value");
      await axe(page, '[role="dialog"]');
      await page.keyboard.press("Escape");

      await findings.getByRole("tab", { name: "Ended" }).click();
      await expect(findings.getByText("No ended findings", { exact: true })).toBeVisible();
      await shot(page, findings, viewport.name, theme, "findings-ended-empty");

      await findings.getByRole("tab", { name: "Look up" }).click();
      const lookup = findings.getByRole("region", { name: "Workload lookup", exact: true });
      await expect(lookup.getByRole("button", { name: "Look up" })).toBeDisabled();
      await lookup.getByLabel("Namespace").fill("payments");
      await lookup.getByLabel("Workload").fill("payment-service");
      await lookup.getByLabel("Workload").press("Enter");
      const result = lookup.getByRole("status", { name: "Workload state" });
      await expect(result.getByRole("listitem")).toHaveCount(3);
      await expect(result.getByText("1 open finding", { exact: true })).toBeVisible();
      // The count is plain text, not a link; the only buttons are the layer reasons' info icons.
      await expect(result.getByRole("link")).toHaveCount(0);
      await expect(result.getByRole("button")).toHaveCount(1);
      await expect(result.getByRole("button", { name: /^Why Sibling/ })).toHaveCount(1);
      await layoutChecks(page, findings, theme);
      await shot(page, findings, viewport.name, theme, "lookup-known");
      await axe(page, 'section[aria-label="Kubernetes Agent"]');
      expect(errors).toEqual([]);
    });

    test(`save bar: unsaved, failed and saved ${tag}`, async ({ page }) => {
      let reply: Reply = { status: 500, json: { error: "unavailable" } };
      const fixture = fixtureWith({ save: () => reply });
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      await expect(learning.getByText("Running", { exact: true })).toBeVisible();
      const bar = agent.getByRole("region", { name: "Unsaved changes" });
      await expect(bar).toHaveCount(0);
      await learning.getByRole("switch", { name: "Logs learning" }).click();
      await expect(bar).toContainText("1 unsaved change");
      const logs = learning.locator('tr[data-lane="logs"]');
      await expect(logs.getByText("Unsaved", { exact: true })).toBeVisible();
      await expect(logs.getByRole("button", { name: "Edit scope" })).toHaveCount(0);
      await expect(logs).toContainText("Stops learning when you save");
      // Pinned to the bottom of the window: the whole bar, buttons included, is on screen.
      const barBox = await bar.evaluate((el) => { const r = el.getBoundingClientRect(); const main = document.querySelector("main")?.getBoundingClientRect(); return { top: r.top, bottom: r.bottom, window: window.innerHeight, mainBottom: main?.bottom ?? null }; });
      await test.info().attach("save-bar-box", { body: JSON.stringify(barBox), contentType: "application/json" });
      await expect.soft(bar, "the Save bar is wholly inside the window").toBeInViewport({ ratio: 1 });
      await layoutChecks(page, agent, theme);
      // The click on the switch can leave the page scrolled: when the row is still moving while the page loads,
      // Playwright retries the click with a forced scroll alignment. Capture from the top of the page every time.
      await page.evaluate(() => { document.querySelector("main")!.scrollTop = 0; });
      await shot(page, null, viewport.name, theme, "unsaved");
      // It stays pinned to the window bottom at every scroll position of the page.
      for (const [position, state] of [["top", "unsaved-scrolled-top"], ["middle", "unsaved-scrolled-middle"], ["bottom", "unsaved-scrolled-bottom"]] as const) {
        await page.evaluate((where) => {
          const main = document.querySelector("main")!;
          const end = main.scrollHeight - main.clientHeight;
          main.scrollTop = where === "top" ? 0 : where === "middle" ? Math.round(end / 2) : end;
        }, position);
        await expect.soft(bar, `the Save bar is wholly inside the window, scrolled to the ${position}`).toBeInViewport({ ratio: 1 });
        // Gap between the bar's bottom and the window bottom; the mockup pins it flush at every scroll position.
        const gap = await bar.evaluate((el) => {
          const main = document.querySelector("main")!;
          const floor = main.getBoundingClientRect().bottom - parseFloat(getComputedStyle(main).paddingBottom);
          return Math.round(floor - el.getBoundingClientRect().bottom);
        });
        await test.info().attach(`save-bar-gap-${position}`, { body: JSON.stringify({ gap }), contentType: "application/json" });
        const pinned = Math.abs(gap) <= 1;
        expect.soft(pinned, `the Save bar sits on the window bottom, scrolled to the ${position}`).toBe(true);
        await page.screenshot({ path: capturePath(surface, viewport.name, theme, state), animations: "disabled" });
      }
      await bar.getByRole("button", { name: "Save changes" }).click();
      await expect(bar.getByRole("alert")).toHaveText("Save failed");
      await shot(page, bar, viewport.name, theme, "save-failed");
      // A save refused because the cluster does not serve metrics shows the server's own two lines.
      reply = { status: 400, json: { code: "metrics_not_served", error: "metrics-server not found in this cluster", action: "Install metrics-server, then turn Metrics on" } };
      await bar.getByRole("button", { name: "Save changes" }).click();
      await expect(bar.getByRole("alert").locator("span")).toHaveText(["metrics-server not found in this cluster", "Install metrics-server, then turn Metrics on"]);
      await expect(bar).not.toContainText("Save failed");
      await expect.soft(bar, "the Save bar with a refused save is wholly inside the window").toBeInViewport({ ratio: 1 });
      await layoutChecks(page, bar, theme);
      await shot(page, bar, viewport.name, theme, "save-refused");
      reply = { json: { ...fixture.settings, learning: { ...fixture.settings.learning, logs: false } } };
      await bar.getByRole("button", { name: "Save changes" }).click();
      await expect(bar).toHaveCount(0);
      // Every save carries the Events switch, changed or not.
      expect((fixture.writes.at(-1)?.body as { learning: { logs: boolean; events: boolean } }).learning).toMatchObject({ logs: false, events: true });
      // The Agent tab sends learning only, never log capture.
      expect(fixture.writes.at(-1)?.body).not.toHaveProperty("break_logs");
    });

    test(`save bar: long tab, window resize and Discard ${tag}`, async ({ page }) => {
      // Gap between the bar's bottom and the bottom of the page's scroll area (the window bottom).
      const gapOf = (bar: Locator) => bar.evaluate((el) => {
        const main = document.querySelector("main")!;
        const floor = main.getBoundingClientRect().bottom - parseFloat(getComputedStyle(main).paddingBottom);
        return Math.round(floor - el.getBoundingClientRect().bottom);
      });
      const scrollTo = (where: "top" | "middle" | "bottom") => page.evaluate((to) => {
        const main = document.querySelector("main")!;
        const end = main.scrollHeight - main.clientHeight;
        main.scrollTop = to === "top" ? 0 : to === "middle" ? Math.round(end / 2) : end;
      }, where);
      // Many open findings make the tab taller than the window.
      const many = Array.from({ length: 24 }, (_, i) => ({ ...fluentBit(), key: `sibling/pod/logging/fluent-bit-${i}/cpu`, subject: `logging/fluent-bit-${i}`, workload: `logging/fluent-bit-${i}` }));
      const fixture = fixtureWith({ findings: (state) => ({ json: { items: state === "open" ? many : [], next_cursor: null } }) });
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      await expect(learning.getByText("Running", { exact: true })).toBeVisible();
      await expect(agent.getByRole("region", { name: "Findings", exact: true }).getByRole("row")).toHaveCount(25);
      const bar = agent.getByRole("region", { name: "Unsaved changes" });
      const toggle = learning.getByRole("switch", { name: "Logs learning" });
      await toggle.click();
      await expect(bar).toContainText("1 unsaved change");
      const tall = await page.evaluate(() => { const main = document.querySelector("main")!; return main.scrollHeight > main.clientHeight + 200; });
      expect(tall, "the tab is taller than the window").toBe(true);
      for (const position of ["top", "middle", "bottom"] as const) {
        await scrollTo(position);
        await expect.soft(bar, `long tab: the Save bar is wholly inside the window, scrolled to the ${position}`).toBeInViewport({ ratio: 1 });
        const gap = await gapOf(bar);
        await test.info().attach(`long-save-bar-gap-${position}`, { body: JSON.stringify({ gap }), contentType: "application/json" });
        expect.soft(Math.abs(gap) <= 1, `long tab: the Save bar sits on the window bottom, scrolled to the ${position}`).toBe(true);
        await page.screenshot({ path: capturePath(surface, viewport.name, theme, `unsaved-long-scrolled-${position}`), animations: "disabled" });
      }
      // At the end of a long tab the bar does not cover the last findings row.
      const lastRow = agent.getByRole("region", { name: "Findings", exact: true }).getByRole("row").last();
      const overlap = await lastRow.evaluate((row, barTop) => row.getBoundingClientRect().bottom - barTop, await bar.evaluate((el) => el.getBoundingClientRect().top));
      expect.soft(overlap <= 0, "long tab: the last findings row ends above the Save bar at the bottom of the page").toBe(true);
      await layoutChecks(page, agent, theme);

      // Short tab again (three findings) and a window resize, taller then shorter: the bar follows the window bottom.
      await page.setViewportSize({ width: viewport.width, height: 1200 });
      await scrollTo("bottom");
      await expect.soft(bar, "resized taller: the Save bar is wholly inside the window").toBeInViewport({ ratio: 1 });
      await expect.poll(() => gapOf(bar), { message: "resized taller: the Save bar sits on the window bottom" }).toBe(0);
      fixture.findings = (state) => ({ json: { items: state === "open" ? [fluentBit(), paymentRollout(), checkoutCpu()] : [], next_cursor: null } });
      await page.reload();
      await expect(learning.getByText("Running", { exact: true })).toBeVisible();
      await toggle.click();
      await expect(bar).toContainText("1 unsaved change");
      for (const height of [1300, 760, 900]) {
        await page.setViewportSize({ width: viewport.width, height });
        await expect.soft(bar, `short tab resized to ${height}: the Save bar is wholly inside the window`).toBeInViewport({ ratio: 1 });
        await expect.poll(() => gapOf(bar), { message: `short tab resized to ${height}: the Save bar sits on the window bottom` }).toBe(0);
        await test.info().attach(`resize-save-bar-gap-${height}`, { body: JSON.stringify({ gap: await gapOf(bar) }), contentType: "application/json" });
        await page.screenshot({ path: capturePath(surface, viewport.name, theme, `unsaved-resized-${height}`), animations: "disabled" });
      }
      // Discard: the bar goes, the switch is back to its saved value, nothing is sent,
      // and the tab no longer holds the stretched height (no empty scroll under the content).
      const writes = fixture.writes.length;
      await bar.getByRole("button", { name: "Discard" }).click();
      await expect(bar).toHaveCount(0);
      await expect(toggle).toBeChecked();
      await expect(learning.locator('tr[data-lane="logs"]').getByText("Unsaved", { exact: true })).toHaveCount(0);
      expect(fixture.writes.length, "Discard sends nothing").toBe(writes);
      const minHeight = await page.locator("[data-agent-settings]").evaluate((el) => (el as HTMLElement).style.minHeight);
      expect(minHeight, "Discard drops the stretched height").toBe("");
      await page.screenshot({ path: capturePath(surface, viewport.name, theme, "discarded"), animations: "disabled" });
    });

    test(`events switch ${tag}`, async ({ page }) => {
      // Events has no gate: it switches with neither metrics-server nor a trace backend.
      const fixture = fixtureWith({ settings: { ...baseSettings({ metrics_toggle: notServed }), learning: { ...baseSettings().learning, events: false, metrics: false } } });
      fixture.save = () => ({ json: { ...fixture.settings, learning: { ...fixture.settings.learning, events: true } } });
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      await expect(learning.getByText("Running", { exact: true })).toBeVisible();
      const toggle = learning.getByRole("switch", { name: "Events learning" });
      await expect(toggle).toBeEnabled();
      await expect(toggle).not.toBeChecked();
      await toggle.focus();
      await page.keyboard.press("Space");
      await expect(toggle).toBeChecked();
      const row = learning.locator('tr[data-lane="events"]');
      await expect(row.getByText("Unsaved", { exact: true })).toBeVisible();
      await expect(row).toContainText("Starts learning when you save");
      const bar = agent.getByRole("region", { name: "Unsaved changes" });
      await expect(bar).toContainText("1 unsaved change");
      await row.scrollIntoViewIfNeeded();
      await layoutChecks(page, row, theme);
      await shot(page, row, viewport.name, theme, "events-unsaved");
      await bar.getByRole("button", { name: "Save changes" }).click();
      await expect(bar).toHaveCount(0);
      expect((fixture.writes.at(-1)?.body as { learning: { events: boolean } }).learning.events).toBe(true);
    });

    test(`metrics switch states ${tag}`, async ({ page }) => {
      const message = notServed.message;
      const states: Array<{ state: string; gate: KubernetesAgentSettings["detected"]["metrics_toggle"]; metrics: boolean; enabled: boolean; reason: boolean; quiet?: boolean }> = [
        { state: "metrics-served", gate: { state: "enabled", reason: "served", message: "metrics-server found" }, metrics: false, enabled: true, reason: false },
        { state: "metrics-unknown", gate: { state: "unknown", reason: "cannot_check", message: "cannot check for metrics-server: permission" }, metrics: false, enabled: true, reason: false },
        { state: "metrics-not-served", gate: notServed, metrics: false, enabled: false, reason: true },
        // On without metrics-server: the worker's own reason, and the missing server only when it gives none.
        { state: "metrics-not-served-on-no-reason", gate: notServed, metrics: true, enabled: true, reason: true, quiet: true },
        { state: "metrics-not-served-on", gate: notServed, metrics: true, enabled: true, reason: false },
      ];
      let quiet = false;
      const fixture = fixtureWith({ status: () => {
        const status = running(), cluster = status.clusters![0];
        return { json: { ...status, clusters: [{ ...cluster, lanes: cluster.lanes!.map((lane) => quiet && lane.lane === "metrics" ? { ...lane, reason: "" } : lane) }] } };
      } });
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      const row = learning.locator('tr[data-lane="metrics"]');
      const toggle = learning.getByRole("switch", { name: "Metrics learning" });
      for (const item of states) {
        quiet = item.quiet === true;
        fixture.settings = { ...baseSettings({ metrics_toggle: item.gate }), learning: { ...baseSettings().learning, metrics: item.metrics } };
        await page.reload();
        await expect(learning.getByText("Running", { exact: true })).toBeVisible();
        if (item.enabled) await expect(toggle).toBeEnabled(); else await expect(toggle).toBeDisabled();
        if (item.metrics) await expect(toggle).toBeChecked(); else await expect(toggle).not.toBeChecked();
        await expect(row.getByText(message, { exact: true })).toHaveCount(item.reason ? 1 : 0);
        await expect(row.getByText("metrics-server not answering since 17:52 UTC", { exact: true })).toHaveCount(item.metrics && !item.quiet ? 1 : 0);
        if (!item.enabled) await expect(toggle).toHaveAccessibleDescription(message);
        await row.scrollIntoViewIfNeeded();
        await layoutChecks(page, row, theme);
        await shot(page, row, viewport.name, theme, item.state);
      }
      // The last state is on without metrics-server: it can still be turned off.
      await toggle.focus();
      await page.keyboard.press("Space");
      await expect(toggle).not.toBeChecked();
      await expect(row).toContainText("Stops learning when you save");
      await expect(agent.getByRole("region", { name: "Unsaved changes" })).toContainText("1 unsaved change");
    });

    test(`first grace cell hidden once ended or unknown ${tag}`, async ({ page }) => {
      let grace: string | null = minutesAgo(90);
      const fixture = fixtureWith({ status: () => ({ json: { ...running(), clusters: [{ ...running().clusters![0], first_grace_ends_at: grace }] } }) });
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      const summary = learning.getByLabel("Learning summary");
      for (const state of ["grace-ended", "grace-unknown"]) {
        await expect(learning.getByText("Running", { exact: true })).toBeVisible();
        await expect(summary).toContainText("Findings today7");
        await expect(summary).not.toContainText("First grace");
        await expect(summary.locator("dt")).toHaveText(["Workers", "Findings today"]);
        if (viewport.width >= 640) {
          // The two cells left share one row and fill the card's width.
          const boxes = await summary.locator(":scope > div").evaluateAll((cells) => cells.map((cell) => { const box = cell.getBoundingClientRect(); return { top: Math.round(box.top), left: box.left, right: box.right }; }));
          const outer = await summary.evaluate((el) => { const box = el.getBoundingClientRect(); return { left: box.left, right: box.right }; });
          expect(boxes[0].top).toBe(boxes[1].top);
          expect(Math.abs(boxes[0].left - outer.left)).toBeLessThanOrEqual(1);
          expect(Math.abs(boxes[1].right - outer.right)).toBeLessThanOrEqual(1);
        }
        await learning.scrollIntoViewIfNeeded();
        await layoutChecks(page, learning, theme);
        await shot(page, learning, viewport.name, theme, state);
        grace = null;
        await page.reload();
      }
    });

    test(`cluster settings gear: inactive, hovered, active and keyboard ${tag}`, async ({ page }) => {
      const agent = await open(page, viewport, theme, fixtureWith());
      const rail = page.getByRole("tablist", { name: "Kubernetes views" });
      const gear = rail.getByRole("tab", { name: "Cluster settings" });
      await expect(rail.getByRole("tab").last()).toHaveAccessibleName("Cluster settings");
      await expect(gear).toHaveText("");
      await expect(gear).toHaveAttribute("aria-selected", "false");
      // Pushed to the far right of the rail.
      const [railBox, gearBox] = [(await rail.boundingBox())!, (await gear.boundingBox())!];
      expect(railBox.x + railBox.width - (gearBox.x + gearBox.width)).toBeLessThanOrEqual(8);
      await shot(page, rail, viewport.name, theme, "gear-inactive");
      await gear.hover();
      await expect(page.getByRole("tooltip")).toHaveText("Settings");
      await shot(page, null, viewport.name, theme, "gear-hovered");
      await page.mouse.move(0, 0);
      await expect(page.getByRole("tooltip")).toHaveCount(0);
      // The arrow keys reach the gear after Agent and wrap to Overview.
      await rail.getByRole("tab", { name: "Agent", exact: true }).focus();
      await page.keyboard.press("ArrowRight");
      await expect(gear).toBeFocused();
      await expect(gear).toHaveAttribute("aria-selected", "true");
      await expect(page.getByRole("tooltip")).toHaveText("Settings");
      await expect(agent).toHaveCount(0);
      await page.keyboard.press("ArrowRight");
      await expect(rail.getByRole("tab", { name: "Overview", exact: true })).toBeFocused();
      // The arrow keys move from the selected tab: wait for Overview to open, as a user sees it.
      await expect(rail.getByRole("tab", { name: "Overview", exact: true })).toHaveAttribute("aria-selected", "true");
      await page.keyboard.press("ArrowLeft");
      await expect(gear).toBeFocused();
      const settings = page.getByRole("region", { name: "Cluster settings", exact: true });
      await expect(settings.getByRole("heading", { level: 2 })).toHaveText("Settings");
      await page.mouse.move(0, 0);
      await gear.blur();
      await shot(page, rail, viewport.name, theme, "gear-active");
      await layoutChecks(page, settings, theme);
      await axe(page, 'section[aria-label="Cluster settings"]');
    });

    test(`log capture in the cluster settings: linked, Test link and card Save ${tag}`, async ({ page }) => {
      const base = baseSettings();
      const fixture = fixtureWith({ settings: { ...base, break_logs: { ...base.break_logs, linked_source: "loki-prod" }, sources: [{ name: "loki-prod", type: "loki", scope: "tenant-a", health: "healthy" }] } });
      const agent = await open(page, viewport, theme, fixture);
      await expect(agent.getByRole("region", { name: "Log capture at break" })).toHaveCount(0);
      await page.route("**/api/admin/kubernetes/agent-settings/test-link", (route) => route.fulfill({ json: { lines: 1284, namespace: "payments", workload: "payment-service", duration_ms: 900, truncated: false, preview: JSON.stringify([{ type: "loki", query: "{cluster=\"east\"}", from: "2026-12-22T17:14:00Z", to: "2026-12-22T17:29:00Z", limit: 500 }]) } }));
      const settings = await openSettings(page);
      await expect(settings.locator("header").getByText("cluster east", { exact: true })).toBeVisible();
      const card = settings.getByRole("region", { name: "Log capture at break" });
      const mapping = card.getByRole("region", { name: "Loki mapping" });
      // The ingestion delay sits under the mapping fields.
      const delay = mapping.getByRole("spinbutton", { name: "Ingestion delay override (seconds)" });
      expect((await delay.boundingBox())!.y).toBeGreaterThan((await mapping.getByLabel("Namespace label").boundingBox())!.y);
      await mapping.getByRole("button", { name: "Test link" }).click();
      await expect(mapping.getByText("Found 1,284 lines", { exact: true })).toBeVisible();
      await expect(mapping.getByText("17:14 to 17:29 UTC", { exact: true })).toBeVisible();
      await expect(mapping).not.toContainText("responded");
      // On a desktop the result, the workload and Save share one line; on a phone they wrap.
      const rowTops = await Promise.all([mapping.getByRole("button", { name: "Test link" }), mapping.getByText("payments/payment-service in the last 15 minutes"), mapping.getByRole("button", { name: "Save", exact: true })].map(async (item) => Math.round((await item.boundingBox())!.y + (await item.boundingBox())!.height / 2)));
      if (viewport.name === "desktop") expect(Math.max(...rowTops) - Math.min(...rowTops)).toBeLessThanOrEqual(2);
      const save = card.getByRole("button", { name: "Save", exact: true });
      await save.scrollIntoViewIfNeeded();
      // At least 25px between Save and the card's bottom border, as drawn.
      const gap = await card.evaluate((el) => el.getBoundingClientRect().bottom - parseFloat(getComputedStyle(el).borderBottomWidth) - el.querySelector<HTMLElement>("button.btn-primary")!.getBoundingClientRect().bottom);
      expect(gap, "space between the buttons and the card's bottom border").toBeGreaterThanOrEqual(25);
      await layoutChecks(page, settings, theme);
      await shot(page, card, viewport.name, theme, "log-capture-linked");
      // The card's Save is the only save, and it sends log capture only, so it never changes learning.
      await delay.fill("30");
      await expect(page.getByRole("region", { name: "Unsaved changes" })).toHaveCount(0);
      await save.click();
      await expect.poll(() => fixture.writes.length).toBe(1);
      const body = fixture.writes[0].body as { learning?: KubernetesAgentSettings["learning"]; break_logs: KubernetesAgentSettings["break_logs"] };
      expect(body).not.toHaveProperty("learning");
      expect(body.break_logs).toMatchObject({ linked_source: "loki-prod", ingest_delay: 30 });
    });

    test(`log capture in the cluster settings: no source configured ${tag}`, async ({ page }) => {
      const base = baseSettings();
      await open(page, viewport, theme, fixtureWith({ settings: { ...base, break_logs: { ...base.break_logs, linked_source: "" }, sources: [] } }));
      const settings = await openSettings(page);
      const card = settings.getByRole("region", { name: "Log capture at break" });
      await expect(card.getByText("No log data source is configured", { exact: true })).toBeVisible();
      await expect(card.getByRole("button", { name: "None available" })).toBeDisabled();
      await expect(card.getByRole("button", { name: "Save", exact: true })).toHaveCount(0);
      await layoutChecks(page, settings, theme);
      await shot(page, card, viewport.name, theme, "log-capture-none");
    });

    test(`read-only user ${tag}`, async ({ page }) => {
      const fixture = fixtureWith({ settings: { ...baseSettings(), can_write: false } });
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      await expect(learning.getByText("Running", { exact: true })).toBeVisible();
      for (const name of switchNames) await expect(learning.getByRole("switch", { name })).toBeDisabled();
      await expect(agent.getByRole("region", { name: "Unsaved changes" })).toHaveCount(0);
      await shot(page, learning, viewport.name, theme, "read-only");
      // The cluster settings show the saved values read-only too.
      const settings = await openSettings(page);
      await expect(settings.locator("header").getByText("Read only", { exact: true })).toBeVisible();
      const card = settings.getByRole("region", { name: "Log capture at break" });
      await expect(card).toBeVisible();
      await expect(card.getByRole("textbox")).toHaveCount(0);
      await expect(card.getByRole("spinbutton")).toHaveCount(0);
      await expect(card.getByRole("button", { name: /^(Save|Use this source|Test link)$/ })).toHaveCount(0);
      await shot(page, card, viewport.name, theme, "log-capture-read-only");
    });

    test(`status headlines, loading and errors ${tag}`, async ({ page }) => {
      let status: Reply = "hold";
      const fixture = fixtureWith({
        status: () => status,
        findings: () => ({ status: 500, json: { error: "unavailable" } }),
        workload: (namespace, workload) => ({ json: { cluster: "east", namespace, workload, state: "unknown", layer_states: [], open_findings: null, updated_at: null } satisfies KubernetesLearningWorkload }),
      });
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      await expect(learning.getByText("Loading learning status...", { exact: true })).toBeVisible();
      for (const name of switchNames) await expect(learning.getByRole("switch", { name })).toBeDisabled();
      await learning.scrollIntoViewIfNeeded();
      await shot(page, learning, viewport.name, theme, "status-loading");
      status = { status: 503, json: { error: "unavailable" } };
      fixture.release();
      await expect(learning.getByRole("alert").getByText("Learning status unavailable")).toBeVisible();
      // A status error still reads findings; that read fails here too.
      const findings = agent.getByRole("region", { name: "Findings" });
      await expect(findings.getByRole("alert")).toContainText("Findings unavailable");
      await layoutChecks(page, agent, theme);
      await shot(page, null, viewport.name, theme, "status-error");
      await findings.getByRole("tab", { name: "Look up" }).click();
      const lookup = findings.getByRole("region", { name: "Workload lookup", exact: true });
      await lookup.getByLabel("Namespace").fill("payments");
      await lookup.getByLabel("Workload").fill("ghost");
      await lookup.getByRole("button", { name: "Look up" }).click();
      const result = lookup.getByRole("status", { name: "Workload state" });
      await expect(result).toContainText("Open findings unknown");
      await expect(result.getByText("Unknown", { exact: true })).toHaveCount(4);
      await shot(page, lookup, viewport.name, theme, "workload-unknown");

      const headlines: Array<[string, KubernetesLearningStatus, string]> = [
        ["not-running", { state: "not_running", reason: "", workers: 0, clusters: [], warnings: [], effective_settings: null, observed_at: minutesAgo(0) }, "Learning worker is not running"],
        ["stale", { ...running(), clusters: [{ ...running().clusters![0], stale: true, updated_at: minutesAgo(42) }], warnings: [{ lane: "", text: "Cluster east: learning status is stale; check the learning worker's log" }] }, "Status is stale"],
        ["no-owner", { ...running(), reason: "no capacity: every replica holds 8 clusters", clusters: [{ cluster: "east", owner: "", stale: false, updated_at: minutesAgo(1), lanes: null }], warnings: [] }, "No worker owns this cluster"],
      ];
      for (const [state, body, title] of headlines) {
        status = { json: body };
        await page.reload();
        await expect(learning.getByText(title, { exact: true })).toBeVisible();
        if (state === "not-running") {
          await expect(learning).toContainText("learningWorker.enabled: true");
          await expect(findings.getByRole("tab")).toHaveCount(0);
        }
        await learning.scrollIntoViewIfNeeded();
        await layoutChecks(page, agent, theme);
        await shot(page, learning, viewport.name, theme, `status-${state}`);
      }
    });

    test(`needs Enterprise ${tag}`, async ({ page }) => {
      const fixture = fixtureWith({ status: () => ({ json: { state: "needs_enterprise", reason: "", workers: null, clusters: null, warnings: [], effective_settings: null, observed_at: null } }) });
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      await expect(learning.getByText("Needs Enterprise", { exact: true })).toBeVisible();
      for (const name of switchNames) await expect(learning.getByRole("switch", { name })).toBeDisabled();
      await expect(learning.getByRole("button", { name: "Edit scope" })).toBeDisabled();
      const findings = agent.getByRole("region", { name: "Findings" });
      await expect(findings).toContainText("Needs Enterprise");
      await expect(findings.getByRole("tab")).toHaveCount(0);
      // With every switch locked, the lanes' scroll box itself is still reached and scrolled by keyboard.
      const box = learning.getByRole("region", { name: "Lanes", exact: true });
      await learning.getByRole("button", { name: "Anomaly detection guide" }).focus();
      await page.keyboard.press("Tab");
      await expect(box).toBeFocused();
      // Nothing in the box is stacked over its focus ring.
      expect.soft(await box.evaluate((el) => [...el.querySelectorAll("*")].filter((item) => getComputedStyle(item).position === "sticky").length), "no sticky head over the focus ring").toBe(0);
      if (viewport.name === "mobile") {
        await page.keyboard.press("ArrowRight");
        await expect.poll(() => box.evaluate((el) => el.scrollLeft)).toBeGreaterThan(0);
        await shot(page, learning, viewport.name, theme, "lanes-focused");
        await box.evaluate((el) => { el.scrollLeft = 0; });
      }
      await layoutChecks(page, agent, theme);
      await shot(page, null, viewport.name, theme, "needs-enterprise");
      await axe(page, 'section[aria-label="Kubernetes Agent"]');
    });

    test(`traces toggle states ${tag}`, async ({ page }) => {
      const none = { state: "none" as const, trace_store_found: false, matches: [], checked: ["Service", "Deployment", "DaemonSet"], searched_for: ["tempo", "jaeger"] };
      const states: Array<{ state: string; detected: Partial<KubernetesAgentSettings["detected"]>; traces: boolean; lines: string[]; enabled: boolean; kept: boolean }> = [
        { state: "traces-detected", detected: {}, traces: false, lines: ["tempo found in monitoring", "otel-collector found in observability"], enabled: true, kept: false },
        { state: "traces-linked-only", traces: true, detected: { traces: null, trace_detection: none, trace_toggle: { state: "enabled", reason: "linked_source_answers", message: "trace source tempo-stg answers", linked_source: { name: "tempo-stg", answered: true, class: "" } } }, lines: ["trace source tempo-stg answers"], enabled: true, kept: false },
        { state: "traces-off-kept", traces: true, detected: { traces: null, trace_detection: none, trace_toggle: { state: "disabled", reason: "no_backend", message: "No tracing backend found in this cluster" } }, lines: ["No tracing backend found in this cluster"], enabled: false, kept: true },
        { state: "traces-not-answered", traces: false, detected: { traces: null, trace_detection: none, trace_toggle: { state: "disabled", reason: "no_backend", message: "No tracing backend found in this cluster", linked_source: { name: "tempo-stg", answered: false, class: "timeout" } } }, lines: ["No tracing backend found in this cluster", "Linked source tempo-stg did not answer: timeout"], enabled: false, kept: false },
        { state: "traces-cannot-check", traces: false, detected: { traces: null, trace_detection: { ...none, state: "cannot_check", reason: "permission", checked: [] }, trace_toggle: { state: "disabled", reason: "cannot_check", message: "cannot check for a tracing backend: permission" } }, lines: ["cannot check for a tracing backend: permission"], enabled: false, kept: false },
      ];
      const fixture = fixtureWith();
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      for (const item of states) {
        fixture.settings = baseSettings(item.detected, item.traces);
        await page.reload();
        await expect(learning.getByText("Running", { exact: true })).toBeVisible();
        const toggle = learning.getByRole("switch", { name: "Traces learning" });
        for (const line of item.lines) await expect(learning.getByText(line, { exact: true })).toBeVisible();
        if (item.enabled) await expect(toggle).toBeEnabled(); else await expect(toggle).toBeDisabled();
        if (item.traces) await expect(toggle).toBeChecked(); else await expect(toggle).not.toBeChecked();
        await expect(learning.getByText("Saved setting kept: on", { exact: true })).toHaveCount(item.kept ? 1 : 0);
        if (!item.enabled) await expect(toggle).toHaveAccessibleDescription(new RegExp(item.lines[0] + (item.kept ? ".*Saved setting kept: on" : "")));
        const row = learning.locator('tr[data-lane="traces"]');
        await row.scrollIntoViewIfNeeded();
        await layoutChecks(page, row, theme);
        await shot(page, row, viewport.name, theme, item.state);
      }
      // A user can turn an enabled Traces toggle on and save it.
      fixture.settings = baseSettings();
      await page.reload();
      await expect(learning.getByText("Running", { exact: true })).toBeVisible();
      const toggle = learning.getByRole("switch", { name: "Traces learning" });
      await expect(toggle).toBeEnabled();
      await toggle.focus();
      await page.keyboard.press("Space");
      await expect(toggle).toBeChecked();
      await agent.getByRole("region", { name: "Unsaved changes" }).getByRole("button", { name: "Save changes" }).click();
      await expect(agent.getByRole("region", { name: "Unsaved changes" })).toHaveCount(0);
      expect((fixture.writes.at(-1)?.body as { learning: { traces: boolean } }).learning.traces).toBe(true);
    });

    test(`traces lane reasons while the switch is on, off and locked ${tag}`, async ({ page }) => {
      const errors: string[] = [];
      page.on("pageerror", (error) => errors.push(error.message));
      // The fixture answers the edition probes with 403 on purpose; the browser logs those as network errors.
      page.on("console", (message) => { if (message.type() === "error" && !/status of 403/.test(message.text())) errors.push(message.text()); });
      const tempoFound = "tempo found in monitoring";
      const longError = `cannot read tempo: ${"x".repeat(381)}`;
      expect(longError).toHaveLength(400);
      const noBackend = "No tracing backend found in this cluster";
      const noneFound = { traces: null, trace_detection: { state: "none", trace_store_found: false, matches: [], checked: ["Service", "Deployment"], searched_for: ["tempo", "jaeger"] }, trace_toggle: { state: "disabled", reason: "no_backend", message: noBackend } } satisfies Partial<KubernetesAgentSettings["detected"]>;
      const linkedOnly = { ...noneFound, trace_toggle: { state: "enabled", reason: "linked_source_answers", message: "trace source tempo answers", linked_source: { name: "tempo", answered: true, class: "" } } } satisfies Partial<KubernetesAgentSettings["detected"]>;
      // The server sends learned and target only for a lane that is learning.
      const lane = (state: string, reason: string, learned: number | null, target: number | null): KubernetesLearningLane => ({ lane: "traces", state, reason, paused: state === "paused", learned, target });
      // The Logs row looks the same whatever the Traces reason is.
      const logsRows: Record<string, unknown> = {};
      const states: Array<{ state: string; detected: Partial<KubernetesAgentSettings["detected"]>; on: boolean; lane?: KubernetesLearningLane; pill: string; tone: string; why: string; hidden: string[]; enabled: boolean }> = [
        { state: "traces-paused-not-linked", detected: {}, on: true, lane: lane("paused", "tracing backend tempo found in monitoring: link it as a trace data source", null, null), pill: "Paused", tone: "pill-warn", why: "Link tempo in monitoring as a trace data source", hidden: [tempoFound, "link it as"], enabled: true },
        { state: "traces-paused-no-source", detected: linkedOnly, on: true, lane: lane("paused", "no trace data source is linked to this cluster: link one with kubernetes_cluster", null, null), pill: "Paused", tone: "pill-warn", why: "Link a trace data source to this cluster with kubernetes_cluster", hidden: [tempoFound, "no trace data source is linked"], enabled: true },
        { state: "traces-unavailable-short", detected: {}, on: true, lane: lane("unavailable", "cannot read tempo: timeout", null, null), pill: "Unavailable", tone: "pill-bad", why: "cannot read tempo: timeout", hidden: [tempoFound], enabled: true },
        { state: "traces-unavailable-long", detected: {}, on: true, lane: lane("unavailable", longError, null, null), pill: "Unavailable", tone: "pill-bad", why: longError, hidden: [tempoFound], enabled: true },
        { state: "traces-learning", detected: {}, on: true, lane: lane("learning", "", 94, 94), pill: "Learning", tone: "pill-accent", why: tempoFound, hidden: ["cannot read"], enabled: true },
        { state: "traces-learning-short", detected: {}, on: true, lane: lane("learning", "8 services with no traces yet", 86, 94), pill: "Learning", tone: "pill-accent", why: "8 services with no traces yet", hidden: [tempoFound], enabled: true },
        { state: "traces-off", detected: {}, on: false, pill: "Off", tone: "", why: tempoFound, hidden: ["cannot read"], enabled: true },
        { state: "traces-locked", detected: noneFound, on: false, pill: "Off", tone: "", why: noBackend, hidden: [tempoFound], enabled: false },
        { state: "traces-locked-saved-on", detected: noneFound, on: true, lane: lane("paused", noBackend, null, null), pill: "Paused", tone: "pill-warn", why: noBackend, hidden: [tempoFound], enabled: false },
      ];
      let traces: KubernetesLearningLane | undefined;
      const fixture = fixtureWith({ status: () => {
        const status = running();
        const cluster = status.clusters![0];
        return { json: { ...status, clusters: [{ ...cluster, lanes: [...cluster.lanes!, ...(traces ? [traces] : [])] }] } };
      } });
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      const row = learning.locator('tr[data-lane="traces"]');
      const toggle = learning.getByRole("switch", { name: "Traces learning" });
      for (const item of states) {
        fixture.settings = baseSettings(item.detected, item.on);
        traces = item.lane;
        await page.reload();
        await expect(learning.getByText("Running", { exact: true })).toBeVisible();
        const pill = row.locator("td").nth(2).locator(".pill");
        await expect(pill).toHaveText(item.pill);
        await expect(pill).toHaveClass(item.tone ? new RegExp(`(^|\\s)${item.tone}(\\s|$)`) : /^pill\s*$/);
        await expect(row.locator("td").nth(4).getByText(item.why, { exact: true })).toBeVisible();
        for (const text of item.hidden) await expect(row).not.toContainText(text);
        if (item.enabled) await expect(toggle).toBeEnabled(); else await expect(toggle).toBeDisabled();
        if (item.on) await expect(toggle).toBeChecked(); else await expect(toggle).not.toBeChecked();
        if (!item.enabled) await expect(toggle).toHaveAccessibleDescription(new RegExp(item.why));
        // However long the reason, it wraps in its cell: the page never scrolls sideways, nor does the lanes table on a desktop.
        const box = await row.evaluate((el) => {
          const cell = el.children[4] as HTMLElement, scroller = el.closest("table")!.parentElement!;
          const range = document.createRange();
          range.selectNodeContents(cell);
          const text = [...range.getClientRects()], outer = cell.getBoundingClientRect();
          return { lines: new Set(text.map((rect) => Math.round(rect.top))).size, textRight: Math.max(...text.map((rect) => rect.right)), textBottom: Math.max(...text.map((rect) => rect.bottom)), right: outer.right, bottom: outer.bottom, tableScrolls: scroller.scrollWidth > scroller.clientWidth };
        });
        await test.info().attach(`${item.state}-why-cell`, { body: JSON.stringify(box), contentType: "application/json" });
        expect.soft(box.textRight, `${item.state}: the reason stays inside its cell`).toBeLessThanOrEqual(box.right + 1);
        expect.soft(box.textBottom, `${item.state}: the row grows with the reason`).toBeLessThanOrEqual(box.bottom + 1);
        if (viewport.name === "desktop") expect.soft(box.tableScrolls, `${item.state}: the lanes table does not scroll sideways`).toBe(false);
        if (item.why === longError) expect(box.lines, "the long error wraps").toBeGreaterThan(1);
        const logs = await learning.locator('tr[data-lane="logs"]').evaluate((el) => {
          const button = [...el.querySelectorAll("button")].find((item) => item.textContent === "Edit scope")!, name = button.previousElementSibling!;
          const center = (item: Element) => { const rect = item.getBoundingClientRect(); return rect.top + rect.height / 2; };
          const range = document.createRange();
          range.selectNodeContents(button);
          return { buttonLines: range.getClientRects().length, offCenter: Math.abs(center(button) - center(name)), columns: [...el.children].map((cell) => Math.round(cell.getBoundingClientRect().left - el.getBoundingClientRect().left)) };
        });
        expect.soft(logs.buttonLines, `${item.state}: Edit scope stays on one line`).toBe(1);
        expect.soft(logs.offCenter, `${item.state}: Edit scope sits next to Logs`).toBeLessThanOrEqual(2);
        logsRows[item.state] = logs.columns;
        await layoutChecks(page, agent, theme);
        await page.mouse.move(0, 0);
        await shot(page, learning, viewport.name, theme, item.state);
        if (item.why === longError) {
          await page.screenshot({ path: capturePath(surface, viewport.name, theme, `${item.state}-window`), animations: "disabled" });
          await axe(page, 'section[aria-label="Agent learning"]');
        }
      }
      expect.soft(new Set(Object.values(logsRows).map((columns) => JSON.stringify(columns))).size, `the columns keep their place: ${JSON.stringify(logsRows)}`).toBe(1);
      expect(errors).toEqual([]);
    });

    test(`lane status labels and tones ${tag}`, async ({ page }) => {
      const lane = (name: string, state: string, reason: string): KubernetesLearningLane => ({ lane: name, state, reason, paused: false, learned: null, target: null });
      const rounds: Array<{ state: string; lanes: Array<{ lane: KubernetesLearningLane; pill: string; tone: string }> }> = [
        { state: "labels-waiting", lanes: [
          { lane: lane("logs", "waiting for inventory", "not read yet"), pill: "Waiting for inventory", tone: "pill-accent" },
          { lane: lane("events", "waiting for the first read", ""), pill: "Waiting for first read", tone: "pill-accent" },
          { lane: lane("metrics", "map stale", ""), pill: "Inventory stale", tone: "pill-warn" },
          { lane: lane("traces", "unavailable", "cannot read tempo: unauthorized"), pill: "Unavailable", tone: "pill-bad" },
        ] },
        { state: "labels-not-in-version", lanes: [
          { lane: lane("logs", "inputs not available in this version", ""), pill: "Not in this version", tone: "" },
          { lane: lane("events", "starting", ""), pill: "Starting", tone: "pill-accent" },
          { lane: lane("metrics", "unavailable", "timeout"), pill: "Unavailable", tone: "pill-bad" },
          { lane: lane("traces", "learning", "from tempo by service"), pill: "Learning", tone: "pill-accent" },
        ] },
      ];
      let lanes: KubernetesLearningLane[] = [];
      const fixture = fixtureWith({ settings: baseSettings({}, true), status: () => ({ json: { ...running(), clusters: [{ ...running().clusters![0], lanes }], warnings: [] } }) });
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      for (const round of rounds) {
        lanes = round.lanes.map((item) => item.lane);
        await page.reload();
        await expect(learning.getByText("Running", { exact: true })).toBeVisible();
        for (const item of round.lanes) {
          const pill = learning.locator(`tr[data-lane="${item.lane.lane}"] td`).nth(2).locator(".pill");
          await expect(pill).toHaveText(item.pill);
          await expect(pill).toHaveClass(item.tone ? new RegExp(`(^|\\s)${item.tone}(\\s|$)`) : /^pill\s*$/);
          expect(await pill.evaluate((el) => el.getClientRects().length), `${item.pill} stays on one line`).toBe(1);
        }
        // The server's own state codes never reach the page.
        await expect(learning).not.toContainText(/map stale|the first read|inputs not available/);
        await layoutChecks(page, agent, theme);
        await page.mouse.move(0, 0);
        await shot(page, learning, viewport.name, theme, round.state);
        await axe(page, 'section[aria-label="Agent learning"]');
      }
    });

    test(`guide icon by keyboard and its link ${tag}`, async ({ page }) => {
      const agent = await open(page, viewport, theme, fixtureWith());
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      await expect(learning.getByText("Running", { exact: true })).toBeVisible();
      const button = learning.getByRole("button", { name: "Anomaly detection guide" });
      const ring = (target: Locator) => target.evaluate((el) => { const style = getComputedStyle(el); return style.outlineStyle !== "none" && parseFloat(style.outlineWidth) > 0; });
      const title = learning.getByRole("heading", { name: "Agent learning", exact: true });
      const titleBefore = (await title.boundingBox())!;
      await button.focus();
      await page.keyboard.press("Tab");
      await page.keyboard.press("Shift+Tab");
      await expect(button).toBeFocused();
      expect.soft(await ring(button), "the guide icon shows a focus ring").toBe(true);
      await page.keyboard.press("Enter");
      const guide = learning.getByRole("region", { name: "Anomaly detection guide" });
      // The panel takes its own row under the title row, inside the card, and the title does not move.
      const titleOpen = (await title.boundingBox())!, panel = (await guide.boundingBox())!, card = (await learning.boundingBox())!;
      expect.soft(titleOpen, "the title row keeps its place and height").toEqual(titleBefore);
      expect.soft(panel.y, "the panel is under the title").toBeGreaterThanOrEqual(titleOpen.y + titleOpen.height);
      expect.soft(panel.x + panel.width, "the panel ends inside the card").toBeLessThanOrEqual(card.x + card.width - 8);
      expect.soft(panel.width, "the panel takes the row").toBeGreaterThan(card.width * 0.85);
      const link = guide.getByRole("link", { name: "Guide", exact: true });
      await expect(link).toHaveAttribute("href", "https://docs.versusincident.com/#/agent/kubernetes/agent-learning");
      await expect(link).toHaveAttribute("target", "_blank");
      for (let index = 0; index < 4 && !(await link.evaluate((el) => el === document.activeElement)); index++) await page.keyboard.press("Tab");
      await expect(link).toBeFocused();
      expect.soft(await ring(link), "the guide link shows a focus ring").toBe(true);
      await layoutChecks(page, learning, theme);
      await shot(page, learning, viewport.name, theme, "guide-open");
      await axe(page, 'section[aria-label="Agent learning"]');
    });

    test(`a page loaded before another admin's change saves only its own edits ${tag}`, async ({ page }) => {
      const base = baseSettings({}, true);
      const fixture = fixtureWith({ settings: { ...base, break_logs: { ...base.break_logs, linked_source: "loki-prod" }, sources: [{ name: "loki-prod", type: "loki", scope: "tenant-a", health: "healthy" }] } });
      fixture.save = () => {
        fixture.settings = { ...fixture.settings, ...fixture.writes.at(-1)!.body as Partial<KubernetesAgentSettings> };
        return { json: fixture.settings };
      };
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      const events = learning.getByRole("switch", { name: "Events learning" }), metrics = learning.getByRole("switch", { name: "Metrics learning" });
      const bar = agent.getByRole("region", { name: "Unsaved changes" });
      await expect(events).toBeChecked();
      await expect(metrics).toBeEnabled();
      // Another admin turns Events off; this page still shows it on.
      const theirs = { ...fixture.settings.learning, events: false };
      fixture.settings = { ...fixture.settings, learning: theirs };
      await metrics.click();
      await expect(events).toBeChecked();
      // Without a fresh read nothing is saved, and the edit stays.
      fixture.read = () => ({ status: 500, json: { error: "unavailable" } });
      await bar.getByRole("button", { name: "Save changes" }).click();
      await expect(bar.getByRole("alert")).toHaveText("Save failed");
      expect(fixture.writes).toHaveLength(0);
      await expect(bar).toContainText("1 unsaved change");
      await shot(page, null, viewport.name, theme, "stale-page-read-failed");
      fixture.read = undefined;
      await bar.getByRole("button", { name: "Save changes" }).click();
      await expect(bar).toHaveCount(0);
      expect(fixture.writes.map((write) => write.body)).toEqual([{ learning: { ...theirs, metrics: false } }]);
      await expect(events).not.toBeChecked();
      await expect(metrics).not.toBeChecked();
      await shot(page, learning, viewport.name, theme, "stale-page-saved");

      // The same for log capture: they set the delay, this page changes one mapping field.
      const settings = await openSettings(page);
      const card = settings.getByRole("region", { name: "Log capture at break" });
      const delay = card.getByRole("spinbutton", { name: "Ingestion delay override (seconds)" });
      await expect(delay).toHaveValue("");
      const capture = { ...fixture.settings.break_logs, ingest_delay: 45 };
      fixture.settings = { ...fixture.settings, break_logs: capture };
      await card.getByLabel("Pod label").fill("pod_name");
      await card.getByRole("button", { name: "Save", exact: true }).click();
      await expect(page.getByRole("status").filter({ hasText: "Log capture saved." })).toHaveCount(1);
      expect(fixture.writes).toHaveLength(2);
      expect(fixture.writes[1].body).toEqual({ break_logs: { ...capture, fields: { ...capture.fields, loki: { ...capture.fields.loki, pod: "pod_name" } } } });
      await expect(delay).toHaveValue("45");
      await layoutChecks(page, settings, theme);
    });

    test(`namespace lists merge, a refused save shows what it read, and a failed read keeps the form ${tag}`, async ({ page }) => {
      const base = baseSettings({}, true);
      const loki = { name: "loki-prod", type: "loki", scope: "tenant-a", health: "healthy" } as const;
      const first: KubernetesAgentSettings = { ...base, learning: { ...base.learning, metrics: false, scope: { include: [], exclude: ["sandbox"] } }, break_logs: { ...base.break_logs, linked_source: "loki-prod" }, sources: [loki] };
      const fixture = fixtureWith({ settings: first });
      const refuse: Fixture["save"] = () => ({ status: 400, json: { code: "metrics_not_served", error: notServed.message, action: "Install metrics-server, then turn Metrics on" } });
      const accept: Fixture["save"] = () => { fixture.settings = { ...fixture.settings, ...fixture.writes.at(-1)!.body as Partial<KubernetesAgentSettings> }; return { json: fixture.settings }; };
      fixture.save = refuse;
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      const metrics = learning.getByRole("switch", { name: "Metrics learning" });
      const bar = agent.getByRole("region", { name: "Unsaved changes" });
      await metrics.click();
      await learning.getByRole("button", { name: "Edit scope" }).click();
      const exclude = learning.getByLabel("Exclude namespaces");
      await exclude.fill("sandbox, dev");
      await expect(bar).toContainText("2 unsaved changes");
      // Another admin excluded hr, and metrics-server is gone.
      fixture.settings = { ...first, learning: { ...first.learning, scope: { include: [], exclude: ["sandbox", "hr"] } }, detected: { ...first.detected, metrics_toggle: notServed } };
      await bar.getByRole("button", { name: "Save changes" }).click();
      await expect(bar.getByRole("alert")).toContainText(notServed.message);
      await expect(exclude).toHaveValue("sandbox, hr, dev");
      await expect(bar).toContainText("2 unsaved changes");
      await layoutChecks(page, agent, theme);
      await shot(page, null, viewport.name, theme, "refused-save-fresh-values");
      // The unsaved Metrics on can be turned off alone; then it is locked.
      await expect(metrics).toBeEnabled();
      await metrics.click();
      await expect(metrics).toBeDisabled();
      await expect(bar).toContainText("1 unsaved change");
      fixture.save = accept;
      await bar.getByRole("button", { name: "Save changes" }).click();
      await expect(bar).toHaveCount(0);
      expect(fixture.writes.at(-1)!.body).toEqual({ learning: { ...first.learning, scope: { include: [], exclude: ["sandbox", "hr", "dev"] } } });

      // Testing a link reads the settings again; that read fails and the form stays, with the warning behind the icon.
      await page.route("**/api/admin/kubernetes/agent-settings/test-link", (route) => route.fulfill({ json: { lines: 12, namespace: "shop", workload: "api", duration_ms: 90, truncated: false, preview: "[]" } }));
      const settings = await openSettings(page);
      const card = settings.getByRole("region", { name: "Log capture at break" });
      await card.getByLabel("Pod label").fill("pod_name");
      fixture.read = () => ({ status: 500, json: { error: "unavailable" } });
      await card.getByRole("button", { name: "Test link" }).click();
      await expect(settings.getByRole("button", { name: "Warnings 1" })).toBeVisible();
      await expect(card.getByLabel("Pod label")).toHaveValue("pod_name");
      await expect(settings.getByText("Settings unavailable")).toHaveCount(0);
      await layoutChecks(page, settings, theme);
      await shot(page, null, viewport.name, theme, "settings-refresh-failed");

      // The source is gone when the save runs: the card warns and still says the save failed.
      fixture.read = undefined;
      fixture.settings = { ...fixture.settings, sources: [], linked_source_missing: true };
      fixture.save = () => ({ status: 400, json: { error: "invalid arguments" } });
      await card.getByRole("button", { name: "Save", exact: true }).click();
      await expect(card.getByRole("alert")).toHaveText("Save failed");
      const marker = settings.getByRole("button", { name: "Warnings 1" });
      await marker.focus();
      await expect(page.getByRole("list", { name: "Settings warnings" })).toContainText("The saved source loki-prod is no longer available");
      await page.keyboard.press("Escape");
      await layoutChecks(page, settings, theme);
      await shot(page, null, viewport.name, theme, "source-gone-save-failed");
    });

    test(`log capture then learning keep another admin's learning change ${tag}`, async ({ page }) => {
      // The server keeps both sections: a save replaces only the sections it carries and answers with the whole.
      const base = baseSettings({}, true);
      const fixture = fixtureWith({ settings: { ...base, break_logs: { ...base.break_logs, linked_source: "loki-prod" }, sources: [{ name: "loki-prod", type: "loki", scope: "tenant-a", health: "healthy" }] } });
      fixture.save = () => {
        const body = fixture.writes.at(-1)!.body as Partial<Pick<KubernetesAgentSettings, "learning" | "break_logs">>;
        fixture.settings = { ...fixture.settings, ...body };
        return { json: fixture.settings };
      };
      const agent = await open(page, viewport, theme, fixture);
      const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
      await expect(learning.getByRole("switch", { name: "Events learning" })).toBeChecked();
      const settings = await openSettings(page);
      const card = settings.getByRole("region", { name: "Log capture at break" });
      const delay = card.getByRole("spinbutton", { name: "Ingestion delay override (seconds)" });
      await delay.fill("30");
      // Another admin turns Events off and narrows the scope while this page still holds the older learning.
      const theirs = { ...fixture.settings.learning, events: false, scope: { include: ["payments"], exclude: ["kube-system"] } };
      fixture.settings = { ...fixture.settings, learning: theirs };
      await card.getByRole("button", { name: "Save", exact: true }).click();
      await expect(page.getByRole("status").filter({ hasText: "Log capture saved." })).toHaveCount(1);
      expect(fixture.writes).toHaveLength(1);
      expect(Object.keys(fixture.writes[0].body as object)).toEqual(["break_logs"]);
      await expect(delay).toHaveValue("30");
      await shot(page, settings, viewport.name, theme, "log-capture-saved");
      // The Agent tab shows the other admin's values, and the next learning save carries them.
      await page.getByRole("tab", { name: "Agent", exact: true }).click();
      await expect(learning.getByRole("switch", { name: "Events learning" })).not.toBeChecked();
      await expect(agent.getByRole("region", { name: "Unsaved changes" })).toHaveCount(0);
      await learning.getByRole("switch", { name: "Metrics learning" }).click();
      const bar = agent.getByRole("region", { name: "Unsaved changes" });
      await expect(bar).toContainText("1 unsaved change");
      await shot(page, learning, viewport.name, theme, "other-admin-change-shown");
      await bar.getByRole("button", { name: "Save changes" }).click();
      await expect(bar).toHaveCount(0);
      expect(fixture.writes).toHaveLength(2);
      expect(fixture.writes[1].body).toEqual({ learning: { ...theirs, metrics: false } });
      expect(fixture.settings.break_logs.ingest_delay).toBe(30);
      await test.info().attach("request-bodies", { body: JSON.stringify(fixture.writes, null, 2), contentType: "application/json" });
      await expect(learning.getByRole("switch", { name: "Metrics learning" })).not.toBeChecked();
      await expect(learning.getByRole("switch", { name: "Events learning" })).not.toBeChecked();
      await layoutChecks(page, agent, theme);
    });
  }
});

// Read-only captures of a real stack: the operator's view of the learning
// worker on a real cluster. Nothing is saved.
// Full-page live captures (E2E_KUBERNETES_LEARNING_FULLPAGE=1): the page body
// scrolls inside <main>, so the viewport grows to the content height for the
// shot and returns to 900 after. Each state is shot in dark and then light.
async function fullPageShots(page: Page, state: string) {
  await page.mouse.move(0, 0);
  for (const theme of themes) {
    await page.emulateMedia({ colorScheme: theme });
    await page.evaluate((value) => { if (value === "light") document.documentElement.setAttribute("data-theme", "light"); else document.documentElement.removeAttribute("data-theme"); }, theme);
    await fitViewportToContent(page, 1440);
    await expect(page.getByText(/^Loading/)).toHaveCount(0, { timeout: 30_000 });
    await page.screenshot({ path: capturePath(`${surface}-live-fullpage`, 1440, theme, state), fullPage: true, animations: "disabled" });
  }
  await page.emulateMedia({ colorScheme: "dark" });
  await page.evaluate(() => document.documentElement.removeAttribute("data-theme"));
  await page.setViewportSize({ width: 1440, height: 900 });
}

async function openLive(page: Page) {
  const cluster = process.env.E2E_KUBERNETES_CLUSTER ?? "";
  await openApp(page, `/agent/kubernetes?view=agent${cluster ? `&cluster=${encodeURIComponent(cluster)}` : ""}`);
  const agent = page.getByRole("region", { name: "Kubernetes Agent", exact: true });
  await expect(agent).toBeVisible();
  const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
  await expect(learning.getByRole("group", { name: "Learning status" })).toBeVisible({ timeout: 30_000 });
  await expect(learning.getByText(/^Loading/)).toHaveCount(0, { timeout: 30_000 });
  return { agent, learning, findings: agent.getByRole("region", { name: "Findings", exact: true }) };
}

async function lookUpLive(findings: Locator) {
  const workload = process.env.E2E_KUBERNETES_LEARNING_WORKLOAD ?? "";
  if (!workload.includes("/")) return undefined;
  const [namespace, name] = workload.split("/");
  await findings.getByRole("tab", { name: "Look up" }).click();
  const lookup = findings.getByRole("region", { name: "Workload lookup", exact: true });
  await lookup.getByLabel("Namespace").fill(namespace);
  await lookup.getByLabel("Workload").fill(name);
  await lookup.getByRole("button", { name: "Look up" }).click();
  const state = lookup.getByRole("status", { name: "Workload state" });
  await expect(state.getByText(/^Loading\.\.\.$/)).toHaveCount(0, { timeout: 30_000 });
  return { lookup, state };
}

test.describe("Kubernetes agent learning live captures", () => {
  test.skip(process.env.E2E_KUBERNETES_LEARNING_LIVE !== "1", "needs a running Enterprise stack with the learning worker");
  test.use({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2, colorScheme: "dark" });

  test("learning card, findings, panel, lookup and traces toggle on a real cluster", async ({ page }) => {
    test.setTimeout(180_000);
    const theme = "dark";
    const live = `${surface}-live`;
    const writes: string[] = [];
    page.on("request", (request) => { if (request.method() !== "GET" && request.url().includes("/api/admin/kubernetes/")) writes.push(`${request.method()} ${new URL(request.url()).pathname}`); });
    await page.addInitScript((value) => localStorage.setItem("versus.theme", value), theme);
    const { agent, learning, findings } = await openLive(page);
    const observed: Record<string, string> = { status: await learning.innerText() };
    expect.soft(observed.status).not.toMatch(dotSeparator);
    expect.soft(observed.status).not.toMatch(updateTime);
    await learning.scrollIntoViewIfNeeded();
    await page.mouse.move(0, 0);
    await learning.screenshot({ path: capturePath(live, "desktop", theme, "learning-card"), animations: "disabled" });
    const marker = agent.locator("header").getByRole("button", { name: /^Warnings/ });
    if (await marker.count()) {
      await marker.focus();
      const warnings = page.getByRole("list", { name: "Learning warnings" });
      await expect(warnings).toBeVisible();
      observed.warnings = await warnings.innerText();
      await page.screenshot({ path: capturePath(live, "desktop", theme, "warnings"), animations: "disabled" });
      await page.keyboard.press("Escape");
    }
    const traces = learning.locator('tr[data-lane="traces"]');
    observed.traces = await traces.innerText();
    const traceSwitch = learning.getByRole("switch", { name: "Traces learning" });
    observed.traces_switch = `${await traceSwitch.isChecked() ? "on" : "off"} ${await traceSwitch.isDisabled() ? "disabled" : "enabled"}`;

    await expect(findings.getByText(/^(Loading findings\.\.\.)$/)).toHaveCount(0, { timeout: 30_000 });
    observed.findings_open = await findings.innerText();
    await findings.scrollIntoViewIfNeeded();
    await findings.screenshot({ path: capturePath(live, "desktop", theme, "findings-open"), animations: "disabled" });
    const first = findings.getByRole("table", { name: "Open findings" }).locator("tbody tr").first();
    if (await first.count()) {
      await first.getByRole("button").first().click();
      const panel = page.getByRole("dialog", { name: "Finding details" });
      await expect(panel.getByText(/^Loading\.\.\.$/)).toHaveCount(0, { timeout: 30_000 });
      observed.panel = await panel.innerText();
      await page.screenshot({ path: capturePath(live, "desktop", theme, "finding-panel"), animations: "disabled" });
      await page.keyboard.press("Escape");
    }
    await findings.getByRole("tab", { name: /^Ended/ }).click();
    await expect(findings.getByText(/^(Loading findings\.\.\.)$/)).toHaveCount(0, { timeout: 30_000 });
    observed.findings_ended = await findings.innerText();
    await findings.screenshot({ path: capturePath(live, "desktop", theme, "findings-ended"), animations: "disabled" });
    const looked = await lookUpLive(findings);
    if (looked) {
      observed.workload = await looked.state.innerText();
      await looked.lookup.screenshot({ path: capturePath(live, "desktop", theme, "workload-lookup"), animations: "disabled" });
    }
    await test.info().attach("live-observed", { body: JSON.stringify({ observed, writes }, null, 2), contentType: "application/json" });
    expect(writes, "no writes").toEqual([]);
  });

  test("full-page agent tab and workload lookup on a real cluster", async ({ page }) => {
    test.skip(process.env.E2E_KUBERNETES_LEARNING_FULLPAGE !== "1", "full-page captures run on request");
    test.setTimeout(240_000);
    const writes: string[] = [];
    page.on("request", (request) => { if (request.method() !== "GET" && request.url().includes("/api/admin/kubernetes/")) writes.push(`${request.method()} ${new URL(request.url()).pathname}`); });
    await page.addInitScript(() => localStorage.setItem("versus.theme", "dark"));
    const { findings } = await openLive(page);
    await expect(findings.getByText(/^(Loading findings\.\.\.)$/)).toHaveCount(0, { timeout: 30_000 });
    await fullPageShots(page, "agent");
    if (await lookUpLive(findings)) await fullPageShots(page, "workload-lookup");
    expect(writes, "no writes").toEqual([]);
  });
});

// Documentation captures (E2E_KUBERNETES_LEARNING_DOCS=1): a healthy cluster
// named "production", dark theme, 1440 wide, three device pixels per CSS pixel.
// Clean data: one worker, four lanes learning, no warnings. A finding is never
// notified while the first grace runs, so there are two data sets: one during
// the grace (every finding is shadow) and one after it (some are notified).
const docsNow = Date.parse("2026-12-16T14:36:00Z");
const docsAgo = (minutes: number) => new Date(docsNow - minutes * 60_000).toISOString();
const docsClock = (minutes: number) => docsAgo(minutes).slice(11, 16);
const docsCluster = "production";
const docsScale = 3;
type DocsPhase = "grace" | "after";
// The worker's own line for the default stream budget: 32 streams, a quarter
// kept for comparisons, so at most 24 workloads are followed.
const docsLogsReason = "logs followed for 24 of 318 workloads: stream budget 32 (logs.streams), 8 kept for comparisons (logs.comparison_share)";

// A learning Traces lane names the source it reads and how.
const docsTracesReason = "from tempo by span search";

/** A baseline finding's values as the worker sends them: the signal against its usual level, then the Pod count. */
function docsBaselineValues(signal: { name: string; unit: string; value: number; against: number; ratio: number }, replicas: number): KubernetesLearningFinding["values"] {
  return [
    { ...signal, against_what: "usual level; this hour not learned yet" },
    { name: "replicas", unit: "Pods", value: replicas, against: null, against_what: "", ratio: null },
  ];
}

function docsSettings(detected: Partial<KubernetesAgentSettings["detected"]> = {}, learning: Partial<KubernetesAgentSettings["learning"]> = {}): KubernetesAgentSettings {
  const base = baseSettings({ workloads: 318, namespaces: 22, ...detected }, true);
  // Log capture at break as a new cluster has it: container logs only, no linked source.
  return { ...base, learning: { ...base.learning, ...learning }, break_logs: { ...base.break_logs, linked_source: "" }, sources: [] };
}

function docsStatus(phase: DocsPhase, without: string[] = []): KubernetesLearningStatus {
  const lanes = [
    { lane: "logs", state: "learning", reason: docsLogsReason, paused: false, learned: 24, target: 318 },
    { lane: "events", state: "learning", reason: "", paused: false, learned: 318, target: 318 },
    { lane: "metrics", state: "learning", reason: "", paused: false, learned: 318, target: 318 },
    { lane: "traces", state: "learning", reason: docsTracesReason, paused: false, learned: 94, target: 94 },
  ].filter((lane) => !without.includes(lane.lane));
  return {
    state: "running", reason: "", workers: 1, observed_at: docsAgo(0), warnings: [],
    clusters: [{
      cluster: docsCluster, owner: "versus-learning-worker-7c9f6-2xkq8", stale: false, updated_at: docsAgo(0.5), lanes,
      first_grace_ends_at: phase === "grace" ? docsAgo(-15 * 60) : docsAgo(9 * 24 * 60),
      findings_today: phase === "grace" ? { total: 7, shadow: 7, notified: 0 } : { total: 7, shadow: 4, notified: 3 },
    }],
    effective_settings: { first_grace: { value: "24h", source: "default" } },
  };
}

function docsFinding(phase: DocsPhase, finding: Partial<KubernetesLearningFinding> & Pick<KubernetesLearningFinding, "key" | "layer" | "subject_kind" | "subject" | "workload" | "verdict" | "values">, notified = ""): KubernetesLearningFinding {
  const shadow = phase === "grace" || !notified;
  return {
    cluster: docsCluster, state: "open", end_reason: "", churn: "", first_seen: docsAgo(30), last_seen: docsAgo(2), repeats: 1,
    delivery: shadow ? "shadow" : "notified", incident_id: shadow ? "" : notified, shadow_reason: !shadow ? "" : phase === "grace" ? "first_grace" : "layer_in_shadow",
    ...finding,
  };
}

function docsOpen(phase: DocsPhase): KubernetesLearningFinding[] {
  return [
    docsFinding(phase, {
      key: "sibling/pod/logging/fluent-bit-hs4cf/cpu", layer: "sibling", subject_kind: "pod", subject: "logging/fluent-bit-hs4cf", workload: "logging/fluent-bit",
      verdict: "CPU busy Pod compared with the other fluent-bit Pods", first_seen: docsAgo(11), repeats: 5,
      values: [{ name: "cpu", unit: "m", value: 217, against: 10.9, against_what: "median of the other Pods", ratio: 19.9 }],
    }),
    docsFinding(phase, {
      key: "version/rollout/payments/payment-service-7f9c8d6b5", layer: "version", subject_kind: "rollout", subject: "payments/payment-service-7f9c8d6b5", workload: "payments/payment-service",
      verdict: `Rollout stalled: progress deadline exceeded; 1 new Pod not scheduled (Unschedulable); new Pods not Ready since ${docsClock(34)} UTC`, first_seen: docsAgo(34), repeats: 17,
      values: [{ name: "new_pods_ready", unit: "pods", value: 1, against: null, against_what: "", ratio: null }, { name: "new_pods_wanted", unit: "pods", value: 3, against: null, against_what: "", ratio: null }, { name: "new_pods_not_scheduled", unit: "pods", value: 1, against: null, against_what: "", ratio: null }],
    }),
    docsFinding(phase, {
      key: "baseline/workload/checkout/checkout-api/cpu", layer: "baseline", subject_kind: "workload", subject: "checkout/checkout-api", workload: "checkout/checkout-api",
      verdict: "workload off its usual level", first_seen: docsAgo(41), repeats: 8,
      values: docsBaselineValues({ name: "cpu median", unit: "m", value: 420, against: 110, ratio: 3.82 }, 4),
    }, "inc-4821"),
    docsFinding(phase, {
      key: "baseline/workload/catalog/catalog-api/memory", layer: "baseline", subject_kind: "workload", subject: "catalog/catalog-api", workload: "catalog/catalog-api",
      verdict: "workload off its usual level", first_seen: docsAgo(58), repeats: 12,
      values: docsBaselineValues({ name: "memory median", unit: "MiB", value: 1840, against: 760, ratio: 2.42 }, 6),
    }, "inc-4819"),
  ];
}

function docsEnded(phase: DocsPhase): KubernetesLearningFinding[] {
  return [
    docsFinding(phase, {
      key: "baseline/workload/search/search-indexer/cpu", layer: "baseline", subject_kind: "workload", subject: "search/search-indexer", workload: "search/search-indexer", state: "ended", end_reason: "back to its usual level",
      verdict: "workload off its usual level", first_seen: docsAgo(132), last_seen: docsAgo(96), repeats: 14,
      values: docsBaselineValues({ name: "cpu median", unit: "m", value: 1900, against: 620, ratio: 3.06 }, 4),
    }, "inc-4807"),
    docsFinding(phase, {
      key: "version/rollout/web/storefront-5b8d7c9f4", layer: "version", subject_kind: "rollout", subject: "web/storefront-5b8d7c9f4", workload: "web/storefront", state: "ended", end_reason: "rollout finished",
      verdict: `Rollout stalled: new Pods not Ready since ${docsClock(205)} UTC`, first_seen: docsAgo(205), last_seen: docsAgo(171), repeats: 9,
      values: [{ name: "new_pods_ready", unit: "pods", value: 0, against: null, against_what: "", ratio: null }, { name: "new_pods_wanted", unit: "pods", value: 2, against: null, against_what: "", ratio: null }, { name: "new_pods_not_scheduled", unit: "pods", value: 0, against: null, against_what: "", ratio: null }],
    }),
    docsFinding(phase, {
      key: "sibling/pod/orders/orders-worker-5d7c9-x2b8k/memory", layer: "sibling", subject_kind: "pod", subject: "orders/orders-worker-5d7c9-x2b8k", workload: "orders/orders-worker", state: "ended", end_reason: "Pod deleted",
      verdict: "Memory high Pod compared with the other orders-worker Pods", first_seen: docsAgo(296), last_seen: docsAgo(248), repeats: 6,
      values: [{ name: "memory", unit: "MiB", value: 912, against: 304, against_what: "median of the other Pods", ratio: 3 }],
    }),
  ];
}

function docsWorkload(namespace: string, workload: string): KubernetesLearningWorkload {
  const rollout = namespace === "payments";
  const open = ["payments/payment-service", "checkout/checkout-api", "catalog/catalog-api", "logging/fluent-bit"].includes(`${namespace}/${workload}`) ? 1 : 0;
  return {
    cluster: docsCluster, namespace, workload, state: "known", open_findings: open, updated_at: docsAgo(1),
    layer_states: [{ layer: "baseline", state: "learned", reason: "" }, { layer: "sibling", state: "learned", reason: "" }, { layer: "version", state: rollout ? "watching_rollout" : "no_rollout", reason: "" }],
  };
}

test.describe("Kubernetes agent learning documentation captures", () => {
  test.skip(process.env.E2E_KUBERNETES_LEARNING_DOCS !== "1", "documentation captures run on request");
  test.use({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: docsScale, colorScheme: "dark" });

  test("healthy agent tab, lanes, findings, panels, lookup and save bar", async ({ page }) => {
    test.setTimeout(240_000);
    const viewport = viewports[0];
    const theme = "dark";
    const errors: string[] = [];
    page.on("pageerror", (error) => errors.push(error.message));
    const docFile = (what: string) => capturePath("kubernetes-learning", "1440", theme, what).replace(/kubernetes-learning-1440-dark-/, "kubernetes-learning-");
    let phase: DocsPhase = "grace";
    let withoutLanes: string[] = [];
    let noFindings = false;
    const fixture = fixtureWith({
      settings: docsSettings(),
      status: () => ({ json: docsStatus(phase, withoutLanes) }),
      findings: (state) => ({ json: { items: state === "open" ? (noFindings ? [] : docsOpen(phase)) : state === "ended" ? docsEnded(phase) : [], next_cursor: null } }),
      workload: (namespace, workload) => ({ json: docsWorkload(namespace, workload) }),
    });
    await page.clock.setFixedTime(new Date(docsNow));
    const agent = await open(page, viewport, theme, fixture);
    // Registered after the shared routes, so it answers first: the cluster's own name.
    await page.route("**/api/admin/kubernetes/overview", (route) => route.fulfill({ json: { connector: "kubernetes", cluster_id: docsCluster, observed_at: docsAgo(0), nodes: 12, ready_nodes: 12, pods: 846, running_pods: 846, namespaces: 22, active_namespaces: 22, workloads: 318, warnings: 0, truncated: false, sync: { state: "ready", age_s: 0, partial: false } } }));
    // The page around the tab is healthy too: a licensed deployment, the agent in detect mode, live updates connected.
    await page.route("**/enterprise/api/sso/deployment", (route) => route.fulfill({ json: { org: "acme" } }));
    await page.route("**/api/admin/config/agent", (route) => route.fulfill({ json: { enable: true, mode: "detect", ai: { enable: true }, sources: [] } }));
    // The two feeds stay open, as they do against a real server.
    await page.route(/\/api\/admin\/kubernetes\/(commits\/)?stream(\?|$)/, () => new Promise<void>(() => undefined));
    const learning = agent.getByRole("region", { name: "Agent learning", exact: true });
    const lanes = learning.getByRole("table", { name: "Learning lanes" });
    const findings = agent.getByRole("region", { name: "Findings", exact: true });
    const table = findings.getByRole("table", { name: "Open findings" });
    const panel = page.getByRole("dialog", { name: "Finding details" });
    const drawer = panel.locator("aside");

    /** Reloads with the current data set and proves the tab is healthy before any shot. */
    const load = async (rows: number) => {
      await page.setViewportSize({ width: viewport.width, height: viewport.height });
      await page.reload();
      await expect(learning.getByText("Running", { exact: true })).toBeVisible();
      await expect(agent.locator("header").getByText(`cluster ${docsCluster}`, { exact: true })).toBeVisible();
      await expect(lanes.locator("tr[data-lane]")).toHaveCount(4);
      if (rows) await expect(table.locator("tbody tr")).toHaveCount(rows);
      else await expect(findings.getByText("No open findings", { exact: true })).toBeVisible();
      await expect(agent.getByRole("button", { name: /^Warnings/ })).toHaveCount(0);
      await expect(agent.getByRole("alert")).toHaveCount(0);
      const text = await agent.innerText();
      expect(await page.locator("body").innerText(), "the page around the tab is healthy").not.toMatch(/disconnected|agent off|unreachable|reconnecting|Live updates off/i);
      expect(text, "clean data: no unknown, paused, stale or unavailable state").not.toMatch(/Unknown|Paused|stale|unavailable|not answering/i);
      await expect(agent.locator("header").getByText("Read only", { exact: true })).toHaveCount(0);
      expect(text, "no customer or test cluster names").not.toMatch(/\beast\b|mobile-stg/);
      await page.mouse.move(0, 0);
      await layoutChecks(page, agent, theme);
    };
    /** A capture is three device pixels per CSS pixel, or it fails. */
    const sized = async (file: string, cssWidth?: number) => {
      // A PNG stores its width and height in the header, at bytes 16 and 20.
      const header = (await import("node:fs")).readFileSync(file);
      const width = header.readUInt32BE(16), height = header.readUInt32BE(20);
      if (cssWidth) expect(width, `${file} is ${docsScale}x wide`).toBe(cssWidth * docsScale);
      test.info().annotations.push({ type: "capture", description: `${file} ${width}x${height}` });
    };
    const shotOf = async (target: Locator, what: string) => {
      await target.scrollIntoViewIfNeeded();
      await page.mouse.move(0, 0);
      const box = (await target.boundingBox())!;
      const file = docFile(what);
      await target.screenshot({ path: file, animations: "disabled" });
      await sized(file, Math.round(box.width));
    };
    const windowShot = async (what: string, fullPage = false) => {
      const file = docFile(what);
      await page.screenshot({ path: file, fullPage, animations: "disabled" });
      await sized(file, viewport.width);
    };
    /** The whole 1440 x 900 window with the panel open over the tab, as a user sees it after clicking a row. */
    const panelShot = async (what: string) => {
      await expect(panel.getByRole("list", { name: "Layers" })).toBeVisible();
      await expect(panel.getByText(/^Loading/)).toHaveCount(0);
      const text = await panel.innerText();
      expect(text).not.toMatch(/Unknown|unavailable/i);
      expect(text).not.toMatch(dotSeparator);
      await page.mouse.move(0, 0);
      await layoutChecks(page, panel, theme);
      await drawer.evaluate((el) => Promise.all(el.getAnimations().map((animation) => animation.finished)));
      const size = page.viewportSize()!;
      expect(size, "the panel shows in the docs window").toEqual({ width: viewport.width, height: 900 });
      await windowShot(what);
      await page.keyboard.press("Escape");
      await expect(panel).toHaveCount(0);
    };

    // During the first grace: the whole tab, the card, the switches, the rollout panel.
    await load(4);
    for (const name of switchNames) await expect(lanes.getByRole("switch", { name })).toBeChecked();
    await expect(learning.getByLabel("Learning summary").getByText("First grace ends", { exact: true })).toBeVisible();
    await expect(lanes.locator('tr[data-lane="logs"]')).toContainText(docsLogsReason);
    // Log capture lives in the cluster settings, behind the gear.
    await expect(agent.getByRole("region", { name: "Log capture at break" })).toHaveCount(0);
    await fitViewportToContent(page, viewport.width);
    await windowShot("agent-tab", true);
    await page.setViewportSize({ width: viewport.width, height: viewport.height });
    await shotOf(learning, "card");
    // The switch, lane and state columns of the lanes table.
    await lanes.scrollIntoViewIfNeeded();
    const tableBox = (await lanes.boundingBox())!, stateBox = (await lanes.getByRole("columnheader", { name: "State" }).boundingBox())!;
    const switchesFile = docFile("lane-switches");
    await page.screenshot({ path: switchesFile, animations: "disabled", clip: { x: tableBox.x, y: tableBox.y, width: Math.round(stateBox.x + stateBox.width - tableBox.x), height: tableBox.height } });
    await sized(switchesFile, Math.round(stateBox.x + stateBox.width - tableBox.x));
    await shotOf(lanes, "traces-on-backend-found");
    await expect(lanes.locator('tr[data-lane="traces"]')).toContainText(docsTracesReason);

    await table.getByRole("button", { name: "payments/payment-service" }).click();
    await expect(panel).toContainText("of 3 Ready");
    await expect(panel.getByRole("list", { name: "New Pods not Ready" }).getByRole("listitem")).toHaveText([/New Pod\s*Unschedulable/, /New Pod\s*Not Ready/]);
    await panelShot("panel-rollout");

    // One unsaved change: the Save bar rests on the window bottom.
    await learning.getByRole("switch", { name: "Logs learning" }).click();
    const bar = agent.getByRole("region", { name: "Unsaved changes" });
    await expect(bar).toContainText("1 unsaved change");
    await expect(learning.locator('tr[data-lane="logs"]')).toContainText("Stops learning when you save");
    await page.evaluate(() => { document.querySelector("main")!.scrollTop = 0; });
    await page.mouse.move(0, 0);
    const gap = await bar.evaluate((el) => Math.round(window.innerHeight - el.getBoundingClientRect().bottom));
    expect(gap, "the Save bar is flush with the window bottom").toBe(0);
    await windowShot("save-bar");
    await shotOf(bar, "save-bar-close-up");
    await bar.getByRole("button", { name: "Discard" }).click();
    await expect(bar).toHaveCount(0);

    // Metrics locked off: the cluster does not serve metrics.
    fixture.settings = docsSettings({ metrics_server: false, metrics_toggle: notServed }, { metrics: false });
    withoutLanes = ["metrics"];
    await load(4);
    await expect(lanes.getByRole("switch", { name: "Metrics learning" })).toBeDisabled();
    await expect(lanes.locator('tr[data-lane="metrics"]')).toContainText(notServed.message);
    await shotOf(learning, "metrics-locked");

    // Traces off: no tracing backend in the cluster.
    fixture.settings = docsSettings({ traces: null, trace_detection: { state: "none", trace_store_found: false, matches: [], checked: ["Service", "Deployment", "DaemonSet"], searched_for: ["tempo", "jaeger"] }, trace_toggle: { state: "disabled", reason: "no_backend", message: "No tracing backend found in this cluster" } }, { traces: false });
    withoutLanes = ["traces"];
    await load(4);
    await expect(lanes.getByRole("switch", { name: "Traces learning" })).toBeDisabled();
    await expect(lanes.getByRole("switch", { name: "Traces learning" })).not.toBeChecked();
    await expect(lanes.locator('tr[data-lane="traces"]')).toContainText("No tracing backend found in this cluster");
    await shotOf(lanes, "traces-off-no-backend");

    // No findings.
    fixture.settings = docsSettings();
    withoutLanes = [];
    noFindings = true;
    await load(0);
    await shotOf(findings, "findings-empty");

    // After the first grace: notified findings, the ended list, the value panel and the lookup.
    noFindings = false;
    phase = "after";
    await load(4);
    await expect(learning.getByLabel("Learning summary")).not.toContainText("First grace");
    await expect(table.getByText("Notified", { exact: true })).toHaveCount(2);
    await expect(table.getByText("Shadow", { exact: true })).toHaveCount(2);
    await expect(findings.getByRole("tab", { name: "Open 4" })).toHaveAttribute("aria-selected", "true");
    await fitViewportToContent(page, viewport.width);
    await windowShot("agent-tab-after-grace", true);
    await page.setViewportSize({ width: viewport.width, height: viewport.height });
    await shotOf(findings, "findings-open");

    await table.getByRole("button", { name: "checkout/checkout-api" }).click();
    await expect(panel.getByRole("img", { name: "Value 420m" })).toBeVisible();
    await expect(panel.getByRole("img", { name: "3.82× usual" })).toBeVisible();
    await expect(panel.getByRole("link", { name: "Incident" })).toBeVisible();
    await panelShot("panel-cpu");

    await findings.getByRole("tab", { name: "Ended" }).click();
    await expect(findings.getByRole("table", { name: "Ended findings" }).locator("tbody tr")).toHaveCount(3);
    await layoutChecks(page, findings, theme);
    await shotOf(findings, "findings-ended");

    await findings.getByRole("tab", { name: "Look up" }).click();
    const lookup = findings.getByRole("region", { name: "Workload lookup", exact: true });
    await lookup.getByLabel("Namespace").fill("payments");
    await lookup.getByLabel("Workload").fill("payment-service");
    await lookup.getByLabel("Workload").press("Enter");
    const result = lookup.getByRole("status", { name: "Workload state" });
    await expect(result.getByRole("listitem")).toHaveCount(3);
    await expect(result.getByText("1 open finding", { exact: true })).toBeVisible();
    await lookup.getByRole("textbox", { name: "Workload" }).blur();
    await layoutChecks(page, findings, theme);
    await shotOf(findings, "lookup-result");

    // Log capture as a new cluster has it, opened from the gear: container logs only, no linked source.
    const settings = await openSettings(page);
    await expect(settings.locator("header").getByText(`cluster ${docsCluster}`, { exact: true })).toBeVisible();
    const logCapture = settings.getByRole("region", { name: "Log capture at break" });
    await expect(logCapture.getByText("Not linked", { exact: true })).toBeVisible();
    await expect(logCapture.getByRole("button", { name: "Test link" })).toHaveCount(0);
    await expect(settings.getByRole("button", { name: /^Warnings/ })).toHaveCount(0);
    await page.mouse.move(0, 0);
    await layoutChecks(page, settings, theme);
    await windowShot("cluster-settings");
    await shotOf(logCapture, "log-capture");

    // The tab bar with the Settings gear at its far right, from the Agent tab.
    const rail = page.getByRole("tablist", { name: "Kubernetes views" });
    await rail.getByRole("tab", { name: "Agent", exact: true }).click();
    await expect(agent).toBeVisible();
    await expect(rail.getByRole("tab").last()).toHaveAccessibleName("Cluster settings");
    await page.mouse.move(0, 0);
    await shotOf(rail, "tab-bar");

    // A linked Loki source: mapping, Test link with its result, ingestion delay and Save.
    fixture.settings = { ...docsSettings(), break_logs: { ...docsSettings().break_logs, linked_source: "loki-prod" }, sources: [{ name: "loki-prod", type: "loki", scope: `{cluster="${docsCluster}"}`, health: "healthy" }] };
    await page.route("**/api/admin/kubernetes/agent-settings/test-link", (route) => route.fulfill({ json: { lines: 1284, namespace: "payments", workload: "payment-service", duration_ms: 900, truncated: false, preview: JSON.stringify([{ type: "loki", query: `{cluster="${docsCluster}"}`, from: docsAgo(15), to: docsAgo(0), limit: 500 }]) } }));
    await openSettings(page);
    await page.reload();
    const linked = page.getByRole("region", { name: "Cluster settings", exact: true }).getByRole("region", { name: "Log capture at break" });
    const mapping = linked.getByRole("region", { name: "Loki mapping" });
    await expect(mapping.getByRole("spinbutton", { name: "Ingestion delay override (seconds)" })).toBeVisible();
    await mapping.getByRole("button", { name: "Test link" }).click();
    await expect(mapping.getByText("Found 1,284 lines", { exact: true })).toBeVisible();
    await expect(mapping.getByRole("button", { name: "Save", exact: true })).toBeVisible();
    await expect(linked.getByRole("alert")).toHaveCount(0);
    await page.mouse.move(0, 0);
    await layoutChecks(page, linked, theme);
    await fitViewportToContent(page, viewport.width);
    await windowShot("cluster-settings-linked", true);
    await page.setViewportSize({ width: viewport.width, height: viewport.height });
    await shotOf(linked, "log-capture-linked");
    expect(errors).toEqual([]);
  });
});
